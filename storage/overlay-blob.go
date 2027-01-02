/*
Copyright (C) 2024-2027  Carl-Philip Hänsch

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

import "io"
import "fmt"
import "sync"
import "time"
import "unsafe"
import "reflect"
import "strings"
import "compress/gzip"
import "crypto/sha256"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"

type OverlayBlob struct {
	storageJITFunctions
	// every overlay has a base
	Base ColumnStorage
	// values: used during build() for dedup, and for legacy inline data
	values map[[32]byte]string
	size   uint
	schema *database       // reference to owning database
	refs   map[string]bool // hex-hashes referenced in this build()
	legacy bool            // v0/ASCII-49 base encoding; preserved until the next rebuild
	ram    *blobRAMCache   // generation-local; its mutex protects decoded contents and admission
	// Private build decisions: never serialized or retained by published readers.
	inlineLimit      int
	extraInline      []uint64
	extraInlineBytes int
}

// Keep ordinary text values in the columnar string storage. Small text values
// are cheap to scan in place, while externalizing them turns every
// substring scan into hundreds of thousands of small file reads and gzip
// initializations. Strong shared text can raise this private build threshold
// using a bounded sample. Larger/unrelated values remain external blobs.
const maxInlineBlobBytes = 2 * 1024

func (s *OverlayBlob) ComputeSize() uint {
	size := uint(unsafe.Sizeof(*s)) + s.size
	if s.ram != nil {
		size += s.ram.ComputeSize()
	}
	if s.Base != nil {
		size += s.Base.ComputeSize()
	}
	return size
}

func (s *OverlayBlob) String() string {
	return fmt.Sprintf("overlay[blob]+%s", s.Base.String())
}

// overlayBlobVersion is the current binary format version for OverlayBlob.
// Increment this constant and add a new deserializeBlobV* helper whenever the
// layout after the magic byte changes.  Never delete old helpers.
const overlayBlobVersion = 1

// OverlayBlob binary layout (magic byte 31 consumed by shard loader):
//
//	[version uint8]      ← first byte read by Deserialize
//	[pad 6 bytes]        ← alignment padding
//	[size uint64]        ← number of inline blobs (0 when stored externally)
//	[base storage]       ← magic byte + full serialized base column
//
// Version history:
//
//	1 (current): references are "!b" + 32 hash bytes; literals beginning with
//	             "!" are escaped with another "!". The tags cannot collide.
//	0: references were "!" + 32 hash bytes, ambiguous with escaped literals
//	   when the hash begins with "!". The version byte was previously the first byte
//	             of a 7-byte ASCII dummy "1234567" (byte value '1'=49).
//	             Legacy: version byte '1'=49 → treat as v0 (inline blobs still possible).
func (s *OverlayBlob) JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {
	if idx.Lanes != 0 {
		return ctx.EmitGetterLanes(jitGoABI_3dc609e9bf58c0e7, unsafe.Pointer(s), idx, s.JITValueType())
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
		fieldAddr := uintptr(thisptr.Imm.Int()) + unsafe.Offsetof((*OverlayBlob)(nil).Base)
		r0 := ctx.AllocReg()
		r1 := ctx.AllocRegExcept(r0)
		ctx.EmitMovRegMem64(r0, fieldAddr)
		ctx.EmitMovRegMem64(r1, fieldAddr+8)
		d0 = scm.JITValueDesc{Loc: scm.LocRegPair, Reg: r0, Reg2: r1}
		ctx.BindReg(r0, &d0)
		ctx.BindReg(r1, &d0)
	} else {
		off := int32(unsafe.Offsetof((*OverlayBlob)(nil).Base))
		r2 := ctx.AllocReg()
		r3 := ctx.AllocRegExcept(r2)
		ctx.EmitMovRegMem(r2, thisptr.Reg, off)
		ctx.EmitMovRegMem(r3, thisptr.Reg, off+8)
		d0 = scm.JITValueDesc{Loc: scm.LocRegPair, Reg: r2, Reg2: r3}
		ctx.BindReg(r2, &d0)
		ctx.BindReg(r3, &d0)
	}
	ctx.EnsureDesc(&d0)
	ctx.EnsureDesc(&idxInt)
	d1 := ctx.EmitGoCallScalar(jitGoABI_4fc08be5b47f7f1b, []scm.JITValueDesc{d0, idxInt}, 2)
	ctx.FreeDesc(&idxInt)
	if thisptr.Loc == scm.LocRegPair || thisptr.Loc == scm.LocStackPair || thisptr.Loc == scm.LocRegTriple || thisptr.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	d1 = scm.JITPrepareScmerGoArg(ctx, d1)
	ctx.SyncDesc(&thisptr)
	ctx.SyncDesc(&d1)
	d2 := ctx.EmitGoCallScalar(jitGoABI_eba6891b3e8216ca, []scm.JITValueDesc{thisptr, d1}, 2)
	d2.NoHeapPointer = false
	ctx.BindReg(d2.Reg, &d2)
	ctx.BindReg(d2.Reg2, &d2)
	ctx.FreeDesc(&d1)
	if d2.Loc == scm.LocImm {
		if result.Loc == scm.LocAny {
			return d2
		}
	}
	if result.Loc == scm.LocAny {
		result = scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
		ctx.BindReg(result.Reg, &result)
		ctx.BindReg(result.Reg2, &result)
	}
	ctx.EmitMovPairToResult(&d2, &result)
	result.Type = d2.Type
	return result
	return result
}

func (s *OverlayBlob) Serialize(f io.Writer) {
	binary.Write(f, binary.LittleEndian, uint8(31)) // 31 = OverlayBlob
	version := uint8(overlayBlobVersion)
	if s.legacy {
		version = 0
	} // Never relabel a legacy base as the new encoding.
	binary.Write(f, binary.LittleEndian, version)
	var pad [6]byte
	f.Write(pad[:]) // remaining alignment padding (was "234567")
	binary.Write(f, binary.LittleEndian, uint64(len(s.values)))
	// Detached/in-memory columns and legacy inline payloads must survive a
	// serialize/reload before SetSchema migrates them to external storage.
	for hash, compressed := range s.values {
		f.Write(hash[:])
		binary.Write(f, binary.LittleEndian, uint64(len(compressed)))
		io.WriteString(f, compressed)
	}
	s.Base.Serialize(f) // serialize base
}

func (s *OverlayBlob) Deserialize(f io.Reader) uint {
	var version uint8
	binary.Read(f, binary.LittleEndian, &version)
	var pad [6]byte
	readStorageBytes(f, pad[:])
	switch version {
	case 0, '1': // '1'=49: legacy pre-versioning dummy byte; treat as v0
		s.legacy = true
		return s.deserializeBlobV0(f)
	case 1:
		s.legacy = false
		return s.deserializeBlobV1(f)
	default:
		panic(fmt.Sprintf("OverlayBlob: unknown version %d", version))
	}
}

// v1 changes the base string tags, not the enclosing binary layout.
func (s *OverlayBlob) deserializeBlobV1(f io.Reader) uint {
	return s.deserializeBlobV0(f)
}

func (s *OverlayBlob) deserializeBlobV0(f io.Reader) uint {
	var size uint64
	binary.Read(f, binary.LittleEndian, &size) // read size
	s.values = make(map[[32]byte]string)
	s.resetBlobRAM()

	if size > 0 {
		// LEGACY: read inline blobs (migration in SetPersistence)
		for i := uint64(0); i < size; i++ {
			var key [32]byte
			readStorageBytes(f, key[:])
			var l uint64
			binary.Read(f, binary.LittleEndian, &l)
			value := make([]byte, l)
			readStorageBytes(f, value)
			s.size += uint(l)
			s.values[key] = string(value)
		}
	}
	var basetype uint8
	readStorageBytes(f, unsafe.Slice(&basetype, 1))
	s.Base = reflect.New(storages[basetype]).Interface().(ColumnStorage)
	l := s.Base.Deserialize(f) // read base
	return l
}

// SetSchema sets the owning database and migrates legacy inline blobs.
func (s *OverlayBlob) SetSchema(db *database) {
	s.schema = db
	s.resetBlobRAM() // source changed; never reuse a detached representation
	s.refs = make(map[string]bool)
	for hash, data := range s.values {
		hexHash := fmt.Sprintf("%x", hash[:])
		db.IncrBlobRefcount(hexHash)
		writeBlobContents(db.persistence, hexHash, data)
		s.refs[hexHash] = true
	}
	s.values = nil
	s.size = 0
}

var gzipReaderPool sync.Pool

func gunzipReader(compressed io.Reader) (scm.Scmer, bool) {
	var b strings.Builder
	reader, _ := gzipReaderPool.Get().(*gzip.Reader)
	var err error
	if reader == nil {
		reader, err = gzip.NewReader(compressed)
	} else {
		err = reader.Reset(compressed)
	}
	if err == io.EOF {
		return scm.NewNil(), false
	}
	if err != nil {
		panic(err)
	}
	_, copyErr := io.Copy(&b, reader)
	closeErr := reader.Close()
	gzipReaderPool.Put(reader)
	if copyErr != nil {
		panic(copyErr)
	}
	if closeErr != nil {
		panic(closeErr)
	}
	return scm.NewString(b.String()), true
}

func gunzipValue(gzipped string) scm.Scmer {
	value, ok := gunzipReader(strings.NewReader(gzipped))
	if !ok {
		panic("empty gzip value")
	}
	return value
}

func (s *OverlayBlob) GetCachedReader(hints ColumnReadHints) ColumnReader {
	if s.Base != nil {
		base := s.Base.GetCachedReader(hints)
		if _, leased := base.(interface{ release() }); leased {
			return &overlayBlobReader{overlay: s, base: base}
		}
	}
	return s.storageJITFunctions.reader(s)
}

// Hints apply to the inline dictionary; blob markers retain their ordinary
// resolution and cache ownership. A prepared reader never strips the overlay.
type overlayBlobReader struct {
	overlay *OverlayBlob
	base    ColumnReader
}

func (r *overlayBlobReader) release() { ReleaseColumnReader(r.base) }
func (r *overlayBlobReader) JITBatchValueType() uint8 {
	if reader, ok := r.base.(interface{ JITBatchValueType() uint8 }); ok {
		if reader.JITBatchValueType() == scm.TagString {
			// Plain batch strings stay plain through escape/blob resolution.
			return scm.TagString
		}
	}
	if reader, ok := r.base.(interface{ JITValueType() uint8 }); ok && reader.JITValueType() == scm.TagString {
		return scm.TagString
	}
	return scm.JITTypeUnknown
}
func (r *overlayBlobReader) GetValue(row uint32) scm.Scmer {
	return r.overlay.resolveBlob(r.base.GetValue(row))
}
func (r *overlayBlobReader) GetValueRange(row, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	r.base.GetValueRange(row, count, target, stride)
	r.overlay.resolveBlobBatch(target, int(count), stride)
}
func (r *overlayBlobReader) GetValueMulti(rows []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	r.base.GetValueMulti(rows, target, stride)
	r.overlay.resolveBlobBatch(target, len(rows), stride)
}

func (s *OverlayBlob) GetValue(i uint32) scm.Scmer {
	return s.resolveBlob(s.Base.GetValue(i))
}

// GetValueRange and GetValueMulti bulk-fetch the base storage (one call
// instead of n GetValue calls) and then resolve the blob-escape encoding for
// each result in place.
//
//jitgen:control-flow-stable recid count target/1 stride
func (s *OverlayBlob) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	s.Base.GetValueRange(recid, count, target, stride)
	s.resolveBlobBatch(target, int(count), stride)
}

//jitgen:control-flow-stable recids/2 target/1 stride
func (s *OverlayBlob) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	s.Base.GetValueMulti(recids, target, stride)
	s.resolveBlobBatch(target, len(recids), stride)
}

// blobReference recognizes references without fetching payloads. For v0, a
// 33-byte "!!..." is ambiguous: it can also be an escaped 32-byte literal.
// Manifest discovery must conservatively retain that candidate hash.
func (s *OverlayBlob) blobReference(raw string) (hash [32]byte, reference, ambiguous bool) {
	if s.legacy {
		if len(raw) == 33 && raw[0] == '!' {
			copy(hash[:], raw[1:])
			return hash, true, raw[1] == '!'
		}
	} else if len(raw) == 34 && raw[:2] == "!b" {
		copy(hash[:], raw[2:])
		return hash, true, false
	}
	return hash, false, false
}

func (s *OverlayBlob) readBlob(hash [32]byte) (scm.Scmer, bool) {
	if s.schema != nil && s.schema.persistence != nil {
		reader := s.schema.persistence.ReadBlob(fmt.Sprintf("%x", hash))
		defer reader.Close()
		if failure, failed := reader.(ErrorReader); failed {
			if !failure.Missing() {
				panic(failure)
			}
		} else {
			value, ok := gunzipReader(reader)
			if !ok {
				panic(fmt.Sprintf("OverlayBlob: empty blob %x", hash))
			}
			return value, true
		}
	}
	if compressed, found := s.values[hash]; found {
		return gunzipValue(compressed), true
	}
	return scm.NewNil(), false
}

// Legacy ambiguous values prefer a present, content-verified blob. Without
// that evidence they retain the old escaped-literal interpretation. An actual
// literal identical to a present blob reference cannot be distinguished in v0;
// only a rebuild from an authoritative source can resolve that case.
func (s *OverlayBlob) resolveBlob(v scm.Scmer) scm.Scmer {
	if v.IsBufferString() {
		value, inline := s.resolveInlineBuffer(v)
		if inline {
			return value
		}
		v = value
	}
	if !v.IsString() || v.String() == "" || v.String()[0] != '!' {
		return v
	}
	var values [1]scm.Scmer
	values[0] = v
	s.resolveBlobBatch(values[:], 1, 1)
	return values[0]
}

// The base column is already fetched. Inline-only batches retain the old path;
// external payloads synchronize once per batch, including scalar point reads.
func (s *OverlayBlob) resolveBlobBatch(values []scm.Scmer, count, stride int) {
	// Only compressed handles need a block decoder. In particular, scalar
	// blob probes must not clear 64 KiB for an ordinary reference. Preparation
	// keeps the scratch stack-owned and amortizes it across the complete batch.
	for i := 0; i < count; i++ {
		if values[i*stride].IsBufferString() {
			var scratch scm.TextScratch
			s.resolveBlobBatchPrepared(values, count, stride, &scratch)
			return
		}
	}
	s.resolveBlobBatchPrepared(values, count, stride, nil)
}

func (s *OverlayBlob) resolveBlobBatchPrepared(values []scm.Scmer, count, stride int, scratch *scm.TextScratch) {
	var cursor scm.TextCursor
	for i := 0; i < count; i++ {
		v := values[i*stride]
		if !v.IsString() {
			continue
		}
		if v.IsBufferString() {
			value, inline := s.inlineBufferValue(v, &cursor, scratch)
			values[i*stride] = value
			if inline {
				continue
			}
			v = value
		}
		raw := v.String()
		if raw == "" || raw[0] != '!' {
			continue
		}
		_, reference, ambiguous := s.blobReference(raw)
		if reference && !ambiguous && s.ram != nil && GlobalCache.opChan != nil && !GlobalCache.stopped.Load() {
			// Bound cold-reader admission buffers and publication delay.
			for i < count {
				n := min(256, count-i)
				s.resolveBlobRAMBatch(values[i*stride:], n, stride, scratch)
				i += n
			}
			return
		}
		values[i*stride] = s.resolveBlobUncached(v)
	}
}

func (s *OverlayBlob) resolveBlobRAMBatch(values []scm.Scmer, count, stride int, scratch *scm.TextScratch) {
	c := s.ram
	c.mu.Lock()
	before := c.size()
	// Publish even on panic: successfully decoded earlier values still own RAM.
	defer c.endBatch(before)
	limit := int64(-1) // lazy budget snapshot, only when a batch actually misses
	c.lastUsed.Store(time.Now().UnixNano())
	var cursor scm.TextCursor
	for i := 0; i < count; i++ {
		v := values[i*stride]
		if v.IsBufferString() {
			value, inline := s.inlineBufferValue(v, &cursor, scratch)
			values[i*stride] = value
			if inline {
				continue
			}
			v = value
		}
		if v.IsString() {
			hash, reference, ambiguous := s.blobReference(v.String())
			if reference && !ambiguous {
				values[i*stride] = c.read(s, hash, &limit)
				continue
			}
		}
		values[i*stride] = s.resolveBlobUncached(v)
	}
}

func (s *OverlayBlob) resolveBlobUncached(v scm.Scmer) scm.Scmer {
	if !v.IsString() {
		return v
	}
	if v.IsBufferString() {
		value, inline := s.resolveInlineBuffer(v)
		if inline {
			return value
		}
		v = value
	}
	raw := v.String()
	if raw == "" || raw[0] != '!' {
		return v
	}
	hash, reference, ambiguous := s.blobReference(raw)
	if reference {
		if value, found := s.readBlob(hash); found {
			if ambiguous && sha256.Sum256([]byte(value.String())) != hash {
				panic(fmt.Sprintf("OverlayBlob: legacy blob checksum mismatch %x", hash))
			}
			return value
		}
		if !ambiguous {
			panic(fmt.Sprintf("OverlayBlob: missing blob %x", hash))
		}
	}
	if len(raw) > 1 && raw[1] == '!' {
		return scm.NewString(raw[1:])
	}
	panic("OverlayBlob: malformed reference encoding")
}

// Scalar literal blocks need neither decompression nor 64KiB zeroing.
// Compressed blocks keep the existing private invocation-owned workspace.
func (s *OverlayBlob) resolveInlineBuffer(v scm.Scmer) (scm.Scmer, bool) {
	var cursor scm.TextCursor
	if !scm.BufferStringRequiresScratch(v) {
		return s.inlineBufferValue(v, &cursor, nil)
	}
	var scratch scm.TextScratch
	return s.inlineBufferValue(v, &cursor, &scratch)
}

func (s *OverlayBlob) inlineBufferValue(v scm.Scmer, cursor *scm.TextCursor, scratch *scm.TextScratch) (scm.Scmer, bool) {
	var prefix [2]byte
	cursor.Reset(v)
	n := cursor.Read(prefix[:], scratch)
	if n == 0 || prefix[0] != '!' {
		return v, true
	}
	if n == 2 && prefix[1] == '!' && (!s.legacy || scm.BufferStringLength(v) != 33) {
		return scm.BufferSlice(v, 1, scm.BufferStringLength(v)), true
	}
	// The resolver expects a Go string. Single spans borrow immutable pool
	// bytes; fragmented references allocate once and survive cursor reuse.
	return scm.NewString(v.String()), false
}

func (s *OverlayBlob) prepare() {
	// set up scan
	s.extraInline = nil
	s.extraInlineBytes = 0
	s.Base.prepare()
}

func (s *OverlayBlob) scanInline(row uint32, text string) bool {
	if len(text) <= maxInlineBlobBytes {
		return true
	}
	if len(text) > s.inlineLimit || len(text) > blobExtraInlineBudget-s.extraInlineBytes {
		return false
	}
	word := int(row / 64)
	for len(s.extraInline) <= word {
		s.extraInline = append(s.extraInline, 0)
	}
	s.extraInline[word] |= uint64(1) << (row % 64)
	s.extraInlineBytes += len(text)
	return true
}

func (s *OverlayBlob) buildInline(row uint32, text string) bool {
	return len(text) <= maxInlineBlobBytes || int(row/64) < len(s.extraInline) && s.extraInline[row/64]&(uint64(1)<<(row%64)) != 0
}

func (s *OverlayBlob) scan(i uint32, value scm.Scmer) {
	if value.IsString() {
		vs := value.String()
		if !s.scanInline(i, vs) {
			h := sha256.New()
			io.WriteString(h, vs)
			s.Base.scan(i, scm.NewString("!b"+string(h.Sum(nil))))
		} else {
			if vs != "" && vs[0] == '!' {
				s.Base.scan(i, scm.NewString("!"+vs))
			} else {
				s.Base.scan(i, value)
			}
		}
		return
	}
	s.Base.scan(i, value)
}
func (s *OverlayBlob) init(i uint32) {
	s.legacy = false
	s.values = make(map[[32]byte]string)
	s.resetBlobRAM()
	s.size = 0
	s.refs = make(map[string]bool)
	s.Base.init(i)
}
func (s *OverlayBlob) build(i uint32, value scm.Scmer) {
	// TODO: for rebuild/repartition, allow passing raw gzipped blob data
	// through without decompressing+recompressing. When the source column
	// is also an OverlayBlob we could copy the hash reference and the
	// compressed blob file directly, avoiding the gzip round-trip entirely.
	if value.IsString() {
		vs := value.String()
		if !s.buildInline(i, vs) {
			h := sha256.New()
			io.WriteString(h, vs)
			hashsum := h.Sum(nil)
			hashKey := *(*[32]byte)(unsafe.Pointer(&hashsum[0]))
			s.Base.build(i, scm.NewString("!b"+string(hashsum)))

			// deduplicate: only compress+write if not already seen
			if _, exists := s.values[hashKey]; !exists {
				var b strings.Builder
				z := gzip.NewWriter(&b)
				_, _ = io.Copy(z, strings.NewReader(vs))
				z.Close()
				gzipped := b.String()
				s.size += uint(len(gzipped))
				s.values[hashKey] = gzipped

				// write-through to persistence (refcount first, then file)
				if s.schema != nil && s.schema.persistence != nil {
					hexHash := fmt.Sprintf("%x", hashKey[:])
					if !s.refs[hexHash] {
						s.schema.IncrBlobRefcount(hexHash)
						s.refs[hexHash] = true
					}
					writeBlobContents(s.schema.persistence, hexHash, gzipped)
				}
			}
		} else {
			if vs != "" && vs[0] == '!' {
				s.Base.build(i, scm.NewString("!"+vs))
			} else {
				s.Base.build(i, value)
			}
		}
		return
	}
	s.Base.build(i, value)
}
func (s *OverlayBlob) finish() {
	if s.schema != nil {
		s.values = nil
		s.size = 0
	}
	s.extraInline = nil
	s.extraInlineBytes = 0
	s.inlineLimit = 0
	s.Base.finish()
	s.storageJITFunctions.finish(s)
}

// appendBlobReferences adds the content-addressed objects owned by this column
// generation. References are generation metadata: cleanup may delete a blob
// only after every active generation supplied this proof.
func (s *OverlayBlob) appendBlobReferences(dst map[string]struct{}, count uint32) {
	if len(s.refs) > 0 {
		for hash := range s.refs {
			dst[hash] = struct{}{}
		}
		return
	}
	for i := uint32(0); i < count; i++ {
		value := s.Base.GetValue(i)
		if !value.IsString() {
			continue
		}
		raw := value.String()
		if hash, reference, _ := s.blobReference(raw); reference {
			dst[fmt.Sprintf("%x", hash)] = struct{}{}
		}
	}
}
func (s *OverlayBlob) proposeCompression(i uint32) ColumnStorage {
	// dont't propose another pass
	return nil
}

// ReleaseBlobs decrements RC for all blob hashes referenced by this OverlayBlob.
func (s *OverlayBlob) ReleaseBlobs(count uint) {
	if s.schema == nil {
		return
	}

	// Case 1: refs from build() available
	if s.refs != nil && len(s.refs) > 0 {
		for hexHash := range s.refs {
			s.schema.DecrBlobRefcount(hexHash)
		}
		s.refs = nil
		return
	}

	// A legacy ambiguous value is sufficient evidence to retain a blob, but
	// not to decrement ownership: a colliding literal could otherwise delete
	// another column's last reference. Generation-based clean reclaims such
	// blobs after all possible owning generations have been retired.
	seen := make(map[[32]byte]bool)
	for i := uint32(0); i < uint32(count); i++ {
		value := s.Base.GetValue(i)
		if !value.IsString() {
			continue
		}
		hash, reference, ambiguous := s.blobReference(value.String())
		if reference && !ambiguous && !seen[hash] {
			seen[hash] = true
			s.schema.DecrBlobRefcount(fmt.Sprintf("%x", hash))
		}
	}
}

func (s *OverlayBlob) DistinctCount() uint { return s.Base.DistinctCount() }

// BEGIN jitgen prepared Go ABI entries
var jitGoABI_3dc609e9bf58c0e7 uint64
var jitGoABI_4fc08be5b47f7f1b uint64
var jitGoABI_eba6891b3e8216ca uint64

func init() {
	jitGoABI_3dc609e9bf58c0e7 = scm.GoFuncAddr((*OverlayBlob).GetValue)
	jitGoABI_4fc08be5b47f7f1b = scm.GoFuncAddr(func(receiver ColumnStorage, arg0 uint32) scm.Scmer { return receiver.GetValue(arg0) })
	jitGoABI_eba6891b3e8216ca = scm.GoFuncAddr((*OverlayBlob).resolveBlob)
}
