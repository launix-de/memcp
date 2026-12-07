/*
	Copyright (C) 2026 MemCP Contributors

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

const declarationBusy = "native trigger declarations are in use; retry after the transaction finishes"

// Use the actual native callback ABI. Keep this single value when a fixture
// compares identical callable/header identity across publication slots.
func declarationNoopCallback() scm.Scmer {
	return scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) })
}

func awaitDeclarationSetup(predicate func() bool) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if predicate() {
			return true
		}
		runtime.Gosched()
	}
	return false
}

func awaitDeclarationResult(t *testing.T, done <-chan any) any {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("native declaration did not unwind after its fixture barrier released")
		return nil
	}
}

func declarationCounters(target *table) (uint64, *triggerDeclarationWriterLease) {
	target.mu.Lock()
	defer target.mu.Unlock()
	return target.triggerDeclarationReaders, target.triggerDeclarationWriter
}

func TestRetainedDeclarationRefusesWriterBeforeDefinitionWait(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-reserved-reader", 1)
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	rows := target.retainTriggerDeclarations(reader)
	if !rows.IsSlice() || len(rows.Slice()) != 0 {
		t.Fatal("initial declaration packet is not empty")
	}
	writer := statementAdmissionTransaction(true)
	defer rollbackStatementAdmissionTransaction(writer)
	ran := false
	done := make(chan any, 1)
	go func() {
		done <- schemaSourceCaught(func() {
			schemaMutation(writer, []*table{target}, schemaMutationTriggerDefinitions, func(*TxContext) bool { ran = true; return true })
		})
	}()
	select {
	case failure := <-done:
		if failure != declarationBusy || ran {
			t.Fatal("retained reader did not refuse before writer effects")
		}
	case <-time.After(2 * time.Second):
		rollbackStatementAdmissionTransaction(reader)
		awaitDeclarationResult(t, done)
		t.Fatal("writer waited for its retained declaration reader")
	}
	if count, lease := declarationCounters(target); count != 1 || lease != nil {
		t.Fatal("refusal changed native declaration ownership")
	}
	if got := schemaSourceCaught(func() { DropTable(nil, target.schema.Name, target.Name, false) }); got != declarationBusy {
		t.Fatal("ordinary retirement did not share pre-definition declaration exclusion")
	}
	if target.schema.tables.Get(target.Name) != target {
		t.Fatal("refused retirement changed the endpoint")
	}
	reader.Rollback()
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("reader terminal path leaked its reservation")
	}
}

func TestTriggerWriterSetupSealsBorrowAndNativeDecision(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-reserved-writer", 1)
	writer := statementAdmissionTransaction(true)
	defer rollbackStatementAdmissionTransaction(writer)
	other := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(other)
	lockContext, cancelLock := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelLock()
	if err := target.schema.definitionMu.LockContext(lockContext); err != nil {
		t.Fatal("fixture could not acquire its bounded native definition barrier")
	}
	locked := true
	done := make(chan any, 1)
	drained := false
	join := func() any {
		drained = true
		return awaitDeclarationResult(t, done)
	}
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
			schemaMutation(writer, []*table{target}, schemaMutationTriggerDefinitions, func(*TxContext) bool { return true })
		})
	}()
	ready := awaitDeclarationSetup(func() bool {
		_, lease := declarationCounters(target)
		writer.mu.Lock()
		active := writer.mutationOperations != 0
		writer.mu.Unlock()
		return lease != nil && active
	})
	if !ready {
		target.schema.definitionMu.Unlock()
		locked = false
		join()
		t.Fatal("trigger setup did not register its existing producer before the definition wait")
	}
	if got := schemaSourceCaught(func() { target.retainTriggerDeclarations(other) }); got != declarationBusy {
		target.schema.definitionMu.Unlock()
		locked = false
		join()
		t.Fatal("a borrower passed an actual pending writer reservation")
	}
	err := writer.Commit()
	var busy *nativeMutationBusyError
	if !errors.As(err, &busy) || busy.transactionID != writer.ID || busy.operation != "COMMIT" {
		target.schema.definitionMu.Unlock()
		locked = false
		join()
		t.Fatal("native decision overtook the registered trigger producer")
	}
	if writer.State != TxActive {
		target.schema.definitionMu.Unlock()
		locked = false
		join()
		t.Fatal("busy decision changed original transaction state")
	}
	target.schema.definitionMu.Unlock()
	locked = false
	if failure := join(); failure != nil {
		t.Fatal("reserved writer failed after its definition barrier released")
	}
	writer.Rollback()
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("writer terminal path leaked its reservation")
	}
}

func TestDeclarationReaderSetupPrecedesDescriptorCapture(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-reader-order", 1)
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	writer := statementAdmissionTransaction(true)
	defer rollbackStatementAdmissionTransaction(writer)
	lockContext, cancelLock := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelLock()
	// The original counted metadata borrower now needs only descriptor capture,
	// not a retained whole-database definition read. Use its actual next lock.
	for !target.schema.persistenceLifecycle.TryLock() {
		if lockContext.Err() != nil {
			t.Fatal("fixture could not acquire its bounded descriptor capture barrier")
		}
		runtime.Gosched()
	}
	locked := true
	done := make(chan any, 1)
	drained := false
	join := func() any {
		drained = true
		return awaitDeclarationResult(t, done)
	}
	defer func() {
		if locked {
			target.schema.persistenceLifecycle.Unlock()
			locked = false
		}
		if !drained {
			join()
		}
	}()
	go func() { done <- schemaSourceCaught(func() { target.retainTriggerDeclarations(reader) }) }()
	if !awaitDeclarationSetup(func() bool {
		count, _ := declarationCounters(target)
		return count == 1 && reader.schemaLease(target.schema) != nil
	}) {
		target.schema.persistenceLifecycle.Unlock()
		locked = false
		join()
		t.Fatal("borrower did not reserve setup before descriptor capture")
	}
	if reader.schemaLease(target.schema).readLocked.Load() {
		target.schema.persistenceLifecycle.Unlock()
		locked = false
		join()
		t.Fatal("descriptive header borrower acquired a global definition reader")
	}
	failure := schemaSourceCaught(func() { writer.claimTriggerDeclarationWriter(target) })
	target.schema.persistenceLifecycle.Unlock()
	locked = false
	if failure != declarationBusy {
		t.Fatal("writer passed a borrower preparing its descriptor snapshot")
	}
	if failure := join(); failure != nil {
		t.Fatal("reader setup failed after barrier release")
	}
	reader.Rollback()
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("reader release leaked setup ownership")
	}
}

func TestReadyTriggerWriterMayRetainOnlyBetweenPublications(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-own-reader", 1)
	noop := declarationNoopCallback()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	schemaMutation(tx, []*table{target}, schemaMutationTriggerDefinitions, func(binding *TxContext) bool {
		if failure := schemaSourceCaught(func() { target.retainTriggerDeclarations(binding) }); failure != declarationBusy {
			t.Fatal("a borrower entered an active publication cohort")
		}
		target.replaceTrigger(TriggerDescription{Name: "owned", Timing: AfterInsert, Func: noop}, binding)
		return true
	})
	if rows := target.retainTriggerDeclarations(tx); !rows.IsSlice() || len(rows.Slice()) != 1 {
		t.Fatal("ready writer lost its own complete descriptive packet")
	}
	if failure := schemaSourceCaught(func() {
		schemaMutation(tx, []*table{target}, schemaMutationTriggerDefinitions, func(*TxContext) bool { t.Fatal("retained owner entered publication"); return false })
	}); failure != declarationBusy {
		t.Fatal("same-owner retention did not seal later logical mutation")
	}
	// Use the already-supported independent native lifecycle producer, not an
	// arbitrary System row header. Keep the exact shared callable unchanged.
	independent := lifecycleUndoHeader("independent", 0)
	independent.Func = noop
	target.AddTrigger(independent)
	target.mu.Lock()
	independentSlot := target.Triggers[len(target.Triggers)-1].undoSlot
	validProducer := independentLifecycleHeader(&target.Triggers[len(target.Triggers)-1]) && independentSlot != nil && target.Triggers[len(target.Triggers)-1].Func == noop
	target.mu.Unlock()
	if !validProducer {
		t.Fatal("accepted independent lifecycle producer lost its actual slot or callable")
	}
	tx.Rollback()
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.triggerDeclarationReaders != 0 || target.triggerDeclarationWriter != nil || len(target.Triggers) != 1 ||
		target.Triggers[0].Name != "independent" || !target.Triggers[0].IsSystem ||
		target.Triggers[0].Func != noop || target.Triggers[0].undoSlot != independentSlot {
		t.Fatal("rollback lost independent publication or retained a rolled-back logical header")
	}
}

func TestTriggerReservationFailureAndPoisonedResourceLeaveNoGrant(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-resource-authority", 1)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	key := fmt.Sprintf("native-trigger-declaration-writer:%p", target)
	tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(struct{}{}) }))
	if got := schemaSourceCaught(func() { tx.claimTriggerDeclarationWriter(target) }); got != "trigger declaration writer resource requires its actual native lease" {
		t.Fatal("a cached non-lease supplied writer authority")
	}
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("poisoned resource changed endpoint ownership")
	}
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	target.retired.Store(true)
	failure := schemaSourceCaught(func() { target.retainTriggerDeclarations(reader) })
	target.retired.Store(false)
	if failure != "native relation identity does not belong to the current definition" {
		t.Fatal("stale generation did not retain its strict identity refusal")
	}
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("failed reader construction leaked setup")
	}
}

func TestDeclarationCohortRefusalUnwindsActualResourceLifetime(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-cohort-failure", 1)
	sibling, _ := CreateTable(nil, target.schema.Name, "sibling", Safe, false)
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	sibling.retainTriggerDeclarations(reader)
	writer := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(writer)
	if failure := schemaSourceCaught(func() { writer.beginTriggerDeclarationPublication([]*table{target, sibling}) }); failure != declarationBusy {
		t.Fatal("cohort did not reject its retained endpoint")
	}
	count, lease := declarationCounters(target)
	if count != 0 || lease == nil || lease.publishing != 0 || lease.transaction != writer.transactionState {
		t.Fatal("failed cohort left an active body or foreign resource")
	}
	writer.Rollback()
	if count, lease := declarationCounters(target); count != 0 || lease != nil {
		t.Fatal("actual terminal owner did not release a prepared endpoint")
	}
	if count, lease := declarationCounters(sibling); count != 1 || lease != nil {
		t.Fatal("failed cohort changed the independent reader")
	}
}

func TestTriggerDropSelectionRejectsIdenticalHeaderReaddition(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-drop-aba", 1)
	original := TriggerDescription{Name: "same", Timing: AfterInsert, Func: declarationNoopCallback()}
	target.AddTrigger(original)
	target.mu.Lock()
	target.ensureSchemaTriggerSlotsLocked()
	selected := &triggerDeclarationSelection{table: target, header: target.Triggers[0]}
	target.mu.Unlock()
	if !target.RemoveTrigger("same") {
		t.Fatal("original native slot was not removed")
	}
	target.AddTrigger(original) // SAME complete callable/header; actual Add mints a NEW cold slot.
	target.mu.Lock()
	replacement := target.Triggers[0]
	target.mu.Unlock()
	if replacement.Func != selected.header.Func || replacement.undoSlot == selected.header.undoSlot || selected.matches(replacement) {
		t.Fatal("identical native replacement was mistaken for the selected slot")
	}
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	finish := tx.beginTriggerDeclarationPublication([]*table{target})
	failure := schemaSourceCaught(func() {
		withSchemaStatement(tx, []*database{target.schema}, schemaMutationTriggerDefinitions, func(binding *TxContext) bool {
			return target.schema.removeTriggerDefinition(binding, "same", false, selected)
		})
	})
	finish()
	if failure != "trigger declaration changed during writer admission" {
		t.Fatal("DROP followed a fresh same-name native slot")
	}
	tx.Rollback()
	target.mu.Lock()
	defer target.mu.Unlock()
	if len(target.Triggers) != 1 || target.Triggers[0].undoSlot != replacement.undoSlot || target.Triggers[0].Func != replacement.Func ||
		target.triggerDeclarationWriter != nil || target.triggerDeclarationReaders != 0 {
		t.Fatal("refused DROP changed the replacement or leaked admission")
	}
}

// System is not an independent-publication or runtime-cache permission. A late
// ordinary row header remains part of the logical preimage being rolled back.
func TestReadyTriggerWriterRewindsOrdinaryLateSystemRowHeader(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-ordinary-system-rewind", 1)
	noop := declarationNoopCallback()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	schemaMutation(tx, []*table{target}, schemaMutationTriggerDefinitions, func(binding *TxContext) bool {
		if failure := schemaSourceCaught(func() { target.retainTriggerDeclarations(binding) }); failure != declarationBusy {
			t.Fatal("a borrower entered an active publication cohort")
		}
		target.replaceTrigger(TriggerDescription{Name: "owned", Timing: AfterInsert, Func: noop}, binding)
		return true
	})
	if rows := target.retainTriggerDeclarations(tx); !rows.IsSlice() || len(rows.Slice()) != 1 {
		t.Fatal("ready writer lost its own complete descriptive packet")
	}
	if failure := schemaSourceCaught(func() {
		schemaMutation(tx, []*table{target}, schemaMutationTriggerDefinitions, func(*TxContext) bool {
			t.Fatal("retained owner entered publication")
			return false
		})
	}); failure != declarationBusy {
		t.Fatal("same-owner retention did not seal later logical mutation")
	}
	ordinary := TriggerDescription{Name: "ordinary-late-system", Timing: AfterInsert, IsSystem: true, Func: noop}
	if independentLifecycleHeader(&ordinary) || schemaRuntimeTrigger(ordinary) {
		t.Fatal("ordinary row header acquired an independent or runtime classification")
	}
	target.AddTrigger(ordinary)
	target.mu.Lock()
	completeCurrent := len(target.Triggers) == 2 && target.Triggers[0].Name == "owned" && target.Triggers[1].Name == ordinary.Name &&
		target.Triggers[0].Func == noop && target.Triggers[1].Func == noop && target.Triggers[0].undoSlot != nil && target.Triggers[1].undoSlot != nil &&
		target.Triggers[0].undoSlot != target.Triggers[1].undoSlot
	target.mu.Unlock()
	if !completeCurrent {
		t.Fatal("late ordinary publication did not preserve both actual current slots and shared callback")
	}
	tx.Rollback()
	target.mu.Lock()
	defer target.mu.Unlock()
	if target.triggerDeclarationReaders != 0 || target.triggerDeclarationWriter != nil || len(target.Triggers) != 0 {
		t.Fatal("generic System flag retained a logical row header or leaked declaration ownership")
	}
}
