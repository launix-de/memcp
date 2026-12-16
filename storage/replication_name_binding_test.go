/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"testing"
)

func replicaNameTestSchema(t *testing.T, physical string, name any, extra map[string]any) []byte {
	t.Helper()
	declaration := map[string]any{
		"Name": name,
		"Columns": []any{
			map[string]any{"Name": "id", "Typ": "INT"},
			map[string]any{"Name": "payload", "Typ": "TEXT", "AllowNull": true},
		},
	}
	for key, value := range extra {
		declaration[key] = value
	}
	data, err := json.Marshal(map[string]any{"name": "memcp-tests", "tables": map[string]any{physical: declaration}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReplicationSchemaAdmissionPreservesRequiredNameBindings(t *testing.T) {
	indexes := []logicalIndexDeclaration{{Name: "IX_payload", Columns: []string{"id"}, Included: []string{"payload"}, Descending: []bool{true}, Placement: "nonclustered"}}
	for _, test := range []struct {
		label   string
		name    any
		visible string
		indexes []logicalIndexDeclaration
	}{
		{"string", "physical", "physical", nil},
		{"v1-rename", tableNameBinding{Version: 1, Storage: "physical", Visible: "Friendly"}, "Friendly", nil},
		{"v2-index", tableNameBinding{Version: 2, Storage: "physical", Visible: "Friendly", Indexes: indexes}, "Friendly", indexes},
		{"v3-empty-index", tableNameBinding{Version: 3, Storage: "physical", Visible: "Friendly"}, "Friendly", nil},
		{"v3-index", tableNameBinding{Version: 3, Storage: "physical", Visible: "Friendly", Indexes: indexes}, "Friendly", indexes},
	} {
		t.Run(test.label, func(t *testing.T) {
			data := replicaNameTestSchema(t, "physical", test.name, nil)
			for _, restricted := range []bool{false, true} {
				if _, err := replicaSchemaDeclarations(data, restricted); err != nil {
					t.Fatalf("inert admission restricted=%t: %v", restricted, err)
				}
			}
			safe, err := validateReplicaSchema(data)
			if err != nil {
				t.Fatal(err)
			}
			var restored database
			if err := json.Unmarshal(safe, &restored); err != nil {
				t.Fatal(err)
			}
			table := restored.tables.Get("physical")
			if table == nil || table.Name != "physical" || table.rawVisibleName() != test.visible || !sameLogicalIndexes(table.LogicalIndexes, test.indexes) {
				t.Fatal("replication changed physical identity, visible name or index declarations")
			}
			if len(table.Columns) != 2 || table.Columns[0].Name != "id" || table.Columns[1].Name != "payload" || !table.Columns[1].AllowNull {
				t.Fatal("replication changed column declarations")
			}
		})
	}
}

func TestReplicationSchemaAdmissionRejectsInvalidNameBindings(t *testing.T) {
	for _, test := range []struct {
		label    string
		physical string
		name     any
	}{
		{"wrong-string-identity", "physical", "different"},
		{"visible-is-not-storage", "Friendly", tableNameBinding{Version: 3, Storage: "physical", Visible: "Friendly"}},
		{"unsupported-version", "physical", tableNameBinding{Version: 4, Storage: "physical", Visible: "Friendly"}},
		{"missing-storage", "physical", tableNameBinding{Version: 3, Visible: "Friendly"}},
		{"missing-visible", "physical", tableNameBinding{Version: 3, Storage: "physical"}},
		{"empty-required-index", "physical", tableNameBinding{Version: 2, Storage: "physical", Visible: "Friendly"}},
		{"legacy-index-field", "physical", map[string]any{"version": 1, "storage": "physical", "visible": "Friendly", "indexes": nil}},
		{"legacy-case-index-field", "physical", map[string]any{"version": 1, "storage": "physical", "visible": "Friendly", "INDEXES": nil}},
		{"unknown-binding-field", "physical", map[string]any{"version": 3, "storage": "physical", "visible": "Friendly", "authority": true}},
		{"absent-binding", "physical", nil},
		{"unknown-index-column", "physical", tableNameBinding{Version: 3, Storage: "physical", Visible: "Friendly", Indexes: []logicalIndexDeclaration{{Name: "IX_missing", Columns: []string{"missing"}}}}},
	} {
		t.Run(test.label, func(t *testing.T) {
			if _, err := validateReplicaSchema(replicaNameTestSchema(t, test.physical, test.name, nil)); err == nil {
				t.Fatal("invalid name/index authority accepted")
			}
		})
	}
}

func TestReplicationNameAdmissionUsesNativeCaseInsensitiveFields(t *testing.T) {
	data := []byte(`{"name":"memcp-tests","tables":{"physical":{"nAmE":{"VERSION":3,"STORAGE":"physical","VISIBLE":"Friendly"},"cOlUmNs":[{"Name":"id","Typ":"INT"}]}}}`)
	safe, err := validateReplicaSchema(data)
	if err != nil {
		t.Fatal(err)
	}
	var restored database
	if err := json.Unmarshal(safe, &restored); err != nil {
		t.Fatal(err)
	}
	table := restored.tables.Get("physical")
	if table == nil || table.rawVisibleName() != "Friendly" || len(table.Columns) != 1 || table.Columns[0].Name != "id" {
		t.Fatal("inert and native name interpretations differ")
	}
}

func TestReplicationNameAdmissionKeepsExecutableFieldsInert(t *testing.T) {
	name := tableNameBinding{Version: 3, Storage: "physical", Visible: "Friendly"}
	for label, extra := range map[string]map[string]any{
		"initializer":    {"oninit": []any{map[string]any{"symbol": "lambda"}, []any{}, true}},
		"column-runtime": {"Columns": []any{map[string]any{"Name": "id", "Typ": "INT", "Default": map[string]any{"scmer_custom": 1, "value": []any{}}}}},
	} {
		t.Run(label, func(t *testing.T) {
			if _, err := validateReplicaSchema(replicaNameTestSchema(t, "physical", name, extra)); err == nil {
				t.Fatal("required name binding bypassed executable-value rejection")
			}
		})
	}
	cache := tableNameBinding{Version: 3, Storage: ".grp:replica", Visible: ".grp:replica"}
	filtered, err := validateReplicaSchema(replicaNameTestSchema(t, cache.Storage, cache, map[string]any{
		"PersistencyMode": "cache",
		"oninit":          []any{map[string]any{"symbol": "lambda"}, []any{}, true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	var restored database
	if err := json.Unmarshal(filtered, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.tables.Get(cache.Storage) != nil {
		t.Fatal("local cache escaped inert filtering")
	}
}
