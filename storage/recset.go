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
import "slices"
import "math"
import "time"
import "runtime/debug"
import "sort"
import "strings"
import "sync/atomic"
import "unsafe"
import "github.com/launix-de/memcp/scm"

// TagRecSet is the custom Scmer tag for query-local RecSet handles.
const TagRecSet = 102

// TagRecSetOrder is an internal, query-local scan criterion. It exposes the
// exact order selected by operators such as recmap_order_recset without
// turning physical row IDs into persistent values or public SQL columns.
const TagRecSetOrder = 107

type recSetOrder struct {
	ranks map[*storageShard]map[uint32]int64
}

func (o *recSetOrder) rank(shard *storageShard, recid uint32) (int64, bool) {
	if o == nil {
		return 0, false
	}
	rank, ok := o.ranks[shard][recid]
	return rank, ok
}

// recSetShard is one shard's contribution to a query-local RecSet, in one of
// three kinds (see recSetRepresentation in recset_representation.go).
//
// INVARIANT: for recSetRanges and recSetPositive, data is always sorted
// ascending — recSetRanges as non-overlapping, non-adjacent (base,count)
// pairs ordered by base; recSetPositive as a deduplicated ascending id list.
// This is not incidental: every constructor (recSetShardBuilder.finish(),
// newRecSetShardFromSortedIDs, and every union/intersect result builder in
// recset_representation.go) either scans/merges its inputs in ascending
// order by construction or is fed a precondition-documented pre-sorted
// input, and recSetShardBuilder.finish()'s positive path additionally
// enforces it with an explicit sort as a guard. The entire point of
// maintaining this is that every merge/intersect algorithm operating on
// recSetShards (unionSortedRanges, intersectSortedRanges, unionSortedLists,
// intersectSortedLists, intersectRangesWithList, intersectRangesWithBitmap,
// intersectListWithBitmap, ...) is a linear two-pointer/N-way sweep, not a
// per-element binary search or O(n*m) scan — that only works because both
// operands are already ordered. A shard reaching those algorithms out of
// order would silently corrupt them rather than fail loudly, so this
// invariant must never be broken by a future constructor.
type recSetShard struct {
	shard    *storageShard
	kind     recSetRepresentation
	universe uint32
	data     []uint32
	used     uint32
	count    int64
}

func (s *recSetShard) contains(recid uint32) bool {
	if s == nil || recid >= s.universe {
		return false
	}
	switch s.kind {
	case recSetRanges:
		return s.rangesContains(recid)
	case recSetPositive:
		return sortedUint32Contains(s.listedValues(), recid)
	case recSetBitmap:
		return s.data[recid>>5]&(uint32(1)<<(recid&31)) != 0
	default:
		return false
	}
}

// forEachVisibleRun walks part via forEachRange, splitting each range into
// maximal runs of currently-visible rows (below visibleUpper, and neither
// deleted nor tx-invisible), and calls onRun(base, count) once per such
// run — the natural granularity for a bulk column read (GetValueRange)
// instead of one GetValue call per row. Visibility is still checked one row
// at a time (that was never avoidable — it's a property check, not a column
// read, and doesn't get any cheaper by batching); what this saves is the
// column reads inside onRun, which can cover however many consecutive rows
// happen to be visible in a row, often the whole run for a recSetRanges
// shard with no deletions in flight.
func (t *storageShard) forEachVisibleRun(part *recSetShard, visibleUpper uint32, acidMode bool, currentTx *TxContext, onRun func(base, count uint32) bool) {
	cont := true
	part.forEachRange(func(base, count uint32) bool {
		end := base + count
		if base >= visibleUpper {
			return true
		}
		if end > visibleUpper {
			end = visibleUpper
		}
		var runStart uint32
		haveRun := false
		for idx := base; idx < end; idx++ {
			visible := true
			if acidMode {
				visible = currentTx.IsVisible(t, idx)
			} else if t.deletions.Get(uint(idx)) {
				visible = false
			}
			if visible {
				if !haveRun {
					runStart = idx
					haveRun = true
				}
				continue
			}
			if haveRun {
				if !onRun(runStart, idx-runStart) {
					cont = false
					return false
				}
				haveRun = false
			}
		}
		if haveRun {
			if !onRun(runStart, end-runStart) {
				cont = false
				return false
			}
		}
		return cont
	})
}

// recSet is a query-local, non-persistent set of candidate record IDs for one
// table. It is intentionally table-shaped so the planner can replace repeated
// scans of the same filtered base relation with scans of this value.
//
// A RecSet deliberately does not own transaction, session, cancellation, or
// visibility state. scan_recset constructs it during one query after applying
// that query's visibility rules, and every later storage operation receives the
// same query transaction explicitly. The ordinary scan path then applies
// visibility again while consuming the candidates. Keeping execution state out
// of this immutable value prevents a nil transaction from silently acquiring an
// old context and makes RecSet algebra independent of the former GLS transport.
// RecSets must never be persisted or reused across queries.
type recSet struct {
	table  *table
	shards []recSetShard
	count  int64
	// order is immutable query-local metadata for an exact ordered window.
	// Ordinary RecSet constructors and set algebra leave it nil: membership
	// operations are sets and must not accidentally promise an output order.
	order *recSetOrder
}

func NewRecSetScmer(rs *recSet) scm.Scmer {
	return scm.NewCustom(TagRecSet, unsafe.Pointer(rs))
}

func RecSetFromScmer(s scm.Scmer) *recSet {
	return (*recSet)(s.Custom(TagRecSet))
}

func (r *recSet) String() string {
	if r == nil || r.table == nil {
		return "(recset nil)"
	}
	return fmt.Sprintf("(recset %q %q %d)", r.table.schema.Name, r.table.Name, r.count)
}

func (r *recSet) shardEntry(shard *storageShard) *recSetShard {
	if r == nil || shard == nil || r.table != shard.t {
		return nil
	}
	for i := range r.shards {
		rs := &r.shards[i]
		if rs.shard == shard {
			return rs
		}
	}
	return nil
}

func (r *recSet) contains(shard *storageShard, recid uint32) bool {
	return r.shardEntry(shard).contains(recid)
}

// RecSet algebra combines immutable candidate IDs only. currentTx is an
// execution parameter for cancellation and per-session fanout limits; it is
// neither stored in the result nor consulted to reinterpret membership.
func recSetUnion(currentTx *TxContext, items []*recSet) *recSet {
	var base *table
	for _, rs := range items {
		if rs == nil || rs.table == nil {
			continue
		}
		if base == nil {
			base = rs.table
		} else if base != rs.table {
			panic("recset_union: all recsets must belong to the same table")
		}
	}
	result := &recSet{table: base}
	if base == nil {
		return result
	}

	byShard := make(map[*storageShard][]*recSetShard)
	for _, rs := range items {
		if rs == nil || rs.table == nil {
			continue
		}
		for i := range rs.shards {
			part := rs.shards[i]
			if part.count == 0 {
				continue
			}
			byShard[part.shard] = append(byShard[part.shard], &rs.shards[i])
		}
	}
	type shardUnionTask struct {
		shard *storageShard
		parts []*recSetShard
	}
	tasks := make([]shardUnionTask, 0, len(byShard))
	for shard, parts := range byShard {
		tasks = append(tasks, shardUnionTask{shard, parts})
	}

	// Each shard's combine is an independent, allocation-only computation
	// (no shard lock needed — the recSetShards involved are already-built,
	// query-local snapshots) costing on the order of 100µs-1ms; fanning out
	// via runFanoutTasks pays off even for a single mixed-kind shard, since
	// its own channel-dispatch overhead is roughly 1µs — well under 1% of a
	// single combine's cost, let alone many shards' worth done serially.
	values := make(chan recSetBuildResult, len(tasks))
	done := runFanoutTasks(currentTx, len(tasks), func(taskIndex int, _ bool) {
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetBuildResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			task := tasks[taskIndex]
			values <- recSetBuildResult{part: unionRecSetShards(task.shard, task.parts)}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)

	var buildErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if buildErr.r == nil {
				buildErr = msg.err
			}
			continue
		}
		if buildErr.r != nil {
			continue
		}
		result.count += msg.part.count
		result.shards = append(result.shards, msg.part)
	}
	if buildErr.r != nil {
		panic(buildErr)
	}

	sort.Slice(result.shards, func(i, j int) bool {
		return result.shards[i].shard.uuid.String() < result.shards[j].shard.uuid.String()
	})
	return result
}

func recSetIntersect(currentTx *TxContext, items []*recSet) *recSet {
	var base *table
	var order *recSetOrder
	for _, rs := range items {
		if rs == nil || rs.table == nil {
			continue
		}
		if order == nil {
			order = rs.order
		}
		if base == nil {
			base = rs.table
		} else if base != rs.table {
			panic("recset_intersect: all recsets must belong to the same table")
		}
	}
	// An intersection is a subset of every operand, so ranks from one ordered
	// operand remain valid for every retained row. Unions and differences do
	// not inherit order because they can add rows without a defined rank.
	result := &recSet{table: base, order: order}
	if base == nil || len(items) == 0 {
		return result
	}
	shards := base.ActiveShards()

	// See recSetUnion for why this is worth fanning out even for a single
	// shard: channel-dispatch overhead (~1µs) is under 1% of a single
	// combine's cost (~100µs-1ms).
	values := make(chan recSetBuildResult, len(shards))
	done := runFanoutTasks(currentTx, len(shards), func(taskIndex int, _ bool) {
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetBuildResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			shard := shards[taskIndex]
			parts := make([]*recSetShard, len(items))
			for i, rs := range items {
				if rs != nil {
					parts[i] = rs.shardEntry(shard)
				}
			}
			values <- recSetBuildResult{part: intersectRecSetShards(shard, parts)}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)

	var buildErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if buildErr.r == nil {
				buildErr = msg.err
			}
			continue
		}
		if buildErr.r != nil {
			continue
		}
		if msg.part.count > 0 {
			result.count += msg.part.count
			result.shards = append(result.shards, msg.part)
		}
	}
	if buildErr.r != nil {
		panic(buildErr)
	}
	// The serial loop this replaced preserved ActiveShards()'s deterministic
	// order implicitly; fanout results arrive in completion order instead,
	// so restore a stable order the same way recSetUnion does.
	sort.Slice(result.shards, func(i, j int) bool {
		return result.shards[i].shard.uuid.String() < result.shards[j].shard.uuid.String()
	})
	return result
}

// recSetDifference returns the records in the first RecSet which occur in none
// of the following RecSets. All operands must belong to the same base table.
func recSetDifference(currentTx *TxContext, items []*recSet) *recSet {
	if len(items) == 0 || items[0] == nil || items[0].table == nil {
		panic("recset_difference requires a non-empty list of recsets")
	}
	left := items[0]
	for _, rs := range items[1:] {
		if rs == nil || rs.table != left.table {
			panic("recset_difference: all recsets must belong to the same table")
		}
	}
	result := &recSet{table: left.table}
	values := make(chan recSetBuildResult, len(left.shards))
	done := runFanoutTasks(currentTx, len(left.shards), func(taskIndex int, _ bool) {
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetBuildResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			leftPart := &left.shards[taskIndex]
			exclusions := make([]*recSetShard, 0, len(items)-1)
			for _, rs := range items[1:] {
				if part := rs.shardEntry(leftPart.shard); part != nil && part.count > 0 {
					exclusions = append(exclusions, part)
				}
			}
			var excluded recSetShard
			if len(exclusions) > 0 {
				excluded = unionRecSetShards(leftPart.shard, exclusions)
			}
			values <- recSetBuildResult{part: differenceRecSetShards(leftPart.shard, leftPart, &excluded)}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)

	var buildErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if buildErr.r == nil {
				buildErr = msg.err
			}
			continue
		}
		if msg.part.count > 0 {
			result.count += msg.part.count
			result.shards = append(result.shards, msg.part)
		}
	}
	if buildErr.r != nil {
		panic(buildErr)
	}
	sort.Slice(result.shards, func(i, j int) bool {
		return result.shards[i].shard.uuid.String() < result.shards[j].shard.uuid.String()
	})
	return result
}

// recSetNot complements a RecSet against the rows visible to currentTx. Unlike
// the pure set operations above it therefore needs a storage scan. Building the
// universe through that ordinary scan path is essential: raw RecID inversion
// would resurrect deleted or transaction-invisible rows.
func recSetNot(currentTx *TxContext, item *recSet) *recSet {
	if item == nil || item.table == nil {
		panic("recset_not requires a recset with a base table")
	}
	visible := item.table.scanRecSet(currentTx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.NewBool(true)
	}))
	return recSetDifference(currentTx, []*recSet{visible, item})
}

// A scan boundary proves membership only in that exact RecSet. A union
// can restrict the scan while the residual still probes one of its branches.
// Keep one identity for the common fast path and test any other set normally.
func recSetBoundaryMatch(bounds scanAccess, backingTable *table) *recSet {
	indexBounds := newScanIndexBounds(bounds)
	for i := 0; i < indexBounds.len() && i < bounds.len(); i++ {
		if !matcherKindEqual(bounds.boundaryAnalyzer(i), RecSetMatcher) {
			continue
		}
		lower := bounds.boundValue(i, false)
		if lower.IsCustom(TagRecSet) {
			if set := RecSetFromScmer(lower); set != nil && set.table == backingTable {
				return set
			}
		}
	}
	return nil
}

func recSetContainsClosure(shard *storageShard, matched *recSet) *func(uint32, ...scm.Scmer) scm.Scmer {
	var cachedRecSet *recSet
	var cachedShard *recSetShard
	fn := func(recid uint32, args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsCustom(TagRecSet) {
			return scm.NewBool(false)
		}
		rs := RecSetFromScmer(args[0])
		if matched != nil && rs == matched {
			return scm.NewBool(true)
		}
		if rs != cachedRecSet {
			cachedRecSet = rs
			cachedShard = rs.shardEntry(shard)
		}
		return scm.NewBool(cachedShard.contains(recid))
	}
	return &fn
}

type recSetBuildResult struct {
	part recSetShard
	err  scanError
}

type recSetKeyResult struct {
	part int
	used int
	err  scanError
}

func (t *table) scanRecSet(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer) *recSet {
	atomic.StoreUint64(&t.lastAccessed, uint64(time.Now().UnixNano()))
	access, compiled := scanAccessFromScheme(accessSchema, accessValues, nil)
	if !compiled {
		panic("scan_recset received an invalid compiled access schema")
	}
	currentTx, columnInput, finishData := t.readDataContext(currentTx, access)
	defer finishData.release()
	access.columnInput = columnInput
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	// Restricted RecSets use filterToRecSet, not this complete-table path.
	// Never learn unique points, transaction-private views or restricted hooks.
	if (currentTx == nil || currentTx.Mode != TxACID) && !strings.HasPrefix(t.Name, ".") && !t.hasBoundUniquePoint(access) {
		access.feedback = bindFilterFeedback(access.schema, access.values)
		if access.feedback != nil {
			for i := 0; i < access.len(); i++ {
				if isScanPseudoColName(access.boundaryColumn(i)) {
					access.feedback = nil
					break
				}
			}
		}
		if access.feedback != nil {
			access.feedback.generation = t.plannerStatsToken.Load()
		}
	}
	result := &recSet{table: t}
	if access.impossible() {
		return result
	}

	var values chan recSetBuildResult
	done := t.iterateShardsParallel(currentTx, access, func(shards int) {
		values = make(chan recSetBuildResult, shards)
	}, func(shard *storageShard, solo bool, acquisitionFailure any) {
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetBuildResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			if acquisitionFailure != nil {
				panic(acquisitionFailure)
			}
			// Cancellation contract: check only at the scheduling boundary, before entering
			// the shard. Row execution runs atomically without cancellation checks.
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			values <- recSetBuildResult{
				part: shard.collectRecSet(access, conditionCols, condition, currentTx, ss),
			}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)

	var buildErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if buildErr.r == nil {
				buildErr = msg.err
			}
			continue
		}
		if buildErr.r != nil {
			continue
		}
		result.count += msg.part.count
		result.shards = append(result.shards, msg.part)
	}
	if buildErr.r != nil {
		panic(buildErr)
	}
	t.publishFilterFeedback(access.feedback)
	return result
}

func (t *storageShard) collectRecSet(access scanAccess, conditionCols []string, condition scm.Scmer, currentTx *TxContext, ss *scm.SessionState) recSetShard {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	conditionProgram := scm.PrepareSerialProc(condition)
	conditionAlwaysTrue := scanAccessCoversResidual(access) ||
		conditionProgram.Kind == scm.SerialProcConstant && scm.ToBool(conditionProgram.Value)
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, skipShardReadLock, currentTx)

	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var cNeedsCachedReader []bool
	var conditionGetters []mapArgGetter
	var cdataset []scm.Scmer
	var batchInputs []bool
	batchPreparation := false
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		batchInputs = make([]bool, len(conditionCols))
		cNeedsCachedReader = make([]bool, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols {
			if k == "$recset_contains" {
				fnptr := recSetContainsClosure(t, recSetBoundaryMatch(access, t.t))
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				conditionGetters[i] = getter
				continue
			}
			ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
			cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, filterColumnReadHints(ccols[i], access, k, t.main_count)|readOperatorOwned, t.t, access.columnInput)
			defer ReleaseColumnReader(cReaders[i])
			cNeedsCachedReader[i] = columnReaderRequiresBinding(ccols[i], cReaders[i])
			// This existing physical carrier contract marks readers whose batch
			// preparation changes lazy text into owned plain values. Cheap enum,
			// numeric and direct decoded readers keep their scalar fast path.
			_, batchInputs[i] = cReaders[i].(interface{ JITBatchValueType() uint8 })
			batchPreparation = batchPreparation || batchInputs[i]
		}
		cdataset = make([]scm.Scmer, len(conditionCols))
	}

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	maxInsertIndex := len(t.deltaRows())
	visibleUpper := t.main_count + uint32(maxInsertIndex)
	acidMode := currentTx != nil && currentTx.Mode == TxACID
	completeTraversal := access.len() == 0
	singleExactLike := access.len() == 1 && singleLikeBoundaryCoversCondition(conditionCols, condition, access, 0)
	exactLikeMain := false
	builder := newRecSetShardBuilder(t, visibleUpper, completeTraversal, t.main_count)
	evaluate := func(idx uint32, prepared []scm.Scmer) bool {
		if idx >= visibleUpper {
			return false
		}
		// Prepared main rows were already checked under this collector's
		// existing shard read capability. Do not repeat transaction lookup or
		// visibility work; deltas and scalar/exact paths retain their check.
		if prepared == nil {
			if acidMode {
				if !currentTx.IsVisible(t, idx) {
					return false
				}
			} else if t.deletions.Get(uint(idx)) {
				return false
			}
		}
		if conditionAlwaysTrue || idx < t.main_count && exactLikeMain && singleExactLike {
			return true
		}
		if idx < t.main_count {
			for i, c := range cReaders {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else if prepared != nil && batchInputs[i] {
					cdataset[i] = prepared[i]
				} else if cNeedsCachedReader[i] {
					cdataset[i] = c.GetValue(idx)
				} else {
					cdataset[i] = ccols[i].GetValue(idx)
				}
			}
		} else {
			for i, col := range conditionCols {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
					cdataset[i] = cReaders[i].GetValue(idx)
				} else {
					cdataset[i] = t.getDeltaInput(int(idx-t.main_count), col, initializedColumns)
				}
			}
		}
		return scm.ToBool(conditionProgram.Call(cdataset))
	}
	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(defaultScanBufferSize)
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	var feedbackCandidates int64
	// Residual inputs belong to the already selected candidate batch. Reuse
	// the ordinary readers' bulk preparation so compressed text is decoded
	// once per batch rather than once for every scalar predicate invocation.
	// The buffers and readers are private to this collector; exact LIKE hooks,
	// invisible rows, deltas and pseudo-column getters retain their old path.
	var mainRows []uint32
	var positions []int
	var prepared []scm.Scmer
	t.iterateIndexMatchAware(currentTx, access, preparedIndex, maxInsertIndex, buf, true, &exactLikeMain, func(batch []uint32) bool {
		feedbackCandidates += int64(len(batch))
		mainRows = mainRows[:0]
		prepareMain := batchPreparation && !conditionAlwaysTrue &&
			!(exactLikeMain && singleExactLike) && len(batch) > 1
		if prepareMain {
			if cap(positions) < len(batch) {
				positions = make([]int, len(batch))
			} else {
				positions = positions[:len(batch)]
				clear(positions)
			}
			for position, idx := range batch {
				if idx >= t.main_count || idx >= visibleUpper ||
					acidMode && !currentTx.IsVisible(t, idx) || !acidMode && t.deletions.Get(uint(idx)) {
					continue
				}
				positions[position] = len(mainRows) + 1
				mainRows = append(mainRows, idx)
			}
		}
		if len(mainRows) != 0 {
			width := len(cReaders)
			length := len(mainRows) * width
			if cap(prepared) < length {
				prepared = make([]scm.Scmer, length)
			} else {
				prepared = prepared[:length]
			}
			for col, reader := range cReaders {
				if batchInputs[col] {
					reader.GetValueMulti(mainRows, prepared[col:], width)
				}
			}
		}
		for position, idx := range batch {
			if idx >= visibleUpper {
				continue
			}
			if prepareMain && idx < t.main_count && positions[position] == 0 {
				// Excluded main rows must not be fetched or checked again.
				builder.add(idx, false)
				continue
			}
			var values []scm.Scmer
			if prepareMain && positions[position] != 0 {
				start := (positions[position] - 1) * len(cReaders)
				values = prepared[start : start+len(cReaders)]
			}
			builder.add(idx, evaluate(idx, values))
		}
		return true
	})
	part := builder.finish()
	// The builder already counted distinct output IDs; no extra element work.
	if access.feedback != nil {
		t.filterFeedback.observe(access.feedback, int64(visibleUpper)-int64(t.deletions.Count()), part.count, feedbackCandidates)
	}
	return part
}

// Key consumers may share the same source. Return the descriptor by value
// so each consumer builds its own numeric lookup over the immutable tuples.
func sourceProjectKeys(tx *TxContext, source scm.Scmer, columns []string) recSetProjectKeys {
	if source.IsCustom(tagProjectedKeys) {
		projection := projectedKeysFromScmer(source)
		if !slices.Equal(projection.columns, columns) {
			panic("incompatible projected key columns")
		}
		return projection.keys
	}
	return RecSetFromScmer(source).collectProjectJoinKeys(tx, columns, SessionStateFromTx(tx))
}

func projectJoin(currentTx *TxContext, source scm.Scmer, sourceKeyCols []string, target *table, targetKeyCols []string) *recSet {
	if source.IsCustom(TagRecSet) {
		if r := RecSetFromScmer(source); r == nil || r.table == nil {
			return &recSet{table: target}
		}
	}
	if len(sourceKeyCols) == 0 || len(sourceKeyCols) != len(targetKeyCols) {
		panic("recset_project_join: source and target key columns must have the same non-zero length")
	}
	keys := sourceProjectKeys(currentTx, source, sourceKeyCols)
	return target.projectJoinKeysToRecSet(currentTx, targetKeyCols, keys, SessionStateFromTx(currentTx))
}

// A projected set cannot be mistaken for a row-addressable RecSet. Its
// identity is the source table and the ordered projection. Neither crosses
// the wire when the resulting membership predicate is sent to another shard.
const tagProjectedKeys = 108

type projectedKeys struct {
	source  *table
	columns []string
	keys    recSetProjectKeys
}

func projectedKeysFromScmer(v scm.Scmer) *projectedKeys {
	return (*projectedKeys)(v.Custom(tagProjectedKeys))
}

// Use the normal scan owner for visibility, compiled bounds, delegation and
// cancellation. Only complete key tuples can participate in a positive match.
func (t *table) scanProjectedKeys(tx *TxContext, schema scm.Scmer, values []scm.Scmer, filterColumns []string, filter scm.Scmer, columns []string) scm.Scmer {
	rows := t.scan(tx, schema, values, filterColumns, filter, columns, scm.NewFunc(scanCollectRow), scm.NewSlice(nil), scm.NewFunc(scanAppendRows), false)
	keys := recSetProjectKeys{width: len(columns)}
	for _, row := range rows.Slice() {
		tuple := row.Slice()
		if !scanJoinOrderKeyHasNull(tuple) {
			keys.values = append(keys.values, tuple...)
		}
	}
	keys.sortAndDeduplicate()
	return scm.NewCustom(tagProjectedKeys, unsafe.Pointer(&projectedKeys{t, columns, keys}))
}

// Distinct key projection distributes over union for the same source and
// columns. Always copy input tuples before sorting so operands stay immutable.
func unionProjectedKeys(values []scm.Scmer) scm.Scmer {
	first := projectedKeysFromScmer(values[0])
	keys := recSetProjectKeys{width: first.keys.width}
	for _, v := range values {
		p := projectedKeysFromScmer(v)
		if p.source != first.source || !slices.Equal(p.columns, first.columns) {
			panic("incompatible projected key union")
		}
		keys.values = append(keys.values, p.keys.values...)
	}
	keys.sortAndDeduplicate()
	return scm.NewCustom(tagProjectedKeys, unsafe.Pointer(&projectedKeys{first.source, first.columns, keys}))
}

// recSetKeyIdentity is an immutable declaration snapshot for NULL-safe native
// relation membership. Join projection retains its original key semantics.
// No source cursor, table handle or frontend session escapes into the index.
type recSetKeyIdentity struct {
	orders []func(scm.Scmer, scm.Scmer) bool
}

func newRecSetKeyIdentity(t *table, columns []string, tx *TxContext) *recSetKeyIdentity {
	identity := &recSetKeyIdentity{orders: make([]func(scm.Scmer, scm.Scmer) bool, len(columns))}
	for i, name := range columns {
		declaration := t.ShowColumn(name, false, tx)
		if declaration.IsNil() {
			panic("recset_key_index: unknown or invisible key column")
		}
		collation := "bin"
		fields := declaration.Slice()
		for j := 0; j+1 < len(fields); j += 2 {
			if scm.String(fields[j]) == "Collation" && !fields[j+1].IsNil() && scm.String(fields[j+1]) != "" {
				collation = scm.String(fields[j+1])
				break
			}
		}
		relation := scm.Collate(scm.NewString(collation), scm.NewBool(false))
		identity.orders[i] = scm.OrderRelationLess(relation.Func())
	}
	return identity
}

func (k *recSetProjectKeys) compare(left, right []scm.Scmer) int {
	if k.identity == nil {
		return compareProjectKey(left, right)
	}
	for i, order := range k.identity.orders {
		if left[i].IsNil() {
			if right[i].IsNil() {
				continue
			}
			return -1
		}
		if right[i].IsNil() {
			return 1
		}
		if order(left[i], right[i]) {
			return -1
		}
		if order(right[i], left[i]) {
			return 1
		}
	}
	return 0
}

type recSetProjectKeys struct {
	identity      *recSetKeyIdentity
	width         int
	values        []scm.Scmer
	numericValues map[int64]struct{}
	numericStart  int64
	numericSpan   uint64 // nonzero for a complete integral interval
}

func (k *recSetProjectKeys) count() int {
	if k.width == 0 {
		return 0
	}
	return len(k.values) / k.width
}

func (k *recSetProjectKeys) tuple(index int) []scm.Scmer {
	start := index * k.width
	return k.values[start : start+k.width]
}

func (k *recSetProjectKeys) contains(key []scm.Scmer) bool {
	if k.identity == nil {
		// Join membership excludes NULL on both sides. A generic expression
		// comparator must not coerce a NULL probe into a stored zero key.
		for _, value := range key {
			if value.IsNil() {
				return false
			}
		}
	}
	if (k.numericValues != nil || k.numericSpan != 0) && len(key) == 1 {
		if integer, ok := projectNumericInteger(key[0]); ok {
			return k.containsInteger(integer)
		}
	}
	return k.find(key) >= 0
}

// find uses the same complete-key order as sorting/deduplication. Callers that
// retain per-key provenance need the position, not only membership.
func (k *recSetProjectKeys) find(key []scm.Scmer) int {
	position := sort.Search(k.count(), func(i int) bool {
		return k.compare(k.tuple(i), key) >= 0
	})
	if position < k.count() && k.compare(k.tuple(position), key) == 0 {
		return position
	}
	return -1
}

// Both execution and frequency costing use the same numeric membership.
func (k *recSetProjectKeys) containsInteger(integer int64) bool {
	if k.numericSpan != 0 {
		return uint64(integer)-uint64(k.numericStart) < k.numericSpan
	}
	_, found := k.numericValues[integer]
	return found
}

func projectNumericInteger(value scm.Scmer) (int64, bool) {
	switch value.GetTag() {
	case scm.TagInt:
		return value.Int(), true
	case scm.TagFloat:
		number := value.Float()
		integer := int64(number)
		return integer, number == float64(integer)
	default:
		return 0, false
	}
}

func (k *recSetProjectKeys) buildNumericLookup() bool {
	k.numericValues, k.numericSpan = nil, 0
	if k.width != 1 {
		return false
	}
	values := make(map[int64]struct{}, k.count())
	var minimum, maximum int64
	for position := 0; position < k.count(); position++ {
		value := k.tuple(position)[0]
		integer, ok := projectNumericInteger(value)
		if !ok {
			return false
		}
		if len(values) == 0 {
			minimum, maximum = integer, integer
		} else {
			minimum, maximum = min(minimum, integer), max(maximum, integer)
		}
		values[integer] = struct{}{}
	}
	// Complete intervals need no hash lookup per target row. Unsigned distance
	// also handles negative bounds and both int64 endpoints without overflow.
	span := uint64(maximum) - uint64(minimum)
	if len(values) != 0 && span == uint64(len(values)-1) {
		k.numericStart, k.numericSpan = minimum, span+1
	} else {
		k.numericValues = values
	}
	return true
}

// Rounded conservative constants from the production-shaped A/B fixture:
// 105 keys projected through 22 indexed target shards took 24ms, while the
// numeric dense path projected about 80k keys through 1.84m rows in 8ms. The
// old generic binary-search scan took roughly 250ns per comparison. Keep the
// units explicit so costgen can replace these constants without changing the
// decision function when its projection calibration lands.
const projectJoinIndexProbeNs = 10000.0
const projectJoinNumericScanRowNs = 5.0
const projectJoinGenericCompareNs = 250.0

// projectJoinDensePreferred compares the two physical implementations using
// the cardinalities known at execution time. An indexed projection performs
// one point lookup per source key and shard. A dense projection visits each
// target row once; homogeneous integral keys use the O(1) numeric lookup,
// while generic tuples retain the sorted-key binary search.
func projectJoinDensePreferred(keyCount, targetRows int, numeric bool, indexed bool) bool {
	if !indexed {
		return true
	}
	if keyCount == 0 || targetRows == 0 {
		return false
	}
	indexCost := float64(keyCount) * projectJoinIndexProbeNs
	if numeric {
		return float64(targetRows)*projectJoinNumericScanRowNs <= indexCost
	}
	comparisons := math.Log2(float64(keyCount) + 1)
	denseCost := float64(targetRows) * comparisons * projectJoinGenericCompareNs
	return denseCost <= indexCost
}

func projectJoinNumericColumn(column ColumnStorage) bool {
	switch column.(type) {
	case *StorageInt, *StorageSeq:
		return true
	default:
		return false
	}
}

// A binary comparison of two concat values determines both equality and
// ordering in one pass over the borrowed spans. Mixed types still need the
// scalar coercion rules. Explicit key orders are handled by the caller.
func compareProjectValue(a, b scm.Scmer) int {
	if a.IsBufferString() && b.IsBufferString() {
		if a == b {
			return 0
		}
		return scm.CompareTextCursors(a, b, false, nil, nil)
	}
	if scm.Equal(a, b) {
		return 0
	}
	if scm.Less(a, b) {
		return -1
	}
	return 1
}

func compareProjectKey(left, right []scm.Scmer) int {
	for i := range left {
		if c := compareProjectValue(left[i], right[i]); c != 0 {
			return c
		}
	}
	return 0
}

func (k *recSetProjectKeys) sortAndDeduplicate() {
	count := k.count()
	if count < 2 {
		return
	}
	sort.Sort(makeProjectKeyIndices(k))
	write := 1
	for read := 1; read < count; read++ {
		if k.compare(k.tuple(write-1), k.tuple(read)) == 0 {
			continue
		}
		if write != read {
			copy(k.tuple(write), k.tuple(read))
		}
		write++
	}
	k.values = k.values[:write*k.width]
}

type projectKeyIndices struct {
	keys *recSetProjectKeys
}

func makeProjectKeyIndices(keys *recSetProjectKeys) *projectKeyIndices {
	return &projectKeyIndices{keys: keys}
}

func (p *projectKeyIndices) Len() int { return p.keys.count() }
func (p *projectKeyIndices) Less(i, j int) bool {
	return p.keys.compare(p.keys.tuple(i), p.keys.tuple(j)) < 0
}
func (p *projectKeyIndices) Swap(i, j int) {
	left := p.keys.tuple(i)
	right := p.keys.tuple(j)
	for col := range left {
		left[col], right[col] = right[col], left[col]
	}
}

func (r *recSet) collectProjectJoinKeys(currentTx *TxContext, sourceKeyCols []string, ss *scm.SessionState) recSetProjectKeys {
	return r.collectKeys(currentTx, sourceKeyCols, ss, nil)
}

func (r *recSet) collectKeys(currentTx *TxContext, sourceKeyCols []string, ss *scm.SessionState, identity *recSetKeyIdentity) recSetProjectKeys {
	currentTx, columnInput, finishData := r.table.readDataContext(currentTx, scanAccess{})
	defer finishData.release()
	atomic.StoreUint64(&r.table.lastAccessed, uint64(time.Now().UnixNano()))
	querySeq := querySeqFromTx(currentTx)
	values := make(chan recSetKeyResult, len(r.shards))
	width := len(sourceKeyCols)
	keys := recSetProjectKeys{identity: identity, width: width, values: make([]scm.Scmer, int(r.count)*width)}
	offsets := make([]int, len(r.shards)+1)
	for i := range r.shards {
		offsets[i+1] = offsets[i] + int(r.shards[i].count)*width
	}
	activeParts := make([]int, 0, len(r.shards))
	for i := range r.shards {
		if r.shards[i].count > 0 {
			activeParts = append(activeParts, i)
		}
	}
	done := runFanoutTasks(currentTx, len(activeParts), func(taskIndex int, _ bool) {
		partIndex := activeParts[taskIndex]
		part := r.shards[partIndex]
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetKeyResult{part: partIndex, err: scanError{rec, string(debug.Stack())}}
				}
			}()
			// Cancellation contract: check only at the scheduling boundary, before entering
			// the shard. Row execution runs atomically without cancellation checks.
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			dst := keys.values[offsets[partIndex]:offsets[partIndex+1]]
			used := part.shard.collectKeys(&part, sourceKeyCols, currentTx, ss, dst, identity != nil, columnInput)
			values <- recSetKeyResult{part: partIndex, used: used}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	used := make([]int, len(r.shards))
	var keyErr scanError
	for i := 0; i < len(activeParts); i++ {
		msg := <-values
		if msg.err.r != nil {
			if keyErr.r == nil {
				keyErr = msg.err
			}
			continue
		}
		used[msg.part] = msg.used
	}
	if keyErr.r != nil {
		panic(keyErr)
	}
	write := 0
	for i := range r.shards {
		if used[i] == 0 {
			continue
		}
		start := offsets[i]
		copy(keys.values[write:], keys.values[start:start+used[i]])
		write += used[i]
	}
	keys.values = keys.values[:write]
	keys.sortAndDeduplicate()
	return keys
}

func (t *storageShard) collectKeys(part *recSetShard, sourceKeyCols []string, currentTx *TxContext, ss *scm.SessionState, dst []scm.Scmer, includeNull bool, columnInput nativeTableInput) int {
	initializedColumns := t.initializedColumnInput(columnInput)
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)

	cols := make([]ColumnStorage, len(sourceKeyCols))
	for i, col := range sourceKeyCols {
		cols[i] = t.getColumnStorageInput(col, skipShardReadLock, initializedColumns, currentTx)
	}

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	visibleUpper := mainCount + uint32(len(t.deltaRows()))
	write := 0
	colBufs := make([][]scm.Scmer, len(sourceKeyCols))
	t.forEachVisibleRun(part, visibleUpper, acidMode, currentTx, func(base, count uint32) bool {
		end := base + count
		mainEnd := end
		if mainEnd > mainCount {
			mainEnd = mainCount
		}
		if mainEnd < base {
			// Run lies entirely in the delta region (base >= mainCount):
			// without this, the delta loop below would incorrectly start
			// at mainCount instead of base, reprocessing indices
			// [mainCount,base) that aren't part of this run at all.
			mainEnd = base
		}
		if base < mainEnd {
			// Main-storage sub-run: bulk-fetch every column for the whole
			// run in one GetValueRange call each, instead of one GetValue
			// call per row per column.
			runLen := mainEnd - base
			for i := range sourceKeyCols {
				if cap(colBufs[i]) < int(runLen) {
					colBufs[i] = make([]scm.Scmer, runLen)
				}
				colBufs[i] = colBufs[i][:runLen]
				cols[i].GetValueRange(base, runLen, colBufs[i], 1)
			}
			for row := uint32(0); row < runLen; row++ {
				skip := false
				for i := range sourceKeyCols {
					v := colBufs[i][row]
					dst[write+i] = v
					if !includeNull && v.IsNil() {
						skip = true
					}
				}
				if !skip {
					write += len(sourceKeyCols)
				}
			}
		}
		// Delta sub-run (idx >= mainCount): getDelta is a plain map lookup,
		// not a ColumnStorage read, so there's nothing to batch here.
		for idx := mainEnd; idx < end; idx++ {
			skip := false
			for i, col := range sourceKeyCols {
				if _, isProxy := cols[i].(*StorageComputeProxy); isProxy {
					dst[write+i] = cols[i].GetValue(idx)
				} else {
					dst[write+i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
				}
				if !includeNull && dst[write+i].IsNil() {
					skip = true
				}
			}
			if !skip {
				write += len(sourceKeyCols)
			}
		}
		return true
	})
	return write
}

func (t *table) projectJoinKeysToRecSet(currentTx *TxContext, targetKeyCols []string, keys recSetProjectKeys, ss *scm.SessionState) *recSet {
	currentTx, columnInput, finishData := t.readDataContext(currentTx, scanAccess{})
	defer finishData.release()

	atomic.StoreUint64(&t.lastAccessed, uint64(time.Now().UnixNano()))
	result := &recSet{table: t}
	if keys.count() == 0 {
		return result
	}
	querySeq := querySeqFromTx(currentTx)
	numeric := keys.buildNumericLookup()
	type targetPartResult struct {
		part recSetShard
		err  scanError
	}
	var values chan targetPartResult
	done := t.iterateShardsParallel(currentTx, scanAccess{columnInput: columnInput}, func(shards int) {
		values = make(chan targetPartResult, shards)
	}, func(shard *storageShard, solo bool, acquisitionFailure any) {
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- targetPartResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			if acquisitionFailure != nil {
				panic(acquisitionFailure)
			}
			// Cancellation contract: check only at the scheduling boundary, before entering
			// the shard. Row execution runs atomically without cancellation checks.
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			values <- targetPartResult{part: shard.projectJoinKeysPart(currentTx, targetKeyCols, keys, ss, numeric, false, columnInput)}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)
	var joinErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if joinErr.r == nil {
				joinErr = msg.err
			}
			continue
		}
		if joinErr.r != nil {
			continue
		}
		result.count += msg.part.count
		result.shards = append(result.shards, msg.part)
	}
	if joinErr.r != nil {
		panic(joinErr)
	}
	return result
}

// hasEqualityIndexPrefix reports whether an active index already covers cols
// as an equality prefix, without triggering a build. The sparse
// per-key lookup path below is only cheap when such an index already
// exists; forcing one into existence for a single ad-hoc query can cost far
// more than the linear scan it was meant to avoid.
func (t *storageShard) hasEqualityIndexPrefix(currentTx *TxContext, cols []string) bool {
	// Index publication is owned by indexMutex, independently of the shard
	// read lock. Published entries are stable; snapshot only the slice header.
	t.indexMutex.Lock()
	indexes := t.Indexes
	t.indexMutex.Unlock()
	for _, index := range indexes {
		if len(index.Cols) < len(cols) {
			continue
		}
		index.mu.Lock()
		state := index.baseState
		active := state != nil && state.active
		index.mu.Unlock()
		if !active {
			continue
		}
		match := true
		for i := range cols {
			if index.Cols[i] != cols[i] {
				match = false
				break
			}
			var indexedMatcher IndexAnalyzer
			if len(index.ColMatchers) > i {
				indexedMatcher = index.ColMatchers[i]
			}
			if !indexMatcherCompatible(EqualMatcher, indexedMatcher) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// With alreadyLocked, the caller owns shard concurrency rights and a read or
// write lock and has loaded the key columns. No lazy load or lock wait is safe
// inside that critical section.
func (t *storageShard) projectJoinKeysPart(currentTx *TxContext, targetKeyCols []string, keys recSetProjectKeys, ss *scm.SessionState, numeric bool, alreadyLocked bool, columnInput nativeTableInput) recSetShard {
	initializedColumns := t.initializedColumnInput(columnInput)
	if !alreadyLocked {
		t.ensureLoaded()
	}
	skipShardReadLock := alreadyLocked || t.hasWriteOwnerForTx(currentTx)
	if !alreadyLocked {
		t.ensureMainCount(skipShardReadLock, currentTx)
	}
	targetCols := make([]ColumnStorage, len(targetKeyCols))
	for i, col := range targetKeyCols {
		if alreadyLocked {
			targetCols[i] = t.getColumnStorageRLocked(col, initializedColumns)
		} else {
			targetCols[i] = t.getColumnStorageInput(col, skipShardReadLock, initializedColumns, currentTx)
		}
	}

	// All tuples use one physical prefix. Freeze its column order once so
	// preparation and every probe use the same definition and loaded sources.
	var bounds analyzedBoundaries
	var keyOrder []int
	var preparedIndex *StorageIndex
	if keys.count() > 0 {
		key := keys.tuple(0)
		bounds = make(analyzedBoundaries, len(targetKeyCols))
		keyOrder = make([]int, len(targetKeyCols))
		for i, col := range targetKeyCols {
			bounds[i] = analyzedBoundary{col: col, matcher: EqualMatcher,
				lower: key[i], upper: key[i], lowerInclusive: true, upperInclusive: true}
		}
		reorderByFrequency(bounds, t.t)
		for i, boundary := range bounds {
			for j, column := range targetKeyCols {
				if boundary.col == column {
					keyOrder[i] = j
					break
				}
			}
		}
		if !alreadyLocked {
			preparationAccess := runtimeScanAccess(bounds)
			preparationAccess.columnInput = columnInput
			preparedIndex = t.prepareIndexColumns(preparationAccess, skipShardReadLock, currentTx)
		}
	}

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	maxInsertIndex := len(t.deltaRows())
	visibleUpper := t.main_count + uint32(maxInsertIndex)
	numericDense := numeric && len(targetCols) == 1 && projectJoinNumericColumn(targetCols[0])
	dense := projectJoinDensePreferred(keys.count(), int(visibleUpper), numericDense,
		t.hasEqualityIndexPrefix(currentTx, targetKeyCols))
	acidMode := currentTx != nil && currentTx.Mode == TxACID
	if dense {
		builder := newRecSetShardBuilder(t, visibleUpper, true, t.main_count)
		visible := func(idx uint32) bool {
			if acidMode {
				return currentTx.IsVisible(t, idx)
			}
			return !t.deletions.Get(uint(idx))
		}
		// Dense projections consume main rows in order. Decode each arithmetic
		// segment once, advancing even over hidden rows. Delta rows below use
		// the transaction's ordinary input regardless of main storage.
		var idx uint32
		if numericDense {
			switch column := targetCols[0].(type) {
			case *StorageSeq:
				for seg := uint32(0); idx < t.main_count; seg++ {
					_, null, value, stride := column.segmentAt(seg)
					end := min(t.main_count, uint32(column.segmentEnd(seg)))
					for ; idx < end; idx++ {
						builder.add(idx, visible(idx) && !null && keys.containsInteger(value))
						value += stride
					}
				}
			case *StorageInt:
				if !column.hasNull {
					for ; idx < t.main_count; idx++ {
						builder.add(idx, visible(idx) && keys.containsInteger(int64(column.GetValueUInt(idx))+column.offset))
					}
				}
			}
		}
		actual := make([]scm.Scmer, len(targetKeyCols))
		evaluate := func(idx uint32) bool {
			if !visible(idx) {
				return false
			}
			for col := range targetKeyCols {
				if idx < t.main_count {
					actual[col] = targetCols[col].GetValue(idx)
				} else if _, proxy := targetCols[col].(*StorageComputeProxy); proxy {
					actual[col] = targetCols[col].GetValue(idx)
				} else {
					actual[col] = t.getDeltaInput(int(idx-t.main_count), targetKeyCols[col], initializedColumns)
				}
			}
			return keys.contains(actual)
		}
		for ; idx < visibleUpper; idx++ {
			builder.add(idx, evaluate(idx))
		}
		return builder.finish()
	}
	seen := make(map[uint32]struct{})
	recids := make([]uint32, 0, 64)
	var buf [1024]uint32
	for keyIndex := 0; keyIndex < keys.count(); keyIndex++ {
		key := keys.tuple(keyIndex)
		for i, slot := range keyOrder {
			bounds[i].lower, bounds[i].upper = key[slot], key[slot]
		}
		access := runtimeScanAccess(bounds)
		access.columnInput = columnInput
		t.iterateIndexForce(currentTx, access, preparedIndex, maxInsertIndex, buf[:], true, func(batch []uint32) bool {
			for _, idx := range batch {
				if idx >= visibleUpper {
					continue
				}
				if acidMode {
					if !currentTx.IsVisible(t, idx) {
						continue
					}
				} else if t.deletions.Get(uint(idx)) {
					continue
				}
				if _, ok := seen[idx]; ok {
					continue
				}
				if !t.projectJoinTargetMatches(idx, key, targetKeyCols, targetCols, initializedColumns) {
					continue
				}
				seen[idx] = struct{}{}
				recids = append(recids, idx)
			}
			return true
		})
	}
	sort.Slice(recids, func(i, j int) bool { return recids[i] < recids[j] })
	return newRecSetShardFromSortedIDs(t, visibleUpper, recids)
}

func (t *storageShard) projectJoinTargetMatches(idx uint32, key []scm.Scmer, targetKeyCols []string, targetCols []ColumnStorage, input *nativeColumnInitialInput) bool {
	for i, expected := range key {
		var actual scm.Scmer
		if idx < t.main_count {
			actual = targetCols[i].GetValue(idx)
		} else if _, isProxy := targetCols[i].(*StorageComputeProxy); isProxy {
			actual = targetCols[i].GetValue(idx)
		} else {
			actual = t.getDeltaInput(int(idx-t.main_count), targetKeyCols[i], input)
		}
		if !scm.Equal(actual, expected) {
			return false
		}
	}
	return true
}

func (r *recSet) scan(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, combine scm.Scmer, isOuter bool, producerInput *nativeMutationInput) scm.Scmer {
	if r == nil || r.table == nil {
		return neutral
	}
	mutation := false
	for _, col := range callbackCols {
		mutation = mutation || col == "$update"
		if (len(col) > 11 && col[:11] == "$increment:") ||
			(len(col) > 5 && col[:5] == "$set:") ||
			(len(col) > 12 && col[:12] == "$invalidate:") {
			panic("recset scan mutation callbacks are not implemented")
		}
	}
	if mutation {
		return r.scanMutation(currentTx, accessSchema, accessValues, conditionCols, condition,
			callbackCols, mapReduce, neutral, combine, isOuter, producerInput)
	}
	return r.table.scanWithBatchFrom(currentTx, r, accessSchema, accessValues, scanAccess{producerInput: producerInput}, conditionCols, condition,
		callbackCols, mapReduce, neutral, combine, isOuter, 0, nil)
}

func (r *recSet) scanExists(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer) bool {
	if r == nil || r.table == nil {
		return false
	}
	return r.table.scanExistsFrom(currentTx, r, accessSchema, accessValues, conditionCols, condition)
}

func (t *storageShard) recSetPartExists(part *recSetShard, conditionCols []string, conditionFn func(...scm.Scmer) scm.Scmer, currentTx *TxContext, ss *scm.SessionState, stop *atomic.Bool, columnInput nativeTableInput) bool {
	initializedColumns := t.initializedColumnInput(columnInput)
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)

	ccols := make([]ColumnStorage, len(conditionCols))
	cReaders := make([]ColumnReader, len(conditionCols))
	conditionGetters := make([]mapArgGetter, len(conditionCols))
	for i, k := range conditionCols {
		if k == "$recset_contains" {
			fnptr := recSetContainsClosure(t, nil)
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(fnptr, id)
			}
			conditionGetters[i] = getter
			continue
		}
		ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
		cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, ReadAuto, t.t, columnInput)
		defer ReleaseColumnReader(cReaders[i])
	}
	cdataset := make([]scm.Scmer, len(conditionCols))

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	visibleUpper := mainCount + uint32(len(t.deltaRows()))
	found := false
	part.forEachID(func(idx uint32) bool {
		if stop != nil && stop.Load() {
			return false
		}
		if idx >= visibleUpper {
			return true
		}
		if acidMode {
			if !currentTx.IsVisible(t, idx) {
				return true
			}
		} else if t.deletions.Get(uint(idx)) {
			return true
		}
		if idx < mainCount {
			for i, c := range cReaders {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else {
					cdataset[i] = c.GetValue(idx)
				}
			}
		} else {
			for i, col := range conditionCols {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
					cdataset[i] = cReaders[i].GetValue(idx)
				} else {
					cdataset[i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
				}
			}
		}
		if scm.ToBool(conditionFn(cdataset...)) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (t *storageShard) scanRecSetPart(part *recSetShard, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, currentTx *TxContext, ss *scm.SessionState, columnInput nativeTableInput) (scm.Scmer, int64) {
	initializedColumns := t.initializedColumnInput(columnInput)
	conditionFn := scm.PrepareSerialProc(condition)
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)

	ccols := make([]ColumnStorage, len(conditionCols))
	cReaders := make([]ColumnReader, len(conditionCols))
	conditionGetters := make([]mapArgGetter, len(conditionCols))
	for i, k := range conditionCols {
		if k == "$recset_contains" {
			fnptr := recSetContainsClosure(t, nil)
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(fnptr, id)
			}
			conditionGetters[i] = getter
			continue
		}
		ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
		cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, ReadAuto, t.t, columnInput)
		defer ReleaseColumnReader(cReaders[i])
	}
	cdataset := make([]scm.Scmer, len(conditionCols))
	var mapperStorage ShardMapReducer
	mapper := &mapperStorage
	if mapReducerCanUseReadWorkspace(callbackCols) {
		mapperWorkspace := acquireShardMapReducerWorkspace()
		defer releaseShardMapReducerWorkspace(mapperWorkspace)
		prepareReadMapReducerStorage(&mapperStorage, mapperWorkspace, len(callbackCols))
		t.initReadMapReducer(&mapperStorage, callbackCols, mapReduce, skipShardReadLock, currentTx, columnInput)
	} else {
		mapper = t.OpenMapReducer(callbackCols, mapReduce, skipShardReadLock, 0, nil, currentTx, columnInput)
	}
	defer mapper.Close()

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	visibleUpper := mainCount + uint32(len(t.deltaRows()))
	akkumulator := neutral
	var outCount int64
	var buf [1024]uint32
	pending := buf[:0]
	flush := func() {
		if len(pending) == 0 {
			return
		}
		if locked {
			t.mu.RUnlock()
			locked = false
		}
		akkumulator = mapper.Stream(akkumulator, pending, nil)
		pending = buf[:0]
		if !skipShardReadLock {
			t.mu.RLock()
			locked = true
		}
	}
	colBufs := make([][]scm.Scmer, len(conditionCols))
	t.forEachVisibleRun(part, visibleUpper, acidMode, currentTx, func(base, count uint32) bool {
		end := base + count
		mainEnd := end
		if mainEnd > mainCount {
			mainEnd = mainCount
		}
		if mainEnd < base {
			// Run lies entirely in the delta region (base >= mainCount):
			// without this, the delta loop below would incorrectly start
			// at mainCount instead of base, reprocessing indices
			// [mainCount,base) that aren't part of this run at all.
			mainEnd = base
		}
		if base < mainEnd {
			// Main-storage sub-run: bulk-fetch every non-getter condition
			// column for the whole run in one GetValueRange call each.
			runLen := mainEnd - base
			for i := range conditionCols {
				if conditionGetters[i] != nil {
					continue
				}
				if cap(colBufs[i]) < int(runLen) {
					colBufs[i] = make([]scm.Scmer, runLen)
				}
				colBufs[i] = colBufs[i][:runLen]
				cReaders[i].GetValueRange(base, runLen, colBufs[i], 1)
			}
			for row := uint32(0); row < runLen; row++ {
				idx := base + row
				for i := range conditionCols {
					if getter := conditionGetters[i]; getter != nil {
						cdataset[i] = getter(idx, 0)
					} else {
						cdataset[i] = colBufs[i][row]
					}
				}
				if !scm.ToBool(conditionFn.Call(cdataset)) {
					continue
				}
				pending = append(pending, idx)
				outCount++
				if len(pending) == cap(buf) {
					flush()
				}
			}
		}
		// Delta sub-run: unchanged, per-row (getDelta is a map lookup, not a
		// ColumnStorage read).
		for idx := mainEnd; idx < end; idx++ {
			for i, col := range conditionCols {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
					cdataset[i] = cReaders[i].GetValue(idx)
				} else {
					cdataset[i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
				}
			}
			if !scm.ToBool(conditionFn.Call(cdataset)) {
				continue
			}
			pending = append(pending, idx)
			outCount++
			if len(pending) == cap(buf) {
				flush()
			}
		}
		return true
	})
	flush()
	if locked {
		t.mu.RUnlock()
		locked = false
	}
	mapper.FlushSideEffects()
	if outCount == 0 {
		return scm.NewNil(), 0
	}
	return akkumulator, outCount
}

// filterRecSetPart re-evaluates condition only over the recids already present
// in part, instead of the shard's full boundary-indexed row space. Used to
// narrow an existing RecSet by a further condition (including one with its own
// subscans) without ever touching rows outside the incoming membership --
// e.g. evaluating an expensive correlated ACL check only over the ~30k rows a
// mandant filter already narrowed a table down to, not the full table.
func (t *storageShard) filterRecSetPart(part *recSetShard, conditionCols []string, condition scm.Scmer, access scanAccess, currentTx *TxContext, ss *scm.SessionState) recSetShard {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	conditionProgram := scm.PrepareSerialProc(condition)
	conditionAlwaysTrue := scanAccessCoversResidual(access) ||
		conditionProgram.Kind == scm.SerialProcConstant && scm.ToBool(conditionProgram.Value)
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	t.ensureMainCount(skipShardReadLock, currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, skipShardReadLock, currentTx)
	// Keep RecSet narrowing on the ordinary index-boundary path. The exact
	// RecSet matcher and approximate hooks such as Bigram LIKE then prune the
	// same candidate batches before the residual predicate reads any columns.
	// This is an operator capability, not a planner shape rule: every
	// scan_recset whose input is a RecSet gets the same combined constraints.

	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var conditionGetters []mapArgGetter
	var cdataset []scm.Scmer
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols {
			if k == "$recset_contains" {
				fnptr := recSetContainsClosure(t, nil)
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				conditionGetters[i] = getter
				continue
			}
			ccols[i] = t.getColumnStorageInput(k, skipShardReadLock, initializedColumns, currentTx)
			cReaders[i] = newCachedColumnReaderTx(ccols[i], currentTx, false, ReadAuto, t.t, access.columnInput)
			defer ReleaseColumnReader(cReaders[i])
		}
		cdataset = make([]scm.Scmer, len(conditionCols))
	}

	locked := false
	if !skipShardReadLock {
		t.mu.RLock()
		locked = true
		if t.t.hasTableLock() {
			t.mu.RUnlock()
			locked = false
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
			t.mu.RLock()
			locked = true
		}
	}
	defer func() {
		if locked {
			t.mu.RUnlock()
		}
	}()

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	visibleUpper := mainCount + uint32(len(t.deltaRows()))
	builder := newRecSetShardBuilder(t, visibleUpper, false, mainCount)
	evaluateOne := func(idx uint32) {
		if idx >= visibleUpper {
			return
		}
		if acidMode {
			if !currentTx.IsVisible(t, idx) {
				return
			}
		} else if t.deletions.Get(uint(idx)) {
			return
		}
		if conditionAlwaysTrue {
			builder.add(idx, true)
			return
		}
		if idx < mainCount {
			for i, c := range cReaders {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else {
					cdataset[i] = c.GetValue(idx)
				}
			}
		} else {
			for i, col := range conditionCols {
				if getter := conditionGetters[i]; getter != nil {
					cdataset[i] = getter(idx, 0)
				} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
					cdataset[i] = cReaders[i].GetValue(idx)
				} else {
					cdataset[i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
				}
			}
		}
		builder.add(idx, scm.ToBool(conditionProgram.Call(cdataset)))
	}
	evaluateBatch := func(batch []uint32) bool {
		for _, idx := range batch {
			evaluateOne(idx)
		}
		return true
	}
	// The index iterator also handles sparse RecSets, while applying every
	// access boundary. Direct membership iteration would skip predicates whose
	// residual has already been removed by the planner.
	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(defaultScanBufferSize)
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	t.iterateIndexMatchAware(currentTx, access, preparedIndex, len(t.deltaRows()), buf, true, nil, evaluateBatch)
	return builder.finish()
}

func recSetScanAccess(owner *recSet, schema scm.Scmer, values []scm.Scmer) scanAccess {
	suffix := scanAccessSegmentFromAnalyzed(analyzedBoundaries{
		NewIndexBoundary("$recset_contains", RecSetMatcher, NewRecSetScmer(owner), ""),
	})
	access, valid := scanAccessFromScheme(schema, values, &suffix)
	if !valid {
		panic("scan_recset needs a scan_access schema")
	}
	return access
}

// filterToRecSet narrows r to the members that also satisfy condition,
// re-evaluating condition only over r's existing membership. See
// filterRecSetPart for why this is a distinct, cheaper operation than
// building a fresh RecSet over the whole table and intersecting.
func (r *recSet) filterToRecSet(currentTx *TxContext, conditionCols []string, condition scm.Scmer, accessSchema scm.Scmer, accessValues []scm.Scmer) *recSet {
	if r == nil {
		return nil
	}
	access := recSetScanAccess(r, accessSchema, accessValues)
	currentTx, columnInput, finishData := r.table.readDataContext(currentTx, access)
	defer finishData.release()
	atomic.StoreUint64(&r.table.lastAccessed, uint64(time.Now().UnixNano()))
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	access.columnInput = columnInput
	result := &recSet{table: r.table}
	values := make(chan recSetBuildResult, len(r.shards))
	activeParts := make([]int, 0, len(r.shards))
	for i := range r.shards {
		if r.shards[i].count > 0 {
			activeParts = append(activeParts, i)
		}
	}
	done := runFanoutTasks(currentTx, len(activeParts), func(taskIndex int, _ bool) {
		part := r.shards[activeParts[taskIndex]]
		withTxSession(currentTx, func() scm.Scmer {
			defer func() {
				if rec := recover(); rec != nil {
					values <- recSetBuildResult{err: scanError{rec, string(debug.Stack())}}
				}
			}()
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			values <- recSetBuildResult{
				part: part.shard.filterRecSetPart(&part, conditionCols, condition, access, currentTx, ss),
			}
			return scm.NewNil()
		})
	})
	if done != nil {
		<-done
	}
	close(values)

	var buildErr scanError
	for msg := range values {
		if msg.err.r != nil {
			if buildErr.r == nil {
				buildErr = msg.err
			}
			continue
		}
		if buildErr.r != nil {
			continue
		}
		result.count += msg.part.count
		result.shards = append(result.shards, msg.part)
	}
	if buildErr.r != nil {
		panic(buildErr)
	}
	return result
}
