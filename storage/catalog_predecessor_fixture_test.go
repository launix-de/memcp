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

// Write actual predecessor-shaped cells and files. Version2 is attested by
// cece8f501cfb407b371358a9d37a5b87238df241, version4 by a77672d93956e211d127759619de61f4b9de1707.
// Both use scalar Name and integral Auto_increment on the system backend;
// neither has the richer layout6 child relations or introduced field files.
func catalogPredecessorPhysicalFixture(t *testing.T, db *database, version int) *catalogRoot {
	t.Helper()
	if version != 2 && version != 4 {
		t.Fatal("fixture only attests historical layouts2 and4")
	}
	db.schemalock.Lock()
	rows := db.catalogRowsLocked(nil)
	db.schemalock.Unlock()
	root := &catalogRoot{Version: version, Shards: make(map[string]string)}
	for relation := catalogRelationID(0); relation < catalogChecks; relation++ {
		for _, row := range rows[relation] {
			for i, field := range catalogRelations[relation].columns() {
				if (relation == catalogTables || relation == catalogColumns) && field.column == "name" {
					storage, visible := catalogNativeNameParts(json.RawMessage(row[i].String()))
					if storage == "" || storage != visible {
						t.Fatal("predecessor fixture requires one unchanged scalar physical/display name")
					}
					row[i] = scm.NewString(storage)
				}
				if relation == catalogTables && field.column == "auto_increment" && !row[i].IsNil() {
					high, e := strconv.ParseUint(row[i].String(), 10, 64)
					if e != nil || high > uint64(1<<63-1) {
						t.Fatal("predecessor fixture allocator exceeds its historical native integer profile")
					}
					row[i] = scm.NewInt(int64(high))
				}
			}
		}
		persisted := buildDiskShard(db, relation, rows[relation], true)
		root.Shards[catalogRelations[relation].name] = persisted.uuid.String()
		for _, field := range catalogRelations[relation].columns() {
			_, introduced6 := catalogLegacyFieldSource(catalogRelations[relation].name, field.column, version)
			absentIdentity := version < 3 && ((relation == catalogTables && field.column == "runtime_identity") || (relation == catalogDatabases && field.column == "revision"))
			absentIncarnation := version < 5 && relation == catalogDatabases && field.column == "incarnation"
			if introduced6 || absentIdentity || absentIncarnation {
				persisted.home().persistence.RemoveColumn(persisted.uuid.String(), field.column)
			}
		}
	}
	// Files exist under NEW physical UUIDs before this test-owned legacy anchor
	// is published. The old root is never merely relabelled over current6 bytes.
	catalogBackendDatabase().persistence.SyncNamespace()
	db.persistence.WriteSchema(attachCatalogRoot(stripCatalogRoot(db.persistence.ReadSchema()), root))
	return root
}
