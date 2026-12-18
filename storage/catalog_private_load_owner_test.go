/*
	Copyright (C) 2026 Carl-Philip Haensch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func catalogPrivatePublishedCut(db *database) (cut [catalogRelationCount]*storageShard) {
	for i, relation := range systemSchemaTables {
		for _, shard := range relation.activeTopology().shards {
			if shard != nil && shard.catalogOwner == db.Name {
				cut[i] = shard
			}
		}
	}
	return
}

func TestCatalogPrivateRootlessAndCurrentLoadsPreservePublishedOwner(t *testing.T) {
	for _, profile := range []struct{ native, snapshot bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		native := profile.native
		name := "private_legacy_load"
		if native {
			name = "private_current_load"
		}
		if profile.snapshot {
			name += "_snapshot"
		}
		t.Run(name, func(t *testing.T) {
			table, _ := createDurabilityTestTable(t, name, 1)
			db := table.schema
			stored := db.persistence.ReadSchema()
			document := stored
			if !native {
				document = stripCatalogRoot(stored)
			}
			cut := catalogPrivatePublishedCut(db)
			private := newDatabase()
			private.Name, private.srState = db.Name, COLD
			private.persistence = clusterSchemaView{db.persistence, document}
			defer private.closeTransactionLog()
			if profile.snapshot {
				private.loadOnce.Do(func() { private.initializeSchemaSnapshot(document, true, catalogNamespacePrivate) })
			} else {
				private.ensureLoaded()
			}
			if GetDatabase(db.Name) != db || catalogPrivatePublishedCut(db) != cut || !bytes.Equal(db.persistence.ReadSchema(), stored) {
				t.Fatal("private load published a namespace, native cut or checkpoint")
			}
			before, _ := json.Marshal(db)
			after, _ := json.Marshal(private)
			if !reflect.DeepEqual(normalizedSchemaJSON(t, before), normalizedSchemaJSON(t, after)) {
				t.Fatal("private load changed complete declarations")
			}
			for i, shard := range private.catalog.live {
				if shard == nil || shard.catalogOwner != db.Name || shard.t != systemSchemaTables[i] {
					t.Fatal("private load lost its complete native rows")
				}
				if native {
					if private.catalog.committed[i] == nil || private.catalog.committed[i].uuid != db.catalog.committed[i].uuid {
						t.Fatal("rooted load lost its actual committed generation")
					}
				} else if !shard.catalogPrivate.Load() || shard.coherence.Load() != nil || private.catalog.committed[i] != nil {
					t.Fatal("private legacy RAM rows acquired public or durable authority")
				}
			}
			if private.catalog.rootReady.Load() != native {
				t.Fatal("root admission was confused with namespace publication")
			}
		})
	}
}

func TestCatalogInstallSchemaPublishesOnlyAcceptedReplacement(t *testing.T) {
	for _, native := range []bool{false, true} {
		name := "install_private_legacy"
		if native {
			name = "install_private_current"
		}
		t.Run(name, func(t *testing.T) {
			table, _ := createDurabilityTestTable(t, name, 1)
			db := table.schema
			stored := db.persistence.ReadSchema()
			document := stored
			if !native {
				document = stripCatalogRoot(stored)
			}
			before, _ := json.Marshal(db)
			r := replicaRecoveryFixture()
			if err := r.installSchema(r.id, db.Name, db.persistence, document, false); err != nil {
				t.Fatal(err)
			}
			if GetDatabase(db.Name) != db || db.tables.Get(table.Name) != table {
				t.Fatal("replacement preparation stole the current runtime owner")
			}
			after, _ := json.Marshal(db)
			if !reflect.DeepEqual(normalizedSchemaJSON(t, before), normalizedSchemaJSON(t, after)) {
				t.Fatal("accepted install changed complete unchanged declarations")
			}
			cut := catalogPrivatePublishedCut(db)
			for i, shard := range db.catalog.live {
				if cut[i] != shard || shard.catalogPrivate.Load() {
					t.Fatal("accepted installation did not publish its actual native cut")
				}
			}
			// The existing checkpoint owner must persist RAM legacy composition,
			// not publish UUIDs for files that have never been written.
			db.save(nil, nil)
			if readCatalogRoot(db.persistence.ReadSchema()) == nil {
				t.Fatal("accepted install did not retain its native checkpoint")
			}
			reloaded := newDatabase()
			reloaded.Name, reloaded.persistence, reloaded.srState = db.Name, db.persistence, COLD
			defer reloaded.closeTransactionLog()
			reloaded.ensureLoaded()
			restarted, _ := json.Marshal(reloaded)
			if !reflect.DeepEqual(normalizedSchemaJSON(t, after), normalizedSchemaJSON(t, restarted)) {
				t.Fatal("checkpoint/restart lost installed declarations")
			}
		})
	}
}

func TestCatalogStaleEditorRejectsBeforeAnyNamespacePublication(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "stale_private_editor", 0)
	db := table.schema
	cut := catalogPrivatePublishedCut(db)
	stored := append([]byte(nil), db.persistence.ReadSchema()...)
	rows := db.catalogRowsLocked(nil)
	for _, explicit := range []bool{false, true} {
		stale := newDatabase()
		stale.Name, stale.persistence, stale.srState = db.Name, db.persistence, COLD
		stale.schemaInitializing.Store(true) // A phase boolean is not edit authority.
		stale.catalog.rootReady.Store(true)
		var tx *TxContext
		if explicit {
			tx = NewTxContext(TxACID)
			defer tx.Rollback()
		}
		func() {
			defer func() {
				failure := recover()
				if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual tenant relation generation") {
					t.Fatalf("stale editor was not refused by its actual namespace owner: %v", failure)
				}
			}()
			stale.editCatalogLocked(tx, &rows, catalogAllRelations, nil, catalogReplace)
		}()
		if GetDatabase(db.Name) != db || catalogPrivatePublishedCut(db) != cut || !bytes.Equal(stored, db.persistence.ReadSchema()) {
			t.Fatal("stale refusal poisoned the current namespace")
		}
		for _, shard := range stale.catalog.live {
			if shard != nil {
				t.Fatal("stale editor created a relation before admission")
			}
		}
	}
}

// Inspect the single-owner cache ledger only while its worker is stopped.
// Remove deregisters a pointer without invoking a private clone's cleanup.
func privateLoadCacheLedger(t *testing.T, check func(map[any]*softItem)) {
	t.Helper()
	GlobalCache.Stop()
	defer resumeOwnershipTestCache()
	check(GlobalCache.itemMap)
}

func TestCatalogPrivateCacheLoadDefersRegistrationUntilActualAdoption(t *testing.T) {
	base, _ := createDurabilityTestTable(t, "private_cache_adoption", 0)
	db := base.schema
	GlobalCache.Init(1<<30, 1<<30, 0)
	prototype, _ := CreateTable(nil, db.Name, ".cache:private_adoption", Cache, false)
	prototype.CreateColumn(nil, "id", "INT", nil, nil)
	cacheDocument, err := json.Marshal(prototype)
	if err != nil {
		t.Fatal(err)
	}
	DropTable(nil, db.Name, prototype.Name, false)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(stripCatalogRoot(db.persistence.ReadSchema()), &document); err != nil {
		t.Fatal(err)
	}
	var tables map[string]json.RawMessage
	if err := json.Unmarshal(document["tables"], &tables); err != nil {
		t.Fatal(err)
	}
	tables[prototype.Name] = cacheDocument
	document["tables"], _ = json.Marshal(tables)
	legacy, _ := json.Marshal(document)
	private := newDatabase()
	private.Name, private.persistence, private.srState = db.Name, clusterSchemaView{db.persistence, legacy}, COLD
	defer private.closeTransactionLog()
	private.ensureLoaded()
	clone := private.tables.Get(prototype.Name)
	if clone == nil || !clone.isEphemeralQueryTable() || db.tables.Get(prototype.Name) != nil {
		t.Fatal("fixture did not privately reconstruct its legacy CACHE declaration")
	}
	defer GlobalCache.Remove(clone)
	privateLoadCacheLedger(t, func(items map[any]*softItem) {
		if items[clone] != nil || items[prototype] != nil {
			t.Fatal("private cache load registered a clone or revived its dropped prototype")
		}
		for pointer := range items {
			if candidate, ok := pointer.(*table); ok && candidate.schema == private {
				t.Fatal("a private cache table entered the global lifecycle owner")
			}
		}
	})
	r := replicaRecoveryFixture()
	if err := r.installSchema(r.id, db.Name, db.persistence, legacy, false); err != nil {
		t.Fatal(err)
	}
	adopted := db.tables.Get(prototype.Name)
	if adopted == nil || adopted == clone || adopted == prototype || adopted.schema != db {
		t.Fatal("install did not adopt its own fully initialized CACHE generation")
	}
	defer GlobalCache.Remove(adopted)
	var registered *softItem
	privateLoadCacheLedger(t, func(items map[any]*softItem) {
		registered = items[adopted]
		if registered == nil || registered.evictType != TypeTempKeytable || items[clone] != nil || items[prototype] != nil {
			t.Fatal("accepted cache registration has the wrong actual generation")
		}
	})
	// A native metadata reinstallation retains the actual CACHE descriptor.
	// Its private replacement must neither register itself nor reset this
	// existing pointer's registration/lifetime as duplicate work.
	db.save(nil, nil)
	if err := r.installSchema(r.id, db.Name, db.persistence, db.persistence.ReadSchema(), false); err != nil {
		t.Fatal(err)
	}
	if db.tables.Get(prototype.Name) != adopted {
		t.Fatal("native metadata refresh replaced its retained CACHE generation")
	}
	privateLoadCacheLedger(t, func(items map[any]*softItem) {
		if items[adopted] != registered {
			t.Fatal("retained cache was redundantly registered")
		}
		for pointer := range items {
			if candidate, ok := pointer.(*table); ok && candidate.Name == prototype.Name && candidate.schema.Name == db.Name && candidate != adopted {
				t.Fatal("discarded cache clone remained globally registered")
			}
		}
	})
}

func TestLegacyOptionalCatalogRelationsStayUncommittedUntilCheckpoint(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "legacy_optional_constructor", 0)
	db := table.schema
	rows := db.catalogRowsLocked(nil)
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
	cut := catalogPrivatePublishedCut(db)
	private := newDatabase()
	private.Name, private.persistence, private.srState = db.Name, db.persistence, COLD
	private.initializeTransactionLog()
	defer private.closeTransactionLog()
	if _, err := private.loadCatalogDocument(root, true, catalogNamespacePrivate); err != nil {
		t.Fatal(err)
	}
	if catalogPrivatePublishedCut(db) != cut {
		t.Fatal("private predecessor decode published optional RAM rows")
	}
	for i := catalogChecks; i < catalogRelationCount; i++ {
		shard := private.catalog.live[i]
		if shard == nil || !shard.catalogPrivate.Load() || shard.coherence.Load() != nil || private.catalog.committed[i] != nil {
			t.Fatal("absent predecessor relation acquired committed or public provenance")
		}
	}
	// The existing registered-boot migration test covers accepted checkpoint
	// and restart. Do not register this private snapshot merely to bypass the
	// still-open rooted private recovered-edit owner.
}
