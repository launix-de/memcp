/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "github.com/launix-de/memcp/scm"

// The schema statement owns one savepoint for both the allocator epoch and
// row visibility. The mapper cannot escape to a caller or submit assignments.
func (t *table) truncateRows(tx *TxContext, restartIdentity, sessionChecks bool) scm.Scmer {
	if tx == nil || tx.transactionState == nil || tx.mutationOperation != nil || tx.remoteInvocation ||
		tx.remoteObject != nil || tx.coordinator != nil || t == nil || t.schema == nil || !localCatalogRowDatabase(t.schema) {
		panic("table clear requires a local stored table and its original transaction")
	}
	return withSchemaStatement(tx, []*database{t.schema}, schemaMutationClear, func(binding *TxContext) scm.Scmer {
		// Check the exact published generation before recording an undo
		// image. Rewinding an obsolete handle must never restore its slot.
		if !nativeLocalStoredTarget(t) || t.RuntimeIdentity == "" || !t.committedAt(t.schema.catalogView().version) {
			panic("table clear requires a current local table generation")
		}
		binding.requireDeclarationEndpoint(t, maintenanceTruncate)
		if restartIdentity {
			t.prepareAllocatorRecovery()
		}
		// Only a caller that follows the session's foreign-key mode may
		// use the existing import setting. Strict dialects always enforce.
		t.prepareClear(binding, restartIdentity, !sessionChecks || foreignKeyChecksEnabled(binding))
		operation := binding.mutationOperation
		operation.admitStatementTable(t)
		operation.declareEffect(t, nativeMutationDescriptor{event: nativeMutationClear}, nil)
		// Traverse under the ordinary native writer, including transactional
		// visibility, index maintenance, forwarding and the original row undo.
		removed := t.scan(binding, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
			scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
			[]string{"$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				scm.Apply(args[1])
				return scm.NewInt(int64(scm.ToInt(args[0]) + 1))
			}), scm.NewInt(0), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				return scm.NewInt(int64(scm.ToInt(args[0]) + scm.ToInt(args[1])))
			}), false)
		invalidateDependentCaches(t, true)
		return removed
	})
}

// Release construction admission before entering the native row phase.
// Both phases retain the same transaction's definition and table writers.
func (t *table) prepareClear(tx *TxContext, restartIdentity, enforceReferences bool) {
	finish := tx.beginCatalogConstruction(catalogAllocatorResetConstruction, nil, t)
	defer finish()
	schemaMutation(tx, []*table{t}, schemaMutationClear, func(tx *TxContext) bool {
		tx.requireDeclarationEndpoint(t, maintenanceTruncate)
		db := t.schema
		access := db.GetWrite(tx)
		defer access.Release()
		history := tx.publicForeignAmendments()
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if !localCatalogRowDatabase(db) || !t.committedAt(db.catalogView().version) {
			panic("table clear requires a current local table generation")
		}
		for _, decl := range effectiveForeignDeclarations(db, history) {
			if enforceReferences && decl.ParentIdentity == t.RuntimeIdentity && decl.ChildIdentity != t.RuntimeIdentity {
				panic("cannot truncate a table referenced by foreign key " + decl.Foreign.Id)
			}
		}
		if restartIdentity {
			t.truncateTableIDs(tx)
		}
		locked = false
		db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
		return true
	})
}

func initTableClear(en *scm.Env) {
	scm.Declare(en, &scm.Declaration{Name: "truncate_table", Fn: func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 4 || !a[2].IsBool() || !a[3].IsBool() {
			panic("table clear requires a table, transaction and identity restart and session reference modes")
		}
		return TableFromScmer(a[0]).truncateRows(scmerToTxContext(a[1]), scm.ToBool(a[2]), scm.ToBool(a[3]))
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Description: "Clear a local stored table in the caller transaction without DELETE events.", Params: []*scm.TypeDescriptor{{Kind: "table", Label: "target"}, {Kind: "any", Label: "tx"}, {Kind: "bool", Label: "restart_identity"}, {Kind: "bool", Label: "session_foreign_checks"}}, Return: &scm.TypeDescriptor{Kind: "int"}}})
}
