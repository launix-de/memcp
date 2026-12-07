/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// The finite declaration ABI is decoded by the real existing native owner.
// No persisted schema bytes, runtime epochs, mode flags or rights are forged.
func initializedOwnerDefinitions(name string) []nativeColumnInitializationDefinition {
	return decodeNativeColumnInitialization(scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{
		scm.NewString(name), scm.NewString("INT"), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("null"), scm.NewBool(false), scm.NewString("default"), scm.NewInt(7), scm.NewString("fill_existing"), scm.NewBool(true)}), scm.NewNil(),
	})}))
}

func initializedOwnerAssertDrained(t *testing.T, tx *TxContext, target *table, pins int64) {
	t.Helper()
	tx.schemas.mu.Lock()
	schemas := tx.schemas.leases.Load() == nil && len(tx.schemas.undo) == 0 && len(tx.schemas.maintenance) == 0 && tx.schemas.nativeInputs.Load() == nil
	tx.schemas.mu.Unlock()
	tx.resources.mu.Lock()
	resources := tx.resources.closed && len(tx.resources.entries) == 0 && tx.resources.constructing == 0
	tx.resources.mu.Unlock()
	target.writeAdmission.mu.Lock()
	_, writer := target.writeAdmission.writers[tx.transactionState]
	endpoint := !writer && target.writeAdmission.declaration == nil && target.writeAdmission.statement == nil
	target.writeAdmission.mu.Unlock()
	if !schemas || !resources || !endpoint || target.schema.localCatalogPins.Load() != pins || tx.shards.Load() != nil || tx.decisionPending() {
		t.Fatalf("actual initialized owner not drained: schema=%t resource=%t endpoint=%t pins=%d want=%d", schemas, resources, endpoint, target.schema.localCatalogPins.Load(), pins)
	}
}

func TestInitializedColumnReusesOriginalStandaloneOwnerAcrossSavepoint(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "initialized_owner_savepoint", 2)
	db := target.schema
	epoch, tableID := db.incarnationID(), target.RuntimeIdentity
	pins := db.localCatalogPins.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	schemaSourcePayload(target, tx, nativeMutationUpdate, "changed")
	original := tx.transactionState
	admission := tx.admitStandaloneMutation(db)
	before := tx.CreateSavepoint()
	if !tx.appendInitializedColumns(target, initializedOwnerDefinitions("filled")) {
		t.Fatal("actual initialized declaration was not accepted")
	}
	if tx.transactionState != original || tx.admitStandaloneMutation(db) != admission || db.localCatalogPins.Load() != pins+1 || tx.readySchemaLease(db) == nil || !tx.ownsSchemaNativeInput(target) {
		t.Fatal("initialized ADD did not retain the SAME original mode/schema/input owners")
	}
	assertDeclarationEventRows(t, target, tx, []string{"id", "payload", "filled"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("changed"), scm.NewInt(7)}, {scm.NewInt(2), scm.NewString("changed"), scm.NewInt(7)}})
	tx.RollbackToSavepoint(before)
	if _, ok := target.ResolveColumnName("filled", false); ok {
		t.Fatal("savepoint kept initialized declaration")
	}
	retirementAssertRows(t, target, tx, map[int64]string{1: "changed", 2: "changed"})
	if tx.admitStandaloneMutation(db) != admission || db.incarnationID() != epoch || target.RuntimeIdentity != tableID {
		t.Fatal("savepoint retargeted original owner or identity")
	}
	tx.Rollback()
	initializedOwnerAssertDrained(t, tx, target, pins)
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001", 2: "row-00000002"})
}

func TestInitializedColumnAcceptedCommitReopensSameGeneration(t *testing.T) {
	target, persistence := createDurabilityTestTable(t, "initialized_owner_reopen", 2)
	db := target.schema
	epoch, tableID := db.incarnationID(), target.RuntimeIdentity
	address := target.nativeAddress(nil)
	pins := db.localCatalogPins.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	if !tx.appendInitializedColumns(target, initializedOwnerDefinitions("filled")) {
		t.Fatal("initialized ADD did not publish")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	initializedOwnerAssertDrained(t, tx, target, pins)
	want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(7)}, {scm.NewInt(2), scm.NewString("row-00000002"), scm.NewInt(7)}}
	assertDeclarationEventRows(t, target, nil, []string{"id", "payload", "filled"}, want)
	restored := compatibleHeaderReload(t, db, persistence)
	if restored.schema.incarnationID() != epoch || restored.RuntimeIdentity != tableID || restored.schema.resolveNativeAddress(address, nil) != restored {
		t.Fatal("accepted reopen changed its actual database/table/source epoch")
	}
	read := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(read)
	read.readSchema(restored.schema, schemaReadDefinitions, nil, nil)
	if got := schemaIdentity(read, restored.schema.Name); !got.IsString() || got.String() != epoch {
		t.Fatal("pure retained-reader identity changed after reopen")
	}
	read.Rollback()
	assertDeclarationEventRows(t, restored, nil, []string{"id", "payload", "filled"}, want)
}

func TestInitializedColumnDefiniteWALFailurePreservesEarlierOriginalRows(t *testing.T) {
	target, persistence := createDurabilityTestTable(t, "initialized_owner_abort", 2)
	db := target.schema
	epoch, tableID := db.incarnationID(), target.RuntimeIdentity
	semantic := target.showColumnsSnapshot.Load().metadata.declarations
	pins := db.localCatalogPins.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	schemaSourcePayload(target, tx, nativeMutationUpdate, "prior")
	admission := tx.admitStandaloneMutation(db)
	probe := &compatibleHeaderWALProbe{mode: "abort", hook: func() {}}
	restore := compatibleHeaderInstallWALProbe(t, db, probe)
	defer restore()
	failure := compatibleHeaderFailure(func() { tx.appendInitializedColumns(target, initializedOwnerDefinitions("failed")) })
	restore()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "injected COLUMN row write failure") || !probe.columnSeen || !probe.faultSeen || probe.commitSeen || tx.State != TxActive {
		t.Fatalf("did not observe genuine pre-authority COLUMN statement failure: %v", failure)
	}
	if _, ok := target.ResolveColumnName("failed", false); ok || target.showColumnsSnapshot.Load().metadata.declarations != semantic {
		t.Fatal("statement abort lost original semantic header")
	}
	if tx.admitStandaloneMutation(db) != admission || db.incarnationID() != epoch || target.RuntimeIdentity != tableID {
		t.Fatal("statement abort replaced native owner/epoch")
	}
	retirementAssertRows(t, target, tx, map[int64]string{1: "prior", 2: "prior"})
	tx.Rollback()
	initializedOwnerAssertDrained(t, tx, target, pins)
	restored := compatibleHeaderReload(t, db, persistence)
	if _, ok := restored.ResolveColumnName("failed", false); ok || restored.schema.incarnationID() != epoch || restored.RuntimeIdentity != tableID {
		t.Fatal("cold recovery retained failed declaration or changed epoch")
	}
	retirementAssertRows(t, restored, nil, map[int64]string{1: "row-00000001", 2: "row-00000002"})
}

func TestInitializedColumnActualMaintenanceRefusesBeforeDeclaration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "initialized_owner_maintenance", 1)
	db := target.schema
	epoch, tableID := db.incarnationID(), target.RuntimeIdentity
	semantic := target.showColumnsSnapshot.Load().metadata.declarations
	pins := db.localCatalogPins.Load()
	maintenance := db.admitLocalCatalog(true)
	defer maintenance.Close()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	failure := compatibleHeaderFailure(func() { tx.appendInitializedColumns(target, initializedOwnerDefinitions("blocked")) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "active maintenance") {
		t.Fatalf("actual maintenance did not refuse native admission: %v", failure)
	}
	if target.showColumnsSnapshot.Load().metadata.declarations != semantic || tx.schemaLease(db) != nil || db.localCatalogPins.Load() != pins || db.incarnationID() != epoch || target.RuntimeIdentity != tableID {
		t.Fatal("refused maintenance changed schema/identity or granted a pin")
	}
	tx.Rollback()
	maintenance.Close()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestInitializedColumnReplacedDatabaseAndFinishedTransactionRefuse(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "initialized_owner_replaced", 1)
	name := target.schema.Name
	originalEpoch := target.schema.incarnationID()
	if !DropDatabase(name, false) || !CreateDatabase(name, false) {
		t.Fatal("actual native database replacement failed")
	}
	replacement := GetDatabase(name)
	t.Cleanup(replacement.closeTransactionLog)
	if replacement == target.schema || replacement.incarnationID() == originalEpoch {
		t.Fatal("replacement reused old actual owner/epoch")
	}
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	failure := compatibleHeaderFailure(func() { tx.appendInitializedColumns(target, initializedOwnerDefinitions("stale")) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "owner was replaced") || tx.schemaLease(target.schema) != nil || replacement.localCatalogPins.Load() != 0 {
		t.Fatalf("old database handle obtained replacement authority: %v", failure)
	}
	tx.Rollback()
	fresh, made := CreateTable(nil, name, "fresh", Safe, false)
	if !made {
		t.Fatal("fresh native target was not created")
	}
	closed := statementAdmissionTransaction(false)
	closed.Rollback()
	failure = compatibleHeaderFailure(func() { closed.appendInitializedColumns(fresh, initializedOwnerDefinitions("closed")) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "original local ACID transaction") || len(fresh.Columns) != 0 {
		t.Fatalf("finished original transaction gained initialized admission: %v", failure)
	}
}

func TestInitializedColumnCursorStabilityDoesNotAcquireStandaloneOwner(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "initialized_owner_mode", 1)
	db := target.schema
	pins := db.localCatalogPins.Load()
	semantic := target.showColumnsSnapshot.Load().metadata.declarations
	tx := NewTxContext(TxCursorStability)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	defer rollbackStatementAdmissionTransaction(tx)
	failure := compatibleHeaderFailure(func() { tx.appendInitializedColumns(target, initializedOwnerDefinitions("wrong_mode")) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "original local ACID transaction") || tx.schemaLease(db) != nil || db.localCatalogPins.Load() != pins || target.showColumnsSnapshot.Load().metadata.declarations != semantic {
		t.Fatalf("unsupported actual mode acquired declaration rights: %v", failure)
	}
	tx.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestInitializedColumnGeneratedIDsRetainObservedAllocatorAndColdRows(t *testing.T) {
	target, persistence := createDurabilityTestTable(t, "initialized_owner_ids", 2)
	db := target.schema
	epoch, tableID := db.incarnationID(), target.RuntimeIdentity
	pins := db.localCatalogPins.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	state := target.currentTableAllocator(tx)
	if !state.IssuedKnown || state.Issued {
		t.Fatal("real fixture did not supply proven-unused native allocator")
	}
	definitions := decodeNativeColumnInitialization(scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{
		scm.NewString("generated"), scm.NewString("INT"), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("null"), scm.NewBool(false), scm.NewString("fill_existing"), scm.NewBool(true), scm.NewString("auto_increment"), scm.NewBool(true)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("table-id"), scm.NewInt(1), scm.NewString(tableAllocatorToken(state)), scm.NewString("42"), scm.NewString("2147483647")}),
	})}))
	if !tx.appendInitializedColumns(target, definitions) {
		t.Fatal("genuine observed generated-ID declaration failed")
	}
	if db.localCatalogPins.Load() != pins+1 || tx.readySchemaLease(db) == nil || !tx.ownsSchemaNativeInput(target) {
		t.Fatal("generated-ID setup lost actual mode/schema/input owners")
	}
	rows := ordinaryNativeResultRows(target, tx, []string{"id", "payload", "generated"})
	sort.Slice(rows, func(i, j int) bool { return rows[i][0].Int() < rows[j][0].Int() })
	ids := make([]int64, 0, len(rows))
	if len(rows) != 2 {
		t.Fatalf("generated full rows=%v", rows)
	}
	for i, row := range rows {
		if len(row) != 3 || !row[0].IsInt() || row[0].Int() != int64(i+1) || !row[1].IsString() || row[1].String() != fmt.Sprintf("row-%08d", i+1) || !row[2].IsInt() {
			t.Fatalf("generated complete typed row=%v", row)
		}
		ids = append(ids, row[2].Int())
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if ids[0] != 42 || ids[1] != 43 {
		t.Fatalf("generated range=%v, want exactly42,43", ids)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	initializedOwnerAssertDrained(t, tx, target, pins)
	restored := compatibleHeaderReload(t, db, persistence)
	if restored.schema.incarnationID() != epoch || restored.RuntimeIdentity != tableID {
		t.Fatal("generated-ID reopen changed database/table epoch")
	}
	actual := ordinaryNativeResultRows(restored, nil, []string{"id", "payload", "generated"})
	sort.Slice(actual, func(i, j int) bool { return actual[i][0].Int() < actual[j][0].Int() })
	if !columnLifecycleRowsEqual(actual, rows) {
		t.Fatalf("generated complete recovery rows=%v, want%v", actual, rows)
	}
	current := restored.currentTableAllocator(nil)
	if !current.IssuedKnown || !current.Issued || current.Current != 43 || !current.HasNext || current.Next != 44 {
		t.Fatalf("recovered native allocator lost accepted range: %+v", current)
	}
}
