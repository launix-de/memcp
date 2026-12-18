/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "time"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestLogicalIndexForeignFreshConstructorRefusesBeforeSchemaWait(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "logical-index-foreign-prewait", 1)
	db := public.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	target := schemaMemoryCreate(t, owner, db, "private_index_target", scm.NewString("original"))
	if target.creator.Load() != owner.transactionState || target.CatalogVersion.Load() != 0 || !owner.ownsSchemaCreatedTable(target) {
		t.Fatal("fixture did not retain an actual fresh original native constructor")
	}
	lease, header, memory := owner.readySchemaLease(db), target.showColumnsSnapshot.Load(), db.metadataMemoryBytes.Load()
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	for _, entry := range []struct {
		name string
		tx   *TxContext
		op   string
	}{
		{"foreign_add", foreign, "add"}, {"foreign_drop", foreign, "drop"},
		{"nil_add", nil, "add"}, {"nil_drop", nil, "drop"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			done := make(chan any, 1)
			go func() {
				done <- schemaSourceCaught(func() {
					mutateLogicalIndex(target, logicalIndexDeclaration{Name: "IX_refused", Columns: []string{"id"}}, entry.op, entry.tx)
				})
			}()
			var cause any
			select {
			case cause = <-done:
			case <-time.After(2 * time.Second):
				// Release the REAL writer and join the failed baseline call before
				// reporting failure; no waiting goroutine escapes the fixture.
				owner.Rollback()
				cause = awaitDeclarationResult(t, done)
				t.Fatalf("index endpoint waited beneath its foreign constructor: %v", cause)
			}
			if fmt.Sprint(cause) != "catalog declaration requires its original native endpoint owner" {
				t.Fatalf("wrong early endpoint refusal: %v", cause)
			}
			if owner.State != TxActive || foreign.State != TxActive || target.creator.Load() != owner.transactionState ||
				target.CatalogVersion.Load() != 0 || target.showColumnsSnapshot.Load() != header ||
				len(target.LogicalIndexes) != 0 || len(target.Unique) != 0 || db.tables.Get(target.Name) != target ||
				owner.readySchemaLease(db) != lease || db.metadataMemoryBytes.Load() != memory {
				t.Fatal("early refusal changed the original constructor, header, keys, namespace or retained memory")
			}
			if foreign.schemaLease(db) != nil || foreign.schemaMutationMOSI(db) != nil ||
				foreign.schemas.nativeInputs.Load() != nil || foreign.rowAccessed.Load() {
				t.Fatal("foreign refusal acquired actual schema/native/row rights")
			}
		})
	}
	owner.Rollback()
	if db.tables.Get(target.Name) != nil || target.creator.Load() != nil {
		t.Fatal("refused foreign input prevented original constructor rollback")
	}
	assertSchemaCompositionRows(t, public, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestLogicalIndexFreshOriginalKeepsSavepointAndWholeRollback(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "logical-index-original-prewait", 1)
	db := public.schema
	baseline := db.metadataMemoryBytes.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	target := schemaMemoryCreate(t, owner, db, "owned_index_target", scm.NewString("original"))
	point := owner.CreateSavepoint()
	index := logicalIndexDeclaration{Name: "IX_original", Columns: []string{"id"}, Included: []string{"payload"}, Descending: []bool{false}}
	if !mutateLogicalIndex(target, index, "add", owner) || len(target.LogicalIndexes) != 1 || !sameLogicalIndex(target.LogicalIndexes[0], index) {
		t.Fatal("actual original could not publish its own complete index declaration")
	}
	owner.RollbackToSavepoint(point)
	if owner.State != TxActive || len(target.LogicalIndexes) != 0 || len(target.logicalIndexesForTx(owner)) != 0 ||
		target.creator.Load() != owner.transactionState || db.tables.Get(target.Name) != target {
		t.Fatal("index rewind changed its actual constructor owner or failed to restore complete metadata")
	}
	if !mutateLogicalIndex(target, index, "add", owner) || !mutateLogicalIndex(target, logicalIndexDeclaration{Name: index.Name}, "drop", owner) || len(target.LogicalIndexes) != 0 {
		t.Fatal("same original could not add and retire its index after rewind")
	}
	owner.Rollback()
	if db.tables.Get(target.Name) != nil || target.creator.Load() != nil || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("whole rollback retained an index constructor, owner or memory charge")
	}
	assertSchemaCompositionRows(t, public, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestLogicalIndexCommittedNilKeepsAutocommitAndCompleteRows(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "logical-index-nil-prewait", 2)
	if target.creator.Load() != nil {
		t.Fatal("committed fixture retained a live constructor")
	}
	index := logicalIndexDeclaration{Name: "IX_implicit", Columns: []string{"id"}, Included: []string{"payload"}, Descending: []bool{false}}
	if !mutateLogicalIndex(target, index, "add", nil) || len(target.logicalIndexesForTx(nil)) != 1 || !sameLogicalIndex(target.LogicalIndexes[0], index) {
		t.Fatal("nil native call lost its existing autocommit declaration")
	}
	if !mutateLogicalIndex(target, logicalIndexDeclaration{Name: index.Name}, "drop", nil) || len(target.logicalIndexesForTx(nil)) != 0 {
		t.Fatal("nil native retirement lost its existing autocommit")
	}
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001")}, {scm.NewInt(2), scm.NewString("row-00000002")},
	})
}

func TestLogicalIndexInconclusiveCreatorStatesKeepFullValidation(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "logical-index-deferred-prewait", 2)
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	for _, retained := range []bool{false, true} {
		t.Run(fmt.Sprint(retained), func(t *testing.T) {
			creator, version := target.creator.Load(), target.CatalogVersion.Load()
			if retained {
				// A synthetic retained positive-version creator checks ONLY that
				// the negative preflight defers. It supplies no admitted authority:
				// the existing declaration validator must still reject the input.
				target.creator.Store(foreign.transactionState)
				target.CatalogVersion.Store(1)
			}
			defer func() { target.creator.Store(creator); target.CatalogVersion.Store(version) }()
			caller := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(caller)
			cause := schemaSourceCaught(func() {
				mutateLogicalIndex(target, logicalIndexDeclaration{Name: "", Columns: []string{"id"}}, "add", caller)
			})
			if fmt.Sprint(cause) != "invalid standalone index name or columns" ||
				len(target.LogicalIndexes) != 0 || len(target.Unique) != 0 {
				t.Fatalf("inconclusive creator state bypassed or preempted the old complete validation: %v", cause)
			}
		})
	}
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001")}, {scm.NewInt(2), scm.NewString("row-00000002")},
	})
}

func TestLogicalIndexTerminalCallerStillHasNoMutationAuthority(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "logical-index-terminal-prewait", 1)
	caller := statementAdmissionTransaction(false)
	caller.Rollback()
	cause := schemaSourceCaught(func() {
		mutateLogicalIndex(target, logicalIndexDeclaration{Name: "IX_terminal", Columns: []string{"id"}}, "add", caller)
	})
	if fmt.Sprint(cause) != "schema mutation requires an active original transaction" || len(target.LogicalIndexes) != 0 || len(target.Unique) != 0 {
		t.Fatalf("terminal original gained authority or changed its existing refusal: %v", cause)
	}
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestStoredColumnForeignConstructorRefusesBeforeSchemaWait(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "column-foreign-prewait", 1)
	db := public.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	target := schemaMemoryCreate(t, owner, db, "private_column_target", scm.NewString("original"))
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	header := target.showColumnsSnapshot.Load()
	for _, caller := range []*TxContext{nil, foreign} {
		done := make(chan any, 1)
		go func() {
			done <- schemaSourceCaught(func() {
				caller.alterPublicStoredColumn(target, "payload", "default", scm.NewString("foreign"))
			})
		}()
		select {
		case cause := <-done:
			if fmt.Sprint(cause) != "declaration amendment requires its active native catalog owner" {
				t.Fatalf("unexpected constructor refusal: %v", cause)
			}
		case <-time.After(2 * time.Second):
			owner.Rollback()
			t.Fatalf("column amendment waited on another constructor: %v", awaitDeclarationResult(t, done))
		}
		if !owner.ownsSchemaCreatedTable(target) || target.showColumnsSnapshot.Load() != header ||
			foreign.schemaLease(db) != nil || foreign.schemas.nativeInputs.Load() != nil || foreign.rowAccessed.Load() {
			t.Fatal("foreign amendment changed ownership, header or native access")
		}
	}
	owner.alterPublicStoredColumn(target, "payload", "default", scm.NewString("owned"))
	if got := target.columnDeclarationsForTx(owner)[1].Default.String(); got != "owned" {
		t.Fatalf("creator default = %q", got)
	}
	owner.Rollback()
	if db.tables.Get(target.Name) != nil || target.creator.Load() != nil {
		t.Fatal("constructor survived rollback")
	}
}
