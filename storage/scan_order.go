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
import "sort"
import "slices"
import "sync"
import "github.com/carli2/hybridsort"
import "time"
import "strings"
import "runtime/debug"
import "container/heap"
import "unsafe"
import "github.com/launix-de/memcp/scm"

func optimizeScanOrderMulti(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	// scan_order_multi args: 0=fn, 1=tx, 2=tables, 3=accessSchemas,
	// 4=accessValues, 5=filterCols, 6=filterFns, 7=sortcols, 8=sortdirs,
	// 9=perTableOffset, 10=perTableLimit, 11=partCols, 12=offset,
	// 13=limit, 14=mapReduceCols, 15=mapReduceFns, 16=neutral,
	// 17=isOuter, 18=notFoundValue
	if len(v) >= 16 && len(v) <= 18 {
		for len(v) < 19 {
			switch len(v) {
			case 16:
				v = append(v, scm.NewNil())
			case 17:
				v = append(v, scm.NewBool(false))
			case 18:
				v = append(v, v[16])
			}
		}
	}
	reuseNeutralForNotFound := len(v) > 18 && scm.Equal(v[16], v[18])
	rawMapReduceFns := scm.NewNil()
	if len(v) > 15 {
		rawMapReduceFns = v[15]
	}
	for i := 1; i <= 14 && i < len(v); i++ {
		v[i], _ = oc.OptimizeSub(v[i], true)
	}
	if len(v) > 8 {
		if schemas, values, compiled := compileScanOrderAccessList(v[3], v[4], v[7], v[8]); compiled {
			v[3] = schemas
			v[4] = values
		}
	}
	neutralType := unknownScanType()
	if len(v) > 16 {
		v[16], neutralType = oc.OptimizeSub(v[16], true)
		neutralType = scm.ReducerInitializerType(v[16], neutralType, false)
	}
	oc.Ome.IncrLoopDepth()
	var resultType *scm.TypeDescriptor
	if callbacks, static := scanStaticListElements(rawMapReduceFns); static {
		// scanStaticListElements also accepts already-materialized list values.
		// Reject arbitrary call expressions here: their head is not a callback,
		// and the runtime-produced list must retain the generic optimization path.
		for _, callback := range callbacks {
			_, _, lambda := scanLambdaParts(callback)
			if !callback.IsProc() && !lambda {
				static = false
				break
			}
		}
		if !static {
			v[15], _ = oc.OptimizeSub(rawMapReduceFns, true)
		} else {
			valueTypes := make([][]*scm.TypeDescriptor, len(callbacks))
			for index, callback := range callbacks {
				if params, _, ok := scanLambdaParts(callback); ok && len(params) > 1 {
					valueTypes[index] = make([]*scm.TypeDescriptor, len(params)-1)
					for valueIndex := range valueTypes[index] {
						valueTypes[index][valueIndex] = unknownScanType()
					}
				}
			}
			var optimized []scm.Scmer
			optimized, resultType = oc.OptimizeReducerCallbacks(callbacks, neutralType, valueTypes)
			v[15] = scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("list")}, optimized...))
		}
	} else if len(v) > 15 {
		v[15], _ = oc.OptimizeSub(rawMapReduceFns, true)
	}
	if len(v) > 17 {
		v[17], _ = oc.OptimizeSub(v[17], true)
	}
	if len(v) > 18 {
		v[18], _ = oc.OptimizeSub(v[18], true)
	}
	oc.Ome.DecrLoopDepth()
	if reuseNeutralForNotFound {
		return scm.NewSlice(v), resultType
	}
	return scm.NewSlice(v), nil
}

func optimizeScanOrder(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	if rewritten := tryScanInvariantFilterRewrite(v); !rewritten.IsNil() {
		if result, td, accepted := oc.OptimizeRewrite(scm.NewSlice(v), rewritten, useResult, scm.OptimizerRewriteContract{
			Name: "scan-order-invariant-filter", PreconditionsMet: true, MaxGrowthNodes: 64,
		}); accepted {
			return result, td
		}
	}
	// NOTE: scan_order has no reduce2, so batch-rewrite cannot flush the last
	// partial batch. Disabled until scan_order gains reduce2 or an alternative
	// flush mechanism is implemented.
	// if rewritten := tryScanOrderBatchRewrite(v); !rewritten.IsNil() {
	// 	return oc.OptimizeSub(rewritten, useResult)
	// }
	if len(v) >= 16 && len(v) <= 18 {
		if len(v) == 16 {
			// notFoundValue defaults to the neutral accumulator.
			v = append(v, scm.CloneOptimizerExpression(v[14]))
		}
		if len(v) == 17 {
			v = append(v, scm.NewSlice([]scm.Scmer{scm.NewSymbol("list")}))
		}
		if len(v) == 18 {
			v = append(v, scm.NewNil())
		}
		// Planner-generated neutral and not-found expressions can share
		// mutable AST lists. They are optimized independently below.
		v[16] = scm.CloneOptimizerExpression(v[16])
	}
	mapReduceIdx, neutralIdx, outerIdx, notFoundIdx, postOrderColsIdx, postOrderFilterIdx := 13, 14, 15, 16, 17, 18
	reuseNeutralForNotFound := len(v) > notFoundIdx && scm.Equal(v[neutralIdx], v[notFoundIdx])
	rawMapReduce := v[mapReduceIdx]
	for i := 1; i <= mapReduceIdx && i < len(v); i++ {
		if i != mapReduceIdx {
			v[i], _ = oc.OptimizeSub(v[i], true)
		}
	}
	if len(v) > 8 {
		if schema, values, compiled := compileScanOrderAccess(v[3], v[4], v[7], v[8]); compiled {
			v[3] = schema
			v[4] = values
		}
	}
	neutralType := unknownScanType()
	if len(v) > neutralIdx {
		v[neutralIdx], neutralType = oc.OptimizeSub(v[neutralIdx], true)
		neutralType = scm.ReducerInitializerType(v[neutralIdx], neutralType, false)
	}
	oc.Ome.IncrLoopDepth()
	columnTypes := []*scm.TypeDescriptor(nil)
	if params, _, ok := scanLambdaParts(rawMapReduce); ok && len(params) > 1 {
		columnTypes = make([]*scm.TypeDescriptor, len(params)-1)
		for i := range columnTypes {
			columnTypes[i] = unknownScanType()
		}
	}
	var resultType *scm.TypeDescriptor
	v[mapReduceIdx], resultType = oc.OptimizeReducerCallback(rawMapReduce, neutralType, columnTypes...)
	if len(v) > outerIdx {
		v[outerIdx], _ = oc.OptimizeSub(v[outerIdx], true)
	}
	if len(v) > notFoundIdx {
		if reuseNeutralForNotFound {
			v[notFoundIdx] = v[neutralIdx]
		} else {
			v[notFoundIdx], _ = oc.OptimizeSub(v[notFoundIdx], true)
		}
	}
	if len(v) > postOrderColsIdx {
		v[postOrderColsIdx], _ = oc.OptimizeSub(v[postOrderColsIdx], true)
	}
	if len(v) > postOrderFilterIdx {
		v[postOrderFilterIdx], _ = oc.OptimizeSub(v[postOrderFilterIdx], true)
	}
	oc.Ome.DecrLoopDepth()
	if reuseNeutralForNotFound {
		return scm.NewSlice(v), resultType
	}
	return scm.NewSlice(v), nil
}

// compileScanOrderAccess moves immutable ORDER BY access requirements into the
// cached scan schema. Runtime execution then only resolves the currently
// available index and decides whether its order covers the request. Dynamic or
// otherwise unsupported order expressions retain the ordinary runtime path.
func compileScanOrderAccess(schemaExpr, valuesExpr, sortColsExpr, sortDirsExpr scm.Scmer) (scm.Scmer, scm.Scmer, bool) {
	staticList := func(expr scm.Scmer) ([]scm.Scmer, bool) {
		if expr.IsNil() {
			return nil, true
		}
		return scanStaticListElements(expr)
	}
	schema, schemaStatic := staticList(schemaExpr)
	sortcols, columnsStatic := scanStaticListElements(sortColsExpr)
	sortdirs, directionsStatic := scanStaticListElements(sortDirsExpr)
	values, valuesStatic := staticList(valuesExpr)
	if !schemaStatic || !columnsStatic || !directionsStatic || !valuesStatic || len(sortcols) == 0 || len(sortcols) != len(sortdirs) {
		return schemaExpr, valuesExpr, false
	}

	meta := scanAccessSchemaMeta{consumer: scanAccessConsumerScan}
	if len(schema) > 0 {
		var valid bool
		meta, valid = decodeScanAccessHeader(schema[0])
		if !valid || len(schema) != scanAccessSchemaHeaderSize+meta.count*scanAccessBoundaryStride+meta.projections {
			return schemaExpr, valuesExpr, false
		}
	}
	for i := 0; i < meta.count; i++ {
		boundary := ScanBoundaryFromScmer(schema[scanAccessSchemaHeaderSize+i*scanAccessBoundaryStride])
		if !boundary.Analyzer().IsPointLike() {
			return schemaExpr, valuesExpr, false
		}
	}

	type compiledOrderBoundary struct {
		column     string
		mapColumns []string
		mapper     scm.Scmer
		order      func(...scm.Scmer) scm.Scmer
		orderMeta  string
	}
	compiled := make([]compiledOrderBoundary, 0, len(sortcols))
	hasSorted := func(column string) bool {
		for i := 0; i < meta.count; i++ {
			boundary := ScanBoundaryFromScmer(schema[scanAccessSchemaHeaderSize+i*scanAccessBoundaryStride])
			if boundary.ColumnName() == column && boundary.Analyzer().IsSorted() {
				return true
			}
		}
		for _, boundary := range compiled {
			if boundary.column == column {
				return true
			}
		}
		return false
	}

	for i, sortcol := range sortcols {
		sortcol = sortcol.WithoutSourceInfo()
		directionValue := sortdirs[i].WithoutSourceInfo()
		if name, named := scanSymbolName(directionValue); named {
			resolved, exists := scm.Globalenv.Vars[scm.Symbol(name)]
			if !exists {
				return schemaExpr, valuesExpr, false
			}
			directionValue = resolved
		}
		if items, ok := scmerSlice(directionValue); ok && len(items) == 3 && callHeadIs(items[0], "collate") {
			collation := items[1].WithoutSourceInfo()
			reverse := items[2].WithoutSourceInfo()
			staticReverse := reverse.IsBool() || reverse.IsNil() || reverse.SymbolEquals("false") || reverse.SymbolEquals("true")
			if !collation.IsString() || !staticReverse {
				return schemaExpr, valuesExpr, false
			}
			directionValue = scm.Collate(collation, scm.NewBool(scm.ToBool(reverse)))
		}
		// Only canonical collation relations are accepted below. Runtime-capturing
		// procedures and arbitrary native callbacks retain the runtime fallback.
		preparedOrder := scm.PrepareSerialProc(directionValue)
		if preparedOrder.Kind != scm.SerialProcNative && preparedOrder.Kind != scm.SerialProcRetainingNative {
			return schemaExpr, valuesExpr, false
		}
		order := preparedOrder.Function
		collation, reverse, persistable := scm.LookupCollate(order)
		if !persistable {
			return schemaExpr, valuesExpr, false
		}
		orderMeta := collation + ":asc"
		if reverse {
			orderMeta = collation + ":desc"
		}
		boundary := compiledOrderBoundary{order: order, orderMeta: orderMeta}
		if sortcol.IsString() {
			boundary.column = sortcol.String()
		} else {
			if !sortcol.IsProc() {
				return schemaExpr, valuesExpr, false
			}
			proc := sortcol.Proc()
			if proc == nil || !proc.Params.IsSlice() || len(proc.Params.Slice()) == 0 {
				return schemaExpr, valuesExpr, false
			}
			params := proc.Params.Slice()
			if scanSortHasInvocationContext(params) {
				return schemaExpr, valuesExpr, false
			}
			conditionCols := make([]string, len(params))
			for j, param := range params {
				conditionCols[j] = scm.String(param)
			}
			if !isRawDataset(params, proc.Body) {
				return schemaExpr, valuesExpr, false
			}
			boundary.column = canonicalColName(proc.Body, params, conditionCols)
			boundary.mapColumns, boundary.mapper = buildComputedFn(proc.Body, proc.Params, proc.En, conditionCols)
			if boundary.mapper.IsNil() || boundary.mapColumns == nil {
				return schemaExpr, valuesExpr, false
			}
		}
		if !hasSorted(boundary.column) {
			compiled = append(compiled, boundary)
		}
	}
	if len(compiled) == 0 {
		return schemaExpr, valuesExpr, true
	}

	boundariesEnd := scanAccessSchemaHeaderSize + meta.count*scanAccessBoundaryStride
	result := make([]scm.Scmer, 0, len(schema)+len(compiled))
	header := newScanAccessHeader(meta.count+len(compiled), meta.consumer, meta.projections, meta.mapperSlot)
	if len(schema) > 0 {
		header = preserveScanAccessHeaderMetadata(header, schema[0])
	}
	result = append(result, header)
	if len(schema) > scanAccessSchemaHeaderSize {
		result = append(result, schema[scanAccessSchemaHeaderSize:boundariesEnd]...)
	}
	newValues := append([]scm.Scmer(nil), values...)
	for _, boundary := range compiled {
		mapperSlot := -1
		if !boundary.mapper.IsNil() {
			mapperSlot = len(newValues)
			mapcols := make([]scm.Scmer, len(boundary.mapColumns))
			for i, column := range boundary.mapColumns {
				mapcols[i] = scm.NewString(column)
			}
			newValues = append(newValues, scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("compile_scan_computed_index"), boundary.mapper,
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(mapcols)}),
			}))
		}
		result = append(result, newScanBoundarySpec(boundary.column, RangeMatcher, -1, -1,
			true, true, "", false, mapperSlot, boundary.mapColumns, boundary.order, boundary.orderMeta, false))
	}
	if meta.projections > 0 {
		result = append(result, schema[boundariesEnd:]...)
	}
	valuesResult := valuesExpr
	if len(newValues) != len(values) {
		valuesResult = scanAccessValuesExpr(newValues)
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(result)}), valuesResult, true
}

func compileScanOrderAccessList(schemasExpr, valuesExpr, sortColsExpr, sortDirsExpr scm.Scmer) (scm.Scmer, scm.Scmer, bool) {
	schemas, schemasStatic := scanStaticListElements(schemasExpr)
	sortcols, columnsStatic := scanStaticListElements(sortColsExpr)
	if !schemasStatic || !columnsStatic || len(schemas) != len(sortcols) {
		return schemasExpr, valuesExpr, false
	}
	result := append([]scm.Scmer(nil), schemas...)
	compiledAny := false
	for i := range result {
		columns, static := scanStaticListElements(sortcols[i])
		if !static || len(columns) == 0 {
			continue
		}
		compiledSchema, compiledValues, compiled := compileScanOrderAccess(result[i], valuesExpr, sortcols[i], sortDirsExpr)
		if !compiled {
			continue
		}
		items, static := scanStaticListElements(compiledSchema)
		if !static {
			continue
		}
		result[i] = scm.NewSlice(items)
		valuesExpr = compiledValues
		compiledAny = true
	}
	if !compiledAny {
		return schemasExpr, valuesExpr, false
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice(result)}), valuesExpr, true
}

// pkEqual compares two partition key slices element-wise.
func pkEqual(a, b []scm.Scmer) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !scm.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// skipPartition uses binary search to skip all remaining items in the current
// partition of a shardqueue. Since items are sorted by (partition_key, order_key),
// all items of the same partition are contiguous — sort.Search finds the first
// item of the next partition in O(log n).
func skipPartition(q *globalqueue, qx *shardqueue, pk []scm.Scmer, n int) {
	idx := sort.Search(len(qx.items), func(i int) bool {
		for c := 0; c < n; c++ {
			if !scm.Equal(qx.scols[c](qx.items[i]), pk[c]) {
				return true
			}
		}
		return false
	})
	qx.consumeOrdered(idx, true)
	if len(qx.items) > 0 {
		heap.Fix(q, 0)
	} else {
		heap.Pop(q)
	}
}

type shardqueue struct {
	remote          *remoteOrderQueue
	shard           *storageShard
	readAccess      ReadAccess  // queue owns the selected generation through merge/projection
	writeAccess     WriteAccess // mutation queues retain M through their callbacks
	items           []uint32    // TODO: refactor to chan, so we can block generating too much entries
	universe        uint32      // visible recid upper bound captured by the shard scan
	candidateCount  int64
	err             scanError
	scols           []func(uint32) scm.Scmer // sort criteria column reader
	sortReaders     []ColumnReader           // queue-owned comparison leases, retained through global merge
	sortdirs        []func(...scm.Scmer) scm.Scmer
	sortless        []func(scm.Scmer, scm.Scmer) bool
	mapper          *ShardMapReducer
	postOrderMapper *ShardMapReducer
	callbackCols    []string  // per-table map columns (for multi-table merge)
	callback        scm.Scmer // per-table map function (for multi-table merge)
	tableIdx        int       // index into scanOrderMulti tables slice; 0 for single-table scan_order
}

// Ordered runs can interleave main and delta IDs. Discount all possible
// delta rows once, using the bound captured when the queue was built.
// Stream consumes the estimate only for main blocks.
func (s *shardqueue) remainingMainRows(window int) int {
	delta := max(0, int64(s.universe)-int64(s.shard.main_count))
	return max(0, window-int(delta))
}

// A queue owns prepared comparison readers until its ordered consumer finishes.
// Shard construction releases them on panic; successful construction transfers
// them to global/direct consumption, including early LIMIT and cancellation.
func (s *shardqueue) closeReaders() {
	if s.remote != nil {
		s.remote.close(nil)
	}
	readers := s.sortReaders
	s.sortReaders = nil
	releaseColumnReaders(readers)
	s.readAccess.Release()
	s.readAccess = ReadAccess{}
	s.writeAccess.Release()
	s.writeAccess = WriteAccess{}
}

const directScanOrderColumns = 8

// scanOrderResult bundles per-shard outputs for ordered scans.
type scanOrderResult struct {
	res            *shardqueue
	err            scanError // err.r != nil indicates an error
	inputCount     int64
	candidateCount int64
	outputCount    int64
}

type scanOrderStats struct {
	access         scanAccess
	inputCount     int64
	candidateCount int64
	outputCount    int64
	analyzeNs      int64
}

// sort interface for shardqueue (local) (TODO: heap could be more efficient because early-out will be cheaper)
func (s *shardqueue) Len() int {
	return len(s.items)
}
func (s *shardqueue) Less(i, j int) bool {
	if i >= len(s.items) || j >= len(s.items) {
		return i < j
	}
	cmpCount := len(s.scols)
	if len(s.sortless) < cmpCount {
		cmpCount = len(s.sortless)
	}
	for c := 0; c < cmpCount; c++ {
		a := s.scols[c](s.items[i])
		b := s.scols[c](s.items[j])
		if s.sortless[c](a, b) {
			return true
		} else if s.sortless[c](b, a) {
			return false
		} // else: go to next level
		// otherwise: move on to c++
	}
	return s.items[i] < s.items[j]
}
func (s *shardqueue) Swap(i, j int) {
	s.items[i], s.items[j] = s.items[j], s.items[i]
}

type globalqueue struct {
	q []*shardqueue
}

type topKHeap struct {
	items []uint32
	less  func(a, b uint32) bool
}

func (h *topKHeap) Len() int {
	return len(h.items)
}

func (h *topKHeap) Less(i, j int) bool {
	// Reverse the user-facing ordering so heap[0] stays the current worst item.
	return h.less(h.items[j], h.items[i])
}

func (h *topKHeap) Swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
}

func (h *topKHeap) Push(x any) {
	h.items = append(h.items, x.(uint32))
}

func (h *topKHeap) Pop() any {
	n := len(h.items)
	item := h.items[n-1]
	h.items = h.items[:n-1]
	return item
}

// sort interface for global shard-queue
func (s *globalqueue) Len() int {
	return len(s.q)
}
func (s *globalqueue) Less(i, j int) bool {
	if i >= len(s.q) || j >= len(s.q) {
		return i < j
	}
	if len(s.q[i].items) == 0 {
		return false
	}
	if len(s.q[j].items) == 0 {
		return true
	}
	cmpCount := len(s.q[i].scols)
	if len(s.q[j].scols) < cmpCount {
		cmpCount = len(s.q[j].scols)
	}
	if len(s.q[i].sortless) < cmpCount {
		cmpCount = len(s.q[i].sortless)
	}
	if len(s.q[j].sortless) < cmpCount {
		cmpCount = len(s.q[j].sortless)
	}
	for c := 0; c < cmpCount; c++ {
		a := s.q[i].scols[c](s.q[i].items[0])
		b := s.q[j].scols[c](s.q[j].items[0])
		if s.q[i].sortless[c](a, b) {
			return true
		} else if s.q[i].sortless[c](b, a) {
			return false
		} // else: go to next level
		// otherwise: move on to c++
	}
	// SQL leaves peer ordering unspecified, but adaptive batch windows need the
	// same physical order on every continuation. Shard UUID plus recid supplies
	// that internal total order without reading or sorting another column. This
	// also makes the empty-ORDER path repeatable while retaining greedy scans.
	if s.q[i].tableIdx != s.q[j].tableIdx {
		return s.q[i].tableIdx < s.q[j].tableIdx
	}
	left, right := s.q[i].orderedInputUUID(), s.q[j].orderedInputUUID()
	for k := range left {
		if left[k] != right[k] {
			return left[k] < right[k]
		}
	}
	return s.q[i].items[0] < s.q[j].items[0]
}
func (s *globalqueue) Swap(i, j int) {
	s.q[i], s.q[j] = s.q[j], s.q[i]
}
func (s *globalqueue) Push(x_ any) {
	x := x_.(*shardqueue)
	s.q = append(s.q, x)
}
func (s *globalqueue) Pop() any {
	result := s.q[len(s.q)-1]
	s.q[len(s.q)-1] = nil // already free the memory, so GC can also run during an uncompleted ordered scan
	s.q = s.q[0 : len(s.q)-1]
	return result
}

func topKByOrder(items []uint32, keep int, less func(a, b uint32) bool) []uint32 {
	if keep <= 0 || len(items) == 0 {
		return nil
	}
	if keep >= len(items) {
		out := append([]uint32(nil), items...)
		hybridsort.Slice(out, func(i, j int) bool {
			return less(out[i], out[j])
		})
		return out
	}
	// Every row in a strictly improving run beats all its predecessors.
	// Only its last keep rows can survive. Use the complete comparator,
	// including tie keys, and resume the heap at the first inversion.
	end := 1
	for end < len(items) && less(items[end], items[end-1]) {
		end++
	}
	end = max(end, keep)
	out := slices.Clone(items[end-keep : end])
	if end == len(items) {
		slices.Reverse(out)
		return out
	}
	h := &topKHeap{items: out, less: less}
	heap.Init(h)
	for _, item := range items[end:] {
		if less(item, h.items[0]) {
			h.items[0] = item
			heap.Fix(h, 0)
		}
	}
	hybridsort.Slice(out, func(i, j int) bool {
		return less(out[i], out[j])
	})
	return out
}

// TODO: helper function for priority-q. golangs implementation is kinda quirky, so do our own. container/heap especially lacks the function to test the value at front instead of popping it

// scanOrderTableSpec holds per-table parameters for scanOrderMulti.
type scanOrderTableSpec struct {
	columnInput   nativeTableInput
	producerInput *nativeMutationInput // explicit local producer input, not compiled or serialized

	dataTx          *TxContext // selected once for this actual native input
	dataBound       bool
	remoteBatchSize int      // shared coordinator window divided over shard jobs
	projectionCols  []string // record visitors request portable values for their retained physical IDs
	prefixMerge     *orderedPrefixAccess
	table           *table
	recset          *recSet
	conditionCols   []string
	condition       scm.Scmer
	acceptCols      []string
	accept          scm.Scmer
	sortcols        []scm.Scmer
	callbackCols    []string
	callback        scm.Scmer
	postOrderCols   []string
	postOrderFilter scm.Scmer
	accessSchema    scm.Scmer
	accessValues    []scm.Scmer
	// recordVisitor is an internal sink used by scan_order_batch_accept. When
	// present, globally ordered record IDs are delivered directly instead of
	// being mapped. The visitor must consume the slice before returning.
	recordVisitor func(*shardqueue, []uint32)
	// perTableOffset / perTableLimit: -1 disables per-table limiting for this
	// table; otherwise the first `perTableOffset` rows (in merge order) are
	// skipped and at most `perTableLimit` rows are emitted from this table.
	// NOTE: only well-defined when per-table sort direction matches the global
	// merge direction (shared sortdirs). Callers must enforce this.
	perTableOffset int
	perTableLimit  int
}

func streamScanOrderItems(spec *scanOrderTableSpec, queue *shardqueue, acc scm.Scmer, recids []uint32) (scm.Scmer, bool) {
	if queue.remote != nil {
		return queue.remote.stream(spec, queue, acc, recids)
	}
	if spec.recordVisitor != nil {
		spec.recordVisitor(queue, recids)
		return acc, false
	}
	return streamOrBreak(queue.mapper, acc, recids)
}

func (s *scanOrderTableSpec) backingTable() *table {
	if s.recset != nil {
		return s.recset.table
	}
	return s.table
}

// scanSortDirections binds the existing index-order callback ABI. Keep native
// identities intact: collation metadata and index compatibility use them.
// Non-native directions use the same prepared dispatcher as filter/map loops;
// only this ABI boundary needs a Go callable, not the ordinary scan callbacks.
func scanSortDirections(values []scm.Scmer) []func(...scm.Scmer) scm.Scmer {
	result := make([]func(...scm.Scmer) scm.Scmer, len(values))
	for i, value := range values {
		program := scm.PrepareSerialProc(value)
		if program.Kind == scm.SerialProcNative || program.Kind == scm.SerialProcRetainingNative {
			result[i] = program.Function
		} else {
			result[i] = func(args ...scm.Scmer) scm.Scmer { return program.Call(args) }
		}
	}
	return result
}

// listScanSortParameters reads the same named procedure inputs as native
// table sort readers. A compiled callable retains its source parameter contract;
// source annotations describe that value and are not callback arguments.
func listScanSortParameters(value scm.Scmer) []scm.Scmer {
	value = value.WithoutSourceInfo()
	var procedure *scm.Proc
	if value.IsProc() {
		procedure = value.Proc()
	} else if value.IsNativeFunc() {
		if function, ok := value.Any().(func(...scm.Scmer) scm.Scmer); ok {
			procedure = scm.JITProcForFunction(function)
		}
	}
	if procedure == nil {
		return nil
	}
	snapshot := procedure.Snapshot()
	parameters, _ := scmerSlice(snapshot.Params)
	return parameters
}

// scanSortHasInvocationContext keeps scan-bound transaction inputs out of
// persistent computed index definitions. Even an unused formal remains in the
// mapper's input vector; only the ordinary sort reader binds it per invocation.
func scanSortHasInvocationContext(params []scm.Scmer) bool {
	for _, param := range params {
		if scm.String(param.WithoutSourceInfo()) == "$tx" {
			return true
		}
	}
	return false
}

// extendBoundariesWithSortCols inserts sort columns before candidate matchers
// when all existing filter boundaries are point lookups. The relation callback
// is the complete ordering contract, including collation, direction and NULLs.
func extendBoundariesWithSortCols(b analyzedBoundaries, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer) (analyzedBoundaries, bool) {
	original := b
	allEq := true
	for _, bi := range b {
		if !boundaryIsPoint(bi) {
			allEq = false
			break
		}
	}
	canAppendSortPrefix := len(sortcols) > 0 && len(sortdirs) >= len(sortcols)
	if !allEq || !canAppendSortPrefix {
		return b, false
	}
	insertSortedBoundary := func(bound analyzedBoundary) {
		at := len(b)
		for i := range b {
			if !b[i].matcher.IsSorted() {
				at = i
				break
			}
		}
		b = append(b, analyzedBoundary{})
		copy(b[at+1:], b[at:])
		b[at] = bound
	}
	for i, scol := range sortcols {
		if sortdirs[i] == nil {
			return original, false
		}
		orderMeta := orderRelationMeta(sortdirs[i])
		if scol.IsString() {
			col := scol.String()
			already := false
			for _, bi := range b {
				if bi.col == col && bi.matcher.IsSorted() {
					already = true
					break
				}
			}
			if !already {
				insertSortedBoundary(analyzedBoundary{col: col, matcher: RangeMatcher, lower: scm.NewNil(), upper: scm.NewNil(), order: sortdirs[i], orderMeta: orderMeta})
			}
			continue
		}
		proc, ok := scol.Any().(scm.Proc)
		if !ok && scol.IsProc() {
			proc = scol.Proc().Snapshot()
			ok = true
		}
		if !ok {
			return original, false
		}
		var procParams []scm.Scmer
		if proc.Params.IsSlice() {
			procParams = proc.Params.Slice()
		}
		if len(procParams) == 0 || scanSortHasInvocationContext(procParams) {
			return original, false
		}
		sortCondCols := make([]string, len(procParams))
		for j, param := range procParams {
			if param.IsSymbol() {
				sortCondCols[j] = param.String()
			} else {
				sortCondCols[j] = scm.String(param)
			}
		}
		if !isRawDataset(procParams, proc.Body) {
			return original, false
		}
		canon := canonicalColName(proc.Body, procParams, sortCondCols)
		mc, mf := buildComputedFn(proc.Body, proc.Params, proc.En, sortCondCols)
		if mf.IsNil() || mc == nil {
			return original, false
		}
		already := false
		for _, bi := range b {
			if bi.col == canon && bi.matcher.IsSorted() {
				already = true
				break
			}
		}
		if !already {
			insertSortedBoundary(analyzedBoundary{col: canon, matcher: RangeMatcher, lower: scm.NewNil(), upper: scm.NewNil(), order: sortdirs[i], orderMeta: orderMeta, mapCols: mc, mapFn: mf})
		}
	}
	return b, len(sortcols) > 0
}

// scanOrderBoundaries resolves the requested native key order once at setup.
// Its computed expressions use the same canonical names and raw-row proof as
// the index mapper; invocation-dependent expressions retain the sorting path.
func scanOrderBoundaries(sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer) (analyzedBoundaries, bool) {
	if len(sortcols) == 0 || len(sortdirs) < len(sortcols) {
		return nil, false
	}
	result := make(analyzedBoundaries, 0, len(sortcols))
	for i, sortcol := range sortcols {
		if sortdirs[i] == nil {
			return nil, false
		}
		boundary := analyzedBoundary{matcher: RangeMatcher, order: sortdirs[i], orderMeta: orderRelationMeta(sortdirs[i]), lowerInclusive: true, upperInclusive: true}
		if sortcol.IsString() {
			boundary.col = sortcol.String()
		} else {
			var proc scm.Proc
			if sortcol.IsProc() {
				proc = sortcol.Proc().Snapshot()
			} else if value, ok := sortcol.Any().(scm.Proc); ok {
				proc = value
			} else {
				return nil, false
			}
			if !proc.Params.IsSlice() || len(proc.Params.Slice()) == 0 {
				return nil, false
			}
			params := proc.Params.Slice()
			if scanSortHasInvocationContext(params) || !isRawDataset(params, proc.Body) {
				return nil, false
			}
			columns := make([]string, len(params))
			for j, param := range params {
				columns[j] = scm.String(param)
			}
			boundary.col = canonicalColName(proc.Body, params, columns)
			boundary.mapCols, boundary.mapFn = buildComputedFn(proc.Body, proc.Params, proc.En, columns)
			if boundary.mapFn.IsNil() || boundary.mapCols == nil {
				return nil, false
			}
		}
		result = append(result, boundary)
	}
	return result, true
}

// extendScanAccessWithSortCols preserves a matching ordered range prefix and
// appends only its missing ORDER BY suffix. Equality coordinates are constant
// over the candidate domain; every non-point coordinate must match in sequence
// and carry the exact native relation. A mismatch retains the sorting path.
func extendScanAccessWithSortCols(access scanAccess, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer) (scanAccess, bool) {
	order, known := scanOrderBoundaries(sortcols, sortdirs)
	if !known {
		return access, false
	}
	point := func(column string) bool {
		for i := 0; i < access.len(); i++ {
			if access.boundaryColumn(i) == column && access.boundaryAnalyzer(i) == EqualMatcher {
				return true
			}
		}
		return false
	}
	sortedEnd := 0
	for sortedEnd < access.len() && access.boundaryAnalyzer(sortedEnd).IsSorted() {
		sortedEnd++
	}
	next := 0
	for next < sortedEnd && scanAccessBoundaryIsPoint(access, next) {
		next++
	}
	inserted := make(analyzedBoundaries, 0, len(order))
	for _, requested := range order {
		if point(requested.col) {
			continue
		}
		if next < sortedEnd {
			relation, metadata := access.boundaryOrder(next)
			if relation == nil || access.boundaryColumn(next) != requested.col {
				return access, false
			}
			if metadata == "" {
				metadata = orderRelationMeta(relation)
			}
			if metadata != requested.orderMeta {
				return access, false
			}
			next++
		} else {
			inserted = append(inserted, requested)
		}
	}
	if next < sortedEnd {
		return access, false
	}
	if len(inserted) != 0 {
		// Invocation segments may already own mandatory join constraints. Do
		// not replace or move them to manufacture an ORDER prefix.
		if sortedEnd > int(access.compiledCount) || (access.runtime != nil && len(access.runtime.inserted.items) != 0) {
			return access, false
		}
		runtime := access.ensureRuntime()
		runtime.insertAt = sortedEnd
		runtime.inserted = scanAccessSegmentFromAnalyzed(inserted)
	}
	return access, true
}

// A boundary-order proof alone covers only the filtering prefix. Before early
// LIMIT or skipping a sort, prove every requested coordinate against the actual
// selected index, including tie keys absent from that filtering prefix.
func indexCoversScanOrder(index *StorageIndex, active bool, bounds scanAccess, effectiveCols int, requested analyzedBoundaries) bool {
	if !indexCoversBoundaryOrder(index, active, bounds, effectiveCols) || len(requested) == 0 {
		return false
	}
	point := func(column string) bool {
		for i := 0; i < bounds.len(); i++ {
			if bounds.boundaryColumn(i) == column && bounds.boundaryAnalyzer(i) == EqualMatcher {
				return true
			}
		}
		return false
	}
	position := 0
	for _, key := range requested {
		for position < len(index.Cols) && index.Cols[position] != key.col && point(index.Cols[position]) {
			position++
		}
		if position >= len(index.Cols) || position >= len(index.ColOrderMeta) ||
			index.Cols[position] != key.col || index.ColOrderMeta[position] != key.orderMeta ||
			!index.columnIsSorted(position) {
			return false
		}
		position++
	}
	return true
}

func indexCoversBoundaryOrder(index *StorageIndex, active bool, bounds scanAccess, effectiveCols int) bool {
	if !active || index == nil {
		return false
	}
	orderCols := 0
	for i := 0; i < bounds.len(); i++ {
		order, orderMeta := bounds.boundaryOrder(i)
		if order == nil || scanAccessBoundaryIsPoint(bounds, i) {
			continue
		}
		orderCols++
		if i >= effectiveCols || i >= len(index.Cols) || i >= len(index.ColOrder) {
			return false
		}
		if orderMeta == "" {
			orderMeta = orderRelationMeta(order)
		}
		if index.Cols[i] != bounds.boundaryColumn(i) || i >= len(index.ColOrderMeta) || index.ColOrderMeta[i] != orderMeta {
			return false
		}
	}
	return orderCols > 0
}

// orderedIndexUsageWeight estimates how much of one full scan an ordered
// index would save. Building the permutation costs O(n log n), while an
// unindexed Top-k scan costs O(n log k). Savings therefore accumulate slowly
// for tiny windows and at the normal rate for large offsets or full scans.
func orderedIndexUsageWeight(rows, kept int) float64 {
	if rows <= 1 || kept < 0 || kept >= rows {
		return 1
	}
	if kept < 1 {
		kept = 1
	}
	weight := 2 * math.Max(1, math.Log2(float64(kept)+1)) / math.Log2(float64(rows)+1)
	if weight > 1 {
		return 1
	}
	return weight
}

// orderedScanIndexUsageWeight distinguishes a selective access path from a
// pure ORDER BY Top-k. A restrictive boundary can avoid the complete scan, so
// it must train the autoindex at the normal rate even when the result window is
// tiny. Unbounded order boundaries only accelerate Top-k and retain the lower
// build weight above.
func orderedScanIndexUsageWeight(bounds scanAccess, rows, kept int) float64 {
	for i := 0; i < bounds.len(); i++ {
		if !scanAccessBoundaryIsUnboundedOrder(bounds, i) {
			return 1
		}
	}
	return orderedIndexUsageWeight(rows, kept)
}

// scanOrderMulti performs an ordered scan across one or more tables, merging
// results from all tables' shards into a single globally sorted stream.
// Each table has its own filter, sort columns and fused map-reducer, while sort
// directions, offset/limit and the neutral value are shared.
func scanOrderMulti(currentTx *TxContext, tables []scanOrderTableSpec, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer) scm.Scmer {
	for index := range tables {
		if tables[index].dataBound {
			continue
		}
		var finishRead nativeTableReadRelease
		var finishWrite func()
		defer func() {
			defer finishRead.release()
			if finishWrite != nil {
				finishWrite()
			}
		}()
		input := tables[index].backingTable()
		if scanMutates(tables[index].callbackCols) {
			tables[index].dataTx, finishWrite = input.writeDataContext(currentTx)
			topology := input.pinActiveTopology()
			defer topology.releaseOperation()
			tables[index].columnInput = input.bindColumnInput(tables[index].dataTx)
			tables[index].columnInput.topology = topology
		} else {
			var inputAccess scanAccess
			if nativeCatalogRelation(input) {
				var compiled bool
				inputAccess, compiled = scanAccessFromScheme(tables[index].accessSchema, tables[index].accessValues, nil)
				if !compiled {
					panic("scan_order received an invalid compiled access schema")
				}
			}
			tables[index].dataTx, tables[index].columnInput, finishRead = input.readDataContext(currentTx, inputAccess)
		}
		tables[index].dataBound = true
	}

	for i := range tables {
		if scanMutates(tables[i].callbackCols) {
			release := tables[i].backingTable().admitNativeMutationCallbacks(tables[i].dataTx)
			defer release()
		}
	}
	for i := range tables {
		if slices.Contains(tables[i].callbackCols, "$update") {
			tables[i].backingTable().admitCheckMutation(tables[i].dataTx, "ordered UPDATE/DELETE")
		}
	}
	shards := 0
	for i := range tables {
		if tables[i].recset != nil {
			shards += len(tables[i].recset.shards)
		} else {
			shards += len(tables[i].columnInput.topology.shards)
		}
	}
	for i := range tables {
		tables[i].remoteBatchSize = orderedScanBatchSize(shards, limit)
	}
	for i := range tables {
		if contributionMutationColumns(tables[i].callbackCols) {
			t := tables[i].backingTable()
			t.beginContributionMutation()
			defer t.endContributionMutation()
		}
	}
	execStart := time.Now()
	ss := SessionStateFromTx(currentTx)

	total_limit := -1
	if limitPartitionCols == 0 && limit >= 0 {
		total_limit = offset + limit
	}

	var q globalqueue
	resultChannels := make([]chan scanOrderResult, 0, len(tables))
	doneChannels := make([]<-chan struct{}, 0, len(tables))
	var ownedQueues []*shardqueue
	defer func() {
		// Producers have bounded result channels. On an early error, join them
		// before draining uncollected ownership; no producer can outlive cleanup.
		for _, done := range doneChannels {
			<-done
		}
		for _, channel := range resultChannels {
		drain:
			for {
				select {
				case message, ok := <-channel:
					if !ok {
						break drain
					}
					if message.res != nil {
						ownedQueues = append(ownedQueues, message.res)
					}
				default:
					break drain
				}
			}
		}
		closeOrderedQueues(ownedQueues)
	}()
	querySeq := querySeqFromTx(currentTx)
	stats := make([]scanOrderStats, len(tables))

	// Launch shard-parallel scans for each table
	for ti := range tables {
		spec := &tables[ti]
		currentTx := spec.dataTx
		var q_ chan scanOrderResult
		t := spec.backingTable()
		touchTempColumns(t, spec.conditionCols, spec.callbackCols)
		touchTempColumns(t, spec.acceptCols, nil)

		// Per-table top-K hint: when perTableLimit is set, each shard only
		// needs to return the top (perTableOffset + perTableLimit) rows in
		// per-table sort order. This prunes work at the shard level before
		// the merge enforces the per-table offset/limit globally.
		shardTotalLimit := total_limit
		// A post-order predicate can reject any prefix of the ordered stream.
		// Shards therefore cannot truncate before the global merge has applied it.
		if !spec.postOrderFilter.IsNil() {
			shardTotalLimit = -1
		}
		if spec.perTableLimit >= 0 {
			ptTotal := spec.perTableLimit
			if spec.perTableOffset > 0 {
				ptTotal += spec.perTableOffset
			}
			if shardTotalLimit < 0 || ptTotal < shardTotalLimit {
				shardTotalLimit = ptTotal
			}
		}

		// Boundary analysis per table
		analyzeStart := time.Now()
		scratch := acquireScanAnalyzeScratch()
		defer releaseScanAnalyzeScratch(scratch)
		bounds, compiled := scanAccessFromScheme(spec.accessSchema, spec.accessValues, nil)
		bounds.columnInput = spec.columnInput
		bounds.producerInput = spec.producerInput
		if !compiled {
			panic("scan_order received an invalid compiled access schema")
		}
		if bounds.impossible() {
			stats[ti].analyzeNs = time.Since(analyzeStart).Nanoseconds()
			continue
		}
		bounds = bounds.useScratch(scratch)
		bounds, _ = extendScanAccessWithSortCols(bounds, spec.sortcols, sortdirs)
		runtime := bounds.ensureRuntime()
		runtime.extra = scanAccessSegmentFromAnalyzed(appendRecSetBoundary(nil, spec.recset))
		remoteBounds, remoteSpec := spec.portableOrderInput(bounds)
		if spec.prefixMerge != nil {
			bounds = orderedPrefixBounds(bounds, spec.prefixMerge)
		}
		if Settings.ScanDebugging {
			dbg := fmt.Sprintf("[SCAN_ORDER_MULTI] %s.%s", t.schema.Name, t.Name)
			for i := 0; i < bounds.len(); i++ {
				dbg += fmt.Sprintf(" %s:[%v..%v]", bounds.boundaryColumn(i),
					bounds.boundValue(i, false), bounds.boundValue(i, true))
			}
			indexBounds := newScanIndexBounds(bounds)
			dbg += fmt.Sprintf(" lower-count=%d upper=%v", indexBounds.len(), indexBounds.upperLast())
			fmt.Println(dbg)
		}

		for i := 0; i < bounds.len(); i++ {
			t.AddPartitioningScore([]string{bounds.boundaryColumn(i)}, bounds.boundaryAnalyzer(i) != EqualMatcher)
		}
		analyzeNs := time.Since(analyzeStart).Nanoseconds()
		stats[ti].access = bounds
		stats[ti].analyzeNs = analyzeNs

		// Capture closure variables
		callbackCols := spec.callbackCols
		callback := spec.callback
		conditionCols := spec.conditionCols
		condition := spec.condition
		acceptCols := spec.acceptCols
		accept := spec.accept
		sortcols := spec.sortcols
		tableBounds := bounds
		tableIdx := ti
		shardLimit := shardTotalLimit

		if spec.recset != nil {
			q_ = make(chan scanOrderResult, len(spec.recset.shards))
			if len(sortcols) > 0 {
				// Preserve the RecSet's shard order when merging equal sort keys,
				// but compute each shard's sorted run within the query fanout budget.
				// Results belong to distinct slots until the fanout has completed.
				parts := spec.recset.shards
				results := make([]scanOrderResult, len(parts))
				done := runFanoutTasks(currentTx, len(parts), func(index int, _ bool) {
					part := parts[index]
					if part.count == 0 {
						return
					}
					withTxSession(currentTx, func() scm.Scmer {
						defer func() {
							if r := recover(); r != nil {
								results[index] = scanOrderResult{err: scanError{r, string(debug.Stack())}}
							}
						}()
						// Cancellation remains at the scheduling boundary, never inside a shard.
						if ss != nil && ss.IsKilledSeq(querySeq) {
							panic("query killed")
						}
						res := part.shard.scan_order(tableBounds, conditionCols, condition, acceptCols, accept, sortcols, sortdirs, limitPartitionCols, offset, shardLimit, callbackCols, currentTx, ss)
						if res.remote == nil && len(res.items) != 0 {
							res.shard.retainMutationSource(currentTx, spec.producerInput, spec.projectionCols)
						}
						res.callbackCols = callbackCols
						res.callback = callback
						res.tableIdx = tableIdx
						results[index] = scanOrderResult{res: res, inputCount: part.count, candidateCount: part.count, outputCount: int64(len(res.items))}
						return scm.NewNil()
					})
				})
				if done != nil {
					<-done
				}
				for index, result := range results {
					if parts[index].count > 0 {
						q_ <- result
					}
				}
			} else {
				activeParts := make([]int, 0, len(spec.recset.shards))
				for i := range spec.recset.shards {
					if spec.recset.shards[i].count > 0 {
						activeParts = append(activeParts, i)
					}
				}
				done := runFanoutTasks(currentTx, len(activeParts), func(taskIndex int, _ bool) {
					part := spec.recset.shards[activeParts[taskIndex]]
					withTxSession(currentTx, func() scm.Scmer {
						defer func() {
							if r := recover(); r != nil {
								q_ <- scanOrderResult{err: scanError{r, string(debug.Stack())}}
							}
						}()
						// Cancellation contract: check only at the scheduling boundary, before entering
						// the shard. Row execution runs atomically without cancellation checks.
						if ss != nil && ss.IsKilledSeq(querySeq) {
							panic("query killed")
						}
						res := part.shard.scan_order(tableBounds, conditionCols, condition, acceptCols, accept, sortcols, sortdirs, limitPartitionCols, offset, shardLimit, callbackCols, currentTx, ss)
						if res.remote == nil && len(res.items) != 0 {
							res.shard.retainMutationSource(currentTx, spec.producerInput, spec.projectionCols)
						}
						res.callbackCols = callbackCols
						res.callback = callback
						res.tableIdx = tableIdx
						q_ <- scanOrderResult{res: res, inputCount: part.count, candidateCount: part.count, outputCount: int64(len(res.items))}
						return scm.NewNil()
					})
				})
				if done != nil {
					doneChannels = append(doneChannels, done)
				}
			}
		} else {
			done := t.iterateShardsParallel(currentTx, tableBounds, func(shards int) {
				q_ = make(chan scanOrderResult, shards)
			}, func(s *storageShard, solo bool, acquisitionFailure any) {
				defer func() {
					if r := recover(); r != nil {
						q_ <- scanOrderResult{err: scanError{r, string(debug.Stack())}}
					}
				}()
				// Cancellation contract: check only at the scheduling boundary, before entering
				// the shard. Row execution runs atomically without cancellation checks.
				if ss != nil && ss.IsKilledSeq(querySeq) {
					panic("query killed")
				}
				var res *shardqueue
				if acquisitionFailure != nil {
					res = delegateOrderedQueue(currentTx, s, remoteBounds, remoteSpec, sortdirs, limitPartitionCols, offset, shardLimit, acquisitionFailure)
				} else {
					res = s.scan_order(tableBounds, conditionCols, condition, acceptCols, accept, sortcols, sortdirs, limitPartitionCols, offset, shardLimit, callbackCols, currentTx, ss)
				}
				if res.remote == nil && len(res.items) != 0 {
					res.shard.retainMutationSource(currentTx, spec.producerInput, spec.projectionCols)
				}
				res.callbackCols = callbackCols
				res.callback = callback
				res.tableIdx = tableIdx
				inputCount := int64(s.main_count) + int64(s.plannerDeltaRows.Load())
				outputCount := int64(len(res.items))
				if res.remote != nil {
					inputCount = int64(res.universe)
					outputCount = int64(res.remote.total)
				}
				q_ <- scanOrderResult{res: res, inputCount: inputCount, candidateCount: res.candidateCount, outputCount: outputCount}
			})
			if done != nil {
				doneChannels = append(doneChannels, done)
			}
		}

		resultChannels = append(resultChannels, q_)
	}

	// Each registered domain fits entirely in its own channel, including
	// synchronous fanout. Completion therefore never waits for collection.
	for _, done := range doneChannels {
		<-done
	}

	// Collect shard results into globalqueue
	var scanErr scanError
	for _, q_ := range resultChannels {
		close(q_)
		for msg := range q_ {
			if msg.res != nil {
				ownedQueues = append(ownedQueues, msg.res)
			}
			if msg.err.r != nil {
				if scanErr.r == nil {
					scanErr = msg.err
				}
				continue
			}
			if scanErr.r != nil {
				continue
			}
			if msg.res != nil && len(msg.res.items) > 0 {
				heap.Push(&q, msg.res)
			}
			if msg.res != nil && msg.res.tableIdx >= 0 && msg.res.tableIdx < len(stats) {
				tableStats := &stats[msg.res.tableIdx]
				tableStats.inputCount += msg.inputCount
				tableStats.candidateCount += msg.candidateCount
				if tables[msg.res.tableIdx].postOrderFilter.IsNil() {
					tableStats.outputCount += msg.outputCount
				}
			}
		}
	}
	if scanErr.r != nil {
		panic(scanErr)
	}

	result, _ := mergeScanOrderQueues(currentTx, tables, q, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue, stats)
	logScanOrderStats(execStart, tables, stats)
	return result
}

// Local and remote sorted runs share this one coordinator ordering, partition,
// post-order acceptance and serial accumulator contract.
func mergeScanOrderQueues(currentTx *TxContext, tables []scanOrderTableSpec, q globalqueue, limitPartitionCols, offset, limit int, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer, stats []scanOrderStats) (scm.Scmer, bool) {
	// Merge-collect phase: merge sorted shardqueues from all tables
	akkumulator := scm.ApplyOnce(neutral, nil)
	hadValue := false
	// initialize MapReducers per shard (each shard uses its table's callbackCols/callback)
	for _, sq := range q.q {
		spec := &tables[sq.tableIdx]
		inputTx := currentTx
		if spec.dataBound {
			inputTx = spec.dataTx
		}
		if sq.remote != nil {
			continue
		}
		if spec.recordVisitor == nil {
			sq.mapper = sq.shard.OpenMapReducer(sq.callbackCols, sq.callback, false, 0, nil, inputTx, tables[sq.tableIdx].columnInput)
			sq.mapper.exactUpdate = sq.mapper.exactUpdate || spec.producerInput.exactEventFor(sq.shard.t, inputTx, nativeMutationUpdate)
			// A shared LIMIT or a post-order predicate can discard an entire
			// run. Only charge work known to reach this local reducer.
			if sq.mapper.needsScanEstimate() && limitPartitionCols == 0 && offset == 0 && limit < 0 &&
				spec.perTableOffset <= 0 && spec.perTableLimit < 0 && spec.postOrderFilter.IsNil() {
				sq.mapper.bufferRemainingRows = sq.remainingMainRows(len(sq.items))
			}
		}
		if !spec.postOrderFilter.IsNil() {
			sq.postOrderMapper = sq.shard.OpenMapper(
				spec.postOrderCols,
				spec.postOrderFilter,
				false, inputTx, tables[sq.tableIdx].columnInput,
			)
		}
	}

	// The optional record visitor makes this batch escape even though ordered
	// scans consume it synchronously. Keep one exclusive, pointer-free 4 KiB
	// workspace per active merge instead of allocating it for every invocation.
	buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(defaultScanBufferSize)
	defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
	bufN := 0
	var bufShard *shardqueue
	breakCaught := false

	// Per-partition offset/limit state. When limitPartitionCols == 0 this
	// degenerates to a single partition covering all rows (= global limit).
	var prevPK []scm.Scmer
	partOffset := offset
	partLimit := limit

	// Per-table offset/limit state. Applied BEFORE partition/global logic.
	// -1 entries disable per-table limiting for that table.
	tablePartOffset := make([]int, len(tables))
	tablePartLimit := make([]int, len(tables))
	for ti := range tables {
		tablePartOffset[ti] = tables[ti].perTableOffset
		tablePartLimit[ti] = tables[ti].perTableLimit
	}

	for !breakCaught && len(q.q) > 0 {
		qx := q.q[0]

		if len(qx.items) == 0 {
			heap.Pop(&q)
			continue
		}

		ti := qx.tableIdx
		// Extract partition key from leading sort columns (empty slice when limitPartitionCols == 0)
		peekItem := qx.items[0]
		curPK := make([]scm.Scmer, limitPartitionCols)
		for c := 0; c < limitPartitionCols && c < len(qx.scols); c++ {
			curPK[c] = qx.scols[c](peekItem)
		}
		// Detect partition change (first row or key differs)
		if prevPK == nil || !pkEqual(prevPK, curPK) {
			// Flush buffer before partition switch
			if bufN > 0 && bufShard != nil {
				akkumulator, breakCaught = streamScanOrderItems(&tables[bufShard.tableIdx], bufShard, akkumulator, buf[:bufN])
				hadValue = true
				bufN = 0
				if breakCaught {
					break
				}
			}
			partOffset = offset
			partLimit = limit
			prevPK = curPK
		}

		// This predicate intentionally runs after ordering, but before offsets and
		// limits are counted. It supports expensive nested lookup acceptance without
		// turning callback-controlled panics into an execution-control mechanism.
		if !qx.acceptOrderedPostFilter(&tables[ti], peekItem) {
			qx.consumeOrdered(1, true)
			if len(qx.items) > 0 {
				heap.Fix(&q, 0)
			} else {
				heap.Pop(&q)
			}
			continue
		}
		if !tables[ti].postOrderFilter.IsNil() {
			stats[ti].outputCount++
		}

		// Per-table offsets and limits count only post-order accepted records.
		if ti < len(tablePartLimit) && tablePartLimit[ti] == 0 {
			heap.Pop(&q)
			continue
		}
		if ti < len(tablePartOffset) && tablePartOffset[ti] > 0 {
			tablePartOffset[ti]--
			qx.consumeOrdered(1, true)
			if len(qx.items) > 0 {
				heap.Fix(&q, 0)
			} else {
				heap.Pop(&q)
			}
			continue
		}
		// Per-partition offset skip
		if partOffset > 0 {
			partOffset--
			qx.consumeOrdered(1, true)
			if len(qx.items) > 0 {
				heap.Fix(&q, 0)
			} else {
				heap.Pop(&q)
			}
			continue
		}
		// Per-partition limit exhausted
		if partLimit == 0 {
			if limitPartitionCols > 0 {
				// Bulk-skip rest of partition via binary search (O(log n))
				skipPartition(&q, qx, prevPK, limitPartitionCols)
				continue // proceed to next partition
			}
			// limitPartitionCols == 0: single partition = all done
			break
		}
		partLimit--
		if ti < len(tablePartLimit) && tablePartLimit[ti] > 0 {
			tablePartLimit[ti]--
		}

		// Pop one item from the global merge
		item := qx.items[0]
		qx.consumeOrdered(1, false)

		// If shard changed, flush the buffer to the previous shard's mapper
		if bufShard != nil && bufShard != qx {
			akkumulator, breakCaught = streamScanOrderItems(&tables[bufShard.tableIdx], bufShard, akkumulator, buf[:bufN])
			hadValue = true
			bufN = 0
			if breakCaught {
				break
			}
		}

		// Accumulate item into buffer
		bufShard = qx
		buf[bufN] = item
		bufN++

		// Flush if buffer full
		if bufN == len(buf) || qx.remote != nil && bufN >= max(1, qx.remote.pageSize/2) {
			akkumulator, breakCaught = streamScanOrderItems(&tables[bufShard.tableIdx], bufShard, akkumulator, buf[:bufN])
			hadValue = true
			bufN = 0
			if breakCaught {
				break
			}
		}

		// Re-heapify or remove exhausted shard
		if len(qx.items) > 0 {
			heap.Fix(&q, 0)
		} else {
			heap.Pop(&q)
		}
	}
	// Flush remaining buffer
	if !breakCaught && bufN > 0 && bufShard != nil {
		akkumulator, _ = streamScanOrderItems(&tables[bufShard.tableIdx], bufShard, akkumulator, buf[:bufN])
		hadValue = true
	}
	if !hadValue && isOuter && len(tables) > 0 {
		cbCols := tables[0].callbackCols
		cb := tables[0].callback
		nullArgs := make([]scm.Scmer, len(cbCols)+1)
		nullArgs[0] = akkumulator
		mapReduceProgram := scm.PrepareSerialProc(cb)
		akkumulator = mapReduceProgram.Call(nullArgs)
	}
	if !hadValue && !isOuter {
		akkumulator = scm.ApplyOnce(notFoundValue, nil)
	}
	return akkumulator, hadValue
}

func logScanOrderStats(execStart time.Time, tables []scanOrderTableSpec, stats []scanOrderStats) {
	execNs := time.Since(execStart).Nanoseconds()
	for i := range tables {
		tableStats := stats[i]
		if !Settings.ScanDebugging && tableStats.candidateCount <= int64(Settings.AnalyzeMinItems) {
			continue
		}
		spec := &tables[i]
		tbl := spec.backingTable()
		filterEnc := ""
		if proc, ok := spec.condition.Any().(scm.Proc); ok {
			var params []scm.Scmer
			if proc.Params.IsSlice() {
				params = proc.Params.Slice()
			} else if arr, ok := proc.Params.Any().([]scm.Scmer); ok {
				params = arr
			}
			filterEnc = scm.ExpressionName(proc.Body, spec.conditionCols, params)
		}
		var sb strings.Builder
		for j, sortcol := range spec.sortcols {
			if j > 0 {
				sb.WriteByte('|')
			}
			if sortcol.IsString() {
				sb.WriteString(sortcol.String())
			} else {
				scm.WriteExpressionName(sortcol, &sb, nil, nil)
			}
		}
		orderEnc := sb.String()
		indexColsEnc := scanAccessIndexCols(tableStats.access)
		enqueueScanLog(scanLogEvent{
			schema: tbl.schema.Name, table: tbl.Name, ordered: true,
			filter: filterEnc, order: orderEnc, indexCols: indexColsEnc,
			inputCount: tableStats.inputCount, candidateCount: tableStats.candidateCount,
			outputCount: tableStats.outputCount, analyzeNs: tableStats.analyzeNs, execNs: execNs,
		})
	}
}

func directScanOrderNullResult(callbackCols []string, callback, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer) scm.Scmer {
	if !isOuter {
		return scm.ApplyOnce(notFoundValue, nil)
	}
	var local [directScanOrderColumns + 1]scm.Scmer
	var args []scm.Scmer
	if len(callbackCols) > directScanOrderColumns {
		args = make([]scm.Scmer, len(callbackCols)+1)
	} else {
		args = local[:len(callbackCols)+1]
	}
	args[0] = scm.ApplyOnce(neutral, nil)
	callbackProgram := scm.PrepareSerialProc(callback)
	return callbackProgram.Call(args)
}

func flushDirectScanOrder(mapper *ShardMapReducer, accumulator scm.Scmer, stream []uint32, alreadyBroke bool) (scm.Scmer, bool, bool) {
	if len(stream) == 0 || alreadyBroke {
		return accumulator, alreadyBroke, false
	}
	accumulator, broke := streamOrBreak(mapper, accumulator, stream)
	return accumulator, broke, true
}

func consumeDirectScanOrder(queue *shardqueue, spec *scanOrderTableSpec, currentTx *TxContext, limitPartitionCols, offset, limit int, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer) (scm.Scmer, bool, int64) {
	defer queue.closeReaders()
	if queue.remote != nil {
		queue.callbackCols, queue.callback = spec.callbackCols, spec.callback
		result, hadValue := mergeScanOrderQueues(currentTx, []scanOrderTableSpec{*spec}, globalqueue{q: []*shardqueue{queue}}, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue, make([]scanOrderStats, 1))
		return result, hadValue, int64(queue.remote.total)
	}
	if len(queue.items) == 0 {
		return directScanOrderNullResult(spec.callbackCols, spec.callback, neutral, isOuter, notFoundValue), false, 0
	}

	var mapperStorage ShardMapReducer
	var mapperWorkspace shardMapReducerWorkspace
	mapper := &mapperStorage
	if mapReducerCanUseReadWorkspace(spec.callbackCols) {
		prepareReadMapReducerStorage(&mapperStorage, &mapperWorkspace, len(spec.callbackCols))
		queue.shard.initReadMapReducer(&mapperStorage, spec.callbackCols, spec.callback, false, currentTx, spec.columnInput)
	} else {
		mapper = queue.shard.OpenMapReducer(spec.callbackCols, spec.callback, false, 0, nil, currentTx, spec.columnInput)
		mapper.exactUpdate = mapper.exactUpdate || spec.producerInput.exactEventFor(queue.shard.t, currentTx, nativeMutationUpdate)
	}
	defer mapper.Close()
	var postOrderMapper *ShardMapReducer
	if !spec.postOrderFilter.IsNil() {
		postOrderMapper = queue.shard.OpenMapper(spec.postOrderCols, spec.postOrderFilter, false, currentTx, spec.columnInput)
		defer postOrderMapper.Close()
	}
	if limitPartitionCols == 0 && postOrderMapper == nil {
		start := offset
		if start < 0 {
			start = 0
		}
		if start > len(queue.items) {
			start = len(queue.items)
		}
		end := len(queue.items)
		if limit >= 0 && limit < end-start {
			end = start + limit
		}
		accumulator := scm.ApplyOnce(neutral, nil)
		hadValue := false
		if mapper.needsScanEstimate() {
			mapper.bufferRemainingRows = queue.remainingMainRows(end - start)
		}
		for start < end {
			batchEnd := start + defaultScanBufferSize
			if batchEnd > end {
				batchEnd = end
			}
			var broke bool
			accumulator, broke = streamOrBreak(mapper, accumulator, queue.items[start:batchEnd])
			hadValue = true
			if broke {
				break
			}
			start = batchEnd
		}
		mapper.FlushSideEffects()
		if !hadValue {
			return directScanOrderNullResult(spec.callbackCols, spec.callback, accumulator, isOuter, notFoundValue), false, int64(len(queue.items))
		}
		return accumulator, true, int64(len(queue.items))
	}

	var streamStorage [defaultScanBufferSize]uint32
	stream := streamStorage[:0]
	accumulator := scm.ApplyOnce(neutral, nil)
	hadValue := false
	breakCaught := false
	partOffset := offset
	partLimit := limit
	var previousStorage, currentStorage [directScanOrderColumns]scm.Scmer
	var previous, current []scm.Scmer
	if limitPartitionCols > 0 {
		if limitPartitionCols <= directScanOrderColumns {
			previous = previousStorage[:limitPartitionCols]
			current = currentStorage[:limitPartitionCols]
		} else {
			previous = make([]scm.Scmer, limitPartitionCols)
			current = make([]scm.Scmer, limitPartitionCols)
		}
	}
	havePartition := false
	acceptedCount := int64(len(queue.items))
	if postOrderMapper != nil {
		acceptedCount = 0
	}

	for _, item := range queue.items {
		if limitPartitionCols > 0 {
			for column := 0; column < limitPartitionCols && column < len(queue.scols); column++ {
				current[column] = queue.scols[column](item)
			}
			if !havePartition || !pkEqual(previous, current) {
				var flushed bool
				accumulator, breakCaught, flushed = flushDirectScanOrder(mapper, accumulator, stream, breakCaught)
				if flushed {
					hadValue = true
					stream = stream[:0]
				}
				if breakCaught {
					break
				}
				partOffset = offset
				partLimit = limit
				previous, current = current, previous
				havePartition = true
			}
		}
		if postOrderMapper != nil && !scm.ToBool(postOrderMapper.MapOne(item)) {
			continue
		}
		if postOrderMapper != nil {
			acceptedCount++
		}
		if partOffset > 0 {
			partOffset--
			continue
		}
		if partLimit == 0 {
			if limitPartitionCols == 0 {
				break
			}
			continue
		}
		if partLimit > 0 {
			partLimit--
		}
		stream = append(stream, item)
		if len(stream) == cap(stream) {
			var flushed bool
			accumulator, breakCaught, flushed = flushDirectScanOrder(mapper, accumulator, stream, breakCaught)
			if flushed {
				hadValue = true
				stream = stream[:0]
			}
			if breakCaught {
				break
			}
		}
	}
	var flushed bool
	accumulator, breakCaught, flushed = flushDirectScanOrder(mapper, accumulator, stream, breakCaught)
	if flushed {
		hadValue = true
	}
	mapper.FlushSideEffects()
	if !hadValue {
		return directScanOrderNullResult(spec.callbackCols, spec.callback, accumulator, isOuter, notFoundValue), false, acceptedCount
	}
	return accumulator, true, acceptedCount
}

func runDirectSingleShardOrder(currentTx *TxContext, topology *tableShardTopology, shard *storageShard, bounds scanAccess, spec *scanOrderTableSpec, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols, offset, limit, shardLimit int, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer, ss *scm.SessionState, querySeq uint64) (value scm.Scmer, hadValue bool, inputCount, candidateCount, outputCount int64, scanErr scanError) {
	pinned := true
	acquiring := true
	defer func() {
		if pinned {
			shard.activeScanners.Add(-1)
			topology.releaseOperation()
		}
	}()
	defer func() {
		if recovered := recover(); recovered != nil {
			if _, ok := recovered.(shardReadDelegation); acquiring && ok {
				queue := delegateOrderedQueue(currentTx, shard, bounds, spec, sortdirs, limitPartitionCols, offset, shardLimit, recovered)
				value, hadValue, outputCount = consumeDirectScanOrder(queue, spec, currentTx, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue)
				candidateCount = queue.candidateCount
				inputCount = int64(queue.universe)
				return
			}
			scanErr = scanError{recovered, string(debug.Stack())}
		}
	}()
	if ss != nil && ss.IsKilledSeq(querySeq) {
		panic("query killed")
	}
	var queue *shardqueue
	func() {
		release := shard.acquireReadForScan(currentTx, topology, bounds.runtime)
		acquiring = false
		defer release.Release()
		if scm.Trace == nil {
			scanShard := shard
			if release.shard != nil {
				scanShard = release.shard
			}
			queue = scanShard.scan_order(bounds, spec.conditionCols, spec.condition, spec.acceptCols, spec.accept, spec.sortcols, sortdirs, limitPartitionCols, offset, shardLimit, spec.callbackCols, currentTx, ss)
		} else {
			scm.Trace.Duration(fmt.Sprintf("%p", shard), "shard", func() {
				scanShard := shard
				if release.shard != nil {
					scanShard = release.shard
				}
				queue = scanShard.scan_order(bounds, spec.conditionCols, spec.condition, spec.acceptCols, spec.accept, spec.sortcols, sortdirs, limitPartitionCols, offset, shardLimit, spec.callbackCols, currentTx, ss)
			})
		}
		inputCount = int64(queue.shard.main_count) + int64(queue.shard.plannerDeltaRows.Load())
	}()
	if queue.remote == nil && len(queue.items) != 0 {
		queue.shard.retainMutationSource(currentTx, spec.producerInput, spec.projectionCols)
	}
	shard.activeScanners.Add(-1)
	topology.releaseOperation()
	pinned = false
	value, hadValue, outputCount = consumeDirectScanOrder(queue, spec, currentTx, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue)
	return value, hadValue, inputCount, queue.candidateCount, outputCount, scanError{}
}

func (t *table) scanOrderSingle(currentTx *TxContext, spec scanOrderTableSpec, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols, offset, limit int, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer) (scm.Scmer, bool) {
	if !spec.dataBound {
		var finishRead nativeTableReadRelease
		var finishWrite func()
		defer func() {
			defer finishRead.release()
			if finishWrite != nil {
				finishWrite()
			}
		}()
		if scanMutates(spec.callbackCols) {
			currentTx, finishWrite = t.writeDataContext(currentTx)
			topology := t.pinActiveTopology()
			defer topology.releaseOperation()
			spec.columnInput = t.bindColumnInput(currentTx)
			spec.columnInput.topology = topology
		} else {
			var inputAccess scanAccess
			if nativeCatalogRelation(t) {
				var compiled bool
				inputAccess, compiled = scanAccessFromScheme(spec.accessSchema, spec.accessValues, nil)
				if !compiled {
					panic("scan_order received an invalid compiled access schema")
				}
			}
			currentTx, spec.columnInput, finishRead = t.readDataContext(currentTx, inputAccess)
		}
	} else {
		currentTx = spec.dataTx
	}
	if scanMutates(spec.callbackCols) {
		release := t.admitNativeMutationCallbacks(currentTx)
		defer release()
	}

	spec.dataTx, spec.dataBound = currentTx, true
	if contributionMutationColumns(spec.callbackCols) {
		t.beginContributionMutation()
		defer t.endContributionMutation()
	}
	execStart := time.Now()
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	touchTempColumns(t, spec.conditionCols, spec.callbackCols)
	touchTempColumns(t, spec.acceptCols, nil)
	analyzeStart := time.Now()
	scratch := acquireScanAnalyzeScratch()
	defer releaseScanAnalyzeScratch(scratch)
	bounds, compiled := scanAccessFromScheme(spec.accessSchema, spec.accessValues, nil)
	bounds.columnInput = spec.columnInput
	bounds.producerInput = spec.producerInput
	if !compiled {
		panic("scan_order received an invalid compiled access schema")
	}
	stats := [1]scanOrderStats{}
	if bounds.impossible() {
		stats[0].analyzeNs = time.Since(analyzeStart).Nanoseconds()
		logScanOrderStats(execStart, []scanOrderTableSpec{spec}, stats[:])
		return directScanOrderNullResult(spec.callbackCols, spec.callback, neutral, isOuter, notFoundValue), true
	}
	bounds = bounds.useScratch(scratch)
	bounds, _ = extendScanAccessWithSortCols(bounds, spec.sortcols, sortdirs)
	for i := 0; i < bounds.len(); i++ {
		t.AddPartitioningScore([]string{bounds.boundaryColumn(i)}, bounds.boundaryAnalyzer(i) != EqualMatcher)
	}
	stats[0].access = bounds
	stats[0].analyzeNs = time.Since(analyzeStart).Nanoseconds()
	topology, shard, single := t.pinSingleShardForScan(bounds)
	if !single {
		return scm.NewNil(), false
	}
	shardLimit := -1
	if limitPartitionCols == 0 && limit >= 0 && spec.postOrderFilter.IsNil() {
		shardLimit = offset + limit
	}
	value, _, inputCount, candidateCount, outputCount, scanErr := runDirectSingleShardOrder(currentTx, topology, shard, bounds, &spec, sortdirs, limitPartitionCols, offset, limit, shardLimit, neutral, isOuter, notFoundValue, ss, querySeq)
	if scanErr.r != nil {
		panic(scanErr)
	}
	stats[0].inputCount = inputCount
	stats[0].candidateCount = candidateCount
	stats[0].outputCount = outputCount
	logScanOrderStats(execStart, []scanOrderTableSpec{spec}, stats[:])
	return value, true
}

// scan_order dispatches a single relevant shard directly and reserves the
// queue/channel merge machinery for actual fanout.
func (t *table) scan_order(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer, postOrderCols []string, postOrderFilter scm.Scmer, producerInput *nativeMutationInput) scm.Scmer {
	var finishRead nativeTableReadRelease
	var finishWrite func()
	defer func() {
		defer finishRead.release()
		if finishWrite != nil {
			finishWrite()
		}
	}()
	var columnInput nativeTableInput
	if scanMutates(callbackCols) {
		currentTx, finishWrite = t.writeDataContext(currentTx)
		topology := t.pinActiveTopology()
		defer topology.releaseOperation()
		columnInput = t.bindColumnInput(currentTx)
		columnInput.topology = topology
	} else {
		var inputAccess scanAccess
		if nativeCatalogRelation(t) {
			var compiled bool
			inputAccess, compiled = scanAccessFromScheme(accessSchema, accessValues, nil)
			if !compiled {
				panic("scan_order received an invalid compiled access schema")
			}
		}
		currentTx, columnInput, finishRead = t.readDataContext(currentTx, inputAccess)
	}

	if scanMutates(callbackCols) {
		if slices.Contains(callbackCols, "$update") {
			t.admitCheckMutation(currentTx, "ordered UPDATE/DELETE")
		}
		releaseAdmission := t.admitNativeMutationCallbacks(currentTx)
		defer releaseAdmission()
	}
	// The general path owns per-scan debugging and telemetry. Debugging is
	// explicitly allowed to add overhead, so keep it visible instead of letting
	// the LIMIT 1 fast path silently omit this scan from system statistics.
	if !Settings.ScanDebugging && !contributionMutationColumns(callbackCols) && postOrderFilter.IsNil() && len(sortcols) == 0 && limitPartitionCols == 0 && offset == 0 && limit == 1 && !isOuter {
		return t.scanOrderFirst(currentTx, accessSchema, accessValues, conditionCols, condition, callbackCols, mapReduce, neutral, notFoundValue, producerInput, columnInput)
	}
	spec := scanOrderTableSpec{
		dataTx: currentTx, dataBound: true, columnInput: columnInput,
		producerInput:   producerInput,
		table:           t,
		conditionCols:   conditionCols,
		condition:       condition,
		sortcols:        sortcols,
		callbackCols:    callbackCols,
		callback:        mapReduce,
		postOrderCols:   postOrderCols,
		postOrderFilter: postOrderFilter,
		accessSchema:    accessSchema,
		accessValues:    accessValues,
		perTableOffset:  -1,
		perTableLimit:   -1,
	}
	if !Settings.ScanDebugging {
		if result, handled := t.scanOrderSingle(currentTx, spec, sortdirs, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue); handled {
			return result
		}
	}
	return scanOrderMulti(currentTx, []scanOrderTableSpec{spec}, sortdirs, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue)
}

// scanOrderFirst is the no-order LIMIT 1 specialization of scan_order. It
// preserves the scan operator contract while avoiding the queues, channels,
// and global merge needed by the general ordered multi-shard implementation.
func (t *table) scanOrderFirst(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, notFoundValue scm.Scmer, producerInput *nativeMutationInput, columnInput nativeTableInput) scm.Scmer {
	// scan_order owns this exact source input throughout the specialization.
	if contributionMutationColumns(callbackCols) {
		t.beginContributionMutation()
		defer t.endContributionMutation()
	}
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	bounds, compiled := scanAccessFromScheme(accessSchema, accessValues, nil)
	bounds.columnInput = columnInput
	bounds.producerInput = producerInput
	if !compiled {
		panic("scan_order received an invalid compiled access schema")
	}
	if bounds.impossible() {
		return scm.ApplyOnce(notFoundValue, nil)
	}

	var mu sync.Mutex
	var foundShard *storageShard
	var foundQueue *shardqueue
	defer func() {
		if foundQueue != nil {
			foundQueue.closeReaders()
		}
	}()
	var foundAccess ReadAccess
	defer func() { foundAccess.Release() }()
	var foundID uint32
	var firstErr scanError
	done := t.iterateShardsParallel(currentTx, bounds, nil, func(shard *storageShard, _ bool, acquisitionFailure any) {
		defer func() {
			if recovered := recover(); recovered != nil {
				mu.Lock()
				if firstErr.r == nil {
					firstErr = scanError{recovered, string(debug.Stack())}
				}
				mu.Unlock()
			}
		}()
		mu.Lock()
		finished := foundShard != nil || foundQueue != nil || firstErr.r != nil
		mu.Unlock()
		if finished {
			return
		}
		if ss != nil && ss.IsKilledSeq(querySeq) {
			panic("query killed")
		}
		if acquisitionFailure != nil {
			spec := scanOrderTableSpec{columnInput: columnInput, producerInput: producerInput, table: t, conditionCols: conditionCols, condition: condition, callbackCols: callbackCols, callback: mapReduce}
			queue := delegateOrderedQueue(currentTx, shard, bounds, &spec, nil, 0, 0, 1, acquisitionFailure)
			adopted := false
			defer func() {
				if !adopted {
					queue.closeReaders()
				}
			}()
			if len(queue.items) > 0 {
				mu.Lock()
				if foundShard == nil && foundQueue == nil {
					foundQueue = queue
					adopted = true
				}
				mu.Unlock()
			}
			return
		}
		recid, present := shard.scanFirstRecord(bounds, conditionCols, condition, currentTx, ss, nil)
		if !present {
			return
		}
		shard.retainMutationSource(currentTx, producerInput, callbackCols)
		// Keep this exact generation after the fanout worker releases its
		// acquisition. Reacquiring current MOSI rights could rebind foundID.
		candidateAccess := shard.acquireSnapshotRead(currentTx)
		mu.Lock()
		if foundShard == nil && foundQueue == nil {
			foundAccess = candidateAccess
			candidateAccess = ReadAccess{}
			foundShard = shard
			foundID = recid
		}
		mu.Unlock()
		candidateAccess.Release()
	})
	if done != nil {
		<-done
	}
	if firstErr.r != nil {
		panic(firstErr)
	}
	if foundQueue != nil {
		spec := scanOrderTableSpec{columnInput: columnInput, producerInput: producerInput, callbackCols: callbackCols, callback: mapReduce}
		result, _ := foundQueue.remote.stream(&spec, foundQueue, scm.ApplyOnce(neutral, nil), foundQueue.items[:1])
		return result
	}
	if foundShard == nil {
		return scm.ApplyOnce(notFoundValue, nil)
	}
	mapperAlreadyLocked := false
	var mapperStorage ShardMapReducer
	mapper := &mapperStorage
	if mapReducerCanUseReadWorkspace(callbackCols) {
		mapperWorkspace := acquireShardMapReducerWorkspace()
		defer releaseShardMapReducerWorkspace(mapperWorkspace)
		prepareReadMapReducerStorage(&mapperStorage, mapperWorkspace, len(callbackCols))
		foundShard.initReadMapReducer(&mapperStorage, callbackCols, mapReduce, mapperAlreadyLocked, currentTx, columnInput)
	} else {
		mapper = foundShard.OpenMapReducer(callbackCols, mapReduce, mapperAlreadyLocked, 0, nil, currentTx, columnInput)
		mapper.exactUpdate = mapper.exactUpdate || producerInput.exactEventFor(foundShard.t, currentTx, nativeMutationUpdate)
	}
	defer mapper.Close()
	result := mapper.Stream(scm.ApplyOnce(neutral, nil), []uint32{foundID}, nil)
	mapper.FlushSideEffects()
	return result
}

func (r *recSet) scan_order(currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, conditionCols []string, condition scm.Scmer, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer, postOrderCols []string, postOrderFilter scm.Scmer, producerInput *nativeMutationInput) scm.Scmer {
	if r.order != nil {
		sortcols = []scm.Scmer{scm.NewCustom(TagRecSetOrder, unsafe.Pointer(r.order))}
		sortdirs = []func(...scm.Scmer) scm.Scmer{scm.Globalenv.Vars[scm.Symbol("<")].Func()}
		limitPartitionCols = 0
	}
	return scanOrderMulti(currentTx, []scanOrderTableSpec{{
		producerInput:   producerInput,
		recset:          r,
		conditionCols:   conditionCols,
		condition:       condition,
		sortcols:        sortcols,
		callbackCols:    callbackCols,
		callback:        mapReduce,
		postOrderCols:   postOrderCols,
		postOrderFilter: postOrderFilter,
		accessSchema:    accessSchema,
		accessValues:    accessValues,
		perTableOffset:  -1,
		perTableLimit:   -1,
	}}, sortdirs, limitPartitionCols, offset, limit, neutral, isOuter, notFoundValue)
}

// streamOrBreak calls mapper.Stream and catches a breakSentinel panic (from $break
// pseudo-columns). When a break is caught, the current accumulator is returned and
// broke=true signals the merge loop to stop iteration.
func streamOrBreak(mapper *ShardMapReducer, acc scm.Scmer, recids []uint32) (result scm.Scmer, broke bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(breakSentinel); ok {
				broke = true
				result = acc
			} else {
				panic(r) // re-panic for all other errors
			}
		}
	}()
	result = mapper.Stream(acc, recids, nil)
	return
}

func (t *storageShard) scan_order(access scanAccess, conditionCols []string, condition scm.Scmer, acceptCols []string, accept scm.Scmer, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, callbackCols []string, currentTx *TxContext, ss *scm.SessionState) (result *shardqueue) {
	result = new(shardqueue)
	complete := false
	defer func() {
		if !complete {
			result.closeReaders()
		}
	}()
	if contributionMutationColumns(callbackCols) {
		result.writeAccess = t.GetWrite(currentTx)
		if result.writeAccess.shard != t {
			panic("ordered mutation generation changed; retry statement")
		}
	}
	// Table scans already acquired current read rights at orchestration; RecSet
	// scans own historical physical IDs. Retain that generation without a second
	// MOSI acquisition, including after this function returns its sorted queue.
	result.readAccess = t.acquireSnapshotRead(currentTx)
	t.fillOrderedQueue(result, access, conditionCols, condition, acceptCols, accept, sortcols, sortdirs, limitPartitionCols, offset, limit, callbackCols, currentTx, ss)
	complete = true
	return
}

// The caller holds this generation until the last comparison and projection.
// A queue escaping to a local merge owns its snapshot. A worker materializes
// the complete run inside the existing remote read lease.
func (t *storageShard) fillOrderedQueue(result *shardqueue, access scanAccess, conditionCols []string, condition scm.Scmer, acceptCols []string, accept scm.Scmer, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, callbackCols []string, currentTx *TxContext, ss *scm.SessionState) {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	result.shard = t
	t.ensureLoaded()
	skipShardReadLock := t.hasWriteOwnerForTx(currentTx)
	preparedIndex := t.ensureScanAccessColumns(access, skipShardReadLock, currentTx)
	if ss == nil {
		ss = SessionStateFromTx(currentTx)
	}
	conditionProgram := scm.PrepareSerialProc(condition)
	conditionAlwaysTrue := scanConditionAlwaysTrue(&conditionProgram, len(conditionCols)) ||
		scanAccessProvesCondition(conditionCols, condition, access)
	var acceptProgram *scm.SerialProc
	if !accept.IsNil() {
		prepared := scm.PrepareSerialProc(accept)
		if prepared.Kind != scm.SerialProcConstant || !scm.ToBool(prepared.Value) {
			acceptProgram = &prepared
		}
	}

	// prepare filter function
	cdataset := make([]scm.Scmer, len(conditionCols))
	for i := range cdataset {
		cdataset[i] = scm.NewNil()
	}
	adataset := make([]scm.Scmer, len(acceptCols))
	for i := range adataset {
		adataset[i] = scm.NewNil()
	}

	adjustedSortdirs := sortdirs

	if t.t.hasTableLock() {
		t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
	}

	// main storage — use skipShardReadLock to avoid redundant hasWriteOwner() per column
	var ccols []ColumnStorage
	var cReaders []ColumnReader
	var cNeedsCachedReader []bool
	var cMultiFuncs []scm.JITStorageGetValueMultiFunc
	var conditionGetters []mapArgGetter
	if !conditionAlwaysTrue {
		ccols = make([]ColumnStorage, len(conditionCols))
		cReaders = make([]ColumnReader, len(conditionCols))
		cNeedsCachedReader = make([]bool, len(conditionCols))
		cMultiFuncs = make([]scm.JITStorageGetValueMultiFunc, len(conditionCols))
		conditionGetters = make([]mapArgGetter, len(conditionCols))
		for i, k := range conditionCols { // iterate over columns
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
			reader := ColumnReader(ccols[i])
			if cNeedsCachedReader[i] {
				reader = cReaders[i]
			}
			cMultiFuncs[i] = compiledColumnGetValueMulti(reader)
		}
	}
	acols := make([]ColumnStorage, len(acceptCols))
	aReaders := make([]ColumnReader, len(acceptCols))
	aNeedsCachedReader := make([]bool, len(acceptCols))
	aMultiFuncs := make([]scm.JITStorageGetValueMultiFunc, len(acceptCols))
	for i, column := range acceptCols {
		acols[i] = t.getColumnStorageInput(column, skipShardReadLock, initializedColumns, currentTx)
		aReaders[i] = newCachedColumnReaderTx(acols[i], currentTx, false, ReadAuto|readOperatorOwned, t.t, access.columnInput)
		defer ReleaseColumnReader(aReaders[i])
		aNeedsCachedReader[i] = columnReaderRequiresBinding(acols[i], aReaders[i])
		reader := ColumnReader(acols[i])
		if aNeedsCachedReader[i] {
			reader = aReaders[i]
		}
		aMultiFuncs[i] = compiledColumnGetValueMulti(reader)
	}
	// initialize main_count lazily if needed
	t.ensureMainCount(skipShardReadLock, currentTx)
	// scan loop in read lock
	var maxInsertIndex int
	var visibleUpper uint32
	requestedOrder, requestedOrderKnown := scanOrderBoundaries(sortcols, sortdirs)
	resultAlreadySorted := len(sortcols) == 0
	func() {
		shardLocked := false
		if !skipShardReadLock {
			t.mu.RLock()
			shardLocked = true
			// Table lock check must happen AFTER shard RLock — race-safe synchronization
			// point (mirrors storageShard.scan logic for the TOCTOU fix).
			if t.t.hasTableLock() {
				t.mu.RUnlock()
				shardLocked = false
				t.t.waitTableLock(ss, querySeqFromTx(currentTx), false)
				t.mu.RLock()
				shardLocked = true
			}
		}
		defer func() {
			if shardLocked {
				t.mu.RUnlock()
			}
		}()
		// remember current insert status (so don't scan things that are inserted during map)
		maxInsertIndex = len(t.deltaRows())
		visibleUpper = t.main_count + uint32(maxInsertIndex)
		result.universe = visibleUpper

		// iterate over items (indexed)
		// TODO(memcp): iterateIndexSorted(access, sortcols) to emit tuples in ORDER BY sequence.
		buf, pooledFullBuf, pooledPointBuf := acquireScanIDBuffer(defaultScanBufferSize)
		defer releaseScanIDBuffer(pooledFullBuf, pooledPointBuf)
		resultCap := 1024
		if limitPartitionCols == 0 && limit >= 0 && limit < resultCap {
			resultCap = limit
		}
		if resultCap < 1 {
			resultCap = 1
		}
		resultN := 0
		usageWeight := orderedScanIndexUsageWeight(access, int(visibleUpper), limit)
		// Reused across batches: survived/mainIds scratch lists and one value
		// buffer per non-getter condition column, so a batch's main-storage rows
		// are fetched with one GetValueMulti call per column instead of one
		// GetValue call per row per column.
		var mainIdsBuf, acceptMainIdsBuf []uint32
		colBufs := make([][]scm.Scmer, len(conditionCols))
		acceptColBufs := make([][]scm.Scmer, len(acceptCols))
		boundaryCoveredLimit := acceptProgram == nil && conditionAlwaysTrue
		indexBounds := newScanIndexBounds(access)
		t.iterateIndexOrdered(currentTx, access, preparedIndex, maxInsertIndex, buf, usageWeight, limit, boundaryCoveredLimit, func(index *StorageIndex, active bool) {
			if len(sortcols) > 0 {
				resultAlreadySorted = requestedOrderKnown && indexCoversScanOrder(index, active, access, indexBounds.len(), requestedOrder)
			}
		}, func(batch []uint32) bool {
			result.candidateCount += int64(len(batch))

			// pass 1: data-independent skip checks (recset/visibility/deletion),
			// producing the ordered surviving-id list without touching column data.
			// Compact visibility in place. iterateIndex owns batch until this
			// callback returns, and the write cursor never overtakes the read
			// cursor, so a separate survivor slice only adds hot-path allocations.
			survived := batch[:0]
			for _, idx := range batch {
				if idx >= visibleUpper {
					continue
				}
				if currentTx != nil && currentTx.Mode == TxACID {
					if !currentTx.IsVisible(t, idx) {
						continue
					}
				} else if t.deletions.Get(uint(idx)) {
					continue // item is on delete list
				}
				survived = append(survived, idx)
			}
			outN := len(survived)
			if conditionAlwaysTrue {
				copy(batch, survived)
			} else {
				// pass 2: bulk-fetch every non-getter condition column for the
				// main-storage survivors of this batch, one call per column.
				mainIds := mainIdsBuf[:0]
				if conditionProgram.Kind != scm.SerialProcNativeArgConstant {
					for _, idx := range survived {
						if idx < t.main_count {
							mainIds = append(mainIds, idx)
						}
					}
				}
				mainIdsBuf = mainIds
				for i := range ccols {
					if conditionProgram.Kind == scm.SerialProcNativeArgConstant {
						continue
					}
					if conditionGetters[i] != nil {
						continue
					}
					if cap(colBufs[i]) < len(mainIds) {
						colBufs[i] = make([]scm.Scmer, len(mainIds))
					}
					colBufs[i] = colBufs[i][:len(mainIds)]
					if len(mainIds) == 0 {
						continue
					}
					if getValueMulti := cMultiFuncs[i]; getValueMulti != nil {
						getValueMulti(mainIds, colBufs[i], 1)
					} else if cNeedsCachedReader[i] {
						cReaders[i].GetValueMulti(mainIds, colBufs[i], 1)
					} else {
						ccols[i].GetValueMulti(mainIds, colBufs[i], 1)
					}
				}

				// Pass 3 dispatches once per batch. Simple binary predicates read
				// only their argument column and call the native primitive directly;
				// general expressions retain the existing interpreter adapter.
				if conditionProgram.Kind == scm.SerialProcNativeArgConstant {
					outN = t.filterNativeArgConstantScanBatch(survived, conditionCols, ccols, cReaders, conditionGetters, &conditionProgram, initializedColumns)
					copy(batch, survived[:outN])
				} else {
					outN = 0
					mainBufIdx := 0
					for _, idx := range survived {
						if idx < t.main_count {
							for i := range ccols {
								if conditionGetters[i] != nil {
									cdataset[i] = conditionGetters[i](idx, 0)
								} else {
									cdataset[i] = colBufs[i][mainBufIdx]
								}
							}
							mainBufIdx++
						} else {
							for i, k := range conditionCols {
								if conditionGetters[i] != nil {
									cdataset[i] = conditionGetters[i](idx, 0)
								} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
									cdataset[i] = cReaders[i].GetValue(idx)
								} else {
									cdataset[i] = t.getDeltaInput(int(idx-t.main_count), k, initializedColumns)
								}
							}
						}
						if !scm.ToBool(conditionProgram.Call(cdataset)) {
							continue
						}
						batch[outN] = idx
						outN++
					}
				}
			}

			// The accept predicate is a continuation supplied by scan_join_order.
			// Apply it only to rows that passed the ordinary condition, and fetch
			// its columns in batches so the ordered hot path remains columnar.
			if acceptProgram != nil && outN > 0 {
				acceptMainIds := acceptMainIdsBuf[:0]
				for _, idx := range batch[:outN] {
					if idx < t.main_count {
						acceptMainIds = append(acceptMainIds, idx)
					}
				}
				acceptMainIdsBuf = acceptMainIds
				for i := range acols {
					if cap(acceptColBufs[i]) < len(acceptMainIds) {
						acceptColBufs[i] = make([]scm.Scmer, len(acceptMainIds))
					}
					acceptColBufs[i] = acceptColBufs[i][:len(acceptMainIds)]
					if len(acceptMainIds) == 0 {
						continue
					}
					if getValueMulti := aMultiFuncs[i]; getValueMulti != nil {
						getValueMulti(acceptMainIds, acceptColBufs[i], 1)
					} else if aNeedsCachedReader[i] {
						aReaders[i].GetValueMulti(acceptMainIds, acceptColBufs[i], 1)
					} else {
						acols[i].GetValueMulti(acceptMainIds, acceptColBufs[i], 1)
					}
				}

				acceptedN := 0
				mainBufIdx := 0
				for _, idx := range batch[:outN] {
					if idx < t.main_count {
						for i := range acols {
							adataset[i] = acceptColBufs[i][mainBufIdx]
						}
						mainBufIdx++
					} else {
						for i, column := range acceptCols {
							if _, isProxy := acols[i].(*StorageComputeProxy); isProxy {
								adataset[i] = aReaders[i].GetValue(idx)
							} else {
								adataset[i] = t.getDeltaInput(int(idx-t.main_count), column, initializedColumns)
							}
						}
					}
					if !scm.ToBool(acceptProgram.Call(adataset)) {
						continue
					}
					batch[acceptedN] = idx
					acceptedN++
				}
				outN = acceptedN
			}
			// grow result if needed, then flush filtered batch
			for resultN+outN > resultCap {
				resultCap *= 2
				newItems := make([]uint32, resultCap)
				copy(newItems, result.items[:resultN])
				result.items = newItems
			}
			if result.items == nil && outN > 0 {
				result.items = make([]uint32, resultCap)
			}
			copy(result.items[resultN:], batch[:outN])
			resultN += outN
			if resultAlreadySorted && limit >= 0 && limitPartitionCols == 0 && resultN >= limit {
				return false
			}
			return true
		})
		result.items = result.items[:resultN]
	}()

	// Bind comparison keys, then sort the already filtered candidate set.
	// Comparison readers bind only after candidate filtering. The queue owns
	// their lifetime through the global merge, including nil/parked transactions.
	sortReadHints := ReadAuto | readOperatorOwned
	if !resultAlreadySorted && len(result.items) > 1 {
		sortReadHints = ReadDecoded | readOperatorOwned
	}
	// prepare sort criteria so they can be queried easily
	result.scols = make([]func(uint32) scm.Scmer, len(sortcols))
	for i, scol := range sortcols {
		if scol.IsCustom(TagRecSetOrder) {
			order := (*recSetOrder)(scol.Custom(TagRecSetOrder))
			result.scols[i] = func(idx uint32) scm.Scmer {
				rank, ok := order.rank(t, idx)
				if !ok {
					return scm.NewInt(math.MaxInt64)
				}
				return scm.NewInt(rank)
			}
			continue
		}
		if scol.IsString() {
			colname := scol.String()
			reader := t.ColumnReaderTx(currentTx, colname, false, sortReadHints, access.columnInput)
			result.sortReaders = append(result.sortReaders, reader)
			result.scols[i] = reader.GetValue
			continue
		}
		if scol.IsProc() {
			proc := scol.Proc()
			var params []scm.Scmer
			if proc.Params.IsSlice() {
				params = proc.Params.Slice()
			} else if arr, ok := proc.Params.Any().([]scm.Scmer); ok {
				params = arr
			}
			largs := make([]func(uint32) scm.Scmer, len(params))
			for j, param := range params {
				name := ""
				if param.IsSymbol() {
					name = param.String()
				} else if sym, ok := param.Any().(scm.Symbol); ok {
					name = string(sym)
				} else {
					name = scm.String(param)
				}
				if name == "$tx" {
					txValue := txContextScmer(currentTx)
					largs[j] = func(uint32) scm.Scmer { return txValue }
				} else {
					reader := t.ColumnReaderTx(currentTx, name, false, sortReadHints, access.columnInput)
					result.sortReaders = append(result.sortReaders, reader)
					largs[j] = reader.GetValue
				}
			}
			procFn := scm.PrepareSerialProc(scol)
			vals := make([]scm.Scmer, len(largs))
			result.scols[i] = func(idx uint32) scm.Scmer {
				for j, getter := range largs {
					vals[j] = getter(idx)
				}
				return procFn.Call(vals)
			}
			continue
		}
		panic("unknown sort criteria: " + scm.String(scol))
	}

	result.sortdirs = adjustedSortdirs
	result.sortless = make([]func(scm.Scmer, scm.Scmer) bool, len(adjustedSortdirs))
	for i, relation := range adjustedSortdirs {
		result.sortless[i] = scm.OrderRelationLess(relation)
	}
	// Computed sort callbacks may contain nested point scans. Evaluate each key
	// once per candidate instead of repeating the callback for every comparison.
	// The cache is local to this physical scan and is released with its queue.
	var itemPos map[uint32]int
	for c, sortcol := range sortcols {
		if sortcol.IsString() {
			continue
		}
		if itemPos == nil {
			itemPos = make(map[uint32]int, len(result.items))
			for i, idx := range result.items {
				itemPos[idx] = i
			}
		}
		values := make([]scm.Scmer, len(result.items))
		for i, idx := range result.items {
			values[i] = result.scols[c](idx)
		}
		result.scols[c] = func(idx uint32) scm.Scmer {
			return values[itemPos[idx]]
		}
	}
	lessByID := func(a, b uint32) bool {
		cmpCount := len(result.scols)
		if len(result.sortless) < cmpCount {
			cmpCount = len(result.sortless)
		}
		for c := 0; c < cmpCount; c++ {
			av := result.scols[c](a)
			bv := result.scols[c](b)
			if result.sortless[c](av, bv) {
				return true
			}
			if result.sortless[c](bv, av) {
				return false
			}
		}
		return a < b
	}
	// TODO: find conditions when exactly we don't need to sort anymore.
	// The sort can be skipped when ALL of these hold:
	// 1. The index used by iterateIndex covers the ORDER BY columns in
	//    the same order (the index's Cols prefix matches sortcols).
	// 2. The sort directions match (ASC for the index's natural order).
	// 3. There are no delta inserts (maxInsertIndex == 0), OR the delta
	//    items were merged in sorted order by the streaming merge in
	//    StorageIndex.iterate (which they are — but the condition filter
	//    in the callback above can discard items, so the output is still
	//    sorted, just with gaps).
	// 4. With Optimization 1 (Native sort): if the shard's physical row
	//    order matches ORDER BY and there are no deltas, the sort is free.
	// When these conditions are met, the same knowledge could also be
	// used to exit early during iterateIndex (stop after OFFSET+LIMIT).
	if len(sortcols) > 0 && !resultAlreadySorted {
		if limit >= 0 && limitPartitionCols == 0 {
			// ORDER BY ... LIMIT only needs the best k rows from each shard.
			// Keeping all matching rows and fully sorting them makes small-LIMIT
			// queries degenerate into an expensive full sort with dynamic Scheme
			// comparators, which dominated the multishard regression.
			result.items = topKByOrder(result.items, offset+limit, lessByID)
		} else {
			hybridsort.Slice(result.items, func(i, j int) bool {
				return lessByID(result.items[i], result.items[j])
			})
		}
	}
	// Shard-local per-partition pruning: keep at most offset+limit items per
	// partition. This reduces what goes into the cross-shard globalqueue merge.
	// When limitPartitionCols == 0 this is a single partition (= global limit).
	if limit >= 0 {
		perPart := offset + limit
		if perPart < 0 {
			perPart = len(result.items) // overflow guard
		}
		var pruned []uint32
		var prevPK []scm.Scmer
		partCount := 0
		for _, idx := range result.items {
			curPK := make([]scm.Scmer, limitPartitionCols)
			for c := 0; c < limitPartitionCols; c++ {
				curPK[c] = result.scols[c](idx)
			}
			if prevPK == nil || !pkEqual(prevPK, curPK) {
				partCount = 0
				prevPK = curPK
			}
			if partCount < perPart {
				pruned = append(pruned, idx)
			}
			partCount++
		}
		result.items = pruned
	}
	if len(result.items) != 0 {
		t.retainMutationSource(currentTx, access.producerInput, callbackCols)
	}
}
