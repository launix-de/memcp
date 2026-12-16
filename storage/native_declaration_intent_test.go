/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"errors"
	"github.com/launix-de/memcp/scm"
	"testing"
	"time"
)

func nativeDeclarationIntentFixture(t *testing.T, name string) (*table, *table, *table, *table) {
	t.Helper()
	parent, _ := createDurabilityTestTable(t, name, 1)
	if !createTableKey(parent, uniqueKey{Id: "parent_primary", Cols: []string{"id"}}, nil) {
		t.Fatal("actual parent key was not declared")
	}
	makeChild := func(name, payload string, rows bool) *table {
		target, created := CreateTable(nil, parent.schema.Name, name, Safe, false)
		if !created {
			t.Fatal("actual native child was not created")
		}
		target.CreateColumn(nil, "id", "INT", nil, nil)
		target.CreateColumn(nil, "payload", "TEXT", nil, nil)
		if rows {
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString(payload)}}, nil, scm.NewNil(), false, nil)
		}
		return target
	}
	child := makeChild("child", "child", true)
	survivor := makeChild("survivor", "survivor", true)
	pending := makeChild("pending", "", false)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	for _, target := range []*table{child, survivor} {
		fk := foreignKey{Id: "fk_" + target.Name, Tbl1: target.Name, Cols1: []string{"id"}, Tbl2: parent.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
		if !owner.stageCatalogForeign(target, parent, fk, nil, true, foreignUniqueReference) {
			t.Fatal("actual original FK producer failed")
		}
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	parent.AddTrigger(TriggerDescription{Name: "retained_user", Timing: AfterUpdate, Func: buildFKProc(scm.NewSymbol("NEW"))})
	return parent, child, survivor, pending
}

func TestNativeDropIntentRefusesActualPendingForeignEndpointBeforeWait(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "native-drop-pending-endpoint")
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	beforeParent, beforeChild := parent.showColumnsSnapshot.Load().metadata.declarations, child.showColumnsSnapshot.Load().metadata.declarations
	fk := foreignKey{Id: "fk_pending", Tbl1: pending.Name, Cols1: []string{"id"}, Tbl2: parent.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	if !owner.stageCatalogForeign(pending, parent, fk, nil, true, foreignUniqueReference) {
		t.Fatal("actual pending parent amendment failed")
	}
	beforePendingParent := parent.showColumnsSnapshot.Load().metadata.declarations
	await, finish := nativeIdentityProbe(t, func() scm.Scmer { DropTable(nil, child.schema.Name, child.Name, false); return scm.NewBool(true) }, func() { rollbackStatementAdmissionTransaction(owner) })
	defer finish()
	if result := await(); result.failure != "native declaration conflict: table has a pending declaration; retry maintenance" {
		t.Fatal("child retirement waited or missed its actual pending parent")
	}
	if owner.State != TxActive || child.schema.tables.Get(child.Name) != child || child.showColumnsSnapshot.Load().metadata.declarations != beforeChild || parent.showColumnsSnapshot.Load().metadata.declarations != beforePendingParent {
		t.Fatal("refused preflight changed actual endpoints, native declarations or original owner")
	}
	owner.Rollback()
	if parent.showColumnsSnapshot.Load().metadata.declarations != beforeParent {
		t.Fatal("original owner rollback did not restore its parent declaration")
	}
	retirementAssertRows(t, parent, nil, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, child, nil, map[int64]string{1: "child"})
	retirementAssertRows(t, survivor, nil, map[int64]string{1: "survivor"})
	retirementAssertRows(t, pending, nil, map[int64]string{})
}

func TestNativeSystemForeignRetirementPreservesParentUserSnapshot(t *testing.T) {
	parent, child, survivor, _ := nativeDeclarationIntentFixture(t, "native-drop-parent-user-snapshot")
	observer := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(observer)
	rows := parent.retainTriggerDeclarations(observer)
	if !rows.IsSlice() || len(rows.Slice()) != 1 {
		t.Fatal("actual parent user snapshot was not captured")
	}
	var user TriggerDescription
	for _, header := range parent.Triggers {
		if !header.IsSystem && header.Name == "retained_user" {
			user = header
		}
	}
	if user.Func.IsNil() {
		t.Fatal("actual parent user program was not installed")
	}
	await, finish := nativeIdentityProbe(t, func() scm.Scmer { DropTable(nil, child.schema.Name, child.Name, false); return scm.NewBool(true) }, func() { rollbackStatementAdmissionTransaction(observer) })
	defer finish()
	result := await()
	if result.failure != nil || !result.value.Bool() || child.schema.tables.Get(child.Name) == child {
		t.Fatal("legal native child retirement blocked a stable parent user snapshot")
	}
	if count, _ := declarationCounters(parent); count != 1 {
		t.Fatal("system-only retirement released the actual user snapshot owner")
	}
	parent.mu.Lock()
	found := false
	for _, header := range parent.Triggers {
		if !header.IsSystem && header.Name == user.Name && header.Func == user.Func {
			found = true
		}
	}
	parent.mu.Unlock()
	if !found || len(rows.Slice()) != 1 || len(parent.Foreign) != 1 || parent.Foreign[0].Tbl1 != survivor.Name {
		t.Fatal("system-only retirement altered user or surviving sibling declarations")
	}
	retirementAssertRows(t, parent, nil, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, survivor, nil, map[int64]string{1: "survivor"})
}

func TestNativeSystemEffectCannotReplaceRetainedUserHeader(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "native-system-role-user-negative", 1)
	target.AddTrigger(TriggerDescription{Name: "original_user", Timing: AfterUpdate, Func: buildFKProc(scm.NewSymbol("NEW"))})
	observer := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(observer)
	rows := target.retainTriggerDeclarations(observer)
	original := target.Triggers[0]
	writer := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(writer)
	failure := schemaSourceCaught(func() {
		schemaMutation(writer, []*table{target}, schemaMutationSystemPrograms, func(binding *TxContext) bool {
			target.replaceTrigger(TriggerDescription{Name: "original_user", Timing: AfterUpdate, Func: buildFKProc(scm.NewNil())}, binding)
			return true
		})
	})
	if failure != "native trigger declarations are in use; retry after the transaction finishes" {
		t.Fatal("system effect became user-header mutation authority")
	}
	writer.Rollback()
	if len(rows.Slice()) != 1 || len(target.Triggers) != 1 || target.Triggers[0].Func != original.Func || target.Triggers[0].Name != original.Name {
		t.Fatal("refused system-role misuse changed the exact user program")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeSystemMutationRequiresActualOriginalNativeInput(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "native-system-original-input", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	if failure := schemaSourceCaught(func() { foreign.requireSchemaSystemProgramMutation(target) }); failure != "system program mutation requires its original ready schema writer" {
		t.Fatal("unadmitted transaction borrowed system publication")
	}
	schemaMutation(owner, []*table{target}, schemaMutationSystemPrograms, func(binding *TxContext) bool {
		binding.requireSchemaSystemProgramMutation(target)
		if binding.transactionState != owner.transactionState || !binding.hasStatementUndo() || !binding.ownsSchemaNativeInput(target) || binding.readySchemaLease(target.schema) == nil {
			t.Fatal("system effect changed original producer/Undo/native ownership")
		}
		return true
	})
	if foreign.schemas.nativeInputs.Load() != nil || foreign.walTxID.Load() != nil {
		t.Fatal("refusal minted or borrowed a native transaction input")
	}
	owner.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeSystemProducerPrecedesDefinitionWaitAndCommit(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "native-system-producer-wait", 1)
	writer := statementAdmissionTransaction(true)
	defer rollbackStatementAdmissionTransaction(writer)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := target.schema.definitionMu.LockContext(ctx); err != nil {
		t.Fatal("bounded actual definition barrier was not acquired")
	}
	locked, drained := true, false
	done := make(chan any, 1)
	join := func() any { drained = true; return awaitDeclarationResult(t, done) }
	defer func() {
		if locked {
			target.schema.definitionMu.Unlock()
			locked = false
		}
		if !drained {
			join()
		}
	}()
	go func() {
		done <- schemaSourceCaught(func() {
			schemaMutation(writer, []*table{target}, schemaMutationSystemPrograms, func(binding *TxContext) bool { binding.requireSchemaSystemProgramMutation(target); return true })
		})
	}()
	if !awaitDeclarationSetup(func() bool {
		writer.mu.Lock()
		active := writer.mutationOperations != 0
		writer.mu.Unlock()
		return active
	}) {
		target.schema.definitionMu.Unlock()
		locked = false
		join()
		t.Fatal("system setup did not register its original producer before definition wait")
	}
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("system producer fabricated USER header exclusion")
	}
	err := writer.Commit()
	var busy *nativeMutationBusyError
	if !errors.As(err, &busy) || busy.transactionID != writer.ID || busy.operation != "COMMIT" || writer.State != TxActive {
		t.Fatal("COMMIT overtook or changed the actual system producer")
	}
	target.schema.definitionMu.Unlock()
	locked = false
	if failure := join(); failure != nil {
		t.Fatal("system producer failed after its actual definition barrier released")
	}
	writer.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestNativeDropReceiptNeverRetargetsRecreatedNamespace(t *testing.T) {
	parent, child, survivor, _ := nativeDeclarationIntentFixture(t, "native-drop-receipt-generation")
	db := child.schema
	intent := db.refusePendingDropDeclaration(nil, child.Name)
	if intent == nil || intent.target != child {
		t.Fatal("actual public target did not produce its native declaration receipt")
	}
	DropTable(nil, db.Name, child.Name, false)
	replacement, created := CreateTable(nil, db.Name, child.Name, Safe, false)
	if !created || replacement == child {
		t.Fatal("native retirement/recreation did not produce a new generation")
	}
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	replacement.CreateColumn(nil, "payload", "TEXT", nil, nil)
	replacement.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("replacement")}}, nil, scm.NewNil(), false, nil)
	failure := schemaSourceCaught(func() { dropTableDeclaration(nil, db, db.Name, child.Name, false, intent) })
	if failure != "table DROP declaration intent belongs to another native generation" || db.tables.Get(replacement.Name) != replacement {
		t.Fatal("a carried native receipt followed a fresh same-name endpoint")
	}
	retirementAssertRows(t, replacement, nil, map[int64]string{7: "replacement"})
	retirementAssertRows(t, parent, nil, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, survivor, nil, map[int64]string{1: "survivor"})
}
