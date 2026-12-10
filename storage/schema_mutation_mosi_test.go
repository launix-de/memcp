/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"testing"
	"time"

	"github.com/google/uuid"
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
		if owner.schemaLease(db) != nil {
			t.Fatal("fresh native-only acquisition manufactured a schema read placeholder")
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
		if manager.lookupCell(mosiResource{Database: target.schema.Name}) != nil || owner.schemaLease(target.schema) != nil {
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
			native := db.acquireSchemaMOSI(nil, effectiveSchemaReplication(db), nil, true)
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
		native := db.acquireSchemaMOSI(nil, effectiveSchemaReplication(db), nil, true)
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

// A real refused header setup can leave M owned by the original without ANY
// local schema lease. Savepoint restoration must preserve that native lifetime;
// a later nil-proof acquisition cannot wait for an unrelated original's M.
func TestSchemaMutationMOSIFailedHeaderKeepsNonwaitingNativeScheduling(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-mosi-failed-header", false)
	secondName := "schema-mosi-failed-header-other"
	if databases.Get(secondName) != nil {
		t.Fatal("second native namespace must be absent before fixture construction")
	}
	oldPartitions := nativeCatalogTestPartitions(secondName)
	t.Cleanup(func() {
		if db := databases.Get(secondName); db != nil {
			db.closeTransactionLog()
			databases.Remove(secondName)
		}
		publishCatalogShards(secondName, nil)
		publishCatalogShards(secondName, &oldPartitions)
	})
	if !CreateDatabase(secondName, false) {
		t.Fatal("actual second native namespace was not constructed")
	}
	second := databases.Get(secondName)
	if second == nil {
		t.Fatal("actual second namespace is not installed")
	}
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	target.retainTriggerDeclarations(reader)
	manager := replicaRecoveryFixture()
	previous := replication.Swap(manager)
	t.Cleanup(func() { replication.Store(previous) })
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	point := owner.CreateSavepoint()
	if failure := schemaMOSIFailure(func() { owner.beginTriggerDeclarationPublication([]*table{target}) }); failure != "native trigger declarations are in use; retry after the transaction finishes" {
		t.Fatalf("actual retained header reader did not refuse setup: %v", failure)
	}
	retained := owner.schemaMutationMOSI(target.schema)
	if retained == nil || retained.adapter != manager || !retained.cell.ownstate.Writing() || owner.schemaLease(target.schema) != nil || !owner.resources.schemaMOSIAdmitted {
		t.Fatal("failed header setup did not retain its genuine lease-free M scheduling fact")
	}
	owner.RollbackToSavepoint(point)
	if owner.schemaMutationMOSI(target.schema) != retained || retained.closed.Load() || !retained.cell.ownstate.Writing() || owner.schemaLease(target.schema) != nil || !owner.resources.schemaMOSIAdmitted {
		t.Fatal("savepoint restoration erased or replaced the actual retained M")
	}
	foreign := manager.declareShardResource(mosiResource{Database: second.Name}, uuid.NewString(), false)
	if foreign.ownstate.Phase() != mosi.IO || foreign.clusterstate.Phase() != mosi.M {
		t.Fatal("actual foreign schema authority was not declared through its native owner")
	}
	if failure := schemaMOSIFailure(func() { owner.writeSchema(second) }); failure != "schema access conflicts with another schema transaction; retry transaction" {
		t.Fatalf("prior lease-free M did not refuse before a new definition/schema wait: %v", failure)
	}
	if owner.schemaLease(second) != nil || owner.schemaMutationMOSI(second) != nil || foreign.ownstate.Writing() || foreign.ownstate.Phase() != mosi.IO || !retained.cell.ownstate.Writing() {
		t.Fatal("refused follow-up acquired schema rights or retired the earlier original M")
	}
	oldState := owner.transactionState
	owner.Rollback()
	if !retained.closed.Load() || retained.cell.ownstate.Writing() || owner.resources.schemaMOSIAdmitted {
		t.Fatal("terminal cleanup did not retire the actual M and its scheduling fact")
	}
	owner.reset(TxACID)
	if owner.transactionState == oldState || owner.resources.schemaMOSIAdmitted || owner.schemaMutationMOSI(target.schema) != nil {
		t.Fatal("a fresh original inherited another original's M scheduling state")
	}
	reader.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

// Exercise the real read installed in the nil-check/retainer gap without a fake
// lease: only the current invocation can report it, never a reusable cap's past.
func TestSchemaMutationMOSITransientReadResultDoesNotRememberReleasedRead(t *testing.T) {
	for _, replicated := range []bool{false, true} {
		name := "local"
		if replicated {
			name = "replicated"
		}
		t.Run(name, func(t *testing.T) {
			target, manager := schemaMOSIFixture(t, "schema-mosi-read-result-"+name, replicated)
			db := target.schema
			schemaAutocommit(func(owner *TxContext) {
				if owner.schemaLease(db) != nil {
					t.Fatal("fresh original already has a schema lease")
				}
				owner.readSchema(db, schemaReadDefinitions, nil, nil)
				actual := owner.schemaLease(db)
				if actual == nil || !actual.readLocked.Load() {
					t.Fatal("real complete definition read was not admitted")
				}
				if !owner.retainSchemaMutationMOSI(db) || owner.schemaLease(db) != actual || actual.reader.Load() != nil {
					t.Fatal("this-call result lost the actual current read or original lease")
				}
				if replicated {
					if actual.readLocked.Load() || owner.retainSchemaMutationMOSI(db) {
						t.Fatal("reusable native capability remembered a relinquished definition read")
					}
				} else if !actual.readLocked.Load() || !owner.retainSchemaMutationMOSI(db) {
					t.Fatal("selected absence released its actual read before the writer queue")
				}
				if owner.resources.schemaMOSIAdmitted != (manager != nil) {
					t.Fatal("selected absence was confused with an actual positive M")
				}
				owner.writeSchema(db)
				if owner.readySchemaLease(db) == nil {
					t.Fatal("actual existing-lease ordinary writer did not complete its native admission")
				}
			})
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

// Selected absence must not open a checked-read gap before the existing writer
// queue. Two real originals establish the interleaving; no fake lease or retry.
func TestLocalSchemaPreparationKeepsReadUntilActualWriterQueue(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "schema-local-read-queue", false)
	db := target.schema
	owner := NewTxContext(TxACID)
	owner.autoCommit = true
	original := owner.transactionState
	defer owner.Rollback()
	owner.readSchema(db, schemaReadDefinitions, nil, nil)
	actual := owner.schemaLease(db)
	if actual == nil || !actual.readLocked.Load() {
		t.Fatal("fixture did not acquire its actual definition read")
	}
	owner.retainSchemaMutationMOSI(db)
	if owner.schemaLease(db) != actual || !actual.readLocked.Load() {
		t.Fatal("local native preparation released its read before the writer queue")
	}
	retained := owner.schemaMutationMOSI(db)
	if retained == nil || retained.adapter != nil || retained.transaction != original {
		t.Fatal("local selected absence lost its original native owner")
	}

	foreign := NewTxContext(TxACID)
	foreign.autoCommit = true
	foreignReady := make(chan struct{})
	foreignDone := make(chan any, 1)
	joinedForeign := false
	defer func() {
		// The owner's writer attempt runs synchronously below: no owner method
		// can be active when cleanup releases its actual original read/writer.
		owner.Rollback()
		if !joinedForeign {
			select {
			case failure := <-foreignDone:
				if failure != nil {
					t.Error("foreign owner failed while draining", failure)
				}
			case <-time.After(4 * time.Second):
				t.Error("foreign original did not drain after owner rollback")
			}
		}
	}()
	go func() {
		foreignDone <- schemaMOSIFailure(func() {
			defer foreign.Rollback()
			foreign.writeSchema(db)
			close(foreignReady)
			// Hold the actual foreign writer until the owner has joined its
			// definition wait; always release it on a bounded failed observation.
			if !awaitDeclarationSetup(func() bool {
				db.definitionMu.mu.Lock()
				waiting := db.definitionMu.changed != nil
				db.definitionMu.mu.Unlock()
				return waiting
			}) {
				panic("owner did not join the actual foreign definition writer")
			}
		})
	}()
	if !awaitDeclarationSetup(func() bool {
		db.definitionMu.mu.Lock()
		waiting := db.definitionMu.changed != nil
		db.definitionMu.mu.Unlock()
		select {
		case <-foreignReady:
			return true
		default:
			return waiting
		}
	}) {
		t.Fatal("foreign original never reached actual definition admission")
	}
	select {
	case <-foreignReady:
		t.Fatal("foreign writer overtook the retained local definition read")
	default:
	}

	if failure := schemaMOSIFailure(func() { owner.writeSchema(db) }); failure != nil {
		t.Fatal("fresh original failed instead of completing the existing writer queue", failure)
	}
	failure := awaitDeclarationResult(t, foreignDone)
	joinedForeign = true
	if failure != nil {
		t.Fatal("foreign writer did not finish its actual original", failure)
	}
	select {
	case <-foreignReady:
	default:
		t.Fatal("owner acquired definitions without the queued foreign writer finishing first")
	}
	if owner.transactionState != original || owner.readySchemaLease(db) == nil || owner.schemaMutationMOSI(db) != retained {
		t.Fatal("writer queue replaced the original native owner or actual admission")
	}
	owner.Rollback()
	if !retained.closed.Load() || owner.schemaLease(db) != nil || foreign.schemaLease(db) != nil {
		t.Fatal("terminal cleanup retained an actual schema/native admission")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}
