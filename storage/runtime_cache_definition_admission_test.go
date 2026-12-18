/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"fmt"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func TestCanonicalRuntimeCacheAdmissionIgnoresUnrelatedUserDDL(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			public, _ := createDurabilityTestTable(t, "runtime-cache-definition-admission", 0)
			db := public.schema
			create := func(name string, tx *TxContext) bool {
				column := scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)})
				initialize := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					cache := db.tables.Get(name)
					if cache == nil || !cache.RuntimeOnly {
						panic("cache initializer lost its published native generation")
					}
					cache.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil, nil)
					return scm.NewBool(true)
				})
				options := scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache"), scm.NewString("oninit"), initialize})
				return nativeCreateTable(scm.NewString(db.Name), scm.NewString(name), scm.NewSlice([]scm.Scmer{column}), options, scm.NewBool(true), txContextScmer(tx)).Bool()
			}
			warm := ".runtime-cache-existing"
			fresh := ".runtime-cache-new"
			native := ".runtime-cache-native-new"
			if !create(warm, nil) {
				t.Fatal("warm native cache was not created")
			}
			warmTable := db.tables.Get(warm)
			owner := NewTxContext(mode)
			defer func() {
				if owner.State == TxActive {
					owner.Rollback()
				}
			}()
			public.AlterColumn(owner, "payload", "comment", scm.NewString("pending unrelated user DDL"))
			if !owner.hasSchemaWriter(db) {
				t.Fatal("control did not retain the actual original user-DDL writer")
			}
			reader := NewTxContext(mode)
			defer func() {
				if reader.State == TxActive {
					reader.Rollback()
				}
			}()
			id, epoch := reader.ID, reader.SnapshotEpoch
			decision := reader.catalogIdentity.Load()
			before := reader.CreateSavepoint()
			finished := make(chan any, 1)
			go func() {
				defer func() { finished <- recover() }()
				reader.beginQuery(nil, 1, "native canonical cache setup")
				defer reader.endQuery(1)
				if db.GetTableForTx(warm, false, reader) != warmTable {
					panic("native runtime-cache lookup selected a different generation")
				}
				resolved := scm.Apply(scm.Globalenv.Vars["table"], scm.NewString(db.Name), scm.NewBool(false), scm.NewString(warm), scm.NewBool(false), txContextScmer(reader))
				address := warmTable.nativeAddress(reader)
				addressed := scm.Apply(scm.Globalenv.Vars["table"], scm.NewString(db.Name), scm.NewBool(false), address, scm.NewBool(false), txContextScmer(reader))
				if TableFromScmer(resolved) != warmTable || TableFromScmer(addressed) != warmTable || create(warm, reader) || !create(fresh, reader) {
					panic("SCM cache resolver/existence/new constructor lost canonical identity")
				}
				nativeTable, made := CreateTable(reader, db.Name, native, Cache, true)
				if !made || !nativeTable.RuntimeOnly || !nativeTable.CreateColumn(reader, "id", "INT", nil, nil) {
					panic("native Go cache factory did not publish its independent runtime owner")
				}
				nativeTable.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(7)}}, nil, scm.NewNil(), false, nil, nil)
				freshTable := db.tables.Get(fresh)
				for _, declaration := range []struct {
					name    string
					options scm.Scmer
				}{
					{"base", scm.NewSlice(nil)},
					{"derived", scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true)})},
				} {
					created := scm.Apply(scm.Globalenv.Vars["createcolumn"], NewTableScmer(freshTable), scm.NewString(declaration.name), scm.NewString("INT"), scm.NewSlice(nil), declaration.options, scm.NewSlice(nil), scm.NewNil(), txContextScmer(reader))
					if !created.Bool() {
						panic("SCM runtime base/temp column could not be prepared")
					}
				}
				reader.RollbackToSavepoint(before)
				if len(freshTable.columnNamesForTx(reader).declarations) != 3 {
					panic("user savepoint rewind removed globally owned cache columns")
				}
				for _, cache := range []*table{warmTable, freshTable, nativeTable} {
					_, rows := catalogShardRecords(reader, cache.ActiveShards()[0], []string{"id"}, nil)
					if len(rows) != 1 || rows[0][0].Int() != 7 {
						panic("cache row input changed while unrelated user DDL remained pending")
					}
				}
				if reader.ID != id || reader.SnapshotEpoch != epoch || reader.Mode != mode || reader.schemaLease(db) != nil || reader.shards.Load() != nil || reader.catalogIdentity.Load() != decision || reader.catalogCommit != nil || reader.decisionStarted {
					panic("cache setup changed the original transaction or joined user schema/row journals")
				}
			}()
			select {
			case failure := <-finished:
				if failure != nil {
					t.Fatalf("cache setup failed with actual user-DDL writer held: %v", failure)
				}
			case <-time.After(2 * time.Second):
				// Join the failing original implementation before returning; this
				// bound does not discard a blocked reader or weaken result checks.
				owner.Rollback()
				select {
				case <-finished:
				case <-time.After(2 * time.Second):
					t.Fatal("cache reader did not drain after releasing user DDL")
				}
				t.Fatal("canonical cache setup waited on unrelated user-DDL ownership")
			}
			reader.Rollback()
			owner.Rollback()
			for _, name := range []string{warm, fresh, native} {
				cache := db.sharedRuntimeCache(scm.NewString(name), nil)
				if cache == nil || cache.creator.Load() != nil || cache.CreatorTxID != "" {
					t.Fatal("canonical cache lifetime was attached to the first using transaction")
				}
				_, rows := catalogShardRecords(nil, cache.ActiveShards()[0], []string{"id"}, nil)
				if len(rows) != 1 || rows[0][0].Int() != 7 {
					t.Fatal("first transaction rollback removed globally initialized cache rows")
				}
			}
		})
	}
}

func TestSharedRuntimeCacheAdmissionRequiresRegisteredIndependentIdentity(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "runtime-cache-admission-negative", 0)
	db := public.schema
	for _, test := range []struct {
		name string
		mode PersistencyMode
		edit func(*table)
	}{
		{".durable", Safe, func(*table) {}},
		{".legacy-cache", Cache, func(v *table) { v.runtimeCacheDatabase = nil }},
		{".runtime-memory", Memory, func(v *table) { v.RuntimeOnly = true }},
		{".private-cache", Cache, func(v *table) { v.RuntimeOnly, v.Ephemeral = true, true }},
		{".scoped-cache", Cache, func(v *table) { v.RuntimeOnly, v.ScopedSchema = true, true }},
		{".pending-cache", Cache, func(v *table) { v.RuntimeOnly, v.CreatorTxID = true, "pending-native-owner" }},
		{".retired-cache", Cache, func(v *table) { v.RuntimeOnly = true; v.retired.Store(true) }},
		{".wrong-incarnation", Cache, func(v *table) { v.RuntimeOnly, v.runtimeCacheIncarnation = true, "obsolete" }},
		{".wrong-owner", Cache, func(v *table) { v.RuntimeOnly, v.runtimeCacheDatabase = true, newDatabase() }},
	} {
		candidate := db.newTable(test.name, test.mode)
		// Exercise every negative guard independently of the constructor stamp.
		candidate.runtimeCacheDatabase, candidate.runtimeCacheIncarnation = db, db.incarnationID()
		test.edit(candidate)
		db.tables.Set(test.name, candidate)
		if db.sharedRuntimeCache(scm.NewString(test.name), nil) != nil {
			t.Fatalf("%s acquired global-cache authority from a spelling/flag", test.name)
		}
		db.tables.Remove(test.name)
	}
	if db.sharedRuntimeCache(scm.NewString(public.Name), nil) != nil || db.sharedRuntimeCache(scm.NewString(".absent"), nil) != nil {
		t.Fatal("ordinary or missing table bypassed declaration admission")
	}
}

func TestRuntimeCacheInputRejectsInPlaceDatabaseIncarnationReplacement(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "runtime-cache-incarnation-admission", 0)
	db := public.schema
	cache, made := CreateTable(nil, db.Name, ".runtime-incarnation", Cache, true)
	if !made || db.sharedRuntimeCache(scm.NewString(cache.Name), nil) != cache {
		t.Fatal("actual native cache constructor did not mint its owner")
	}
	previous := db.incarnation.Load()
	replacement := "6f380ed9-a692-465f-bdcc-0e3ad03f394c"
	db.incarnation.Store(&replacement)
	defer db.incarnation.Store(previous)
	if db.sharedRuntimeCache(scm.NewString(cache.Name), nil) != nil {
		t.Fatal("old cache acquired runtime authority in the replacement incarnation")
	}
	requirePanic(t, func() { cache.bindColumnInput(nil) })
	db.incarnation.Store(previous)
	if db.sharedRuntimeCache(scm.NewString(cache.Name), nil) != cache {
		t.Fatal("restored native incarnation did not retain the same cache owner")
	}
}

// The first caller may be a peer preparing a schema while SQL readers open
// ordinary tables. Even rejecting the runtime-cache path reads the directory
// that the cold loader replaces. Exercise that actual publication under -race.
func TestTableBuiltinJoinsColdDirectoryPublication(t *testing.T) {
	_, cold, _, _ := canonicalBootLegacyFixture(t)
	resolve := scm.Globalenv.Vars["table"]
	start := make(chan struct{})
	const readers = 8
	results := make(chan *table, readers)
	loaded := make(chan struct{})
	go func() {
		<-start
		cold.ensureLoaded()
		close(loaded)
	}()
	for range readers {
		go func() {
			<-start
			value := scm.Apply(resolve, scm.NewString(cold.Name), scm.NewBool(false),
				scm.NewString("items"), scm.NewBool(false), scm.NewNil())
			results <- TableFromScmer(value)
		}()
	}
	close(start)
	<-loaded
	want := cold.tables.Get("items")
	for range readers {
		if got := <-results; got == nil || got != want || got.schema != cold {
			t.Error("table lookup did not observe the installed cold generation")
		}
	}
}
