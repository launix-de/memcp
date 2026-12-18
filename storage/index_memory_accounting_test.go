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

import "sync"
import "testing"

import "github.com/google/btree"
import "github.com/launix-de/memcp/scm"

func TestStorageIndexSavingsAccumulateConcurrently(t *testing.T) {
	idx := new(StorageIndex)
	const workers = 8
	const additions = 1000
	var done sync.WaitGroup
	done.Add(workers)
	for range workers {
		go func() {
			defer done.Done()
			for range additions {
				idx.addSavings(1)
			}
		}()
	}
	done.Wait()
	if got, want := idx.loadSavings(), float64(workers*additions); got != want {
		t.Fatalf("concurrent savings = %v, want %v", got, want)
	}
}

func TestPlannerIndexProbeDoesNotIncreaseIndexSavings(t *testing.T) {
	Init(scm.Globalenv)
	dbname := "test_estimate_no_savings"
	CreateDatabase(dbname, true)
	defer databases.Remove(dbname)

	tbl, _ := CreateTable(nil, dbname, "items", Memory, true)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	rows := make([][]scm.Scmer, 0, 16)
	for i := 0; i < 16; i++ {
		rows = append(rows, []scm.Scmer{scm.NewInt(int64(i))})
	}
	tbl.Insert([]string{"id"}, rows, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	bounds := analyzedBoundaries{{col: "id", matcher: EqualMatcher, lower: scm.NewInt(5), lowerInclusive: true, upper: scm.NewInt(5), upperInclusive: true}}
	var buf [8]uint32
	shard.mu.RLock()
	_, columnInput1, finishColumnInput1 := shard.t.readDataContext(nil, scanAccess{})
	defer finishColumnInput1.release()
	columnAccess1 := runtimeScanAccess(bounds)
	columnAccess1.columnInput = columnInput1
	shard.iterateIndex(nil, columnAccess1, nil, len(shard.deltaRows()), buf[:], 0, nil, func(batch []uint32) bool {
		return true
	})
	shard.mu.RUnlock()
	if len(shard.Indexes) != 1 {
		t.Fatalf("metadata indexes = %d, want 1", len(shard.Indexes))
	}
	if savings := shard.Indexes[0].loadSavings(); savings != 0 {
		t.Fatalf("estimate must not count as index usage, savings = %v", savings)
	}
	if len(shard.Indexes[0].ColMatchers) != 0 {
		t.Fatalf("sorted index persisted redundant matcher metadata: %#v", shard.Indexes[0].ColMatchers)
	}
	if got := shard.Indexes[0].String(); got != "id" {
		t.Fatalf("sorted index description = %q, want %q", got, "id")
	}
	if shard.Indexes[0].baseState != nil && shard.Indexes[0].baseState.active {
		t.Fatal("estimate must not materialize a cold auto-index before real usage")
	}

	columns := []string{"id"}
	values := []scm.Scmer{scm.NewInt(5)}
	access := exactScanAccess(newExactScanAccessSchema(columns), values)
	access.columnInput = columnInput1
	if _, present := shard.GetRecordidForUnique(access, nil, false, nil); !present {
		t.Fatal("warm unique point probe did not find its row")
	}
	if allocations := testing.AllocsPerRun(1000, func() {
		if _, present := shard.GetRecordidForUnique(access, nil, false, nil); !present {
			t.Fatal("unique point probe did not find its row")
		}
	}); allocations != 0 {
		t.Fatalf("warm unique point probe allocated %.2f times per run, want 0", allocations)
	}
}

func TestStorageIndexComputeSizeCountsDeltaBtreeAndHooks(t *testing.T) {
	idx := &StorageIndex{}
	idx.baseState = new(storageIndexState)
	state := idx.baseState
	state.deltaBtree = btree.NewG[indexPair](8, func(a, b indexPair) bool {
		return a.itemid < b.itemid
	})
	state.deltaBtree.ReplaceOrInsert(indexPair{itemid: 1, data: []scm.Scmer{scm.NewInt(1)}})
	state.deltaBtree.ReplaceOrInsert(indexPair{itemid: 2, data: []scm.Scmer{scm.NewInt(2)}})
	state.indexHookBytes.Store(4096)

	baseOnly := uint(24 * 8)
	if got := idx.ComputeSize(); got <= baseOnly+4096 {
		t.Fatalf("ComputeSize() = %d, want larger than base plus hooks %d", got, baseOnly+4096)
	}
}

// Lazy index declarations are appended by concurrent scans under indexMutex
// while they hold only shared shard ownership. Both cache registration and
// diagnostics must snapshot that directory with its actual publication owner.
func TestShardAccountingConcurrentIndexPublication(t *testing.T) {
	shard := &storageShard{}
	shard.setState(SHARED)
	const count = 512
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(1)
	go func() {
		defer workers.Done()
		<-start
		for range count {
			index := &StorageIndex{}
			shard.mu.RLock()
			shard.indexMutex.Lock()
			shard.Indexes = append(shard.Indexes, index)
			shard.indexMutex.Unlock()
			shard.mu.RUnlock()
		}
	}()
	close(start)
	for range count {
		shard.exclusiveSize()
		shard.ComputeSize()
	}
	workers.Wait()
	var children uint
	for _, index := range shard.Indexes {
		children += index.ComputeSize()
	}
	if got, want := shard.ComputeSize(), shard.exclusiveSize()+children; got != want {
		t.Fatalf("inclusive shard bytes = %d, want parent plus all published indices %d", got, want)
	}
}

func TestComputedDeltaIndexPreparesEachKeyOnceAndRetainsDuplicates(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "t_delta_computed_keys")
	rows := make([][]scm.Scmer, 256)
	for i := range rows {
		rows[i] = []scm.Scmer{scm.NewInt(int64(i))}
	}
	tbl.Insert([]string{"id"}, rows, nil, scm.NewNil(), false, nil)
	shard := tbl.ActiveShards()[0]
	calls := 0
	index := &StorageIndex{t: shard, Cols: []string{".mapped"}, ColMapCols: [][]string{{"id"}}, ColMapFn: []scm.Scmer{
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { calls++; return scm.NewInt(values[0].Int() % 7) }),
	}}
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	getters := index.buildGetters(nil, nil, index.t.t.bindColumnInput(nil))
	defer releaseIndexGetters(getters)
	index.buildIndex(getters, nil, index.t.t.bindColumnInput(nil))
	if calls != len(rows) || index.baseState.deltaBtree.Len() != len(rows) {
		t.Fatalf("computed %d keys and retained %d rows; want %d of each", calls, index.baseState.deltaBtree.Len(), len(rows))
	}
	before := index.ComputeSize()
	previousKey, previousID, count := int64(-1), -1, 0
	index.baseState.deltaBtree.Ascend(func(pair indexPair) bool {
		key := pair.data[0].Int()
		if key < previousKey || key == previousKey && pair.itemid <= previousID {
			t.Error("computed delta key ordering lost duplicate identity")
		}
		previousKey, previousID = key, pair.itemid
		count++
		return true
	})
	if count != len(rows) || calls != len(rows) || before <= uint(len(rows)*32) {
		t.Fatal("delta traversal recalculated keys, lost rows or omitted owned key memory")
	}
}

// A delta insertion must not enter callbacks with the shard write lock held.
// The comparator stands in for an ORC reader that scans its own source shard.
func TestComputedIndexDeltaDoesNotInvokeComparator(t *testing.T) {
	index := &StorageIndex{}
	index.baseState = new(storageIndexState)
	index.baseState.active = true
	index.baseState.deltaBtree = btree.NewG[indexPair](8, func(a, b indexPair) bool {
		t.Fatal("delta maintenance invoked a computed-key comparator")
		return false
	})
	index.baseState.deltaBtree.ReplaceOrInsert(indexPair{itemid: 0})
	if charged := index.insertDelta(1, []scm.Scmer{scm.NewInt(7)}); charged != 0 {
		t.Fatalf("invalidated index charged delta allocation: %d", charged)
	}
	if index.baseState != nil {
		t.Fatal("computed index remained usable after its source delta changed")
	}
}

func TestIndexInvocationRetainsOrderingAfterOwnerEviction(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_index_snapshot_eviction", 4)
	RebuildTable(tbl, true, false, nil)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1000), scm.NewString("delta")},
		{scm.NewInt(2), scm.NewString("duplicate")},
	}, nil, scm.NewNil(), false, nil)
	shard := tbl.ActiveShards()[0]
	lease := shard.GetRead(nil, false)
	defer lease.Release()
	access := runtimeScanAccess(analyzedBoundaries{{col: "id", matcher: RangeMatcher,
		lower: scm.NewInt(2), lowerInclusive: true, upper: scm.NewInt(1000), upperInclusive: true}})
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	var buffer [8]uint32
	var selectedIndex *StorageIndex
	count, sum := 0, int64(0)
	_, columnInput2, finishColumnInput2 := shard.t.readDataContext(nil, scanAccess{})
	defer finishColumnInput2.release()
	columnAccess2 := access
	columnAccess2.columnInput = columnInput2
	shard.iterateIndexEx(nil, columnAccess2, nil, len(shard.deltaRows()), buffer[:], 1, true, nil, nil, nil,
		func(index *StorageIndex, indexed bool) {
			if !indexed || !indexCleanup(index, nil) {
				t.Fatal("fixture did not evict the selected index after invocation setup")
			}
			selectedIndex = index
		}, func(ids []uint32) bool {
			for _, id := range ids {
				if id < shard.main_count {
					sum += shard.columns["id"].GetValue(id).Int()
				} else {
					sum += shard.getDelta(int(id-shard.main_count), "id").Int()
				}
				count++
			}
			return true
		})
	if selectedIndex == nil || count != 5 || sum != 1011 {
		t.Fatalf("eviction changed the invocation's main/delta multiset: count=%d sum=%d", count, sum)
	}
	GlobalCache.Remove(selectedIndex)
}

func TestIndexInsertRetainsStateAndEvictionOnlyDetaches(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_index_state_pointer", 4)
	shard := tbl.ActiveShards()[0]
	index := &StorageIndex{t: shard, Cols: []string{"id"}}
	shard.mu.RLock()
	getters := index.buildGetters(nil, nil, index.t.t.bindColumnInput(nil))
	index.buildIndex(getters, nil, index.t.t.bindColumnInput(nil))
	releaseIndexGetters(getters)
	shard.mu.RUnlock()
	state := index.baseState
	before := state.deltaBtree.Len()
	index.insertDelta(100, []scm.Scmer{scm.NewInt(100)})
	if index.baseState != state || state.deltaBtree.Len() != before+1 {
		t.Fatal("insert replaced or copied the index state")
	}
	if !indexCleanup(index, nil) || index.baseState != nil {
		t.Fatal("eviction did not detach the owner")
	}
	if !state.active || state.deltaBtree.Len() != before+1 {
		t.Fatal("eviction cleared a retained index state")
	}
}
