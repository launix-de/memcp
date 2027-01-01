/*
Copyright (C) 2023-2027  Carl-Philip Hänsch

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
package storage

import "bytes"
import "io"
import "math"
import "bufio"
import "encoding/base64"
import "encoding/json"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"
import "unsafe"

// main type for storage: can store any value, is inefficient but does type analysis how to optimize
// The legacy reader is independent of the current versioned scalar writer.
type storageSCMERLegacy struct{ StorageSCMER }

type StorageSCMER struct {
	storageJITFunctions
	values      []scm.Scmer `jit:"immutable-after-finish"`
	minIntScale int8        // power-of-ten exponent of finest granularity
	//   0 = pure ints, -2 = 2 decimal places, 2 = multiples of 100
	//   math.MinInt8 = not representable as scaled int
	hasNativeInt bool // Numeric fallback must preserve native int64 values.
	hasNaN       bool // StorageFloat reserves NaN for NULL.
	hasString    bool
	hasNonString bool // Non-NULL native values must not be encoded as text.
	hasBSON      bool
	// hasComposite marks lists, dictionaries and other non-scalar values.
	// They have no string or numeric encoding and must keep a value storage.
	hasComposite      bool
	hasNativeDate     bool
	hasNonDate        bool
	dateFractionScale int
	longStrings       int
	longSample        *longTextSample
	null              uint  // amount of NULL values (sparse map!)
	numSeq            uint  // sequence statistics
	last1, last2      int64 // sequence statistics

	// enum detection: collect up to enumMaxSymbols distinct values
	enumVals  [enumMaxSymbols]scm.Scmer
	enumFreqs [enumMaxSymbols]uint64
	enumK     uint8 // number of distinct values seen so far (0xFF = abandoned)
}

func (s *StorageSCMER) ComputeSize() uint {
	// ComputeSize(v) includes its Scmer slot; charge spare capacity separately.
	sz := uint(unsafe.Sizeof(*s)) + uint(cap(s.values)-len(s.values))*uint(unsafe.Sizeof(scm.Scmer{}))
	for _, v := range s.values {
		sz += scm.ComputeSize(v)
	}
	return sz
}

func (s *StorageSCMER) String() string {
	return "SCMER"
}

// StorageSCMER binary layout (magic byte 1 consumed by shard loader):
//
//	[count uint64]
//	[values: count × JSON line (terminated by '\n')]
//
// Version history:
//
//	v0 (original, no version byte): layout as above.  This type had no padding
//	byte in v0.1.0. Historically StorageSCMER was not a final storage type;
//	BSON values intentionally remain in it. Format changes still require a NEW
//	magic byte in storages[] (storage.go); keep magic 1 as a legacy reader
//	forever. Current writers use the versioned magic-3 private frame,
//	preserving native values, including date zones and fractional seconds.
//	BSON values use a reserved JSON object envelope inside their existing JSONL
//	line. This adds a representation for the new Scmer tag without changing the
//	legacy framing or the decoding of any previously supported Scmer value.
func (s *StorageSCMER) JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {
	if idx.Lanes != 0 {
		return ctx.EmitGetterLanes(jitGoABI_ddf09b941d92fa75, unsafe.Pointer(s), idx, s.JITValueType())
	}
	/* DO NEVER MANUALLY EDIT THIS SECTION. RUN make jitgen TO UPDATE */
	ctx.TrackPointer(unsafe.Pointer(s))
	thisptr := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(int64(uintptr(unsafe.Pointer(s)))), NoHeapPointer: true}
	var idxInt scm.JITValueDesc
	if idx.Loc == scm.LocImm {
		idxInt = scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(idx.Imm.Int())}
	} else if idx.Loc == scm.LocRegPair {
		ctx.FreeReg(idx.Reg)
		idxInt = scm.JITValueDesc{Loc: scm.LocReg, Type: scm.TagInt, Reg: idx.Reg2}
		ctx.BindReg(idx.Reg2, &idxInt)
	} else {
		idxInt = idx
	}
	var d0 scm.JITValueDesc
	if thisptr.Loc == scm.LocImm {
		fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*StorageSCMER)(nil).values)
		dataPtr := *(*uintptr)(unsafe.Pointer(fieldAddr))
		sliceLen := *(*int)(unsafe.Pointer(fieldAddr + 8))
		sliceCap := *(*int)(unsafe.Pointer(fieldAddr + 16))
		d0 = scm.JITValueDesc{Loc: scm.LocMem, Type: scm.TagSlice, MemPtr: dataPtr, KnownSliceLen: int32(sliceLen), KnownSliceCap: int32(sliceCap), SliceSizeKnown: true, GoArray: true, RelocatablePointer: true, Rooted: true}
	} else {
		r0 := ctx.AllocReg()
		r1 := ctx.AllocRegExcept(r0)
		r2 := ctx.AllocRegExcept(r0, r1)
		off := int32(unsafe.Offsetof((*StorageSCMER)(nil).values))
		ctx.EmitMovRegMem(r0, thisptr.Reg, off)
		ctx.EmitMovRegMem(r1, thisptr.Reg, off+8)
		ctx.EmitMovRegMem(r2, thisptr.Reg, off+16)
		d0 = scm.JITValueDesc{Loc: scm.LocRegTriple, Type: scm.TagSlice, Reg: r0, Reg2: r1, Reg3: r2}
		ctx.BindReg(r0, &d0)
		ctx.BindReg(r1, &d0)
		ctx.BindReg(r2, &d0)
		ctx.BindReg(r0, &d0)
		ctx.BindReg(r1, &d0)
		ctx.BindReg(r2, &d0)
	}
	ctx.EnsureDesc(&idxInt)
	d2 := ctx.EmitSliceElementAddress(&d0, &idxInt, 16)
	ctx.EnsureDesc(&d2)
	r3 := ctx.AllocRegExcept(d2.Reg)
	ctx.EmitMovRegMem(r3, d2.Reg, 8)
	ctx.EmitMovRegMem(d2.Reg, d2.Reg, 0)
	d1 := scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: d2.Reg, Reg2: r3}
	ctx.BindReg(d2.Reg, &d1)
	ctx.BindReg(r3, &d1)
	ctx.FreeDesc(&idxInt)
	if d1.Loc == scm.LocImm {
		if result.Loc == scm.LocAny {
			return d1
		}
	}
	if result.Loc == scm.LocAny {
		result = scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
		ctx.BindReg(result.Reg, &result)
		ctx.BindReg(result.Reg2, &result)
	}
	ctx.EmitMovPairToResult(&d1, &result)
	result.Type = d1.Type
	return result
	return result
}

func (s *StorageSCMER) Serialize(f io.Writer) {
	// Generic catalog cells can carry native callables and quoted procedures
	// as well as dates. Preserve their identity through the current bounded
	// scalar frame; magic1 remains a permanent read-only legacy format.
	buffer := bufio.NewWriter(f)
	(&storageSCMERExact{StorageSCMER: *s}).Serialize(buffer)
	if err := buffer.Flush(); err != nil {
		panic(err)
	}
}
func (s *StorageSCMER) Deserialize(f io.Reader) uint {
	// No version byte: this type had no padding byte in v0.1.0.
	// Count is read directly.  Format changes require a new magic byte.
	var l uint64
	binary.Read(f, binary.LittleEndian, &l)
	s.values = make([]scm.Scmer, l)
	scanner := bufio.NewScanner(f)
	// BSON documents may be substantially larger than Scanner's 64 KiB default.
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for i := uint64(0); i < l; i++ {
		if scanner.Scan() {
			decoder := json.NewDecoder(bytes.NewReader(scanner.Bytes()))
			decoder.UseNumber()
			var v any
			if err := decoder.Decode(&v); err != nil {
				panic(err)
			}
			if envelope, ok := v.(map[string]any); ok && len(envelope) == 3 && envelope["$memcp.scmer"] == "bson-v1" {
				typ := scm.TransformFromJSON(envelope["type"])
				payload, payloadOK := envelope["payload"].(string)
				decoded, err := base64.RawStdEncoding.DecodeString(payload)
				if typ.IsInt() && typ.Int() >= 0 && typ.Int() <= 255 && payloadOK && err == nil {
					s.values[i] = scm.NewBSONRaw(byte(typ.Int()), decoded)
					continue
				}
				panic("invalid BSON envelope in StorageSCMER")
			}
			s.values[i] = scm.TransformFromJSON(v)
		}
	}
	return uint(l)
}

func (s *StorageSCMER) GetCachedReader(hints ColumnReadHints) ColumnReader {
	return s.storageJITFunctions.reader(s)
}

func (s *StorageSCMER) GetValue(i uint32) scm.Scmer {
	return s.values[i]
}

//jitgen:control-flow-stable recid count target/3 stride
func (s *StorageSCMER) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if stride == 1 {
		copy(target[:count], s.values[recid:uint32(recid)+count])
		return
	}
	values := s.values[recid : uint32(recid)+count]
	idx := 0
	for _, v := range values {
		target[idx] = v
		idx += stride
	}
}

//jitgen:control-flow-stable recids/2 target/1 stride
func (s *StorageSCMER) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	values := s.values
	idx := 0
	for _, recid := range recids {
		target[idx] = values[recid]
		idx += stride
	}
}

func (s *StorageSCMER) SetValue(i uint32, v scm.Scmer) {
	s.values[i] = v
}

// storageValueEqual identifies interchangeable dictionary/constant values,
// not values that happen to compare equal after expression coercions. Scalar
// representation equality also preserves large integers, signed zero, NaN
// payloads and date zones. Text may have distinct backing allocations.
func storageValueEqual(a, b scm.Scmer) bool {
	if a == b {
		return true
	}
	if a.IsString() && b.IsString() {
		return a.String() == b.String()
	}
	if a.IsSymbol() && b.IsSymbol() {
		return a.String() == b.String()
	}
	return false
}

func (s *StorageSCMER) scan(i uint32, value scm.Scmer) {
	if !value.IsNil() && !value.IsString() {
		s.hasNonString = true
	}
	if value.IsDate() {
		s.dateFractionScale = nativeDateGCD(s.dateFractionScale, value.DateNanosecond())
	} else if !value.IsNil() {
		s.hasNonDate = true
	}
	// enum detection: track up to enumMaxSymbols distinct values with frequencies
	if s.enumK != 0xFF {
		found := false
		for j := uint8(0); j < s.enumK; j++ {
			if storageValueEqual(s.enumVals[j], value) {
				s.enumFreqs[j]++
				found = true
				break
			}
		}
		if !found {
			if s.enumK < enumMaxSymbols {
				s.enumVals[s.enumK] = value
				s.enumFreqs[s.enumK] = 1
				s.enumK++
			} else {
				s.enumK = 0xFF // abandon enum tracking
			}
		}
	}

	if value.IsNil() {
		s.null++
		return
	}
	if value.IsBSON() {
		s.hasBSON = true
		s.minIntScale = math.MinInt8
		return
	}
	if scm.HasNativeDate(value) {
		s.hasNativeDate = true
		s.minIntScale = math.MinInt8
		return
	}
	if value.IsInt() {
		s.hasNativeInt = true
		v2 := value.Int()
		// scale detection: only if not yet abandoned
		if s.minIntScale > math.MinInt8 {
			exp := trailingZeroPow10(v2)
			if exp < s.minIntScale {
				s.minIntScale = exp
			}
		}
		if v2-s.last1 == s.last1-s.last2 {
			s.numSeq++
		}
		s.last2 = s.last1
		s.last1 = v2
		return
	}
	if value.IsFloat() {
		f := value.Float()
		s.hasNaN = s.hasNaN || math.IsNaN(f)
		// scale detection: only if not yet abandoned
		if s.minIntScale > math.MinInt8 {
			exp := detectFloatScale(f)
			if exp < s.minIntScale {
				s.minIntScale = exp
			}
		}
		// sequence statistics for integer-valued floats
		if v, exact := exactFloatInt64(f); exact {
			if v-s.last1 == s.last1-s.last2 {
				s.numSeq++
			}
			s.last2 = s.last1
			s.last1 = v
		}
		return
	}
	// non-numeric → no integer scaling possible
	s.minIntScale = math.MinInt8
	// Boolean values require a tag-preserving codec, just like other
	// non-numeric values; StorageFloat would replace them with 0 or 1.
	if !value.IsString() {
		s.hasComposite = true
	}
	if value.IsString() {
		s.hasString = true
		text := value.String()
		if len(text) > maxInlineBlobBytes {
			s.longStrings++
			// Low-cardinality columns already deduplicate whole blob values.
			// Start the cross-document probe only after enum analysis has seen
			// enough distinct values; identical documents need no sample copies.
			if len(text) <= blobSampleValueLimit && s.enumK == 0xFF && !s.hasBSON {
				if s.longSample == nil {
					s.longSample = new(longTextSample)
				}
				s.longSample.offer(text)
			}
		}
	}
}
func (s *StorageSCMER) prepare() {
	s.hasNativeInt, s.hasNaN = false, false
	s.minIntScale = math.MaxInt8 // neutral, gets driven down by scan
	s.hasString, s.hasNonString = false, false
	s.hasBSON = false
	s.hasComposite = false
	s.hasNativeDate = false
	s.hasNonDate = false
	s.dateFractionScale = 0
	s.enumK = 0
	s.longStrings = 0
	s.longSample = nil
}
func (s *StorageSCMER) init(i uint32) {
	// allocate
	s.values = make([]scm.Scmer, i)
}
func (s *StorageSCMER) build(i uint32, value scm.Scmer) {
	// store
	s.values[i] = value
}
func (s *StorageSCMER) finish() {
	s.longSample = nil
	// No valid row can call a compiled getter in an empty immutable domain.
	if len(s.values) == 0 {
		return
	}
	s.storageJITFunctions.finish(s)
}

// soley to StorageSCMER
func (s *StorageSCMER) proposeCompression(i uint32) ColumnStorage {
	// An empty column has no values to compress. Keep its scalar frame instead
	// of constructing and JIT-compiling a bit-packed decoder for an empty domain.
	if i == 0 {
		return nil
	}
	if s.hasNativeDate {
		if !s.hasNonDate {
			return &storageSCMERExact{nativeDates: newNativeDateColumn(s.dateFractionScale)}
		}
		return nil
	}
	if s.hasBSON {
		return nil
	}
	// Text encodings stringify their inputs. A mixed column's existing native
	// values are not interchangeable with their printed forms: SQL equality,
	// booleans and exact scalar persistence can observe the difference. Keep
	// the existing exact scalar writer instead of also selecting lossy legacy
	// sparse/enum envelopes for this heterogeneous domain.
	if s.hasString && s.hasNonString {
		return nil
	}
	// const: all values identical — store only the single value (beats everything incl. sparse)
	if s.enumK == 1 && s.longStrings <= 2 {
		c := new(StorageConst)
		c.value = s.enumVals[0]
		return c
	}
	if s.null*100 > uint(i)*13 {
		// sparse payoff against bitcompressed is at ~13%
		if s.longStrings > 2 {
			b := new(OverlayBlob)
			b.Base = new(StorageSparse)
			b.inlineLimit = s.longSample.inlineLimit()
			return b
		}
		return new(StorageSparse)
	}
	// enum detection: if <=8 distinct values and not abandoned, propose StorageEnum
	// but only when the distribution is skewed enough to beat PFOR's ceil(log2(k)) bits/element
	// Skip when longStrings > 2: OverlayBlob is more appropriate for blob-sized values
	if s.enumK != 0xFF && s.enumK >= 2 && i > 0 && s.longStrings <= 2 {
		// compute Shannon entropy in bits
		n := float64(i)
		entropy := 0.0
		for j := uint8(0); j < s.enumK; j++ {
			if s.enumFreqs[j] > 0 {
				p := float64(s.enumFreqs[j]) / n
				entropy -= p * math.Log2(p)
			}
		}
		// PFOR cost: ceil(log2(k)) bits/element
		pforBits := math.Ceil(math.Log2(float64(s.enumK)))
		// only propose rANS when entropy is significantly below PFOR
		if entropy < pforBits*0.8 {
			return new(StorageEnum)
		}
	}
	if s.hasComposite {
		if s.null*2 > uint(i) {
			return new(StorageSparse)
		}
		return nil
	}
	if s.hasString {
		if s.longStrings > 2 {
			b := new(OverlayBlob)
			b.Base = new(StorageString)
			b.inlineLimit = s.longSample.inlineLimit()
			return b
		}
		return new(StorageString)
	}
	// scalable numerics (replaces onlyInt and onlyFloat)
	if s.minIntScale > math.MinInt8 {
		if s.minIntScale == 0 || s.minIntScale == math.MaxInt8 {
			// pure integers (MaxInt8 = all values were 0 or no non-NULL numerics)
			if i > 5 && 2*(uint(i)-s.numSeq) < uint(i) {
				return new(StorageSeq)
			}
			return new(StorageInt)
		}
		// scaled integers: multiples of 10^n or decimal places
		return &StorageDecimal{scaleExp: s.minIntScale}
	}
	// arbitrary floats (minIntScale == MinInt8 && !hasString)
	if !s.hasString {
		if s.hasNativeInt || s.hasNaN {
			return nil // Keep original generic values; never narrow to float/NULL.
		}
		return new(StorageFloat)
	}
	if s.null*2 > uint(i) {
		// sparse payoff against StorageSCMER is at 2.1
		return new(StorageSparse)
	}
	// don't propose another pass
	return nil
}

func (s *StorageSCMER) DistinctCount() uint { return uint(len(s.values)) }

const storageExactScalarVersion = 4

// storageSCMERExact preserves historical native scalar values. Magic 1 keeps
// its independent permanent reader and never interprets private envelopes;
// rebuilds and new scalar values use the current magic-3 writer.
// Version 1 is the historical length-framed private JSON payload. Version 2
// adds an encoding byte: 1 retains that JSON payload, 2 stores native dates
// as three bit-packed integer columns. Version 3 adds encoding 3: upper-zone
// biased seconds and scaled nanoseconds, each in a bounded integer frame.
// Packed dates keep version 3/encoding 3. Generic values use version 4/encoding 4:
// each bounded record has a kind byte (0 = historical persistent JSON, 1 =
// exact IEEE-754 binary64). All prior versions/encodings remain read-only.
type storageSCMERExact struct {
	StorageSCMER
	// Decoded packed columns stay compressed; generic v1/JSON values use values.
	nativeDates *nativeDateColumn
}

func (s *storageSCMERExact) Serialize(f io.Writer) {
	if s.nativeDates != nil {
		s.nativeDates.serialize(f)
		return
	}
	if s.serializeNativeDates(f) {
		return
	}
	// Magic 3 v4/encoding 4: count, then kind + length + payload for each
	// scalar. Actual Float values preserve their tag and all IEEE bits; other
	// values keep the historical private JSON contract. This direct-scalar
	// format does not add float envelopes to public or nested JSON values.
	if err := binary.Write(f, binary.LittleEndian, [3]byte{3, storageExactScalarVersion, 4}); err != nil {
		panic(err)
	}
	if err := binary.Write(f, binary.LittleEndian, uint64(len(s.values))); err != nil {
		panic(err)
	}
	for i := 0; i < len(s.values); i++ {
		value := s.values[i]
		var v []byte
		var err error
		kind := byte(0)
		if value.IsFloat() {
			kind = 1
			v = binary.LittleEndian.AppendUint64(nil, math.Float64bits(value.Float()))
		} else if value.IsBSON() {
			typ, payload := value.BSONRaw()
			v, err = json.Marshal(map[string]any{
				"$memcp.scmer": "bson-v1",
				"type":         typ,
				"payload":      base64.RawStdEncoding.EncodeToString(payload),
			})
		} else {
			v, err = scm.MarshalPersistentJSON(value)
		}
		if err != nil {
			panic(err)
		}
		if err := binary.Write(f, binary.LittleEndian, kind); err != nil {
			panic(err)
		}
		if err := binary.Write(f, binary.LittleEndian, uint64(len(v))); err != nil {
			panic(err)
		}
		if count, err := f.Write(v); err != nil {
			panic(err)
		} else if count != len(v) {
			panic(io.ErrShortWrite)
		}
	}
}
func (s *storageSCMERExact) Deserialize(f io.Reader) uint {
	s.nativeDates = nil
	s.values = nil
	s.storageJITFunctions = storageJITFunctions{}
	var version [1]byte
	readStorageBytes(f, version[:])
	if version[0] == 4 {
		var encoding [1]byte
		readStorageBytes(f, encoding[:])
		if encoding[0] != 4 {
			panic("unknown version-4 scalar column encoding")
		}
		return s.deserializeScalarRecords(f)
	}
	if version[0] == 1 {
		return s.deserializeExactJSON(f)
	}
	if version[0] != 2 && version[0] != 3 {
		panic("unknown generic scalar column version")
	}
	var encoding [1]byte
	readStorageBytes(f, encoding[:])
	switch encoding[0] {
	case 1:
		return s.deserializeExactJSON(f)
	case 2:
		return s.deserializeNativeDates(f)
	case 3:
		if version[0] != 3 {
			panic("packed date components require exact scalar version 3")
		}
		return s.deserializePackedNativeDates(f)
	default:
		panic("unknown exact scalar column encoding")
	}
}

// Permanent version-1 payload; version 2 retains it under encoding 1.
func (s *storageSCMERExact) deserializeExactJSON(f io.Reader) uint {
	var count uint64
	if err := binary.Read(f, binary.LittleEndian, &count); err != nil {
		panic(err)
	}
	if count > uint64(^uint32(0)) {
		panic("scalar column count exceeds row identifier domain")
	}
	s.values = make([]scm.Scmer, 0, min(count, 1024))
	for index := uint64(0); index < count; index++ {
		var length uint64
		if err := binary.Read(f, binary.LittleEndian, &length); err != nil {
			panic(err)
		}
		if length > uint64(int(^uint(0)>>1)) {
			panic("scalar column record exceeds addressable memory")
		}
		payload := make([]byte, int(length))
		if _, err := io.ReadFull(f, payload); err != nil {
			panic(err)
		}
		s.values = append(s.values, decodePersistentColumnValue(payload))
	}
	return uint(count)
}

func decodePersistentColumnValue(line []byte) scm.Scmer {
	if !json.Valid(line) {
		panic("invalid persistent scalar column JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		panic(err)
	}
	// This opaque envelope is shared with the permanent magic-1 BSON writer.
	if envelope, ok := decoded.(map[string]any); ok && len(envelope) == 3 && envelope["$memcp.scmer"] == "bson-v1" {
		kind := scm.TransformFromJSON(envelope["type"])
		payload, ok := envelope["payload"].(string)
		data, err := base64.RawStdEncoding.DecodeString(payload)
		if !kind.IsInt() || kind.Int() < 0 || kind.Int() > 255 || !ok || err != nil {
			panic("invalid BSON envelope in scalar column")
		}
		return scm.NewBSONRaw(byte(kind.Int()), data)
	}
	var value scm.Scmer
	if err := scm.UnmarshalPersistentJSON(line, &value); err != nil {
		panic(err)
	}
	return value
}

// BEGIN jitgen prepared Go ABI entries
var jitGoABI_ddf09b941d92fa75 uint64

func init() {
	jitGoABI_ddf09b941d92fa75 = scm.GoFuncAddr((*StorageSCMER).GetValue)
}
