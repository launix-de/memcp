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

func TestCatalogLegacyComputedDefinitionPhysicalAbsenceHasTypedNull(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "catalog-legacy-computed-absence", 0)
	rows := catalogRowsFromTable(table)
	for version := 1; version <= catalogFormatVersion; version++ {
		t.Run(fmt.Sprintf("layout%d", version), func(t *testing.T) {
			persisted := buildDiskShard(table.schema, catalogColumns, rows[catalogColumns], true)
			home := persisted.home()
			home.persistence.RemoveColumn(persisted.uuid.String(), "computor_definition")
			loaded := loadDiskShard(table.schema, home, catalogColumns, persisted.uuid, version, true)
			read := func() {
				_, got := catalogShardRecords(nil, loaded, []string{"schema_name", "computor_definition"}, nil)
				if len(got) != len(rows[catalogColumns]) {
					t.Fatal("legacy field lost the complete source row extent")
				}
				for _, row := range got {
					if row[0].String() != table.schema.Name || !row[1].IsNil() || catalogRaw(catalogJSON, row[1]) != nil {
						t.Fatal("legacy absence fabricated a JSON string/recipe or changed its tenant")
					}
				}
			}
			if version < catalogFormatVersion {
				read()
			} else {
				catalogMigrationExpectPanic(t, "unreadable", read)
			}
		})
	}
	if !catalogCell(catalogJSON, json.RawMessage("null")).IsNil() {
		t.Fatal("catalog JSON null is not the legacy absence representation")
	}
	var declaration column
	if err := json.Unmarshal([]byte(`{"Name":"plain","Typ":"INT"}`), &declaration); err != nil || declaration.ComputorDefinition != nil {
		t.Fatal("the original absent declaration acquired a computed recipe", err)
	}
}

func TestCatalogLegacyComputedDefinitionPresentBadNeverFallsBack(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "catalog-legacy-computed-corruption", 0)
	rows := catalogRowsFromTable(table)
	for version := 1; version <= catalogFormatVersion; version++ {
		for _, bad := range []struct {
			name string
			raw  []byte
		}{
			{"empty", nil}, {"invalid-storage-magic", []byte{255, 255}},
		} {
			t.Run(fmt.Sprintf("layout%d-%s", version, bad.name), func(t *testing.T) {
				persisted := buildDiskShard(table.schema, catalogColumns, rows[catalogColumns], true)
				writer := persisted.home().persistence.WriteColumn(persisted.uuid.String(), "computor_definition")
				if len(bad.raw) > 0 {
					if _, err := writer.Write(bad.raw); err != nil {
						t.Fatal(err)
					}
				}
				finishColumnWrite(writer, true)
				loaded := loadDiskShard(table.schema, persisted.home(), catalogColumns, persisted.uuid, version, true)
				read := func() { catalogShardRecords(nil, loaded, []string{"computor_definition"}, nil) }
				if bad.name == "empty" {
					catalogMigrationExpectPanic(t, "unreadable", read)
				} else {
					// Existing storage-kind admission also refuses an unknown magic;
					// it need not use the absent/header-read error text.
					requirePanic(t, read)
				}
			})
		}
	}
}

func TestCatalogLegacyComputedDefinitionPreservesPresentRecipeBytes(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "catalog-legacy-computed-present", 0)
	rows := catalogRowsFromTable(table)
	definition := marshalCatalogValue(&computedColumnDefinition{Version: 1, Function: "(lambda (id) (+ id 1))"})
	position := -1
	for i, field := range catalogRelations[catalogColumns].columns() {
		if field.column == "computor_definition" {
			if field.kind != catalogJSON {
				t.Fatal("computed declaration field changed its catalog kind")
			}
			position = i
		}
	}
	if position < 0 || len(rows[catalogColumns]) == 0 {
		t.Fatal("no actual reflected computed field/row")
	}
	rows[catalogColumns][0][position] = scm.NewString(string(definition))
	for version := 1; version <= catalogFormatVersion; version++ {
		t.Run(fmt.Sprintf("layout%d", version), func(t *testing.T) {
			persisted := buildDiskShard(table.schema, catalogColumns, rows[catalogColumns], true)
			loaded := loadDiskShard(table.schema, persisted.home(), catalogColumns, persisted.uuid, version, true)
			_, got := catalogShardRecords(nil, loaded, []string{"schema_name", "computor_definition"}, nil)
			if len(got) != len(rows[catalogColumns]) {
				t.Fatal("present recipe changed native row count")
			}
			for i, row := range got {
				if row[0].String() != table.schema.Name {
					t.Fatal("present recipe changed native tenant")
				}
				expected := catalogRaw(catalogJSON, rows[catalogColumns][i][position])
				if !bytes.Equal(catalogRaw(catalogJSON, row[1]), expected) {
					t.Fatal("an old-version absence adapter discarded or rewrote present definition bytes")
				}
			}
		})
	}
}
