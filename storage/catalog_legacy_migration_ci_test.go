/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func catalogMigrationExpectPanic(t *testing.T, contains string, call func()) {
	t.Helper()
	defer func() {
		failure := recover()
		if failure == nil || !strings.Contains(fmt.Sprint(failure), contains) {
			t.Errorf("expected %q refusal, got %v", contains, failure)
		}
	}()
	call()
}

// Exercise the physical loader, not just the historical-field selector. Only
// an absent predecessor file admits version0/public-JSON declaration values.
func TestCatalogLegacyColumnValueVersionPhysicalAdmission(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-column-value-admission", 0)
	db := tbl.schema
	rows := catalogRowsFromTable(tbl)
	home := catalogBackendDatabase()
	for version := 1; version <= catalogFormatVersion; version++ {
		t.Run(fmt.Sprintf("layout%d", version), func(t *testing.T) {
			persisted := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
			home.persistence.RemoveColumn(persisted.uuid.String(), "scmer_value_version")
			loaded := loadDiskShard(db, home, catalogColumns, persisted.uuid, version, true)
			read := func() {
				_, got := catalogShardRecords(nil, loaded, []string{"schema_name", "scmer_value_version"}, nil)
				if len(got) != len(tbl.Columns) {
					t.Fatalf("lost predecessor declarations: %d", len(got))
				}
				for _, row := range got {
					if row[0].String() != db.Name || !row[1].IsNil() {
						t.Fatal("absent predecessor framing did not retain implicit public JSON")
					}
				}
			}
			if version < 6 {
				read()
			} else {
				catalogMigrationExpectPanic(t, "unreadable", read)
			}
		})
	}
	// An existing but empty file is corruption even in an old catalog. The
	// compatibility source is never a recovery path for unreadable storage.
	persisted := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
	writer := home.persistence.WriteColumn(persisted.uuid.String(), "scmer_value_version")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	loaded := loadDiskShard(db, home, catalogColumns, persisted.uuid, 5, true)
	catalogMigrationExpectPanic(t, "unreadable", func() {
		catalogShardRecords(nil, loaded, []string{"scmer_value_version"}, nil)
	})
}

// Construct a layout5 declaration root: old name cells are plain strings and
// every field introduced by layout6 is physically absent. The backing scalar
// codec is independently versioned; this fixture changes no codec framing.
func TestCatalogLegacyColumnValueVersionMigratesAndRestarts(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog-column-value-migration", 1)
	tbl.CreateColumn(nil, "seed", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(29)})
	db := tbl.schema
	db.save(nil, nil)
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.schemalock.Unlock()
	root := &catalogRoot{Version: 5, Shards: make(map[string]string)}
	for i := catalogRelationID(0); i < catalogChecks; i++ {
		for _, row := range rows[i] {
			for j, field := range catalogRelations[i].columns() {
				if (i == catalogTables || i == catalogColumns) && field.column == "name" {
					name, _ := catalogNativeNameParts(json.RawMessage(row[j].String()))
					row[j] = scm.NewString(name)
				}
			}
		}
		persisted := buildDiskShard(db, i, rows[i], true)
		root.Shards[catalogRelations[i].name] = persisted.uuid.String()
		for _, field := range catalogRelations[i].columns() {
			if _, absent := catalogLegacyFieldSource(catalogRelations[i].name, field.column, 5); absent {
				persisted.home().persistence.RemoveColumn(persisted.uuid.String(), field.column)
			}
		}
	}
	legacy := stripCatalogRoot(db.persistence.ReadSchema())
	db.persistence.WriteSchema(attachCatalogRoot(legacy, root))
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	loaded := cold.GetTable(tbl.Name)
	if loaded.Columns[2].Default.Int() != 29 {
		t.Fatal("version0 declaration lost its exact numeric default")
	}
	assertSchemaCompositionRows(t, loaded, nil, []string{"id", "payload", "seed"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(29)},
	})
	cold.save(nil, nil)
	upgraded := readCatalogRoot(cold.persistence.ReadSchema())
	if upgraded.Version != catalogFormatVersion || upgraded.Shards["columns"] == root.Shards["columns"] {
		t.Fatal("migration reused a predecessor base without current framing metadata")
	}
	cold.closeTransactionLog()
	restarted := newDatabase()
	restarted.Name, restarted.persistence, restarted.srState = cold.Name, cold.persistence, COLD
	databases.Set(db.Name, restarted)
	defer restarted.closeTransactionLog()
	restarted.ensureLoaded()
	loaded = restarted.GetTable(tbl.Name)
	if loaded.Columns[2].Default.Int() != 29 {
		t.Fatal("current restart changed migrated default")
	}
	assertSchemaCompositionRows(t, loaded, nil, []string{"id", "payload", "seed"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(29)},
	})
}

func TestCatalogLegacySharedCacheInitializerUsesOriginalTransaction(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			catalogTestLegacySharedCacheInitializer(t, mode)
		})
	}
}

func catalogTestLegacySharedCacheInitializer(t *testing.T, mode TxMode) {
	base, _ := createDurabilityTestTable(t, fmt.Sprintf("catalog-cache-initializer-migration-%d", mode), 4)
	db := base.schema
	cache, _ := CreateTable(nil, db.Name, ".GROUPup_helper", Cache, false)
	for _, name := range []string{"bucket", "n", "total"} {
		cache.CreateColumn(nil, name, "INT", nil, nil)
	}
	defer GlobalCache.Remove(cache)
	cacheDocument, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(stripCatalogRoot(db.persistence.ReadSchema()), &document); err != nil {
		t.Fatal(err)
	}
	var tables map[string]json.RawMessage
	if err := json.Unmarshal(document["tables"], &tables); err != nil {
		t.Fatal(err)
	}
	tables[cache.Name] = cacheDocument
	document["tables"], _ = json.Marshal(tables)
	legacy, _ := json.Marshal(document)
	db.persistence.WriteSchema(legacy)
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	defer func() {
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
		cold.closeTransactionLog()
	}()
	cold.ensureLoaded()
	restored := cold.tables.Get(cache.Name)
	defer GlobalCache.Remove(restored)
	if restored == nil || restored.OnInit.Load() != nil || restored.RuntimeOnly || cold.catalog.rootReady.Load() {
		t.Fatal("fixture must be an accepted legacy cache before admitted-root materialization")
	}
	tx := NewTxContext(mode)
	defer tx.Rollback()
	owner, boundary := tx.transactionState, tx.schemaBoundary()
	calls := 0
	initializer := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		calls++
		actual := scmerToTxContext(args[0])
		if actual != tx || actual.transactionState != owner || actual.Mode != mode || actual.State != TxActive {
			t.Fatal("initializer lost the actual original transaction")
		}
		groups := [2]int64{}
		for _, shard := range cold.tables.Get(base.Name).ActiveShards() {
			_, values := catalogShardRecords(actual, shard, []string{"id"}, nil)
			for _, value := range values {
				id := value[0].Int()
				groups[id%2] += id
			}
		}
		restored.Insert([]string{"bucket", "n", "total"}, [][]scm.Scmer{
			{scm.NewInt(0), scm.NewInt(2), scm.NewInt(groups[0])},
			{scm.NewInt(1), scm.NewInt(2), scm.NewInt(groups[1])},
		}, nil, scm.NewNil(), false, nil)
		return scm.NewBool(true)
	})
	definitions := make([]scm.Scmer, 0, 3)
	for _, name := range []string{"bucket", "n", "total"} {
		definitions = append(definitions, scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString(name), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}))
	}
	args := []scm.Scmer{scm.NewString(db.Name), scm.NewString(cache.Name), scm.NewSlice(definitions),
		scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache"), scm.NewString("oninit"), initializer}), scm.NewBool(true), txContextScmer(tx)}
	if scm.ToBool(nativeCreateTable(args...)) || cold.tables.Get(cache.Name) != restored || calls != 1 {
		t.Fatal("legacy initializer repair replaced its generation or ran more than once")
	}
	if cold.catalog.rootReady.Load() || tx.schemaBoundary() != boundary || tx.ownsSchemaDefinitions() || !bytes.Equal(cold.persistence.ReadSchema(), legacy) {
		t.Fatal("runtime initializer repair became a user catalog decision")
	}
	tx.Rollback()
	if cold.tables.Get(cache.Name) != restored || restored.RuntimeOnly || restored.runtimeCacheDatabase != nil {
		t.Fatal("repair reclassified the legacy cache or tied its definition to rollback")
	}
	assertSchemaCompositionRows(t, restored, nil, []string{"bucket", "n", "total"}, [][]scm.Scmer{
		{scm.NewInt(0), scm.NewInt(2), scm.NewInt(6)}, {scm.NewInt(1), scm.NewInt(2), scm.NewInt(4)},
	})
	second := NewTxContext(TxACID)
	defer second.Rollback()
	args[5] = txContextScmer(second)
	if scm.ToBool(nativeCreateTable(args...)) || calls != 1 || second.ownsSchemaDefinitions() {
		t.Fatal("warm initializer changed its global runtime lifetime")
	}
}

func TestCatalogInitializerRepairDoesNotAdmitOrdinaryCatalogEdits(t *testing.T) {
	base, _ := createDurabilityTestTable(t, "catalog-initializer-no-bypass", 0)
	db := base.schema
	db.catalog.rootReady.Store(false)
	defer db.catalog.rootReady.Store(true)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	rows := db.catalogRowsLocked(nil)
	catalogMigrationExpectPanic(t, "admitted base root", func() {
		db.editCatalogLocked(tx, &rows, catalogAllRelations, nil, catalogReplace)
	})
}

func TestCatalogCacheInitializerDoesNotReclassifyDurableGeneration(t *testing.T) {
	base, _ := createDurabilityTestTable(t, "catalog-cache-engine-collision", 0)
	db := base.schema
	durable, _ := CreateTable(nil, db.Name, ".ordinary", Safe, false)
	durable.CreateColumn(nil, "id", "INT", nil, nil)
	db.catalog.rootReady.Store(false)
	defer db.catalog.rootReady.Store(true)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	calls := 0
	initializer := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		calls++
		return scm.NewBool(true)
	})
	definition := scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)})
	catalogMigrationExpectPanic(t, "admitted base root", func() {
		nativeCreateTable(scm.NewString(db.Name), scm.NewString(durable.Name), scm.NewSlice([]scm.Scmer{definition}),
			scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("cache"), scm.NewString("oninit"), initializer}), scm.NewBool(true), txContextScmer(tx))
	})
	if calls != 0 || db.tables.Get(durable.Name) != durable || durable.PersistencyMode != Safe || durable.RuntimeOnly || durable.runtimeCacheDatabase != nil ||
		len(durable.Columns) != 1 || durable.Columns[0].Name != "id" || tx.ownsSchemaDefinitions() {
		t.Fatal("cache constructor spelling changed durable generation or native admission")
	}
}

func TestStoredNativeCleanupSurvivesTransactionPortAndRepeatedReload(t *testing.T) {
	call := scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptrigger"), scm.NewString("source"), scm.NewString("dependency"), scm.NewBool(true)})
	trigger := TriggerDescription{Name: ".self_cleanup:owner:computed", Timing: AfterDropTable, IsSystem: true,
		Func: buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), call}))}
	for phase := 0; phase < 4; phase++ {
		owner := &table{Name: "owner", Columns: []*column{{Name: "computed"}}, Triggers: []TriggerDescription{trigger}}
		if err := owner.validateSystemCleanupFormats(); err != nil {
			t.Fatalf("actual native cleanup owner rejected phase %d: %v", phase, err)
		}
		removals, ok := readSystemTriggerRemovals(trigger.Func)
		if !ok || len(removals) != 1 || removals[0].schema != "source" || removals[0].name != "dependency" {
			t.Fatal("closed cleanup changed its literal dependency")
		}
		if phase == 0 {
			restorePlannerLifecycleTransaction(&trigger)
		} else {
			var restored TriggerDescription
			if err := json.Unmarshal(marshalCatalogValue(trigger), &restored); err != nil {
				t.Fatal(err)
			}
			trigger = restored
		}
	}
}

func TestStoredNativeCleanupRejectsForeignOrComputedTransactionArguments(t *testing.T) {
	for _, argument := range []scm.Scmer{
		scm.NewSymbol("session"), scm.NewString("tx"), scm.NewNthLocalVar(3),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSymbol("tx")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("newsession")}),
	} {
		call := scm.NewSlice([]scm.Scmer{scm.NewSymbol("droptrigger"), scm.NewString("source"), scm.NewString("dependency"), scm.NewBool(true), argument})
		body := buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), call}))
		if _, ok := readSystemTriggerRemovals(body); ok {
			t.Fatal("closed cleanup admitted a foreign or computed transaction binding")
		}
	}
	for _, parts := range [][]scm.Scmer{
		{scm.NewSymbol("droptrigger"), scm.NewSymbol("source"), scm.NewString("dependency"), scm.NewBool(true), scm.NewSymbol("tx")},
		{scm.NewSymbol("droptrigger"), scm.NewString("source"), scm.NewSymbol("dependency"), scm.NewBool(true), scm.NewSymbol("tx")},
		{scm.NewSymbol("droptrigger"), scm.NewString("source"), scm.NewString("dependency"), scm.NewBool(false), scm.NewSymbol("tx")},
		{scm.NewSymbol("droptrigger"), scm.NewString("source"), scm.NewString("dependency"), scm.NewBool(true), scm.NewSymbol("tx"), scm.NewNil()},
	} {
		body := buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), scm.NewSlice(parts)}))
		if _, ok := readSystemTriggerRemovals(body); ok {
			t.Fatal("closed cleanup admitted nonliteral effects or another call contract")
		}
	}
}
