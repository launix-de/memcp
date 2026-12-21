/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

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
import "sync"
import "time"
import "bytes"
import "regexp"
import "unsafe"
import "strconv"
import "strings"
import "unicode/utf8"
import "encoding/json"
import "encoding/base64"

// Scmer is a compact tagged value container (16 bytes). !! NEVER CHANGE IT TO MORE THAN THAT, THE STRUCT SIZE IS CRUCIAL FOR PERFORMANCE
type Scmer struct {
	ptr *byte  // must always be a valid pointer; integer and float encoding: data is stored in aux and ptr contains a dummy that identifies the type
	aux uint64 // type tag + extra data (len, etc.)
}

const (
	scmerStructOverhead = uint(16)
	goAllocOverhead     = uint(16)
	sliceLenBits        = 28
	sliceCapBits        = 28
	sliceLenMask        = (uint64(1) << sliceLenBits) - 1
	sliceCapMask        = (uint64(1) << sliceCapBits) - 1
)

// ComputeSize allows Scmer to satisfy storages that expect Sizable.
// It approximates the total memory consumption of the value including
// the inline Scmer representation and any heap allocations the value
// references.
func (s Scmer) ComputeSize() uint {
	return ComputeSize(s)
}

// Type tags (lower 8 bits of aux)
// Software Contract: data will ALWAYS be stored with the correct tag, so a tagAny will never store an integer value or a []Scmer, so e.g. a scm.Proc will never be packed into an interface{} by NewAny but always be stored in NewProc()
const (
	tagNil = iota
	tagString
	tagSymbol
	tagFloat
	tagInt
	tagBool
	tagSlice  // []Scmer; aux packs len (upper 28 bits) + cap (lower 28 bits)
	tagVector // []float64
	tagFunc
	tagFuncEnv
	tagProc
	tagJIT
	tagParser
	tagNthLocalVar
	tagSourceInfo
	tagFastDict
	tagDate
	tagAny
	tagRegex       // *regexp.Regexp
	tagCString     // compressed string; ptr=bytes in StorageString dict, aux=format+nibbleOff+charLen
	tagBString     // binary blob; ptr=raw bytes in StorageString dict, aux=urlSafe(bit47)+unpadded(bit46)+byteLen(bits45-0)
	tagClosure     // lightweight id-carrying closure; ptr=*func(uint32,...Scmer)Scmer, aux=(id<<8)|tagClosure
	tagPromise     // tagPromise Scmer; ptr points to cells[0] of a [2]Scmer backing (auxVal==0 heap, auxVal==1 list-backed)
	tagBSON        // raw BSON value; ptr=payload bytes, aux packs BSON type and payload length
	tagSpecialForm // optimizer-resolved form receiving unevaluated operands and environment
	_              // reserved experimental tag; keep tagConcat at 26
	tagConcat      // ptr=immutable compressed buffer header; aux=56-bit concat entry offset
	// custom tags >= 100
)

// Exported tag constants for type checking in other packages
const (
	TagNil      = tagNil
	TagString   = tagString
	TagSymbol   = tagSymbol
	TagFloat    = tagFloat
	TagInt      = tagInt
	TagBool     = tagBool
	TagSlice    = tagSlice
	TagFastDict = tagFastDict
	TagDate     = tagDate
	TagCString  = tagCString
	TagBString  = tagBString
	TagBSON     = tagBSON
	TagConcat   = tagConcat
)

// CStringDecompress is set by the storage package to materialize a compressed string.
// ptr points into the StorageString dictionary; val is the 48-bit aux value carrying
// format (bits 47-43), nibbleOffset (bit 42), and charLen (bits 41-0).
var CStringDecompress func(ptr *byte, val uint64) string

// CustomStringer maps custom tags to their serialization functions.
// Registered by the storage package at init time. Key = tag ID.
var CustomStringer [256]func(ptr unsafe.Pointer) string

// CustomJSONCodec preserves immutable custom values embedded in persisted
// Scheme procedures. Without a codec, custom values retain the historical
// string fallback used by API responses.
type CustomJSONCodec struct {
	Encode func(ptr unsafe.Pointer) any
	Decode func(value any) unsafe.Pointer
}

var CustomJSONCodecs [256]CustomJSONCodec

// Stable semantic kinds within the existing JSON runtime-value envelope. These
// wire identities are independent of Scmer's in-memory iota tags. Version 1
// distinguishes quoted callable values from inert lambda source arrays.
const (
	jsonRuntimeNativeKind    = 8
	jsonRuntimeProcedureKind = 10
	jsonRuntimeValueVersion  = 1
)

// NewCString creates a lazy compressed-string Scmer.
// ptr points into the StorageString dictionary (must stay alive as long as the Scmer).
// format: storage.StringFormat value (5 bits); nibbleOff: 0 or 1; charLen: original char count.
func NewCString(ptr *byte, format uint8, nibbleOff uint8, charLen int) Scmer {
	val := uint64(format)<<CStringFormatShift | uint64(nibbleOff)<<CStringOffsetShift | uint64(charLen)
	return Scmer{ptr, makeAux(tagCString, val)}
}

// NewBString creates a binary-blob Scmer whose string representation is Base64.
// ptr points to raw bytes in the StorageString dictionary (must stay alive as long as the Scmer).
// byteLen is the number of raw bytes. urlSafe selects the alphabet; unpadded omits trailing equals signs.
func NewBString(ptr *byte, byteLen int, urlSafe, unpadded bool) Scmer {
	var flag uint64
	if urlSafe {
		flag = 1 << 47
	}
	if unpadded {
		flag |= 1 << 46
	}
	return Scmer{ptr, makeAux(tagBString, flag|uint64(byteLen))}
}

var scmerIntSentinel byte
var scmerFloatSentinel byte

// Helpers
func makeAux(tag uint8, val uint64) uint64 {
	return (val << 8) | uint64(tag&0xFF)
}
func auxTag(aux uint64) uint8  { return uint8(aux & 0xFF) }
func auxVal(aux uint64) uint64 { return aux >> 8 }
func makeSliceAux(length, capacity int) uint64 {
	if length < 0 || capacity < 0 || length > capacity {
		panic(fmt.Sprintf("invalid slice header len=%d cap=%d", length, capacity))
	}
	if uint64(length) > sliceLenMask || uint64(capacity) > sliceCapMask {
		panic(fmt.Sprintf("slice too large len=%d cap=%d", length, capacity))
	}
	return (uint64(length) << sliceCapBits) | uint64(capacity)
}
func decodeSliceAux(aux uint64) (int, int) {
	val := auxVal(aux)
	capacity := int(val & sliceCapMask)
	length := int((val >> sliceCapBits) & sliceLenMask)
	return length, capacity
}
func (s Scmer) GetTag() uint8 {
	if s.ptr == &scmerIntSentinel {
		return tagInt
	}
	if s.ptr == &scmerFloatSentinel {
		return tagFloat
	}
	return auxTag(s.aux)
}

// RawWords exposes the underlying 2-word representation for JIT emission.
// word0 is the pointer payload, word1 is the aux payload.
func (s Scmer) RawWords() (word0 uintptr, word1 uint64) {
	return uintptr(unsafe.Pointer(s.ptr)), s.aux
}

//
// Constructors
//

func NewNil() Scmer { return Scmer{nil, makeAux(tagNil, 0)} }

func NewBool(b bool) Scmer {
	if b {
		return Scmer{nil, makeAux(tagBool, 1)}
	}
	return Scmer{nil, makeAux(tagBool, 0)}
}

func NewInt(i int64) Scmer {
	return Scmer{&scmerIntSentinel, uint64(i)}
}

// tagDate bit layout (56-bit val field of aux, after the 8-bit tag):
//
//	bits 55:45  zone_id  (11 bits) — 0 = UTC / no zone
//	bits 44:0   unix     (45 bits, signed 2's complement) — seconds since epoch
//
// Range: ±2^44 seconds ≈ ±557,000 years. Zone IDs 1..2047 index system.timezones.
const (
	tagDateUnixBits = 45
	tagDateZoneBits = 11
	tagDateUnixMask = (uint64(1) << tagDateUnixBits) - 1
	tagDateZoneMask = (uint64(1) << tagDateZoneBits) - 1
)

// TagDateEncodeVal encodes a unix timestamp and zone_id into the 56-bit val for tagDate.
func TagDateEncodeVal(unix int64, zoneID int) uint64 {
	return (uint64(zoneID)&tagDateZoneMask)<<tagDateUnixBits | (uint64(unix) & tagDateUnixMask)
}

// TagDateDecodeUnix extracts the unix timestamp (signed, seconds since epoch) from a tagDate val.
func TagDateDecodeUnix(val uint64) int64 {
	raw := val & tagDateUnixMask
	// sign-extend from bit 44
	return int64(raw<<(64-tagDateUnixBits)) >> (64 - tagDateUnixBits)
}

// TagDateDecodeZone extracts the zone_id from a tagDate val.
func TagDateDecodeZone(val uint64) int {
	return int((val >> tagDateUnixBits) & tagDateZoneMask)
}

func NewDate(unixts int64) Scmer {
	return Scmer{nil, makeAux(tagDate, TagDateEncodeVal(unixts, 0))}
}

// NewDateWithZone creates a tagDate value with an explicit zone_id (1..2047 = index in system.timezones).
func NewDateWithZone(unixts int64, zoneID int) Scmer {
	return Scmer{nil, makeAux(tagDate, TagDateEncodeVal(unixts, zoneID))}
}

// signExtend56 sign-extends a 56-bit two's complement value to int64.
func signExtend56(v uint64) int64 {
	v &= (1 << 56) - 1
	if v&(1<<55) != 0 {
		return int64(v) | (int64(-1) << 56)
	}
	return int64(v)
}

func NewFloat(f float64) Scmer {
	bits := math.Float64bits(f)
	return Scmer{&scmerFloatSentinel, bits}
}

func NewString(s string) Scmer {
	if len(s) == 0 {
		return Scmer{nil, makeAux(tagString, 0)}
	}
	return Scmer{unsafe.StringData(s), makeAux(tagString, uint64(len(s)))}
}

func NewSymbol(sym string) Scmer {
	if len(sym) == 0 {
		return Scmer{nil, makeAux(tagSymbol, 0)}
	}
	return Scmer{unsafe.StringData(sym), makeAux(tagSymbol, uint64(len(sym)))}
}

func NewSlice(slice []Scmer) Scmer {
	if cap(slice) == 0 {
		return Scmer{nil, makeAux(tagSlice, makeSliceAux(0, 0))}
	}
	data := unsafe.SliceData(slice)
	return Scmer{(*byte)(unsafe.Pointer(data)), makeAux(tagSlice, makeSliceAux(len(slice), cap(slice)))}
}

func NewVector(vec []float64) Scmer {
	if len(vec) == 0 {
		return Scmer{nil, makeAux(tagVector, 0)}
	}
	data := unsafe.SliceData(vec)
	return Scmer{(*byte)(unsafe.Pointer(data)), makeAux(tagVector, uint64(len(vec)))}
}

func NewScmParser(fd *ScmParser) Scmer {
	var ptr *byte
	if fd != nil {
		ptr = (*byte)(unsafe.Pointer(fd))
	}
	return Scmer{ptr, makeAux(tagParser, 0)}
}

func NewFastDict(fd *FastDict) Scmer {
	var ptr *byte
	if fd != nil {
		ptr = (*byte)(unsafe.Pointer(fd))
	}
	return Scmer{ptr, makeAux(tagFastDict, 0)}
}

func NewFunc(fn func(...Scmer) Scmer) Scmer {
	ptr := new(func(...Scmer) Scmer)
	*ptr = fn
	return Scmer{(*byte)(unsafe.Pointer(ptr)), makeAux(tagFunc, 0)}
}

type CallableTypeID uint64

var callableTypeMu sync.RWMutex
var callableTypes []*TypeDescriptor

// RegisterCallableType creates a compact handle for a shared callable type.
// Constructors should register once and reuse the returned handle.
func RegisterCallableType(td *TypeDescriptor) CallableTypeID {
	if td == nil {
		return 0
	}
	callableTypeMu.Lock()
	callableTypes = append(callableTypes, td)
	id := CallableTypeID(len(callableTypes))
	callableTypeMu.Unlock()
	return id
}

// NewTypedFunc attaches the callable's full type to a native closure value.
// The compact Scmer stores only a small registry id; descriptors are shared by
// all instances returned from the same constructor.
func NewTypedFunc(fn func(...Scmer) Scmer, id CallableTypeID) Scmer {
	result := NewFunc(fn)
	if id != 0 {
		result.aux = makeAux(tagFunc, uint64(id))
	}
	return result
}

// CallableType returns type metadata attached to a native closure value.
func (s Scmer) CallableType() *TypeDescriptor {
	if s.GetTag() != tagFunc {
		return nil
	}
	id := auxVal(s.aux)
	if id == 0 {
		return nil
	}
	callableTypeMu.RLock()
	if id > uint64(len(callableTypes)) {
		callableTypeMu.RUnlock()
		return nil
	}
	td := callableTypes[id-1]
	callableTypeMu.RUnlock()
	return td
}

// NewClosure creates a zero-allocation-per-row closure Scmer.
// fnptr must be a long-lived pointer (hoisted outside any row loop).
// The id is packed into the upper bits of aux alongside tagClosure.
// On Apply, the fn is called as fn(id, args...).
func NewClosure(fnptr *func(uint32, ...Scmer) Scmer, id uint32) Scmer {
	return Scmer{(*byte)(unsafe.Pointer(fnptr)), makeAux(tagClosure, uint64(id))}
}

func NewFuncEnv(fn func(*Env, ...Scmer) Scmer) Scmer {
	ptr := new(func(*Env, ...Scmer) Scmer)
	*ptr = fn
	return Scmer{(*byte)(unsafe.Pointer(ptr)), makeAux(tagFuncEnv, 0)}
}

func NewProcStruct(p Proc) Scmer {
	cp := p
	return NewProc(&cp)
}

func NewProc(p *Proc) Scmer {
	if p == nil {
		return Scmer{nil, makeAux(tagProc, 0)}
	}
	ptr := new(Proc)
	*ptr = p.Snapshot()
	ptr.lambdaMeta = p.copyLambdaMetadata()
	return wrapOwnedProc(ptr)
}

// wrapOwnedProc takes ownership of a fresh heap header. Shared procedures
// must go through NewProc to snapshot their native code and metadata.
func wrapOwnedProc(ptr *Proc) Scmer {
	return Scmer{(*byte)(unsafe.Pointer(ptr)), makeAux(tagProc, 0)}
}

// NewJIT wraps a JITEntryPoint as a Scmer value.
func NewJIT(jep *JITEntryPoint) Scmer {
	var ptr *byte
	if jep != nil {
		ptr = (*byte)(unsafe.Pointer(jep))
	}
	return Scmer{ptr, makeAux(tagJIT, 0)}
}

func NewNthLocalVar(idx NthLocalVar) Scmer {
	return Scmer{nil, makeAux(tagNthLocalVar, uint64(idx))}
}

func NewSourceInfo(si SourceInfo) Scmer {
	ptr := new(SourceInfo)
	*ptr = si
	ptr.coverage = sourceCoveragePointFor(si.source, si.line, si.col)
	return Scmer{(*byte)(unsafe.Pointer(ptr)), makeAux(tagSourceInfo, 0)}
}

func NewAny(v any) Scmer {
	p := new(any)
	*p = v
	return Scmer{(*byte)(unsafe.Pointer(p)), makeAux(tagAny, 0)}
}

// SpecialForm executes syntax whose operands must not be evaluated eagerly.
type SpecialForm func(code []Scmer, en *Env) Scmer

func NewSpecialForm(fn SpecialForm, dispatch specialFormDispatch) Scmer {
	value := new(SpecialForm)
	*value = fn
	return Scmer{(*byte)(unsafe.Pointer(value)), makeAux(tagSpecialForm, uint64(dispatch))}
}

func NewRegex(re *regexp.Regexp) Scmer {
	var ptr *byte
	if re != nil {
		ptr = (*byte)(unsafe.Pointer(re))
	}
	return Scmer{ptr, makeAux(tagRegex, 0)}
}

func FromAny(v any) Scmer {
	switch vv := v.(type) {
	case Scmer:
		return vv
	case nil:
		return NewNil()
	case bool:
		return NewBool(vv)
	case int:
		return NewInt(int64(vv))
	case int8:
		return NewInt(int64(vv))
	case int16:
		return NewInt(int64(vv))
	case int32:
		return NewInt(int64(vv))
	case int64:
		return NewInt(vv)
	case uint:
		return NewInt(int64(vv))
	case uint8:
		return NewInt(int64(vv))
	case uint16:
		return NewInt(int64(vv))
	case uint32:
		return NewInt(int64(vv))
	case uint64:
		return NewInt(int64(vv))
	case float32:
		return NewFloat(float64(vv))
	case float64:
		return NewFloat(vv)
	case string:
		return NewString(vv)
	case Symbol:
		return NewSymbol(string(vv))
	case []Scmer:
		return NewSlice(vv)
	case []float64:
		return NewVector(vv)
	case func(...Scmer) Scmer:
		return NewFunc(vv)
	case func(*Env, ...Scmer) Scmer:
		return NewFuncEnv(vv)
	case Proc:
		return NewProcStruct(vv)
	case *Proc:
		if vv == nil {
			return NewProc(nil)
		}
		return NewProc(vv)
	case SourceInfo:
		return NewSourceInfo(vv)
	case *SourceInfo:
		if vv == nil {
			return NewNil()
		}
		return NewSourceInfo(*vv)
	case *FastDict:
		return NewFastDict(vv)
	case *ScmParser:
		return NewScmParser(vv)
	case FastDict:
		ptr := new(FastDict)
		*ptr = vv
		return NewFastDict(ptr)
	default:
		return NewAny(v)
	}
}

//
// Custom pointer-like values
//

func NewCustom(tag uint8, ptr unsafe.Pointer) Scmer {
	if tag < 100 {
		panic("custom tags should be >= 100 to avoid conflicts")
	}
	return Scmer{(*byte)(ptr), makeAux(tag, 0)}
}

// NewCustomID creates a pointer-like custom value carrying a compact uint32
// identity. It is intended for query-local handles whose owner pointer is
// stable for the lifetime of the value, such as a storage shard plus record ID.
func NewCustomID(tag uint8, ptr unsafe.Pointer, id uint32) Scmer {
	if tag < 100 {
		panic("custom tags should be >= 100 to avoid conflicts")
	}
	return Scmer{(*byte)(ptr), makeAux(tag, uint64(id))}
}

func (s Scmer) IsCustom(tag uint8) bool {
	if s.ptr == &scmerIntSentinel {
		return tag == tagInt
	}
	if s.ptr == &scmerFloatSentinel {
		return tag == tagFloat
	}
	return auxTag(s.aux) == tag
}

func (s Scmer) Custom(tag uint8) unsafe.Pointer {
	if s.GetTag() != tag {
		panic(fmt.Sprintf("wrong custom tag: expected %d, got %d (value: %s)", tag, s.GetTag(), s.String()))
	}
	return unsafe.Pointer(s.ptr)
}

// CustomID returns the compact identity carried by NewCustomID.
func (s Scmer) CustomID(tag uint8) uint32 {
	if s.GetTag() != tag {
		panic(fmt.Sprintf("wrong custom tag: expected %d, got %d (value: %s)", tag, s.GetTag(), s.String()))
	}
	return uint32(auxVal(s.aux))
}

//
// Accessors with conversion
//

func (s Scmer) IsNil() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagNil
}

func (s Scmer) IsBool() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagBool
}

func (s Scmer) IsInt() bool {
	if s.ptr == &scmerIntSentinel {
		return true
	}
	if s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagInt
}

func (s Scmer) IsFloat() bool {
	if s.ptr == &scmerFloatSentinel {
		return true
	}
	if s.ptr == &scmerIntSentinel {
		return false
	}
	return auxTag(s.aux) == tagFloat
}

func (s Scmer) IsDate() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagDate
}

func (s Scmer) IsString() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	t := auxTag(s.aux)
	return t == tagString || t == tagCString || t == tagBString || t == tagConcat
}

func (s Scmer) IsCString() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagCString
}

func (s Scmer) IsBString() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagBString
}

// IsBSON reports whether s contains a raw BSON value used by SQL JSON.
func (s Scmer) IsBSON() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagBSON
}

func (s Scmer) IsSymbol() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagSymbol
}

func (s Scmer) SymbolEquals(name string) bool {
	switch s.GetTag() {
	case tagSymbol:
		return s.Symbol() == Symbol(name)
	case tagSpecialForm:
		return s.SpecialFormName() == name
	default:
		return false
	}
}

func (s Scmer) IsSlice() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagSlice
}

func (s Scmer) IsVector() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagVector
}

func (s Scmer) IsFastDict() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagFastDict
}

func (s Scmer) IsParser() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagParser
}

func (s Scmer) Bool() bool {
	switch s.GetTag() {
	case tagNil:
		return false
	case tagBool:
		return auxVal(s.aux) != 0
	case tagInt:
		return int64(s.aux) != 0
	case tagFloat:
		return math.Float64frombits(s.aux) != 0.0
	case tagConcat:
		return bufferBool(s)
	case tagString, tagSymbol, tagCString, tagBString:
		str := s.String()
		if str == "" || strings.EqualFold(str, "false") {
			return false
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(str), 64); err == nil {
			return n != 0.0
		}
		return true
	case tagBSON:
		return bsonBool(s)
	case tagSlice:
		return len(s.Slice()) > 0
	case tagVector:
		return len(s.Vector()) > 0
	case tagDate:
		return true
	case tagFastDict:
		fd := s.FastDict()
		return len(fd.Pairs) > 0
	default:
		return true
	}
}

// numericPrefix returns the leading numeric token used by SQL coercions. MySQL
// accepts trailing non-numeric bytes but only accepts an exponent when it has
// at least one digit.
func numericPrefix(value string) string {
	value = strings.TrimLeft(value, " \t\n\r\f\v")
	if value == "" {
		return ""
	}

	i := 0
	if value[i] == '+' || value[i] == '-' {
		i++
	}
	digits := 0
	for i < len(value) && value[i] >= '0' && value[i] <= '9' {
		i++
		digits++
	}
	if i < len(value) && value[i] == '.' {
		i++
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return ""
	}
	if i < len(value) && (value[i] == 'e' || value[i] == 'E') {
		exponent := i
		i++
		if i < len(value) && (value[i] == '+' || value[i] == '-') {
			i++
		}
		exponentDigits := i
		for i < len(value) && value[i] >= '0' && value[i] <= '9' {
			i++
		}
		if i == exponentDigits {
			i = exponent
		}
	}

	return value[:i]
}

func numericPrefixFloat(value string) float64 {
	n, err := strconv.ParseFloat(numericPrefix(value), 64)
	if err != nil {
		return 0
	}
	return n
}

func numericPrefixInt(value string) int64 {
	token := numericPrefix(value)
	if strings.ContainsAny(token, ".eE") {
		return int64(numericPrefixFloat(token))
	}
	n, err := strconv.ParseInt(token, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func numericStringEqualsInt(value string, integer int64) bool {
	token := numericPrefix(value)
	if strings.ContainsAny(token, ".eE") {
		return numericPrefixFloat(token) == float64(integer)
	}
	return numericPrefixInt(token) == integer
}

func (s Scmer) Int() int64 {
	// Integer payloads already contain the complete signed value. Keep this
	// accessor inlineable instead of routing typed index keys through coercion.
	if s.ptr == &scmerIntSentinel {
		return int64(s.aux)
	}
	return s.intCoerce()
}

func (s Scmer) intCoerce() int64 {
	switch s.GetTag() {
	case tagNil:
		return 0
	case tagInt:
		return int64(s.aux)
	case tagFloat:
		return int64(math.Float64frombits(s.aux))
	case tagConcat:
		return bufferInt(s)
	case tagString, tagSymbol, tagCString, tagBString:
		return numericPrefixInt(s.String())
	case tagBSON:
		return bsonInt(s)
	case tagDate:
		return TagDateDecodeUnix(auxVal(s.aux))
	case tagBool:
		if auxVal(s.aux) != 0 {
			return 1
		}
		return 0
	case tagAny:
		return 1
	default:
		return 1
	}
	return 0
}

func (s Scmer) Float() float64 {
	switch s.GetTag() {
	case tagNil:
		return 0.0
	case tagFloat:
		return math.Float64frombits(s.aux)
	case tagInt:
		return float64(int64(s.aux))
	case tagConcat:
		return bufferFloat(s)
	case tagString, tagSymbol, tagCString, tagBString:
		return numericPrefixFloat(s.String())
	case tagBSON:
		return bsonFloat(s)
	case tagDate:
		return float64(TagDateDecodeUnix(auxVal(s.aux))) + float64(s.DateNanosecond())/1000000000
	case tagBool:
		if auxVal(s.aux) != 0 {
			return 1.0
		}
		return 0.0
	default:
		return 1.0
	}
}

// AppendString converts s to its string representation, appending any newly
// allocated bytes to dst (following Go's Append conventions). For types that
// already carry their data as a Go string (tagString, tagSymbol) or that
// return a constant literal (tagBool, tagNil, …), dst is returned unchanged
// and the returned string points directly into the existing backing memory —
// zero allocation. For tagInt and tagFloat the digits are written into dst,
// and the returned string is an unsafe view into those bytes; callers must
// ensure dst outlives all uses of the returned string. For all other types
// the representation may allocate regardless of dst.
//
// Typical usage for zero-alloc comparison of two values:
//
//	var buf [64]byte
//	sa, buf2 := a.AppendString(buf[:0])
//	sb, _    := b.AppendString(buf2)
//	return sa < sb
func (s Scmer) AppendString(dst []byte) (string, []byte) {
	switch s.GetTag() {
	case tagConcat:
		return appendBufferString(dst, s)
	case tagString, tagSymbol:
		return unsafe.String(s.ptr, int(auxVal(s.aux))), dst
	case tagInt:
		start := len(dst)
		dst = strconv.AppendInt(dst, int64(s.aux), 10)
		return unsafe.String(&dst[start], len(dst)-start), dst
	case tagFloat:
		start := len(dst)
		dst = strconv.AppendFloat(dst, math.Float64frombits(s.aux), 'g', -1, 64)
		return unsafe.String(&dst[start], len(dst)-start), dst
	case tagCString:
		if s.IsUUID() {
			start := len(dst)
			dst = append(dst, make([]byte, 36)...)
			writeUUIDText(dst[start:], s)
			return unsafe.String(&dst[start], 36), dst
		}
		if CStringDecompress != nil {
			return CStringDecompress(s.ptr, auxVal(s.aux)), dst
		}
		return "<compressed string>", dst
	case tagBString:
		return bstringEncoding(s).EncodeToString(unsafe.Slice(s.ptr, int(auxVal(s.aux)&bstringLengthMask))), dst
	case tagBSON:
		start := len(dst)
		var err error
		dst, err = appendBSONText(dst, s, false, "")
		if err != nil {
			panic(err)
		}
		return unsafe.String(unsafe.SliceData(dst[start:]), len(dst)-start), dst
	case tagBool:
		if auxVal(s.aux) != 0 {
			return "true", dst
		}
		return "false", dst
	case tagDate:
		return DateToDisplay(s, time.UTC), dst
	case tagNil:
		return "nil", dst
	case tagFunc:
		decl := DeclarationForValue(s)
		if decl != nil {
			return decl.Name, dst
		}
		return "[func]", dst
	case tagFuncEnv:
		return "[func]", dst
	case tagSpecialForm:
		return s.SpecialFormName(), dst
	case tagSlice:
		sl := s.Slice()
		if len(sl) == 0 {
			return "()", dst
		}
		var sb strings.Builder
		sb.WriteString("(")
		for i, el := range sl {
			if i > 0 {
				sb.WriteString(" ")
			}
			el.Write(&sb)
		}
		sb.WriteString(")")
		return sb.String(), dst
	case tagFastDict:
		fd := s.FastDict()
		if fd == nil {
			return "()", dst
		}
		parts := make([]string, len(fd.Pairs))
		for i, el := range fd.Pairs {
			parts[i], _ = el.AppendString(nil)
		}
		return "(" + strings.Join(parts, " ") + ")", dst
	case tagParser:
		return fmt.Sprint(s.Parser()), dst
	case tagSourceInfo:
		return s.SourceInfo().value.AppendString(dst)
	case tagJIT:
		return "[jit lambda]", dst
	default:
		if s.GetTag() == tagAny {
			return fmt.Sprintf("%v", *(*any)(unsafe.Pointer(s.ptr))), dst
		}
		tag := s.GetTag()
		if int(tag) < len(CustomStringer) && CustomStringer[tag] != nil {
			return CustomStringer[tag](unsafe.Pointer(s.ptr)), dst
		}
		return fmt.Sprintf("<custom %d>", s.GetTag()), dst
	}
}

func (s Scmer) String() string {
	str, _ := s.AppendString(nil)
	return str
}

// Stream returns an io.Reader for the value.
// - If the underlying value is already an io.Reader (streams are encoded as Any), it is passed through.
// - BSON is serialized incrementally through the existing writer path.
// - Other values are converted to their string form and returned through a strings.Reader.
func (s Scmer) Stream() io.Reader {
	if s.GetTag() == tagAny {
		if r, ok := s.Any().(io.Reader); ok {
			return r
		}
	}
	if s.IsBSON() {
		reader, writer := io.Pipe()
		go func() {
			err := writeBSONJSON(writer, bsonRawValue(s))
			_ = writer.CloseWithError(err)
		}()
		return reader
	}
	return strings.NewReader(s.String())
}

func (s Scmer) Slice() []Scmer {
	if s.GetTag() != tagSlice {
		panic("not slice")
	}
	ln, cp := decodeSliceAux(s.aux)
	if ln > cp {
		panic(fmt.Sprintf("corrupt slice header len=%d cap=%d", ln, cp))
	}
	if cp == 0 || s.ptr == nil {
		return nil
	}
	base := unsafe.Slice((*Scmer)(unsafe.Pointer(s.ptr)), cp)
	return base[:ln:cp]
}

func (s Scmer) Vector() []float64 {
	if s.GetTag() != tagVector {
		panic("not vector")
	}
	ln := int(auxVal(s.aux))
	if ln == 0 || s.ptr == nil {
		return nil
	}
	return unsafe.Slice((*float64)(unsafe.Pointer(s.ptr)), ln)
}

func (s Scmer) FastDict() *FastDict {
	if s.GetTag() != tagFastDict {
		panic("not fastdict")
	}
	return (*FastDict)(unsafe.Pointer(s.ptr))
}

func (s Scmer) Parser() *ScmParser {
	if s.GetTag() != tagParser {
		panic("not parser")
	}
	return (*ScmParser)(unsafe.Pointer(s.ptr))
}

func (s Scmer) Func() func(...Scmer) Scmer {
	if s.GetTag() != tagFunc {
		panic("not function")
	}
	return *(*func(...Scmer) Scmer)(unsafe.Pointer(s.ptr))
}

func (s Scmer) FuncEnv() func(*Env, ...Scmer) Scmer {
	if s.GetTag() != tagFuncEnv {
		panic("not environment function")
	}
	return *(*func(*Env, ...Scmer) Scmer)(unsafe.Pointer(s.ptr))
}

func (s Scmer) SpecialForm() SpecialForm {
	if s.GetTag() != tagSpecialForm {
		panic("not special form")
	}
	return *(*SpecialForm)(unsafe.Pointer(s.ptr))
}

func (s Scmer) specialFormDispatch() specialFormDispatch {
	if s.GetTag() != tagSpecialForm {
		panic("not special form")
	}
	return specialFormDispatch(auxVal(s.aux))
}

func (s Scmer) SpecialFormName() string {
	if s.GetTag() != tagSpecialForm {
		panic("not special form")
	}
	return specialFormName(s)
}

func (s Scmer) IsProc() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagProc
}

// IsNativeFunc reports whether s is a resolved Go native function (tagFunc or tagFuncEnv).
// After optimization, symbols like "contains?", "<", "equal?" may be replaced with
// their native function values. IsNativeFunc lets callers treat them as pure constants.
func (s Scmer) IsNativeFunc() bool {
	t := s.GetTag()
	return t == tagFunc || t == tagFuncEnv
}

func (s Scmer) Proc() *Proc {
	if s.GetTag() != tagProc {
		panic("not proc")
	}
	return (*Proc)(unsafe.Pointer(s.ptr))
}

// IsJIT reports whether the value is a JIT-compiled function.
func (s Scmer) IsJIT() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagJIT
}

// JIT returns the JITEntryPoint for a JIT-compiled value.
func (s Scmer) JIT() *JITEntryPoint {
	if s.GetTag() != tagJIT {
		panic("not jit")
	}
	return (*JITEntryPoint)(unsafe.Pointer(s.ptr))
}

func (s Scmer) IsNthLocalVar() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagNthLocalVar
}

func (s Scmer) NthLocalVar() NthLocalVar {
	if s.GetTag() != tagNthLocalVar {
		panic("not nth local var")
	}
	return NthLocalVar(auxVal(s.aux))
}

func (s Scmer) IsSourceInfo() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagSourceInfo
}

func (s Scmer) SourceInfo() *SourceInfo {
	if s.GetTag() != tagSourceInfo {
		panic("not source info")
	}
	return (*SourceInfo)(unsafe.Pointer(s.ptr))
}

// WithoutSourceInfo returns the value wrapped by parser source locations.
// Static consumers use it to inspect syntax without marking it as executed.
func (s Scmer) WithoutSourceInfo() Scmer {
	for s.IsSourceInfo() {
		s = s.SourceInfo().value
	}
	return s
}

func (s Scmer) IsRegex() bool {
	if s.ptr == &scmerIntSentinel || s.ptr == &scmerFloatSentinel {
		return false
	}
	return auxTag(s.aux) == tagRegex
}

func (s Scmer) Regex() *regexp.Regexp {
	if s.GetTag() != tagRegex {
		panic("not regexp")
	}
	return (*regexp.Regexp)(unsafe.Pointer(s.ptr))
}

// Symbol returns the Scheme symbol value as Go string.
func (s Scmer) Symbol() Symbol {
	if s.GetTag() != tagSymbol {
		panic("not symbol")
	}
	return Symbol(s.String())
}

// Any unwraps the Scmer into a Go value for legacy code.
func (s Scmer) Any() any {
	switch s.GetTag() {
	case tagNil:
		return nil
	case tagBool:
		return s.Bool()
	case tagInt:
		return s.Int()
	case tagDate:
		return s.Int()
	case tagFloat:
		return s.Float()
	case tagString:
		return s.String()
	case tagSymbol:
		return Symbol(s.String())
	case tagSlice:
		return s.Slice()
	case tagVector:
		return s.Vector()
	case tagFunc:
		return s.Func()
	case tagFuncEnv:
		return s.FuncEnv()
	case tagSpecialForm:
		return s.SpecialForm()
	case tagProc:
		return s.Proc()
	case tagJIT:
		return s.JIT()
	case tagNthLocalVar:
		return s.NthLocalVar()
	case tagSourceInfo:
		return *s.SourceInfo()
	case tagFastDict:
		return s.FastDict()
	case tagParser:
		return s.Parser()
	case tagRegex:
		return s.Regex()
	case tagCString, tagConcat:
		return s.String()
	case tagBString:
		return s.String()
	case tagBSON:
		return bsonAny(s)
	case tagAny:
		return *(*any)(unsafe.Pointer(s.ptr))
	default:
		if s.GetTag() >= 100 {
			return unsafe.Pointer(s.ptr) // custom tags return raw pointer
		}
		panic(fmt.Sprintf("unknown tag %d in Any", s.GetTag()))
	}
}

// Compatibility helpers for legacy code paths.
func ToBool(v Scmer) bool     { return v.Bool() }
func ToInt(v Scmer) int       { return int(v.Int()) }
func ToFloat(v Scmer) float64 { return v.Float() }

// Document, versioned storage, and executable procedure graphs have distinct
// owners. An ordinary document never gains callable/scalar envelope authority.
type scmerJSONPurpose uint8

const (
	jsonDocument scmerJSONPurpose = iota
	jsonPersistent
	jsonProcedure
)

// MarshalJSON preserves the historical public/document representation.
func (s Scmer) MarshalJSON() ([]byte, error) {
	return s.marshalJSON(jsonDocument)
}

// MarshalPersistentJSON preserves native calendar identity in storage codecs.
// Public JSON keeps its existing date-text representation.
func MarshalPersistentJSON(s Scmer) ([]byte, error) { return s.marshalJSON(jsonPersistent) }

func (s Scmer) marshalJSON(purpose scmerJSONPurpose) ([]byte, error) {
	if purpose != jsonPersistent && s.IsBSON() {
		return appendBSONText(nil, s, false, "")
	}
	value, err := s.jsonValue(purpose)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

// PersistentJSONValue prepares a scalar for immediate inclusion in a storage
// frame. The enclosing encoder can then marshal the entire frame in one pass.
func PersistentJSONValue(s Scmer) (any, error) { return s.jsonValue(jsonPersistent) }

func (s Scmer) jsonValue(purpose scmerJSONPurpose) (any, error) {
	persistent := purpose == jsonPersistent
	procedures := purpose != jsonDocument
	// Custom, stable encoding for persistence of SCM values.
	// Reuse the existing JSON walk for procedure syntax as well as data.
	// Only an actual procedure body introduces executable code; ordinary lists
	// and quoted values must never be interpreted as optimized calls.
	type codeContext struct {
		bound   map[Symbol]struct{}
		origin  *Env
		pattern bool
		literal bool // quoted data; actual callable values retain their identity
	}
	var encodeErr error
	var toJSONable func(Scmer, *codeContext) any
	// helper: find name of native func in Globalenv
	toJSONable = func(v Scmer, code *codeContext) any {
		switch v.GetTag() {
		case tagNil:
			return nil
		case tagBool:
			return v.Bool()
		case tagInt:
			return v.Int()
		case tagFloat:
			return v.Float()
		case tagDate:
			if persistent {
				return map[string]any{"scmer_date_v1": []int64{v.Int(), int64(v.DateNanosecond()), int64(v.DateZone())}}
			}
			return DateToDisplay(v, time.UTC)
		case tagString, tagConcat:
			s := v.String()
			if !utf8.ValidString(s) {
				return map[string]any{"bytes": base64.StdEncoding.EncodeToString([]byte(s))}
			}
			return s
		case tagSymbol:
			return map[string]any{"symbol": v.String()}
		case tagSlice:
			list := lambdaSyntaxOperands(v.Slice())
			out := make([]any, len(list))
			if code != nil && !code.literal && len(list) > 0 {
				callee := v.Slice()[0].WithoutSourceInfo()
				portableCall := !callee.IsSymbol()
				if callee.IsSymbol() && !code.pattern {
					if _, local := code.bound[callee.Symbol()]; !local && code.origin != nil {
						if binding := code.origin.FindRead(callee.Symbol()); binding != nil {
							symbol := callee.Symbol()
							callee = binding.Vars[symbol]
							// Only the declared global identity is stable source.
							// An arbitrary lexical alias remains invocation-owned.
							if declaration := DeclarationForValue(callee); binding == &Globalenv && declaration != nil {
								portableCall = declaration.Name == string(symbol)
							}
						}
					}
				}
				head := ""
				if code.pattern {
					head, _ = symbolName(list[0])
				} else if callee.GetTag() == tagSpecialForm {
					head = callee.SpecialFormName()
				}
				if head == "quote" {
					for i, item := range list {
						var child *codeContext
						if i > 0 {
							child = &codeContext{literal: true}
						}
						out[i] = toJSONable(item, child)
					}
					return out
				}
				if code.pattern {
					for i, item := range list {
						// Like the ordinary procedure printer, the pattern owns
						// its compiled regex slot and restores the source string.
						if head == "regex" && i == 1 && item.WithoutSourceInfo().IsRegex() {
							item = NewString(item.WithoutSourceInfo().Regex().String())
						}
						child := code
						if i == 0 || head == "regex" && i == 1 {
							child = nil
						}
						if head == "eval" && i == 1 {
							child = &codeContext{bound: code.bound, origin: code.origin}
						}
						out[i] = toJSONable(item, child)
					}
					return out
				}
				if head == "lambda" && (len(list) == 3 || len(list) == 4) {
					for i, item := range list {
						var child *codeContext
						if i == 2 {
							child = &codeContext{bound: procedureWireBindings(list[1], item, code.bound), origin: code.origin}
						}
						out[i] = toJSONable(item, child)
					}
					return out
				}
				if (head == "match" || head == "match_mut") && len(list) >= 2 {
					out[0], out[1] = toJSONable(list[0], nil), toJSONable(list[1], code)
					i := 2
					for ; i+1 < len(list); i += 2 {
						out[i] = toJSONable(list[i], &codeContext{bound: code.bound, origin: code.origin, pattern: true})
						// The enclosing body scan already owns declarations
						// outside nested lambdas. Clone it; do not rescan each arm.
						bound := procedureWireBindings(NewSlice(nil), NewNil(), code.bound)
						procedurePatternBindings(list[i], bound, nil)
						out[i+1] = toJSONable(list[i+1], &codeContext{bound: bound, origin: code.origin})
					}
					if i < len(list) {
						out[i] = toJSONable(list[i], code)
					}
					return out
				}
				if portableCall && callee.IsNativeFunc() {
					if declaration := DeclarationForValue(callee); declaration != nil && declaration.SerializeCall != nil {
						source, err := declaration.SerializeCall(list[1:])
						if err != nil {
							encodeErr = err
							return nil
						}
						// The declaration's portable source must not resolve to a
						// different callable through the receiving local frame.
						if items, ok := scmerAsSlice(source); ok && len(items) > 0 && items[0].IsSymbol() {
							if _, local := code.bound[items[0].Symbol()]; local {
								encodeErr = fmt.Errorf("optimized call source is shadowed by local %s", items[0].Symbol())
								return nil
							}
						}
						return toJSONable(source, code)
					}
				}
			}
			for i, it := range list {
				out[i] = toJSONable(it, code)
			}
			return out
		case tagFastDict:
			fd := v.FastDict()
			if fd == nil {
				return []any{}
			}
			pairs := fd.ToList()
			out := make([]any, len(pairs))
			for i, it := range pairs {
				var child *codeContext
				if code != nil && code.literal {
					child = code
				}
				out[i] = toJSONable(it, child)
			}
			return out
		case tagParser:
			return map[string]any{"parser": "TODO"}
		case tagVector:
			return v.Vector()
		case tagFunc:
			if code != nil && (code.literal || purpose == jsonProcedure) {
				if proc := JITProcForFunction(v.Func()); proc != nil {
					closed := CloseProcedure(Scmer{(*byte)(unsafe.Pointer(proc)), makeAux(tagProc, 0)})
					return toJSONable(closed, code)
				}
			}
			// Optimizing a constant ORDER BY direction puts the comparator
			// itself into the quoted scan arguments. It has no declaration
			// name. Preserve the factory arguments in procedure JSON only.
			if purpose == jsonProcedure {
				if name, reverse, ok := LookupCollate(v.Func()); ok {
					return map[string]any{"scmer_custom": jsonRuntimeNativeKind,
						"value": []any{2, "collate", name, reverse}}
				}
			}
			// Unknown native functions retain their historical symbolic fallback.
			decl := DeclarationForValue(v)
			if decl != nil {
				if code != nil && (code.literal || purpose == jsonProcedure) {
					canonical, exists := Globalenv.Vars[Symbol(decl.Name)]
					if declarations[decl.Name] != decl || decl.Fn == nil || !exists || !canonical.IsNativeFunc() ||
						FunctionIdentity(canonical.Func()) != FunctionIdentity(v.Func()) {
						encodeErr = fmt.Errorf("quoted native callable %q has no canonical global declaration", decl.Name)
						return nil
					}
					return map[string]any{"scmer_custom": jsonRuntimeNativeKind,
						"value": []any{jsonRuntimeValueVersion, decl.Name}}
				}
				if persistent {
					return map[string]any{"scmer_custom": jsonRuntimeNativeKind, "value": []any{jsonRuntimeValueVersion, decl.Name}}
				}
				return map[string]any{"symbol": decl.Name}
			}
			if persistent {
				encodeErr = fmt.Errorf("unregistered native callable cannot be persisted")
			}
			return map[string]any{"symbol": "?"}
		case tagSpecialForm:
			return map[string]any{"symbol": v.SpecialFormName()}
		case tagFuncEnv:
			if persistent {
				encodeErr = fmt.Errorf("environment native callable cannot be persisted")
			}
			return map[string]any{"symbol": "?"}
		case tagNthLocalVar:
			return map[string]any{"var": int(v.NthLocalVar())}
		case tagProc:
			if code != nil && code.literal {
				v = CloseProcedure(v)
			}
			p := v.Proc()
			var bodyContext *codeContext
			if procedures {
				bodyContext = &codeContext{bound: procedureWireBindings(p.Params, p.Body, nil), origin: p.En}
			}
			arr := make([]any, 0, 4)
			arr = append(arr, map[string]any{"symbol": "lambda"})
			arr = append(arr, toJSONable(p.Params, nil))
			arr = append(arr, toJSONable(p.Body, bodyContext))
			if p.NumVars > 0 {
				arr = append(arr, p.NumVars)
			}
			if persistent || procedures && code != nil {
				return map[string]any{"scmer_custom": jsonRuntimeProcedureKind,
					"value": []any{jsonRuntimeValueVersion, arr}}
			}
			return arr
		case tagSourceInfo:
			return toJSONable(v.SourceInfo().value, code)
		case tagBSON:
			if persistent {
				return persistentBSONValue(v)
			}
			if procedures && code != nil {
				data := TransformFromJSON(bsonAny(v))
				if code.literal {
					return toJSONable(data, code)
				}
				// A receiving parameter may itself be named quote. Construct the
				// data in a real closed procedure, whose global lexical scope is
				// restored by its typed value, rather than invoking that parameter.
				literal := NewProcStruct(Proc{Params: NewSlice(nil), En: &Globalenv,
					Body: NewSlice([]Scmer{NewSymbol("quote"), data})})
				return toJSONable(NewSlice([]Scmer{literal}), code)
			}
			return json.RawMessage(bsonText(v))
		case tagJIT:
			jep := v.JIT()
			p := jep.Proc
			if code != nil && (code.literal || purpose == jsonProcedure) {
				return toJSONable(NewProcStruct(p), code)
			}
			var bodyContext *codeContext
			if procedures {
				bodyContext = &codeContext{bound: procedureWireBindings(p.Params, p.Body, nil), origin: p.En}
			}
			arr := make([]any, 0, 4)
			arr = append(arr, map[string]any{"symbol": "lambda"})
			arr = append(arr, toJSONable(p.Params, nil))
			arr = append(arr, toJSONable(p.Body, bodyContext))
			if p.NumVars > 0 {
				arr = append(arr, p.NumVars)
			}
			if persistent || procedures && code != nil {
				return map[string]any{"scmer_custom": jsonRuntimeProcedureKind, "value": []any{1, arr}}
			}
			return arr
		default:
			tag := v.GetTag()
			if tag == tagAny {
				// Opaque embedding values can reject serialization through Go's
				// existing JSON contract instead of losing their runtime identity
				// in the diagnostic string fallback below.
				if marshaler, ok := v.Any().(json.Marshaler); ok {
					encoded, err := json.Marshal(marshaler)
					if err != nil {
						encodeErr = err
						return nil
					}
					return json.RawMessage(encoded)
				}
			}
			if codec := CustomJSONCodecs[tag]; codec.Encode != nil {
				return map[string]any{"scmer_custom": int(tag), "value": codec.Encode(unsafe.Pointer(v.ptr))}
			}
			// Unknown custom tag -> fall back to string form
			return v.String()
		}
	}
	encoded := toJSONable(s, nil)
	if encodeErr != nil {
		return nil, encodeErr
	}
	return encoded, nil
}

func (s *Scmer) Write(w io.Writer) {
	// Stream a textual representation without intermediate large strings.
	// Mirrors String() formatting but writes directly and recurses for lists.
	if s == nil {
		io.WriteString(w, "nil")
		return
	}
	switch s.GetTag() {
	case tagNil:
		io.WriteString(w, "nil")
	case tagBool:
		if auxVal(s.aux) != 0 {
			io.WriteString(w, "true")
		} else {
			io.WriteString(w, "false")
		}
	case tagInt:
		// Fast path without allocations
		var buf [32]byte
		b := strconv.AppendInt(buf[:0], int64(s.aux), 10)
		w.Write(b)
	case tagFloat:
		var buf [64]byte
		f := math.Float64frombits(s.aux)
		b := strconv.AppendFloat(buf[:0], f, 'g', -1, 64)
		w.Write(b)
	case tagDate:
		io.WriteString(w, DateToDisplay(*s, time.UTC))
	case tagString, tagSymbol:
		io.WriteString(w, s.String())
	case tagBSON:
		if err := writeBSONJSON(w, bsonRawValue(*s)); err != nil {
			panic(err)
		}
	case tagFunc:
		io.WriteString(w, "[func]")
	case tagSpecialForm:
		io.WriteString(w, s.SpecialFormName())
	case tagSlice:
		io.WriteString(w, "(")
		list := s.Slice()
		for i := range list {
			if i > 0 {
				io.WriteString(w, " ")
			}
			list[i].Write(w)
		}
		io.WriteString(w, ")")
	case tagParser:
		io.WriteString(w, "[parser]")
	case tagFastDict:
		io.WriteString(w, "(")
		fd := s.FastDict()
		if fd != nil {
			for i := 0; i < len(fd.Pairs); i++ {
				if i > 0 {
					io.WriteString(w, " ")
				}
				fd.Pairs[i].Write(w)
			}
		}
		io.WriteString(w, ")")
	case tagSourceInfo:
		io.WriteString(w, s.SourceInfo().String())
	default:
		if s.GetTag() == tagAny {
			// Fallback: format underlying Go value using fmt
			fmt.Fprintf(w, "%v", *(*any)(unsafe.Pointer(s.ptr)))
			return
		}
		// Unknown tag: fall back to the string representation
		io.WriteString(w, s.String())
	}
}

// UnmarshalJSON decodes JSON into a Scmer by first decoding into
// interface{} and then transforming to Scmer using TransformFromJSON.
func (s *Scmer) UnmarshalJSON(data []byte) error { return s.unmarshalJSON(data, jsonDocument) }

// UnmarshalPersistentJSON is selected by a versioned storage frame. Public and
// historical JSON never interpret these native scalar envelopes.
func UnmarshalPersistentJSON(data []byte, s *Scmer) error {
	return s.unmarshalJSON(data, jsonPersistent)
}

func persistentBSONValue(value Scmer) any {
	kind, payload := value.BSONRaw()
	return map[string]any{"scmer_bson_v1": []any{kind, base64.StdEncoding.EncodeToString(payload)}}
}

func (s *Scmer) unmarshalJSON(data []byte, purpose scmerJSONPurpose) error {
	persistent := purpose == jsonPersistent
	// Use decoder with UseNumber to preserve ints
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return err
	}
	var from func(any, bool) Scmer
	// fromBody preserves nested lambda syntax. An actual legacy procedure body
	// selects its historical callable-value reader in every JSON purpose; a
	// generic top-level document does not gain that authority.
	// It does NOT pre-compile nested lambda forms into Procs.
	// Used for deserializing Proc bodies so that inner (lambda ...) forms are kept as
	// raw S-expression slices. This preserves the env chain: when the outer Proc fires,
	// inner lambdas are compiled by the evaluator with the correct enclosing env, so
	// symbol lookup (e.g. OLD/NEW) and (outer depth NthLocalVar(N)) resolve correctly.
	var fromBody func(any, bool) Scmer
	fromBody = func(x any, callableValues bool) Scmer {
		switch t := x.(type) {
		case []any:
			// Keep all arrays as raw slices — lambda forms included.
			out := make([]Scmer, len(t))
			for i := range t {
				out[i] = fromBody(t[i], callableValues)
			}
			return NewSlice(out)
		default:
			return from(x, callableValues)
		}
	}
	from = func(x any, callableValues bool) Scmer {
		switch t := x.(type) {
		case nil:
			return NewNil()
		case bool:
			return NewBool(t)
		case json.Number:
			// JSON preserves the spelling of IEEE negative zero. Parsing it
			// as an integer would discard its sign in persisted scalar values.
			if t == "-0" {
				return NewFloat(math.Copysign(0, -1))
			}
			if i, err := t.Int64(); err == nil {
				return NewInt(i)
			}
			if f, err := t.Float64(); err == nil {
				return NewFloat(f)
			}
			return NewString(string(t))
		case float64:
			// Should not happen with UseNumber, but keep for robustness
			return NewFloat(t)
		case string:
			return NewString(t)
		case map[string]any:
			if raw, ok := t["scmer_bson_v1"]; persistent && ok && len(t) == 1 {
				parts, ok := raw.([]any)
				if !ok || len(parts) != 2 {
					panic("invalid persistent BSON envelope")
				}
				kind, ok := parts[0].(json.Number)
				if !ok {
					panic("invalid persistent BSON type")
				}
				code, err := kind.Int64()
				if err != nil || code < 0 || code > 255 {
					panic("invalid persistent BSON type")
				}
				text, ok := parts[1].(string)
				if !ok {
					panic("invalid persistent BSON payload")
				}
				payload, err := base64.StdEncoding.DecodeString(text)
				if err != nil {
					panic("invalid persistent BSON payload")
				}
				return NewBSONRaw(byte(code), payload)
			}
			if raw, ok := t["scmer_date_v1"]; persistent && ok && len(t) == 1 {
				parts, ok := raw.([]any)
				if !ok || len(parts) != 3 {
					panic("invalid persistent date parts")
				}
				var values [3]int64
				for index, part := range parts {
					number, ok := part.(json.Number)
					if !ok {
						panic("invalid persistent date part")
					}
					value, err := number.Int64()
					if err != nil {
						panic("invalid persistent date integer")
					}
					values[index] = value
				}
				return NewDateNanoWithZone(values[0], int(values[1]), int(values[2]))
			}
			if encodedTag, ok := t["scmer_custom"]; ok && len(t) == 2 {
				var tag int64 = -1
				switch value := encodedTag.(type) {
				case json.Number:
					tag, _ = value.Int64()
				case float64:
					tag = int64(value)
				}
				if (persistent || callableValues) && (tag == jsonRuntimeNativeKind || tag == jsonRuntimeProcedureKind) {
					parts, ok := t["value"].([]any)
					// Version 2 describes only the built-in order relation.
					// Never evaluate a factory name supplied by the payload.
					if purpose == jsonProcedure && tag == jsonRuntimeNativeKind && len(parts) == 4 &&
						parts[0] == json.Number("2") && parts[1] == "collate" {
						name, named := parts[2].(string)
						reverse, directed := parts[3].(bool)
						if !named || !directed {
							panic("invalid JSON order relation")
						}
						return Collate(NewString(name), NewBool(reverse))
					}
					if !ok || len(parts) != 2 {
						panic("invalid JSON runtime callable payload")
					}
					version, ok := parts[0].(json.Number)
					if !ok || version != json.Number("1") {
						panic("unsupported JSON runtime callable version")
					}
					if tag == jsonRuntimeNativeKind {
						name, ok := parts[1].(string)
						declaration := declarations[name]
						if !ok || declaration == nil || declaration.Name != name {
							panic("JSON runtime callable requires an existing native declaration")
						}
						if declaration.IsSpecialForm {
							// Syntax is a registered native value, not a source symbol.
							// Restore its fixed dispatch identity without consulting a
							// mutable global or procedure-local binding with that name.
							native := declaration.specialFormValue
							if native.GetTag() != tagSpecialForm || DeclarationForValue(native) != declaration {
								panic("JSON runtime callable requires an existing native declaration")
							}
							return native
						}
						if declaration.Fn == nil {
							panic("JSON runtime callable requires an existing native declaration")
						}
						return NewFunc(declaration.Fn)
					}
					// Reuse the historical procedure reader. Body arrays stay syntax;
					// typed runtime values nested in quoted data restore independently.
					encoded, ok := parts[1].([]any)
					if !ok || len(encoded) < 3 || len(encoded) > 4 {
						panic("invalid JSON runtime procedure payload")
					}
					if len(encoded) == 4 {
						number, valid := encoded[3].(json.Number)
						slots, err := strconv.Atoi(number.String())
						if !valid || err != nil || slots < 0 {
							panic("invalid JSON runtime procedure local count")
						}
					}
					procedure := from(encoded, true)
					if !procedure.IsProc() {
						panic("invalid JSON runtime procedure payload")
					}
					return procedure
				}
				if tag >= 0 && tag < int64(len(CustomJSONCodecs)) {
					codec := CustomJSONCodecs[tag]
					if codec.Decode != nil {
						return NewCustom(uint8(tag), codec.Decode(t["value"]))
					}
				}
			}
			if sym, ok := t["symbol"]; ok {
				if name, ok2 := sym.(string); ok2 {
					return NewSymbol(name)
				}
			}
			// decode NthLocalVar encoded by MarshalJSON
			if idx, ok := t["var"]; ok && len(t) == 1 {
				switch v := idx.(type) {
				case json.Number:
					if i, err := v.Int64(); err == nil {
						return NewNthLocalVar(NthLocalVar(i))
					}
				case float64:
					return NewNthLocalVar(NthLocalVar(int(v)))
				case int64:
					return NewNthLocalVar(NthLocalVar(v))
				case int:
					return NewNthLocalVar(NthLocalVar(v))
				}
			}
			// decode binary strings encoded by MarshalJSON
			if b64, ok := t["bytes"]; ok && len(t) == 1 {
				if str, ok2 := b64.(string); ok2 {
					if raw, err := base64.StdEncoding.DecodeString(str); err == nil {
						return NewString(string(raw))
					}
				}
			}
			// assoc map -> flatten to '("k" v ...)
			pairs := make([]Scmer, 0, len(t)*2)
			for k, v2 := range t {
				pairs = append(pairs, NewString(k), from(v2, callableValues))
			}
			return NewSlice(pairs)
		case []any:
			// check for lambda form: [{"symbol":"lambda"}, params, body, (numVars?)]
			if len(t) >= 3 {
				if head, ok := t[0].(map[string]any); ok {
					if sym, ok2 := head["symbol"]; ok2 {
						if name, ok3 := sym.(string); ok3 && name == "lambda" {
							params := fromBody(t[1], false)
							body := fromBody(t[2], true)
							proc := Proc{Params: params, Body: body, En: &Globalenv}
							if len(t) > 3 {
								switch nv := t[3].(type) {
								case json.Number:
									if i, err := nv.Int64(); err == nil {
										proc.NumVars = int(i)
									}
								case float64:
									proc.NumVars = int(nv)
								case int64:
									proc.NumVars = int(nv)
								case int:
									proc.NumVars = nv
								}
							}
							return NewProcStruct(proc)
						}
					}
				}
			}
			// generic list
			out := make([]Scmer, len(t))
			for i := range t {
				out[i] = from(t[i], callableValues)
			}
			return NewSlice(out)
		default:
			return FromAny(t)
		}
	}
	// Explicit SCM procedure JSON retains its historical strict callable graph
	// reader. Generic Go document JSON enters code only at an actual lambda body.
	*s = from(v, purpose == jsonProcedure)
	return nil
}
