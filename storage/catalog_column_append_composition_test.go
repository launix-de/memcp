/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "context"
import "testing"
import "sort"
import "strings"
import "github.com/launix-de/memcp/scm"

func TestColumnAppendRetirementUsesSurvivingJointProgram(t *testing.T) {
	const targetID = "11111111-1111-4111-8111-111111111111"
	const droppedID = "22222222-2222-4222-8222-222222222222"
	const supportingID = "33333333-3333-4333-8333-333333333333"
	target := &table{Name: "existing", RuntimeIdentity: targetID}
	dropped := &table{Name: "retired", RuntimeIdentity: droppedID}
	support := &table{Name: "constructor", RuntimeIdentity: supportingID}
	appended := &catalogColumnAppend{Table: target.Name, Identity: targetID, Name: "added",
		Type: storedColumnType{Type: "INT", Nullable: true}, Initialization: &catalogColumnInitialization{Extents: map[string]columnInitialExtent{}}}
	history := []catalogDeclarationAmendment{
		{tableDrop: &catalogTableDropAmendment{table: dropped, declaration: catalogTableDropDeclaration{dropped.Name, droppedID}}},
		{column: &catalogStoredColumnAmendment{table: target, appendDeclaration: appended}},
	}
	tx := &TxContext{transactionState: &transactionState{State: TxActive}}
	if err := tx.validateColumnAppendTableProgram(history, nil); err == nil {
		t.Fatal("bare DROP+append acquired a new journal domain")
	}
	if err := tx.validateColumnAppendTableProgram(history, []*table{support}); err != nil {
		t.Fatalf("existing owned V23 program rejected: %v", err)
	}
	same := appendCatalogDeclarationHistory(history, catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{
		table: target, declaration: catalogTableDropDeclaration{target.Name, targetID}}})
	if err := tx.validateColumnAppendTableProgram(same, []*table{support}); err == nil {
		t.Fatal("same native endpoint acquired append/drop semantics")
	}
	alias := appendCatalogDeclarationHistory(history, catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{
		table: target, declaration: catalogTableDropDeclaration{"other_name", targetID}}})
	if err := tx.validateColumnAppendTableProgram(alias, []*table{support}); err == nil {
		t.Fatal("another physical spelling hid the same retiring native UUID")
	}
	for _, generated := range []bool{false, true} {
		if generated {
			appended.GeneratedIDs = &columnIDGeneration{1, 1}
		} else {
			appended.RowInitialization = &catalogColumnDefaultDeclaration{}
		}
		if err := tx.validateColumnAppendTableProgram(history, []*table{support}); err == nil {
			t.Fatal("ordinary prefix composition widened realized/generated append authority")
		}
		appended.GeneratedIDs, appended.RowInitialization = nil, nil
	}
	// The sole supporting name action is genuine, but disappears if its native
	// endpoint is retired by the prospective suffix. Projection must read the
	// supplied program rather than the transaction's older published views.
	renamed := appendCatalogDeclarationHistory(history, catalogDeclarationAmendment{tableRename: &catalogTableRenameAmendment{
		table: support, declaration: &catalogTableRename{Storage: support.Name, Identity: supportingID, Before: support.Name, After: "renamed"}}})
	if err := tx.validateColumnAppendTableProgram(renamed, nil); err != nil {
		t.Fatalf("existing name V23 program rejected: %v", err)
	}
	withoutName := appendCatalogDeclarationHistory(renamed, catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{
		table: support, declaration: catalogTableDropDeclaration{support.Name, supportingID}}})
	if err := tx.validateColumnAppendTableProgram(withoutName, nil); err == nil {
		t.Fatal("retiring the sole name proof retained a fictitious V23 profile")
	}
	// Exercise the actual cancellation entry: it must refuse before touching
	// constructor identity/storage, even though the currently selected program
	// still has that constructor. Normal savepoints pass their retained program.
	owner, changes, constructor, publicTarget, retired := cancelledCatalogInputFixture(t)
	selected := []catalogDeclarationAmendment{
		{tableDrop: &catalogTableDropAmendment{table: retired, declaration: catalogTableDropDeclaration{retired.Name, retired.RuntimeIdentity}}},
		{column: &catalogStoredColumnAmendment{table: publicTarget, appendDeclaration: &catalogColumnAppend{
			Table: publicTarget.Name, Identity: publicTarget.RuntimeIdentity, Name: "added", Type: storedColumnType{Type: "INT", Nullable: true},
			Initialization: &catalogColumnInitialization{Extents: map[string]columnInitialExtent{}}}}},
	}
	owner.catalogAmendments.Store(&selected)
	intents, views, lease := owner.catalogIntents.Load(), changes.views.Load(), changes.leases[constructor]
	var failure any
	func() { defer func() { failure = recover() }(); owner.discardCatalogIntents(0) }()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "existing owned namespace decision") {
		t.Fatalf("partial constructor cancel did not refuse its unsupported surviving program: %v", failure)
	}
	if owner.catalogIntents.Load() != intents || owner.catalogAmendments.Load() != &selected || changes.views.Load() != views ||
		changes.leases[constructor] != lease || lease.owner == nil || changes.db.tables.Get(constructor.Name) != constructor {
		t.Fatal("failed constructor cancellation changed the selected original program or registered native resources")
	}
}

// Current declarations share the original schema/data journal. A refused name
// collision leaves its earlier rename/drop/append prefix intact; a supported
// DROP and its savepoint rewind preserve that complete prefix and its rows.
// Ordinary result assertions use the actual native reader. The catalog row
// codec deliberately reads physical cells and is not a user-row projection.
func ordinaryNativeResultRows(target *table, tx *TxContext, columns []string) [][]scm.Scmer {
	merge := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		return scm.NewSlice(append(append([]scm.Scmer(nil), a[0].Slice()...), a[1].Slice()...))
	})
	result := target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), columns,
		scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			row := scm.NewSlice(append([]scm.Scmer(nil), a[1:]...))
			return scm.NewSlice(append(append([]scm.Scmer(nil), a[0].Slice()...), row))
		}), scm.NewSlice(nil), merge, false)
	var rows [][]scm.Scmer
	for _, row := range result.Slice() {
		rows = append(rows, row.Slice())
	}
	return rows
}

func assertSchemaCompositionRows(t *testing.T, target *table, tx *TxContext, columns []string, want [][]scm.Scmer) {
	t.Helper()
	actual := ordinaryNativeResultRows(target, tx, columns)
	sort.Slice(actual, func(i, j int) bool { return actual[i][0].Int() < actual[j][0].Int() })
	if len(actual) != len(want) {
		t.Fatalf("complete original-T rows = %v, want %v", actual, want)
	}
	for i := range want {
		if !scm.Equal(scm.NewSlice(actual[i]), scm.NewSlice(want[i])) {
			t.Fatalf("complete original-T rows = %v, want %v", actual, want)
		}
	}
}

func TestRejectedSupportingNameDropLeavesOriginalStatementUntouched(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-joint-name-drop", 1)
	db := target.schema
	support, _ := CreateTable(nil, db.Name, "support", Safe, false)
	support.CreateColumn(nil, "id", "INT", nil, nil)
	dropped, _ := CreateTable(nil, db.Name, "retired", Safe, false)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	owner := tx.transactionState
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("prior-private")}}, nil, scm.NewNil(), false, nil, tx)
	target.CreateColumn(tx, "added", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
	RenameTable(support, "renamed_support", false, support.RuntimeIdentity, tx)
	DropTable(tx, db.Name, dropped.rawVisibleName(), false)
	point := tx.CreateSavepoint()
	before := support.showColumnsSnapshot.Load()
	// The retired journal profile no longer limits this composition. A real
	// conflicting declaration still rejects before changing the earlier prefix.
	requirePanic(t, func() { RenameTable(support, target.rawVisibleName(), false, support.RuntimeIdentity, tx) })
	if tx.State != TxActive || tx.transactionState != owner || support.showColumnsSnapshot.Load() != before ||
		db.GetTableForTx("renamed_support", false, tx) != support || db.GetTableForTx(dropped.rawVisibleName(), false, tx) != nil ||
		len(target.columnDeclarationsForTx(tx)) != 3 {
		// Diagnostic only: preserve the original six-term refusal oracle.
		// A failed term may make later metadata getters unavailable; report
		// that separately without printing any error, declaration or row.
		var observed, preserved [6]bool
		probe := func(index int, test func() bool) {
			defer func() { _ = recover() }()
			preserved[index] = test()
			observed[index] = true
		}
		probe(0, func() bool { return tx.State == TxActive })
		probe(1, func() bool { return tx.transactionState == owner })
		probe(2, func() bool { return support.showColumnsSnapshot.Load() == before })
		probe(3, func() bool { return db.GetTableForTx("renamed_support", false, tx) == support })
		probe(4, func() bool { return db.GetTableForTx(dropped.rawVisibleName(), false, tx) == nil })
		probe(5, func() bool { return len(target.columnDeclarationsForTx(tx)) == 3 })
		t.Fatalf("refused namespace change damaged earlier original-T schema or data ownership: observed=%v preserved=%v", observed, preserved)
	}
	if !tx.dropCatalogTable(db, "renamed_support", false) || db.GetTableForTx("renamed_support", false, tx) != nil {
		t.Fatal("common schema owner failed the supported renamed-table DROP")
	}
	tx.RollbackToSavepoint(point)
	if db.GetTableForTx("renamed_support", false, tx) != support || db.GetTableForTx(dropped.rawVisibleName(), false, tx) != nil || len(target.Columns) != 3 {
		t.Fatal("DROP rewind lost the surviving original rename/drop/append prefix")
	}
	assertSchemaCompositionRows(t, target, tx, []string{"id", "payload", "added"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(7)},
		{scm.NewInt(2), scm.NewString("prior-private"), scm.NewInt(7)},
	})
	tx.Rollback()
	if db.GetTable("support") != support || db.GetTable(dropped.rawVisibleName()) != dropped || len(target.Columns) != 2 {
		t.Fatal("rollback did not restore the complete original namespace and declarations")
	}
	assertInitializedColumn(t, target, "payload", scm.NewString("row-00000001"), 1)
}

func TestUnpublishedTableDropRefusesThroughItsActualDeclarationOwner(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-original-constructor-drop", 0)
	db := target.schema
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	constructor, _ := CreateTable(tx, db.Name, "original_constructor", Safe, false)
	constructor.CreateColumn(tx, "id", "INT", nil, nil)
	constructor.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(11)}}, nil, scm.NewNil(), false, nil, tx)
	identity, owner := constructor.RuntimeIdentity, tx.transactionState
	point := tx.CreateSavepoint()
	// An escaped same-name copy or a foreign native writer cannot borrow the
	// original definition/native-input lease merely by reproducing its UUID.
	replacement := &table{schema: db, Name: constructor.Name, RuntimeIdentity: identity}
	requirePanic(t, func() { tx.requireDeclarationEndpoint(replacement, maintenanceDrop) })
	foreign := NewTxContext(TxACID)
	defer foreign.Rollback()
	lease, err := constructor.writeAdmission.admit(context.Background(), foreign.transactionState, tableValidatedDeclarationAdmission, false, constructor)
	if lease != nil {
		_ = lease.Close()
	}
	if err == nil || tx.transactionState != owner || db.GetTableForTx(constructor.rawVisibleName(), false, tx) != constructor {
		t.Fatal("foreign writer adopted or changed the original constructor")
	}
	if !tx.dropCatalogTable(db, constructor.rawVisibleName(), false) || db.GetTableForTx(constructor.rawVisibleName(), false, tx) != nil {
		t.Fatal("same original T could not retire its own newly created definition")
	}
	tx.RollbackToSavepoint(point)
	if db.GetTableForTx(constructor.rawVisibleName(), false, tx) != constructor || constructor.RuntimeIdentity != identity || tx.transactionState != owner {
		t.Fatal("savepoint replaced the original constructor generation or transaction")
	}
	assertSchemaCompositionRows(t, constructor, tx, []string{"id"}, [][]scm.Scmer{{scm.NewInt(11)}})
	tx.Rollback()
	if db.GetTable("original_constructor") != nil || db.GetTable(target.rawVisibleName()) != target {
		t.Fatal("full rollback retained the unaccepted constructor or removed an unrelated table")
	}
}

func TestDeclarationProfileDiagnosticGrantsNoNativeRecoveryAuthority(t *testing.T) {
	failure := newCatalogDeclarationProfileConflict("owned-namespace", "profile refused")
	// The shared projection intentionally unwraps Scmer to its ordinary native
	// value. Check complete semantic data, not a wrapper it does not preserve.
	projected := scm.FromAny(nativeFailureOriginalValue(failure))
	if nativeFailurePolicyExcluded(failure) || !projected.IsSlice() || len(projected.Slice()) != 3 ||
		projected.Slice()[0].String() != "catalog-declaration-conflict" ||
		projected.Slice()[1].String() != "owned-namespace" || projected.Slice()[2].String() != "profile refused" {
		t.Fatal("finite semantic refusal lost its ordinary native diagnostic projection")
	}
	unknown := fmt.Errorf("opaque native failure")
	if nativeFailureOriginalValue(unknown) != unknown {
		t.Fatal("unknown native failure was converted into a semantic admission fact")
	}
	for _, excluded := range []error{context.Canceled, context.DeadlineExceeded, &PersistenceFailure{}, &transactionResourceCleanupError{state: TxAborted}} {
		if !nativeFailurePolicyExcluded(excluded) {
			t.Fatalf("failure policy admitted excluded %T", excluded)
		}
	}
}
