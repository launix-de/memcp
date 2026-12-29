/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "testing"
import "github.com/launix-de/memcp/scm"

func schemaRetirementOriginal(t *testing.T, mode TxMode) *TxContext {
	t.Helper()
	tx := NewTxContext(mode)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	t.Cleanup(func() { rollbackStatementAdmissionTransaction(tx) })
	return tx
}

func TestRetiredSchemaDeclarationFailureKeepsAbsentSlotInBothModes(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "schema-retirement-absent", 1)
			db, name := target.schema, target.Name
			tx := schemaRetirementOriginal(t, mode)
			point := tx.CreateSavepoint()
			DropTable(tx, db.Name, name, false)
			if db.tables.Get(name) != nil || !tx.ownsSchemaRetirement(target, name, nil) {
				t.Fatal("actual DROP did not retain its original native journal/input proof")
			}
			boundary, writer := tx.schemaBoundary(), tx.readySchemaLease(db)
			inputs, header := tx.schemas.nativeInputs.Load(), target.showColumnsSnapshot.Load()
			if inputs == nil || (*inputs)[target] == nil || writer == nil {
				t.Fatal("DROP fixture lacks its actual retained native input/writer")
			}
			for _, op := range []string{"add", "drop"} {
				cause := schemaSourceCaught(func() {
					mutateLogicalIndex(target, logicalIndexDeclaration{Name: "IX_retired", Columns: []string{"id"}}, op, tx)
				})
				if fmt.Sprint(cause) != "catalog declaration cannot use an endpoint in pending table retirement" {
					t.Fatalf("wrong retired-endpoint refusal: %v", cause)
				}
				if db.tables.Get(name) != nil || tx.schemaBoundary() != boundary || !tx.ownsSchemaRetirement(target, name, nil) ||
					tx.readySchemaLease(db) != writer || tx.schemas.nativeInputs.Load() != inputs ||
					target.showColumnsSnapshot.Load() != header || len(target.LogicalIndexes) != 0 || target.retired.Load() ||
					tx.State != TxActive || tx.Mode != mode {
					t.Fatal("caught refusal resurrected the slot or changed earlier DROP/header/native ownership")
				}
			}
			tx.RollbackToSavepoint(point)
			if db.tables.Get(name) != target || tx.ownsSchemaRetirement(target, name, target) || target.retired.Load() {
				t.Fatal("rewind did not restore exactly the original native generation")
			}
			retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001"})
			tx.Rollback()
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestRetiredDeclarationRefusalPreservesEarlierRowsAndWholeRollback(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-retirement-prior-rows", 1)
	db, name := target.schema, target.Name
	marker, _ := CreateTable(nil, db.Name, "marker", Safe, false)
	marker.CreateColumn(nil, "id", "INT", nil, nil)
	marker.CreateColumn(nil, "payload", "TEXT", nil, nil)
	marker.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("committed")}}, nil, scm.NewNil(), false, nil)
	tx := schemaRetirementOriginal(t, TxACID)
	original := tx.transactionState
	marker.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("earlier-private")}}, nil, scm.NewNil(), false, nil, tx)
	point := tx.CreateSavepoint()
	DropTable(tx, db.Name, name, false)
	boundary := tx.schemaBoundary()
	cause := schemaSourceCaught(func() {
		mutateLogicalIndex(target, logicalIndexDeclaration{Name: "IX_after_drop", Columns: []string{"id"}}, "add", tx)
	})
	if fmt.Sprint(cause) != "catalog declaration cannot use an endpoint in pending table retirement" ||
		db.tables.Get(name) != nil || tx.schemaBoundary() != boundary || !tx.ownsSchemaRetirement(target, name, nil) ||
		tx.transactionState != original || tx.State != TxActive {
		t.Fatalf("failed declaration rewound or replaced its earlier original DROP: %v", cause)
	}
	retirementAssertRows(t, marker, tx, map[int64]string{1: "committed", 2: "earlier-private"})
	tx.RollbackToSavepoint(point)
	if db.tables.Get(name) != target || tx.ownsSchemaRetirement(target, name, target) {
		t.Fatal("savepoint did not restore the retired generation without a stale retirement proof")
	}
	retirementAssertRows(t, marker, tx, map[int64]string{1: "committed", 2: "earlier-private"})
	retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001"})
	tx.Rollback()
	retirementAssertRows(t, marker, nil, map[int64]string{1: "committed"})
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestRetiredDeclarationFailureNeverOverwritesActualReplacement(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "schema-retirement-replacement", 1)
			db, name, identity := target.schema, target.Name, target.RuntimeIdentity
			tx := schemaRetirementOriginal(t, mode)
			point := tx.CreateSavepoint()
			DropTable(tx, db.Name, name, false)
			replacement, created := CreateTable(tx, db.Name, name, Safe, false)
			if !created || replacement == target || replacement.RuntimeIdentity == identity || !tx.ownsSchemaCreatedTable(replacement) {
				t.Fatal("replacement is not an actual distinct same-original native constructor")
			}
			replacement.CreateColumn(tx, "id", "INT", nil, nil)
			replacement.CreateColumn(tx, "payload", "TEXT", nil, nil)
			replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("replacement-before")}}, nil, scm.NewNil(), false, nil, tx)
			boundary := tx.schemaBoundary()
			for _, op := range []string{"add", "drop"} {
				cause := schemaSourceCaught(func() {
					mutateLogicalIndex(target, logicalIndexDeclaration{Name: "IX_old_endpoint", Columns: []string{"id"}}, op, tx)
				})
				if fmt.Sprint(cause) != "catalog declaration cannot use an endpoint in pending table retirement" ||
					db.tables.Get(name) != replacement || tx.schemaBoundary() != boundary ||
					!tx.ownsSchemaRetirement(target, name, replacement) || tx.ownsSchemaRetirement(replacement, name, replacement) ||
					len(target.LogicalIndexes) != 0 || len(replacement.LogicalIndexes) != 0 {
					t.Fatalf("refusal restored the old endpoint over its actual replacement: %v", cause)
				}
				retirementAssertRows(t, replacement, tx, map[int64]string{7: "replacement-before"})
			}
			// Real subsequent data mutation proves the current successor is still
			// selected; no mode/creator/namespace flag is forged for the fixture.
			replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(8), scm.NewString("replacement-after")}}, nil, scm.NewNil(), false, nil, tx)
			retirementAssertRows(t, replacement, tx, map[int64]string{7: "replacement-before", 8: "replacement-after"})
			tx.RollbackToSavepoint(point)
			if db.tables.Get(name) != target || target.RuntimeIdentity != identity || target.retired.Load() ||
				tx.ownsSchemaRetirement(target, name, target) {
				t.Fatal("rewind did not restore the original after refusing the obsolete endpoint")
			}
			retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001"})
			tx.Rollback()
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestSharedSchemaRetirementDoesNotBroadenSerializableActivation(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-retirement-serializable-mode", 1)
	db, name := target.schema, target.Name
	cursor := schemaRetirementOriginal(t, TxCursorStability)
	DropTable(cursor, db.Name, name, false)
	if !cursor.ownsSchemaRetirement(target, name, nil) {
		t.Fatal("actual cursor DROP lacks the shared negative ownership proof")
	}
	cause := schemaSourceCaught(func() { scm.Apply(scm.Globalenv.Vars["tx_serializable"], scm.NewAny(cursor)) })
	if fmt.Sprint(cause) != "serializable validation requires an active ACID transaction" || cursor.Mode != TxCursorStability ||
		cursor.State != TxActive || cursor.serializable.Load() != nil || db.tables.Get(name) != nil ||
		!cursor.ownsSchemaRetirement(target, name, nil) {
		t.Fatalf("shared negative proof granted a cursor serializable exception or changed its DROP: %v", cause)
	}
	cursor.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
	acid := retirementSerializableTransaction(t)
	witness := retirementReadWitness(t, target, acid)
	DropTable(acid, db.Name, name, false)
	if !acid.ownsSchemaRetirement(target, name, nil) || !witness.current(acid) {
		t.Fatal("the original actual ACID serializable retirement exception was lost")
	}
	acid.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

// A resource closer runs after definition admission reopens but before the
// schema undo is freed. Observe that interval without a sleep or a test hook.
type schemaReplacementObserver func() error

func (observe schemaReplacementObserver) Close() error { return observe() }

func TestCommittedReplacementVisibleBeforeSchemaCleanup(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			old, _ := createDurabilityTestTable(t, "schema-replacement-publication", 1)
			db, name := old.schema, old.Name
			tx := schemaRetirementOriginal(t, mode)
			DropTable(tx, db.Name, name, false)
			replacement, created := CreateTable(tx, db.Name, name, Safe, false)
			if !created || replacement == old || replacement.visibleIn(nil, db.catalogVersion) {
				t.Fatal("replacement must be a private new generation before commit")
			}
			replacement.CreateColumn(tx, "id", "INT", nil, nil)
			observed := false
			tx.getOrCreateResource("replacement-observer", func() scm.Scmer {
				return scm.NewAny(schemaReplacementObserver(func() error {
					if !db.definitionMu.TryRLock() {
						return fmt.Errorf("resource cleanup still holds the schema writer")
					}
					defer db.definitionMu.RUnlock()
					for _, folded := range []bool{false, true} {
						if db.loadedTableForTx(name, folded, nil) != replacement {
							return fmt.Errorf("committed replacement missing during cleanup (folded=%v)", folded)
						}
					}
					observed = true
					return nil
				}))
			})
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if !observed {
				t.Fatal("commit did not run the replacement observer")
			}
		})
	}
}
