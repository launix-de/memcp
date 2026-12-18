/*
Copyright (C) 2023-2026  Carl-Philip Hänsch
Copyright (C) 2013  Pieter Kelchtermans (originally licensed unter WTFPL 2.0)

    This program is free software: you can redistribute it and/or modify
    it under the terms of the GNU General Public License as published by
    the Free Software Foundation, either version 3 of the License, or
    (at your option) any later version.

    This program is distributed in the hope that it will be useful,
    but WITHOUT ANY WARRANTY; without even the implied warranty of
    MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
    GNU General Public License for more details.

    You should have received a copy of the GNU General Public License
    along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package scm

import "io"
import "fmt"
import "math"
import "bytes"
import "unsafe"
import "strconv"
import "strings"

var schemeStringEscaper = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\r", "\\r", "\n", "\\n")

const (
	fnv64Offset = uint64(14695981039346656037)
	fnv64Prime  = uint64(1099511628211)
)

// schemeTextWriter keeps the hot recursive serializer monomorphic. It either
// forwards to the caller's bytes.Buffer or consumes bytes directly into FNV-1a.
// Avoiding io.Writer/hash.Hash dispatch matters for the many tiny AST tokens.
type schemeTextWriter struct {
	buffer        *bytes.Buffer
	objects       *SerializationContext
	references    map[ClusterObject]Scmer
	literals      map[Scmer]int64 // envelope-local constructor IDs; same capture namespace as objects
	hash          uint64
	cacheCaptures bool                      // immutable closure bindings, never one-use result buffers
	procedures    map[*lambdaMetadata]int64 // no borrowed Proc headers in heap maps
}

func bufferTextWriter(buffer *bytes.Buffer) *schemeTextWriter {
	return &schemeTextWriter{buffer: buffer}
}

func hashTextWriter() *schemeTextWriter {
	return &schemeTextWriter{hash: fnv64Offset}
}

func (w *schemeTextWriter) Write(value []byte) (int, error) {
	if w.buffer != nil {
		return w.buffer.Write(value)
	}
	hash := w.hash
	for _, b := range value {
		hash = (hash ^ uint64(b)) * fnv64Prime
	}
	w.hash = hash
	return len(value), nil
}

func (w *schemeTextWriter) WriteByte(value byte) error {
	if w.buffer != nil {
		return w.buffer.WriteByte(value)
	}
	w.hash = (w.hash ^ uint64(value)) * fnv64Prime
	return nil
}

func (w *schemeTextWriter) WriteString(value string) (int, error) {
	if w.buffer != nil {
		return w.buffer.WriteString(value)
	}
	hash := w.hash
	for i := 0; i < len(value); i++ {
		hash = (hash ^ uint64(value[i])) * fnv64Prime
	}
	w.hash = hash
	return len(value), nil
}

// Keep numeric tokens in a stack scratch buffer instead of allocating strings.
func (w *schemeTextWriter) writeInt(value int64) {
	var scratch [20]byte
	_, _ = w.Write(strconv.AppendInt(scratch[:0], value, 10))
}

func String(v Scmer) string {
	switch v.GetTag() {
	case tagNil:
		return "nil"
	case tagBool, tagInt, tagFloat, tagDate:
		return v.String()
	case tagString, tagCString, tagBString, tagConcat, tagBSON:
		return v.String()
	case tagSymbol:
		return v.String()
	case tagSpecialForm:
		return v.SpecialFormName()
	case tagSlice:
		slice := v.Slice()
		l := make([]string, len(slice))
		for i, x := range slice {
			l[i] = String(x)
		}
		return "(" + strings.Join(l, " ") + ")"
	case tagVector:
		vec := v.Vector()
		parts := make([]string, len(vec))
		for i, x := range vec {
			parts[i] = fmt.Sprint(x)
		}
		return "#(" + strings.Join(parts, " ") + ")"
	case tagPromise:
		return "[promise]"
	case tagFunc:
		return "[native func]"
	case tagProc:
		// Pretty-print procedures as (lambda ...) expressions without
		// serializing the captured environment to avoid recursion.
		var b bytes.Buffer
		serializeProcShallow(bufferTextWriter(&b), v.Proc().Snapshot(), &Globalenv, NewSymbol("lambda"))
		return b.String()
	case tagJIT:
		var b bytes.Buffer
		serializeProcShallow(bufferTextWriter(&b), v.JIT().Proc, &Globalenv, NewSymbol("lambda"))
		return b.String()
	case tagFastDict:
		fd := v.FastDict()
		if fd == nil {
			return "()"
		}
		l := make([]string, len(fd.Pairs))
		for i, x := range fd.Pairs {
			l[i] = String(x)
		}
		return "(" + strings.Join(l, " ") + ")"
	case tagSourceInfo:
		return String(v.SourceInfo().value)
	case tagAny:
		if si, ok := v.Any().(SourceInfo); ok {
			return String(si.value)
		}
		if idx, ok := v.Any().(NthLocalVar); ok {
			return fmt.Sprintf("(var %d)", idx)
		}
		if _, ok := v.Any().(func(...Scmer) Scmer); ok {
			return "[native func]"
		}
		if _, ok := v.Any().(func(*Env, ...Scmer) Scmer); ok {
			return "[native func]"
		}
		if r, ok := v.Any().(io.Reader); ok {
			var sb strings.Builder
			_, _ = io.Copy(&sb, r)
			return sb.String()
		}
		if s, ok := v.Any().(string); ok {
			return s
		}
		return fmt.Sprint(v.Any())
	default:
		return fmt.Sprintf("<scmer %d>", v.GetTag())
	}
}

// WriteStringValue streams the exact representation returned by String. It is
// used by structural name hashing to avoid building complete AST strings.
func WriteStringValue(w *schemeTextWriter, v Scmer) {
	switch v.GetTag() {
	case tagNil:
		w.WriteString("nil")
	case tagCString, tagBString, tagConcat:
		w.writeCompressedText(v)
	case tagBool, tagString, tagSymbol, tagDate:
		w.WriteString(v.String())
	case tagSpecialForm:
		w.WriteString(v.SpecialFormName())
	case tagBSON:
		if err := writeBSONJSON(w, bsonRawValue(v)); err != nil {
			panic(err)
		}
	case tagInt:
		var buffer [32]byte
		value := strconv.AppendInt(buffer[:0], v.Int(), 10)
		_, _ = w.Write(value)
	case tagFloat:
		var buffer [64]byte
		value := strconv.AppendFloat(buffer[:0], v.Float(), 'g', -1, 64)
		_, _ = w.Write(value)
	case tagSlice:
		w.WriteByte('(')
		for i, item := range v.Slice() {
			if i > 0 {
				w.WriteByte(' ')
			}
			WriteStringValue(w, item)
		}
		w.WriteByte(')')
	case tagVector:
		w.WriteString("#(")
		for i, item := range v.Vector() {
			if i > 0 {
				w.WriteByte(' ')
			}
			w.WriteString(fmt.Sprint(item))
		}
		w.WriteByte(')')
	case tagPromise:
		w.WriteString("[promise]")
	case tagFunc:
		w.WriteString("[native func]")
	case tagProc:
		serializeProcShallow(w, v.Proc().Snapshot(), &Globalenv, NewSymbol("lambda"))
	case tagJIT:
		serializeProcShallow(w, v.JIT().Proc, &Globalenv, NewSymbol("lambda"))
	case tagFastDict:
		w.WriteByte('(')
		if dictionary := v.FastDict(); dictionary != nil {
			for i, item := range dictionary.Pairs {
				if i > 0 {
					w.WriteByte(' ')
				}
				WriteStringValue(w, item)
			}
		}
		w.WriteByte(')')
	case tagSourceInfo:
		WriteStringValue(w, v.SourceInfo().value)
	case tagAny:
		if source, ok := v.Any().(SourceInfo); ok {
			WriteStringValue(w, source.value)
			return
		}
		if index, ok := v.Any().(NthLocalVar); ok {
			w.WriteString("(var ")
			w.WriteString(strconv.FormatInt(int64(index), 10))
			w.WriteByte(')')
			return
		}
		if _, ok := v.Any().(func(...Scmer) Scmer); ok {
			w.WriteString("[native func]")
			return
		}
		if _, ok := v.Any().(func(*Env, ...Scmer) Scmer); ok {
			w.WriteString("[native func]")
			return
		}
		if reader, ok := v.Any().(io.Reader); ok {
			var buffer [4096]byte
			for {
				read, err := reader.Read(buffer[:])
				if read > 0 {
					_, _ = w.Write(buffer[:read])
				}
				if err != nil {
					break
				}
			}
			return
		}
		w.WriteString(fmt.Sprint(v.Any()))
	default:
		w.WriteString("<scmer ")
		w.WriteString(strconv.FormatInt(int64(v.GetTag()), 10))
		w.WriteByte('>')
	}
}

// beginSerializedLiteral uses the existing envelope-local capture namespace.
// A false result means a repeated literal reference is already complete.
// Callers write a fresh constructor and its final ')' only for a true result.
func (b *schemeTextWriter) beginSerializedLiteral(value Scmer) bool {
	if b.objects == nil {
		panic("serialized literal requires a reconstruction context")
	}
	var id int64
	var exists bool
	procedure := lambdaProcedure(value)
	if procedure == nil && value.GetTag() == tagJIT {
		procedure = &value.JIT().Proc
	}
	if procedure != nil {
		// The callable header may be borrowed from a JIT frame. Only its
		// existing heap-owned metadata identity may enter the writer's map.
		identity := procedure.serializationMetadata()
		if b.procedures == nil {
			b.procedures = make(map[*lambdaMetadata]int64)
		}
		id, exists = b.procedures[identity]
		if !exists {
			id = int64(len(b.references) + len(b.literals) + len(b.procedures) + 1)
			b.procedures[identity] = id
		}
	} else {
		if b.literals == nil {
			b.literals = make(map[Scmer]int64)
		}
		id, exists = b.literals[value]
		if !exists {
			id = int64(len(b.references) + len(b.literals) + len(b.procedures) + 1)
			b.literals[value] = id
		}
	}
	b.WriteString("(serialized_value ")
	b.writeInt(id)
	b.WriteByte(' ')
	if exists {
		b.WriteString("nil)")
		return false
	}
	return true
}

func SerializeToString(v Scmer, glob *Env) string {
	var b bytes.Buffer
	SerializeEx(&b, v, glob, glob, nil)
	return b.String()
}

func Serialize(b *bytes.Buffer, v Scmer, glob *Env, objects ...*SerializationContext) {
	writer := bufferTextWriter(b)
	if len(objects) > 0 {
		writer.objects = objects[0]
		if writer.objects != nil {
			var visiting [8]*lambdaContextSnapshot
			writer.objects.prepare(v, true, visiting[:0])
			if writer.objects.Peer == nil && v.GetTag() == tagProc {
				// The procedure decoder prepares the root lambda before it
				// reconstructs captured values. Only nested procedures need
				// serialized_value identity inside this envelope.
				serializeProcShallow(writer, CloseProcedure(v).Proc().Snapshot(), glob, NewSymbol("lambda"))
				return
			}
			if writer.objects.Peer != nil && lambdaProcedure(v) != nil {
				// The enclosing decoder already constructs a root callable once.
				// Only nested captures need an envelope-local alias constructor.
				expression, _, err := writer.objects.cachedValue(v)
				if err != nil {
					panic(err)
				}
				writer.cacheCaptures = true
				serializeEx(writer, expression, glob, glob, nil)
				return
			}
		}
	}
	serializeEx(writer, v, glob, glob, nil)
}

func SerializeEx(b *bytes.Buffer, v Scmer, en *Env, glob *Env, p *Proc) {
	serializeEx(bufferTextWriter(b), v, en, glob, p)
}

func serializeEx(b *schemeTextWriter, v Scmer, en *Env, glob *Env, p *Proc) {
	if en != glob {
		b.WriteString("(begin ")
		for k, v := range en.Vars {
			// if Symbol is defined in a lambda, print the real value
			// filter out redefinition of global functions
			if gv, ok := glob.Vars[k]; !ok || !Equal(gv, v) {
				b.WriteString("(define ")
				b.WriteString(string(k))
				b.WriteString(" ")
				serializeEx(b, v, en.Outer, glob, p)
				b.WriteString(") ")
			}
		}
		serializeEx(b, v, en.Outer, glob, p)
		b.WriteString(")")
		return
	}
	if b.objects != nil && b.objects.Peer != nil && lambdaProcedure(v) != nil {
		identity := lambdaProcedure(v).serializationMetadata()
		if id := b.procedures[identity]; id != 0 {
			serializeEx(b, NewSlice([]Scmer{NewSymbol("serialized_value"), NewInt(id), NewNil()}), glob, glob, nil)
			return
		}
		if expression, ok, err := b.objects.cachedValue(v); err != nil {
			panic(err)
		} else if ok {
			if b.procedures == nil {
				b.procedures = make(map[*lambdaMetadata]int64)
			}
			id := b.procedures[identity]
			if id == 0 {
				id = int64(len(b.literals) + len(b.references) + len(b.procedures) + 1)
				b.procedures[identity] = id
			}
			previous := b.cacheCaptures
			b.cacheCaptures = true
			serializeEx(b, NewSlice([]Scmer{NewSymbol("serialized_value"), NewInt(id), expression}), glob, glob, nil)
			b.cacheCaptures = previous
			return
		}
	}
	if b.objects != nil && v.GetTag() == tagAny {
		if handle, ok := v.Any().(Handle); ok {
			expression, err := b.objects.HandleExpression(handle)
			if err != nil {
				panic(err)
			}
			serializeEx(b, expression, glob, glob, nil)
			return
		}
		if failure, ok := v.Any().(*handleFailure); ok {
			serializeEx(b, NewSlice([]Scmer{NewSymbol("handle_failure"), NewString(failure.message)}), glob, glob, nil)
			return
		}
	}
	// Ordinary scalar serialization performs no registry lookup. Object-backed
	// callables, opaque values and embedding-owned tags use the same interface,
	// including standalone opaque objects with context-free reconstruction.
	// Local diagnostic/cache text keeps native callable/custom-tag spelling.
	// Network reconstruction markers must never change local plan identities.
	if (b.objects != nil && (v.GetTag() == tagFunc || v.GetTag() >= 100)) || v.GetTag() == tagAny {
		if object, ok := ClusterObjectOf(v); ok {
			if b.objects != nil && b.objects.localComputation {
				if callable, ok := object.(ClusterCallableObject); ok {
					if !callable.LocalCallableRecipe() {
						panic("native computation requires a local callable recipe")
					}
				} else if v.IsNativeFunc() {
					panic("native computation requires a local callable recipe")
				}
			}
			expression, exists := b.references[object]
			if !exists {
				var err error
				expression, err = object.Serialize(b.objects)
				if err != nil {
					panic(err)
				}
				if b.references == nil {
					b.references = make(map[ClusterObject]Scmer)
				}
				// Mark object reconstruction explicitly. The decoder MUST construct
				// this capture once before compiling any row callback, even for an
				// empty shard. The envelope-local ID also preserves capture aliases.
				if b.objects != nil {
					expression = NewSlice([]Scmer{NewSymbol("serialized_value"), NewInt(int64(len(b.references) + len(b.literals) + len(b.procedures) + 1)), expression})
				}
				b.references[object] = expression
			}
			if exists && b.objects != nil {
				items := expression.Slice()
				expression = NewSlice([]Scmer{items[0], items[1], NewNil()})
			}
			// Constructor fields are protocol data. In particular a view is already
			// serialized source, which the static offer walker must read literally.
			previous := b.cacheCaptures
			b.cacheCaptures = false
			serializeEx(b, expression, glob, glob, nil)
			b.cacheCaptures = previous
			return
		}
	}

	switch v.GetTag() {
	case tagNil:
		b.WriteString("nil")
	case tagBool:
		if v.Bool() {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case tagInt:
		var buffer [32]byte
		value := strconv.AppendInt(buffer[:0], v.Int(), 10)
		_, _ = b.Write(value)
	case tagDate:
		// Construct native dates before entering any receiving lambda scope.
		// This also keeps fractional payload allocation out of row callbacks.
		if b.objects != nil {
			if b.literals == nil {
				b.literals = make(map[Scmer]int64)
			}
			id, exists := b.literals[v]
			if !exists {
				id = int64(len(b.references) + len(b.literals) + len(b.procedures) + 1)
				b.literals[v] = id
			}
			b.WriteString("(serialized_value ")
			b.writeInt(id)
			b.WriteByte(' ')
			if exists {
				b.WriteString("nil)")
				return
			}
		}
		nanos := v.DateNanosecond()
		if nanos != 0 || v.DateZone() != 0 || b.objects != nil {
			// A new constructor name makes older peers reject subsecond values
			// explicitly; the permanent two-field date marker stays unchanged.
			if nanos != 0 || v.DateZone() != 0 {
				b.WriteString("(date_from_parts ")
			} else {
				b.WriteString("(serialized_date ")
			}
			b.writeInt(v.Int())
			b.WriteByte(' ')
			if nanos != 0 || v.DateZone() != 0 {
				b.WriteString(strconv.Itoa(nanos))
				b.WriteByte(' ')
			}
			b.WriteString(strconv.Itoa(TagDateDecodeZone(auxVal(v.aux))))
			b.WriteByte(')')
		} else {
			b.writeInt(v.Int())
		}
		if b.objects != nil {
			b.WriteByte(')')
		}
	case tagFloat:
		if b.objects != nil && (math.IsInf(v.Float(), 0) || math.IsNaN(v.Float())) {
			b.WriteString("(simplify \"")
			b.WriteString(strconv.FormatFloat(v.Float(), 'g', -1, 64))
			b.WriteString("\")")
			return
		}
		var buffer [64]byte
		value := strconv.AppendFloat(buffer[:0], v.Float(), 'g', -1, 64)
		_, _ = b.Write(value)
		if b.objects != nil && !bytes.ContainsAny(value, ".eE") {
			b.WriteString(".0")
		}
	case tagString, tagCString, tagBString, tagConcat:
		if b.cacheCaptures && b.objects != nil && b.objects.Peer != nil && v.IsString() {
			if expression, ok, err := b.objects.cachedValue(v); err != nil {
				panic(err)
			} else if ok {
				serializeEx(b, expression, glob, glob, nil)
				return
			}
		}
		b.WriteByte('"')
		if v.IsBufferString() {
			serializeBufferString(b, v)
		} else if isCompressedText(v) {
			view, ok := makeOperatorView(v)
			if ok {
				var chunk [768]byte
				for pos := 0; pos < view.n; {
					n := min(len(chunk), view.n-pos)
					view.decodeInto(chunk[:n], pos, false)
					b.WriteString(schemeStringEscaper.Replace(string(chunk[:n])))
					pos += n
				}
			} else {
				b.WriteString(schemeStringEscaper.Replace(v.String()))
			}
		} else {
			b.WriteString(schemeStringEscaper.Replace(v.String()))
		}
		b.WriteByte('"')
	case tagBSON:
		b.WriteString("(json_parse_bson \"")
		b.WriteString(schemeStringEscaper.Replace(v.String()))
		b.WriteString("\")")
	case tagSymbol:
		sym := v.String()
		if strings.ContainsAny(sym, " \"()") {
			b.WriteString("(unquote \"")
			b.WriteString(strings.ReplaceAll(sym, "\"", "\\\""))
			b.WriteString("\")")
		} else {
			b.WriteString(sym)
		}
	case tagSlice:
		slice := lambdaSyntaxOperands(v.Slice())
		if len(slice) > 0 {
			if declaration := DeclarationForValue(slice[0]); declaration != nil && declaration.SerializeCall != nil {
				source, err := declaration.SerializeCall(slice[1:])
				if err != nil {
					panic(err)
				}
				serializeEx(b, source, en, glob, p)
				return
			}
		}
		// A match pattern's regex slot is syntax, not an evaluated operand.
		// Restore its source string so the receiving optimizer compiles it again.
		if len(slice) > 1 && scmerIsSymbol(slice[0], "regex") && slice[1].IsRegex() {
			slice = append([]Scmer(nil), slice...)
			slice[1] = NewString(slice[1].Regex().String())
		}
		if len(slice) == 2 && scmerIsSymbol(slice[0], "quote") && (b.objects != nil || quotedLiteralNeedsConstructor(slice[1])) {
			serializeClusterLiteral(b, slice[1], glob)
			return
		}
		if (len(slice) == 3 || len(slice) == 4) && scmerIsSymbol(slice[0], "lambda") {
			// Numbered locals in a nested lambda belong to its own parameter
			// frame. Using the enclosing Proc renames slot 0 to the wrong name.
			child := Proc{Params: slice[1].WithoutSourceInfo(), Body: slice[2], En: glob}
			if len(slice) == 4 {
				child.NumVars = int(slice[3].Int())
			}
			serializeProcShallow(b, child, glob, slice[0])
			return
		}
		if len(slice) == 3 && scmerIsSymbol(slice[0], "outer") {
			b.WriteByte('(')
			if b.objects != nil && slice[0].WithoutSourceInfo().GetTag() == tagSpecialForm {
				serializeEx(b, slice[0], en, glob, nil)
			} else {
				b.WriteString("outer")
			}
			b.WriteByte(' ')
			serializeEx(b, slice[1], en, glob, nil)
			b.WriteByte(' ')
			serializeEx(b, slice[2], en, glob, nil)
			b.WriteByte(')')
			return
		}
		if len(slice) > 0 && (scmerIsSymbol(slice[0], "list") || b.objects == nil && isList(slice[0])) {
			b.WriteByte('\'')
			slice = slice[1:]
		}
		b.WriteByte('(')
		for i, x := range slice {
			if i != 0 {
				b.WriteByte(' ')
			}
			serializeEx(b, x, en, glob, p)
		}
		b.WriteByte(')')
	case tagVector:
		vec := v.Vector()
		b.WriteString("#(")
		for i, x := range vec {
			if i != 0 {
				b.WriteByte(' ')
			}
			b.WriteString(fmt.Sprint(x))
		}
		b.WriteByte(')')
	case tagPromise:
		b.WriteString("[promise]")
	case tagFunc:
		serializeNativeFunc(b, v.Func(), en, v)
	case tagSpecialForm:
		if declaration := DeclarationForValue(v); declaration != nil {
			if b.objects != nil {
				if b.beginSerializedLiteral(v) {
					b.WriteString(declaration.Name)
					b.WriteByte(')')
				}
				return
			}
			b.WriteString(declaration.Name)
		} else {
			b.WriteString(v.SpecialFormName())
		}
	case tagProc:
		// Serialize compiled procedures as (lambda ...) expressions, but
		// avoid walking the captured environment here to prevent cycles.
		if b.objects != nil {
			if !b.beginSerializedLiteral(v) {
				return
			}
			v = CloseProcedure(v)
		}
		serializeProcShallow(b, v.Proc().Snapshot(), glob, NewSymbol("lambda"))
		if b.objects != nil {
			b.WriteByte(')')
		}
	case tagFastDict:
		if b.cacheCaptures && b.objects != nil && b.objects.Peer != nil {
			if expression, ok, err := b.objects.cachedValue(v); err != nil {
				panic(err)
			} else if ok {
				serializeEx(b, expression, glob, glob, nil)
				return
			}
		}

		if b.objects != nil {
			if b.literals == nil {
				b.literals = make(map[Scmer]int64)
			}
			id, exists := b.literals[v]
			if !exists {
				id = int64(len(b.references) + len(b.literals) + len(b.procedures) + 1)
				b.literals[v] = id
			}
			b.WriteString("(serialized_value ")
			b.writeInt(id)
			b.WriteByte(' ')
			if exists {
				b.WriteString("nil)")
				return
			}
		}
		b.WriteString("(set_assoc '()")
		if fd := v.FastDict(); fd != nil {
			for _, item := range fd.Pairs {
				b.WriteByte(' ')
				serializeClusterLiteral(b, item, glob)
			}
		}
		b.WriteByte(')')
		if b.objects != nil {
			b.WriteByte(')')
		}
	case tagSourceInfo:
		serializeEx(b, v.SourceInfo().value, en, glob, p)
	case tagRegex:
		if b.objects != nil {
			panic("regex value requires its owning operation for serialization")
		}
		b.WriteString(v.Regex().String())
	case tagNthLocalVar:
		idx := v.NthLocalVar()
		if b.objects == nil && p != nil && p.NumVars >= int(idx) && p.Params.GetTag() == tagSlice {
			params := p.Params.Slice()
			if int(idx) < len(params) && params[idx].IsSymbol() {
				b.WriteString(params[idx].String())
				return
			}
		}
		b.WriteString("(var ")
		b.writeInt(int64(idx))
		b.WriteByte(')')
	case tagAny:
		if si, ok := v.Any().(SourceInfo); ok {
			serializeEx(b, si.value, en, glob, p)
			return
		}
		if idx, ok := v.Any().(NthLocalVar); ok {
			if b.objects == nil && p != nil && p.NumVars >= int(idx) && p.Params.GetTag() == tagSlice {
				params := p.Params.Slice()
				if int(idx) < len(params) && params[idx].IsSymbol() {
					b.WriteString(params[idx].String())
					return
				}
			}
			b.WriteString("(var ")
			b.writeInt(int64(idx))
			b.WriteByte(')')
			return
		}
		if sp, ok := v.Any().(*ScmParser); ok {
			b.WriteString("(parser ")
			serializeEx(b, sp.Syntax, glob, glob, p)
			b.WriteByte(' ')
			serializeEx(b, sp.Generator, en, glob, p)
			b.WriteByte(')')
			return
		}
		if f1, ok := v.Any().(func(...Scmer) Scmer); ok {
			serializeNativeFunc(b, f1, en, v)
			return
		}
		if f2, ok := v.Any().(func(*Env, ...Scmer) Scmer); ok {
			serializeNativeFunc(b, f2, en, v)
			return
		}
		if r, ok := v.Any().(io.Reader); ok {
			var sb strings.Builder
			_, _ = io.Copy(&sb, r)
			b.WriteString(sb.String())
			return
		}
		if s, ok := v.Any().(string); ok {
			b.WriteByte('"')
			b.WriteString(schemeStringEscaper.Replace(s))
			b.WriteByte('"')
			return
		}
		if b.objects != nil {
			panic("runtime value has no serialization contract")
		}
		b.WriteString(fmt.Sprint(v.Any()))
	case tagParser:
		sp := v.Parser()
		b.WriteString("(parser ")
		serializeEx(b, sp.Syntax, glob, glob, p)
		b.WriteByte(' ')
		serializeEx(b, sp.Generator, en, glob, p)
		b.WriteByte(')')
	case tagJIT:
		jep := v.JIT()
		procedure := jep.Proc
		if b.objects != nil {
			if !b.beginSerializedLiteral(v) {
				return
			}
			procedure = CloseProcedure(NewProcStruct(procedure)).Proc().Snapshot()
		}
		serializeProcShallow(b, procedure, glob, NewSymbol("lambda"))
		if b.objects != nil {
			b.WriteByte(')')
		}
	default:
		b.WriteString(v.String())
	}
}

func serializeProc(b *schemeTextWriter, v Proc, en *Env, glob *Env, parent *Proc) {
	b.WriteString("(lambda ")
	if v.NumVars > 0 && v.Params.GetTag() == tagNil {
		// TODO: deoptimize numbered lambdas when needed
	}
	serializeEx(b, v.Params, glob, glob, nil)
	b.WriteByte(' ')
	serializeEx(b, v.Body, v.En, glob, &v)
	if v.NumVars > 0 {
		b.WriteByte(' ')
		b.writeInt(int64(v.NumVars))
	}
	b.WriteByte(')')
}

// serializeProcShallow prints a procedure as a (lambda ...) form without
// embedding environment bindings. This avoids recursive printing when the
// closure captures itself or large environments.
func serializeProcShallow(b *schemeTextWriter, v Proc, glob *Env, head Scmer) {
	b.WriteByte('(')
	if b.objects != nil && head.WithoutSourceInfo().GetTag() == tagSpecialForm {
		serializeEx(b, head, glob, glob, nil)
	} else {
		b.WriteString("lambda")
	}
	b.WriteByte(' ')
	serializeEx(b, v.Params, glob, glob, nil)
	b.WriteByte(' ')
	// Print body using global env to avoid emitting (begin ... (define ...))
	serializeEx(b, v.Body, glob, glob, &v)
	if v.NumVars > 0 {
		b.WriteByte(' ')
		b.writeInt(int64(v.NumVars))
	}
	b.WriteByte(')')
}

func serializeNativeFunc(b *schemeTextWriter, fn any, en *Env, value Scmer) {
	switch f := fn.(type) {
	case func(...Scmer) Scmer:
		if proc := JITProcForFunction(f); proc != nil {
			if b.objects != nil && !b.beginSerializedLiteral(value) {
				return
			}
			closed := CloseProcedure(Scmer{(*byte)(unsafe.Pointer(proc)), makeAux(tagProc, 0)})
			serializeProcShallow(b, closed.Proc().Snapshot(), &Globalenv, NewSymbol("lambda"))
			if b.objects != nil {
				b.WriteByte(')')
			}
			return
		}
		if col, rev, ok := LookupCollate(f); ok {
			// Native operator metadata can retain only the raw function. Restore
			// its canonical value so network captures also reconstruct once.
			if b.objects != nil {
				serializeEx(b, Collate(NewString(col), NewBool(rev)), &Globalenv, &Globalenv, nil)
				return
			}
			relation := &collationRelation{name: col, reverse: rev}
			expression, _ := relation.Serialize(b.objects)
			serializeEx(b, expression, &Globalenv, &Globalenv, nil)
			return
		}
	}
	if call, ok := fn.(func(...Scmer) Scmer); ok {
		if declaration := DeclarationForValue(NewFunc(call)); declaration != nil {
			if b.objects != nil {
				if b.beginSerializedLiteral(value) {
					b.WriteString(declaration.Name)
					b.WriteByte(')')
				}
				return
			}
			b.WriteString(declaration.Name)
			return
		}
	}
	if b.objects != nil {
		if b.objects.localComputation {
			panic("native computation requires a local callable recipe")
		}
		call, ok := fn.(func(...Scmer) Scmer)
		if !ok {
			panic("native callable has no serialization contract")
		}
		expression, err := b.objects.HandleExpression(ClosureHandle(executionContextFrom(b.objects.InvocationScope()), call))
		if err != nil {
			panic(err)
		}
		serializeEx(b, NewSlice([]Scmer{NewSymbol("remote_closure"), NewNil(), expression, NewNil()}), &Globalenv, &Globalenv, nil)
		return
	}
	b.WriteString("[unserializable native func]")
}

// PrettyPrint formats a Scmer value as a human-readable, indented string.
// Atoms and expressions whose compact serialization fits within width characters
// are kept on a single line. Longer list expressions are expanded: the head on
// the opening line, each argument on its own indented line, and the closing
// parenthesis on a line by itself. Consecutive lines that contain only closing
// parentheses are merged into a single line at the outermost indent level.
func PrettyPrint(v Scmer, glob *Env, width int) string {
	lines := prettyLines(v, glob, width, 0)
	// merge consecutive closing-paren-only lines
	result := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimLeft(line, "\t")
		if strings.Trim(trimmed, ")") == "" && trimmed != "" {
			// this line is only closing parens; collect following ones
			merged := line
			for i+1 < len(lines) {
				next := lines[i+1]
				nextTrimmed := strings.TrimLeft(next, "\t")
				if strings.Trim(nextTrimmed, ")") == "" && nextTrimmed != "" {
					merged = strings.TrimLeft(merged, "\t") // drop indent of earlier line
					// use indentation of the later (outer) line
					merged = next + strings.TrimLeft(merged, "\t")
					i++
				} else {
					break
				}
			}
			result = append(result, merged)
		} else {
			result = append(result, line)
		}
	}
	return strings.Join(result, "\n")
}

// prettyLines returns the lines (already indented with tabs) for a value.
func prettyLines(v Scmer, glob *Env, width int, indent int) []string {
	compact := SerializeToString(v, glob)
	indentStr := strings.Repeat("\t", indent)
	if len(compact) <= width || v.GetTag() != tagSlice {
		return []string{indentStr + compact}
	}
	slice := v.Slice()
	if len(slice) == 0 {
		return []string{indentStr + "()"}
	}
	headCompact := SerializeToString(slice[0], glob)
	lines := []string{indentStr + "(" + headCompact}
	for _, arg := range slice[1:] {
		lines = append(lines, prettyLines(arg, glob, width, indent+1)...)
	}
	// closing paren: append to last line if it is already a closing-paren-only line,
	// otherwise add a new line at the current indent
	last := lines[len(lines)-1]
	lastTrimmed := strings.TrimLeft(last, "\t")
	if strings.Trim(lastTrimmed, ")") == "" && lastTrimmed != "" {
		lines[len(lines)-1] = last + ")"
	} else {
		lines = append(lines, indentStr+")")
	}
	return lines
}

// Quoted data containing runtime references is reconstructed as data constructors.
// Ordinary quoted source remains inert, including literal cluster_object forms.
func serializeClusterLiteral(b *schemeTextWriter, value Scmer, glob *Env) {
	value = value.WithoutSourceInfo()
	// This is an evaluated data constructor, unlike ordinary local plan text.
	// Preserve literal closure captures and the native tag of whole-second dates.
	if value.IsProc() && b.objects == nil {
		value = CloseProcedure(value)
	}
	if value.IsDate() && b.objects == nil {
		serializeEx(b, NewSlice([]Scmer{NewSymbol("date_from_parts"), NewInt(value.Int()), NewInt(int64(value.DateNanosecond())), NewInt(int64(value.DateZone()))}), glob, glob, nil)
		return
	}
	if b.cacheCaptures && b.objects != nil && b.objects.Peer != nil && (value.IsSlice() || value.IsFastDict() || value.IsString()) {
		if expression, ok, err := b.objects.cachedValue(value); err != nil {
			panic(err)
		} else if ok {
			serializeEx(b, expression, glob, glob, nil)
			return
		}
	}
	if value.IsSlice() || value.IsSymbol() {
		portable := b.objects != nil
		if portable && !b.beginSerializedLiteral(value) {
			return
		}
		if value.IsSlice() {
			b.WriteString("(list")
			for _, item := range value.Slice() {
				b.WriteByte(' ')
				serializeClusterLiteral(b, item, glob)
			}
			b.WriteByte(')')
		} else {
			b.WriteString("(quote ")
			serializeEx(b, value, glob, glob, nil)
			b.WriteByte(')')
		}
		if portable {
			b.WriteByte(')')
		}
		return
	}
	serializeEx(b, value, glob, glob, nil)
}

// Source literals can stay inert in their original quote form. Runtime
// objects (including callable values) instead need their owning constructor;
// putting a printed lambda underneath quote would only recreate syntax data.
func quotedLiteralNeedsConstructor(value Scmer) bool {
	value = value.WithoutSourceInfo()
	if value.IsSlice() {
		for _, item := range value.Slice() {
			if quotedLiteralNeedsConstructor(item) {
				return true
			}
		}
		return false
	}
	// The reader produces symbols for nil, true and false. Only evaluation
	// resolves those spellings to values. Inside quote they would stay symbols.
	return !value.IsInt() && !value.IsFloat() && !value.IsString() && !value.IsSymbol()
}
