/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Format1's actual writer b19f84f721dde538292b222029140b5194acb190
// writes every native catalog generation to the TENANT backend. Keep this
// distinct from system-backed format2/4 fixtures and from namespace authority.
func catalogTenantBackendPredecessorFixture(t *testing.T, db *database) *catalogRoot {
	t.Helper()
	// Seal accepted current metadata before manufacturing an older root; do
	// not carry a pending modern catalog declaration WAL into this fixture.
	db.save(nil, nil)
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.schemalock.Unlock()
	root := &catalogRoot{Version: 1, Shards: make(map[string]string)}
	for relation := catalogRelationID(0); relation < catalogChecks; relation++ {
		for _, row := range rows[relation] {
			for i, field := range catalogRelations[relation].columns() {
				if (relation == catalogTables || relation == catalogColumns) && field.column == "name" {
					storage, visible := catalogNativeNameParts(json.RawMessage(row[i].String()))
					if storage == "" || storage != visible {
						t.Fatal("format1 fixture requires an unchanged scalar physical/display name")
					}
					row[i] = scm.NewString(storage)
				}
				if relation == catalogTables && field.column == "auto_increment" && !row[i].IsNil() {
					high, e := strconv.ParseUint(row[i].String(), 10, 64)
					if e != nil || high > uint64(1<<63-1) {
						t.Fatal("format1 fixture allocator exceeds its historical native integer profile")
					}
					row[i] = scm.NewInt(int64(high))
				}
			}
		}
		source := newCatalogShard(db, relation, rows[relation])
		source.catalogHome = db
		source.catalogVersion = 1 // cells are already actual old scalar representations
		source.catalogDurable = true
		persisted := source.rebuild(true) // existing ordinary raw generation writer
		persisted.catalogDurable = false
		if persisted.home() != db || persisted.catalogVersion != 1 {
			t.Fatal("format1 producer lost tenant placement or actual old encoding")
		}
		root.Shards[catalogRelations[relation].name] = persisted.uuid.String()
		for _, field := range catalogRelations[relation].columns() {
			_, introduced6 := catalogLegacyFieldSource(catalogRelations[relation].name, field.column, 1)
			missingIdentity := (relation == catalogTables && field.column == "runtime_identity") || (relation == catalogDatabases && field.column == "revision")
			missingIncarnation := relation == catalogDatabases && field.column == "incarnation"
			if introduced6 || missingIdentity || missingIncarnation {
				db.persistence.RemoveColumn(persisted.uuid.String(), field.column)
			}
		}
	}
	db.persistence.SyncNamespace()
	return root
}
