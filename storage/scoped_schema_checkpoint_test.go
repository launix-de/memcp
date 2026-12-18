/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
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
	// Ordinary MEMORY declarations have a different lifetime and remain durable.
	ordinaryDefinitions := scopedForeignDefinitions().Slice()
	ordinaryDefinitions[2].Slice()[1] = scm.NewString("FK_ordinary_checkpoint")
	if !nativeCreateTable(scm.NewString(anchor.schema.Name), scm.NewString("ordinary_foreign"), scm.NewSlice(ordinaryDefinitions),
		scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("memory")}), scm.NewBool(false), scm.NewNil()).Bool() {
		t.Fatal("ordinary MEMORY FK fixture was not created")
	}
	ordinary := anchor.schema.tables.Get("ordinary_foreign")
	ordinary.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("ordinary-one")}}, nil, scm.NewNil(), false, nil)
	ordinaryFK := ordinary.Foreign[0]
	if ordinaryFK.scopedLifetime != nil {
		t.Fatal("ordinary MEMORY declaration was given a scope lifetime")
	}
	scope := scopedCheckpointScope(t)
	before := observed.calls.Load()
	beforeCreateSchema := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	target := scopedCheckpointCreate(t, anchor.schema, ".foreign_owned", scope, true)
	if got := observed.calls.Load(); got != before || !bytes.Equal(beforeCreateSchema, anchor.schema.persistence.ReadSchema()) {
		t.Fatal("pure scoped FK CREATE rewrote durable parent declarations")
	}
	want := foreignKey{Id: "FK_scoped_checkpoint", Tbl1: target.Name, Cols1: []string{"id"}, Tbl2: anchor.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	checkpoint := scopedCheckpointDeclarations(t, anchor.schema)
	if _, present := checkpoint[target.Name]; present {
		t.Fatal("scope-owned MEMORY itself leaked into durable schema")
	}
	parent, present := checkpoint[anchor.Name]
	if !present || len(parent.Foreign) != 1 || !sameForeignDeclaration(parent.Foreign[0], ordinaryFK) {
		t.Fatalf("scope-owned FK leaked into durable parent: %#v", parent.Foreign)
	}
	if len(anchor.Foreign) != 2 || len(target.Foreign) != 1 || target.Foreign[0].scopedLifetime == nil {
		t.Fatal("actual child and runtime parent lost their shared native scope lifetime")
	}
	want.scopedLifetime = target.Foreign[0].scopedLifetime
	if !sameForeignDeclaration(anchor.Foreign[1], want) || !sameForeignDeclaration(target.Foreign[0], want) {
		t.Fatal("complete runtime FK endpoints differ from the actual declaration")
	}
	if !anchor.CreateColumn(nil, "checkpoint_note", "TEXT", nil, []scm.Scmer{scm.NewString("default"), scm.NewString("kept")}) {
		t.Fatal("unrelated durable parent amendment was not created")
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
	beforeCloseSchema := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	scope.close()
	if got := observed.calls.Load(); got != before || !bytes.Equal(beforeCloseSchema, anchor.schema.persistence.ReadSchema()) {
		t.Fatal("runtime-only FK close rewrote the durable parent checkpoint")
	}
	checkpoint = scopedCheckpointDeclarations(t, anchor.schema)
	if anchor.schema.GetTable(target.Name) != nil || len(checkpoint[anchor.Name].Foreign) != 1 || !sameForeignDeclaration(checkpoint[anchor.Name].Foreign[0], ordinaryFK) || len(anchor.Foreign) != 1 || !sameForeignDeclaration(anchor.Foreign[0], ordinaryFK) {
		t.Fatal("scoped FK close retained its identity or either persisted/runtime parent declaration")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
	recovered := reloadTableFromPersistence(t, anchor.schema.Name, anchor.schema.persistence)
	rows := ordinaryNativeResultRows(recovered, nil, []string{"id", "payload", "checkpoint_note"})
	if recovered.schema.GetTable(target.Name) != nil || len(recovered.Foreign) != 1 || !sameForeignDeclaration(recovered.Foreign[0], ordinaryFK) || !columnLifecycleRowsEqual(rows, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewString("kept")}}) {
		t.Fatal("scope retirement lost permanent rows/amendment or leaked an ephemeral obligation on recovery")
	}
	recoveredOrdinary := recovered.schema.GetTable(ordinary.Name)
	if recoveredOrdinary == nil || recoveredOrdinary.PersistencyMode != Memory || len(recoveredOrdinary.Foreign) != 1 || !sameForeignDeclaration(recoveredOrdinary.Foreign[0], ordinaryFK) {
		t.Fatal("ordinary MEMORY FK declaration did not survive the same reload")
	}
	assertScopedCheckpointRows(t, recoveredOrdinary, []scopedCheckpointRow{})
	for _, trigger := range recovered.Triggers {
		if trigger.IsSystem && strings.HasPrefix(trigger.Name, "__fk_") && trigger.Func.IsNil() {
			t.Fatal("recovered ordinary parent FK has an uncallable generated program")
		}
	}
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

func TestScopedInputIsPrivateAndNeverARegisteredCache(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "scope-input-only", 0)
	db := public.schema
	scope := scopedCheckpointScope(t)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	create := func(definition ...scm.Scmer) *table {
		columns := scm.NewSlice([]scm.Scmer{scm.NewSlice(definition)})
		return TableFromScmer(newRelationInput(txContextScmer(tx), scm.NewString(db.Name), scm.NewAny(scope), columns))
	}
	if failure := schemaDescriptionFailure(func() {
		create(scm.NewString("foreign"), scm.NewString("fk"), scm.NewSlice(nil), scm.NewString(public.Name))
	}); failure == nil || !strings.Contains(fmt.Sprint(failure), "physical columns") {
		t.Fatalf("unexpected foreign declaration result: %v", failure)
	}
	input := create(scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil))
	if !scope.owns(input) || !input.RuntimeOnly || !input.Ephemeral || db.tables.Get(input.Name) != input {
		t.Fatal("expected a registered scoped generation")
	}
	if tx.hasSchemaWriter(db) || db.sharedRuntimeCache(scm.NewString(input.Name), tx) != nil {
		t.Fatal("scoped input obtained durable writer or shared cache authority")
	}
	scope.close()
	if db.tables.Get(input.Name) != nil || db.tables.Get(public.Name) != public {
		t.Fatal("scope must retire only its own generation")
	}
}
