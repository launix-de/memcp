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

package storage

import "fmt"
import "math"
import "math/bits"
import "sort"
import "sync"
import "time"
import "unsafe"
import "strings"
import "sync/atomic"

import "github.com/google/btree"
import "github.com/carli2/hybridsort"
import "github.com/launix-de/memcp/scm"

type indexPair struct {
	itemid          int // -1 for reference items
	data            []scm.Scmer
	reference       *scanIndexBounds
	collationKeys   []string
	collationKeySet uint64
}

type storageIndexState struct {
	// Private maintenance captures the physical key positions with each
	// immutable row extent. Published readers use the shard layout as usual.
	buildSlots  map[string]int
	mainIndexes StorageInt
	// mainIndexPositions is the compressed inverse permutation of mainIndexes:
	// record ID -> position in this index. It is built only when a sparse RecSet
	// repeatedly dominates an ordered scan and belongs to the same cache/variant
	// lifecycle as the forward permutation.
	mainIndexPositions  StorageInt
	deltaBtree          *btree.BTreeG[indexPair]
	active              bool
	savings             float64
	minVals             []scm.Scmer
	maxVals             []scm.Scmer
	indexHooks          []IndexHook
	indexHookBytes      atomic.Int64
	directDelta         bool // built keys depend only on stored delta values
	precomputedDelta    bool
	computedRevisions   []computedRevision
	collationKeyFns     []scm.CollationKeyFunc
	collationKeyReverse []bool
}

type indexIterationOptions struct {
	orderedLimit         int
	boundaryCoveredLimit bool
}

type computedRevision struct {
	proxy    *StorageComputeProxy
	revision uint64
}

// (no op) numeric helper removed; collations now use golang.org/x/text/collate for ordering

// colGetter retrieves a single index-column value for a given record ID.
// For raw columns it reads directly from ColumnStorage; for computed columns
// it evaluates the mapFn over the source column storages.
type colGetter struct {
	raw        ColumnReader  // non-nil for raw columns
	source     ColumnStorage // generation-owned source for operator-specific preparation
	mapSources []ColumnStorage
	mapCols    []ColumnReader  // non-nil for computed columns
	mapFn      *scm.SerialProc // non-nil for computed columns; owned by this serial reader
	mapArgs    []scm.Scmer
	deltaSlots []int // raw delta offsets; -1 uses a computed reader, -2 is absent
	deltaSlot  int
}

const inlineIndexGetters = 8

type indexGetterScratch struct {
	getters     [inlineIndexGetters]colGetter
	access      scanAccess
	indexBounds scanIndexBounds
}

var indexGetterScratchPool = sync.Pool{
	New: func() any { return new(indexGetterScratch) },
}

func (g colGetter) get(recid uint32) scm.Scmer {
	if g.mapFn != nil {
		for i, cs := range g.mapCols {
			g.mapArgs[i] = cs.GetValue(recid)
		}
		return g.mapFn.Call(g.mapArgs)
	}
	return g.raw.GetValue(recid)
}

// deltaValue uses the same invocation-prepared scalar program and readers as
// main keys. No function preparation or retained reader acquisition belongs in
// a delta item loop or B-tree comparator.
func (g colGetter) deltaValue(recid uint32, data []scm.Scmer) scm.Scmer {
	if g.mapFn != nil {
		for i, slot := range g.deltaSlots {
			switch {
			case slot == -1:
				g.mapArgs[i] = g.mapCols[i].GetValue(recid)
			case slot >= 0 && slot < len(data):
				g.mapArgs[i] = data[slot]
			default:
				g.mapArgs[i] = scm.NewNil()
			}
		}
		return g.mapFn.Call(g.mapArgs)
	}
	if g.deltaSlot == -1 {
		return g.raw.GetValue(recid)
	}
	if g.deltaSlot >= 0 && g.deltaSlot < len(data) {
		return data[g.deltaSlot]
	}
	return scm.NewNil()
}

func (s *StorageIndex) deltaReaderSlot(column string, storage ColumnStorage) int {
	if _, computed := storage.(*StorageComputeProxy); computed {
		return -1
	}
	if slot, found := s.t.deltaColumns[column]; found {
		return slot
	}
	return -2
}

// Persistent index boundaries must not retain a view into an evictable decoded
// dictionary. Eligible raw text keeps its stable compressed handle. Other
// string representations own a copied boundary rather than pinning the cache.
func (g colGetter) persistentValue(recid uint32, tx *TxContext, columnInput nativeTableInput) scm.Scmer {
	var value scm.Scmer
	if g.source != nil {
		// Index construction already owns the shard lock. Preserve that
		// capability and the caller's visibility for computed source readers.
		reader := newCachedColumnReaderTx(g.source, tx, true, ReadCompressed, nil, columnInput)
		defer ReleaseColumnReader(reader)
		value = reader.GetValue(recid)
	} else {
		value = g.get(recid)
	}
	if value.IsString() && !value.IsBufferString() {
		return scm.NewString(strings.Clone(value.String()))
	}
	return value
}

type StorageIndex struct {
	columnInput *nativeColumnInitialInput // immutable input; never a request/Tx owner
	Cols        []string                  // sort equal-cols alphabetically, so similar conditions are canonical
	// ColMapCols[i] and ColMapFn[i] are set for computed index columns (col starts with ".").
	// Both are nil for raw columns.
	ColMapCols [][]string  // per-column source col names; nil entry means raw column
	ColMapFn   []scm.Scmer // per-column compute fn; IsNil() entry means raw column
	// ColMatchers stores only custom, non-sorted analyzers. A nil entry (or an
	// absent slice) denotes an ordinary sorted column; equal/range belong to the
	// query boundary and are deliberately not persisted as index metadata.
	ColMatchers []IndexAnalyzer
	// ColOrder is the immutable per-column strict relation used by build, delta
	// merge, lookup, and ordered scans. Each callback owns collation, direction,
	// and NULL placement; storage must not infer or wrap those semantics.
	ColOrder []func(scm.Scmer, scm.Scmer) bool
	// ColOrderMeta identifies the source relation for equality and reuse checks.
	ColOrderMeta []string
	savings      atomic.Uint64 // float64 bits; accumulated lock-free by concurrent scans
	Native       bool          // true when data is physically sorted by this index (zero-cost)
	t            *storageShard
	lastHit      atomic.Uint32 // last search position for sorted access pattern optimization
	mu           sync.Mutex
	baseState    *storageIndexState
	cacheEpoch   uint64 // under mu, identifies the latest queued absolute charge
}

func orderRelationMeta(order func(...scm.Scmer) scm.Scmer) string {
	if collation, reverse, ok := scm.LookupCollate(order); ok {
		if reverse {
			return collation + ":desc"
		}
		return collation + ":asc"
	}
	if order == nil {
		return ""
	}
	return fmt.Sprintf("callback:%x", scm.FunctionIdentity(order))
}

// The admitted immutable input owns comparison semantics even while its original
// transaction sees a pending declaration. Never consult a newer public header.
func columnInputCollation(input nativeTableInput, col string) string {
	if input.table == nil || input.names == nil {
		panic("canonical column order requires its captured native input")
	}
	if entry, declared := input.names.exact[col]; declared {
		if collation := input.names.declarations[entry.ordinal].Collation; collation != "" {
			return collation
		}
	}
	// Computed access expressions have no declared base column; their canonical
	// binary order is an existing native contract, not a missing-input fallback.
	return "bin"
}

func canonicalColumnOrder(input nativeTableInput, col string, reverse bool) (func(...scm.Scmer) scm.Scmer, string) {
	value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString(columnInputCollation(input, col)), scm.NewBool(reverse))
	order := value.Func()
	return order, orderRelationMeta(order)
}

func boundaryOrder(input nativeTableInput, boundary analyzedBoundary) (func(scm.Scmer, scm.Scmer) bool, string) {
	if boundary.order != nil {
		meta := boundary.orderMeta
		if meta == "" {
			meta = orderRelationMeta(boundary.order)
		}
		return scm.OrderRelationLess(boundary.order), meta
	}
	// Materialized group keys currently carry "any" column metadata. Preserve
	// the EqualSQL order encoded by the compiled predicate there. Base-table
	// columns retain their declared canonical order; their residual callback is
	// still authoritative for SQL equality semantics.
	if boundary.collation != "" && strings.HasPrefix(input.table.Name, ".grp:") &&
		(boundary.lower.IsString() || boundary.lower.IsSymbol()) {
		value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString(boundary.collation), scm.NewBool(false))
		order := value.Func()
		return scm.OrderRelationLess(order), orderRelationMeta(order)
	}
	order, meta := canonicalColumnOrder(input, boundary.col, false)
	return scm.OrderRelationLess(order), meta
}

func scanAccessBoundaryOrder(access scanAccess, column int) (func(scm.Scmer, scm.Scmer) bool, string) {
	input := access.columnInput
	order, meta := access.boundaryOrder(column)
	if order != nil {
		if meta == "" {
			meta = orderRelationMeta(order)
		}
		return scm.OrderRelationLess(order), meta
	}
	collation := access.boundaryCollation(column)
	lower := access.boundValue(column, false)
	if collation != "" && strings.HasPrefix(input.table.Name, ".grp:") && (lower.IsString() || lower.IsSymbol()) {
		value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString(collation), scm.NewBool(false))
		order = value.Func()
		return scm.OrderRelationLess(order), orderRelationMeta(order)
	}
	order, meta = canonicalColumnOrder(input, access.boundaryColumn(column), false)
	return scm.OrderRelationLess(order), meta
}

func ascendingOrderMetaMatches(meta, collation string) bool {
	return len(meta) == len(collation)+len(":asc") &&
		meta[:len(collation)] == collation && meta[len(collation):] == ":asc"
}

func indexOrderMatchesBoundary(input nativeTableInput, index *StorageIndex, column int, boundary analyzedBoundary) bool {
	if column >= len(index.ColOrderMeta) {
		return false
	}
	meta := index.ColOrderMeta[column]
	if boundary.order != nil {
		required := boundary.orderMeta
		if required == "" {
			required = orderRelationMeta(boundary.order)
		}
		return meta == required
	}
	if boundary.collation != "" && strings.HasPrefix(input.table.Name, ".grp:") &&
		(boundary.lower.IsString() || boundary.lower.IsSymbol()) {
		return ascendingOrderMetaMatches(meta, boundary.collation)
	}
	collation := columnInputCollation(input, boundary.col)
	return ascendingOrderMetaMatches(meta, collation)
}

func indexOrderMatchesScanAccess(index *StorageIndex, column int, access scanAccess) bool {
	input := access.columnInput
	if column >= len(index.ColOrderMeta) {
		return false
	}
	meta := index.ColOrderMeta[column]
	order, required := access.boundaryOrder(column)
	if order != nil {
		if required == "" {
			required = orderRelationMeta(order)
		}
		return meta == required
	}
	collation := access.boundaryCollation(column)
	lower := access.boundValue(column, false)
	if collation != "" && strings.HasPrefix(input.table.Name, ".grp:") && (lower.IsString() || lower.IsSymbol()) {
		return ascendingOrderMetaMatches(meta, collation)
	}
	collation = columnInputCollation(input, access.boundaryColumn(column))
	return ascendingOrderMetaMatches(meta, collation)
}

func (s *StorageIndex) lessAt(col int, a, b scm.Scmer) bool {
	if col < len(s.ColOrder) && s.ColOrder[col] != nil {
		return s.ColOrder[col](a, b)
	}
	return scm.Less(a, b)
}

func (s *StorageIndex) compareAt(col int, a, b scm.Scmer) int {
	if s.lessAt(col, a, b) {
		return -1
	}
	if s.lessAt(col, b, a) {
		return 1
	}
	return 0
}

func (s *StorageIndex) usesNaturalAscendingOrder(col int) bool {
	if col >= len(s.ColOrder) || s.ColOrder[col] == nil {
		return true
	}
	if col >= len(s.ColOrderMeta) {
		return false
	}
	meta := s.ColOrderMeta[col]
	if !strings.HasSuffix(meta, ":asc") {
		return false
	}
	switch strings.TrimSuffix(meta, ":asc") {
	case "bin", "binary", "utf8", "utf8mb4":
		return true
	default:
		return false
	}
}

// Index getters own their prepared readers until their native caller finishes.
// Release outside row loops, including warming/rebuild and failed preparation.
func releaseIndexGetters(getters []colGetter) {
	for _, getter := range getters {
		ReleaseColumnReader(getter.raw)
		releaseColumnReaders(getter.mapCols)
	}
}

// buildGetters returns per-column value getters for this index, reading from the
// shard under its currently-held read or write lock. Recursive computed
// readers must use that same lock instead of entering it again. The caller
// releases all returned readers through releaseIndexGetters.
func (s *StorageIndex) buildGetters(tx *TxContext, storage []colGetter, columnInput nativeTableInput) []colGetter {
	var getters []colGetter
	if cap(storage) >= len(s.Cols) {
		getters = storage[:len(s.Cols)]
		clear(getters)
	} else {
		getters = make([]colGetter, len(s.Cols))
	}
	complete := false
	defer func() {
		if !complete {
			releaseIndexGetters(getters)
		}
	}()
	input := s.columnInput
	for i, col := range s.Cols {
		if !s.columnIsSorted(i) && isScanPseudoColName(col) {
			continue
		}
		if len(s.ColMapFn) > i && !s.ColMapFn[i].IsNil() {
			// computed column: read mapCols and apply mapFn
			mapColReaders := make([]ColumnReader, len(s.ColMapCols[i]))
			mapSources := make([]ColumnStorage, len(mapColReaders))
			deltaSlots := make([]int, len(mapColReaders))
			getters[i].mapCols = mapColReaders
			for j, mc := range s.ColMapCols[i] {
				if isScanPseudoColName(mc) {
					deltaSlots[j] = -2
					mapColReaders[j] = ColumnReaderFunc(func(uint32) scm.Scmer { return scm.NewNil() })
					continue
				}
				cs := s.t.getColumnStorageRLocked(mc, input)
				mapSources[j] = cs
				deltaSlots[j] = s.deltaReaderSlot(mc, cs)
				mapColReaders[j] = newCachedColumnReaderTx(cs, tx, true, ReadAuto|readOperatorOwned, s.t.t, columnInput)
				if usesInitialColumn(input, mc) {
					deltaSlots[j] = -1
					ReleaseColumnReader(mapColReaders[j])
					mapColReaders[j] = nil
					mapColReaders[j] = s.t.ColumnReaderTx(tx, mc, true, ReadAuto|readOperatorOwned, columnInput)
				}
			}
			mapFn := s.ColMapFn[i]
			fn := scm.PrepareSerialProc(mapFn)
			getters[i] = colGetter{mapSources: mapSources, mapCols: mapColReaders, mapFn: &fn, mapArgs: make([]scm.Scmer, len(mapColReaders)), deltaSlots: deltaSlots}
		} else {
			cs := s.t.getColumnStorageRLocked(col, input)
			hints := ReadAuto
			if !s.columnIsSorted(i) {
				hints = ReadCompressed
			}
			getters[i] = colGetter{raw: newCachedColumnReaderTx(cs, tx, true, hints|readOperatorOwned, s.t.t, columnInput), source: cs, deltaSlot: s.deltaReaderSlot(col, cs)}
			if usesInitialColumn(input, col) {
				getters[i].deltaSlot = -1
				ReleaseColumnReader(getters[i].raw)
				getters[i].raw = nil
				getters[i].raw = s.t.ColumnReaderTx(tx, col, true, hints|readOperatorOwned, columnInput)
			}
		}
	}
	complete = true
	return getters
}

// computedRevisionsRLocked snapshots the logical generations of computed
// columns used as index keys. The caller already owns the shard read lock.
func (s *StorageIndex) computedRevisionsRLocked(tx *TxContext) []computedRevision {
	result := make([]computedRevision, 0)
	add := func(col string) {
		if isScanPseudoColName(col) {
			return
		}
		proxy, ok := s.t.getColumnStorageRLocked(col, s.columnInput).(*StorageComputeProxy)
		if !ok {
			return
		}
		for _, existing := range result {
			if existing.proxy == proxy {
				return
			}
		}
		result = append(result, computedRevision{proxy: proxy, revision: proxy.revision.Load()})
	}
	for i, col := range s.Cols {
		if len(s.ColMapFn) > i && !s.ColMapFn[i].IsNil() {
			for _, mapCol := range s.ColMapCols[i] {
				add(mapCol)
			}
			continue
		}
		add(col)
	}
	return result
}

func sameComputedRevisions(a, b []computedRevision) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// matcherKindEqual checks if two matchers have the same kind.
func matcherKindEqual(a, b IndexAnalyzer) bool {
	return a.Kind() == b.Kind()
}

// indexMatcherCompatible reports whether an index column can serve a query
// boundary. Equal and range boundaries both use the same sorted index data;
// only custom row matchers require an exact analyzer kind.
func indexMatcherCompatible(query, indexed IndexAnalyzer) bool {
	if query == nil || query.IsSorted() {
		return indexed == nil || indexed.IsSorted()
	}
	return indexed != nil && matcherKindEqual(query, indexed)
}

func (idx *StorageIndex) columnIsSorted(i int) bool {
	return len(idx.ColMatchers) <= i || idx.ColMatchers[i] == nil || idx.ColMatchers[i].IsSorted()
}

func (idx *StorageIndex) addSavings(usageWeight float64) float64 {
	if usageWeight <= 0 {
		return idx.loadSavings()
	}
	for {
		oldBits := idx.savings.Load()
		next := math.Float64frombits(oldBits) + usageWeight
		if idx.savings.CompareAndSwap(oldBits, math.Float64bits(next)) {
			return next
		}
	}
}

func (idx *StorageIndex) loadSavings() float64 {
	return math.Float64frombits(idx.savings.Load())
}

func (idx *StorageIndex) storeSavings(value float64) {
	idx.savings.Store(math.Float64bits(value))
}

// A delayed registration from a cold scan must not overwrite the size of
// an index rebuilt in the meantime. Order the snapshot and queue insertion
// under the same lock as the generation swap. Cache admission runs after
// release, including when a full queue requires taking a new snapshot.
// Scans and unpublished builders already own the row extent. After
// repartition the shard is live, so sample under its reader lock to avoid
// counting a writer both in this snapshot and in its queued increment.
func (idx *StorageIndex) registerCurrentGeneration(ownsExtent bool) {
	for {
		finish, queued := func() (func(), bool) {
			if !ownsExtent {
				idx.t.mu.RLock()
				defer idx.t.mu.RUnlock()
			}
			idx.mu.Lock()
			defer idx.mu.Unlock()
			if idx.baseState == nil {
				return nil, true
			}
			return GlobalCache.enqueueIndexLocked(idx, idx.computeSizeLocked())
		}()
		if finish != nil {
			finish()
		}
		if queued {
			return
		}
	}
}

// Like the blob and computed-column owners, make the item eligible for
// eviction only when its publishing lock has been released.
func (cm *CacheManager) enqueueIndexLocked(idx *StorageIndex, size uint) (func(), bool) {
	if cm.opChan == nil || cm.stopped.Load() {
		return nil, true
	}
	ready, done := make(chan struct{}), make(chan struct{})
	item := newSoftItem(idx, int64(size), TypeIndex, indexCleanup, indexLastUsed, indexGetScore, 0, 0)
	next := idx.cacheEpoch + 1
	item.object = indexRegistration{idx, next}
	select {
	case cm.opChan <- cacheOp{add: item, ready: ready, done: done}:
		idx.cacheEpoch = next
		return func() { close(ready); <-done }, true
	default:
		return func() { cm.CheckPressure(0) }, false
	}
}

func (idx *StorageIndex) ComputeSize() uint {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.computeSizeLocked()
}

// Inclusive owned allocations. The shard and immutable source values referenced
// by bounds/revisions are borrowed, not recursively owned by the index. This
// walk runs at publication and explicit diagnostics, never per matched row.
func (idx *StorageIndex) computeSizeLocked() uint {
	return idx.generationSize(idx.baseState)
}

func (idx *StorageIndex) generationSize(state *storageIndexState) uint {
	sz := uint(unsafe.Sizeof(*idx))
	sz += uint(cap(idx.Cols)+cap(idx.ColOrderMeta)) * uint(unsafe.Sizeof(""))
	sz += uint(cap(idx.ColMapCols)) * uint(unsafe.Sizeof([]string{}))
	for _, cols := range idx.ColMapCols {
		sz += uint(cap(cols)) * uint(unsafe.Sizeof(""))
	}
	sz += uint(cap(idx.ColMapFn)) * uint(unsafe.Sizeof(scm.Scmer{}))
	sz += uint(cap(idx.ColMatchers)) * uint(unsafe.Sizeof((*IndexAnalyzer)(nil))) * 2
	sz += uint(cap(idx.ColOrder)) * uint(unsafe.Sizeof((func(scm.Scmer, scm.Scmer) bool)(nil)))
	if state == nil {
		return sz
	}
	sz += uint(unsafe.Sizeof(*state))
	// StorageInt structs are embedded; only their backing allocations add RAM.
	sz += state.mainIndexes.ComputeSize() - uint(unsafe.Sizeof(state.mainIndexes))
	sz += state.mainIndexPositions.ComputeSize() - uint(unsafe.Sizeof(state.mainIndexPositions))
	sz += uint(cap(state.minVals)+cap(state.maxVals)) * uint(unsafe.Sizeof(scm.Scmer{}))
	sz += uint(cap(state.indexHooks)) * uint(unsafe.Sizeof((*IndexHook)(nil))) * 2
	sz += uint(cap(state.computedRevisions)) * uint(unsafe.Sizeof(computedRevision{}))
	sz += uint(cap(state.collationKeyFns)) * uint(unsafe.Sizeof((scm.CollationKeyFunc)(nil)))
	sz += uint(cap(state.collationKeyReverse)) * uint(unsafe.Sizeof(false))
	sz += uint(state.indexHookBytes.Load())
	sz += idx.computeDeltaBtreeSize(state)
	return sz
}

func (idx *StorageIndex) evictionOffer(currentSize int64) evictionOffer {
	return evictionOffer{fullBytes: currentSize}
}

// An older pressure pass can still have the previous item when a new
// registration has been queued. It may not evict the replacement between
// unlocking the index and the manager consuming the new charge.
type indexRegistration struct {
	*StorageIndex
	number uint64
}

func (item indexRegistration) evict(mode evictionMode, size int64, _ *[numEvictableTypes]int64) evictionResult {
	return item.evictRegistration(mode, size, item.number)
}

func (idx *StorageIndex) evict(mode evictionMode, size int64, _ *[numEvictableTypes]int64) evictionResult {
	return idx.evictRegistration(mode, size, 0)
}

func (idx *StorageIndex) evictRegistration(mode evictionMode, currentSize int64, number uint64) evictionResult {
	if !idx.mu.TryLock() {
		return evictionResult{}
	}
	defer idx.mu.Unlock()
	if mode == evictPartial || (number != 0 && number != idx.cacheEpoch) {
		return evictionResult{}
	}
	idx.baseState = nil
	return evictionResult{freedBytes: currentSize, fullyEvicted: true, success: true}
}

func (idx *StorageIndex) computeDeltaBtreeSize(state *storageIndexState) uint {
	if state == nil || state.deltaBtree == nil {
		return 0
	}
	// The B-tree owns nodes and indexPair values. For normal delta rows,
	// indexPair.data points at shard inserts that are already counted by the
	// shard; count only the slice header there. Computed delta keys instead
	// own their prepared tuples and are charged separately below.
	var sz uint = 64
	state.deltaBtree.Ascend(func(item indexPair) bool {
		if state.precomputedDelta {
			sz += 64 + indexPairCollationKeyBytes(item) + scm.ComputeSize(scm.NewAny(item.data))
		} else {
			sz += storedIndexPairBytes(item)
		}
		return true
	})
	return sz
}

func storedIndexPairBytes(item indexPair) uint { return 64 + 24 + indexPairCollationKeyBytes(item) }

func indexPairCollationKeyBytes(item indexPair) uint {
	sz := uint(cap(item.collationKeys)) * uint(unsafe.Sizeof(""))
	for _, key := range item.collationKeys {
		sz += uint(len(key))
	}
	return sz
}

// String describes the physical index. Equal/range are query properties, not
// distinct index kinds, so only custom analyzers are included in the output.
func (idx *StorageIndex) String() string {
	var b strings.Builder
	for i, col := range idx.Cols {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(col)
		if len(idx.ColMatchers) > i && idx.ColMatchers[i] != nil && !idx.ColMatchers[i].IsSorted() {
			b.WriteByte('(')
			b.WriteString(idx.ColMatchers[i].Kind())
			b.WriteByte(')')
		}
	}
	return b.String()
}

// getDeltaValue returns the raw column value for a delta row.
func (s *StorageIndex) getDeltaValue(state *storageIndexState, data []scm.Scmer, col string, recid int) scm.Scmer {
	if value, ok := initialColumnValue(s.columnInput, col, recid-int(s.t.main_count)); ok {
		return value
	}

	slots := state.buildSlots
	if slots == nil {
		slots = s.t.deltaColumns
	}
	colpos, ok := slots[col]
	if ok && colpos < len(data) {
		return data[colpos]
	}
	return scm.NewNil()
}

// rowWithinBounds checks sorted (equal/range) columns using lower/upper directly.
// Non-sorted columns (LIKE etc.) are skipped — handled by block-level skipping
// in iterate(); the scan layer applies the full condition afterwards.
func (s *StorageIndex) boundKernel(bounds scanAccess, cmpCols int) (firstSorted int, lastSorted int, sortedMask uint64, unboundedMask uint64) {
	firstSorted, lastSorted = -1, -1
	for i := 0; i < cmpCols; i++ {
		if !s.columnIsSorted(i) {
			continue
		}
		if firstSorted < 0 {
			firstSorted = i
		}
		order, _ := bounds.boundaryOrder(i)
		unbounded := (order != nil || bounds.boundaryAnalyzer(i).IsSorted()) &&
			!scanAccessBoundaryIsPoint(bounds, i) && bounds.boundValue(i, false).IsNil() && bounds.boundValue(i, true).IsNil()
		if !unbounded {
			lastSorted = i
		}
		if i < 64 {
			sortedMask |= uint64(1) << i
			if unbounded {
				unboundedMask |= uint64(1) << i
			}
		}
	}
	return
}

func (s *StorageIndex) rowWithinBounds(bounds scanAccess, indexBounds *scanIndexBounds, cmpCols int, lastSorted int, sortedMask uint64, unboundedMask uint64, lowerInclusive bool, upperInclusive bool, getter func(int) scm.Scmer) (inRange bool, beyond bool) {
	for i := 0; i < cmpCols; i++ {
		if i < 64 && sortedMask&(uint64(1)<<i) == 0 {
			continue // non-sorted: block-skip handles this, scan() filters exact
		}
		if i >= 64 && !s.columnIsSorted(i) {
			continue
		}
		if i < 64 {
			if unboundedMask&(uint64(1)<<i) != 0 {
				continue
			}
		} else if i < bounds.len() {
			order, _ := bounds.boundaryOrder(i)
			if (order != nil || bounds.boundaryAnalyzer(i).IsSorted()) &&
				!scanAccessBoundaryIsPoint(bounds, i) && bounds.boundValue(i, false).IsNil() && bounds.boundValue(i, true).IsNil() {
				continue // ordering or residual-only range, not an index restriction
			}
		}
		v := getter(i)
		if i == lastSorted {
			upperLast := indexBounds.upperLast()
			hasUpper := !upperLast.IsNil() || indexBounds.lastNullPoint
			if i != indexBounds.lastSlot {
				hasUpper = scanAccessBoundaryHasUpperBound(bounds, i)
			}
			if hasUpper {
				if upperInclusive {
					if s.lessAt(i, upperLast, v) {
						return false, true
					}
				} else if !s.lessAt(i, v, upperLast) {
					return false, true
				}
			}
			// Only a proved comparison range excludes NULL source keys.
			// Generic and ordering ranges keep their legacy candidate domain.
			// Keep the upper/beyond decision above for the index search order.
			if v.IsNil() && bounds.boundaryStrictComparison(i) {
				return false, false
			}
			if indexBounds.len() <= i {
				continue
			}
			lower := indexBounds.lastLower
			hasLower := !lower.IsNil() || indexBounds.lastNullPoint
			if i != indexBounds.lastSlot {
				lower = indexBounds.lower(bounds, i)
				hasLower = !lower.IsNil() || scanAccessBoundaryIsNullPoint(bounds, i)
			}
			if hasLower {
				comparison := s.compareAt(i, v, lower)
				if comparison < 0 || (comparison == 0 && !lowerInclusive) {
					return false, false
				}
			}
			continue
		}
		cmp := s.compareAt(i, v, indexBounds.lower(bounds, i))
		if cmp == 0 {
			if v.IsNil() && bounds.boundaryStrictComparison(i) {
				return false, false
			}
			continue
		}
		if cmp < 0 {
			return false, false
		}
		return false, true
	}
	return true, false
}

// queryIndexPrefixLen returns the part of the query boundary list which is
// physically represented by this index. Query-local hooks are orthogonal to
// the stored index key: in particular, a trailing $recset_contains boundary
// must never be interpreted as the next column of a longer reusable index.
// Matching the column and matcher kind here preserves prefix reuse without
// coupling an invocation-only matcher to an unrelated physical suffix.
func (s *StorageIndex) queryIndexPrefixLen(bounds scanAccess, indexBounds *scanIndexBounds) int {
	limit := indexBounds.len()
	if limit > bounds.len() {
		limit = bounds.len()
	}
	if limit > len(s.Cols) {
		limit = len(s.Cols)
	}
	for i := 0; i < limit; i++ {
		if bounds.boundaryColumn(i) != s.Cols[i] {
			return i
		}
		var indexedMatcher IndexAnalyzer
		if i < len(s.ColMatchers) {
			indexedMatcher = s.ColMatchers[i]
		}
		if !indexMatcherCompatible(bounds.boundaryAnalyzer(i), indexedMatcher) {
			return i
		}
	}
	return limit
}

func (s *StorageIndex) compareMainAndDelta(state *storageIndexState, mainRecid uint32, mainGetters []colGetter, delta indexPair) int {
	for i := range s.Cols {
		if !s.columnIsSorted(i) {
			continue
		}
		mainVal := mainGetters[i].get(mainRecid)
		var deltaVal scm.Scmer
		if state.precomputedDelta {
			deltaVal = delta.data[i]
		} else {
			deltaVal = s.getDeltaValue(state, delta.data, s.Cols[i], delta.itemid)
		}
		if s.lessAt(i, mainVal, deltaVal) {
			return -1
		}
		if s.lessAt(i, deltaVal, mainVal) {
			return 1
		}
	}
	deltaRecid := uint32(delta.itemid)
	if mainRecid < deltaRecid {
		return -1
	}
	if mainRecid > deltaRecid {
		return 1
	}
	return 0
}

// prepareCollationKeys equips a stored delta row or transient B-tree seek item
// with the Unicode keys belonging to this exact index relation. Unique checks
// issue one seek per inserted group row; without this, every tree level
// recreates x/text's allocating comparison state for unchanged values.
func (s *StorageIndex) prepareCollationKeys(state *storageIndexState, pair indexPair) indexPair {
	compareCols := len(s.Cols)
	if pair.itemid == -1 && pair.reference == nil && len(pair.data) < compareCols {
		compareCols = len(pair.data)
	} else if pair.reference != nil && pair.reference.compareCols > 0 && pair.reference.compareCols < compareCols {
		compareCols = pair.reference.compareCols
	}
	for colIdx := 0; colIdx < compareCols && colIdx < 64; colIdx++ {
		if !s.columnIsSorted(colIdx) || colIdx >= len(state.collationKeyFns) {
			continue
		}
		keyFn := state.collationKeyFns[colIdx]
		if keyFn == nil {
			continue
		}
		var value scm.Scmer
		if pair.itemid >= 0 {
			if state.precomputedDelta {
				value = pair.data[colIdx]
			} else {
				value = s.getDeltaValue(state, pair.data, s.Cols[colIdx], pair.itemid)
			}
		} else if pair.reference == nil {
			value = pair.data[colIdx]
		} else {
			value = pair.reference.referenceLower(colIdx)
		}
		if value.IsNil() {
			continue
		}
		key, supported := keyFn(value)
		if !supported {
			continue
		}
		if pair.collationKeys == nil {
			pair.collationKeys = make([]string, len(s.Cols))
		}
		pair.collationKeys[colIdx] = key
		pair.collationKeySet |= uint64(1) << uint(colIdx)
	}
	return pair
}

// iterates over items using a caller-provided buffer for batching.
// The callback receives batches of record IDs and returns false to stop iteration.
// Buffer size controls early-out granularity: use small buffers (e.g. [8]uint32)
// for existence checks, large buffers (e.g. [1024]uint32) for full scans.
// preparedIndex belongs to this shard's held GetRead capability, never a cached
// plan. Nil lets the first invocation publish a missing index definition.
func (t *storageShard) iterateIndex(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, maxInsertIndex int, buf []uint32, usageWeight float64, selected func(*StorageIndex, bool), callback func([]uint32) bool) {
	t.iterateIndexEx(tx, cols, preparedIndex, maxInsertIndex, buf, usageWeight, false, nil, nil, nil, selected, callback)
}

// iterateIndexEstimate additionally reports the complete candidate range found
// by an active sorted index. Delta rows are included conservatively because
// they are merged after the main range and may still satisfy the predicate.
func (t *storageShard) iterateIndexEstimate(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, sampling *filterSampleInput, maxInsertIndex int, buf []uint32, candidateSpan *int64, selected func(*StorageIndex, bool), callback func([]uint32) bool) {
	if sampling != nil {
		if !sampling.locked || sampling.shard != t || sampling.index != preparedIndex {
			panic("filter estimate requires its actual prepared index")
		}
		if preparedIndex == nil {
			// Loaded-input costing supplies the full condition, including
			// residuals. Enumerate physical candidates without index effects.
			// Keep the same bounded-match contract as a cold range walk.
			if selected != nil {
				selected(nil, false)
			}
			(&StorageIndex{t: t}).fullScan(maxInsertIndex, buf, nil, callback)
			return
		}
		bounds, _ := t.indexAccess(cols)
		lower, upper := effectiveBoundaryInclusiveness(cols, &bounds)
		preparedIndex.iterate(tx, cols, bounds, lower, upper, maxInsertIndex, buf, 0, false, nil, nil, candidateSpan, selected, callback, sampling)
		return
	}
	t.iterateIndexEx(tx, cols, preparedIndex, maxInsertIndex, buf, 0, false, nil, nil, candidateSpan, selected, callback)
}

func (t *storageShard) iterateIndexOrdered(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, maxInsertIndex int, buf []uint32, usageWeight float64, limit int, boundaryCoveredLimit bool, selected func(*StorageIndex, bool), callback func([]uint32) bool) {
	t.iterateIndexEx(tx, cols, preparedIndex, maxInsertIndex, buf, usageWeight, false, nil, &indexIterationOptions{orderedLimit: limit, boundaryCoveredLimit: boundaryCoveredLimit}, nil, selected, callback)
}

func (t *storageShard) iterateIndexForce(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, maxInsertIndex int, buf []uint32, countUsage bool, callback func([]uint32) bool) {
	usageWeight := 0.0
	if countUsage {
		usageWeight = 1.0
	}
	t.iterateIndexEx(tx, cols, preparedIndex, maxInsertIndex, buf, usageWeight, true, nil, nil, nil, nil, callback)
}

func (t *storageShard) iterateIndexMatchAware(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, maxInsertIndex int, buf []uint32, countUsage bool, exactMain *bool, callback func([]uint32) bool) {
	usageWeight := 0.0
	if countUsage {
		usageWeight = 1.0
	}
	t.iterateIndexEx(tx, cols, preparedIndex, maxInsertIndex, buf, usageWeight, false, exactMain, nil, nil, nil, callback)
}

func effectiveBoundaryInclusiveness(cols scanAccess, indexBounds *scanIndexBounds) (bool, bool) {
	if indexBounds.len() == 0 {
		return true, true
	}
	for i := indexBounds.len() - 1; i >= 0; i-- {
		if cols.boundaryAnalyzer(i).IsSorted() && !scanAccessBoundaryIsUnboundedOrder(cols, i) {
			return cols.boundaryLowerInclusive(i), cols.boundaryUpperInclusive(i)
		}
	}
	return true, true
}

// coversAccessPrefix requires the complete requested key, including matcher
// and collation contracts. A shorter key is never a candidate.
func (index *StorageIndex) coversAccessPrefix(cols scanAccess, prefix int) bool {
	if len(index.Cols) < prefix {
		return false
	}
	for i := 0; i < prefix; i++ {
		if cols.boundaryColumn(i) != index.Cols[i] {
			return false
		}
		var matcher IndexAnalyzer
		if i < len(index.ColMatchers) {
			matcher = index.ColMatchers[i]
		}
		if !indexMatcherCompatible(cols.boundaryAnalyzer(i), matcher) ||
			(cols.boundaryAnalyzer(i).IsSorted() && !indexOrderMatchesScanAccess(index, i, cols)) {
			return false
		}
	}
	return true
}

// appendColumnSources includes recursive computed inputs and deduplicates
// dependencies, so one physical column contributes at most one load.
func (t *storageShard) appendColumnSources(columns []string, name string) []string {
	if isScanPseudoColName(name) {
		return columns
	}
	for _, existing := range columns {
		if existing == name {
			return columns
		}
	}
	columns = append(columns, name)
	if column := t.schemaColumn(name); column != nil {
		for _, input := range column.ComputorInputCols {
			columns = t.appendColumnSources(columns, input)
		}
	}
	return columns
}

// sourceColumns uses caller-provided stack scratch for ordinary index keys.
func (index *StorageIndex) sourceColumns(columns []string) []string {
	for i, name := range index.Cols {
		if i < len(index.ColMapFn) && !index.ColMapFn[i].IsNil() {
			for _, source := range index.ColMapCols[i] {
				columns = index.t.appendColumnSources(columns, source)
			}
		} else {
			columns = index.t.appendColumnSources(columns, name)
		}
	}
	return columns
}

// leastColdIndex runs under the shard lock. Equal-cost candidates retain their
// existing order. Column residency is protected by the caller's GetRead lease;
// index payload warmth is independent and does not change the loading cost.
func (t *storageShard) leastColdIndex(cols scanAccess, prefix int, indexes []*StorageIndex) (*StorageIndex, int) {
	var best *StorageIndex
	bestMissing := int(^uint(0) >> 1)
	for _, index := range indexes {
		if !index.coversAccessPrefix(cols, prefix) {
			continue
		}
		var inline [16]string
		missing := 0
		for _, name := range index.sourceColumns(inline[:0]) {
			if t.columns[name] == nil {
				missing++
			}
		}
		if missing < bestMissing {
			best, bestMissing = index, missing
			if missing == 0 {
				break
			}
		}
	}
	return best, bestMissing
}

// prepareIndexColumns loads the minimum missing source set before row readers
// acquire their shard lock. It never creates a shorter duplicate index. The
// existing GetRead lease keeps this directory resident through iteration.
// A concurrently appended covering definition is safe too: publication occurs
// only after its requesting scan has loaded every source under its own lease.
func (t *storageShard) prepareIndexColumns(cols scanAccess, alreadyLocked bool, tx *TxContext) *StorageIndex {
	if scanAccessHasPrivateInitialInput(cols) {
		return nil
	}
	_, prefix := t.indexAccess(cols)
	if prefix == 0 {
		return nil
	}
	var index *StorageIndex
	var missing int
	func() {
		if !alreadyLocked {
			t.mu.RLock()
			defer t.mu.RUnlock()
		}
		index, missing = t.leastColdIndex(cols, prefix, t.indexDirectorySnapshot())
	}()
	if index == nil || missing == 0 {
		return index
	}
	var inline [16]string
	for _, name := range index.sourceColumns(inline[:0]) {
		t.getColumnStorageInput(name, alreadyLocked, t.initializedColumnInput(cols.columnInput), tx)
	}
	return index
}

// prepareIndexReadLocked is the point-probe preparation boundary. The caller
// holds its row read lock but has not observed row extents or started iteration.
// Reuse that lock for selection; a cold load temporarily releases it while the
// existing GetRead lease retains all already-bound source storages.
func (t *storageShard) prepareIndexReadLocked(cols scanAccess, tx *TxContext) *StorageIndex {
	if scanAccessHasPrivateInitialInput(cols) {
		return nil
	}
	_, prefix := t.indexAccess(cols)
	if prefix == 0 {
		return nil
	}
	index, missing := t.leastColdIndex(cols, prefix, t.indexDirectorySnapshot())
	if index != nil && missing > 0 {
		func() {
			t.mu.RUnlock()
			// Restore the caller's lock even if loading is cancelled or fails.
			defer t.mu.RLock()
			var inline [16]string
			for _, name := range index.sourceColumns(inline[:0]) {
				t.getColumnStorageInput(name, false, t.initializedColumnInput(cols.columnInput), tx)
			}
		}()
	}
	return index
}

// indexAccess describes the complete reusable key prefix, excluding query-local
// hooks. Preparation and iteration must agree on which definitions cover it.
func (t *storageShard) indexAccess(cols scanAccess) (scanIndexBounds, int) {
	indexBounds := newScanIndexBounds(cols)
	// cols is already sorted by 1st rank: equality before range; 2nd rank alphabet
	// A complete unique point prefix yields at most one live row. Building or
	// retaining a full-column candidate hook cannot narrow that driver further;
	// leave the suffix to the mandatory residual predicate.
	// With no hook suffix, a unique-point check cannot change these bounds.
	// Reuse the sorted-prefix extent already determined above instead of
	// searching unique declarations and scanning the boundaries again.
	if indexBounds.len() > indexBounds.usableSorted && t.t.hasBoundUniquePoint(cols) {
		indexBounds.truncate(cols, indexBounds.usableSorted)
	}

	// Exact RecSet membership is a query-bound overlay. A prepared base index
	// needs to cover only the sorted/access prefix; RecSetMatcher binds to that
	// index at invocation time and must not create one index identity per source
	// carrier. Retain a lone RecSet boundary so unordered scans can still use the
	// common matcher machinery without a zero-column StorageIndex.
	indexCols := indexBounds.len()
	for indexCols > 1 && indexCols <= cols.len() && matcherKindEqual(cols.boundaryAnalyzer(indexCols-1), RecSetMatcher) {
		indexCols--
	}

	return indexBounds, indexCols
}

// scanAccessHasPrivateInitialInput keeps transaction-private initial values
// out of public adaptive-index identities and cold-column preparation.
func scanAccessHasPrivateInitialInput(cols scanAccess) bool {
	privateInput := false
	var columns map[string]nativeColumnInitialValue
	if names := cols.columnInput.names; names != nil && names.appendedInitialInput != nil {
		columns = names.appendedInitialInput.fields
	}
	if len(columns) != 0 {
		for i := 0; i < cols.len(); i++ {
			_, direct := columns[cols.boundaryColumn(i)]
			privateInput = privateInput || direct
			inputs, _ := cols.boundaryMap(i)
			for _, input := range inputs {
				_, used := columns[input]
				privateInput = privateInput || used
			}
		}
	}
	return privateInput
}

func (t *storageShard) iterateIndexEx(tx *TxContext, cols scanAccess, preparedIndex *StorageIndex, maxInsertIndex int, buf []uint32, usageWeight float64, forceBuild bool, exactMain *bool, options *indexIterationOptions, candidateSpan *int64, selected func(*StorageIndex, bool), callback func([]uint32) bool) {
	if cols.columnInput.table == nil || cols.columnInput.table != t.t {
		panic("index scan requires its captured native column input")
	}
	privateInput := scanAccessHasPrivateInitialInput(cols)
	indexBounds, indexCols := t.indexAccess(cols)
	if exactMain != nil {
		*exactMain = false
	}
	lowerIncl, upperIncl := effectiveBoundaryInclusiveness(cols, &indexBounds)

	// Preparation already chose and loaded this shard's cheapest covering key.
	// Retain it locally instead of locking and searching the directory twice.
	if index := preparedIndex; index != nil && !privateInput {
		index.iterate(tx, cols, indexBounds, lowerIncl, upperIncl, maxInsertIndex, buf, usageWeight, forceBuild, exactMain, options, candidateSpan, selected, callback, nil)
		return
	}

	// check if we found conditions
	if indexBounds.len() > 0 {
		if !privateInput {
		retry_indexscan:
			t.indexMutex.Lock()
			oldIndexes := t.Indexes
			oldCount := len(oldIndexes)
			t.indexMutex.Unlock()
			if index, _ := t.leastColdIndex(cols, indexCols, oldIndexes); index != nil {
				index.iterate(tx, cols, indexBounds, lowerIncl, upperIncl, maxInsertIndex, buf, usageWeight, forceBuild, exactMain, options, candidateSpan, selected, callback, nil)
				return
			}
			t.indexMutex.Lock()
			if oldCount != len(t.Indexes) {
				t.indexMutex.Unlock()
				goto retry_indexscan
			}
		}
		index := new(StorageIndex)
		if privateInput {
			index.columnInput = t.initializedColumnInput(cols.columnInput)
		} else {
			index.columnInput = t.initializedColumnNames(cols.columnInput.committed)
		}
		index.Cols = make([]string, indexCols)
		index.ColMapCols = make([][]string, indexCols)
		index.ColMapFn = make([]scm.Scmer, indexCols)
		index.ColOrder = make([]func(scm.Scmer, scm.Scmer) bool, indexCols)
		index.ColOrderMeta = make([]string, indexCols)
		for i := 0; i < indexCols; i++ {
			index.Cols[i] = cols.boundaryColumn(i)
			index.ColMapCols[i], index.ColMapFn[i] = cols.boundaryMap(i)
			if cols.boundaryAnalyzer(i).IsSorted() {
				index.ColOrder[i], index.ColOrderMeta[i] = scanAccessBoundaryOrder(cols, i)
			} else {
				if index.ColMatchers == nil {
					index.ColMatchers = make([]IndexAnalyzer, indexCols)
				}
				index.ColMatchers[i] = cols.boundaryAnalyzer(i)
			}
		}
		index.storeSavings(0.0) // count how many cost we wasted so we decide when to build the index
		// An absent state is built on demand.
		index.t = t
		index.Native = true
		for i := range index.Cols {
			if index.columnIsSorted(i) {
				index.Native = false
				break
			}
		}
		if privateInput {
			// The existing inactive-index matcher performs the native full scan and
			// reports unsorted input to the existing ordered consumer. It cannot build,
			// register, or retain a private declaration in a public shard/cache owner.
			index.iterate(tx, cols, indexBounds, lowerIncl, upperIncl, maxInsertIndex, buf, 0, false, exactMain, options, candidateSpan, selected, callback, nil)
			return
		}
		t.Indexes = append(t.Indexes, index)
		t.indexMutex.Unlock()
		index.iterate(tx, cols, indexBounds, lowerIncl, upperIncl, maxInsertIndex, buf, usageWeight, forceBuild, exactMain, options, candidateSpan, selected, callback, nil)
		return
	}

	// otherwise: iterate over all items in batches
	if selected != nil {
		selected(nil, false)
	}
	bufN := 0
	for i := uint32(0); i < t.main_count; i++ {
		buf[bufN] = i
		bufN++
		if bufN == len(buf) {
			if !callback(buf[:bufN]) {
				return
			}
			bufN = 0
		}
	}
	for i := 0; i < maxInsertIndex; i++ {
		buf[bufN] = t.main_count + uint32(i)
		bufN++
		if bufN == len(buf) {
			if !callback(buf[:bufN]) {
				return
			}
			bufN = 0
		}
	}
	if bufN > 0 {
		callback(buf[:bufN])
	}
}

// indexHasComputedCol returns true if any of the index's columns is a computed column.
func indexHasComputedCol(s *storageShard, idx *StorageIndex) bool {
	for _, col := range idx.Cols {
		for _, c := range s.t.Columns {
			if c.Name == col && len(c.ComputorInputCols) > 0 {
				return true
			}
		}
	}
	// also check new-style computed index columns
	for i := range idx.Cols {
		if len(idx.ColMapFn) > i && !idx.ColMapFn[i].IsNil() {
			return true
		}
	}
	return false
}

// snapshotIndexesForRebuild copies the mutable index metadata while the caller
// holds the source shard lock. Rebuild can then rank the candidates without
// retaining or reacquiring the source lock.
func snapshotIndexesForRebuild(indexes []*StorageIndex, usageDecay float64) []*StorageIndex {
	if len(indexes) == 0 {
		return nil
	}
	candidates := make([]*StorageIndex, 0, len(indexes))
	for _, idx := range indexes {
		clone := new(StorageIndex)
		clone.Cols = append([]string(nil), idx.Cols...)
		clone.ColMapCols = make([][]string, len(idx.ColMapCols))
		for i, columns := range idx.ColMapCols {
			clone.ColMapCols[i] = append([]string(nil), columns...)
		}
		clone.ColMapFn = append([]scm.Scmer(nil), idx.ColMapFn...)
		for i, matcher := range idx.ColMatchers {
			if matcher == nil || matcher.IsSorted() {
				continue
			}
			if clone.ColMatchers == nil {
				clone.ColMatchers = make([]IndexAnalyzer, len(idx.ColMatchers))
			}
			clone.ColMatchers[i] = matcher
		}
		clone.ColOrder = append([]func(scm.Scmer, scm.Scmer) bool(nil), idx.ColOrder...)
		clone.ColOrderMeta = append([]string(nil), idx.ColOrderMeta...)
		clone.storeSavings(idx.loadSavings() * usageDecay)
		candidates = append(candidates, clone)
	}
	return candidates
}

func indexDefinitionPrefix(shorter, longer *StorageIndex) bool {
	if len(shorter.Cols) > len(longer.Cols) {
		return false
	}
	for i, column := range shorter.Cols {
		if column != longer.Cols[i] {
			return false
		}
		var a, b IndexAnalyzer
		if i < len(shorter.ColMatchers) {
			a = shorter.ColMatchers[i]
		}
		if i < len(longer.ColMatchers) {
			b = longer.ColMatchers[i]
		}
		if !indexMatcherCompatible(a, b) || !indexMatcherCompatible(b, a) {
			return false
		}
		var af, bf scm.Scmer
		if i < len(shorter.ColMapFn) {
			af = shorter.ColMapFn[i]
		}
		if i < len(longer.ColMapFn) {
			bf = longer.ColMapFn[i]
		}
		if !scm.Equal(af, bf) {
			return false
		}
		var ac, bc []string
		if i < len(shorter.ColMapCols) {
			ac = shorter.ColMapCols[i]
		}
		if i < len(longer.ColMapCols) {
			bc = longer.ColMapCols[i]
		}
		if len(ac) != len(bc) {
			return false
		}
		for j := range ac {
			if ac[j] != bc[j] {
				return false
			}
		}
		if len(shorter.ColOrderMeta) <= i || len(longer.ColOrderMeta) <= i || shorter.ColOrderMeta[i] != longer.ColOrderMeta[i] {
			return false
		}
	}
	return true
}

const maxRepartitionIndexDefinitions = 64
const maxRepartitionWarmIndexes = 8

func (index *StorageIndex) hasAvailableColumnsRLocked() bool {
	for i, name := range index.Cols {
		if i < len(index.ColMapFn) && !index.ColMapFn[i].IsNil() {
			if i >= len(index.ColMapCols) {
				return false
			}
			for _, source := range index.ColMapCols[i] {
				if isScanPseudoColName(source) {
					continue
				}
				if index.t.columns[source] == nil {
					return false
				}
			}
		} else if !isScanPseudoColName(name) && index.t.columns[name] == nil {
			return false
		}
	}
	return true
}

func rebuildRepartitionIndexes(candidates []*StorageIndex, shard *storageShard) {
	release := shard.GetRead(nil, false)
	shard = release.shard
	defer release.Release()
	shard.mu.Lock()
	defer shard.mu.Unlock()
	rebuildIndexes(snapshotIndexesForRebuild(candidates, 1), shard, false)
	sort.SliceStable(shard.Indexes, func(i, j int) bool { return shard.Indexes[i].loadSavings() > shard.Indexes[j].loadSavings() })
	warmed := 0
	for _, index := range shard.Indexes {
		if warmed >= maxRepartitionWarmIndexes || index.loadSavings() < 2 {
			break
		}
		if !index.hasAvailableColumnsRLocked() || indexHasComputedCol(shard, index) {
			continue
		}
		func() {
			getters := index.buildGetters(nil, nil, shard.t.bindColumnInput(nil))
			defer releaseIndexGetters(getters)
			index.buildIndex(getters, nil, shard.t.bindColumnInput(nil))
		}()
		warmed++
	}
}

// Retain bounded weighted heavy-hitter definitions, then recount their exact
// usage across all sources. Snapshots never retain source shards or readers.
// Each source traversal owns read rights and its shard lock, panic-safely.
func snapshotRepartitionIndexes(shards []*storageShard) []*StorageIndex {
	var result []*StorageIndex
	walk := func(visit func(*StorageIndex)) {
		for _, shard := range shards {
			if shard == nil {
				continue
			}
			func() {
				release := shard.GetRead(nil, false)
				shard = release.shard
				defer release.Release()
				shard.mu.RLock()
				defer shard.mu.RUnlock()
				for _, index := range shard.Indexes {
					visit(index)
				}
			}()
		}
	}
	walk(func(index *StorageIndex) {
		weight := index.loadSavings()
		if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
			return
		}
		for _, candidate := range result {
			if len(candidate.Cols) == len(index.Cols) && indexDefinitionPrefix(candidate, index) {
				candidate.storeSavings(min(math.MaxFloat64, candidate.loadSavings()+weight))
				return
			}
		}
		clone := snapshotIndexesForRebuild([]*StorageIndex{index}, 1)[0]
		if len(result) < maxRepartitionIndexDefinitions {
			result = append(result, clone)
			return
		}
		cold := 0
		for i := range result {
			if result[i].loadSavings() < result[cold].loadSavings() {
				cold = i
			}
		}
		clone.storeSavings(min(math.MaxFloat64, clone.loadSavings()+result[cold].loadSavings()))
		result[cold] = clone
	})
	for _, candidate := range result {
		candidate.storeSavings(0)
	}
	walk(func(index *StorageIndex) {
		weight := index.loadSavings()
		if weight <= 0 || math.IsNaN(weight) || math.IsInf(weight, 0) {
			return
		}
		for _, candidate := range result {
			if len(candidate.Cols) == len(index.Cols) && indexDefinitionPrefix(candidate, index) {
				candidate.storeSavings(min(math.MaxFloat64, candidate.loadSavings()+weight*0.9))
				return
			}
		}
	})
	return result
}

func rebuildIndexes(candidates []*StorageIndex, t2 *storageShard, allowNative bool) {
	if len(candidates) == 0 {
		return
	}

	// 1. Attach the snapshotted metadata to the new shard.
	for _, candidate := range candidates {
		candidate.t = t2
		candidate.columnInput = nil // the successor materialized its own physical values
	}

	// 2. Prefix dedup: sort by len(Cols) descending so longer indexes absorb shorter ones
	hybridsort.Slice(candidates, func(i, j int) bool {
		return len(candidates[i].Cols) > len(candidates[j].Cols)
	})
	removed := make([]bool, len(candidates))
	for i, longer := range candidates {
		if removed[i] {
			continue
		}
		for j := i + 1; j < len(candidates); j++ {
			if removed[j] {
				continue
			}
			shorter := candidates[j]
			if len(shorter.Cols) > len(longer.Cols) {
				continue
			}
			if indexDefinitionPrefix(shorter, longer) {
				longer.addSavings(shorter.loadSavings())
				removed[j] = true
			}
		}
	}

	// 3. Assign surviving candidates to new shard, mark hottest as Native
	result := make([]*StorageIndex, 0, len(candidates))
	for i, idx := range candidates {
		if !removed[i] {
			result = append(result, idx)
		}
	}
	// pick the highest-Savings index to physically sort by
	// Native indexes are forbidden on computed columns because their values
	// can change via Invalidate/SetValue which would break the physical sort order.
	bestSavings := 4.0 // minimum threshold for physical sort
	bestIdx := -1
	for i, idx := range result {
		if savings := idx.loadSavings(); savings > bestSavings && !indexHasComputedCol(t2, idx) {
			bestSavings = savings
			bestIdx = i
		}
	}
	if allowNative && bestIdx >= 0 {
		result[bestIdx].Native = true
	}
	t2.Indexes = result
}

// fullScan iterates all record IDs (main + delta) in natural order.
// Used when the index is not built yet or was evicted.
func (s *StorageIndex) fullScan(maxInsertIndex int, buf []uint32, matchers []IndexRowMatcher, callback func([]uint32) bool) {
	bufN := 0
	for i := uint32(0); i < s.t.main_count; i++ {
		buf[bufN] = i
		bufN++
		if bufN == len(buf) {
			if !emitRowMatchers(matchers, buf[:bufN], callback) {
				return
			}
			bufN = 0
		}
	}
	for i := 0; i < maxInsertIndex; i++ {
		buf[bufN] = s.t.main_count + uint32(i)
		bufN++
		if bufN == len(buf) {
			if !emitRowMatchers(matchers, buf[:bufN], callback) {
				return
			}
			bufN = 0
		}
	}
	if bufN > 0 {
		emitRowMatchers(matchers, buf[:bufN], callback)
	}
}

// buildIndex constructs the shared index data structures.
// cols must contain value getters for each index column in order.
// The caller must hold s.mu.Lock() or have exclusive access.
func (s *StorageIndex) buildIndex(cols []colGetter, tx *TxContext, columnInput nativeTableInput) {
	state := new(storageIndexState)
	startRevisions := s.computedRevisionsRLocked(tx)
	state.directDelta = len(startRevisions) == 0
	for _, col := range cols {
		state.directDelta = state.directDelta && col.mapFn == nil
	}
	state.precomputedDelta = !state.directDelta

	s.buildMainOrder(state, cols, tx, columnInput)
	s.deployIndexHooks(state, cols)
	s.buildDeltaIndex(state, cols)
	endRevisions := s.computedRevisionsRLocked(tx)
	state.computedRevisions = endRevisions
	state.active = sameComputedRevisions(startRevisions, endRevisions)
	s.baseState = state
}

// Build only from captured readers and the immutable main extent. Declared
// stored keys can therefore prepare the permutation outside publication locks.
func (s *StorageIndex) buildMainOrder(state *storageIndexState, cols []colGetter, tx *TxContext, columnInput nativeTableInput) {
	state.collationKeyFns = make([]scm.CollationKeyFunc, len(s.Cols))
	state.collationKeyReverse = make([]bool, len(s.Cols))
	for colIdx := range s.Cols {
		if colIdx >= 64 || !s.columnIsSorted(colIdx) || colIdx >= len(s.ColOrderMeta) {
			continue
		}
		if keyFn, reverse, ok := scm.LookupCollationKey(s.ColOrderMeta[colIdx]); ok {
			state.collationKeyFns[colIdx] = keyFn
			state.collationKeyReverse[colIdx] = reverse
		}
	}
	if !s.Native {
		// main storage: build sort-order index
		tmp := make([]uint32, s.t.main_count)
		relations := make([]func(scm.Scmer, scm.Scmer) bool, len(cols))
		for i := range relations {
			if i < len(s.ColOrder) && s.ColOrder[i] != nil {
				relations[i] = s.ColOrder[i]
			} else {
				relations[i] = scm.Less
			}
		}
		for i := uint32(0); i < s.t.main_count; i++ {
			tmp[i] = i // fill with natural order
		}
		// Pre-materialize sort-key values with one sequential pass per sorted
		// column, instead of calling g.get(recid) from inside the sort
		// comparator. Compressed encodings like StorageSeq keep a single-slot
		// pivot cache tuned for sequential access; decoding here keeps every
		// read on that cache's fast path, while decoding from the comparator
		// visits recids in the sort's effectively random order and forces a
		// fresh bisection on nearly every call (measured: >99% of buildIndex
		// time for a StorageSeq-encoded column).
		// A raw StorageConst belongs to this exact immutable main generation.
		// Its coordinate cannot distinguish main rows; keep it in the index
		// definition, bounds and delta order, but omit its temporary sort work.
		// Neither a computed mapper nor a column statistic proves this property.
		type sortColumn struct {
			index   int
			natural bool
		}
		sortCols := make([]sortColumn, 0, len(cols))
		for colIdx, g := range cols {
			if !s.columnIsSorted(colIdx) {
				continue
			}
			if _, constant := g.source.(*StorageConst); constant && g.mapFn == nil {
				continue
			}
			sortCols = append(sortCols, sortColumn{colIdx, s.usesNaturalAscendingOrder(colIdx)})
		}
		// Single flat, row-major buffer (materialized[recid*numSortCols+keyIdx]):
		// one contiguous allocation total. The comparator (called ~N*log(N)
		// times) reads every sorted column of the same recid together, so
		// keeping a row's values in one cache line matters more than keeping
		// each column's materialization write sequential (called only N*K
		// times total, i.e. far less often).
		numSortCols := len(sortCols)
		mainCount := uint(s.t.main_count)
		materialized := make([]scm.Scmer, mainCount*uint(numSortCols))
		type materializedCollationKeys struct {
			values  []string
			reverse bool
		}
		collationKeys := make([]*materializedCollationKeys, numSortCols)
		for keyIdx, col := range sortCols {
			colIdx := col.index
			g := cols[colIdx]
			// Repeated random comparisons amortize one complete dictionary
			// decode. Keep this lease through sorting and failure cleanup, never
			// retain the decoded reader in the published index getters.
			if g.source != nil {
				reader := newCachedColumnReaderTx(g.source, tx, true, ReadDecoded, s.t.t, columnInput)
				defer ReleaseColumnReader(reader)
				g.raw = reader
			}
			for i := uint32(0); i < s.t.main_count; i++ {
				materialized[uint(i)*uint(numSortCols)+uint(keyIdx)] = g.get(i)
			}
			if colIdx < len(state.collationKeyFns) {
				if keyFn := state.collationKeyFns[colIdx]; keyFn != nil {
					keys := make([]string, mainCount)
					complete := true
					for i := uint32(0); i < s.t.main_count; i++ {
						value := materialized[uint(i)*uint(numSortCols)+uint(keyIdx)]
						if value.IsNil() {
							continue
						}
						key, supported := keyFn(value)
						if !supported {
							complete = false
							break
						}
						keys[i] = key
					}
					if complete {
						collationKeys[keyIdx] = &materializedCollationKeys{values: keys, reverse: state.collationKeyReverse[colIdx]}
					}
				}
			}
		}
		// Matcher overlays and physically constant main coordinates cannot
		// distinguish rows. The original index coordinates remain unchanged.
		if numSortCols > 0 {
			hybridsort.HybridSort(tmp, func(a, b uint32) bool {
				rowA := uint(a) * uint(numSortCols)
				rowB := uint(b) * uint(numSortCols)
				for keyIdx, col := range sortCols {
					colIdx := col.index
					va := materialized[rowA+uint(keyIdx)]
					vb := materialized[rowB+uint(keyIdx)]
					if col.natural {
						// Less compares two native integers as signed int64. Compare
						// once, including ties, without converting mixed values.
						if va.IsInt() && vb.IsInt() {
							left, right := va.Int(), vb.Int()
							if left != right {
								return left < right
							}
							continue
						}
						// Identical dictionary text cannot distinguish these rows.
						if va == vb && va.IsString() {
							continue
						}
					}
					if keys := collationKeys[keyIdx]; keys != nil {
						if va.IsNil() || vb.IsNil() {
							if va.IsNil() != vb.IsNil() {
								if keys.reverse {
									return !va.IsNil()
								}
								return va.IsNil()
							}
							continue
						}
						comparison := strings.Compare(keys.values[a], keys.values[b])
						if comparison != 0 {
							if keys.reverse {
								return comparison > 0
							}
							return comparison < 0
						}
						continue
					}
					if relations[colIdx](va, vb) {
						return true // less
					} else if relations[colIdx](vb, va) {
						return false // greater
					}
					// otherwise: next iteration
				}
				return false // fully equal
			})
		}
		// store sorted values into compressed format
		state.mainIndexes.prepare()
		for i, v := range tmp {
			state.mainIndexes.scan(uint32(i), scm.NewInt(int64(v)))
		}
		state.mainIndexes.init(uint32(len(tmp)))
		for i, v := range tmp {
			state.mainIndexes.build(uint32(i), scm.NewInt(int64(v)))
		}
		// Internal row-ID permutations use only native integer decoders;
		// installing boxed Scmer JIT readers here would produce unused code.
		// Capture min/max from sorted permutation for interpolation search
		if len(tmp) > 0 {
			state.minVals = make([]scm.Scmer, len(cols))
			state.maxVals = make([]scm.Scmer, len(cols))
			for i, g := range cols {
				if !s.columnIsSorted(i) {
					continue
				}
				state.minVals[i] = g.persistentValue(tmp[0], tx, columnInput)
				state.maxVals[i] = g.persistentValue(tmp[len(tmp)-1], tx, columnInput)
			}
		}
	} else if s.t.main_count > 0 {
		// Native index: identity order, recid 0 = min, recid N-1 = max
		state.minVals = make([]scm.Scmer, len(cols))
		state.maxVals = make([]scm.Scmer, len(cols))
		for i, g := range cols {
			if !s.columnIsSorted(i) {
				continue
			}
			state.minVals[i] = g.persistentValue(0, tx, columnInput)
			state.maxVals[i] = g.persistentValue(s.t.main_count-1, tx, columnInput)
		}
	}

}

func (s *StorageIndex) deployIndexHooks(state *storageIndexState, cols []colGetter) {
	// Deploy query-independent, shard-local custom indexes once. Their concrete
	// caches remain hidden behind IndexHook; the scan only sees bound matchers.
	state.indexHooks = make([]IndexHook, len(s.ColMatchers))
	var indexHookBytes int64
	for colIdx, analyzer := range s.ColMatchers {
		if analyzer == nil || analyzer.IsSorted() {
			continue
		}
		// Repeated predicates of the same index kind bind independently but
		// share their shard-local cache.
		for previous := 0; previous < colIdx; previous++ {
			if s.Cols[previous] == s.Cols[colIdx] && s.ColMatchers[previous] != nil && matcherKindEqual(s.ColMatchers[previous], analyzer) {
				state.indexHooks[colIdx] = state.indexHooks[previous]
				break
			}
		}
		if state.indexHooks[colIdx] != nil {
			continue
		}
		var reader ColumnReader
		if colIdx < len(cols) {
			reader = cols[colIdx].raw
		}
		sources := []ColumnStorage{cols[colIdx].source}
		readers := []ColumnReader{reader}
		if len(cols[colIdx].mapSources) > 0 {
			sources, readers = cols[colIdx].mapSources, cols[colIdx].mapCols
		}
		hook := analyzer.Deploy(IndexDeployContext{
			sources:   sources,
			readers:   readers,
			MainCount: s.t.main_count,
			Column:    reader,
			shard:     s.t,
		}, true)
		state.indexHooks[colIdx] = hook
		if hook != nil {
			indexHookBytes += int64(hook.ComputeSize())
		}
	}
	state.indexHookBytes.Store(indexHookBytes)
}

func (s *StorageIndex) buildDeltaIndex(state *storageIndexState, cols []colGetter) {
	s.initDeltaTree(state)
	s.appendIndexRows(state, cols, s.t.deltaRows(), 0)
}

func (s *StorageIndex) initDeltaTree(state *storageIndexState) {
	// Delta storage is inserted one row at a time. Cache Unicode collation keys
	// on each B-tree item so its O(log N) insertion comparisons do not recreate
	// an allocating x/text collator frame for the same value. Seek probes receive
	// keys from this same index state, so another collation can never be mixed in.
	// Computed keys are prepared once per delta row; comparisons only read those
	// immutable values. Unsorted matcher columns do not participate in ordering.
	// The comparator retains this state object. Eviction detaches the owner
	// pointer without changing the state retained by existing readers.
	state.deltaBtree = btree.NewG[indexPair](8, func(a, b indexPair) bool {
		compareCols := len(s.Cols)
		if a.itemid == -1 && a.reference == nil && len(a.data) < compareCols {
			compareCols = len(a.data)
		} else if a.reference != nil && a.reference.compareCols > 0 && a.reference.compareCols < compareCols {
			compareCols = a.reference.compareCols
		}
		if b.itemid == -1 && b.reference == nil && len(b.data) < compareCols {
			compareCols = len(b.data)
		} else if b.reference != nil && b.reference.compareCols > 0 && b.reference.compareCols < compareCols {
			compareCols = b.reference.compareCols
		}
		for colIdx := 0; colIdx < compareCols; colIdx++ {
			if !s.columnIsSorted(colIdx) {
				continue
			}
			var av, bv scm.Scmer
			if a.itemid == -1 {
				if a.reference == nil {
					av = a.data[colIdx]
				} else {
					av = a.reference.referenceLower(colIdx)
				}
			} else if state.precomputedDelta {
				av = a.data[colIdx]
			} else {
				av = s.getDeltaValue(state, a.data, s.Cols[colIdx], a.itemid)
			}
			if b.itemid == -1 {
				if b.reference == nil {
					bv = b.data[colIdx]
				} else {
					bv = b.reference.referenceLower(colIdx)
				}
			} else if state.precomputedDelta {
				bv = b.data[colIdx]
			} else {
				bv = s.getDeltaValue(state, b.data, s.Cols[colIdx], b.itemid)
			}
			if colIdx < 64 && state.collationKeyFns[colIdx] != nil {
				keyBit := uint64(1) << uint(colIdx)
				if a.collationKeySet&keyBit != 0 && b.collationKeySet&keyBit != 0 && !av.IsNil() && !bv.IsNil() {
					comparison := strings.Compare(a.collationKeys[colIdx], b.collationKeys[colIdx])
					if comparison != 0 {
						if state.collationKeyReverse[colIdx] {
							return comparison > 0
						}
						return comparison < 0
					}
					continue
				}
			}
			if s.lessAt(colIdx, av, bv) {
				return true // less
			} else if s.lessAt(colIdx, bv, av) {
				return false // greater
			}
			// otherwise: next iteration
		}
		// tiebreak by itemid so duplicate key values are never "equal"
		// (prevents ReplaceOrInsert from dropping rows with same key)
		return a.itemid < b.itemid
	})
}

// Every physical coordinate participates. Transactional deletion and
// visibility remain with the scan, including for writes pending rollback.
func (s *StorageIndex) appendIndexRows(state *storageIndexState, cols []colGetter, rows []scm.Scmer, first int) uint {
	var added uint
	for i, entry := range rows {
		data := entry.Slice()
		recid := s.t.main_count + uint32(first+i)
		pair := indexPair{itemid: int(recid), data: data}
		if state.precomputedDelta {
			pair.data = make([]scm.Scmer, len(cols))
			for col := range cols {
				if !s.columnIsSorted(col) {
					continue
				}
				value := cols[col].deltaValue(recid, data)
				if value.IsString() {
					value = scm.NewString(strings.Clone(value.String()))
				}
				pair.data[col] = value
			}
		}
		pair = s.prepareCollationKeys(state, pair)
		state.deltaBtree.ReplaceOrInsert(pair)
		if state.buildSlots != nil {
			added += storedIndexPairBytes(pair)
		}
	}
	return added
}

// CONTRACT: insertDelta maintains only keys derived from stored row values. The caller
// owns the shard write lock; invoking a computed reader or comparator there
// can recursively scan the shard and deadlock. Index construction publishes
// directDelta once from its key dependencies. Other indexes become inactive
// on the first appended row and rebuild through the ordinary read path.
// Existing readers retain their native index snapshot and visibility bound.
func (s *StorageIndex) insertDelta(recid uint32, row []scm.Scmer) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.baseState
	if state == nil || state.deltaBtree == nil {
		return 0
	}
	if !state.directDelta {
		s.baseState = nil
		return 0
	}
	pair := s.prepareCollationKeys(state, indexPair{itemid: int(recid), data: row})
	state.deltaBtree.ReplaceOrInsert(pair)
	return int64(storedIndexPairBytes(pair))
}

// buildMainIndexPositionsLocked lazily constructs the inverse of mainIndexes
// as a compressed StorageInt. The forward index remains the only mandatory
// structure. Sparse ordered RecSet scans pay this O(N) pass only on their first
// actual use, then share it through the normal index cache lifecycle.
//
// The caller holds s.mu. Decode uses StorageInt's allocation-free uint32 range
// API into one reusable stack buffer; no Scmer boxing or per-row allocation is
// introduced by the inversion pass.
func (s *StorageIndex) buildMainIndexPositionsLocked(state *storageIndexState) uint {
	if s.Native || state.mainIndexPositions.count > 0 || s.t.main_count == 0 {
		return 0
	}
	count := s.t.main_count
	state.mainIndexPositions.initValuesUInt32(count, 0, count-1)
	var recids [1024]uint32
	for base := uint32(0); base < count; {
		chunkCount := count - base
		if chunkCount > uint32(len(recids)) {
			chunkCount = uint32(len(recids))
		}
		chunk := recids[:chunkCount]
		state.mainIndexes.GetValuesUInt32Range(base, chunkCount, chunk, 1)
		for offset, recid := range chunk {
			state.mainIndexPositions.buildValueUInt32(recid, base+uint32(offset))
		}
		base += chunkCount
	}
	// A retained reader may finish its inverse after eviction. Charge only
	// allocations belonging to the currently published cache state.
	if s.baseState != state {
		return 0
	}
	return state.mainIndexPositions.ComputeSize() - uint(unsafe.Sizeof(state.mainIndexPositions))
}

func recSetSortWork(rows int64) int64 {
	if rows <= 1 {
		return rows
	}
	return rows * int64(bits.Len64(uint64(rows-1)))
}

const (
	// BenchmarkRecSetBoundaryCrossover measures about 4 ns per RecSet row/log2
	// sorting unit and at least 6 ns per positive/range membership candidate on
	// the reference CPU. Integer picoseconds keep this hot decision allocation-
	// free and make its independently measured constants explicit.
	orderedRecSetSortUnitPs     = int64(4_000)
	orderedIndexMembershipRowPs = int64(6_000)
)

func orderedIndexExpectedRows(recsetRows, universeRows, indexSpanRows int64, limit int) int64 {
	if recsetRows <= 0 || indexSpanRows <= 0 {
		return 0
	}
	if limit <= 0 || int64(limit) >= recsetRows {
		return indexSpanRows
	}
	expected := (int64(limit)*universeRows + recsetRows - 1) / recsetRows
	if expected > indexSpanRows {
		return indexSpanRows
	}
	return expected
}

func orderedRecSetSwitchRows(recsetRows int64) int64 {
	workPs := recSetSortWork(recsetRows) * orderedRecSetSortUnitPs
	return (workPs + orderedIndexMembershipRowPs - 1) / orderedIndexMembershipRowPs
}

// orderedRecSetDominates compares two execution kernels, not two relational
// plans. The base-index side estimates how far an ordered iterator must walk
// to find LIMIT hits at the RecSet's observed density, capped by the effective
// access-bound min/max interval. The inverse side bulk-loads RecID positions
// and sorts them. scan and scan_order deliberately use different crossovers.
// Keep the constants synchronized with BenchmarkRecSetBoundaryCrossover.
func orderedRecSetDominates(recsetRows, universeRows, indexSpanRows int64, limit int) bool {
	if recsetRows <= 0 {
		return true
	}
	if indexSpanRows <= 0 || recsetRows >= indexSpanRows {
		return false
	}
	expectedRows := orderedIndexExpectedRows(recsetRows, universeRows, indexSpanRows, limit)
	return orderedRecSetSwitchRows(recsetRows) < expectedRows
}

func unorderedRecSetDominates(recsetRows, indexSpanRows int64) bool {
	return recsetRows >= 0 && recsetRows < indexSpanRows
}

// iterateRecSetFirst emits one exact RecSet boundary in this index's order.
// The query-local buffers contain only uint32 values. For an active inverse
// permutation the hot path bulk-decodes RecID -> index position, sorts those
// positions, then bulk-decodes the forward permutation back to RecIDs. If no
// inverse exists yet, the same bounded buffer is sorted by the index key
// callbacks; this keeps a cold sparse query from degrading to a full scan.
func (s *StorageIndex) iterateRecSetFirst(tx *TxContext, state *storageIndexState, part *recSetShard, bounds scanAccess, indexBounds *scanIndexBounds, upperInclusive bool, mainStart int, mainEnd int, maxInsertIndex int, buf []uint32, cols []colGetter, persistent bool, ordered bool, rangeNullsExcluded bool, exactMain *bool, callback func([]uint32) bool) {
	if part == nil || part.count == 0 {
		return
	}
	var localItems [1024]uint32
	items := localItems[:0]
	if part.count > int64(cap(localItems)) {
		items = make([]uint32, 0, int(part.count))
	}
	visibleUpper := s.t.main_count + uint32(maxInsertIndex)
	part.forEachID(func(recid uint32) bool {
		if recid < visibleUpper {
			items = append(items, recid)
		}
		return true
	})
	if len(items) == 0 {
		return
	}

	usedInverse := ordered && persistent && rangeNullsExcluded && !s.Native &&
		state != nil && state.mainIndexPositions.count == uint64(s.t.main_count)
	if usedInverse {
		mainCount := sort.Search(len(items), func(i int) bool { return items[i] >= s.t.main_count })
		mainItems := items[:mainCount]
		deltaItems := items[mainCount:]
		var localPositions [1024]uint32
		positions := localPositions[:0]
		if len(mainItems) > len(localPositions) {
			positions = make([]uint32, len(mainItems))
		} else {
			positions = localPositions[:len(mainItems)]
		}
		state.mainIndexPositions.GetValuesUInt32Multi(mainItems, positions, 1)
		// Access/equality bounds may cover only a narrow part of the ordered
		// index. Compact before sorting so the RecSet kernel pays only for the
		// same physical min/max interval as the sequential kernel.
		kept := positions[:0]
		for _, position := range positions {
			if int(position) >= mainStart && int(position) < mainEnd {
				kept = append(kept, position)
			}
		}
		positions = kept
		hybridsort.Slice(positions, func(i, j int) bool { return positions[i] < positions[j] })
		mainItems = mainItems[:len(positions)]
		state.mainIndexes.GetValuesUInt32Multi(positions, mainItems, 1)

		valueAt := func(recid uint32, col int) scm.Scmer {
			if recid < s.t.main_count {
				return cols[col].get(recid)
			}
			return cols[col].deltaValue(recid, s.t.deltaRows()[recid-s.t.main_count].Slice())
		}
		lessRecID := func(leftID, rightID uint32) bool {
			for col := range s.Cols {
				if !s.columnIsSorted(col) {
					continue
				}
				left := valueAt(leftID, col)
				right := valueAt(rightID, col)
				if s.lessAt(col, left, right) {
					return true
				}
				if s.lessAt(col, right, left) {
					return false
				}
			}
			return leftID < rightID
		}
		if len(deltaItems) > 0 {
			cmpCols := s.queryIndexPrefixLen(bounds, indexBounds)
			_, lastSorted, sortedMask, unboundedMask := s.boundKernel(bounds, cmpCols)
			lowerInclusive, _ := effectiveBoundaryInclusiveness(bounds, indexBounds)
			keptDelta := deltaItems[:0]
			for _, recid := range deltaItems {
				inRange, _ := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, func(col int) scm.Scmer {
					return valueAt(recid, col)
				})
				if inRange {
					keptDelta = append(keptDelta, recid)
				}
			}
			deltaItems = keptDelta
			hybridsort.Slice(deltaItems, func(i, j int) bool {
				return lessRecID(deltaItems[i], deltaItems[j])
			})
		}

		// Main and delta orders are individually sorted but may interlace. Merge
		// them into one reusable uint32 buffer so ORDER/LIMIT observes exactly the
		// same sequence as the ordinary index+delta B-tree streaming merge.
		var localMerged [1024]uint32
		merged := localMerged[:0]
		if len(mainItems)+len(deltaItems) > cap(localMerged) {
			merged = make([]uint32, 0, len(mainItems)+len(deltaItems))
		}
		mainPos, deltaPos := 0, 0
		for mainPos < len(mainItems) && deltaPos < len(deltaItems) {
			if lessRecID(deltaItems[deltaPos], mainItems[mainPos]) {
				merged = append(merged, deltaItems[deltaPos])
				deltaPos++
			} else {
				merged = append(merged, mainItems[mainPos])
				mainPos++
			}
		}
		merged = append(merged, mainItems[mainPos:]...)
		merged = append(merged, deltaItems[deltaPos:]...)
		items = merged
	} else if ordered {
		valueAt := func(recid uint32, col int) scm.Scmer {
			if recid < s.t.main_count {
				return cols[col].get(recid)
			}
			return cols[col].deltaValue(recid, s.t.deltaRows()[recid-s.t.main_count].Slice())
		}
		hybridsort.Slice(items, func(i, j int) bool {
			for col := range s.Cols {
				if !s.columnIsSorted(col) {
					continue
				}
				left := valueAt(items[i], col)
				right := valueAt(items[j], col)
				if s.lessAt(col, left, right) {
					return true
				}
				if s.lessAt(col, right, left) {
					return false
				}
			}
			return items[i] < items[j]
		})
	}

	matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, func() []IndexHook {
		if persistent && state != nil {
			return state.indexHooks
		}
		return nil
	}(), persistent, exactMain)
	// Only the inverse-position path applied the persistent index interval
	// above. Native indexes sort RecSet IDs directly, so their candidate list
	// still needs the sorted range checks even though reusable hooks are hot.
	if persistent && !usedInverse {
		matchers = append(matchers, s.bindColdRangeMatcher(tx, bounds, indexBounds, upperInclusive, cols)...)
	}
	for len(items) > 0 {
		count := len(items)
		if count > len(buf) {
			count = len(buf)
		}
		copy(buf, items[:count])
		if !emitRowMatchers(matchers, buf[:count], callback) {
			return
		}
		items = items[count:]
	}
}

// bindRowMatchers returns only matcher state. The terminal callback deliberately
// stays outside this value: storing it in a returned wrapper closure makes the
// complete shard scan state escape even though index iteration is synchronous.
func (s *StorageIndex) bindRowMatchers(tx *TxContext, bounds scanAccess, indexBounds *scanIndexBounds, upperInclusive bool, cols []colGetter, hooks []IndexHook, persistent bool, exactMain *bool) []IndexRowMatcher {
	var matchers []IndexRowMatcher
	if !persistent {
		matchers = s.bindColdRangeMatcher(tx, bounds, indexBounds, upperInclusive, cols)
	}
	for colIdx := 0; colIdx < bounds.len(); colIdx++ {
		analyzer := bounds.boundaryAnalyzer(colIdx)
		if analyzer == nil || analyzer.IsSorted() {
			continue
		}
		var hook IndexHook
		column := bounds.boundaryColumn(colIdx)
		alignedWithIndex := colIdx < len(s.Cols) && s.Cols[colIdx] == column
		if alignedWithIndex && colIdx < len(s.ColMatchers) {
			alignedWithIndex = indexMatcherCompatible(analyzer, s.ColMatchers[colIdx])
		} else if alignedWithIndex {
			alignedWithIndex = analyzer.IsSorted()
		}
		if persistent && alignedWithIndex && colIdx < len(hooks) {
			hook = hooks[colIdx]
		}
		if hook == nil {
			var reader ColumnReader
			if alignedWithIndex && colIdx < len(cols) {
				reader = cols[colIdx].raw
			} else if _, mapFn := bounds.boundaryMap(colIdx); !isScanPseudoColName(column) && mapFn.IsNil() {
				reader = newCachedColumnReaderTx(s.t.getColumnStorageRLocked(column, s.columnInput), tx, true, ReadCompressed, nil, bounds.columnInput)
			}
			hook = analyzer.Deploy(IndexDeployContext{
				MainCount: s.t.main_count,
				Column:    reader,
				shard:     s.t,
			}, false)
		}
		if hook == nil {
			continue
		}
		matcher := hook.Bind(bounds.boundValue(colIdx, false))
		if matcher != nil {
			matchers = append(matchers, matcher)
		}
	}
	// Candidate matchers never replace the original predicate. This is
	// required for approximate indexes such as n-grams and harmless for exact
	// matchers such as RecSet membership.
	if len(matchers) > 0 && exactMain != nil {
		*exactMain = false
	}
	return matchers
}

// Keep the capturing cold-index range matcher out of bindRowMatchers. If it is
// inlined into that function, Go makes the access view escape even for the hot
// persistent-index branch where the closure is never constructed.
//
//go:noinline
func (s *StorageIndex) bindColdRangeMatcher(tx *TxContext, bounds scanAccess, indexBounds *scanIndexBounds, upperInclusive bool, cols []colGetter) []IndexRowMatcher {
	cmpCols := s.queryIndexPrefixLen(bounds, indexBounds)
	if cmpCols == 0 {
		return nil
	}
	_, lastSorted, sortedMask, unboundedMask := s.boundKernel(bounds, cmpCols)
	// This chosen cold-index path compares a main-generation extent. Prepare
	// its actual comparison columns once; projection-only columns remain lazy.
	// iterate owns these readers until the synchronous matcher has finished.
	for col := 0; col < cmpCols; col++ {
		if s.columnIsSorted(col) && cols[col].source != nil {
			reader := newCachedColumnReaderTx(cols[col].source, tx, true, ReadDecoded, s.t.t, bounds.columnInput)
			ReleaseColumnReader(cols[col].raw)
			cols[col].raw = reader
		}
	}
	lowerInclusive, _ := effectiveBoundaryInclusiveness(bounds, indexBounds)
	return []IndexRowMatcher{func(ids []uint32) []uint32 {
		out := 0
		for _, recid := range ids {
			valueAt := func(col int) scm.Scmer {
				if recid < s.t.main_count {
					return cols[col].get(recid)
				}
				return cols[col].deltaValue(recid, s.t.deltaRows()[recid-s.t.main_count].Slice())
			}
			inRange, _ := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, valueAt)
			if inRange && !lowerInclusive {
				if lastSorted >= 0 && !indexBounds.lower(bounds, lastSorted).IsNil() &&
					s.compareAt(lastSorted, valueAt(lastSorted), indexBounds.lower(bounds, lastSorted)) == 0 {
					inRange = false
				}
			}
			if inRange {
				ids[out] = recid
				out++
			}
		}
		return ids[:out]
	}}
}

func emitRowMatchers(matchers []IndexRowMatcher, ids []uint32, callback func([]uint32) bool) bool {
	for _, matcher := range matchers {
		ids = matcher(ids)
		if len(ids) == 0 {
			return true
		}
	}
	return callback(ids)
}

func (s *StorageIndex) estimateHookCandidates(tx *TxContext, bounds scanAccess, sampling *filterSampleInput) (uint32, uint32, bool) {
	var hooks []IndexHook
	if sampling != nil {
		if !sampling.locked || sampling.index != s || sampling.indexState == nil || !sampling.indexState.active {
			panic("filter hook estimate requires its actual prepared index")
		}
		hooks = sampling.indexState.indexHooks
	} else {
		s.mu.Lock()
		state := s.baseState
		if state == nil || !state.active {
			s.mu.Unlock()
			return 0, 0, false
		}
		hooks = append([]IndexHook(nil), state.indexHooks...)
		s.mu.Unlock()
	}

	var candidates uint32
	var universe uint32
	found := false
	for colIdx := 0; colIdx < bounds.len(); colIdx++ {
		analyzer := bounds.boundaryAnalyzer(colIdx)
		if analyzer == nil || analyzer.IsSorted() || colIdx >= len(hooks) {
			continue
		}
		estimator, ok := hooks[colIdx].(IndexCandidateEstimator)
		if !ok {
			continue
		}
		count, hookUniverse, ok := estimator.EstimateCandidates(bounds.boundValue(colIdx, false))
		if !ok {
			continue
		}
		if !found || count < candidates {
			candidates = count
		}
		if hookUniverse > universe {
			universe = hookUniverse
		}
		found = true
	}
	return candidates, universe, found
}

// iterate over index using a caller-provided buffer for batching
func (s *StorageIndex) iterate(tx *TxContext, bounds scanAccess, indexBoundsValue scanIndexBounds, lowerInclusive bool, upperInclusive bool, maxInsertIndex int, buf []uint32, usageWeight float64, forceBuild bool, exactMain *bool, options *indexIterationOptions, candidateSpan *int64, selected func(*StorageIndex, bool), callback func([]uint32) bool, sampling *filterSampleInput) {

	// Build column getters — use RLocked variant because the caller
	// (scan, scan_order, GetRecordidForUnique) already holds s.t.mu.RLock().
	// Re-acquiring RLock via getColumnStorageInput would deadlock when a
	// concurrent writer is waiting for s.t.mu.Lock() (write-preferring RWMutex).
	getterScratch := indexGetterScratchPool.Get().(*indexGetterScratch)
	cols := s.buildGetters(tx, getterScratch.getters[:], bounds.columnInput)
	getterScratch.access = bounds
	getterScratch.indexBounds = indexBoundsValue
	getterScratch.indexBounds.access = &getterScratch.access
	indexBounds := &getterScratch.indexBounds
	defer func() {
		releaseIndexGetters(cols)
		clear(getterScratch.getters[:])
		getterScratch.access = scanAccess{}
		getterScratch.indexBounds = scanIndexBounds{}
		indexGetterScratchPool.Put(getterScratch)
	}()
	var state *storageIndexState
	if sampling != nil {
		sample := sampling
		if !sample.locked || sample.index != s || sample.shard != s.t {
			panic("filter scan requires its actual prepared index")
		}
		state = sample.indexState
	} else {
		currentRevisions := s.computedRevisionsRLocked(tx)
		s.mu.Lock()
		state = s.baseState
		if state != nil && state.active && !sameComputedRevisions(state.computedRevisions, currentRevisions) {
			s.baseState = nil
			state = nil
		}
		s.mu.Unlock()
	}
	stateActive := state != nil && state.active

	// no collation-specific helpers in the current implementation
	recsetPart, hasRecSetBoundary := smallestRecSetBoundary(bounds, s.t)
	// An exact source with no rows in this shard is terminal. In particular,
	// do not build either the forward or inverse index merely to prove that an
	// empty RecSet produces no candidates.
	if hasRecSetBoundary && (recsetPart == nil || recsetPart.count == 0) {
		if selected != nil {
			selected(s, options != nil)
		}
		return
	}
	indexSpanRows := int64(s.t.main_count) + int64(maxInsertIndex)
	preferRecSet := false
	if hasRecSetBoundary {
		rows := int64(0)
		if recsetPart != nil {
			rows = recsetPart.count
		}
		if options != nil {
			preferRecSet = orderedRecSetDominates(rows, int64(recsetPart.universe), indexSpanRows, options.orderedLimit)
			if preferRecSet && !stateActive && !forceBuild {
				// Credit the selected sort relative to the competing ordered
				// walk. LIMIT can stop that walk well before the shard ends.
				// Dominance already proves the expected walk is positive.
				walk := orderedIndexExpectedRows(rows, int64(recsetPart.universe), indexSpanRows, options.orderedLimit)
				usageWeight = min(usageWeight, float64(orderedRecSetSwitchRows(rows))/float64(walk))
			}
		} else {
			preferRecSet = unorderedRecSetDominates(rows, indexSpanRows)
		}
	}

	// An unordered exact RecSet already is the cheapest possible candidate
	// iterator when it is smaller than the base-index span. Building a forward
	// index cannot provide order or reduce the candidate count; in particular,
	// repeated batch-local scan_recset calls must not eventually build a
	// synthetic $recset_contains index merely because their savings score grew.
	// Ordered scans remain below this dominance rule because their measured
	// base-walk versus inverse-position crossover is a real runtime choice.
	if preferRecSet && options == nil {
		if selected != nil {
			selected(s, false)
		}
		s.iterateRecSetFirst(tx, nil, recsetPart, bounds, indexBounds,
			upperInclusive, 0, int(s.t.main_count), maxInsertIndex, buf, cols, false, false, false, exactMain, callback)
		return
	}
	savingsThreshold := 2.0 // building an index costs 1x the time as traversing the list
	savings := s.addSavings(usageWeight)
	if !stateActive {
		// index is not built yet
		if savings < savingsThreshold && !forceBuild {
			if preferRecSet {
				if selected != nil {
					selected(s, options != nil)
				}
				s.iterateRecSetFirst(tx, nil, recsetPart, bounds, indexBounds,
					upperInclusive, 0, int(s.t.main_count), maxInsertIndex, buf, cols, false, options != nil, false, exactMain, callback)
				return
			}
			// iterate over all items because we don't want to store the index
			if selected != nil {
				selected(s, false)
			}
			matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, nil, false, exactMain)
			if !s.projectPrefixCandidates(tx, bounds, buf, callback) {
				s.fullScan(maxInsertIndex, buf, matchers, callback)
			}
			return
		} else {
			// Rebuild index without blocking on index mutex contention.
			// Under heavy parallel UPDATE load, waiting here can stall requests.
			// Falling back to a single full scan keeps progress while another
			// goroutine builds or updates this index.
			if !s.mu.TryLock() {
				if selected != nil {
					selected(s, false)
				}
				matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, nil, false, exactMain)
				if !s.projectPrefixCandidates(tx, bounds, buf, callback) {
					s.fullScan(maxInsertIndex, buf, matchers, callback)
				}
				return
			}
			if s.baseState != nil && s.baseState.active {
				// someone has built it in the meantime
				s.mu.Unlock()
				goto start_scan
			}
			func() {
				// Error propagation must not strand the shared index mutex:
				// every later scan snapshots state under this same lock.
				defer s.mu.Unlock()
				s.buildIndex(cols, tx, bounds.columnInput)
			}()
			// register with CacheManager
			s.registerCurrentGeneration(true)
		}
	}
start_scan:

	// The shard read lock protects stored keys and delta rows. Eviction
	// detaches the state without changing a retained generation. Only a
	// cold lookup or computed inputs require another state acquisition.
	if sampling == nil && (!stateActive || len(state.computedRevisions) != 0) {
		if !s.mu.TryLock() {
			if selected != nil {
				selected(s, false)
			}
			matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, nil, false, exactMain)
			if !s.projectPrefixCandidates(tx, bounds, buf, callback) {
				s.fullScan(maxInsertIndex, buf, matchers, callback)
			}
			return
		}
		state = s.baseState
		if state == nil || !state.active {
			// Index was evicted between our initial check and here.
			s.mu.Unlock()
			if selected != nil {
				selected(s, false)
			}
			matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, nil, false, exactMain)
			if !s.projectPrefixCandidates(tx, bounds, buf, callback) {
				s.fullScan(maxInsertIndex, buf, matchers, callback)
			}
			return
		}
		s.mu.Unlock()
	}
	isNative := s.Native

	if bounds.runtime != nil && bounds.runtime.prefixMerge != nil {
		if len(s.Cols) == 0 || s.Cols[0] != bounds.runtime.prefixMerge.column ||
			!indexCoversBoundaryOrder(s, true, bounds, indexBounds.len()) {
			if selected != nil {
				selected(s, false)
			}
			matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, nil, false, exactMain)
			if !s.projectPrefixCandidates(tx, bounds, buf, callback) {
				s.fullScan(maxInsertIndex, buf, matchers, callback)
			}
			return
		}
		if selected != nil {
			selected(s, true)
		}
		s.iteratePrefixMerge(state.precomputedDelta, bounds.runtime.prefixMerge, cols, state.mainIndexes, state.deltaBtree, isNative, maxInsertIndex, buf, callback)
		return
	}
	if selected != nil {
		selected(s, true)
	}
	// Start an ordered LIMIT with only its requested window. A residual predicate
	// may reject it, but that is a reason to refill, not to fetch a full batch of
	// expensive text columns before the consumer gets its first chance to brake.
	// If the window is insufficient, geometrically grow to the ordinary batch
	// size. The backing buffer is unchanged: no allocation or row materialization
	// is added, and sparse/no-hit predicates regain bulk throughput quickly.
	cmpCols := s.queryIndexPrefixLen(bounds, indexBounds)
	firstSorted, lastSorted, sortedMask, unboundedMask := s.boundKernel(bounds, cmpCols)
	maxBatchSize := len(buf)
	if options != nil && options.orderedLimit > 0 &&
		options.orderedLimit < len(buf) && indexCoversBoundaryOrder(s, true, bounds, cmpCols) {
		buf = buf[:options.orderedLimit]
	}

	// record-ID lookup: identity when data is physically sorted (Native), index dereference otherwise
	getRecid := func(idx int) uint32 {
		return uint32(int64(state.mainIndexes.GetValueUInt(uint32(idx))) + state.mainIndexes.offset)
	}
	if isNative {
		getRecid = func(idx int) uint32 { return uint32(idx) }
	}

	// Bisect only over the query prefix physically represented by this index.
	// Invocation-only hooks remain in bounds for bindRowMatchers below, but do
	// not occupy a key position in a reusable longer index.

	// Find the leading physical sort key. Non-sorted matchers such as LIKE are
	// deliberately present in the logical boundary list but do not participate
	// in buildIndex ordering and must never be used for binary search.
	// Use last-hit hint to narrow binary search range (helps sorted outer loops).
	// The hint is advisory: if stale or from a concurrent goroutine, we safely
	// fall through to an unnarrowed search. No correctness dependency on the hint.
	// LIKE columns cannot participate in binary search (pattern doesn't map to sort order).
	searchLo := 0
	searchN := int(s.t.main_count)
	if hint := int(s.lastHit.Load()); hint > 0 && hint < searchN && firstSorted >= 0 && scanAccessBoundaryHasLowerBound(bounds, firstSorted) {
		hintVal := cols[firstSorted].get(getRecid(hint))
		if !hintVal.IsNil() {
			if s.lessAt(firstSorted, hintVal, indexBounds.lower(bounds, firstSorted)) {
				searchLo = hint
				searchN -= hint
			} else if s.lessAt(firstSorted, indexBounds.lower(bounds, firstSorted), hintVal) {
				searchN = hint + 1
			}
		}
	}
	mainIdx := 0
	if firstSorted >= 0 && scanAccessBoundaryHasLowerBound(bounds, firstSorted) {
		if s.usesNaturalAscendingOrder(firstSorted) && !indexBounds.lower(bounds, firstSorted).IsNil() {
			less := scm.Less
			if firstSorted < len(s.ColOrder) && s.ColOrder[firstSorted] != nil {
				less = s.ColOrder[firstSorted]
			}
			var interpMin, interpMax scm.Scmer
			if len(state.minVals) > firstSorted {
				interpMin = state.minVals[firstSorted]
				interpMax = state.maxVals[firstSorted]
			}
			mainIdx = interpolationSearch(searchLo, searchN, indexBounds.lower(bounds, firstSorted), interpMin, interpMax,
				func(idx int) scm.Scmer {
					return cols[firstSorted].get(getRecid(idx))
				}, less)
		} else {
			mainIdx = searchLo + sort.Search(searchN, func(idx int) bool {
				value := cols[firstSorted].get(getRecid(searchLo + idx))
				return !s.lessAt(firstSorted, value, indexBounds.lower(bounds, firstSorted))
			})
		}
	}
	s.lastHit.Store(uint32(mainIdx))
	// skip past equal values when lower bound is exclusive (col > 5)
	// LIKE columns don't have lower/upper semantics, so skip this optimization.
	if !lowerInclusive && lastSorted >= 0 && scanAccessBoundaryHasLowerBound(bounds, lastSorted) {
		for uint32(mainIdx) < s.t.main_count {
			recid := getRecid(mainIdx)
			if s.compareAt(lastSorted, cols[lastSorted].get(recid), indexBounds.lower(bounds, lastSorted)) != 0 {
				break
			}
			mainIdx++
		}
	}

	// Resolve the effective main-index min/max interval before choosing the
	// RecSet traversal kernel. A narrow equality/range prefix can make an index
	// membership walk cheaper even when the RecSet is small relative to the
	// whole table; whole-table density is therefore the wrong crossover input.
	mainEnd := int(s.t.main_count)
	// An unbounded trailing ORDER BY key does not remove the upper end of
	// an earlier equality prefix. Resolve that end before treating the main
	// interval as exact or using its size to choose a RecSet traversal.
	hasUpperBound := lastSorted >= 0 && scanAccessBoundaryHasUpperBound(bounds, lastSorted)
	for i := 0; i < lastSorted && !hasUpperBound; i++ {
		if s.columnIsSorted(i) {
			hasUpperBound = scanAccessBoundaryIsPoint(bounds, i) ||
				!bounds.boundValue(i, false).IsNil() || !bounds.boundValue(i, true).IsNil()
		}
	}
	lowerFloor := mainIdx
	if hasUpperBound && mainIdx < mainEnd {
		beyondUpper := func(offset int) bool {
			recid := getRecid(mainIdx + offset)
			inRange, beyond := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, func(col int) scm.Scmer {
				return cols[col].get(recid)
			})
			// Every comparison also evaluates the exact lower seek predicate
			// below. Reuse its negative answers only for that same seek.
			if !inRange && !beyond {
				lowerFloor = mainIdx + offset + 1
			}
			return beyond
		}
		// A single point seek already starts at the lower bound. If its
		// successor is beyond the key, only the first row can match. Still
		// compare that row to distinguish an absent key from a singleton.
		if firstSorted == lastSorted && mainEnd-mainIdx > 1 && scanAccessBoundaryIsPoint(bounds, firstSorted) && beyondUpper(1) {
			mainEnd = mainIdx + 1
		}
		mainEnd = mainIdx + sort.Search(mainEnd-mainIdx, beyondUpper)
	}
	// Complete a multi-column equality or native ascending range seek before
	// entering the row loop. The range seek excludes its leading NULL run.
	// Trailing unbounded ordering keys do not constrain a point interval; a
	// finite range completion requires that range to be the final sorted key.
	completePointPrefix := firstSorted >= 0
	completeRangePrefix := false
	pointKeys := 0
	trailingOrder := false
	hasStrictRange := false
	for i := 0; i < cmpCols; i++ {
		if bounds.boundaryStrictComparison(i) &&
			(scanAccessBoundaryHasLowerBound(bounds, i) || scanAccessBoundaryHasUpperBound(bounds, i)) {
			hasStrictRange = true
			break
		}
	}
	for i := 0; i < cmpCols && completePointPrefix; i++ {
		if !s.columnIsSorted(i) {
			continue
		}
		if i < 64 && unboundedMask&(uint64(1)<<i) != 0 {
			trailingOrder = true
			continue
		}
		if trailingOrder || !scanAccessBoundaryIsPoint(bounds, i) ||
			(bounds.boundValue(i, false).IsNil() && !scanAccessBoundaryIsNullPoint(bounds, i)) {
			// Under the native ascending relation, NULL is a leading run
			// within the current equality prefix. Seek past it once, using
			// the same tuple predicate as the ordinary row iterator. Custom
			// order relations keep their existing per-row boundary checks.
			completeRangePrefix = !trailingOrder && i == lastSorted &&
				bounds.boundaryStrictComparison(i) &&
				s.usesNaturalAscendingOrder(i) &&
				(scanAccessBoundaryHasLowerBound(bounds, i) || scanAccessBoundaryHasUpperBound(bounds, i))
			completePointPrefix = false
			break
		}
		pointKeys++
	}
	completePointPrefix = completePointPrefix && pointKeys > 1
	// A single native range with a non-NULL lower endpoint was already
	// completed by interpolation/exclusive-bound handling above. Complete
	// only a composite range or the upper-only range's NULL prefix here.
	if completePointPrefix || completeRangePrefix &&
		(firstSorted != lastSorted || !scanAccessBoundaryHasLowerBound(bounds, firstSorted)) {
		mainIdx = lowerFloor + sort.Search(mainEnd-lowerFloor, func(offset int) bool {
			recid := getRecid(lowerFloor + offset)
			inRange, beyond := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, func(col int) scm.Scmer {
				return cols[col].get(recid)
			})
			return inRange || beyond
		})
	}
	// Interval-only readers may omit per-row NULL checks only after the
	// finite range's NULL prefix was excluded by the native seek above.
	rangeNullsExcluded := !hasStrictRange || completeRangePrefix
	// Exact unordered candidate hooks may jump between index positions in the
	// caller's original value order. Sorted scans keep their ordinary merge.
	if options == nil && !hasRecSetBoundary {
		for i, hook := range state.indexHooks {
			source, ok := hook.(IndexCandidateSource)
			if !ok || i >= bounds.len() || i >= len(cols) ||
				!indexMatcherCompatible(bounds.boundaryAnalyzer(i), s.ColMatchers[i]) {
				continue
			}
			iterator := source.BindCandidates(bounds.boundValue(i, false), cols[i].raw, mainEnd-mainIdx)
			if iterator == nil {
				continue
			}
			if exactMain != nil {
				*exactMain = false
			}
			// Probes bypass the ordinary interval iterator, so apply its complete
			// bounds as well as every independent candidate hook to each batch.
			matchers := s.bindColdRangeMatcher(tx, bounds, indexBounds, upperInclusive, cols)
			matchers = append(matchers, s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, state.indexHooks, true, exactMain)...)
			if candidateSpan != nil {
				*candidateSpan = 0
			}
			emit := func(ids []uint32) bool {
				if candidateSpan != nil {
					*candidateSpan += int64(len(ids))
				}
				return emitRowMatchers(matchers, ids, callback)
			}
			for {
				count := iterator(buf)
				if count == 0 {
					break
				}
				if !emit(buf[:count]) {
					return
				}
			}
			// Main index permutations exclude inserts; residual SQL/visibility
			// checks handle the delta tail exactly as in the ordinary scan.
			for start := 0; start < maxInsertIndex; {
				count := min(len(buf), maxInsertIndex-start)
				for j := 0; j < count; j++ {
					buf[j] = s.t.main_count + uint32(start+j)
				}
				if !emit(buf[:count]) {
					return
				}
				start += count
			}
			return
		}
	}
	mainStart := mainIdx
	indexSpanRows = int64(mainEnd-mainStart) + int64(maxInsertIndex)
	if candidateSpan != nil {
		*candidateSpan = indexSpanRows
	}
	if hasRecSetBoundary {
		rows := int64(0)
		if recsetPart != nil {
			rows = recsetPart.count
		}
		if options != nil {
			preferRecSet = orderedRecSetDominates(rows, int64(recsetPart.universe), indexSpanRows, options.orderedLimit)
		} else {
			preferRecSet = unorderedRecSetDominates(rows, indexSpanRows)
		}
	}
	runRecSetKernel := func(start, end int, target func([]uint32) bool) {
		// Queue the inverse charge before a replacement can register its
		// absolute size. If saturated, remeasure the current owner outside
		// this section rather than applying a stale delta after the swap.
		remeasure := false
		s.mu.Lock()
		if options != nil {
			if added := s.buildMainIndexPositionsLocked(state); added > 0 && GlobalCache.opChan != nil && !GlobalCache.stopped.Load() {
				select {
				case GlobalCache.opChan <- cacheOp{updatePtr: s, updateDelta: int64(added)}:
				default:
					remeasure = true
				}
			}
		}
		s.mu.Unlock()
		if remeasure {
			s.registerCurrentGeneration(true)
		}
		s.iterateRecSetFirst(tx, state, recsetPart, bounds, indexBounds,
			upperInclusive, start, end, maxInsertIndex, buf, cols, true, options != nil, rangeNullsExcluded, exactMain, target)
	}
	if preferRecSet {
		runRecSetKernel(mainIdx, mainEnd, callback)
		return
	}

	rawCallback := callback
	matchers := s.bindRowMatchers(tx, bounds, indexBounds, upperInclusive, cols, state.indexHooks, true, exactMain)
	// For one constrained sorted key, the two binary searches define the exact
	// main-row interval. Non-sorted access hooks still run in emitRowMatchers.
	// Complete non-NULL equality prefixes now have the same exact interval.
	// Other composite shapes retain their per-row boundary checks.
	mainRangeCovered := completePointPrefix || completeRangePrefix
	if firstSorted >= 0 && lastSorted < 64 {
		constrainedSorted := sortedMask &^ unboundedMask
		mainRangeCovered = mainRangeCovered || constrainedSorted == uint64(1)<<firstSorted
	}
	// boundKernel visits every column, even beyond the mask width. Without
	// a constrained sorted key, rowWithinBounds skips every column. Keep
	// block skips, row matchers and the scan's residual predicate intact.
	mainRangeCovered = lastSorted < 0 || (mainRangeCovered && rangeNullsExcluded)
	adaptiveSwitchRows := int64(0)
	if options != nil && hasRecSetBoundary && maxInsertIndex == 0 {
		adaptiveSwitchRows = orderedRecSetSwitchRows(recsetPart.count)
		if adaptiveSwitchRows >= indexSpanRows {
			adaptiveSwitchRows = 0
		}
	}

	nextMain := func() (uint32, bool) {
		for {
			if mainIdx >= mainEnd {
				return 0, false
			}
			recid := getRecid(mainIdx)
			mainIdx++
			if mainRangeCovered {
				return recid, true
			}
			inRange, beyond := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, func(i int) scm.Scmer {
				return cols[i].get(recid)
			})
			if inRange {
				return recid, true
			}
			if beyond {
				return 0, false
			}
		}
	}

	// Streaming merge of main (via nextMain) and delta (via deltaBtree).
	// Both iterators produce items in index-column order; the merge
	// interleaves them to maintain global sort order without intermediate
	// materialization of delta items.
	//
	// NOTE on deletions: deleted rows are NOT filtered here. The deltaBtree
	// intentionally retains items whose underlying row has been marked as
	// deleted (t.deletions). Filtering happens in the scan layer (scan.go,
	// scan_order.go) which checks t.deletions and the transaction visibility
	// overlay. This is by design: a DELETE may be rolled back by a concurrent
	// transaction, so the index must keep all rows and let the scan layer
	// decide visibility per-transaction.
	bufN := 0
	stopped := false
	emit := func(id uint32) {
		buf[bufN] = id
		bufN++
		if bufN == len(buf) {
			if !emitRowMatchers(matchers, buf[:bufN], callback) {
				stopped = true
			} else if len(buf) < maxBatchSize && !options.boundaryCoveredLimit {
				// Only a continuing consumer asks for more. Do not equate a short
				// physical batch with SQL LIMIT satisfaction or discard rejected rows.
				buf = buf[:min(maxBatchSize, len(buf)*2)]
			}
			bufN = 0
		}
	}

	mainRecid, mainOk := nextMain()

	if maxInsertIndex > 0 && state.deltaBtree != nil {
		// iterFn handles each delta item in btree order.
		iterFn := func(p indexPair) bool {
			if stopped {
				return false
			}
			if p.itemid < 0 {
				return true
			}
			recid := uint32(p.itemid)
			if recid < s.t.main_count || p.itemid-int(s.t.main_count) >= maxInsertIndex {
				return true
			}
			inRange, beyond := s.rowWithinBounds(bounds, indexBounds, cmpCols, lastSorted, sortedMask, unboundedMask, lowerInclusive, upperInclusive, func(i int) scm.Scmer {
				if state.precomputedDelta {
					return p.data[i]
				}
				return s.getDeltaValue(state, p.data, s.Cols[i], p.itemid)
			})
			if !inRange {
				return !beyond
			}
			// drain main items that sort before this delta item
			for mainOk && !stopped {
				cmp := s.compareMainAndDelta(state, mainRecid, cols, p)
				if cmp > 0 {
					break // delta item comes first
				}
				emit(mainRecid)
				mainRecid, mainOk = nextMain()
			}
			// emit this delta item
			if !stopped {
				emit(uint32(p.itemid))
			}
			return !beyond && !stopped
		}

		// Seek the usable leading bounds even when a later bound is open or
		// cannot participate in sort order. The reference comparator treats the
		// omitted suffix as unbounded; rowWithinBounds still checks all bounds.
		seekCols := 0
		for seekCols < cmpCols {
			i := seekCols
			if !scanAccessBoundaryHasLowerBound(bounds, i) || (!state.precomputedDelta && len(s.ColMapFn) > i && !s.ColMapFn[i].IsNil()) || (bounds.len() > i && !bounds.boundaryAnalyzer(i).IsSorted()) {
				break
			}
			seekCols++
		}
		if seekCols == 0 {
			state.deltaBtree.Ascend(iterFn)
		} else {
			// Reference pairs are marked with itemid -1 and interpreted in
			// index-column order by the comparator, so lower is directly
			// seekable without a per-probe reordered copy.
			if bounds.exactAdjacent && seekCols == 1 {
				probe := s.prepareCollationKeys(state, indexPair{itemid: -1, data: bounds.values[:1]})
				state.deltaBtree.AscendGreaterOrEqual(probe, iterFn)
			} else {
				getterScratch.indexBounds.compareCols = seekCols
				probe := s.prepareCollationKeys(state, indexPair{itemid: -1, reference: &getterScratch.indexBounds})
				state.deltaBtree.AscendGreaterOrEqual(probe, iterFn)
			}
		}
	}

	// drain remaining main items
	for mainOk && !stopped {
		emit(mainRecid)
		mainRecid, mainOk = nextMain()
		if adaptiveSwitchRows > 0 && int64(mainIdx-mainStart) >= adaptiveSwitchRows {
			// Flush the already ordered prefix first. A false callback means the
			// residual filter has filled LIMIT and no switch is necessary. A true
			// callback proves that its real acceptance rate was lower than the
			// optimistic LIMIT-only estimate, so continue from the next un-emitted
			// index position through the inverse RecSet kernel.
			if bufN > 0 {
				if !emitRowMatchers(matchers, buf[:bufN], callback) {
					stopped = true
				}
				bufN = 0
			}
			if !stopped {
				remainingStart := mainIdx
				if mainOk {
					remainingStart-- // nextMain has prefetched this position
				}
				runRecSetKernel(remainingStart, mainEnd, rawCallback)
			}
			return
		}
	}
	if bufN > 0 && !stopped {
		emitRowMatchers(matchers, buf[:bufN], callback)
	}
}

// indexCleanup is called by the CacheManager when evicting an index.
// Returns false if the index lock cannot be acquired (non-blocking).
func indexCleanup(ptr any, freedByType *[numEvictableTypes]int64) bool {
	idx := ptr.(*StorageIndex)
	return idx.evict(evictFull, 0, freedByType).success
}

func indexLastUsed(ptr any) time.Time {
	// use the parent shard's lastAccessed as proxy
	return time.Unix(0, int64(atomic.LoadUint64(&ptr.(*StorageIndex).t.lastAccessed)))
}

func indexGetScore(ptr any) float64 {
	return ptr.(*StorageIndex).loadSavings()
}
