/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/launix-de/memcp/scm"
)

func TestDeclaredIndexMaintenanceGenerations(t *testing.T) {
	const rows = 32
	tbl, _ := createDurabilityTestTable(t, "tmaintainindexes", rows)
	ddl := NewTxContext(TxACID)
	defer func() {
		if ddl.State == TxActive {
			ddl.Rollback()
		}
	}()
	for _, d := range []logicalIndexDeclaration{
		{Name: "ix_up", Columns: []string{"id"}},
		{Name: "ix_down", Columns: []string{"id"}, Descending: []bool{true}, Included: []string{"payload"}},
	} {
		if !mutateLogicalIndex(tbl, d, "add", ddl) {
			t.Fatalf("could not create %s", d.Name)
		}
	}
	if err := ddl.Commit(); err != nil {
		t.Fatal(err)
	}
	if result := RebuildTable(tbl, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("prepare main rows: %+v", result)
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(50), scm.NewString("delta")}}, nil, scm.NewNil(), false, nil)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	if got := tbl.maintainIndexes(tx, nil, true, nil); got != 2 {
		t.Fatalf("selected %d declarations", got)
	}
	shard := tbl.ActiveShards()[0]
	// Identify both physical keys by their actual order, independently of
	// directory position. The included column must not become a sort key.
	current := func(idx *StorageIndex) *storageIndexState {
		t.Helper()
		idx.mu.Lock()
		defer idx.mu.Unlock()
		state := idx.baseState
		if state == nil || !state.active || state.mainIndexes.count != rows || len(state.mainIndexes.chunk) == 0 || state.deltaBtree.Len() != 1 {
			t.Fatalf("incomplete generation for %v", idx.Cols)
		}
		return state
	}
	var up, down *StorageIndex
	for _, idx := range shard.indexDirectorySnapshot() {
		if len(idx.Cols) != 1 || idx.Cols[0] != "id" {
			continue
		}
		state := current(idx)
		var ids [rows]uint32
		state.mainIndexes.GetValuesUInt32Range(0, rows, ids[:], 1)
		descending := idx.lessAt(0, scm.NewInt(2), scm.NewInt(1))
		for i, id := range ids {
			expected := i
			if descending {
				expected = rows - 1 - i
			}
			if int(id) != expected {
				t.Fatalf("descending=%v position=%d recid=%d", descending, i, id)
			}
		}
		if descending {
			down = idx
		} else {
			up = idx
		}
	}
	if up == nil || down == nil {
		t.Fatal("opposite declared orders did not produce both indexes")
	}
	// A zero budget applies from the first cache-read acquisition, even
	// when the key is resident. Release a stalled test rather than deadlocking.
	func() {
		before := current(down)
		pins := shard.cacheReaders.Load()
		shard.mu.Lock()
		release := sync.OnceFunc(shard.mu.Unlock)
		defer release()
		watchdog := time.AfterFunc(5*time.Second, release)
		defer watchdog.Stop()
		name := "ix_down"
		requireIndexWaitFailure(t, indexWaitExpired, func() {
			tbl.maintainIndexes(tx, &name, true, &indexMaintenanceWait{ctx: context.Background()})
		})
		if !watchdog.Stop() {
			t.Fatal("zero wait queued for the shard writer")
		}
		release()
		if shard.cacheReaders.Load() != pins || current(down) != before {
			t.Fatal("failed admission leaked a pin or published a replacement")
		}
		if tbl.maintainIndexes(tx, &name, true, &indexMaintenanceWait{ctx: context.Background()}) != 1 || current(down) == before {
			t.Fatal("uncontended publication did not recover")
		}
	}()
	untouched, first := current(up), current(down)
	name := "IX_DOWN"
	if got := tbl.maintainIndexes(tx, &name, false, nil); got != 1 {
		t.Fatalf("reorganize selected %d", got)
	}
	second := current(down)
	if first == second || second.deltaBtree == first.deltaBtree || &first.mainIndexes.chunk[0] != &second.mainIndexes.chunk[0] || current(up) != untouched {
		t.Fatal("reorganization must replace only the requested delta tree and share the main permutation")
	}
	if got := tbl.maintainIndexes(tx, &name, true, nil); got != 1 {
		t.Fatalf("rebuild selected %d", got)
	}
	third := current(down)
	if third.deltaBtree == second.deltaBtree || &third.mainIndexes.chunk[0] == &second.mainIndexes.chunk[0] || current(up) != untouched {
		t.Fatal("rebuild must replace both parts of only the named key")
	}
	missing := "not_declared"
	requirePanic(t, func() { tbl.maintainIndexes(tx, &missing, true, nil) })
	if current(up) != untouched || current(down) != third {
		t.Fatal("failed selection replaced an index")
	}
	if got := tbl.maintainIndexes(tx, nil, false, nil); got != 2 || current(up) == untouched || current(down) == third {
		t.Fatal("ALL did not visit both indexes")
	}

	// Interleave at the actual publication boundary, without relying on
	// timing or a test hook. The writer must still reach the serving tree.
	read, input, finish := tbl.readDataContext(tx, scanAccess{})
	defer finish.release()
	access := shard.GetRead(read, false)
	defer access.Release()
	serving := current(down)
	next := down.prepareMaintenance(read, input, true, nil)
	size := down.generationSize(next)
	before, added := down.catchUpMaintenance(next, nil)
	size += added
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(52), scm.NewString("tail")},
		{scm.NewInt(51), scm.NewString("tail")},
	}, nil, scm.NewNil(), false, nil)
	if down.publishMaintenance(context.Background(), input, next, before, size, nil) || down.baseState != serving || serving.deltaBtree.Len() != 3 || next.deltaBtree.Len() != 1 {
		t.Fatal("stale capture replaced the serving index or missed a concurrent insert")
	}
	after, added := down.catchUpMaintenance(next, nil)
	size += added
	if next.deltaBtree.Len() != 3 || size != down.generationSize(next) {
		t.Fatal("suffix replay lost entries or charged a different generation size")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	requirePanic(t, func() { down.publishMaintenance(cancelled, input, next, after, size, nil) })
	if down.baseState != serving {
		t.Fatal("cancelled publication replaced the serving index")
	}
	if !down.publishMaintenance(context.Background(), input, next, after, size, nil) || down.baseState != next || next.buildSlots != nil {
		t.Fatal("complete generation did not become the serving index")
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(53), scm.NewString("post")}}, nil, scm.NewNil(), false, nil)
	if serving.deltaBtree.Len() != 3 || next.deltaBtree.Len() != 4 {
		t.Fatal("post-publication insert reached the wrong generation")
	}
}

func requireIndexWaitFailure(t *testing.T, want any, run func()) {
	t.Helper()
	defer func() {
		if got := recover(); got != want {
			t.Fatalf("maintenance failure %v, want %v", got, want)
		}
	}()
	run()
}

// Use a virtual clock. A stalled publication must not park a writer,
// consume the successor or obtain the contested mutex after expiry.
func TestIndexPublicationLowPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		serving := &storageIndexState{active: true}
		idx := &StorageIndex{baseState: serving}
		idx.mu.Lock()
		defer idx.mu.Unlock()
		next := &storageIndexState{buildSlots: map[string]int{"id": 0}}
		for _, limit := range []time.Duration{0, 7 * time.Millisecond} {
			start := time.Now()
			wait := &indexMaintenanceWait{ctx, limit}
			requireIndexWaitFailure(t, indexWaitExpired, func() { idx.publishMaintenance(ctx, nativeTableInput{}, next, nil, 0, wait) })
			if time.Since(start) != limit || idx.baseState != serving || next.buildSlots["id"] != 0 || len(next.buildSlots) != 1 || idx.mu.TryLock() {
				t.Fatal("failed publication changed generation or exceeded its wait")
			}
		}
		cancelled, stop := context.WithTimeout(ctx, 2*time.Millisecond)
		defer stop()
		wait := &indexMaintenanceWait{cancelled, time.Minute}
		start := time.Now()
		requireIndexWaitFailure(t, context.DeadlineExceeded, func() { idx.publishMaintenance(cancelled, nativeTableInput{}, next, nil, 0, wait) })
		if time.Since(start) != 2*time.Millisecond || idx.baseState != serving {
			t.Fatal("cancellation did not interrupt publication")
		}
	})
}

func TestIndexWaitBudgetSharedAcrossShards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait := &indexMaintenanceWait{context.Background(), 10 * time.Millisecond}
		start := time.Now()
		var lock sync.Mutex
		lock.Lock()
		time.AfterFunc(2500*time.Microsecond, lock.Unlock)
		wait.acquire(lock.TryLock, lock.Unlock)
		defer lock.Unlock()
		remaining := 10*time.Millisecond - time.Since(start)
		if remaining <= 0 || remaining > 7500*time.Microsecond || wait.remaining != remaining {
			t.Fatal("first lock was not charged")
		}
		time.Sleep(time.Second)
		wait.acquire(func() bool { return true }, func() {})
		start = time.Now()
		requireIndexWaitFailure(t, indexWaitExpired, func() { wait.acquire(lock.TryLock, lock.Unlock) })
		if time.Since(start) != remaining {
			t.Fatal("construction consumed or reset the remaining lock budget")
		}
	})
}

func TestIndexGenerationAccountingOrder(t *testing.T) {
	// An unrelated operation occupies the last slot. The publisher must
	// return immediately and leave that operation undisturbed.
	idx := &StorageIndex{t: new(storageShard)}
	full := &CacheManager{opChan: make(chan cacheOp, 1)}
	full.opChan <- cacheOp{updatePtr: idx, updateDelta: 13}
	if retry, ok := full.enqueueIndexLocked(idx, 7); ok || retry == nil {
		t.Fatal("full accounting queue admitted a replacement")
	}
	if first := <-full.opChan; first.updatePtr != idx || first.updateDelta != 13 {
		t.Fatal("displaced an earlier update")
	}

	var manager CacheManager
	manager.Init(1<<20, 1<<20, 0)
	defer manager.Stop()
	for _, size := range []uint{100, 64} {
		idx.mu.Lock()
		finish, ok := manager.enqueueIndexLocked(idx, size)
		idx.mu.Unlock()
		if !ok || finish == nil {
			t.Fatal("empty accounting queue refused publication")
		}
		manager.UpdateSizeAsync(idx, 11)
		finish()
		usage := manager.Stat()
		if usage.CountByType[TypeIndex] != 1 || usage.SizeByType[TypeIndex] != int64(size)+11 {
			t.Fatalf("generation %d lost or duplicated its following insert: %+v", size, usage)
		}
	}
}

func TestOldIndexPressureCannotDetachQueuedReplacement(t *testing.T) {
	// Drive the two real queue entries manually to put eviction precisely
	// between handover and consumption of the second registration.
	manager := &CacheManager{opChan: make(chan cacheOp, 1)}
	idx := &StorageIndex{t: new(storageShard)}
	queue := func(size uint) cacheOp {
		idx.mu.Lock()
		finish, ok := manager.enqueueIndexLocked(idx, size)
		idx.mu.Unlock()
		if !ok || finish == nil {
			t.Fatal("registration refused")
		}
		op := <-manager.opChan
		close(op.done)
		finish()
		return op
	}
	old := queue(1024)
	next := &storageIndexState{directDelta: true, active: true}
	idx.baseState = next
	replacement := queue(512)
	if old.add.object.evict(evictFull, old.add.size, nil).success || idx.baseState != next {
		t.Fatal("prior pressure pass detached replacement")
	}
	if !replacement.add.object.evict(evictFull, replacement.add.size, nil).success || idx.baseState != nil {
		t.Fatal("replacement became unevictable")
	}
}

func TestStoredIndexInsertChargeMatchesRemeasurement(t *testing.T) {
	idx := &StorageIndex{t: new(storageShard), baseState: &storageIndexState{directDelta: true, active: true}}
	idx.initDeltaTree(idx.baseState)
	before := idx.ComputeSize()
	delta := idx.insertDelta(0, []scm.Scmer{scm.NewInt(3)})
	if got := idx.ComputeSize() - before; got == 0 || int64(got) != delta {
		t.Fatalf("insert charge %d differs from owned bytes %d", delta, got)
	}
}

func TestMaintenanceColumnWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored, initial := new(StorageConst), new(StorageConst)
		shard := &storageShard{t: new(table), columns: map[string]ColumnStorage{"id": stored}}
		input := &nativeColumnInitialInput{fields: map[string]nativeColumnInitialValue{"id": {main: initial}}}
		wait := &indexMaintenanceWait{context.Background(), 3 * time.Millisecond}
		shard.mu.Lock()
		start := time.Now()
		shard.prepareMaintenanceColumn("id", input, nil, wait)
		if shard.getColumnStorageInput("id", true, input, nil) != initial || time.Since(start) != 0 {
			t.Fatal("captured initial storage waited for an unrelated shard writer")
		}
		requireIndexWaitFailure(t, indexWaitExpired, func() {
			shard.prepareMaintenanceColumn("id", nil, nil, wait)
		})
		shard.mu.Unlock()
		if time.Since(start) != 3*time.Millisecond || shard.getColumnStorageInput("id", false, nil, nil) != stored {
			t.Fatal("contended lookup exceeded its budget or replaced stored values")
		}
	})
}
