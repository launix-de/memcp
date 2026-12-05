/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "errors"

import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// A pre-definition capability belongs to the SAME original resource scope.
// A nil adapter is an actual selected-mode observation, never a permission.
// No local definition/publication lock or table row grant belongs to this lease.
type schemaMutationMOSILease struct {
	*schemaMOSIWriteAccess
	transaction *transactionState
}

func (*schemaMutationMOSILease) MarshalJSON() ([]byte, error) {
	return nil, errors.New("schema mutation MOSI capability is local and cannot be serialized")
}

// Keep the SAME native writer behind failed input cleanup through the existing
// transaction resource finalizer order. The shared access owns exact release.
func (lease *schemaMutationMOSILease) closeAfterNativeInputs() error {
	return lease.schemaMOSIWriteAccess.Close()
}

func schemaMutationMOSIKey(db *database) string {
	return fmt.Sprintf("native-schema-mutation-mosi:%p", db)
}

// Lookup never constructs a resource, waits, evaluates code or acquires M.
func (tx *TxContext) schemaMutationMOSI(db *database) *schemaMutationMOSILease {
	if tx == nil || tx.transactionState == nil || db == nil {
		return nil
	}
	scope := tx.resourceScope()
	scope.mu.Lock()
	entry := scope.entries[schemaMutationMOSIKey(db)]
	scope.mu.Unlock()
	if entry == nil {
		return nil
	}
	select {
	case <-entry.done:
	default:
		panic("schema mutation native capability is still being prepared")
	}
	if entry.failure != nil {
		panic(entry.failure)
	}
	lease, ok := entry.value.Any().(*schemaMutationMOSILease)
	if !ok || lease == nil || lease.db != db || lease.transaction != tx.transactionState || lease.closed.Load() {
		panic("schema mutation native capability belongs to another original owner")
	}
	return lease
}

func (tx *TxContext) requireSchemaMutationMOSIAdapter(db *database, adapter *replicationManager) {
	if lease := tx.schemaMutationMOSI(db); lease != nil {
		if lease.name != db.Name || databases.Get(lease.name) != db || lease.adapter != adapter {
			panic("schema mutation native adapter changed during admission")
		}
		if adapter != nil {
			if lease.cell == nil || lease.release == nil {
				panic("schema mutation native writer lost its actual capability")
			}
			resource := lease.cell.resource.Load()
			if resource == nil || adapter.lookupCell(mosiResource{Database: lease.name}) != lease.cell || resource.Database != lease.name || resource.Shard != "" {
				panic("schema mutation native schema resource changed during admission")
			}
		} else if lease.cell != nil || lease.release != nil {
			panic("local schema mutation observation contains a foreign capability")
		}
	}
}

// Preserve the OLD schema-write read-proof rule at its two actual schema
// resource callers. All existing shard resource callers continue passing nil.
func (tx *TxContext) schemaWriterReadProof(db *database) *mosi.ReadLease {
	if tx != nil {
		if lease := tx.schemaLease(databases.Get(db.Name)); lease != nil && lease.write {
			return lease.reader.Load()
		}
	}
	return nil
}

// Caller holds tx.schemas.mu. Scheduling is derived from the actual original
// rights at this boundary, never retained on a reusable native capability.
func (tx *TxContext) schemaWriteWaitableLocked(db *database, previous *map[*database]*schemaLease) bool {
	waitable := tx.autoCommit && tx.shards.Load() == nil && tx.readViews.Load() == nil
	if previous != nil {
		for dependency, held := range *previous {
			if held.write || dependency != db && !definitionPrecedes(dependency, db) {
				waitable = false
			}
		}
	}
	return waitable
}

// Caller holds tx.schemas.mu. Keep the existing final writer-queue release
// and the pre-M release for actual replicated acquisitions under this owner.
func (tx *TxContext) relinquishSchemaReadForWriteLocked(db *database, lease *schemaLease, previous *map[*database]*schemaLease) bool {
	waitable := tx.schemaWriteWaitableLocked(db, previous)
	if waitable && lease != nil {
		// A fresh declaration has no earlier row effects. Relinquish its
		// compile-time read before joining the writer queue: another queued
		// declaration must never wait for a reader which is itself upgrading.
		if lease.readLocked.Load() {
			db.definitionMu.RUnlock()
			lease.readLocked.Store(false)
		}
		lease.reader.Swap(nil).Release()
	}
	return waitable
}

// The result describes only THIS call's actual complete definition read,
// sampled under schemas.mu before this call may relinquish it. It is not stored
// on the reusable native capability and is never a historical read proof.
func (tx *TxContext) retainSchemaMutationMOSI(db *database) bool {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted || db == nil ||
		tx.remoteObject != nil || tx.remoteInvocation || tx.coordinator != nil || databases.Get(db.Name) != db {
		panic("schema mutation requires its actual installed original native owner")
	}
	if db.schemaRecoveryRequired.Load() {
		panic("schema checkpoint requires recovery of the uncertain original transaction")
	}
	scope := &tx.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	previous := scope.leases.Load()
	var current *schemaLease
	if previous != nil {
		current = (*previous)[db]
	}
	definitionRead := current != nil && (current.write || current.readLocked.Load())
	if tx.schemaMutationMOSI(db) != nil {
		tx.requireSchemaMutationMOSIAdapter(db, effectiveSchemaReplication(db))
		return definitionRead
	}
	// The actual ready schema writer already holds native M/publication mode.
	if lease := tx.readySchemaLease(db); lease != nil {
		return true
	}
	// Selected absence has no native writer wait. Keep its actual definition
	// read until writeSchema's final queue boundary, rather than releasing and
	// then checked-reacquiring it between unrelated local declarations.
	// Use this SAME selection for acquisition: resampling a positive adapter
	// below could otherwise wait for native M while retaining the local read.
	selected := effectiveSchemaReplication(db)
	var waitable bool
	if selected != nil {
		waitable = tx.relinquishSchemaReadForWriteLocked(db, current, previous)
	} else {
		waitable = tx.schemaWriteWaitableLocked(db, previous)
	}
	var readProof *mosi.ReadLease
	if current != nil {
		readProof = current.reader.Load()
	}
	resources := tx.resourceScope()
	resources.mu.Lock()
	priorMOSI := resources.schemaMOSIAdmitted
	resources.mu.Unlock()
	retainedRights := current != nil || previous != nil && len(*previous) != 0 || tx.shards.Load() != nil || tx.readViews.Load() != nil
	// Existing actual read proofs keep writeResource's checked upgrade route.
	// Only a NEW nil-proof request uses this scheduling fact: a prior retained
	// M or mixed original rights must not wait for a foreign M. Fresh originals
	// without rights and the unchanged ordered autocommit profile may wait.
	blocking := readProof != nil || !priorMOSI && (waitable || !retainedRights)
	value := tx.getOrComputeResource(schemaMutationMOSIKey(db), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		native := db.acquireSchemaMOSI(tx, selected, readProof, blocking)
		lease := &schemaMutationMOSILease{schemaMOSIWriteAccess: native, transaction: tx.transactionState}
		accepted := false
		defer func() {
			if !accepted {
				_ = native.Close()
			}
		}()
		if db.Name != lease.name || databases.Get(lease.name) != db || effectiveSchemaReplication(db) != lease.adapter {
			panic("schema mutation native adapter changed during admission")
		}
		if db.schemaRecoveryRequired.Load() {
			panic("schema checkpoint requires recovery of the uncertain original transaction")
		}
		result := scm.NewAny(lease)
		if native.adapter != nil {
			// The resource constructor remains counted until publication, so a
			// native decision cannot retire this successful M between the fact
			// and the typed entry. Failed factories/selected absence never mark.
			resources.mu.Lock()
			resources.schemaMOSIAdmitted = true
			resources.mu.Unlock()
		}
		accepted = true
		return result
	}))
	lease, ok := value.Any().(*schemaMutationMOSILease)
	if !ok || lease == nil || lease.db != db || lease.transaction != tx.transactionState || lease.closed.Load() || lease.adapter != effectiveSchemaReplication(db) {
		panic("schema mutation native capability belongs to another original owner")
	}
	return definitionRead
}
