/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "sync"
import "context"
import "sync/atomic"
import "github.com/launix-de/memcp/scm"

// The table owns its declaration/write boundary. A writer is retained by the
// native transaction resource scope, not by an individual row or callback.
// Ordinary readers never register. Serializable observations and prepared
// read-publication reservations join this existing table-local owner.
type tableWriteAdmission struct {
	resourceKey             atomic.Pointer[string]
	mu                      sync.Mutex
	revision                atomic.Uint64
	serializableReaders     map[*transactionState]struct{}
	serializableObservers   map[*transactionState]*serializableValidation
	readersHighWater        int
	observersHighWater      int
	writers                 map[*transactionState]tableWriterCapability
	declaration             *transactionState
	declarationGuardedInput bool
	statement               *statementTableWriteLease
	// Exact pending program names belong to the exclusive declaration lease.
	// Unrelated system cache programs remain free to publish during validation.
	triggerNames          map[string]struct{}
	writersHighWater      int
	triggerNamesHighWater int
	retainedMemory        *publicCatalogMemory
	changed               chan struct{}
	compatibleInput       *tableWriteLease // same actual lease, protected by mu
}

// Only the key follows the stable table address. Each transaction still owns
// its own resource entry and lease, including during caller retirement.
func (t *table) nativeWriteResourceKey() string {
	if key := t.writeAdmission.resourceKey.Load(); key != nil {
		return *key
	}
	// Concurrent first writers publish identical immutable keys.
	key := fmt.Sprintf("native-table-write/%p", t)
	t.writeAdmission.resourceKey.Store(&key)
	return key
}

// This is the existing retained writer directory entry, not a row counter.
// Raw callback authority can outlive its producer; only framed producers attest
// callback retirement through the existing native mutation drain owner.
type nativeWriteSource uint8

const (
	nativeUnattestedWriteSource nativeWriteSource = iota
	nativeOrdinaryWriteSource
)

type tableWriterCapability struct {
	leases            int
	unframedCallbacks bool
	// Only a clean implicit root may claim this existing writer entry before
	// observing enforcement. Foreign writers cannot race its checked upgrade.
	implicitStatement bool
}
type tableAdmissionKind uint8

const (
	tableRowWriteAdmission tableAdmissionKind = iota
	tableUnframedCallbackAdmission
	tableImplicitStatementWriteAdmission
	tableCatalogDeclarationAdmission
	tableValidatedDeclarationAdmission
	tableScopedDeclarationAdmission
	tableScalarAppendAdmission
	tableCompatibleHeaderAdmission
	tableNilMutationCallbackAdmission
)

type tableWriteLease struct {
	target      *table        // immutable actual endpoint; never recovered from a resource key
	source      atomic.Uint32 // finite source kind published by this actual native writer entry
	owner       *tableWriteAdmission
	transaction *transactionState
	declaration bool
	headerOnly  bool                      // closes the same owner without granting strong input rights
	headerInput *tableColumnNamesSnapshot // immutable accepted predecessor, compatible lease only
	// Cold, producer-owned binding profile; only immutable checked inputs
	// consume its derived rights. It never permits raw writer borrowing.
	inputProfile nativeMutationInputProfile
	once         sync.Once
	// The existing declaration lease may retain schema stability for private
	// initialized slots until this same original transaction releases it.
	ddlOnce  sync.Once
	ddlTable atomic.Pointer[table]
}

// A checked statement keeps its real table writer exclusion through producer
// drain AND savepoint undo. It is distinct from declaration-only admission and
// may upgrade this SAME transaction's earlier shared writer lease without
// waiting for another transaction while retaining those earlier rights.
type statementTableWriteLease struct {
	owner       *tableWriteAdmission
	operation   *nativeMutationOperation
	transaction *transactionState
	// The actual retained writer entry owns an ordinary private overlay.
	// This statement keeps its Undo/drain owner but borrows that entry instead
	// of installing a whole-table exclusion against other private overlays.
	privateOverlay bool
	once           sync.Once
}

// Caller owns operation.mu. A default-only declaration may lend its already
// exclusive endpoint to this same transaction's statement. Its immutable native
// writer summary excludes pending FK/CHECK/trigger enforcement declarations.
func (t *table) admitStatement(operation *nativeMutationOperation) (*statementTableWriteLease, error) {
	if operation == nil || operation.state == nil || operation.invocation == nil ||
		operation.invocation.transactionState != operation.state {
		return nil, fmt.Errorf("statement writer requires native operation ownership")
	}
	transaction := operation.state
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.statement != nil {
		if owner.statement.operation == operation && owner.statement.transaction == transaction {
			return owner.statement, nil
		}
		return nil, fmt.Errorf("native statement conflicts with an active table writer; retry transaction")
	}
	if owner.declaration != nil && (owner.declaration != transaction || !operation.invocation.publicColumnMutationAllowed(t) && !operation.invocation.scopedColumnMutationAllowed(t) && operation.invocation.privateMutationSource(t) == nil) {
		return nil, fmt.Errorf("native statement conflicts with a pending declaration; retry transaction")
	}
	if t.privateStatementWriter(operation) {
		compatible := true
		for writer, capability := range owner.writers {
			if writer == nil || writer.Mode != TxACID || writer.autoCommit || capability.implicitStatement || capability.unframedCallbacks {
				compatible = false
				break
			}
		}
		if compatible {
			return &statementTableWriteLease{owner: owner, operation: operation,
				transaction: transaction, privateOverlay: true}, nil
		}
	}
	for writer := range owner.writers {
		if writer != transaction {
			return nil, fmt.Errorf("native statement conflicts with an active table writer; retry transaction")
		}
	}
	if err := owner.advanceSerializableWriteLocked(transaction); err != nil {
		return nil, err
	}
	lease := &statementTableWriteLease{owner: owner, operation: operation, transaction: transaction}
	owner.statement = lease
	return lease, nil
}

// Only ordinary explicit private rows can borrow this existing writer entry.
// Declaration and row-program snapshots are stable under that real entry;
// enforcing programs and implicit/raw/scoped/distributed profiles retain the
// original exclusive statement admission. Private catalog/CREATE histories keep
// that same endpoint lease even after earlier checked row work. No row or
// decision owner changes.
func (t *table) privateStatementWriter(operation *nativeMutationOperation) bool {
	state, invocation := operation.state, operation.invocation
	capability := t.writeAdmission.writers[state]
	return operation.localOrigin && operation.statement != nil && operation.statement.schemaLease == nil &&
		state.Mode == TxACID && !state.autoCommit && invocation.postAbort == nil && invocation.relationData == nil &&
		state.catalogIdentity.Load() == nil && state.catalogIntents.Load() == nil && state.publicCatalog.Load() == nil &&
		state.schemas.creationSource.Load() == nil &&
		capability.leases != 0 && !capability.implicitStatement && !capability.unframedCallbacks &&
		t.writeAdmission.declaration == nil && !t.ScopedSchema && t.dataOwner == nil && t.callerRelationScope() == nil &&
		!t.isEphemeralQueryTable() && activeReplication(t.schema) == nil && !sharedClusterDatabase(t.schema.Name) &&
		len(t.Foreign) == 0 && !t.hasCheckConstraints.Load() && t.statementTriggerEvents.Load() == 0 &&
		t.synchronousRowMutationEvents.Load() == 0 && t.cascadingForeignMutationEvents.Load() == 0
}

func (lease *statementTableWriteLease) Close() error {
	lease.once.Do(func() {
		owner := lease.owner
		owner.mu.Lock()
		defer owner.mu.Unlock()
		if lease.privateOverlay {
			// The original resource scope retains/releases the real writer entry.
			// Producer drain and statement restore already completed, including an
			// admitted terminal rollback which may have retired that resource.
			lease.owner, lease.operation, lease.transaction = nil, nil, nil
			return
		}
		if owner.statement != lease {
			panic("native statement writer lost its table admission")
		}
		owner.finishSerializableWriteLocked(lease.transaction)
		owner.statement = nil
		lease.owner, lease.operation, lease.transaction = nil, nil, nil
		if owner.changed != nil {
			close(owner.changed)
			owner.changed = nil
		}
	})
	return nil
}

// All callers release amendment/schema/shard mutexes before entering Do.
// Concurrent constructors of one original T reuse this exact retained owner.
func (lease *tableWriteLease) retainDDL(t *table, transaction *transactionState) {
	if lease == nil || !lease.declaration {
		panic("private initialized column requires its declaration lease")
	}
	owner := &t.writeAdmission
	lease.ddlOnce.Do(func() {
		t.ddlMu.Lock()
		owner.mu.Lock()
		valid := lease.owner == owner && lease.transaction == transaction && owner.declaration == transaction
		if valid {
			lease.ddlTable.Store(t)
		}
		owner.mu.Unlock()
		if !valid {
			t.ddlMu.Unlock()
			panic("private initialized column lost its declaration lease while waiting")
		}
	})
	if lease.ddlTable.Load() != t {
		panic("private column DDL lease changed endpoint")
	}
}

func (lease *tableWriteLease) Close() error {
	lease.once.Do(func() {
		owner := lease.owner
		owner.mu.Lock()
		defer owner.mu.Unlock()
		owner.finishSerializableWriteLocked(lease.transaction)
		if t := lease.ddlTable.Swap(nil); t != nil {
			t.ddlMu.Unlock()
		}
		if lease.declaration || lease.headerOnly {
			if lease.headerInput != nil {
				if owner.compatibleInput != lease {
					panic("compatible header input lost its actual declaration lease")
				}
				owner.compatibleInput = nil
				lease.headerInput = nil
			}
			if owner.declaration != lease.transaction {
				panic("native declaration admission lost its owner")
			}
			owner.declaration = nil
			owner.declarationGuardedInput = false
			owner.triggerNames = nil
			owner.triggerNamesHighWater = 0
			owner.retainedMemory = nil
		} else {
			capability := owner.writers[lease.transaction]
			if capability.leases <= 0 {
				panic("native write admission released without ownership")
			}
			capability.leases--
			owner.writers[lease.transaction] = capability
			if capability.leases == 0 {
				delete(owner.writers, lease.transaction)
				if len(owner.writers) == 0 {
					owner.writers = nil
					owner.writersHighWater = 0
				}
			}
		}
		if owner.changed != nil {
			close(owner.changed)
			owner.changed = nil
		}
		lease.owner, lease.transaction, lease.target = nil, nil, nil
	})
	return nil
}

// Take table.mu before this owner's mutex. That same order protects
// trigger insertion, so checking a name and reserving it cannot race a publisher.
func (t *table) reserveDeclarationTrigger(transaction *transactionState, name string, replaceStatement bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.declaration != transaction || transaction == nil {
		panic("native trigger reservation requires its declaration owner")
	}
	for _, trigger := range t.Triggers {
		if trigger.Name == name && (!replaceStatement || !trigger.Timing.isStatement() || trigger.IsSystem) {
			panic("foreign declaration trigger name already exists: " + name)
		}
	}
	if _, exists := owner.triggerNames[name]; exists {
		panic("foreign declaration trigger name already reserved: " + name)
	}
	if owner.triggerNames == nil {
		owner.triggerNames = make(map[string]struct{})
	}
	owner.triggerNames[name] = struct{}{}
	owner.triggerNamesHighWater = max(owner.triggerNamesHighWater, len(owner.triggerNames))
}

func (t *table) releaseDeclarationTrigger(transaction *transactionState, name string) {
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.declaration != transaction || transaction == nil {
		panic("native trigger reservation lost its declaration owner")
	}
	delete(owner.triggerNames, name)
	if len(owner.triggerNames) == 0 {
		owner.triggerNames = nil
		owner.triggerNamesHighWater = 0
	}
}

// Map keys borrow program strings and transaction handles. Only the FIRST
// retained declaration lease additionally exposes its resource's scalar bytes;
// there is no transaction/AST walk or changes.mu acquisition by a reader.
func (owner *tableWriteAdmission) metadataMemory() uint {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return publicCatalogMapFootprint(owner.readersHighWater) + publicCatalogMapFootprint(owner.observersHighWater) + publicCatalogMapFootprint(owner.writersHighWater) + publicCatalogMapFootprint(owner.triggerNamesHighWater) + owner.retainedMemory.bytes()
}

// Called once for the first admitted endpoint; savepoints keep this anchor
// even when all amendments are rewound. Close detaches it with that same lease.
func (lease *tableWriteLease) attachRetainedMemory(memory *publicCatalogMemory) {
	owner := lease.owner
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !lease.declaration || owner.declaration != lease.transaction || owner.retainedMemory != nil {
		panic("native declaration memory lost its first endpoint lease")
	}
	owner.retainedMemory = memory
}

// Both the declaration reservation and actual live program must still match
// before the existing durable decision is prepared. Takes table.mu first.
func (t *table) validateDeclarationTrigger(transaction *transactionState, name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.declaration != transaction || transaction == nil {
		panic("native trigger reservation lost its declaration owner")
	}
	if _, exists := owner.triggerNames[name]; !exists {
		panic("native declaration trigger reservation is missing: " + name)
	}
	for _, trigger := range t.Triggers {
		if trigger.Name == name {
			panic("foreign declaration trigger name already exists: " + name)
		}
	}
}

// Caller holds table.mu through the actual trigger-list mutation. Non-system
// definitions borrow the ordinary fail-fast semantic maintenance admission;
// system cache churn only conflicts with an explicitly reserved program name.
func (t *table) admitTriggerMutationLocked(name string, system bool, timing TriggerTiming) func() {
	t.requireCatalogDataVisibility(nil)
	if !system {
		t.requireTriggerDeclarationMutationLocked()
		return t.admitNativeMaintenance()
	}
	owner := &t.writeAdmission
	for {
		owner.mu.Lock()
		declaration := owner.declaration
		owner.mu.Unlock()
		// The terminal lease owner releases under schemas.mu. Do not wait for
		// that scope while retaining writeAdmission.mu. table.mu still excludes
		// actual retirement arming and trigger-list publication throughout.
		if timing == AfterDropColumn && declaration != nil {
			if (&TxContext{transactionState: declaration}).schemaColumnRetirementPending(t) {
				panic("native lifecycle publication conflicts with pending column retirement")
			}
			if history := declaration.catalogAmendments.Load(); history != nil {
				for _, entry := range *history {
					if a := entry.column; a != nil && a.table == t && a.drop != nil {
						if a.drop.Identity != t.RuntimeIdentity || t.schema.tables.Get(t.Name) != t {
							panic("column retirement lifecycle lost its native generation")
						}
						panic("native lifecycle publication conflicts with pending column retirement")
					}
				}
			}
		}
		owner.mu.Lock()
		if owner.declaration != declaration {
			owner.mu.Unlock()
			continue
		}
		_, reserved := owner.triggerNames[name]
		owner.mu.Unlock()
		if reserved {
			panic("native declaration conflict: trigger name has a pending declaration: " + name)
		}
		for _, trigger := range t.Triggers {
			if trigger.Name == name && !trigger.IsSystem {
				panic("user and system trigger definitions cannot replace one another")
			}
		}
		return func() {}
	}
}

// A real native writer entry can renew its SAME retained lease after source
// rewind even when the operation has zero rows. The finite kind is published
// once, never incremented per row. Key spelling, mode pins and later derived
// writers are not authority; the actual live endpoint/owner/state is required.
func (lease *tableWriteLease) noteOrdinarySource(state *transactionState, t *table) {
	if state == nil || t == nil {
		return
	}
	if lease == nil || lease.target != t || lease.owner != &t.writeAdmission || lease.transaction != state {
		panic("native writer resource belongs to another native target")
	}
	if nativeWriteSource(lease.source.Load()) == nativeOrdinaryWriteSource || !ordinarySchemaSourceTarget(state, t) ||
		state.State != TxActive || t.retired.Load() || t.schema.tables.Get(t.Name) != t || state.schemas.creationSource.Load().restricted() {
		return
	}
	lease.source.CompareAndSwap(uint32(nativeUnattestedWriteSource), uint32(nativeOrdinaryWriteSource))
}

func (owner *tableWriteAdmission) admit(ctx context.Context, transaction *transactionState, kind tableAdmissionKind, wait bool, target *table) (*tableWriteLease, error) {
	if kind > tableNilMutationCallbackAdmission {
		panic("invalid native table admission profile")
	}
	if target != nil && &target.writeAdmission != owner {
		return nil, fmt.Errorf("native table admission target belongs to another owner")
	}
	headerOnly := kind == tableScalarAppendAdmission || kind == tableCompatibleHeaderAdmission
	declaration := kind == tableCatalogDeclarationAdmission || kind == tableValidatedDeclarationAdmission || kind == tableScopedDeclarationAdmission || headerOnly
	if kind == tableNilMutationCallbackAdmission && transaction != nil {
		return nil, fmt.Errorf("synchronous nil callbacks require their actual native writer")
	}
	if kind == tableUnframedCallbackAdmission && transaction == nil {
		return nil, fmt.Errorf("retained mutation callbacks require their original transaction")
	}
	if headerOnly && (transaction == nil || !transaction.autoCommit ||
		!nativeScalarAppendTarget(target) || (&TxContext{transactionState: transaction}).readySchemaLease(target.schema) == nil) {
		return nil, fmt.Errorf("scalar append admission requires its original implicit schema owner")
	}
	if kind == tableCompatibleHeaderAdmission && !target.committedAt(target.schema.catalogView().version) {
		return nil, fmt.Errorf("compatible header admission requires its published native target")
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		owner.mu.Lock()
		if declaration {
			// No blocking upgrade: two existing writers must never wait for
			// each other while retaining their native transaction leases.
			ownDefaultWriter := false
			if transaction != nil {
				// A validated declaration may borrow only its actual target's
				// writer under the same original transaction's database schema
				// lease. Owning a different database is not authority here.
				schemaWriter := target != nil && target.schema != nil && &target.writeAdmission == owner &&
					(&TxContext{transactionState: transaction}).hasSchemaWriter(target.schema)
				if kind == tableScopedDeclarationAdmission || kind == tableValidatedDeclarationAdmission && schemaWriter {
					ownDefaultWriter = len(owner.writers) == 1 && owner.writers[transaction].leases != 0
				}
			}
			if (kind == tableValidatedDeclarationAdmission || kind == tableScopedDeclarationAdmission) && owner.writers[transaction].unframedCallbacks {
				owner.mu.Unlock()
				return nil, fmt.Errorf("native unique declaration conflicts with retained unframed mutation callbacks; finish the original transaction")
			}
			// Already-admitted context-free INSERTs may finish under the existing
			// ordered shard locks and header revalidation. New writers still wait
			// on this declaration; no explicit-T or callback lease is borrowed.
			oldRawWriters := headerOnly && len(owner.writers) == 1 &&
				owner.writers[nil].leases != 0 && !owner.writers[nil].unframedCallbacks
			if owner.declaration != nil || owner.statement != nil || len(owner.writers) != 0 && !ownDefaultWriter && !oldRawWriters {
				owner.mu.Unlock()
				return nil, fmt.Errorf("native declaration conflict: active table writer; retry transaction")
			}
			var predecessor *tableColumnNamesSnapshot
			if kind == tableCompatibleHeaderAdmission {
				if target.schema.schemaRecoveryRequired.Load() {
					owner.mu.Unlock()
					return nil, fmt.Errorf("schema checkpoint requires recovery of the uncertain original transaction")
				}
				predecessor = target.columnNamesSnapshot.Load()
				if predecessor == nil {
					owner.mu.Unlock()
					return nil, fmt.Errorf("compatible header requires its immutable published predecessor")
				}
			}
			if err := owner.advanceSerializableWriteLocked(transaction); err != nil {
				owner.mu.Unlock()
				return nil, err
			}
			owner.declaration = transaction
			owner.declarationGuardedInput = kind == tableValidatedDeclarationAdmission || kind == tableScopedDeclarationAdmission || headerOnly
			lease := &tableWriteLease{owner: owner, transaction: transaction, target: target, declaration: !headerOnly, headerOnly: headerOnly, headerInput: predecessor}
			if kind == tableCompatibleHeaderAdmission {
				owner.compatibleInput = lease
			}
			owner.mu.Unlock()
			return lease, nil
		}
		ownCallbackBorrow := kind == tableUnframedCallbackAdmission && owner.declaration == transaction && !owner.declarationGuardedInput
		implicit := kind == tableImplicitStatementWriteAdmission
		if implicit && (transaction == nil || owner.writers[transaction].leases != 0) {
			owner.mu.Unlock()
			return nil, fmt.Errorf("implicit statement admission requires a clean native writer")
		}
		foreignWriter := false
		for writer, capability := range owner.writers {
			if writer != transaction && (implicit || capability.implicitStatement) {
				foreignWriter = true
				break
			}
		}
		if !foreignWriter && (owner.declaration == nil || ownCallbackBorrow) && (owner.statement == nil || owner.statement.transaction == transaction) {
			if err := owner.advanceSerializableWriteLocked(transaction); err != nil {
				owner.mu.Unlock()
				return nil, err
			}
			if owner.writers == nil {
				owner.writers = make(map[*transactionState]tableWriterCapability)
			}
			capability := owner.writers[transaction]
			capability.leases++
			capability.implicitStatement = capability.implicitStatement || implicit
			if kind == tableUnframedCallbackAdmission || kind == tableNilMutationCallbackAdmission {
				capability.unframedCallbacks = true
			}
			owner.writers[transaction] = capability
			owner.writersHighWater = max(owner.writersHighWater, len(owner.writers))
			lease := &tableWriteLease{owner: owner, transaction: transaction, target: target}
			owner.mu.Unlock()
			lease.noteOrdinarySource(transaction, target)
			return lease, nil
		}
		if transaction != nil && owner.declaration == transaction {
			owner.mu.Unlock()
			return nil, fmt.Errorf("native metadata-only transaction does not admit row mutation")
		}
		if !wait {
			statement := owner.statement != nil || foreignWriter
			owner.mu.Unlock()
			if statement {
				return nil, fmt.Errorf("native statement conflict: table writer is still active; retry maintenance")
			}
			return nil, fmt.Errorf("native declaration conflict: table has a pending declaration; retry maintenance")
		}
		if owner.changed == nil {
			owner.changed = make(chan struct{})
		}
		changed := owner.changed
		owner.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Only an unexposed, implicit single-target root may wait before acquiring its
// first writer. Retained original work, callback/child producers and private or
// distributed data keep their existing nonblocking checked-upgrade contract.
// Plan/cache resources do not make a fresh SQL transaction a data writer.
func (tx *TxContext) canWaitForImplicitStatement(t *table) bool {
	if tx == nil || tx.transactionState == nil || !tx.autoCommit || tx.Mode != TxACID || t == nil || t.schema == nil ||
		tx.mutationOperation != nil || tx.relationData != nil || tx.postAbort != nil ||
		tx.remoteObject != nil || tx.remoteInvocation || tx.Session.IsNil() ||
		t.Ephemeral || t.ScopedSchema || t.dataOwner != nil || t.callerRelationScope() != nil ||
		activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name) {
		return false
	}
	state := tx.transactionState
	scope := state.resourceScope()
	// Preserve the existing resource -> state lock order. This is cold producer
	// classification; neither mutex is held while waiting on the table owner.
	scope.mu.Lock()
	defer scope.mu.Unlock()
	state.mu.Lock()
	defer state.mu.Unlock()
	// Local ACID stored-data roots already unconditionally select checked
	// statement admission. Ordinary untriggered CS producers remain parallel.
	return state.autoCommit && state.State == TxActive && state.Mode == TxACID &&
		state.coordinator == nil && !state.decisionStarted && !state.rowAccessed.Load() &&
		!state.rollbackOnly.Load() && state.mutationOperations == 0 && state.checkedMutation == nil &&
		!state.mutationAdmissionClosed && state.mutationSavepoints == 0 && state.relationDataOrigins == 0 &&
		!tx.ownsSchemaDefinitions() &&
		state.catalogIdentity.Load() == nil && state.catalogIntents.Load() == nil && state.publicCatalog.Load() == nil &&
		!scope.publicRowsEntered && !scope.deciding && !scope.closed && scope.constructing == 0
}

// admitNativeWrite is called before defaults, triggers, identities, routing or
// native mutation callbacks. The nil-transaction API retains a statement lease;
// explicit/autocommit transactions retain one lease until their final decision.
func (t *table) admitNativeWrite(tx *TxContext, kind tableAdmissionKind) func() {
	if kind != tableRowWriteAdmission && (kind != tableImplicitStatementWriteAdmission || !tx.canWaitForImplicitStatement(t)) && (kind != tableNilMutationCallbackAdmission || tx != nil) {
		panic("native writer admission requires its actual mutation profile")
	}
	if !t.callerExecutionRelation() && t.dataOwner == nil {
		tx.requireSerializableLocal(t.schema)
	}
	tx.noteStatementMutation(t)
	if t.mutationReadOnly {
		panic("native result relation is read-only")
	}
	if tx != nil && tx.mutationOperation != nil {
		tx.requireMutationBinding()
		// Synchronous user triggers can reach another stored-data target. It
		// joins the SAME undo exclusion before any row/default/callback effect;
		// a conflicting or out-of-profile endpoint fails without waiting.
		tx.mutationOperation.admitStatementTable(t)
	}
	// Public transactional declarations remain disabled on distributed tables
	// until their single admission authority is carried by native schema transfer.
	if !t.requiresNativeAdmission() {
		return func() {}
	}
	ctx := scanQueryContext(tx, context.Background())
	if tx != nil {
		tx.admitCatalogMutation(t)
		tx.noteNativeRowAccess(t)
		if tx.scopedRelationLayout(t) != nil && !tx.scopedColumnMutationAllowed(t) {
			panic("pending lexical column declaration requires its checked native producer")
		}
		input := tx.mutationInputFor(t)
		if tx.publicColumnMutationAllowed(t) || tx.scopedColumnMutationAllowed(t) || input != nil && input.source != nil {
			// The admitted default amendment already retains this exact table's
			// exclusive declaration lease through the same native decision. A
			// real ordinary row entry can renew source provenance on that SAME
			// actual lease, including a zero-row call after schema rewind.
			if inputs := tx.schemas.nativeInputs.Load(); inputs != nil {
				if lease := (*inputs)[t]; lease != nil {
					lease.noteOrdinarySource(tx.transactionState, t)
				}
			}
			return func() {}
		}
		key := t.nativeWriteResourceKey()
		value := tx.getOrCreateResource(key, func() scm.Scmer {
			lease, err := t.writeAdmission.admit(ctx, tx.transactionState, kind, true, t)
			if err != nil {
				panic(err)
			}
			return scm.NewAny(lease)
		})
		lease, ok := value.Any().(*tableWriteLease)
		if !ok || lease == nil {
			panic("native writer resource belongs to another native target")
		}
		lease.noteOrdinarySource(tx.transactionState, t)
		return func() {}
	}
	lease, err := t.writeAdmission.admit(ctx, nil, kind, true, t)
	if err != nil {
		panic(err)
	}
	return func() { _ = lease.Close() }
}

// Admit mutation callback construction once per actual native operator/input.
// The same writer mutex orders this capability with UNIQUE declaration entry:
// either callbacks are retained first and upgrade refuses them, or declaration
// admission wins and no raw callback can be constructed. No row callback gains
// a new lock/counter; framed operations keep their existing drain proof.
func (t *table) admitNativeMutationCallbacks(tx *TxContext) (release func()) {
	kind := tableRowWriteAdmission
	if tx == nil {
		kind = tableNilMutationCallbackAdmission
	}
	release = t.admitNativeWrite(tx, kind)
	ready := false
	defer func() {
		if !ready {
			release()
		}
	}()
	if tx != nil && tx.transactionState != nil && tx.mutationOperation == nil && t.requiresNativeAdmission() {
		// An own DEFAULT declaration normally lends its lease without another
		// resource. Raw callback authority instead retains THIS ordinary writer
		// resource through the original Tx, including an empty-phase savepoint.
		key := t.nativeWriteResourceKey()
		tx.getOrCreateResource(key, func() scm.Scmer {
			lease, err := t.writeAdmission.admit(scanQueryContext(tx, context.Background()), tx.transactionState, tableUnframedCallbackAdmission, false, t)
			if err != nil {
				panic(err)
			}
			return scm.NewAny(lease)
		})
		owner := &t.writeAdmission
		func() {
			owner.mu.Lock()
			defer owner.mu.Unlock()
			if owner.declaration != nil && (owner.declaration != tx.transactionState || owner.declarationGuardedInput || !tx.publicColumnMutationAllowed(t)) {
				panic("native mutation callback construction conflicts with a declaration")
			}
			capability := owner.writers[tx.transactionState]
			if capability.leases <= 0 {
				panic("mutation callbacks lost their original native writer lease")
			}
			capability.unframedCallbacks = true
			owner.writers[tx.transactionState] = capability
		}()
	}
	ready = true
	return release
}

// Borrow an already-held native declaration lease for a validated immutable
// input change. An earlier raw callback capability cannot be retired by DDL;
// checked producers already supplied their existing completion/frame drain.
func (t *table) guardCatalogDeclarationInput(transaction *transactionState) (restore func()) {
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if transaction == nil || owner.declaration != transaction {
		panic("validated declaration requires its actual endpoint lease")
	}
	if owner.writers[transaction].unframedCallbacks {
		panic("native declaration conflicts with retained unframed mutation callbacks; finish the original transaction")
	}
	previous := owner.declarationGuardedInput
	owner.declarationGuardedInput = true
	return func() { t.setGuardedCatalogDeclarationInput(transaction, previous) }
}
func (t *table) setGuardedCatalogDeclarationInput(transaction *transactionState, guarded bool) {
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if transaction == nil || owner.declaration != transaction {
		panic("validated declaration lost its actual endpoint lease")
	}
	owner.declarationGuardedInput = guarded
}

// Semantic maintenance joins the same writer owner before changing a public
// declaration or retiring its payload. It does not wait while an exclusive
// catalog amendment retains ownership, and it never registers row readers or
// physical index/cache preparation as writers.
func (t *table) admitNativeMaintenance() func() {
	if t != nil {
		t.requireCatalogDataVisibility(nil)
	}
	if t != nil && t.mutationReadOnly {
		panic("native result relation is read-only")
	}
	if t == nil || !t.requiresNativeAdmission() {
		return func() {}
	}
	lease, err := t.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, t)
	if err != nil {
		panic(err)
	}
	return func() { _ = lease.Close() }
}

// Runtime mode activation does not retire an existing local declaration lease.
// Its complete startup/schema-transfer admission is a separate owner boundary;
// a writer must never bypass the already accepted local owner in the meantime.
func (t *table) requiresNativeAdmission() bool {
	if activeReplication(t.schema) == nil {
		return true
	}
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return owner.declaration != nil || owner.statement != nil
}

// Database retirement/backend publication freezes the table set through its
// existing persistence lifecycle owner before borrowing these operation leases.
// Admission is fail-fast; a failed batch releases every earlier table lease.
func (db *database) admitNativeMaintenance(operation *databaseLocalDeclarationLease) (release func()) {
	if operation == nil || operation.db != db || !operation.maintenance {
		panic("native database maintenance requires its actual namespace reservation")
	}
	var releases []func()
	accepted := false
	defer func() {
		if !accepted {
			for i := len(releases) - 1; i >= 0; i-- {
				releases[i]()
			}
			_ = operation.Close()
		}
	}()
	func() {
		db.schemalock.Lock()
		defer db.schemalock.Unlock()
		for _, t := range db.tables.GetAll() {
			// A schema importer already has its actual coherence authority.
			// Consult the REAL local gate even if mode publication is starting
			// or active; optional adapter selection cannot bypass an old owner.
			lease, err := t.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, t)
			if err != nil {
				panic(err)
			}
			releases = append(releases, func() { _ = lease.Close() })
		}
	}()
	accepted = true
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
		_ = operation.Close()
	}
}

func (owner *tableWriteAdmission) hasForeignDeclaration(original *transactionState) bool {
	owner.mu.Lock()
	defer owner.mu.Unlock()
	return owner.declaration != nil && owner.declaration != original
}
