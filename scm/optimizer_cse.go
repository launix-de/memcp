/*
Copyright (C) 2026  Carl-Philip Hänsch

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

import (
	"strconv"
)

type foldableCSEInfo struct {
	hash   uint64
	stable bool
}

type foldableCSECandidate struct {
	expression Scmer
	firstPath  []int
	locations  [][]int
	definition *optimizerSyntaxRewrite
	firstTop   int
	symbol     Symbol
	shared     bool
}

type foldableCSEScanner struct {
	byHash      map[uint64][]*foldableCSECandidate
	candidates  []*foldableCSECandidate
	generations map[Symbol]uint64
	shadowed    map[Symbol]bool
	nextSymbol  uint64
	path        []int
}

func foldableCSETypeIsImmutable(td *TypeDescriptor) bool {
	if td == nil {
		return false
	}
	switch td.Kind {
	case "string", "number", "int", "bool", "nil", "symbol":
		return true
	default:
		return false
	}
}

func (scanner *foldableCSEScanner) scalarInfo(value Scmer) foldableCSEInfo {
	hash := combineStructuralHash(0x510e527fade682d1, uint64(value.GetTag()))
	hash = combineStructuralHash(hash, HashKey(value))
	if symbol, ok := scmerSymbol(value); ok {
		hash = combineStructuralHash(hash, scanner.generations[symbol])
	}
	return foldableCSEInfo{hash: hash, stable: true}
}

func (scanner *foldableCSEScanner) replacementSymbol() Symbol {
	scanner.nextSymbol++
	// NUL cannot occur in a parsed Scheme identifier. It keeps the temporary
	// unobservable even before the normal numbered-local lowering runs.
	return Symbol("\x00foldable_cse_" + strconv.FormatUint(scanner.nextSymbol, 10))
}

// optimizerSyntaxRewrite owns edits by their occurrence path, not by a shared
// slice address. CSE and conditional sinking discover through their existing
// walks, then copy only changed ancestors. Index -1 addresses SourceInfo.value.
// Inert and unchanged syntax stays shared; this is not another analysis pass.
type optimizerSyntaxRewrite struct {
	replacement Scmer
	replace     bool
	children    map[int]*optimizerSyntaxRewrite
	writable    bool
	location    *Scmer
}

// Keep legacy SourceInfo boxes in the representation the existing consumer used.
func optimizerSyntaxSource(value Scmer) (SourceInfo, bool) {
	if value.IsSourceInfo() {
		return *value.SourceInfo(), true
	}
	if value.GetTag() == tagAny {
		if source, ok := value.Any().(SourceInfo); ok {
			return source, true
		}
	}
	return SourceInfo{}, false
}

// Replace the executable payload while retaining every source carrier. This
// walks only the wrapper chain, not the expression tree, and never mutates it.
func optimizerSyntaxReplaceValue(value, replacement Scmer) Scmer {
	source, wrapped := optimizerSyntaxSource(value)
	if !wrapped {
		return replacement
	}
	source.value = optimizerSyntaxReplaceValue(source.value, replacement)
	if value.IsSourceInfo() {
		return NewSourceInfo(source)
	}
	return NewAny(source)
}

func (rewrite *optimizerSyntaxRewrite) record(path []int) *optimizerSyntaxRewrite {
	current := rewrite
	for _, index := range path {
		if current.children == nil {
			current.children = make(map[int]*optimizerSyntaxRewrite)
		}
		child := current.children[index]
		if child == nil {
			child = &optimizerSyntaxRewrite{}
			current.children[index] = child
		}
		current = child
	}
	return current
}

// A writable occurrence is a containing slice element, including any source
// wrapper on that element. SourceInfo.value itself is not a storage location:
// legacy boxed SourceInfo is a value copy, not an addressable interface field.
func (rewrite *optimizerSyntaxRewrite) recordWritable(path []int) *optimizerSyntaxRewrite {
	if len(path) == 0 || path[len(path)-1] < 0 {
		panic("optimizer writable occurrence must name a child element")
	}
	location := rewrite.record(path)
	location.writable = true
	return location
}

func (rewrite *optimizerSyntaxRewrite) apply(value Scmer) Scmer {
	rewrite.applyTo(&value)
	return value
}

func (rewrite *optimizerSyntaxRewrite) applyTo(location *Scmer) {
	if rewrite.replace {
		*location = rewrite.replacement
	} else {
		rewrite.applyChildrenTo(location)
	}
	if rewrite.writable {
		rewrite.location = location
	}
}

func (rewrite *optimizerSyntaxRewrite) applyChildren(value Scmer) Scmer {
	rewrite.applyChildrenTo(&value)
	return value
}

func (rewrite *optimizerSyntaxRewrite) applyChildrenTo(location *Scmer) {
	if len(rewrite.children) == 0 {
		return
	}
	value := *location
	if source, ok := optimizerSyntaxSource(value); ok {
		child := rewrite.children[-1]
		if child == nil || len(rewrite.children) != 1 || child.writable {
			panic("optimizer source occurrence path changed")
		}
		if value.IsSourceInfo() {
			owned := NewSourceInfo(source)
			child.applyTo(&owned.SourceInfo().value)
			*location = owned
		} else {
			child.applyTo(&source.value)
			*location = NewAny(source)
		}
		return
	}
	if !value.IsSlice() {
		panic("optimizer call occurrence path changed")
	}
	owned := append([]Scmer(nil), value.Slice()...)
	for index, child := range rewrite.children {
		if index < 0 || index >= len(owned) {
			panic("optimizer child occurrence path changed")
		}
		child.applyTo(&owned[index])
	}
	*location = NewSlice(owned)
}

func (scanner *foldableCSEScanner) share(expression Scmer, hash uint64, top int, guaranteed bool) {
	for _, candidate := range scanner.byHash[hash] {
		if !astStructuralEqual(candidate.expression, expression) {
			continue
		}
		if !candidate.shared {
			candidate.symbol = scanner.replacementSymbol()
			candidate.locations = append(candidate.locations, candidate.firstPath)
			candidate.shared = true
		}
		candidate.locations = append(candidate.locations, append([]int(nil), scanner.path...))
		return
	}
	if !guaranteed {
		return
	}
	candidate := &foldableCSECandidate{
		expression: expression,
		firstPath:  append([]int(nil), scanner.path...),
		firstTop:   top,
	}
	scanner.byHash[hash] = append(scanner.byHash[hash], candidate)
	scanner.candidates = append(scanner.candidates, candidate)
}

func (scanner *foldableCSEScanner) walkChild(value Scmer, index, top int, guaranteed bool) foldableCSEInfo {
	scanner.path = append(scanner.path, index)
	info := scanner.walk(value, top, guaranteed)
	scanner.path = scanner.path[:len(scanner.path)-1]
	return info
}

func (scanner *foldableCSEScanner) walk(value Scmer, top int, guaranteed bool) foldableCSEInfo {
	if source, wrapped := optimizerSyntaxSource(value); wrapped {
		return scanner.walkChild(source.value, -1, top, guaranteed)
	}
	if !value.IsSlice() {
		switch value.GetTag() {
		case tagNil, tagBool, tagInt, tagFloat, tagDate, tagString, tagSymbol, tagNthLocalVar, tagCString, tagBString, tagConcat:
			return scanner.scalarInfo(value)
		default:
			return foldableCSEInfo{}
		}
	}

	items := value.Slice()
	if len(items) == 0 {
		return foldableCSEInfo{hash: combineStructuralHash(0x1f83d9abfb41bd6b, 0), stable: true}
	}
	head, headOK := scmerSymbol(items[0])
	if headOK {
		switch head {
		case "quote":
			return foldableCSEInfo{hash: hashASTReadonly(value), stable: true}
		case "lambda", "eval", "parser", "outer", "begin", "begin_mut", "!begin":
			return foldableCSEInfo{}
		case "define", "set", "setN":
			if len(items) >= 3 {
				scanner.walkChild(items[2], 2, top, guaranteed)
			}
			return foldableCSEInfo{}
		case "match", "match_mut":
			if len(items) >= 2 {
				scanner.walkChild(items[1], 1, top, guaranteed)
			}
			for i := 3; i < len(items); i += 2 {
				scanner.walkChild(items[i], i, top, false)
			}
			if len(items)%2 == 1 {
				scanner.walkChild(items[len(items)-1], len(items)-1, top, false)
			}
			return foldableCSEInfo{}
		case "if", "and", "or", "coalesce", "coalesceNil":
			if len(items) >= 2 {
				scanner.walkChild(items[1], 1, top, guaranteed)
			}
			for i := 2; i < len(items); i++ {
				scanner.walkChild(items[i], i, top, false)
			}
			return foldableCSEInfo{}
		}
	}

	declaration := DeclarationForValue(items[0])
	if headOK && (scanner.shadowed[head] || scanner.generations[head] > 0) {
		declaration = nil
	}
	if declaration == nil || declaration.IsSpecialForm {
		return foldableCSEInfo{}
	}
	hash := combineStructuralHash(0x5be0cd19137e2179, uint64(len(items)))
	headInfo := scanner.scalarInfo(items[0])
	hash = combineStructuralHash(hash, headInfo.hash)
	stable := declaration.IsFoldable() && !declaration.Type.HasSideEffects
	for i := 1; i < len(items); i++ {
		// A nested candidate in a later argument cannot be lifted in front of
		// arguments that Scheme evaluates before it. The complete outer call may
		// still become a candidate at its own location below.
		info := scanner.walkChild(items[i], i, top, guaranteed && i == 1)
		hash = combineStructuralHash(hash, info.hash)
		parameterIndex := i - 1
		if parameterIndex >= len(declaration.Type.Params) {
			parameterIndex = len(declaration.Type.Params) - 1
		}
		var parameter *TypeDescriptor
		if parameterIndex >= 0 {
			parameter = declaration.Type.Params[parameterIndex]
		}
		stable = stable && info.stable && foldableCSETypeIsImmutable(parameter)
	}
	if stable && foldableCSETypeIsImmutable(declaration.Type.Return) {
		scanner.share(value, hash, top, guaranteed)
		return foldableCSEInfo{hash: hash, stable: true}
	}
	return foldableCSEInfo{}
}

// optimizeBeginFoldableCSE shares deterministic immutable calls within one
// lexical begin. The existing discovery walk is read-only. Replacements copy
// only their occurrence paths; structural comparisons remain hash-bucketed.
func optimizeBeginFoldableCSE(body []Scmer, bodyStart int, ome *optimizerMetainfo) ([]Scmer, int) {
	scanner := foldableCSEScanner{
		byHash:      make(map[uint64][]*foldableCSECandidate),
		generations: make(map[Symbol]uint64),
		shadowed:    make(map[Symbol]bool),
	}
	for symbol := range ome.variableReplacement {
		scanner.shadowed[symbol] = true
	}
	for symbol := range ome.variableTypes {
		scanner.shadowed[symbol] = true
	}
	for top := bodyStart; top < len(body); top++ {
		scanner.path = append(scanner.path[:0], top)
		scanner.walk(body[top], top, true)
		expression := body[top]
		if stripped, ok := scmerStripSourceInfo(expression); ok {
			expression = stripped
		}
		if items, ok := optimizerSyntaxSlice(expression); ok && len(items) >= 3 &&
			(scmerIsSymbol(items[0], "define") || scmerIsSymbol(items[0], "set")) {
			if symbol, ok := scmerSymbol(items[1]); ok {
				scanner.generations[symbol]++
			}
		}
	}

	var rewrites optimizerSyntaxRewrite
	for _, candidate := range scanner.candidates {
		if !candidate.shared {
			continue
		}
		for index, path := range candidate.locations {
			target := rewrites.record(path)
			target.replacement, target.replace = NewSymbol(string(candidate.symbol)), true
			if index == 0 {
				candidate.definition = target
			}
		}
	}
	insertions := make(map[int][]Scmer)
	count := 0
	for _, candidate := range scanner.candidates {
		if !candidate.shared {
			continue
		}
		definition := NewSlice([]Scmer{
			NewSymbol("define"),
			NewSymbol(string(candidate.symbol)),
			candidate.definition.applyChildren(candidate.expression),
		})
		insertions[candidate.firstTop] = append(insertions[candidate.firstTop], definition)
		count++
	}
	if count == 0 {
		return body, 0
	}
	rewritten := make([]Scmer, 0, len(body)+count)
	rewritten = append(rewritten, body[:bodyStart]...)
	for top := bodyStart; top < len(body); top++ {
		rewritten = append(rewritten, insertions[top]...)
		value := body[top]
		if replacement := rewrites.children[top]; replacement != nil {
			value = replacement.apply(value)
		}
		rewritten = append(rewritten, value)
	}
	return rewritten, count
}
