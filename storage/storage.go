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

import "io"
import "fmt"
import "sort"
import "sync"
import "time"
import "slices"
import "unsafe"
import "context"
import "strconv"
import "reflect"
import "strings"
import "math"
import "math/rand"
import "sync/atomic"
import "unicode/utf8"
import "encoding/json"
import "github.com/carli2/hybridsort"
import units "github.com/docker/go-units"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/go-mysqlstack/sqldb"

// ColumnReader provides sequential-access-optimized reads. Returned by
// ColumnStorage.GetCachedReader(ReadCompressed). Must not be shared between goroutines.
//
// GetValueMulti and GetValueRange are bulk counterparts to GetValue that
// amortize per-call overhead (interface dispatch, binary search, shared
// decode state) across many rows in one call:
//
//   - GetValueMulti(recids, target, stride) gathers values at arbitrary,
//     caller-supplied row ids (e.g. an index-probe batch or a sort
//     permutation). Implementations should detect runs of ascending recids
//     and take a sequential fast path where their underlying encoding
//     benefits from it (rANS chunk decode, run-length sequences, sparse
//     merge), falling back to per-element lookup only for genuine jumps.
//   - GetValueRange(recid, count, target, stride) reads count consecutive
//     rows starting at recid. Implementations should use this to skip
//     repeated binary search / bit-position division entirely.
//
// Both write results into target starting at target[0], target[stride],
// target[2*stride], ... so a caller building an interleaved multi-column
// row buffer can pass stride=rowWidth and a per-column offset slice
// (target[colOffset:]). stride<=0 is treated as 1.
type ColumnReader interface {
	GetValue(uint32) scm.Scmer
	GetValueMulti(recids []uint32, target []scm.Scmer, stride int)
	GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int)
}

// ColumnReadHints describe operator demand, not a storage or SQL type. Hints
// are resolved once during preparation; row and comparison loops do not change
// shared cache state. ReadAuto borrows an existing decoded dictionary within a
// statement, but never causes a full decode. ReadCompressed deliberately avoids
// it (e.g. bigram walks). ReadDecoded amortizes decoding over repeated compares.
type ColumnReadHints uint8

const (
	ReadAuto ColumnReadHints = iota
	ReadCompressed
	ReadDecoded
)

// readOperatorOwned records an existing synchronous operator's responsibility
// to release its prepared reader. It permits decoded-cache reuse without a
// statement owner; the representation hint remains the low bits above.
const readOperatorOwned ColumnReadHints = 4

// ReleaseColumnReader releases an optional prepared-reader lease. Readers
// bound to a statement are released by endQuery. Other consumers must defer
// this helper and stop using both the reader and its borrowed values first.
func ReleaseColumnReader(reader ColumnReader) {
	if leased, ok := reader.(interface{ release() }); ok {
		leased.release()
	}
}

func releaseColumnReaders(readers []ColumnReader) {
	for _, reader := range readers {
		ReleaseColumnReader(reader)
	}
}

type ColumnReaderFunc func(uint32) scm.Scmer

func (f ColumnReaderFunc) GetValue(idx uint32) scm.Scmer {
	return f(idx)
}

func (f ColumnReaderFunc) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	idx := 0
	for _, recid := range recids {
		target[idx] = f(recid)
		idx += stride
	}
}

func (f ColumnReaderFunc) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	idx := 0
	for k := uint32(0); k < count; k++ {
		target[idx] = f(recid + k)
		idx += stride
	}
}

// TxColumnReaderProvider optionally exposes a transaction-bound reader.
// Storages that do not depend on tx/session context can ignore it and rely on
// the legacy GetCachedReader path. The boolean records an already-held shard
// lock and must propagate when binding computed-column dependencies.
type TxColumnReaderProvider interface {
	GetCachedReaderTx(*TxContext, bool, ColumnReadHints, nativeTableInput) ColumnReader
}

func scmerToTxContext(v scm.Scmer) *TxContext {
	if v.IsNil() {
		return nil
	}
	switch value := v.Any().(type) {
	case *TxContext:
		return value
	case *nativeMutationInput:
		return value.originalExecution()
	case *transactionState:
		return &TxContext{transactionState: value}
	default:
		return nil
	}
}

// normalizeNativeTriggerOperands retains both published native trailing ABIs:
// old (transaction, cache target) and current (cache target, transaction).
// Their opaque capability families are disjoint; nil has the same meaning in
// both. Classification never resolves a transaction input or opens a table.
func normalizeNativeTriggerOperands(operands []scm.Scmer) (cache, original scm.Scmer) {
	if len(operands) > 2 {
		panic("createtrigger accepts at most two trailing native operands")
	}
	const (
		absent = iota
		transaction
		target
	)
	classify := func(value scm.Scmer) (int, scm.Scmer) {
		if value.IsNil() {
			return absent, value
		}
		if value.IsCustom(TagTable) {
			if value.Custom(TagTable) == nil {
				panic("createtrigger requires a nonnil native table capability")
			}
			return target, value
		}
		switch capability := value.Any().(type) {
		case *TxContext:
			if capability == nil {
				// The historical converter treated this genuine typed nil Tx
				// as absent. Keep its role for duplicate rejection below.
				return transaction, scm.NewNil()
			}
			return transaction, value
		case *nativeMutationInput:
			if capability == nil {
				panic("createtrigger requires a nonnil native mutation input")
			}
			return transaction, value
		case *transactionState:
			if capability == nil {
				panic("createtrigger requires a nonnil native transaction state")
			}
			return transaction, value
		case *remoteShardObject:
			if capability == nil || capability.source == nil {
				panic("createtrigger requires a native source table capability")
			}
			return target, value
		default:
			panic("createtrigger trailing operands require native transaction/table capabilities or nil")
		}
	}
	seenOriginal, seenCache := false, false
	for _, operand := range operands {
		kind, canonical := classify(operand)
		switch kind {
		case transaction:
			if seenOriginal {
				panic("createtrigger received two native transaction operands")
			}
			seenOriginal = true
			original = canonical
		case target:
			if seenCache {
				panic("createtrigger received two native table operands")
			}
			seenCache = true
			cache = canonical
		}
	}
	return
}

type scanArgLayout struct {
	tx              *TxContext
	producerInput   *nativeMutationInput
	tableIdx        int
	accessSchemaIdx int
	accessValuesIdx int
	filterColsIdx   int
	filterFnIdx     int
	mapColsIdx      int
	mapReduceIdx    int
	neutralIdx      int
	combineIdx      int
	outerIdx        int
	sortColsIdx     int
	sortDirsIdx     int
	partColsIdx     int
	offsetIdx       int
	limitIdx        int
	strideIdx       int
	batchDataIdx    int
}

func scanLayout(a []scm.Scmer) scanArgLayout {
	return scanArgLayout{
		tx:              scmerToTxContext(a[0]),
		producerInput:   producerInputFromScmer(a[0]),
		tableIdx:        1,
		accessSchemaIdx: 2,
		accessValuesIdx: 3,
		filterColsIdx:   4,
		filterFnIdx:     5,
		mapColsIdx:      6,
		mapReduceIdx:    7,
		neutralIdx:      8,
		combineIdx:      9,
		outerIdx:        10,
		sortColsIdx:     6,
		sortDirsIdx:     7,
		partColsIdx:     8,
		offsetIdx:       9,
		limitIdx:        10,
		strideIdx:       8,
		batchDataIdx:    9,
	}
}

func showColumnsForRows(rows []scm.Scmer) scm.Scmer {
	if len(rows) == 0 {
		return scm.NewSlice([]scm.Scmer{})
	}
	firstRow, ok := scmerSlice(rows[0])
	if !ok {
		return scm.NewSlice([]scm.Scmer{})
	}
	columns := make([]scm.Scmer, 0, len(firstRow)/2)
	for i := 0; i+1 < len(firstRow); i += 2 {
		columns = append(columns, scm.NewSlice([]scm.Scmer{
			scm.NewString("Field"), scm.NewString(scm.String(firstRow[i])),
			scm.NewString("Type"), scm.NewString("any"),
			scm.NewString("Collation"), scm.NewString(""),
			scm.NewString("RawType"), scm.NewString("any"),
			scm.NewString("Dimensions"), scm.NewSlice([]scm.Scmer{}),
			scm.NewString("Null"), scm.NewBool(true),
			scm.NewString("Key"), scm.NewString(""),
			scm.NewString("Default"), scm.NewNil(),
			scm.NewString("Extra"), scm.NewString(""),
		}))
	}
	return scm.NewSlice(columns)
}

func normalizePartitionDataset(arg scm.Scmer) dataset {
	raw := mustScmerSlice(arg, "partition columns")
	if len(raw) == 0 {
		return dataset(raw)
	}
	// The first item identifies the representation. Pivot values in the flat
	// form can themselves be two strings; they are not column/value pairs.
	if _, nested := scmerSlice(raw[0]); !nested {
		return dataset(raw)
	}
	normalized := make(dataset, 0, len(raw)*2)
	for _, item := range raw {
		pair := mustScmerSlice(item, "partition column pair")
		if len(pair) != 2 {
			panic(fmt.Sprintf("invalid partition column pair: expected (column value), got %s", describeScmerValue(item)))
		}
		normalized = append(normalized, pair[0], pair[1])
	}
	return normalized
}

// Persisted fields have an exact length; buffered and remote readers may
// return a short chunk without EOF. Never publish a zero-padded partial field.
func readStorageBytes(reader io.Reader, data []byte) {
	if _, err := io.ReadFull(reader, data); err != nil {
		panic(err)
	}
}

// THE basic storage pattern
type ColumnStorage interface {
	// info
	GetValue(uint32) scm.Scmer // read function (concurrent-safe, no mutable state)
	// GetValueMulti and GetValueRange are the bulk counterparts of GetValue;
	// see the ColumnReader doc comment for the exact contract. Every storage
	// format must implement both with a real bulk strategy for its own
	// encoding (sequential cursor, cached decode, merge-scan, ...) rather
	// than a naive per-element loop through GetValue, wherever that
	// encoding has state worth amortizing across a batch.
	GetValueMulti(recids []uint32, target []scm.Scmer, stride int)
	GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int)
	GetJITGetValue() scm.JITStorageGetValueFunc
	GetJITGetValueMulti() scm.JITStorageGetValueMultiFunc
	GetJITGetValueRange() scm.JITStorageGetValueRangeFunc
	GetCachedReader(ColumnReadHints) ColumnReader // returns a per-goroutine cached reader for O(1) sequential access
	String() string                               // self-description
	scm.Sizable

	// buildup functions 1) prepare 2) scan, 3) proposeCompression(), if != nil repeat at 1, 4) init, 5) build; all values are passed through twice
	// analyze
	prepare()
	scan(uint32, scm.Scmer)
	proposeCompression(i uint32) ColumnStorage
	// store
	init(uint32)
	build(uint32, scm.Scmer)
	finish()

	// statistics — collected at rebuild time, cheap O(1) access for query planning
	DistinctCount() uint // estimated number of distinct values in this shard column

	// JIT compilation
	// JITValueType describes the exact physical Scmer tag returned for every
	// valid row of this finalized main storage. It must return JITTypeUnknown
	// when NULLs or representation variants make the tag non-uniform. This is
	// deliberately a property of the immutable main storage, not of the logical
	// column: delta rows always retain their runtime tags.
	JITValueType() uint8
	JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc
	JITEmitGetValueMulti(ctx *scm.JITContext, recids, target, stride, result scm.JITValueDesc) scm.JITValueDesc
	JITEmitGetValueRange(ctx *scm.JITContext, recid, count, target, stride, result scm.JITValueDesc) scm.JITValueDesc

	// persistency (the callee takes ownership of the file handle, so he can close it immediately or set a finalizer)
	Serialize(io.Writer)        // write content to Writer
	Deserialize(io.Reader) uint // read from Reader (note that first byte is already read, so the reader starts at the second byte)
}

// buildColumnStorage analyzes and encodes one privately owned immutable column.
// Each replay visits the same values and row order. inlineBlobs keeps catalog
// metadata out of the blob store that the catalog itself declares.
func buildColumnStorage(count uint32, home *database, inlineBlobs bool, replay func(func(uint32, scm.Scmer))) ColumnStorage {
	var column ColumnStorage = new(StorageSCMER)
	for {
		column.prepare()
		replay(column.scan)
		proposed := column.proposeCompression(count)
		if proposed == nil {
			break
		}
		if _, blob := proposed.(*OverlayBlob); blob && inlineBlobs {
			break
		}
		column = proposed
	}
	if blob, ok := column.(*OverlayBlob); ok {
		blob.schema = home
	}
	column.init(count)
	replay(column.build)
	column.finish()
	return column
}

// storageJITFunctions stores typed native readers on the immutable finished
// storage object. Consumers resolve these getters once before entering their
// row or batch loop.
type storageJITFunctions struct {
	getValue      scm.JITStorageGetValueFunc
	getValueRange scm.JITStorageGetValueRangeFunc
	getValueMulti scm.JITStorageGetValueMultiFunc
}

type storageJITValueProvider interface {
	GetJITGetValue() scm.JITStorageGetValueFunc
}

type storageJITRangeProvider interface {
	GetJITGetValueRange() scm.JITStorageGetValueRangeFunc
}

type storageJITMultiProvider interface {
	GetJITGetValueMulti() scm.JITStorageGetValueMultiFunc
}

// compiledColumnGetValue resolves the native scalar target once, before a row
// loop. Callers retain the ColumnReader separately for the fallback. This
// avoids both an escaping Go method-value closure during scan setup and the
// ColumnReader -> storageJITFunctions -> native-func double dispatch.
func compiledColumnGetValue(reader ColumnReader) scm.JITStorageGetValueFunc {
	if provider, ok := reader.(storageJITValueProvider); ok {
		if compiled := provider.GetJITGetValue(); compiled != nil {
			return compiled
		}
	}
	return nil
}

// compiledColumnGetValueRange and compiledColumnGetValueMulti perform the same
// one-time dispatch for batch consumers. Keeping this decision outside the
// batch loop matters even though one native call handles many rows: an
// interface method on storageJITFunctions would otherwise dispatch once to Go
// merely to dispatch a second time through the stored function value.
func compiledColumnGetValueRange(reader ColumnReader) scm.JITStorageGetValueRangeFunc {
	if provider, ok := reader.(storageJITRangeProvider); ok {
		return provider.GetJITGetValueRange()
	}
	return nil
}

func compiledColumnGetValueMulti(reader ColumnReader) scm.JITStorageGetValueMultiFunc {
	if provider, ok := reader.(storageJITMultiProvider); ok {
		return provider.GetJITGetValueMulti()
	}
	return nil
}

func (j *storageJITFunctions) GetJITGetValue() scm.JITStorageGetValueFunc {
	return j.getValue
}

func (j *storageJITFunctions) GetJITGetValueRange() scm.JITStorageGetValueRangeFunc {
	return j.getValueRange
}

func (j *storageJITFunctions) GetJITGetValueMulti() scm.JITStorageGetValueMultiFunc {
	return j.getValueMulti
}

func (j *storageJITFunctions) GetValue(recid uint32) scm.Scmer {
	return j.getValue(recid)
}

func (j *storageJITFunctions) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	j.getValueRange(recid, count, target, stride)
}

func (j *storageJITFunctions) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	j.getValueMulti(recids, target, stride)
}

// Only the cached reader of this exact storage may share its emitter.
func (j *storageJITFunctions) ownsJITReader(r ColumnReader) bool { return r == j }

func (j *storageJITFunctions) reader(fallback ColumnReader) ColumnReader {
	if j.getValue != nil && j.getValueRange != nil && j.getValueMulti != nil {
		return j
	}
	return fallback
}

type storageJITEmitter interface {
	JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc
	JITEmitGetValueRange(ctx *scm.JITContext, recid, count, target, stride, result scm.JITValueDesc) scm.JITValueDesc
	JITEmitGetValueMulti(ctx *scm.JITContext, recids, target, stride, result scm.JITValueDesc) scm.JITValueDesc
}

func (j *storageJITFunctions) finish(owner storageJITEmitter) {
	if !scm.JITEnabled() {
		return
	}
	j.getValue, j.getValueRange, j.getValueMulti = scm.CompileJITStorageReaders(
		owner.JITEmit,
		owner.JITEmitGetValueRange,
		owner.JITEmitGetValueMulti,
	)
}

// storages maps the on-disk magic byte to the Go type used for deserialization.
//
// ⚠️  STORAGE FORMAT VERSIONING — READ BEFORE CHANGING ANY Serialize/Deserialize METHOD ⚠️
//
// Two-level versioning scheme:
//
//	Level 1 — magic byte (this map):
//	  Identifies the storage TYPE.  Every persisted column file starts with one
//	  magic byte; the runtime dispatches to the matching type via this map.
//	  The magic byte must NEVER change for an existing type.
//
//	Level 2 — per-type version byte (inside each Serialize/Deserialize pair):
//	  Identifies the LAYOUT VERSION within a type.  Each type reads a version
//	  byte immediately after the magic byte (or reuses an existing padding byte)
//	  and dispatches via a switch to the appropriate deserializeXxxV* helper.
//
// Per-type versioning rules (enforced in each Serialize/Deserialize pair):
//  1. Serialize always writes the CURRENT version constant as the first byte.
//  2. Deserialize reads the version byte first, then switches on it.
//  3. NEVER delete an old deserializeXxxV* helper — old on-disk data must stay
//     readable forever.
//  4. When changing binary layout: increment the version constant and add a new
//     deserializeXxxV* method.  Leave the old one untouched.
//  5. Data written before this versioning scheme was introduced is "version 0"
//     (or a named legacy constant).  Each type documents what version 0 means.
//
// Exception — magic bytes 1, 2, 13, 40 (StorageSCMER, StorageSparse, StorageDecimal, StorageEnum):
//
//	These types existed before the versioning scheme and had NO padding byte in
//	their original layout, so there is no safe location for an inline version
//	byte without corrupting existing data.  They read their first field directly
//	with NO version byte.  If any of their formats must change, register a NEW
//	magic byte for the new layout and keep the old magic as a read-only legacy
//	reader forever.
//
// Current magic byte assignments:
//
//	 1  StorageSCMER   – generic Scmer values        (no version byte — see above)
//	 2  StorageSparse  – sparse/NULL-only column     (no version byte — see above)
//	 3  storageSCMERExact – exact native scalars (versions 1–3)
//	10  StorageInt     – bit-packed integer
//	11  StorageSeq     – sequential/auto-increment integer
//	12  StorageFloat   – 64-bit float
//	13  StorageDecimal – fixed-precision decimal      (no version byte — see above)
//	14  StorageDate    – seconds/nanoseconds/zones (version 1)
//	20  StorageString  – dictionary-compressed or buffer string
//	21  Reserved (unused experimental prefix encoding; never persisted)
//	31  OverlayBlob    – large binary/blob overlay
//	40  StorageEnum    – rANS-entropy-coded enum         (no version byte — see above)
//	41  StorageConst   – single constant value column
//	50  StorageComputeProxy – computed/cached column
var storages = map[uint8]reflect.Type{
	1:  reflect.TypeOf(storageSCMERLegacy{}),
	2:  reflect.TypeOf(StorageSparse{}),
	3:  reflect.TypeOf(storageSCMERExact{}),
	10: reflect.TypeOf(StorageInt{}),
	11: reflect.TypeOf(StorageSeq{}),
	12: reflect.TypeOf(StorageFloat{}),
	13: reflect.TypeOf(StorageDecimal{}),
	14: reflect.TypeOf(StorageDate{}),
	20: reflect.TypeOf(StorageString{}),
	//30: reflect.TypeOf(OverlaySCMER{}),
	31: reflect.TypeOf(OverlayBlob{}),
	40: reflect.TypeOf(StorageEnum{}),
	41: reflect.TypeOf(StorageConst{}),
	50: reflect.TypeOf(StorageComputeProxy{}),
}

func scmerSlice(v scm.Scmer) ([]scm.Scmer, bool) {
	v = v.WithoutSourceInfo()
	if v.IsSlice() {
		return v.Slice(), true
	}
	return nil, false
}

// describeScmerValue renders v for use in a panic message. Long values
// (entire codegen'd expressions) are truncated at a UTF-8 rune boundary
// so the panic stays readable and never leaves a half-encoded code point.
//
// Uses AppendString with a heap-backed 256-byte scratch buffer so primitive
// values (string/symbol/int/float/bool/nil) render without an extra heap
// allocation. Larger values (slices, dicts) still allocate inside
// AppendString — panics are rare, so we accept that cost.
func describeScmerValue(v scm.Scmer) string {
	const maxBytes = 200
	if v.IsNil() {
		return "nil"
	}
	// make'd slice is heap-allocated so the unsafe.String view returned by
	// AppendString for tagInt / tagFloat stays live as long as the result.
	buf := make([]byte, 0, 256)
	s, _ := v.AppendString(buf)
	if len(s) <= maxBytes {
		return s
	}
	// Back off from maxBytes to the previous rune boundary; max UTF-8 rune
	// is 4 bytes so this costs at most 3 iterations.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func mustScmerSlice(v scm.Scmer, ctx string) []scm.Scmer {
	if slice, ok := scmerSlice(v); ok {
		return slice
	}
	panic(fmt.Sprintf("%s: expected list, got %s", ctx, describeScmerValue(v)))
}

func scmerSliceToStrings(list []scm.Scmer) []string {
	out := make([]string, len(list))
	for i, item := range list {
		out[i] = scm.String(item)
	}
	return out
}

// decodePerTableInts accepts nil (= all -1), or a list of length n of ints.
// Sentinel -1 disables per-table offset/limit for that entry.
func decodePerTableInts(v scm.Scmer, n int, ctx string) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = -1
	}
	if v.IsNil() {
		return out
	}
	slice, ok := scmerSlice(v)
	if !ok {
		panic(fmt.Sprintf("%s: expected list or nil, got %s", ctx, describeScmerValue(v)))
	}
	if len(slice) != n {
		panic(fmt.Sprintf("%s: expected length %d, got %d", ctx, n, len(slice)))
	}
	for i, entry := range slice {
		if entry.IsNil() {
			out[i] = -1
		} else {
			out[i] = int(scm.ToInt(entry))
		}
	}
	return out
}

func parseBatchPseudoColName(name string) (int, bool) {
	if len(name) < 2 || name[0] != '#' {
		return 0, false
	}
	n, err := strconv.Atoi(name[1:])
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func isScanPseudoColName(name string) bool {
	if name == "$recset_contains" || name == "$recmap_call" || name == "$record_ref" {
		return true
	}
	_, isBatch := parseBatchPseudoColName(name)
	return isBatch
}

// lockTablePublicationShards closes the publication race with shard users.
// User-visible locks drain incompatible work before returning. Cache
// initialization is different: its READ lock is immediately followed by a
// complete snapshot scan, which serializes any writer already past the atomic
// table-lock recheck. Taking a recursive shard RLock for that path can deadlock
// behind a queued writer when initialization runs inside a parallel reader.
func lockTablePublicationShards(shards []*storageShard, write bool, snapshotFollows bool) func() {
	if !write && snapshotFollows {
		return func() {}
	}
	if write {
		for _, shard := range shards {
			shard.mu.Lock()
		}
		return func() {
			for _, shard := range shards {
				shard.mu.Unlock()
			}
		}
	}
	for _, shard := range shards {
		shard.mu.RLock()
	}
	return func() {
		for _, shard := range shards {
			shard.mu.RUnlock()
		}
	}
}

// acquireTableLock locks an already selected native table generation.
// The session's State is updated while waiting, and the unlock callback is
// registered with the session so that ReleaseAllLocks() can free it later.
// FIFO-adjacent READ requests share the lock. Owners drain admitted UNIQUE
// batches after publication; exclusive locks also drain incompatible shard users.
func acquireTableLock(t *table, write bool, snapshotFollows bool, currentTx *TxContext, ss *scm.SessionState, querySeq uint64) func() {
	if ss == nil {
		panic("LOCK TABLES requires a query session")
	}
	// Cache sources and DDL already carry the selected physical generation;
	// routing them through SQL name lookup could choose another table after a
	// rename. Keep the same visibility owner, including scoped generations.
	if t == nil || t.schema == nil || GetDatabase(t.schema.Name) != t.schema ||
		t.schema.tables.Get(t.Name) != t || !t.visibleIn(currentTx, t.schema.catalogView().version) {
		panic("table lock requires its current transaction-visible native generation")
	}
	cond := t.getTableLockCond()
	ctx := tableLockQueryContext(ss, querySeq)
	waitWriters := func(unlock func()) func() {
		t.tableLockMu.Lock()
		for t.tableLockWriters.Load() != 0 && (ctx == nil || ctx.Err() == nil) {
			cond.Wait()
		}
		cancelled := ctx != nil && ctx.Err() != nil
		t.tableLockMu.Unlock()
		if cancelled {
			unlock()
			panic("query killed")
		}
		return unlock
	}
	if ctx != nil {
		stopWake := context.AfterFunc(ctx, func() {
			t.tableLockMu.Lock()
			cond.Broadcast()
			t.tableLockMu.Unlock()
		})
		defer stopWake()
	}
	ss.BeginLockWait()
	defer ss.EndLockWait()
	t.tableLockMu.Lock()
	if t.tableLockOwner.Load() == ss {
		t.tableLockMu.Unlock()
		return func() {}
	}
	if t.tableLockReadOwners[ss] != 0 {
		t.tableLockMu.Unlock()
		if write {
			panic("LOCK TABLES: cannot upgrade an existing READ lock")
		}
		return func() {}
	}
	myTicket := t.tableLockNext
	t.tableLockNext++
	for myTicket != t.tableLockServe || t.tableLockState.Load() < 0 || (write && t.tableLockState.Load() != 0) {
		if ctx != nil && ctx.Err() != nil {
			t.tableLockMu.Unlock()
			panic("query killed")
		}
		cond.Wait()
	}
	if !write && t.tableLockState.Load() > 0 {
		if t.tableLockReadOwners == nil {
			t.tableLockReadOwners = make(map[*scm.SessionState]uint32)
		}
		t.tableLockReadOwners[ss]++
		t.tableLockState.Add(1)
		t.tableLockServe++
		cond.Broadcast()
		t.tableLockMu.Unlock()
		return waitWriters(func() {
			t.tableLockMu.Lock()
			if t.tableLockReadOwners[ss] == 1 {
				delete(t.tableLockReadOwners, ss)
			} else {
				t.tableLockReadOwners[ss]--
			}
			if t.tableLockState.Add(-1) < 0 {
				t.tableLockMu.Unlock()
				panic("table READ lock count underflow")
			}
			cond.Broadcast()
			t.tableLockMu.Unlock()
		})
	}
	t.tableLockMu.Unlock()
	// User locks drain incompatible shard users. Cache snapshot READ publication
	// instead relies on lockForMutation's post-shard-lock recheck; an already-
	// running writer is serialized by the initializer's immediately following scan.
	acquired := false
	defer func() {
		if acquired {
			return
		}
		t.tableLockMu.Lock()
		if t.tableLockServe == myTicket {
			t.tableLockServe++
		}
		cond.Broadcast()
		t.tableLockMu.Unlock()
	}()
	shards := t.ActiveShards()
	unlockShards := lockTablePublicationShards(shards, write, snapshotFollows)
	if write {
		t.tableLockOwner.Store(ss)
		t.tableLockState.Store(-1)
	} else {
		t.tableLockMu.Lock()
		if t.tableLockReadOwners == nil {
			t.tableLockReadOwners = make(map[*scm.SessionState]uint32)
		}
		t.tableLockReadOwners[ss]++
		t.tableLockState.Add(1)
		t.tableLockServe++
		cond.Broadcast()
		t.tableLockMu.Unlock()
	}
	unlockShards()
	// Publication prevents new UNIQUE admissions. Existing writers must finish
	// before this owner initializes a cache or executes protected work: that work
	// can itself use the global stripe pool for a different table.
	acquired = true
	if write {
		return waitWriters(t.unlockTableWrite)
	}
	return waitWriters(func() {
		t.tableLockMu.Lock()
		if t.tableLockReadOwners[ss] == 1 {
			delete(t.tableLockReadOwners, ss)
		} else {
			t.tableLockReadOwners[ss]--
		}
		if t.tableLockState.Add(-1) < 0 {
			t.tableLockMu.Unlock()
			panic("table READ lock count underflow")
		}
		cond.Broadcast()
		t.tableLockMu.Unlock()
	})
}

func lockTable(schema, name string, write bool, currentTx *TxContext, ss *scm.SessionState, querySeq uint64) {
	if ss == nil {
		panic("LOCK TABLES requires a query session")
	}
	db := GetDatabase(schema)
	if db == nil {
		panic("LOCK TABLES: unknown database: " + schema)
	}
	t := db.GetTableForTx(name, false, currentTx)
	if t == nil {
		panic("LOCK TABLES: unknown table: " + schema + "." + name)
	}
	unlock := acquireTableLock(t, write, false, currentTx, ss, querySeq)
	if ss != nil {
		ss.AddLock(unlock)
	}
}

func withComputeInvalidationWave(t *table, colName string, tx *TxContext, invalidate func() bool) {
	key := t.schema.Name + "\x00" + t.Name + "\x00" + colName
	if tx != nil {
		tx.mu.Lock()
		if tx.invalidationDepth == 0 {
			tx.invalidationVisited = make(map[string]bool)
		}
		if tx.invalidationVisited[key] {
			tx.mu.Unlock()
			return
		}
		tx.invalidationVisited[key] = true
		tx.invalidationDepth++
		tx.mu.Unlock()
		defer func() {
			tx.mu.Lock()
			tx.invalidationDepth--
			if tx.invalidationDepth == 0 {
				tx.invalidationVisited = nil
			}
			tx.mu.Unlock()
		}()
	}
	if invalidate() {
		t.ExecuteTriggers(AfterInvalidate, nil, nil, tx, nil)
	}
}

// A cold dependent column can still have persisted values. Load only that
// column on a full invalidation, retaining the generation until the revision
// change makes the proxy ineligible for eviction.
func (s *storageShard) invalidateStoredComputation(name string, tx *TxContext) bool {
	access := s.GetRead(tx, false)
	defer access.Release()
	proxy, ok := access.shard.ensureColumnLoaded(name, false, tx).(*StorageComputeProxy)
	if ok {
		proxy.InvalidateAll()
	}
	return ok
}

// invalidateComputedColumn propagates invalidation through computed-cache
// dependency edges. A transaction-local visited set makes one synchronous invalidation
// wave idempotent and prevents malformed cyclic computed definitions from
// recursing forever without introducing a global lock or cross-query state.
func invalidateComputedColumn(t *table, colName string, tx *TxContext) {
	withComputeInvalidationWave(t, colName, tx, func() bool {
		invalidated := false
		stored := t.PersistencyMode != Memory && t.PersistencyMode != Cache && !t.RuntimeOnly && t.schema.localLookupCheckpoints()
		for _, s := range t.maintenanceShards() {
			if stored {
				if c := s.schemaColumn(colName); c != nil && c.storedLookup.Load() {
					if s.invalidateStoredComputation(colName, tx) {
						invalidated = true
					}
					continue
				}
			}
			s.mu.RLock()
			col := s.columns[colName]
			s.mu.RUnlock()
			if proxy, isProxy := col.(*StorageComputeProxy); isProxy {
				proxy.InvalidateAll()
				invalidated = true
			}
		}
		return invalidated
	})
}

// invalidateComputedRows preserves the exact subset found by an analyzed
// lookup-maintenance scan. The AfterInvalidate edge stays column-level, so a
// nested cache remains correct even when its own lookup relation cannot be
// narrowed safely. The common invalidation-wave guard prevents dependency
// cycles exactly as for invalidateComputedColumn.
func invalidateComputedRows(proxy *StorageComputeProxy, recids map[uint32]struct{}, currentTx *TxContext) {
	if proxy == nil || proxy.shard == nil || len(recids) == 0 {
		return
	}
	withComputeInvalidationWave(proxy.shard.t, proxy.colName, currentTx, func() bool {
		proxy.InvalidateRowsTx(currentTx, recids)
		return true
	})
}

func Init(en scm.Env) {
	initLogicalIndexes(&en)
	initTableClear(&en)
	initCatalogColumnInitialization(&en)
	initIOInstrumentation(&en)
	initRelationScopes(&en)
	scm.HTTPAuthenticationHook = replicationHTTPAuthentication
	scm.MySQLAuthenticationHook = replicationMySQLAuthentication
	scm.MySQLDatabaseHook = replicationOpenDatabase
	scm.SessionCleanupHook = closeSessionResources
	initReplicationAdmin(&en)
	initNodeScans(&en)
	const scanFilterColumnsDesc = "physical columns passed to filter before mapreduce; $recset_contains supplies a row-bound RecSet membership closure"
	const scanMapColumnsDesc = "physical columns passed to map after filtering; pseudo columns are $update (update/delete current row), $record_ref (query-local physical row identity), $recset_contains (row-bound RecSet membership), $recmap_call (row-bound RecMap accessor), $set:<column>, $increment:<column>, and $invalidate:<column> (computed-column maintenance), plus NEW.<column> in trigger plans"
	const scanOrderMapColumnsDesc = scanMapColumnsDesc + "; $break is reserved for internal ORC convergence and must not implement SQL OFFSET/LIMIT, which belong in the native offset and limit arguments"
	columnList := func(label, description string) *scm.TypeDescriptor {
		return &scm.TypeDescriptor{
			Kind:        "list",
			Label:       label,
			Description: description,
			Element: &scm.TypeDescriptor{
				Kind:        "string",
				Label:       "column",
				Description: "column name passed to the corresponding callback parameter",
			},
		}
	}
	rowCallback := func(label, description, returnKind, returnDescription string) *scm.TypeDescriptor {
		return &scm.TypeDescriptor{
			Kind:        "func",
			Label:       label,
			Description: description,
			Params: []*scm.TypeDescriptor{{
				Kind:        "any",
				Label:       "columns",
				Description: "one value for each entry in the matching column list, in the same order",
				Variadic:    true,
			}},
			Return: &scm.TypeDescriptor{Kind: returnKind, Label: "result", Description: returnDescription},
		}
	}
	scanCallback := func(label, description, returnKind, returnDescription string) *scm.TypeDescriptor {
		value := rowCallback(label, description, returnKind, returnDescription)
		value.NoEscape = true
		return value
	}
	reducer := func(label, description string) *scm.TypeDescriptor {
		return &scm.TypeDescriptor{
			Kind:        "func",
			NoEscape:    true,
			Label:       label,
			Description: description,
			Optional:    true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "accumulator", Description: "current aggregate, initially the neutral value"},
				{Kind: "any", Label: "value", Description: "next mapped or partially reduced value"},
			},
			Return: &scm.TypeDescriptor{Kind: "any", Label: "accumulator", Description: "aggregate passed to the next reducer call or returned by the scan"},
		}
	}
	sortColumnList := func(label, description string) *scm.TypeDescriptor {
		return &scm.TypeDescriptor{
			Kind:        "list",
			Label:       label,
			Description: description,
			Element: &scm.TypeDescriptor{
				Kind:        "string|func",
				Label:       "sort column",
				Description: "a column name, or a function of row-column values that returns the sortable value",
				Params: []*scm.TypeDescriptor{{
					Kind: "any", Label: "columns", Description: "column values used to compute the sort key", Variadic: true,
				}},
				Return: &scm.TypeDescriptor{Kind: "any", Label: "sort key", Description: "value compared at this sort position"},
			},
		}
	}
	sortDirectionList := func(label, description string) *scm.TypeDescriptor {
		return &scm.TypeDescriptor{
			Kind:        "list",
			Label:       label,
			Description: description,
			Element: &scm.TypeDescriptor{
				Kind:        "func",
				Label:       "direction",
				Description: "strict ordering relation such as <, >, or a collate relation",
				Params: []*scm.TypeDescriptor{
					{Kind: "any", Label: "left", Description: "left sort value"},
					{Kind: "any", Label: "right", Description: "right sort value"},
				},
				Return: &scm.TypeDescriptor{Kind: "bool", Label: "ordered", Description: "true when left belongs before right"},
			},
		}
	}
	tableOptions := &scm.TypeDescriptor{
		Kind:        "list|assoc",
		Label:       "options",
		Description: "table options as an alternating key/value list",
		Keys: map[string]*scm.TypeDescriptor{
			"auto_increment":  {Kind: "int", Label: "auto_increment", Description: "first automatically assigned value; must be non-negative"},
			"charset":         {Kind: "string", Label: "charset", Description: "default character set name"},
			"collation":       {Kind: "string", Label: "collation", Description: "default collation name"},
			"comment":         {Kind: "string", Label: "comment", Description: "user-visible table comment"},
			"engine":          {Kind: "string", Label: "engine", Description: "storage engine: safe, logged, sloppy, memory, or cache"},
			"name_ignorecase": {Kind: "bool", Description: "check existing namespace membership without identifier case during creation"},
			"oninit": {
				Kind:        "func",
				Label:       "oninit",
				Description: "closed zero-argument initializer run synchronously once per data generation; concurrent if-not-exists callers wait for completion",
				Params:      []*scm.TypeDescriptor{},
				Return:      &scm.TypeDescriptor{Kind: "any", Label: "result", Description: "ignored initializer result"},
			},
		},
	}
	columnOptions := &scm.TypeDescriptor{
		Kind:        "list|assoc",
		Label:       "options",
		Description: "column properties and computed-column configuration as an alternating key/value list",
		Keys: map[string]*scm.TypeDescriptor{
			"auto_increment":     {Kind: "bool", Label: "auto_increment", Description: "assign increasing values automatically"},
			"enum_values":        {Kind: "list", Description: "ordered permitted labels for an ENUM declaration", Element: &scm.TypeDescriptor{Kind: "string"}},
			"collate":            {Kind: "string", Label: "collate", Description: "collation used for this column"},
			"comment":            {Kind: "string", Label: "comment", Description: "user-visible column comment"},
			"properties":         {Kind: "list|assoc", Description: "immutable namespaced scalar declaration metadata; storage does not interpret frontend keys"},
			"default":            {Kind: "any", Label: "default", Description: "literal value used when an insert omits the column"},
			"default_expression": {Kind: "string", Label: "default_expression", Description: "expression evaluated when an insert omits the column"},
			"default_name":       {Kind: "string", Label: "default_name", Description: "optional public name of the existing column default"},
			"name_ignorecase":    {Kind: "bool", Description: "check column namespace membership without identifier case during creation"},
			"fill_existing":      {Kind: "bool", Label: "fill_existing", Description: "ADD-time initialization: true (default) fills existing rows with the declared default; false keeps existing nullable rows NULL. Future INSERT defaults are unchanged"},
			"dependencies":       {Kind: "list", Description: "logical source tables whose changes invalidate a computed payload"},
			"filtercols":         columnList("filtercols", "columns supplied to filter before computing a value"),
			"filter":             rowCallback("filter", "predicate limiting which rows are computed", "bool", "true when the row should be computed"),
			"mapcols":            columnList("mapcols", "columns supplied to mapreducefn for ordered computation"),
			"mapreducefn":        rowCallback("mapreducefn", "lambda (accumulator $set mapcols...) returning the next accumulator and writing the computed row value through $set", "any", "updated accumulator"),
			"null":               {Kind: "bool", Label: "null", Description: "whether the column accepts nil values"},
			"partitioncount":     {Kind: "int", Label: "partitioncount", Description: "number of leading sort columns that define independent reducer partitions"},
			"primary":            {Kind: "bool", Label: "primary", Description: "whether this column belongs to the primary key"},
			"reduceinit":         {Kind: "any", Label: "reduceinit", Description: "initial accumulator supplied to mapreducefn"},
			"sortcols":           sortColumnList("sortcols", "columns or expressions defining ordered-reduce input order"),
			"sortdirs":           sortDirectionList("sortdirs", "one ordering relation for every sortcols entry"),
			"temp":               {Kind: "bool", Label: "temp", Description: "whether this is a query-local temporary computed column"},
			"unique":             {Kind: "bool", Label: "unique", Description: "whether values must be unique"},
			"nulls_not_distinct": {Kind: "bool", Label: "nulls_not_distinct", Description: "whether NULL values compare equal in this column's unique key"},
			"update":             {Kind: "any", Label: "update", Description: "expression evaluated when a row is updated"},
		},
	}
	scm.DeclareTitle("Storage")

	// Register TagTable serializer for the printer.
	scm.CustomStringer[TagTable] = func(ptr unsafe.Pointer) string {
		return (*table)(ptr).String()
	}
	scm.CustomStringer[TagRecSet] = func(ptr unsafe.Pointer) string {
		return (*recSet)(ptr).String()
	}
	scm.CustomStringer[TagRecMap] = func(ptr unsafe.Pointer) string {
		return (*recMap)(ptr).String()
	}
	registerScanBoundaryFormats()

	boundaryDeclaration := &scm.Declaration{
		Name: "scan_boundary",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			// Stored Scheme definitions retain the eight/ten-field constructors.
			// Network captures use all fields, including ordering and mandatory.
			if len(a) != 8 && len(a) != 10 && len(a) != 13 {
				panic("scan_boundary expects 8, 10 or 13 fields")
			}
			mapperSlot := -1
			var mapColumns []string
			if len(a) >= 10 {
				mapperSlot = scm.ToInt(a[8])
				mapColumns = scmerSliceToStrings(a[9].WithoutSourceInfo().Slice())
			}
			var order func(...scm.Scmer) scm.Scmer
			metadata := ""
			mandatory := false
			if len(a) == 13 {
				if !a[10].IsNil() {
					order = a[10].Func()
				}
				metadata, mandatory = a[11].String(), a[12].Bool()
			}
			return newScanBoundarySpec(scm.String(a[1]), scanBoundaryAnalyzer(scm.String(a[0])), scm.ToInt(a[2]), scm.ToInt(a[3]),
				a[4].Bool(), a[5].Bool(), scm.String(a[6]), a[7].Bool(), mapperSlot, mapColumns, order, metadata, mandatory)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "construct an immutable physical scan boundary for a cached access schema",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "kind"}, {Kind: "string", Label: "column"},
				{Kind: "number", Label: "lower_slot"}, {Kind: "number", Label: "upper_slot"},
				{Kind: "bool", Label: "lower_inclusive"}, {Kind: "bool", Label: "upper_inclusive"},
				{Kind: "string", Label: "collation"}, {Kind: "bool", Label: "null_safe"},
				{Kind: "number", Label: "mapper_slot", Optional: true}, {Kind: "list", Label: "map_columns", Optional: true},
				{Kind: "func", Label: "order", Optional: true}, {Kind: "string", Label: "order_metadata", Optional: true},
				{Kind: "bool", Label: "mandatory", Optional: true},
			}, Return: &scm.TypeDescriptor{Kind: "any", Label: "boundary"}},
	}
	scm.Declare(&en, boundaryDeclaration)
	comparisonDeclaration := *boundaryDeclaration
	comparisonDeclaration.Name = "scan_comparison_boundary"
	comparisonType := *boundaryDeclaration.Type
	comparisonType.Description = "construct an immutable boundary with explicit strict native comparison proof"
	comparisonDeclaration.Type = &comparisonType
	comparisonDeclaration.Fn = func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 8 && len(a) != 10 && len(a) != 13 {
			panic("scan_comparison_boundary expects 8, 10 or 13 fields")
		}
		// These are native operand ADDRESS metadata, not SQL values. Validate
		// before the legacy constructor's intentional numeric coercions.
		for _, index := range [3]int{2, 3, 8} {
			if index >= len(a) {
				continue
			}
			value := a[index]
			if value.IsInt() {
				integer := value.Int()
				if int64(int(integer)) != integer {
					panic("strict scan boundary slot exceeds native integer range")
				}
			} else if value.IsFloat() {
				number := value.Float()
				limit := math.Ldexp(1, strconv.IntSize-1)
				if math.IsNaN(number) || math.IsInf(number, 0) ||
					number < -limit || number >= limit || math.Trunc(number) != number {
					panic("strict scan boundary slot must be a lossless finite integer")
				}
			} else {
				panic("strict scan boundary slot requires numeric metadata")
			}
		}
		value := boundaryDeclaration.Fn(a...)
		// The fresh value is not published yet. Legacy constructors remain
		// untouched; this explicit producer alone installs comparison proof.
		box := (*scanBoundaryBox)(value.Custom(TagScanBoundary))
		box.strictComparison = true
		validateStrictComparisonBoundary(box)
		return value
	}
	scm.Declare(&en, &comparisonDeclaration)

	scm.Declare(&en, &scm.Declaration{
		Name: "restore_storage_code",
		Fn:   func(a ...scm.Scmer) scm.Scmer { return upgradePersistedTableCalls(a[0]) },
		Type: &scm.TypeDescriptor{Kind: "func", Description: "upgrade persisted native call shapes before compiling a restored definition; quoted data stays unchanged",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "definition"}},
			Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "database_name",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(a[0].String(), len(a) > 1 && a[1].Bool())
			if db == nil {
				return scm.NewNil()
			}
			return scm.NewString(db.Name)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "resolve a database identifier to its canonical name, or nil; reads published metadata without loading the schema",
			// DDL changes lookup results; cached code must not fold this read.
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "name"},
				{Kind: "bool", Label: "ignore_case", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "string"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "catalog_scalar_value",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 2 {
				panic("catalog_scalar_value requires encoded data and its explicit value version")
			}
			version := int64(0)
			if !a[1].IsNil() {
				if !a[1].IsInt() || (a[1].Int() != 0 && a[1].Int() != 1) {
					panic("unsupported catalog scalar value version")
				}
				version = a[1].Int()
			}
			if a[0].IsNil() {
				return scm.NewNil()
			}
			if !a[0].IsString() {
				panic("catalog scalar requires encoded JSON data")
			}
			var value scm.Scmer
			var err error
			if version == 1 {
				err = scm.UnmarshalPersistentJSON([]byte(a[0].String()), &value)
			} else {
				err = json.Unmarshal([]byte(a[0].String()), &value)
			}
			if err != nil {
				panic(err)
			}
			return value
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Decodes one explicitly versioned native catalog value", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "encoded"}, {Kind: "any", Label: "version"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "table",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 5 {
				panic("table expects 5 arguments: database, database_ignorecase, name, name_ignorecase and native transaction")
			}
			tx := scmerToTxContext(a[4])
			if !a[4].IsNil() && tx == nil {
				panic("table requires a native transaction capability or nil")
			}

			db := GetDatabase(scm.String(a[0]), a[1].Bool())
			if db == nil {
				return scm.NewNil()
			}
			if private, handled := tx.privateTable(db, a[2], a[3].Bool()); handled {
				return private
			}
			// Even a cache miss reads the installed table directory. Join the
			// same cold-load barrier as GetTableForTx before probing by name
			// or native address, without taking a user definition lease.
			db.ensureLoaded()
			// Only a factory-stamped registered global cache can take this
			// runtime lookup. Its inert address still uses the existing strict
			// generation decoder; private/user sources keep full admission.
			if cache := db.sharedRuntimeCache(a[2], tx); cache != nil {
				return NewTableScmer(cache)
			}
			tx.readSchema(db, schemaReadDefinitions, nil, nil)
			db.GetRead(tx)
			var t *table
			if a[2].IsSlice() {
				t = db.resolveNativeAddress(a[2], tx)
			} else {
				t = db.GetTableForTx(scm.String(a[2]), a[3].Bool(), tx)
			}
			if t == nil {
				return scm.NewNil()
			}
			return NewTableScmer(t)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "resolves database and table identifiers with explicit comparison policies into a table handle",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "database"},
				{Kind: "bool", Label: "database_ignorecase"},
				{Kind: "string|list", Label: "table"},
				{Kind: "bool", Label: "table_ignorecase"},
				{Kind: "any", Label: "transaction"},
			},
			Return: &scm.TypeDescriptor{Kind: "table"},
		},
		Optimize: func(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
			// Do NOT fold to a constant pointer — DDL (DROP/CREATE TABLE)
			// invalidates the pointer and cached query plans would reference
			// a stale table. Runtime evaluation via GetTable is lock-free.
			for i := 1; i < len(v); i++ {
				v[i], _ = oc.OptimizeSub(v[i], true)
			}
			return scm.NewSlice(v), nil
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "table_address",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 2 {
				panic("table_address requires an actual table and transaction")
			}
			return TableFromScmer(a[0]).nativeAddress(scmerToTxContext(a[1]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "bind an inert native generation address under actual visibility", Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "list|nil"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "table_address_visible?",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 3 || !a[1].IsString() {
				panic("table_address_visible? requires a native transaction or nil, database and inert address")
			}
			tx := scmerToTxContext(a[0])
			if !a[0].IsNil() && (tx == nil || tx.transactionState == nil) {
				panic("table_address_visible? requires a native transaction capability or nil")
			}
			return scm.NewBool(nativeTableAddressVisible(a[1].String(), a[2], tx))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "test an inert generation against the installed native namespace without loading or granting a read", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}, {Kind: "list", Label: "address"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "schema_read",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			tx.readSchema(GetDatabase(scm.String(a[1])), schemaReadDefinitions, nil, nil)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "retain the database definitions for the original transaction", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction"},
				{Kind: "string", Label: "database"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "schema_write",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			db := GetDatabase(scm.String(a[1]))
			if tx == nil || db == nil || db == systemSchemaDB {
				panic("schema publication requires an original transaction and a mutable database")
			}
			tx.writeSchema(db)
			func() {
				db.schemalock.Lock()
				defer db.schemalock.Unlock()
				tx.markExternalSchemaDirty(db)
			}()
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "retain definition publication for a frontend declaration update", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "describe_table",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 4 || !a[1].IsString() || !a[3].IsBool() {
				panic("describe_table requires original transaction, database, actual input and name case")
			}
			input := DescribeTable(scmerToTxContext(a[0]), a[1].String(), a[2], a[3].Bool())
			if input == nil {
				return scm.NewNil()
			}
			return scm.NewAny(input)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "effectful native descriptive-input construction: admit the actual original input and capture immutable name/header data; never a row/table/source grant", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}, {Kind: "any", Label: "public name or already owned native table"}, {Kind: "bool", Label: "ignore table case"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "describe_tables",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 2 || !a[1].IsString() {
				panic("describe_tables requires original transaction and database")
			}
			return DescribeTables(scmerToTxContext(a[0]), a[1].String())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "enumerate the original or accepted native descriptive namespace; no table/row grant", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}}, Return: &scm.TypeDescriptor{Kind: "list"}},
	})
	for _, projection := range []struct {
		name string
		read func(*schemaTableDescriptionInput) scm.Scmer
	}{
		{"describe_columns", DescribeColumns},
		{"describe_constraints", DescribeConstraints},
	} {
		scm.Declare(&en, &scm.Declaration{
			Name: projection.name,
			Fn: func(a ...scm.Scmer) scm.Scmer {
				if len(a) != 1 {
					panic(projection.name + " requires captured descriptive data")
				}
				if a[0].IsNil() {
					return projection.read(nil)
				}
				if a[0].GetTag() != schemaDescriptionInputTag {
					panic(projection.name + " requires an actual descriptive data input")
				}
				input, ok := a[0].Any().(*schemaTableDescriptionInput)
				if !ok || input == nil {
					panic(projection.name + " requires an actual descriptive data input")
				}
				return projection.read(input)
			},
			Type: &scm.TypeDescriptor{Kind: "func", Description: "pure projection of the same captured immutable declaration cut; no lookup, loading, callback or native input authority",
				Params: []*scm.TypeDescriptor{{Kind: "any", Label: "captured descriptive data"}}, Return: &scm.TypeDescriptor{Kind: "list"}},
		})
	}
	scm.Declare(&en, &scm.Declaration{
		Name: "describe_identity",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 1 {
				panic("describe_identity requires captured descriptive data")
			}
			if a[0].IsNil() {
				return scm.NewNil()
			}
			if a[0].GetTag() != schemaDescriptionInputTag {
				panic("describe_identity requires an actual descriptive data input")
			}
			input, ok := a[0].Any().(*schemaTableDescriptionInput)
			if !ok || input == nil {
				panic("describe_identity requires an actual descriptive data input")
			}
			return DescribeIdentity(input)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "pure scalar incarnation data from the same immutable descriptive input; no current lookup or native table/row authority",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "captured descriptive data"}}, Return: &scm.TypeDescriptor{Kind: "string|nil"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "describe_column",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 3 || !a[1].IsString() || !a[2].IsBool() {
				panic("describe_column requires captured descriptive data, column and column case")
			}
			if a[0].IsNil() {
				return scm.NewNil()
			}
			if a[0].GetTag() != schemaDescriptionInputTag {
				panic("describe_column requires an actual descriptive data input")
			}
			input, ok := a[0].Any().(*schemaTableDescriptionInput)
			if !ok || input == nil {
				panic("describe_column requires an actual descriptive data input")
			}
			return DescribeColumn(input, a[1].String(), a[2].Bool())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "pure O(1) lookup in already captured immutable descriptive data; no DB/Tx lookup, admission, locks, loading or accounting",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "captured descriptive data"}, {Kind: "string", Label: "column"}, {Kind: "bool", Label: "ignore column case"}}, Return: &scm.TypeDescriptor{Kind: "list|nil"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "schema_identity",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 2 || !a[1].IsString() {
				panic("schema_identity requires an original transaction and database name")
			}
			return schemaIdentity(scmerToTxContext(a[0]), a[1].String())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "read an existing durable namespace identity under the original definition lease; never loads or adopts a catalog", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}}, Return: &scm.TypeDescriptor{Kind: "string|nil"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "schema_version",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if db := GetDatabase(scm.String(a[0])); db != nil {
				if revision := db.catalog.revision.Load(); revision != nil {
					return scm.NewString(*revision)
				}
			}
			return scm.NewString("")
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "published logical definition revision, without loading or scanning data", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "string", Label: "database"}}, Return: &scm.TypeDescriptor{Kind: "string"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "scan_estimate",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			return scm.NewInt(int64(t.CountEstimate()))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "estimate output row count for a table scan",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
			},
			Return: &scm.TypeDescriptor{Kind: "int"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "table_read_version",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			if t == nil {
				return scm.NewNil()
			}
			return t.contributionReadVersion()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns an opaque native table read version, or nil while a writer prevents a stable stamp",
			Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "table_shard_count",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if a[0].IsNil() {
				return scm.NewInt(0)
			}
			t := TableFromScmer(a[0])
			if t == nil {
				return scm.NewInt(0)
			}
			// The topology is an immutable atomic snapshot. No shard internals
			// are read, and repartitioning cannot invalidate this slice.
			return scm.NewInt(int64(len(t.ActiveShards())))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "return the O(1) active partition count for physical scan costing",
			Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}},
			Return: &scm.TypeDescriptor{Kind: "int"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "table_size_estimate",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			if t != nil {
				if snapshot := t.showColumnsSnapshot.Load(); snapshot != nil && snapshot.metadata.statistics != nil {
					return scm.NewInt(snapshot.metadata.statistics.sizeBytes)
				}
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "published storage size estimate, or nil when unknown; never loads or visits data",
			Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "table_planner_statistics",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if a[0].IsNil() {
				return scm.NewNil()
			}
			return TableFromScmer(a[0]).PlannerStatistics()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "return the immutable O(1) planner-statistics snapshot for a table",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "with_cache_sources",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			if txRequiresQueryLocalCache(currentTx) {
				return scm.Apply(a[3])
			}
			sources := mustScmerSlice(a[1], "cache source tables")
			tables := make([]*table, len(sources))
			callerInput := false
			for i, source := range sources {
				tables[i] = TableFromScmer(source)
				callerInput = callerInput || tables[i].callerRelationScope() != nil
			}
			// A committed lexical source still requires its actual caller input.
			// Maintained computed recipes read independently with nil execution;
			// they cannot consume this source even after its schema commits. Use
			// the existing direct producer before shared rights or cache effects.
			// Its normal readDataContext/beginCallerInput retains and attests the
			// current invocation; a handle alone grants no scope or row authority.
			if callerInput {
				return scm.Apply(a[3])
			}
			ss := SessionStateFromTx(currentTx)
			if ss == nil {
				ss = &scm.SessionState{}
			}
			for _, source := range tables {
				if !source.acquireCacheSourceRights(currentTx) {
					return scm.Apply(a[3])
				}
			}
			sort.Slice(tables, func(i, j int) bool {
				return tables[i].schema.Name+"\x00"+tables[i].Name < tables[j].schema.Name+"\x00"+tables[j].Name
			})
			unlocks := make([]func(), 0, len(tables))
			defer func() {
				for i := len(unlocks) - 1; i >= 0; i-- {
					unlocks[i]()
				}
			}()
			for _, source := range tables {
				unlocks = append(unlocks, acquireTableLock(source, false, true, currentTx, ss, querySeqFromTx(currentTx)))
			}
			return scm.Apply(a[2])
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Description: "run shared cache work under source read locks; transaction-local views use the direct callback",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"}, {Kind: "list", Label: "sources"},
				{Kind: "func", Label: "shared"}, {Kind: "func", Label: "direct"},
			}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "discard_cache_value",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return TableFromScmer(a[1]).discardCacheValue(scmerToTxContext(a[0]),
				scmerSliceToStrings(mustScmerSlice(a[2], "cache coordinate columns")),
				mustScmerSlice(a[3], "cache coordinate values"), scm.String(a[4]), a[5])
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "forget an expected group-cache payload by domain coordinate, preserving other aggregate payloads in the same cell",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"}, {Kind: "table", Label: "cache"},
				{Kind: "list", Label: "columns"}, {Kind: "list", Label: "values"},
				{Kind: "string", Label: "payload"}, {Kind: "any", Label: "expected"},
			}, Return: &scm.TypeDescriptor{Kind: "int"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "prepare_cache",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return TableFromScmer(a[0]).prepareCache(scm.String(a[1]),
				mustScmerSlice(a[2], "preparation domains"),
				mustScmerSlice(a[3], "preparation data sources"), a[4])
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "synchronously prepare a logical cache domain; storage owns preparation lifetime and source-change tracking, returning the recipe result",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "cache"},
				{Kind: "string", Label: "domain"},
				{Kind: "list", Label: "domain_sources"},
				{Kind: "list", Label: "data_sources"},
				{Kind: "func", Label: "prepare", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "previous"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "compile_scan_computed_index",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return compileComputedScanIndex(a[0], scmerSliceToStrings(mustScmerSlice(a[1], "computed index columns")))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "binds runtime constants into a planner-validated computed scan formula",
			Params: []*scm.TypeDescriptor{
				{Kind: "func", Label: "mapper"},
				{Kind: "list", Label: "columns"},
			},
			Return: &scm.TypeDescriptor{Kind: "list"},
		},
	})
	initScanAccessData(&en)

	scm.Declare(&en, &scm.Declaration{
		Name: "scan_selectivity_estimate",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			purpose := filterEstimateCallPurpose(a)
			currentTx := scmerToTxContext(a[0])
			t := TableFromScmer(a[1])
			accessSchema := a[2]
			accessValues := mustScmerSlice(a[3], "scan_selectivity_estimate access values")
			// An explicit compile sample must not coerce opaque bound values while
			// obtaining feedback metadata before its physical-input proof.
			if purpose == filterEstimateCompileLoaded && scm.ToInt(a[6]) != 0 && (!filterSamplePureValues(accessValues) || !filterSamplePureSchema(accessSchema)) {
				return scm.NewNil()
			}
			input := int64(t.CountEstimate())
			// One statistics entrance for reorder, physical costing and cache guards.
			// The key describes the COMPLETE predicate, before residual pruning.
			// Read feedback before touching shards or constructing callback frames.
			// A learned output rate is not an index-hook candidate bound: never label
			// it index_hook_candidates or pretend that a new population was sampled.
			feedbackKey := bindFilterFeedback(mustScmerSlice(accessSchema, "selectivity access schema"), accessValues)
			value, source, known := t.filterSelectivity(feedbackKey)
			// Same-predicate observations (including historical measurements) can
			// replace sampling. A LIKE-length histogram describes OTHER words: it
			// is only a prior and must not suppress an explicitly permitted sample.
			// Metadata-only consumers still receive that prior with its provenance.
			if known && (source != "like_length_histogram" || scm.ToInt(a[6]) == 0) {
				work := t.filterInputSelectivity(feedbackKey)
				workRows := scm.NewNil()
				if !work.IsNil() {
					workRows = scm.NewFloat(float64(input) * work.Float())
				}
				confidence := .9
				if source != "scan_feedback" {
					confidence = .35
				}
				return scm.NewSlice([]scm.Scmer{
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("value"), scm.NewFloat(value)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("filter_input_selectivity"), work}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("filter_input_rows"), workRows}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("confidence"), scm.NewFloat(confidence)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("source"), scm.NewSymbol(source)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("known"), scm.NewBool(true)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewFloat(float64(input) * value)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(0)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(false)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol("feedback")}),
				})
			}
			// Reorder and cheap guards may request metadata only. A miss is unknown,
			// not zero selectivity, and must not initialize an index or load a shard.
			if scm.ToInt(a[6]) == 0 {
				if frequency, frequencySource, ok := t.keyFrequencySelectivity(mustScmerSlice(accessSchema, "frequency access schema"), accessValues); ok {
					confidence := .6
					if frequencySource == "historical_numeric_key_frequency" {
						confidence = .35
					}
					return scm.NewSlice([]scm.Scmer{
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("value"), scm.NewFloat(frequency)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("confidence"), scm.NewFloat(confidence)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("source"), scm.NewSymbol(frequencySource)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("known"), scm.NewBool(true)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewFloat(float64(input) * frequency)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(0)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(false)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol("histogram_prior")}),
					})
				}
				return scm.NewNil()
			}
			var sampling *filterSampleInput
			if purpose == filterEstimateCompileLoaded {
				columns := scmerSliceToStrings(mustScmerSlice(a[4], "condition columns"))
				sampling = newFilterSampleInput(columns, a[5], accessSchema, accessValues)
				if sampling == nil || !sampling.retainLocalSource(t, currentTx) {
					return scm.NewNil()
				}
				defer sampling.releaseLocalSource()
			}
			currentTx, columnInput, finishData := t.readDataContext(currentTx, scanAccess{})
			defer finishData.release()
			conditionCols := scmerSliceToStrings(mustScmerSlice(a[4], "condition columns"))
			condition := a[5]
			if sampling != nil {
				sampling.input = columnInput
				condition = sampling.condition
			}
			limit := scm.ToInt(a[6])
			if limit <= 0 {
				limit = 1024
			}
			shards := columnInput.topology.shards
			if len(shards) == 0 || input == 0 {
				return scm.NewSlice([]scm.Scmer{
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewInt(0)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(false)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(0)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol("exact")}),
				})
			}
			start := 0
			if len(shards) > 1 {
				start = rand.Intn(len(shards))
			}
			// Costing must never depend on whether an auto-index already exists and
			// must not turn planning into a scan of every shard. Sample one randomly
			// selected non-empty shard. An installed index hook makes the same call
			// constant-time and more precise; the generated crossover guard then
			// invalidates a cached choice if that new selectivity changes the winner.
			for offset := range shards {
				shard := shards[(start+offset)%len(shards)]
				if shard == nil {
					continue
				}
				deferred := false
				estimate := func() filteredRowEstimate {
					var release ReadAccess
					if sampling == nil {
						release = shard.GetRead(currentTx, false)
					} else {
						release = shard.getRead(currentTx, shardReadOptions{sampling: sampling})
					}
					if release.shard == nil {
						deferred = true
						return filteredRowEstimate{}
					}
					shard = release.shard
					defer release.Release()
					return shard.EstimateFilteredRows(conditionCols, condition, limit, currentTx, accessSchema, accessValues, columnInput, sampling)
				}()
				if deferred || estimate.deferred {
					return scm.NewNil()
				}
				if estimate.examined == 0 {
					continue
				}
				if estimate.population == "index_hook_candidates" && estimate.examined > 0 {
					estimatedRows := input * estimate.rows / estimate.examined
					return scm.NewSlice([]scm.Scmer{
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewInt(estimatedRows)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(false)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(estimate.examined)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol(estimate.population)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol(estimate.coverage)}),
					})
				}
				// An ordinary index range examines only matching candidates. Its
				// candidate count is the numerator of a shard sample, not the sample
				// population itself. Scale it by the selected shard's visible row
				// universe; using examined here turns every exact equality range into
				// an apparent 100%-selective predicate.
				if estimate.population == "index_candidates" && estimate.universe > 0 {
					coverage := estimate.coverage
					if len(shards) > 1 {
						coverage = "sampled"
					}
					return scm.NewSlice([]scm.Scmer{
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewInt(estimate.rows)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(estimate.capped)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(estimate.universe)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol(coverage)}),
					})
				}
				return scm.NewSlice([]scm.Scmer{
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewInt(estimate.rows)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(estimate.capped)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(estimate.examined)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol("sampled")}),
				})
			}
			// All active shards were empty snapshots. The table estimate may include
			// concurrent deltas; keep the estimate unknown rather than claiming zero.
			return scm.NewSlice([]scm.Scmer{
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("rows"), scm.NewInt(0)}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("capped"), scm.NewBool(true)}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("sampled"), scm.NewInt(0)}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("input"), scm.NewInt(input)}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("population"), scm.NewSymbol("table_rows")}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("coverage"), scm.NewSymbol("lower_bound")}),
			})
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "central filter statistics: learned selectivity first, otherwise one-shard/index estimate when sampling is allowed; feedback rates and index candidate bounds retain distinct coverage",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table", Label: "table"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("condition_cols", "columns passed to the selectivity predicate"),
				scanCallback("condition", "predicate sampled to estimate matching rows", "bool", "true when the sampled row matches"),
				{Kind: "number", Label: "max_rows", Description: "0 reads metadata only and returns nil on a miss; positive values bound fallback sampling"},
				{Kind: "symbol", Label: "purpose", Optional: true, Description: "compile_loaded_input requests effect-free loaded local sampling; unproved input returns unknown"},
			},
			Return: &scm.TypeDescriptor{Kind: "any"}, HasSideEffects: true,
		},
		Optimize: optimizeScanSelectivity,
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "table_empty?",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			t := TableFromScmer(a[1])
			return scm.NewBool(!t.scanExists(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
				nil, scm.NewBool(true)))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns true when the actual transaction view contains no visible rows",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "table", Label: "table"}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_recset",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			accessSchema := a[2]
			accessValues := mustScmerSlice(a[3], "scan_recset access values")
			filtercols := scmerSliceToStrings(mustScmerSlice(a[4], "filterColumns"))
			if a[1].IsCustom(TagRecSet) {
				return NewRecSetScmer(RecSetFromScmer(a[1]).filterToRecSet(currentTx, filtercols, a[5], accessSchema, accessValues))
			}
			t := TableFromScmer(a[1])
			if len(a) == 7 && sharedClusterSource(t) {
				columns := scmerSliceToStrings(mustScmerSlice(a[6], "projection columns"))
				if len(columns) == 0 {
					panic("empty projection columns")
				}
				return t.scanProjectedKeys(currentTx, accessSchema, accessValues, filtercols, a[5], columns)
			}
			return NewRecSetScmer(t.scanRecSet(currentTx, accessSchema, accessValues, filtercols, a[5]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "builds a query-local record-set handle from one table scan, or -- when given an existing recset instead of a table -- narrows that recset to the members which also satisfy filter, re-evaluating filter only over its existing membership. The latter is the cheap way to AND a further (possibly subscan-heavy) condition onto an already-narrowed recset without re-touching rows outside it (e.g. evaluating an expensive correlated check only over the rows a cheap selective filter already narrowed a table down to). A row set can be scanned like a table. With projection, only union, key lookup and key projection are valid consumers",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "any", Label: "table", Description: "a table, or an existing recset to narrow further"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", scanFilterColumnsDesc),
				scanCallback("filter", "lambda function that decides whether a row enters the recset", "bool", "true when the row belongs in the recset"),
				{Kind: "list", Label: "projection", Optional: true, Description: "key columns for a consumer restricted to union, key lookup and key projection. Permits projection before row identities leave the shard"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset|projected_keys"},
		},
		Optimize: optimizeScanExists,
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "collect_recset",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return NewRecSetScmer(collectRecSet(scmerToTxContext(a[0]), TableFromScmer(a[1]), a[2]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "drains a local native record-reference producer and returns the distinct target identities as an immutable query-local RecSet; the supplied collector callback expires when the producer returns",
			Params:      []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "table", Label: "target"}, {Kind: "func", Label: "producer", NoEscape: true}},
			Return:      &scm.TypeDescriptor{Kind: "recset"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_count",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scm.NewInt(RecSetFromScmer(a[0]).count)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the number of currently stored recids in a query-local recset",
			Params: []*scm.TypeDescriptor{
				{Kind: "recset", Label: "recset"},
			},
			Return: &scm.TypeDescriptor{Kind: "int"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_project_join",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			sourceKeyCols := scmerSliceToStrings(mustScmerSlice(a[2], "sourceKeyColumns"))
			target := TableFromScmer(a[3])
			targetKeyCols := scmerSliceToStrings(mustScmerSlice(a[4], "targetKeyColumns"))
			return NewRecSetScmer(projectJoin(currentTx, a[1], sourceKeyCols, target, targetKeyCols))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "projects a source recset through key columns into a query-local target-table recset",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "recset|projected_keys", Label: "source_recset"},
				{Kind: "list", Label: "source_key_columns"},
				{Kind: "table", Label: "target_table"},
				{Kind: "list", Label: "target_key_columns"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_key_index",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])

			sourceKeyCols := scmerSliceToStrings(mustScmerSlice(a[2], "sourceKeyColumns"))
			if len(sourceKeyCols) == 0 {
				panic("recset_key_index requires at least one key column")
			}
			if len(a) != 4 {
				panic("recset_key_index requires an explicit key identity mode")
			}
			if scm.String(a[3]) == "join" {
				keys := sourceProjectKeys(currentTx, a[1], sourceKeyCols)
				return keys.lookupPredicate()
			}
			if a[1].IsCustom(tagProjectedKeys) {
				panic("incompatible projected key columns")
			}
			if scm.String(a[3]) != "group" {
				panic("recset_key_index: unknown key identity mode")
			}
			source := RecSetFromScmer(a[1])
			identity := newRecSetKeyIdentity(source.table, sourceKeyCols, currentTx)
			keys := source.collectKeys(currentTx, sourceKeyCols, SessionStateFromTx(currentTx), identity)
			return scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				if len(values) != keys.width {
					panic("recset key lookup received the wrong number of key values")
				}
				return scm.NewBool(keys.contains(values))
			})
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "builds an immutable lookup function for key columns of the rows contained in a query-local recset",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context used while reading source keys"},
				{Kind: "recset|projected_keys", Label: "source_recset"},
				{Kind: "list", Label: "source_key_columns"},
				{Kind: "string", Label: "identity", Description: "join drops NULL tuples; group retains NULL tuples as equal and uses declared column collations"},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "lookup", Description: "tests whether the recset contains a row with the supplied composite key", Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "key", Description: "one value for each source key column, in the same order", Variadic: true},
			}, Return: &scm.TypeDescriptor{Kind: "bool", Label: "present", Description: "whether the composite key occurs in the recset"}},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_recmap",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			accessValues := mustScmerSlice(a[3], "scan_recmap access values")
			filterCols := scmerSliceToStrings(mustScmerSlice(a[4], "scan_recmap filter columns"))
			mapCols := scmerSliceToStrings(mustScmerSlice(a[6], "scan_recmap map columns"))
			target := TableFromScmer(a[8])
			return NewRecMapScmer(scanRecMap(currentTx, a[1], a[2], accessValues, filterCols, a[5], mapCols, a[7], target))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "scans a table or existing RecSet and builds an immutable query-local mapping from each accepted source record to the optional target record returned by mapFn",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context used for source and target visibility"},
				{Kind: "table|recset", Label: "source", Description: "table or exact pruned source domain"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static source access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", scanFilterColumnsDesc),
				scanCallback("filter", "lambda deciding whether a source row enters the RecMap domain", "bool", "true when the source row belongs in the RecMap"),
				columnList("mapColumns", "source columns passed to mapFn after filtering"),
				{Kind: "func", Label: "mapFn", NoEscape: true, CrossGoroutine: true, Description: "called on bounded batches of accepted source tuples, concurrently across source shards; returns a parallel list of target record-refs or nil"},
				{Kind: "table", Label: "targetTable", Description: "target relation owning every non-nil record-ref and defining an empty RecMap image"},
			},
			Return: &scm.TypeDescriptor{Kind: "recmap"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_equi_first_mapper",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return newRecMapEquiFirstMapper(scmerToTxContext(a[0]), TableFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "recmap target key columns")), a[3])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a query-local batch mapper for equality-correlated 0..1 target lookups; distinct source keys share one target projection",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "table", Label: "targetTable"},
				{Kind: "list", Label: "targetKeyColumns"},
				{Kind: "func|nil", Label: "sourceKeyMapper"},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "mapFn"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_equi_first_of_mapper",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			rawAlternatives := mustScmerSlice(a[2], "recmap target key alternatives")
			alternatives := make([][]string, len(rawAlternatives))
			for i, raw := range rawAlternatives {
				alternatives[i] = scmerSliceToStrings(mustScmerSlice(raw, "recmap target key alternative"))
			}
			return newRecMapEquiFirstOfMapper(scmerToTxContext(a[0]), TableFromScmer(a[1]), alternatives, a[3])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a query-local batch mapper for equality-correlated 0..1 lookups with alternative target key layouts",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "table", Label: "targetTable"},
				{Kind: "list", Label: "targetKeyAlternatives"},
				{Kind: "func|nil", Label: "sourceKeyMapper"},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "mapFn"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_hash_first_of_mapper",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return newRecMapHashFirstOfMapper(scmerToTxContext(a[0]), TableFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "recmap target callback columns")), a[3], a[4])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a query-local batch mapper by evaluating computed target-key alternatives once per target row",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "table", Label: "targetTable"},
				{Kind: "list", Label: "targetCallbackColumns"},
				{Kind: "func", Label: "targetKeyMapper", NoEscape: true},
				{Kind: "func|nil", Label: "sourceKeyMapper"},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "mapFn"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_range_first_mapper",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return newRecMapRangeFirstMapper(scmerToTxContext(a[0]), TableFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "recmap target point columns")),
				scm.String(a[3]), scm.String(a[4]), a[5])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a query-local batch mapper for an ordered range lookup within equality point-key partitions",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "table", Label: "targetTable"},
				{Kind: "list", Label: "targetPointColumns"},
				{Kind: "string", Label: "targetRangeColumn"},
				{Kind: "string", Label: "relation"},
				{Kind: "func|nil", Label: "sourceKeyMapper"},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "mapFn"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_value_mapper",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return newRecMapValueMapper(scmerToTxContext(a[0]), RecMapFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "recmap value columns")), a[3], a[4])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "materializes values reached through an immutable query-local RecMap in shard batches and returns a lock-free source-record lookup",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "recmap", Label: "mapping"},
				{Kind: "list", Label: "targetColumns"},
				{Kind: "func", Label: "mapper", NoEscape: true},
				{Kind: "func", Label: "ifNull", NoEscape: true},
			},
			Return: &scm.TypeDescriptor{Kind: "func", Label: "lookup"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_extend",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return NewRecMapScmer(extendRecMap(scmerToTxContext(a[0]), RecMapFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "recmap source columns")),
				scmerSliceToStrings(mustScmerSlice(a[3], "recmap previous target columns")),
				a[4], TableFromScmer(a[5])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "immutably extends a query-local mapping using original-source and previously reached target columns",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx"},
				{Kind: "recmap", Label: "previousMapping"},
				{Kind: "list", Label: "sourceColumns"},
				{Kind: "list", Label: "previousTargetColumns"},
				{Kind: "func", Label: "mapFn", NoEscape: true},
				{Kind: "table", Label: "targetTable"},
			},
			Return: &scm.TypeDescriptor{Kind: "recmap"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_image",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			return NewRecSetScmer(RecMapFromScmer(a[0]).image())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the distinct non-NULL target rows reached by a query-local RecMap",
			Params: []*scm.TypeDescriptor{{Kind: "recmap", Label: "recmap"}},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_compose",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			return NewRecMapScmer(composeRecMaps(RecMapFromScmer(a[0]), RecMapFromScmer(a[1])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "composes two compatible query-local RecMaps while preserving the first map's source domain",
			Params: []*scm.TypeDescriptor{
				{Kind: "recmap", Label: "source_to_intermediate"},
				{Kind: "recmap", Label: "intermediate_to_target"},
			},
			Return: &scm.TypeDescriptor{Kind: "recmap"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_union",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			values := mustScmerSlice(a[1], "recsets")
			if len(values) > 0 && values[0].IsCustom(tagProjectedKeys) {
				return unionProjectedKeys(values)
			}
			recsets := make([]*recSet, 0, len(values))
			for _, value := range values {
				recsets = append(recsets, RecSetFromScmer(value))
			}
			return NewRecSetScmer(recSetUnion(currentTx, recsets))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "combines query-local recsets from the same table and removes duplicate record IDs or duplicate projected tuples",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "current query transaction used for cancellation and parallelism limits"},
				{Kind: "list", Label: "recsets"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset|projected_keys"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_intersect",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			values := mustScmerSlice(a[1], "recsets")
			recsets := make([]*recSet, 0, len(values))
			for _, value := range values {
				recsets = append(recsets, RecSetFromScmer(value))
			}
			return NewRecSetScmer(recSetIntersect(currentTx, recsets))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "intersects query-local recsets from the same table",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "current query transaction used for cancellation and parallelism limits"},
				{Kind: "list", Label: "recsets"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_difference",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			values := mustScmerSlice(a[1], "recsets")
			recsets := make([]*recSet, 0, len(values))
			for _, value := range values {
				recsets = append(recsets, RecSetFromScmer(value))
			}
			return NewRecSetScmer(recSetDifference(currentTx, recsets))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the records from the first query-local recset which occur in none of the following same-table recsets",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "current query transaction used for cancellation and parallelism limits"},
				{Kind: "list", Label: "recsets"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recset_not",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			return NewRecSetScmer(recSetNot(scmerToTxContext(a[0]), RecSetFromScmer(a[1])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the complement of a query-local recset relative to the currently visible rows of its base table",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "current query transaction used to build the visible complement"},
				{Kind: "recset", Label: "recset"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_exists",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			accessSchema := a[2]
			accessValues := mustScmerSlice(a[3], "scan_exists access values")
			filtercols := scmerSliceToStrings(mustScmerSlice(a[4], "filterColumns"))
			tableArg := a[1]
			if list, ok := scmerSlice(tableArg); ok {
				currentTx.checkQueryCancellation()
				access := bindListScanAccess(accessSchema, accessValues)
				filterfn := scm.PrepareSerialProc(a[5])
				filterparams := make([]scm.Scmer, len(filtercols))
				for _, val := range list {
					row := mustScmerSlice(val, "scan_exists list row")
					ds := dataset(row)
					if !access.matches(ds) {
						continue
					}
					for i, col := range filtercols {
						filterparams[i], _ = ds.GetI(col)
					}
					if scm.ToBool(filterfn.Call(filterparams)) {
						return scm.NewBool(true)
					}
				}
				return scm.NewBool(false)
			}
			if tableArg.IsCustom(TagRecSet) {
				return scm.NewBool(RecSetFromScmer(tableArg).scanExists(currentTx, accessSchema, accessValues, filtercols, a[5]))
			}
			t := TableFromScmer(tableArg)
			return scm.NewBool(t.scanExistsFrom(currentTx, nil, accessSchema, accessValues, filtercols, a[5]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns true if a table contains at least one visible row matching the given filter; uses scan boundary analysis without map/reduce setup",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table|list|recset", Label: "table"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", scanFilterColumnsDesc),
				scanCallback("filter", "lambda function that decides whether a row exists", "bool", "true when the row satisfies the existence test"),
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
		Optimize: optimizeScanExists,
	})

	scm.Declare(&en, &scm.Declaration{
		Name:       "scan_count",
		VectorFold: scm.JITFoldCount,
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scm.NewInt(a[0].Int() + 1)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "planner-selected fused COUNT(*) map-reducer",
			Params: []*scm.TypeDescriptor{
				{Kind: "int", Label: "accumulator", Description: "current row count"},
			},
			Return: &scm.TypeDescriptor{Kind: "int", Label: "accumulator", Description: "row count incremented by one"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "scan_lookup",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return executeCompiledScanLookup(
				TableFromScmer(a[1]), scmerToTxContext(a[0]), a[2], a[3])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "executes a planner-compiled exact-prefix scan using a persistent schema and flat runtime values",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context used for visibility"},
				{Kind: "table", Label: "table"},
				{Kind: "list", NoEscape: true, CrossGoroutine: true, Label: "schema", Description: "static scan_access schema containing access, projection, and consumer layout"},
				{Kind: "list", NoEscape: true, CrossGoroutine: true, Label: "values", Description: "flat runtime match values followed by an optional mapper"},
			},
			Return: &scm.TypeDescriptor{Kind: "any", Description: "projected scalar, mapped scalar, or boolean existence result"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "scan",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			layout := scanLayout(a)
			accessSchema := a[layout.accessSchemaIdx]
			accessValues := mustScmerSlice(a[layout.accessValuesIdx], "scan access values")
			filtercols := scmerSliceToStrings(mustScmerSlice(a[layout.filterColsIdx], "filterColumns"))
			mapcols := scmerSliceToStrings(mustScmerSlice(a[layout.mapColsIdx], "mapColumns"))
			tableArg := a[layout.tableIdx]
			isOuter := len(a) > layout.outerIdx && scm.ToBool(a[layout.outerIdx])

			if list, ok := scmerSlice(tableArg); ok {
				layout.tx.checkQueryCancellation()
				access := bindListScanAccess(accessSchema, accessValues)
				neutral := scm.NewNil()
				if len(a) > layout.neutralIdx {
					neutral = a[layout.neutralIdx]
				}
				result := scm.ApplyOnce(neutral, nil)
				filterfn := scm.PrepareSerialProc(a[layout.filterFnIdx])
				filterparams := make([]scm.Scmer, len(filtercols))
				mapReduceFn := scm.PrepareSerialProc(a[layout.mapReduceIdx])
				mapReduceParams := make([]scm.Scmer, len(mapcols)+1)
				hadValue := false
				for _, val := range list {
					row := mustScmerSlice(val, "scan list row")
					ds := dataset(row)
					if !access.matches(ds) {
						continue
					}
					for i, col := range filtercols {
						filterparams[i], _ = ds.GetI(col)
					}
					if !scm.ToBool(filterfn.Call(filterparams)) {
						continue
					}
					hadValue = true
					mapReduceParams[0] = result
					for i, col := range mapcols {
						mapReduceParams[i+1], _ = ds.GetI(col)
					}
					result = mapReduceFn.Call(mapReduceParams)
				}
				if !hadValue && isOuter {
					mapReduceParams[0] = result
					for i := 1; i < len(mapReduceParams); i++ {
						mapReduceParams[i] = scm.NewNil()
					}
					result = mapReduceFn.Call(mapReduceParams)
				}
				if len(a) > layout.combineIdx && !a[layout.combineIdx].IsNil() {
					combineFn := scm.PrepareSerialProc(a[layout.combineIdx])
					base := scm.ApplyOnce(neutral, nil)
					result = combineFn.Call([]scm.Scmer{base, result})
				}
				return result
			}

			if tableArg.IsCustom(TagRecSet) {
				rs := RecSetFromScmer(tableArg)
				neutral := scm.NewNil()
				if len(a) > layout.neutralIdx {
					neutral = a[layout.neutralIdx]
				}
				combine := scm.NewNil()
				if len(a) > layout.combineIdx {
					combine = a[layout.combineIdx]
				}
				return rs.scan(layout.tx, accessSchema, accessValues, filtercols, a[layout.filterFnIdx], mapcols, a[layout.mapReduceIdx], neutral, combine, isOuter, layout.producerInput)
			}

			neutral := scm.NewNil()
			if len(a) > layout.neutralIdx {
				neutral = a[layout.neutralIdx]
			}
			combine := scm.NewNil()
			if len(a) > layout.combineIdx {
				combine = a[layout.combineIdx]
			}
			if !tableArg.IsCustom(TagTable) {
				if target, ok := tableArg.Any().(*privateTableInput); ok {
					if layout.producerInput != nil || !privateReductionColumns(filtercols, mapcols) {
						panic("private reduction requires a read input")
					}
					return target.call(layout.tx, "private_reduce", accessSchema, a[3], a[4], a[5], a[6], a[7], neutral, combine, scm.NewBool(isOuter))
				}
			}
			t := TableFromScmer(tableArg)
			return t.scanWithBatchFrom(layout.tx, nil, accessSchema, accessValues, scanAccess{producerInput: layout.producerInput}, filtercols, a[layout.filterFnIdx], mapcols,
				a[layout.mapReduceIdx], neutral, combine, isOuter, 0, nil)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "does an unordered parallel filtered reduction on a single table and returns the reduced result",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility and mutations; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table|list|recset", Label: "table", Description: "table handle, query-local recset, or a list for temporary data"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", scanFilterColumnsDesc),
				scanCallback("filter", "lambda function that decides whether a dataset is passed to the map phase. Equality and range comparisons may be translated into indexed scans", "bool", "true when the row proceeds to map"),
				columnList("mapReduceColumns", scanMapColumnsDesc),
				scanCallback("mapReduce", "lambda (accumulator columns...) returning the next accumulator; it may also use documented pseudo columns for mutations or result output", "any", "updated accumulator"),
				{Kind: "any", Label: "neutral", Description: "(optional) neutral accumulator, otherwise nil is assumed", Optional: true},
				reducer("combine", "optional reducer combining shard-local accumulators"),
				{Kind: "bool", Label: "isOuter", Description: "(optional) if true, call mapReduce once with the neutral accumulator and NULL columns when there are no hits", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
		Optimize: optimizeScan,
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_batch",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			layout := scanLayout(a)
			accessSchema := a[layout.accessSchemaIdx]
			accessValues := mustScmerSlice(a[layout.accessValuesIdx], "scan_batch access values")
			filtercols := scmerSliceToStrings(mustScmerSlice(a[layout.filterColsIdx], "filterColumns"))
			mapcols := scmerSliceToStrings(mustScmerSlice(a[layout.mapColsIdx], "mapColumns"))
			stride := int(scm.ToInt(a[layout.strideIdx]))
			batchdata := mustScmerSlice(a[layout.batchDataIdx], "batchdata")
			tableArg := a[layout.tableIdx]
			// scan_batch inserts stride+batchdata between mapReduce and neutral.
			const sbShift = 2
			isOuter := len(a) > layout.outerIdx+sbShift && scm.ToBool(a[layout.outerIdx+sbShift])

			if list, ok := scmerSlice(tableArg); ok {
				layout.tx.checkQueryCancellation()
				access, valid := scanAccessFromScheme(accessSchema, accessValues, nil)
				if !valid {
					panic("invalid list scan_batch access schema")
				}
				neutral := scm.NewNil()
				if len(a) > layout.neutralIdx+sbShift {
					neutral = a[layout.neutralIdx+sbShift]
				}
				result := scm.ApplyOnce(neutral, nil)
				filterfn := scm.PrepareSerialProc(a[layout.filterFnIdx])
				filterparams := make([]scm.Scmer, len(filtercols))
				mapReduceFn := scm.PrepareSerialProc(a[layout.mapReduceIdx])
				mapReduceParams := make([]scm.Scmer, len(mapcols)+1)
				hadValue := false
				batchCount := 0
				if stride > 0 {
					batchCount = len(batchdata) / stride
				}
				for batchid := 0; batchid < batchCount; batchid++ {
					if access.impossibleBatch(stride, batchdata, batchid) {
						continue
					}
					matcher := prepareListScanAccess(access.withBatch(stride, batchdata, batchid), batchdata[batchid*stride:(batchid+1)*stride])
					for _, val := range list {
						row := mustScmerSlice(val, "scan_batch list row")
						ds := dataset(row)
						if !matcher.matches(ds) {
							continue
						}
						for i, col := range filtercols {
							if subidx, ok := parseBatchPseudoColName(col); ok {
								filterparams[i] = batchdata[batchid*stride+subidx]
							} else {
								filterparams[i], _ = ds.GetI(col)
							}
						}
						if !scm.ToBool(filterfn.Call(filterparams)) {
							continue
						}
						hadValue = true
						mapReduceParams[0] = result
						for i, col := range mapcols {
							if subidx, ok := parseBatchPseudoColName(col); ok {
								mapReduceParams[i+1] = batchdata[batchid*stride+subidx]
							} else {
								mapReduceParams[i+1], _ = ds.GetI(col)
							}
						}
						result = mapReduceFn.Call(mapReduceParams)
					}
				}
				if !hadValue && isOuter {
					mapReduceParams[0] = result
					for i := 1; i < len(mapReduceParams); i++ {
						mapReduceParams[i] = scm.NewNil()
					}
					result = mapReduceFn.Call(mapReduceParams)
				}
				if len(a) > layout.combineIdx+sbShift && !a[layout.combineIdx+sbShift].IsNil() {
					combineFn := scm.PrepareSerialProc(a[layout.combineIdx+sbShift])
					base := scm.ApplyOnce(neutral, nil)
					result = combineFn.Call([]scm.Scmer{base, result})
				}
				return result
			}

			var source *recSet
			var t *table
			if tableArg.IsCustom(TagRecSet) {
				source = RecSetFromScmer(tableArg)
				t = source.table
			} else {
				t = TableFromScmer(tableArg)
			}

			neutral := scm.NewNil()
			if len(a) > layout.neutralIdx+sbShift {
				neutral = a[layout.neutralIdx+sbShift]
			}
			combine := scm.NewNil()
			if len(a) > layout.combineIdx+sbShift {
				combine = a[layout.combineIdx+sbShift]
			}
			return t.scanWithBatchFrom(layout.tx, source, accessSchema, accessValues, scanAccess{producerInput: layout.producerInput}, filtercols, a[layout.filterFnIdx], mapcols, a[layout.mapReduceIdx], neutral, combine, isOuter, stride, batchdata)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "does an unordered parallel filtered reduction on a single table using batchdata-backed #N pseudo columns and returns the reduced result",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility and mutations; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table|list|recset", Label: "table", Description: "table handle, query-local recset, or a list for temporary data"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema with optional batch slots", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", "columns passed to filter; #0, #1, ... address batchdata slots"),
				scanCallback("filter", "lambda function that decides whether a dataset is passed to the map phase", "bool", "true when this table row and batch row proceed to map"),
				columnList("mapReduceColumns", "columns passed after the accumulator; #0, #1, ... address batchdata slots"),
				scanCallback("mapReduce", "lambda (accumulator columns...) returning the next accumulator", "any", "updated accumulator"),
				{Kind: "int", Label: "stride", Description: "number of batchdata entries per batch row"},
				{Kind: "list", Label: "batchdata", Description: "flat batch buffer accessed via #N pseudo columns", Element: &scm.TypeDescriptor{Kind: "any", Label: "slot", Description: "one batch value; every stride consecutive slots form a batch row"}},
				{Kind: "any", Label: "neutral", Description: "(optional) neutral accumulator, otherwise nil is assumed", Optional: true},
				reducer("combine", "optional reducer combining shard-local accumulators"),
				{Kind: "bool", Label: "isOuter", Description: "(optional) if true, in case of no hits, call map once anyway with NULL values", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
		Optimize: optimizeScanBatch,
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_order_recset",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			source := scanOrderTableSpec{producerInput: producerInputFromScmer(a[0])}
			if a[1].IsCustom(TagRecSet) {
				source.recset = RecSetFromScmer(a[1])
			} else {
				source.table = TableFromScmer(a[1])
			}
			source.accessSchema = a[2]
			source.accessValues = mustScmerSlice(a[3], "scan_order_recset access values")
			sortcols := mustScmerSlice(a[4], "scan_order_recset sort columns")
			sortdirs := scanSortDirections(mustScmerSlice(a[5], "scan_order_recset sort directions"))
			return NewRecSetScmer(scanOrderRecSet(currentTx, source, sortcols, sortdirs,
				scm.ToInt(a[6]), scm.ToInt(a[7])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "selects an exact query-local ordered OFFSET/LIMIT window as an unordered RecSet, without projecting result columns; a later scan_order can restore the same sort order",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "query transaction"},
				{Kind: "table|recset", Label: "table_or_recset", Description: "visible source domain"},
				{Kind: "list", Label: "accessSchema", Description: "static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "runtime scan access values", NoEscape: true, CrossGoroutine: true},
				sortColumnList("sortcols", "direct source columns defining the ordered window"),
				sortDirectionList("sortdirs", "one direction per sort column"),
				{Kind: "number", Label: "offset", Description: "first selected row"},
				{Kind: "number", Label: "limit", Description: "finite maximum number of selected rows"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "recmap_order_recset",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			mapping := RecMapFromScmer(a[1])
			sides := scmerSliceToStrings(mustScmerSlice(a[2], "recmap_order_recset sort sides"))
			columns := scmerSliceToStrings(mustScmerSlice(a[3], "recmap_order_recset sort columns"))
			directions := scanSortDirections(mustScmerSlice(a[4], "recmap_order_recset sort directions"))
			return NewRecSetScmer(mapping.orderRecSet(scmerToTxContext(a[0]), sides, columns,
				directions, scm.ToInt(a[5]), scm.ToInt(a[6])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "selects an exact query-local source window ordered by source or RecMap-target columns",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "query transaction"},
				{Kind: "recmap", Label: "mapping", Description: "query-local source-to-target mapping"},
				{Kind: "list", Label: "sortSides", Description: "source or target for every ORDER term"},
				columnList("sortColumns", "physical source or target columns defining the window"),
				sortDirectionList("sortdirs", "one direction per sort column"),
				{Kind: "number", Label: "offset", Description: "first selected source row"},
				{Kind: "number", Label: "limit", Description: "finite maximum number of selected source rows"},
			},
			Return: &scm.TypeDescriptor{Kind: "recset"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_order_batch_accept",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			tableArg := a[1]
			accessSchema := a[2]
			accessValues := mustScmerSlice(a[3], "scan_order_batch_accept access values")
			batchFilter := a[4]
			sortcolsVals := mustScmerSlice(a[5], "sortcols")
			sortdirsVals := mustScmerSlice(a[6], "sortdirs")
			sortdirs := scanSortDirections(sortdirsVals)
			limitPartitionCols := scm.ToInt(a[7])
			offset := scm.ToInt(a[8])
			limit := scm.ToInt(a[9])
			mapcols := scmerSliceToStrings(mustScmerSlice(a[10], "mapColumns"))
			mapReduce := a[11]
			neutral := scm.NewNil()
			if len(a) > 12 {
				neutral = a[12]
			}
			isOuter := len(a) > 13 && scm.ToBool(a[13])
			notFoundValue := neutral
			if len(a) > 14 {
				notFoundValue = a[14]
			}
			source := scanOrderTableSpec{producerInput: producerInputFromScmer(a[0])}
			if tableArg.IsCustom(TagRecSet) {
				source.recset = RecSetFromScmer(tableArg)
			} else {
				source.table = TableFromScmer(tableArg)
			}
			source.accessSchema, source.accessValues = accessSchema, accessValues
			return scanOrderBatchAccept(currentTx, source, batchFilter, sortcolsVals, sortdirs,
				limitPartitionCols, offset, limit, mapcols, mapReduce, neutral, isOuter, notFoundValue)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "incrementally scans a table or existing RecSet in scan_order order and applies a RecSet batch filter before OFFSET/LIMIT and the fused map-reducer. The first candidate RecSet contains offset+limit rows; if too few rows are accepted, subsequent disjoint batches contain twice as many candidates until the accepted limit is satisfied or the input is exhausted. batchFilter is called as (batchFilter input_recset) and must return an exact subset RecSet of the same base table and transaction. A simple batchFilter may call (scan_recset tx input_recset filterColumns realFilter); complex filters may project input_recset to another table, apply search/ACL scans and project the result back to the input table. The returned RecSet is used only as a membership mask against the already ordered candidate vector, so output order is preserved without scanning the unordered RecSet again. For non-unique ORDER BY values, include an explicit unique tie-breaker. sortcols/sortdirs may both be empty; that path greedily collects candidates without sorting. limitPartitionCols is present for scan_order signature compatibility and currently must be 0",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context used consistently by the candidate scan and every batch filter operation; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table|recset", Label: "table_or_recset", Description: "base table or complete existing query-local RecSet from which ordered candidate batches are drawn"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				{Kind: "func", NoEscape: true, Label: "batchFilter", Description: "function (lambda (input_recset) accepted_recset). It may naively narrow input_recset with scan_recset, or run arbitrary RecSet projections/search/ACL operations and project back. It must return a same-table, same-transaction subset of input_recset", Params: []*scm.TypeDescriptor{{Kind: "recset", Label: "input_recset"}}, Return: &scm.TypeDescriptor{Kind: "recset"}},
				sortColumnList("sortcols", "same as scan_order: columns or computed sort functions. Include a unique tie-breaker for a total repeatable order; use an empty list for greedy unsorted collection"),
				sortDirectionList("sortdirs", "same as scan_order: one relation per sort column; must also be empty when sortcols is empty"),
				{Kind: "number", Label: "limitPartitionCols", Description: "reserved for scan_order signature compatibility; currently must be 0"},
				{Kind: "number", Label: "offset", Description: "number of batch-filter-accepted rows to skip; it is not the number of driver candidates already examined"},
				{Kind: "number", Label: "limit", Description: "finite maximum number of accepted rows passed to mapReduce; the initial candidate batch size is offset+limit and doubles for every subsequent batch"},
				columnList("mapReduceColumns", scanOrderMapColumnsDesc),
				scanCallback("mapReduce", "same (accumulator columns...) callback contract as scan_order", "any", "updated accumulator"),
				{Kind: "any", Label: "neutral", Description: "optional neutral accumulator; defaults to nil", Optional: true},
				{Kind: "bool", Label: "isOuter", Description: "optional scan_order-compatible outer behavior: call mapReduce once with NULL columns when no row is accepted", Optional: true},
				{Kind: "any", Label: "notFoundValue", Description: "optional result when no accepted row reaches mapReduce and isOuter is false; defaults to neutral", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
		Optimize: optimizeScanOrderBatchAccept,
	})
	scanOrderDeclaration := &scm.Declaration{
		Name: "scan_order",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			layout := scanLayout(a)
			accessSchema := a[layout.accessSchemaIdx]
			accessValues := mustScmerSlice(a[layout.accessValuesIdx], "scan_order access values")
			filtercols := scmerSliceToStrings(mustScmerSlice(a[layout.filterColsIdx], "filterColumns"))
			sortcolsVals := mustScmerSlice(a[layout.sortColsIdx], "sortcols")
			sortdirsVals := mustScmerSlice(a[layout.sortDirsIdx], "sortdirs")
			limitPartitionCols := scm.ToInt(a[layout.partColsIdx])
			mapcols := scmerSliceToStrings(mustScmerSlice(a[layout.limitIdx+1], "mapColumns"))
			tableArg := a[layout.tableIdx]

			neutral := scm.NewNil()
			if len(a) > layout.limitIdx+3 {
				neutral = a[layout.limitIdx+3]
			}

			sortdirs := scanSortDirections(sortdirsVals)

			isOuter := len(a) > layout.limitIdx+4 && scm.ToBool(a[layout.limitIdx+4])
			notFoundValue := neutral
			if len(a) > layout.limitIdx+5 {
				notFoundValue = a[layout.limitIdx+5]
			}
			postOrderCols := []string(nil)
			postOrderFilter := scm.NewNil()
			if len(a) > layout.limitIdx+7 {
				postOrderCols = scmerSliceToStrings(mustScmerSlice(a[layout.limitIdx+6], "postOrderFilterColumns"))
				postOrderFilter = a[layout.limitIdx+7]
			}
			// TODO(planner-scalability): remove list-backed relational scans after
			// metadata/RDF callers use physical scan sources. Query plans must never
			// materialize cardinality-dependent rows into SCM lists.
			if list, ok := scmerSlice(tableArg); ok {
				layout.tx.checkQueryCancellation()
				access := bindListScanAccess(accessSchema, accessValues)
				result := scm.ApplyOnce(neutral, nil)
				filterfn := scm.PrepareSerialProc(a[layout.filterFnIdx])
				filterparams := make([]scm.Scmer, len(filtercols))
				mapReduceFn := scm.PrepareSerialProc(a[layout.limitIdx+2])
				mapReduceParams := make([]scm.Scmer, len(mapcols)+1)
				var postOrderFn scm.SerialProc
				postOrderParams := make([]scm.Scmer, len(postOrderCols))
				if !postOrderFilter.IsNil() {
					postOrderFn = scm.PrepareSerialProc(postOrderFilter)
				}
				var filtered []scm.Scmer
				for _, val := range list {
					row := mustScmerSlice(val, "scan_order list row")
					ds := dataset(row)
					if !access.matches(ds) {
						continue
					}
					for i, col := range filtercols {
						filterparams[i], _ = ds.GetI(col)
					}
					if scm.ToBool(filterfn.Call(filterparams)) {
						filtered = append(filtered, val)
					}
				}
				scols := make([]func(uint32) scm.Scmer, len(sortcolsVals))
				for i, scol := range sortcolsVals {
					scol = scol.WithoutSourceInfo()
					if scol.IsString() {
						colname := scol.String()
						scols[i] = func(idx uint32) scm.Scmer {
							row := mustScmerSlice(filtered[idx], "sort row")
							ds := dataset(row)
							val, _ := ds.GetI(colname)
							return val
						}
						continue
					}
					proc := scm.PrepareSerialProc(scol)
					params := listScanSortParameters(scol)
					columns := make([]string, len(params))
					for j, parameter := range params {
						columns[j] = scm.String(parameter.WithoutSourceInfo())
					}
					args := make([]scm.Scmer, len(columns))
					txValue := txContextScmer(layout.tx)
					scols[i] = func(idx uint32) scm.Scmer {
						row := mustScmerSlice(filtered[idx], "sort row")
						ds := dataset(row)
						for j, name := range columns {
							if name == "$tx" {
								args[j] = txValue
							} else {
								args[j], _ = ds.GetI(name)
							}
						}
						return proc.Call(args)
					}
				}
				hybridsort.Slice(filtered, func(i, j int) bool {
					for c := 0; c < len(scols); c++ {
						a := scols[c](uint32(i))
						b := scols[c](uint32(j))
						if scm.ToBool(sortdirs[c](a, b)) {
							return true
						} else if scm.ToBool(sortdirs[c](b, a)) {
							return false
						}
					}
					return false
				})
				offset := int(scm.ToInt(a[layout.offsetIdx]))
				limit := int(scm.ToInt(a[layout.limitIdx]))
				hadValue := false
				count := 0
				accepted := 0
				for _, val := range filtered {
					row := mustScmerSlice(val, "scan_order row")
					ds := dataset(row)
					if !postOrderFilter.IsNil() {
						for i, col := range postOrderCols {
							postOrderParams[i], _ = ds.GetI(col)
						}
						if !scm.ToBool(postOrderFn.Call(postOrderParams)) {
							continue
						}
					}
					if accepted < offset {
						accepted++
						continue
					}
					if limit >= 0 && count >= limit {
						break
					}
					mapReduceParams[0] = result
					for i, col := range mapcols {
						mapReduceParams[i+1], _ = ds.GetI(col)
					}
					result = mapReduceFn.Call(mapReduceParams)
					hadValue = true
					count++
				}
				if !hadValue && isOuter {
					mapReduceParams[0] = result
					for i := 1; i < len(mapReduceParams); i++ {
						mapReduceParams[i] = scm.NewNil()
					}
					result = mapReduceFn.Call(mapReduceParams)
				}
				if !hadValue && !isOuter {
					result = scm.ApplyOnce(notFoundValue, nil)
				}
				return result
			}

			if tableArg.IsCustom(TagRecSet) {
				return RecSetFromScmer(tableArg).scan_order(layout.tx, accessSchema, accessValues, filtercols, a[layout.filterFnIdx], sortcolsVals, sortdirs, limitPartitionCols, scm.ToInt(a[layout.offsetIdx]), scm.ToInt(a[layout.limitIdx]), mapcols, a[layout.limitIdx+2], neutral, isOuter, notFoundValue, postOrderCols, postOrderFilter, layout.producerInput)
			}

			t := TableFromScmer(a[layout.tableIdx])

			return t.scan_order(layout.tx, accessSchema, accessValues, filtercols, a[layout.filterFnIdx], sortcolsVals, sortdirs, limitPartitionCols, scm.ToInt(a[layout.offsetIdx]), scm.ToInt(a[layout.limitIdx]), mapcols, a[layout.limitIdx+2], neutral, isOuter, notFoundValue, postOrderCols, postOrderFilter, layout.producerInput)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "does an ordered parallel filter and serial reduction pass on a single table and returns the reduced result",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context to use for visibility and mutations; usually ((context \"session\") \"__memcp_tx\")"},
				{Kind: "table|list|recset", Label: "table", Description: "table handle, query-local RecSet, or a list for temporary data"},
				{Kind: "list", Label: "accessSchema", Description: "optimizer-compiled static scan access schema", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values referenced by accessSchema", NoEscape: true, CrossGoroutine: true},
				columnList("filterColumns", scanFilterColumnsDesc),
				scanCallback("filter", "lambda function that decides whether a dataset is passed to the map phase. Equality and range comparisons may be translated into indexed scans", "bool", "true when the row proceeds to ordering and map"),
				sortColumnList("sortcols", "columns used for ordering; each entry corresponds to one relation in sortdirs"),
				sortDirectionList("sortdirs", "one ordering relation per entry in sortcols; < is ascending and > is descending"),
				{Kind: "number", Label: "limitPartitionCols", Description: "number of leading sort columns that form the partition key for per-partition offset/limit. 0 (default) means global offset/limit."},
				{Kind: "number", Label: "offset", Description: "number of globally ordered, filter-accepted items to skip before map; apply SQL OFFSET here rather than in map"},
				{Kind: "number", Label: "limit", Description: "maximum globally ordered, filter-accepted items passed to map; -1 means unlimited; apply SQL LIMIT here so shard-local Top-K and the global merge can brake early"},
				columnList("mapReduceColumns", scanOrderMapColumnsDesc),
				scanCallback("mapReduce", "lambda (accumulator columns...) returning the next accumulator for each accepted row", "any", "updated accumulator"),
				{Kind: "any", Label: "neutral", Description: "(optional) neutral accumulator, otherwise nil is assumed", Optional: true},
				{Kind: "bool", Label: "isOuter", Description: "(optional) if true, call mapReduce once with the neutral accumulator and NULL columns when there are no hits", Optional: true},
				{Kind: "any", Label: "notFoundValue", Description: "(optional) result for no hits when isOuter is false; defaults to neutral", Optional: true},
				func() *scm.TypeDescriptor {
					value := columnList("postOrderFilterColumns", "optional columns for a predicate evaluated in global order before OFFSET/LIMIT are counted; use for expensive acceptance checks that cannot participate in index boundaries")
					value.Optional = true
					return value
				}(),
				func() *scm.TypeDescriptor {
					value := scanCallback("postOrderFilter", "optional late acceptance predicate. Rejected rows do not count toward OFFSET/LIMIT and never reach mapReduce", "bool", "true when the ordered row counts toward OFFSET/LIMIT and reaches mapReduce")
					value.Optional = true
					return value
				}(),
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
		Optimize: optimizeScanOrder,
	}
	scm.Declare(&en, scanOrderDeclaration)
	declareScanKeyPredicate(&en)
	declareScanOrderKeys(&en, scanOrderDeclaration)
	scm.Declare(&en, &scm.Declaration{
		Name: "scan_order_multi",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			// Parameters:
			// 0:  tx
			// 1:  tables list (table handles)
			// 2..3: compiled access schemas and their flat runtime values
			// 4..5: filterColumns and filterFns per table
			// 6..7: sortcols per table and shared sortdirs
			// 8..9: per-table offsets and limits
			// 10..12: global partition columns, offset and limit
			// 13..14: mapReduceColumns and mapReduceFns per table
			// 15..17: optional neutral, isOuter and notFoundValue
			currentTx := scmerToTxContext(a[0])
			tables := mustScmerSlice(a[1], "tables")
			accessSchemas := mustScmerSlice(a[2], "accessSchemas")
			accessValues := mustScmerSlice(a[3], "scan_order_multi access values")
			filterColsArr := mustScmerSlice(a[4], "filterColumns")
			filterFnArr := mustScmerSlice(a[5], "filterFns")
			sortcolsArr := mustScmerSlice(a[6], "sortcols")
			sortdirsVals := mustScmerSlice(a[7], "sortdirs")
			n := len(tables)
			perTableOffsets := decodePerTableInts(a[8], n, "perTableOffset")
			perTableLimits := decodePerTableInts(a[9], n, "perTableLimit")
			limitPartitionCols := scm.ToInt(a[10])
			offset := scm.ToInt(a[11])
			limit := scm.ToInt(a[12])
			mapColsArr := mustScmerSlice(a[13], "mapReduceColumns")
			mapReduceFnArr := mustScmerSlice(a[14], "mapReduceFns")

			neutral := scm.NewNil()
			if len(a) > 15 {
				neutral = a[15]
			}
			isOuter := len(a) > 16 && scm.ToBool(a[16])
			notFoundValue := neutral
			if len(a) > 17 {
				notFoundValue = a[17]
			}
			if len(accessSchemas) != n {
				panic("scan_order_multi: accessSchemas must match the table count")
			}

			if len(filterColsArr) != n || len(filterFnArr) != n || len(sortcolsArr) != n || len(mapColsArr) != n || len(mapReduceFnArr) != n {
				panic("scan_order_multi: all per-table arrays must have the same length")
			}

			sortdirs := scanSortDirections(sortdirsVals)

			specs := make([]scanOrderTableSpec, n)
			for i := 0; i < n; i++ {
				specs[i] = scanOrderTableSpec{
					producerInput:  producerInputFromScmer(a[0]),
					conditionCols:  scmerSliceToStrings(mustScmerSlice(filterColsArr[i], "filterColumns[i]")),
					condition:      filterFnArr[i],
					sortcols:       mustScmerSlice(sortcolsArr[i], "sortcols[i]"),
					callbackCols:   scmerSliceToStrings(mustScmerSlice(mapColsArr[i], "mapColumns[i]")),
					callback:       mapReduceFnArr[i],
					perTableOffset: perTableOffsets[i],
					perTableLimit:  perTableLimits[i],
				}
				if accessSchemas != nil {
					specs[i].accessSchema = accessSchemas[i]
					specs[i].accessValues = accessValues
				}
				if tables[i].IsCustom(TagRecSet) {
					specs[i].recset = RecSetFromScmer(tables[i])
				} else {
					specs[i].table = TableFromScmer(tables[i])
				}
			}

			return scanOrderMulti(currentTx, specs, sortdirs, int(limitPartitionCols), int(offset), int(limit), neutral, isOuter, notFoundValue)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "does an ordered parallel filter and serial reduction pass across multiple tables simultaneously, merging results into a single sorted stream",
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "tx", Description: "transaction context"},
				{Kind: "list", Label: "tables", Description: "scan sources; all per-table lists must have this length", Element: &scm.TypeDescriptor{Kind: "table|recset", Label: "source", Description: "base table or query-local record set for one input stream"}},
				{Kind: "list", Label: "accessSchemas", Description: "optimizer-compiled static scan access schemas, one per table", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "accessValues", Description: "flat runtime values shared by accessSchemas", NoEscape: true, CrossGoroutine: true},
				{Kind: "list", Label: "filterColumns", Description: "filter column lists, one per table", Element: &scm.TypeDescriptor{Kind: "list", Label: "table filter columns", Description: "columns supplied to the matching filterFns entry", Element: &scm.TypeDescriptor{Kind: "string", Label: "column", Description: "column name in the corresponding table"}}},
				{Kind: "list", Label: "filterFns", Description: "filter lambdas, one per table", Element: scanCallback("table filter", "predicate for the corresponding table and filterColumns entry", "bool", "true when the row enters that table's ordered stream")},
				{Kind: "list", Label: "sortcols", Description: "sort column lists, one per table; every inner list must match sortdirs in length and result domains", Element: sortColumnList("table sort columns", "sort expressions for the corresponding table")},
				sortDirectionList("sortdirs", "shared ordering relations used for every table stream and for the outer merge"),
				{Kind: "list|nil", Label: "perTableOffset", Description: "optional per-table offsets; nil disables all per-table offsets", Element: &scm.TypeDescriptor{Kind: "int", Label: "offset", Description: "rows skipped in the corresponding table before the outer merge; -1 disables the offset"}},
				{Kind: "list|nil", Label: "perTableLimit", Description: "optional per-table limits; nil disables all per-table limits", Element: &scm.TypeDescriptor{Kind: "int", Label: "limit", Description: "maximum rows retained from the corresponding table before the outer merge; -1 disables the limit"}},
				{Kind: "number", Label: "limitPartitionCols", Description: "number of leading sort columns forming partition key"},
				{Kind: "number", Label: "offset", Description: "number of items to skip (global)"},
				{Kind: "number", Label: "limit", Description: "max number of items to read (global; -1 = unlimited)"},
				{Kind: "list", Label: "mapReduceColumns", Description: "map-reduce column lists, one per table", Element: &scm.TypeDescriptor{Kind: "list", Label: "table map-reduce columns", Description: "columns supplied after the accumulator to the matching mapReduceFns entry", Element: &scm.TypeDescriptor{Kind: "string", Label: "column", Description: "column name in the corresponding table"}}},
				{Kind: "list", Label: "mapReduceFns", Description: "lambdas (accumulator columns...) returning the next accumulator, one per table", Element: scanCallback("table mapReduce", "map-reducer for the corresponding table and mapReduceColumns entry", "any", "updated accumulator")},
				{Kind: "any", Label: "neutral", Description: "(optional) neutral accumulator", Optional: true},
				{Kind: "bool", Label: "isOuter", Description: "(optional) if true, emit null row when no hits", Optional: true},
				{Kind: "any", Label: "notFoundValue", Description: "(optional) result for no hits when isOuter is false; defaults to neutral", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
		Optimize: optimizeScanOrderMulti,
	})
	declareScanJoinOrder(&en)
	scm.Declare(&en, &scm.Declaration{
		Name: "createdatabase",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			ignoreexists := len(a) > 1 && scm.ToBool(a[1])
			if len(a) > 3 && !a[3].IsNil() {
				return scm.NewBool(CreateDatabaseFrom(scm.String(a[0]), ignoreexists, scm.String(a[3])))
			}
			if len(a) > 2 && !a[2].IsNil() {
				items := a[2].Slice()
				options := databaseBackendOptions(items)
				return scm.NewBool(CreateDatabaseWithBackend(scm.String(a[0]), ignoreexists, options))
			}
			return scm.NewBool(CreateDatabase(scm.String(a[0]), ignoreexists))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a new database", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the new database"},
				{Kind: "bool", Label: "ignoreexists", Description: "if true, return false instead of throwing an error", Optional: true},
				{Kind: "list|nil", Label: "backendOptions", Description: "optional flat key/value list selecting a persistence backend", Optional: true},
				{Kind: "string|nil", Label: "sourceDatabase", Description: "optional remote database whose backend configuration is copied", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "alterdatabase_storage",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			var raw json.RawMessage
			if len(a) > 2 && !a[2].IsNil() {
				source := scm.String(a[2])
				sourceDB := GetDatabase(source)
				if sourceDB == nil {
					panic("Source database " + source + " does not exist")
				}
				if len(a) > 3 && !a[3].IsNil() && sourceDB.GetTable(scm.String(a[3])) == nil {
					panic("Source table " + source + "." + scm.String(a[3]) + " does not exist")
				}
				raw = databaseBackendConfigForTarget(source, scm.String(a[0]))
			} else {
				items := mustScmerSlice(a[1], "database backend options")
				if len(items) == 0 || len(items)%2 != 0 {
					panic("database backend options must contain key/value pairs")
				}
				options := databaseBackendOptions(items)
				if options["backend"] == "" {
					panic("database backend options require backend")
				}
				if options["backend"] != "filesystem" && options["prefix"] == "" {
					options["prefix"] = scm.String(a[0])
				}
				raw = marshalDatabaseBackendOptions(options)
			}
			return scm.NewBool(AlterDatabaseStorage(scm.String(a[0]), raw, scmerToTxContext(a[4])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "atomically moves a database to explicitly configured storage or to a copy of another database's storage configuration", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database to move"},
				{Kind: "list|nil", Label: "backendOptions", Description: "flat target backend key/value list"},
				{Kind: "string|nil", Label: "sourceDatabase", Description: "database whose backend configuration is copied"},
				{Kind: "string|nil", Label: "sourceTable", Description: "optional table proving the copied configuration's owner"},
				{Kind: "any", Label: "transaction", Description: "explicit request context used to drain table access"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "dropdatabase",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			ifexists := len(a) > 1 && scm.ToBool(a[1])
			return scm.NewBool(DropDatabase(scm.String(a[0]), ifexists))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a database", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database"},
				{Kind: "bool", Label: "ifexists", Description: "if true, don't throw an error if it doesn't exist", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "checktablemaintenance",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			operation := maintenanceOperation(scm.String(a[2]))
			requireTableMaintenance(scm.String(a[0]), scm.String(a[1]), operation)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "checks whether a user-initiated maintenance operation is allowed for a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema"},
				{Kind: "string", Label: "table"},
				{Kind: "string", Label: "operation"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "maintenance_capabilities",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) > 1 {
				return maintenanceCapabilitiesScmer(tableMaintenanceCapabilities(scm.String(a[0]), scm.String(a[1])))
			}
			return maintenanceCapabilitiesScmer(databaseMaintenanceCapabilities(scm.String(a[0])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the server-side maintenance capabilities for a database or table",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema"},
				{Kind: "string", Label: "table", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "list"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createtable",

		Fn: nativeCreateTable,
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a table, runs its oninit option and registered after-create-table lifecycle triggers synchronously, and returns only after initialization completes; concurrent if-not-exists callers wait for that same completion", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the existing database that will contain the table"},
				{Kind: "string", Label: "table", Description: "name of the table to create"},
				{Kind: "list", Label: "cols", Description: "column and constraint definitions", Element: &scm.TypeDescriptor{Kind: "list", Label: "definition", Description: "one of (\"column\" name type dimensions typeparams), (\"unique\" name columns [options]), or (\"foreign\" name local_columns referenced_table referenced_columns update_mode delete_mode). A column may append input_columns and a closed computation procedure, installed lazily before publication. Column lists contain strings; foreign-key modes are restrict, cascade, or set null. A column definition's dimensions contains integers and its typeparams uses the same fields documented by createcolumn options"}},
				tableOptions,
				{Kind: "bool", Label: "ifnotexists", Description: "when true, return false instead of failing if the table exists; if another caller is still creating it, wait for that caller's after-create-table initialization before returning false", Optional: true},
				{Kind: "any", Label: "tx", Description: "native execution context; callback-free ordinary declarations in explicit transactions remain private until the native ACID decision", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool", Description: "true when this call created and initialized the table, false when ifnotexists reused an initialized table"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createcolumn",

		Fn: nativeCreateColumn,
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a new column in table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "colname", Description: "name of the new column"},
				{Kind: "string", Label: "type", Description: "name of the basetype"},
				{Kind: "list", Label: "dimensions", Description: "dimensions of the type, for example precision and scale for decimal", Element: &scm.TypeDescriptor{Kind: "int", Label: "dimension", Description: "one type-specific dimension"}},
				columnOptions,
				func() *scm.TypeDescriptor {
					value := columnList("computorCols", "columns passed to computor in this order")
					value.Optional = true
					return value
				}(),
				func() *scm.TypeDescriptor {
					value := rowCallback("computor", "lambda expression that computes this column from the values selected by computorCols", "any", "computed column value")
					value.Optional = true
					return value
				}(),
				{Kind: "any", Label: "queryTx", Optional: true, Description: "actual native execution context; explicit public ADD stages a fresh nullable declaration, temporary preparation retains its existing query lifetime"},
				{Kind: "func|nil", Label: "initializer", Optional: true, NoEscape: true, Description: "zero-argument historical row initializer, evaluated once per visible row under original local ACID statement Undo; its realized values are journaled without ordinary DML triggers", Params: []*scm.TypeDescriptor{}, Return: &scm.TypeDescriptor{Kind: "any"}},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "init_sql_catalog_keys",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			for _, key := range []struct {
				table, name string
				cols        []string
			}{
				{"user", "uniq_username", []string{"username"}},
				{"access", "uniq_user_db", []string{"username", "database"}},
				{"views", "uniq_database_name", []string{"database", "name"}},
			} {
				createTableKey(GetDatabase("system").GetTable(key.table), uniqueKey{Id: key.name, Cols: key.cols}, nil)
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Initializes the fixed SQL catalog uniqueness constraints; refuses duplicate catalog data", HasSideEffects: true, Params: []*scm.TypeDescriptor{}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createkey",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			var currentTx *TxContext
			if len(a) > 4 {
				currentTx = scmerToTxContext(a[4])
			}
			if !scm.ToBool(a[2]) {
				return scm.NewBool(true)
			}
			key := uniqueKey{Id: scm.String(a[1]), Cols: scmerSliceToStrings(mustScmerSlice(a[3], "unique columns"))}
			if len(a) > 5 {
				key = uniqueKeyOptions(key, a[5])
			}
			if t.ScopedSchema {
				return scm.NewBool(currentTx.createScopedRelationKey(t, key))
			}
			requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
			return scm.NewBool(createTableKey(t, key, currentTx))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a new key on a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "keyname", Description: "name of the new key"},
				{Kind: "bool", Label: "unique", Description: "whether the key is unique"},
				{Kind: "list", Label: "columns", Description: "list of columns to include"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context", Optional: true},
				{Kind: "list|assoc", Label: "options", Optional: true, Keys: map[string]*scm.TypeDescriptor{"nulls_not_distinct": {Kind: "bool", Description: "whether NULL values compare equal in this unique key"}, "constraint_name": {Kind: "string", Description: "public declaration name, independent of the native key ID"}}},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "dropkey",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			var tx *TxContext
			if len(a) > 2 {
				tx = scmerToTxContext(a[2])
			}
			if t.ScopedSchema {
				return scm.NewBool(tx.mutateScopedIndexOrKey(t, nil, uniqueKey{Id: scm.String(a[1])}, "drop"))
			}
			return scm.NewBool(dropTableKey(t, scm.String(a[1]), tx))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a named unique key from a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "keyname", Description: "name of the unique key"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "dropforeignkey",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) < 2 || len(a) > 3 {
				panic("dropforeignkey requires table, name and optional transaction")
			}
			t := TableFromScmer(a[0])
			name := scm.String(a[1])
			var currentTx *TxContext
			if len(a) == 3 {
				currentTx = scmerToTxContext(a[2])
			}
			requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
			t.schema.GetRead(currentTx).Release()
			if !t.mayHaveForeignDeclaration(name, currentTx) {
				return scm.NewBool(false)
			}
			return scm.NewBool(currentTx.dropCatalogForeign(t, name))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a foreign key and its enforcement triggers", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "keyname"},
				{Kind: "any", Label: "tx", Optional: true, Description: "explicit owning transaction; omitted or nil retains immediate maintenance"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createforeignkey",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) < 7 || len(a) > 9 {
				panic("createforeignkey requires seven declarations, optional transaction and expected options")
			}
			var expected *foreignDeclarationExpectations
			validateExisting := true
			if len(a) == 9 {
				expected, validateExisting = decodeForeignOptions(a[8])
			}

			t1 := TableFromScmer(a[0])
			id := scm.String(a[1])
			cols1 := scmerSliceToStrings(mustScmerSlice(a[2], "foreign cols1"))
			t2 := TableFromScmer(a[3])
			cols2 := scmerSliceToStrings(mustScmerSlice(a[4], "foreign cols2"))
			if t1.schema != t2.schema {
				panic("foreign key endpoints must belong to the same schema")
			}

			var currentTx *TxContext
			if len(a) > 7 {
				currentTx = scmerToTxContext(a[7])
			}
			key := ownForeignPayload(foreignKey{Id: id, Tbl1: t1.Name, Cols1: cols1, Tbl2: t2.Name, Cols2: cols2, Updatemode: getForeignKeyMode(a[5]), Deletemode: getForeignKeyMode(a[6])})
			kind := foreignUniqueReference
			if len(a) == 7 {
				kind = foreignNativeLookup
			}
			return scm.NewBool(currentTx.stageCatalogForeign(t1, t2, key, expected, validateExisting, kind))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a new foreign key on a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table1"},
				{Kind: "string", Label: "keyname", Description: "name of the new key"},
				{Kind: "list", Label: "columns1", Description: "list of columns to include"},
				{Kind: "table", Label: "table2"},
				{Kind: "list", Label: "columns2", Description: "list of columns to include"},
				{Kind: "string", Label: "updatemode", Description: "restrict|cascade|set null"},
				{Kind: "string", Label: "deletemode", Description: "restrict|cascade|set null"},
				{Kind: "any", Label: "tx", Optional: true, Description: "explicit native transaction owner"},
				{Kind: "list|assoc", Label: "options", Optional: true, Keys: map[string]*scm.TypeDescriptor{
					"validate_existing": {Kind: "bool", Description: "validate historical rows before declaring trusted integrity; default true, requires a native transaction"},
					"expected_child":    {Kind: "list", Description: "ordered six-field native column declaration preconditions"},
					"expected_parent":   {Kind: "list", Description: "ordered six-field native column declaration preconditions"},
				}},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "constraint_state",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 6 || !a[2].IsBool() || !a[3].IsBool() {
				panic("constraint_state requires table, names or true for all, enabled, validate, native transaction and invocation session")
			}
			var names []string
			all := a[1].IsBool() && scm.ToBool(a[1])
			if !all {
				if !a[1].IsSlice() {
					panic("foreign state names require a string list or true for all")
				}
				for _, name := range a[1].Slice() {
					if !name.IsString() || name.String() == "" {
						panic("foreign state requires nonempty names")
					}
					names = append(names, name.String())
				}
			}
			invocation := bindConstraintDefinition(scmerToTxContext(a[4]), a[5])
			defer invocation.finish()
			return scm.NewBool(invocation.binding.stageConstraintState(TableFromScmer(a[0]), names, all, scm.ToBool(a[2]), scm.ToBool(a[3])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Description: "changes committed or pending native FK state in its original transaction; CHECK state remains limited to owned pending declarations",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "any", Label: "names", Description: "exact native declaration names, or true for all child-owned FK/CHECK declarations"},
				{Kind: "bool", Label: "enabled"},
				{Kind: "bool", Label: "validate", Description: "stream historical rows before restoring trusted state"},
				{Kind: "any", Label: "tx"},
				{Kind: "any", Label: "session"},
			}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "shardcolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			// Catalog partitions route by database identity. Their unmaterialized
			// slots belong to the scan owner and cannot supply range samples.
			if nativeCatalogRelation(t) {
				return scm.NewSlice(nil)
			}
			numPartitions := 0
			if len(a) > 2 {
				numPartitions = scm.ToInt(a[2])
			}
			if numPartitions == 0 {
				// check if that paritition dimension already exists
				if t.ShardMode == ShardModePartition {
					for _, sd := range t.PDimensions {
						if sd.Column == scm.String(a[1]) && sd.Method == "" {
							return scm.NewSlice(sd.Pivots) // found the column in partition schema: return exactly the same pivots as we found already
						}
					}
				}
				// otherwise: no partition schema yet: find out the best number of partitions
				// normally, we put ~60,000 items per shard, but to parallelize grouping, we should do less?
				numPartitions = repartitionShardTarget(t.Count(), false)
			}
			// calculate them anew
			return scm.NewSlice(t.NewShardDimension(scm.String(a[1]), numPartitions).Pivots)

		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "tells us how it would partition a column according to their values. Returns a list of pivot elements.",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "colname", Description: "name of the column"},
				{Kind: "number", Label: "numpartitions", Description: "number of partitions; optional. leave 0 if you want to detect the partiton number automatically or copy the partition schema of the table", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "list"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "partitiontable",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			cols := normalizePartitionDataset(a[1])
			// Contract: an empty partition schema carries no physical partitioning
			// information. Keep the table in free-shard mode instead of forcing a
			// degenerate "partitioned with one shard" rebuild for scratch/key tables.
			if len(cols) == 0 {
				return scm.NewBool(false)
			}
			if t.ShardMode == ShardModeFree {
				// apply partitioning schema
				ps := make([]shardDimension, len(cols)/2)
				for i := 0; i < len(ps); i++ {
					ps[i].Column = scm.String(cols[2*i])
					ps[i].Pivots = mustScmerSlice(cols[2*i+1], "partition pivots")
					ps[i].NumPartitions = len(ps[i].Pivots) + 1
				}
				trimmed := make([]shardDimension, 0, len(ps))
				for _, dim := range ps {
					if dim.NumPartitions > 1 {
						trimmed = append(trimmed, dim)
					}
				}
				ps = trimmed
				if len(a) > 2 && len(ps) != 0 {
					ps = balancePartitionHints(ps, TableFromScmer(a[2]).Count())
				}
				if len(ps) == 0 {
					return scm.NewBool(false)
				}
				if len(ps) > Settings.PartitionMaxDimensions {
					ps = ps[:Settings.PartitionMaxDimensions]
				}
				if !t.beginManualRepartition() {
					return scm.NewBool(false)
				}
				t.repartition(ps) // perform repartitioning immediately
				return scm.NewBool(true)
			} else {
				// early exit if all requested columns are already partitioned
				allPresent := true
				for i := 0; i < len(cols)/2; i++ {
					colName := scm.String(cols[2*i])
					found := false
					for _, dim := range t.PDimensions {
						if dim.Column == colName {
							found = true
							break
						}
					}
					if !found {
						allPresent = false
						break
					}
				}
				if allPresent {
					return scm.NewBool(false)
				}
				// increase partitioning scores
				for i, c := range t.Columns {
					if pivots, ok := cols.Get(c.Name); ok {
						// that column is in the parititoning schema -> increase score
						t.Columns[i].PartitioningScore = c.PartitioningScore + len(mustScmerSlice(pivots, "partition pivots"))
					}
				}
				return scm.NewBool(false)
			}
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "suggests a partition scheme for a table. If the table has no partition scheme yet, it will immediately apply that scheme and return true. An optional source table shares its row-count partition budget across the suggested dimensions. If the table already has a partition scheme, it will alter the partitioning score such that the partitioning scheme is considered in the next repartitioning and return false.",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "list", Label: "columns", Description: "associative list of string -> list representing column name -> pivots. You can compute pivots by (shardcolumn ...)"},
				{Kind: "table", Label: "source", Description: "optional source table for balancing group-cache dimensions against one shared row-count budget", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "altertable",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			db := t.schema
			operation := scm.String(a[1])
			expectedInput := scm.NewNil()
			if len(a) > 4 {
				expectedInput = a[4]
			}
			var tx *TxContext
			if len(a) > 3 {
				tx = scmerToTxContext(a[3])
			}

			var comparison *bool
			if len(a) > 5 {
				if operation != "drop" && operation != "drop_if_exists" {
					panic("column name comparison is only valid for column DROP")
				}
				comparison = columnDropNameComparison(a, 5)
			}

			switch operation {
			case "drop":
				if t.ScopedSchema {
					return scm.NewBool(tx.alterScopedColumn(t, scm.String(a[2]), "drop", false, expectedInput, comparison))
				}
				return scm.NewBool(t.DropColumn(tx, scm.String(a[2]), expectedInput, comparison))
			case "drop_if_exists":
				if t.ScopedSchema {
					return scm.NewBool(tx.alterScopedColumn(t, scm.String(a[2]), "drop", true, expectedInput, comparison))
				}
				return scm.NewBool(t.DropColumnIfExists(tx, scm.String(a[2]), expectedInput, comparison))
			case "engine":
				return scm.NewBool(t.ChangeEngine(tx, parsePersistencyMode(scm.String(a[2]))))
			case "owner":
				return scm.NewBool(false) // ignore
			case "auto_increment":
				return schemaMutation(tx, []*table{t}, schemaMutationDefinitions, func(tx *TxContext) scm.Scmer {
					requireTableMaintenance(db.Name, t.Name, maintenanceAlter)
					next := uint64(scm.ToInt(a[2]))
					if next > 0 {
						t.reserveAutoIncrement(tableIDExplicit{High: next - 1, Advance: true}, 0, tx)
						db.save(tx, nil, t)
					}
					return scm.NewBool(true)
				})
			default:
				panic("unimplemented alter table operation: " + operation)
			}
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "alters a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "operation", Description: "one of owner|drop|engine|collation|auto_increment"},
				{Kind: "any", Label: "parameter", Description: "name of the column to drop or value of the parameter"},
				{Kind: "any", Label: "tx", Description: "original transaction for stored-column retirement", Optional: true},
				{Kind: "any", Label: "expected_input", Description: "optional exact stored-column input recipe inspected by the caller", Optional: true},
				{Kind: "bool|nil", Label: "column_name_comparison", Description: "DROP only: nil/omitted uses the exact physical name; false selects exact visible name; true adds generic Unicode folding", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "altercolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) == 5 && !a[0].IsCustom(TagTable) {
				if target, ok := a[0].Any().(*privateTableInput); ok {
					return target.call(scmerToTxContext(a[4]), "private_default", a[1:4]...)
				}
			}
			t := TableFromScmer(a[0])
			var currentTx *TxContext
			if len(a) > 4 {
				currentTx = scmerToTxContext(a[4])
			}
			if t.ScopedSchema && scm.String(a[2]) == "drop_default" {
				return scm.NewBool(currentTx.alterScopedColumn(t, scm.String(a[1]), "drop_default", false, scm.NewNil(), nil))
			}
			operation := scm.String(a[2])
			if !t.RuntimeOnly && !t.ScopedSchema && (columnDeclarationOperation(operation) || columnDefaultOperation(operation) || operation == "drop_property" || operation == "claim_property") {
				// Local partitions can run the same captured amendment as a peer.
				// Serialize its checked savepoint with scan admissions too. RPC
				// handlers already hold this lease when entering the native owner.
				if columnDefaultOperation(operation) && currentTx != nil && t.creator.Load() == currentTx.transactionState &&
					!currentTx.hasStatementUndo() && sharedClusterDatabase(t.schema.Name) {
					if lease := currentTx.readySchemaLease(t.schema); lease != nil {
						lease.delegated.Lock()
						defer lease.delegated.Unlock()
					}
				}
				return currentTx.alterPublicStoredColumn(t, scm.String(a[1]), operation, a[3])
			}
			return t.AlterColumn(currentTx, scm.String(a[1]), scm.String(a[2]), a[3])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "alters a column", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "name of the column"},
				{Kind: "string", Label: "operation", Description: "one of drop|type|dimensions|null|default|default_expression|default_declaration|add_default|drop_default|collation|auto_increment|comment|properties|drop_property|claim_property|temp|declaration|validated_declaration|comparison_declaration"},
				{Kind: "any", Label: "parameter", Description: "operation value; validated_declaration accepts [new, expected] declarations, an optional third one-value projection preserving native scalars, and an optional fourth expected [default value, expression, name, deferred flag] recipe"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "droptable",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			ifexists := len(a) > 2 && scm.ToBool(a[2])
			var tx *TxContext
			if len(a) > 3 {
				tx = scmerToTxContext(a[3])
			}
			DropTable(tx, scm.String(a[0]), scm.String(a[1]), ifexists)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "removes a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema"},
				{Kind: "string", Label: "table"},
				{Kind: "bool", Label: "ifexists", Description: "if true, don't throw an error if it already exists", Optional: true},
				{Kind: "any", Label: "tx", Description: "native execution context; implicit statements and nil retain immediate removal", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "dropcolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			comparison := columnDropNameComparison(a, 4)
			expectedInput := scm.NewNil()
			if len(a) > 3 {
				expectedInput = a[3]
			}
			var tx *TxContext
			if len(a) > 2 {
				tx = scmerToTxContext(a[2])
			}
			if t.ScopedSchema {
				return scm.NewBool(tx.alterScopedColumn(t, scm.String(a[1]), "drop", false, expectedInput, comparison))
			}
			if tx != nil && !t.implicitSharedColumnDrop(tx) {
				return scm.NewBool(tx.dropPublicColumn(t, scm.String(a[1]), false, expectedInput, comparison))
			}
			return scm.NewBool(t.DropColumn(tx, scm.String(a[1]), expectedInput, comparison))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a column from a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "name of the column to drop"},
				{Kind: "any", Label: "tx", Optional: true},
				{Kind: "any", Label: "expected_input", Optional: true},
				{Kind: "bool|nil", Label: "column_name_comparison", Description: "nil/omitted uses the exact physical name; false selects exact visible name; true adds generic Unicode folding", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "migratealtercolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 4 {
				panic("column migration requires table, column, declaration and expected declaration")
			}
			t := TableFromScmer(a[0])
			return scm.NewBool(t.migrateColumnDeclaration(scm.String(a[1]), a[2], a[3]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "applies an expected column declaration during trusted startup migration, preserving native validation and atomic publication", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "existing column name"},
				{Kind: "list", Label: "declaration", Description: "type, dimensions, nullability and collation"},
				{Kind: "list", Label: "expected", Description: "expected predecessor declaration"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "migratedropcolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			return scm.NewBool(t.dropColumnForMigration(nil, scm.String(a[1]), scm.NewNil(), false, nil))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "drops a legacy system column during startup migration", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "legacy column name"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "invalidatecolumn",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			colName := scm.String(a[1])
			var currentTx *TxContext
			if len(a) > 2 {
				currentTx = scmerToTxContext(a[2])
			}
			invalidateComputedColumn(t, colName, currentTx)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "marks all values of a computed column as stale",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "name of the computed column"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "invalidateorc",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			// Accept both a single value and a list of sort key values
			var sortKeys []scm.Scmer
			if a[2].IsSlice() {
				sortKeys = a[2].Slice()
			} else {
				sortKeys = []scm.Scmer{a[2]}
			}
			t.invalidateORCFromSortKey(scm.String(a[1]), sortKeys)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "invalidates ORC column rows from a sort key onwards via validMask scan",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "name of the ORC column"},
				{Kind: "list", Label: "sortkeys", Description: "composite sort key values from which to invalidate"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "register_keytable_cleanup",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if a[0].IsNil() {
				return scm.NewBool(false)
			}
			baseTable := TableFromScmer(a[0])
			ktTable := TableFromScmer(a[1])
			ktSchema := ktTable.schema.Name
			ktName := ktTable.Name
			tblvar := scm.String(a[2])
			pairs := a[3].Slice()

			// Extract column name pairs
			var baseCols, ktCols []string
			for _, p := range pairs {
				pp := p.Slice()
				baseCols = append(baseCols, scm.String(pp[0]))
				ktCols = append(ktCols, scm.String(pp[1]))
			}

			baseSchema := baseTable.schema.Name
			type computedKey struct {
				computor scm.Scmer
				inputs   []string
			}
			computedKeys := make(map[string]computedKey)
			baseTable.ddlMu.RLock()
			for _, col := range baseTable.Columns {
				if col.Computor.IsNil() || len(col.OrcSortCols) > 0 {
					continue
				}
				computedKeys[col.Name] = computedKey{
					computor: col.Computor,
					inputs:   append([]string(nil), col.ComputorInputCols...),
				}
			}
			baseTable.ddlMu.RUnlock()

			// A maintained key owns its comparison even if the source column
			// declares a different order. Use it for both point lookups and
			// residuals, including the last-row test after UPDATE or DELETE.
			keys := ktTable.bindColumnInput(nil)
			folded := false
			orders := make([]scm.Scmer, len(ktCols))
			for i, col := range ktCols {
				name := columnInputCollation(keys, col)
				if strings.Contains(name, "_ci") {
					folded = true
					orders[i], _ = uniqueTextOrder(name)
				}
			}
			buildAndEquals := func(xs, ys []scm.Scmer, membership bool) scm.Scmer {
				keyEquals := func(i int, x, y scm.Scmer) scm.Scmer {
					left, right := scm.NewSymbol("__kt_left"), scm.NewSymbol("__kt_right")
					same := scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), left, right})
					if order := orders[i]; membership && !order.IsNil() {
						same = scm.NewSlice([]scm.Scmer{scm.NewSymbol("not"), scm.NewSlice([]scm.Scmer{
							scm.NewSymbol("or"), scm.NewSlice([]scm.Scmer{order, left, right}), scm.NewSlice([]scm.Scmer{order, right, left}),
						})})
					}
					return scm.NewSlice([]scm.Scmer{
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{left, right}),
							scm.NewSlice([]scm.Scmer{scm.NewSymbol("and"),
								scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"),
									scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), left}),
									scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), right})}),
								same})}),
						x, y,
					})
				}
				if len(xs) == 1 {
					return keyEquals(0, xs[0], ys[0])
				}
				parts := make([]scm.Scmer, 1+len(xs))
				parts[0] = scm.NewSymbol("and")
				for i := range xs {
					parts[1+i] = keyEquals(i, xs[i], ys[i])
				}
				return scm.NewSlice(parts)
			}

			// Helper: build scan filter lambda params as tblvar.col symbols
			scanFilterParams := func(prefix string, cols []string) scm.Scmer {
				params := make([]scm.Scmer, len(cols))
				for i, col := range cols {
					params[i] = scm.NewSymbol(prefix + "." + col)
				}
				return scm.NewSlice(params)
			}

			// Helper: build scan filter column list (list "col1" "col2" ...)
			scanFilterCols := func(cols []string) scm.Scmer {
				elems := make([]scm.Scmer, 1+len(cols))
				elems[0] = scm.NewSymbol("list")
				for i, col := range cols {
					elems[1+i] = scm.NewString(col)
				}
				return scm.NewSlice(elems)
			}

			// Helper: build symbols for scan param references
			scanParamSyms := func(prefix string, cols []string) []scm.Scmer {
				syms := make([]scm.Scmer, len(cols))
				for i, col := range cols {
					syms[i] = scm.NewSymbol(prefix + "." + col)
				}
				return syms
			}

			// DELETE captures a complete OLD row, including computed values. INSERT
			// NEW rows only contain stored columns, so evaluate missing computed keys
			// from their physical inputs without rescanning the mutated base row.
			valueFromDict := func(sym, col string) scm.Scmer {
				computed, ok := computedKeys[col]
				if !ok || sym == "OLD" {
					return fkGetAssocExpr(sym, col)
				}
				args := make([]scm.Scmer, 1, 1+len(computed.inputs))
				args[0] = scm.NewSymbol("list")
				for _, input := range computed.inputs {
					args = append(args, fkGetAssocExpr(sym, input))
				}
				return scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("apply"),
					computed.computor,
					scm.NewSlice(args),
				})
			}

			// Helper: build row-dictionary value expressions for columns.
			getAssocs := func(sym string, cols []string) []scm.Scmer {
				result := make([]scm.Scmer, len(cols))
				for i, col := range cols {
					result[i] = valueFromDict(sym, col)
				}
				return result
			}

			// The native producer already owns the exact key coordinates. Retain the
			// NULL-presence residual below, but describe its point access directly:
			// the once-bound comparison lambda is deliberately opaque to the scalar
			// access compiler. A NULL coordinate must remain a real lookup value.
			keyScanAccess := func(columns []string, dictSym string) (scm.Scmer, scm.Scmer) {
				schema := make([]scm.Scmer, scanAccessSchemaHeaderSize+len(columns))
				schema[0] = newScanAccessHeader(len(columns), scanAccessConsumerScan, 0, -1)
				for i, column := range columns {
					var order func(...scm.Scmer) scm.Scmer
					var meta string
					if !orders[i].IsNil() {
						order = orders[i].Func()
						meta = orderRelationMeta(order)
					}
					schema[scanAccessSchemaHeaderSize+i] = newScanBoundarySpec(
						column, EqualMatcher, i, i, true, true, "", true, -1, nil, order, meta, false)
				}
				return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(schema)}),
					scanAccessValuesExpr(getAssocs(dictSym, baseCols))
			}

			// Exact keys need only their remaining count. A folded key also
			// exposes its original spelling, so retain one actual surviving
			// tuple instead. Both paths use the same point lookup.
			buildSurvivors := func(dictSym string) scm.Scmer {
				filterCols := scanFilterCols(baseCols)
				filter := scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("lambda"), scanFilterParams(tblvar, baseCols)},
					buildAndEquals(scanParamSyms(tblvar, baseCols), getAssocs(dictSym, baseCols), true)))
				accessSchema, accessValues := keyScanAccess(baseCols, dictSym)
				acc := scm.NewSymbol("acc")
				mapCols := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list")})
				step := scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{acc}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), acc, scm.NewInt(1)})})
				initial, combine := scm.NewInt(0), scm.NewSymbol("+")
				if folded {
					values := scanParamSyms(tblvar, baseCols)
					row := scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("list")}, values...))
					mapCols = filterCols
					initial = scm.NewNil()
					step = scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(append([]scm.Scmer{acc}, values...)),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("coalesceNil"), acc, row})})
					next := scm.NewSymbol("next")
					combine = scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{acc, next}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("coalesceNil"), acc, next})})
				}
				return scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("scan"),
					scm.NewSymbol("tx"),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(baseSchema), scm.NewBool(false), scm.NewString(baseTable.Name), scm.NewBool(false), scm.NewNil()}),
					accessSchema,
					accessValues,
					filterCols,
					filter,
					mapCols, step, initial, combine,
				})
			}

			// Build a fused delete scan over matching keytable rows.
			buildDeleteScan := func(dictSym string) scm.Scmer {
				filterCols := scanFilterCols(ktCols)
				filter := scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("lambda"), scanFilterParams(ktName, ktCols)},
					buildAndEquals(scanParamSyms(ktName, ktCols), getAssocs(dictSym, baseCols), false)))
				accessSchema, accessValues := keyScanAccess(ktCols, dictSym)
				return scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("scan"),
					scm.NewSymbol("tx"),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(ktSchema), scm.NewBool(false), scm.NewString(ktName), scm.NewBool(false), scm.NewNil()}),
					accessSchema,
					accessValues,
					filterCols,
					filter,
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("$update")}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("acc"), scm.NewSymbol("$update")}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"),
							scm.NewSlice([]scm.Scmer{scm.NewSymbol("$update")}), scm.NewSymbol("acc")})}),
					scm.NewNil(), scm.NewNil(),
				})
			}

			// Build insert: (insert kt_schema kt_name (list kt_cols...) (list (list vals...)) (list) (lambda () true) true)
			buildInsert := func(values scm.Scmer) scm.Scmer {
				return scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("insert"),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(ktSchema), scm.NewBool(false), scm.NewString(ktName), scm.NewBool(false), scm.NewNil()}),
					scanFilterCols(ktCols),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"),
						values}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("list")}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{}), scm.NewBool(true)}),
					scm.NewBool(true),
					scm.NewNil(), scm.NewSymbol("tx"),
				})
			}

			// Keytable membership is a set, not a multiset. Always attempt an
			// idempotent INSERT IGNORE on AFTER INSERT / UPDATE instead of trying
			// to detect the first row via COUNT==1: a single logical source-row
			// trigger may insert multiple base rows of the same group in one batch,
			// so all rows are already visible when the first AFTER INSERT trigger
			// fires. COUNT==1 would then miss the new group entirely.
			insertBody := buildInsert(scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("list")}, getAssocs("NEW", baseCols)...)))
			removeOld := buildDeleteScan("OLD")
			survivors := buildSurvivors("OLD")
			deleteBody := scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("if"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), scm.NewInt(0), survivors}),
				removeOld,
			})
			if folded {
				// Retire only the exact old representative. INSERT IGNORE
				// leaves a different live spelling untouched.
				row := scm.NewSymbol("__kt_survivor")
				deleteBody = scm.NewSlice([]scm.Scmer{
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{row}),
						scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), removeOld,
							scm.NewSlice([]scm.Scmer{scm.NewSymbol("if"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), row}),
								scm.NewBool(true), buildInsert(row)})})}),
					survivors,
				})
			}

			// Compare actual values here: a case-only update changes the representative.
			keyChangedCheck := buildAndEquals(getAssocs("OLD", baseCols), getAssocs("NEW", baseCols), false)
			updateBody := scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("if"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("not"), keyChangedCheck}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), deleteBody, insertBody}),
			})

			// Register DML triggers with idempotency
			triggerDefs := []struct {
				timing TriggerTiming
				body   scm.Scmer
			}{
				{AfterDelete, deleteBody},
				{AfterInsert, insertBody},
				{AfterUpdate, updateBody},
			}
			for _, td := range triggerDefs {
				triggerName := ".kt_cleanup:" + ktName + "|" + baseTable.Name + "|" + td.timing.String()
				exists := false
				for _, tr := range baseTable.Triggers {
					if tr.Name == triggerName {
						exists = true
						break
					}
				}
				if exists {
					baseTable.SetTriggerTarget(triggerName, ktTable, ktTable.acquireCacheUseForTrigger, ktTable.releaseCacheUse)
					continue
				}
				baseTable.AddTrigger(TriggerDescription{
					Name:            triggerName,
					Timing:          td.timing,
					IsSystem:        true,
					Priority:        90, // run before invalidatecolumn (100) so keys are current when values recompute
					cacheMembership: true,
					Func:            buildFKProc(td.body),
					cacheTarget:     ktTable,
					Acquire:         ktTable.acquireCacheUseForTrigger,
					Release:         ktTable.releaseCacheUse,
				})
			}
			// Lifecycle cleanup: when the base table is dropped/shape-changed, the keytable
			// must be dropped as well, otherwise stale keytables can be reused by a later
			// table recreation with the same name and cause cross-suite flakes.
			dropBody := scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("droptable"),
				scm.NewString(ktSchema),
				scm.NewString(ktName),
				scm.NewBool(true),
				fkTxExpr(),
			})
			for _, timing := range []TriggerTiming{AfterDropTable, AfterDropColumn} {
				triggerName := ".kt_cleanup:" + ktName + "|" + baseTable.Name + "|" + timing.String()
				exists := false
				for _, tr := range baseTable.Triggers {
					if tr.Name == triggerName {
						exists = true
						break
					}
				}
				if exists {
					baseTable.SetTriggerTarget(triggerName, ktTable, ktTable.acquireCacheUseForTrigger, ktTable.releaseCacheUse)
					continue
				}
				baseTable.AddTrigger(TriggerDescription{
					Name:        triggerName,
					Timing:      timing,
					IsSystem:    true,
					Priority:    90,
					Func:        buildFKProc(dropBody),
					cacheTarget: ktTable,
					Acquire:     ktTable.acquireCacheUseForTrigger,
					Release:     ktTable.releaseCacheUse,
				})
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "registers triggers on a base table to maintain keytable entries (insert/delete group keys)",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "base_table"},
				{Kind: "table", Label: "kt_table"},
				{Kind: "string", Label: "tblvar", Description: "table alias used in scan column prefixes"},
				{Kind: "list", Label: "key_pairs", Description: "list of (base_col kt_col) pairs"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "prepare_shared_cache",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scm.NewBool(trySharedCachePreparation(scmerToTxContext(a[0]), a[1]))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "attempts shared cache preparation; private or pending source views use invocation-local execution", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction"},
				{Kind: "func", Label: "prepare", NoEscape: true, Params: []*scm.TypeDescriptor{}, Return: &scm.TypeDescriptor{Kind: "any"}},
			}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})

	// Only the output callback crosses a delegated scan. The consumer may
	// hold invocation-local relations which have no catalog entry on peers.
	scm.Declare(&en, &scm.Declaration{
		Name: "with_relation_output",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			ctx, cancel := context.WithCancel(scanQueryContext(scmerToTxContext(a[0]), context.Background()))
			defer cancel()
			consume := a[1]
			done := scm.NewNil()
			emit := scm.NewClusterCallback(ctx, func(row ...scm.Scmer) scm.Scmer {
				scm.Apply(consume, row...)
				return done
			}, &done)
			scm.Apply(a[2], emit)
			return done
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "streams complete producer tuples to an output-only consumer at its invocation owner", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction"},
				{Kind: "func", Label: "consume"},
				{Kind: "func", Label: "producer", NoEscape: true, Params: []*scm.TypeDescriptor{{Kind: "func", Label: "emit"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
			}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "populate_cache_table",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			populateCacheTable(scmerToTxContext(a[0]), TableFromScmer(a[1]),
				scmerSliceToStrings(mustScmerSlice(a[2], "cache columns")), a[3])
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "streams reconstructible tuples from source workers to their runtime cache owner", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction"},
				{Kind: "table", Label: "table"},
				{Kind: "list", Label: "columns"},
				{Kind: "func", Label: "producer", NoEscape: true, Params: []*scm.TypeDescriptor{{Kind: "func", Label: "emit"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
			}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "with_materialized_table",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[1]))
			if db == nil {
				panic("materialized table database does not exist")
			}
			return materializeQueryTable(scmerToTxContext(a[0]), db,
				mustScmerSlice(a[2], "materialized columns"), a[3], a[4])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "streams private query values into a native table and consumes it within the invocation", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction"},
				{Kind: "string", Label: "database"},
				{Kind: "list", Label: "columns"},
				{Kind: "func", Label: "producer", Params: []*scm.TypeDescriptor{{Kind: "func", Label: "emit"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
				{Kind: "func", Label: "consumer", Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
			}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "initialize_cache_table",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			currentTx := scmerToTxContext(a[0])
			tbl := TableFromScmer(a[1])
			committedRows := len(a) > 6 && a[6].Bool()
			if committedRows {
				if !tbl.RuntimeOnly || !tbl.isEphemeralQueryTable() {
					panic("shared row initialization requires an internal runtime-only cache")
				}
				tbl.cacheTracksSourceRows.Store(true)
			}
			// Client-query cache preparation carries its lock owner through the
			// transaction. An internal transactionless builder receives a local,
			// unregistered lock owner from initializeCache instead.
			ss := SessionStateFromTx(currentTx)
			initialized := tbl.initializeCache(ss, func(lockOwner *scm.SessionState) {
				sources := mustScmerSlice(a[2], "source tables")
				sourceTables := make([]*table, len(sources))
				for i, source := range sources {
					sourceTables[i] = TableFromScmer(source)
				}
				sort.Slice(sourceTables, func(i, j int) bool {
					left := sourceTables[i].schema.Name + "\x00" + sourceTables[i].Name
					right := sourceTables[j].schema.Name + "\x00" + sourceTables[j].Name
					return left < right
				})

				var sourceRevisions []uint64
				if committedRows {
					sourceRevisions = make([]uint64, len(sourceTables))
					for i, source := range sourceTables {
						sourceRevisions[i] = source.cacheDataRevision.Load()
						if source.contributionWriters.Load() != 0 {
							panic(cachePreparationDeferred{})
						}
						if !source.acquireCacheSourceRights(currentTx) {
							panic(cachePreparationDeferred{})
						}
					}
				}
				unlocks := make([]func(), 0, len(sourceTables))
				defer func() {
					for i := len(unlocks) - 1; i >= 0; i-- {
						unlocks[i]()
					}
				}()
				for _, source := range sourceTables {
					unlocks = append(unlocks, acquireTableLock(source, false, true, currentTx, lockOwner, querySeqFromTx(currentTx)))
				}
				if committedRows {
					for _, source := range sourceTables {
						if source.pendingCacheMutations.Load() != 0 {
							panic(cachePreparationDeferred{})
						}
					}
				}
				// Install maintenance while source writes are blocked. Once the
				// locks are released, every later mutation observes the triggers.
				scm.Apply(a[3], a[0])
				scm.Apply(a[4], a[0])
				if len(a) > 5 {
					scm.Apply(a[5], a[0])
				}
				if committedRows {
					for i, source := range sourceTables {
						if tbl.cacheRowsInvalidated.Load() || source.contributionWriters.Load() != 0 || sourceRevisions[i] != source.cacheDataRevision.Load() {
							GlobalCache.retireTable(tbl)
							panic(cachePreparationDeferred{})
						}
					}
				}
			})
			return scm.NewBool(initialized)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "registers maintenance, locks source tables for a consistent snapshot, and runs a canonical planner-cache initializer exactly once", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "any", Label: "transaction", Description: "explicit transaction context carrying query-session ownership"},
				{Kind: "table", Label: "table"},
				{Kind: "list", Label: "source_tables"},
				{Kind: "func", Label: "register_maintenance", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
				{Kind: "func", Label: "initializer", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
				{Kind: "func", Label: "finalizer", Description: "optional finalizer run under the same source-table locks after initialization", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "any"}, Optional: true},
				{Kind: "bool", Label: "require_committed_sources", Description: "own a committed shared rowset, deferring unfinished source decisions and revalidating logical source revisions", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "locktables",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[1])
			ss := SessionStateFromTx(tx)
			querySeq := querySeqFromTx(tx)
			if ss != nil {
				ss.ReleaseAllLocks() // LOCK TABLES implicitly releases prior locks
			}
			for _, item := range a[0].Slice() {
				triple := item.Slice()
				schema := scm.String(triple[0])
				tbl := scm.String(triple[1])
				write := triple[2].Bool()
				lockTable(schema, tbl, write, tx, ss, querySeq)
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "acquires WRITE or READ user-level locks on a list of tables (LOCK TABLES); implicitly releases any previously held locks", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "list", Label: "locks", Description: "flat list of schema, table, write? triples"},
				{Kind: "any", Label: "tx", Description: "explicit request context"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "unlocktables",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			ss := SessionStateFromTx(scmerToTxContext(a[0]))
			if ss != nil {
				ss.ReleaseAllLocks()
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "releases all user-level table locks held by this session", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx", Description: "explicit request context"}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "get_fk_target",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			tbl := TableFromScmer(a[0])
			col := scm.String(a[1])
			for _, fk := range tbl.Foreign {
				if fk.Tbl1 == tbl.Name && len(fk.Cols1) == 1 && fk.Cols1[0] == col {
					return scm.NewSlice([]scm.Scmer{scm.NewString(fk.Tbl2), scm.NewString(fk.Cols2[0])})
				}
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns (ref_table ref_column) if a single-column FK exists for the given column, nil otherwise",
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "column", Description: "column name"},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "renamecolumn",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 7 {
				panic("renamecolumn requires a table, old and new visible names, expected physical key, declaration and original transaction")
			}
			return scm.NewBool(scmerToTxContext(a[6]).renamePublicColumn(TableFromScmer(a[0]), scm.String(a[1]), scm.String(a[2]), scm.String(a[4]), decodeStoredColumnType(a[5]), scm.ToBool(a[3])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "rename an actual native column without changing its physical identity", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "string", Label: "oldname"}, {Kind: "string", Label: "newname"}, {Kind: "bool", Label: "ignorecase"}, {Kind: "string", Label: "storage"}, {Kind: "list", Label: "expected"}, {Kind: "any", Label: "tx"}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "renametable",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 5 {
				panic("renametable requires an actual table, new name, comparison policy, expected generation and original transaction")
			}
			return scm.NewBool(RenameTable(TableFromScmer(a[0]), scm.String(a[1]), scm.ToBool(a[2]), scm.String(a[3]), scmerToTxContext(a[4])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "rename a native table namespace while retaining its physical generation", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "string", Label: "newname"}, {Kind: "bool", Label: "ignorecase"}, {Kind: "string", Label: "identity"}, {Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "describe_table_ids",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 4 || !a[1].IsString() || !a[2].IsString() || !a[3].IsBool() {
				panic("describe_table_ids requires original transaction, database, table name and name case")
			}
			return describeTableIDs(scmerToTxContext(a[0]), a[1].String(), a[2].String(), a[3].Bool())
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Observe signed allocator state and generation in the original transaction's visible namespace without reserving IDs or granting a table handle.",
			Params:      []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "string", Label: "database"}, {Kind: "string", Label: "table name"}, {Kind: "bool", Label: "ignore table case"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "table_id_state",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 2 {
				panic("table_id_state expects a table and actual native transaction or nil")
			}
			t := TableFromScmer(a[0])
			tx := scmerToTxContext(a[1])
			if !a[1].IsNil() && tx == nil {
				panic("table_id_state requires a native transaction capability or nil")
			}
			return t.observeTableIDs(tx)
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Reads authoritative table UUID allocation provenance without reserving IDs. Unknown historical start/issued facts are returned as nil; the raw highwater and its actual allocation proof are separate fields; no row, metadata estimate or session identity is substituted. Reservations are nontransactional.",
			Params:      []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "list"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "reset_table_ids",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 6 || !a[1].IsString() || !a[2].IsString() || !a[3].IsString() || !a[4].IsNil() && !a[4].IsString() {
				panic("reset_table_ids expects table, column, observation token, current, next-or-nil, native transaction")
			}
			t := TableFromScmer(a[0])
			tx := scmerToTxContext(a[5])
			current, next := allocatorSignedDecimal(a[3].String()), int64(0)
			if !a[4].IsNil() {
				next = allocatorSignedDecimal(a[4].String())
			}
			return scm.NewBool(t.resetTableIDs(a[1].String(), a[2].String(), current, next, !a[4].IsNil(), tx))
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Description: "Selects a new signed native table allocator epoch through the original local transaction decision; expected_token guards the complete observed state. Current and next are exact decimal strings; nil next means exhaustion. Original start and issued provenance remain unchanged.", Params: []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "string", Label: "column"}, {Kind: "string", Label: "expected_token"}, {Kind: "string", Label: "current"}, {Kind: "any", Label: "next"}, {Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "reserve_ids",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			if !a[1].IsInt() || a[1].Int() < 0 {
				panic("reserve_ids: count must be a nonnegative integer")
			}
			var tx *TxContext
			if len(a) > 2 {
				tx = scmerToTxContext(a[2])
			}
			if finishInput := t.beginCallerInput(tx); finishInput != nil {
				defer finishInput()
			}
			releaseAdmission := t.admitNativeWrite(tx, tableRowWriteAdmission)
			defer releaseAdmission()
			finishReservation := tx.admitAllocatorReservation()
			defer finishReservation()
			count := uint64(a[1].Int())
			if count == 0 {
				return scm.NewSlice(nil)
			}
			reservation := t.reserveAutoIncrement(tableIDExplicit{}, count, tx)
			return scm.NewSlice([]scm.Scmer{scm.NewInt(reservation.First), scm.NewInt(reservation.Last)})
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "reserves a disjoint ID block from the existing table counter; returns inclusive (first last), or an empty list for zero. SAFE/LOGGED reservations have independent table-UUID WAL durability and survive rollback, savepoints and restart, including unused blocks. MEMORY/SLOPPY retain their existing engine durability guarantees.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "int", Label: "count", Description: "nonnegative number of IDs to reserve"},
				{Kind: "any", Label: "tx", Optional: true, Description: "explicit native transaction owner"},
			},
			Return: &scm.TypeDescriptor{Kind: "list"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "insert",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			t := TableFromScmer(a[0])
			var onCollisionCols []string
			onCollision := scm.NewNil()
			if len(a) > 4 {
				onCollisionColsVals := mustScmerSlice(a[3], "onCollision columns")
				onCollisionCols = make([]string, len(onCollisionColsVals))
				for i, c := range onCollisionColsVals {
					onCollisionCols[i] = scm.String(c)
				}
				onCollision = a[4]
			}
			mergeNull := len(a) > 5 && scm.ToBool(a[5])
			// optional onInsertid callback
			var onFirst func(int64)
			if len(a) > 6 && !a[6].IsNil() {
				cb := a[6]
				var once sync.Once
				onFirst = func(id int64) {
					once.Do(func() { scm.Apply(cb, scm.NewInt(id)) })
				}
			}
			colsVals := mustScmerSlice(a[1], "column names")
			cols := make([]string, len(colsVals))
			for i, col := range colsVals {
				cols[i] = scm.String(col)
			}
			rowVals := mustScmerSlice(a[2], "dataset rows")
			rows := make([][]scm.Scmer, len(rowVals))
			for i, row := range rowVals {
				rows[i] = mustScmerSlice(row, "insert row")
			}
			var currentTx *TxContext
			if len(a) > 7 {
				currentTx = scmerToTxContext(a[7])
			}
			inserted := t.Insert(cols, rows, onCollisionCols, onCollision, mergeNull, onFirst, currentTx)
			return scm.NewInt(int64(inserted))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "inserts a new dataset into table and returns the number of successful items", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "list", Label: "columns", Description: "list of column names, e.g. '(\"ID\", \"value\")"},
				{Kind: "list", Label: "datasets", Description: "list of list of column values, e.g. '('(1 10) '(2 15))"},
				{Kind: "list", Label: "onCollisionCols", Description: "list of columns of the old dataset that have to be passed to onCollision. Can also request $update, $set:<computed-column>, or NEW.<insert-column>.", Optional: true},
				{Kind: "func", Label: "onCollision", Description: "function called for each collision. Its positional parameters are the values requested by onCollisionCols, in the same order. If omitted, collisions raise an error.", Optional: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "column values", Description: "one value for each onCollisionCols entry", Variadic: true}}, Return: &scm.TypeDescriptor{Kind: "any", Label: "result"}},
				{Kind: "bool", Label: "mergeNull", Description: "if true, it will handle NULL values as equal according to SQL 2003's definition of DISTINCT (https://en.wikipedia.org/wiki/Null_(SQL)#When_two_nulls_are_equal:_grouping,_sorting,_and_some_set_operations)", Optional: true},
				{Kind: "func", Label: "onInsertid", Description: "called once with the first auto_increment id assigned for this INSERT", Optional: true, Params: []*scm.TypeDescriptor{{Kind: "number", Label: "id", Description: "first assigned auto_increment id"}}, Return: &scm.TypeDescriptor{Kind: "any", Label: "result", Description: "ignored callback result"}},
				{Kind: "any", Label: "tx", Description: "explicit transaction context", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "number"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "blob_inventory",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			if db == nil {
				panic("blob_inventory: database does not exist: " + scm.String(a[0]))
			}
			report := AuditBlobInventory(db)
			missing := make([]scm.Scmer, len(report.Missing))
			for i, hash := range report.Missing {
				missing[i] = scm.NewString(hash)
			}
			return scm.NewSlice([]scm.Scmer{
				scm.NewString("referenced_blobs"), scm.NewInt(int64(report.Referenced)),
				scm.NewString("listed_blobs"), scm.NewInt(int64(report.Listed)),
				scm.NewString("unreferenced_blobs"), scm.NewInt(int64(report.Unreferenced)),
				scm.NewString("missing_blobs"), scm.NewSlice(missing),
			})
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Explicit maintenance audit of committed blob references against backend object names; no payload reads or deletion. Incomplete scans raise an error.",
			Params:      []*scm.TypeDescriptor{{Kind: "string", Label: "database"}},
			Return:      &scm.TypeDescriptor{Kind: "list"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "blob_cleanup",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			if db == nil {
				panic("blob_cleanup: database does not exist: " + scm.String(a[0]))
			}
			blobsDeleted, shardsDeleted, complete := CleanDatabase(db)
			return scm.NewSlice([]scm.Scmer{
				scm.NewString("blobs_deleted"), scm.NewInt(int64(blobsDeleted)),
				scm.NewString("shards_deleted"), scm.NewInt(int64(shardsDeleted)),
				scm.NewString("complete"), scm.NewBool(complete),
			})
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Explicit maintenance cleanup: deletes disk objects proven unowned by the complete active generation. complete=false means the ownership scan could not be proven this pass (e.g. a concurrent rebuild is publishing) and nothing was deleted; simply retry later.",
			Params:      []*scm.TypeDescriptor{{Kind: "string", Label: "database"}},
			Return:      &scm.TypeDescriptor{Kind: "list"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "stat",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) == 0 {
				memTotal, memAvail := ReadMemInfo()
				processMem := ReadProcessRSS()
				goMem := scm.CachedMemStats()
				cs := GlobalCache.Stat()
				maintenance := GlobalMaintenanceRAMBudget.Stat()
				nonEvictable := processMem - cs.CurrentMemory
				if nonEvictable < 0 {
					nonEvictable = 0
				}
				return scm.NewSlice([]scm.Scmer{
					scm.NewString("mem_available"), scm.NewInt(memAvail),
					scm.NewString("mem_total"), scm.NewInt(memTotal),
					scm.NewString("process_memory"), scm.NewInt(processMem),
					// Runtime diagnostics explain why object payloads do not equal RSS.
					// These cached runtime samples are a separate view (possibly older
					// than RSS), not additional bytes to add to RSS. Never force a
					// runtime-wide heap walk on the metrics polling path.
					scm.NewString("go_heap_allocated"), scm.NewInt(int64(goMem.HeapAlloc)),
					scm.NewString("go_heap_inuse"), scm.NewInt(int64(goMem.HeapInuse)),
					scm.NewString("go_heap_idle"), scm.NewInt(int64(goMem.HeapIdle)),
					scm.NewString("go_heap_released"), scm.NewInt(int64(goMem.HeapReleased)),
					scm.NewString("go_stack_inuse"), scm.NewInt(int64(goMem.StackInuse)),
					scm.NewString("cache_accounting_over_rss"), scm.NewInt(max(0, cs.CurrentMemory-processMem)),
					scm.NewString("evictable_memory"), scm.NewInt(cs.CurrentMemory),
					scm.NewString("non_evictable_process_memory"), scm.NewInt(nonEvictable),
					scm.NewString("shard_memory"), scm.NewInt(cs.CurrentMemory),
					scm.NewString("shard_budget"), scm.NewInt(cs.MemoryBudget),
					scm.NewString("persisted_memory"), scm.NewInt(cs.PersistedMemory),
					scm.NewString("persisted_budget"), scm.NewInt(cs.PersistedBudget),
					scm.NewString("cache_entry_count"), scm.NewInt(cs.CountByType[TypeCacheEntry]),
					scm.NewString("cache_entry_size"), scm.NewInt(cs.SizeByType[TypeCacheEntry]),
					scm.NewString("shard_column_size"), scm.NewInt(cs.SizeByType[TypeShard]),
					scm.NewString("index_size"), scm.NewInt(cs.SizeByType[TypeIndex]),
					scm.NewString("temp_column_size"), scm.NewInt(cs.SizeByType[TypeTempColumn]),
					scm.NewString("temp_column_count"), scm.NewInt(cs.CountByType[TypeTempColumn]),
					scm.NewString("temp_keytable_size"), scm.NewInt(cs.SizeByType[TypeTempKeytable]),
					scm.NewString("temp_keytable_count"), scm.NewInt(cs.CountByType[TypeTempKeytable]),
					scm.NewString("string_dictionary_size"), scm.NewInt(cs.SizeByType[TypeStringDict]),
					scm.NewString("string_dictionary_count"), scm.NewInt(cs.CountByType[TypeStringDict]),
					scm.NewString("maintenance_memory"), scm.NewInt(maintenance.Used),
					scm.NewString("maintenance_memory_peak"), scm.NewInt(maintenance.Peak),
					scm.NewString("maintenance_memory_budget"), scm.NewInt(maintenance.Capacity),
				})
			} else if len(a) == 1 && a[0].IsCustom(TagTable) {
				return scm.NewString(TableFromScmer(a[0]).PrintMemUsage())
			} else if len(a) == 1 {
				return scm.NewString(GetDatabase(scm.String(a[0])).PrintMemUsage())
			} else if len(a) == 2 {
				return scm.NewString(GetDatabase(scm.String(a[0])).GetTable(scm.String(a[1])).PrintMemUsage())
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "return system statistics as assoc. process_memory is exact process RSS; evictable_memory and its per-owner size/count fields are disjoint estimated Go payload ownership; non_evictable_process_memory is the RSS remainder including allocator, runtime, stacks, and untracked shared overhead. maintenance_memory reports estimated scratch RAM currently reserved by maintenance jobs. shard_memory remains a compatibility alias for evictable_memory.\n(stat schema) and (stat schema tbl) return disjoint owner-payload estimates, not per-schema RSS.",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "(optional) database name for detailed string output", Optional: true},
				{Kind: "string", Label: "table", Description: "(optional) table name for detailed string output", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "totalmem",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scm.NewInt(totalMemoryBytes())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Returns memory available to the process in bytes (physical RAM capped by cgroup v2 memory.max)",
			Return: &scm.TypeDescriptor{Kind: "number"},
			Const:  true,
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "resolve_column_name",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			if db == nil {
				return scm.NewNil()
			}
			t := db.GetTable(scm.String(a[1]))
			if t == nil {
				return scm.NewNil()
			}
			name, ok := t.ResolveColumnName(scm.String(a[2]), scm.ToBool(a[3]))
			if !ok {
				return scm.NewNil()
			}
			return scm.NewString(name)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "resolve a physical column name from immutable table metadata",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database name"},
				{Kind: "string", Label: "table", Description: "table name"},
				{Kind: "string", Label: "column", Description: "column name"},
				{Kind: "bool", Label: "ignorecase", Description: "whether identifier case is ignored"},
			},
			Return: &scm.TypeDescriptor{Kind: "string|nil", Transfer: false},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "show",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 0 && a[0].IsNil() {
				return scm.NewNil()
			}
			if len(a) == 3 && a[0].IsString() && a[1].IsBool() {
				tx := scmerToTxContext(a[2])
				db := GetDatabase(a[0].String())
				if db == nil {
					return scm.NewNil()
				}
				db.GetRead(tx)
				if !a[1].Bool() {
					return db.ShowTables(tx)
				}
				return db.showTableMetadata(tx)
			}
			if (len(a) == 4 || len(a) == 5) && !a[0].IsCustom(TagTable) && a[1].IsString() && a[1].String() == "column" {
				if target, ok := a[0].Any().(*privateTableInput); ok {
					tx := target.tx
					if len(a) == 5 {
						tx = scmerToTxContext(a[4])
					}
					return target.call(tx, "private_column", a[2], a[3])
				}
			}
			// table-based overloads: (show table) / (show recset) → columns,
			// (show table "statistics") / (show recset "statistics") → index stats, etc.
			if len(a) >= 1 && (a[0].IsCustom(TagTable) || a[0].IsCustom(TagRecSet)) {
				t := (*table)(nil)
				if a[0].IsCustom(TagRecSet) {
					t = RecSetFromScmer(a[0]).table
				} else {
					t = TableFromScmer(a[0])
				}
				if len(a) == 3 && a[1].IsString() && a[1].String() == "identity" {
					return t.NativeIdentity(scmerToTxContext(a[2]), schemaReadDefinitions, nil)
				}
				if (len(a) == 2 || len(a) == 3) && a[1].IsString() && a[1].String() == "name" {
					var tx *TxContext
					if len(a) == 3 {
						tx = scmerToTxContext(a[2])
						t.requireCatalogDataVisibility(tx)
					}
					return scm.NewString(t.visibleNameAt(tx, t.schema.catalogView()))
				}
				if (len(a) == 2 || len(a) == 3) && a[1].IsString() && a[1].String() == "statement_triggers" {
					var tx *TxContext
					if len(a) == 3 {
						tx = scmerToTxContext(a[2])
					}
					t.NativeIdentity(tx, schemaReadDefinitions, nil)
					return t.statementTriggerDeclarations(tx)
				}
				if len(a) == 3 && a[1].IsString() && (a[1].String() == "constraints" || a[1].String() == "declarations" || a[1].String() == "logical_indexes") {
					tx := scmerToTxContext(a[2])
					if a[1].String() == "logical_indexes" {
						return t.descriptiveMetadataForTx(tx).metadata.indexRows
					}
					if a[1].String() == "constraints" {
						return t.descriptiveMetadataForTx(tx).metadata.constraints
					}
					return t.Declarations(tx)
				}
				if (len(a) == 2 || len(a) == 3) && a[1].IsString() && a[1].String() == "columns" {
					var tx *TxContext
					if len(a) == 3 {
						tx = scmerToTxContext(a[2])
					}
					return t.ShowColumns(tx)
				}
				if (len(a) == 3 || len(a) == 4 || len(a) == 5) && a[1].IsString() && a[1].String() == "computation" {
					var tx *TxContext
					if len(a) == 5 {
						tx = scmerToTxContext(a[4])
					}
					return t.ShowComputation(a[2].String(), len(a) >= 4 && a[3].Bool(), tx)
				}
				if (len(a) == 3 || len(a) == 4 || len(a) == 5) && a[1].IsString() && a[1].String() == "column" {
					var tx *TxContext
					if len(a) == 5 {
						tx = scmerToTxContext(a[4])
					}
					return t.ShowColumn(a[2].String(), len(a) >= 4 && a[3].Bool(), tx)
				}
				if len(a) == 3 && a[1].IsString() && (a[1].String() == "statistics" || a[1].String() == "indexes") {
					return showBuildIndexRows(t.schema, t, a[1].String() == "indexes", scmerToTxContext(a[2]))
				}
				if len(a) >= 2 && a[1].IsString() && a[1].String() == "identity" {
					var tx *TxContext
					if len(a) > 2 {
						tx = scmerToTxContext(a[2])
					}
					return t.NativeIdentity(tx, schemaReadDefinitions, nil)
				}
				if len(a) == 1 {
					return t.ShowColumns(nil)
				}
				if len(a) == 2 {
					if a[1].IsString() && scm.String(a[1]) == "memory" {
						return showBuildMemory(t.residentMemory())
					}

					if a[1].IsString() && a[1].String() == "logical_indexes" {
						return t.descriptiveMetadataForTx(nil).metadata.indexRows
					}
					if a[1].IsString() && a[1].String() == "declarations" {
						return t.Declarations(nil)
					}
					if a[1].IsString() && scm.String(a[1]) == "constraints" {
						return t.Constraints()
					}
					if a[1].IsString() && scm.String(a[1]) == "statistics" {
						return showBuildIndexRows(t.schema, t, false, nil)
					}
					if a[1].IsString() && scm.String(a[1]) == "indexes" {
						return showBuildIndexRows(t.schema, t, true, nil)
					}
					if a[1].IsBool() && a[1].Bool() {
						return showBuildMeta(t.schema, t)
					}
				}
				return t.ShowColumns(nil)
			}
			if len(a) == 0 {
				// list databases
				dbs := databases.GetAll()
				result := make([]scm.Scmer, len(dbs))
				for i, db := range dbs {
					result[i] = scm.NewString(db.Name)
				}
				return scm.NewSlice(result)
			} else if len(a) == 1 {
				// list table names
				db := GetDatabase(scm.String(a[0]))
				if db == nil {
					return scm.NewNil() // use this to check if a database exists
				}
				db.GetRead(nil)
				return db.ShowTables()
			} else if len(a) == 2 {
				db := GetDatabase(scm.String(a[0]))
				if db == nil {
					panic("database " + scm.String(a[0]) + " does not exist")
				}
				db.GetRead(nil)
				// (show schema true) → full table listing
				if a[1].IsBool() && a[1].Bool() {
					return db.showTableMetadata(nil)
				}
				// (show schema tbl) → column defs
				tableArg := a[1]
				if rows, ok := scmerSlice(tableArg); ok {
					return showColumnsForRows(rows)
				}
				t := db.GetTable(scm.String(tableArg))
				if t == nil {
					if len(scm.String(tableArg)) > 0 && scm.String(tableArg)[0] == '.' {
						// temp table does not exist yet - return empty schema
						return scm.NewSlice(nil)
					}
					panic("table " + scm.String(a[0]) + "." + scm.String(tableArg) + " does not exist")
				}
				return t.ShowColumns(nil)
			} else if len(a) == 3 {
				db := GetDatabase(scm.String(a[0]))
				if db == nil {
					panic("database " + scm.String(a[0]) + " does not exist")
				}
				db.GetRead(nil)
				t := db.GetTable(scm.String(a[1]))
				if t == nil {
					panic("show3: table " + scm.String(a[0]) + "." + scm.String(a[1]) + " does not exist")
				}
				if a[2].IsString() && scm.String(a[2]) == "memory" {
					return showBuildMemory(t.residentMemory())
				}
				if a[2].IsString() && a[2].String() == "logical_indexes" {
					return t.descriptiveMetadataForTx(nil).metadata.indexRows
				}
				if a[2].IsString() && a[2].String() == "declarations" {
					return t.Declarations(nil)
				}
				if a[2].IsString() && scm.String(a[2]) == "constraints" {
					return t.Constraints()
				}
				if a[2].IsString() && a[2].String() == "statement_triggers" {
					return t.statementTriggerDeclarations(nil)
				}
				// (show schema tbl "statistics"|"indexes") → index metadata
				if a[2].IsString() && scm.String(a[2]) == "statistics" {
					return showBuildIndexRows(db, t, false, nil)
				}
				if a[2].IsString() && scm.String(a[2]) == "indexes" {
					return showBuildIndexRows(db, t, true, nil)
				}
				// (show schema tbl true) → full table info {columns, meta, shards}
				if a[2].IsBool() && a[2].Bool() {
					shards := t.ActiveShards()
					shardRows := make([]scm.Scmer, 0, len(shards))
					for i, s := range shards {
						shardRows = append(shardRows, showBuildShardRow(t, i, s))
					}
					// build trigger info
					t.mu.Lock()
					headers := t.descriptiveTriggerHeadersLocked(nil)
					t.mu.Unlock()
					triggerRows := make([]scm.Scmer, 0, len(headers))
					for _, tr := range headers {
						triggerRows = append(triggerRows, scm.NewSlice([]scm.Scmer{
							scm.NewString("name"), scm.NewString(tr.Name),
							scm.NewString("timing"), scm.NewString(tr.Timing.sourceName()),
							scm.NewString("events"), statementTriggerEventNames(tr.StatementEvents),
							scm.NewString("hidden"), scm.NewBool(tr.Hidden),
							scm.NewString("system"), scm.NewBool(tr.IsSystem),
							scm.NewString("priority"), scm.NewInt(int64(tr.Priority)),
						}))
					}
					memory := showBuildMemory(t.residentMemory()).Slice()
					return scm.NewSlice(append(memory, []scm.Scmer{
						scm.NewString("columns"), t.ShowColumns(nil),
						scm.NewString("meta"), showBuildMeta(db, t),
						scm.NewString("shards"), scm.NewSlice(shardRows),
						scm.NewString("triggers"), scm.NewSlice(triggerRows),
					}...))
				}
				// (show schema tbl N) → shard N overview
				if a[2].IsInt() || a[2].IsFloat() {
					shards := t.ActiveShards()
					idx := int(scm.ToInt(a[2]))
					if idx < 0 || idx >= len(shards) {
						panic("shard index out of range")
					}
					return showBuildShardRow(t, idx, shards[idx])
				}
				panic("invalid call of show")
			} else if len(a) == 4 {
				// (show schema tbl N true) → full shard info with columns and indexes
				if (a[2].IsInt() || a[2].IsFloat()) && a[3].IsBool() && a[3].Bool() {
					db := GetDatabase(scm.String(a[0]))
					if db == nil {
						panic("database " + scm.String(a[0]) + " does not exist")
					}
					db.GetRead(nil)
					t := db.GetTable(scm.String(a[1]))
					if t == nil {
						panic("table " + scm.String(a[0]) + "." + scm.String(a[1]) + " does not exist")
					}
					shards := t.ActiveShards()
					idx := int(scm.ToInt(a[2]))
					if idx < 0 || idx >= len(shards) {
						panic("shard index out of range")
					}
					s := shards[idx]
					// build shard overview fields
					overview := showBuildShardRow(t, idx, s)
					// build columns detail
					var colRows scm.Scmer
					var indexRows scm.Scmer
					if s == nil {
						colRows = scm.NewSlice([]scm.Scmer{})
						indexRows = scm.NewSlice([]scm.Scmer{})
					} else {
						s.mu.RLock()
						deltaCount := len(s.deltaRows())
						colSlice := make([]scm.Scmer, 0, len(t.Columns))
						for _, col := range t.Columns {
							cs := s.columns[col.Name]
							var typStr string
							var colSize uint
							if cs != nil {
								typStr = cs.String()
								colSize = cs.ComputeSize()
							} else {
								typStr = "unloaded"
								colSize = 0
							}
							var deltaSize uint
							if dIdx, ok := s.deltaColumns[col.Name]; ok {
								for _, entry := range s.deltaRows() {
									row := entry.Slice()
									if dIdx < len(row) {
										deltaSize += row[dIdx].ComputeSize()
									}
								}
							}
							colSlice = append(colSlice, scm.NewSlice([]scm.Scmer{
								scm.NewString("name"), scm.NewString(col.Name),
								scm.NewString("compression"), scm.NewString(typStr),
								scm.NewString("size_bytes"), scm.NewInt(int64(colSize)),
								scm.NewString("delta_count"), scm.NewInt(int64(deltaCount)),
								scm.NewString("delta_size_bytes"), scm.NewInt(int64(deltaSize)),
							}))
						}
						colRows = scm.NewSlice(colSlice)
						indexes := s.indexDirectorySnapshot()
						idxSlice := make([]scm.Scmer, 0, len(indexes))
						for _, ix := range indexes {
							ix.mu.Lock()
							orders := make([]scm.Scmer, len(ix.ColOrderMeta))
							for i, order := range ix.ColOrderMeta {
								orders[i] = scm.NewString(order)
							}
							idxSlice = append(idxSlice, scm.NewSlice([]scm.Scmer{
								scm.NewString("cols"), scm.NewString(ix.String()),
								scm.NewString("orders"), scm.NewSlice(orders),
								scm.NewString("active"), scm.NewBool(ix.baseState != nil && ix.baseState.active),
								scm.NewString("native"), scm.NewBool(ix.Native),
								scm.NewString("savings"), scm.NewFloat(ix.loadSavings()),
								scm.NewString("size_bytes"), scm.NewInt(int64(ix.computeSizeLocked())),
							}))
							ix.mu.Unlock()
						}
						indexRows = scm.NewSlice(idxSlice)
						s.mu.RUnlock()
					}
					// merge overview fields with columns and indexes
					overviewSlice := overview.Slice()
					result := make([]scm.Scmer, 0, len(overviewSlice)+4)
					result = append(result, overviewSlice...)
					result = append(result, scm.NewString("columns"), colRows)
					result = append(result, scm.NewString("indexes"), indexRows)
					return scm.NewSlice(result)
				}
				panic("invalid call of show")
			}
			panic("invalid call of show")
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "show databases/tables/columns/shards\n\n(show schema tbl \"memory\") / (show table_handle \"memory\") explicitly traverses resident owners: data_size_bytes + index_size_bytes = size_bytes; data includes metadata, temporary columns, dictionaries and blob caches. Cold data is never loaded.\n(show schema tbl \"declarations\") / (show table_handle \"declarations\") borrows one immutable descriptive columns/constraints publication without statistics.\n(show schema tbl \"constraints\") / (show table_handle \"constraints\") borrows immutable unique/foreign-key declarations in O(1), without storage traversal.\n(show) lists database names\n(show schema) lists table names\n(show table_handle) lists the memoized column defs\n(show table_handle \"name\") returns the immutable published name\n(show table_handle true) returns table metadata\n(show table_handle \"column\" name [ignore_case]) borrows one immutable column description or returns nil\n(show table_handle \"statistics\") returns index statistics\n(show schema true) lists tables with full info: [{name,engine,row_count,size_bytes,collation,comment},...]\n(show schema tbl) lists column defs\n(show schema tbl true) returns full diagnostic assoc {columns,meta,shards,triggers} plus all memory fields\n(show schema tbl N) returns shard N overview assoc {shard,state,main_count,delta,deletions,size_bytes}\n(show schema tbl N true) returns shard N full assoc adding columns and indexes\n(show schema tbl \"statistics\") returns INFORMATION_SCHEMA index statistics\n(show schema tbl \"indexes\") returns MySQL SHOW INDEX rows",
			Params: []*scm.TypeDescriptor{
				{Kind: "string|table|recset", Label: "schema_or_table", Description: "(optional) database name or resolved table/recset handle", Optional: true},
				{Kind: "string|bool", Label: "table_or_property", Description: "(optional) table name, true for full info, or \"name\"/\"memory\"/\"constraints\"/\"statistics\"/\"columns\"/\"column\" for a handle", Optional: true},
				{Kind: "any", Label: "property_or_tx", Description: "(optional) shard index, column name, metadata selector, or transaction for a columns selector", Optional: true},
				{Kind: "bool", Label: "full_or_ignore_case", Description: "(optional) full shard details, or case-insensitive column-name lookup for a column selector", Optional: true},
				{Kind: "any", Label: "tx", Description: "(optional) transaction for a column selector", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any", Transfer: false},
		},
	})
	// show_triggers(schema, table): returns a list of triggers for a table (non-system triggers only)
	scm.Declare(&en, &scm.Declaration{
		Name: "show_triggers",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			if db == nil {
				panic("database " + scm.String(a[0]) + " does not exist")
			}
			tx := sourceSCMTransaction(a, 2)
			db.GetRead(tx)
			db.ensureLoaded()
			rows := make([]scm.Scmer, 0)
			tables := db.tables.GetAll()
			for _, t := range tables {
				if !t.visibleIn(tx, db.catalogView().version) {
					continue
				}
				// If table name specified, filter
				if len(a) >= 2 && scm.String(a[1]) != t.Name {
					continue
				}
				t.mu.Lock()
				headers := t.descriptiveTriggerHeadersLocked(tx)
				t.mu.Unlock()
				for _, tr := range headers {
					// Skip system/internal triggers — only show user-visible ones
					if tr.IsSystem || tr.Hidden {
						continue
					}
					// MySQL SHOW TRIGGERS format:
					// Trigger, Event, Table, Statement, Timing, Created, sql_mode, Definer, character_set_client, collation_connection, Database Collation
					timing := "BEFORE"
					event := "INSERT"
					switch tr.Timing {
					case BeforeInsert:
						timing, event = "BEFORE", "INSERT"
					case AfterInsert:
						timing, event = "AFTER", "INSERT"
					case BeforeUpdate:
						timing, event = "BEFORE", "UPDATE"
					case AfterUpdate:
						timing, event = "AFTER", "UPDATE"
					case BeforeDelete:
						timing, event = "BEFORE", "DELETE"
					case AfterDelete:
						timing, event = "AFTER", "DELETE"
					case AfterStatement:
						timing, event = "AFTER STATEMENT", strings.ToUpper(strings.Join(tr.StatementEvents, ","))
					case ReplaceStatement:
						timing, event = "REPLACE STATEMENT", strings.ToUpper(strings.Join(tr.StatementEvents, ","))
					}
					funcStr := ""
					if !tr.Func.IsNil() {
						funcStr = scm.String(tr.Func)
					}
					statement := ""
					if tr.Language == "sql" || tr.Timing.isStatement() {
						statement = tr.Source
					}
					rows = append(rows, scm.NewSlice([]scm.Scmer{
						scm.NewString("Trigger"), scm.NewString(tr.Name),
						scm.NewString("Event"), scm.NewString(event),
						scm.NewString("StatementEvents"), statementTriggerEventNames(tr.StatementEvents),
						scm.NewString("Disabled"), scm.NewBool(tr.Disabled),
						scm.NewString("Table"), scm.NewString(t.Name),
						scm.NewString("Statement"), scm.NewString(statement),
						scm.NewString("Timing"), scm.NewString(timing),
						scm.NewString("Created"), scm.NewNil(),
						scm.NewString("sql_mode"), scm.NewString(""),
						scm.NewString("Definer"), scm.NewString(""),
						scm.NewString("character_set_client"), scm.NewString("utf8mb4"),
						scm.NewString("collation_connection"), scm.NewString("utf8mb4_general_ci"),
						scm.NewString("Database Collation"), scm.NewString("utf8mb4_general_ci"),
						scm.NewString("FuncStr"), scm.NewString(funcStr),
					}))
				}
			}
			return scm.NewSlice(rows)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "show triggers for a given table",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database name"},
				{Kind: "string", Label: "table", Description: "(optional) table name, if omitted shows all triggers in schema", Optional: true},
				{Kind: "any", Label: "transaction", Description: "native declaration visibility", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "rebuild",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) > 0 && a[0].IsCustom(TagTable) {
				if len(a) > 5 {
					panic("table rebuild accepts table, all, repartition, transaction and completion requirement")
				}
				all := len(a) > 1 && scm.ToBool(a[1])
				repartition := true
				if len(a) > 2 {
					repartition = scm.ToBool(a[2])
				}
				var tx *TxContext
				if len(a) > 3 {
					tx = scmerToTxContext(a[3])
				}
				result := RebuildTable(TableFromScmer(a[0]), all, repartition, tx)
				if result.err != nil {
					panic(result.err)
				}
				if len(a) > 4 && scm.ToBool(a[4]) && !result.complete {
					panic("native table rebuild did not complete")
				}
				return scm.NewString(result.duration)
			}
			if len(a) > 2 {
				panic("global rebuild accepts at most all and repartition")
			}
			all := false
			if len(a) > 0 && scm.ToBool(a[0]) {
				all = true
			}
			repartition := true
			if len(a) > 1 {
				repartition = scm.ToBool(a[1])
			}

			return scm.NewString(Rebuild(all, repartition))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "rebuilds main storages and returns the amount of time it took; with a table handle, rebuilds only that table",
			Params: []*scm.TypeDescriptor{
				{Kind: "bool|table", Label: "table_or_all", Description: "table handle for a table-local rebuild; otherwise whether to rebuild unchanged shards globally (default: false)", Optional: true},
				{Kind: "bool", Label: "all_or_repartition", Description: "with a table: whether to rebuild unchanged shards; globally: whether to repartition (default: true)", Optional: true},
				{Kind: "bool", Label: "repartition", Description: "with a table handle, whether to repartition that table (default: true)", Optional: true},
				{Kind: "any", Label: "transaction", Description: "with a table handle, the actual invoking native transaction", Optional: true},
				{Kind: "bool", Label: "require_complete", Description: "with a table handle, reject a busy, cold or delegated rebuild that did not complete", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "string"},
		},
	})
	// clean() is intentionally not exposed as a SQL function.
	// It runs automatically at startup (in a background goroutine) after LoadDatabases().

	scm.Declare(&en, &scm.Declaration{
		Name: "loadCSV",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			// schema, table, filename, delimiter
			start := time.Now()

			delimiter := ";"
			if len(a) > 3 {
				delimiter = scm.String(a[3])
			}
			firstline := true
			if len(a) > 4 {
				firstline = scm.ToBool(a[4])
			}
			stream, ok := a[2].Any().(io.Reader)
			if !ok {
				panic("loadCSV expects a stream")
			}
			LoadCSV(scm.String(a[0]), scm.String(a[1]), stream, delimiter, firstline)

			return scm.NewString(fmt.Sprint(time.Since(start)))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "loads a CSV stream into a table and returns the amount of time it took.\nThe first line of the file must be the headlines. The headlines must match the table's columns exactly.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database"},
				{Kind: "string", Label: "table", Description: "name of the table"},
				{Kind: "stream", Label: "stream", Description: "CSV file, load with: (stream filename)"},
				{Kind: "string", Label: "delimiter", Description: "(optional) delimiter defaults to \";\"", Optional: true},
				{Kind: "bool", Label: "firstline", Description: "(optional) if the first line contains the column names (otherwise, the tables column order is used)", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "string"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "loadJSON",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			// schema, filename
			start := time.Now()

			stream, ok := a[1].Any().(io.Reader)
			if !ok {
				panic("loadJSON expects a stream")
			}
			LoadJSON(scm.String(a[0]), stream)

			return scm.NewString(fmt.Sprint(time.Since(start)))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "loads a .jsonl file from stream into a database and returns the amount of time it took.\nJSONL is a linebreak separated file of JSON objects. Each JSON object is one dataset in the database. Before you add rows, you must declare the table in a line '#table <tablename>'. All other lines starting with # are comments. Columns are created dynamically as soon as they occur in a json object.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database where you want to put the tables in"},
				{Kind: "stream", Label: "stream", Description: "stream of the .jsonl file, read with: (stream filename)"},
			},
			Return: &scm.TypeDescriptor{Kind: "string"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "flush_scan_log",
		Fn: func(...scm.Scmer) scm.Scmer {
			timer := time.NewTimer(5 * time.Second)
			defer timer.Stop()
			if !flushScanLog(scanLogQueue, timer.C) {
				panic("scan log flush timed out")
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
			Description: "Wait for earlier queued scan statistics to finish processing before an isolated reset or read. Dropped samples are not recovered.",
			Return:      &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "settings",

		Fn: ChangeSettings,
		Type: &scm.TypeDescriptor{Kind: "func", Description: "reads or writes a global settings value. This modifies your data/settings.json.",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "key", Description: "name of the key to set or get (for reference, rts)", Optional: true},
				{Kind: "any", Label: "value", Description: "new value of that setting", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "register_storage_failure_hook",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			classValues := a[1].Slice()
			classes := make([]string, len(classValues))
			for index, class := range classValues {
				classes[index] = scm.String(class)
			}
			cooldownSeconds := int64(scm.ToInt(a[2]))
			if cooldownSeconds < 0 || cooldownSeconds > int64((1<<63-1)/time.Second) {
				panic("storage failure hook cooldown is out of range")
			}
			registerPersistenceFailureHook(scm.String(a[0]), classes, time.Duration(cooldownSeconds)*time.Second, a[3])
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "registers or replaces a named process-local asynchronous callback for selected persistence failure classes; repeated failures with the same hook, class, backend, database, and operation are coalesced during the cooldown",
			HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "name", Description: "stable name used to replace this hook"},
				{Kind: "list", Label: "classes", Description: "exact failure classes to receive; use * for every class", Element: &scm.TypeDescriptor{Kind: "string"}},
				{Kind: "number", Label: "cooldown_seconds", Description: "minimum seconds between callbacks for one failure fingerprint"},
				{Kind: "func", Label: "callback", Description: "called with an assoc containing class, backend, database, operation, error, outcome_unknown, suppressed_count, and timestamp", Params: []*scm.TypeDescriptor{{Kind: "assoc", Label: "failure"}}, Return: &scm.TypeDescriptor{Kind: "any", Label: "ignored"}},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "unregister_storage_failure_hook",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			unregisterPersistenceFailureHook(scm.String(a[0]))
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "removes one named process-local persistence failure callback", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "string", Label: "name"}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "clear_storage_failure_hooks",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			clearPersistenceFailureHooks()
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "removes all process-local persistence failure callbacks", HasSideEffects: true,
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	initProcedureBuiltins(&en)
	initCheckBuiltins(&en)

	// Trigger management
	scm.Declare(&en, &scm.Declaration{
		Name: "registertriggerlanguage",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			registerTriggerLanguage(scm.String(a[0]), a[1], len(a) > 2 && scm.ToBool(a[2]), len(a) > 3 && scm.ToBool(a[3]), len(a) > 4 && scm.ToBool(a[4]))
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "registers or replaces a process-local compiler for persistent trigger source; compiler is called as (source context)", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "language", Description: "persistent trigger language identifier"},
				{Kind: "func", Label: "compiler", Description: "compile lambda accepting source and an assoc context"},
				{Kind: "bool", Label: "replication_safe", Optional: true, Description: "accept untrusted source and honor schema_only context"},
				{Kind: "bool", Label: "row_predicate", Optional: true, Description: "trusted compiler promises a row-local four-argument scalar predicate returning BOOL or NULL"},
				{Kind: "bool", Label: "statement_body", Optional: true, Description: "trusted compiler accepts event-specific after_statement timing and returns a four-argument native transition-relation body"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createcreatetabletrigger",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if (scm.String(a[3]) == "") != (scm.String(a[4]) == "") {
				panic("trigger source and language must either both be set or both be empty")
			}
			body, deferredPlan := unwrapDeferredTriggerBody(a[5])
			if triggerScmerMissing(body) && !triggerScmerMissing(deferredPlan) {
				body = evaluateTriggerPlan(deferredPlan)
			}
			if triggerScmerMissing(body) && scm.String(a[4]) == "" {
				panic("create-table trigger body must not be empty")
			}
			trigger := TriggerDescription{
				Name:     scm.String(a[2]),
				Timing:   AfterCreateTable,
				Func:     body,
				Source:   scm.String(a[3]),
				Language: scm.String(a[4]),
				Hidden:   !scm.ToBool(a[6]),
			}
			finalizeTriggerCompilation(&trigger)
			registerCreateTableTrigger(CreateTableTriggerRegistration{
				Schema:   scm.String(a[0]),
				Table:    scm.String(a[1]),
				Name:     trigger.Name,
				Source:   trigger.Source,
				Language: trigger.Language,
				Hidden:   trigger.Hidden,
				Priority: trigger.Priority,
				Async:    trigger.Async,
				Func:     trigger.Func,
			})
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "registers a lifecycle trigger that fires synchronously after a future createtable for the given schema/table succeeds", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database"},
				{Kind: "string", Label: "table", Description: "name of the table to watch for creation"},
				{Kind: "string", Label: "name", Description: "name of the trigger"},
				{Kind: "string", Label: "source", Description: "authoritative trigger source, or empty for compiled internal triggers"},
				{Kind: "string", Label: "language", Description: "registered source language, or empty when body is the durable definition"},
				{Kind: "any", Label: "body", Description: "trigger body (Scheme procedure or deferred trigger expression)"},
				{Kind: "bool", Label: "visible", Description: "true = user trigger, false = internal trigger"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "dropcreatetabletrigger",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			schema := scm.String(a[0])
			table := scm.String(a[1])
			name := scm.String(a[2])
			if dropCreateTableTrigger(schema, table, name) {
				return scm.NewBool(true)
			}
			if scm.ToBool(a[3]) {
				return scm.NewBool(false)
			}
			panic("create-table trigger " + schema + "." + table + ":" + name + " does not exist")
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "removes a registered create-table lifecycle trigger", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database"},
				{Kind: "string", Label: "table", Description: "name of the table watched for creation"},
				{Kind: "string", Label: "name", Description: "name of the trigger"},
				{Kind: "bool", Label: "ifexists", Description: "don't throw error if trigger doesn't exist"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "createtrigger",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			cacheOperand, originalOperand := normalizeNativeTriggerOperands(a[7:])
			t := TableFromScmer(a[0])
			db := t.schema

			name := scm.String(a[1])
			timingStr := scm.String(a[2])
			var timing TriggerTiming
			switch timingStr {
			case "before_insert":
				timing = BeforeInsert
			case "after_insert":
				timing = AfterInsert
			case "before_update":
				timing = BeforeUpdate
			case "after_update":
				timing = AfterUpdate
			case "before_delete":
				timing = BeforeDelete
			case "after_delete":
				timing = AfterDelete
			case "after_drop_table":
				timing = AfterDropTable
			case "after_drop_column":
				timing = AfterDropColumn
			case "after_invalidate":
				timing = AfterInvalidate
			default:
				panic("invalid trigger timing: " + timingStr)
			}

			source := scm.String(a[3])
			language := scm.String(a[4])
			if (source == "") != (language == "") {
				panic("trigger source and language must either both be set or both be empty")
			}
			body, deferredPlan := unwrapDeferredTriggerBody(a[5])
			visible := scm.ToBool(a[6])
			if visible {
				requireTableMaintenance(db.Name, t.Name, maintenanceAlter)
			}

			trigger := TriggerDescription{
				Name:     name,
				Timing:   timing,
				Func:     body,
				FuncPlan: deferredPlan,
				Source:   source,
				Language: language,
				Hidden:   !visible,
				Priority: 0,
			}
			currentTx := scmerToTxContext(originalOperand)
			if !originalOperand.IsNil() && currentTx == nil {
				panic("createtrigger requires a live native transaction capability")
			}
			if !cacheOperand.IsNil() {
				target := TableFromScmer(cacheOperand)
				if visible || !target.isEphemeralQueryTable() {
					panic("runtime trigger targets require an internal canonical cache")
				}
				defer trigger.bindCacheTarget(target)()
				finalizeTriggerCompilation(&trigger)
				// Maintained canonical cache declarations outlive the using
				// transaction and are retired only by the cache owner.
				t.ddlMu.Lock()
				defer t.ddlMu.Unlock()
				db.schemalock.Lock()
				defer db.schemalock.Unlock()
				t.replaceTrigger(trigger)
				db.schemaDirty.Store(true)
				return scm.NewBool(true)
			}
			finalizeTriggerCompilation(&trigger)
			return schemaMutation(currentTx, []*table{t}, schemaMutationTriggerDefinitions, func(currentTx *TxContext) scm.Scmer {
				defer db.GetWrite(currentTx).Release()
				t.ddlMu.Lock()
				defer t.ddlMu.Unlock()
				db.schemalock.Lock()
				locked := true
				defer func() {
					if locked {
						db.schemalock.Unlock()
					}
				}()
				t.replaceTrigger(trigger, currentTx)
				locked = false
				db.saveLockedAndUnlock(currentTx, t.schemaSaveMode(), t)
				return scm.NewBool(true)
			})
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "creates a new trigger on a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "table", Label: "table"},
				{Kind: "string", Label: "name", Description: "name of the trigger"},
				{Kind: "string", Label: "timing", Description: "one of: before_insert, after_insert, before_update, after_update, before_delete, after_delete"},
				{Kind: "string", Label: "source", Description: "authoritative trigger source, or empty for compiled internal triggers"},
				{Kind: "string", Label: "language", Description: "registered source language, or empty when body is the durable definition"},
				{Kind: "any", Label: "body", Description: "trigger body (parsed Scheme expression)"},
				{Kind: "bool", Label: "visible", Description: "true = user trigger (shown in SHOW TRIGGERS), false = internal trigger (hidden)"},
				{Kind: "any", Label: "cache_target_or_transaction", Optional: true, Description: "opaque native cache table or transaction; current order is cache then transaction, permanent legacy order is transaction then cache; nil means absent"},
				{Kind: "any", Label: "transaction_or_cache_target", Optional: true, Description: "remaining opaque native transaction or cache table; duplicate capability roles and other values are rejected"},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "droptrigger",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			db := GetDatabase(scm.String(a[0]))
			if db == nil {
				if scm.ToBool(a[2]) {
					return scm.NewBool(false)
				}
				panic("database " + scm.String(a[0]) + " does not exist")
			}

			name := scm.String(a[1])
			var currentTx *TxContext
			if len(a) > 3 {
				currentTx = scmerToTxContext(a[3])
			}
			if db.dropTrigger(currentTx, name) {
				return scm.NewBool(true)
			}
			if scm.ToBool(a[2]) {
				return scm.NewBool(false)
			}
			panic("trigger " + name + " does not exist")
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "removes a trigger from a table", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "name of the database"},
				{Kind: "string", Label: "name", Description: "name of the trigger"},
				{Kind: "bool", Label: "ifexists", Description: "don't throw error if trigger doesn't exist"},
				{Kind: "any", Label: "transaction", Optional: true},
			},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	initMySQLImport(en)
	initPSQLImport(en)
	initDashboard(en)
	initMetricsDeclarations(en)
	scm.DeclareInSection("Sync", &en, &scm.Declaration{
		Name: "newcachemap",

		Fn: NewCacheMap,
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Creates a threadsafe cache with LRU eviction. (cache key value) stores, (cache key) reads or calls the constructor factory(key), (cache) lists keys. (cache key query_state factory) reads or calls factory(), sharing concurrent misses. The access-local factory overrides the constructor factory; failures are retried.",
			Params: []*scm.TypeDescriptor{{Kind: "func", Label: "factory", Optional: true,
				Params: []*scm.TypeDescriptor{{Kind: "any", Label: "key"}},
				Return: &scm.TypeDescriptor{Kind: "any"}}},
			Return: cacheMapCallableType,
		},
	})
	initTransaction(en)
	initFKBuiltins(en)
	initTriggerDeclarations(&en)
	initDatabaseSequences(&en)
}

func PrintMemUsage() string {
	m := scm.CachedMemStats()
	// For info on each, see: https://golang.org/pkg/runtime/#MemStats
	var b strings.Builder
	b.WriteString(fmt.Sprintf("Alloc = %v MiB\tTotalAlloc = %v MiB\tSys = %v MiB\tNumGC = %v", units.BytesSize(float64(m.Alloc)), units.BytesSize(float64(m.TotalAlloc)), units.BytesSize(float64(m.Sys)), m.NumGC))

	// CacheManager evictable memory breakdown
	b.WriteString("\n\nCache\n======\n")
	b.WriteString(GlobalCache.Stat().FormatStat())
	maintenance := GlobalMaintenanceRAMBudget.Stat()
	b.WriteString(fmt.Sprintf("MaintenanceBudget = %s\tReserved = %s\tPeak = %s\n",
		units.BytesSize(float64(maintenance.Capacity)),
		units.BytesSize(float64(maintenance.Used)),
		units.BytesSize(float64(maintenance.Peak))))

	for _, db := range databases.GetAll() {
		b.WriteString("\n\n" + db.Name + " [" + sharedStateStr(db.srState) + "]\n======\n")
		b.WriteString(db.PrintMemUsage())
	}
	return b.String()
}

func sharedStateStr(s SharedState) string {
	switch s {
	case COLD:
		return "COLD"
	case SHARED:
		return "SHARED"
	case WRITE:
		return "WRITE"
	default:
		return "UNKNOWN"
	}
}

func (db *database) PrintMemUsage() string {
	var b strings.Builder
	if db.srState == COLD {
		b.WriteString("State: COLD (no schema loaded)\n")
		return b.String()
	}
	b.WriteString("Disjoint owner-payload estimate (not RSS; excludes Go runtime, allocator slack, stacks, and shared process overhead)\n")
	b.WriteString("Table                    \tColumns\tShards\tBase\tIndexes\tTemp columns\tString dicts\tBlob caches\tMetadata\tTotal\n")
	var total memoryOwnerSnapshot
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	for _, t := range db.tables.GetAll() {
		snapshot := t.memoryOwnerSnapshotLocked()
		b.WriteString(fmt.Sprintf("%-25s\t%d\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			t.Name, len(t.Columns), len(t.ActiveShards()),
			units.BytesSize(float64(snapshot.base)),
			units.BytesSize(float64(snapshot.indexes)),
			units.BytesSize(float64(snapshot.tempColumns)),
			units.BytesSize(float64(snapshot.stringDictionaries)),
			units.BytesSize(float64(snapshot.blobCaches)),
			units.BytesSize(float64(snapshot.metadata)),
			units.BytesSize(float64(snapshot.total()))))
		total.add(snapshot)
	}
	databaseMetadata := db.metadataMemoryBytes.Load() + uint64(db.schemaDescriptionDirectoryMemory())
	total.metadata += uint(databaseMetadata)
	b.WriteString(fmt.Sprintf("Database metadata bytes = %d\n", databaseMetadata))
	b.WriteString(fmt.Sprintf("\ntotal owner payload estimate = %s\n", units.BytesSize(float64(total.total()))))
	return b.String()
}

func (t *table) PrintMemUsage() string {
	var b strings.Builder
	t.schema.schemalock.RLock()
	snapshot := t.memoryOwnerSnapshotLocked()
	shardCount := len(t.ActiveShards())
	columnCount := len(t.Columns)
	partitioned := t.ShardMode == ShardModePartition
	partitioningSchema := fmt.Sprint(t.PDimensions)
	t.schema.schemalock.RUnlock()
	if partitioned {
		b.WriteString("Partitioning Schema:" + partitioningSchema + "\n\n")
	}
	b.WriteString("Disjoint owner-payload estimate (not RSS)\n")
	b.WriteString(fmt.Sprintf("columns: %d, shards: %d\n", columnCount, shardCount))
	b.WriteString(fmt.Sprintf("base shard payload: %s\n", units.BytesSize(float64(snapshot.base))))
	b.WriteString(fmt.Sprintf("indexes: %s\n", units.BytesSize(float64(snapshot.indexes))))
	b.WriteString(fmt.Sprintf("temporary columns: %s\n", units.BytesSize(float64(snapshot.tempColumns))))
	b.WriteString(fmt.Sprintf("materialized string dictionaries: %s\n", units.BytesSize(float64(snapshot.stringDictionaries))))
	b.WriteString(fmt.Sprintf("decoded blob caches: %s\n", units.BytesSize(float64(snapshot.blobCaches))))
	b.WriteString(fmt.Sprintf("table metadata estimate: %s\n", units.BytesSize(float64(snapshot.metadata))))
	b.WriteString(fmt.Sprintf("total owner payload estimate: %s\n", units.BytesSize(float64(snapshot.total()))))
	return b.String()
}

type memoryOwnerSnapshot struct {
	base               uint
	indexes            uint
	tempColumns        uint
	stringDictionaries uint
	blobCaches         uint
	metadata           uint
}

func (m memoryOwnerSnapshot) total() uint {
	return m.base + m.indexes + m.tempColumns + m.stringDictionaries + m.blobCaches + m.metadata
}

func (m *memoryOwnerSnapshot) add(other memoryOwnerSnapshot) {
	m.base += other.base
	m.indexes += other.indexes
	m.tempColumns += other.tempColumns
	m.stringDictionaries += other.stringDictionaries
	m.blobCaches += other.blobCaches
	m.metadata += other.metadata
}

// memoryOwnerSnapshotLocked attributes every loaded storage payload to exactly
// one owner. CacheManager weights and partial/full eviction policy are not part
// of size ownership and remain independently applied by cache.go. The caller
// holds the schema read lock so table topology and column ownership are stable.
func (t *table) memoryOwnerSnapshotLocked() memoryOwnerSnapshot {
	snapshot := memoryOwnerSnapshot{metadata: t.metadataMemory()}
	if preparations := t.cachePreparations.Load(); preparations != nil {
		// Memo entries are independently registered: include them only in the
		// diagnostic resident total, never in the table's exclusive ledger size.
		snapshot.metadata += uint(preparations.residentBytes.Load())
	}
	// Diagnostics may finish projecting an older catalog snapshot after DROP.
	// They inspect the current immutable header, not acquire a new data input.
	var shards []*storageShard
	if topology := t.topology.Load(); topology != nil {
		shards = topology.shards
	} else {
		shards = t.ActiveShards()
	}
	for _, shard := range shards {
		if shard == nil {
			continue
		}
		shard.mu.RLock()
		snapshot.add(shard.residentMemoryLocked())
		shard.mu.RUnlock()
	}
	return snapshot
}

func (t *table) residentMemory() memoryOwnerSnapshot {
	// Deliberately diagnostic-only: this visits resident owners and may walk
	// delta values. Query planning uses statistics()/ShowColumns snapshots.
	if t.schema != nil {
		t.schema.schemalock.RLock()
		defer t.schema.schemalock.RUnlock()
	}
	return t.memoryOwnerSnapshotLocked()
}

// foreignKeyLookup consumes the native UNIQUE column semantics. Its bounded
// comparison snapshots and access schema are prepared once before historical
// validation; every row probe normalizes values through that same native owner.
// No SQL datatype or collation policy is interpreted here.
type foreignKeyLookup struct {
	table        *table
	columns      []string
	declarations []*column
	access       scm.Scmer
}

func newForeignKeyLookup(t *table, columns []string) *foreignKeyLookup {
	lookup := &foreignKeyLookup{table: t, columns: append([]string(nil), columns...),
		access: scm.NewSlice(newExactScanAccessSchema(columns)), declarations: make([]*column, len(columns))}
	for i, name := range columns {
		declaration := t.uniqueColumnDeclaration(name)
		if declaration == nil {
			panic("foreign key references an unknown native column: " + name)
		}
		// UNIQUE normalization/equality consumes only these comparison fields.
		// Snapshot them for every legacy or ordinary endpoint: no runtime
		// Computor/ORC classification, whole mutable descriptor borrow, or
		// unrelated properties/InitialValues copy belongs in a row lookup.
		lookup.declarations[i] = &column{Typ: declaration.Typ, Collation: declaration.Collation,
			sanitizer: declaration.sanitizer}
	}
	return lookup
}

func (lookup *foreignKeyLookup) predicate(values []scm.Scmer) ([]scm.Scmer, scm.Scmer) {
	if len(values) != len(lookup.columns) {
		panic("foreign key value count does not match its native key")
	}
	key := make([]scm.Scmer, len(values))
	for i, value := range values {
		if value.IsNil() {
			return nil, scm.NewNil()
		}
		key[i] = uniqueColumnValue(lookup.declarations[i], value)
	}
	condition := scm.NewFunc(func(row ...scm.Scmer) scm.Scmer {
		for i, declaration := range lookup.declarations {
			if row[i].IsNil() || !uniqueColumnValuesEqual(declaration, row[i], key[i]) {
				return scm.NewBool(false)
			}
		}
		return scm.NewBool(true)
	})
	return key, condition
}

func (lookup *foreignKeyLookup) exists(tx *TxContext, values []scm.Scmer) bool {
	key, condition := lookup.predicate(values)
	return key != nil && lookup.table.scanExists(tx, lookup.access, key, lookup.columns, condition)
}

// Nullable child-key admission is handled by the declaration/trigger caller;
// NULL components never identify an actual referencing row.
func fkExistenceCheck(tx *TxContext, tbl *table, columns []string, values []scm.Scmer) bool {
	return newForeignKeyLookup(tbl, columns).exists(tx, values)
}

// A real child scan with statement declarations joins the existing native
// producer owner. Its event/input belongs to this child scan, while nested
// admission retains the original transaction and outer statement Undo. Parent
// FK callbacks reach this helper only after releasing row/UNIQUE write locks.
func fkCascadeScan(currentTx *TxContext, childTbl *table, event nativeMutationEvent, cols []string, condition scm.Scmer, mapCols []string, mapReduceFn scm.Scmer) {
	produce := func(tx *TxContext) scm.Scmer {
		return childTbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, cols, condition, mapCols, mapReduceFn, scm.NewNil(), scm.NewNil(), false)
	}
	if childTbl.statementTriggerEvents.Load() == 0 && currentTx.privateMutationSource(childTbl) == nil && !currentTx.catalogCreationRowSource(childTbl) {
		produce(currentTx)
		return
	}
	descriptor := nativeMutationDescriptor{event: event}
	if event == nativeMutationUpdate {
		descriptor.columns = cols
	}
	withNativeTableMutation([]*table{childTbl}, descriptor, currentTx, txSessionScmer(currentTx), scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		return produce(scmerToTxContext(a[0]))
	}))
}

// fkCascadeDelete deletes rows in childTbl where cols match vals.
func fkCascadeDelete(currentTx *TxContext, childTbl *table, cols []string, vals []scm.Scmer) {
	lookup := newForeignKeyLookup(childTbl, cols)
	key, condition := lookup.predicate(vals)
	if key == nil {
		return
	}
	mapCols := make([]string, len(cols)+1)
	copy(mapCols, cols)
	mapCols[len(cols)] = "$update"
	mapReduceFn := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		scm.Apply(a[len(cols)+1]) // $update() with no args = delete
		return a[0]
	})
	fkCascadeScan(currentTx, childTbl, nativeMutationDelete, cols, condition, mapCols, mapReduceFn)
}

// fkCascadeSetNull sets FK cols to NULL in childTbl where cols match vals.
func fkCascadeSetNull(currentTx *TxContext, childTbl *table, cols []string, vals []scm.Scmer) {
	lookup := newForeignKeyLookup(childTbl, cols)
	key, condition := lookup.predicate(vals)
	if key == nil {
		return
	}
	payload := make([]scm.Scmer, len(cols)*2)
	for i, col := range cols {
		payload[i*2] = scm.NewString(col)
		payload[i*2+1] = scm.NewNil()
	}
	mapCols := make([]string, len(cols)+1)
	copy(mapCols, cols)
	mapCols[len(cols)] = "$update"
	mapReduceFn := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		scm.Apply(a[len(cols)+1], scm.NewSlice(payload))
		return a[0]
	})
	fkCascadeScan(currentTx, childTbl, nativeMutationUpdate, cols, condition, mapCols, mapReduceFn)
}

// fkCascadeUpdate updates FK cols in childTbl from oldVals to newVals.
func fkCascadeUpdate(currentTx *TxContext, childTbl *table, cols []string, oldVals, newVals []scm.Scmer) {
	lookup := newForeignKeyLookup(childTbl, cols)
	key, condition := lookup.predicate(oldVals)
	if key == nil {
		return
	}
	payload := make([]scm.Scmer, len(cols)*2)
	for i, col := range cols {
		payload[i*2] = scm.NewString(col)
		payload[i*2+1] = newVals[i]
	}
	mapCols := make([]string, len(cols)+1)
	copy(mapCols, cols)
	mapCols[len(cols)] = "$update"
	mapReduceFn := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		scm.Apply(a[len(cols)+1], scm.NewSlice(payload))
		return a[0]
	})
	fkCascadeScan(currentTx, childTbl, nativeMutationUpdate, cols, condition, mapCols, mapReduceFn)
}

// foreignKeyChecksEnabled reads the executing session, never the session that
// originally compiled the persisted trigger. Unset state preserves enforcement.
func foreignKeyChecksEnabled(tx *TxContext) bool {
	value := tx.SessionValue("foreign_key_checks")
	if value.IsNil() {
		if globals, ok := scm.Globalenv.Vars[scm.Symbol("globalvars")]; ok {
			value = scm.Apply(globals, scm.NewString("foreign_key_checks"))
		}
	}
	return value.IsNil() || scm.ToBool(value)
}

// initFKBuiltins declares the FK enforcement builtins used by trigger Procs.
func initFKBuiltins(en scm.Env) {
	scm.Declare(&en, &scm.Declaration{
		Name: "__fk_check_ref",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 6 && len(a) != 7 {
				panic("foreign reference check requires its declarations, transaction and optional self candidate")
			}
			currentTx := scmerToTxContext(a[5])
			if !foreignKeyChecksEnabled(currentTx) {
				return scm.NewNil()
			}
			schema := scm.String(a[0])
			parentTable := scm.String(a[1])
			parentCols := scmerSliceToStrings(mustScmerSlice(a[2], "parent_cols"))
			values := mustScmerSlice(a[3], "values")
			fkId := scm.String(a[4])
			// Keep the ordinary nullable-reference fast path. Optional self
			// recipes are validated even when their child tuple contains NULL.
			hasNull := slices.ContainsFunc(values, func(v scm.Scmer) bool { return v.IsNil() })
			if hasNull && len(a) == 6 {
				return scm.NewNil()
			}
			db := GetDatabase(schema)
			if db == nil {
				panic("foreign key " + fkId + ": database " + schema + " does not exist")
			}
			db.GetRead(currentTx)
			// Generated FK recipes retain native storage keys. Resolving one as
			// a public SQL spelling would lose its endpoint after a rename.
			tbl := db.tables.Get(parentTable)
			if tbl == nil || !tbl.visibleIn(currentTx, db.catalogView().version) {
				panic("foreign key " + fkId + ": parent table " + schema + "." + parentTable + " does not exist")
			}
			lookup := newForeignKeyLookup(tbl, parentCols)
			var oldIdentity []scm.Scmer
			if len(a) == 7 {
				candidate := mustScmerSlice(a[6], "self foreign candidate")
				if len(candidate) != 3 || !candidate[2].IsSlice() || (!candidate[1].IsNil() && !candidate[1].IsSlice()) {
					panic("self foreign candidate requires child columns, optional OLD key and NEW key")
				}
				requireSelfForeign(currentTx, tbl, fkId, selfForeignColumns(candidate[0]), parentCols)
				newIdentity := candidate[2].Slice()
				if len(newIdentity) != len(parentCols) || (!candidate[1].IsNil() && len(candidate[1].Slice()) != len(parentCols)) || len(values) != len(parentCols) {
					panic("self foreign candidate does not match its declared arity")
				}
				if hasNull {
					return scm.NewNil()
				}
				if foreignTupleMatches(lookup.declarations, values, newIdentity) {
					return scm.NewNil()
				}
				if !candidate[1].IsNil() {
					oldIdentity = candidate[1].Slice()
				}
			}
			if !lookup.existsExceptUnique(currentTx, values, parentCols, oldIdentity) {
				panic(sqldb.NewSQLError1(1452, "23000", "foreign key constraint %s failed: value does not exist in %s", fkId, parentTable))
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "check that FK values exist in the parent table, panic if not",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database name"},
				{Kind: "string", Label: "parent_table", Description: "native parent table storage key"},
				{Kind: "list", Label: "parent_cols", Description: "parent column names"},
				{Kind: "list", Label: "values", Description: "FK values to check"},
				{Kind: "string", Label: "fk_id", Description: "FK constraint name"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context"},
				{Kind: "list", Label: "self_candidate", Optional: true, Description: "generated self-only tuple: child columns, optional OLD unique values, NEW unique values"},
			},
			Return:    &scm.TypeDescriptor{Kind: "nil"},
			Forbidden: true,
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "__fk_on_parent_delete",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 7 && len(a) != 8 {
				panic("foreign parent delete requires its declarations, transaction and optional self key")
			}
			currentTx := scmerToTxContext(a[6])
			if !foreignKeyChecksEnabled(currentTx) {
				return scm.NewNil()
			}
			schema := scm.String(a[0])
			childTable := scm.String(a[1])
			childCols := scmerSliceToStrings(mustScmerSlice(a[2], "child_cols"))
			parentVals := mustScmerSlice(a[3], "parent_vals")
			fkId := scm.String(a[4])
			mode := scm.String(a[5])
			db := GetDatabase(schema)
			if db == nil {
				return scm.NewNil()
			}
			db.GetRead(currentTx)
			tbl := db.tables.Get(childTable)
			if tbl == nil || !tbl.visibleIn(currentTx, db.catalogView().version) {
				return scm.NewNil()
			}
			lookup := newForeignKeyLookup(tbl, childCols)
			var identityColumns []string
			var oldIdentity []scm.Scmer
			if len(a) == 8 {
				identityColumns = selfForeignColumns(a[7])
				requireSelfForeign(currentTx, tbl, fkId, childCols, identityColumns)
				if mode != "RESTRICT" {
					panic("self foreign parent action requires RESTRICT")
				}
				if len(parentVals) != len(identityColumns) {
					panic("self foreign parent delete does not match its declared arity")
				}
				oldIdentity = parentVals
			}
			if !lookup.existsExceptUnique(currentTx, parentVals, identityColumns, oldIdentity) {
				return scm.NewNil() // no references
			}
			switch mode {
			case "RESTRICT":
				panic(sqldb.NewSQLError1(1451, "23000", "foreign key constraint %s failed: cannot delete because rows in %s reference it", fkId, childTable))
			case "CASCADE":
				fkCascadeDelete(currentTx, tbl, childCols, parentVals)
			case "SETNULL":
				fkCascadeSetNull(currentTx, tbl, childCols, parentVals)
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "enforce FK constraint when parent row is deleted",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database name"},
				{Kind: "string", Label: "child_table", Description: "native child table storage key"},
				{Kind: "list", Label: "child_cols", Description: "child FK column names"},
				{Kind: "list", Label: "parent_vals", Description: "old parent PK values"},
				{Kind: "string", Label: "fk_id", Description: "FK constraint name"},
				{Kind: "string", Label: "mode", Description: "RESTRICT, CASCADE, or SETNULL"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context"},
				{Kind: "list", Label: "self_key", Optional: true, Description: "generated self-only canonical referenced UNIQUE columns"},
			},
			Return:    &scm.TypeDescriptor{Kind: "nil"},
			Forbidden: true,
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "__fk_on_parent_update",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 8 && len(a) != 9 {
				panic("foreign parent update requires its declarations, transaction and optional self key")
			}
			currentTx := scmerToTxContext(a[7])
			if !foreignKeyChecksEnabled(currentTx) {
				return scm.NewNil()
			}
			schema := scm.String(a[0])
			childTable := scm.String(a[1])
			childCols := scmerSliceToStrings(mustScmerSlice(a[2], "child_cols"))
			oldVals := mustScmerSlice(a[3], "old_vals")
			newVals := mustScmerSlice(a[4], "new_vals")
			fkId := scm.String(a[5])
			mode := scm.String(a[6])
			// A nullable parent key has no referencing children. In particular,
			// coercing numeric equality must not turn NULL into a zero key.
			oldHasNull := slices.ContainsFunc(oldVals, func(v scm.Scmer) bool { return v.IsNil() })
			if oldHasNull && len(a) == 8 {
				return scm.NewNil()
			}
			db := GetDatabase(schema)
			if db == nil {
				return scm.NewNil()
			}
			db.GetRead(currentTx)
			tbl := db.tables.Get(childTable)
			if tbl == nil || !tbl.visibleIn(currentTx, db.catalogView().version) {
				return scm.NewNil()
			}
			identityColumns := childCols
			var oldIdentity []scm.Scmer
			if len(a) == 9 {
				identityColumns = selfForeignColumns(a[8])
				requireSelfForeign(currentTx, tbl, fkId, childCols, identityColumns)
				if mode != "RESTRICT" {
					panic("self foreign parent action requires RESTRICT")
				}
				if len(oldVals) != len(identityColumns) || len(newVals) != len(identityColumns) {
					panic("self foreign parent update does not match its declared arity")
				}
				oldIdentity = oldVals
			}
			if oldHasNull {
				return scm.NewNil()
			}
			// Check the referenced key through its declared native equality.
			if len(oldVals) == len(newVals) {
				changed := false
				for i := range oldVals {
					if oldVals[i].IsNil() != newVals[i].IsNil() || !uniqueColumnValuesEqual(tbl.uniqueColumnDeclaration(identityColumns[i]), oldVals[i], newVals[i]) {
						changed = true
						break
					}
				}
				if !changed {
					return scm.NewNil()
				}
			}

			switch mode {
			case "RESTRICT":
				if newForeignKeyLookup(tbl, childCols).existsExceptUnique(currentTx, oldVals, identityColumns, oldIdentity) {
					panic(sqldb.NewSQLError1(1451, "23000", "foreign key constraint %s failed: cannot update because rows in %s reference it", fkId, childTable))
				}
			case "CASCADE":
				fkCascadeUpdate(currentTx, tbl, childCols, oldVals, newVals)
			case "SETNULL":
				fkCascadeSetNull(currentTx, tbl, childCols, oldVals)
			}
			return scm.NewNil()
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "enforce FK constraint when parent PK is updated",
			Params: []*scm.TypeDescriptor{
				{Kind: "string", Label: "schema", Description: "database name"},
				{Kind: "string", Label: "child_table", Description: "native child table storage key"},
				{Kind: "list", Label: "child_cols", Description: "child FK column names"},
				{Kind: "list", Label: "old_vals", Description: "old parent PK values"},
				{Kind: "list", Label: "new_vals", Description: "new parent PK values"},
				{Kind: "string", Label: "fk_id", Description: "FK constraint name"},
				{Kind: "string", Label: "mode", Description: "RESTRICT, CASCADE, or SETNULL"},
				{Kind: "any", Label: "tx", Description: "explicit transaction context"},
				{Kind: "list", Label: "self_key", Optional: true, Description: "generated self-only canonical referenced UNIQUE columns"},
			},
			Return:    &scm.TypeDescriptor{Kind: "nil"},
			Forbidden: true,
		},
	})

}

// buildFKProc constructs a serializable Proc that calls a builtin with the given args.
// body is the Scheme expression as an S-expression (a Scmer list).
func buildFKProc(body scm.Scmer) scm.Scmer {
	// Generated trigger bodies may contain optimized child closures which address
	// these four trigger arguments through outer numbered slots. Persist the
	// complete frame shape so the closures keep the same lexical layout after a
	// schema reload, while NumberedOnly remains false for symbolic trigger bodies.
	return scm.NewProc(&scm.Proc{
		Params:  scm.NewSlice([]scm.Scmer{scm.NewSymbol("OLD"), scm.NewSymbol("NEW"), scm.NewSymbol("session"), scm.NewSymbol("tx")}),
		Body:    body,
		En:      &scm.Globalenv,
		NumVars: 4,
	})
}

// fkGetAssocExpr builds (get_assoc <sym> <colName>) expression
func fkGetAssocExpr(sym string, col string) scm.Scmer {
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("get_assoc"), scm.NewSymbol(sym), scm.NewString(col)})
}

// fkValListExpr builds (list (get_assoc sym col1) (get_assoc sym col2) ...) expression
func fkValListExpr(sym string, cols []string) scm.Scmer {
	elems := make([]scm.Scmer, 1+len(cols))
	elems[0] = scm.NewSymbol("list")
	for i, col := range cols {
		elems[1+i] = fkGetAssocExpr(sym, col)
	}
	return scm.NewSlice(elems)
}

// fkQuotedList builds a quoted literal list: (quote ("col1" "col2" ...))
func fkQuotedList(cols []string) scm.Scmer {
	elems := make([]scm.Scmer, len(cols))
	for i, col := range cols {
		elems[i] = scm.NewString(col)
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(elems)})
}

func fkTxExpr() scm.Scmer {
	return scm.NewSymbol("tx")
}

// installFKTriggers creates system triggers on child (t1) and parent (t2) tables
// to enforce the foreign key constraint. All trigger functions are serializable Procs
// that call declared builtins (__fk_check_ref, __fk_on_parent_delete, __fk_on_parent_update).
type foreignKeyTrigger struct {
	table   *table
	trigger TriggerDescription
}

func buildFKTriggers(db *database, t1, t2 *table, fk foreignKey) []foreignKeyTrigger {
	if fk.Disabled {
		return nil
	}
	programs := make([]foreignKeyTrigger, 0, 4)

	triggerPrefix := "__fk_" + fk.Id + "_"
	dbName := db.Name
	childCheck := func(oldIdentity scm.Scmer) scm.Scmer {
		arguments := []scm.Scmer{scm.NewSymbol("__fk_check_ref"), scm.NewString(dbName), scm.NewString(fk.Tbl2),
			fkQuotedList(fk.Cols2), fkValListExpr("NEW", fk.Cols1), scm.NewString(fk.Id), fkTxExpr()}
		if t1 == t2 {
			arguments = append(arguments, scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), fkQuotedList(fk.Cols1),
				oldIdentity, fkValListExpr("NEW", fk.Cols2)}))
		}
		return scm.NewSlice(arguments)
	}
	parentCheck := func(arguments []scm.Scmer) scm.Scmer {
		if t1 == t2 {
			arguments = append(arguments, fkQuotedList(fk.Cols2))
		}
		return scm.NewSlice(arguments)
	}

	// User BEFORE triggers are published by createtrigger at priority zero.
	// Validate their final NEW values and parent-side effects afterwards, while
	// still in the existing BEFORE phase, before native row publication. This
	// ordering does not provide cross-transaction reference protection.
	// 1) BEFORE INSERT on child: (lambda (OLD NEW) (begin (__fk_check_ref ...) NEW))
	programs = append(programs, foreignKeyTrigger{t1, TriggerDescription{
		Name:     triggerPrefix + "child_insert",
		Timing:   BeforeInsert,
		IsSystem: true,
		Priority: 100,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			childCheck(scm.NewNil()),
			scm.NewSymbol("NEW"),
		})),
	}})

	// 2) BEFORE UPDATE on child: (lambda (OLD NEW) (begin (__fk_check_ref ...) NEW))
	programs = append(programs, foreignKeyTrigger{t1, TriggerDescription{
		Name:     triggerPrefix + "child_update",
		Timing:   BeforeUpdate,
		IsSystem: true,
		Priority: 100,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			childCheck(fkValListExpr("OLD", fk.Cols2)),
			scm.NewSymbol("NEW"),
		})),
	}})

	// 3) BEFORE DELETE on parent: (lambda (OLD NEW) (__fk_on_parent_delete ...))
	modeStr := "RESTRICT"
	switch fk.Deletemode {
	case CASCADE:
		modeStr = "CASCADE"
	case SETNULL:
		modeStr = "SETNULL"
	}
	programs = append(programs, foreignKeyTrigger{t2, TriggerDescription{
		Name:     triggerPrefix + "parent_delete",
		Timing:   BeforeDelete,
		IsSystem: true,
		Priority: 100,
		Func: buildFKProc(parentCheck([]scm.Scmer{
			scm.NewSymbol("__fk_on_parent_delete"),
			scm.NewString(dbName), scm.NewString(fk.Tbl1),
			fkQuotedList(fk.Cols1), fkValListExpr("OLD", fk.Cols2),
			scm.NewString(fk.Id), scm.NewString(modeStr), fkTxExpr(),
		})),
	}})

	// 4) Parent UPDATE: RESTRICT uses BEFORE UPDATE, CASCADE/SET NULL use AFTER UPDATE
	// (BEFORE UPDATE triggers run inside shard write lock; cascaded child updates
	// that scan back to the parent would deadlock)
	updateModeStr := "RESTRICT"
	switch fk.Updatemode {
	case CASCADE:
		updateModeStr = "CASCADE"
	case SETNULL:
		updateModeStr = "SETNULL"
	}
	timing := BeforeUpdate
	priority := 100
	if fk.Updatemode != RESTRICT {
		timing = AfterUpdate
		priority = -100 // preserve the existing AFTER cascade/set-null ordering
	}
	programs = append(programs, foreignKeyTrigger{t2, TriggerDescription{
		Name:     triggerPrefix + "parent_update",
		Timing:   timing,
		IsSystem: true,
		Priority: priority,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			parentCheck([]scm.Scmer{
				scm.NewSymbol("__fk_on_parent_update"),
				scm.NewString(dbName), scm.NewString(fk.Tbl1),
				fkQuotedList(fk.Cols1),
				fkValListExpr("OLD", fk.Cols2), fkValListExpr("NEW", fk.Cols2),
				scm.NewString(fk.Id), scm.NewString(updateModeStr), fkTxExpr(),
			}),
			scm.NewSymbol("NEW"),
		})),
	}})
	if t1 == t2 && supportsSelfForeign(t1, fk) {
		programs[0].trigger.needsFinalInsertValues = true
	} else if t1 == t2 {
		// Reader compatibility is deliberately read-only, including when the
		// session disables ordinary FK checks. Every guard runs BEFORE effects;
		// an old CASCADE timing must not defer this error until AFTER UPDATE.
		for i := range programs {
			if programs[i].trigger.Timing == AfterUpdate {
				programs[i].trigger.Timing = BeforeUpdate
			}
			// Public user BEFORE programs use priority zero. Refuse this legacy
			// read-only profile before invoking them.
			programs[i].trigger.Priority = -100
			programs[i].trigger.Func = buildFKProc(scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("error"), scm.NewString("legacy self foreign declaration is read-only: " + fk.Id),
			}))
		}
	}
	for i := range programs {
		// These generated checks either return the supplied NEW unchanged or
		// fail. Reconstruct this runtime capability from the FK declaration.
		programs[i].trigger.preservesUpdateValues = programs[i].trigger.Timing == BeforeUpdate
		programs[i].trigger.scopedForeignLifetime = fk.scopedLifetime
		finalizeTriggerCompilation(&programs[i].trigger)
	}
	return programs
}

func installFKTriggers(db *database, t1, t2 *table, fk foreignKey) {
	programs := buildFKTriggers(db, t1, t2, fk)
	publishForeignTriggerPrograms(programs)
}

func publishForeignTriggerPrograms(programs []foreignKeyTrigger) {
	unlock := lockForeignTriggerTables(programs)
	defer unlock()
	validateForeignTriggerProgramsLocked(programs)
	for _, program := range programs {
		program.table.insertTriggerLocked(program.trigger)
	}
}

// A foreign declaration has at most two endpoint owners. Lock each once in
// canonical order so a complete name proof precedes every program publication.
func lockForeignTriggerTables(programs []foreignKeyTrigger) func() {
	var tables []*table
	for _, program := range programs {
		if !slices.Contains(tables, program.table) {
			tables = append(tables, program.table)
		}
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	for _, t := range tables {
		t.mu.Lock()
	}
	return func() {
		for i := len(tables) - 1; i >= 0; i-- {
			tables[i].mu.Unlock()
		}
	}
}

func validateForeignTriggerProgramsLocked(programs []foreignKeyTrigger) {
	for _, program := range programs {
		for _, existing := range program.table.Triggers {
			if existing.Name == program.trigger.Name {
				panic("foreign declaration trigger name already exists: " + existing.Name)
			}
		}
		release := program.table.admitTriggerMutationLocked(program.trigger.Name, true, program.trigger.Timing)
		release()
	}
}

// Caller owns schema mutation; payload and its descriptive publication retire
// together. Both explicit FK DROP and child-table DROP use this same owner.
func removeForeignMetadata(t *table, fk foreignKey) {
	kept := t.Foreign[:0]
	for _, other := range t.Foreign {
		if other.Tbl1 != fk.Tbl1 || other.Tbl2 != fk.Tbl2 || other.Id != fk.Id {
			kept = append(kept, other)
		}
	}
	clear(t.Foreign[len(kept):])
	t.Foreign = kept
	t.publishShowColumnsSnapshot(true)
}

// removeFKTriggers removes only the generated programs belonging to this FK.
func removeFKTriggers(child, parent *table, fk foreignKey) {
	prefix := "__fk_" + fk.Id + "_"
	remove := func(t *table, names ...string) {
		if t == nil {
			return
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		kept := t.Triggers[:0]
		for _, tr := range t.Triggers {
			if tr.IsSystem && slices.Contains(names, tr.Name) {
				continue
			}
			kept = append(kept, tr)
		}
		clear(t.Triggers[len(kept):])
		t.Triggers = kept
		t.refreshTriggerMemoryLocked()
	}
	remove(child, prefix+"child_insert", prefix+"child_update")
	remove(parent, prefix+"parent_delete", prefix+"parent_update")
}

// rebuildFKTriggersAfterLoad replaces persisted FK implementation details with
// the canonical trigger programs emitted by this binary. Foreign-key metadata
// is authoritative; its system triggers are derived code and must not retain an
// obsolete builtin ABI forever merely because schema.json contains an older
// compiled Proc. The finite predecessor public recipe is recognized against
// its complete authoritative declaration; arbitrary user bodies are untouched.
func rebuildFKTriggersAfterLoad(db *database) {
	type regeneration struct {
		child, parent *table
		foreign       foreignKey
	}
	var declarations []regeneration
	normalized := loadedSelfForeignDeclarations(db)
	seen := make(map[string]struct{})
	for _, child := range db.tables.GetAll() {
		foreign := child.Foreign
		if normalized[child] != nil {
			foreign = normalized[child]
		}
		for _, fk := range foreign {
			if fk.Tbl1 != child.Name {
				continue
			}
			key := fk.Tbl1 + "\x00" + fk.Tbl2 + "\x00" + fk.Id
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}

			parent := db.tables.Get(fk.Tbl2)
			if parent == nil {
				continue
			}
			child.validateLoadedForeignTriggers(db, fk)
			if parent != child {
				parent.validateLoadedForeignTriggers(db, fk)
			}
			declarations = append(declarations, regeneration{child, parent, fk})
		}
	}
	// The private loader has validated every collision before the first change.
	// No user callback is evaluated and no persisted schema input is rewritten.
	for t, foreign := range normalized {
		t.Foreign = foreign
		t.publishShowColumnsSnapshot(true)
	}
	for _, declaration := range declarations {
		declaration.child.retireLoadedForeignTriggers(db, declaration.foreign)
		if declaration.parent != declaration.child {
			declaration.parent.retireLoadedForeignTriggers(db, declaration.foreign)
		}
		programs := buildFKTriggers(db, declaration.child, declaration.parent, declaration.foreign)
		// Generic lazy loading has no outside-lock caller contract (schema
		// import, for example, holds the existing database's schema mutex).
		// Keep derived code descriptor-absent/container-only here; only the
		// explicit private ADD producers capture initial program footprints.
		publishForeignTriggerPrograms(programs)
	}
}

// showEngineStr returns the engine name string for a table (matches dashboard dropdown values).
func showEngineStr(t *table) string { return showPersistencyMode(t.PersistencyMode) }

func showPersistencyMode(mode PersistencyMode) string {
	switch mode {
	case Logged:
		return "logged"
	case Sloppy:
		return "sloppy"
	case Memory:
		return "memory"
	default:
		return "safe"
	}
}

// showBuildIndexRows is the single metadata source for INFORMATION_SCHEMA and
// MySQL SHOW INDEX. Keeping the two wire spellings over the same immutable key
// snapshot prevents schema synchronizers from seeing a different constraint
// catalog than the SQL planner and insert path.
func showBuildIndexRows(db *database, t *table, mysqlNames bool, tx *TxContext) scm.Scmer {
	snapshot := t.descriptiveMetadataForTx(tx)
	keys := snapshot.metadata.constraints.Slice()[1].Slice()
	var indexes []scm.Scmer
	if rows := snapshot.metadata.indexRows; rows.IsSlice() {
		indexes = rows.Slice()
	}
	result := make([]scm.Scmer, 0, len(keys)+len(indexes))
	appendKey := func(name string, cols, descending []scm.Scmer, nonUnique int64) {
		for seq, col := range cols {
			order := "A"
			if seq < len(descending) && descending[seq].Bool() {
				order = "D"
			}
			if mysqlNames {
				result = append(result, scm.NewSlice([]scm.Scmer{
					scm.NewString("Table"), scm.NewString(t.Name),
					scm.NewString("Non_unique"), scm.NewInt(nonUnique),
					scm.NewString("Key_name"), scm.NewString(name),
					scm.NewString("Seq_in_index"), scm.NewInt(int64(seq + 1)),
					scm.NewString("Column_name"), col,
					scm.NewString("Collation"), scm.NewString(order),
					scm.NewString("Cardinality"), scm.NewNil(),
					scm.NewString("Sub_part"), scm.NewNil(),
					scm.NewString("Packed"), scm.NewNil(),
					scm.NewString("Null"), scm.NewString(""),
					scm.NewString("Index_type"), scm.NewString("BTREE"),
					scm.NewString("Comment"), scm.NewString(""),
					scm.NewString("Index_comment"), scm.NewString(""),
					scm.NewString("Visible"), scm.NewString("YES"),
					scm.NewString("Expression"), scm.NewNil(),
				}))
				continue
			}
			result = append(result, scm.NewSlice([]scm.Scmer{
				scm.NewString("table_catalog"), scm.NewString("def"),
				scm.NewString("table_schema"), scm.NewString(db.Name),
				scm.NewString("table_name"), scm.NewString(t.Name),
				scm.NewString("non_unique"), scm.NewInt(nonUnique),
				scm.NewString("index_schema"), scm.NewString(db.Name),
				scm.NewString("index_name"), scm.NewString(name),
				scm.NewString("seq_in_index"), scm.NewInt(int64(seq + 1)),
				scm.NewString("column_name"), col,
				scm.NewString("collation"), scm.NewString(order),
				scm.NewString("cardinality"), scm.NewNil(),
				scm.NewString("sub_part"), scm.NewNil(),
				scm.NewString("packed"), scm.NewNil(),
				scm.NewString("nullable"), scm.NewString(""),
				scm.NewString("index_type"), scm.NewString("BTREE"),
				scm.NewString("comment"), scm.NewString(""),
				scm.NewString("index_comment"), scm.NewString(""),
			}))
		}
	}
	// Unique indexes already contribute a constraint. Keep constraint order
	// and take only the missing direction from the same snapshot.
	var directions map[string][]scm.Scmer
	for _, row := range indexes {
		if foreignMetadataValue(row, "Kind").String() == "unique" {
			if directions == nil {
				directions = make(map[string][]scm.Scmer)
			}
			directions[foreignMetadataValue(row, "Id").String()] = foreignMetadataValue(row, "Descending").Slice()
		}
	}
	for _, row := range keys {
		name := foreignMetadataValue(row, "Id").String()
		appendKey(name, mustScmerSlice(foreignMetadataValue(row, "Cols"), "unique columns"), directions[name], 0)
	}
	for _, row := range indexes {
		if foreignMetadataValue(row, "Kind").String() == "nonunique" {
			appendKey(foreignMetadataValue(row, "Id").String(), foreignMetadataValue(row, "Columns").Slice(), foreignMetadataValue(row, "Descending").Slice(), 1)
		}
	}
	return scm.NewSlice(result)
}

func showStringSlice(values []string) scm.Scmer {
	items := make([]scm.Scmer, len(values))
	for i, value := range values {
		items[i] = scm.NewString(value)
	}
	return scm.NewSlice(items)
}

func showForeignKeyMode(mode foreignKeyMode) string {
	switch mode {
	case CASCADE:
		return "cascade"
	case SETNULL:
		return "set null"
	default:
		return "restrict"
	}
}

func plannerDistinctForColumns(t *table, columns []string) (float64, float64, string) {
	rows := float64(t.CountEstimate())
	if len(columns) == 0 {
		return 0, 0, "unknown"
	}
	estimate := 1.0
	confidence := 1.0
	for _, columnName := range columns {
		var descriptor *column
		for _, candidate := range t.Columns {
			if candidate.Name == columnName {
				descriptor = candidate
				break
			}
		}
		if descriptor == nil || descriptor.PlannerStats.Load() == nil {
			return 0, 0, "unknown"
		}
		distinct := float64(atomic.LoadUint64(&descriptor.DistinctEstimate))
		if distinct <= 0 {
			return 0, 0, "unknown"
		}
		estimate *= distinct
		confidence *= descriptor.PlannerStats.Load().Confidence
	}
	if estimate > rows {
		estimate = rows
	}
	return estimate, confidence, "rebuild_independence"
}

// showBuildMeta builds table metadata including key, relationship, and
// multi-column planner statistics. All statistics are immutable snapshots.
func showBuildMeta(db *database, t *table) scm.Scmer {
	selected := t.acceptedSchemaMetadata(nil, t.catalogVisibleMetadata)
	header := selected.metadata.header
	engine := showPersistencyMode(header.mode)
	name, collation, charset, comment := header.name, header.collation, header.charset, header.comment
	keys, foreign := header.unique, header.foreign
	maintenance := tableMaintenanceCapabilities(db.Name, t.Name)
	nextAutoIncrement := atomic.LoadUint64(&t.Auto_increment) + 1
	uniques := make([]scm.Scmer, len(keys))
	for i, uk := range keys {
		uniques[i] = scm.NewSlice([]scm.Scmer{
			scm.NewString("Id"), scm.NewString(uk.Id),
			scm.NewString("Cols"), showStringSlice(uk.Cols),
			scm.NewString("constraint_name"), scm.NewString(uk.ConstraintName),
			scm.NewString("nulls_not_distinct"), scm.NewBool(uk.NullsNotDistinct),
		})
	}
	multiColumnDistinct := make([]scm.Scmer, 0, len(keys))
	for _, uk := range keys {
		if len(uk.Cols) < 2 {
			continue
		}
		confidence := 0.8
		source := "unique_constraint_upper_bound"
		if uk.Id == "PRIMARY" {
			confidence = 1
			source = "primary_key"
		}
		multiColumnDistinct = append(multiColumnDistinct, scm.NewSlice([]scm.Scmer{
			scm.NewString("Columns"), showStringSlice(uk.Cols),
			scm.NewString("Estimate"), scm.NewInt(int64(t.CountEstimate())),
			scm.NewString("Confidence"), scm.NewFloat(confidence),
			scm.NewString("Source"), scm.NewString(source),
		}))
	}
	foreignKeys := make([]scm.Scmer, 0, len(foreign))
	fanouts := make([]scm.Scmer, 0, len(foreign))
	for _, fk := range foreign {
		role := "referenced"
		localColumns := fk.Cols2
		otherTable := fk.Tbl1
		otherColumns := fk.Cols1
		if fk.Tbl1 == name {
			role = "referencing"
			localColumns = fk.Cols1
			otherTable = fk.Tbl2
			otherColumns = fk.Cols2
		}
		foreignKeys = append(foreignKeys, scm.NewSlice([]scm.Scmer{
			scm.NewString("Id"), scm.NewString(fk.Id),
			scm.NewString("Role"), scm.NewString(role),
			scm.NewString("LocalColumns"), showStringSlice(localColumns),
			scm.NewString("OtherTable"), scm.NewString(otherTable),
			scm.NewString("OtherColumns"), showStringSlice(otherColumns),
			scm.NewString("UpdateMode"), scm.NewString(showForeignKeyMode(fk.Updatemode)),
			scm.NewString("DeleteMode"), scm.NewString(showForeignKeyMode(fk.Deletemode)),
		}))
		fanoutEstimate := scm.NewNil()
		confidenceValue := 0.0
		sourceValue := "unknown"
		if role == "referencing" {
			distinct, confidence, source := plannerDistinctForMetadata(selected, localColumns, t.CountEstimate())
			if distinct > 0 {
				fanoutEstimate = scm.NewFloat(float64(t.CountEstimate()) / distinct)
				confidenceValue = confidence
				sourceValue = source
			}
		}
		fanouts = append(fanouts, scm.NewSlice([]scm.Scmer{
			scm.NewString("Id"), scm.NewString(fk.Id),
			scm.NewString("Role"), scm.NewString(role),
			scm.NewString("EstimatedFanout"), fanoutEstimate,
			scm.NewString("Confidence"), scm.NewFloat(confidenceValue),
			scm.NewString("Source"), scm.NewString(sourceValue),
		}))
	}
	partitions := make([]scm.Scmer, 0)
	if t.ShardMode == ShardModePartition {
		for _, sd := range t.PDimensions {
			partitions = append(partitions, scm.NewSlice([]scm.Scmer{
				scm.NewString("Column"), scm.NewString(sd.Column),
				scm.NewString("Method"), scm.NewString(sd.Method),
				scm.NewString("NumPartitions"), scm.NewInt(int64(sd.NumPartitions)),
				scm.NewString("Pivots"), scm.NewSlice(sd.Pivots),
			}))
		}
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("Name"), scm.NewString(name),
		scm.NewString("Engine"), scm.NewString(engine),
		scm.NewString("Collation"), scm.NewString(collation),
		scm.NewString("Charset"), scm.NewString(charset),
		scm.NewString("Comment"), scm.NewString(comment),
		scm.NewString("AutoIncrement"), scm.NewInt(int64(nextAutoIncrement)),
		scm.NewString("Unique"), scm.NewSlice(uniques),
		scm.NewString("ForeignKeys"), scm.NewSlice(foreignKeys),
		scm.NewString("Fanout"), scm.NewSlice(fanouts),
		scm.NewString("MultiColumnDistinct"), scm.NewSlice(multiColumnDistinct),
		scm.NewString("Partitions"), scm.NewSlice(partitions),
		scm.NewString("MaintenanceClass"), scm.NewString(maintenance.class),
		scm.NewString("CanDrop"), scm.NewBool(maintenance.canDrop),
		scm.NewString("CanTruncate"), scm.NewBool(maintenance.canTruncate),
		scm.NewString("CanRename"), scm.NewBool(maintenance.canRename),
		scm.NewString("CanAlter"), scm.NewBool(maintenance.canAlter),
		scm.NewString("CanChangeEngine"), scm.NewBool(maintenance.canChangeEngine),
	})
}

// showBuildMemory is an explicit diagnostic view, never a planner getter.
// Data includes all non-index owners (also metadata and caches), so data plus
// indexes equals the resident total from one observation. No cold data is loaded.
func showBuildMemory(memory memoryOwnerSnapshot) scm.Scmer {
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("size_bytes"), scm.NewInt(int64(memory.total())),
		scm.NewString("data_size_bytes"), scm.NewInt(int64(memory.total() - memory.indexes)),
		scm.NewString("index_size_bytes"), scm.NewInt(int64(memory.indexes)),
		scm.NewString("base_size_bytes"), scm.NewInt(int64(memory.base)),
		scm.NewString("temp_column_size_bytes"), scm.NewInt(int64(memory.tempColumns)),
		scm.NewString("dictionary_size_bytes"), scm.NewInt(int64(memory.stringDictionaries)),
		scm.NewString("blob_cache_size_bytes"), scm.NewInt(int64(memory.blobCaches)),
		scm.NewString("metadata_size_bytes"), scm.NewInt(int64(memory.metadata)),
	})
}

// showBuildShardRow builds the overview assoc for a single shard (nil shard is represented as all-zero/nil state).
func showBuildShardRow(t *table, i int, s *storageShard) scm.Scmer {
	if s == nil {
		return scm.NewSlice([]scm.Scmer{
			scm.NewString("shard"), scm.NewInt(int64(i)),
			scm.NewString("state"), scm.NewString("nil"),
			scm.NewString("main_count"), scm.NewInt(0),
			scm.NewString("delta"), scm.NewInt(0),
			scm.NewString("deletions"), scm.NewInt(0),
			scm.NewString("size_bytes"), scm.NewInt(0),
		})
	}
	stats := s.statsSnapshot()
	// The display is a resident total, never the exclusive eviction ledger.
	// Keep planner statistics and their immutable fast-path snapshots unchanged.
	s.mu.RLock()
	memory := s.residentMemoryLocked()
	s.mu.RUnlock()
	return scm.NewSlice([]scm.Scmer{
		scm.NewString("shard"), scm.NewInt(int64(i)),
		scm.NewString("state"), scm.NewString(sharedStateStr(stats.state)),
		scm.NewString("main_count"), scm.NewInt(int64(stats.mainCount)),
		scm.NewString("delta"), scm.NewInt(int64(stats.delta)),
		scm.NewString("deletions"), scm.NewInt(int64(stats.deletions)),
		scm.NewString("size_bytes"), scm.NewInt(int64(memory.total())),
		scm.NewString("base_size_bytes"), scm.NewInt(int64(memory.base)),
		scm.NewString("index_size_bytes"), scm.NewInt(int64(memory.indexes)),
		scm.NewString("temp_column_size_bytes"), scm.NewInt(int64(memory.tempColumns)),
		scm.NewString("dictionary_size_bytes"), scm.NewInt(int64(memory.stringDictionaries)),
		scm.NewString("blob_cache_size_bytes"), scm.NewInt(int64(memory.blobCaches)),
	})
}

// uniqueKeyOptions reads generic declaration options into native key metadata.
func uniqueKeyOptions(key uniqueKey, options scm.Scmer) uniqueKey {
	if options.IsNil() {
		return key
	}
	values := mustScmerSlice(options, "unique key options")
	if len(values)%2 != 0 {
		panic("unique key options must contain key/value pairs")
	}
	for i := 0; i < len(values); i += 2 {
		switch scm.String(values[i]) {
		case "nulls_not_distinct":
			key.NullsNotDistinct = scm.ToBool(values[i+1])
		case "constraint_name":
			key.ConstraintName = scm.String(values[i+1])
		default:
			panic("unknown unique key option: " + scm.String(values[i]))
		}
	}
	return key
}

// createTableKey publishes validated uniqueness metadata. Callers enforce user
// maintenance policy; the fixed bootstrap key list is initialized before serving.
func createTableKey(t *table, key uniqueKey, currentTx *TxContext) bool {
	// A foreign constructor cannot become an input by waiting for its
	// owner to publish. Leave committed endpoint validation to schemaMutation.
	if t.foreignPrivateConstructor(currentTx) {
		panic("declaration amendment requires its active native catalog owner")
	}
	requireKeyCoordinates(key)
	return schemaMutation(currentTx, []*table{t}, schemaMutationDefinitions, func(currentTx *TxContext) bool {

		if logicalIndexPosition(t.logicalIndexesForTx(currentTx), key.Id) >= 0 {
			panic("key name belongs to standalone index")
		}
		t, schemaAccess := t.schemaWrite(currentTx)
		defer schemaAccess.Release()
		if t.RuntimeOnly {
			defer t.admitNativeMaintenance()()
		}
		t.requireStoredUniqueKey(key)

		// SQL DDL runs with a query session. Its exclusive table lock closes the
		// race with writers which selected the no-UNIQUE insert path before the
		// metadata was published. Boot-time catalog creation is single-threaded
		// and therefore does not require a user-level lock.
		unlockTable := func() {}
		if ss := SessionStateFromTx(currentTx); ss != nil {
			unlockTable = acquireTableLock(t, true, false, currentTx, ss, querySeqFromTx(currentTx))
		}
		defer unlockTable()

		// Validate under the table-local schema lock, but do not hold the
		// database-wide catalog lock while scanning table data.
		alreadyExists, hasDuplicates := func() (bool, bool) {
			t.ddlMu.Lock()
			defer t.ddlMu.Unlock()
			for _, u := range t.Unique {
				if u.matchesName(key.Id) || (key.ConstraintName != "" && u.matchesName(key.ConstraintName)) {
					return true, false
				}
			}
			return false, t.hasDuplicateUniqueValues(key.Cols, key.NullsNotDistinct, currentTx)
		}()
		if alreadyExists {
			return false
		}
		if hasDuplicates {
			panic(sqldb.NewSQLError1(1062, "23000", "Duplicate entry in table %s prevents unique key %s", t.Name, key.Id))
		}

		// Publication follows the documented database -> table DDL lock order.
		// Recheck the name because another internal DDL operation may have
		// published metadata between validation and catalog publication.
		t.schema.schemalock.Lock()
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		for _, u := range t.Unique {
			if u.matchesName(key.Id) || (key.ConstraintName != "" && u.matchesName(key.ConstraintName)) {
				t.schema.schemalock.Unlock()
				return false
			}
		}
		if (key.ConstraintName != "" && t.schema.hasDeclarationNameLocked(key.ConstraintName, nil, nil)) ||
			(t.hasDeclarationName(key.Id, nil, true)) {
			t.schema.schemalock.Unlock()
			panic("declaration name already exists: " + key.Id)
		}
		t.Unique = append(t.Unique, key)
		t.publishShowColumnsSnapshot(true)
		t.schema.saveLockedAndUnlock(currentTx, t.schemaSaveMode(), t)
		return true

	})
}

func nativeCreateColumn(a ...scm.Scmer) scm.Scmer {
	t := TableFromScmer(a[0])
	// normal column
	colname := scm.String(a[1])
	typename := scm.String(a[2])
	dimensionsVals := mustScmerSlice(a[3], "dimensions")
	dimensions := make([]int, len(dimensionsVals))
	for i, d := range dimensionsVals {
		dimensions[i] = scm.ToInt(d)
	}
	typeparams := mustScmerSlice(a[4], "typeparams")

	// ORC column: sortcols in options signals ordered-reduce computed column.
	// Extract ORC params from the options assoc list.
	var orcSortCols []string
	var orcSortDirs []bool
	var orcPartCount int
	var orcFilterCols []string
	var orcMapCols []string
	var orcFilterFn, orcMapReduceFn, orcReduceInit scm.Scmer
	temporary, runtimeOnlyColumn := false, t.RuntimeOnly
	for i := 0; i+1 < len(typeparams); i += 2 {
		key := scm.String(typeparams[i])
		val := typeparams[i+1]
		switch key {
		case "temp":
			temporary = scm.ToBool(val)
		case "runtime_only":
			runtimeOnlyColumn = runtimeOnlyColumn || scm.ToBool(val)
		case "sortcols":
			orcSortCols = scmerSliceToStrings(mustScmerSlice(val, "sortcols"))
		case "sortdirs":
			dirs := mustScmerSlice(val, "sortdirs")
			orcSortDirs = make([]bool, len(dirs))
			for j, d := range dirs {
				orcSortDirs[j] = scm.ToBool(d)
			}
		case "partitioncount":
			orcPartCount = scm.ToInt(val)
		case "filtercols":
			orcFilterCols = scmerSliceToStrings(mustScmerSlice(val, "filtercols"))
		case "filter":
			orcFilterFn = val
		case "mapcols":
			orcMapCols = scmerSliceToStrings(mustScmerSlice(val, "mapcols"))
		case "mapreducefn":
			orcMapReduceFn = val
		case "reduceinit":
			orcReduceInit = val
		}
	}
	var queryTx *TxContext
	if len(a) > 7 {
		queryTx = scmerToTxContext(a[7])
	}
	defer func() {
		if queryTx != nil && !runtimeOnlyColumn {
			queryTx.refreshSchemaMemory()
		}
	}()

	if queryTx != nil && queryTx.scopedRelationLayout(t) != nil {
		queryTx.requireScopedRelationOwner(t)
		if temporary {
			for _, column := range t.columnDeclarations() {
				if column.displayName() == colname && !column.IsTemp {
					panic("temporary preparation cannot replace a retained stored declaration")
				}
			}
		}
	}
	if !temporary && queryTx != nil && queryTx.scopedRelationLayout(t) != nil {
		panic("stored ADD cannot consume a pending lexical column declaration")
	}
	if len(a) > 8 && !a[8].IsNil() {
		if temporary || len(orcSortCols) != 0 || len(a) > 6 && !a[6].IsNil() {
			panic("row initializer cannot define a computed column")
		}
		definitions := scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{a[1], a[2], a[3], a[4], a[8]})})
		return scm.NewBool(queryTx.appendInitializedColumns(t, decodeNativeColumnInitialization(definitions)))
	}
	if !temporary && !t.RuntimeOnly && queryTx != nil && queryTx.transactionState != nil && !queryTx.autoCommit && !queryTx.ownsPendingTable(t) && !t.Ephemeral && !t.ScopedSchema {
		if len(orcSortCols) != 0 || len(a) > 6 && !a[6].IsNil() {
			panic("transactional append does not admit a computation")
		}
		return scm.NewBool(queryTx.appendPublicColumn(t, colname, typename, dimensions, typeparams))
	}
	if !temporary && !t.RuntimeOnly && !t.ScopedSchema && queryTx == nil {
		// Plain stored declarations use the same admission as direct callers.
		// CreateColumn decides under the schema writer whether an in-flight
		// INSERT can revalidate the extended header. Computed columns still
		// need the shared declaration and computation scope below.
		if len(orcSortCols) == 0 && (len(a) <= 6 || a[6].IsNil()) {
			t.requireCatalogDataVisibility(nil)
			return scm.NewBool(t.CreateColumn(nil, colname, typename, dimensions, typeparams))
		}
		var result scm.Scmer
		schemaAutocommit(func(current *TxContext) {
			args := append([]scm.Scmer(nil), a...)
			for len(args) < 8 {
				args = append(args, scm.NewNil())
			}
			args[7] = txContextScmer(current)
			result = nativeCreateColumn(args...)
		})
		return result
	}
	t.requireCatalogDataVisibility(queryTx)

	if !temporary && !t.RuntimeOnly && queryTx != nil && !queryTx.hasStatementUndo() {
		return withSchemaStatement(queryTx, []*database{t.schema}, schemaMutationDefinitions, func(binding *TxContext) scm.Scmer {
			args := append([]scm.Scmer(nil), a...)
			for len(args) < 8 {
				args = append(args, scm.NewNil())
			}
			args[7] = txContextScmer(binding)
			return nativeCreateColumn(args...)
		})
	}
	if !temporary && !t.RuntimeOnly && queryTx != nil {
		finish := queryTx.beginCatalogConstruction(catalogValidationConstruction, nil, t)
		defer finish()
	}
	if temporary && queryTx != nil && queryTx.scopedRelationLayout(t) != nil {
		defer queryTx.refreshScopedRuntimeColumns(t)
	}
	var schemaAccess WriteAccess
	if !temporary {
		if queryTx != nil && !t.RuntimeOnly {
			queryTx.recordSchema(t, false, nil)
			queryTx.claimSchemaNativeInput(t)
		}
		t, schemaAccess = t.schemaWrite(queryTx)
		defer schemaAccess.Release()
		if t.RuntimeOnly {
			defer t.admitNativeMaintenance()()
		}
	}
	t.ddlMu.Lock()
	defer t.ddlMu.Unlock()
	created := t.createColumnDDLLocked(colname, typename, dimensions, typeparams, temporary, queryTx)

	// Software contract:
	// createcolumn is the table-local DDL entrypoint for both "create a new
	// physical column" and "upgrade/configure an existing temp/base column".
	//
	// Planner/cache contract:
	// 1. Query plans may predeclare canonical temp columns and later call
	//    createcolumn again with the real computor/ORC metadata.
	// 2. Reissuing createcolumn for the SAME canonical temp column must be
	//    idempotent: if the cache/proxy is already valid, the call must not
	//    eagerly recompute or destroy the cached values.
	// 3. "Always materialize, but correctly" means the runtime path may reuse
	//    an already-populated temp column; it must not silently fall back to a
	//    throwaway one-shot computation because the column already exists.
	// 4. filtercols/filter define an ordered column's input domain. The
	//    planner therefore includes the predicate recipe in its canonical
	//    temp-column name; this entrypoint must preserve that identity.
	if len(orcSortCols) > 0 {
		t.computeOrderedColumnDDLLocked(queryTx, colname, orcSortCols, orcSortDirs, orcPartCount, orcFilterCols, orcFilterFn, orcMapCols, orcMapReduceFn, orcReduceInit)
		return scm.NewBool(true)
	}

	// Regular per-row computed column.
	if len(a) > 6 && !a[6].IsNil() {
		paramNames := scmerSliceToStrings(mustScmerSlice(a[5], "computor param names"))
		// extract filter from options
		var filterCols []string
		var filter scm.Scmer
		var dependencies []string
		for i := 0; i < len(typeparams); i += 2 {
			key := scm.String(typeparams[i])
			if key == "filtercols" {
				filterCols = scmerSliceToStrings(mustScmerSlice(typeparams[i+1], "filter column names"))
			} else if key == "filter" {
				filter = typeparams[i+1]
			} else if key == "dependencies" {
				for _, source := range mustScmerSlice(typeparams[i+1], "computed dependencies") {
					src := TableFromScmer(source)
					dependencies = append(dependencies, src.schema.Name, src.Name)
				}
			}
		}
		t.computeColumnDDLLocked(queryTx, colname, paramNames, a[6], filterCols, filter, dependencies)
		return scm.NewBool(true)
	}

	return scm.NewBool(created)
}
