/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"
import "github.com/launix-de/memcp/scm"

func TestTruncateAllocatorSavepointAndRecovery(t *testing.T) {
	const name = "truncate_allocator"
	target, persistence := createDurabilityTestTable(t, name, 0)
	target.AlterColumn(nil, "id", "auto_increment", scm.NewBool(true))
	target.reserveLocalAutoIncrement(tableIDExplicit{}, 41)
	before := target.localTableAllocator()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	point := tx.CreateSavepoint()
	target.truncateRows(tx, true, false)
	first := target.currentTableAllocator(tx)
	if target.localTableAllocator() != before || first.Version != 2 || first.Epoch == "" ||
		first.Current != 1 || first.Next != 1 || !first.HasNext || !first.IssuedKnown ||
		first.Issued || first.High != 0 || first.HighAllocated {
		t.Fatalf("incorrect private restart: %+v", first)
	}
	if got := target.reserveAutoIncrement(tableIDExplicit{}, 2, tx); got.First != 1 || got.Last != 2 {
		t.Fatalf("wrong first block: %+v", got)
	}
	tx.RollbackToSavepoint(point)
	if target.currentTableAllocator(tx) != before || target.localTableAllocator() != before {
		t.Fatal("savepoint discarded the original allocator")
	}
	target.truncateRows(tx, true, false)
	selected := target.currentTableAllocator(tx)
	if selected.Epoch == first.Epoch || selected.Issued {
		t.Fatal("repeated clear reused the discarded epoch")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if target.localTableAllocator() != selected {
		t.Fatal("commit did not select the fresh epoch")
	}
	if got := target.reserveLocalAutoIncrement(tableIDExplicit{}, 1); got.First != 1 {
		t.Fatalf("first committed reservation: %+v", got)
	}
	issued := target.localTableAllocator()
	if issued.High != 1 || !issued.HighAllocated || !issued.Issued || issued.Next != 2 {
		t.Fatalf("reservation inherited a discarded highwater: %+v", issued)
	}
	if recovered := reloadTableFromPersistence(t, name, persistence).localTableAllocator(); recovered != issued {
		t.Fatalf("recovered %+v, want %+v", recovered, issued)
	}
}

func TestTruncateAllocatorColumnOrigin(t *testing.T) {
	target := &table{schema: &database{Name: "truncate_origin"}, RuntimeIdentity: "11111111-1111-4111-8111-111111111111"}
	target.Columns = []*column{{Name: "generated", AutoIncrement: true, generatedIDs: &columnIDGeneration{1, 7}}}
	target.initializeNewAllocator(1)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	target.truncateTableIDs(tx)
	state := target.currentTableAllocator(tx)
	if state.Start != 1 || state.High != 0 || state.Issued || state.Current != 7 || state.Next != 7 {
		t.Fatalf("column origin and table provenance diverged: %+v", state)
	}
	if got := target.reserveAutoIncrement(tableIDExplicit{}, 1, tx); got.First != 7 {
		t.Fatalf("expected the appended column's seed, got %+v", got)
	}
}

func TestClearRejectsRetiredHandleBeforeCapturingUndo(t *testing.T) {
	old, _ := createDurabilityTestTable(t, "clear_generation", 1)
	db, name := old.schema, old.Name
	DropTable(nil, db.Name, name, false)
	current, _ := CreateTable(nil, db.Name, name, Safe, false)
	current.CreateColumn(nil, "id", "INT", nil, nil)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	requirePanic(t, func() { old.truncateRows(tx, true, false) })
	rollbackStatementAdmissionTransaction(tx)
	if db.tables.Get(name) != current || current.retired.Load() {
		t.Fatal("an obsolete clear restored an earlier table generation")
	}
}
