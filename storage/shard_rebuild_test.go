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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

func TestColdShardLoadWaitObservesQueryCancellation(t *testing.T) {
	for _, multi := range []bool{false, true} {
		name := "single-shard"
		if multi {
			name = "parallel-shards"
		}
		t.Run(name, func(t *testing.T) {
			previousProcs := runtime.GOMAXPROCS(4)
			defer runtime.GOMAXPROCS(previousProcs)
			tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
			if multi {
				extra := NewShard(tbl)
				release := extra.GetWrite(nil).Release
				extra.Insert([]string{"id", "payload"}, [][]scm.Scmer{
					{scm.NewInt(3), scm.NewString("row-00000003")},
					{scm.NewInt(4), scm.NewString("row-00000004")},
				}, false, nil, nil, false, nil, nil)
				release()
				tbl.mu.Lock()
				tbl.Shards = append(tbl.Shards, extra)
				tbl.publishTopologyLocked()
				tbl.mu.Unlock()
			}
			if result := RebuildTable(tbl, true, false, nil); result.err != nil {
				t.Fatalf("fixture rebuild failed: %v", result)
			}
			shards := tbl.ActiveShards()
			if multi && len(shards) < 2 {
				t.Fatal("fixture did not create multiple shards")
			}
			// Recreate a cold column generation without altering its durable files.
			for _, shard := range shards {
				shard.mu.Lock()
				shard.main_count = 0
				for name := range shard.columns {
					shard.columns[name] = nil
				}
				shard.mu.Unlock()
			}

			ss := &scm.SessionState{}
			seq := ss.BeginQuery("Query", "cold scan waiting for disk load")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ss.SetQueryContext(seq, ctx)
			tx := NewTxContext(TxCursorStability)
			tx.beginQuery(ss, seq, "cold scan waiting for disk load")
			defer tx.endQuery(seq)
			defer ss.EndQuery(seq, "Sleep", "")
			// A newer overlapping request must not supply the waiter's context.
			newSeq := ss.BeginQuery("Query", "newer overlapping request")
			ss.SetQueryContext(newSeq, context.Background())
			defer ss.EndQuery(newSeq, "Sleep", "")

			slots := cap(loadSemaphore)
			for i := 0; i < slots; i++ {
				<-loadSemaphore
			}
			releaseSlots := sync.OnceFunc(func() {
				for i := 0; i < slots; i++ {
					loadSemaphore <- struct{}{}
				}
			})
			defer releaseSlots()

			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
					nil, scm.NewBool(true), []string{"id"},
					scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						return scm.NewInt(values[0].Int() + 1)
					}), scm.NewInt(0),
					scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						return scm.NewInt(values[0].Int() + values[1].Int())
					}), false)
			}()
			select {
			case failure := <-done:
				t.Fatalf("cold scan returned before cancellation: %v", failure)
			case <-time.After(25 * time.Millisecond):
			}
			cancel()
			select {
			case failure := <-done:
				if scanFailure, ok := failure.(scanError); ok {
					failure = scanFailure.r
				}
				if failure != "query killed" {
					t.Fatalf("cold scan failure = %v, want query killed", failure)
				}
			case <-time.After(time.Second):
				releaseSlots()
				<-done
				t.Fatal("cancelled cold scan remained blocked on exhausted load slots")
			}
			for _, shard := range shards {
				if !shard.mu.TryLock() {
					t.Fatal("cancelled load retained the shard lock")
				}
				for name, cs := range shard.columns {
					if cs != nil {
						t.Errorf("cancelled load published column %s", name)
					}
				}
				shard.mu.Unlock()
				if got := shard.activeScanners.Load(); got != 0 {
					t.Fatalf("cancelled scan retained %d shard registrations", got)
				}
				if got := shard.cacheReaders.Load(); got != 0 {
					t.Fatalf("cancelled load retained %d cache read leases", got)
				}
			}
			if got := tbl.activeTopology().operations.Load(); got != 0 {
				t.Fatalf("cancelled scan retained %d topology registrations", got)
			}
			releaseSlots()
			// The cancelled attempt must leave the complete persisted generation readable.
			var sum int64
			for _, shard := range shards {
				cs := shard.getColumnStorageInput("id", false, shard.initializedColumnInput(shard.t.bindColumnInput(nil)), nil)
				shard.mu.RLock()
				for row := uint32(0); row < shard.main_count; row++ {
					sum += cs.GetValue(row).Int()
				}
				shard.mu.RUnlock()
			}
			wantSum := int64(3)
			if multi {
				wantSum = 10
			}
			if sum != wantSum {
				t.Fatalf("retry sum = %d, want %d", sum, wantSum)
			}
			if got := tx.fanoutInUse.Load(); got != 0 {
				t.Fatalf("cancelled scan retained %d fanout workers", got)
			}
			if got := len(loadSemaphore); got != slots {
				t.Fatalf("load slots after retry = %d, want %d", got, slots)
			}
		})
	}
}

func TestLoadSlotCancellationAndDeadlinePreserveTokens(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "cancelled"
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if expired {
			name = "deadline"
			ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}
		t.Run(name, func(t *testing.T) {
			before := len(loadSemaphore)
			release, err := acquireLoadSlot(ctx)
			if err != ctx.Err() || release != nil {
				t.Fatalf("cancelled acquire = (%v, %v), want (nil, %v)", release != nil, err, ctx.Err())
			}
			if got := len(loadSemaphore); got != before {
				t.Fatalf("cancelled acquisition retained a token: %d, want %d", got, before)
			}
		})
		cancel()
	}

	// Maintenance has no query context and waits until a real token is returned.
	slots := cap(loadSemaphore)
	releases := make([]func(), slots)
	for i := range releases {
		var err error
		releases[i], err = acquireLoadSlot(nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	releaseAll := sync.OnceFunc(func() {
		for _, release := range releases {
			release()
		}
	})
	defer releaseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	if release, err := acquireLoadSlot(ctx); err != context.DeadlineExceeded || release != nil {
		t.Fatalf("saturated deadline acquire = (%v, %v)", release != nil, err)
	}
	done := make(chan error, 1)
	go func() {
		release, err := acquireLoadSlot(nil)
		if release != nil {
			release()
		}
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("maintenance acquire did not wait: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	releaseAll()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("maintenance acquire did not resume after token release")
	}
	if got := len(loadSemaphore); got != slots {
		t.Fatalf("remaining load slots = %d, want %d", got, slots)
	}
}

func TestColdColumnLoadCancellationKeepsMutationAtomic(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
	RebuildTable(tbl, true, false, nil)
	shard := tbl.ActiveShards()[0]
	shard.mu.Lock()
	shard.columns["payload"] = nil
	shard.mu.Unlock()
	ss := &scm.SessionState{}
	seq := ss.BeginQuery("Query", "cancelled cold-column preflight")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ss.SetQueryContext(seq, ctx)
	tx := NewTxContext(TxCursorStability)
	tx.beginQuery(ss, seq, "cancelled cold-column preflight")
	defer tx.endQuery(seq)
	defer ss.EndQuery(seq, "Sleep", "")

	func() {
		defer func() {
			if failure := recover(); failure != "query killed" {
				t.Fatalf("column preflight failure = %v, want query killed", failure)
			}
		}()
		shard.getColumnStorageInput("payload", false, shard.initializedColumnInput(shard.t.bindColumnInput(tx)), tx)
	}()
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.columns["payload"] != nil {
		t.Fatal("cancelled column preflight published storage")
	}
	// An already entered mutation must finish even with a cancelled query.
	cs := shard.getColumnStorageInput("payload", true, shard.initializedColumnInput(shard.t.bindColumnInput(tx)), tx)
	if got := cs.GetValue(1).String(); got != "row-00000002" {
		t.Fatalf("write-locked column load = %q, want row-00000002", got)
	}
}

type failColumnWritePersistence struct {
	PersistenceEngine
	failNext atomic.Bool
}

func (p *failColumnWritePersistence) WriteColumn(shard string, column string) io.WriteCloser {
	if p.failNext.CompareAndSwap(true, false) {
		panic("injected repartition column write failure")
	}
	return p.PersistenceEngine.WriteColumn(shard, column)
}

type failSchemaWritePersistence struct {
	PersistenceEngine
	calls  atomic.Int32
	failAt int32
}

func TestTableSchemaMarshalUsesPublishedTopologyGeneration(t *testing.T) {
	tbl := &table{Name: "items", PersistencyMode: Memory, ShardMode: ShardModeFree}
	oldShard := NewShard(tbl)
	newShard := NewShard(tbl)
	tbl.Shards = []*storageShard{oldShard}
	tbl.publishTopologyLocked()

	// Rebuild prepares compatibility fields before the durable schema commit,
	// while live readers remain pinned to the preceding topology generation.
	tbl.Shards = []*storageShard{newShard}
	assertSchemaShard := func(want *storageShard) {
		t.Helper()
		data, err := json.Marshal(tbl)
		if err != nil {
			t.Fatal(err)
		}
		var persisted struct {
			Shards []string
		}
		if err := json.Unmarshal(data, &persisted); err != nil {
			t.Fatal(err)
		}
		if len(persisted.Shards) != 1 || persisted.Shards[0] != want.uuid.String() {
			t.Fatalf("persisted shards = %v, want [%s]", persisted.Shards, want.uuid.String())
		}
	}

	assertSchemaShard(oldShard)
	tbl.publishSchemaTopology(ShardModeFree, []*storageShard{newShard}, nil)
	assertSchemaShard(newShard)
	if active := tbl.activeTopology(); len(active.shards) != 1 || active.shards[0] != oldShard {
		t.Fatal("schema publication changed the live topology before durable commit")
	}
}

func (p *failSchemaWritePersistence) WriteSchema(schema []byte) {
	if p.calls.Add(1) == p.failAt {
		panic("injected schema publication failure")
	}
	p.PersistenceEngine.WriteSchema(schema)
}

type countingSchemaWritePersistence struct {
	PersistenceEngine
	calls atomic.Int32
}

func (p *countingSchemaWritePersistence) WriteSchema(schema []byte) {
	p.calls.Add(1)
	p.PersistenceEngine.WriteSchema(schema)
}

type blockingSchemaWritePersistence struct {
	PersistenceEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

type blockingSchemaReadPersistence struct {
	PersistenceEngine
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (p *blockingSchemaReadPersistence) ReadSchema() []byte {
	p.calls.Add(1)
	p.entered <- struct{}{}
	<-p.release
	return p.PersistenceEngine.ReadSchema()
}

func (p *blockingSchemaWritePersistence) WriteSchema(schema []byte) {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	p.PersistenceEngine.WriteSchema(schema)
}

type blockingColumnWritePersistence struct {
	PersistenceEngine
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (p *blockingColumnWritePersistence) WriteColumn(shard string, column string) io.WriteCloser {
	p.once.Do(func() {
		close(p.entered)
		<-p.release
	})
	return p.PersistenceEngine.WriteColumn(shard, column)
}

func reloadTableFromPersistence(t *testing.T, name string, persistence PersistenceEngine) *table {
	t.Helper()
	db := newDatabase()
	db.Name = name
	db.persistence = persistence
	db.srState = COLD
	db.ensureLoaded()
	tbl := db.GetTable("items")
	if tbl == nil {
		t.Fatalf("reloaded database %s has no items table", name)
	}
	for _, shard := range tbl.ActiveShards() {
		release := shard.GetRead(nil, false)
		release.Release()
	}
	return tbl
}

func TestConcurrentFirstDatabaseReadersShareOneSchemaLoad(t *testing.T) {
	_, persistence := createDurabilityTestTable(t, "tconcurrentloadsource", 1)
	blocking := &blockingSchemaReadPersistence{
		PersistenceEngine: persistence,
		entered:           make(chan struct{}, 2),
		release:           make(chan struct{}),
	}
	db := newDatabase()
	db.Name = "tconcurrentloadsource"
	db.persistence = blocking
	db.srState = COLD

	loaded := make(chan *table, 2)
	go func() { loaded <- db.GetTable("items") }()
	<-blocking.entered
	go func() { loaded <- db.GetTable("items") }()

	select {
	case <-blocking.entered:
		close(blocking.release)
		t.Fatal("a concurrent reader started a second schema load")
	case <-time.After(50 * time.Millisecond):
	}
	close(blocking.release)
	for range 2 {
		select {
		case tbl := <-loaded:
			if tbl == nil {
				t.Fatal("concurrent reader did not observe the loaded table catalog")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("concurrent reader did not continue after schema load")
		}
	}
	if calls := blocking.calls.Load(); calls != 1 {
		t.Fatalf("schema loaded %d times, want 1", calls)
	}
}

func waitForRepartitionDualWrite(t *testing.T, tbl *table) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !tbl.repartitionDualWriteActive.Load() {
		if time.Now().After(deadline) {
			t.Fatal("repartition never enabled dual-write")
		}
		runtime.Gosched()
	}
}

// The declarations belong to the process-wide Scheme environment. Each
// fixture still loads its own storage, creates its database and writes its rows.
var initDurabilityBuiltins = sync.OnceFunc(func() { Init(scm.Globalenv) })

func createDurabilityTestTable(t *testing.T, databaseName string, rows int) (*table, PersistenceEngine) {
	t.Helper()
	dir, err := os.MkdirTemp("", "memcp-durability-regression-*")
	if err != nil {
		t.Fatal(err)
	}
	oldBasepath := Basepath
	Basepath = dir
	t.Cleanup(func() {
		Basepath = oldBasepath
		os.RemoveAll(dir)
	})

	initDurabilityBuiltins()
	LoadDatabases()
	CreateDatabase(databaseName, false)
	t.Cleanup(func() {
		// Directory removal alone leaves the tenant in every system table.
		// Recovery tests can replace the original database during the test.
		if db := databases.Remove(databaseName); db != nil {
			db.closeTransactionLog()
		}
		publishCatalogShards(databaseName, nil)
	})
	tbl, _ := CreateTable(nil, databaseName, "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)
	values := make([][]scm.Scmer, rows)
	for i := range values {
		values[i] = []scm.Scmer{scm.NewInt(int64(i + 1)), scm.NewString(fmt.Sprintf("row-%08d", i+1))}
	}
	tbl.Insert([]string{"id", "payload"}, values, nil, scm.NewNil(), false, nil)
	return tbl, tbl.schema.persistence
}

func TestDurabilityFixtureReleasesCatalogPartitions(t *testing.T) {
	const name = "durability-fixture-cleanup"
	t.Cleanup(func() {
		for _, relation := range systemSchemaTables {
			for _, pivot := range relation.activeTopology().dimensions[0].Pivots {
				if scm.String(pivot) == name {
					t.Errorf("fixture left a partition in %s", relation.Name)
				}
			}
		}
	})
	createDurabilityTestTable(t, name, 1)
	for _, relation := range systemSchemaTables {
		catalogPartitionIndex(relation.activeTopology().dimensions[0], scm.NewString(name))
	}
}

func TestDeltaBatchPublicationAllowsLockFreeReaders(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 1)
	shard := tbl.ActiveShards()[0]
	original := shard.deltaRows()
	const batches, batchSize = 64, 16
	start := make(chan struct{})
	done := make(chan struct{})
	var readers sync.WaitGroup
	for worker := 0; worker < 4; worker++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			<-start
			for {
				rows := shard.deltaRows()
				if (len(rows)-1)%batchSize != 0 {
					t.Errorf("partially published batch: %d rows", len(rows))
					return
				}
				for i := range rows {
					if len(rows[i].Slice()) != 2 || shard.getDelta(i, "id").Int() != int64(i+1) {
						t.Errorf("incomplete or replaced delta row %d", i)
						return
					}
				}
				select {
				case <-done:
					return
				default:
					runtime.Gosched()
				}
			}
		}()
	}
	close(start)
	for batch := 0; batch < batches; batch++ {
		values := make([][]scm.Scmer, batchSize)
		for i := range values {
			id := int64(2 + batch*batchSize + i)
			values[i] = []scm.Scmer{scm.NewInt(id), scm.NewString("initialized")}
		}
		shard.mu.Lock()
		shard.insertDataset([]string{"id", "payload"}, values, nil, nil, nil, nil, 0)
		shard.mu.Unlock()
	}
	close(done)
	readers.Wait()
	if len(original) != 1 || &original[0].Slice()[0] != &shard.deltaRows()[0].Slice()[0] {
		t.Fatal("capacity growth replaced a published row or snapshot extent")
	}
	if len(shard.deltaRows()) != 1+batches*batchSize {
		t.Fatal("lost appended rows")
	}
}

func TestForcedDatabaseRebuildCompactsTransactionLog(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "ttxlogrebuild", 4)
	db := tbl.schema
	db.commitTransaction("completed-before-rebuild/1", true)
	// Physical catalog checkpoints have native decisions of their own. Give
	// compaction a real history to remove while retaining any later decisions.
	for i := 2; i <= 20; i++ {
		db.commitTransaction(fmt.Sprintf("completed-before-rebuild/%d", i), true)
	}
	logPath := engine.(*FileStorage).path + transactionLogName + ".log"
	before, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if errs, _ := rebuildDatabaseAndCompact(db, true, false, false); len(errs) != 0 {
		t.Fatalf("forced rebuild failed: %v", errs)
	}
	after, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() >= before.Size() {
		t.Fatalf("transaction log did not shrink: before=%d after=%d", before.Size(), after.Size())
	}
	t.Logf("transaction log size: before=%d bytes after=%d bytes", before.Size(), after.Size())
	if db.transactionCommitted("completed-before-rebuild/1") {
		t.Fatal("rebuilt transaction remains in the commit authority")
	}
	for i := 2; i <= 20; i++ {
		if db.transactionCommitted(fmt.Sprintf("completed-before-rebuild/%d", i)) {
			t.Fatalf("rebuilt transaction %d remains in the commit authority", i)
		}
	}
	db.closeTransactionLog()
}

func TestNonForcedDatabaseRebuildKeepsTransactionLogForColdShards(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "ttxlogcold", 4)
	source := tbl.schema
	if errs, _ := rebuildDatabaseAndCompact(source, true, false, false); len(errs) != 0 {
		t.Fatalf("fixture rebuild failed: %v", errs)
	}
	source.commitTransaction("needed-by-cold-generation/1", true)
	source.closeTransactionLog()

	db := newDatabase()
	db.Name = "ttxlogcold"
	db.persistence = engine
	db.srState = COLD
	// Database rebuild checkpoints schema; this is a real registered restart,
	// not the separate read-only cold snapshot profile.
	previous := databases.Set(db.Name, db)
	defer func() {
		databases.Set(db.Name, previous)
		if previous != nil {
			publishCatalogShards(db.Name, &previous.catalog.live)
		}
		db.closeTransactionLog()
	}()
	if previous != source {
		t.Fatal("cold rebuild did not replace its exact original registered owner")
	}
	db.ensureLoaded()
	loaded := db.GetTable("items")
	if loaded == nil {
		t.Fatal("reloaded database has no items table")
	}
	for _, shard := range loaded.ActiveShards() {
		shard.mu.RLock()
		cold := shard.state() == COLD
		shard.mu.RUnlock()
		if !cold {
			t.Fatal("fixture unexpectedly materialized a cold shard")
		}
	}

	if errs, _ := rebuildDatabaseAndCompact(db, false, false, false); len(errs) != 0 {
		t.Fatalf("non-forced rebuild failed: %v", errs)
	}
	if !db.transactionCommitted("needed-by-cold-generation/1") {
		t.Fatal("non-forced rebuild discarded the authority for an unreplayed cold WAL")
	}
	db.closeTransactionLog()

	reloaded := newDatabase()
	reloaded.persistence = engine
	if !reloaded.transactionCommitted("needed-by-cold-generation/1") {
		t.Fatal("cold-shard transaction authority was removed from disk")
	}
	reloaded.closeTransactionLog()
}

func callBuiltin(t *testing.T, name string, args ...scm.Scmer) scm.Scmer {
	t.Helper()
	fn, ok := scm.Globalenv.Vars[scm.Symbol(name)]
	if !ok {
		t.Fatalf("builtin %s not found", name)
	}
	return scm.Apply(fn, args...)
}

func TestCreateTableIfNotExistsReturnsFalseWithoutSaving(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-createtable-fast-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tcreatetablefast")

	CreateDatabase("tcreatetablefast", false)
	cols := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{
			scm.NewString("column"),
			scm.NewString("id"),
			scm.NewString("int"),
			scm.NewSlice(nil),
			scm.NewSlice(nil),
		}),
	})
	options := scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("sloppy")})

	first := callBuiltin(t, "createtable",
		scm.NewString("tcreatetablefast"),
		scm.NewString(".hot"),
		cols,
		options,
		scm.NewBool(true),
	)
	if !scm.ToBool(first) {
		t.Fatal("first createtable should report created=true")
	}

	second := callBuiltin(t, "createtable",
		scm.NewString("tcreatetablefast"),
		scm.NewString(".hot"),
		cols,
		options,
		scm.NewBool(true),
	)
	if scm.ToBool(second) {
		t.Fatal("second createtable should report created=false")
	}

	db := GetDatabase("tcreatetablefast")
	db.persistenceLifecycle.Lock()
	fastDone := make(chan scm.Scmer, 1)
	go func() {
		fastDone <- callBuiltin(t, "createtable",
			scm.NewString("tcreatetablefast"),
			scm.NewString(".hot"),
			cols,
			options,
			scm.NewBool(true),
		)
	}()
	select {
	case result := <-fastDone:
		if scm.ToBool(result) {
			t.Fatal("locked persistence-lifecycle fast path should report created=false")
		}
	case <-time.After(time.Second):
		db.persistenceLifecycle.Unlock()
		t.Fatal("idempotent createtable entered the persistence lifecycle writer lock")
	}
	db.persistenceLifecycle.Unlock()
}

func TestSchemaReloadInvalidatesPlannerCacheOnInit(t *testing.T) {
	stale := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		panic("stale planner callback must not run")
	})
	plannerCache := &table{Name: ".grp:items:old", PersistencyMode: Cache}
	plannerCache.OnInit.Store(&stale)
	invalidatePersistedPlannerCodeAfterLoad(plannerCache)
	if plannerCache.OnInit.Load() != nil {
		t.Fatal("schema reload retained planner-generated cache oninit")
	}

	for _, durable := range []*table{
		{Name: "application_cache", PersistencyMode: Cache},
		{Name: ".internal", PersistencyMode: Safe},
		{Name: ".memory_helper", PersistencyMode: Memory},
	} {
		durable.OnInit.Store(&stale)
		invalidatePersistedPlannerCodeAfterLoad(durable)
		if durable.OnInit.Load() == nil {
			t.Fatalf("schema reload invalidated non-planner table %s", durable.Name)
		}
	}
}

func TestCreateTableRefreshesInvalidatedPlannerCacheOnInit(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-planner-oninit-refresh-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tplanneroninitrefresh")
	CreateDatabase("tplanneroninitrefresh", false)

	cols := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{
			scm.NewString("column"), scm.NewString("id"), scm.NewString("int"),
			scm.NewSlice(nil), scm.NewSlice(nil),
		}),
	})
	var staleCalls atomic.Int64
	stale := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		staleCalls.Add(1)
		return scm.NewNil()
	})
	options := scm.NewSlice([]scm.Scmer{
		scm.NewString("engine"), scm.NewString("cache"),
		scm.NewString("oninit"), stale,
	})
	callBuiltin(t, "createtable",
		scm.NewString("tplanneroninitrefresh"), scm.NewString(".grp:items:old"),
		cols, options, scm.NewBool(true), scm.NewNil())
	if staleCalls.Load() != 1 {
		t.Fatalf("initial planner callback ran %d times, want 1", staleCalls.Load())
	}

	plannerCache := GetDatabase("tplanneroninitrefresh").GetTable(".grp:items:old")
	plannerCache.onInitComplete.Store(false) // restart-only state is deliberately not persisted
	invalidatePersistedPlannerCodeAfterLoad(plannerCache)
	var currentCalls atomic.Int64
	current := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		currentCalls.Add(1)
		return scm.NewNil()
	})
	options = scm.NewSlice([]scm.Scmer{
		scm.NewString("engine"), scm.NewString("cache"),
		scm.NewString("oninit"), current,
	})
	var creators sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		creators.Add(1)
		go func() {
			defer creators.Done()
			<-start
			for j := 0; j < 10; j++ {
				created := callBuiltin(t, "createtable",
					scm.NewString("tplanneroninitrefresh"), scm.NewString(".grp:items:old"),
					cols, options, scm.NewBool(true), scm.NewNil())
				if scm.ToBool(created) {
					t.Error("refreshing the planner callback recreated the cache table")
				}
			}
		}()
	}
	close(start)
	creators.Wait()
	if staleCalls.Load() != 1 || currentCalls.Load() != 1 {
		t.Fatalf("refresh ran stale=%d current=%d callbacks, want 1 and 1", staleCalls.Load(), currentCalls.Load())
	}
}

func TestRegisteredCreateTableTriggerRunsOnCreate(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-createtable-trigger-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	oldRegs := Settings.CreateTableTriggers
	Settings.CreateTableTriggers = nil
	defer func() { Settings.CreateTableTriggers = oldRegs }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tcreatetabletrigger")

	CreateDatabase("tcreatetabletrigger", false)
	body := buildFKProc(scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("insert"),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("table"),
			scm.NewString("tcreatetabletrigger"), scm.NewBool(false),
			scm.NewString(".hook"), scm.NewBool(false),
			scm.NewSymbol("tx")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("id")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("list"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewInt(1)}),
		}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("list")}),
		scm.NewProcStruct(scm.Proc{
			Params: scm.NewSlice([]scm.Scmer{}),
			Body:   scm.NewBool(true),
			En:     &scm.Globalenv,
		}),
		scm.NewBool(true),
		scm.NewNil(),
		scm.NewSymbol("tx"),
	}))
	callBuiltin(t, "createcreatetabletrigger",
		scm.NewString("tcreatetabletrigger"),
		scm.NewString(".hook"),
		scm.NewString("seed"),
		scm.NewString(""),
		scm.NewString(""),
		body,
		scm.NewBool(false),
	)
	if _, err := json.Marshal(Settings); err != nil {
		t.Fatalf("settings with registered create-table trigger must stay serializable: %v", err)
	}

	cols := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{
			scm.NewString("column"),
			scm.NewString("id"),
			scm.NewString("int"),
			scm.NewSlice(nil),
			scm.NewSlice(nil),
		}),
	})
	options := scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("sloppy")})
	created := callBuiltin(t, "createtable",
		scm.NewString("tcreatetabletrigger"),
		scm.NewString(".hook"),
		cols,
		options,
		scm.NewBool(true),
	)
	if !scm.ToBool(created) {
		t.Fatal("createtable should report created=true")
	}

	tbl := GetDatabase("tcreatetabletrigger").GetTable(".hook")
	if tbl == nil {
		t.Fatal("expected created table")
	}
	if got := tbl.Count(); got != 1 {
		t.Fatalf("create-table trigger should have inserted one row, got %d", got)
	}

	created = callBuiltin(t, "createtable",
		scm.NewString("tcreatetabletrigger"),
		scm.NewString(".hook"),
		cols,
		options,
		scm.NewBool(true),
	)
	if scm.ToBool(created) {
		t.Fatal("second createtable should report created=false")
	}
	if got := tbl.Count(); got != 1 {
		t.Fatalf("existing table must not re-fire create-table trigger, got %d rows", got)
	}
}

func TestShardRebuildForwardsConcurrentInsertsViaNext(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-shard-rebuild-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildnext")

	CreateDatabase("trebuildnext", false)
	tbl, _ := CreateTable(nil, "trebuildnext", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)

	initialRows := make([][]scm.Scmer, 0, 20000)
	for i := 0; i < 20000; i++ {
		initialRows = append(initialRows, []scm.Scmer{
			scm.NewInt(int64(i + 1)),
			scm.NewString(fmt.Sprintf("%032x", i+1)),
		})
	}
	tbl.Insert([]string{"id", "payload"}, initialRows, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	rebuiltCh := make(chan *storageShard, 1)
	go func() {
		rebuiltCh <- shard.rebuild(true)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for shard.loadNext() == nil {
		if time.Now().After(deadline) {
			t.Fatal("rebuild never published next shard")
		}
		runtime.Gosched()
	}

	extraRows := make([][]scm.Scmer, 0, 2000)
	for i := 0; i < 2000; i++ {
		extraRows = append(extraRows, []scm.Scmer{
			scm.NewInt(int64(20001 + i)),
			scm.NewString(fmt.Sprintf("%032x", 20001+i)),
		})
	}
	shard.Insert([]string{"id", "payload"}, extraRows, false, nil, nil, false, nil, nil)

	rebuilt := <-rebuiltCh
	if rebuilt == nil {
		t.Fatal("rebuild returned nil shard")
	}
	if got, want := rebuilt.Count(), uint32(len(initialRows)+len(extraRows)); got != want {
		t.Fatalf("rebuilt shard count = %d, want %d", got, want)
	}
}

func TestShardRebuildForwardsInsertAcrossSuccessorChain(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "trebuildchain")
	source := tbl.Shards[0]
	firstSuccessor := NewShard(tbl)
	latestSuccessor := NewShard(tbl)

	source.storeNext(firstSuccessor)
	source.nextReady.Store(true)
	firstSuccessor.storeNext(latestSuccessor)
	firstSuccessor.nextReady.Store(true)

	source.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(42)}}, false, nil, nil, false, nil, nil)

	if got := source.Count(); got != 1 {
		t.Fatalf("source count = %d, want 1", got)
	}
	if got := firstSuccessor.Count(); got != 1 {
		t.Fatalf("first successor count = %d, want 1", got)
	}
	if got := latestSuccessor.Count(); got != 1 {
		t.Fatalf("latest successor count = %d, want 1", got)
	}
}

func TestShardRebuildDeletePropagationUsesStableTranslation(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-shard-rebuild-delete-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuilddelete")

	CreateDatabase("trebuilddelete", false)
	tbl, _ := CreateTable(nil, "trebuilddelete", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("one")},
		{scm.NewInt(2), scm.NewString("two")},
	}, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	rebuilt := shard.rebuild(true)
	if rebuilt == nil {
		t.Fatal("rebuild returned nil shard")
	}

	shard.UpdateFunction(0, false, false, nil, nil)()
	shard.UpdateFunction(1, false, false, nil, nil)()

	rebuilt.mu.RLock()
	firstDeleted := rebuilt.deletions.Get(0)
	secondDeleted := rebuilt.deletions.Get(1)
	rebuilt.mu.RUnlock()
	if !firstDeleted || !secondDeleted {
		t.Fatalf("rebuilt shard deletions = (%v, %v), want both true", firstDeleted, secondDeleted)
	}
}

func TestShardRebuildUpdatePropagationUsesStableTranslation(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-shard-rebuild-update-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildupdate")

	CreateDatabase("trebuildupdate", false)
	tbl, _ := CreateTable(nil, "trebuildupdate", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("one")},
		{scm.NewInt(2), scm.NewString("two")},
	}, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	rebuilt := shard.rebuild(true)
	if rebuilt == nil {
		t.Fatal("rebuild returned nil shard")
	}

	shard.UpdateFunction(0, false, false, nil, nil)()
	shard.UpdateFunction(1, false, false, nil, nil)(scm.NewSlice([]scm.Scmer{
		scm.NewString("payload"), scm.NewString("two-updated"),
	}))

	rebuilt.mu.RLock()
	rowOneDeleted := rebuilt.deletions.Get(1)
	rebuilt.mu.RUnlock()
	got := rebuilt.ColumnReaderTx(nil, "payload", false, ReadAuto, rebuilt.t.bindColumnInput(nil)).GetValue(2)
	if !rowOneDeleted || got.String() != "two-updated" {
		t.Fatalf("rebuilt update state = (deleted=%v, payload=%v), want (true, two-updated)", rowOneDeleted, got)
	}
}

func TestManualRepartitionForwardsConcurrentInserts(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-manual-repartition-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tmanualrepartition")

	CreateDatabase("tmanualrepartition", false)
	tbl, _ := CreateTable(nil, "tmanualrepartition", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)

	initialRows := make([][]scm.Scmer, 0, 20000)
	for i := 0; i < 20000; i++ {
		initialRows = append(initialRows, []scm.Scmer{
			scm.NewInt(int64(i + 1)),
			scm.NewString(fmt.Sprintf("%032x", i+1)),
		})
	}
	tbl.Insert([]string{"id", "payload"}, initialRows, nil, scm.NewNil(), false, nil)

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}

	done := make(chan struct{})
	go func() {
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
		close(done)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		tbl.mu.Lock()
		active := tbl.maintenanceKind == 2
		hasPShards := tbl.PShards != nil
		tbl.mu.Unlock()
		if active && hasPShards {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual repartition never entered dual-write mode")
		}
		runtime.Gosched()
	}

	extraRows := make([][]scm.Scmer, 0, 2000)
	for i := 0; i < 2000; i++ {
		extraRows = append(extraRows, []scm.Scmer{
			scm.NewInt(int64(20001 + i)),
			scm.NewString(fmt.Sprintf("%032x", 20001+i)),
		})
	}
	tbl.Insert([]string{"id", "payload"}, extraRows, nil, scm.NewNil(), false, nil)
	<-done

	total := uint32(0)
	for _, s := range tbl.ActiveShards() {
		total += s.Count()
	}
	if got, want := total, uint32(len(initialRows)+len(extraRows)); got != want {
		t.Fatalf("manual repartition count = %d, want %d", got, want)
	}
}

func TestManualRepartitionInsertDeleteUsesTranslationMap(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-manual-repartition-delete-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tmanualrepartitiondelete")

	CreateDatabase("tmanualrepartitiondelete", false)
	tbl, _ := CreateTable(nil, "tmanualrepartitiondelete", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)

	initialRows := make([][]scm.Scmer, 0, 20000)
	for i := 0; i < 20000; i++ {
		initialRows = append(initialRows, []scm.Scmer{
			scm.NewInt(int64(i + 1)),
			scm.NewString(fmt.Sprintf("%032x", i+1)),
		})
	}
	tbl.Insert([]string{"id", "payload"}, initialRows, nil, scm.NewNil(), false, nil)

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}

	done := make(chan struct{})
	go func() {
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
		close(done)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for !tbl.repartitionDualWriteActive.Load() {
		if time.Now().After(deadline) {
			t.Fatal("manual repartition never enabled dual-write")
		}
		runtime.Gosched()
	}

	oldShard := tbl.Shards[len(tbl.Shards)-1]
	oldShard.mu.RLock()
	oldRecid := oldShard.main_count + uint32(len(oldShard.deltaRows()))
	oldShard.mu.RUnlock()

	oldShard.Insert([]string{"id", "payload"}, [][]scm.Scmer{{
		scm.NewInt(30001),
		scm.NewString("transient"),
	}}, false, nil, nil, false, nil, nil)
	oldShard.UpdateFunction(oldRecid, false, false, nil, nil)()

	<-done

	total := uint32(0)
	for _, s := range tbl.ActiveShards() {
		total += s.Count()
	}
	if got, want := total, uint32(len(initialRows)); got != want {
		t.Fatalf("manual repartition count after insert+delete = %d, want %d", got, want)
	}
}

func TestDatabaseRebuildDoesNotForceFreeTableIntoSingleShardPartition(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-db-rebuild-free-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildfree")

	CreateDatabase("trebuildfree", false)
	db := GetDatabase("trebuildfree")
	if db == nil {
		t.Fatal("database not found")
	}

	tbl, _ := CreateTable(nil, "trebuildfree", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "grp", "INT", nil, nil)
	tbl.Insert([]string{"id", "grp"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(1)},
		{scm.NewInt(2), scm.NewInt(2)},
		{scm.NewInt(3), scm.NewInt(3)},
	}, nil, scm.NewNil(), false, nil)

	result := db.rebuild(true, true, false)
	if len(result.errors) > 0 {
		t.Fatalf("rebuild errors: %v", result.errors)
	}
	if tbl.ShardMode != ShardModeFree {
		t.Fatalf("small free table was repartitioned unexpectedly: mode=%v", tbl.ShardMode)
	}
	if tbl.PShards != nil {
		t.Fatal("small free table should not have partition shards after rebuild")
	}
	if len(tbl.Shards) != 1 {
		t.Fatalf("small free table should still have one free shard, got %d", len(tbl.Shards))
	}
	if got := tbl.Shards[0].Count(); got != 3 {
		t.Fatalf("rebuilt free shard count = %d, want 3", got)
	}
}

func TestRepartitionExistingLayoutReleasesMaintenance(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trepartitionagain", 128)
	if !tbl.beginManualRepartition() {
		t.Fatal("initial free topology did not accept repartition")
	}
	tbl.repartition([]shardDimension{{Column: "id", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(64)}}})
	tbl.maintenanceMu.Lock()
	// This is the legitimate rebuild-to-repartition handoff: PShards is the
	// current layout, rather than evidence of a concurrent repartition.
	tbl.mu.Lock()
	tbl.maintenanceKind = 2
	tbl.mu.Unlock()
	tbl.repartition([]shardDimension{{Column: "id", NumPartitions: 3, Pivots: []scm.Scmer{scm.NewInt(43), scm.NewInt(86)}}})
	if got := len(tbl.activeTopology().shards); got != 3 {
		// The broken early-return path transferred maintenance to nobody.
		tbl.mu.Lock()
		tbl.maintenanceKind = 0
		tbl.mu.Unlock()
		tbl.maintenanceMu.Unlock()
		t.Fatalf("second repartition retained %d shards, want 3", got)
	}
	tbl.maintenanceMu.Lock()
	tbl.maintenanceMu.Unlock()
	if got := tbl.Count(); got != 128 {
		t.Fatalf("second repartition row count = %d, want 128", got)
	}
	ddl := NewTxContext(TxACID)
	defer ddl.Rollback()
	ddl.recordSchema(tbl, false, nil)
}

func TestPartitionTableEmptySpecKeepsFreeShardMode(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-empty-partition-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("temptypartition")

	CreateDatabase("temptypartition", false)
	tbl, _ := CreateTable(nil, "temptypartition", "items", Sloppy, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}, {scm.NewInt(2)}}, nil, scm.NewNil(), false, nil)
	origUUID := tbl.Shards[0].uuid

	res := callBuiltin(t, "partitiontable",
		NewTableScmer(tbl),
		scm.NewSlice(nil),
	)
	if scm.ToBool(res) {
		t.Fatal("empty partition spec should not claim a repartition")
	}
	if tbl.ShardMode != ShardModeFree {
		t.Fatalf("empty partition spec changed shard mode to %v", tbl.ShardMode)
	}
	if tbl.PShards != nil {
		t.Fatal("empty partition spec must not create partition shards")
	}
	if len(tbl.Shards) != 1 {
		t.Fatalf("empty partition spec changed free shard count to %d", len(tbl.Shards))
	}
	if tbl.Shards[0].uuid != origUUID {
		t.Fatal("empty partition spec unexpectedly rebuilt the free shard")
	}
	if got := tbl.Shards[0].Count(); got != 2 {
		t.Fatalf("free shard count = %d, want 2", got)
	}
}

func TestPartitionTableNestedAssocAppliesRealPartitioning(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-nested-partition-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tnestedpartition")

	CreateDatabase("tnestedpartition", false)
	tbl, _ := CreateTable(nil, "tnestedpartition", "items", Sloppy, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{
		{scm.NewInt(1)},
		{scm.NewInt(2)},
		{scm.NewInt(3)},
		{scm.NewInt(4)},
	}, nil, scm.NewNil(), false, nil)

	res := callBuiltin(t, "partitiontable",
		NewTableScmer(tbl),
		scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{
				scm.NewString("id"),
				scm.NewSlice([]scm.Scmer{scm.NewInt(2)}),
			}),
		}),
	)
	if !scm.ToBool(res) {
		t.Fatal("nested assoc partition spec should trigger repartition")
	}
	if tbl.ShardMode != ShardModePartition {
		t.Fatalf("nested assoc partition spec did not switch shard mode: %v", tbl.ShardMode)
	}
	if len(tbl.PDimensions) != 1 || tbl.PDimensions[0].Column != "id" {
		t.Fatalf("unexpected partition schema: %+v", tbl.PDimensions)
	}
	if len(tbl.PShards) != 2 {
		t.Fatalf("expected 2 partition shards, got %d", len(tbl.PShards))
	}
	total := uint32(0)
	for _, s := range tbl.PShards {
		total += s.Count()
	}
	if total != 4 {
		t.Fatalf("partitioned row count = %d, want 4", total)
	}
}

func TestPartitionTableSinglePartitionSpecIsNoop(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-single-partition-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tsinglepartition")

	CreateDatabase("tsinglepartition", false)
	tbl, _ := CreateTable(nil, "tsinglepartition", "items", Sloppy, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}, {scm.NewInt(2)}}, nil, scm.NewNil(), false, nil)
	origUUID := tbl.Shards[0].uuid

	res := callBuiltin(t, "partitiontable",
		NewTableScmer(tbl),
		scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{
				scm.NewString("id"),
				scm.NewSlice(nil),
			}),
		}),
	)
	if scm.ToBool(res) {
		t.Fatal("single-partition spec should not trigger repartition")
	}
	if tbl.ShardMode != ShardModeFree {
		t.Fatalf("single-partition spec changed shard mode to %v", tbl.ShardMode)
	}
	if tbl.PShards != nil {
		t.Fatal("single-partition spec must not create partition shards")
	}
	if tbl.Shards[0].uuid != origUUID {
		t.Fatal("single-partition spec unexpectedly rebuilt the shard")
	}
}

func TestDatabaseRebuildWaitsForTableDDL(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-db-rebuild-ddl-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildddl")

	CreateDatabase("trebuildddl", false)
	db := GetDatabase("trebuildddl")
	if db == nil {
		t.Fatal("database not found")
	}

	tbl, _ := CreateTable(nil, "trebuildddl", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)

	tbl.ddlMu.Lock()
	done := make(chan rebuildDatabaseResult, 1)
	go func() {
		done <- db.rebuild(true, false, false)
	}()

	select {
	case <-done:
		t.Fatal("global rebuild ignored the table-local DDL lock")
	case <-time.After(150 * time.Millisecond):
	}

	tbl.ddlMu.Unlock()
	result := <-done
	if len(result.errors) > 0 {
		t.Fatalf("rebuild errors: %v", result.errors)
	}
}

func TestCreateColumnWaitsForTableRebuildLock(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-create-column-ddl-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tcreatecolumnddl")

	CreateDatabase("tcreatecolumnddl", false)
	tbl, _ := CreateTable(nil, "tcreatecolumnddl", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)

	tbl.ddlMu.RLock()
	done := make(chan bool, 1)
	go func() {
		done <- tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)
	}()

	select {
	case <-done:
		t.Fatal("CreateColumn bypassed the table-local rebuild/read lock")
	case <-time.After(150 * time.Millisecond):
	}

	tbl.ddlMu.RUnlock()
	if ok := <-done; !ok {
		t.Fatal("CreateColumn failed after rebuild/read lock was released")
	}
}

func TestShardRebuildPreservesComputeProxyColumns(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-rebuild-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildproxy")

	CreateDatabase("trebuildproxy", false)
	tbl, _ := CreateTable(nil, "trebuildproxy", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{
		{scm.NewInt(1)},
		{scm.NewInt(2)},
	}, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	shard.mu.Lock()
	proxy := &StorageComputeProxy{
		delta:     make(map[uint32]scm.Scmer),
		shard:     shard,
		colName:   "running",
		count:     shard.main_count,
		isOrdered: true,
	}
	proxy.delta[0] = scm.NewInt(100)
	proxy.validMask.Set(0, true)
	shard.columns["running"] = proxy
	shard.mu.Unlock()

	rebuilt := shard.rebuild(true)
	rebuilt.mu.RLock()
	rebuiltCol := rebuilt.columns["running"]
	rebuilt.mu.RUnlock()

	rebuiltProxy, ok := rebuiltCol.(*StorageComputeProxy)
	if !ok {
		t.Fatalf("rebuild materialized compute proxy into %T", rebuiltCol)
	}
	if !rebuiltProxy.isOrdered {
		t.Fatal("rebuild lost ordered-compute proxy flag")
	}
	if !rebuiltProxy.validMask.Get(0) {
		t.Fatal("rebuild lost cached valid row in compute proxy")
	}
	rebuiltProxy.mu.RLock()
	got := rebuiltProxy.delta[0]
	rebuiltProxy.mu.RUnlock()
	if got.Int() != 100 {
		t.Fatalf("rebuilt proxy cached value = %v, want 100", got)
	}
	if rebuiltProxy.validMask.Get(1) {
		t.Fatal("rebuild should keep invalid rows lazy instead of materializing them")
	}
}

func TestEnsureColumnLoadedRestoresComputeProxyRuntimeBindings(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-load-proxy-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tloadproxy")

	CreateDatabase("tloadproxy", false)
	tbl, _ := CreateTable(nil, "tloadproxy", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{
		{scm.NewInt(1)},
		{scm.NewInt(2)},
	}, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	shard.mu.Lock()
	proxy := &StorageComputeProxy{
		delta:     make(map[uint32]scm.Scmer),
		shard:     shard,
		colName:   "running",
		count:     shard.main_count,
		isOrdered: true,
	}
	proxy.delta[0] = scm.NewInt(123)
	proxy.validMask.Set(0, true)
	shard.columns["running"] = proxy
	shard.mu.Unlock()

	f := tbl.schema.persistence.WriteColumn(shard.uuid.String(), "running")
	proxy.Serialize(f)
	f.Close()

	shard.mu.Lock()
	shard.columns["running"] = nil
	shard.mu.Unlock()

	loadedCol := shard.ensureColumnLoaded("running", false, nil)
	loadedProxy, ok := loadedCol.(*StorageComputeProxy)
	if !ok {
		t.Fatalf("loaded column is %T, want *StorageComputeProxy", loadedCol)
	}
	if loadedProxy.shard != shard {
		t.Fatal("ensureColumnLoaded did not restore proxy shard binding")
	}
	if loadedProxy.colName != "running" {
		t.Fatalf("ensureColumnLoaded restored proxy colName=%q, want %q", loadedProxy.colName, "running")
	}
	if !loadedProxy.isOrdered {
		t.Fatal("ensureColumnLoaded lost ordered-proxy flag")
	}
	if got := loadedProxy.GetValue(0).Int(); got != 123 {
		t.Fatalf("loaded proxy cached value = %d, want 123", got)
	}
}

func TestEnsureColumnLoadedRehydratesOrderedProxyFromSchemaPlaceholder(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-load-orc-placeholder-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tloadorcplaceholder")

	CreateDatabase("tloadorcplaceholder", false)
	tbl, _ := CreateTable(nil, "tloadorcplaceholder", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "day", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id", "day"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
	}, nil, scm.NewNil(), false, nil)

	tbl.ddlMu.Lock()
	tbl.computeOrderedColumnDDLLocked(
		nil,
		"running",
		[]string{"day"},
		[]bool{false},
		0,
		nil,
		scm.NewNil(),
		[]string{"id"},
		scm.NewNil(),
		scm.NewNil(),
	)
	tbl.ddlMu.Unlock()

	shard := tbl.Shards[0]
	shard.mu.Lock()
	shard.columns["running"] = new(StorageSparse)
	shard.mu.Unlock()

	f := tbl.schema.persistence.WriteColumn(shard.uuid.String(), "running")
	(&StorageSparse{}).Serialize(f)
	f.Close()

	shard.mu.Lock()
	shard.columns["running"] = nil
	shard.mu.Unlock()

	loadedCol := shard.ensureColumnLoaded("running", false, nil)
	loadedProxy, ok := loadedCol.(*StorageComputeProxy)
	if !ok {
		t.Fatalf("loaded column is %T, want *StorageComputeProxy", loadedCol)
	}
	if loadedProxy.shard != shard {
		t.Fatal("ensureColumnLoaded did not restore placeholder proxy shard binding")
	}
	if loadedProxy.colName != "running" {
		t.Fatalf("ensureColumnLoaded restored placeholder proxy colName=%q, want %q", loadedProxy.colName, "running")
	}
	if !loadedProxy.isOrdered {
		t.Fatal("ensureColumnLoaded lost ordered-proxy contract for placeholder-backed ORC column")
	}
	if loadedProxy.validMask.Count() != 0 {
		t.Fatal("placeholder-backed ORC proxy must stay invalid until foreground recompute")
	}
}

func TestEphemeralQueryShardLoadIgnoresPersistedHelperContents(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-ephemeral-helper-load-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tephemeralhelper")

	CreateDatabase("tephemeralhelper", false)
	tbl, _ := CreateTable(nil, "tephemeralhelper", ".helper", Cache, false)
	tbl.CreateColumn(nil, "grp", "TEXT", nil, nil)
	tbl.CreateColumn(nil, "sumv", "INT", nil, nil)

	orig := tbl.Shards[0]
	grp := &StorageSCMER{values: []scm.Scmer{scm.NewString("A"), scm.NewString("B")}}
	f := tbl.schema.persistence.WriteColumn(orig.uuid.String(), "grp")
	grp.Serialize(f)
	f.Close()

	proxy := &StorageComputeProxy{
		delta:    map[uint32]scm.Scmer{0: scm.NewInt(100), 1: scm.NewInt(200)},
		count:    2,
		computor: scm.NewSymbol("+"),
	}
	proxy.validMask.Set(0, true)
	proxy.validMask.Set(1, true)
	f = tbl.schema.persistence.WriteColumn(orig.uuid.String(), "sumv")
	proxy.Serialize(f)
	f.Close()

	reloaded := &storageShard{
		t:            tbl,
		uuid:         orig.uuid,
		columns:      make(map[string]ColumnStorage),
		deltaColumns: make(map[string]int),
	}
	reloaded.load()

	if reloaded.main_count != 0 {
		t.Fatalf("ephemeral helper load restored main_count=%d, want 0", reloaded.main_count)
	}
	if reloaded.columns["grp"] != nil {
		t.Fatalf("ephemeral helper grp column should stay unloaded on reload, got %T", reloaded.columns["grp"])
	}
	if reloaded.columns["sumv"] != nil {
		t.Fatalf("ephemeral helper compute column should stay unloaded on reload, got %T", reloaded.columns["sumv"])
	}
	if _, ok := reloaded.ensureColumnLoaded("grp", false, nil).(*StorageSparse); !ok {
		t.Fatalf("ephemeral helper grp lazy load returned %T, want *StorageSparse", reloaded.columns["grp"])
	}
	if _, ok := reloaded.ensureColumnLoaded("sumv", false, nil).(*StorageSparse); !ok {
		t.Fatalf("ephemeral helper compute lazy load returned %T, want *StorageSparse", reloaded.columns["sumv"])
	}
	if got := reloaded.Count(); got != 0 {
		t.Fatalf("ephemeral helper row count = %d, want 0", got)
	}
}

func TestEmptyWALReplayKeepsPersistedColumnsLazy(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-empty-wal-lazy-load-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("temptywallazy")

	CreateDatabase("temptywallazy", false)
	tbl, _ := CreateTable(nil, "temptywallazy", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)

	orig := tbl.Shards[0]
	column := &StorageConst{count: 2, value: scm.NewInt(1)}
	f := tbl.schema.persistence.WriteColumn(orig.uuid.String(), "id")
	column.Serialize(f)
	f.Close()
	if orig.logfile != nil {
		orig.logfile.Close()
	}

	reloaded := &storageShard{
		t:            tbl,
		uuid:         orig.uuid,
		columns:      make(map[string]ColumnStorage),
		deltaColumns: make(map[string]int),
	}
	reloaded.load()
	defer reloaded.logfile.Close()

	if reloaded.main_count != 0 {
		t.Fatalf("empty WAL replay eagerly restored main_count=%d, want lazy zero", reloaded.main_count)
	}
	if reloaded.columns["id"] != nil {
		t.Fatalf("empty WAL replay eagerly loaded id as %T", reloaded.columns["id"])
	}
}

func TestCreateColumnBuiltinUpgradesExistingColumnToORC(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-createcolumn-orc-upgrade-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tcreatecolumnorc")

	CreateDatabase("tcreatecolumnorc", false)
	tbl, _ := CreateTable(nil, "tcreatecolumnorc", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "day", "INT", nil, nil)
	tbl.CreateColumn(nil, "amount", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id", "day", "amount"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10), scm.NewInt(100)},
		{scm.NewInt(2), scm.NewInt(20), scm.NewInt(200)},
	}, nil, scm.NewNil(), false, nil)

	mapReduceFn := scm.Eval(scm.Read("test", "(lambda (acc $set v) (begin (define new_acc (+ acc v)) ($set new_acc) new_acc))", true), &scm.Globalenv)
	options := scm.NewSlice([]scm.Scmer{
		scm.NewString("sortcols"), scm.NewSlice([]scm.Scmer{scm.NewString("day")}),
		scm.NewString("sortdirs"), scm.NewSlice([]scm.Scmer{scm.NewBool(false)}),
		scm.NewString("partitioncount"), scm.NewInt(0),
		scm.NewString("mapcols"), scm.NewSlice([]scm.Scmer{scm.NewString("amount")}),
		scm.NewString("mapreducefn"), mapReduceFn,
		scm.NewString("reduceinit"), scm.NewInt(0),
	})
	createcolumn := scm.Globalenv.Vars[scm.Symbol("createcolumn")]
	result := scm.Apply(
		createcolumn,
		NewTableScmer(tbl),
		scm.NewString("running"),
		scm.NewString("INT"),
		scm.NewSlice(nil),
		options,
	)
	if !result.Bool() {
		t.Fatal("createcolumn should report success when upgrading an existing column to ORC")
	}

	shard := tbl.Shards[0]
	shard.mu.RLock()
	col := shard.columns["running"]
	shard.mu.RUnlock()
	proxy, ok := col.(*StorageComputeProxy)
	if !ok {
		t.Fatalf("running column is %T, want *StorageComputeProxy", col)
	}
	if !proxy.isOrdered {
		t.Fatal("createcolumn upgrade did not mark proxy as ordered")
	}
	if got := proxy.GetValue(0).Int(); got != 100 {
		t.Fatalf("running[0] = %d, want 100", got)
	}
	if got := proxy.GetValue(1).Int(); got != 300 {
		t.Fatalf("running[1] = %d, want 300", got)
	}
	if got := shard.getDelta(0, "running").Int(); got != 100 {
		t.Fatalf("delta running[0] = %d, want 100", got)
	}
	if got := shard.getDelta(1, "running").Int(); got != 300 {
		t.Fatalf("delta running[1] = %d, want 300", got)
	}
}

func TestMutationScanRepairsInvalidOrderedComputeColumnBeforeTakingShardLock(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-scan-orc-repair-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tscanorcrepair")

	CreateDatabase("tscanorcrepair", false)
	tbl, _ := CreateTable(nil, "tscanorcrepair", "items", Memory, false)
	tbl.CreateColumn(nil, "day", "INT", nil, nil)
	tbl.CreateColumn(nil, "amount", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"day", "amount"}, [][]scm.Scmer{
		{scm.NewInt(10), scm.NewInt(100)},
		{scm.NewInt(20), scm.NewInt(200)},
	}, nil, scm.NewNil(), false, nil)

	mapReduceFn := scm.Eval(scm.Read("test", "(lambda (acc $set v) (begin (define new_acc (+ acc v)) ($set new_acc) new_acc))", true), &scm.Globalenv)
	options := scm.NewSlice([]scm.Scmer{
		scm.NewString("sortcols"), scm.NewSlice([]scm.Scmer{scm.NewString("day")}),
		scm.NewString("sortdirs"), scm.NewSlice([]scm.Scmer{scm.NewBool(false)}),
		scm.NewString("partitioncount"), scm.NewInt(0),
		scm.NewString("mapcols"), scm.NewSlice([]scm.Scmer{scm.NewString("amount")}),
		scm.NewString("mapreducefn"), mapReduceFn,
		scm.NewString("reduceinit"), scm.NewInt(0),
	})
	createcolumn := scm.Globalenv.Vars[scm.Symbol("createcolumn")]
	if !scm.Apply(
		createcolumn,
		NewTableScmer(tbl),
		scm.NewString("running"),
		scm.NewString("INT"),
		scm.NewSlice(nil),
		options,
	).Bool() {
		t.Fatal("createcolumn should upgrade running to an ordered compute column")
	}

	shard := tbl.Shards[0]
	shard.mu.RLock()
	proxy := shard.columns["running"].(*StorageComputeProxy)
	shard.mu.RUnlock()
	if got := proxy.GetValue(1).Int(); got != 300 {
		t.Fatalf("initial running value = %d, want 300", got)
	}
	proxy.validMask.Set(0, false)
	proxy.validMask.Set(1, false)

	done := make(chan []int64, 1)
	go func() {
		values := make([]int64, 0, 2)
		tbl.scan(
			nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
			[]string{},
			trueCondition(),
			[]string{"$update", "running"},
			scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				values = append(values, args[2].Int())
				return args[0]
			}),
			scm.NewNil(),
			scm.NewNil(),
			false,
		)
		done <- values
	}()

	select {
	case values := <-done:
		if len(values) != 2 || values[0] != 100 || values[1] != 300 {
			t.Fatalf("scan returned ordered values %v, want [100 300]", values)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mutation scan deadlocked while repairing an ordered compute column under the shard lock")
	}
}

func TestShardRebuildWaitsForOrderedProxySnapshot(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-rebuild-orc-snapshot-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("trebuildorc")

	CreateDatabase("trebuildorc", false)
	tbl, _ := CreateTable(nil, "trebuildorc", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id"}, [][]scm.Scmer{
		{scm.NewInt(1)},
		{scm.NewInt(2)},
	}, nil, scm.NewNil(), false, nil)

	shard := tbl.Shards[0]
	shard.mu.Lock()
	proxy := &StorageComputeProxy{
		delta:     make(map[uint32]scm.Scmer),
		shard:     shard,
		colName:   "running",
		count:     shard.main_count,
		isOrdered: true,
	}
	shard.columns["running"] = proxy
	shard.mu.Unlock()

	tbl.orcMu.Lock()
	done := make(chan *storageShard, 1)
	go func() {
		done <- shard.rebuild(true)
	}()

	select {
	case <-done:
		t.Fatal("rebuild cloned ordered proxy before ORC snapshot was released")
	case <-time.After(50 * time.Millisecond):
	}

	proxy.mu.Lock()
	proxy.delta[0] = scm.NewInt(100)
	proxy.delta[1] = scm.NewInt(300)
	proxy.validMask.Set(0, true)
	proxy.validMask.Set(1, true)
	proxy.mu.Unlock()
	tbl.orcMu.Unlock()

	rebuilt := <-done
	rebuilt.mu.RLock()
	rebuiltCol := rebuilt.columns["running"]
	rebuilt.mu.RUnlock()
	rebuiltProxy, ok := rebuiltCol.(*StorageComputeProxy)
	if !ok {
		t.Fatalf("rebuilt column is %T, want *StorageComputeProxy", rebuiltCol)
	}
	if !rebuiltProxy.validMask.Get(0) || !rebuiltProxy.validMask.Get(1) {
		t.Fatal("rebuild did not snapshot ordered proxy values published before orcMu release")
	}
	if got := rebuiltProxy.delta[0].Int(); got != 100 {
		t.Fatalf("rebuilt ordered proxy value[0] = %d, want 100", got)
	}
	if got := rebuiltProxy.delta[1].Int(); got != 300 {
		t.Fatalf("rebuilt ordered proxy value[1] = %d, want 300", got)
	}
}

func TestAppendComputeProxyRowsSkipsUncachedDeltaRecids(t *testing.T) {
	proxy := &StorageComputeProxy{
		delta: make(map[uint32]scm.Scmer),
		count: 2,
		main: &StorageSCMER{
			values: []scm.Scmer{scm.NewString("a"), scm.NewString("b")},
		},
	}
	proxy.validMask.Set(0, true)
	proxy.validMask.Set(1, true)

	newProxy := &StorageComputeProxy{delta: make(map[uint32]scm.Scmer), count: 3}
	newIdx := appendComputeProxyRows(newProxy, proxy, []uint32{0, 1, 2}, 0)
	if newIdx != 3 {
		t.Fatalf("appendComputeProxyRows returned %d, want 3", newIdx)
	}
	if !newProxy.validMask.Get(0) || !newProxy.validMask.Get(1) {
		t.Fatal("valid main rows were not ported")
	}
	if newProxy.validMask.Get(2) {
		t.Fatal("uncached forwarded delta row must stay invalid after port")
	}
	if !scm.Equal(newProxy.delta[0], scm.NewString("a")) {
		t.Fatalf("row 0 = %v, want %v", newProxy.delta[0], scm.NewString("a"))
	}
	if !scm.Equal(newProxy.delta[1], scm.NewString("b")) {
		t.Fatalf("row 1 = %v, want %v", newProxy.delta[1], scm.NewString("b"))
	}
}

func TestComputeProxyGetValueUsesDeltaBeyondMainCount(t *testing.T) {
	proxy := &StorageComputeProxy{
		delta:      map[uint32]scm.Scmer{2: scm.NewString("delta")},
		count:      2,
		compressed: true,
		main: &StorageSCMER{
			values: []scm.Scmer{scm.NewString("a"), scm.NewString("b")},
		},
	}
	if !scm.Equal(proxy.GetValue(2), scm.NewString("delta")) {
		t.Fatalf("proxy.GetValue(2) = %v, want %v", proxy.GetValue(2), scm.NewString("delta"))
	}
}

func TestInvalidateORCHitsShadowRebuildShards(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-orc-shadow-invalidate-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("torcshadow")

	CreateDatabase("torcshadow", false)
	tbl, _ := CreateTable(nil, "torcshadow", "items", Safe, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "day", "INT", nil, nil)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	tbl.Insert([]string{"id", "day"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
	}, nil, scm.NewNil(), false, nil)
	for i := range tbl.Columns {
		if tbl.Columns[i].Name == "running" {
			tbl.Columns[i].OrcSortCols = []string{"day"}
			tbl.Columns[i].OrcSortDirs = []bool{false}
			break
		}
	}

	makeDayCol := func(vals ...int64) *StorageSCMER {
		col := new(StorageSCMER)
		col.init(uint32(len(vals)))
		for i, v := range vals {
			col.build(uint32(i), scm.NewInt(v))
		}
		col.finish()
		return col
	}
	makeProxy := func(sh *storageShard) *StorageComputeProxy {
		proxy := &StorageComputeProxy{
			delta:     make(map[uint32]scm.Scmer),
			shard:     sh,
			colName:   "running",
			count:     2,
			isOrdered: true,
		}
		proxy.delta[0] = scm.NewInt(100)
		proxy.delta[1] = scm.NewInt(300)
		proxy.validMask.Set(0, true)
		proxy.validMask.Set(1, true)
		return proxy
	}

	base := tbl.Shards[0]
	base.mu.Lock()
	base.main_count = 2
	base.columns["day"] = makeDayCol(10, 20)
	base.columns["running"] = makeProxy(base)
	base.mu.Unlock()

	shadow := NewShard(tbl)
	shadow.mu.Lock()
	shadow.main_count = 2
	shadow.columns["day"] = makeDayCol(10, 20)
	shadow.columns["running"] = makeProxy(shadow)
	shadow.mu.Unlock()
	base.storeNext(shadow)

	tbl.invalidateORCFromSortKey("running", []scm.Scmer{scm.NewInt(5)})

	base.mu.RLock()
	baseProxy := base.columns["running"].(*StorageComputeProxy)
	base.mu.RUnlock()
	shadow.mu.RLock()
	shadowProxy := shadow.columns["running"].(*StorageComputeProxy)
	shadow.mu.RUnlock()

	if baseProxy.validMask.Get(0) || baseProxy.validMask.Get(1) {
		t.Fatal("active shard ORC proxy stayed valid after invalidateORC")
	}
	if shadowProxy.validMask.Get(0) || shadowProxy.validMask.Get(1) {
		t.Fatal("shadow rebuild shard ORC proxy stayed valid after invalidateORC")
	}
}

func TestRepartitionBuildFailureDoesNotPublishPartialGeneration(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "trepartitionbuildfailure", 128)
	failing := &failColumnWritePersistence{PersistenceEngine: persistence}
	failing.failNext.Store(true)
	tbl.schema.persistence = failing

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	var repartitionPanic any
	func() {
		defer func() { repartitionPanic = recover() }()
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
	}()
	if !strings.Contains(fmt.Sprint(repartitionPanic), "injected repartition column write failure") {
		t.Fatalf("repartition panic %q does not report the build failure", repartitionPanic)
	}

	if topology := tbl.activeTopology(); topology.mode != ShardModeFree {
		t.Fatalf("failed repartition published mode %v with %d shards; old free generation must remain authoritative", topology.mode, len(topology.shards))
	}
}

func TestRepartitionInheritsWeightedIndexesFromEverySource(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trepartitionfavoriteindexes", 128)
	first := tbl.ActiveShards()[0]
	makeIndex := func(shard *storageShard, column string, weight float64) *StorageIndex {
		index := &StorageIndex{t: shard, Cols: []string{column}, ColOrderMeta: []string{"bin:asc"}, Native: true}
		index.storeSavings(weight)
		return index
	}
	first.mu.Lock()
	first.Indexes = []*StorageIndex{makeIndex(first, "id", 20)}
	first.mu.Unlock()
	second := NewShard(tbl)
	second.Indexes = []*StorageIndex{makeIndex(second, "id", 30), makeIndex(second, "payload", 10)}
	tbl.mu.Lock()
	tbl.Shards = append(tbl.Shards, second)
	tbl.publishTopologyLocked()
	tbl.mu.Unlock()
	snapshot := snapshotRepartitionIndexes(tbl.ActiveShards())
	if len(snapshot) != 2 {
		t.Fatalf("union has %d definitions instead of 2", len(snapshot))
	}
	for _, index := range snapshot {
		if index.t != nil || index.Native || (index.baseState != nil && index.baseState.active) {
			t.Fatal("definition snapshot retained source runtime state")
		}
		if index.Cols[0] == "id" && index.loadSavings() != 45 {
			t.Fatalf("combined usage=%g, want one decay of50→45", index.loadSavings())
		}
	}
	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition not claimed")
	}
	tbl.repartition([]shardDimension{{Column: "id", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(64)}}})
	for _, shard := range tbl.ActiveShards() {
		release := shard.GetRead(nil, false)
		func() {
			defer release.Release()
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			if len(shard.Indexes) != 2 {
				t.Fatalf("target inherited %d definitions", len(shard.Indexes))
			}
			for _, index := range shard.Indexes {
				if index.t != shard || index.Native || index.baseState == nil || !index.baseState.active {
					t.Fatal("target index not independently active/non-Native")
				}
				if index.Cols[0] == "id" && index.loadSavings() != 45 {
					t.Fatalf("target usage decayed twice: %g", index.loadSavings())
				}
			}
		}()
	}
}

func TestRepartitionIndexDefinitionsBoundedAndRecounted(t *testing.T) {
	var shards []*storageShard
	for source := 0; source < 32; source++ {
		shard := &storageShard{t: &table{}}
		shard.setState(SHARED)
		for column := 0; column < 6; column++ {
			name, weight := "hot", 10.0
			if column > 0 {
				name, weight = fmt.Sprintf("cold-%d-%d", source, column), 1
			}
			index := &StorageIndex{t: shard, Cols: []string{name}, ColOrderMeta: []string{"bin:asc"}}
			index.storeSavings(weight)
			shard.Indexes = append(shard.Indexes, index)
		}
		shards = append(shards, shard)
	}
	definitions := snapshotRepartitionIndexes(shards)
	if len(definitions) != 64 {
		t.Fatalf("retained %d definitions from161 layouts, want bounded64", len(definitions))
	}
	foundHot := false
	for _, index := range definitions {
		if index.Cols[0] == "hot" {
			foundHot = true
			if index.loadSavings() != 288 {
				t.Fatalf("hot layout usage=%g, want exact32×10×.9=288", index.loadSavings())
			}
		} else if index.loadSavings() != 0.9 {
			t.Fatalf("cold layout retained replacement estimate %g instead of exact.9", index.loadSavings())
		}
	}
	if !foundHot {
		t.Fatal("bounded selection lost a layout popular across all32sources")
	}
}

func TestRepartitionIndexWarmBudgetAndThreshold(t *testing.T) {
	for _, test := range []struct {
		name    string
		weights []float64
		want    int
	}{
		{"budget", []float64{10, 10, 10, 10, 10, 10, 10, 10, 10, 10}, 8},
		{"threshold", []float64{2, 1.99, .5}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			shard := &storageShard{t: &table{}, main_count: 4, columns: map[string]ColumnStorage{}}
			shard.setState(SHARED)
			var definitions []*StorageIndex
			for i, weight := range test.weights {
				name := fmt.Sprintf("col%d", i)
				shard.columns[name] = &StorageSCMER{values: []scm.Scmer{scm.NewInt(3), scm.NewInt(1), scm.NewInt(2), scm.NewInt(0)}}
				index := &StorageIndex{Cols: []string{name}, ColOrderMeta: []string{"bin:asc"}}
				index.storeSavings(weight)
				definitions = append(definitions, index)
			}
			rebuildRepartitionIndexes(definitions, shard)
			release := shard.GetRead(nil, false)
			defer release.Release()
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			warmed := 0
			for _, index := range shard.Indexes {
				if index.Native {
					t.Fatal("warm permutation incorrectly claimed physical ordering")
				}
				if index.baseState != nil && index.baseState.active {
					warmed++
				}
			}
			if warmed != test.want {
				t.Fatalf("warmed %d layouts, want%d", warmed, test.want)
			}
		})
	}
}

func TestRebuildIndexPrefixDoesNotMergeDifferentMappers(t *testing.T) {
	mapperA := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return a[0] })
	mapperB := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewInt(a[0].Int() + 1) })
	for _, pair := range [][2]*StorageIndex{
		{{Cols: []string{"computed"}, ColMapFn: []scm.Scmer{mapperA}, ColMapCols: [][]string{{"id"}}, ColOrderMeta: []string{"bin:asc"}},
			{Cols: []string{"computed", "id"}, ColMapFn: []scm.Scmer{mapperB}, ColMapCols: [][]string{{"id"}}, ColOrderMeta: []string{"bin:asc", "bin:asc"}}},
		{{Cols: []string{"computed"}, ColMapFn: []scm.Scmer{mapperA}, ColMapCols: [][]string{{"id"}}, ColOrderMeta: []string{"bin:asc"}},
			{Cols: []string{"computed", "id"}, ColMapFn: []scm.Scmer{mapperA}, ColMapCols: [][]string{{"other"}}, ColOrderMeta: []string{"bin:asc", "bin:asc"}}},
	} {
		shard := &storageShard{t: &table{}}
		rebuildIndexes([]*StorageIndex{pair[0], pair[1]}, shard, false)
		if len(shard.Indexes) != 2 {
			t.Fatal("prefix dedup collapsed differing mapper semantics")
		}
	}
}

type failingInheritedIndexAnalyzer struct{ IndexAnalyzer }

func (*failingInheritedIndexAnalyzer) Deploy(IndexDeployContext, bool) IndexHook {
	panic("injected inherited index build failure")
}

func TestRepartitionInheritedIndexFailureKeepsOldGeneration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trepartitionindexfailure", 128)
	old := tbl.activeTopology()
	source := old.shards[0]
	source.mu.Lock()
	index := &StorageIndex{t: source, Cols: []string{"payload"}, ColMatchers: []IndexAnalyzer{&failingInheritedIndexAnalyzer{LikeMatcher}}, ColOrderMeta: []string{""}}
	index.storeSavings(10)
	source.Indexes = []*StorageIndex{index}
	source.mu.Unlock()
	beforeLedger := GlobalCache.Stat().CountByType[TypeIndex]
	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition not claimed")
	}
	var caught any
	func() {
		defer func() { caught = recover() }()
		tbl.repartition([]shardDimension{{Column: "id", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(64)}}})
	}()
	if !strings.Contains(fmt.Sprint(caught), "injected inherited index build failure") {
		t.Fatalf("unexpected failure: %v", caught)
	}
	if tbl.activeTopology() != old || tbl.repartitionDualWriteActive.Load() {
		t.Fatal("failed inherited build published staging topology")
	}
	if tbl.Count() != 128 {
		t.Fatalf("failed inherited build lost rows: %d", tbl.Count())
	}
	if after := GlobalCache.Stat().CountByType[TypeIndex]; after != beforeLedger {
		t.Fatalf("failed inherited build retained index registration: before=%d after=%d", beforeLedger, after)
	}
	if !tbl.maintenanceMu.TryLock() {
		t.Fatal("failed inherited build leaked maintenance claim")
	}
	tbl.maintenanceMu.Unlock()
}

func TestRepartitionTopologySizeRejectsCartesianExplosion(t *testing.T) {
	for _, counts := range [][]int{
		{2015, 3, 3, 143, 21, 15, 2, 13, 2},
		{993, 993, 6},
		{int(^uint(0) >> 1), 2},
		{0}, {-1},
	} {
		dimensions := make([]shardDimension, len(counts))
		for i, count := range counts {
			dimensions[i].NumPartitions = count
		}
		if count, ok := checkedRepartitionShardCount(dimensions, maxRepartitionShards); ok {
			t.Fatalf("unsafe Cartesian counts %v accepted as %d shards", counts, count)
		}
	}
	if count, ok := checkedRepartitionShardCount([]shardDimension{{NumPartitions: 64}, {NumPartitions: 64}}, maxRepartitionShards); !ok || count != maxRepartitionShards {
		t.Fatalf("valid cap topology count=%d ok=%v", count, ok)
	}
}

func TestRepartitionRowTargetDoesNotOverflow(t *testing.T) {
	oldSize := Settings.ShardSize
	t.Cleanup(func() { Settings.ShardSize = oldSize })
	Settings.ShardSize = 60000
	for _, tc := range []struct {
		rows uint
		want int
	}{{0, 1}, {30000, 2}, {60000, 3}, {^uint(0), maxRepartitionShards}} {
		if got := repartitionShardTarget(tc.rows, false); got != tc.want {
			t.Fatalf("row target(%d)=%d want %d", tc.rows, got, tc.want)
		}
	}
}

func TestRepartitionProposalScaleRemainsBounded(t *testing.T) {
	for _, target := range []int{1, 2, 21, 128, maxRepartitionShards} {
		for _, scores := range [][]int{{1000, 1000}, {int(^uint(0) >> 1), int(^uint(0) >> 1), 993, 6}, {2015000000, 3000000, 3000000, 143000000, 21000000, 15000000, 2000000, 13000000, 2000000}} {
			candidates := make([]shardDimension, len(scores))
			for i, score := range scores {
				candidates[i].NumPartitions = score
			}
			scale := repartitionScale(candidates, target)
			for i, score := range scores {
				candidates[i].NumPartitions = scaledRepartitionCount(score, scale)
			}
			if count, ok := checkedRepartitionShardCount(candidates, maxRepartitionShards); !ok || count > 2*target {
				t.Fatalf("target %d scores %v scale %g produced unsafe topology count=%d ok=%v", target, scores, scale, count, ok)
			}
		}
	}
	// 4x4 is five below 21, while 5x5 is four above. A negative stored
	// deviation used to prevent the better overshooting candidate from winning.
	scores := []shardDimension{{NumPartitions: 1000}, {NumPartitions: 1000}}
	scale := repartitionScale(scores, 21)
	if n := scaledRepartitionCount(1000, scale); n != 5 {
		t.Fatalf("closest scale picks %dx%d instead of 5x5", n, n)
	}
}

func TestRepartitionUnsafeRequestKeepsTopologyAndReleasesMaintenance(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trepartitionunsafecount", 128)
	before := tbl.activeTopology()
	var dimensionPanic any
	func() {
		defer func() { dimensionPanic = recover() }()
		tbl.NewShardDimension("id", int(^uint(0)>>1))
	}()
	if dimensionPanic == nil {
		t.Fatal("unsafe pivot count did not fail before allocation")
	}
	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	var caught any
	func() {
		defer func() { caught = recover() }()
		tbl.repartition([]shardDimension{{Column: "id", NumPartitions: maxRepartitionShards + 1}})
	}()
	if caught == nil {
		t.Fatal("unsafe repartition did not fail before allocation")
	}
	if tbl.activeTopology() != before || tbl.repartitionDualWriteActive.Load() {
		t.Fatal("unsafe request changed authoritative topology")
	}
	if !tbl.maintenanceMu.TryLock() {
		t.Fatal("unsafe request leaked maintenance claim")
	}
	tbl.maintenanceMu.Unlock()
	tbl.mu.Lock()
	kind := tbl.maintenanceKind
	tbl.mu.Unlock()
	if kind != 0 {
		t.Fatalf("unsafe request retained maintenance kind %d", kind)
	}
}

func TestRepartitionConcurrentDeleteSurvivesReload(t *testing.T) {
	const rows = 256
	tbl, persistence := createDurabilityTestTable(t, "trepartitiondeletereload", rows)
	blocking := &blockingColumnWritePersistence{
		PersistenceEngine: persistence,
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	tbl.schema.persistence = blocking

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	done := make(chan struct{})
	go func() {
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
		close(done)
	}()
	<-blocking.entered
	waitForRepartitionDualWrite(t, tbl)

	oldShard := tbl.repartitionSources.Load().shards[0]
	if !scm.ToBool(oldShard.UpdateFunction(0, false, false, nil, nil)()) {
		t.Fatal("concurrent delete did not change the source row")
	}
	close(blocking.release)
	<-done

	if got := tbl.Count(); got != rows-1 {
		t.Fatalf("live repartition count after delete = %d, want %d", got, rows-1)
	}
	reloaded := reloadTableFromPersistence(t, "trepartitiondeletereload", persistence)
	if got := reloaded.Count(); got != rows-1 {
		t.Fatalf("reloaded repartition count after delete = %d, want %d; forwarded delete was not durable", got, rows-1)
	}
}

func TestRepartitionPublishedSchemaReloadsNewGeneration(t *testing.T) {
	const rows = 32
	tbl, persistence := createDurabilityTestTable(t, "trepartitionreload", rows)
	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
	if got := tbl.Count(); got != rows {
		t.Fatalf("live repartition count = %d, want %d", got, rows)
	}

	reloaded := reloadTableFromPersistence(t, "trepartitionreload", persistence)
	if got := reloaded.Count(); got != rows {
		t.Fatalf("reloaded repartition count = %d, want %d; schema references the retired generation", got, rows)
	}
}

func TestRepartitionRolledBackACIDDeleteKeepsRow(t *testing.T) {
	const rows = 256
	tbl, persistence := createDurabilityTestTable(t, "trepartitionacidrollback", rows)
	blocking := &blockingColumnWritePersistence{
		PersistenceEngine: persistence,
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	tbl.schema.persistence = blocking

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	done := make(chan struct{})
	go func() {
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
		close(done)
	}()
	<-blocking.entered
	waitForRepartitionDualWrite(t, tbl)

	oldShard := tbl.repartitionSources.Load().shards[0]
	tx := NewTxContext(TxACID)
	if !scm.ToBool(oldShard.UpdateFunction(0, false, false, tx, nil)()) {
		t.Fatal("transactional delete was not staged")
	}
	tx.Rollback()
	close(blocking.release)
	<-done

	if got := tbl.Count(); got != rows {
		t.Fatalf("repartition count after rolled-back ACID delete = %d, want %d", got, rows)
	}
}

func TestRepartitionPostFlipUpdateDoesNotDuplicateRow(t *testing.T) {
	const rows = 256
	tbl, persistence := createDurabilityTestTable(t, "trepartitionpostflipupdate", rows)
	blocking := &blockingSchemaWritePersistence{
		PersistenceEngine: persistence,
		entered:           make(chan struct{}),
		release:           make(chan struct{}),
	}
	tbl.schema.persistence = blocking

	if !tbl.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	done := make(chan struct{})
	go func() {
		tbl.repartition([]shardDimension{tbl.NewShardDimension("id", 2)})
		close(done)
	}()
	defer func() {
		select {
		case <-blocking.release:
		default:
			close(blocking.release)
		}
	}()
	<-blocking.entered

	topology := tbl.pinActiveTopology()
	topologyReleased := false
	defer func() {
		if !topologyReleased {
			topology.releaseOperation()
		}
	}()
	var target *storageShard
	for _, shard := range topology.shards {
		// Schema persistence deliberately keeps the freshly published shards
		// locked. Use their lock-free published population here: the operation
		// under test must queue behind that lock before touching row storage.
		if shard.plannerMainRows.Load()+uint32(shard.plannerDeltaRows.Load()) > 0 {
			target = shard
			break
		}
	}
	if target == nil {
		t.Fatal("published partition topology has no rows")
	}
	updateDone := make(chan bool, 1)
	go func() {
		changes := scm.NewSlice([]scm.Scmer{scm.NewString("payload"), scm.NewString("updated-after-flip")})
		updateDone <- scm.ToBool(target.UpdateFunction(0, false, false, nil, nil)(changes))
	}()
	select {
	case <-updateDone:
		t.Fatal("update reached a generation before schema publication committed")
	case <-time.After(20 * time.Millisecond):
	}
	close(blocking.release)
	<-done
	if !<-updateDone {
		t.Fatal("post-publication update did not change the row")
	}
	topology.releaseOperation()
	topologyReleased = true
	// Releasing the final operation pin starts asynchronous retirement. Wait
	// until its pending mutations have been applied before counting rows.
	tbl.maintenanceMu.Lock()
	tbl.maintenanceMu.Unlock()

	if got := tbl.Count(); got != rows {
		t.Fatalf("repartition count after post-flip update = %d, want %d", got, rows)
	}
}

func TestExplicitRebuildWaitsForExistingMaintenance(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "texplicitrebuildwait", 1)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("pending")}}, nil, scm.NewNil(), false, nil)
	tbl.maintenanceMu.Lock()
	locked := true
	defer func() {
		if locked {
			tbl.maintenanceMu.Unlock()
		}
	}()
	done := make(chan tableRebuildResult, 1)
	go func() { done <- RebuildTable(tbl, true, false, nil) }()
	select {
	case result := <-done:
		t.Fatalf("explicit rebuild skipped existing maintenance: %+v", result)
	case <-time.After(20 * time.Millisecond):
	}
	// A maintenance owner can still finish its DDL publication while the
	// explicit rebuild waits; retaining ddlMu.RLock here would deadlock it.
	published := make(chan struct{})
	go func() {
		tbl.ddlMu.Lock()
		tbl.ddlMu.Unlock()
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(3 * time.Second):
		t.Fatal("explicit rebuild blocked the existing maintenance publication")
	}
	tbl.maintenanceMu.Unlock()
	locked = false
	select {
	case result := <-done:
		if result.err != nil || !result.complete {
			t.Fatal(result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("explicit rebuild did not finish after existing maintenance")
	}
	for _, shard := range tbl.activeTopology().shards {
		shard.mu.RLock()
		pending := len(shard.deltaRows())
		shard.mu.RUnlock()
		if pending != 0 {
			t.Fatalf("explicit rebuild left %d pending rows", pending)
		}
	}
	if got := tbl.Count(); got != 2 {
		t.Fatalf("rebuild count = %d, want 2", got)
	}
}

func TestFailedRebuildSchemaPublicationKeepsLaterWritesRecoverable(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "trebuildsavefailure", 1)
	tbl.schema.ensureBlobTable()
	failing := &failSchemaWritePersistence{PersistenceEngine: persistence, failAt: 1}
	tbl.schema.persistence = failing

	result := RebuildTable(tbl, true, false, nil)
	if result.err == nil || !strings.Contains(result.err.Error(), "schema publication failure") {
		t.Fatalf("rebuild result %v does not report injected schema failure", result)
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("after-failed-save")}}, nil, scm.NewNil(), false, nil)
	if got := tbl.Count(); got != 2 {
		t.Fatalf("live count after failed schema save = %d, want 2", got)
	}

	reloaded := reloadTableFromPersistence(t, "trebuildsavefailure", persistence)
	if got := reloaded.Count(); got != 2 {
		t.Fatalf("reloaded count after failed rebuild schema save = %d, want 2; write reached only the unpublished generation", got)
	}
}

func TestRebuildInsideActiveTransactionDoesNotWaitForItself(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trebuildselftransaction", 1)
	oldTopology := tbl.activeTopology()
	tx := NewTxContext(TxCursorStability)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
	resultCh := make(chan tableRebuildResult, 1)
	panicCh := make(chan any, 1)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		defer func() {
			if r := recover(); r != nil {
				panicCh <- r
			}
		}()
		withTxSession(tx, func() scm.Scmer {
			tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("same-request")}}, nil, scm.NewNil(), false, nil, tx)
			resultCh <- RebuildTable(tbl, true, false, tx)
			return scm.NewNil()
		})
	}()

	// Join the actual session callback, not just its buffered result, before
	// consuming tx or retiring fixture resources. Keep the original three seconds.
	select {
	case <-workerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("rebuild waited for the transaction owned by its own request")
	}
	select {
	case r := <-panicCh:
		t.Fatalf("rebuild in active transaction panicked: %v", r)
	default:
	}
	select {
	case result := <-resultCh:
		if result.err != nil || !result.complete {
			t.Fatalf("rebuild in active transaction returned %v", result)
		}
	default:
		t.Fatal("retired rebuild callback returned no result")
	}

	if tbl.activeTopology() == oldTopology {
		t.Fatal("completed transactional rebuild did not publish its new topology")
	}
	wantRows := map[int64]string{1: "row-00000001", 2: "same-request"}
	retirementAssertRows(t, tbl, tx, wantRows)

	select {
	case <-oldTopology.operationsDrained:
	case <-time.After(time.Second):
		t.Fatal("retired rebuild generation still has active operations")
	}
	select {
	case <-oldTopology.drained:
		t.Fatal("retired rebuild generation drained before its transaction completed")
	default:
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oldTopology.drained:
	case <-time.After(time.Second):
		t.Fatal("retired rebuild generation did not drain after transaction commit")
	}
	retirementAssertRows(t, tbl, nil, wantRows)
	if got := tbl.Count(); got != 2 {
		t.Fatalf("row count after transactional rebuild = %d, want 2", got)
	}
}

func TestCanonicalRuntimeCacheColumnDDLDoesNotPublishSchema(t *testing.T) {
	dir, err := os.MkdirTemp("", "memcp-cache-schema-batching-*")
	if err != nil {
		t.Fatal(err)
	}
	oldBasepath := Basepath
	Basepath = dir
	t.Cleanup(func() {
		databases.Remove("tcachecolumnbatch")
		Basepath = oldBasepath
		os.RemoveAll(dir)
	})

	Init(scm.Globalenv)
	LoadDatabases()
	CreateDatabase("tcachecolumnbatch", false)
	db := GetDatabase("tcachecolumnbatch")
	tbl, created := CreateTable(nil, "tcachecolumnbatch", ".grp:query:test", Cache, false)
	if !created {
		t.Fatal("ephemeral cache table was not created")
	}
	defer GlobalCache.Remove(tbl)
	db.ensureBlobTable()
	identity := tbl.RuntimeIdentity
	if identity == "" {
		t.Fatal("canonical runtime cache has no native identity")
	}
	durableSchema := string(db.persistence.ReadSchema())
	counting := &countingSchemaWritePersistence{PersistenceEngine: db.persistence}
	db.persistence = counting

	for i := 0; i < 32; i++ {
		if !tbl.CreateColumn(nil, fmt.Sprintf("agg_%d", i), "int", nil, nil) {
			t.Fatalf("cache column %d was not created", i)
		}
	}
	columns := showColumnProperty(tbl.Declarations(nil), "columns")
	if got := len(columns.Slice()); got != 32 {
		t.Fatalf("live cache table has %d columns, want 32 before rebuild", got)
	}
	for i, row := range columns.Slice() {
		if got, want := showColumnProperty(row, "Field").String(), fmt.Sprintf("agg_%d", i); got != want {
			t.Fatalf("cache column %d is %q, want %q", i, got, want)
		}
	}
	// Declarations retains every schema-owned header field and excludes only
	// independently refreshed statistics. Serialize now to avoid aliasing the
	// publication being checked after rebuild.
	headers, err := json.Marshal(columns)
	if err != nil {
		t.Fatal(err)
	}
	assertRuntimeOnly := func(cut string) {
		t.Helper()
		if !tbl.RuntimeOnly || tbl.RuntimeIdentity != identity || db.tables.Get(tbl.Name) != tbl {
			t.Fatalf("%s changed the canonical runtime cache generation or role", cut)
		}
		func() {
			cold := newDatabase()
			cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
			defer cold.closeTransactionLog()
			cold.ensureLoaded()
			if cold.GetTable(".blobs") == nil {
				t.Fatalf("%s cold catalog lost its durable blob relation", cut)
			}
			if cold.GetTable(tbl.Name) != nil {
				t.Fatalf("%s restored the runtime cache from the durable catalog", cut)
			}
		}()
		if db.schemaDirty.Load() || db.schemaExportPending.Load() {
			t.Fatalf("%s marked runtime cache declarations for native catalog export", cut)
		}
		if got := counting.calls.Load(); got != 0 {
			t.Fatalf("%s published schema %d times, want 0", cut, got)
		}
		if string(db.persistence.ReadSchema()) != durableSchema {
			t.Fatalf("%s changed the durable schema snapshot", cut)
		}
		db.schemalock.Lock()
		rows := db.catalogRowsLocked(nil)
		db.schemalock.Unlock()
		for _, row := range rows[catalogTables] {
			if catalogTableName(row) == tbl.Name {
				t.Fatalf("%s published the runtime cache in the authoritative native catalog", cut)
			}
		}
		current, err := json.Marshal(showColumnProperty(tbl.Declarations(nil), "columns"))
		if err != nil {
			t.Fatal(err)
		}
		if string(current) != string(headers) || len(tbl.Columns) != 32 {
			t.Fatalf("%s changed the complete 32-column cache declaration header", cut)
		}
	}
	assertRuntimeOnly("before rebuild")

	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatalf("cache table rebuild failed: %v", result.err)
	}
	assertRuntimeOnly("after rebuild")
}

func TestOverflowRebuildSchemaFailureKeepsWritesRecoverable(t *testing.T) {
	oldShardSize := Settings.ShardSize
	Settings.ShardSize = 2
	t.Cleanup(func() { Settings.ShardSize = oldShardSize })
	tbl, persistence := createDurabilityTestTable(t, "toverflowsavefailure", 2)
	failing := &failSchemaWritePersistence{PersistenceEngine: persistence, failAt: 2}
	tbl.schema.persistence = failing

	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewString("starts-overflow-rebuild")}}, nil, scm.NewNil(), false, nil)
	deadline := time.Now().Add(5 * time.Second)
	for tbl.overflowRebuilds.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("overflow rebuild did not finish")
		}
		runtime.Gosched()
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(4), scm.NewString("after-failed-save")}}, nil, scm.NewNil(), false, nil)
	if got := tbl.Count(); got != 4 {
		t.Fatalf("live count after failed overflow schema save = %d, want 4", got)
	}

	reloaded := reloadTableFromPersistence(t, "toverflowsavefailure", persistence)
	if got := reloaded.Count(); got != 4 {
		t.Fatalf("reloaded count after failed overflow schema save = %d, want 4; writes reached only unpublished shards", got)
	}
}

func TestACIDRolledBackInsertDoesNotReplayAfterRestart(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "tacidrollbackreload", 0)
	session := scm.NewSession()
	tx := NewTxContext(TxACID)
	tx.Session = session
	scm.Apply(session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("rolled-back")}}, nil, scm.NewNil(), false, nil, tx)
	tx.Rollback()
	if got := tbl.Count(); got != 0 {
		t.Fatalf("live count after ACID rollback = %d, want 0", got)
	}

	reloaded := reloadTableFromPersistence(t, "tacidrollbackreload", persistence)
	if got := reloaded.Count(); got != 0 {
		t.Fatalf("reloaded count after ACID rollback = %d, want 0; uncommitted insert was replayed", got)
	}
}

func TestCursorRollbackOfMainDeleteSurvivesRestart(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "tcursorrollbackreload", 1)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatalf("preparing main storage failed: %v", result)
	}
	shard := tbl.ActiveShards()[0]
	if shard.main_count != 1 {
		t.Fatalf("rebuilt main count = %d, want 1", shard.main_count)
	}
	tx := NewTxContext(TxCursorStability)
	if !scm.ToBool(shard.UpdateFunction(0, false, false, tx, nil)()) {
		t.Fatal("cursor-stability delete did not change the row")
	}
	tx.Rollback()
	if got := tbl.Count(); got != 1 {
		t.Fatalf("live count after cursor rollback = %d, want 1", got)
	}

	reloaded := reloadTableFromPersistence(t, "tcursorrollbackreload", persistence)
	if got := reloaded.Count(); got != 1 {
		t.Fatalf("reloaded count after cursor rollback = %d, want 1; rollback was not represented in WAL", got)
	}
}

// Rebuild warms indexes while its unpublished replacement shard is locked.
// Computed index inputs must bind recursively without entering that lock again.
func TestIndexComputedReadersRespectHeldShardLock(t *testing.T) {
	for _, mapped := range []bool{false, true} {
		t.Run(fmt.Sprintf("mapped=%t", mapped), func(t *testing.T) {
			shard := &storageShard{t: &table{}, main_count: 1,
				columns: map[string]ColumnStorage{
					"raw": &StorageSCMER{values: []scm.Scmer{scm.NewInt(7)}},
				}}
			shard.setState(SHARED)
			release := shard.GetWrite(nil).Release
			defer release()
			shard.mu.Lock()
			shard.columns["input"] = &StorageComputeProxy{
				shard: shard, colName: "input", inputCols: []string{"raw"}, count: 1,
				delta: map[uint32]scm.Scmer{0: scm.NewInt(7)},
			}
			shard.columns["computed"] = &StorageComputeProxy{
				shard: shard, colName: "computed", inputCols: []string{"input"}, count: 1,
				delta: map[uint32]scm.Scmer{0: scm.NewInt(14)},
			}
			index := &StorageIndex{t: shard, Cols: []string{"computed"}}
			if mapped {
				index.Cols = []string{".mapped"}
				index.ColMapCols = [][]string{{"computed"}}
				index.ColMapFn = []scm.Scmer{scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[0] })}
			}
			done := make(chan []colGetter, 1)
			go func() {
				getters := index.buildGetters(nil, nil, index.t.t.bindColumnInput(nil))
				// Sorting must keep the same lock capability while preparing its
				// operator-specific reader and immutable boundary values.
				index.buildIndex(getters, nil, index.t.t.bindColumnInput(nil))
				done <- getters
			}()
			var getters []colGetter
			select {
			case getters = <-done:
				shard.mu.Unlock()
			case <-time.After(time.Second):
				// Release the lock before failing so the baseline worker can exit.
				shard.mu.Unlock()
				getters = <-done
				t.Error("index reader recursively acquired the held shard lock")
			}
			defer releaseIndexGetters(getters)
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			if got := getters[0].get(0); got.Int() != 14 {
				t.Fatalf("computed index value = %v, want 14", got)
			}
		})
	}
}

// A no-op rebuild must not publish another shard with the same mutable maps
// guarded by a different mutex. Existing readers can still hold the old shard.
func TestUnchangedShardRebuildRetainsOwnership(t *testing.T) {
	tbl := &table{Name: "unchanged", PersistencyMode: Memory}
	shard := NewShard(tbl)
	shard.columns["value"] = new(StorageSparse)
	for i := 0; i < 3; i++ {
		if got := shard.rebuild(false); got != shard {
			t.Fatal("unchanged rebuild published a second owner of the shard's mutable state")
		}
		if shard.loadNext() != nil {
			t.Fatal("unchanged rebuild installed an unnecessary forwarding generation")
		}
	}
}

// A scan binds columns before taking its row-processing read lock. Eviction
// in that window used to clear the directory and make index setup panic with
// "Column not loaded while shard RLocked". GetRead must own that whole window.
func TestShardReadRetainsPreparedColumnsUntilLastRelease(t *testing.T) {
	for _, engine := range []PersistencyMode{Safe, Cache} {
		t.Run(fmt.Sprint(engine), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
			cleanup := shardCleanup
			if engine == Cache {
				tbl, _ = CreateTable(nil, "memcp-tests", "cache_items", Cache, false)
				tbl.CreateColumn(nil, "id", "INT", nil, nil)
				tbl.CreateColumn(nil, "payload", "TEXT", nil, nil)
				tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
					{scm.NewInt(1), scm.NewString("row-00000001")},
				}, nil, scm.NewNil(), false, nil)
				cleanup = cacheShardCleanup
			}
			if result := RebuildTable(tbl, true, false, nil); result.err != nil {
				t.Fatal(result)
			}
			shard := tbl.ActiveShards()[0]
			release := shard.GetRead(nil, false)
			defer func() {
				release.Release()
			}()
			secondRelease := shard.GetRead(nil, false)
			secondRelease.Release()
			access := runtimeScanAccess(analyzedBoundaries{{
				col: "payload", matcher: EqualMatcher,
				lower: scm.NewString("row-00000001"), lowerInclusive: true,
				upper: scm.NewString("row-00000001"), upperInclusive: true,
			}})
			_, columnInput101, finishColumnInput101 := shard.t.readDataContext(nil, scanAccess{})
			defer finishColumnInput101.release()
			columnAccess101 := access
			columnAccess101.columnInput = columnInput101
			shard.ensureScanAccessColumns(columnAccess101, false, nil)
			// The manual cleanup below exercises CacheManager-owned ledger
			// internals. Pause/resume its existing worker, as other ownership
			// tests do, so this test is the sole eviction caller.
			GlobalCache.Stop()
			defer resumeOwnershipTestCache()
			var freed [numEvictableTypes]int64
			if cleanup(shard, &freed) {
				t.Fatal("eviction detached a prepared column while a read was active")
			}
			func() {
				shard.mu.RLock()
				defer shard.mu.RUnlock()
				index := &StorageIndex{t: shard, Cols: []string{"payload"}}
				getters := index.buildGetters(nil, nil, index.t.t.bindColumnInput(nil))
				defer releaseIndexGetters(getters)
				if got := getters[0].get(0).String(); got != "row-00000001" {
					t.Fatalf("prepared index value = %q", got)
				}
			}()
			release.Release()
			release = ReadAccess{}
			if !cleanup(shard, &freed) {
				t.Fatal("last read release did not make the shard evictable")
			}
			if engine == Safe {
				release = shard.GetRead(nil, false)
				_, columnInput102, finishColumnInput102 := shard.t.readDataContext(nil, scanAccess{})
				defer finishColumnInput102.release()
				columnAccess102 := access
				columnAccess102.columnInput = columnInput102
				shard.ensureScanAccessColumns(columnAccess102, false, nil)
				if got := shard.ColumnReaderTx(nil, "payload", false, ReadAuto, shard.t.bindColumnInput(nil)).GetValue(0).String(); got != "row-00000001" {
					t.Fatalf("durable value after eviction/reload = %q", got)
				}
			}
		})
	}
}

func TestNestedShardReadLeaseDoesNotWaitBehindWriter(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
	RebuildTable(tbl, true, false, nil)
	shard := tbl.ActiveShards()[0]
	release := shard.GetRead(nil, false)
	defer release.Release()
	shard.mu.RLock()
	writerDone := make(chan struct{})
	go func() {
		shard.mu.Lock()
		shard.mu.Unlock()
		close(writerDone)
	}()
	// Observe an actually queued writer instead of guessing when it starts.
	deadline := time.Now().Add(time.Second)
	for shard.mu.TryRLock() {
		shard.mu.RUnlock()
		if time.Now().After(deadline) {
			shard.mu.RUnlock()
			<-writerDone
			t.Fatal("writer did not queue behind the outer scan")
		}
		runtime.Gosched()
	}
	nestedDone := make(chan ReadAccess, 1)
	go func() { nestedDone <- shard.GetRead(nil, false) }()
	select {
	case nestedRelease := <-nestedDone:
		nestedRelease.Release()
		shard.mu.RUnlock()
	case <-time.After(time.Second):
		shard.mu.RUnlock()
		nestedRelease := <-nestedDone
		nestedRelease.Release()
		t.Error("nested GetRead reacquired the shard mutex behind a writer")
	}
	<-writerDone
}

func TestCacheShardCleanupAdvancesDataGeneration(t *testing.T) {
	tbl := &table{Name: ".grp-range:test", PersistencyMode: Cache}
	shard := NewShard(tbl)
	before := tbl.cacheGeneration.Load()
	if !cacheShardCleanup(shard, nil) {
		t.Fatal("cache shard cleanup unexpectedly failed")
	}
	if got := tbl.cacheGeneration.Load(); got != before+1 {
		t.Fatalf("cache generation = %d, want %d", got, before+1)
	}
}

// A computed column is a table-wide definition, including shards created after
// the first materialization. A fresh cache shard must compute its appended rows.
func TestNewShardRetainsComputedColumnDefinition(t *testing.T) {
	for _, engine := range []PersistencyMode{Memory, Cache} {
		t.Run(fmt.Sprint(engine), func(t *testing.T) {
			tbl := &table{Name: "computed_growth", PersistencyMode: engine,
				Columns: []*column{
					{Name: "input"},
					{Name: "computed", ComputorInputCols: []string{"input"},
						Computor: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
							return scm.NewInt(int64(2 * scm.ToInt(args[0])))
						})},
				}}
			shard := NewShard(tbl)
			// Construction remains private until the reader acquires its rights.
			shard.deltaColumns["input"] = 0
			shard.publishDeltaRows([]scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewInt(7)}), scm.NewSlice([]scm.Scmer{scm.NewInt(11)})})
			release := shard.GetRead(nil, false)
			defer release.Release()
			reader := shard.ColumnReaderTx(nil, "computed", false, ReadAuto, shard.t.bindColumnInput(nil)).GetValue
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			for i, want := range []int{14, 22} {
				if got := reader(uint32(i)); got.IsNil() || scm.ToInt(got) != want {
					t.Fatalf("new shard computed row %d = %v, want %d", i, got, want)
				}
			}
		})
	}
}

func TestGroupPartitionHintsShareWeightedRowBudget(t *testing.T) {
	oldSize, oldDimensions := Settings.ShardSize, Settings.PartitionMaxDimensions
	t.Cleanup(func() { Settings.ShardSize, Settings.PartitionMaxDimensions = oldSize, oldDimensions })
	Settings.ShardSize, Settings.PartitionMaxDimensions = 60000, 10
	for _, tc := range []struct {
		name   string
		rows   uint
		counts []int
	}{
		{"document groups", 840000, []int{29, 29, 25}},
		{"skewed hints", 840000, []int{100, 10, 2}},
		{"small source", 10, []int{29, 29, 25}},
		{"large source", ^uint(0), []int{100, 100, 100}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dims := make([]shardDimension, len(tc.counts))
			for i, n := range tc.counts {
				pivots := make([]scm.Scmer, n-1)
				for j := range pivots {
					pivots[j] = scm.NewInt(int64(j))
				}
				dims[i] = shardDimension{Column: fmt.Sprint(i), NumPartitions: n, Pivots: pivots}
			}
			balanced := balancePartitionHints(dims, tc.rows)
			count, valid := checkedRepartitionShardCount(balanced, maxRepartitionShards)
			target := repartitionShardTarget(tc.rows, false)
			if !valid || count > 2*target {
				t.Fatalf("target=%d count=%d valid=%v", target, count, valid)
			}
			for _, dim := range balanced {
				if len(dim.Pivots) != dim.NumPartitions-1 {
					t.Fatal("invalid pivot count")
				}
				for i := 1; i < len(dim.Pivots); i++ {
					if !scm.Less(dim.Pivots[i-1], dim.Pivots[i]) {
						t.Fatal("pivot ordering lost")
					}
				}
			}
			if tc.name == "document groups" && (count != 27 || len(balanced) != 3) {
				t.Fatalf("lost balanced group locality: %#v", balanced)
			}
			if tc.name == "skewed hints" && (len(balanced) == 0 || balanced[0].Column != "0" || balanced[0].NumPartitions <= 2) {
				t.Fatalf("relative weights lost: %#v", balanced)
			}
		})
	}
}

func TestNullDistinctUniqueSkipsColdShard(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "treviewuniquecold", 2)
	tbl.Unique = []uniqueKey{{Id: "payload_unique", Cols: []string{"payload"}}}
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	shard := tbl.ActiveShards()[0]
	var freed [numEvictableTypes]int64
	if !shardCleanup(shard, &freed) || shard.state() != COLD {
		t.Fatal("fixture did not become cold")
	}
	accepted := 0
	tbl.ProcessUniqueCollision([]string{"payload"}, [][]scm.Scmer{{scm.NewNil()}}, false,
		func(rows [][]scm.Scmer, _ *uniqueWriteGuard) { accepted += len(rows) }, nil,
		func(key string, _ []scm.Scmer) { t.Fatalf("unexpected collision %s", key) }, 0, nil, nil, nil, nil, nil)
	if accepted != 1 {
		t.Fatalf("accepted=%d", accepted)
	}
	if shard.state() != COLD {
		t.Fatalf("NULL-distinct unique batch loaded an unneeded shard: state=%d", shard.state())
	}
}

func TestPartitionUniqueKeepsUnrelatedShardsCold(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tuniquepartitioncold", 0)
	tbl.mu.Lock()
	tbl.Unique = []uniqueKey{{Id: "PRIMARY", Cols: []string{"id"}}}
	tbl.ShardMode = ShardModePartition
	tbl.PDimensions = []shardDimension{{Column: "id", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(10)}}}
	tbl.PShards = []*storageShard{NewShard(tbl), NewShard(tbl)}
	tbl.publishTopologyLocked()
	tbl.mu.Unlock()
	tbl.schema.save(nil, nil)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("low")}, {scm.NewInt(11), scm.NewString("high")},
	}, nil, scm.NewNil(), false, nil)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil {
		t.Fatal(result)
	}
	shards := tbl.ActiveShards()
	var freed [numEvictableTypes]int64
	for _, shard := range shards {
		if !shardCleanup(shard, &freed) || shard.state() != COLD {
			t.Fatal("partition fixture did not become cold")
		}
	}
	id := scm.NewInt(15)
	target := computeShardIndex(tbl.PDimensions, []scm.Scmer{id})
	accepted := 0
	tbl.ProcessUniqueCollision([]string{"id"}, [][]scm.Scmer{{id}}, false,
		func(rows [][]scm.Scmer, _ *uniqueWriteGuard) { accepted += len(rows) }, nil,
		func(key string, _ []scm.Scmer) { t.Fatalf("unexpected collision %s", key) }, 0, nil, nil, nil, nil, nil)
	if accepted != 1 || shards[target].state() == COLD {
		t.Fatal("partition-local unique probe did not inspect its target")
	}
	for i, shard := range shards {
		if i != target && shard.state() != COLD {
			t.Fatalf("partition-local unique probe loaded unrelated shard %d", i)
		}
		if shard.cacheReaders.Load() != 0 {
			t.Fatalf("unique probe leaked a read lease on shard %d", i)
		}
	}
}

func TestInsertReservationRetainsItsPreparedGeneration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_insert_reservation_lifetime", 2)
	RebuildTable(tbl, true, false, nil)
	shard := tbl.ActiveShards()[0]
	release, ok := reserveInsertRows(shard, 1, 10, false, -1)
	if !ok {
		t.Fatal("writer reservation failed")
	}
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	var freed [numEvictableTypes]int64
	if shardCleanup(shard, &freed) {
		t.Fatal("cache eviction detached the reserved writer before its insert")
	}
	release()
	if shard.pendingInsertRows.Load() != 0 || shard.cacheReaders.Load() != 0 {
		t.Fatal("insert reservation retained its row budget or payload after release")
	}
	if !shardCleanup(shard, &freed) {
		t.Fatal("completed writer reservation prevented ordinary eviction")
	}
	lease := shard.GetRead(nil, false)
	defer lease.Release()
	if got := shard.ColumnReaderTx(nil, "id", false, ReadCompressed, shard.t.bindColumnInput(nil)).GetValue(1).Int(); got != 2 {
		t.Fatalf("reserved generation lost its persisted contents: %d", got)
	}
}

func TestEmptyWritableShardRetainsItsInsertDescriptor(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_empty_writer_descriptor", 0)
	shard := tbl.ActiveShards()[0]
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	var freed [numEvictableTypes]int64
	if shardCleanup(shard, &freed) || shard.state() == COLD {
		t.Fatal("empty writer descriptor was treated as a reloadable main payload")
	}
	if got := tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(7), scm.NewString("first batch")},
	}, nil, scm.NewNil(), false, nil); got != 1 {
		t.Fatalf("first insert lost its native writer: %d", got)
	}
}

func TestEnsureMainCountDoesNotRaceColdColumnLoad(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "tmaincountrace", 64)
	if errs, _ := rebuildDatabaseAndCompact(tbl.schema, true, false, false); len(errs) != 0 {
		t.Fatalf("fixture rebuild failed: %v", errs)
	}
	tbl.schema.closeTransactionLog()

	db := newDatabase()
	db.Name = "tmaincountrace"
	db.persistence = engine
	db.srState = COLD
	db.ensureLoaded()
	defer db.closeTransactionLog()
	loaded := db.GetTable("items")
	if loaded == nil {
		t.Fatal("reloaded database has no items table")
	}
	shard := loaded.ActiveShards()[0]
	shard.ensureLoaded()

	// A rebuild materializes cold columns while an insert's uniqueness probe
	// asks for main_count on the same shard; neither holds the other's lock.
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for _, col := range []string{"payload", "id"} {
			shard.ensureColumnLoaded(col, false, nil)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 1000; i++ {
			shard.ensureMainCount(false, nil)
		}
	}()
	close(start)
	wg.Wait()

	shard.mu.RLock()
	count := shard.main_count
	shard.mu.RUnlock()
	if count != 64 {
		t.Fatalf("main_count = %d, want 64", count)
	}
}

// Eviction keeps consolidated definitions but unloads their source columns.
// A later prefix read must load the chosen suffix before binding index getters,
// even though that read correctly holds GetRead throughout preparation and use.
func TestColdIndexSuffixReloadsForPrefixRead(t *testing.T) {
	for _, mode := range []string{"exists", "lookup", "lookup-many", "map", "map-many", "unique", "warm-prefix", "cancelled-lookup", "cancelled-unique"} {
		t.Run(mode, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
			if result := RebuildTable(tbl, true, false, nil); result.err != nil || !result.complete {
				t.Fatal(result)
			}
			shard := tbl.ActiveShards()[0]
			wide := runtimeScanAccess(analyzedBoundaries{
				{col: "id", matcher: EqualMatcher, lower: scm.NewInt(1), upper: scm.NewInt(1), lowerInclusive: true, upperInclusive: true},
				{col: "payload", matcher: EqualMatcher, lower: scm.NewString("row-00000001"), upper: scm.NewString("row-00000001"), lowerInclusive: true, upperInclusive: true},
			})
			func() {
				_, columnInput, finishColumnInput := tbl.readDataContext(nil, wide)
				defer finishColumnInput.release()
				wide.columnInput = columnInput
				access := shard.GetRead(nil, false)
				defer access.Release()
				preparedIndex := shard.ensureScanAccessColumns(wide, false, nil)
				shard.mu.RLock()
				defer shard.mu.RUnlock()
				var buf [8]uint32
				shard.iterateIndexForce(nil, wide, preparedIndex, len(shard.deltaRows()), buf[:], false, func([]uint32) bool { return true })
			}()
			if len(shard.Indexes) != 1 || len(shard.Indexes[0].Cols) != 2 {
				t.Fatal("fixture did not create a compound index")
			}
			if mode == "warm-prefix" {
				// A shorter definition can predate consolidation. Put it after
				// the wide key so directory order cannot accidentally decide.
				shard.mu.Lock()
				shard.Indexes = append(shard.Indexes, &StorageIndex{t: shard,
					Cols: []string{"id"}, ColOrder: shard.Indexes[0].ColOrder[:1],
					ColOrderMeta: shard.Indexes[0].ColOrderMeta[:1]})
				shard.mu.Unlock()
			}
			GlobalCache.Stop()
			defer resumeOwnershipTestCache()
			var freed [numEvictableTypes]int64
			if !shardCleanup(shard, &freed) {
				t.Fatal("fixture eviction failed")
			}
			_, columnInput, finishColumnInput := tbl.readDataContext(nil, scanAccess{})
			defer finishColumnInput.release()
			access := shard.GetRead(nil, false)
			defer access.Release()
			if shard.columns["payload"] != nil {
				t.Fatal("fixture suffix was unexpectedly loaded")
			}
			prefix := runtimeScanAccess(analyzedBoundaries{
				{col: "id", matcher: EqualMatcher, lower: scm.NewInt(1), upper: scm.NewInt(1), lowerInclusive: true, upperInclusive: true},
			})
			prefix.columnInput = columnInput
			if strings.HasPrefix(mode, "cancelled-") {
				ss := &scm.SessionState{}
				seq := ss.BeginQuery("Query", "cancelled cold index suffix")
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ss.SetQueryContext(seq, ctx)
				tx := NewTxContext(TxCursorStability)
				tx.beginQuery(ss, seq, "cancelled cold index suffix")
				defer tx.endQuery(seq)
				defer ss.EndQuery(seq, "Sleep", "")
				cancel()
				var failure any
				func() {
					defer func() { failure = recover() }()
					if mode == "cancelled-unique" {
						shard.GetRecordidForUnique(prefix, tx, false, nil)
					} else {
						shard.scanLookupOne(prefix, "", false, tx)
					}
				}()
				if failure != "query killed" {
					t.Fatalf("cancelled suffix load = %v, want query killed", failure)
				}
				if !shard.mu.TryLock() {
					t.Fatal("cancelled suffix load leaked the caller's shard read lock")
				}
				shard.mu.Unlock()
				return
			}
			count := 0
			switch mode {
			case "exists", "warm-prefix":
				_, found := shard.scanFirstRecord(prefix, nil, scm.NewBool(true), nil, nil, nil)
				if found {
					count = 1
				}
			case "lookup":
				_, count = shard.scanLookupOne(prefix, "", false, nil)
			case "lookup-many":
				_, count = shard.scanLookupMany(prefix, "", false, nil, &atomic.Bool{})
			case "map":
				_, count = shard.scanLookupMapOne(prefix, []string{"id"}, nil)
			case "map-many":
				_, count = shard.scanLookupMapMany(prefix, []string{"id"}, nil, &atomic.Bool{})
			case "unique":
				_, found := shard.GetRecordidForUnique(prefix, nil, false, nil)
				if found {
					count = 1
				}
			}
			wantIndexes := 1
			wantSuffix := mode != "warm-prefix"
			if !wantSuffix {
				wantIndexes = 2
			}
			if count != 1 || (shard.columns["payload"] != nil) != wantSuffix {
				t.Fatalf("count=%d, suffix loaded=%t; want count=1 loaded=%t", count, shard.columns["payload"] != nil, wantSuffix)
			}
			if len(shard.Indexes) != wantIndexes {
				t.Fatal("cold suffix created an unnecessary prefix index")
			}
		})
	}
}

func TestORCInvalidationReadsReloadedSortColumn(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
	tbl.CreateColumn(nil, "running", "INT", nil, nil)
	if result := RebuildTable(tbl, true, false, nil); result.err != nil || !result.complete {
		t.Fatal(result)
	}
	tbl.Columns[2].OrcSortCols = []string{"payload"}
	tbl.Columns[2].OrcSortDirs = []bool{false}
	shard := tbl.ActiveShards()[0]
	proxy := &StorageComputeProxy{shard: shard, colName: "running", count: 2,
		isOrdered: true, delta: map[uint32]scm.Scmer{0: scm.NewInt(10), 1: scm.NewInt(30)}}
	proxy.validMask.Set(0, true)
	proxy.validMask.Set(1, true)
	shard.mu.Lock()
	shard.columns["running"] = proxy
	shard.columns["payload"] = nil
	shard.mu.Unlock()

	tbl.invalidateORCFromSortKey("running", []scm.Scmer{scm.NewString("row-00000002")})
	if !proxy.validMask.AtomicGet(0) || proxy.validMask.AtomicGet(1) {
		t.Fatal("invalidation did not compare the reloaded sort values against the suffix boundary")
	}
}

func TestScanCancelledBetweenInitializationAndShardRead(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 2)
	ss := &scm.SessionState{}
	seq := ss.BeginQuery("Query", "cancel before acquisition")
	defer ss.EndQuery(seq, "Sleep", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ss.SetQueryContext(seq, ctx)
	tx := NewTxContext(TxCursorStability)
	tx.beginQuery(ss, seq, "cancel before acquisition")
	defer tx.endQuery(seq)
	newer := ss.BeginQuery("Query", "overlapping request")
	defer ss.EndQuery(newer, "Sleep", "")
	ss.SetQueryContext(newer, context.Background())

	// The coordinator initializes its reduction before it acquires a shard.
	// Force this boundary without depending on worker scheduling or disk I/O.
	neutral := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		cancel()
		return scm.NewInt(0)
	})
	var failure any
	func() {
		defer func() { failure = recover() }()
		tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
			nil, scm.NewBool(true), []string{"id"},
			scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				t.Error("cancelled scan reached a row")
				return scm.NewInt(0)
			}), neutral, scm.NewNil(), false)
	}()
	if err, ok := failure.(scanError); ok {
		failure = err.r
	}
	if failure != "query killed" || ctx.Err() != context.Canceled {
		t.Fatalf("scan failure = %v, query context = %v", failure, ctx.Err())
	}
	if tbl.activeTopology().operations.Load() != 0 || tx.fanoutInUse.Load() != 0 {
		t.Fatal("cancelled scan retained topology or worker ownership")
	}
	for _, shard := range tbl.ActiveShards() {
		if shard.activeScanners.Load() != 0 || shard.cacheReaders.Load() != 0 {
			t.Fatal("cancelled scan retained a shard reader")
		}
	}
}

func TestDeltaDirectoryRetainsRowWidthsAndCapacityCharge(t *testing.T) {
	// Recovery can extend the physical column set between batches. Keep spare
	// directory slots so the append also exercises a shared backing array.
	shard := &storageShard{t: &table{}, deltaColumns: map[string]int{"id": 0}}
	rows := make([]scm.Scmer, 1, 8)
	rows[0] = scm.NewSlice([]scm.Scmer{scm.NewInt(1)})
	shard.publishDeltaRows(rows)
	before := shard.insertRows.Load()
	shard.insertDatasetFromLog([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(2), scm.NewString("two")},
		{scm.NewInt(3), scm.NewNil()},
	})
	after := shard.insertRows.Load()
	if len(before.rows) != 1 || len(after.rows) != 3 || len(after.rows[0].Slice()) != 1 ||
		len(after.rows[1].Slice()) != 2 || len(after.rows[2].Slice()) != 2 {
		t.Fatal("replay changed snapshot extent or row width")
	}
	if &before.rows[0].Slice()[0] != &after.rows[0].Slice()[0] {
		t.Fatal("replay copied the earlier row")
	}
	for i := range after.rows {
		if shard.getDelta(i, "id") != scm.NewInt(int64(i+1)) {
			t.Fatalf("wrong replayed id at %d", i)
		}
	}
	if !shard.getDelta(0, "payload").IsNil() || shard.getDelta(1, "payload").String() != "two" ||
		!shard.getDelta(2, "payload").IsNil() {
		t.Fatal("mixed-width delta values changed")
	}
	want := unsafe.Sizeof(*after) + uintptr(cap(after.rows))*unsafe.Sizeof(scm.Scmer{})
	for _, row := range after.rows {
		want += uintptr(scm.ComputeSize(row)) - unsafe.Sizeof(row)
	}
	if got := after.size(); got != uint(want) {
		t.Fatalf("directory and distinct backing size = %d, want %d", got, want)
	}
}

func TestRepeatedDeltaBatchRetainsDistinctRecords(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 1)
	shard := tbl.ActiveShards()[0]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	columns := []string{"id", "payload"}
	values := [][]scm.Scmer{
		{scm.NewInt(2), scm.NewString("same")},
		{scm.NewInt(3), scm.NewNil()},
	}
	shard.insertDataset(columns, values, nil, nil, nil, nil, 0)
	before := shard.insertRows.Load()
	shard.deletions.Set(1, true)
	shard.rollbackProtected.Set(1, true)
	shard.insertDataset(columns, values, nil, nil, nil, nil, 2)
	after := shard.insertRows.Load()
	if len(before.rows) != 3 || len(after.rows) != 5 || before.payloadBytes != after.payloadBytes {
		t.Fatal("duplicate batch must add independent records without retaining duplicate payloads")
	}
	for i := 1; i <= 2; i++ {
		if &before.rows[i].Slice()[0] != &after.rows[i+2].Slice()[0] {
			t.Fatalf("record %d lost immutable backing", i)
		}
	}
	if !shard.deletions.Get(1) || !shard.rollbackProtected.Get(1) || shard.deletions.Get(3) || shard.rollbackProtected.Get(3) {
		t.Fatal("new and reserved records shared visibility")
	}

	// Equal SQL values with different physical tags must remain distinct.
	values[0][0] = scm.NewFloat(2)
	values[1][1] = scm.NewString("")
	shard.insertDataset(columns, values, nil, nil, nil, nil, 2)
	last := shard.insertRows.Load()
	if len(last.rows) != 7 || last.payloadBytes != after.payloadBytes+deltaPayloadSize(last.rows[5])+deltaPayloadSize(last.rows[6]) {
		t.Fatal("distinct storage was not accounted for")
	}
	if shard.getDelta(5, "id") != scm.NewFloat(2) || shard.getDelta(6, "payload").IsNil() || !shard.getDelta(4, "payload").IsNil() {
		t.Fatal("different scalar tags were folded together")
	}
}

func runtimeCacheSchemaFixture(t *testing.T, name string) (*database, *countingSchemaWritePersistence, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "memcp-cache-schema-batching-*")
	if err != nil {
		t.Fatal(err)
	}
	oldBasepath := Basepath
	Basepath = dir
	t.Cleanup(func() { Basepath = oldBasepath })
	Init(scm.Globalenv)
	LoadDatabases()
	CreateDatabase(name, false)
	db := GetDatabase(name)
	db.ensureBlobTable()
	counting := &countingSchemaWritePersistence{PersistenceEngine: db.persistence}
	db.persistence = counting
	return db, counting, func() {
		db.closeTransactionLog()
		databases.Remove(name)
		Basepath = oldBasepath
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	}
}

// Snapshot the actual filesystem backend owner, including schema backups,
// column/WAL files and blobs. Do not infer a backend path from Basepath or a name.
func runtimeCacheBackendBytes(t *testing.T, persistence PersistenceEngine) map[string][]byte {
	t.Helper()
	if counted, ok := persistence.(*countingSchemaWritePersistence); ok {
		persistence = counted.PersistenceEngine
	}
	filesystem, ok := persistence.(*FileStorage)
	if !ok {
		t.Fatal("runtime cache fixture requires its actual filesystem backend")
	}
	contents := make(map[string][]byte)
	if err := filepath.WalkDir(filesystem.path, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("fixture backend has a non-regular object")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(filesystem.path, path)
		if err != nil {
			return err
		}
		contents[name] = data
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return contents
}

// Capture ONLY this fixture tenant's actual already-retiring native catalog
// generations. The existing ledger removes an entry after its synchronous
// physical cleanup succeeds; waiting for those exact entries joins prior I/O
// without assuming that the shared catalog backend becomes globally idle.
func runtimeCacheAwaitCatalogRetirement(t *testing.T, db *database, backend PersistenceEngine) {
	t.Helper()
	pending := make(map[string]*storageShard)
	retiringCatalogGenerations.Range(func(key any, value any) bool {
		shard := value.(*storageShard)
		if shard.catalogOwner == db.Name && GetDatabase(shard.catalogOwner) == db && shard.home().persistence.StorageIdentity() == backend.StorageIdentity() {
			pending[key.(string)] = shard
		}
		return true
	})
	if len(pending) == 0 {
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for len(pending) > 0 {
		for key, shard := range pending {
			actual, present := retiringCatalogGenerations.Load(key)
			if !present {
				delete(pending, key)
			} else if actual != shard {
				t.Fatal("fixture retirement ledger changed its exact native generation")
			}
		}
		if len(pending) == 0 {
			return
		}
		select {
		case <-timer.C:
			t.Fatal("fixture-owned catalog generation did not complete physical retirement")
		case <-tick.C:
		}
	}
}

func assertRuntimeCacheBackendBytes(t *testing.T, persistence PersistenceEngine, before map[string][]byte) {
	t.Helper()
	after := runtimeCacheBackendBytes(t, persistence)
	if len(before) != len(after) {
		t.Fatalf("runtime cache changed backend object count: %d -> %d", len(before), len(after))
	}
	for name, old := range before {
		if current, exists := after[name]; !exists || !bytes.Equal(old, current) {
			t.Fatal("runtime cache changed an accepted backend object")
		}
	}
}

func assertRuntimeCacheColumns(t *testing.T, target *table) []string {
	t.Helper()
	rows := target.ShowColumns(nil).Slice()
	columns := target.columnDeclarations()
	if len(rows) != 32 || len(columns) != 32 {
		t.Fatalf("live cache has metadata/native columns %d/%d, want 32/32", len(rows), len(columns))
	}
	names := make([]string, 32)
	for i := range names {
		names[i] = fmt.Sprintf("agg_%d", i)
		name, typ, nullable := showColumnProperty(rows[i], "Field"), showColumnProperty(rows[i], "RawType"), showColumnProperty(rows[i], "Null")
		if !name.IsString() || name.String() != names[i] || !typ.IsString() || typ.String() != "int" || !nullable.IsBool() || !nullable.Bool() ||
			columns[i].Name != names[i] || columns[i].Typ != "int" || !columns[i].AllowNull {
			t.Fatalf("cache column %d lost its exact name/type/null declaration", i)
		}
	}
	return names
}

func runtimeCacheExpectedCell(row, column int) scm.Scmer {
	if column == 0 {
		return scm.NewInt(int64(row + 1))
	}
	if (row+column)%7 == 0 {
		return scm.NewNil()
	}
	return scm.NewInt(int64((row+1)*100 + column))
}

func assertRuntimeCacheTypedRows(t *testing.T, target *table, names []string) {
	t.Helper()
	var mu sync.Mutex
	seen := make([]bool, 4096)
	count := 0
	mapper := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		mu.Lock()
		defer mu.Unlock()
		if len(values) != 33 || !values[1].IsInt() || values[1].Int() < 1 || values[1].Int() > 4096 {
			t.Error("cache scan returned an invalid typed full row")
			return scm.NewBool(false)
		}
		row := int(values[1].Int()) - 1
		if seen[row] {
			t.Error("cache scan returned a duplicate row")
		}
		seen[row] = true
		count++
		for column, actual := range values[1:] {
			want := runtimeCacheExpectedCell(row, column)
			if want.IsNil() {
				if !actual.IsNil() {
					t.Errorf("cache row %d column %d lost NULL", row, column)
				}
			} else if !actual.IsInt() || actual.Int() != want.Int() {
				t.Errorf("cache row %d column %d lost its exact integer", row, column)
			}
		}
		return scm.NewBool(true)
	})
	// Keep the original raw nil native data profile. The enclosing real query
	// owns the CACHE lifetime, not an unrelated row snapshot across rebuild.
	target.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), names, mapper, scm.NewBool(true),
		scm.NewFunc(func(v ...scm.Scmer) scm.Scmer { return scm.NewBool(scm.ToBool(v[0]) && scm.ToBool(v[1])) }), false)
	if count != 4096 {
		t.Fatalf("cache scan has %d complete rows, want 4096", count)
	}
	for _, present := range seen {
		if !present {
			t.Fatal("cache scan lost an expected row")
		}
	}
}

func assertRuntimeCacheHasNoCatalogRows(t *testing.T, db *database, name string) {
	t.Helper()
	for _, relation := range catalogTableRelations {
		if shard := db.catalog.live[relation]; shard != nil {
			_, rows := catalogShardRecords(nil, shard, catalogRelationColumns(relation), []string{name})
			if len(rows) != 0 {
				t.Fatalf("runtime cache published logical catalog rows in relation %d", relation)
			}
		}
	}
}

func TestRawDotCacheConstructorPublishesRuntimeOnlyProfile(t *testing.T) {
	db, counting, cleanup := runtimeCacheSchemaFixture(t, "tcachecolumnrawprofile")
	var cache *table
	t.Cleanup(func() {
		if cache != nil {
			if atomic.LoadInt64(&cache.cacheUsers) > 0 {
				t.Error("raw constructor unexpectedly retained an active cache user; fixture preserved")
				return
			}
			GlobalCache.Remove(cache)
		}
		cleanup()
	})
	var created bool
	cache, created = CreateTable(nil, db.Name, ".grp:query:test", Cache, false)
	// A bare handle is not an indefinite use lease. Only immutable constructor
	// profile fields are inspected; no row/namespace use after eviction is required.
	if !created || cache.PersistencyMode != Cache || !cache.RuntimeOnly || cache.runtimeCacheDatabase != db ||
		cache.runtimeCacheIncarnation != db.incarnationID() || cache.RuntimeIdentity == "" {
		t.Fatal("fresh raw dot-CACHE lost its actual runtime constructor profile")
	}
	if counting.calls.Load() != 0 {
		t.Fatal("raw runtime cache constructor published durable schema")
	}
}

func TestRuntimeOnlyCacheColumnDDLAndRebuildDoNotPublishSchema(t *testing.T) {
	db, counting, cleanup := runtimeCacheSchemaFixture(t, "tcachecolumnbatch")
	var cache *table
	t.Cleanup(func() {
		if cache != nil {
			if atomic.LoadInt64(&cache.cacheUsers) > 0 {
				t.Error("query cache use did not drain; fixture preserved")
				return
			}
			GlobalCache.Remove(cache)
		}
		cleanup()
	})
	if db.schemaDirty.Load() {
		t.Fatal("fresh accepted database unexpectedly starts dirty")
	}
	catalogBackend := catalogBackendDatabase().persistence
	runtimeCacheAwaitCatalogRetirement(t, db, catalogBackend)
	tenantBefore := runtimeCacheBackendBytes(t, db.persistence)
	catalogBefore := runtimeCacheBackendBytes(t, catalogBackend)
	session := scm.NewSession()
	scm.Apply(session, scm.NewString("username"), scm.NewString("root"))
	WithQueryRequest(session, nil, 0, "runtime cache schema control", TxCursorStability,
		scm.NewFunc(func(request ...scm.Scmer) scm.Scmer {
			return scm.Apply(request[0], scm.NewString("runtime cache construction and rebuild"), scm.NewBool(false),
				scm.NewFunc(func(statement ...scm.Scmer) scm.Scmer {
					tx := scmerToTxContext(statement[0])
					// The real SCM constructor retains the unpublished carrier under
					// this actual active statement BEFORE CacheManager registration.
					created := scm.Apply(scm.Globalenv.Vars["createtable"], scm.NewString(db.Name), scm.NewString(".grp:query:test"),
						scm.NewSlice(nil), scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache")}), scm.NewBool(false), statement[0])
					cache = db.tables.Get(".grp:query:test")
					if !scm.ToBool(created) || cache == nil || !tx.queryActive.Load() || atomic.LoadInt64(&cache.cacheUsers) <= 0 || !cache.RuntimeOnly {
						t.Fatal("actual constructor did not retain the using query's cache generation")
					}
					identity := cache.RuntimeIdentity
					for i := 0; i < 32; i++ {
						if !cache.CreateColumn(nil, fmt.Sprintf("agg_%d", i), "int", nil, nil) {
							t.Fatalf("cache column %d was not created", i)
						}
					}
					names := assertRuntimeCacheColumns(t, cache)
					rows := make([][]scm.Scmer, 4096)
					for row := range rows {
						rows[row] = make([]scm.Scmer, 32)
						for column := range rows[row] {
							rows[row][column] = runtimeCacheExpectedCell(row, column)
						}
					}
					if got := cache.Insert(names, rows, nil, scm.NewNil(), false, nil); got != 4096 {
						t.Fatalf("cache INSERT wrote %d rows, want 4096", got)
					}
					assertRuntimeCacheTypedRows(t, cache, names)
					assertRuntimeCacheHasNoCatalogRows(t, db, cache.Name)
					if counting.calls.Load() != 0 || db.schemaDirty.Load() {
						t.Fatal("runtime-only column DDL published or dirtied logical schema")
					}
					assertRuntimeCacheBackendBytes(t, db.persistence, tenantBefore)
					assertRuntimeCacheBackendBytes(t, catalogBackend, catalogBefore)
					if result := RebuildTable(cache, true, false, nil); result.err != nil || !result.complete {
						t.Fatalf("cache rebuild did not complete: %v", result)
					}
					if cache.RuntimeIdentity != identity || db.tables.Get(cache.Name) != cache {
						t.Fatal("rebuild replaced the native cache identity")
					}
					assertRuntimeCacheColumns(t, cache)
					assertRuntimeCacheTypedRows(t, cache, names)
					assertRuntimeCacheHasNoCatalogRows(t, db, cache.Name)
					if counting.calls.Load() != 0 || db.schemaDirty.Load() {
						t.Fatal("runtime-only rebuild published or dirtied logical schema")
					}
					assertRuntimeCacheBackendBytes(t, db.persistence, tenantBefore)
					assertRuntimeCacheBackendBytes(t, catalogBackend, catalogBefore)
					return scm.NewBool(true)
				}))
		}))
	// Do not demand row survival after an unretained generation is evicted.
	// endStatement has joined invocation work and released its actual cache use.
	if atomic.LoadInt64(&cache.cacheUsers) > 0 {
		t.Fatal("real statement cache use survived query drain")
	}
}

func TestOrdinarySafeDDLAndRebuildStillPublishDurableSchema(t *testing.T) {
	db, counting, cleanup := runtimeCacheSchemaFixture(t, "tcachecolumndurable")
	var target *table
	t.Cleanup(func() {
		if target != nil {
			for _, shard := range target.ActiveShards() {
				GlobalCache.Remove(shard)
			}
		}
		cleanup()
	})
	before := append([]byte(nil), db.persistence.ReadSchema()...)
	target, _ = CreateTable(nil, db.Name, "ordinary_safe", Safe, false)
	if target.RuntimeOnly || !target.CreateColumn(nil, "id", "int", nil, nil) {
		t.Fatal("ordinary SAFE table lost its durable declaration profile")
	}
	target.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
	ddlWrites := counting.calls.Load()
	if ddlWrites <= 0 || bytes.Equal(before, db.persistence.ReadSchema()) {
		t.Fatal("ordinary durable DDL was suppressed with runtime-only schema")
	}
	if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("ordinary SAFE rebuild failed: %v", result)
	}
	if counting.calls.Load() <= ddlWrites || target.Count() != 1 || db.schemaDirty.Load() {
		t.Fatal("ordinary SAFE rebuild failed to checkpoint its complete row/schema")
	}
	values := ordinaryNativeResultRows(target, nil, []string{"id"})
	if len(values) != 1 || len(values[0]) != 1 || !values[0][0].IsInt() || values[0][0].Int() != 1 {
		t.Fatal("ordinary SAFE full typed row changed across rebuild")
	}
	shard := db.catalog.live[catalogTables]
	if shard == nil {
		t.Fatal("ordinary SAFE table has no native logical catalog")
	}
	_, rows := catalogShardRecords(nil, shard, catalogRelationColumns(catalogTables), []string{target.Name})
	if len(rows) != 1 {
		t.Fatal("ordinary SAFE table did not retain its logical catalog row")
	}
}
