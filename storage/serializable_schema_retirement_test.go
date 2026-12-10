/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"sync"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// These tests require serializable-original-schema-retirement-r1. They use the
// same real storage/bootstrap fixture as the schema composition tests. No test
// manufactures a transactionState, validation, witness, schema lease or DROP.
func retirementSerializableTransaction(t *testing.T) *TxContext {
	t.Helper()
	tx := NewTxContext(TxACID)
	t.Cleanup(func() {
		if tx.State == TxActive {
			tx.Rollback()
		}
	})
	if !scm.Apply(scm.Globalenv.Vars["tx_serializable"], scm.NewAny(tx)).Bool() {
		t.Fatal("native serializable activation failed")
	}
	if validation := tx.serializable.Load(); validation == nil || validation.transaction != tx.transactionState {
		t.Fatal("activation did not retain the original native owner")
	}
	return tx
}

func retirementReadWitness(t *testing.T, target *table, tx *TxContext) *serializableReadWitness {
	t.Helper()
	got := target.scanLookup(tx, testLookupAccess([]string{"id"}, []scm.Scmer{scm.NewInt(1)}), "payload", true)
	if !scm.Equal(got, scm.NewString("row-00000001")) {
		t.Fatal("actual source lookup did not return its committed row")
	}
	witness := tx.serializable.Load().witness(&target.writeAdmission)
	if witness == nil || witness.table != target || witness.database != target.schema || witness.name != target.Name {
		t.Fatal("actual read did not publish the exact native witness")
	}
	return witness
}

func retirementAssertRows(t *testing.T, target *table, tx *TxContext, want map[int64]string) {
	t.Helper()
	var mu sync.Mutex
	actual := make(map[int64]string)
	target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "payload"},
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			defer mu.Unlock()
			if _, exists := actual[args[1].Int()]; exists {
				t.Error("duplicate source row")
			}
			actual[args[1].Int()] = args[2].String()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	if len(actual) != len(want) {
		t.Fatalf("complete rows = %v, want %v", actual, want)
	}
	for id, payload := range want {
		if value, exists := actual[id]; !exists || value != payload {
			t.Fatalf("complete rows = %v, want %v", actual, want)
		}
	}
}

func retirementRequirePrepareConflict(t *testing.T, tx *TxContext) {
	t.Helper()
	if err := tx.prepareSerializable(); !isSerializationFailure(err) {
		t.Fatalf("prepare error = %v, want actual native serialization failure", err)
	}
	if !tx.serializable.Load().failed.Load() {
		t.Fatal("rejected preparation did not poison the original validation")
	}
}

// Only adversarial negative tests use this helper. Public foreign DDL cannot
// replace a slot while the real owner holds its schema writer. Perturb the
// actual directory, not a boolean stand-in, and restore it before Tx rollback.
// It neither changes the catalog rows nor publishes a synthetic generation.
func retirementWithNamespaceSlot(t *testing.T, db *database, name string, replacement *table, body func()) {
	t.Helper()
	db.schemalock.Lock()
	previous := db.tables.Get(name)
	if replacement == nil {
		db.tables.Remove(name)
	} else {
		db.tables.Set(name, replacement)
	}
	db.schemalock.Unlock()
	defer func() {
		db.schemalock.Lock()
		defer db.schemalock.Unlock()
		if previous == nil {
			db.tables.Remove(name)
		} else {
			db.tables.Set(name, previous)
		}
	}()
	body()
}

func TestSerializableReadOwnNativeDropAndReplacementPrepare(t *testing.T) {
	for _, profile := range []string{"drop", "same-slot-constructor", "renamed-recovery"} {
		t.Run(profile, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "serial-own-retirement-"+profile, 1)
			db := target.schema
			tx := retirementSerializableTransaction(t)
			original := tx.transactionState
			witness := retirementReadWitness(t, target, tx)
			DropTable(tx, db.Name, target.Name, false)
			if db.tables.Get(target.Name) != nil || !tx.ownsSchemaNativeInput(target) || target.retired.Load() {
				t.Fatal("DROP did not keep its actual pending endpoint owner")
			}
			var replacement *table
			if profile != "drop" {
				name := target.Name
				if profile == "renamed-recovery" {
					name = "recovery"
				}
				var created bool
				replacement, created = CreateTable(tx, db.Name, name, Safe, false)
				if !created || replacement == target || replacement.RuntimeIdentity == target.RuntimeIdentity || !tx.ownsSchemaCreatedTable(replacement) {
					t.Fatal("replacement lacks its real distinct original-T constructor")
				}
				replacement.CreateColumn(tx, "id", "INT", nil, nil)
				replacement.CreateColumn(tx, "payload", "TEXT", nil, nil)
				replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("replacement")}}, nil, scm.NewNil(), false, nil, tx)
				if profile == "renamed-recovery" && !RenameTable(replacement, target.Name, false, replacement.RuntimeIdentity, tx) {
					t.Fatal("actual recovery rename failed")
				}
				retirementAssertRows(t, replacement, tx, map[int64]string{7: "replacement"})
			}
			if tx.transactionState != original || tx.Mode != TxACID || tx.State != TxActive || !witness.current(tx) {
				t.Fatal("own retirement lost its original state or exact read witness")
			}
			if err := tx.prepareSerializable(); err != nil {
				t.Fatalf("actual read followed by owned native DROP did not prepare: %v", err)
			}
			target.writeAdmission.mu.Lock()
			_, reserved := target.writeAdmission.serializableReaders[original]
			target.writeAdmission.mu.Unlock()
			if !reserved {
				t.Fatal("successful prepare bypassed the actual old-table reader reservation")
			}
			if err := tx.Commit(); err != nil {
				t.Fatalf("original native decision failed after successful prepare: %v", err)
			}
			if tx.transactionState != original || tx.State != TxCommitted || !target.retired.Load() {
				t.Fatal("decision changed owner or failed to retire its exact old generation")
			}
			if replacement != nil {
				if db.GetTableForTx(target.Name, false, nil) != replacement {
					t.Fatal("accepted namespace does not select the real replacement")
				}
				retirementAssertRows(t, replacement, nil, map[int64]string{7: "replacement"})
			} else if db.tables.Get(target.Name) != nil {
				t.Fatal("committed DROP left a registered source")
			}
		})
	}
}

func TestSerializableOwnNativeDropSavepointAndFullRollback(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-rewind", 1)
	tx := retirementSerializableTransaction(t)
	original := tx.transactionState
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("prior-private")}}, nil, scm.NewNil(), false, nil, tx)
	witness := retirementReadWitness(t, target, tx)
	point := tx.CreateSavepoint()
	DropTable(tx, target.schema.Name, target.Name, false)
	if !witness.current(tx) {
		t.Fatal("pending real DROP was not attested")
	}
	tx.RollbackToSavepoint(point)
	if tx.transactionState != original || tx.State != TxActive || tx.Mode != TxACID || target.schema.tables.Get(target.Name) != target || !witness.current(tx) {
		t.Fatal("savepoint did not restore the exact original native read namespace")
	}
	retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001", 2: "prior-private"})
	DropTable(tx, target.schema.Name, target.Name, false)
	if err := tx.prepareSerializable(); err != nil {
		t.Fatalf("second actual DROP after rewind did not prepare: %v", err)
	}
	tx.Rollback()
	if tx.transactionState != original || target.schema.tables.Get(target.Name) != target || target.retired.Load() {
		t.Fatal("full rollback lost the original table generation")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
	target.writeAdmission.mu.Lock()
	_, reserved := target.writeAdmission.serializableReaders[original]
	target.writeAdmission.mu.Unlock()
	if reserved {
		t.Fatal("rollback retained a prepared reader reservation")
	}
}

func TestSerializableRetirementCannotBorrowAnotherTransactionsExactWitness(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-borrow", 1)
	first := retirementSerializableTransaction(t)
	firstWitness := retirementReadWitness(t, target, first)
	first.Rollback() // Release the real definition reader before another owner writes.
	second := retirementSerializableTransaction(t)
	secondWitness := retirementReadWitness(t, target, second)
	DropTable(second, target.schema.Name, target.Name, false)
	if firstWitness == secondWitness || !secondWitness.current(second) {
		t.Fatal("actual owners did not receive distinct real witnesses")
	}
	if firstWitness.current(second) || secondWitness.current(first) || secondWitness.current(nil) {
		t.Fatal("a foreign or absent transaction borrowed an exact retirement witness")
	}
	// Feed the retained first witness through the actual prepare traversal. The
	// key is deliberately wrong: the genuine second owner must not confer its
	// DROP on a witness registered under a different native admission pointer.
	sibling, _ := CreateTable(second, target.schema.Name, "sibling", Safe, false)
	validation := second.serializable.Load()
	validation.reads.Store(&sibling.writeAdmission, firstWitness)
	defer validation.reads.Delete(&sibling.writeAdmission)
	retirementRequirePrepareConflict(t, second)
}

func TestSerializableRetirementRefusesWrongWitnessTablePointer(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-wrong-pointer", 1)
	sibling, _ := CreateTable(nil, target.schema.Name, "sibling", Safe, false)
	tx := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, tx)
	DropTable(tx, target.schema.Name, target.Name, false)
	// Adversarial header corruption: use the real observed witness, never a
	// fabricated equal witness. The read directory still keys the real target.
	witness.table = sibling
	defer func() { witness.table = target }()
	if witness.current(tx) {
		t.Fatal("a wrong actual table pointer acquired the old DROP proof")
	}
	retirementRequirePrepareConflict(t, tx)
}

func TestSerializableRetirementRefusesWrongNativeInputEndpoint(t *testing.T) {
	for _, coordinate := range []string{"target", "owner"} {
		t.Run(coordinate, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "serial-retirement-input-"+coordinate, 1)
			sibling, _ := CreateTable(nil, target.schema.Name, "sibling", Safe, false)
			tx := retirementSerializableTransaction(t)
			witness := retirementReadWitness(t, target, tx)
			DropTable(tx, target.schema.Name, target.Name, false)
			inputs := tx.schemas.nativeInputs.Load()
			if inputs == nil || (*inputs)[target] == nil || !witness.current(tx) {
				t.Fatal("actual DROP did not establish its native endpoint lease")
			}
			lease := (*inputs)[target]
			originalTarget, originalOwner := lease.target, lease.owner
			// Corrupt one coordinate of the real admitted resource. Restore it
			// before resource Close; no alternate lease or capability is minted.
			if coordinate == "target" {
				lease.target = sibling
			} else {
				lease.owner = &sibling.writeAdmission
			}
			defer func() { lease.target, lease.owner = originalTarget, originalOwner }()
			if witness.current(tx) {
				t.Fatal("wrong native input endpoint borrowed a surviving DROP")
			}
			retirementRequirePrepareConflict(t, tx)
		})
	}
}

func TestSerializableRetirementRefusesMissingOrRewoundDrop(t *testing.T) {
	for _, rewind := range []bool{false, true} {
		name := "missing"
		if rewind {
			name = "rewound"
		}
		t.Run(name, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "serial-retirement-"+name, 1)
			tx := retirementSerializableTransaction(t)
			witness := retirementReadWitness(t, target, tx)
			if rewind {
				point := tx.CreateSavepoint()
				DropTable(tx, target.schema.Name, target.Name, false)
				tx.RollbackToSavepoint(point)
			} else {
				// Genuine schema/input admission without ever declaring a DROP.
				tx.recordSchema(target, false, nil)
				tx.claimSchemaNativeInput(target)
			}
			if !tx.ownsSchemaNativeInput(target) || !witness.current(tx) {
				t.Fatal("fixture did not retain the real lease and unchanged read namespace")
			}
			retirementWithNamespaceSlot(t, target.schema, target.Name, nil, func() {
				if witness.current(tx) {
					t.Fatal("lease alone substituted for a surviving actual DROP")
				}
				retirementRequirePrepareConflict(t, tx)
			})
		})
	}
}

func TestSerializableRetirementRefusesForeignSameNameGeneration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-foreign-generation", 1)
	tx := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, tx)
	DropTable(tx, target.schema.Name, target.Name, false)
	foreign := retirementSerializableTransaction(t)
	// A real native constructor provides the same physical name and a distinct
	// UUID. Only the impossible foreign registration is injected; the held
	// original schema writer correctly prevents public foreign construction.
	replacement := target.schema.newTable(target.Name, Memory)
	replacement.creator.Store(foreign.transactionState)
	if replacement.RuntimeIdentity == target.RuntimeIdentity || replacement.Name != target.Name {
		t.Fatal("fixture lacks a different same-name native generation")
	}
	retirementWithNamespaceSlot(t, target.schema, target.Name, replacement, func() {
		if witness.current(tx) {
			t.Fatal("same spelling and UUID presence substituted for constructor ownership")
		}
		retirementRequirePrepareConflict(t, tx)
	})
}

func TestSerializableOwnRetirementStillChecksActualRevision(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-revision", 1)
	tx := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, tx)
	DropTable(tx, target.schema.Name, target.Name, false)
	if !witness.current(tx) || tx.serializable.Load().failed.Load() {
		t.Fatal("actual DROP fixture was already invalid")
	}
	// Isolate revision validation from the separate poison bit. A foreign
	// public writer cannot enter the held declaration; simulate an unaccounted
	// revision at its actual admission owner, never update the witness to match.
	target.writeAdmission.mu.Lock()
	target.writeAdmission.revision.Add(1)
	target.writeAdmission.mu.Unlock()
	if witness.current(tx) || tx.serializable.Load().failed.Load() {
		t.Fatal("own namespace proof hid a revision mismatch or fixture poisoned early")
	}
	retirementRequirePrepareConflict(t, tx)
}

func TestSerializableForeignWriterPoisonSurvivesSavepoint(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-foreign-writer", 1)
	reader := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, reader)
	point := reader.CreateSavepoint()
	writer := NewTxContext(TxACID)
	t.Cleanup(func() {
		if writer.State == TxActive {
			writer.Rollback()
		}
	})
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("foreign-private")}}, nil, scm.NewNil(), false, nil, writer)
	target.writeAdmission.mu.Lock()
	foreignWriter := target.writeAdmission.foreignWriterLocked(reader.transactionState)
	target.writeAdmission.mu.Unlock()
	if !foreignWriter || !reader.serializable.Load().failed.Load() || witness.current(reader) {
		t.Fatal("actual foreign row writer failed to invalidate the real observation")
	}
	reader.RollbackToSavepoint(point)
	if !reader.serializable.Load().failed.Load() {
		t.Fatal("savepoint erased actual foreign-writer poison")
	}
	retirementRequirePrepareConflict(t, reader)
	writer.Rollback()
	reader.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSerializableUnchangedEarlyReadKeepsOrdinaryNamespaceValidation(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "serial-retirement-unchanged", 1)
	tx := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, tx)
	if !witness.current(tx) || !witness.current(nil) || tx.ownsSchemaNativeInput(target) {
		t.Fatal("unchanged published read unexpectedly requires a DROP capability")
	}
	if err := tx.prepareSerializable(); err != nil {
		t.Fatalf("unchanged early read did not prepare: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}
