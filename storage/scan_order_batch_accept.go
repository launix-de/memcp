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
package storage

import "slices"

import "fmt"
import "sort"
import "strings"
import "github.com/launix-de/memcp/scm"

type orderedBatchRecord struct {
	remote *orderedRecordValues
	shard  *storageShard
	recid  uint32
}

type orderedBatchPart struct {
	shard    *storageShard
	universe uint32
	recids   []uint32
}

// collectOrderedCandidateBatch uses scan_order's normal shard Top-K and global
// merge. Repeated calls request disjoint windows; batch growth is handled by
// scanOrderBatchAccept. The ordered record vector remains authoritative because
// a RecSet itself deliberately carries membership, not order.
func collectOrderedCandidateBatch(currentTx *TxContext, source scanOrderTableSpec, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, offset int, limit int) ([]orderedBatchRecord, *recSet) {
	if !source.dataBound {
		var finishInput nativeTableReadRelease
		readAccess, compiled := scanAccessFromScheme(source.accessSchema, source.accessValues, nil)
		if !compiled {
			panic("ordered candidate scan received an invalid compiled access schema")
		}
		source.dataTx, source.columnInput, finishInput = source.backingTable().readDataContext(currentTx, readAccess)
		defer finishInput.release()
		source.dataBound = true
	}
	currentTx = source.dataTx
	if records, batch, ok := collectPartitionOrderedCandidateBatch(
		currentTx, source, sortcols, sortdirs, offset, limit); ok {
		return records, batch
	}
	table := source.backingTable()
	parts := make(map[*storageShard]*orderedBatchPart)
	partOrder := make([]*orderedBatchPart, 0)
	records := make([]orderedBatchRecord, 0, limit)
	source.conditionCols = nil
	source.condition = scanJoinTrue()
	source.sortcols = sortcols
	source.callbackCols = nil
	source.callback = scm.NewNil()
	source.postOrderCols = nil
	source.postOrderFilter = scm.NewNil()
	source.perTableOffset = -1
	source.perTableLimit = -1
	source.recordVisitor = func(queue *shardqueue, recids []uint32) {
		part := parts[queue.shard]
		if part == nil {
			part = &orderedBatchPart{shard: queue.shard, universe: queue.universe}
			parts[queue.shard] = part
			partOrder = append(partOrder, part)
		}
		if queue.universe > part.universe {
			part.universe = queue.universe
		}
		for _, recid := range recids {
			records = append(records, orderedBatchRecord{shard: queue.shard, recid: recid})
			part.recids = append(part.recids, recid)
		}
	}

	scanOrderMulti(currentTx, []scanOrderTableSpec{source}, sortdirs, 0, offset, limit,
		scm.NewNil(), false, scm.NewNil())

	batch := &recSet{table: table, shards: make([]recSetShard, 0, len(partOrder))}
	for _, part := range partOrder {
		sort.Slice(part.recids, func(i, j int) bool { return part.recids[i] < part.recids[j] })
		shardPart := newRecSetShardFromSortedIDs(part.shard, part.universe, part.recids)
		batch.count += shardPart.count
		batch.shards = append(batch.shards, shardPart)
	}
	return records, batch
}

// scanOrderRecSet selects one exact ordered window without projecting rows.
// RecSet carries membership only; a later scan_order restores output order.
func scanOrderRecSet(currentTx *TxContext, source scanOrderTableSpec, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, offset, limit int) *recSet {
	if source.backingTable() == nil || offset < 0 || limit < 0 || len(sortcols) != len(sortdirs) {
		panic("scan_order_recset: invalid source, bounds, or sort directions")
	}
	if limit == 0 {
		return &recSet{table: source.backingTable()}
	}
	_, selected := collectOrderedCandidateBatch(currentTx, source, sortcols, sortdirs, offset, limit)
	return selected
}

// collectPartitionOrderedCandidateBatch exploits a one-dimensional range
// partition on the leading ORDER BY column. Those shards are disjoint ordered
// runs, so OFFSET/LIMIT can stop after the last contributing shard instead of
// starting every shard merely to discover the global Top-K. The generic merge
// remains the fallback for free shards, RecSets, computed orders and
// multi-dimensional partitioning.
func collectPartitionOrderedCandidateBatch(currentTx *TxContext, source scanOrderTableSpec, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, offset int, limit int) ([]orderedBatchRecord, *recSet, bool) {
	if source.recset != nil || source.table == nil || limit <= 0 || len(sortcols) == 0 || len(sortdirs) == 0 || !sortcols[0].IsString() {
		return nil, nil, false
	}
	orderMeta := orderRelationMeta(sortdirs[0])
	descending := strings.HasSuffix(orderMeta, ":desc")
	ascending := strings.HasSuffix(orderMeta, ":asc")
	if !ascending && !descending {
		relationID := scm.FunctionIdentity(sortdirs[0])
		ascending = relationID == scm.FunctionIdentity(scm.Globalenv.Vars[scm.Symbol("<")].Func())
		descending = relationID == scm.FunctionIdentity(scm.Globalenv.Vars[scm.Symbol(">")].Func())
		if !ascending && !descending {
			return nil, nil, false
		}
	}

	table := source.table
	input := source.columnInput
	if !source.dataBound || input.table == nil || input.table != table || input.topology == nil {
		panic("partition ordered scan requires its admitted native input")
	}
	currentTx = source.dataTx
	topology := input.topology
	if topology.mode != ShardModePartition || len(topology.dimensions) != 1 || topology.dimensions[0].Method != "" ||
		topology.dimensions[0].Column != sortcols[0].String() ||
		len(topology.shards) != topology.dimensions[0].NumPartitions {
		return nil, nil, false
	}
	topology.operations.Add(1) // the admitted parent retains this generation

	var records []orderedBatchRecord
	var partOrder []*orderedBatchPart
	func() {
		defer topology.releaseOperation()
		records = make([]orderedBatchRecord, 0, limit)
		partOrder = make([]*orderedBatchPart, 0)
		remainingOffset := offset
		// Candidate access is compiled by the same planner owner as scan_order.
		// Keep it ahead of batch filtering on this partition fast path too.
		access, compiled := scanAccessFromScheme(source.accessSchema, source.accessValues, nil)
		if !compiled {
			panic("scan_order_batch_accept received an invalid compiled access schema")
		}
		access.columnInput = input
		access.producerInput = source.producerInput
		if access.impossible() {
			return
		}
		access, _ = extendScanAccessWithSortCols(access, sortcols, sortdirs)
		condition := scanJoinTrue()
		sessionState := SessionStateFromTx(currentTx)
		querySeq := querySeqFromTx(currentTx)
		visit := func(shard *storageShard) {
			if shard == nil || len(records) >= limit {
				return
			}
			if sessionState != nil && sessionState.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			shard.activeScanners.Add(1)
			queue := func() *shardqueue {
				defer shard.activeScanners.Add(-1)
				release := shard.getRead(currentTx, shardReadOptions{scanTopology: topology})
				defer release.Release()
				scanShard := shard
				if release.shard != nil {
					scanShard = release.shard
				}
				return scanShard.scan_order(access, nil, condition,
					nil, scm.NewNil(), sortcols, sortdirs, 0, remainingOffset,
					limit-len(records), nil, currentTx, sessionState)
			}()
			defer queue.closeReaders()
			if len(queue.items) != 0 {
				queue.shard.retainMutationSource(currentTx, source.producerInput, source.projectionCols)
			}
			if remainingOffset >= len(queue.items) {
				remainingOffset -= len(queue.items)
				return
			}
			items := queue.items[remainingOffset:]
			remainingOffset = 0
			if available := limit - len(records); len(items) > available {
				items = items[:available]
			}
			part := &orderedBatchPart{shard: queue.shard, universe: queue.universe,
				recids: append([]uint32(nil), items...)}
			partOrder = append(partOrder, part)
			for _, recid := range items {
				records = append(records, orderedBatchRecord{shard: queue.shard, recid: recid})
			}
		}
		if descending {
			for i := len(topology.shards) - 1; i >= 0 && len(records) < limit; i-- {
				visit(topology.shards[i])
			}
		} else {
			for i := 0; i < len(topology.shards) && len(records) < limit; i++ {
				visit(topology.shards[i])
			}
		}
	}()

	batch := &recSet{table: table, shards: make([]recSetShard, 0, len(partOrder))}
	for _, part := range partOrder {
		sort.Slice(part.recids, func(i, j int) bool { return part.recids[i] < part.recids[j] })
		shardPart := newRecSetShardFromSortedIDs(part.shard, part.universe, part.recids)
		batch.count += shardPart.count
		batch.shards = append(batch.shards, shardPart)
	}
	return records, batch, true
}

func validateAcceptedBatch(batch *recSet, acceptedValue scm.Scmer) *recSet {
	if !acceptedValue.IsCustom(TagRecSet) {
		panic("scan_order_batch_accept: batch filter must return a recset")
	}
	accepted := RecSetFromScmer(acceptedValue)
	if accepted == nil || accepted.table != batch.table {
		panic("scan_order_batch_accept: batch filter must return a recset of the input table")
	}
	for i := range accepted.shards {
		part := &accepted.shards[i]
		if part.shard == nil || part.shard.t != batch.table {
			panic("scan_order_batch_accept: batch filter returned a recset of the input table")
		}
		part.forEachID(func(recid uint32) bool {
			if !batch.contains(part.shard, recid) {
				panic("scan_order_batch_accept: batch filter result is not a subset of its input batch")
			}
			return true
		})
	}
	return accepted
}

func optimizeScanOrderBatchAccept(v []scm.Scmer, oc *scm.OptimizerContext, useResult bool) (scm.Scmer, *scm.TypeDescriptor) {
	const mapReduceIdx = 12
	const neutralIdx = 13
	const notFoundIdx = 15
	reuseNeutralForNotFound := len(v) <= notFoundIdx || scm.Equal(v[neutralIdx], v[notFoundIdx])
	rawMapReduce := v[mapReduceIdx]
	for i := 1; i <= mapReduceIdx && i < len(v); i++ {
		if i != mapReduceIdx {
			v[i], _ = oc.OptimizeSub(v[i], true)
		}
	}
	if len(v) > 7 {
		if schema, values, compiled := compileScanOrderAccess(v[3], v[4], v[6], v[7]); compiled {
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
	for i := 14; i < len(v); i++ {
		v[i], _ = oc.OptimizeSub(v[i], true)
	}
	oc.Ome.DecrLoopDepth()
	if reuseNeutralForNotFound {
		return scm.NewSlice(v), resultType
	}
	return scm.NewSlice(v), nil
}

// scanOrderBatchAccept incrementally requests ordered candidate windows. The
// first window has offset+limit records; every following window is twice as
// large. The filter sees an exact RecSet for only that window and returns an
// accepted subset. SQL OFFSET/LIMIT count accepted records, while driverOffset
// counts every candidate already examined.
func scanOrderBatchAccept(currentTx *TxContext, source scanOrderTableSpec, batchFilter scm.Scmer, sortcols []scm.Scmer, sortdirs []func(...scm.Scmer) scm.Scmer, limitPartitionCols int, offset int, limit int, callbackCols []string, mapReduce scm.Scmer, neutral scm.Scmer, isOuter bool, notFoundValue scm.Scmer) scm.Scmer {
	if limitPartitionCols != 0 {
		panic("scan_order_batch_accept: partitioned limits are not supported")
	}
	if offset < 0 {
		panic("scan_order_batch_accept: offset must not be negative")
	}
	if limit < 0 {
		panic("scan_order_batch_accept: limit must be finite and non-negative")
	}
	if len(sortcols) != len(sortdirs) {
		panic("scan_order_batch_accept: sortcols and sortdirs must have equal length")
	}
	if source.backingTable() == nil {
		panic("scan_order_batch_accept: input must have a backing table")
	}
	if offset > int(^uint(0)>>1)-limit {
		panic("scan_order_batch_accept: offset plus limit overflows")
	}

	source.projectionCols = append(append([]string(nil), source.projectionCols...), callbackCols...)
	var finishRead nativeTableReadRelease
	var finishWrite func()
	defer func() {
		defer finishRead.release()
		if finishWrite != nil {
			finishWrite()
		}
	}()
	if scanMutates(callbackCols) {
		currentTx, finishWrite = source.backingTable().writeDataContext(currentTx)
		topology := source.backingTable().pinActiveTopology()
		defer topology.releaseOperation()
		source.columnInput = source.backingTable().bindColumnInput(currentTx)
		source.columnInput.topology = topology
	} else {
		readAccess, compiled := scanAccessFromScheme(source.accessSchema, source.accessValues, nil)
		if !compiled {
			panic("ordered batch scan received an invalid compiled access schema")
		}
		currentTx, source.columnInput, finishRead = source.backingTable().readDataContext(currentTx, readAccess)
	}
	source.dataTx, source.dataBound = currentTx, true
	if scanMutates(callbackCols) {
		if slices.Contains(callbackCols, "$update") {
			source.backingTable().admitCheckMutation(currentTx, "ordered UPDATE/DELETE")
		}
		release := source.backingTable().admitNativeMutationCallbacks(currentTx)
		defer release()
	}

	result := scm.ApplyOnce(neutral, nil)
	hadValue := false
	if limit == 0 {
		if isOuter {
			nullArgs := make([]scm.Scmer, len(callbackCols)+1)
			nullArgs[0] = result
			mapReduceProgram := scm.PrepareSerialProc(mapReduce)
			return mapReduceProgram.Call(nullArgs)
		}
		return scm.ApplyOnce(notFoundValue, nil)
	}

	filterProgram := scm.PrepareSerialProc(batchFilter)
	var filterArgs [1]scm.Scmer
	mappers := make(map[*storageShard]*ShardMapReducer)
	reads := make(map[*storageShard]ReadAccess)
	writes := make(map[*storageShard]WriteAccess)
	defer func() {
		defer func() {
			for _, access := range reads {
				access.Release()
			}
			for _, access := range writes {
				access.Release()
			}
		}()
		for _, mapper := range mappers {
			mapper.Close()
			mapper.FlushSideEffects()
		}
	}()
	mapperFor := func(shard *storageShard) *ShardMapReducer {
		mapper := mappers[shard]
		if mapper == nil {
			if contributionMutationColumns(callbackCols) {
				access := shard.GetWrite(currentTx)
				writes[shard] = access
				if access.shard != shard {
					panic("ordered mutation generation changed; retry statement")
				}
			}
			reads[shard] = shard.acquireSnapshotRead(currentTx)
			mapper = shard.OpenMapReducer(callbackCols, mapReduce, false, 0, nil, currentTx, source.columnInput)
			mapper.exactUpdate = mapper.exactUpdate || source.producerInput.exactEventFor(shard.t, currentTx, nativeMutationUpdate)
			mappers[shard] = mapper
		}
		return mapper
	}

	target := offset + limit
	batchSize := target
	if batchSize < 1 {
		batchSize = 1
	}
	driverOffset := 0
	acceptedCount := 0
	emittedCount := 0
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)

	for acceptedCount < target {
		if ss != nil && ss.IsKilledSeq(querySeq) {
			panic("query killed")
		}
		records, batch := collectOrderedCandidateBatch(currentTx, source, sortcols, sortdirs, driverOffset, batchSize)
		if len(records) == 0 {
			break
		}
		filterArgs[0] = NewRecSetScmer(batch)
		accepted := validateAcceptedBatch(batch, filterProgram.Call(filterArgs[:]))

		var pendingShard *storageShard
		pending := make([]uint32, 0, len(records))
		flush := func() bool {
			if len(pending) == 0 {
				return false
			}
			var broke bool
			result, broke = streamOrBreak(mapperFor(pendingShard), result, pending)
			pending = pending[:0]
			return broke
		}
		breakCaught := false
		for _, record := range records {
			if !accepted.contains(record.shard, record.recid) {
				continue
			}
			acceptedCount++
			if acceptedCount <= offset {
				continue
			}
			if emittedCount >= limit {
				break
			}
			if pendingShard != nil && pendingShard != record.shard && flush() {
				breakCaught = true
				break
			}
			pendingShard = record.shard
			pending = append(pending, record.recid)
			emittedCount++
			hadValue = true
		}
		if !breakCaught {
			breakCaught = flush()
		}
		if breakCaught || acceptedCount >= target {
			break
		}

		driverOffset += len(records)
		if len(records) < batchSize {
			break
		}
		if batchSize > (int(^uint(0)>>1)-driverOffset)/2 {
			batchSize = int(^uint(0)>>1) - driverOffset
		} else {
			batchSize *= 2
		}
		if batchSize <= 0 {
			panic(fmt.Sprintf("scan_order_batch_accept: candidate offset %d exceeds platform limits", driverOffset))
		}
	}

	if !hadValue && isOuter {
		nullArgs := make([]scm.Scmer, len(callbackCols)+1)
		nullArgs[0] = result
		mapReduceProgram := scm.PrepareSerialProc(mapReduce)
		result = mapReduceProgram.Call(nullArgs)
		hadValue = true
	}
	if !hadValue && !isOuter {
		return scm.ApplyOnce(notFoundValue, nil)
	}
	return result
}
