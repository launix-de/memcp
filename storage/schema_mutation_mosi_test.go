/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"testing"

	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

func schemaMOSIFailure(body func()) (failure any) {
	defer func() { failure = recover() }()
	body()
	return nil
}

func schemaMOSIFixture(t *testing.T, name string, replicated bool) (*table, *replicationManager) {
	t.Helper()
	target, _ := nativeCatalogDurabilityFixture(t, name, 1)
	previous := replication.Load()
	t.Cleanup(func() { replication.Store(previous) })
	var manager *replicationManager
	if replicated {
		manager = replicaRecoveryFixture()
	}
	replication.Store(manager)
	return target, manager
}

func TestSchemaMutationMOSIRetainsSameOriginalAcrossNestedWriter(t *testing.T) {
	target, manager := schemaMOSIFixture(t, "schema-mosi-nested", true)
	db := target.schema
	identity := target.RuntimeIdentity
	var retained *schemaMutationMOSILease
	var cell *replicaCell
	schemaAutocommit(func(owner *TxContext) {
		owner.retainSchemaMutationMOSI(db)
		retained = owner.schemaMutationMOSI(db)
		cell = manager.lookupCell(mosiResource{Database: db.Name})
		if retained == nil || retained.adapter != manager || retained.transaction != owner.transactionState || retained.cell != cell || cell == nil || !cell.ownstate.Writing() {
			t.Fatal("pre-definition native writer is not retained by its actual original transaction")
		}
		if lease := owner.schemaLease(db); lease == nil || lease.write || lease.readLocked.Load() || lease.reader.Load() != nil {
			t.Fatal("fresh native acquisition retained a local definition/read lock or forged a ready writer")
		}
		finish := owner.beginTriggerDeclarationPublication([]*table{target})
		defer finish()
		if target.triggerDeclarationWriter == nil || target.triggerDeclarationWriter.transaction != owner.transactionState || target.RuntimeIdentity != identity {
			t.Fatal("header reservation lost its current native endpoint or original transaction")
		}
		owner.writeSchema(db)
		if owner.readySchemaLease(db) == nil || owner.schemaMutationMOSI(db) != retained {
			t.Fatal("local definition publication replaced the original pre-definition native owner")
		}
		// Nested GetWrite borrows the actual ready writer. Returning that borrow
		// cannot release either the schema access or the original native depth.
		db.GetWrite(owner).Release()
		foreign := NewTxContext(TxACID)
		defer foreign.Rollback()
		_, release, admitted := manager.writeResource(mosiResource{Database: db.Name}, foreign, false, nil)
		if admitted || release != nil || !cell.ownstate.Writing() {
			t.Fatal("nested native access release exposed the original write interval to a foreign transaction")
		}
	})
	if retained == nil || !retained.closed.Load() || cell.ownstate.Writing() || target.triggerDeclarationWriter != nil || target.RuntimeIdentity != identity {
		t.Fatal("accepted original decision did not retire both real native writer depths and header reservation")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSchemaMutationMOSISelectedAbsenceRejectsNewAdapterBeforeAcquisition(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-mosi-absence", false)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	finish := owner.beginTriggerDeclarationPublication([]*table{target})
	defer finish()
	selected := owner.schemaMutationMOSI(target.schema)
	if selected == nil || selected.adapter != nil || selected.cell != nil || selected.release != nil {
		t.Fatal("local selected-adapter absence was not retained as a real admission observation")
	}
	manager := replicaRecoveryFixture()
	replication.Store(manager)
	for _, action := range []func(){
		func() { owner.writeSchema(target.schema) },
		func() { target.schema.GetWrite(owner).Release() },
	} {
		if failure := schemaMOSIFailure(action); failure != "schema mutation native adapter changed during admission" {
			t.Fatalf("changed selected mode did not refuse before acquisition: %v", failure)
		}
		if manager.lookupCell(mosiResource{Database: target.schema.Name}) != nil || owner.schemaLease(target.schema).write {
			t.Fatal("mode refusal acquired new MOSI rights or a local definition writer under reserved headers")
		}
	}
	replication.Store(nil)
	finish()
	owner.Rollback()
	if !selected.closed.Load() || target.triggerDeclarationWriter != nil {
		t.Fatal("refused mode change left the original admission/header resources live")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSchemaMutationMOSILocalReaderRefusalKeepsOriginalOracle(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-mosi-reader", false)
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	target.retainTriggerDeclarations(reader)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	if failure := schemaMOSIFailure(func() { owner.beginTriggerDeclarationPublication([]*table{target}) }); failure != "native trigger declarations are in use; retry after the transaction finishes" {
		t.Fatalf("local retained-reader admission changed its existing refusal: %v", failure)
	}
	if target.triggerDeclarationWriter != nil || nativeHeaderReaderCount(target) != 1 {
		t.Fatal("pre-definition preparation altered the actual retained reader or published a writer")
	}
	owner.Rollback()
	reader.Rollback()
	if nativeHeaderReaderCount(target) != 0 {
		t.Fatal("retained reader did not drain through its original owner")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSchemaMutationMOSIRejectsReplacedSelectedEndpoint(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-mosi-replaced", false)
	db := target.schema
	identity := target.RuntimeIdentity
	schemaAutocommit(func(owner *TxContext) {
		intent := newNativeDeclarationIntent(db, target, target.catalogVisibleMetadata())
		owner.retainSchemaMutationMOSI(db)
		DropTable(nil, db.Name, target.Name, false)
		replacement, created := CreateTable(nil, db.Name, target.Name, Safe, false)
		if !created || replacement == target || replacement.RuntimeIdentity == identity {
			t.Fatal("real DROP/CREATE did not replace the selected native generation")
		}
		replacement.CreateColumn(nil, "id", "INT", nil, nil)
		replacement.CreateColumn(nil, "payload", "TEXT", nil, nil)
		replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("replacement")}}, nil, scm.NewNil(), false, nil)
		if failure := schemaMOSIFailure(func() { owner.beginTriggerDeclarationPublication([]*table{target}) }); failure != "trigger declaration acquisition belongs to another native endpoint" {
			t.Fatalf("stale selected native table was not refused: %v", failure)
		}
		if failure := schemaMOSIFailure(func() { intent.requireCurrent(owner, target) }); failure != "table DROP declaration intent belongs to another native generation" {
			t.Fatalf("existing DROP intent was rebound after acquisition: %v", failure)
		}
		if replacement.triggerDeclarationWriter != nil || target.triggerDeclarationWriter != nil {
			t.Fatal("stale endpoint preparation reserved a replacement or retired header")
		}
		retirementAssertRows(t, replacement, nil, map[int64]string{2: "replacement"})
	})
}

func TestSchemaMutationMOSIResourceSurvivesActualSavepointAndRollsBackRows(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-mosi-savepoint", false)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("prior")}}, nil, scm.NewNil(), false, nil, owner)
	point := owner.CreateSavepoint()
	finish := owner.beginTriggerDeclarationPublication([]*table{target})
	owner.writeSchema(target.schema)
	finish()
	retained := owner.schemaMutationMOSI(target.schema)
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(100), scm.NewString("later")}}, nil, scm.NewNil(), false, nil, owner)
	owner.RollbackToSavepoint(point)
	if retained == nil || retained.closed.Load() || owner.schemaMutationMOSI(target.schema) != retained || target.triggerDeclarationWriter == nil || target.triggerDeclarationWriter.transaction != owner.transactionState {
		t.Fatal("statement restoration detached or replaced the actual original native/header resource")
	}
	retirementAssertRows(t, target, owner, map[int64]string{1: "row-00000001", 99: "prior"})
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
	owner.Rollback()
	if !retained.closed.Load() || target.triggerDeclarationWriter != nil {
		t.Fatal("terminal original rollback retained native/header admission")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSchemaMutationMOSIPrecedesOrdinaryDefinitionWriter(t *testing.T) {
	target, manager := schemaMOSIFixture(t, "schema-mosi-ordinary", true)
	db := target.schema
	schemaAutocommit(func(owner *TxContext) {
		owner.retainSchemaMutationMOSI(db)
		cell := manager.lookupCell(mosiResource{Database: db.Name})
		if cell == nil || !cell.ownstate.Writing() || owner.readySchemaLease(db) != nil {
			t.Fatal("original pre-definition native owner was not established independently of definitionMu")
		}
		foreign := NewTxContext(TxACID)
		defer foreign.Rollback()
		foreign.readSchema(db, schemaReadDefinitions, nil, nil)
		if failure := schemaMOSIFailure(func() { foreign.writeSchema(db) }); failure != "schema upgrade cannot wait while retaining an earlier definition; retry transaction" {
			t.Fatalf("ordinary writer did not use the same checked native admission: %v", failure)
		}
		if lease := foreign.schemaLease(db); lease == nil || lease.write || !lease.readLocked.Load() || foreign.schemaMutationMOSI(db) != nil {
			t.Fatal("refused ordinary native admission acquired a local definition writer or published a partial capability")
		}
		if target.triggerDeclarationWriter != nil || !cell.ownstate.Writing() {
			t.Fatal("ordinary admission changed the retained native owner or reserved trigger headers")
		}
		foreign.Rollback()
		owner.writeSchema(db)
		if owner.readySchemaLease(db) == nil || !cell.ownstate.Writing() {
			t.Fatal("ordinary schema writer lost the original retained native interval")
		}
	})
	if manager.lookupCell(mosiResource{Database: db.Name}).ownstate.Writing() {
		t.Fatal("ordinary original decision left its native writer live")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSchemaMOSIOperationTransferKeepsDefinitionLockOrder(t *testing.T) {
	for _, replicated := range []bool{false, true} {
		name := "local"
		if replicated {
			name = "replicated"
		}
		t.Run(name, func(t *testing.T) {
			target, manager := schemaMOSIFixture(t, "schema-mosi-operation-"+name, replicated)
			db := target.schema
			native := db.acquireSchemaMOSI(nil, effectiveSchemaReplication(db), nil)
			defer native.Close()
			if native.owner != nil || native.adapter != manager || native.closed.Load() {
				t.Fatal("operation did not retain its actual selected native admission")
			}
			if !db.catalogPublicationMu.TryLock() {
				t.Fatal("native-only operation admission prematurely held catalog publication")
			}
			db.catalogPublicationMu.Unlock()
			if manager == nil {
				// With selected absence there is no native writer serialization.
				// A real ordinary definition writer must still complete before the
				// operation takes its definition read/publication ownership.
				schemaAutocommit(func(owner *TxContext) { owner.writeSchema(db) })
			} else {
				if native.cell == nil || !native.cell.ownstate.Writing() {
					t.Fatal("actual operation native writer was not retained")
				}
				foreign := NewTxContext(TxACID)
				defer foreign.Rollback()
				_, release, admitted := manager.writeResource(mosiResource{Database: db.Name}, foreign, false, nil)
				if admitted || release != nil {
					t.Fatal("operation's native interval admitted an unrelated writer")
				}
			}
			db.definitionMu.RLock()
			defer db.definitionMu.RUnlock()
			// This transfers the ONE actual nil-owner access. Calling GetWrite
			// again would be a different nil owner, not a nested native write.
			access, unchanged := db.publishSchemaMOSI(nil, native)
			if !unchanged || native.closed.Load() {
				t.Fatal("late publication did not consume the actual operation's native access")
			}
			access.Release()
			if !native.closed.Load() || manager != nil && native.cell.ownstate.Writing() {
				t.Fatal("operation publication did not release its one native owner")
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
	t.Run("changed-selected-absence", func(t *testing.T) {
		target, _ := schemaMOSIFixture(t, "schema-mosi-operation-changed", false)
		db := target.schema
		native := db.acquireSchemaMOSI(nil, effectiveSchemaReplication(db), nil)
		defer native.Close()
		manager := replicaRecoveryFixture()
		replication.Store(manager)
		db.definitionMu.RLock()
		defer db.definitionMu.RUnlock()
		access, unchanged := db.publishSchemaMOSI(nil, native)
		if unchanged {
			access.Release()
			t.Fatal("operation silently rebound selected absence under its definition reader")
		}
		if !native.closed.Load() || access.release != nil || manager.lookupCell(mosiResource{Database: db.Name}) != nil {
			t.Fatal("changed-mode operation acquired another native writer or retained publication")
		}
	})
}
