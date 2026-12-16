/*
Copyright (C) 2024-2026  Carl-Philip Hänsch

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

import "sync"
import "time"
import "reflect"
import "strings"
import "strconv"
import "runtime/debug"
import "sync/atomic"
import "github.com/launix-de/memcp/scm"

func requireStatelessComputedCallback(label string, callback scm.Scmer) {
	if callback.IsNil() {
		return
	}
	if hasImplicitComputeContext(callback) {
		panic(label + " must not read tx or session implicitly; pass query values as explicit callback parameters")
	}
}

// A prepared decoded representation must remain the actual scan input. The
// direct storage emitter is only interchangeable when preparation owns no lease.
func columnReaderRequiresBinding(col ColumnStorage, reader ColumnReader) bool {
	if _, computed := col.(*StorageComputeProxy); computed {
		return true
	}
	_, leased := reader.(interface{ release() })
	return leased
}

// Dense comparisons of short values amortize one dictionary decode. Point,
// membership and bigram-pruned probes keep optional cache reuse; report-sized
// values never trigger eager full decoding from this filter preparation rule.
func filterColumnReadHints(col ColumnStorage, access scanAccess, name string, rows uint32) ColumnReadHints {
	return ReadCompressed
}

// Projection-only decoding is considered only after the consumed row domain
// is known. Short keys justify a decoded cache when repeated block work exceeds
// its logical payload. A consumed point may admit a short-key dictionary up to
// 1 MiB; larger dictionaries require an already-selected batch.
func projectionColumnReadHints(col ColumnStorage, rows int, tx *TxContext) ColumnReadHints {
	return ReadCompressed
}

// newCachedColumnReaderTx returns a per-goroutine ColumnReader for the given
// storage and tx context. alreadyLocked records an existing read or write lock
// on the owning shard; recursive computed inputs must not acquire it again.
//
// StorageEnum prepares a sequential cursor. StorageString resolves dictionary
// hints and statement-owned decoded leases here, outside row loops.
// Do not strip runtime overlays here: generic scan/read paths must still see
// user-visible values (for example OverlayBlob must dereference its hash marker
// back to the persisted blob payload after restart).
func newCachedColumnReaderTx(col ColumnStorage, tx *TxContext, alreadyLocked bool, hints ColumnReadHints, source *table, columnInput nativeTableInput) ColumnReader {
	operatorOwned := hints&readOperatorOwned != 0
	hints &^= readOperatorOwned
	if provider, ok := col.(TxColumnReaderProvider); ok {
		if operatorOwned {
			hints |= readOperatorOwned
		}
		return provider.GetCachedReaderTx(tx, alreadyLocked, hints, columnInput)
	}
	// Without a statement owner, automatic reads retain no shared decoded
	// dictionary. Explicit ReadDecoded consumers own and release their reader.
	if !operatorOwned && hints == ReadAuto && (tx == nil || !tx.queryActive.Load()) {
		hints = ReadCompressed
	}
	reader := col.GetCachedReader(hints)
	// Compressed readers never retain a shared decoded generation. Inner
	// encodings may own an immutable private workspace; GC carries its values,
	// so a row-bound point caller must not append a statement release per probe.
	if leased, ok := reader.(interface{ release() }); ok && !operatorOwned && hints != ReadCompressed && tx != nil && tx.queryActive.Load() {
		if !tx.retainQueryReader(leased.release, source) {
			leased.release()
			return col.GetCachedReader(ReadCompressed)
		}
	}
	return reader
}

func (t *table) computeColumnDDLLocked(tx *TxContext, name string, inputCols []string, computor scm.Scmer, filterCols []string, filter scm.Scmer, dependencies []string) {
	t.requireCatalogDataVisibility(tx)
	requireStatelessComputedCallback("computed-column function", computor)
	requireStatelessComputedCallback("computed-column preparation filter", filter)
	// Ordinary computed-column DDL installs one complete logical column.
	// filter/filterCols only select the initial prewarm batch for values the caller
	// expects to read; they never restrict the column's domain. Rows outside that
	// batch stay lazy and StorageComputeProxy.GetValue materializes them
	// individually on demand. Ordered reduction columns use dependency-aware
	// preparation and repair instead.
	t.schema.schemalock.Lock()
	metadataLocked := true
	ddlLocked := true
	defer func() {
		if metadataLocked {
			t.schema.schemalock.Unlock()
		}
		// The caller owns ddlMu and must always receive it back, including when a
		// shard computor panics while the materialization window is unlocked.
		if !ddlLocked {
			t.ddlMu.Lock()
		}
	}()
	if dependency := t.checkColumnDependency(name); dependency != nil {
		panic("column declaration is required by check constraint " + dependency.Id + ": " + name)
	}
	for i, c := range t.Columns {
		if c.Name == name {
			// Software contract:
			// The compute cache behind a canonical temp column is persistent and
			// reusable. Repeated createcolumn calls for the same logical column must
			// preserve that cache and only repair/install missing metadata or dirty
			// values. A valid cache is a lookup path, not a suggestion to recompute.
			//
			// Important split of responsibilities:
			// - table-level metadata/trigger work only when the canonical column
			//   signature changes
			// - shard-level ComputeColumn still runs afterwards so dirty proxies can
			//   repair themselves even on the DDL no-op path
			metadataChanged := !computeColumnSignatureEqual(c, inputCols, computor) || !slicesEqual(c.ComputorDependencies, dependencies)
			// Compiled callbacks are process-local. Rebinding an equivalent temp
			// recipe must not propose the whole table to the catalog on every
			// query. Persist actual input/dependency changes and changed source
			// edges; retain ordinary DDL's publication contract.
			declarationChanged := metadataChanged && (!c.IsTemp || c.Computor.IsNil() ||
				!slicesEqual(c.ComputorInputCols, inputCols) || !slicesEqual(c.ComputorDependencies, dependencies) ||
				!reflect.DeepEqual(extractScanJoinInfo(c.Computor), extractScanJoinInfo(computor)))
			if metadataChanged {
				t.Columns[i].Computor = computor // set formula so delta storages and rebuild algo know how to recompute
				t.Columns[i].ComputorInputCols = inputCols
				t.Columns[i].ComputorDependencies = append([]string(nil), dependencies...)
				t.publishReadProgramSnapshot()
				refs := extractScanJoinInfo(computor)
				for i := 0; i+1 < len(dependencies); i += 2 {
					refs = append(refs, scanJoinInfo{schema: dependencies[i], table: dependencies[i+1], unknownReads: true})
				}
				t.registerComputeTriggersWithRefs(name, computor, refs, computeSources{})
			}
			t.schema.schemalock.Unlock()
			metadataLocked = false
			// Computors may lazily prepare another physical column on this table.
			// Keep metadata publication serialized, but do not hold the table DDL
			// mutex while executing arbitrary computors and waiting for shard jobs:
			// a nested createcolumn would otherwise wait for its own parent forever.
			t.ddlMu.Unlock()
			ddlLocked = false
			shardlist := t.ActiveShards()
			compute := func(s *storageShard) (err error) {
				defer func() {
					if r := recover(); r != nil {
						err = scanError{r, string(debug.Stack())}
					}
				}()
				s.ComputeColumn(tx, name, inputCols, computor, filterCols, filter)
				return nil
			}
			var failure error
			if len(shardlist) == 1 {
				// A canonical cache lookup commonly has one already prepared
				// shard. It needs no worker handoff or completion channel.
				failure = compute(shardlist[0])
			} else if len(shardlist) > 1 {
				done := make(chan error, 6)
				for _, s := range shardlist {
					go func(s *storageShard) { done <- compute(s) }(s)
				}
				// Join every started materialization, including after failures:
				// callbacks and completion sends must not outlive their owner.
				for range shardlist {
					if err := <-done; err != nil && failure == nil {
						failure = err
					}
				}
			}
			if failure != nil {
				panic(failure)
			}
			// update CacheManager size for temp columns
			if c.IsTemp {
				t.updateTempColumnMemory(c, shardlist)
			}
			if declarationChanged {
				t.ddlMu.Lock()
				ddlLocked = true
				t.schema.schemalock.Lock()
				metadataLocked = true
				mode := t.schemaSaveMode()
				if c.IsTemp {
					mode = schemaSaveBuffered
				}
				// A stored user declaration belongs to the same original schema
				// decision that created its column. Reconstructible query/cache
				// programs retain their independent existing publication lifetime.
				var declarationTx *TxContext
				if !c.IsTemp && !c.RuntimeOnly && !t.RuntimeOnly && !t.isEphemeralQueryTable() {
					declarationTx = tx
				}
				t.finishSchemaMutationLocked(declarationTx, mode, !c.RuntimeOnly)
				metadataLocked = false
			}
			if !ddlLocked {
				t.ddlMu.Lock()
				ddlLocked = true
			}
			return
		}
	}
	panic("column " + t.Name + "." + name + " does not exist")
}

// Publish changed portions in shard mutation order. An absolute table sum
// published after unlocking all shards could resurrect bytes already evicted
// in the meantime. Unchanged cached columns do not send a manager operation.
func (t *table) updateTempColumnMemory(col *column, shards []*storageShard) {
	for _, shard := range shards {
		if shard == nil {
			continue
		}
		shard.mu.Lock()
		storage := shard.columns[col.Name]
		var part int64
		if storage != nil {
			part = int64(ownedColumnMemory(storage))
		}
		if shard.tempColumnBytes == nil {
			shard.tempColumnBytes = make(map[*column]int64)
		}
		delta := part - shard.tempColumnBytes[col]
		if delta != 0 {
			col.cachePayloadEmpty.Store(false)
		}
		shard.tempColumnBytes[col] = part
		var ready, done chan struct{}
		if delta != 0 && GlobalCache.opChan != nil && !GlobalCache.stopped.Load() {
			ready, done = make(chan struct{}), make(chan struct{})
			GlobalCache.opChan <- cacheOp{updatePtr: col, updateDelta: delta, ready: ready, done: done}
		}
		shard.mu.Unlock()
		if ready != nil {
			close(ready)
			<-done
		}
	}
}

func (t *table) ComputeColumn(tx *TxContext, name string, inputCols []string, computor scm.Scmer, filterCols []string, filter scm.Scmer) {
	t.ddlMu.Lock()
	defer t.ddlMu.Unlock()
	t.computeColumnDDLLocked(tx, name, inputCols, computor, filterCols, filter, nil)
}

func (s *storageShard) ComputeColumn(tx *TxContext, name string, inputCols []string, computor scm.Scmer, filterCols []string, filter scm.Scmer) {
	// Cache materialization reads native inputs. Reuse ordinary MOSI/RAM
	// admission and retain the acquired payload through all callbacks. Filling
	// a derived cache does not require a data-write permission upgrade.
	access := s.GetRead(tx, false)
	defer access.Release()
	s = access.shard
	// We are going to mutate this shard's columns: mark shard as WRITE (not COLD)
	s.setState(WRITE)

	// Check if proxy already exists (idempotent re-computation).
	//
	// Software contract:
	// - For unfiltered computed columns, createcolumn on an already-valid proxy
	//   must be a no-op.
	// - For filtered createcolumn calls, the planner/runtime still addresses the
	//   same canonical temp column. Reissuing createcolumn may repair the eager
	//   subset for that filter, but it must not silently swap to a different
	//   throwaway computation path.
	s.mu.Lock()
	// Publish the definition before preparing values. Readers may immediately use
	// the proxy: prewarmed rows hit its cache, while every other row is computed
	// pointwise by GetValue and then cached.
	proxy, existing := s.columns[name].(*StorageComputeProxy)
	if !existing {
		proxy = &StorageComputeProxy{
			delta:     make(map[uint32]scm.Scmer),
			computor:  computor,
			inputCols: inputCols,
			shard:     s,
			colName:   name,
			count:     s.main_count,
		}
		s.columns[name] = proxy
	}
	s.mu.Unlock()

	// pre-free memory before allocating the compute result array
	if !existing {
		GlobalCache.CheckPressure(int64(s.main_count) * 16)
	}
	// Definition publication is not completion of the preparation order. A
	// source change may reject a computed batch; retry at this owning boundary
	// until the requested values have been published, or the request fails.
	ss, seq := tx.QuerySessionState()
	for {
		if ss != nil {
			if ctx := ss.QueryContext(seq); ctx != nil && ctx.Err() != nil {
				panic(ctx.Err())
			}
			if ss.IsKilledSeq(seq) {
				panic("query killed")
			}
		}
		proxy.synchronizeVisibilityCache()
		if !proxy.needsUnfilteredPreparation() {
			return // every value is valid, regardless of the requested subset
		}
		if filter.IsNil() {
			proxy.Compress(tx)
		} else if proxy.CompressFiltered(tx, filterCols, filter) {
			return
		}
	}
}

// ComputeOrderedColumn materializes an ordered-reduce computed (ORC) column.
// The column value for each row is produced by a scan_order pass over the table:
// mapReduceFn receives the accumulator, a $set closure, and any mapCols values.
//
// sortCols: ORDER BY column names (partition cols first)
// sortDirs: false=ASC, true=DESC, one per sortCol
// partCount: leading sortCols that are partition keys (0 = unpartitioned)
// mapCols:   additional input columns passed to mapReduceFn (beyond accumulator and $set)
// mapReduceFn: (lambda (acc $set mapCols...) ...) — calls ($set newVal), returns new acc
// reduceInit: initial accumulator value
func (t *table) computeOrderedColumnDDLLocked(name string, sortCols []string, sortDirs []bool, partCount int, filterCols []string, filterFn scm.Scmer, mapCols []string, mapReduceFn scm.Scmer, reduceInit scm.Scmer) {
	t.requireCatalogDataVisibility(nil)
	requireStatelessComputedCallback("ordered computed-column filter", filterFn)
	requireStatelessComputedCallback("ordered computed-column reducer", mapReduceFn)
	found := false
	paramsChanged := false
	isTemp := false
	runtimeOnly := false
	t.schema.schemalock.Lock()
	if dependency := t.checkColumnDependency(name); dependency != nil {
		t.schema.schemalock.Unlock()
		panic("column declaration is required by check constraint " + dependency.Id + ": " + name)
	}
	for i, c := range t.Columns {
		if c.Name == name {
			// Detect parameter changes (different OVER clause on same column).
			paramsChanged = !slicesEqual(c.OrcSortCols, sortCols) ||
				!boolSlicesEqual(c.OrcSortDirs, sortDirs) ||
				c.OrcPartitionCount != partCount ||
				!slicesEqual(c.OrcFilterCols, filterCols) ||
				!slicesEqual(c.OrcMapCols, mapCols)
			t.Columns[i].OrcSortCols = sortCols
			t.Columns[i].OrcSortDirs = sortDirs
			t.Columns[i].OrcPartitionCount = partCount
			t.Columns[i].OrcFilterCols = filterCols
			t.Columns[i].OrcFilterFn = filterFn
			t.Columns[i].OrcMapCols = mapCols
			t.Columns[i].OrcMapReduceFn = mapReduceFn
			t.Columns[i].OrcReduceInit = reduceInit
			t.publishReadProgramSnapshot()
			isTemp = c.IsTemp
			runtimeOnly = c.RuntimeOnly
			found = true
			break
		}
	}
	if !found {
		t.schema.schemalock.Unlock()
		panic("ComputeOrderedColumn: column " + t.Name + "." + name + " does not exist")
	}
	t.hasOrderedColumns.Store(true)
	// Register triggers while the table-local DDL contract is held. Durable
	// columns publish synchronously; reconstructible temp metadata joins the next
	// complete schema snapshot.
	t.registerORCTriggers(name)
	mode := t.schemaSaveMode()
	if isTemp {
		mode = schemaSaveBuffered
	}
	t.finishSchemaMutationLocked(nil, mode, !runtimeOnly)

	// Ensure every shard has an ORC proxy (lazy: no eager recompute).
	//
	// Software contract:
	// Reissuing createcolumn for the same canonical ORC column must not trigger a
	// fresh scan_order pass if the cached proxy is still valid. ORC recomputation
	// is driven by validMask invalidation, not by repeated planner setup.
	// If ORC params changed (different OVER clause), invalidate all proxies.
	for _, s := range t.maintenanceShards() {
		t.initORCShard(s, name)
		if paramsChanged {
			s.mu.RLock()
			cs := s.columns[name]
			s.mu.RUnlock()
			if proxy, ok := cs.(*StorageComputeProxy); ok {
				proxy.InvalidateAll()
			}
		}
	}
}

func (t *table) ComputeOrderedColumn(name string, sortCols []string, sortDirs []bool, partCount int, filterCols []string, filterFn scm.Scmer, mapCols []string, mapReduceFn scm.Scmer, reduceInit scm.Scmer) {
	t.ddlMu.Lock()
	defer t.ddlMu.Unlock()
	t.computeOrderedColumnDDLLocked(name, sortCols, sortDirs, partCount, filterCols, filterFn, mapCols, mapReduceFn, reduceInit)
}

// initORCShard ensures a StorageComputeProxy with isOrdered=true exists on shard s.
// If a proxy already exists and has data (compressed), it is left untouched.
func (t *table) initORCShard(s *storageShard, name string) {
	s.ensureLoaded()
	s.ensureMainCount(false, nil)

	s.mu.RLock()
	existing := s.columns[name]
	s.mu.RUnlock()

	if proxy, ok := existing.(*StorageComputeProxy); ok {
		proxy.isOrdered = true
		// Don't InvalidateAll — keep existing data; triggers handle partial invalidation.
		return
	} else {
		proxy := &StorageComputeProxy{
			delta:     make(map[uint32]scm.Scmer),
			isOrdered: true,
			shard:     s,
			colName:   name,
			count:     s.main_count,
		}
		s.mu.Lock()
		s.columns[name] = proxy
		s.mu.Unlock()
	}
}

// incrementalRecomputeORC recomputes ORC values starting from the first invalid row
// in the scan_order sequence, continuing until all requested rows are valid or
// convergence ($break) is reached. Must be called with t.orcMu held.
//
// The invalidation scan (run by triggers) has already set validMask bits to 0
// for affected rows. This function finds the earliest invalid row's sort key,
// predicts the accumulator from the last valid predecessor, and scans forward.
func (t *table) incrementalRecomputeORC(name string, requestShard *storageShard, requestIdx uint32, currentTx *TxContext, columnInput nativeTableInput) {
	recomputeStart := time.Now()
	defer func() {
		// Record recompute cost for invalidation telemetry
		recomputeNs := time.Since(recomputeStart).Nanoseconds()
		for _, s := range columnInput.topology.shards {
			s.mu.RLock()
			if proxy, ok := s.columns[name].(*StorageComputeProxy); ok {
				proxy.ResetInvalidationTelemetry(recomputeNs)
			}
			s.mu.RUnlock()
		}
	}()
	// Prevent re-entry: GetValue during scan_order must not trigger another recompute.
	atomic.AddInt32(&t.orcRecomputing, 1)
	defer atomic.AddInt32(&t.orcRecomputing, -1)

	var col *column
	for _, declared := range columnInput.names.declarations {
		if declared.Name == name {
			col = declared
			break
		}
	}
	if col == nil || len(col.OrcSortCols) == 0 {
		panic("incrementalRecomputeORC: column '" + name + "' is not an ORC column on table " + t.Name)
	}

	// Bind each declared physical column's total order once. The same
	// relation owns NULL placement, collation and partition equivalence.
	sortcolsScmer := make([]scm.Scmer, len(col.OrcSortCols))
	sortLess := make([]func(scm.Scmer, scm.Scmer) bool, len(col.OrcSortCols))
	sortdirsFns := make([]func(...scm.Scmer) scm.Scmer, len(col.OrcSortCols))
	for i, sc := range col.OrcSortCols {
		sortcolsScmer[i] = scm.NewString(sc)
		desc := i < len(col.OrcSortDirs) && col.OrcSortDirs[i]
		order, _ := canonicalColumnOrder(columnInput, sc, desc)
		sortdirsFns[i] = order
		sortLess[i] = scm.OrderRelationLess(order)
	}

	// Determine if the reducer has the identity property (stored value == accumulator).
	// Identity enables: skip valid prefix (Phase 1) + convergence break (Phase 3).
	// Non-identity: must compute every row but still benefits from validMask to detect
	// when the recomputed range ends.
	isIdentity := analyzeOrcSuffix(col.OrcMapReduceFn) == OrcSuffixIdentity

	// Build condition filter. For partitioned ORCs, restrict the scan to the
	// partition containing the requested row. This avoids scanning all partitions
	// when only one was invalidated. A query-domain filter is evaluated in the
	// same callback, before the ordered reducer, so SQL WHERE semantics precede
	// LAG/LEAD rather than filtering a window over the complete base table.
	partCount := analyzeOrcPartition(col)
	var partCols []string
	var partKeys []scm.Scmer

	if partCount > 0 {
		// Read partition key of the requested row
		partCols = col.OrcSortCols[:partCount]
		partKeys = make([]scm.Scmer, partCount)
		initializedColumns := requestShard.initializedColumnInput(columnInput)
		for i, pc := range partCols {
			// Retain the existing column-directory ownership for both main and
			// delta evaluation; only the delta row directory is published atomically.
			requestShard.mu.RLock()
			cs := requestShard.columns[pc]
			if cs != nil && requestIdx < requestShard.main_count {
				partKeys[i] = cs.GetValue(requestIdx)
			} else if requestIdx >= requestShard.main_count {
				partKeys[i] = requestShard.getDeltaInput(int(requestIdx-requestShard.main_count), pc, initializedColumns)
			}
			requestShard.mu.RUnlock()
		}
	}
	condCols := make([]string, 0, len(partCols)+len(col.OrcFilterCols))
	condCols = append(condCols, partCols...)
	condCols = append(condCols, col.OrcFilterCols...)
	filterFn := scm.PrepareSerialProc(col.OrcFilterFn)
	condFn := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		for i := 0; i < partCount; i++ {
			if sortLess[i](a[i], partKeys[i]) || sortLess[i](partKeys[i], a[i]) {
				return scm.NewBool(false)
			}
		}
		if col.OrcFilterFn.IsNil() {
			return scm.NewBool(true)
		}
		return scm.NewBool(scm.ToBool(filterFn.Call(a[partCount:])))
	})

	// A domain-filtered ORC has intentional holes: rows outside the predicate
	// never receive a value. Rebuild its accepted domain directly instead of
	// reading the same computed column for prefix/convergence detection. Besides
	// being the correct validity model for sparse domains, this avoids making a
	// worker wait on the orcMu currently held by its own recomputation.
	if !col.OrcFilterFn.IsNil() {
		type filteredProxy struct {
			proxy *StorageComputeProxy
			limit uint32
		}
		proxies := make([]filteredProxy, 0)
		for _, s := range columnInput.topology.shards {
			s.mu.RLock()
			proxy, ok := s.columns[name].(*StorageComputeProxy)
			limit := s.main_count + uint32(len(s.deltaRows()))
			s.mu.RUnlock()
			if !ok {
				continue
			}
			// The filtered recipe is sparse by definition. Drop stale materialized
			// values before rebuilding; readers of invalid rows wait on orcMu.
			proxy.mu.Lock()
			proxy.main = nil
			proxy.mainBytes = 0
			proxy.delta = make(map[uint32]scm.Scmer)
			proxy.deltaBytes = 0
			proxy.compressed = false
			proxy.validMask.Reset()
			proxy.mu.Unlock()
			proxies = append(proxies, filteredProxy{proxy: proxy, limit: limit})
		}

		domainCondFn := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			return scm.NewBool(scm.ToBool(filterFn.Call(a)))
		})
		scanCallbackCols := make([]string, 0, 1+len(col.OrcMapCols))
		scanCallbackCols = append(scanCallbackCols, "$set:"+name)
		scanCallbackCols = append(scanCallbackCols, col.OrcMapCols...)
		scanOrderMulti(currentTx, []scanOrderTableSpec{{table: t, dataTx: currentTx, dataBound: true, columnInput: columnInput, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), accessValues: nil, conditionCols: col.OrcFilterCols, condition: domainCondFn, sortcols: sortcolsScmer, callbackCols: scanCallbackCols, callback: col.OrcMapReduceFn, perTableOffset: -1, perTableLimit: -1}}, sortdirsFns, 0, 0, -1, col.OrcReduceInit, false, col.OrcReduceInit)
		// Speculative callback-column prefetch may read rows rejected by the
		// predicate. Publish those holes as valid nils after every accepted row
		// has been written, so it never starts a second domain rebuild.
		for _, item := range proxies {
			for idx := uint32(0); idx < item.limit; idx++ {
				if !item.proxy.validMask.AtomicGet(uint(idx)) {
					item.proxy.validMask.AtomicSet(uint(idx), true)
				}
			}
		}
		return
	}

	// Callback: $set + $break + stored ORC value + mapCols
	// During orcRecomputing, GetValue returns nil for invalid rows.
	// The reducer uses nil to detect "needs recompute" vs "valid cached value".
	scanCallbackCols := make([]string, 0, 3+len(col.OrcMapCols))
	scanCallbackCols = append(scanCallbackCols, "$set:"+name)
	scanCallbackCols = append(scanCallbackCols, "$break")
	scanCallbackCols = append(scanCallbackCols, "$orc_stored:"+name)
	scanCallbackCols = append(scanCallbackCols, col.OrcMapCols...)

	innerMapReduceFn := scm.PrepareSerialProc(col.OrcMapReduceFn)
	recomputeStarted := false
	scanMapReduceFn := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		brk := args[2]
		storedVal := args[3] // nil = invalid row, non-nil = valid cached value

		if isIdentity && !recomputeStarted && !storedVal.IsNil() {
			// Phase 1 (identity only): valid row before first invalid.
			// storedVal is non-nil = row was valid. Use as accumulator, skip $set.
			return storedVal
		}
		if !recomputeStarted && storedVal.IsNil() {
			recomputeStarted = true
		}

		// Phase 2: compute new value via inner reducer (calls $set internally)
		innerArgs := make([]scm.Scmer, 2+len(col.OrcMapCols))
		innerArgs[0] = args[0]
		innerArgs[1] = args[1]
		copy(innerArgs[2:], args[4:])
		newAcc := innerMapReduceFn.Call(innerArgs)

		if isIdentity && recomputeStarted && !storedVal.IsNil() && !newAcc.IsNil() {
			// Phase 3 (identity only): valid row after recompute region.
			// Convergence: new matches stored → all subsequent are valid → $break.
			if (newAcc.IsInt() && storedVal.IsInt() && newAcc.Int() == storedVal.Int()) ||
				(newAcc.IsFloat() && storedVal.IsFloat() && newAcc.Float() == storedVal.Float()) ||
				(newAcc.IsString() && storedVal.IsString() && newAcc.String() == storedVal.String()) {
				scm.Apply(brk)
			}
		}

		return newAcc
	})

	scanOrderMulti(currentTx, []scanOrderTableSpec{{table: t, dataTx: currentTx, dataBound: true, columnInput: columnInput, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), accessValues: nil, conditionCols: condCols, condition: condFn, sortcols: sortcolsScmer, callbackCols: scanCallbackCols, callback: scanMapReduceFn, perTableOffset: -1, perTableLimit: -1}}, sortdirsFns, 0, 0, -1, col.OrcReduceInit, false, col.OrcReduceInit)
}

// invalidateORCFromSortKey clears validMask bits for rows affected by a mutation.
// sortKeys is a list of values corresponding to col.OrcSortCols.
//
// For partitioned ORCs (detected via analyzeOrcPartition), only rows in the
// SAME partition are invalidated. Other partitions remain valid.
// For unpartitioned ORCs, all rows from the mutation sort key onwards.
func (t *table) invalidateORCFromSortKey(colName string, sortKeys []scm.Scmer) {
	columnInput := t.bindColumnInput(nil)
	var col *column
	for _, c := range columnInput.names.declarations {
		if c.Name == colName {
			col = c
			break
		}
	}
	if col == nil || len(col.OrcSortCols) == 0 || len(sortKeys) == 0 {
		return
	}

	// Telemetry debounce: if cumulative invalidation cost exceeds last recompute
	// cost, skip selective invalidation — just mark all dirty. The next read will
	// do a single full recompute instead of many small ones.
	for _, s := range t.maintenanceShards() {
		s.mu.RLock()
		if proxy, ok := s.columns[colName].(*StorageComputeProxy); ok {
			if proxy.ShouldSkipSelectiveInvalidation() {
				s.mu.RUnlock()
				// Full invalidation is cheaper at this point
				for _, s2 := range t.maintenanceShards() {
					s2.mu.RLock()
					if p2, ok := s2.columns[colName].(*StorageComputeProxy); ok {
						p2.InvalidateAll()
					}
					s2.mu.RUnlock()
				}
				return
			}
		}
		s.mu.RUnlock()
		break // only need to check one shard
	}

	invalidateStart := time.Now()

	nCols := len(col.OrcSortCols)
	if len(sortKeys) < nCols {
		nCols = len(sortKeys)
	}
	partCount := analyzeOrcPartition(col)

	// Invalidation must use the same declared orders as recomputation,
	// including collation-equivalent partition keys and NULL coordinates.
	sortLess := make([]func(scm.Scmer, scm.Scmer) bool, nCols)
	for i := range sortLess {
		order, _ := canonicalColumnOrder(columnInput, col.OrcSortCols[i], false)
		sortLess[i] = scm.OrderRelationLess(order)
	}

	// Build analyzer results for index-accelerated lookup.
	// Partition columns → equality points; order columns → range from mutation key.
	var bounds analyzedBoundaries
	for i := 0; i < partCount && i < nCols; i++ {
		bounds = append(bounds, analyzedBoundary{
			col: col.OrcSortCols[i], matcher: EqualMatcher, nullSafe: true, lower: sortKeys[i], lowerInclusive: true,
			upper: sortKeys[i], upperInclusive: true,
		})
	}
	// A range on the first order coordinate is a superset of the
	// lexicographic suffix. Later-coordinate ranges cannot be intersected:
	// an earlier greater coordinate already admits every later value.
	// For ASC: [sortKey, ∞); for DESC: (∞, sortKey]. NULL sentinels may
	// widen this candidate set; the exact callback below still owns admission.
	if partCount < nCols {
		i := partCount
		desc := i < len(col.OrcSortDirs) && col.OrcSortDirs[i]
		if desc {
			bounds = append(bounds, analyzedBoundary{
				col: col.OrcSortCols[i], matcher: RangeMatcher, lower: scm.NewNil(), lowerInclusive: false,
				upper: sortKeys[i], upperInclusive: true,
			})
		} else {
			bounds = append(bounds, analyzedBoundary{
				col: col.OrcSortCols[i], matcher: RangeMatcher, lower: sortKeys[i], lowerInclusive: true,
				upper: scm.NewNil(), upperInclusive: false,
			})
		}
	}

	// Build condition function for post-index filtering (index may return superset).
	condFn := func(rowVals []scm.Scmer) bool {
		for i := 0; i < partCount && i < len(rowVals); i++ {
			if sortLess[i](rowVals[i], sortKeys[i]) || sortLess[i](sortKeys[i], rowVals[i]) {
				return false
			}
		}
		cmp := 0
		for i := partCount; i < nCols && i < len(rowVals) && cmp == 0; i++ {
			desc := i < len(col.OrcSortDirs) && col.OrcSortDirs[i]
			if sortLess[i](rowVals[i], sortKeys[i]) {
				if desc {
					cmp = 1
				} else {
					cmp = -1
				}
			} else if sortLess[i](sortKeys[i], rowVals[i]) {
				if desc {
					cmp = -1
				} else {
					cmp = 1
				}
			}
		}
		return cmp >= 0
	}

	// Parallel invalidation across shards using index-accelerated iteration.
	shards := t.maintenanceShards()
	var wg sync.WaitGroup
	wg.Add(len(shards))
	for _, s := range shards {
		go func(s *storageShard) {
			defer wg.Done()
			// Maintenance includes rebuild shadows; retain this exact generation
			// rather than following replication's current read generation.
			access := s.acquireSnapshotRead(nil)
			defer access.Release()

			s.mu.RLock()
			cs := s.columns[colName]
			s.mu.RUnlock()
			proxy, ok := cs.(*StorageComputeProxy)
			if !ok {
				return
			}
			s.ensureLoaded()
			s.ensureMainCount(false, nil)
			initializedColumns := s.initializedColumnInput(columnInput)
			scanAccess := runtimeScanAccess(bounds)
			scanAccess.columnInput = columnInput
			preparedIndex := s.ensureScanAccessColumns(scanAccess, false, nil)
			var buf [1024]uint32
			rowVals := make([]scm.Scmer, nCols)
			// Retain index and column-directory ownership during invalidation.
			// Delta rows and deletion bits have independent atomic publication.
			s.mu.RLock()
			sortCSs := make([]ColumnStorage, nCols)
			for i := 0; i < nCols; i++ {
				sortCSs[i] = s.columns[col.OrcSortCols[i]]
			}
			s.iterateIndex(nil, scanAccess, preparedIndex, len(s.deltaRows()), buf[:], 1, nil, func(batch []uint32) bool {
				for _, idx := range batch {
					if s.deletions.Get(uint(idx)) {
						continue
					}
					// Read sort values for post-index verification
					for i := 0; i < nCols; i++ {
						if sortCSs[i] != nil && idx < s.main_count {
							rowVals[i] = sortCSs[i].GetValue(idx)
						} else if idx >= s.main_count {
							rowVals[i] = s.getDeltaInput(int(idx-s.main_count), col.OrcSortCols[i], initializedColumns)
						}
					}
					if condFn(rowVals) {
						proxy.validMask.AtomicSet(uint(idx), false)
					}
				}
				return true // continue
			})
			s.mu.RUnlock()
		}(s)
	}
	wg.Wait()

	// Record invalidation cost for telemetry
	invalidateNs := time.Since(invalidateStart).Nanoseconds()
	for _, s := range shards {
		s.mu.RLock()
		if proxy, ok := s.columns[colName].(*StorageComputeProxy); ok {
			proxy.AddInvalidationCost(invalidateNs)
		}
		s.mu.RUnlock()
	}
}

func stripSourceInfo(expr scm.Scmer) scm.Scmer {
	return expr.WithoutSourceInfo()
}

func callHeadIs(head scm.Scmer, names ...string) bool {
	head = stripSourceInfo(head)
	for _, name := range names {
		if head.SymbolEquals(name) {
			return true
		}
	}
	if d := scm.DeclarationForValue(head); d != nil {
		for _, name := range names {
			if d.Name == name {
				return true
			}
		}
	}
	return false
}

// registerORCTriggers installs AfterInsert/AfterUpdate/AfterDelete triggers on the
// table itself so that any mutation invalidates the ORC column.
// The triggers are idempotent (skipped if already registered).
func (t *table) registerORCTriggers(name string) {
	t.removeORCDependencyTriggers(name)
	col := t.registerORCSelfTriggers(name)
	if col != nil {
		refs := extractScanJoinInfo(col.OrcMapReduceFn)
		t.registerORCDependencyTriggers(name, col, refs)
	}
}

// Self invalidation is derived exclusively from this table's column metadata.
// It can be restored while the database is still unpublished, without resolving
// another database or replaying generation-attested code from an older runtime.
func (t *table) registerORCSelfTriggers(name string) *column {
	// Find the column to check for partition support
	var col *column
	for _, c := range t.Columns {
		if c.Name == name {
			col = c
			break
		}
	}

	if col == nil {
		panic("native ORC self trigger requires its actual column")
	}

	for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
		triggerName := ".orc:" + t.Name + ":" + name + "|" + timing.String()
		exists := false
		for _, tr := range t.Triggers {
			if tr.Name == triggerName {
				exists = true
				break
			}
		}
		if exists {
			continue
		}

		recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, t, col, triggerName, timing,
			func(target scm.Scmer) scm.Scmer {
				return t.orcInvalidationTriggerBodyForTarget(name, col, timing, target)
			})
		t.AddTrigger(TriggerDescription{
			Name:         triggerName,
			Timing:       timing,
			IsSystem:     true,
			Priority:     100,
			nativeRecipe: recipe,
			Func:         buildFKProc(t.orcInvalidationTriggerBody(name, col, timing)),
		})
	}
	return col
}

// orcInvalidationTriggerBody derives only the native self-maintenance recipe
// from the current column declaration. Both registration and unpublished reload
// use this producer; persisted executable code is not declaration authority.
func (t *table) orcInvalidationTriggerBody(name string, col *column, timing TriggerTiming) scm.Scmer {
	return t.orcInvalidationTriggerBodyForTarget(name, col, timing, scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(t.schema.Name), scm.NewBool(false), t.nativeAddressExpression(), scm.NewBool(false), scm.NewSymbol("tx")}))
}

func (t *table) orcInvalidationTriggerBodyForTarget(name string, col *column, timing TriggerTiming, target scm.Scmer) scm.Scmer {
	hasSortKey := col != nil && len(col.OrcSortCols) > 0
	relevantCols := []string(nil)
	if col != nil {
		relevantCols = mergeUniqueStrings(col.OrcSortCols, col.OrcFilterCols, col.OrcMapCols)
	}

	// Build composite sort key expression: (list (get_assoc dict "col1") (get_assoc dict "col2") ...)
	buildSortKeyExpr := func(dictSym string) scm.Scmer {
		if len(col.OrcSortCols) == 1 {
			// Single sort col: pass value directly (backward compat)
			return fkGetAssocExpr(dictSym, col.OrcSortCols[0])
		}
		parts := make([]scm.Scmer, 1+len(col.OrcSortCols))
		parts[0] = scm.NewSymbol("list")
		for i, sc := range col.OrcSortCols {
			parts[1+i] = fkGetAssocExpr(dictSym, sc)
		}
		return scm.NewSlice(parts)
	}

	var body scm.Scmer
	if hasSortKey {
		// Invalidate from composite sort key onwards via validMask scan
		switch timing {
		case AfterInsert:
			tblExpr := target
			body = scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidateorc"), tblExpr, scm.NewString(name), buildSortKeyExpr("NEW")})
		case AfterDelete:
			tblExpr := target
			body = scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidateorc"), tblExpr, scm.NewString(name), buildSortKeyExpr("OLD")})
		case AfterUpdate:
			// For UPDATE: invalidate from both OLD and NEW positions
			tblExpr := target
			body = scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("begin"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidateorc"), tblExpr, scm.NewString(name), buildSortKeyExpr("OLD")}),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidateorc"), tblExpr, scm.NewString(name), buildSortKeyExpr("NEW")}),
			})
		}
	} else {
		// No sort key: full column invalidation
		tblExpr := target
		body = scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("invalidatecolumn"),
			tblExpr,
			scm.NewString(name),
			scm.NewSymbol("tx"),
		})
	}
	if timing == AfterUpdate {
		body = wrapUpdateBodyWithRelevantChangeGuard(body, relevantCols)
	}
	return body
}

// Restore only this owner's exact self-header slot from the actual ORC
// declaration. Dependency registration belongs to later cache preparation and
// must not recurse into database acquisition while loading this database.
func (t *table) regenerateORCTriggerAfterLoad(trigger *TriggerDescription) bool {
	return t.decodeNativeORCSelfRecipe(trigger)
}

type tableRef struct {
	schema, table         string
	incarnation, identity string
	addressVersion        string
}

// During recovery use only the unpublished local schema. Calling GetTable
// on it would recursively enter the same loadOnce.
type computeSources struct {
	loading    *database
	dependents map[*table][]storedLookupTarget // recovery only, from the actual AfterInvalidate edges
}

type storedLookupTarget struct {
	table  *table
	column *column
}

// Finish linking before consuming any WAL evidence. A table with a changed
// computed column may have no WAL of its own. Propagate the same table-level
// AfterInvalidate event as a live write, without running triggers or loading
// values. Visit each source once, even for cycles and shared inputs.
func (sources computeSources) markReplayedLookups() {
	seen := make(map[*table]bool)
	var pending []*table
	for source := range sources.dependents {
		if source.PersistencyMode != Safe && source.PersistencyMode != Logged {
			continue
		}
		for _, shard := range source.ActiveShards() {
			if shard != nil && shard.hasCommittedLookupChanges() {
				seen[source] = true
				pending = append(pending, source)
				break
			}
		}
	}
	for len(pending) > 0 {
		source := pending[0]
		pending = pending[1:]
		for _, target := range sources.dependents[source] {
			if target.column.lookupRecovery == nil {
				target.column.markLookupRecovery(target.table.ActiveShards())
			}
			if !seen[target.table] {
				seen[target.table] = true
				pending = append(pending, target.table)
			}
		}
	}
}

func (sources computeSources) resolve(ref tableRef) *table {
	db := sources.loading
	if db == nil {
		return ref.resolve(nil)
	}
	if ref.schema != db.Name {
		return nil
	}
	if ref.identity == "" {
		return db.loadedTableForTx(ref.table, false, nil)
	}
	return ref.resolveLoaded(db, nil, db.catalogVersion)
}

func (sources computeSources) scanTableReference(expr scm.Scmer) (tableRef, bool) {
	expr = stripSourceInfo(expr)
	if expr.IsCustom(TagTable) {
		t := TableFromScmer(expr)
		return tableRef{schema: t.schema.Name, table: t.Name, incarnation: t.schema.incarnationID(), identity: t.RuntimeIdentity, addressVersion: nativeTableAddressVersion}, true
	}
	if expr.IsSlice() {
		items := expr.Slice()
		if (len(items) == 5 || len(items) == 6) && callHeadIs(items[0], "table") {
			schema := scm.String(items[1])
			if address, ok := staticNativeTableAddress(items[3]); ok {
				f := address.Slice()
				return tableRef{schema: schema, table: f[3].String(), incarnation: f[1].String(), identity: f[2].String(), addressVersion: f[0].String()}, true
			}
			name := scm.String(items[3])
			if items[2].Bool() || items[4].Bool() {
				db := sources.loading
				var t *table
				if db != nil {
					if schema != db.Name && !(items[2].Bool() && scm.CaseFoldKey(schema) == scm.CaseFoldKey(db.Name)) {
						return tableRef{}, false
					}
					t = db.loadedTableForTx(name, items[4].Bool(), nil)
				} else {
					db = GetDatabase(schema, items[2].Bool())
					if db == nil {
						return tableRef{}, false
					}
					// Historical table calls have no transaction argument.
					var tx *TxContext
					if len(items) == 6 {
						tx = scmerToTxContext(items[5])
					}
					t = db.GetTableForTx(name, items[4].Bool(), tx)
				}
				if t == nil {
					return tableRef{}, false
				}
				return tableRef{schema: db.Name, table: t.Name, incarnation: db.incarnationID(), identity: t.RuntimeIdentity, addressVersion: nativeTableAddressVersion}, true
			}
			return tableRef{schema: schema, table: name}, true
		}
	}
	if expr.IsSymbol() {
		name := scm.String(expr)
		if strings.HasPrefix(name, "tbl:") {
			parts := strings.SplitN(name[4:], ":", 2)
			if len(parts) == 2 {
				return tableRef{schema: parts[0], table: parts[1]}, true
			}
		}
	}
	return tableRef{}, false
}

// scanJoinInfo describes a source table scanned by a computor and the equality
// join conditions connecting source columns to computor input columns.
type scanJoinInfo struct {
	incarnation, identity string
	addressVersion        string
	schema                string
	table                 string
	srcCols               []string       // source table columns in equality filter
	inputCols             []string       // corresponding computor input column names
	joinBoundaries        []ScanBoundary // aligned immutable comparison contracts for compiled keys
	condCols              []string       // complete filter readset supplied by the plan producer
	unknownReads          bool           // preparation-local: no complete filter dependency metadata available
	mapCols               []string       // source table columns read by the scan mapper
	completeEqualityJoins bool           // full predicate is represented by key-only additive maintenance
}

// resolveComputeInputCols maps planner lambda parameter names to physical
// target columns. Scalar lookup plans can qualify parameters with a table alias.
// Prefer exact names because quoted SQL column names may themselves contain dots.
func (t *table) resolveComputeInputCols(inputCols []string) ([]string, bool) {
	resolved := make([]string, len(inputCols))
	for i, name := range inputCols {
		if names := t.columnNamesSnapshot.Load(); names != nil {
			if entry, ok := names.exact[name]; ok {
				resolved[i] = entry.name
				continue
			}
		}
		if col, ok := t.ResolveColumnName(name, false); ok {
			resolved[i] = col
			continue
		}
		dot := strings.LastIndexByte(name, '.')
		if dot < 0 {
			return nil, false
		}
		suffix := name[dot+1:]
		if names := t.columnNamesSnapshot.Load(); names != nil {
			if entry, ok := names.exact[suffix]; ok {
				resolved[i] = entry.name
				continue
			}
		}
		col, ok := t.ResolveColumnName(suffix, false)
		if !ok {
			return nil, false
		}
		resolved[i] = col
	}
	return resolved, true
}

// extractScanJoinInfo walks a computor lambda and returns one scanJoinInfo per
// scan call found, together with the equality join pairs extracted from the
// filter lambda. If the filter cannot be analyzed, the info is returned with
// empty srcCols/inputCols so callers can fall back to full invalidation.
func extractScanJoinInfo(computor scm.Scmer) []scanJoinInfo {
	return computeSources{}.extractScanJoinInfoBody(computor, nil)
}

// orderedKeysetSourceAST unwraps only physical sequencing and the operator's
// explicit source tuple. It never evaluates a source while registering caches.
func orderedKeysetSourceAST(expr scm.Scmer) ([]scm.Scmer, bool) {
	expr = stripSourceInfo(expr)
	if !expr.IsSlice() {
		return nil, false
	}
	items := expr.Slice()
	if len(items) > 1 && callHeadIs(items[0], "begin", "!begin") {
		return orderedKeysetSourceAST(items[len(items)-1])
	}
	if len(items) >= 5 && callHeadIs(items[0], "list") {
		return items, true
	}
	return nil, false
}

func (sources computeSources) extractScanJoinInfoBody(expr scm.Scmer, outerParams []scm.Scmer) []scanJoinInfo {
	expr = stripSourceInfo(expr)
	if expr.IsProc() {
		proc := expr.Proc()
		params := outerParams
		if params == nil {
			paramExpr := stripSourceInfo(proc.Params)
			if paramExpr.IsSlice() {
				params = paramExpr.Slice()
			}
		}
		return sources.extractScanJoinInfoBody(proc.Body, params)
	}
	if !expr.IsSlice() {
		return nil
	}
	items := expr.Slice()
	if len(items) >= 3 && callHeadIs(items[0], "lambda") {
		params := outerParams
		if params == nil {
			paramExpr := stripSourceInfo(items[1])
			if paramExpr.IsSlice() {
				params = paramExpr.Slice()
			}
		}
		return sources.extractScanJoinInfoBody(items[2], params)
	}
	if len(items) >= 7 && callHeadIs(items[0], "scan", "scan_order", "scan_order_keys", "scalar_scan", "scalar_scan_order") {
		tableIdx := 2
		condColsIdx, filterIdx := 5, 6
		if len(items) <= filterIdx {
			return nil
		}
		var info scanJoinInfo
		tableExpr := items[tableIdx]
		var prefixCols []string
		if callHeadIs(items[0], "scan_order_keys") {
			if source, ok := orderedKeysetSourceAST(tableExpr); ok {
				tableExpr = source[1]
				prefixCols = extractStringListFromAST(source[4])
			}
		}
		if ref, ok := sources.scanTableReference(tableExpr); ok {
			info.schema, info.table, info.incarnation, info.identity, info.addressVersion = ref.schema, ref.table, ref.incarnation, ref.identity, ref.addressVersion
		}
		condCols := extractStringListFromAST(items[condColsIdx])
		info.condCols = condCols
		if len(items) > 7 {
			info.mapCols = extractStringListFromAST(items[7])
		}
		if len(condCols) > 0 {
			info.srcCols, info.inputCols = extractEqualityJoins(items[filterIdx], condCols, outerParams)
		}
		// The plan producer owns the full filter readset, independently of the
		// residual callback's actual input columns. Read this immutable data only
		// during cache registration; never rediscover dependencies from boundaries.
		if schema, static := scanStaticListElements(items[3]); static {
			if columns, known := scanAccessReadColumns(schema); known {
				info.condCols = columns
			} else {
				info.unknownReads = len(schema) != 0
			}
		} else {
			info.unknownReads = true
		}
		if callHeadIs(items[0], "scan_order", "scan_order_keys", "scalar_scan_order") {
			// Ordered scans project operand 12; operand 7 supplies sort inputs.
			// Both readsets can change the selected value, independently of the
			// filter and of each other. A computed sort stays conservative.
			info.mapCols = nil
			if len(items) > 12 {
				sortCols, knownSort := scanStaticColumns(items[7])
				info.condCols = append(info.condCols, scmerSliceToStrings(sortCols)...)
				info.unknownReads = info.unknownReads || !knownSort
				mapCols, knownMap := scanStaticColumns(items[12])
				info.mapCols = scmerSliceToStrings(mapCols)
				info.unknownReads = info.unknownReads || !knownMap
			} else {
				info.unknownReads = true
			}
		}
		if callHeadIs(items[0], "scan_order_keys") {
			info.condCols = append(info.condCols, prefixCols...)
			if len(prefixCols) == 0 {
				info.unknownReads = true
			}
		}
		if len(info.srcCols) == 0 {
			info.srcCols, info.inputCols, info.joinBoundaries = extractCompiledScanEqualityJoins(items[3], items[4], outerParams)
		}
		info.completeEqualityJoins = scanEqualityMaintenanceComplete(items, outerParams)
		// A physical table expression can itself be a plan (for example a
		// recset_project_join whose producer prepares correlated stage caches).
		// Those nested scans are dependencies of this computed column just as
		// scans in the filter and mapper are; otherwise source mutations leave a
		// cached aggregate valid even though its projected input changed.
		result := []scanJoinInfo{info}
		result = append(result, sources.extractScanJoinInfoBody(items[tableIdx], outerParams)...)
		for _, item := range items[filterIdx+1:] {
			result = append(result, sources.extractScanJoinInfoBody(item, outerParams)...)
		}
		return result
	}
	var result []scanJoinInfo
	for _, item := range items {
		result = append(result, sources.extractScanJoinInfoBody(item, outerParams)...)
	}
	return result
}

func extractCompiledScanEqualityJoins(schemaExpr, valuesExpr scm.Scmer, computorParams []scm.Scmer) (srcCols, inputCols []string, boundaries []ScanBoundary) {
	schema, schemaOK := scanStaticListElements(schemaExpr)
	if !schemaOK {
		return nil, nil, nil
	}
	if len(schema) < scanAccessSchemaHeaderSize {
		return nil, nil, nil
	}
	meta, valid := decodeScanAccessHeader(stripSourceInfo(schema[0]))
	if !valid {
		return nil, nil, nil
	}
	valueItems, valuesOK := scanStaticListElements(valuesExpr)
	if !valuesOK {
		return nil, nil, nil
	}
	count := meta.count
	for i := 0; i < count; i++ {
		offset := scanAccessSchemaHeaderSize + i*scanAccessBoundaryStride
		if offset+scanAccessBoundaryStride > len(schema) || !stripSourceInfo(schema[offset]).IsCustom(TagScanBoundary) {
			continue
		}
		boundary := ScanBoundaryFromScmer(stripSourceInfo(schema[offset]))
		// Only direct, closed equality coordinates have a reverse point mapping.
		// Mapped source keys need their own inverse proof and retain full invalidation.
		if boundary.Analyzer() != EqualMatcher || boundary.MapperSlot() >= 0 || len(boundary.MapColumns()) != 0 ||
			!boundary.LowerInclusive() || !boundary.UpperInclusive() {
			continue
		}
		lowerSlot := boundary.LowerSlot()
		upperSlot := boundary.UpperSlot()
		if lowerSlot < 0 || lowerSlot != upperSlot || lowerSlot >= len(valueItems) {
			continue
		}
		if inputCol, ok := compiledScanOuterColumn(valueItems[lowerSlot], computorParams); ok {
			srcCols = append(srcCols, boundary.ColumnName())
			inputCols = append(inputCols, inputCol)
			boundaries = append(boundaries, boundary)
		}
	}
	return srcCols, inputCols, boundaries
}

func compiledScanOuterColumn(expr scm.Scmer, computorParams []scm.Scmer) (string, bool) {
	expr = stripSourceInfo(expr)
	if depth, inner, ok := scanOuterReference(expr); ok {
		if depth != 0 && depth != 1 {
			return "", false
		}
		expr = stripSourceInfo(inner)
	}
	if expr.IsSymbol() {
		return computorInputColumn(expr.String(), computorParams)
	}
	if expr.IsNthLocalVar() {
		idx := int(expr.NthLocalVar())
		if idx >= 0 && idx < len(computorParams) {
			param := stripSourceInfo(computorParams[idx])
			if param.IsSymbol() {
				return computorInputColumn(param.String(), computorParams)
			}
		}
	}
	if expr.IsSlice() {
		items := expr.Slice()
		if len(items) >= 4 && callHeadIs(items[0], "get_column") {
			return computorInputColumn(scm.String(items[3]), computorParams)
		}
	}
	return "", false
}

// extractStringListFromAST parses both (list "a" "b" ...) and the quoted
// column-list form '("a" "b") emitted by physical scan plans.
func extractStringListFromAST(expr scm.Scmer) []string {
	expr = stripSourceInfo(expr)
	if !expr.IsSlice() {
		return nil
	}
	items := expr.Slice()
	if len(items) == 2 && callHeadIs(items[0], "quote") {
		literal := stripSourceInfo(items[1])
		if !literal.IsSlice() {
			return nil
		}
		items = literal.Slice()
		result := make([]string, len(items))
		for i, item := range items {
			item = stripSourceInfo(item)
			if !item.IsString() {
				return nil
			}
			result[i] = item.String()
		}
		return result
	}
	if len(items) < 2 {
		return nil
	}
	// Accept first element as either symbol "list" or resolved native function.
	// Reject if it's a literal value (string/int/float/nil/bool).
	first := items[0]
	first = stripSourceInfo(first)
	if callHeadIs(first, "list") {
		// ok
	} else if first.IsString() || first.IsInt() || first.IsFloat() || first.IsNil() || first.IsBool() {
		return nil
	} else {
		return nil
	}
	// first is symbol "list" or resolved function — extract string elements
	result := make([]string, 0, len(items)-1)
	for _, item := range items[1:] {
		if !item.IsString() {
			return nil // non-literal condCol → bail
		}
		result = append(result, scm.String(item))
	}
	return result
}

// extractEqualityJoins inspects a filter lambda for patterns like
// (equal? filterParam (outer 1 inputCol)) and returns matched srcCol/inputCol pairs.
// filterParam is matched by position against condCols.
func extractEqualityJoins(filterExpr scm.Scmer, condCols []string, computorParams []scm.Scmer) (srcCols, inputCols []string) {
	var params []scm.Scmer
	var body scm.Scmer
	filterExpr = stripSourceInfo(filterExpr)
	if filterExpr.IsProc() {
		proc := filterExpr.Proc()
		if proc.Params.IsSlice() {
			params = proc.Params.Slice()
		}
		body = proc.Body
	} else if filterExpr.IsSlice() {
		items := filterExpr.Slice()
		if len(items) >= 3 && callHeadIs(items[0], "lambda") {
			paramExpr := stripSourceInfo(items[1])
			if paramExpr.IsSlice() {
				params = paramExpr.Slice()
			}
			body = stripSourceInfo(items[2])
		}
	}
	if len(params) == 0 || body.IsNil() {
		return nil, nil
	}
	paramIdx := make(map[string]int, len(params))
	for i, p := range params {
		p = stripSourceInfo(p)
		if p.IsSymbol() {
			paramIdx[p.String()] = i
		}
	}
	equalities := collectEqualities(body)
	for _, eq := range equalities {
		pIdx, iCol := matchJoinEquality(eq[0], eq[1], paramIdx, len(params), computorParams)
		if pIdx < 0 {
			pIdx, iCol = matchJoinEquality(eq[1], eq[0], paramIdx, len(params), computorParams)
		}
		if pIdx >= 0 && pIdx < len(condCols) {
			srcCols = append(srcCols, condCols[pIdx])
			inputCols = append(inputCols, iCol)
		}
	}
	return srcCols, inputCols
}

// collectEqualities extracts pairs of expressions from (equal? A B) forms,
// handling (and ...) wrapping.
func collectEqualities(body scm.Scmer) [][2]scm.Scmer {
	body = stripSourceInfo(body)
	if !body.IsSlice() {
		return nil
	}
	items := body.Slice()
	if len(items) < 1 {
		return nil
	}
	if callHeadIs(items[0], "equal?") && len(items) == 3 {
		return [][2]scm.Scmer{{items[1], items[2]}}
	}
	if callHeadIs(items[0], "and") {
		var result [][2]scm.Scmer
		for _, item := range items[1:] {
			result = append(result, collectEqualities(item)...)
		}
		return result
	}
	return nil
}

// matchJoinEquality checks if a is a filter param reference and b is (outer 1 inputCol).
// a may be a symbol or NthLocalVar (compiled proc).
// b's inner expression may be a symbol, (get_column tblvar _ col _), or another
// NthLocalVar (the optimizer may hoist the outer ref into a closure capture).
// Returns the param index and input column name, or (-1, "") on mismatch.
func matchJoinEquality(a, b scm.Scmer, paramIdx map[string]int, paramCount int, computorParams []scm.Scmer) (int, string) {
	a = stripSourceInfo(a)
	b = stripSourceInfo(b)
	var idx int
	if a.IsSymbol() {
		var ok bool
		idx, ok = paramIdx[a.String()]
		if !ok {
			return -1, ""
		}
	} else if a.IsNthLocalVar() {
		idx = int(a.NthLocalVar())
		if idx < 0 || idx >= paramCount {
			return -1, ""
		}
	} else {
		return -1, ""
	}
	if b.IsSlice() {
		if depth, value, ok := scanOuterReference(b); ok && depth == 1 {
			inner := stripSourceInfo(value)
			if inner.IsSymbol() {
				if inputCol, found := computorInputColumn(inner.String(), computorParams); found {
					return idx, inputCol
				}
			}
			if inner.IsNthLocalVar() && computorParams != nil {
				outerIdx := int(inner.NthLocalVar())
				// A compiled filter numbers its own parameters first and
				// closure captures afterwards.  Raw ASTs have no such offset.
				if outerIdx >= paramCount {
					outerIdx -= paramCount
				}
				if outerIdx >= 0 && outerIdx < len(computorParams) {
					param := stripSourceInfo(computorParams[outerIdx])
					if param.IsSymbol() {
						if inputCol, found := computorInputColumn(param.String(), computorParams); found {
							return idx, inputCol
						}
					}
				}
			}
			if inner.IsSlice() {
				gcItems := inner.Slice()
				if len(gcItems) >= 4 && callHeadIs(gcItems[0], "get_column") {
					if inputCol, found := computorInputColumn(scm.String(gcItems[3]), computorParams); found {
						return idx, inputCol
					}
				}
			}
		}
	}
	if b.IsNthLocalVar() && computorParams != nil {
		bIdx := int(b.NthLocalVar())
		cIdx := bIdx - paramCount
		if cIdx >= 0 && cIdx < len(computorParams) {
			p := stripSourceInfo(computorParams[cIdx])
			if p.IsSymbol() {
				if inputCol, found := computorInputColumn(p.String(), computorParams); found {
					return idx, inputCol
				}
			}
		}
	}
	return -1, ""
}

func computorInputColumn(name string, computorParams []scm.Scmer) (string, bool) {
	for _, param := range computorParams {
		param = stripSourceInfo(param)
		if !param.IsSymbol() {
			continue
		}
		paramName := param.String()
		columnName := paramName
		if dot := strings.LastIndex(paramName, "."); dot >= 0 {
			columnName = paramName[dot+1:]
		}
		if name == paramName || name == columnName {
			return columnName, true
		}
	}
	return "", false
}

// findScanNode walks a computor expression and returns the scan AST node
// (as a []Scmer slice) for the given source schema+table. Returns nil if not found.
func (sources computeSources) findScanNode(expr scm.Scmer, target tableRef) []scm.Scmer {
	expr = stripSourceInfo(expr)
	if expr.IsProc() {
		return sources.findScanNode(expr.Proc().Body, target)
	}
	if !expr.IsSlice() {
		return nil
	}
	items := expr.Slice()
	if len(items) >= 4 {
		tableIdx := 2
		if callHeadIs(items[0], "scan", "scan_order", "scan_order_keys", "scalar_scan", "scalar_scan_order") {
			tableExpr := items[tableIdx]
			if callHeadIs(items[0], "scan_order_keys") {
				if source, ok := orderedKeysetSourceAST(tableExpr); ok {
					tableExpr = source[1]
				}
			}
			ref, ok := sources.scanTableReference(tableExpr)
			if ok && ref.sameSource(target) {
				return items
			}
		}
	}
	for _, item := range items {
		if found := sources.findScanNode(item, target); found != nil {
			return found
		}
	}
	return nil
}

// equalityMaintenanceTerms counts the complete residual filter language handled by
// key-only additive maintenance. A recognized equality is not evidence that an
// AND/OR sibling, range cut or NULL predicate is represented by the delta scan.
func equalityMaintenanceTerms(expr scm.Scmer) int {
	expr = stripSourceInfo(expr)
	if expr.IsBool() && expr.Bool() {
		return 0
	}
	if !expr.IsSlice() {
		return -1
	}
	items := expr.Slice()
	if len(items) == 3 && callHeadIs(items[0], "equal?") {
		return 1
	}
	if len(items) > 0 && callHeadIs(items[0], "and") {
		count := 0
		for _, child := range items[1:] {
			terms := equalityMaintenanceTerms(child)
			if terms < 0 {
				return -1
			}
			count += terms
		}
		return count
	}
	return -1
}

// scanEqualityMaintenanceComplete proves the full predicate, not just the
// reverse-key subset extracted for selective invalidation. Increment scans
// reproduce only plain native equality keys; every other filter retains the
// existing selective invalidator. Both source forms use the existing access
// descriptor and lexical outer-column resolver without evaluating callbacks.
func scanEqualityMaintenanceComplete(scan []scm.Scmer, outerParams []scm.Scmer) bool {
	if len(scan) < 7 || !callHeadIs(scan[0], "scan") {
		return false
	}
	filter := stripSourceInfo(scan[6])
	var body scm.Scmer
	if filter.IsProc() {
		body = filter.Proc().Body
	} else if filter.IsSlice() {
		items := filter.Slice()
		if len(items) >= 3 && callHeadIs(items[0], "lambda") {
			body = items[2]
		}
	}
	terms := equalityMaintenanceTerms(body)
	if terms < 0 {
		return false
	}
	schema, static := scanStaticListElements(scan[3])
	if !static {
		return false
	}
	boundaryCount := 0
	if len(schema) != 0 {
		meta, valid := decodeScanAccessHeader(stripSourceInfo(schema[0]))
		if !valid || meta.projections != 0 || meta.mapperSlot != -1 ||
			len(schema) != scanAccessSchemaHeaderSize+meta.count*scanAccessBoundaryStride {
			return false
		}
		boundaryCount = meta.count
		for i := 0; i < boundaryCount; i++ {
			value := stripSourceInfo(schema[scanAccessSchemaHeaderSize+i*scanAccessBoundaryStride])
			if !value.IsCustom(TagScanBoundary) {
				return false
			}
			boundary := ScanBoundaryFromScmer(value)
			if boundary.Analyzer() != EqualMatcher || boundary.NullSafe() ||
				boundary.LowerSlot() < 0 || boundary.LowerSlot() != boundary.UpperSlot() ||
				!boundary.LowerInclusive() || !boundary.UpperInclusive() ||
				boundary.MapperSlot() >= 0 || len(boundary.MapColumns()) != 0 ||
				boundary.Collation() != "" || boundary.Order() != nil {
				return false
			}
		}
	}
	if boundaryCount != 0 {
		// A residual equality alongside compiled keys is not part of the one
		// reverse-key vector currently consumed by additive maintenance.
		source, input, _ := extractCompiledScanEqualityJoins(scan[3], scan[4], outerParams)
		return terms == 0 && len(source) == boundaryCount && len(input) == boundaryCount
	}
	source, input := extractEqualityJoins(scan[6], extractStringListFromAST(scan[5]), outerParams)
	return terms > 0 && len(source) == terms && len(input) == terms
}

// directComputorScan owns the complete published result. Finding an additive
// scan somewhere inside a scaled, conditional or finalized expression does not
// make that expression maintainable by the scan's untransformed delta.
func (sources computeSources) directComputorScan(computor scm.Scmer, source tableRef) []scm.Scmer {
	expr := stripSourceInfo(computor)
	if expr.IsProc() {
		expr = stripSourceInfo(expr.Proc().Body)
	} else if expr.IsSlice() {
		items := expr.Slice()
		if len(items) < 3 || !callHeadIs(items[0], "lambda") {
			return nil
		}
		expr = stripSourceInfo(items[2])
	} else {
		return nil
	}
	if expr.IsSlice() {
		items := expr.Slice()
		if len(items) >= 11 && callHeadIs(items[0], "scan") {
			if actual, known := sources.scanTableReference(items[2]); known && actual.sameSource(source) {
				return items
			}
		}
	}
	return nil
}

// computeMaintenanceStoredColumns uses the published physical-name directory.
// OLD/NEW carry stored fields, not runtime or declared computed projections.
func (t *table) computeMaintenanceStoredColumns(columns []string) bool {
	names := t.columnNamesSnapshot.Load()
	if names == nil {
		return false
	}
	for _, name := range columns {
		entry, exists := names.exact[name]
		if !exists || entry.computed || isRuntimeComputedColumn(names.declarations[entry.ordinal]) {
			return false
		}
	}
	return true
}

// additiveDeltaMapperSupported proves that the old/new substitution represents
// a closed integer indicator (0/1). Nullable + is absorbing and floating
// addition is not invertible;
// arbitrary captured scopes/binders cannot be moved into the trigger frame.
// Unknown expressions keep the existing invalidator, never a new evaluator.
func additiveDeltaMapperSupported(scan []scm.Scmer, source *table, computor scm.Scmer) bool {
	params, delta, shape := mapReduceParts(scan[8])
	columns := scanMapColumns(scan[7])
	if !shape || len(columns)+1 != len(params) || !source.computeMaintenanceStoredColumns(columns) {
		return false
	}
	var outerEnv *scm.Env
	var outerParams []scm.Scmer
	computor = stripSourceInfo(computor)
	if computor.IsProc() {
		outerEnv = computor.Proc().En
		if !computor.Proc().Params.IsSlice() {
			return false
		}
		outerParams = computor.Proc().Params.Slice()
	}
	mapper := stripSourceInfo(scan[8])
	mapperEnv := outerEnv
	var mapperBody scm.Scmer
	if mapper.IsProc() {
		mapperEnv = mapper.Proc().En
		mapperBody = mapper.Proc().Body
	} else if mapper.IsSlice() && len(mapper.Slice()) >= 3 {
		mapperBody = mapper.Slice()[2]
	}
	paramIndex := make(map[scm.Symbol]int, len(params))
	for i, param := range params {
		if !param.IsSymbol() {
			return false
		}
		if _, duplicate := paramIndex[param.Symbol()]; duplicate {
			return false
		}
		paramIndex[param.Symbol()] = i
	}
	// A symbolic global callable is safe only when the actual lexical lookup
	// is the same native binding used in the generated trigger. No callback is
	// invoked to guess purity, result type or capture values.
	resolveHead := func(head scm.Scmer, env *scm.Env) (scm.Scmer, bool) {
		if head.IsSourceInfo() {
			return scm.NewNil(), false
		}
		if head.IsSymbol() {
			if _, local := paramIndex[head.Symbol()]; local {
				return scm.NewNil(), false
			}
			for _, outer := range outerParams {
				if outer == head {
					return scm.NewNil(), false
				}
			}
			if env == nil {
				return scm.NewNil(), false
			}
			actual, found := env.Lookup(head.Symbol())
			global, globalFound := scm.Globalenv.Lookup(head.Symbol())
			if !found || !globalFound || actual != global {
				return scm.NewNil(), false
			}
			head = actual
		}
		decl := scm.DeclarationForValue(head)
		return head, decl != nil && decl.Type != nil && decl.Type.Const && !decl.Type.HasSideEffects &&
			(!decl.IsSpecialForm || callHeadIs(head, "if", "and", "or"))
	}
	if !mapperBody.IsSlice() || len(mapperBody.Slice()) != 3 {
		return false
	}
	mapperReduce, mapperKnown := resolveHead(mapperBody.Slice()[0], mapperEnv)
	combiner, combineKnown := resolveHead(scan[10], outerEnv)
	if !mapperKnown || !combineKnown || !callHeadIs(mapperReduce, "+") || !callHeadIs(combiner, "+") {
		return false
	}
	var scalar func(scm.Scmer) (closed, indicator bool)
	scalar = func(expr scm.Scmer) (bool, bool) {
		if expr.IsSourceInfo() {
			// The existing substitution owner does not rewrite SourceInfo payloads.
			return false, false
		}
		if expr.IsSymbol() || expr.IsNthLocalVar() {
			idx := -1
			if expr.IsSymbol() {
				if i, exists := paramIndex[expr.Symbol()]; exists {
					idx = i
				}
			} else {
				idx = int(expr.NthLocalVar())
			}
			if idx <= 0 || idx >= len(params) {
				return false, false
			}
			return true, false // input value is available, but not a proven 0/1 integer
		}
		if expr.IsNil() {
			return true, false
		}
		if expr.IsInt() {
			return true, expr.Int() == 0 || expr.Int() == 1
		}
		if expr.IsFloat() || expr.IsBool() || expr.IsString() || expr.IsDate() {
			return true, false
		}
		if !expr.IsSlice() || len(expr.Slice()) == 0 {
			return false, false
		}
		items := expr.Slice()
		head, known := resolveHead(items[0], mapperEnv)
		if !known {
			return false, false
		}
		indicatorOperands := make([]bool, len(items)-1)
		for i, child := range items[1:] {
			closed, nonnull := scalar(child)
			if !closed {
				return false, false
			}
			indicatorOperands[i] = nonnull
		}
		if callHeadIs(head, "if") {
			if len(items) < 4 || len(items)%2 != 0 {
				return true, false // no explicit ELSE
			}
			for i := 2; i < len(items)-1; i += 2 {
				if !indicatorOperands[i-1] {
					return true, false
				}
			}
			return true, indicatorOperands[len(indicatorOperands)-1]
		}
		// Pure native calls can be conditions, but their result is not a proven
		// integer indicator. In particular FLOAT arithmetic has no exact inverse.
		return true, false
	}
	closed, nonnull := scalar(delta)
	return closed && nonnull
}

// isAdditiveReduce checks whether a reduce function is the + operator.
// Handles both the unresolved symbol "+" and a resolved native function.
func isAdditiveReduce(reduce scm.Scmer) bool {
	return callHeadIs(reduce, "+")
}

// mapReduceParts extracts the accumulator parameters and mapped value from the
// direct callback shape (lambda (acc cols...) (reduce acc mapped)).
func mapReduceParts(mapReduceFn scm.Scmer) ([]scm.Scmer, scm.Scmer, bool) {
	var params []scm.Scmer
	var body scm.Scmer
	if mapReduceFn.IsProc() {
		proc := mapReduceFn.Proc()
		if proc.Params.IsSlice() {
			params = proc.Params.Slice()
		}
		body = proc.Body
	} else if mapReduceFn.IsSlice() {
		items := mapReduceFn.Slice()
		if len(items) >= 3 && callHeadIs(items[0], "lambda") {
			if items[1].IsSlice() {
				params = items[1].Slice()
			}
			body = items[2]
		}
	}
	if len(params) == 0 || !body.IsSlice() {
		return nil, scm.NewNil(), false
	}
	call := body.Slice()
	if len(call) != 3 || !isAdditiveReduce(call[0]) {
		return nil, scm.NewNil(), false
	}
	accRef := call[1]
	if accRef.IsNthLocalVar() {
		if accRef.NthLocalVar() != 0 {
			return nil, scm.NewNil(), false
		}
	} else if !accRef.IsSymbol() || !params[0].IsSymbol() || accRef.String() != params[0].String() {
		return nil, scm.NewNil(), false
	}
	return params, call[2], true
}

// isAdditiveAggregate checks whether a scan node represents an additive aggregate
// (combine=+, neutral=0) whose fused callback contains no inner scans.
func isAdditiveAggregate(scanNode []scm.Scmer) bool {
	if len(scanNode) < 11 {
		return false
	}
	// scan layout: [fn, tx, table, accessSchema, accessValues, filterCols,
	// filter, mapCols, mapreduce, neutral, combine, ...]
	mapReduceIdx, neutralIdx, combineIdx := 8, 9, 10
	reduce := scanNode[combineIdx]
	neutral := scanNode[neutralIdx]
	if !isAdditiveReduce(reduce) {
		return false
	}
	isZero := neutral.IsInt() && neutral.Int() == 0
	if !isZero {
		return false
	}
	_, delta, ok := mapReduceParts(scanNode[mapReduceIdx])
	if !ok || containsScan(delta) {
		return false
	}
	return true
}

func compiledScanAccessExpressions(filterCols, filter scm.Scmer) (scm.Scmer, scm.Scmer) {
	schema, bindings, _ := compileScanAccess(filterCols, filter)
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), schema}),
		scanAccessValuesExpr(bindings)
}

// COUNT-style helper columns use a literal 1 map function. Their value also
// controls group visibility via COUNT>0, so DML must not rely on key-local
// arithmetic folding. A full column invalidation is semantically robust and
// lets the next read recompute the visible domain from source rows.
func isConstantOneAggregate(mapReduceFn scm.Scmer) bool {
	_, delta, ok := mapReduceParts(mapReduceFn)
	return ok && delta.IsInt() && delta.Int() == 1
}

// containsScan returns true if the expression contains a scan/scan_order/etc. call.
func containsScan(expr scm.Scmer) bool {
	expr = stripSourceInfo(expr)
	if expr.IsProc() {
		return containsScan(expr.Proc().Body)
	}
	if !expr.IsSlice() {
		return false
	}
	items := expr.Slice()
	if len(items) >= 1 && callHeadIs(items[0], "scan", "scan_order", "scan_order_keys", "scalar_scan", "scalar_scan_order") {
		return true
	}
	for _, item := range items {
		if containsScan(item) {
			return true
		}
	}
	return false
}

// scanMapColumns extracts the physical source column names from a scan's mapcols
// list. These names are the authoritative keys for OLD/NEW trigger dicts and may
// themselves be canonicalized expressions on materialized temp relations.
func scanMapColumns(mapCols scm.Scmer) []string {
	columns, known := scanStaticColumns(mapCols)
	if !known {
		return nil
	}
	return scmerSliceToStrings(columns)
}

// extractDeltaExpr transforms a scan's fused callback value by substituting parameter
// references (symbols or NthLocalVar) with (get_assoc dictSym "col") to
// reference OLD/NEW trigger dicts.
func extractDeltaExpr(mapCols, mapReduceFn scm.Scmer, dictSym string) scm.Scmer {
	params, body, ok := mapReduceParts(mapReduceFn)
	if !ok {
		return scm.NewNil()
	}
	if len(params) == 1 {
		// No physical columns (e.g. COUNT(*) mapreduce = (lambda (acc) (+ acc 1))).
		return body
	}
	sourceCols := scanMapColumns(mapCols)
	// Build substitution maps: symbol name -> expr AND NthLocalVar index -> expr
	// Compiled Procs use NthLocalVar for param references; uncompiled lambdas use symbols.
	symSubs := make(map[string]scm.Scmer, len(params))
	idxSubs := make(map[int]scm.Scmer, len(params))
	for i, p := range params[1:] {
		if p.IsSymbol() {
			name := p.String()
			col := name
			if i < len(sourceCols) {
				col = sourceCols[i]
			} else if dot := strings.Index(name, "."); dot >= 0 {
				col = name[dot+1:]
			}
			expr := fkGetAssocExpr(dictSym, col)
			symSubs[name] = expr
			idxSubs[i+1] = expr
		}
	}
	return substituteParamRefs(body, symSubs, idxSubs)
}

// substituteParamRefs replaces symbol references and NthLocalVar references in
// an AST according to the given maps.
func substituteParamRefs(expr scm.Scmer, symSubs map[string]scm.Scmer, idxSubs map[int]scm.Scmer) scm.Scmer {
	if expr.IsSymbol() {
		if sub, ok := symSubs[expr.String()]; ok {
			return sub
		}
		return expr
	}
	if expr.IsNthLocalVar() {
		if sub, ok := idxSubs[int(expr.NthLocalVar())]; ok {
			return sub
		}
		return expr
	}
	if expr.IsSlice() {
		items := expr.Slice()
		result := make([]scm.Scmer, len(items))
		for i, item := range items {
			result[i] = substituteParamRefs(item, symSubs, idxSubs)
		}
		return scm.NewSlice(result)
	}
	return expr
}

// buildKeytableScanFilter constructs the filter column list, filter params, and
// filter body for scanning a keytable by join key values from a trigger dict.
// Shared by buildInvalidateScan and buildIncrementScan.
func buildKeytableScanFilter(targetTable string, srcCols, inputCols []string, boundaries []ScanBoundary, dictSym string) (access, values, columns, filter scm.Scmer) {
	if len(boundaries) != 0 {
		// The producer compiled this equality's NULL, collation and order policy.
		// Reverse its coordinate slots, not its comparison contract. Rebuilding
		// plain equal? from column names loses NULL partitions during maintenance.
		schema := make([]scm.Scmer, scanAccessSchemaHeaderSize+len(boundaries))
		schema[0] = newScanAccessHeader(len(boundaries), scanAccessConsumerScan, 0, -1)
		inputs := make([]scm.Scmer, len(boundaries))
		for i, boundary := range boundaries {
			schema[scanAccessSchemaHeaderSize+i] = newScanBoundarySpec(inputCols[i], EqualMatcher, i, i,
				true, true, boundary.Collation(), boundary.NullSafe(), -1, nil,
				boundary.Order(), boundary.OrderMetadata(), true)
			inputs[i] = fkGetAssocExpr(dictSym, srcCols[i])
		}
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(schema)}),
			scanAccessValuesExpr(inputs), scm.NewSlice([]scm.Scmer{scm.NewSymbol("list")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(nil), scm.NewBool(true)})
	}
	filterColElems := make([]scm.Scmer, 1+len(inputCols))
	filterColElems[0] = scm.NewSymbol("list")
	for i, col := range inputCols {
		filterColElems[1+i] = scm.NewString(col)
	}
	filterParams := make([]scm.Scmer, len(inputCols))
	for i, col := range inputCols {
		filterParams[i] = scm.NewSymbol(targetTable + "." + col)
	}
	paramSyms := make([]scm.Scmer, len(inputCols))
	getAssocExprs := make([]scm.Scmer, len(srcCols))
	for i := range inputCols {
		paramSyms[i] = scm.NewSymbol(targetTable + "." + inputCols[i])
		getAssocExprs[i] = fkGetAssocExpr(dictSym, srcCols[i])
	}
	var filterBody scm.Scmer
	if len(inputCols) == 1 {
		filterBody = scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), paramSyms[0], getAssocExprs[0]})
	} else {
		parts := make([]scm.Scmer, 1+len(inputCols))
		parts[0] = scm.NewSymbol("and")
		for i := range inputCols {
			parts[1+i] = scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), paramSyms[i], getAssocExprs[i]})
		}
		filterBody = scm.NewSlice(parts)
	}
	columns = scm.NewSlice(filterColElems)
	filter = scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(filterParams)}, filterBody))
	access, values = compiledScanAccessExpressions(columns, filter)
	return
}

// buildIncrementScan builds a scan expression that walks the keytable, matches rows
// by join key values from a trigger dict (OLD or NEW), and calls the $increment:
// closure to update the proxy's cached value in-place. No shard rebuild needed.
// All generated maintenance bodies run in buildFKProc's four-argument frame;
// resolve and scan their targets with the actual native tx, never the session.
func buildIncrementScan(target scm.Scmer, targetTable, colName string, ref scanJoinInfo, dictSym string, deltaExpr scm.Scmer, negate bool) scm.Scmer {
	accessSchema, accessValues, filterCols, filter := buildKeytableScanFilter(targetTable, ref.srcCols, ref.inputCols, ref.joinBoundaries, dictSym)

	// Compute value expression: deltaExpr or (- 0 deltaExpr) for negation
	var valueExpr scm.Scmer
	if negate {
		valueExpr = scm.NewSlice([]scm.Scmer{scm.NewSymbol("-"), scm.NewInt(0), deltaExpr})
	} else {
		valueExpr = deltaExpr
	}

	// Result columns: (list "$increment:colName")
	resultCols := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("$increment:" + colName)})

	// Fused callback: (lambda (acc $incr) (+ acc ($incr valueExpr)))
	mapReduceFn := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("acc"), scm.NewSymbol("$incr")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), scm.NewSymbol("acc"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("$incr"), valueExpr})}),
	})

	tableExpr := target
	return scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("scan"),
		scm.NewSymbol("tx"),
		tableExpr,
		accessSchema,
		accessValues,
		filterCols,
		filter,
		resultCols,
		mapReduceFn,
		scm.NewInt(0), scm.NewSymbol("+"), scm.NewBool(false),
	})
}

func mergeUniqueStrings(parts ...[]string) []string {
	if len(parts) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	result := make([]string, 0)
	for _, part := range parts {
		for _, item := range part {
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			result = append(result, item)
		}
	}
	return result
}

func scanRelevantSourceCols(ref scanJoinInfo, srcTable *table) []string {
	if ref.unknownReads {
		// Legacy/opaque access plans must not suppress a relevant mutation based
		// on an incomplete residual readset. Selective target keys remain usable.
		return nil
	}
	result := mergeUniqueStrings(ref.condCols, ref.mapCols)
	if srcTable == nil {
		return result
	}

	// Trigger rows do not materialize runtime-computed columns. If a scan reads
	// one, comparing OLD/NEW for that column would therefore compare nil with nil
	// and incorrectly suppress the dependency trigger. Expand it to the physical
	// source columns that can change its value. The traversal is transitive and
	// cycle-safe so nested lookup and ordered caches keep their invalidation edge.
	seen := make(map[string]bool, len(result))
	for i := 0; i < len(result); i++ {
		name := result[i]
		if seen[name] {
			continue
		}
		seen[name] = true
		for _, col := range srcTable.Columns {
			if col.Name != name || !isRuntimeComputedColumn(col) {
				continue
			}
			result = mergeUniqueStrings(result, col.ComputorInputCols, col.OrcSortCols, col.OrcFilterCols, col.OrcMapCols)
			break
		}
	}
	return result
}

func buildColsChangedExpr(cols []string) scm.Scmer {
	if len(cols) == 0 {
		return scm.NewBool(true)
	}
	checks := make([]scm.Scmer, len(cols))
	for i, col := range cols {
		// Match sameUpdateValue: NULL has its own stored presence, while
		// non-NULL inputs retain Scheme's existing coercing/content equality.
		// This is a value-change guard, not the computor's filter equality.
		checks[i] = scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("or"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("not"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), fkGetAssocExpr("OLD", col)}),
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), fkGetAssocExpr("NEW", col)}),
				}),
			}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("not"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), fkGetAssocExpr("OLD", col), fkGetAssocExpr("NEW", col)}),
			}),
		})
	}
	if len(checks) == 1 {
		return checks[0]
	}
	parts := make([]scm.Scmer, 1+len(checks))
	parts[0] = scm.NewSymbol("or")
	copy(parts[1:], checks)
	return scm.NewSlice(parts)
}

func wrapUpdateBodyWithRelevantChangeGuard(body scm.Scmer, cols []string) scm.Scmer {
	if len(cols) == 0 {
		return body
	}
	return scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("if"),
		buildColsChangedExpr(cols),
		body,
		scm.NewBool(true),
	})
}

// buildIncrementalBody constructs the trigger body for incremental aggregate
// updates. For AfterInsert it adds the delta, for AfterUpdate it subtracts
// OLD and adds NEW. AfterDelete subtracts OLD. All three paths
// must use the same compiled equality contract as the source scan.
func buildIncrementalBody(target scm.Scmer, targetTable, colName string, ref scanJoinInfo, mapCols, mapReduceFn scm.Scmer, timing TriggerTiming) scm.Scmer {
	switch timing {
	case AfterInsert:
		deltaExpr := extractDeltaExpr(mapCols, mapReduceFn, "NEW")
		return buildIncrementScan(target, targetTable, colName, ref, "NEW", deltaExpr, false)
	case AfterUpdate:
		// Build runtime check: if group key unchanged → $increment, else → invalidate.
		// When the group key changes, keytable rows may be created/deleted by the
		// cleanup trigger, making the old $increment targets stale. Full invalidation
		// lets the next query recompute correctly.
		oldDelta := extractDeltaExpr(mapCols, mapReduceFn, "OLD")
		newDelta := extractDeltaExpr(mapCols, mapReduceFn, "NEW")
		incrementBody := scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			buildIncrementScan(target, targetTable, colName, ref, "OLD", oldDelta, true),
			buildIncrementScan(target, targetTable, colName, ref, "NEW", newDelta, false),
		})
		invalidateBody := scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("invalidatecolumn"),
			target,
			scm.NewString(colName),
			scm.NewSymbol("tx"),
		})
		// Build (and (equal? (get_assoc "OLD" "srcCol1") (get_assoc "NEW" "srcCol1")) ...)
		keyEqualChecks := make([]scm.Scmer, len(ref.srcCols))
		for i, col := range ref.srcCols {
			keyEqualChecks[i] = scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("equal?"),
				fkGetAssocExpr("OLD", col),
				fkGetAssocExpr("NEW", col),
			})
		}
		var keyUnchanged scm.Scmer
		if len(keyEqualChecks) == 1 {
			keyUnchanged = keyEqualChecks[0]
		} else {
			parts := make([]scm.Scmer, 1+len(keyEqualChecks))
			parts[0] = scm.NewSymbol("and")
			copy(parts[1:], keyEqualChecks)
			keyUnchanged = scm.NewSlice(parts)
		}
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("if"),
			keyUnchanged,
			incrementBody,
			invalidateBody,
		})
	case AfterDelete:
		// Incremental subtraction: subtract OLD delta from cached aggregate.
		// The COUNT column on the keytable naturally tracks group membership;
		// when COUNT reaches 0, HAVING (COUNT > 0) excludes the empty group.
		// The keytable cleanup trigger (priority 90) removes the row entirely.
		oldDelta := extractDeltaExpr(mapCols, mapReduceFn, "OLD")
		return buildIncrementScan(target, targetTable, colName, ref, "OLD", oldDelta, true)
	default:
		// Fallback: full invalidation.
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("invalidatecolumn"),
			target,
			scm.NewString(colName),
			scm.NewSymbol("tx"),
		})
	}
}

// buildInvalidateScan builds a scan expression that walks the keytable, matches rows
// by join key values from a trigger dict (OLD or NEW), and invokes $invalidate: closures.
func buildInvalidateScan(target scm.Scmer, targetTable, colName string, srcCols, inputCols []string, boundaries []ScanBoundary, dictSym string) scm.Scmer {
	accessSchema, accessValues, filterCols, filter := buildKeytableScanFilter(targetTable, srcCols, inputCols, boundaries, dictSym)

	// Build result col list: '("$invalidate:colName")
	invColName := "$invalidate:" + colName

	tableExpr := target
	return scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("scan"),
		scm.NewSymbol("tx"),
		tableExpr,
		accessSchema,
		accessValues,
		filterCols,
		filter,
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString(invColName)}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("acc"), scm.NewSymbol("$inv")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"),
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("$inv")}), scm.NewSymbol("acc")})}),
		scm.NewNil(), scm.NewNil(), scm.NewBool(false),
	})
}

// buildSelectiveInvalidationBody constructs the trigger body for selective cache
// invalidation. For AfterInsert/AfterDelete it scans with NEW/OLD respectively.
// For AfterUpdate it scans both OLD and NEW to invalidate both old and new group keys.
func buildSelectiveInvalidationBody(target scm.Scmer, targetTable, colName string, srcCols, inputCols []string, boundaries []ScanBoundary, timing TriggerTiming) scm.Scmer {
	switch timing {
	case AfterInsert:
		return buildInvalidateScan(target, targetTable, colName, srcCols, inputCols, boundaries, "NEW")
	case AfterDelete:
		return buildInvalidateScan(target, targetTable, colName, srcCols, inputCols, boundaries, "OLD")
	case AfterUpdate:
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			buildInvalidateScan(target, targetTable, colName, srcCols, inputCols, boundaries, "OLD"),
			buildInvalidateScan(target, targetTable, colName, srcCols, inputCols, boundaries, "NEW"),
		})
	default:
		// Fallback: full invalidation
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("invalidatecolumn"),
			target,
			scm.NewString(colName),
			scm.NewSymbol("tx"),
		})
	}
}

func buildInvalidateORCScan(target scm.Scmer, targetTable, colName string, sortCols, srcCols, inputCols []string, boundaries []ScanBoundary, dictSym string) scm.Scmer {
	accessSchema, accessValues, filterCols, filter := buildKeytableScanFilter(targetTable, srcCols, inputCols, boundaries, dictSym)
	resultCols := make([]scm.Scmer, 1+len(sortCols))
	resultCols[0] = scm.NewSymbol("list")
	mapParams := make([]scm.Scmer, len(sortCols))
	for i, col := range sortCols {
		resultCols[1+i] = scm.NewString(col)
		mapParams[i] = scm.NewSymbol(targetTable + "." + col)
	}
	var sortKeyExpr scm.Scmer
	if len(sortCols) == 1 {
		sortKeyExpr = mapParams[0]
	} else {
		parts := make([]scm.Scmer, 1+len(mapParams))
		parts[0] = scm.NewSymbol("list")
		copy(parts[1:], mapParams)
		sortKeyExpr = scm.NewSlice(parts)
	}
	tblExpr := target
	mapReduceParams := append([]scm.Scmer{scm.NewSymbol("acc")}, mapParams...)
	mapReduceBody := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("begin"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidateorc"), tblExpr, scm.NewString(colName), sortKeyExpr}),
		scm.NewSymbol("acc"),
	})
	return scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("scan"),
		scm.NewSymbol("tx"),
		tblExpr,
		accessSchema,
		accessValues,
		filterCols,
		filter,
		scm.NewSlice(resultCols),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(mapReduceParams), mapReduceBody}),
		scm.NewNil(), scm.NewNil(), scm.NewBool(false),
	})
}

func buildSelectiveORCInvalidationBody(target scm.Scmer, targetTable, colName string, sortCols, srcCols, inputCols []string, boundaries []ScanBoundary, timing TriggerTiming) scm.Scmer {
	switch timing {
	case AfterInsert:
		return buildInvalidateORCScan(target, targetTable, colName, sortCols, srcCols, inputCols, boundaries, "NEW")
	case AfterDelete:
		return buildInvalidateORCScan(target, targetTable, colName, sortCols, srcCols, inputCols, boundaries, "OLD")
	case AfterUpdate:
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("begin"),
			buildInvalidateORCScan(target, targetTable, colName, sortCols, srcCols, inputCols, boundaries, "OLD"),
			buildInvalidateORCScan(target, targetTable, colName, sortCols, srcCols, inputCols, boundaries, "NEW"),
		})
	default:
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("invalidatecolumn"),
			target,
			scm.NewString(colName),
			scm.NewSymbol("tx"),
		})
	}
}

func dependencyTriggerName(prefix string, target *table, column string, refIndex int, source *table, timing TriggerTiming) string {
	name := prefix + target.Name + ":" + column
	if refIndex >= 0 {
		name += "|scan" + strconv.Itoa(refIndex)
	}
	return name + "|" + source.Name + "|" + timing.String()
}

// The current native computation definition owns cleanup code. In particular,
// restored generated procedures must not retain an obsolete public DROP ABI.
// This compiler only resolves metadata names; it does not scan user rows or
// inspect/rewrite the previous executable or quoted payloads.
func (t *table) dependencyCleanupProgram(name string, refs []scanJoinInfo, ordered bool) scm.Scmer {
	prefix := ".cache:"
	if ordered {
		prefix = ".orcdep:"
	}
	var removals []systemTriggerRemoval
	seen := make(map[string]bool)
	appendRemoval := func(schema, name string) {
		key := schema + "\x00" + name
		if !seen[key] {
			seen[key] = true
			removals = append(removals, systemTriggerRemoval{schema, name})
		}
	}
	for index, ref := range refs {
		db := GetDatabase(ref.schema)
		if db == nil {
			continue
		}
		source := ref.sourceRef().resolve(nil)
		if source == nil || source == t {
			continue
		}
		for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
			appendRemoval(ref.schema, dependencyTriggerName(prefix, t, name, index, source, timing))
		}
		appendRemoval(ref.schema, dependencyTriggerName(prefix, t, name, -1, source, AfterInvalidate))
		if !ordered && strings.HasPrefix(t.Name, ".") {
			appendRemoval(ref.schema, dependencyTriggerName(prefix, t, name, -1, source, AfterDropTable))
		}
	}
	return compileSystemTriggerRemovals(removals)
}

func registerInvalidationPropagationTrigger(prefix string, srcTable, targetTable *table, colName string, acquire func(*TxContext) bool, release func()) string {
	triggerName := dependencyTriggerName(prefix, targetTable, colName, -1, srcTable, AfterInvalidate)
	targetKey := targetTable.schema.Name + "\x00" + targetTable.Name + "\x00" + colName
	propagationAcquire := func(tx *TxContext) bool {
		if tx != nil {
			tx.mu.Lock()
			visited := tx.invalidationVisited[targetKey]
			tx.mu.Unlock()
			if visited {
				return false
			}
		}
		return acquire(tx)
	}
	if srcTable.reuseComputeDependencyTrigger(triggerName, targetTable, propagationAcquire, release) {
		return triggerName
	}
	canonicalTarget := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("table"),
		scm.NewString(targetTable.schema.Name), scm.NewBool(false),
		targetTable.nativeAddressExpression(), scm.NewBool(false),
		scm.NewSymbol("tx")})
	buildBody := func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("invalidatecolumn"), target, scm.NewString(colName), scm.NewSymbol("tx")})
	}
	recipe := nativeGeneratedCacheRecipe(srcTable, targetTable, triggerName, AfterInvalidate, colName, buildBody)
	srcTable.installComputeDependencyTrigger(TriggerDescription{
		Name:         triggerName,
		Timing:       AfterInvalidate,
		IsSystem:     true,
		Priority:     100,
		Func:         buildFKProc(buildBody(canonicalTarget)),
		nativeRecipe: recipe,
		cacheTarget:  targetTable,
		Acquire:      propagationAcquire,
		Release:      release,
	})
	return triggerName
}

// reuseComputeDependencyTrigger rebinds current generated code without repeating
// compilation. Restored dependency guards may omit columns learned by a newer
// analyzer, so they remain inert until installComputeDependencyTrigger replaces
// the entire compiled description. Callers serialize registration with schemalock.
func (t *table) reuseComputeDependencyTrigger(name string, target *table, acquire func(*TxContext) bool, release func()) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.Triggers {
		trigger := &t.Triggers[i]
		if trigger.Name == name {
			if !trigger.IsSystem {
				panic("dependency trigger name collides with a user definition")
			}
			if trigger.needsRegeneration || trigger.nativeRecipe == nil || trigger.cacheTarget != target ||
				trigger.nativeRecipe.kind != nativeGeneratedCache || trigger.nativeRecipe.source != t ||
				trigger.nativeRecipe.name != trigger.Name || trigger.nativeRecipe.timing != trigger.Timing ||
				nativeGeneratedColumn(target, trigger.nativeRecipe.column.Name) != trigger.nativeRecipe.column {
				return false
			}
			target.rememberCacheTriggerSource(t)
			trigger.cacheTarget = target
			trigger.Acquire = acquire
			trigger.Release = release
			return true
		}
	}
	return false
}

func (t *table) installComputeDependencyTrigger(trigger TriggerDescription) {
	if trigger.nativeGeneratedBinding != nil || trigger.nativeGeneratedOwner != nil {
		panic("native generated event binding cannot be published")
	}
	// Compile outside the table lock, just like AddTrigger. Replacing the whole
	// description also discards obsolete FuncPlan, native and vectorized bodies.
	finalizeTriggerCompilation(&trigger)
	t.mu.Lock()
	defer t.mu.Unlock()
	release := t.admitTriggerMutationLocked(trigger.Name, trigger.IsSystem, trigger.Timing)
	defer release()
	for i := range t.Triggers {
		if t.Triggers[i].Name == trigger.Name {
			if !t.Triggers[i].IsSystem {
				panic("dependency trigger name collides with a user definition")
			}
			// Generated dependency triggers keep their fixed priority and original
			// slot; concurrent readers see either complete immutable description.
			trigger.cacheTarget.rememberCacheTriggerSource(t)
			t.Triggers[i] = trigger
			t.refreshTriggerMemoryLocked()
			return
		}
	}
	t.insertTriggerLocked(trigger)
}

// registerComputeTriggers installs AfterInsert/AfterUpdate/AfterDelete triggers
// on source tables so that changes automatically invalidate the computed column.
// AfterInvalidate edges propagate changes through nested computed caches. It also
// installs AfterDropTable so that dropping a source table cascades to the target.
func (t *table) registerComputeTriggers(name string, computor scm.Scmer) {
	t.registerComputeTriggersWithRefs(name, computor, extractScanJoinInfo(computor), computeSources{})
}

func (t *table) registerComputeTriggersWithRefs(name string, computor scm.Scmer, refs []scanJoinInfo, sources computeSources) {
	targetSchema := t.schema.Name
	var targetColumn *column
	for _, col := range t.Columns {
		if col.Name == name {
			targetColumn = col
			break
		}
	}
	if targetColumn == nil {
		panic("computed trigger target column does not exist: " + t.Name + "." + name)
	}
	acquireTarget := func(_ *TxContext) bool { return t.acquireColumnCacheUse(targetColumn) }
	releaseTarget := func() { t.releaseColumnCacheUse(targetColumn) }
	// Collect trigger names placed on source tables for self-cleanup
	type triggerRef struct{ schema, name string }
	var registeredNames []triggerRef
	registeredInvalidationSources := make(map[*table]bool)
	// The current delta builder consumes the first scan for a source. Multiple
	// occurrences have distinct predicates/mappers and retain invalidation.
	sourceScanCount := make(map[tableRef]int, len(refs))
	for _, ref := range refs {
		sourceScanCount[ref.sourceRef()]++
	}
	for refIdx, ref := range refs {
		srcTable := sources.resolve(ref.sourceRef())
		if srcTable == nil {
			continue
		}
		// skip self-referencing triggers
		if srcTable == t {
			continue
		}

		// Resolve qualified lambda parameters before using them as physical
		// target-table scan columns. Unknown inputs require full invalidation.
		inputCols, validInputCols := t.resolveComputeInputCols(ref.inputCols)
		if validInputCols {
			ref.inputCols = inputCols
		}
		// Determine trigger bodies: selective if join pairs are available
		// Computed-index boundaries may name expressions absent from OLD/NEW.
		// Such keys cannot drive selective invalidation; invalidate the entire
		// target column while retaining the physical source readset.
		sourceCols, validSourceCols := srcTable.resolveComputeInputCols(ref.srcCols)
		if validSourceCols {
			ref.srcCols = sourceCols
		}
		selective := validInputCols && validSourceCols && len(ref.srcCols) > 0 && len(ref.srcCols) == len(ref.inputCols) &&
			srcTable.computeMaintenanceStoredColumns(ref.srcCols) && t.computeMaintenanceStoredColumns(ref.inputCols)
		relevantCols := scanRelevantSourceCols(ref, srcTable)

		// Check if this scan is an additive aggregate eligible for incremental update.
		var scanNode []scm.Scmer
		incremental := false
		if selective {
			scanNode = sources.directComputorScan(computor, ref.sourceRef())
			if scanNode != nil && sourceScanCount[ref.sourceRef()] == 1 && ref.completeEqualityJoins && isAdditiveAggregate(scanNode) &&
				additiveDeltaMapperSupported(scanNode, srcTable, computor) {
				incremental = true
			}
		}

		for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
			triggerName := dependencyTriggerName(".cache:", t, name, refIdx, srcTable, timing)
			if !srcTable.reuseComputeDependencyTrigger(triggerName, t, acquireTarget, releaseTarget) {
				buildBody := func(target scm.Scmer) scm.Scmer {
					var body scm.Scmer
					if incremental && timing != AfterInvalidate {
						// scan layout: [fn, tx, table, accessSchema, accessValues,
						// filterCols, filter, mapCols, mapreduce, ...]
						mapColsIdx, mapReduceIdx := 7, 8
						tblExpr := target
						if isConstantOneAggregate(scanNode[mapReduceIdx]) {
							body = scm.NewSlice([]scm.Scmer{
								scm.NewSymbol("invalidatecolumn"),
								tblExpr,
								scm.NewString(name),
								scm.NewSymbol("tx"),
							})
						} else {
							body = buildIncrementalBody(target, t.Name, name, ref, scanNode[mapColsIdx], scanNode[mapReduceIdx], timing)
						}
					} else if selective {
						// A scalar/lookup computor with analyzable equality keys defines an
						// exact reverse mapping from the changed source key to cache rows.
						// Preserve that subset; $invalidate batches record IDs and applies
						// the invalidations only after the maintenance scan releases locks.
						body = buildSelectiveInvalidationBody(target, t.Name, name, ref.srcCols, ref.inputCols, ref.joinBoundaries, timing)
					} else {
						// Opaque scans have no proven reverse mapping. They must retain the
						// complete invalidation fallback for correctness.
						tblExpr := target
						body = scm.NewSlice([]scm.Scmer{
							scm.NewSymbol("invalidatecolumn"),
							tblExpr,
							scm.NewString(name),
							scm.NewSymbol("tx"),
						})
					}
					if timing == AfterUpdate {
						body = wrapUpdateBodyWithRelevantChangeGuard(body, relevantCols)
					}
					return body
				}
				recipe := nativeGeneratedCacheRecipe(srcTable, t, triggerName, timing, name, buildBody)
				body := buildBody(scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(targetSchema), scm.NewBool(false), t.nativeAddressExpression(), scm.NewBool(false), scm.NewSymbol("tx")}))
				srcTable.installComputeDependencyTrigger(TriggerDescription{
					Name:         triggerName,
					Timing:       timing,
					IsSystem:     true,
					Priority:     100,
					Func:         buildFKProc(body),
					nativeRecipe: recipe,
					cacheTarget:  t,
					Acquire:      acquireTarget,
					Release:      releaseTarget,
				})
			}
			registeredNames = append(registeredNames, triggerRef{ref.schema, triggerName})
		}
		if !registeredInvalidationSources[srcTable] {
			registeredInvalidationSources[srcTable] = true
			triggerName := registerInvalidationPropagationTrigger(
				".cache:", srcTable, t, name, acquireTarget, releaseTarget)
			registeredNames = append(registeredNames, triggerRef{ref.schema, triggerName})
		}
		// AfterDropTable: when source table is dropped, drop the target table too
		// Only for internal temp tables (dot-prefixed) — never drop user base tables
		if strings.HasPrefix(t.Name, ".") {
			dropTriggerName := dependencyTriggerName(".cache:", t, name, -1, srcTable, AfterDropTable)
			dropExists := false
			for _, tr := range srcTable.Triggers {
				if tr.Name == dropTriggerName {
					dropExists = true
					break
				}
			}
			if !dropExists {
				srcTable.AddTrigger(TriggerDescription{
					Name:     dropTriggerName,
					Timing:   AfterDropTable,
					IsSystem: true,
					Priority: 100,
					Func: buildFKProc(scm.NewSlice([]scm.Scmer{
						scm.NewSymbol("droptable"),
						scm.NewString(targetSchema),
						scm.NewString(t.Name),
						scm.NewBool(true),
						fkTxExpr(),
					})),
					cacheTarget: t,
					Acquire:     acquireTarget,
					Release:     releaseTarget,
				})
			} else {
				srcTable.SetTriggerTarget(dropTriggerName, t, acquireTarget, releaseTarget)
			}
			registeredNames = append(registeredNames, triggerRef{ref.schema, dropTriggerName})
		}
	}
	if !targetColumn.RuntimeOnly && !t.RuntimeOnly && t.PersistencyMode != Cache && t.PersistencyMode != Memory {
		local := len(registeredInvalidationSources) > 0 && t.schema.localLookupCheckpoints()
		for source := range registeredInvalidationSources {
			local = local && source.schema == t.schema
		}
		if local && sources.loading != nil {
			for source := range registeredInvalidationSources {
				sources.dependents[source] = append(sources.dependents[source], storedLookupTarget{t, targetColumn})
			}
		}
		targetColumn.storedLookup.Store(local)
	}
	// Register self-cleanup on target table: when this keytable is dropped,
	// remove all triggers we placed on source tables.
	if len(registeredNames) > 0 {
		selfCleanupName := ".self_cleanup:" + t.Name + ":" + name
		exists := false
		for _, tr := range t.Triggers {
			if tr.Name == selfCleanupName {
				exists = true
				break
			}
		}
		if !exists {
			t.AddTrigger(TriggerDescription{
				Name:     selfCleanupName,
				Timing:   AfterDropTable,
				IsSystem: true,
				Priority: 50,
				Func:     t.dependencyCleanupProgram(name, refs, false),
			})
		}
	}
}

func (t *table) registerORCDependencyTriggers(name string, col *column, refs []scanJoinInfo) {
	if len(refs) == 0 {
		return
	}
	targetSchema := t.schema.Name
	acquireTarget := func(_ *TxContext) bool { return t.acquireColumnCacheUse(col) }
	releaseTarget := func() { t.releaseColumnCacheUse(col) }
	type triggerRef struct{ schema, name string }
	var registeredNames []triggerRef
	registeredInvalidationSources := make(map[*table]bool)
	for refIdx, ref := range refs {
		srcDB := GetDatabase(ref.schema)
		if srcDB == nil {
			continue
		}
		srcTable := ref.sourceRef().resolve(nil)
		if srcTable == nil {
			continue
		}
		inputCols, validInputCols := t.resolveComputeInputCols(ref.inputCols)
		if validInputCols {
			ref.inputCols = inputCols
		}
		// Computed-index boundaries may name expressions absent from OLD/NEW.
		// Such keys cannot drive selective invalidation; invalidate the entire
		// target column while retaining the physical source readset.
		sourceCols, validSourceCols := srcTable.resolveComputeInputCols(ref.srcCols)
		if validSourceCols {
			ref.srcCols = sourceCols
		}
		selective := validInputCols && validSourceCols && len(ref.srcCols) > 0 && len(ref.srcCols) == len(ref.inputCols)
		relevantCols := scanRelevantSourceCols(ref, srcTable)
		for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
			triggerName := dependencyTriggerName(".orcdep:", t, name, refIdx, srcTable, timing)
			if srcTable.reuseComputeDependencyTrigger(triggerName, t, acquireTarget, releaseTarget) {
				continue
			}
			buildBody := func(target scm.Scmer) scm.Scmer {
				tblExpr := target
				body := scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("invalidatecolumn"),
					tblExpr,
					scm.NewString(name),
					scm.NewSymbol("tx"),
				})
				if selective {
					body = buildSelectiveORCInvalidationBody(target, t.Name, name, col.OrcSortCols, ref.srcCols, ref.inputCols, ref.joinBoundaries, timing)
				}
				if timing == AfterUpdate {
					body = wrapUpdateBodyWithRelevantChangeGuard(body, relevantCols)
				}
				return body
			}
			recipe := nativeGeneratedCacheRecipe(srcTable, t, triggerName, timing, name, buildBody)
			body := buildBody(scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(targetSchema), scm.NewBool(false), t.nativeAddressExpression(), scm.NewBool(false), scm.NewSymbol("tx")}))
			srcTable.installComputeDependencyTrigger(TriggerDescription{
				Name:         triggerName,
				Timing:       timing,
				IsSystem:     true,
				Priority:     100,
				Func:         buildFKProc(body),
				nativeRecipe: recipe,
				cacheTarget:  t,
				Acquire:      acquireTarget,
				Release:      releaseTarget,
			})
			if srcTable != t {
				registeredNames = append(registeredNames, triggerRef{ref.schema, triggerName})
			}
		}
		if srcTable != t && !registeredInvalidationSources[srcTable] {
			registeredInvalidationSources[srcTable] = true
			triggerName := registerInvalidationPropagationTrigger(
				".orcdep:", srcTable, t, name, acquireTarget, releaseTarget)
			registeredNames = append(registeredNames, triggerRef{ref.schema, triggerName})
		}
	}
	if len(registeredNames) == 0 {
		return
	}
	selfCleanupName := ".orcdep_cleanup:" + t.Name + ":" + name
	exists := false
	for _, tr := range t.Triggers {
		if tr.Name == selfCleanupName {
			exists = true
			break
		}
	}
	if exists {
		return
	}
	t.AddTrigger(TriggerDescription{
		Name:     selfCleanupName,
		Timing:   AfterDropTable,
		IsSystem: true,
		Priority: 50,
		Func:     t.dependencyCleanupProgram(name, refs, true),
	})
}

func (t *table) removeORCDependencyTriggers(name string) {
	prefix := ".orcdep:" + t.Name + ":" + name + "|"
	for _, srcTable := range t.schema.tables.GetAll() {
		changed := false
		newTriggers := make([]TriggerDescription, 0, len(srcTable.Triggers))
		for _, tr := range srcTable.Triggers {
			if tr.IsSystem && strings.HasPrefix(tr.Name, prefix) {
				changed = true
				continue
			}
			newTriggers = append(newTriggers, tr)
		}
		if changed {
			srcTable.Triggers = newTriggers
			srcTable.refreshTriggerMemoryLocked()
		}
	}
	cleanupName := ".orcdep_cleanup:" + t.Name + ":" + name
	changed := false
	newTriggers := make([]TriggerDescription, 0, len(t.Triggers))
	for _, tr := range t.Triggers {
		if tr.IsSystem && tr.Name == cleanupName {
			changed = true
			continue
		}
		newTriggers = append(newTriggers, tr)
	}
	if changed {
		t.Triggers = newTriggers
		t.refreshTriggerMemoryLocked()
	}
}

// removeComputeTriggers removes all cache invalidation triggers for a given
// computed column from all tables in the same database.
func (t *table) removeComputeTriggers(name string) {
	prefix := ".cache:" + t.Name + ":" + name + "|"
	for _, srcTable := range t.schema.tables.GetAll() {
		changed := false
		newTriggers := make([]TriggerDescription, 0, len(srcTable.Triggers))
		for _, tr := range srcTable.Triggers {
			if tr.IsSystem && strings.HasPrefix(tr.Name, prefix) {
				changed = true
				continue
			}
			newTriggers = append(newTriggers, tr)
		}
		if changed {
			srcTable.mu.Lock()
			srcTable.Triggers = newTriggers
			srcTable.refreshTriggerMemoryLocked()
			srcTable.mu.Unlock()
		}
	}
}

func slicesEqual(a, b []string) bool {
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

// Request preparation hints never change the canonical value recipe.
func computeColumnSignatureEqual(c *column, inputCols []string, computor scm.Scmer) bool {
	return slicesEqual(c.ComputorInputCols, inputCols) && scm.Equal(c.Computor, computor)
}

func boolSlicesEqual(a, b []bool) bool {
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
