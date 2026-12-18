/*
Copyright (C) 2023-2026 Launix GmbH

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.
*/

package storage

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func TestForeignKeyTriggerPersistenceOmitsRegenerableProc(t *testing.T) {
	trigger := TriggerDescription{
		Name:     "__fk_example_child_insert",
		Timing:   BeforeInsert,
		Func:     scm.NewBool(true),
		IsSystem: true,
	}
	encoded, err := json.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, persisted := fields["func"]; persisted {
		t.Fatalf("regenerable FK trigger persisted compiled Scheme code: %s", encoded)
	}
}

func TestNonRegenerableInternalTriggerPersistenceKeepsProc(t *testing.T) {
	trigger := TriggerDescription{
		Name:     ".internal_example",
		Timing:   BeforeInsert,
		Func:     scm.NewBool(true),
		IsSystem: true,
	}
	encoded, err := json.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, persisted := fields["func"]; !persisted {
		t.Fatalf("non-regenerable internal trigger lost compiled Scheme code: %s", encoded)
	}
}

func TestDropTableLifecycleTriggerMayDropAnotherTable(t *testing.T) {
	dir := t.TempDir()
	oldBasepath := Basepath
	Basepath = dir
	defer func() { Basepath = oldBasepath }()

	Init(scm.Globalenv)
	LoadDatabases()
	const databaseName = "tdroplifecycle"
	defer databases.Remove(databaseName)

	CreateDatabase(databaseName, false)
	source, _ := CreateTable(nil, databaseName, "source", Memory, false)
	CreateTable(nil, databaseName, "derived", Memory, false)
	source.AddTrigger(TriggerDescription{
		Name:     ".drop-derived",
		Timing:   AfterDropTable,
		IsSystem: true,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("droptable"),
			scm.NewString(databaseName),
			scm.NewString("derived"),
			scm.NewBool(true),
			fkTxExpr(),
		})),
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		DropTable(nil, databaseName, "source", false)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("DropTable deadlocked while an AfterDropTable trigger dropped a related table")
	}
	if GetDatabase(databaseName).GetTable("derived") != nil {
		t.Fatal("AfterDropTable trigger did not drop the related table")
	}
}

func TestDropTriggerDoesNotWaitForUnrelatedRebuild(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	CreateTable(nil, "gcdb", "first", Memory, false)
	CreateTable(nil, "gcdb", "second", Memory, false)
	tables := db.tables.GetAll()
	unrelated, owner := tables[0], tables[len(tables)-1]
	owner.AddTrigger(TriggerDescription{Name: "owned_cleanup", Timing: AfterInsert})
	// A rebuild holds this read lock while waiting for CacheManager.Remove.
	// Cleanup of a trigger on another table must not take its DDL write lock.
	unrelated.ddlMu.RLock()
	done := make(chan bool, 1)
	go func() { done <- db.dropTrigger(nil, "owned_cleanup") }()
	select {
	case removed := <-done:
		unrelated.ddlMu.RUnlock()
		if !removed {
			t.Fatal("target trigger was not removed")
		}
	case <-time.After(time.Second):
		unrelated.ddlMu.RUnlock()
		<-done // release the old implementation before failing the test
		t.Fatal("trigger cleanup waited for an unrelated rebuild DDL lock")
	}
}

func TestLanguageTriggerPersistenceKeepsOnlySourceDefinition(t *testing.T) {
	trigger := TriggerDescription{
		Name:     "source_defined",
		Timing:   BeforeInsert,
		Func:     scm.NewBool(true),
		Source:   "trigger source",
		Language: "example",
	}
	encoded, err := json.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, persisted := fields["func"]; persisted {
		t.Fatalf("source-defined trigger persisted compiled Scheme code: %s", encoded)
	}
	if string(fields["source"]) != `"trigger source"` || string(fields["language"]) != `"example"` {
		t.Fatalf("source-defined trigger lost its generic definition: %s", encoded)
	}
}

func TestLegacySQLTriggerSourceImportsIntoLanguageDefinition(t *testing.T) {
	encoded := []byte(`{"name":"legacy","timing":"before_insert","source_sql":"SET NEW.value = 1"}`)
	var trigger TriggerDescription
	if err := json.Unmarshal(encoded, &trigger); err != nil {
		t.Fatal(err)
	}
	if trigger.Source != "SET NEW.value = 1" || trigger.Language != "sql" {
		t.Fatalf("legacy SQL source imported as source=%q language=%q", trigger.Source, trigger.Language)
	}
	upgraded, err := json.Marshal(trigger)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(upgraded, &fields); err != nil {
		t.Fatal(err)
	}
	if _, legacy := fields["source_sql"]; legacy {
		t.Fatalf("upgraded trigger retained legacy source_sql field: %s", upgraded)
	}
	if string(fields["language"]) != `"sql"` {
		t.Fatalf("upgraded trigger did not persist SQL language: %s", upgraded)
	}
}

func TestPersistedKeytableTriggerWaitsForRuntimeTarget(t *testing.T) {
	original := TriggerDescription{
		Name:     ".kt_cleanup:.grp:query:test|items|AFTER DELETE",
		Timing:   AfterDelete,
		IsSystem: true,
		Acquire:  func(*TxContext) bool { return true },
	}
	encoded, err := json.Marshal(original)
	if err != nil {
		t.Fatal(err)
	}

	var restored TriggerDescription
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.acquireTarget(nil) {
		t.Fatal("persisted keytable trigger ran before its ephemeral target was rebound")
	}

	tbl := &table{Triggers: []TriggerDescription{restored}}
	if !tbl.SetTriggerTarget(original.Name, nil, func(*TxContext) bool { return true }, func() {}) {
		t.Fatal("restored keytable trigger was not reusable")
	}
	if !tbl.Triggers[0].acquireTarget(nil) {
		t.Fatal("rebound keytable trigger did not acquire its runtime target")
	}
}

func TestLegacyPersistedCacheTriggerWaitsForRuntimeTarget(t *testing.T) {
	for _, name := range []string{
		".cache:.grp:query:test:agg|scan0|items|AFTER DELETE",
		".prejoin:abc|items|after_delete",
	} {
		encoded, err := json.Marshal(map[string]any{
			"name": name, "timing": "after_delete", "is_system": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var restored TriggerDescription
		if err := json.Unmarshal(encoded, &restored); err != nil {
			t.Fatal(err)
		}
		if restored.acquireTarget(nil) {
			t.Fatalf("persisted cache trigger %s ran before its ephemeral target was rebound", name)
		}
	}
}

func TestLegacyPrejoinLifecycleKeepsOriginalTransaction(t *testing.T) {
	for _, numbered := range []bool{false, true} {
		t.Run(fmt.Sprint(numbered), func(t *testing.T) {
			source, _ := createDurabilityTestTable(t, "legacy-prejoin-tx", 1)
			db := source.schema
			var cache *table
			t.Cleanup(func() {
				if cache == nil {
					return
				}
				// The actual query defers have drained before test cleanup. On
				// failure before the original event, dispose this exact runtime
				// fixture through the SAME native retirement owner, never a body.
				GlobalCache.retireTable(cache)
				deadline := time.Now().Add(2 * time.Second)
				for {
					// Remove acknowledges AFTER the actor reclaims retired tables.
					// A negative use state plus this barrier proves this target's
					// cleanup completed, rather than merely deregistering a pointer.
					GlobalCache.Remove(cache)
					if atomic.LoadInt64(&cache.cacheUsers) < 0 {
						return
					}
					if time.Now().After(deadline) {
						t.Error("actual legacy target retirement did not finish before fixture cleanup")
						return
					}
				}
			})
			var queryTx *TxContext
			session := scm.NewSession()
			scm.Apply(session, scm.NewString("username"), scm.NewString("root"))
			WithQueryRequest(session, nil, 0, "legacy prejoin lifecycle target", TxCursorStability,
				scm.NewFunc(func(request ...scm.Scmer) scm.Scmer {
					return scm.Apply(request[0], scm.NewString("legacy prejoin target retention"), scm.NewBool(false),
						scm.NewFunc(func(statement ...scm.Scmer) scm.Scmer {
							queryTx = scmerToTxContext(statement[0])
							created := scm.Apply(scm.Globalenv.Vars["createtable"], scm.NewString(db.Name), scm.NewString(".prejoin:legacy"),
								scm.NewSlice(nil), scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache")}), scm.NewBool(false), statement[0])
							cache = db.tables.Get(".prejoin:legacy")
							if !scm.ToBool(created) || cache == nil || !queryTx.queryActive.Load() || atomic.LoadInt64(&cache.cacheUsers) <= 0 {
								t.Fatal("actual cache constructor did not retain its using query before registration")
							}
							var observed *TxContext
							cache.AddTrigger(TriggerDescription{Name: "observe-original-owner", Timing: AfterDropTable,
								Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
									observed = scmerToTxContext(args[3])
									return scm.NewNil()
								})})
							// This is the old stored procedure shape: a four-slot frame whose
							// DROP call predates the native transaction argument.
							legacy := TriggerDescription{Name: ".prejoin:legacy|items|after_drop_table", Timing: AfterDropTable, Hidden: true,
								Func: buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptable"), scm.NewString(db.Name),
									scm.NewString(cache.Name), scm.NewBool(true)}))}
							var restored TriggerDescription
							if err := json.Unmarshal(marshalCatalogValue(legacy), &restored); err != nil {
								t.Fatal(err)
							}
							restored.Func.Proc().NumberedOnly = numbered
							source.Triggers = append(source.Triggers, restored)
							cleanup := TriggerDescription{Name: ".self_cleanup:legacy", Timing: AfterDropTable, IsSystem: true,
								Func: buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"),
									scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptrigger"), scm.NewString(db.Name),
										scm.NewString(legacy.Name), scm.NewBool(true)})}))}
							var storedCleanup TriggerDescription
							if err := json.Unmarshal(marshalCatalogValue(cleanup), &storedCleanup); err != nil {
								t.Fatal(err)
							}
							storedCleanup.Func.Proc().NumberedOnly = numbered
							cache.Triggers = append(cache.Triggers, storedCleanup)
							invalidatePersistedPlannerCodeAfterLoad(source)
							invalidatePersistedPlannerCodeAfterLoad(cache)
							tx := NewTxContext(TxACID)
							defer tx.Rollback()
							tx.writeSchema(db)
							// A persisted cache header has no process-local target authority.
							// ABI restoration alone must leave this original event inert.
							unavailable := source.Triggers[0]
							borrowed := unavailable.acquireTarget(tx)
							if borrowed {
								unavailable.releaseTarget()
							}
							if unavailable.Acquire == nil || borrowed {
								t.Fatal("restored legacy prejoin acquired an unbound runtime target")
							}
							source.ExecuteTableLifecycleTriggers(AfterDropTable, tx, nil)
							if observed != nil || db.tables.Get(cache.Name) != cache || len(source.Triggers) != 1 {
								t.Fatal("unbound legacy lifecycle changed its actual cache or original callback")
							}
							// Real cache preparation rebinds the actual target and its balanced
							// native use pin; neither its name nor the old bytecode grants that pin.
							if !source.SetTriggerTarget(legacy.Name, cache, cache.acquireCacheUseForTrigger, cache.releaseCacheUse) {
								t.Fatal("legacy prejoin header was not rebound to its actual cache")
							}
							bound := source.Triggers[0]
							if bound.cacheTarget != cache || bound.Acquire == nil || bound.Release == nil {
								t.Fatal("legacy prejoin lost its actual runtime target binding")
							}
							if !bound.acquireTarget(tx) {
								t.Fatal("actual rebound legacy cache was not acquirable")
							}
							bound.releaseTarget()
							source.ExecuteTableLifecycleTriggers(AfterDropTable, tx, nil)
							if observed != tx || db.tables.Get(cache.Name) != nil || len(source.Triggers) != 0 {
								t.Fatal("legacy cleanup lost its original transaction or did not drop its derived cache")
							}
							return scm.NewBool(true)
						}))
				}))
			if cache == nil || queryTx == nil || queryTx.queryActive.Load() || atomic.LoadInt64(&cache.cacheUsers) > 0 {
				t.Fatal("legacy target query did not drain before fixture cleanup")
			}
		})
	}
}

func TestDropTriggerDoesNotHoldSchemaLockWhileWaitingForTableDDL(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "trigger-lock-order", 1)
	db := table.schema
	table.Triggers = []TriggerDescription{{Name: "items_after_drop"}}

	table.ddlMu.Lock()
	dropped := make(chan bool, 1)
	go func() { dropped <- db.dropTrigger(nil, "items_after_drop") }()

	// Give dropTrigger time to take its catalog snapshot and wait on ddlMu.
	time.Sleep(20 * time.Millisecond)
	schemaAvailable := make(chan struct{}, 1)
	go func() {
		db.schemalock.Lock()
		db.schemalock.Unlock()
		schemaAvailable <- struct{}{}
	}()

	select {
	case <-schemaAvailable:
	case <-time.After(2 * time.Second):
		table.ddlMu.Unlock()
		t.Fatal("dropTrigger held schemalock while waiting for table ddlMu")
	}

	table.ddlMu.Unlock()
	select {
	case ok := <-dropped:
		if !ok {
			t.Fatal("trigger was not removed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dropTrigger did not finish after ddlMu was released")
	}
}

func TestReadTableLockPublicationDoesNotWaitForShardReaders(t *testing.T) {
	shard := &storageShard{}
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	acquired := make(chan func(), 1)
	go func() {
		acquired <- lockTablePublicationShards([]*storageShard{shard}, false, false)
	}()

	select {
	case unlock := <-acquired:
		unlock()
	case <-time.After(2 * time.Second):
		t.Fatal("READ table lock publication waited for an existing shard reader")
	}
}

func TestSnapshotReadTableLockPublicationDoesNotDeadlockBehindQueuedWriter(t *testing.T) {
	shard := &storageShard{}
	shard.mu.RLock()

	writerAcquired := make(chan struct{})
	releaseWriter := make(chan struct{})
	go func() {
		shard.mu.Lock()
		close(writerAcquired)
		<-releaseWriter
		shard.mu.Unlock()
	}()
	// Give the writer time to queue. Go's RWMutex blocks later readers once a
	// writer is waiting, which reproduces the cache-in-a-reader lock cycle.
	time.Sleep(20 * time.Millisecond)

	readPublished := make(chan func(), 1)
	go func() {
		readPublished <- lockTablePublicationShards([]*storageShard{shard}, false, true)
	}()

	var unlockPublication func()
	blocked := false
	select {
	case unlockPublication = <-readPublished:
	case <-time.After(100 * time.Millisecond):
		blocked = true
	}
	shard.mu.RUnlock()
	<-writerAcquired
	close(releaseWriter)
	if blocked {
		unlockPublication = <-readPublished
	}
	unlockPublication()
	if blocked {
		t.Fatal("READ table lock publication deadlocked behind a queued shard writer")
	}
}

func TestWriteTableLockPublicationWaitsForShardReaders(t *testing.T) {
	shard := &storageShard{}
	shard.mu.RLock()

	acquired := make(chan func(), 1)
	go func() {
		acquired <- lockTablePublicationShards([]*storageShard{shard}, true, false)
	}()

	select {
	case unlock := <-acquired:
		unlock()
		shard.mu.RUnlock()
		t.Fatal("WRITE table lock publication passed an existing shard reader")
	case <-time.After(20 * time.Millisecond):
	}

	shard.mu.RUnlock()
	select {
	case unlock := <-acquired:
		unlock()
	case <-time.After(2 * time.Second):
		t.Fatal("WRITE table lock publication did not continue after reader release")
	}
}

func TestTriggerUnlockTemporarilyWithdrawsWriteOwnership(t *testing.T) {
	shard := &storageShard{}
	tx := NewTxContext(TxCursorStability)
	shard.mu.Lock()
	tx.EnterShardWrite(shard)

	txOwnerVisible := false
	nestedAcquired := false
	shard.runWithWriteLockReleased(tx, func() {
		txOwnerVisible = tx.HasShardWrite(shard)
		acquired := make(chan struct{}, 1)
		go func() {
			shard.mu.Lock()
			shard.mu.Unlock()
			acquired <- struct{}{}
		}()
		select {
		case <-acquired:
			nestedAcquired = true
		case <-time.After(2 * time.Second):
		}
	})

	if txOwnerVisible {
		t.Fatal("trigger callback observed stale shard write ownership")
	}
	if !nestedAcquired {
		t.Fatal("nested trigger query could not acquire the released shard lock")
	}
	if !tx.HasShardWrite(shard) {
		t.Fatal("write ownership was not restored after trigger callback")
	}
	tx.ExitShardWrite(shard)
	shard.mu.Unlock()
}

func TestForeignKeyExistenceIndexedComposite(t *testing.T) {
	Init(scm.Globalenv)
	const name = "fk_indexed_probe"
	CreateDatabase(name, true)
	defer databases.Remove(name)
	parent, _ := CreateTable(nil, name, "parent", Memory, true)
	parent.CreateColumn(nil, "a", "INT", nil, nil)
	parent.CreateColumn(nil, "b", "INT", nil, nil)
	var rows [][]scm.Scmer
	for i := 0; i < 1000; i++ {
		rows = append(rows, []scm.Scmer{scm.NewInt(int64(i)), scm.NewInt(int64(i % 7))})
	}
	rows = append(rows, []scm.Scmer{scm.NewInt(1001), scm.NewNil()})
	rows = append(rows, []scm.Scmer{scm.NewInt(1002), scm.NewInt(0)})
	parent.Insert([]string{"a", "b"}, rows, nil, scm.NewNil(), false, nil)
	for _, test := range []struct {
		values []scm.Scmer
		want   bool
	}{
		{[]scm.Scmer{scm.NewInt(999), scm.NewInt(5)}, true},
		{[]scm.Scmer{scm.NewInt(999), scm.NewInt(4)}, false},
		{[]scm.Scmer{scm.NewInt(1001), scm.NewInt(0)}, false},
		{[]scm.Scmer{scm.NewInt(1001), scm.NewNil()}, false},
		{[]scm.Scmer{scm.NewInt(1002), scm.NewInt(0)}, true},
	} {
		if got := fkExistenceCheck(nil, parent, []string{"a", "b"}, test.values); got != test.want {
			t.Fatalf("probe %v: got %v, want %v", test.values, got, test.want)
		}
	}
	shard := parent.Shards[0]
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	if len(shard.Indexes) == 0 {
		t.Fatal("foreign-key probes did not expose their equality bounds to the index engine")
	}
}

func TestForeignKeyNullableChildReferenceExemption(t *testing.T) {
	Init(scm.Globalenv)
	const name = "fk_nullable_child_probe"
	CreateDatabase(name, true)
	defer databases.Remove(name)
	parent, _ := CreateTable(nil, name, "parent", Memory, true)
	parent.CreateColumn(nil, "a", "INT", nil, nil)
	parent.CreateColumn(nil, "b", "INT", nil, nil)
	parent.Insert([]string{"a", "b"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewNil()}}, nil, scm.NewNil(), false, nil)
	check := scm.Globalenv.Vars["__fk_check_ref"]
	cols := scm.NewSlice([]scm.Scmer{scm.NewString("a"), scm.NewString("b")})
	// Any NULL component exempts a child, even if its other value is absent.
	for _, values := range [][]scm.Scmer{
		{scm.NewInt(999), scm.NewNil()},
		{scm.NewNil(), scm.NewInt(999)},
	} {
		if result := scm.Apply(check, scm.NewString(name), scm.NewString("parent"), cols,
			scm.NewSlice(values), scm.NewString("nullable_child"), scm.NewNil()); !result.IsNil() {
			t.Fatalf("nullable child admission returned %v", result)
		}
	}
	// A zero component is a real reference, not the parent's NULL component.
	defer func() {
		if recover() == nil {
			t.Fatal("zero child incorrectly matched a NULL parent")
		}
	}()
	scm.Apply(check, scm.NewString(name), scm.NewString("parent"), cols,
		scm.NewSlice([]scm.Scmer{scm.NewInt(1), scm.NewInt(0)}), scm.NewString("nullable_child"), scm.NewNil())
}

func BenchmarkForeignKeyExistenceProbe(b *testing.B) {
	Init(scm.Globalenv)
	const name = "fk_probe_benchmark"
	CreateDatabase(name, true)
	defer databases.Remove(name)
	parent, _ := CreateTable(nil, name, "parent", Memory, true)
	parent.CreateColumn(nil, "id", "INT", nil, nil)
	rows := make([][]scm.Scmer, 10000)
	for i := range rows {
		rows[i] = []scm.Scmer{scm.NewInt(int64(i))}
	}
	parent.Insert([]string{"id"}, rows, nil, scm.NewNil(), false, nil)
	parent.schema.rebuild(true, false, false, parent)
	cols := []string{"id"}
	vals := []scm.Scmer{scm.NewInt(9999)}
	for i := 0; i < 10; i++ {
		if !fkExistenceCheck(nil, parent, cols, vals) {
			b.Fatal("existing parent not found")
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !fkExistenceCheck(nil, parent, cols, vals) {
			b.Fatal("existing parent not found")
		}
	}
}

func TestBeforeUpdateReleasesLocallyAcquiredShardLock(t *testing.T) {
	for _, alreadyLocked := range []bool{false, true} {
		name := "local_lock"
		if alreadyLocked {
			name = "caller_lock"
		}
		t.Run(name, func(t *testing.T) {
			tbl := setupScanParallelTestTable(t, "tbeforeupdatelock")
			tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
			shard := tbl.ActiveShards()[0]
			called, unlocked := false, false
			tbl.AddTrigger(TriggerDescription{
				Name: "check_update_lock", Timing: BeforeUpdate,
				Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					called = true
					unlocked = shard.mu.TryLock()
					if unlocked {
						shard.mu.Unlock()
					}
					return args[1]
				}),
			})
			release := shard.GetRead(nil, false)
			defer release.Release()
			if alreadyLocked {
				shard.mu.Lock()
				defer shard.mu.Unlock()
			}
			updated := shard.UpdateFunction(0, true, alreadyLocked, nil, nil)(
				scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewInt(2)}))
			if !updated.Bool() || !called || !unlocked {
				t.Fatalf("updated=%v, trigger called=%v, shard unlocked=%v", updated.Bool(), called, unlocked)
			}
		})
	}
}

func TestBeforeUpdateForwardsTriggerValuesAfterRebuildCompletion(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "tbeforeupdateforward")
	tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
	shard := tbl.ActiveShards()[0]
	var rebuilt *storageShard
	tbl.AddTrigger(TriggerDescription{
		Name: "rebuild_during_update", Timing: BeforeUpdate,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			// Complete the successor while the source UPDATE is inside its
			// unlocked trigger. Forwarding must use NEW after trigger rewriting.
			rebuilt = shard.rebuild(true)
			newRow := scm.NewFastDictValue(1)
			newRow.Set(scm.NewString("id"), scm.NewInt(3), nil)
			return scm.NewFastDict(newRow)
		}),
	})
	release := shard.GetRead(nil, false)
	defer release.Release()
	updated := shard.UpdateFunction(0, true, false, nil, nil)(
		scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewInt(2)}))
	if !updated.Bool() || rebuilt == nil {
		t.Fatal("update did not finish across rebuild publication")
	}
	releaseNext := rebuilt.GetRead(nil, false)
	defer releaseNext.Release()
	rebuilt.mu.RLock()
	defer rebuilt.mu.RUnlock()
	var values []int
	for id := uint32(0); id < rebuilt.main_count+uint32(len(rebuilt.deltaRows())); id++ {
		if !rebuilt.deletions.Get(uint(id)) {
			values = append(values, scm.ToInt(rebuilt.rowValueByRecidLocked(id, "id", nil, nil)))
		}
	}
	if len(values) != 1 || values[0] != 3 {
		t.Fatalf("successor values = %v, want trigger-rewritten [3]", values)
	}
}

// A missing writer session is not the (also missing) WRITE-lock owner while
// another session owns READ. Cache initialization and publication rely on this.
func TestReadTableLockBlocksTransactionlessWriter(t *testing.T) {
	owner := &scm.SessionState{}
	tbl := &table{Name: "cache_source", tableLockReadOwners: map[*scm.SessionState]uint32{owner: 1}}
	tbl.tableLockState.Store(1)
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(entered)
		tbl.waitTableLock(nil, 0, true)
		close(done)
	}()
	<-entered
	select {
	case <-done:
		t.Fatal("transactionless writer bypassed an existing READ lock")
	case <-time.After(20 * time.Millisecond):
	}
	tbl.tableLockMu.Lock()
	delete(tbl.tableLockReadOwners, owner)
	tbl.tableLockState.Store(0)
	tbl.getTableLockCond().Broadcast()
	tbl.tableLockMu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not resume after releasing READ lock")
	}
}

// Cache eviction runs on the only CacheManager worker. A rebuild of the
// dependency owner may hold ddlMu while waiting for that same worker.
func TestKeytableEvictionDoesNotWaitForDependencyRebuild(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	source, _ := CreateTable(nil, "gcdb", "source", Memory, false)
	target, _ := CreateTable(nil, "gcdb", ".eviction_target", Cache, false)
	source.CreateColumn(nil, "id", "int", nil, nil)
	target.CreateColumn(nil, "cached", "int", nil, nil)
	db.schemalock.Lock()
	target.registerComputeTriggersWithRefs("cached", scm.NewNil(), []scanJoinInfo{{schema: "gcdb", table: "source"}}, computeSources{})
	db.schemalock.Unlock()
	if len(source.Triggers) == 0 || len(target.GetTriggers(AfterDropTable, nil, nativeAllTriggers, nil)) == 0 {
		t.Fatal("fixture has no dependency/self-cleanup triggers")
	}
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	source.ddlMu.RLock()
	done := make(chan bool, 1)
	go func() { done <- keytableCleanup(target, nil) }()
	select {
	case ok := <-done:
		source.ddlMu.RUnlock()
		if !ok {
			t.Fatal("idle cache could not be evicted during source rebuild")
		}
	case <-time.After(time.Second):
		source.ddlMu.RUnlock()
		<-done
		t.Fatal("CacheManager eviction waits for dependency owner's rebuild DDL lock")
	}
	if db.GetTable(source.Name) != source || db.GetTable(target.Name) != nil {
		t.Fatal("eviction removed a source table or retained its target")
	}
	if len(source.Triggers) != 0 {
		t.Fatal("eviction retained dependency triggers")
	}
}

func TestKeytableEvictionDefersBusyDependencyWithoutPartialCleanup(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	first, _ := CreateTable(nil, "gcdb", "first", Memory, false)
	second, _ := CreateTable(nil, "gcdb", "second", Memory, false)
	target, _ := CreateTable(nil, "gcdb", ".busy_target", Cache, false)
	for _, source := range []*table{first, second} {
		source.AddTrigger(TriggerDescription{Name: "dependency", cacheTarget: target})
	}
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	first.mu.Lock()
	done := make(chan bool, 1)
	go func() { done <- keytableCleanup(target, nil) }()
	select {
	case ok := <-done:
		first.mu.Unlock()
		if ok {
			t.Fatal("busy dependency authorized eviction")
		}
	case <-time.After(time.Second):
		first.mu.Unlock()
		<-done
		t.Fatal("cache cleanup blocked on a source mutex")
	}
	if db.GetTable(target.Name) != target || len(first.Triggers) != 1 || len(second.Triggers) != 1 {
		t.Fatal("failed eviction partially removed the cache or its dependencies")
	}
	if !target.acquireCacheUse() {
		t.Fatal("failed eviction left target retired")
	}
	target.releaseCacheUse()
	if !keytableCleanup(target, nil) || len(first.Triggers) != 0 || len(second.Triggers) != 0 {
		t.Fatal("retry did not release target and dependencies")
	}
}

func TestKeytableEvictionPreservesReplacementAndDoesNotRunDDL(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	source, _ := CreateTable(nil, "gcdb", "source", Memory, false)
	old, _ := CreateTable(nil, "gcdb", ".rebound_target", Cache, false)
	newTarget := &table{Name: old.Name, schema: db, PersistencyMode: Cache}
	source.AddTrigger(TriggerDescription{Name: "rebound", cacheTarget: old})
	source.SetTriggerTarget("rebound", newTarget, newTarget.acquireCacheUseForTrigger, newTarget.releaseCacheUse)
	source.AddTrigger(TriggerDescription{Name: "old_only", cacheTarget: old})
	called := false
	old.AddTrigger(TriggerDescription{Name: "must_not_execute", Timing: AfterDropTable,
		Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { called = true; return scm.NewNil() })})
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	if !keytableCleanup(old, nil) {
		t.Fatal("old target was not evicted")
	}
	if called {
		t.Fatal("eviction ran a lifecycle callback")
	}
	if len(source.Triggers) != 1 || source.Triggers[0].cacheTarget != newTarget {
		t.Fatal("name-based cleanup removed the replacement target's dependency")
	}
	if !source.Triggers[0].acquireTarget(nil) {
		t.Fatal("replacement target is not usable")
	}
	source.Triggers[0].releaseTarget()
	if keytableCleanup(source, nil) || db.GetTable(source.Name) != source {
		t.Fatal("eviction accepted a non-cache user table")
	}
}

// Cache eviction must not route through persistence, even for an empty shard.
type cacheEvictionPersistenceProbe struct {
	PersistenceEngine
	deletions int
}

func (p *cacheEvictionPersistenceProbe) RemoveColumn(string, string) { p.deletions++ }
func (p *cacheEvictionPersistenceProbe) RemoveLog(string)            { p.deletions++ }

func TestKeytableEvictionDoesNotDeleteDiskFiles(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	target, _ := CreateTable(nil, "gcdb", ".no_disk_cleanup", Cache, false)
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	probe := &cacheEvictionPersistenceProbe{PersistenceEngine: db.persistence}
	db.persistence = probe
	defer func() { db.persistence = probe.PersistenceEngine }()
	if !keytableCleanup(target, nil) {
		t.Fatal("cache eviction failed")
	}
	if probe.deletions != 0 {
		t.Fatalf("eviction issued %d disk deletions", probe.deletions)
	}
}

func TestKeytableEvictionKeepsLiveDependentInvalidationPath(t *testing.T) {
	defer setupGCTest(t)()
	CreateDatabase("gcdb", false)
	db := GetDatabase("gcdb")
	intermediate, _ := CreateTable(nil, "gcdb", ".intermediate", Cache, false)
	consumer, _ := CreateTable(nil, "gcdb", ".consumer", Cache, false)
	intermediate.AddTrigger(TriggerDescription{Name: "invalidate_consumer", cacheTarget: consumer})
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	if keytableCleanup(intermediate, nil) {
		t.Fatal("eviction disconnected a live dependent's invalidation path")
	}
	if db.GetTable(intermediate.Name) != intermediate || len(intermediate.Triggers) != 1 {
		t.Fatal("rejected eviction modified the dependency graph")
	}
	if !keytableCleanup(consumer, nil) || !keytableCleanup(intermediate, nil) {
		t.Fatal("cache dependency leaves could not be evicted in order")
	}
}

func TestForeignKeyTriggerRestoresFinalValuePriority(t *testing.T) {
	oldBasepath := Basepath
	defer func() { Basepath = oldBasepath }()
	for _, mode := range []foreignKeyMode{RESTRICT, CASCADE, SETNULL} {
		Basepath = t.TempDir()
		Init(scm.Globalenv)
		const name = "fk_final_value_priority_upgrade"
		defer databases.Remove(name)
		CreateDatabase(name, true)
		db := GetDatabase(name)
		parent, _ := CreateTable(nil, name, "parent", Memory, true)
		child, _ := CreateTable(nil, name, "child", Memory, true)
		parent.CreateColumn(nil, "id", "INT", nil, nil)
		child.CreateColumn(nil, "p", "INT", nil, nil)
		parent.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
		fk := foreignKey{Id: "final_value", Tbl1: "child", Cols1: []string{"p"}, Tbl2: "parent", Cols2: []string{"id"}, Updatemode: mode, Deletemode: RESTRICT}
		child.Foreign = []foreignKey{fk}
		parent.Foreign = []foreignKey{fk}
		installFKTriggers(db, child, parent, fk)
		child.AddTrigger(TriggerDescription{
			Name: "user_mutates_reference", Timing: BeforeInsert, Priority: 0,
			Func: buildFKProc(scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("set_assoc"), scm.NewSymbol("NEW"), scm.NewString("p"), scm.NewInt(99),
			})),
		})
		// Decode genuinely serialized legacy priorities, not merely restart a
		// schema written with this binary's already corrected trigger ordering.
		for _, tbl := range []*table{child, parent} {
			legacy := append([]TriggerDescription(nil), tbl.Triggers...)
			for i := range legacy {
				if legacy[i].IsSystem {
					legacy[i].Priority = -100
				}
			}
			encoded, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			var restored []TriggerDescription
			if err := json.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			tbl.mu.Lock()
			tbl.Triggers = nil
			tbl.mu.Unlock()
			for _, trigger := range restored {
				tbl.AddTrigger(trigger)
			}
		}
		if first := child.GetTriggers(BeforeInsert, nil, nativeAllTriggers, nil)[0]; first.Priority != -100 {
			t.Fatal("fixture did not restore the earlier FK-before-user ordering")
		}
		rebuildFKTriggersAfterLoad(db)
		triggers := child.GetTriggers(BeforeInsert, nil, nativeAllTriggers, nil)
		if len(triggers) != 2 || triggers[0].Name != "user_mutates_reference" || triggers[0].Priority != 0 || triggers[1].Priority != 100 {
			t.Fatalf("regenerated child priority did not preserve user-before-FK order: %v", triggers)
		}
		for _, timing := range []TriggerTiming{BeforeUpdate, BeforeDelete} {
			for _, trigger := range parent.GetTriggers(timing, nil, nativeAllTriggers, nil) {
				if trigger.Priority != 100 {
					t.Fatalf("regenerated parent BEFORE priority: %v", trigger)
				}
			}
		}
		if mode != RESTRICT {
			if triggers := parent.GetTriggers(AfterUpdate, nil, nativeAllTriggers, nil); len(triggers) != 1 || triggers[0].Priority != -100 {
				t.Fatal("regeneration changed the existing AFTER cascade/set-null ordering")
			}
		}
		var caught any
		func() {
			defer func() { caught = recover() }()
			child.Insert([]string{"p"}, [][]scm.Scmer{{scm.NewInt(1)}}, nil, scm.NewNil(), false, nil)
		}()
		if !strings.Contains(fmt.Sprint(caught), "foreign key constraint final_value failed") || child.CountExact() != 0 {
			t.Fatalf("restored final-value check did not reject orphan: %v", caught)
		}
		databases.Remove(name)
	}
}

func TestForeignKeyRejectsDifferentSchemaOwners(t *testing.T) {
	Init(scm.Globalenv)
	child := &table{schema: &database{Name: "child_owner"}, Name: "child"}
	parent := &table{schema: &database{Name: "parent_owner"}, Name: "parent"}
	var failure any
	func() {
		defer func() { failure = recover() }()
		scm.Apply(scm.Globalenv.Vars["createforeignkey"], NewTableScmer(child), scm.NewString("fk"),
			showStringSlice([]string{"id"}), NewTableScmer(parent), showStringSlice([]string{"id"}),
			scm.NewString("restrict"), scm.NewString("restrict"))
	}()
	if failure == nil || fmt.Sprint(failure) != "foreign key endpoints must belong to the same schema" {
		t.Fatalf("expected endpoint ownership error, got %v", failure)
	}
	if len(child.Foreign) != 0 || len(parent.Foreign) != 0 || len(child.Triggers) != 0 || len(parent.Triggers) != 0 {
		t.Fatal("rejected FK changed an endpoint")
	}
}

// A lifecycle callback may retire dependent columns on the same source table.
// Its DDL rights must end before invoking arbitrary dependency maintenance.
func TestDropColumnLifecycleReleasesDDLOwnership(t *testing.T) {
	for _, migration := range []bool{false, true} {
		t.Run(fmt.Sprint(migration), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "tdroplifecycle", 0)
			called, unlocked := false, false
			tbl.AddTrigger(TriggerDescription{Name: "check_ddl_owner", Timing: AfterDropColumn,
				Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					called = true
					unlocked = tbl.ddlMu.TryLock()
					if unlocked {
						tbl.ddlMu.Unlock()
					}
					return scm.NewNil()
				})})
			if migration {
				tbl.dropColumnForMigration(nil, "payload", scm.NewNil(), false, nil)
			} else {
				tbl.DropColumn(nil, "payload", scm.NewNil(), nil)
			}
			if !called || !unlocked {
				t.Fatalf("DROP lifecycle ran under DDL ownership: called=%v unlocked=%v", called, unlocked)
			}
		})
	}
}

func TestTriggerCompilationConcurrentSchemaSnapshot(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "t_trigger_compilation_snapshot")
	const count = 128
	const source = "(lambda (OLD NEW) NEW)"
	for i := 0; i < count; i++ {
		tbl.AddTrigger(TriggerDescription{
			Name: fmt.Sprintf("lazy_%d", i), Timing: BeforeUpdate,
			Language: "scheme", Source: source,
			FuncPlan: scm.Read("lazy snapshot trigger", source, true),
		})
	}
	start, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		<-start
		tbl.GetTriggers(BeforeUpdate, nil, nativeAllTriggers, nil)
	}()
	defer func() { <-done }()
	close(start)
	for i := 0; i < 64; i++ {
		encoded, err := json.Marshal(tbl)
		if err != nil {
			t.Fatal(err)
		}
		var saved struct{ Triggers []map[string]json.RawMessage }
		if err := json.Unmarshal(encoded, &saved); err != nil {
			t.Fatal(err)
		}
		if len(saved.Triggers) != count {
			t.Fatalf("schema lost trigger declarations: %d", len(saved.Triggers))
		}
		for _, trigger := range saved.Triggers {
			if string(trigger["source"]) != `"`+source+`"` || trigger["func"] != nil {
				t.Fatalf("compiled runtime state replaced the durable definition: %s", encoded)
			}
		}
	}
}
