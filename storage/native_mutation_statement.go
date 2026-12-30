/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"

import "github.com/launix-de/memcp/scm"

// One outer native producer owns one undo boundary, including synchronous user
// trigger effects. This is not an isolation-mode conversion or a second journal.
// It remains private until all producer/control/callback callers are ported.
type nativeMutationStatement struct {
	transactionID           uint64
	statementGeneration     uint64
	database                *database
	schemaLease             *schemaLease // exact retained schema writer; nil for ordinary row statements
	savepoint               Savepoint
	ready                   bool
	running                 bool
	finished                bool
	failure                 any
	abort                   bool
	abortPreparationFailure any // exact pre-transfer cause; survives caught errors and Undo retries
	tables                  map[*table]*statementTableWriteLease
}

// Establish the state exclusion before any target/default/trigger effect. The
// same state.mu also owns native producer admission and public savepoint entry.
func (operation *nativeMutationOperation) beginStatement(db *database) {
	operation.beginStatementWithSchema(db, nil)
}

// Schema setup has an actual retained database/MOSI writer, including native
// nil-session administration. It does not acquire the standalone row profile.
func (operation *nativeMutationOperation) beginSchemaStatement(db *database, lease *schemaLease) {
	if lease == nil || operation.invocation.readySchemaLease(db) != lease {
		panic("schema statement requires its exact ready schema writer")
	}
	operation.beginStatementWithSchema(db, lease)
}

func (operation *nativeMutationOperation) beginStatementWithSchema(db *database, lease *schemaLease) {
	operation.mu.Lock()
	defer operation.mu.Unlock()
	if operation.closed || operation.statement != nil || lease == nil && !operation.localOrigin {
		panic("statement undo requires an unexposed local native producer")
	}
	state := operation.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.Mode != TxCursorStability && state.Mode != TxACID {
		panic("CHECK row mutation requires a supported native transaction mode")
	}
	if state.State != TxActive || state.decisionStarted || state.mutationOperations != 1 || state.checkedMutation != nil || state.mutationAdmissionClosed {
		panic(newNativeMutationBusyError(state, "statement entry"))
	}
	operation.statement = &nativeMutationStatement{database: db, schemaLease: lease, transactionID: state.ID,
		statementGeneration: operation.invocation.statementGeneration.Load()}
	state.checkedMutation = operation
}

// Called at actual target setup, outside shard/schema/UNIQUE locks. A later
// trigger target joins this same owner before its first native row effect.
// Taking no blocking upgrade avoids waiting while an earlier target is held.
func (operation *nativeMutationOperation) admitStatementTable(t *table) {
	operation.mu.Lock()
	outer, completion, invocation := operation.undoOwner, operation.completionRoot, operation.invocation
	cache := operation.cacheInput
	operation.mu.Unlock()
	if outer != nil {
		outer.admitCompletionStatementTable(t, completion, operation, invocation, cache)
		return
	}
	operation.admitCompletionStatementTable(t, nil, operation, invocation, cache)
}

// Only a private completion-derived child may join targets while its outer
// producer is sealed. Old producer/frame capabilities receive no such grant.
func (operation *nativeMutationOperation) admitCompletionStatementTable(t *table, completion, admitting *nativeMutationOperation, invocation *TxContext, cache *nativeCacheMutationTarget) {
	operation.mu.Lock()
	defer operation.mu.Unlock()
	statement := operation.statement
	if statement == nil {
		// Only an actual no-Undo caller producer can reach this profile. Its
		// existing declared effects identify every permitted native sink; an
		// equal original state, sibling scope or a later public target does not.
		effect := operation.effects[t]
		if operation.closed || operation.producerDone || operation.undoOwner != nil ||
			completion != nil || cache != nil || admitting != operation || invocation != operation.invocation ||
			effect == nil || effect.target != t || len(effect.programs) != 0 || t == nil ||
			t.ScopedSchema || !t.callerInputBorrowed(invocation) || t.dataOwner != nil ||
			len(t.Foreign) != 0 || t.hasCheckConstraints.Load() || t.hasNonStatementTriggers.Load() ||
			t.statementTriggerEvents.Load() != 0 || t.cascadingForeignMutationEvents.Load() != 0 {
			panic("native statement target is outside its admitted database")
		}
		// The cold factory attested the actual session/scope and retained its
		// close barrier. Recheck only this exact current generation here, with
		// no new scope acquisition, transaction resource or row-path owner.
		if t.publishedName.Load() == nil || GetDatabase(t.schema.Name) != t.schema ||
			t.schema.tables.Get(t.Name) != t || !t.visibleIn(invocation, t.schema.catalogView().version) {
			panic("native statement requires the current transaction-visible target")
		}
		return
	}
	if operation.closed && !(operation.completing && completion == operation) || statement.finished || t == nil {
		panic("native statement target is outside its admitted database")
	}
	cacheTarget := cache != nil && cache.target == t && cache.owner == operation.state
	scope := t.callerRelationScope()
	callerScratch := scope != nil && !t.ScopedSchema
	if callerScratch && !t.callerInputBorrowed(invocation) {
		panic("native statement scratch belongs to another scope owner")
	}
	if t.schema != statement.database && !cacheTarget && !callerScratch {
		panic("native statement target is outside its admitted database")
	}
	// The exact immutable input above belongs to THIS admitting invocation.
	// A repeated target reuses its existing writer/mode resources, never a
	// sibling's namespace or a public boolean granting private row authority.
	if statement.tables[t] != nil {
		return
	}
	writer := statement.schemaLease
	if cacheTarget {
		writer = operation.cacheSchemaLeaseLocked(t)
	}
	func() {
		operation.mu.Unlock()
		defer operation.mu.Lock()
		// Mode/resource factories and session access never run under operation
		// or table owners. Borrow the actual child while its first target joins.
		leave := admitting.borrowMutation(invocation)
		defer leave(nil)
		if callerScratch {
			if invocation.Session.IsNil() || scope.owner != relationScopeOwnerFor(invocation.Session) ||
				!t.callerExecutionRelation() || !t.callerInputBorrowed(invocation) {
				panic("native statement scratch belongs to another scope owner")
			}
			// Its retained scope/input, rather than a synthetic database mode
			// lease, owns this exact MEMORY generation until producer drain.
		} else if writer != nil && (t.schema == statement.database || cacheTarget) {
			if invocation.readySchemaLease(statement.database) != writer {
				panic("schema cache maintenance lost its original writer")
			}
		} else {
			// Every actual public target pins its own ordinary database mode
			// BEFORE its first effect, even after a scratch-only initial target.
			admission := invocation.admitStandaloneMutation(t.schema)
			if admission.transaction != operation.state || admission.database != t.schema {
				panic("native statement target lost its admitted owner")
			}
		}
	}()
	if operation.closed && !(operation.completing && completion == operation) ||
		operation.statement != statement || statement.finished {
		panic("native statement target lost its admitted owner")
	}
	lease, err := t.admitStatement(operation)
	if err != nil {
		panic(err)
	}
	// The exclusive statement lease now prevents native semantic retirement.
	// Re-attest the actual endpoint without acquiring schema under a
	// callback/operation lock. The database mode resource rechecks its own
	// identity before the first effect. Scope-owned temporary relations require
	// their separate lifetime contract and are not silently treated as public.
	name := t.publishedName.Load()
	private := t.dataOwner != nil && t.Ephemeral && t.PersistencyMode == Memory &&
		operation.invocation.relationData != nil
	if private {
		coordinates, finish := operation.invocation.relationData.borrow()
		private = coordinates.owner == t.dataOwner && coordinates.writable && t.dataOwner.owns(t)
		finish()
	}
	if name == nil || GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t ||
		(!private && !t.visibleIn(operation.invocation, t.schema.catalogView().version)) {
		_ = lease.Close()
		panic("native statement requires the current transaction-visible target")
	}
	if statement.tables == nil {
		statement.tables = make(map[*table]*statementTableWriteLease)
	}
	statement.tables[t] = lease
}

// Native public INSERT is an actual writer entry, not an inner row-reader
// usage counter. Its borrow covers defaults, triggers, routing and all sinks,
// including calls made by a foreign holder of this immutable invocation.
func (operation *nativeMutationOperation) borrowMutation(binding *TxContext) func(any) {
	operation.mu.Lock()
	if operation.closed || operation.producerDone || operation.state == nil || operation.invocation != binding || operation.state != binding.transactionState {
		operation.mu.Unlock()
		panic("native mutation invocation has finished")
	}
	operation.activeCalls++
	operation.mu.Unlock()
	return func(failure any) {
		if failure != nil {
			operation.failStatement(failure)
		}
		operation.mu.Lock()
		operation.activeCalls--
		operation.changed.Broadcast()
		operation.mu.Unlock()
	}
}

// Called only at stored-data mutation admission. It grants no right to bypass
// a frame's borrowed UNIQUE/batch lifetime and performs no reader hot-loop work.
func (tx *TxContext) requireMutationBinding() *nativeCacheMutationTarget {
	if operation := tx.mutationOperation; operation != nil {
		operation.mu.Lock()
		defer operation.mu.Unlock()
		if operation.closed || operation.state == nil || operation.state != tx.transactionState || operation.invocation != tx {
			panic("native mutation invocation has finished")
		}
		return operation.cacheInput
	}
	tx.mu.Lock()
	busy := tx.checkedMutation != nil
	tx.mu.Unlock()
	if busy {
		panic(newNativeMutationBusyError(tx.transactionState, "row mutation"))
	}
	return nil
}

// All initial targets are admitted before this call. The standalone resource
// factory runs without operation/state/shard locks, pins the actual database
// mode until native decision, and rejects replacement/distributed authority.
func (operation *nativeMutationOperation) prepareStatement() {
	invocation := operation.invocation
	statement := operation.statement
	if statement == nil || statement.ready {
		panic("native statement undo was not prepared exactly once")
	}
	// Ordinary row targets were pinned individually by admitStatementTable.
	// The initialized-column producer deliberately prepares Undo BEFORE adding
	// its first column/target, and retains its existing ordinary mode admission.
	if len(statement.tables) == 0 {
		invocation.admitStandaloneMutation(statement.database)
	}
	statement.savepoint = invocation.createMutationSavepoint()
	operation.mu.Lock()
	defer operation.mu.Unlock()
	statement.ready, statement.running = true, true
}

// Capture the SAME native row/schema savepoint before construction starts.
// readySchemaLease is authority admission, not a new undo or journal owner.
func (operation *nativeMutationOperation) prepareSchemaStatement(lease *schemaLease) {
	invocation := operation.invocation
	statement := operation.statement
	if statement == nil || statement.ready || statement.schemaLease != lease ||
		invocation.readySchemaLease(statement.database) != lease {
		panic("schema statement undo requires its original ready schema writer")
	}
	statement.savepoint = invocation.createMutationSavepoint()
	operation.mu.Lock()
	defer operation.mu.Unlock()
	statement.ready, statement.running = true, true
}

// Caller holds operation.mu. Initialized ADD establishes statement undo
// before it acquires the tenant writer. Publishing its catalog rows can
// maintain a cache in the virtual system schema, which has no independent
// database registration. Borrow the tenant writer only for that cache;
// never promote the row statement to a general schema statement.
func (operation *nativeMutationOperation) cacheSchemaLeaseLocked(target *table) *schemaLease {
	statement := operation.statement
	if statement.schemaLease != nil {
		return statement.schemaLease
	}
	init := operation.columnInitializer
	if init == nil || init.operation != operation || init.target.schema != statement.database ||
		!statement.running || statement.finished || target.schema != systemSchema() {
		return nil
	}
	return operation.invocation.readySchemaLease(statement.database)
}

// A normal row producer holding an unrelated writer gets no extra grant.
func (operation *nativeMutationOperation) runningSchemaLease(target *table) *schemaLease {
	operation.mu.Lock()
	outer := operation.undoOwner
	operation.mu.Unlock()
	if outer != nil {
		return outer.runningSchemaLease(target)
	}
	operation.mu.Lock()
	defer operation.mu.Unlock()
	if operation.closed || operation.producerDone || operation.statement == nil ||
		!operation.statement.running || operation.statement.finished {
		return nil
	}
	lease := operation.cacheSchemaLeaseLocked(target)
	if lease != nil && operation.invocation.readySchemaLease(lease.db) == lease {
		return lease
	}
	return nil
}

// The native producer/mutation boundary records errors even if caller Scheme
// catches them. A caught failed row must not publish a partial checked command.
func (operation *nativeMutationOperation) failStatement(failure any) {
	operation.mu.Lock()
	if outer := operation.undoOwner; outer != nil {
		operation.mu.Unlock()
		outer.failStatement(failure)
		return
	}
	defer operation.mu.Unlock()
	if statement := operation.statement; statement != nil {
		if statement.failure == nil {
			statement.failure = failure
		} else {
			statement.failure = scm.RetainFailureAnnotations(statement.failure, failure)
		}
	}
}

// Called by the one cleanup owner AFTER sealAndDrain and endStatement, but
// BEFORE release drops native state ownership. It may be retried after failed
// undo; the same leases and savepoint stay retained until restoration succeeds.
func (operation *nativeMutationOperation) finishStatement() any {
	operation.mu.Lock()
	statement := operation.statement
	if statement == nil || statement.finished {
		operation.mu.Unlock()
		return nil
	}
	if !operation.closed || !operation.producerDone || operation.activeCalls != 0 || operation.openFrames != 0 {
		operation.mu.Unlock()
		panic("native statement undo requires a drained producer")
	}
	statement.running = false
	invocation := operation.invocation
	operation.mu.Unlock()
	if statement.abort {
		operation.rollbackDrainedStatement(invocation)
	} else if statement.ready && statement.failure != nil {
		invocation.restoreMutationSavepoint(statement.savepoint)
	}
	// Do not release exclusions on a failed restore, or label it restored.
	for _, lease := range statement.tables {
		_ = lease.Close()
	}
	operation.mu.Lock()
	defer operation.mu.Unlock()
	state := operation.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.checkedMutation != operation {
		panic("native statement undo lost its transaction owner")
	}
	if !statement.abort || operation.abortContinuation == nil {
		state.checkedMutation = nil
	}
	statement.finished = true
	statement.tables = nil
	statement.savepoint = Savepoint{}
	statement.database = nil
	statement.schemaLease = nil
	if statement.abort {
		return &nativeTransactionAbortTransfer{transactionID: state.ID, continuationFailure: statement.abortPreparationFailure}
	}
	if statement.ready && statement.failure != nil {
		return &nativeStatementRestoredError{cause: statement.failure, transactionID: statement.transactionID,
			statementGeneration: statement.statementGeneration}
	}
	return statement.failure
}

// This typed fact means the original statement failed AND its whole undo
// succeeded. Only an explicit-at-entry wrapper may preserve earlier Tx work.
// It never turns a failed rollback, busy decision or arbitrary error into success.
type nativeStatementRestoredError struct {
	cause               any
	transactionID       uint64
	statementGeneration uint64
}

// An undo completion is authoritative only for the exact native transaction
// and execution scope that owned it. A private or nested source statement
// cannot attest that its caller's whole statement was restored.
func (failure *nativeStatementRestoredError) restoredBy(transactionID, generation uint64) bool {
	return generation != 0 && failure.transactionID == transactionID && failure.statementGeneration == generation
}

func (failure *nativeStatementRestoredError) Error() string { return fmt.Sprint(failure.cause) }

// OriginalFailure is consumed only at the language handler edge. Native
// transaction owners retain this restored marker while deciding rollback.
func (failure *nativeStatementRestoredError) OriginalFailure() any { return failure.cause }
func (failure *nativeStatementRestoredError) Unwrap() error {
	cause, _ := failure.cause.(error)
	return cause
}

// Public/native savepoints seal producer admission for their entire operation.
// Strict triggers inside a checked statement use its ONE outer undo boundary;
// arbitrary public savepoint rewinds cannot borrow that internal permission.
func (tx *TxContext) admitMutationSavepoint() func() {
	if err := tx.requireCommittable(); err != nil {
		panic(err)
	}
	state := tx.transactionState
	state.mu.Lock()
	// Legacy parallel trigger savepoints still serialize at lockDecision. All
	// of them seal NEW producer entry until the last exits; a second savepoint
	// is not itself a new producer. Terminal decisions remain excluded.
	if state.mutationOperations != 0 || state.mutationDecisionAttempts != 0 || state.mutationAdmissionClosed && state.mutationSavepoints == 0 {
		state.mu.Unlock()
		panic(newNativeMutationBusyError(state, "savepoint"))
	}
	state.mutationAdmissionClosed = true
	state.mutationSavepoints++
	state.mu.Unlock()
	return func() {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.mutationSavepoints--
		if state.mutationSavepoints == 0 && state.mutationDecisionAttempts == 0 && state.State == TxActive && !state.decisionStarted {
			state.mutationAdmissionClosed = false
		}
	}
}

func (tx *TxContext) hasStatementUndo() bool {
	if tx == nil || tx.mutationOperation == nil {
		return false
	}
	operation := tx.mutationOperation
	operation.mu.Lock()
	if outer := operation.undoOwner; outer != nil {
		operation.mu.Unlock()
		operation = outer
		operation.mu.Lock()
	}
	defer operation.mu.Unlock()
	return operation.statement != nil && operation.statement.running && !operation.statement.finished
}
