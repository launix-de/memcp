/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"testing"
	"time"
)

// Model the exact retainDDL window with an actually retained native endpoint:
// DDL has been acquired but ddlTable publication has not happened yet. The
// competing amendment must reject before its callback instead of waiting while
// holding the amendment/schema owners needed by the retaining constructor.
func TestPrivateAmendmentDDLAdmissionDoesNotWaitUnderPublication(t *testing.T) {
	for _, mode := range []string{"retaining", "retained", "unleased"} {
		t.Run(mode, func(t *testing.T) {
			tx, changes, target, _, _ := cancelledCatalogInputFixture(t)
			changes.db.loadOnce.Do(func() {}) // Fixture is already a registered native schema.
			lease := changes.leases[target]
			held := true
			defer func() {
				if mode == "unleased" {
					if held {
						target.ddlMu.Unlock()
					}
				} else if held {
					lease.ddlTable.Store(target)
				} else {
					lease.ddlTable.Store(nil)
				}
			}()
			if mode == "unleased" {
				if err := changes.Close(); err != nil {
					t.Fatal(err)
				}
				target.ddlMu.Lock()
			} else if mode == "retaining" {
				// The fixture already owns the exact DDL mutex. Match the
				// interval inside retainDDL before ddlTable.Store(target).
				lease.ddlTable.Store(nil)
			}
			history, intents := tx.catalogAmendments.Load(), tx.catalogIntents.Load()
			snapshot := target.showColumnsSnapshot.Load()
			currentChanges := tx.publicCatalogChanges()
			var entered bool
			done := make(chan any, 1)
			go func() {
				var cause any
				defer func() { cause = recover(); done <- cause }()
				tx.amendCatalogDeclaration(target, func(*table) bool { entered = true; return false })
			}()
			var cause any
			select {
			case cause = <-done:
			case <-time.After(2 * time.Second):
				// Fail the pre-fix implementation without leaving its blocked
				// native goroutine or an unmatched fixture unlock behind.
				held = false
				if mode != "unleased" {
					lease.ddlTable.Store(nil)
				}
				target.ddlMu.Unlock()
				select {
				case <-done:
					target.ddlMu.Lock()
					held = true
				case <-time.After(2 * time.Second):
					t.Fatal("amendment did not unwind after releasing the held DDL fixture")
				}
				t.Fatal("amendment waited under schema/amendment publication")
			}
			if mode == "retained" {
				if cause != nil || !entered {
					t.Fatalf("exact retained owner was not borrowed: %v", cause)
				}
			} else {
				busy, ok := cause.(*nativeMutationBusyError)
				if !ok || busy.transactionID != tx.ID || entered || !nativeFailurePolicyExcluded(cause) {
					t.Fatalf("contended declaration did not reject before effects with its native owner: %v", cause)
				}
			}
			if tx.State != TxActive || tx.decisionStarted || tx.rollbackOnly.Load() ||
				tx.catalogAmendments.Load() != history || tx.catalogIntents.Load() != intents ||
				tx.publicCatalogChanges() != currentChanges || target.showColumnsSnapshot.Load() != snapshot {
				t.Fatal("pre-effect admission changed original transaction or catalog history")
			}
			scope := tx.resourceScope()
			scope.mu.Lock()
			constructing := scope.constructing
			scope.mu.Unlock()
			if constructing != 0 {
				t.Fatal("amendment leaked its native construction scope")
			}
			if !changes.mu.TryLock() {
				t.Fatal("amendment retained changes.mu after rejection")
			}
			changes.mu.Unlock()
			if !changes.db.schemalock.TryLock() {
				t.Fatal("amendment retained schema publication after rejection")
			}
			changes.db.schemalock.Unlock()
		})
	}
}

func TestRetainedPrivateDDLProofSurvivesAbortButNotWrongOwnerOrClose(t *testing.T) {
	tx, changes, target, _, _ := cancelledCatalogInputFixture(t)
	tx.State = TxAborted // Native undo precedes the resource close, after row rollback.
	changes.mu.Lock()
	if !changes.ownsRetainedDDLLocked(tx, target) {
		changes.mu.Unlock()
		t.Fatal("aborted original undo lost its retained DDL")
	}
	other := &TxContext{transactionState: &transactionState{State: TxActive}}
	var cause any
	func() { defer func() { cause = recover() }(); changes.ownsRetainedDDLLocked(other, target) }()
	if cause == nil {
		changes.mu.Unlock()
		t.Fatal("foreign owner borrowed the original DDL")
	}
	replacement := &table{schema: target.schema, Name: target.Name, RuntimeIdentity: target.RuntimeIdentity}
	if changes.ownsRetainedDDLLocked(tx, replacement) {
		changes.mu.Unlock()
		t.Fatal("same-named replacement borrowed an old pointer lease")
	}
	changes.mu.Unlock()
	if err := changes.Close(); err != nil {
		t.Fatal(err)
	}
	changes.mu.Lock()
	retained := changes.ownsRetainedDDLLocked(tx, target)
	changes.mu.Unlock()
	if retained || tx.publicCatalogChanges() != nil || !target.ddlMu.TryLock() {
		t.Fatal("closed resource retained DDL authority")
	}
	target.ddlMu.Unlock()
}

func TestDeclarationDecisionRejectsUnfinishedConstructorBeforeRewind(t *testing.T) {
	tx, _, _, _, _ := cancelledCatalogInputFixture(t)
	finish := tx.beginCatalogConstruction(catalogDeclarationConstruction, nil)
	var cause any
	func() { defer func() { cause = recover() }(); tx.beginResourceDecision() }()
	finish()
	if cause == nil {
		t.Fatal("rewind/decision entered with an unfinished retaining constructor")
	}
	tx.beginResourceDecision()
	tx.finishResourceDecision()
	scope := tx.resourceScope()
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.constructing != 0 || scope.deciding {
		t.Fatal("constructor/decision did not restore its original active scope")
	}
}
