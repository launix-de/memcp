/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

// Identity of one cold trigger-list SLOT across original-T replacement. It is
// neither a declaration/cache classification nor runtime/persistence authority.
// The nonzero byte is essential: distinct Go zero-size allocations may alias.
type schemaTriggerSlot struct{ nonzero byte }

func newSchemaTriggerSlot() *schemaTriggerSlot { return &schemaTriggerSlot{nonzero: 1} }

// Caller owns table.mu. Existing inherited generic headers receive identities
// only under the same lock that captures their logical undo preimage.
func (t *table) ensureSchemaTriggerSlotsLocked() {
	changed := false
	for i := range t.Triggers {
		if t.Triggers[i].undoSlot == nil {
			t.Triggers[i].undoSlot = newSchemaTriggerSlot()
			changed = true
		}
	}
	if changed {
		t.refreshTriggerMemoryLocked()
	}
}

// This narrow family is published by the actual native producer WITHOUT a Tx
// argument. Existing cache/runtime programs already have their own restoration
// owner. User/declaration trigger changes never call this preimage reconciler.
func independentLifecycleHeader(header *TriggerDescription) bool {
	return header != nil && header.IsSystem && header.Timing == AfterDropColumn && !schemaRuntimeTrigger(*header)
}

// Caller owns table.mu. Never retain writeAdmission.mu while taking schemas.mu:
// terminal lease release legitimately takes those owners in the reverse order.
func (t *table) independentLifecycleUndoOwnerLocked() *transactionState {
	owner := &t.writeAdmission
	owner.mu.Lock()
	state := owner.declaration
	owner.mu.Unlock()
	return state
}

// Preflight source publication before any list effect. A previously captured
// user slot of the same name is still owned by the original declaration, even
// if that T temporarily removed it from the current list. Do not steal it.
func (t *table) validateIndependentLifecycleUndoLocked(header *TriggerDescription) {
	if !independentLifecycleHeader(header) {
		return
	}
	state := t.independentLifecycleUndoOwnerLocked()
	if state == nil {
		return
	}
	scope := &state.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	for i := range scope.undo {
		before := &scope.undo[i]
		if before.table != t || before.created || before.triggerUndoConsumed {
			continue
		}
		for _, old := range before.triggers {
			if old.Name == header.Name && !old.IsSystem {
				panic("native declaration conflict: trigger name has a pending declaration: " + header.Name)
			}
		}
	}
}

// Reconcile one ALREADY accepted independent native publication against every
// still-pending preimage of this exact endpoint. Add gets a new slot; replace
// keeps the actual old slot; remove targets that slot, not an ambiguous name.
// Returned actual owner refreshes its existing retained-graph accounting only
// AFTER the caller releases table.mu. No new journal, map or row path exists.
func (t *table) reconcileIndependentLifecycleUndoLocked(old, next *TriggerDescription) *transactionState {
	if old == nil {
		if !independentLifecycleHeader(next) {
			return nil
		}
	} else if !independentLifecycleHeader(old) || next != nil && !independentLifecycleHeader(next) {
		return nil
	}
	state := t.independentLifecycleUndoOwnerLocked()
	if state == nil {
		if publication := t.schemaDescription.Load(); publication != nil {
			publication.reconcileAcceptedTriggerMetadata(t.schema, old, next)
		}
		return nil
	}
	scope := &state.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	changed := false
	for i := range scope.undo {
		before := &scope.undo[i]
		if before.table != t || before.created || before.triggerUndoConsumed {
			continue
		}
		headers := append([]TriggerDescription(nil), before.triggers...)
		if old != nil {
			for j, header := range headers {
				if old.undoSlot != nil && header.undoSlot == old.undoSlot {
					releaseSchemaTriggerDefinitions(t.schema, headers[j:j+1])
					copy(headers[j:], headers[j+1:])
					headers = headers[:len(headers)-1]
					break
				}
			}
		}
		if next != nil {
			at := len(headers)
			for j, header := range headers {
				if header.Priority > next.Priority {
					at = j
					break
				}
			}
			headers = append(headers, TriggerDescription{})
			copy(headers[at+1:], headers[at:])
			headers[at] = *next
			retainSchemaTriggerDefinitions(t.schema, headers[at:at+1])
		}
		before.triggers = headers
		changed = true
	}
	if publication := t.schemaDescription.Load(); publication != nil {
		publication.reconcileAcceptedTriggerMetadata(t.schema, old, next)
		changed = true
	}
	if changed {
		return state
	}
	return nil
}

func refreshIndependentLifecycleUndoMemory(state *transactionState) {
	if state != nil {
		(&TxContext{transactionState: state}).refreshSchemaMemory()
	}
}

// Transfer the ACTUAL current preimage once, immediately before restoration,
// while table.mu excludes accepted independent publication. Earlier shallow
// copies are traversal borrows, never an authority to restore stale triggers.
func (tx *TxContext) consumeSchemaTriggerUndoLocked(t *table, index int) []TriggerDescription {
	scope := &tx.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if index < 0 || index >= len(scope.undo) || scope.undo[index].table != t || scope.undo[index].triggerUndoConsumed {
		panic("schema trigger undo lost its actual pending endpoint")
	}
	before := &scope.undo[index]
	headers := before.triggers
	before.triggers = nil
	before.triggerUndoConsumed = true
	return headers
}
