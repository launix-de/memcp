/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func scopedCheckpointFixture(t *testing.T, name string) (*table, *countingSchemaWritePersistence) {
	t.Helper()
	anchor, persistence := createDurabilityTestTable(t, name, 1)
	if !createTableKey(anchor, uniqueKey{Id: "PRIMARY", Cols: []string{"id"}}, nil) {
		t.Fatal("fixture did not publish its actual parent key")
	}
	// Settle the fixture's real native checkpoint before observing scratch work.
	anchor.schema.save(nil, nil, anchor)
	observed := &countingSchemaWritePersistence{PersistenceEngine: persistence}
	anchor.schema.persistence = observed
	t.Cleanup(func() { anchor.schema.persistence = persistence })
	return anchor, observed
}

func scopedCheckpointScope(t *testing.T) *relationScope {
	t.Helper()
	scope := newRelationScope(relationScopeOwnerFor(scm.NewSession()), nil, relationCallerData, false)
	t.Cleanup(scope.close)
	return scope
}

func scopedCheckpointCreate(t *testing.T, db *database, name string, scope *relationScope, foreign bool) *table {
	t.Helper()
	definitions := []scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("payload"), scm.NewString("TEXT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
	}
	if foreign {
		definitions = append(definitions, scm.NewSlice([]scm.Scmer{
			scm.NewString("foreign"), scm.NewString("FK_scoped_checkpoint"),
			scm.NewSlice([]scm.Scmer{scm.NewString("id")}), scm.NewString("items"),
			scm.NewSlice([]scm.Scmer{scm.NewString("id")}),
		}))
	}
	options := []scm.Scmer{scm.NewString("engine"), scm.NewString("memory")}
	if scope != nil {
		options = append(options, scm.NewString("ephemeral"), scm.NewBool(true), scm.NewString("scope"), scm.NewAny(scope))
	}
	if !nativeCreateTable(scm.NewString(db.Name), scm.NewString(name), scm.NewSlice(definitions),
		scm.NewSlice(options), scm.NewBool(false), scm.NewNil()).Bool() {
		t.Fatal("native constructor did not create the fixture relation")
	}
	target := db.GetTable(name)
	if target == nil {
		t.Fatal("native constructor did not publish its actual relation")
	}
	return target
}

type scopedCheckpointRow struct {
	ID      int64
	Payload string
}

func assertScopedCheckpointRows(t *testing.T, target *table, want []scopedCheckpointRow) {
	t.Helper()
	var mu sync.Mutex
	rows := []scopedCheckpointRow{}
	target.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
		[]string{"id", "payload"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			rows = append(rows, scopedCheckpointRow{args[1].Int(), args[2].String()})
			mu.Unlock()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("complete native rows = %#v, want %#v", rows, want)
	}
}

func scopedCheckpointDeclarations(t *testing.T, db *database) map[string]struct{ Foreign []foreignKey } {
	t.Helper()
	var checkpoint struct {
		Tables map[string]struct{ Foreign []foreignKey } `json:"tables"`
	}
	stored := db.persistence.ReadSchema()
	if root := readCatalogRoot(stored); root == nil || root.Version != 6 {
		t.Fatal("actual backend checkpoint lacks the current relational catalog root")
	}
	if err := json.Unmarshal(stored, &checkpoint); err != nil {
		t.Fatalf("actual backend checkpoint cannot decode: %v", err)
	}
	// The current writer emits the relational rows and their public declaration
	// export in one checkpoint. An absent export must fail rather than make all
	// negative scoped-table assertions vacuously pass.
	if checkpoint.Tables == nil {
		t.Fatal("actual backend checkpoint is missing its table declaration export")
	}
	if _, present := checkpoint.Tables["items"]; !present {
		t.Fatal("actual backend checkpoint is missing its surviving public anchor")
	}
	return checkpoint.Tables
}

func TestScopedMemoryConstructorAndCloseDoNotWriteDurableSchema(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tscopedcheckpoint")
	scope := scopedCheckpointScope(t)
	before := observed.calls.Load()
	target := scopedCheckpointCreate(t, anchor.schema, ".owned", scope, false)
	if target.relationLifetime != scope || !scope.owns(target) {
		t.Fatal("native constructor did not bind its real scope authority")
	}
	if got := observed.calls.Load(); got != before {
		t.Fatalf("owned MEMORY CREATE wrote durable schema: %d -> %d", before, got)
	}
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(7), scm.NewString("owned-seven")}, {scm.NewInt(9), scm.NewString("owned-nine")},
	}, nil, scm.NewNil(), false, nil)
	assertScopedCheckpointRows(t, target, []scopedCheckpointRow{{7, "owned-seven"}, {9, "owned-nine"}})
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
	scope.close()
	if anchor.schema.GetTable(target.Name) != nil || scope.owns(target) {
		t.Fatal("native scope close retained its original table or identity")
	}
	if got := observed.calls.Load(); got != before {
		t.Fatalf("owned MEMORY close wrote durable schema: %d -> %d", before, got)
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

func TestOrdinaryMemoryConstructorAndDropStillPersistDeclarations(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tordinarycheckpoint")
	before := observed.calls.Load()
	target := scopedCheckpointCreate(t, anchor.schema, "ordinary_memory", nil, false)
	if got := observed.calls.Load(); got <= before {
		t.Fatal("ordinary MEMORY CREATE did not reach the real schema backend")
	}
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(13), scm.NewString("ordinary-thirteen")}}, nil, scm.NewNil(), false, nil)
	assertScopedCheckpointRows(t, target, []scopedCheckpointRow{{13, "ordinary-thirteen"}})
	if _, present := scopedCheckpointDeclarations(t, anchor.schema)[target.Name]; !present {
		t.Fatal("ordinary MEMORY declaration is missing from the actual checkpoint")
	}
	reloaded := reloadTableFromPersistence(t, anchor.schema.Name, anchor.schema.persistence).schema.GetTable(target.Name)
	if reloaded == nil || reloaded.PersistencyMode != Memory || len(reloaded.Columns) != 2 ||
		reloaded.Columns[0].Name != "id" || reloaded.Columns[0].Typ != "INT" ||
		reloaded.Columns[1].Name != "payload" || reloaded.Columns[1].Typ != "TEXT" {
		t.Fatal("ordinary MEMORY did not retain its complete declaration after native reload")
	}
	assertScopedCheckpointRows(t, reloaded, []scopedCheckpointRow{}) // MEMORY rows do not survive restart.
	before = observed.calls.Load()
	DropTable(nil, anchor.schema.Name, target.Name, false)
	if got := observed.calls.Load(); got <= before {
		t.Fatal("ordinary MEMORY DROP did not reach the real schema backend")
	}
	if _, present := scopedCheckpointDeclarations(t, anchor.schema)[target.Name]; present {
		t.Fatal("ordinary MEMORY DROP left its durable declaration")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

func TestScopedMemoryForeignEndpointsStillCheckpointOnCreateAndClose(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tforeigncheckpoint")
	scope := scopedCheckpointScope(t)
	before := observed.calls.Load()
	target := scopedCheckpointCreate(t, anchor.schema, ".foreign_owned", scope, true)
	if got := observed.calls.Load(); got <= before {
		t.Fatal("scoped FK CREATE lost its surviving parent's schema checkpoint")
	}
	want := foreignKey{Id: "FK_scoped_checkpoint", Tbl1: target.Name, Cols1: []string{"id"}, Tbl2: anchor.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	checkpoint := scopedCheckpointDeclarations(t, anchor.schema)
	if _, present := checkpoint[target.Name]; present {
		t.Fatal("scope-owned MEMORY itself leaked into durable schema")
	}
	parent, present := checkpoint[anchor.Name]
	if !present || len(parent.Foreign) != 1 || !sameForeignDeclaration(parent.Foreign[0], want) {
		t.Fatalf("complete persisted parent FK = %#v, want %#v", parent.Foreign, want)
	}
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("valid-parent")}}, nil, scm.NewNil(), false, nil)
	var rejected any
	func() {
		defer func() { rejected = recover() }()
		target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("missing-parent")}}, nil, scm.NewNil(), false, nil)
	}()
	if rejected == nil || !strings.Contains(fmt.Sprint(rejected), "foreign key constraint FK_scoped_checkpoint failed: value does not exist in items") {
		t.Fatalf("missing parent did not produce its actual FK rejection: %v", rejected)
	}
	assertScopedCheckpointRows(t, target, []scopedCheckpointRow{{1, "valid-parent"}})
	before = observed.calls.Load()
	scope.close()
	if got := observed.calls.Load(); got <= before {
		t.Fatal("scoped FK close lost its surviving parent's schema checkpoint")
	}
	checkpoint = scopedCheckpointDeclarations(t, anchor.schema)
	if anchor.schema.GetTable(target.Name) != nil || len(checkpoint[anchor.Name].Foreign) != 0 || len(anchor.Foreign) != 0 {
		t.Fatal("scoped FK close retained its identity or either persisted/runtime parent declaration")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

func TestStaleScopeCannotRetirePublicMemoryReplacement(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tstalecheckpoint")
	scope := scopedCheckpointScope(t)
	original := scopedCheckpointCreate(t, anchor.schema, "replacement", scope, false)
	DropTable(nil, anchor.schema.Name, original.Name, false)
	replacement := scopedCheckpointCreate(t, anchor.schema, original.Name, nil, false)
	if replacement.RuntimeIdentity == original.RuntimeIdentity {
		t.Fatal("fixture did not construct a distinct native generation")
	}
	replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(19), scm.NewString("public-replacement")}}, nil, scm.NewNil(), false, nil)
	before := observed.calls.Load()
	scope.close()
	if anchor.schema.GetTable(replacement.Name) != replacement || observed.calls.Load() != before {
		t.Fatal("stale scope changed a public replacement or published a redundant checkpoint")
	}
	assertScopedCheckpointRows(t, replacement, []scopedCheckpointRow{{19, "public-replacement"}})
	if _, present := scopedCheckpointDeclarations(t, anchor.schema)[replacement.Name]; !present {
		t.Fatal("stale scope removed the replacement's durable declaration")
	}
}
