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
import "strings"
import "fmt"
import "sync"
import "sync/atomic"
import "time"
import "reflect"
import "encoding/json"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/NonLockingReadMap"
import "unsafe"

type computeProxyReader struct {
	columnInput   nativeTableInput
	proxy         *StorageComputeProxy
	tx            *TxContext
	alreadyLocked bool
	mainSource    ColumnStorage
	mainReader    ColumnReader
	readers       []ColumnReader
	values        []scm.Scmer
}

func (r *computeProxyReader) release() {
	releaseColumnReaders(r.readers)
	ReleaseColumnReader(r.mainReader)
	r.readers = nil
	r.mainReader = nil
	r.mainSource = nil
	r.values = nil
	r.columnInput = nativeTableInput{}
	r.tx = nil
}

func (r *computeProxyReader) readerForMain(main ColumnStorage) ColumnReader {
	if r.mainReader != nil && main == r.mainSource {
		return r.mainReader
	}
	return main
}

type orderedComputeProxyReader struct {
	columnInput   nativeTableInput
	proxy         *StorageComputeProxy
	tx            *TxContext
	alreadyLocked bool
}

// This reader borrows its parent's input; it owns no topology admission.
func (r *orderedComputeProxyReader) release() {
	r.columnInput = nativeTableInput{}
	r.tx = nil
}

func (r *orderedComputeProxyReader) GetValue(idx uint32) scm.Scmer {
	return r.proxy.valueFromInput(r.tx, idx, r.alreadyLocked, ReadAuto, r.columnInput)
}

func (r *orderedComputeProxyReader) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	for i := uint32(0); i < count; i++ {
		target[int(i)*stride] = r.proxy.valueFromInput(r.tx, recid+i, r.alreadyLocked, ReadAuto, r.columnInput)
	}
}

func (r *orderedComputeProxyReader) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	for i, recid := range recids {
		target[i*stride] = r.proxy.valueFromInput(r.tx, recid, r.alreadyLocked, ReadAuto, r.columnInput)
	}
}

// StorageComputeProxy is a complete logical column with lazy physical values.
// Creating the proxy installs the column definition first; it does not require
// every row value to be materialized before the column can be read.
//
// Materialization contract:
//   - Compress eagerly prepares every row when all values are expected to be
//     consumed.
//   - CompressFiltered only prewarms rows selected by its filter because the
//     caller expects to consume those rows soon. The filter is a preparation
//     hint, not part of the column definition or its value semantics. Valid
//     values survive repeated or overlapping requests; only holes need repair.
//     Callback work is invocation-owned and published only for its source revision.
//   - GetValue repairs an ordinary missing or invalidated value pointwise and
//     caches it. A row omitted by prewarming is neither NULL nor an error.
//   - An ordered reduction column cannot be repaired pointwise. Its GetValue
//     path recomputes the ordered dependency range required for the requested
//     value, which may include a suffix or the whole column.
//   - Invalidation marks cached values unusable; later reads repair the affected
//     dependency closure without changing the column's logical domain.
//
// Keep this distinction intact when changing planner setup, DDL, rebuild, or
// scan code: selective preparation may change work scheduling, never which
// values the StorageComputeProxy represents.
type StorageComputeProxy struct {
	storageJITFunctions
	main       ColumnStorage                       // after Compress() — typically StorageSCMER or compressed type
	delta      map[uint32]scm.Scmer                // sparse overwrites (lazy-computed values before Compress)
	validMask  NonLockingReadMap.NonBlockingBitMap // 1=valid, 0=needs compute
	compressed bool                                // true after Compress() → skip validMask, read from main
	computor   scm.Scmer                           // computation lambda
	inputCols  []string                            // column names the computor reads
	shard      *storageShard                       // back-reference for reading input columns
	colName    string                              // own column name (for cycle protection)
	mu         sync.RWMutex                        // protects delta, main, compressed and retained byte counters
	count      uint32                              // total row count at creation
	// ORC support: when isOrdered=true, single-row lazy compute is disabled.
	// Validity is tracked per-row via validMask (1=valid, 0=needs compute).
	// Invalidation sets bits to 0; on-demand recompute sets them back to 1.
	isOrdered     bool
	storedVersion uint8 // read from the proxy itself, independent of the catalog version
	// Invalidation telemetry compares measured selective maintenance with the
	// last complete or suffix recompute. It is an operator-local runtime gate:
	// exact row invalidation is retained when it is cheaper, while broad fanout
	// can fall back to InvalidateAll instead of serially recomputing most rows.
	invalidateNsSinceRead atomic.Int64  // cumulative invalidation nanoseconds since last read
	lastRecomputeNs       atomic.Int64  // nanoseconds of the last full/suffix recompute
	revision              atomic.Uint64 // logical value changes; index readers use this for lazy invalidation
	// preparedRevision records the revision for which an ordinary proxy was
	// completely materialized. Repeated idempotent createcolumn calls consult
	// this O(1) generation instead of walking every live delta row merely to
	// prove that no repair work exists. A mutation which leaves a hole advances
	// revision without advancing preparedRevision.
	preparedRevision     atomic.Uint64
	visibilityCacheEpoch atomic.Uint64 // last applied table coherence epoch; preparation only
	// plannerDeltaRows is the monotonically growing number of appended delta
	// records in this shard (deletions only change their visibility). Remembering
	// the prepared length makes a later append invalidate the O(1) proof without
	// rescanning the delta slice or its deletion bitmap.
	preparedDeltaRows atomic.Uint64
	// Incremental exclusive payload sizes, protected by mu. Main is measured
	// once when its completed generation is installed; delta mutations account
	// only the changed value. These runtime counters are reconstructed on load
	// and never serialized. Cache publication must not traverse retained rows.
	deltaBytes uint
	mainBytes  uint
}

// cloneComputeProxyRows ports a compute/ORC proxy onto a rebuilt shard without
// evaluating the computor. Cached rows stay cached, invalid rows stay lazy.
func cloneComputeProxyRows(oldProxy *StorageComputeProxy, newShard *storageShard, oldRowIDs []uint32) *StorageComputeProxy {
	newProxy := &StorageComputeProxy{
		delta:     make(map[uint32]scm.Scmer),
		computor:  oldProxy.computor,
		inputCols: oldProxy.inputCols,
		shard:     newShard,
		colName:   oldProxy.colName,
		count:     uint32(len(oldRowIDs)),
		isOrdered: oldProxy.isOrdered,
	}
	appendComputeProxyRows(newProxy, oldProxy, oldRowIDs, 0)
	return newProxy
}

func appendComputeProxyRows(newProxy *StorageComputeProxy, oldProxy *StorageComputeProxy, oldRowIDs []uint32, startIdx uint32) uint32 {
	if oldProxy.isOrdered && oldProxy.shard != nil && oldProxy.shard.t != nil {
		// Ordered-reduce proxies are populated under table.orcMu. Rebuild must
		// not snapshot them mid-recompute, otherwise a background rebuild can
		// publish an all-invalid proxy even though a foreground query just
		// materialized the values on the old shard.
		oldProxy.shard.t.orcMu.Lock()
		defer oldProxy.shard.t.orcMu.Unlock()
	}
	oldProxy.mu.RLock()
	defer oldProxy.mu.RUnlock()
	newIdx := startIdx
	for _, oldIdx := range oldRowIDs {
		val, inDelta := oldProxy.delta[oldIdx]
		if !inDelta {
			// Proxy row ids may refer to forwarded delta rows that were inserted
			// after the proxy's main storage was materialized. Those rows are only
			// safe to port if they have an explicit cached delta entry; otherwise
			// they must stay lazy-invalid on the rebuilt shard instead of reading
			// past the old main storage.
			if oldIdx >= oldProxy.count {
				newIdx++
				continue
			}
			if !oldProxy.compressed && !oldProxy.validMask.AtomicGet(uint(oldIdx)) {
				newIdx++
				continue
			}
			if oldProxy.main == nil {
				newIdx++
				continue
			}
			val = oldProxy.main.GetValue(oldIdx)
		}
		newProxy.setDeltaValueLocked(newIdx, val)
		newProxy.validMask.AtomicSet(uint(newIdx), true)
		newIdx++
	}
	return newIdx
}

func (p *StorageComputeProxy) String() string {
	return "compute-proxy"
}

func (r *computeProxyReader) GetValue(idx uint32) scm.Scmer {
	p := r.proxy
	if value, found := p.cachedValue(idx, r); found {
		return value
	}
	if r.readers == nil && len(p.inputCols) != 0 {
		// This reader bound a complete main snapshot. Later appended or
		// invalidated rows still repair using the same captured native input.
		return p.valueFromInput(r.tx, idx, r.alreadyLocked, ReadCompressed, r.columnInput)
	}
	for i := range r.readers {
		r.values[i] = r.readers[i].GetValue(idx)
	}
	return p.computeValue(idx, r.values)
}

// GetValueRange and GetValueMulti use the proxy's bulk fast path when every
// requested value is already materialized in the shared computed column.
func (r *computeProxyReader) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if count == 0 {
		return
	}
	p := r.proxy
	p.mu.RLock()
	main, compressed, extent, deltaEmpty := p.main, p.compressed, p.count, len(p.delta) == 0
	p.mu.RUnlock()
	if compressed && main != nil && deltaEmpty && uint64(recid)+uint64(count) <= uint64(extent) {
		r.readerForMain(main).GetValueRange(recid, count, target, stride)
		return
	}
	idx := 0
	for k := uint32(0); k < count; k++ {
		target[idx] = r.GetValue(recid + k)
		idx += stride
	}
}

func (r *computeProxyReader) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if len(recids) == 0 {
		return
	}
	p := r.proxy
	p.mu.RLock()
	main, compressed, extent, deltaEmpty := p.main, p.compressed, p.count, len(p.delta) == 0
	p.mu.RUnlock()
	if compressed && main != nil && deltaEmpty {
		allMain := true
		for _, recid := range recids {
			if recid >= extent {
				allMain = false
				break
			}
		}
		if allMain {
			r.readerForMain(main).GetValueMulti(recids, target, stride)
			return
		}
	}
	idx := 0
	for _, recid := range recids {
		target[idx] = r.GetValue(recid)
		idx += stride
	}
}

func (p *StorageComputeProxy) GetCachedReaderTx(tx *TxContext, alreadyLocked bool, hints ColumnReadHints, columnInput nativeTableInput) ColumnReader {
	if p.shard == nil || columnInput.table == nil || columnInput.table != p.shard.t {
		panic("computed reader requires its captured native column input")
	}
	p.synchronizeVisibilityCache()
	if p.isOrdered {
		return &orderedComputeProxyReader{proxy: p, tx: tx, alreadyLocked: alreadyLocked, columnInput: columnInput}
	}
	reader := &computeProxyReader{proxy: p, tx: tx, alreadyLocked: alreadyLocked, columnInput: columnInput}
	complete := false
	defer func() {
		if !complete {
			reader.release()
		}
	}()
	p.mu.RLock()
	main, compressed := p.main, p.compressed
	p.mu.RUnlock()
	if compressed && main != nil {
		// A complete main supplies these values; preparing its inputs would
		// decode unrelated dictionaries. Missing later rows keep native repair.
		reader.mainSource = main
		reader.mainReader = newCachedColumnReaderTx(main, tx, alreadyLocked, hints, p.shard.t, columnInput)
	} else {
		// Partial/lazy inputs have no established consumption extent. Preserve
		// their original optional cache reuse, carrying only operator ownership.
		inputHints := ReadAuto | (hints & readOperatorOwned)
		if hints&^readOperatorOwned == ReadCompressed {
			inputHints = ReadCompressed | (hints & readOperatorOwned)
		}
		reader.readers = make([]ColumnReader, len(p.inputCols))
		reader.values = make([]scm.Scmer, len(p.inputCols))
		for i, col := range p.inputCols {
			// tx carries the existing shard write capability; a nested computed
			// input must not reacquire its caller's write-preferring shard lock.
			reader.readers[i] = p.shard.ColumnReaderTx(tx, col, alreadyLocked, inputHints, columnInput)
		}
	}
	complete = true
	return reader
}

func (p *StorageComputeProxy) visibleDeltaRecids() []uint32 {
	p.shard.mu.RLock()
	recids := make([]uint32, 0, len(p.shard.deltaRows()))
	for recid := p.shard.main_count; recid < p.shard.main_count+uint32(len(p.shard.deltaRows())); recid++ {
		if !p.shard.deletions.Get(uint(recid)) {
			recids = append(recids, recid)
		}
	}
	p.shard.mu.RUnlock()
	return recids
}

func (p *StorageComputeProxy) needsUnfilteredPreparation() bool {
	p.mu.RLock()
	compressed := p.compressed
	p.mu.RUnlock()
	return !compressed || p.preparedRevision.Load() != p.revision.Load() ||
		p.preparedDeltaRows.Load() != p.shard.plannerDeltaRows.Load()
}

// prewarmRows owns its candidate/result buffers. Callbacks run outside the
// proxy lock; one publication boundary rejects work invalidated while it ran.
// Both partial preparation and the delta tail of a full compression use this
// path, preserving valid NULLs and values supplied by concurrent readers.
func (p *StorageComputeProxy) prewarmRows(filterCols []string, filter scm.Scmer, includeMain bool) bool {
	columnInput := p.shard.t.bindColumnInput(nil)
	startRevision := p.revision.Load()
	p.mu.RLock()
	count, main, compressed := p.count, p.main, p.compressed
	cached := make(map[uint32]struct{}, len(p.delta))
	for recid := range p.delta {
		cached[recid] = struct{}{}
	}
	p.mu.RUnlock()

	recids := p.visibleDeltaRecids()
	if includeMain {
		for recid := uint32(0); recid < count; recid++ {
			if _, present := cached[recid]; !present &&
				!(main != nil && (compressed || p.validMask.AtomicGet(uint(recid)))) {
				recids = append(recids, recid)
			}
		}
	}
	missing := recids[:0]
	for _, recid := range recids {
		if _, present := cached[recid]; !present {
			missing = append(missing, recid)
		}
	}
	if len(missing) == 0 {
		return p.revision.Load() == startRevision
	}

	filterReaders := make([]ColumnReader, len(filterCols))
	defer releaseColumnReaders(filterReaders)
	for i, col := range filterCols {
		filterReaders[i] = p.shard.ColumnReaderTx(nil, col, false, ReadCompressed, columnInput)
	}
	inputReaders := make([]ColumnReader, len(p.inputCols))
	defer releaseColumnReaders(inputReaders)
	for i, col := range p.inputCols {
		inputReaders[i] = p.shard.ColumnReaderTx(nil, col, false, ReadCompressed, columnInput)
	}
	prepared := make(map[uint32]scm.Scmer)
	filterValues := make([]scm.Scmer, len(filterReaders))
	inputValues := make([]scm.Scmer, len(inputReaders))
	for _, recid := range missing {
		if !filter.IsNil() {
			for i, reader := range filterReaders {
				filterValues[i] = reader.GetValue(recid)
			}
			if !scm.ToBool(scm.Apply(filter, filterValues...)) {
				continue
			}
		}
		for i, reader := range inputReaders {
			inputValues[i] = reader.GetValue(recid)
		}
		prepared[recid] = scm.Apply(p.computor, inputValues...)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.revision.Load() != startRevision {
		return false
	}
	for recid, value := range prepared {
		if _, present := p.delta[recid]; present {
			continue
		}
		if recid < p.count && p.main != nil &&
			(p.compressed || p.validMask.AtomicGet(uint(recid))) {
			continue
		}
		p.setDeltaValueLocked(recid, value)
		p.validMask.AtomicSet(uint(recid), true)
	}
	return true
}

// orcCol returns the column definition for this ORC proxy's column.
func (p *StorageComputeProxy) orcCol() *column {
	for _, c := range p.shard.t.Columns {
		if c.Name == p.colName {
			return c
		}
	}
	return nil
}

// setDeltaValueLocked and deleteDeltaValueLocked require mu, or exclusive
// ownership while constructing an unpublished generation. No CacheManager
// synchronization is performed inside row loops.
func (p *StorageComputeProxy) setDeltaValueLocked(idx uint32, value scm.Scmer) {
	newBytes := scm.ComputeSize(value)
	if old, present := p.delta[idx]; present {
		p.deltaBytes -= scm.ComputeSize(old)
	}
	p.deltaBytes += newBytes
	p.delta[idx] = value
}

func (p *StorageComputeProxy) deleteDeltaValueLocked(idx uint32) {
	if old, present := p.delta[idx]; present {
		p.deltaBytes -= scm.ComputeSize(old)
		delete(p.delta, idx)
	}
}

func (p *StorageComputeProxy) setMainValueLocked(main *StorageSCMER, idx uint32, value scm.Scmer) {
	oldBytes := scm.ComputeSize(main.GetValue(idx))
	newBytes := scm.ComputeSize(value)
	main.SetValue(idx, value)
	p.mainBytes = p.mainBytes - oldBytes + newBytes
}

// ownedMemory reads scalar accounting maintained at mutation/construction
// boundaries. Bitmap sizing is an O(1) atomic slice-length snapshot. Unlike
// diagnostic ComputeSize, this never walks the main column or the delta map.
func (p *StorageComputeProxy) ownedMemory() uint {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return uint(unsafe.Sizeof(*p)) + p.validMask.ComputeSize() +
		uint(len(p.delta))*32 + p.deltaBytes + p.mainBytes
}

func (p *StorageComputeProxy) ComputeSize() uint {
	sz := uint(unsafe.Sizeof(*p))
	sz += p.validMask.ComputeSize()
	p.mu.RLock()
	// Map bookkeeping plus owned Scmer payloads; the shard/computor references
	// are non-owning and must not recursively recount the catalog/plan graph.
	sz += uint(len(p.delta)) * 32
	for _, value := range p.delta {
		sz += scm.ComputeSize(value)
	}
	if p.main != nil {
		sz += p.main.ComputeSize()
	}
	p.mu.RUnlock()

	return sz
}

// GetValue returns the logical value at idx. For an ordinary proxy, a cache miss
// or invalidated value computes only this row from the current inputs and caches
// it. For an ordered reduction column, the branch below repairs the required
// ordered dependency range instead. Neither kind may treat an unprepared row as
// absent or expose a transient invalid-cache sentinel as its logical value.
func (p *StorageComputeProxy) GetValue(idx uint32) scm.Scmer {
	return p.getValueTx(nil, idx, false, ReadAuto)
}

// getValueTx is the direct scalar/JIT entry. A cached physical value needs no
// table or metadata; a miss binds its actual native owner only when required.
func (p *StorageComputeProxy) getValueTx(tx *TxContext, idx uint32, alreadyLocked bool, hints ColumnReadHints) scm.Scmer {
	if value, found := p.cachedValue(idx, nil); found {
		return value
	}
	if p.isOrdered {
		tx, columnInput, finish := p.shard.t.readDataContext(tx, scanAccess{})
		defer finish.release()
		return p.computeValueFromInput(tx, idx, alreadyLocked, hints, columnInput)
	}
	if len(p.inputCols) == 0 {
		// Constant physical proxies need no relation input, including when
		// decoded independently of a native table.
		return p.computeValue(idx, nil)
	}
	columnInput := p.shard.t.bindColumnInput(tx)
	return p.computeValueFromInput(tx, idx, alreadyLocked, hints, columnInput)
}

// valueFromInput is the prepared native reader entry. Its mandatory input was
// bound at operator setup; a miss must never resolve a live column header.
func (p *StorageComputeProxy) valueFromInput(tx *TxContext, idx uint32, alreadyLocked bool, hints ColumnReadHints, columnInput nativeTableInput) scm.Scmer {
	if value, found := p.cachedValue(idx, nil); found {
		return value
	}
	return p.computeValueFromInput(tx, idx, alreadyLocked, hints, columnInput)
}

// cachedValue distinguishes a cached SQL NULL from a missing value. An invalid
// ordered row must repair before its delta or main value may be consumed.
// prepared preserves the caller's actual decoded main representation.
func (p *StorageComputeProxy) cachedValue(idx uint32, prepared *computeProxyReader) (scm.Scmer, bool) {
	if p.isOrdered {
		if !p.validMask.AtomicGet(uint(idx)) {
			return scm.NewNil(), false
		}
		return p.orderedValue(idx), true
	}
	p.mu.RLock()
	if value, found := p.delta[idx]; found {
		p.mu.RUnlock()
		return value, true
	}
	main, compressed, count := p.main, p.compressed, p.count
	p.mu.RUnlock()
	if idx < count && main != nil && (compressed || p.validMask.AtomicGet(uint(idx))) {
		if prepared != nil {
			return prepared.readerForMain(main).GetValue(idx), true
		}
		return main.GetValue(idx), true
	}
	return scm.NewNil(), false
}

// orderedValue consumes the materialized result after the caller checked
// validity or completed dependency repair. As before, repair precedes the
// delta read, and a valid row without a stored value has the logical value NULL.
func (p *StorageComputeProxy) orderedValue(idx uint32) scm.Scmer {
	p.mu.RLock()
	if value, found := p.delta[idx]; found {
		p.mu.RUnlock()
		return value
	}
	main, count := p.main, p.count
	p.mu.RUnlock()
	if idx < count && main != nil {
		return main.GetValue(idx)
	}
	return scm.NewNil()
}

// computeValueFromInput is the common miss kernel. Input binding is explicit:
// the direct entry binds once after its cache miss; prepared readers supply
// their already captured input. There is no nil-to-live-header fallback here.
func (p *StorageComputeProxy) computeValueFromInput(tx *TxContext, idx uint32, alreadyLocked bool, hints ColumnReadHints, columnInput nativeTableInput) scm.Scmer {
	if p.isOrdered {
		p.repairOrderedValue(idx, tx, columnInput)
		return p.orderedValue(idx)
	}
	values := make([]scm.Scmer, len(p.inputCols))
	for i, col := range p.inputCols {
		// Preserve the existing point-reader hint and statement ownership.
		// Recursive computed inputs receive the same captured column input.
		values[i] = p.shard.ColumnReaderTx(tx, col, alreadyLocked, hints, columnInput).GetValue(idx)
	}
	return p.computeValue(idx, values)
}

// computeValue publishes the ordinary miss result for both admission entries
// and prepared child readers. Inputs stay live through this call; the validity
// bit is published only after the delta value.
func (p *StorageComputeProxy) computeValue(idx uint32, values []scm.Scmer) scm.Scmer {
	value := scm.Apply(p.computor, values...)
	p.mu.Lock()
	p.setDeltaValueLocked(idx, value)
	// Reset and bitmap growth must be mutually exclusive. Invalidation
	// must also never see the delta without its corresponding validity bit.
	p.validMask.AtomicSet(uint(idx), true)
	p.mu.Unlock()
	return value
}

// repairOrderedValue retains the existing dependency-repair owner. A failed
// repair propagates unchanged and leaves the invalid row retryable.
func (p *StorageComputeProxy) repairOrderedValue(idx uint32, tx *TxContext, columnInput nativeTableInput) {
	if p.shard == nil || columnInput.table == nil || columnInput.table != p.shard.t {
		panic("ordered repair requires its captured native column input")
	}
	if columnInput.topology == nil {
		var finish nativeTableReadRelease
		tx, columnInput, finish = p.shard.t.readDataContext(tx, scanAccess{})
		defer finish.release()
	}
	p.shard.t.orcMu.Lock()
	defer p.shard.t.orcMu.Unlock()
	if !p.validMask.AtomicGet(uint(idx)) {
		p.shard.t.incrementalRecomputeORC(p.colName, p.shard, idx, tx, columnInput)
	}
}

// storedORCValue returns the currently published ORC value without triggering
// repair. Recompute scans request it through the explicit $orc_stored pseudo
// column; ordinary readers continue to wait for or initiate repair in getValueTx.
func (p *StorageComputeProxy) storedORCValue(idx uint32) scm.Scmer {
	if !p.validMask.AtomicGet(uint(idx)) {
		return scm.NewNil()
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if val, ok := p.delta[idx]; ok {
		return val
	}
	if idx < p.count && p.main != nil {
		return p.main.GetValue(idx)
	}
	return scm.NewNil()
}

// getValueRLocked evaluates an ordinary computed column while the caller owns
// the shard read lock. It must not re-enter shard.mu: Go's writer-preferring
// RWMutex would deadlock if a writer queued between the two read acquisitions.
func (p *StorageComputeProxy) getValueRLocked(_ *TxContext, idx uint32) scm.Scmer {
	columnInput := p.shard.t.bindColumnInput(nil)
	p.mu.RLock()
	if value, present := p.delta[idx]; present {
		p.mu.RUnlock()
		return value
	}
	main := p.main
	count := p.count
	compressed := p.compressed
	p.mu.RUnlock()
	if idx < count && main != nil && (compressed || p.validMask.AtomicGet(uint(idx))) {
		return main.GetValue(idx)
	}

	values := make([]scm.Scmer, len(p.inputCols))
	for i, col := range p.inputCols {
		cs := p.shard.getColumnStorageRLocked(col, p.shard.initializedColumnInput(p.shard.t.bindColumnInput(nil)))
		if dependency, ok := cs.(*StorageComputeProxy); ok && !dependency.isOrdered {
			values[i] = dependency.getValueRLocked(nil, idx)
			continue
		}
		if idx < p.shard.main_count {
			values[i] = newCachedColumnReaderTx(cs, nil, true, ReadCompressed, nil, columnInput).GetValue(idx)
			continue
		}
		deltaIndex := int(idx - p.shard.main_count)
		rows := p.shard.deltaRows()
		if columnIndex, ok := p.shard.deltaColumns[col]; ok && deltaIndex < len(rows) {
			row := rows[deltaIndex].Slice()
			if columnIndex < len(row) {
				values[i] = row[columnIndex]
				continue
			}
		}
		values[i] = scm.NewNil()
	}
	return p.computeValue(idx, values)
}

// GetValueRange and GetValueMulti take the fast path — one bulk call
// straight into p.main — only when every requested row is guaranteed to
// come from main with no repair work: not an ORC column, no pending delta
// overrides, and the proxy is fully compressed. That mirrors GetValue's own
// "fast path 1" above. Any other case (ORC, live delta entries, rows beyond
// the compressed main, or a row still needing on-demand compute) falls back
// to the existing per-row GetValue, which already contains the full
// invalidation and delta repair logic; duplicating that logic here for
// the sake of batching would risk subtly diverging from it.
func (p *StorageComputeProxy) GetValueRange(recid uint32, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if count == 0 {
		return
	}
	if !p.isOrdered && p.compressed && p.main != nil && uint64(recid)+uint64(count) <= uint64(p.count) {
		p.mu.RLock()
		deltaEmpty := len(p.delta) == 0
		p.mu.RUnlock()
		if deltaEmpty {
			p.main.GetValueRange(recid, count, target, stride)
			return
		}
	}
	idx := 0
	for k := uint32(0); k < count; k++ {
		target[idx] = p.GetValue(recid + k)
		idx += stride
	}
}

func (p *StorageComputeProxy) GetValueMulti(recids []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	if len(recids) == 0 {
		return
	}
	if !p.isOrdered && p.compressed && p.main != nil {
		allMain := true
		for _, recid := range recids {
			if recid >= p.count {
				allMain = false
				break
			}
		}
		if allMain {
			p.mu.RLock()
			deltaEmpty := len(p.delta) == 0
			p.mu.RUnlock()
			if deltaEmpty {
				p.main.GetValueMulti(recids, target, stride)
				return
			}
		}
	}
	idx := 0
	for _, recid := range recids {
		target[idx] = p.GetValue(recid)
		idx += stride
	}
}

func (p *StorageComputeProxy) GetCachedReader(hints ColumnReadHints) ColumnReader {
	if p.shard == nil {
		return p
	}
	return p.GetCachedReaderTx(nil, false, hints, p.shard.t.bindColumnInput(nil))
}

func (p *StorageComputeProxy) Compress(_ *TxContext) {
	columnInput := p.shard.t.bindColumnInput(nil)
	p.synchronizeVisibilityCache()
	compressStart := time.Now()
	startRevision := p.revision.Load()
	startDeltaRows := p.shard.plannerDeltaRows.Load()
	readers := make([]ColumnReader, len(p.inputCols))
	for i, col := range p.inputCols {
		readers[i] = newCachedColumnReaderTx(p.shard.getColumnStorageInput(col, false, p.shard.initializedColumnInput(p.shard.t.bindColumnInput(nil)), nil), nil, false, ReadCompressed, nil, columnInput)
	}

	// Computors may populate a dependency cache. Its maintenance triggers are
	// allowed to invalidate this proxy, so never execute user-generated code
	// while holding p.mu: the invalidation path needs the same lock. Snapshot
	// existing values first and publish only if no logical revision changed.
	p.mu.RLock()
	if p.compressed {
		p.mu.RUnlock()
		p.prewarmRows(nil, scm.NewNil(), false)
		if p.revision.Load() == startRevision && p.shard.plannerDeltaRows.Load() == startDeltaRows {
			p.preparedRevision.Store(startRevision)
			p.preparedDeltaRows.Store(startDeltaRows)
		}
		return
	}
	count := p.count
	main := p.main
	delta := make(map[uint32]scm.Scmer, len(p.delta))
	for recid, value := range p.delta {
		delta[recid] = value
	}
	p.mu.RUnlock()
	if count == 0 {
		p.mu.Lock()
		compressedNow := p.revision.Load() == startRevision
		if compressedNow {
			p.compressed = true
		}
		p.mu.Unlock()
		p.prewarmRows(nil, scm.NewNil(), false)
		if p.revision.Load() == startRevision && p.shard.plannerDeltaRows.Load() == startDeltaRows {
			p.preparedRevision.Store(startRevision)
			p.preparedDeltaRows.Store(startDeltaRows)
		}
		if compressedNow {
			p.ResetInvalidationTelemetry(time.Since(compressStart).Nanoseconds())
		}
		return
	}

	colvalues := make([]scm.Scmer, len(p.inputCols))
	getValue := func(idx uint32) scm.Scmer {
		if val, ok := delta[idx]; ok {
			return val
		}
		if main != nil && p.validMask.AtomicGet(uint(idx)) {
			return main.GetValue(idx)
		}
		for j := range readers {
			colvalues[j] = readers[j].GetValue(idx)
		}
		return scm.Apply(p.computor, colvalues...)
	}

	// Compression analysis and encoding must see the same materialization.
	// Re-evaluating collection-valued callbacks produces fresh identities
	// that cannot be looked up in the dictionary chosen during analysis.
	values := make([]scm.Scmer, count)
	for i := range values {
		values[i] = getValue(uint32(i))
	}
	var newcol ColumnStorage = new(StorageSCMER)
	for {
		newcol.prepare()
		for i := uint32(0); i < count; i++ {
			newcol.scan(i, values[i])
		}
		proposed := newcol.proposeCompression(count)
		if proposed == nil {
			break
		}
		newcol = proposed
	}
	newcol.init(count)
	for i := uint32(0); i < count; i++ {
		newcol.build(i, values[i])
	}
	newcol.finish()

	mainBytes := ownedColumnMemory(newcol)
	p.mu.Lock()
	compressedNow := p.revision.Load() == startRevision
	if compressedNow {
		p.main = newcol
		p.mainBytes = mainBytes
		for recid := range p.delta {
			if recid < count {
				p.deleteDeltaValueLocked(recid)
			}
		}
		p.validMask.Reset()
		p.compressed = true
	}
	p.mu.Unlock()
	p.prewarmRows(nil, scm.NewNil(), false)
	// Invalidation advances revision before publishing a hole. Store only the
	// generation observed before materialization: a concurrent mutation then
	// necessarily leaves the two generations unequal and the next ensure call
	// performs repair instead of accepting a stale full-preparation proof.
	if p.revision.Load() == startRevision && p.shard.plannerDeltaRows.Load() == startDeltaRows {
		p.preparedRevision.Store(startRevision)
		p.preparedDeltaRows.Store(startDeltaRows)
	}
	if compressedNow {
		p.ResetInvalidationTelemetry(time.Since(compressStart).Nanoseconds())
	}
}

// CompressFiltered prewarms an ordinary computed column only for rows matching
// filter because the caller has signalled that those values will likely be read
// immediately. The filter does not narrow the logical column and is not a
// read-time predicate: unmatched rows remain valid lazy values and GetValue
// materializes each one pointwise on first read. Ordered reduction columns have
// dependency-aware preparation and repair paths instead.
// The result reports publication, not merely callback completion. The owning
// createcolumn request retries a batch invalidated during its computation.
func (p *StorageComputeProxy) CompressFiltered(_ *TxContext, filterCols []string, filter scm.Scmer) bool {
	p.synchronizeVisibilityCache()
	// Unmatched rows retain their ordinary lazy value semantics.
	return p.prewarmRows(filterCols, filter, true)
}

// Invalidate marks a single row as needing recomputation.
func (p *StorageComputeProxy) Invalidate(idx uint32) {
	p.InvalidateTx(nil, idx)
}

// Publish the first change of this stored generation before a source
// checkpoint can retire its WAL. Ordinary reads never advance the revision.
func (p *StorageComputeProxy) advanceRevision() {
	if p.revision.Add(1) == 1 && p.shard != nil && p.shard.t != nil {
		if c := p.shard.schemaColumn(p.colName); c != nil && c.storedLookup.Load() {
			p.shard.home().catalog.markLookup(p.shard.uuid, p.colName)
		}
	}
}

// InvalidateTx preserves the mutation API while computed-column repair remains
// independent from the request transaction.
func (p *StorageComputeProxy) InvalidateTx(tx *TxContext, idx uint32) {
	p.advanceRevision()
	p.mu.Lock()
	defer p.mu.Unlock()
	// Try in-place update if main supports SetValue (StorageSCMER)
	if p.compressed {
		alreadyLocked := tx != nil && tx.HasShardWrite(p.shard)
		if scmer, ok := p.main.(*StorageSCMER); ok {
			if idx >= p.count {
				p.validMask.AtomicSet(uint(idx), false)
				p.deleteDeltaValueLocked(idx)
				return
			}
			// recompute single value and write directly
			colvalues := make([]scm.Scmer, len(p.inputCols))
			for i, col := range p.inputCols {
				colvalues[i] = p.shard.getColumnStorageInput(col, alreadyLocked, p.shard.initializedColumnInput(p.shard.t.bindColumnInput(tx)), tx).GetValue(idx)
			}
			val := scm.Apply(p.computor, colvalues...)
			p.setMainValueLocked(scmer, idx, val)
			return // stay compressed, no bitmap change needed
		}
		// Compressed immutable storages cannot update in place. Keep the compact
		// base column and install one sparse override instead of switching the
		// complete proxy back to lazy mode: validMask is intentionally empty after
		// Compress(), so that transition would make every unrelated row look stale.
		if idx < p.count {
			colvalues := make([]scm.Scmer, len(p.inputCols))
			for i, col := range p.inputCols {
				colvalues[i] = p.shard.getColumnStorageInput(col, alreadyLocked, p.shard.initializedColumnInput(p.shard.t.bindColumnInput(tx)), tx).GetValue(idx)
			}
			p.setDeltaValueLocked(idx, scm.Apply(p.computor, colvalues...))
			return
		}
	}
	p.validMask.AtomicSet(uint(idx), false)
	p.deleteDeltaValueLocked(idx)
}

// InvalidateRows chooses between exact point repair and complete lazy
// invalidation from measurements of this proxy's own computor. Dominating
// cases remain unconditional: small batches are repaired directly. For a
// broad batch, a short measured sample is extrapolated and compared with the
// last complete materialization. This avoids both a global cost constant and
// a schema-specific heuristic; the same physical operator adapts to cheap and
// expensive lookup bodies and to changing table cardinalities.
func (p *StorageComputeProxy) InvalidateRows(recids map[uint32]struct{}) {
	p.InvalidateRowsTx(nil, recids)
}

// InvalidateRowsTx preserves the mutation API; repairs are transactionless.
func (p *StorageComputeProxy) InvalidateRowsTx(tx *TxContext, recids map[uint32]struct{}) {
	if len(recids) == 0 {
		return
	}
	const sampleRows = 32
	if len(recids) <= sampleRows {
		for recid := range recids {
			p.InvalidateTx(tx, recid)
		}
		return
	}

	fullRecomputeNs := p.lastRecomputeNs.Load()
	if fullRecomputeNs <= 0 {
		for recid := range recids {
			p.InvalidateTx(tx, recid)
		}
		return
	}

	ids := make([]uint32, 0, len(recids))
	for recid := range recids {
		ids = append(ids, recid)
	}
	started := time.Now()
	for _, recid := range ids[:sampleRows] {
		p.InvalidateTx(tx, recid)
	}
	sampleNs := time.Since(started).Nanoseconds()
	estimatedNs := float64(sampleNs) * float64(len(ids)) / float64(sampleRows)
	if estimatedNs >= float64(fullRecomputeNs) {
		p.InvalidateAll()
		return
	}
	for _, recid := range ids[sampleRows:] {
		p.InvalidateTx(tx, recid)
	}
}

// IncrementalUpdate adds delta to the cached value at idx.
// If the row is not valid yet, materialize it from the current post-mutation
// state instead of silently dropping the update. This keeps FK-reuse and other
// incremental aggregate caches correct across empty<->non-empty transitions.
func (p *StorageComputeProxy) IncrementalUpdate(idx uint32, delta scm.Scmer) {
	p.IncrementalUpdateTx(nil, idx, delta)
}

// IncrementalUpdateTx preserves the mutation API; lazy repair is transactionless.
func (p *StorageComputeProxy) IncrementalUpdateTx(tx *TxContext, idx uint32, delta scm.Scmer) {
	p.advanceRevision()
	p.mu.Lock()
	if !p.compressed && !p.validMask.AtomicGet(uint(idx)) {
		p.mu.Unlock()
		// Recompute the affected row from the already-mutated source state so the
		// cache converges immediately even when this row had never been
		// materialized before.
		p.getValueTx(tx, idx, false, ReadAuto)
		return
	}
	var oldVal scm.Scmer
	if v, ok := p.delta[idx]; ok {
		oldVal = v
	} else if idx < p.count && p.main != nil {
		oldVal = p.main.GetValue(idx)
	} else {
		p.mu.Unlock()
		// The row was appended after main storage was compressed. Its source
		// state already contains this trigger update, so materialize that state
		// once instead of applying delta a second time.
		p.getValueTx(tx, idx, false, ReadAuto)
		return
	}
	// Add oldVal + delta using Go arithmetic (avoids Scheme runtime overhead)
	var newVal scm.Scmer
	if oldVal.IsInt() && delta.IsInt() {
		newVal = scm.NewInt(oldVal.Int() + delta.Int())
	} else if oldVal.IsNil() || delta.IsNil() {
		newVal = scm.NewNil()
	} else {
		newVal = scm.NewFloat(oldVal.Float() + delta.Float())
	}
	p.setDeltaValueLocked(idx, newVal)
	if p.compressed {
		p.compressed = false
		// All rows were valid while compressed (values in main). Now that we're
		// non-compressed, mark all rows as valid so IncrementalUpdate works for
		// other indices too. Values not in delta will fall through to main.
		for i := uint32(0); i < p.count; i++ {
			p.validMask.AtomicSet(uint(i), true)
		}
	}
	p.mu.Unlock()
}

// SetValue writes val directly to the cached value at idx, bypassing recomputation.
// If the shard is compressed and main is a StorageSCMER, the value is written in-place.
// Otherwise the value is written to the delta map.
func (p *StorageComputeProxy) SetValue(idx uint32, val scm.Scmer) {
	p.advanceRevision()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.compressed && p.main != nil {
		if scmer, ok := p.main.(*StorageSCMER); ok && idx < p.count {
			p.setMainValueLocked(scmer, idx, val)
			return
		}
		// main is a compressed type → fall back to delta; mark all rows valid
		// so that GetValue falls through to main for rows not in delta.
		p.compressed = false
		for i := uint32(0); i < p.count; i++ {
			p.validMask.AtomicSet(uint(i), true)
		}
	}
	p.setDeltaValueLocked(idx, val)
	p.validMask.AtomicSet(uint(idx), true)
}

// InvalidateAll marks all rows as needing recomputation (resets validMask).
func (p *StorageComputeProxy) InvalidateAll() {
	p.advanceRevision()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.compressed = false
	p.validMask.Reset()
	p.delta = make(map[uint32]scm.Scmer)
	p.deltaBytes = 0
}

func (p *StorageComputeProxy) synchronizeVisibilityCache() {
	if p.shard == nil || p.shard.t == nil {
		return
	}
	epoch := p.shard.t.visibilityCacheEpoch.Load()
	if p.visibilityCacheEpoch.Load() == epoch {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.visibilityCacheEpoch.Load() == epoch {
		return
	}
	p.advanceRevision()
	p.compressed = false
	p.validMask.Reset()
	p.delta = make(map[uint32]scm.Scmer)
	p.deltaBytes = 0
	p.visibilityCacheEpoch.Store(epoch)
}

// ShouldSkipSelectiveInvalidation returns true when cumulative invalidation
// cost exceeds the last recompute cost. The caller should then skip the
// selective invalidation (the column is already dirty enough for a full
// recompute on the next read).
func (p *StorageComputeProxy) ShouldSkipSelectiveInvalidation() bool {
	invNs := p.invalidateNsSinceRead.Load()
	recompNs := p.lastRecomputeNs.Load()
	if recompNs == 0 {
		return false // no baseline yet, allow selective
	}
	return invNs > recompNs
}

// AddInvalidationCost adds nanoseconds to the invalidation telemetry counter.
func (p *StorageComputeProxy) AddInvalidationCost(ns int64) {
	p.invalidateNsSinceRead.Add(ns)
}

// ResetInvalidationTelemetry resets the invalidation counter (called after read/recompute).
func (p *StorageComputeProxy) ResetInvalidationTelemetry(recomputeNs int64) {
	p.invalidateNsSinceRead.Store(0)
	if recomputeNs > 0 {
		p.lastRecomputeNs.Store(recomputeNs)
	}
}

func (p *StorageComputeProxy) proposeCompression(i uint32) ColumnStorage {
	return nil
}

func (p *StorageComputeProxy) prepare() {
	panic("StorageComputeProxy should not be used as rebuild target")
}
func (p *StorageComputeProxy) scan(i uint32, value scm.Scmer) {
	panic("StorageComputeProxy should not be used as rebuild target")
}
func (p *StorageComputeProxy) init(i uint32) {
	panic("StorageComputeProxy should not be used as rebuild target")
}
func (p *StorageComputeProxy) build(i uint32, value scm.Scmer) {
	panic("StorageComputeProxy should not be used as rebuild target")
}
func (p *StorageComputeProxy) finish() {
	panic("StorageComputeProxy should not be used as rebuild target")
}

// Serialize writes the proxy to the given writer.
// storageComputeProxyVersion is the current binary format version for StorageComputeProxy.
// Increment this constant and add a new deserializeComputeProxyV* helper whenever the
// layout after the magic byte changes. Never delete old helpers.
const (
	storageComputeScalarVersion = 3
	storageComputeProxyVersion  = 4
)

// StorageComputeProxy binary layout (magic byte 50 consumed by shard loader).
// The base layout below describes versions 0..2; version 3 widens the two
// JSON byte lengths to uint64 and uses the private native-value codec.
//
//	[version uint8]         ← first byte read by Deserialize
//	[count uint32]
//	[numCols uint16]
//	[inputCols: numCols × (uint16 length + bytes)]
//	[computorLen uint64]
//	[computorJSON: computorLen bytes]
//	[compressed uint8]      ← 1=compressed, 0=delta only
//	[hasMain uint8]         ← 1=has main storage, 0=delta map
//	  if hasMain: [magic uint8 + full serialized main storage]
//	  else:       [deltaLen uint32] [delta: deltaLen × (uint32 idx + uint64 valLen + JSON bytes)]
//	[validCount uint32]     ← number of set bits in validMask
//	[validMask: validCount × uint32 indices]
//
// Version history:
//
//	0: original layout with uint32 JSON lengths.
//	1: adds [isOrdered uint8] after validMask, but validMask indices were written
//	   via binary.Write(uint), so persisted data may miss the bitmap payload.
//	2: writes validMask indices as uint32 and keeps the trailing isOrdered byte.
//	3: uint64 JSON lengths and exact persistent scalar envelopes.
//	4: same layout, for local stored lookups checkpointed with dependency
//	   changes. Older writers could silently omit an updated lookup value.
//	   Independent computations continue using v3.
func (p *StorageComputeProxy) Serialize(f io.Writer) {
	binary.Write(f, binary.LittleEndian, uint8(50)) // magic byte
	version := uint8(storageComputeScalarVersion)
	if p.shard != nil && p.shard.t != nil && !p.isOrdered {
		if c := p.shard.schemaColumn(p.colName); c != nil && c.storedLookup.Load() {
			version = storageComputeProxyVersion
		}
	}
	binary.Write(f, binary.LittleEndian, version)
	binary.Write(f, binary.LittleEndian, p.count)

	// inputCols
	binary.Write(f, binary.LittleEndian, uint16(len(p.inputCols)))
	for _, col := range p.inputCols {
		b := []byte(col)
		binary.Write(f, binary.LittleEndian, uint16(len(b)))
		f.Write(b)
	}

	// computor as JSON
	computorJSON, err := scm.MarshalPersistentJSON(p.computor)
	if err != nil {
		panic(err)
	}
	binary.Write(f, binary.LittleEndian, uint64(len(computorJSON)))
	f.Write(computorJSON)

	// compressed flag
	if p.compressed {
		binary.Write(f, binary.LittleEndian, uint8(1))
	} else {
		binary.Write(f, binary.LittleEndian, uint8(0))
	}

	// main storage or delta
	if p.compressed && p.main != nil {
		binary.Write(f, binary.LittleEndian, uint8(1)) // has main
		p.main.Serialize(f)                            // nested — includes its own magic byte
	} else {
		binary.Write(f, binary.LittleEndian, uint8(0)) // no main
		// write delta
		binary.Write(f, binary.LittleEndian, uint32(len(p.delta)))
		for idx, val := range p.delta {
			binary.Write(f, binary.LittleEndian, idx)
			valJSON, err := scm.MarshalPersistentJSON(val)
			if err != nil {
				panic(err)
			}
			binary.Write(f, binary.LittleEndian, uint64(len(valJSON)))
			f.Write(valJSON)
		}
	}

	// validMask: serialize set bits
	validCount := p.validMask.Count()
	binary.Write(f, binary.LittleEndian, uint32(validCount))
	p.validMask.Iterate(func(idx uint) {
		binary.Write(f, binary.LittleEndian, uint32(idx))
	})

	// v1: isOrdered flag
	var isOrderedByte uint8
	if p.isOrdered {
		isOrderedByte = 1
	}
	binary.Write(f, binary.LittleEndian, isOrderedByte)
}

// A local stored lookup retains its generated cleanup trigger in the catalog.
// The reverse edges hold process-local targets and are excluded from storage.
// Read only the recipe prefix of one proxy per dependent column. Never scan
// rows, populate the column map, or evaluate the stored procedure here.
func (db *database) restoreStoredLookupTriggers(root *catalogRoot) {
	sources := computeSources{loading: db, dependents: make(map[*table][]storedLookupTarget)}
	for _, t := range db.tables.GetAll() {
		if t.RuntimeOnly || t.PersistencyMode == Memory || t.PersistencyMode == Cache {
			continue
		}
		for _, tr := range t.Triggers {
			if !tr.IsSystem || tr.Timing != AfterDropTable {
				continue
			}
			name, ok := strings.CutPrefix(tr.Name, ".self_cleanup:"+t.Name+":")
			if !ok {
				continue
			}
			for _, c := range t.Columns {
				if c.Name != name || c.RuntimeOnly || len(c.OrcSortCols) != 0 {
					continue
				}
				for _, shard := range t.ActiveShards() {
					if shard == nil {
						continue
					}
					recipe := shard.storedLookupRecipe(name)
					if recipe == nil {
						continue
					}
					// Later shards need the same recipe even if they have no persisted proxy.
					c.Computor = recipe.computor
					t.publishReadProgramSnapshot()
					refs := sources.extractScanJoinInfoBody(recipe.computor, nil)
					for i := 0; i+1 < len(c.ComputorDependencies); i += 2 {
						refs = append(refs, scanJoinInfo{schema: c.ComputorDependencies[i], table: c.ComputorDependencies[i+1], unknownReads: true})
					}
					t.registerComputeTriggersWithRefs(name, recipe.computor, refs, sources)
					break
				}
			}
		}
	}
	sources.markReplayedLookups()
	if root != nil && len(root.LookupRepairs) != 0 {
		for _, t := range db.tables.GetAll() {
			for _, shard := range t.ActiveShards() {
				if shard == nil {
					continue
				}
				for _, name := range root.LookupRepairs[shard.uuid] {
					if c := shard.schemaColumn(name); c != nil && c.storedLookup.Load() {
						c.markLookupGeneration(shard)
					}
				}
			}
		}
	}
}

func (s *storageShard) storedLookupRecipe(name string) *StorageComputeProxy {
	reader := s.home().persistence.ReadColumn(s.uuid.String(), name)
	defer reader.Close()
	if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
		return nil
	}
	var head [2]byte
	readStorageBytes(reader, head[:1])
	if head[0] != 50 {
		return nil
	}
	readStorageBytes(reader, head[1:])
	var recipe StorageComputeProxy
	recipe.readRecipe(reader, head[1])
	return &recipe
}

// Deserialize reads the proxy from the given reader.
// Note: magic byte 50 is already consumed by the caller.
func (p *StorageComputeProxy) Deserialize(f io.Reader) uint {
	var version uint8
	binary.Read(f, binary.LittleEndian, &version)
	p.storedVersion = version
	switch version {
	case 0:
		return p.deserializeComputeProxyV0(f)
	case 1:
		return p.deserializeComputeProxyV1(f)
	case 2:
		return p.deserializeComputeProxyV2(f)
	case storageComputeScalarVersion, storageComputeProxyVersion:
		return p.deserializeComputeProxyV3(f)
	default:
		panic(fmt.Sprintf("StorageComputeProxy: unknown version %d", version))
	}
}

func (p *StorageComputeProxy) restoreValidMaskFromPayload() {
	p.validMask = NonLockingReadMap.NonBlockingBitMap{}
	if p.compressed && p.main != nil {
		for idx := uint32(0); idx < p.count; idx++ {
			p.validMask.AtomicSet(uint(idx), true)
		}
		return
	}
	for idx := range p.delta {
		p.validMask.AtomicSet(uint(idx), true)
	}
}

func (p *StorageComputeProxy) readValidMaskV2(f io.Reader) error {
	p.validMask = NonLockingReadMap.NonBlockingBitMap{}
	var validCount uint32
	if err := binary.Read(f, binary.LittleEndian, &validCount); err != nil {
		return err
	}
	for i := uint32(0); i < validCount; i++ {
		var idx uint32
		if err := binary.Read(f, binary.LittleEndian, &idx); err != nil {
			return err
		}
		p.validMask.AtomicSet(uint(idx), true)
	}
	return nil
}

// readRecipe stops before the materialized values. Dependency restoration
// needs the same decoded procedure as a later lazy column read.
func (p *StorageComputeProxy) readRecipe(reader io.Reader, version uint8) {
	if version > storageComputeProxyVersion {
		panic(fmt.Errorf("StorageComputeProxy: unknown version %d", version))
	}
	if err := binary.Read(reader, binary.LittleEndian, &p.count); err != nil {
		panic(err)
	}
	var columns uint16
	if err := binary.Read(reader, binary.LittleEndian, &columns); err != nil {
		panic(err)
	}
	p.inputCols = make([]string, columns)
	for index := range p.inputCols {
		var length uint16
		if err := binary.Read(reader, binary.LittleEndian, &length); err != nil {
			panic(err)
		}
		name := make([]byte, int(length))
		readStorageBytes(reader, name)
		p.inputCols[index] = string(name)
	}
	if version >= storageComputeScalarVersion {
		p.computor = upgradePersistedTableCalls(readComputeProxyValue(reader))
		return
	}
	// computor from JSON
	var computorLen uint32
	if err := binary.Read(reader, binary.LittleEndian, &computorLen); err != nil {
		panic(err)
	}
	computorBuf := make([]byte, computorLen)
	if _, err := io.ReadFull(reader, computorBuf); err != nil {
		panic(fmt.Errorf("StorageComputeProxy: read computor: %w", err))
	}
	// Serialize uses Scmer's persistence encoding for procedures, symbols and
	// local variables. Generic JSON conversion treats these markers as data,
	// so cached rows look correct until invalidation invokes the restored code.
	if err := json.Unmarshal(computorBuf, &p.computor); err != nil {
		panic(fmt.Errorf("StorageComputeProxy: decode computor: %w", err))
	}
	p.computor = upgradePersistedTableCalls(p.computor)
}

func (p *StorageComputeProxy) deserializeComputeProxyV0(f io.Reader) uint {
	p.readRecipe(f, 0)
	// compressed flag
	var compressedFlag uint8
	binary.Read(f, binary.LittleEndian, &compressedFlag)
	p.compressed = compressedFlag != 0

	// main or delta
	var hasMain uint8
	binary.Read(f, binary.LittleEndian, &hasMain)
	if hasMain != 0 {
		var magicbyte uint8
		binary.Read(f, binary.LittleEndian, &magicbyte)
		main := reflect.New(storages[magicbyte]).Interface().(ColumnStorage)
		main.Deserialize(f)
		p.main = main
		p.mainBytes = ownedColumnMemory(main)
	} else {
		var deltaLen uint32
		binary.Read(f, binary.LittleEndian, &deltaLen)
		p.delta = make(map[uint32]scm.Scmer, deltaLen)
		for i := uint32(0); i < deltaLen; i++ {
			var idx uint32
			binary.Read(f, binary.LittleEndian, &idx)
			var valLen uint32
			binary.Read(f, binary.LittleEndian, &valLen)
			valBuf := make([]byte, valLen)
			io.ReadFull(f, valBuf)
			var valRaw any
			json.Unmarshal(valBuf, &valRaw)
			p.setDeltaValueLocked(idx, scm.TransformFromJSON(valRaw))
		}
	}

	if p.delta == nil {
		p.delta = make(map[uint32]scm.Scmer)
		p.deltaBytes = 0
	}
	if err := p.readValidMaskV2(f); err != nil {
		// Legacy proxy files before v2 wrote the bitmap payload incorrectly.
		// Reconstruct validity from the persisted value payload instead of
		// treating every row as invalid after reload.
		p.restoreValidMaskFromPayload()
	}

	// shard/column runtime bindings are restored by the post-load hook in
	// ensureColumnLoaded.
	return uint(p.count)
}

func (p *StorageComputeProxy) deserializeComputeProxyV1(f io.Reader) uint {
	n := p.deserializeComputeProxyV0(f)
	// v1 adds isOrdered byte after validMask
	var isOrderedByte uint8
	binary.Read(f, binary.LittleEndian, &isOrderedByte)
	p.isOrdered = isOrderedByte != 0
	return n
}

func (p *StorageComputeProxy) deserializeComputeProxyV2(f io.Reader) uint {
	n := p.deserializeComputeProxyV0(f)
	var isOrderedByte uint8
	binary.Read(f, binary.LittleEndian, &isOrderedByte)
	p.isOrdered = isOrderedByte != 0
	return n
}

// readComputeProxyValue consumes exactly one v3 payload. In particular it cannot
// borrow bytes belonging to a nested format or an enclosing trailer.
func readComputeProxyValue(reader io.Reader) scm.Scmer {
	var length uint64
	if err := binary.Read(reader, binary.LittleEndian, &length); err != nil {
		panic(err)
	}
	if length > uint64(int(^uint(0)>>1)) {
		panic("computed scalar exceeds addressable memory")
	}
	payload := make([]byte, int(length))
	readStorageBytes(reader, payload)
	var value scm.Scmer
	if err := scm.UnmarshalPersistentJSON(payload, &value); err != nil {
		panic(fmt.Errorf("StorageComputeProxy: decode computed scalar: %w", err))
	}
	return value
}

func (p *StorageComputeProxy) deserializeComputeProxyV3(reader io.Reader) uint {
	p.readRecipe(reader, 3)
	var compressed, hasMain uint8
	if err := binary.Read(reader, binary.LittleEndian, &compressed); err != nil {
		panic(err)
	}
	if err := binary.Read(reader, binary.LittleEndian, &hasMain); err != nil {
		panic(err)
	}
	if compressed > 1 || hasMain > 1 || (hasMain == 1 && compressed == 0) {
		panic("invalid computed column flags")
	}
	p.compressed = compressed == 1
	p.delta = make(map[uint32]scm.Scmer)
	p.deltaBytes = 0
	if hasMain == 1 {
		var magic uint8
		if err := binary.Read(reader, binary.LittleEndian, &magic); err != nil {
			panic(err)
		}
		kind, exists := storages[magic]
		if !exists {
			panic("unknown nested computed column format")
		}
		main := reflect.New(kind).Interface().(ColumnStorage)
		if count := main.Deserialize(reader); count != uint(p.count) {
			panic("computed column extent differs from its main storage")
		}
		p.main = main
		p.mainBytes = ownedColumnMemory(main)
	} else {
		var count uint32
		if err := binary.Read(reader, binary.LittleEndian, &count); err != nil {
			panic(err)
		}
		for index := uint32(0); index < count; index++ {
			var row uint32
			if err := binary.Read(reader, binary.LittleEndian, &row); err != nil {
				panic(err)
			}
			if _, duplicate := p.delta[row]; duplicate {
				panic("duplicate computed column delta row")
			}
			p.setDeltaValueLocked(row, readComputeProxyValue(reader))
		}
	}
	if err := p.readValidMaskV2(reader); err != nil {
		panic(err)
	}
	var ordered uint8
	if err := binary.Read(reader, binary.LittleEndian, &ordered); err != nil {
		panic(err)
	}
	if ordered > 1 {
		panic("invalid computed column ordering flag")
	}
	p.isOrdered = ordered == 1
	return uint(p.count)
}

func (s *StorageComputeProxy) DistinctCount() uint {
	if s.main == nil {
		return 0
	}
	return s.main.DistinctCount()
}

// JITEmit preserves lazy compute semantics by calling the ordinary reader.
func (s *StorageComputeProxy) JITEmit(ctx *scm.JITContext, idx scm.JITValueDesc, result scm.JITValueDesc) scm.JITValueDesc {
	if idx.Lanes != 0 {
		return ctx.EmitGetterLanes(jitGoABI_8b853275ac5df1eb, unsafe.Pointer(s), idx, s.JITValueType())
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
	if thisptr.Loc == scm.LocRegPair || thisptr.Loc == scm.LocStackPair || thisptr.Loc == scm.LocRegTriple || thisptr.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	d0 := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagNil, Imm: scm.NewNil()}
	_ = d0
	if d0.Loc == scm.LocRegPair || d0.Loc == scm.LocStackPair || d0.Loc == scm.LocRegTriple || d0.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	if idxInt.Loc == scm.LocRegPair || idxInt.Loc == scm.LocStackPair || idxInt.Loc == scm.LocRegTriple || idxInt.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	d1 := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagBool, Imm: scm.NewBool(false)}
	_ = d1
	if d1.Loc == scm.LocRegPair || d1.Loc == scm.LocStackPair || d1.Loc == scm.LocRegTriple || d1.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	d2 := scm.JITValueDesc{Loc: scm.LocImm, Type: scm.TagInt, Imm: scm.NewInt(0)}
	_ = d2
	if d2.Loc == scm.LocRegPair || d2.Loc == scm.LocStackPair || d2.Loc == scm.LocRegTriple || d2.Loc == scm.LocStackTriple {
		panic("jit: generic call arg expects 1-word value")
	}
	ctx.SyncDesc(&thisptr)
	ctx.SyncDesc(&d0)
	ctx.SyncDesc(&idxInt)
	ctx.SyncDesc(&d1)
	ctx.SyncDesc(&d2)
	d3 := ctx.EmitGoCallScalar(jitGoABI_768605af24b9cde2, []scm.JITValueDesc{thisptr, d0, idxInt, d1, d2}, 2)
	d3.NoHeapPointer = false
	ctx.BindReg(d3.Reg, &d3)
	ctx.BindReg(d3.Reg2, &d3)
	ctx.FreeDesc(&d0)
	ctx.FreeDesc(&d1)
	ctx.FreeDesc(&d2)
	ctx.FreeDesc(&idxInt)
	if d3.Loc == scm.LocImm {
		if result.Loc == scm.LocAny {
			return d3
		}
	}
	if result.Loc == scm.LocAny {
		result = scm.JITValueDesc{Loc: scm.LocRegPair, Type: scm.JITTypeUnknown, Reg: ctx.AllocReg(), Reg2: ctx.AllocReg()}
		ctx.BindReg(result.Reg, &result)
		ctx.BindReg(result.Reg2, &result)
	}
	ctx.EmitMovPairToResult(&d3, &result)
	result.Type = d3.Type
	return result
	return result
}

// BEGIN jitgen prepared Go ABI entries
var jitGoABI_768605af24b9cde2 uint64
var jitGoABI_8b853275ac5df1eb uint64

func init() {
	jitGoABI_768605af24b9cde2 = scm.GoFuncAddr((*StorageComputeProxy).getValueTx)
	jitGoABI_8b853275ac5df1eb = scm.GoFuncAddr((*StorageComputeProxy).GetValue)
}
