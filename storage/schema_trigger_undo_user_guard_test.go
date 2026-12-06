/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// The pending original preimage still owns a user's name after an original-T
// removal. An independent system publication must refuse BEFORE any effect;
// rollback cannot legally restore two cross-kind headers with the same name.
func TestLifecycleIndependentPublisherCannotStealPendingUserSlot(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "lifecycle_pending_user_owner", 1)
	const name = "pending-user-owner"
	user := lifecycleUndoHeader(name, 17)
	user.IsSystem = false
	schemaMutation(nil, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
		db := target.schema
		defer db.GetWrite(current).Release()
		target.ddlMu.Lock()
		defer target.ddlMu.Unlock()
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		target.replaceTrigger(user, current)
		locked = false
		db.saveLockedAndUnlock(current, target.schemaSaveMode(), target)
		return true
	})
	if len(target.Triggers) != 1 || target.Triggers[0].IsSystem {
		t.Fatal("original actual user declaration was not published")
	}
	originalSlot := target.Triggers[0].undoSlot
	originalJSON, err := json.Marshal(target.Triggers)
	if err != nil {
		t.Fatal(err)
	}
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
		if !target.schema.removeTriggerDefinition(current, name, false) {
			t.Fatal("original-T user removal was not accepted")
		}
		return true
	})
	if len(target.Triggers) != 0 || tx.State != TxActive {
		t.Fatal("fixture did not retain a pending removed user declaration")
	}
	type image struct {
		Header   []byte
		Slots    []*schemaTriggerSlot
		Consumed bool
		Endpoint *table
	}
	snapshot := func() ([]byte, []*schemaTriggerSlot, []image) {
		target.mu.Lock()
		defer target.mu.Unlock()
		encoded, e := json.Marshal(target.Triggers)
		if e != nil {
			t.Fatal(e)
		}
		var slots []*schemaTriggerSlot
		for _, header := range target.Triggers {
			slots = append(slots, header.undoSlot)
		}
		tx.schemas.mu.Lock()
		defer tx.schemas.mu.Unlock()
		var undo []image
		for _, entry := range tx.schemas.undo {
			encoded, e := json.Marshal(entry.triggers)
			if e != nil {
				t.Fatal(e)
			}
			frame := image{Header: encoded, Consumed: entry.triggerUndoConsumed, Endpoint: entry.table}
			for _, header := range entry.triggers {
				frame.Slots = append(frame.Slots, header.undoSlot)
			}
			undo = append(undo, frame)
		}
		return encoded, slots, undo
	}
	before, slots, undo := snapshot()
	pendingUser := false
	for _, frame := range undo {
		if reflect.DeepEqual(frame.Header, originalJSON) && len(frame.Slots) == 1 && frame.Slots[0] == originalSlot {
			pendingUser = true
		}
	}
	if !pendingUser {
		t.Fatal("removed actual user slot is not retained by original undo")
	}
	var failure any
	func() { defer func() { failure = recover() }(); target.AddTrigger(lifecycleUndoHeader(name, 29)) }()
	if fmt.Sprint(failure) != "native declaration conflict: trigger name has a pending declaration: "+name {
		t.Fatalf("wrong independent name refusal: %v", failure)
	}
	after, afterSlots, afterUndo := snapshot()
	if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(slots, afterSlots) || !reflect.DeepEqual(undo, afterUndo) || tx.State != TxActive {
		t.Fatal("refused native publisher changed current headers or any pending undo slot")
	}
	tx.Rollback()
	restoredJSON, err := json.Marshal(target.Triggers)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(originalJSON, restoredJSON) || len(target.Triggers) != 1 || target.Triggers[0].undoSlot != originalSlot || target.Triggers[0].IsSystem {
		t.Fatal("rollback did not restore the exact actual user declaration/slot")
	}
	requireLifecycleValues(t, target, 17)
	if len(target.Columns) != 2 {
		t.Fatal("ownership refusal changed public column declarations")
	}
	assertInitializedColumn(t, target, "payload", scm.NewString("row-00000001"), 1)
}
