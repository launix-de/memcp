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

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// TagRecMap is the custom Scmer tag for query-local functional row mappings.
const TagRecMap = 104

// TagRecordRef identifies one query-local physical row. The pointer is the
// owning shard and the compact custom ID is its record ID.
const TagRecordRef = 105

const TagRecMapBuild = 106

// Mapper calls cross into Scheme only with a bounded tuple batch. The Go
// source buffers and final RecMap may grow with the selected domain, but no
// Scheme list is used as a relation-sized intermediate.
const recMapMapperBatchSize = 1024

// recMapTarget is a physical row identity valid for the query which built it.
// A nil shard denotes the SQL-NULL result of an outer/scalar-first lookup.
type recMapTarget struct {
	shard *storageShard
	recid uint32
}

func newRecordRef(shard *storageShard, recid uint32) scm.Scmer {
	return scm.NewCustomID(TagRecordRef, unsafe.Pointer(shard), recid)
}

func recordRefFromScmer(value scm.Scmer) recMapTarget {
	if !value.IsCustom(TagRecordRef) {
		panic("expected a record-ref, got " + scm.String(value))
	}
	return recMapTarget{shard: (*storageShard)(value.Custom(TagRecordRef)), recid: value.CustomID(TagRecordRef)}
}

// recMapShard stores only accepted source rows. sourceRecIDs is sorted, so a
// caller supplying a narrow RecSet window retains only that window.
type recMapShard struct {
	sourceShard  *storageShard
	sourceRecIDs []uint32
	targets      []recMapTarget
}

// recMap is an immutable query-local source-row -> optional target-row carrier.
// Like recSet it retains no transaction or cancellation state and must never be
// persisted or reused by another query. Physical row identities can change on
// rebuild, so a persistent cache needs a separate generation contract.
type recMap struct {
	source *table
	target *table
	shards []recMapShard
	count  int64
	// Query-local immutable source-domain projections, published after full
	// generation translation. Original parts remain the allocation-free path.
	translated atomic.Pointer[recMapSourceGeneration]
}

type recMapSourceGeneration struct {
	shard *storageShard
	part  *recMapShard
	next  *recMapSourceGeneration
}

func NewRecMapScmer(rm *recMap) scm.Scmer {
	return scm.NewCustom(TagRecMap, unsafe.Pointer(rm))
}

func RecMapFromScmer(value scm.Scmer) *recMap {
	return (*recMap)(value.Custom(TagRecMap))
}

func (r *recMap) String() string {
	if r == nil || r.source == nil || r.target == nil {
		return "(recmap nil)"
	}
	return fmt.Sprintf("(recmap %q.%q %q.%q %d)",
		r.source.schema.Name, r.source.Name, r.target.schema.Name, r.target.Name, r.count)
}

func (r *recMap) lookup(shard *storageShard, recid uint32) (recMapTarget, bool) {
	part := r.partForSourceShard(shard)
	if part == nil {
		return recMapTarget{}, false
	}
	position := sort.Search(len(part.sourceRecIDs), func(i int) bool {
		return part.sourceRecIDs[i] >= recid
	})
	if position == len(part.sourceRecIDs) || part.sourceRecIDs[position] != recid {
		return recMapTarget{}, false
	}
	return part.targets[position], true
}

// visitSourceShard translates the source domain through published rebuild
// generations. Both target probes and prepared value projections use this
// identity translation; payloads remain in the original immutable mapping.
// Translation metadata is read through the shard's synchronized helpers.
func (r *recMap) visitSourceShard(shard *storageShard, visit func(uint32, int, int)) {
	if r == nil || shard == nil {
		return
	}
	for partIndex, part := range r.shards {
		for rowIndex, recid := range part.sourceRecIDs {
			current := part.sourceShard
			for current != shard {
				next := current.loadNext()
				if next == nil || !current.nextReady.Load() {
					break
				}
				translated, found := current.translateNextRecid(recid)
				if !found {
					break
				}
				current, recid = next, translated
			}
			if current == shard {
				visit(recid, partIndex, rowIndex)
			}
		}
	}
}

// partForSourceShard preserves a query-local mapping when maintenance replaces
// its source generation between construction and consumption. The normal path
// borrows the immutable part; only a different generation needs translation.
// A row-bound closure caches that translated part before its binary probes.
func (r *recMap) partForSourceShard(shard *storageShard) *recMapShard {
	if r == nil || shard == nil {
		return nil
	}
	for i := range r.shards {
		if r.shards[i].sourceShard == shard {
			return &r.shards[i]
		}
	}
	for generation := r.translated.Load(); generation != nil; generation = generation.next {
		if generation.shard == shard {
			return generation.part
		}
	}
	type translatedRow struct {
		recid  uint32
		target recMapTarget
	}
	var rows []translatedRow
	r.visitSourceShard(shard, func(recid uint32, partIndex, rowIndex int) {
		rows = append(rows, translatedRow{recid: recid, target: r.shards[partIndex].targets[rowIndex]})
	})
	sort.Slice(rows, func(i, j int) bool { return rows[i].recid < rows[j].recid })
	part := &recMapShard{sourceShard: shard, sourceRecIDs: make([]uint32, len(rows)), targets: make([]recMapTarget, len(rows))}
	for i, row := range rows {
		part.sourceRecIDs[i], part.targets[i] = row.recid, row.target
	}
	projection := &recMapSourceGeneration{shard: shard, part: part}
	for {
		head := r.translated.Load()
		for generation := head; generation != nil; generation = generation.next {
			if generation.shard == shard {
				return generation.part
			}
		}
		projection.next = head
		if r.translated.CompareAndSwap(head, projection) {
			return part
		}
	}
}

// Direct point access owns one read capability per invocation through column
// preparation and mapper completion. This explicit $recmap_call interface must
// not become a new generated SQL row-loop access path. Remaining SQL lowering
// still uses it; exact nested scalar source windows with unconditional demand
// prepare their selected domain with newRecMapValueMapper, once per target shard.
// Guarded CASE/short-circuit consumers keep their row-bound probes. A general
// batch conversion must preserve filtering and LIMIT before projection-only work.
func recMapReadTarget(currentTx *TxContext, target recMapTarget, columns []string,
	mapper, ifNull scm.Scmer, columnInput nativeTableInput) scm.Scmer {
	if target.shard == nil {
		return scm.Apply(ifNull)
	}
	release := target.shard.acquireSnapshotRead(currentTx)
	defer release.Release()
	target.shard.ensureLoaded()
	skipShardReadLock := target.shard.hasWriteOwnerForTx(currentTx)
	target.shard.ensureMainCount(skipShardReadLock, currentTx)
	initializedColumns := target.shard.initializedColumnInput(columnInput)
	storages := make([]ColumnStorage, len(columns))
	readers := make([]ColumnReader, len(columns))
	for i, column := range columns {
		storages[i] = target.shard.getColumnStorageInput(column, skipShardReadLock, initializedColumns, currentTx)
		// This explicitly row-bound fallback must not admit or lease a decoded
		// dictionary in each outer probe. Prepared selected-domain consumers
		// use the existing batch mapper below instead.
		readers[i] = newCachedColumnReaderTx(storages[i], currentTx, false, ReadCompressed, nil, columnInput)
	}
	if !skipShardReadLock {
		target.shard.mu.RLock()
		defer target.shard.mu.RUnlock()
	}
	values := make([]scm.Scmer, len(columns))
	for i, column := range columns {
		if target.recid < target.shard.main_count {
			values[i] = readers[i].GetValue(target.recid)
		} else if _, proxy := storages[i].(*StorageComputeProxy); proxy {
			values[i] = readers[i].GetValue(target.recid)
		} else {
			values[i] = target.shard.getDeltaInput(int(target.recid-target.shard.main_count), column, initializedColumns)
		}
	}
	return scm.Apply(mapper, values...)
}

type recMapRecordKey struct {
	shard *storageShard
	recid uint32
}

type recMapValuePosition struct {
	source recMapRecordKey
	target recMapTarget
	values []scm.Scmer
}

// newRecMapValueMapper materializes values reached through a RecMap one shard
// at a time. The returned lookup is immutable and lock-free; it is suitable
// for another operator's row callback without re-acquiring storage rights in
// that loop. The prepared values and source-generation projections belong only
// to this query; they do not establish a transaction snapshot or survive it.
// Each target lease is released before row probes, including on panic.
func newRecMapValueMapper(currentTx *TxContext, mapping *recMap, columns []string,
	mapper, ifNull scm.Scmer) scm.Scmer {
	fallback := scm.Apply(ifNull)
	values := make(map[recMapRecordKey]scm.Scmer)
	groups := make(map[*storageShard][]recMapValuePosition)
	if mapping != nil {
		values = make(map[recMapRecordKey]scm.Scmer, mapping.count)
		for partIndex := range mapping.shards {
			part := &mapping.shards[partIndex]
			for rowIndex, recid := range part.sourceRecIDs {
				source := recMapRecordKey{shard: part.sourceShard, recid: recid}
				target := part.targets[rowIndex]
				if target.shard == nil {
					values[source] = fallback
					continue
				}
				groups[target.shard] = append(groups[target.shard], recMapValuePosition{
					source: source, target: target,
				})
			}
		}
	}
	type boundInput struct {
		tx      *TxContext
		columns nativeTableInput
	}
	inputs := make(map[*table]boundInput)
	for shard := range groups {
		if _, exists := inputs[shard.t]; !exists {
			tx, columns, finish := shard.t.readDataContext(currentTx, scanAccess{})
			defer finish.release()
			inputs[shard.t] = boundInput{tx, columns}
		}
	}
	prepared := scm.PrepareSerialProc(mapper)
	for shard, positions := range groups {
		func() {
			currentTx, columnInput := inputs[shard.t].tx, inputs[shard.t].columns
			release := shard.acquireSnapshotRead(currentTx)
			defer release.Release()
			shard.ensureLoaded()
			skipShardReadLock := shard.hasWriteOwnerForTx(currentTx)
			shard.ensureMainCount(skipShardReadLock, currentTx)
			initializedColumns := shard.initializedColumnInput(columnInput)
			storages := make([]ColumnStorage, len(columns))
			readers := make([]ColumnReader, len(columns))
			for i, column := range columns {
				storages[i] = shard.getColumnStorageInput(column, skipShardReadLock, initializedColumns, currentTx)
				readers[i] = newCachedColumnReaderTx(storages[i], currentTx, false, projectionColumnReadHints(storages[i], len(positions), currentTx), shard.t, columnInput)
			}
			if !skipShardReadLock {
				shard.mu.RLock()
				defer shard.mu.RUnlock()
			}
			frames := make([]scm.Scmer, len(positions)*len(columns))
			for positionIndex := range positions {
				position := &positions[positionIndex]
				start, end := positionIndex*len(columns), (positionIndex+1)*len(columns)
				position.values = frames[start:end:end]
				for i, column := range columns {
					if position.target.recid < shard.main_count {
						position.values[i] = readers[i].GetValue(position.target.recid)
					} else if _, proxy := storages[i].(*StorageComputeProxy); proxy {
						position.values[i] = readers[i].GetValue(position.target.recid)
					} else {
						position.values[i] = shard.getDeltaInput(int(position.target.recid-shard.main_count), column, initializedColumns)
					}
				}
			}
		}()
		for _, position := range positions {
			values[position.source] = prepared.Call(position.values)
		}
	}
	// Original-generation probes keep their existing hash lookup. A replaced
	// source shard gets one immutable value projection, published only after
	// translating its complete domain. Readers never mutate a published map.
	type valueGeneration struct {
		shard  *storageShard
		values map[uint32]scm.Scmer
		next   *valueGeneration
	}
	var generations atomic.Pointer[valueGeneration]
	lookupGeneration := func(source recMapTarget) scm.Scmer {
		if mapping == nil {
			return fallback
		}
		var projection *valueGeneration
		for {
			head := generations.Load()
			for generation := head; generation != nil; generation = generation.next {
				if generation.shard == source.shard {
					if value, ok := generation.values[source.recid]; ok {
						return value
					}
					return fallback
				}
			}
			if projection == nil {
				projection = &valueGeneration{shard: source.shard, values: make(map[uint32]scm.Scmer)}
				mapping.visitSourceShard(source.shard, func(recid uint32, partIndex, rowIndex int) {
					part := &mapping.shards[partIndex]
					projection.values[recid] = values[recMapRecordKey{shard: part.sourceShard, recid: part.sourceRecIDs[rowIndex]}]
				})
			}
			projection.next = head
			if generations.CompareAndSwap(head, projection) {
				if value, ok := projection.values[source.recid]; ok {
					return value
				}
				return fallback
			}
		}
	}
	return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 {
			panic("recmap value mapper expects one source record-ref")
		}
		source := recordRefFromScmer(args[0])
		if value, ok := values[recMapRecordKey{shard: source.shard, recid: source.recid}]; ok {
			return value
		}
		return lookupGeneration(source)
	})
}

func recMapCallClosure(shard *storageShard, currentTx *TxContext) (*func(uint32, ...scm.Scmer) scm.Scmer, func()) {
	type dataInput struct {
		context *TxContext
		columns nativeTableInput
		finish  nativeTableReadRelease
	}
	type cachedLookup struct {
		mapping *recMap
		part    *recMapShard
		input   *dataInput
	}
	var cached atomic.Pointer[cachedLookup]
	var closed atomic.Bool
	var inputsMu, closeMu sync.Mutex
	inputs := make(map[*table]*dataInput)
	bindInput := func(target *table) *dataInput {
		inputsMu.Lock()
		defer inputsMu.Unlock()
		if closed.Load() {
			panic("native RecMap input has finished")
		}
		if target == nil {
			return &dataInput{context: currentTx}
		}
		if input := inputs[target]; input != nil {
			return input
		}
		context, columnInput, finish := target.readDataContext(currentTx, scanAccess{})
		inputs[target] = &dataInput{context: context, columns: columnInput, finish: finish}
		return inputs[target]
	}
	fn := func(recid uint32, args ...scm.Scmer) scm.Scmer {
		if closed.Load() {
			panic("native RecMap input has finished")
		}
		if len(args) != 4 || !args[0].IsCustom(TagRecMap) {
			panic("$recmap_call expects recmap, columns, mapperFn, and ifNullFn")
		}
		rm := RecMapFromScmer(args[0])
		lookup := cached.Load()
		if lookup == nil || lookup.mapping != rm {
			lookup = &cachedLookup{mapping: rm, part: rm.partForSourceShard(shard), input: bindInput(rm.target)}
			cached.Store(lookup)
		}
		if lookup.part == nil {
			return scm.Apply(args[3])
		}
		position := sort.Search(len(lookup.part.sourceRecIDs), func(i int) bool {
			return lookup.part.sourceRecIDs[i] >= recid
		})
		if position == len(lookup.part.sourceRecIDs) || lookup.part.sourceRecIDs[position] != recid {
			return scm.Apply(args[3])
		}
		columns := scmerSliceToStrings(mustScmerSlice(args[1], "$recmap_call columns"))
		return recMapReadTarget(lookup.input.context, lookup.part.targets[position], columns, args[2], args[3], lookup.input.columns)
	}
	closeInput := func() {
		closeMu.Lock()
		defer closeMu.Unlock()
		closed.Store(true)
		cached.Store(nil)
		inputsMu.Lock()
		pending := make([]*dataInput, 0, len(inputs))
		for _, input := range inputs {
			pending = append(pending, input)
		}
		inputsMu.Unlock()
		var first any
		for _, input := range pending {
			if input.finish.topology == nil {
				continue
			}
			func() {
				defer func() {
					if failure := recover(); failure != nil && first == nil {
						first = failure
					}
				}()
				input.finish.release()
				input.finish, input.context = nativeTableReadRelease{}, nil
			}()
		}
		if first != nil {
			panic(first)
		}
		inputsMu.Lock()
		inputs = nil
		inputsMu.Unlock()
	}
	return &fn, closeInput
}

// recMapBuildRows is owned by one serial shard scan. The table-level combine
// collects completed builders on its serial consumer; no row-loop lock is
// needed, and the later mapper owns each builder on one fanout worker.
type recMapBuildRows struct {
	rows   []recMapBuildRow
	mapper *scm.SerialProc
	width  int
	// Private to this serial shard builder. Completed keys own their
	// disjoint slices; no mutable callback frame is retained.
	tupleBuffer []scm.Scmer
}

func (b *recMapBuildRows) copyKey(values []scm.Scmer) []scm.Scmer {
	width := len(values)
	if width == 0 {
		return nil
	}
	if len(b.tupleBuffer) < width {
		tuples := min(recMapMapperBatchSize, max(1, len(b.rows)))
		b.tupleBuffer = make([]scm.Scmer, tuples*width)
	}
	key := b.tupleBuffer[:width:width]
	copy(key, values)
	b.tupleBuffer = b.tupleBuffer[width:]
	return key
}

// newRecMapEquiFirstMapper resolves each bounded source-shard batch in one
// target projection. Source shards invoke the mapper concurrently; a scalar
// subscan per source record is intentionally not supported.
func newRecMapEquiFirstMapper(currentTx *TxContext, target *table, targetKeyCols []string, sourceKeyFn scm.Scmer) scm.Scmer {
	return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsSlice() {
			panic("recmap equi mapper expects a batch of source tuples")
		}
		// General Scheme callbacks own mutable call frames. Prepare one per
		// shard worker; the target projection itself can then run in parallel.
		var mapper scm.SerialProc
		if !sourceKeyFn.IsNil() {
			mapper = scm.PrepareSerialProc(sourceKeyFn)
		}
		batch := args[0].Slice()
		keys := make([][]scm.Scmer, len(batch))
		order := make([]int, 0, len(batch))
		for i, input := range batch {
			if !input.IsSlice() {
				panic("recmap equi mapper expects source column tuples")
			}
			key := input.Slice()
			if !sourceKeyFn.IsNil() {
				mapped := mapper.Call(key)
				if !mapped.IsSlice() {
					panic("recmap equi mapper must return a target-key tuple")
				}
				key = mapped.Slice()
			}
			if len(key) != len(targetKeyCols) {
				panic("recmap equi mapper returned the wrong target-key width")
			}
			keys[i] = key
			if !recMapKeyHasNull(key) {
				order = append(order, i)
			}
		}
		sort.Slice(order, func(i, j int) bool { return compareProjectKey(keys[order[i]], keys[order[j]]) < 0 })
		unique := recSetProjectKeys{width: len(targetKeyCols), values: make([]scm.Scmer, 0, len(order)*len(targetKeyCols))}
		for i, index := range order {
			if i == 0 || compareProjectKey(keys[order[i-1]], keys[index]) != 0 {
				unique.values = append(unique.values, keys[index]...)
			}
		}
		output := make([]scm.Scmer, len(batch))
		if unique.count() == 0 {
			return scm.NewSlice(output)
		}
		targetRows := target.projectJoinKeysToRecSet(currentTx, targetKeyCols, unique, SessionStateFromTx(currentTx)).collectRecMapRows(currentTx, targetKeyCols, nil)
		sort.SliceStable(targetRows, func(i, j int) bool { return compareProjectKey(targetRows[i].key, targetRows[j].key) < 0 })
		for _, row := range targetRows {
			position := sort.Search(len(order), func(i int) bool { return compareProjectKey(keys[order[i]], row.key) >= 0 })
			for position < len(order) && compareProjectKey(keys[order[position]], row.key) == 0 {
				if output[order[position]].IsNil() {
					output[order[position]] = newRecordRef(row.shard, row.recid)
				}
				position++
			}
		}
		return scm.NewSlice(output)
	})
}

// newRecMapEquiFirstOfMapper resolves one source key against alternative target
// key layouts. It is the batch equivalent of an equality OR such as
// (target.a = key OR target.b = key): the target is projected once per layout,
// while every source tuple retains scalar-first 0..1 semantics.
func newRecMapEquiFirstOfMapper(currentTx *TxContext, target *table, targetKeyAlternatives [][]string, sourceKeyFn scm.Scmer) scm.Scmer {
	return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsSlice() {
			panic("recmap equi-first-of mapper expects a batch of source tuples")
		}
		if len(targetKeyAlternatives) == 0 {
			panic("recmap equi-first-of mapper expects target key alternatives")
		}
		width := len(targetKeyAlternatives[0])
		for _, columns := range targetKeyAlternatives {
			if len(columns) != width {
				panic("recmap equi-first-of target keys must have equal widths")
			}
		}
		var mapper scm.SerialProc
		if !sourceKeyFn.IsNil() {
			mapper = scm.PrepareSerialProc(sourceKeyFn)
		}
		batch := args[0].Slice()
		keys := make([][]scm.Scmer, len(batch))
		order := make([]int, 0, len(batch))
		for i, input := range batch {
			if !input.IsSlice() {
				panic("recmap equi-first-of mapper expects source column tuples")
			}
			key := input.Slice()
			if !sourceKeyFn.IsNil() {
				mapped := mapper.Call(key)
				if !mapped.IsSlice() {
					panic("recmap equi-first-of mapper must return a target-key tuple")
				}
				key = mapped.Slice()
			}
			if len(key) != width {
				panic("recmap equi-first-of mapper returned the wrong target-key width")
			}
			keys[i] = key
			if !recMapKeyHasNull(key) {
				order = append(order, i)
			}
		}
		sort.Slice(order, func(i, j int) bool { return compareProjectKey(keys[order[i]], keys[order[j]]) < 0 })
		unique := recSetProjectKeys{width: width, values: make([]scm.Scmer, 0, len(order)*width)}
		for i, index := range order {
			if i == 0 || compareProjectKey(keys[order[i-1]], keys[index]) != 0 {
				unique.values = append(unique.values, keys[index]...)
			}
		}
		output := make([]scm.Scmer, len(batch))
		if unique.count() == 0 {
			return scm.NewSlice(output)
		}
		for _, targetKeyCols := range targetKeyAlternatives {
			targetRows := target.projectJoinKeysToRecSet(currentTx, targetKeyCols, unique, SessionStateFromTx(currentTx)).collectRecMapRows(currentTx, targetKeyCols, nil)
			sort.SliceStable(targetRows, func(i, j int) bool { return compareProjectKey(targetRows[i].key, targetRows[j].key) < 0 })
			for _, row := range targetRows {
				position := sort.Search(len(order), func(i int) bool { return compareProjectKey(keys[order[i]], row.key) >= 0 })
				for position < len(order) && compareProjectKey(keys[order[position]], row.key) == 0 {
					if output[order[position]].IsNil() {
						output[order[position]] = newRecordRef(row.shard, row.recid)
					}
					position++
				}
			}
		}
		return scm.NewSlice(output)
	})
}

// newRecMapHashFirstOfMapper evaluates target key alternatives once per target
// row and retains the resulting query-local hash image for every source batch.
// Unlike the direct projection mapper, alternatives may contain scalar probe
// results reached from the target row (for example a time-dependent owner).
func newRecMapHashFirstOfMapper(currentTx *TxContext, target *table, targetCols []string,
	targetKeyFn scm.Scmer, sourceKeyFn scm.Scmer) scm.Scmer {
	var buildOnce sync.Once
	var targetRows []recMapBuildRow
	var buildPanic any
	var targetKeyWidth int
	build := func() {
		defer func() { buildPanic = recover() }()
		parts := make([]*recMapBuildRows, 0)
		callbackCols := append([]string{"$record_ref"}, targetCols...)
		reduce := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if len(args) != len(callbackCols)+1 {
				panic("recmap hash mapper received an invalid target reducer frame")
			}
			var rows *recMapBuildRows
			if args[0].IsNil() {
				mapper := scm.PrepareSerialProc(targetKeyFn)
				rows = &recMapBuildRows{mapper: &mapper}
			} else if args[0].IsCustom(TagRecMapBuild) {
				rows = (*recMapBuildRows)(args[0].Custom(TagRecMapBuild))
			} else {
				panic("recmap hash mapper received an invalid shard accumulator")
			}
			ref := recordRefFromScmer(args[1])
			alternatives := rows.mapper.Call(args[2:])
			if !alternatives.IsSlice() {
				panic("recmap hash target mapper must return target-key alternatives")
			}
			for _, rawKey := range alternatives.Slice() {
				if !rawKey.IsSlice() {
					panic("recmap hash target mapper must return target-key tuples")
				}
				key := rawKey.Slice()
				if !recMapKeyHasNull(key) {
					if rows.width == 0 {
						rows.width = len(key)
					} else if len(key) != rows.width {
						panic("recmap hash target mapper returned unequal key widths")
					}
					rows.rows = append(rows.rows, recMapBuildRow{record: ref, key: rows.copyKey(key)})
				}
			}
			return scm.NewCustom(TagRecMapBuild, unsafe.Pointer(rows))
		})
		combine := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if len(args) != 2 || !args[1].IsCustom(TagRecMapBuild) {
				panic("recmap hash mapper received an invalid shard result")
			}
			parts = append(parts, (*recMapBuildRows)(args[1].Custom(TagRecMapBuild)))
			return args[0]
		})
		target.scan(currentTx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
			scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
			callbackCols, reduce, scm.NewNil(), combine, false)
		for _, part := range parts {
			if targetKeyWidth == 0 {
				targetKeyWidth = part.width
			} else if part.width != 0 && part.width != targetKeyWidth {
				panic("recmap hash target mapper returned unequal key widths")
			}
		}
		targetRows = collectRecMapBuildRows(parts)
		sort.SliceStable(targetRows, func(i, j int) bool {
			return compareProjectKey(targetRows[i].key, targetRows[j].key) < 0
		})
	}
	return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsSlice() {
			panic("recmap hash mapper expects a batch of source tuples")
		}
		buildOnce.Do(build)
		if buildPanic != nil {
			panic(buildPanic)
		}
		var mapper scm.SerialProc
		if !sourceKeyFn.IsNil() {
			mapper = scm.PrepareSerialProc(sourceKeyFn)
		}
		batch := args[0].Slice()
		keys := make([][]scm.Scmer, len(batch))
		order := make([]int, 0, len(batch))
		for i, input := range batch {
			if !input.IsSlice() {
				panic("recmap hash mapper expects source column tuples")
			}
			key := input.Slice()
			if !sourceKeyFn.IsNil() {
				mapped := mapper.Call(key)
				if !mapped.IsSlice() {
					panic("recmap hash source mapper must return a target-key tuple")
				}
				key = mapped.Slice()
			}
			if targetKeyWidth != 0 && len(key) != targetKeyWidth {
				panic("recmap hash source mapper returned the wrong target-key width")
			}
			keys[i] = key
			if !recMapKeyHasNull(key) {
				order = append(order, i)
			}
		}
		sort.Slice(order, func(i, j int) bool { return compareProjectKey(keys[order[i]], keys[order[j]]) < 0 })
		output := make([]scm.Scmer, len(batch))
		for _, row := range targetRows {
			position := sort.Search(len(order), func(i int) bool {
				return compareProjectKey(keys[order[i]], row.key) >= 0
			})
			for position < len(order) && compareProjectKey(keys[order[position]], row.key) == 0 {
				if output[order[position]].IsNil() {
					output[order[position]] = newRecordRef(row.record.shard, row.record.recid)
				}
				position++
			}
		}
		return scm.NewSlice(output)
	})
}

// newRecMapRangeFirstMapper resolves a batch of (point keys..., bound) tuples
// against one ordered target relation. The target is scanned once for the
// query-local mapper; individual source rows only binary-search that image.
// Relations <= and < choose the greatest qualifying value, while >= and >
// choose the smallest one.
func newRecMapRangeFirstMapper(currentTx *TxContext, target *table, targetPointCols []string,
	targetRangeCol, relation string, sourceKeyFn scm.Scmer) scm.Scmer {
	if len(targetPointCols) == 0 {
		panic("recmap range-first mapper expects point-key columns")
	}
	if relation != "<=" && relation != "<" && relation != ">=" && relation != ">" {
		panic("recmap range-first mapper expects <, <=, >, or >=")
	}
	strictUpper := relation == "<=" || relation == ">"
	lowerSide := relation == "<=" || relation == "<"
	var buildOnce sync.Once
	var targetRows []recMapBuildRow
	var buildPanic any
	build := func() {
		defer func() { buildPanic = recover() }()
		parts := make([]*recMapBuildRows, 0)
		columns := append(append([]string{"$record_ref"}, targetPointCols...), targetRangeCol)
		reduce := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if len(args) != len(columns)+1 {
				panic("recmap range-first mapper received an invalid target reducer frame")
			}
			var rows *recMapBuildRows
			if args[0].IsNil() {
				rows = &recMapBuildRows{}
			} else if args[0].IsCustom(TagRecMapBuild) {
				rows = (*recMapBuildRows)(args[0].Custom(TagRecMapBuild))
			} else {
				panic("recmap range-first mapper received an invalid shard accumulator")
			}
			if !recMapKeyHasNull(args[2:]) {
				key := rows.copyKey(args[2:])
				rows.rows = append(rows.rows, recMapBuildRow{
					record: recordRefFromScmer(args[1]), key: key,
				})
			}
			return scm.NewCustom(TagRecMapBuild, unsafe.Pointer(rows))
		})
		combine := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if len(args) != 2 || !args[1].IsCustom(TagRecMapBuild) {
				panic("recmap range-first mapper received an invalid shard result")
			}
			parts = append(parts, (*recMapBuildRows)(args[1].Custom(TagRecMapBuild)))
			return args[0]
		})
		target.scan(currentTx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
			scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
			columns, reduce, scm.NewNil(), combine, false)
		targetRows = collectRecMapBuildRows(parts)
		sort.SliceStable(targetRows, func(i, j int) bool {
			return compareProjectKey(targetRows[i].key, targetRows[j].key) < 0
		})
	}
	return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 1 || !args[0].IsSlice() {
			panic("recmap range-first mapper expects a batch of source tuples")
		}
		buildOnce.Do(build)
		if buildPanic != nil {
			panic(buildPanic)
		}
		var mapper scm.SerialProc
		if !sourceKeyFn.IsNil() {
			mapper = scm.PrepareSerialProc(sourceKeyFn)
		}
		batch := args[0].Slice()
		output := make([]scm.Scmer, len(batch))
		pointWidth := len(targetPointCols)
		for i, input := range batch {
			if !input.IsSlice() {
				panic("recmap range-first mapper expects source column tuples")
			}
			key := input.Slice()
			if !sourceKeyFn.IsNil() {
				mapped := mapper.Call(key)
				if !mapped.IsSlice() {
					panic("recmap range-first source mapper must return a key tuple")
				}
				key = mapped.Slice()
			}
			if len(key) != pointWidth+1 || recMapKeyHasNull(key) {
				continue
			}
			// Search the full (point..., range) tuple, not just the start of
			// its point group. Deep histories must take logarithmic probe
			// work instead of walking every version on each source row.
			best := sort.Search(len(targetRows), func(index int) bool {
				cmp := compareProjectKey(targetRows[index].key, key)
				if strictUpper {
					return cmp > 0
				}
				return cmp >= 0
			})
			if lowerSide {
				best--
			}
			// A bound outside the point group's range may land on an
			// adjacent group. Such a row is a scalar lookup miss.
			if best < 0 || best >= len(targetRows) ||
				compareProjectKey(targetRows[best].key[:pointWidth], key[:pointWidth]) != 0 {
				continue
			}
			output[i] = newRecordRef(targetRows[best].record.shard, targetRows[best].record.recid)
		}
		return scm.NewSlice(output)
	})
}

// A scan builder needs only one physical record and its copied key. Projected
// payload and a second row identity belong to later mapping stages.
type recMapBuildRow struct {
	key    []scm.Scmer
	record recMapTarget
}

// Builders are private until the scan joins. Reuse one completed image, or
// allocate its exact combined size once while preserving shard/tie order.
func collectRecMapBuildRows(parts []*recMapBuildRows) []recMapBuildRow {
	if len(parts) == 1 {
		return parts[0].rows
	}
	count := 0
	for _, part := range parts {
		count += len(part.rows)
	}
	rows := make([]recMapBuildRow, 0, count)
	for _, part := range parts {
		rows = append(rows, part.rows...)
	}
	return rows
}

type recMapSourceRow struct {
	shard  *storageShard
	recid  uint32
	key    []scm.Scmer
	value  []scm.Scmer
	target recMapTarget
}

type recMapOrderRow struct {
	sourceShard *storageShard
	sourceRecID uint32
	target      recMapTarget
	values      []scm.Scmer
}

// orderRecSet selects an exact source-row window by values reached through the
// mapping. sortSides contains "source" or "target" for every column. This is
// deliberately query-local: the returned RecSet and all physical row IDs have
// the same lifetime as the RecMap which produced them.
func (r *recMap) orderRecSet(currentTx *TxContext, sortSides, sortColumns []string,
	sortDirections []func(...scm.Scmer) scm.Scmer, offset, limit int) *recSet {
	if r == nil || r.source == nil || r.target == nil || offset < 0 || limit < 0 ||
		len(sortSides) != len(sortColumns) || len(sortColumns) != len(sortDirections) {
		panic("recmap_order_recset: invalid mapping, sort specification, offset, or limit")
	}
	result := &recSet{table: r.source}
	if limit == 0 || r.count == 0 {
		return result
	}
	inputs := make(map[*table]*TxContext, 2)
	columnInputs := make(map[*table]nativeTableInput, 2)
	for _, source := range []*table{r.source, r.target} {
		if _, bound := inputs[source]; bound {
			continue
		}
		dataTx, columnInput, finishData := source.readDataContext(currentTx, scanAccess{})
		inputs[source] = dataTx
		columnInputs[source] = columnInput
		defer finishData.release()
	}
	rows := make([]recMapOrderRow, 0, r.count)
	for partIndex := range r.shards {
		part := &r.shards[partIndex]
		for rowIndex, recid := range part.sourceRecIDs {
			rows = append(rows, recMapOrderRow{sourceShard: part.sourceShard,
				sourceRecID: recid, target: part.targets[rowIndex], values: make([]scm.Scmer, len(sortColumns))})
		}
	}
	fillRecMapOrderValues(inputs, columnInputs, rows, sortSides, sortColumns)
	less := make([]func(scm.Scmer, scm.Scmer) bool, len(sortDirections))
	for i, relation := range sortDirections {
		less[i] = scm.OrderRelationLess(relation)
	}
	sort.Slice(rows, func(i, j int) bool {
		for column := range less {
			if less[column](rows[i].values[column], rows[j].values[column]) {
				return true
			}
			if less[column](rows[j].values[column], rows[i].values[column]) {
				return false
			}
		}
		for k := range rows[i].sourceShard.uuid {
			if rows[i].sourceShard.uuid[k] != rows[j].sourceShard.uuid[k] {
				return rows[i].sourceShard.uuid[k] < rows[j].sourceShard.uuid[k]
			}
		}
		return rows[i].sourceRecID < rows[j].sourceRecID
	})
	if offset >= len(rows) {
		return result
	}
	end := len(rows)
	if limit < len(rows)-offset {
		end = offset + limit
	}
	result.order = &recSetOrder{ranks: make(map[*storageShard]map[uint32]int64)}
	for rank, row := range rows[offset:end] {
		shardRanks := result.order.ranks[row.sourceShard]
		if shardRanks == nil {
			shardRanks = make(map[uint32]int64)
			result.order.ranks[row.sourceShard] = shardRanks
		}
		shardRanks[row.sourceRecID] = int64(rank)
	}
	byShard := make(map[*storageShard][]uint32)
	for _, row := range rows[offset:end] {
		byShard[row.sourceShard] = append(byShard[row.sourceShard], row.sourceRecID)
	}
	for shard, ids := range byShard {
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		release := shard.acquireSnapshotRead(currentTx)
		shard.mu.RLock()
		universe := shard.main_count + uint32(len(shard.deltaRows()))
		shard.mu.RUnlock()
		release.Release()
		part := newRecSetShardFromSortedIDs(shard, universe, ids)
		result.count += part.count
		result.shards = append(result.shards, part)
	}
	return result
}

func fillRecMapOrderValues(inputs map[*table]*TxContext, columnInputs map[*table]nativeTableInput, rows []recMapOrderRow, sides, columns []string) {
	for column, side := range sides {
		groups := make(map[*storageShard][]int)
		for rowIndex := range rows {
			shard := rows[rowIndex].sourceShard
			if side == "target" {
				shard = rows[rowIndex].target.shard
			} else if side != "source" {
				panic("recmap_order_recset: sort side must be source or target")
			}
			if shard != nil {
				groups[shard] = append(groups[shard], rowIndex)
			}
		}
		for shard, indexes := range groups {
			func() {
				currentTx, bound := inputs[shard.t]
				if !bound {
					panic("ordered mapping lost its admitted source input")
				}
				release := shard.acquireSnapshotRead(currentTx)
				defer release.Release()
				shard.ensureLoaded()
				skipLock := shard.hasWriteOwnerForTx(currentTx)
				shard.ensureMainCount(skipLock, currentTx)
				columnInput := columnInputs[shard.t]
				initializedColumns := shard.initializedColumnInput(columnInput)
				storage := shard.getColumnStorageInput(columns[column], skipLock, initializedColumns, currentTx)
				hints := ReadAuto
				if currentTx != nil && currentTx.queryActive.Load() {
					hints = ReadDecoded
				}
				reader := newCachedColumnReaderTx(storage, currentTx, false, hints, shard.t, columnInput)
				if !skipLock {
					shard.mu.RLock()
					defer shard.mu.RUnlock()
				}
				for _, rowIndex := range indexes {
					recid := rows[rowIndex].sourceRecID
					if side == "target" {
						recid = rows[rowIndex].target.recid
					}
					if recid < shard.main_count {
						rows[rowIndex].values[column] = reader.GetValue(recid)
					} else if _, proxy := storage.(*StorageComputeProxy); proxy {
						rows[rowIndex].values[column] = reader.GetValue(recid)
					} else {
						rows[rowIndex].values[column] = shard.getDeltaInput(int(recid-shard.main_count), columns[column], initializedColumns)
					}
				}
			}()
		}
	}
}

func scanRecMap(currentTx *TxContext, source scm.Scmer, accessSchema scm.Scmer, accessValues []scm.Scmer,
	filterCols []string, filterFn scm.Scmer, mapCols []string, mapFn scm.Scmer, target *table) *recMap {
	var sourceTable *table
	var sourceRecSet *recSet
	if source.IsCustom(TagRecSet) {
		sourceRecSet = RecSetFromScmer(source)
		if sourceRecSet != nil {
			sourceTable = sourceRecSet.table
		}
	} else {
		sourceTable = TableFromScmer(source)
	}
	result := &recMap{source: sourceTable, target: target}
	if sourceTable == nil {
		return result
	}

	parts := make([]*recMapBuildRows, 0)
	callbackCols := append([]string{"$record_ref"}, mapCols...)
	reduce := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != len(callbackCols)+1 {
			panic("scan_recmap received an invalid map-reducer frame")
		}
		var build *recMapBuildRows
		if args[0].IsNil() {
			build = &recMapBuildRows{}
		} else if args[0].IsCustom(TagRecMapBuild) {
			build = (*recMapBuildRows)(args[0].Custom(TagRecMapBuild))
		} else {
			panic("scan_recmap received an invalid shard accumulator")
		}
		sourceRef := recordRefFromScmer(args[1])
		build.rows = append(build.rows, recMapBuildRow{record: sourceRef, key: build.copyKey(args[2:])})
		return scm.NewCustom(TagRecMapBuild, unsafe.Pointer(build))
	})
	combine := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if len(args) != 2 || !args[1].IsCustom(TagRecMapBuild) {
			panic("scan_recmap received an invalid shard result")
		}
		parts = append(parts, (*recMapBuildRows)(args[1].Custom(TagRecMapBuild)))
		return args[0]
	})
	if sourceRecSet != nil {
		sourceRecSet.scan(currentTx, accessSchema, accessValues, filterCols, filterFn,
			callbackCols, reduce, scm.NewNil(), combine, false, nil)
	} else {
		sourceTable.scan(currentTx, accessSchema, accessValues, filterCols, filterFn,
			callbackCols, reduce, scm.NewNil(), combine, false)
	}
	if len(parts) == 0 {
		return result
	}
	result.shards = make([]recMapShard, len(parts))
	var firstPanic any
	var panicMu sync.Mutex
	done := runFanoutTasks(currentTx, len(parts), func(index int, _ bool) {
		defer func() {
			if recovered := recover(); recovered != nil {
				panicMu.Lock()
				if firstPanic == nil {
					firstPanic = recovered
				}
				panicMu.Unlock()
			}
		}()
		rows := parts[index].rows
		sort.Slice(rows, func(i, j int) bool { return rows[i].record.recid < rows[j].record.recid })
		part := recMapShard{sourceShard: rows[0].record.shard, sourceRecIDs: make([]uint32, len(rows)), targets: make([]recMapTarget, len(rows))}
		for i := range rows {
			part.sourceRecIDs[i] = rows[i].record.recid
		}
		for start := 0; start < len(rows); start += recMapMapperBatchSize {
			end := start + recMapMapperBatchSize
			if end > len(rows) {
				end = len(rows)
			}
			inputs := make([]scm.Scmer, end-start)
			for i := start; i < end; i++ {
				inputs[i-start] = scm.NewSlice(rows[i].key)
			}
			mapped := scm.Apply(mapFn, scm.NewSlice(inputs))
			if !mapped.IsSlice() || len(mapped.Slice()) != len(inputs) {
				panic("scan_recmap mapper must return one target record-ref or nil per accepted source row")
			}
			for i, ref := range mapped.Slice() {
				if ref.IsNil() {
					continue
				}
				part.targets[start+i] = recordRefFromScmer(ref)
				if part.targets[start+i].shard == nil || part.targets[start+i].shard.t != target {
					panic("scan_recmap mapper returned a record-ref from another target table")
				}
			}
		}
		result.shards[index] = part
	})
	if done != nil {
		<-done
	}
	if firstPanic != nil {
		panic(firstPanic)
	}
	for _, part := range result.shards {
		result.count += int64(len(part.sourceRecIDs))
	}
	return result
}

// extendRecMap keeps the original source identity while deriving another
// target from both original-source columns and columns reached by a previous
// mapping. Values are gathered shard-wise before invoking the mapper, so an
// FK chain remains a batch operation instead of rebuilding a RecMap per row.
func extendRecMap(currentTx *TxContext, previous *recMap, sourceCols, previousTargetCols []string,
	mapFn scm.Scmer, target *table) *recMap {
	result := &recMap{target: target}
	if previous == nil || previous.source == nil {
		return result
	}
	result.source = previous.source
	sourceTx, sourceColumns, finishSource := previous.source.readDataContext(currentTx, scanAccess{})
	defer finishSource.release()
	rows := make([]recMapSourceRow, 0, previous.count)
	targetPositions := make(map[*storageShard][]int)
	for partIndex := range previous.shards {
		part := &previous.shards[partIndex]
		func() {
			currentTx, columnInput := sourceTx, sourceColumns
			release := part.sourceShard.acquireSnapshotRead(currentTx)
			defer release.Release()
			part.sourceShard.ensureLoaded()
			skipLock := part.sourceShard.hasWriteOwnerForTx(currentTx)
			part.sourceShard.ensureMainCount(skipLock, currentTx)
			initializedColumns := part.sourceShard.initializedColumnInput(columnInput)
			storages := make([]ColumnStorage, len(sourceCols))
			for i, column := range sourceCols {
				storages[i] = part.sourceShard.getColumnStorageInput(column, skipLock, initializedColumns, currentTx)
			}
			if !skipLock {
				part.sourceShard.mu.RLock()
				defer part.sourceShard.mu.RUnlock()
			}
			for i, recid := range part.sourceRecIDs {
				values := make([]scm.Scmer, len(sourceCols), len(sourceCols)+len(previousTargetCols))
				for columnIndex, column := range sourceCols {
					if recid < part.sourceShard.main_count {
						values[columnIndex] = storages[columnIndex].GetValue(recid)
					} else if _, proxy := storages[columnIndex].(*StorageComputeProxy); proxy {
						values[columnIndex] = storages[columnIndex].GetValue(recid)
					} else {
						values[columnIndex] = part.sourceShard.getDeltaInput(int(recid-part.sourceShard.main_count), column, initializedColumns)
					}
				}
				rows = append(rows, recMapSourceRow{shard: part.sourceShard, recid: recid, key: values, target: part.targets[i]})
				position := len(rows) - 1
				if part.targets[i].shard != nil {
					targetPositions[part.targets[i].shard] = append(targetPositions[part.targets[i].shard], position)
				}
			}
		}()
	}
	type boundTarget struct {
		tx      *TxContext
		columns nativeTableInput
	}
	targetInputs := make(map[*table]boundTarget)
	for shard := range targetPositions {
		if _, exists := targetInputs[shard.t]; !exists {
			tx, columns, finish := shard.t.readDataContext(currentTx, scanAccess{})
			defer finish.release()
			targetInputs[shard.t] = boundTarget{tx, columns}
		}
	}
	for shard, positions := range targetPositions {
		func() {
			currentTx, columnInput := targetInputs[shard.t].tx, targetInputs[shard.t].columns
			release := shard.acquireSnapshotRead(currentTx)
			defer release.Release()
			shard.ensureLoaded()
			skipLock := shard.hasWriteOwnerForTx(currentTx)
			shard.ensureMainCount(skipLock, currentTx)
			initializedColumns := shard.initializedColumnInput(columnInput)
			storages := make([]ColumnStorage, len(previousTargetCols))
			for i, column := range previousTargetCols {
				storages[i] = shard.getColumnStorageInput(column, skipLock, initializedColumns, currentTx)
			}
			if !skipLock {
				shard.mu.RLock()
				defer shard.mu.RUnlock()
			}
			for _, position := range positions {
				previousTarget := rows[position].target
				for columnIndex, column := range previousTargetCols {
					var value scm.Scmer
					if previousTarget.recid < shard.main_count {
						value = storages[columnIndex].GetValue(previousTarget.recid)
					} else if _, proxy := storages[columnIndex].(*StorageComputeProxy); proxy {
						value = storages[columnIndex].GetValue(previousTarget.recid)
					} else {
						value = shard.getDeltaInput(int(previousTarget.recid-shard.main_count), column, initializedColumns)
					}
					rows[position].key = append(rows[position].key, value)
				}
			}
		}()
	}
	for i := range rows {
		rows[i].target = recMapTarget{}
		if len(rows[i].key) != len(sourceCols)+len(previousTargetCols) {
			rows[i].key = append(rows[i].key, make([]scm.Scmer, len(previousTargetCols))...)
		}
	}
	for start := 0; start < len(rows); start += recMapMapperBatchSize {
		end := start + recMapMapperBatchSize
		if end > len(rows) {
			end = len(rows)
		}
		inputs := make([]scm.Scmer, end-start)
		for i := start; i < end; i++ {
			inputs[i-start] = scm.NewSlice(rows[i].key)
		}
		mapped := scm.Apply(mapFn, scm.NewSlice(inputs))
		if !mapped.IsSlice() || len(mapped.Slice()) != len(inputs) {
			panic("recmap extend mapper must return one target record-ref or nil per source row")
		}
		for i, ref := range mapped.Slice() {
			if ref.IsNil() {
				continue
			}
			rows[start+i].target = recordRefFromScmer(ref)
			if rows[start+i].target.shard == nil || rows[start+i].target.shard.t != target {
				panic("recmap extend mapper returned a record-ref from another target table")
			}
		}
	}
	for _, previousPart := range previous.shards {
		part := recMapShard{sourceShard: previousPart.sourceShard}
		for i := range rows {
			if rows[i].shard == previousPart.sourceShard {
				part.sourceRecIDs = append(part.sourceRecIDs, rows[i].recid)
				part.targets = append(part.targets, rows[i].target)
			}
		}
		result.count += int64(len(part.sourceRecIDs))
		result.shards = append(result.shards, part)
	}
	return result
}

func (r *recSet) collectRecMapSourceRows(currentTx *TxContext, sourceKeyCols []string) []recMapSourceRow {
	return r.collectRecMapRows(currentTx, sourceKeyCols, nil)
}

func (r *recSet) collectRecMapRows(currentTx *TxContext, sourceKeyCols []string, valueCols []string) []recMapSourceRow {
	if r == nil || r.table == nil || r.count == 0 {
		return nil
	}
	currentTx, columnInput, finishData := r.table.readDataContext(currentTx, scanAccess{})
	defer finishData.release()
	atomic.StoreUint64(&r.table.lastAccessed, uint64(time.Now().UnixNano()))
	rows := make([]recMapSourceRow, 0, r.count)
	ss := SessionStateFromTx(currentTx)
	querySeq := querySeqFromTx(currentTx)
	for partIndex := range r.shards {
		part := &r.shards[partIndex]
		if part.count == 0 {
			continue
		}
		shard := part.shard
		release := shard.acquireSnapshotRead(currentTx)
		func() {
			defer release.Release()
			if ss != nil && ss.IsKilledSeq(querySeq) {
				panic("query killed")
			}
			shard.ensureLoaded()
			skipShardReadLock := shard.hasWriteOwnerForTx(currentTx)
			shard.ensureMainCount(skipShardReadLock, currentTx)
			initializedColumns := shard.initializedColumnInput(columnInput)
			allCols := append(append([]string(nil), sourceKeyCols...), valueCols...)
			columns := make([]ColumnStorage, len(allCols))
			readers := make([]ColumnReader, len(allCols))
			for i, column := range allCols {
				columns[i] = shard.getColumnStorageInput(column, skipShardReadLock, initializedColumns, currentTx)
				readers[i] = newCachedColumnReaderTx(columns[i], currentTx, false, projectionColumnReadHints(columns[i], int(part.count), currentTx), shard.t, columnInput)
			}
			if !skipShardReadLock {
				shard.mu.RLock()
				if shard.t.hasTableLock() {
					shard.mu.RUnlock()
					shard.t.waitTableLock(ss, querySeq, false)
					shard.mu.RLock()
				}
				defer shard.mu.RUnlock()
			}
			acidMode := currentTx != nil && currentTx.Mode == TxACID
			visibleUpper := shard.main_count + uint32(len(shard.deltaRows()))
			part.forEachID(func(recid uint32) bool {
				if recid >= visibleUpper {
					return true
				}
				if acidMode {
					if !currentTx.IsVisible(shard, recid) {
						return true
					}
				} else if shard.deletions.Get(uint(recid)) {
					return true
				}
				key := make([]scm.Scmer, len(sourceKeyCols))
				value := make([]scm.Scmer, len(valueCols))
				for i, column := range allCols {
					var item scm.Scmer
					if recid < shard.main_count {
						item = readers[i].GetValue(recid)
					} else if _, proxy := columns[i].(*StorageComputeProxy); proxy {
						item = readers[i].GetValue(recid)
					} else {
						item = shard.getDeltaInput(int(recid-shard.main_count), column, initializedColumns)
					}
					if i < len(sourceKeyCols) {
						key[i] = item
					} else {
						value[i-len(sourceKeyCols)] = item
					}
				}
				rows = append(rows, recMapSourceRow{shard: shard, recid: recid, key: key, value: value})
				return true
			})
		}()
	}
	return rows
}

func recMapKeyHasNull(key []scm.Scmer) bool {
	for _, value := range key {
		if value.IsNil() {
			return true
		}
	}
	return false
}

func (r *recMap) image(currentTx *TxContext) *recSet {
	if r == nil || r.target == nil {
		return &recSet{}
	}
	currentTx, _, finishData := r.target.readDataContext(currentTx, scanAccess{})
	defer finishData.release()
	result := &recSet{table: r.target}
	byShard := make(map[*storageShard][]uint32)
	for _, part := range r.shards {
		for _, target := range part.targets {
			if target.shard != nil {
				byShard[target.shard] = append(byShard[target.shard], target.recid)
			}
		}
	}
	for shard, ids := range byShard {
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		write := 0
		for _, id := range ids {
			if write == 0 || ids[write-1] != id {
				ids[write] = id
				write++
			}
		}
		ids = ids[:write]
		release := shard.acquireSnapshotRead(currentTx)
		shard.mu.RLock()
		universe := shard.main_count + uint32(len(shard.deltaRows()))
		shard.mu.RUnlock()
		release.Release()
		part := newRecSetShardFromSortedIDs(shard, universe, ids)
		result.count += part.count
		result.shards = append(result.shards, part)
	}
	return result
}

func composeRecMaps(left, right *recMap) *recMap {
	if left == nil || right == nil || left.target != right.source {
		panic("recmap_compose: left target must be right source")
	}
	result := &recMap{source: left.source, target: right.target, count: left.count}
	rightParts := make(map[*storageShard]*recMapShard, len(right.shards))
	for i := range right.shards {
		rightParts[right.shards[i].sourceShard] = &right.shards[i]
	}
	for _, leftPart := range left.shards {
		part := recMapShard{
			sourceShard:  leftPart.sourceShard,
			sourceRecIDs: append([]uint32(nil), leftPart.sourceRecIDs...),
			targets:      make([]recMapTarget, len(leftPart.targets)),
		}
		for i, intermediate := range leftPart.targets {
			if intermediate.shard == nil {
				continue
			}
			rightPart := rightParts[intermediate.shard]
			if rightPart == nil {
				continue
			}
			position := sort.Search(len(rightPart.sourceRecIDs), func(i int) bool {
				return rightPart.sourceRecIDs[i] >= intermediate.recid
			})
			if position < len(rightPart.sourceRecIDs) && rightPart.sourceRecIDs[position] == intermediate.recid {
				part.targets[i] = rightPart.targets[position]
			}
		}
		result.shards = append(result.shards, part)
	}
	return result
}
