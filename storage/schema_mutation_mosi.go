/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "errors"
import "sync"

import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// A pre-definition capability belongs to the SAME original resource scope.
// A nil adapter is an actual selected-mode observation, never a permission.
// No local definition/publication lock or table row grant belongs to this lease.
type schemaMutationMOSILease struct {
	*schemaMOSIWriteAccess
	transaction *transactionState
	local       *databaseLocalDeclarationLease
	standalone  *standaloneMutationAdmission
	localMu     sync.Mutex
	localClosed bool
}

func (*schemaMutationMOSILease) MarshalJSON() ([]byte, error) {
	return nil, errors.New("schema mutation MOSI capability is local and cannot be serialized")
}

// Keep the SAME native writer behind failed input cleanup through the existing
// transaction resource finalizer order. The shared access owns exact release.
func (lease *schemaMutationMOSILease) closeAfterNativeInputs() error {
	return lease.Close()
}

// The original late resource owns BOTH lifetimes. Native input cleanup and
// native access release must succeed before maintenance can pass the local pin.
// Each underlying owner closes once, including a failed factory's partial pair.
func (lease *schemaMutationMOSILease) Close() error {
	if lease.schemaMOSIWriteAccess != nil {
		if err := lease.schemaMOSIWriteAccess.Close(); err != nil {
			return err
		}
	}
	lease.localMu.Lock()
	defer lease.localMu.Unlock()
	if lease.localClosed {
		return nil
	}
	if admission := lease.standalone; admission != nil {
		admission.closeMu.Lock()
		defer admission.closeMu.Unlock()
		if admission.retainer != lease {
			panic("schema mutation lost its retained standalone owner")
		}
		admission.retainer = nil
		// Failed unpublished factories only cancel the promotion. An actual
		// first-pass Close request is fulfilled only AFTER native success.
		if admission.closeAsked {
			if err := admission.closeLocked(); err != nil {
				admission.retainer = lease
				return err
			}
		}
	} else if lease.local != nil {
		if err := lease.local.Close(); err != nil {
			return err
		}
	}
	lease.localClosed = true
	return nil
}

// Caller owns the existing original schemas.mu. Keep the whole charged native
// admission, not a raw pin whose ordinary closer could retire it too early.
func (lease *schemaMutationMOSILease) retainStandaloneMutation(db *database, admission *standaloneMutationAdmission) {
	lease.localMu.Lock()
	defer lease.localMu.Unlock()
	admission.closeMu.Lock()
	defer admission.closeMu.Unlock()
	if lease.localClosed || lease.local != nil || lease.standalone != nil || admission.closed ||
		admission.retainer != nil || admission.database != db || admission.transaction != lease.transaction ||
		admission.mode == nil || admission.mode.db != db || admission.mode.maintenance || GetDatabase(db.Name) != db {
		panic("schema mutation requires its actual original standalone owner")
	}
	admission.retainer = lease
	lease.standalone = admission
}

// Reverse order: the standalone factory has already passed its UNCHANGED strict
// locality admission and owns a fresh temporary pin. Transfer the existing
// schema pin into that exact owner, then retire only the redundant fresh pin.
// Construction excludes decision; all checks precede this callback-free handoff.
func (lease *schemaMutationMOSILease) adoptStandaloneMutation(admission *standaloneMutationAdmission) {
	lease.localMu.Lock()
	defer lease.localMu.Unlock()
	admission.closeMu.Lock()
	defer admission.closeMu.Unlock()
	db := admission.database
	if lease.localClosed || lease.closed.Load() || lease.adapter != nil || lease.local == nil || lease.standalone != nil ||
		lease.db != db || lease.transaction != admission.transaction || lease.local.db != db || lease.local.maintenance ||
		admission.closed || admission.retainer != nil || admission.mode == nil || admission.mode.db != db || admission.mode.maintenance ||
		GetDatabase(db.Name) != db || effectiveSchemaReplication(db) != nil {
		panic("standalone mutation requires its actual original schema owner")
	}
	_ = admission.mode.Close()
	admission.mode = lease.local
	lease.local = nil
	admission.retainer = lease
	lease.standalone = admission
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
	locked := false
	defer func() {
		if locked {
			scope.mu.Unlock()
		}
	}()
	for {
		scope.mu.Lock()
		locked = true
		// A completed sibling releases its construction count before this
		// retry resumes. Reattest original admission as well as schema facts:
		// a decision/replacement/recovery change may have won that interval.
		if tx.State != TxActive || tx.decisionStarted || tx.remoteObject != nil || tx.remoteInvocation ||
			tx.coordinator != nil || databases.Get(db.Name) != db {
			panic("schema mutation requires its actual installed original native owner")
		}
		if db.schemaRecoveryRequired.Load() {
			panic("schema checkpoint requires recovery of the uncertain original transaction")
		}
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
		var standalone *standaloneMutationAdmission
		if selected == nil {
			var pending <-chan struct{}
			standalone, pending = tx.standaloneMutationForSchema(db)
			if pending != nil {
				// The sibling may need schemas.mu to adopt an earlier schema pin.
				// Release it, resolve existing construction, then resample ALL actual
				// schema/read/native scheduling facts under the existing owner.
				locked = false
				scope.mu.Unlock()
				ctx := scanQueryContext(tx, cacheMapContext(scm.NewAny(tx)))
				select {
				case <-pending:
					continue
				case <-ctx.Done():
					panic(ctx.Err())
				}
			}
		}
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
		var local *databaseLocalDeclarationLease
		if selected == nil && standalone == nil {
			var conflict bool
			local, conflict = db.tryAdmitSelectedLocalSchema(false)
			if conflict {
				if !waitable || priorMOSI || !tx.relinquishSchemaReadForWriteLocked(db, current, previous) {
					panic("native database declaration conflicts with active maintenance; retry statement")
				}
				// No MOSI entry exists yet. Reverse standalone construction may
				// still need schemas.mu, and maintenance may need our actual read.
				locked = false
				scope.mu.Unlock()
				if err := db.waitLocalSchemaMaintenance(scanQueryContext(tx, cacheMapContext(scm.NewAny(tx)))); err != nil {
					panic(err)
				}
				continue // resample ALL original/namespace/read/native facts
			}
			if local == nil {
				panic("schema mutation native adapter changed during admission")
			}
		}
		transferred := false
		if local != nil {
			// getOrCompute can refuse before its producer starts (for example,
			// an original decision won). The factory owns cleanup after transfer.
			defer func() {
				if !transferred {
					_ = local.Close()
				}
			}()
		}
		value := tx.getOrComputeResource(schemaMutationMOSIKey(db), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
			lease := &schemaMutationMOSILease{transaction: tx.transactionState}
			accepted := false
			defer func() {
				if !accepted {
					_ = lease.Close()
				}
			}()
			if selected == nil {
				// Reserve before any definition/publication wait, including CREATE
				// with no existing endpoint. Positive native M must NOT take this
				// pin before its required incoming schema installation.
				if standalone != nil {
					lease.retainStandaloneMutation(db, standalone)
				} else {
					lease.local = local
					transferred = true
				}
			}
			native := db.acquireSchemaMOSI(tx, selected, readProof, blocking)
			lease.schemaMOSIWriteAccess = native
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
}
