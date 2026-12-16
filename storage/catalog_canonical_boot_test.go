/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/launix-de/memcp/scm"
	"testing"
)

// The actual source fixture writes old scalar Name/allocator cells and omits
// actual introduced files. It never relabels current Name JSON as old bytes.
func canonicalBootLegacyFixture(t *testing.T) (*database, *database, *catalogRoot, []byte) {
	t.Helper()
	table, _ := createDurabilityTestTable(t, "catalog-canonical-boot-"+t.Name(), 1)
	table.CreateColumn(nil, "seed", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(29)})
	db := table.schema
	extra, _ := CreateTable(nil, db.Name, "second", Safe, false)
	extra.CreateColumn(nil, "id", "INT", nil, nil)
	db.save(nil, nil)
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.schemalock.Unlock()
	for rowIndex, row := range rows[catalogTables] {
		for i, field := range catalogRelations[catalogTables].columns() {
			if field.column == "auto_increment" {
				if rowIndex == 0 {
					row[i] = scm.NewInt(2)
				} else {
					row[i] = scm.NewInt(10)
				}
			}
		}
	}
	root := &catalogRoot{Version: 5, Shards: make(map[string]string)}
	for relation := catalogRelationID(0); relation < catalogChecks; relation++ {
		for _, row := range rows[relation] {
			for i, field := range catalogRelations[relation].columns() {
				if (relation == catalogTables || relation == catalogColumns) && field.column == "name" {
					name, _ := catalogNativeNameParts(json.RawMessage(row[i].String()))
					row[i] = scm.NewString(name)
				}
			}
		}
		shard := buildDiskShard(db, relation, rows[relation], true)
		root.Shards[catalogRelations[relation].name] = shard.uuid.String()
		for _, field := range catalogRelations[relation].columns() {
			if _, absent := catalogLegacyFieldSource(catalogRelations[relation].name, field.column, 5); absent {
				shard.home().persistence.RemoveColumn(shard.uuid.String(), field.column)
			}
		}
	}
	raw := attachCatalogRoot(stripCatalogRoot(db.persistence.ReadSchema()), root)
	db.persistence.WriteSchema(raw)
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
	databases.Set(db.Name, cold)
	t.Cleanup(func() {
		cold.closeTransactionLog()
		databases.Set(db.Name, db)
		publishCatalogShards(db.Name, &db.catalog.live)
	})
	return db, cold, root, raw
}

func TestCanonicalRegisteredBootRetainsActualPredecessorUntilCheckpoint(t *testing.T) {
	_, cold, root, original := canonicalBootLegacyFixture(t)
	cold.ensureLoaded()
	for relation, description := range catalogRelations {
		oldID, named := root.Shards[description.name]
		live, committed := cold.catalog.live[relation], cold.catalog.committed[relation]
		if !named {
			if committed != nil {
				t.Fatal("optional RAM became a fictional committed UUID")
			}
			continue
		}
		if committed == nil || committed.uuid.String() != oldID || committed.catalogVersion != 5 || live == committed || live.catalogVersion != catalogFormatVersion {
			t.Fatal("canonical live cut overwrote or relabelled its committed predecessor")
		}
		if live.uuid == committed.uuid || committed.loadNext() == nil {
			t.Fatal("canonical write lacked a real new physical generation")
		}
	}
	if !bytes.Equal(cold.persistence.ReadSchema(), original) {
		t.Fatal("initializer replaced root before ordinary durable checkpoint")
	}
	cold.save(nil, nil)
	current := readCatalogRoot(cold.persistence.ReadSchema())
	if current.Version != catalogFormatVersion {
		t.Fatal("ordinary checkpoint did not publish current actual content")
	}
	for name, oldID := range root.Shards {
		if current.Shards[name] == oldID {
			t.Fatal("checkpoint reused a predecessor codec UUID")
		}
	}
}

func TestCanonicalRegisteredBootAdvancesExistingRawSuccessor(t *testing.T) {
	_, cold, root, raw := canonicalBootLegacyFixture(t)
	if _, err := cold.loadCatalogDocument(root, false, catalogNamespaceCurrent); err != nil {
		t.Fatal(err)
	}
	source := cold.catalog.live[catalogTables]
	plain := source.rebuild(true)
	if plain == source || plain.catalogVersion != 5 {
		t.Fatal("ordinary raw rebuild did not preserve source codec")
	}
	cold.schemaInitializing.Store(true)
	defer cold.schemaInitializing.Store(false)
	cold.prepareInitializedCanonicalCatalog(root, false, catalogNamespaceCurrent)
	got := cold.catalog.live[catalogTables]
	if got == plain || got.catalogVersion != catalogFormatVersion || plain.catalogVersion != 5 || cold.catalog.committed[catalogTables] != source {
		t.Fatal("canonical owner relabelled/bypassed a completed raw successor")
	}
	if !bytes.Equal(raw, cold.persistence.ReadSchema()) {
		t.Fatal("raw-successor canonicalization rewrote committed root")
	}
}

func TestCanonicalRegisteredBootSortsNativeIndexUsingStoredCanonicalCells(t *testing.T) {
	_, cold, root, _ := canonicalBootLegacyFixture(t)
	if _, err := cold.loadCatalogDocument(root, false, catalogNamespaceCurrent); err != nil {
		t.Fatal(err)
	}
	source := cold.catalog.live[catalogTables]
	_, before := catalogShardRecords(nil, source, catalogRelationColumns(catalogTables), nil)
	fields := catalogRelations[catalogTables].columns()
	expected := make(map[string]int)
	for _, row := range before {
		expected[catalogRowKey(fields, row)]++
	}
	index := &StorageIndex{t: source, Cols: []string{"auto_increment"}, ColOrderMeta: []string{"bin:asc"}, Native: true}
	index.storeSavings(20)
	source.mu.Lock()
	source.Indexes = []*StorageIndex{index}
	source.mu.Unlock()
	cold.schemaInitializing.Store(true)
	defer cold.schemaInitializing.Store(false)
	cold.prepareInitializedCanonicalCatalog(root, false, catalogNamespaceCurrent)
	result := cold.catalog.live[catalogTables]
	if len(result.Indexes) != 1 || !result.Indexes[0].Native {
		t.Fatal("canonical producer discarded the native order witness")
	}
	_, after := catalogShardRecords(nil, result, catalogRelationColumns(catalogTables), nil)
	auto := -1
	for i, field := range fields {
		if field.column == "auto_increment" {
			auto = i
		}
	}
	if auto < 0 || len(after) != len(before) {
		t.Fatal("lost canonical rows")
	}
	saw2, saw10 := false, false
	for i, row := range after {
		if expected[catalogRowKey(fields, row)] == 0 {
			t.Fatal("canonical sorting changed a complete native tuple")
		}
		expected[catalogRowKey(fields, row)]--
		if !row[auto].IsString() {
			t.Fatal("actual stored allocator value did not use current text framing")
		}
		saw2 = saw2 || row[auto].String() == "2"
		saw10 = saw10 || row[auto].String() == "10"
		if i > 0 && result.Indexes[0].lessAt(0, row[auto], after[i-1][auto]) {
			t.Fatal("Native index asserted order over differently converted stored cells")
		}
	}
	if !saw2 || !saw10 {
		t.Fatal("test did not distinguish numeric2<10 from canonical text10<2")
	}
}

func TestCanonicalRegisteredBootRefusesPrivateForeignSnapshotAndActiveWriter(t *testing.T) {
	_, cold, root, _ := canonicalBootLegacyFixture(t)
	if _, err := cold.loadCatalogDocument(root, false, catalogNamespaceCurrent); err != nil {
		t.Fatal(err)
	}
	source := cold.catalog.live[catalogTables]
	cold.schemaInitializing.Store(true)
	defer cold.schemaInitializing.Store(false)
	before := source.uuid
	for _, profile := range []struct {
		name        string
		snapshot    bool
		publication catalogNamespacePublication
	}{
		{"private", false, catalogNamespacePrivate}, {"snapshot", true, catalogNamespaceCurrent},
	} {
		t.Run(profile.name, func(t *testing.T) {
			catalogMigrationExpectPanic(t, "registered checkpoint owner", func() { cold.prepareInitializedCanonicalCatalog(root, profile.snapshot, profile.publication) })
		})
	}
	shadow := newDatabase()
	shadow.Name = cold.Name
	shadow.srState = COLD
	shadow.schemaInitializing.Store(true)
	catalogMigrationExpectPanic(t, "registered checkpoint owner", func() { shadow.prepareInitializedCanonicalCatalog(root, false, catalogNamespaceCurrent) })
	source.activeTransactions.Add(1)
	if initializedCanonicalSource(cold, source) {
		t.Fatal("active native transaction received a loader encoding capability")
	}
	source.activeTransactions.Add(-1)
	if source.uuid != before || source.loadNext() != nil || cold.catalog.live[catalogTables] != source {
		t.Fatal("refusal changed a source generation")
	}
}

func TestCanonicalCatalogCellConversionPreservesCodecBoundary(t *testing.T) {
	for _, test := range []struct {
		relation, column string
		in, want         scm.Scmer
	}{
		{"tables", "name", scm.NewString("a\\\"b"), scm.NewString(string(marshalCatalogValue("a\\\"b")))},
		{"columns", "name", scm.NewString("id"), scm.NewString("\"id\"")},
		{"tables", "auto_increment", scm.NewInt(10), scm.NewString("10")},
		{"tables", "comment", scm.NewString("plain"), scm.NewString("plain")},
	} {
		got := canonicalCatalogStoredCell(5, test.relation, test.column, test.in)
		if fmt.Sprint(got) != fmt.Sprint(test.want) || got.IsString() != test.want.IsString() {
			t.Fatal("legacy conversion changed its exact existing codec")
		}
		if same := canonicalCatalogStoredCell(6, test.relation, test.column, test.in); fmt.Sprint(same) != fmt.Sprint(test.in) || same.IsString() != test.in.IsString() {
			t.Fatal("current source was normalized a second time")
		}
	}
}
