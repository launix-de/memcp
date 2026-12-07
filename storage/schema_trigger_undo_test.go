/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

func lifecycleUndoHeader(name string, value int64) TriggerDescription {
	return TriggerDescription{Name: name, Timing: AfterDropColumn, IsSystem: true,
		Func: scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: scm.NewInt(value), En: &scm.Globalenv})}
}
func captureLifecycleUndo(tx *TxContext, target *table) {
	schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(*TxContext) bool { return true })
}
func requireLifecycleValues(t *testing.T, target *table, values ...int64) {
	t.Helper()
	if len(target.Triggers) != len(values) {
		t.Fatalf("lifecycle header count: got %d want %d", len(target.Triggers), len(values))
	}
	for i, want := range values {
		if got := scm.Apply(target.Triggers[i].Func).Int(); got != want {
			t.Fatalf("lifecycle slot %d: got %d want %d", i, got, want)
		}
	}
}

// Force the relevant ordering rather than hoping two goroutines hit the gap:
// capture original-T undo, accept native publication, then refuse retirement.
// The actual statement rollback and later savepoint/full rollback all execute.
func TestLifecyclePublicationSurvivesRejectedStatementAndOriginalRewind(t *testing.T) {
	for _, savepoint := range []bool{false, true} {
		t.Run(fmt.Sprintf("savepoint-%v", savepoint), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "lifecycle_refusal_preimage", 1)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			captureLifecycleUndo(tx, target)
			sp := tx.CreateSavepoint()
			var failure any
			func() {
				defer func() { failure = recover() }()
				schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
					done := make(chan any, 1)
					go func() {
						var fault any
						defer func() { fault = recover(); done <- fault }()
						target.AddTrigger(lifecycleUndoHeader(".accepted-native", 11))
					}()
					if fault := <-done; fault != nil {
						panic(fault)
					}
					return current.dropPublicColumn(target, "payload", false, scm.NewNil(), nil)
				})
			}()
			if fmt.Sprint(failure) != "transactional column retirement requires lifecycle consumers to be removed" || tx.State != TxActive || len(target.Columns) != 2 {
				t.Fatalf("wrong pre-effect retirement refusal/state: %v", failure)
			}
			requireLifecycleValues(t, target, 11)
			if savepoint {
				tx.RollbackToSavepoint(sp)
				requireLifecycleValues(t, target, 11)
			}
			tx.Rollback()
			requireLifecycleValues(t, target, 11)
			assertInitializedColumn(t, target, "payload", scm.NewString("row-00000001"), 1)
		})
	}
}

// Independent is a publication ownership role, not an exclusion from logical
// undo: an original-T replacement must still rewind to the accepted native body.
func TestLifecycleNativeHeaderTakeoverRollsBackToAcceptedPreimage(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "lifecycle_native_takeover", 1)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	captureLifecycleUndo(tx, target)
	target.AddTrigger(lifecycleUndoHeader(".native-takeover", 11))
	originalSlot := target.Triggers[0].undoSlot
	schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
		target.replaceTrigger(lifecycleUndoHeader(".native-takeover", 22), current)
		return true
	})
	requireLifecycleValues(t, target, 22)
	if target.Triggers[0].undoSlot != originalSlot {
		t.Fatal("owned replacement lost actual slot identity")
	}
	tx.Rollback()
	requireLifecycleValues(t, target, 11)
	if target.Triggers[0].undoSlot != originalSlot {
		t.Fatal("rewind replaced the accepted native slot")
	}
}

func TestLifecycleIndependentRemovalStaysRemovedAfterOriginalRollback(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "lifecycle_native_remove", 1)
	target.AddTrigger(lifecycleUndoHeader(".removed-native", 11))
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	captureLifecycleUndo(tx, target)
	if !target.RemoveTrigger(".removed-native") {
		t.Fatal("actual native removal was not accepted")
	}
	tx.Rollback()
	requireLifecycleValues(t, target)
}

// Same-name native headers are legal. Priority replacement changes list order;
// rebasing by name would remove A from undo even though the actual removed B.
func TestLifecycleDuplicateNameReconciliationUsesActualRemovedSlot(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "lifecycle_duplicate_slot", 1)
	target.AddTrigger(lifecycleUndoHeader(".duplicate-native", 11))
	target.AddTrigger(lifecycleUndoHeader(".duplicate-native", 22))
	slotA, slotB := target.Triggers[0].undoSlot, target.Triggers[1].undoSlot
	if slotA == slotB {
		t.Fatal("distinct nonzero native slots alias")
	}
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	captureLifecycleUndo(tx, target)
	schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
		replacement := lifecycleUndoHeader(".duplicate-native", 33)
		replacement.Priority = 5
		target.replaceTrigger(replacement, current)
		return true
	})
	requireLifecycleValues(t, target, 22, 33)
	if target.Triggers[0].undoSlot != slotB || target.Triggers[1].undoSlot != slotA {
		t.Fatal("priority order lost native slot identity")
	}
	if !target.RemoveTrigger(".duplicate-native") {
		t.Fatal("actual first-slot removal was not accepted")
	}
	tx.Rollback()
	requireLifecycleValues(t, target, 11)
	if target.Triggers[0].undoSlot != slotA {
		t.Fatal("rollback restored the independently removed duplicate")
	}
}

func TestLifecycleLogicalTriggerUndoIsStillOriginalTransactionOwned(t *testing.T) {
	for _, system := range []bool{false, true} {
		t.Run(fmt.Sprintf("system-%v", system), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "lifecycle_logical_undo", 1)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
				h := lifecycleUndoHeader("logical-owned", 44)
				h.IsSystem = system
				target.replaceTrigger(h, current)
				return true
			})
			requireLifecycleValues(t, target, 44)
			tx.Rollback()
			requireLifecycleValues(t, target)
		})
	}
}

func TestLifecycleSlotRetainedGraphDeduplicatesAndReleases(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "lifecycle_slot_memory", 1)
	target.AddTrigger(lifecycleUndoHeader(".native-memory", 11))
	slot := target.Triggers[0].undoSlot
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	captureLifecycleUndo(tx, target)
	captureLifecycleUndo(tx, target)
	graph := new(schemaMemoryGraph)
	tx.schemas.mu.Lock()
	for _, projection := range tx.schemas.undo {
		graph.projection(projection, true)
	}
	tx.schemas.mu.Unlock()
	key := schemaMemoryObject{unsafe.Pointer(slot), schemaMemoryDefinition}
	if got := graph.objects[key]; got != uint(unsafe.Sizeof(*slot)) {
		t.Fatal("retained shared slot is absent or overcharged")
	}
	active := captureSchemaMemoryActive(target)
	if active.containers.objects[key] != uint(unsafe.Sizeof(*slot)) {
		t.Fatal("actual current slot omitted from active graph")
	}
	tx.Rollback()
	if len(tx.schemas.undo) != 0 || tx.schemas.memoryBytes != nil {
		t.Fatal("terminal original-T retained slot journal/accounting")
	}
	requireLifecycleValues(t, target, 11)
}
