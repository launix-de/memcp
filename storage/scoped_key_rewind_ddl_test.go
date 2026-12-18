/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func scopedKeyRewindDDLFixture(t *testing.T) (*TxContext, *table, *relationSchemaLayout, *transactionResource) {
	t.Helper()
	tx, changes, target, _, _ := cancelledCatalogInputFixture(t)
	changes.db.loadOnce.Do(func() {})
	if err := changes.Close(); err != nil {
		t.Fatal(err)
	}
	target.Ephemeral, target.ScopedSchema, target.PersistencyMode = true, true, Memory
	target.relationLifetime = &relationScope{transactionalSchema: true, dataPolicy: relationCallerData}
	target.Columns = []*column{{Name: "id", Typ: "INT"}}
	target.Unique = []uniqueKey{{Id: "after_key", Cols: []string{"id"}}}
	target.publishShowColumnsSnapshot(true)
	lease, err := target.writeAdmission.admit(context.Background(), tx.transactionState, tableScopedDeclarationAdmission, false, target)
	if err != nil {
		t.Fatal(err)
	}
	lease.retainDDL(target, tx.transactionState)
	t.Cleanup(func() { _ = lease.Close() })
	layout := &relationSchemaLayout{table: target, scope: target.relationLifetime, lease: lease,
		view: target.showColumnsSnapshot.Load(), keys: append([]uniqueKey(nil), target.Unique...)}
	tx.mu.Lock()
	tx.storeScopedRelationLayout(layout)
	tx.mu.Unlock()
	done := make(chan struct{})
	close(done)
	entry := &transactionResource{value: scm.NewAny(lease), done: done}
	resources := tx.resourceScope()
	resources.mu.Lock()
	resources.entries = map[string]*transactionResource{fmt.Sprintf("relation-schema-layout/%p", target): entry}
	resources.mu.Unlock()
	return tx, target, layout, entry
}

func TestScopedKeyRewindBorrowsOriginalDDLAndRestoresSelectedInput(t *testing.T) {
	for _, state := range []TxState{TxActive, TxAborted} {
		t.Run(fmt.Sprint(state), func(t *testing.T) {
			tx, target, layout, entry := scopedKeyRewindDDLFixture(t)
			tx.State = state
			beforeNames := layout.view.metadata.columnNames
			beforeView := layout.view
			done := make(chan any, 1)
			go func() {
				defer func() { done <- recover() }()
				tx.restoreScopedRelationKeys(&relationSchemaKeyDeclaration{table: target})
			}()
			select {
			case cause := <-done:
				if cause != nil {
					t.Fatalf("original scoped key undo failed: %v", cause)
				}
			case <-time.After(2 * time.Second):
				// Let the pre-fix blocking implementation unwind before failing.
				layout.lease.ddlTable.Store(nil)
				target.ddlMu.Unlock()
				select {
				case <-done:
					target.ddlMu.Lock()
					layout.lease.ddlTable.Store(target)
				case <-time.After(2 * time.Second):
					t.Fatal("scoped key restore did not unwind after releasing its test DDL")
				}
				t.Fatal("scoped key restore waited on its original retained layout")
			}
			selected := tx.scopedRelationLayout(target)
			if len(target.Unique) != 0 || len(target.LogicalIndexes) != 0 || len(selected.keys) != 0 || len(selected.view.metadata.logicalIndexes) != 0 {
				t.Fatal("key rollback left physical or selected native key/index state")
			}
			if selected == layout || selected.lease != layout.lease || selected.scope != layout.scope ||
				selected.view.metadata.columnNames != beforeNames || layout.view != beforeView || len(layout.keys) != 1 {
				t.Fatal("key undo replaced its owner/column inputs or mutated the old immutable view")
			}
			resources := tx.resourceScope()
			resources.mu.Lock()
			retained := resources.entries[fmt.Sprintf("relation-schema-layout/%p", target)] == entry
			resources.mu.Unlock()
			if !retained || layout.lease.ddlTable.Load() != target || tx.State != state {
				t.Fatal("key undo retired or replaced its original native resource/decision")
			}
			if target.ddlMu.TryLock() {
				target.ddlMu.Unlock()
				layout.lease.ddlTable.Store(nil)
				t.Fatal("key undo released the retained native DDL before decision")
			}
		})
	}
}

func TestScopedKeyRewindRefusesWrongResourceScopeOrTransactionBeforeEffects(t *testing.T) {
	tx, target, layout, entry := scopedKeyRewindDDLFixture(t)
	tx.State = TxAborted
	previous := &relationSchemaKeyDeclaration{table: target}
	reject := func() {
		t.Helper()
		original := target.showColumnsSnapshot.Load()
		var cause any
		func() { defer func() { cause = recover() }(); tx.restoreScopedRelationKeys(previous) }()
		if cause == nil || target.showColumnsSnapshot.Load() != original || len(target.Unique) != 1 || tx.scopedRelationLayout(target) != layout {
			t.Fatalf("unattested scoped undo changed native metadata: %v", cause)
		}
	}
	savedScope := layout.scope
	layout.scope = &relationScope{transactionalSchema: true, dataPolicy: relationCallerData}
	reject()
	layout.scope = savedScope
	savedTx := layout.lease.transaction
	layout.lease.transaction = &transactionState{}
	reject()
	layout.lease.transaction = savedTx
	savedValue := entry.value
	entry.value = scm.NewAny(&tableWriteLease{owner: &target.writeAdmission, transaction: tx.transactionState, declaration: true})
	reject()
	entry.value = savedValue
	completed := entry.done
	entry.done = make(chan struct{})
	reject()
	entry.done = completed
	resources := tx.resourceScope()
	key := fmt.Sprintf("relation-schema-layout/%p", target)
	resources.mu.Lock()
	delete(resources.entries, key)
	resources.mu.Unlock()
	reject()
	resources.mu.Lock()
	resources.entries[key] = entry
	resources.mu.Unlock()
}

func TestScopedKeyRewindDoesNotRetargetCopiedIdentityReplacement(t *testing.T) {
	tx, target, layout, _ := scopedKeyRewindDDLFixture(t)
	replacement := &table{schema: target.schema, Name: target.Name, RuntimeIdentity: target.RuntimeIdentity,
		ScopedSchema: true, CreatorTxID: target.CreatorTxID, Unique: []uniqueKey{{Id: "replacement_key", Cols: []string{"id"}}}}
	target.schema.tables.Set(target.Name, replacement)
	defer target.schema.tables.Set(target.Name, target)
	tx.restoreScopedRelationKeys(&relationSchemaKeyDeclaration{table: target})
	if len(replacement.Unique) != 1 || replacement.Unique[0].Id != "replacement_key" ||
		len(target.Unique) != 1 || tx.scopedRelationLayout(target) != layout || layout.lease.ddlTable.Load() != target {
		t.Fatal("undo retargeted a different table pointer with copied identity")
	}
}
