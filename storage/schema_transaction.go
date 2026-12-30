/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "fmt"
import "maps"
import "sort"
import "sync"
import "context"
import "sync/atomic"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// Definition admission stops new transactions before a writer waits. Existing
// physical maintenance may still nest a read capability while finishing its
// checkpoint; unlike sync.RWMutex, a queued writer must not block that nesting.
// This lock is used only at transaction/maintenance boundaries, never per row.
type definitionMutex struct {
	mu              sync.Mutex
	readers         int
	writer          bool
	versionedWriter bool
	statementWriter bool
	catalogReaders  int
	changed         chan struct{}
}

func (m *definitionMutex) waitLocked() <-chan struct{} {
	if m.changed == nil {
		m.changed = make(chan struct{})
	}
	return m.changed
}

func (m *definitionMutex) notifyLocked() {
	if m.changed != nil {
		close(m.changed)
		m.changed = nil
	}
}

func (m *definitionMutex) RLock() {
	_ = m.RLockContext(context.Background())
}

// Only setup waits here; cancelled readers must leave the writer's ownership
// and reader count unchanged, without requiring that writer to finish first.
func (m *definitionMutex) RLockContext(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.writer {
		wait := m.waitLocked()
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			m.mu.Lock()
			return ctx.Err()
		}
		m.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.readers++
	return nil
}

func (m *definitionMutex) TryRLock() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writer {
		return false
	}
	m.readers++
	return true
}

func (m *definitionMutex) RUnlock() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.readers == 0 {
		panic("definition read released without ownership")
	}
	m.readers--
	if m.readers == 0 {
		m.notifyLocked()
	}
}

func (m *definitionMutex) TryLock() bool {
	return m.tryWrite(false, false)
}

func (m *definitionMutex) tryWrite(versioned, statement bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.writer || m.readers != 0 || (!versioned && m.catalogReaders != 0) {
		return false
	}
	m.writer = true
	m.versionedWriter = versioned
	m.statementWriter = statement
	return true
}

func (m *definitionMutex) LockContext(ctx context.Context) error {
	return m.writeContext(ctx, false, false)
}

func (m *definitionMutex) writeContext(ctx context.Context, versioned, statement bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.writer || m.readers != 0 || (!versioned && m.catalogReaders != 0) {
		wait := m.waitLocked()
		m.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			m.mu.Lock()
			return ctx.Err()
		}
		m.mu.Lock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.writer = true
	m.versionedWriter = versioned
	m.statementWriter = statement
	return nil
}

func (m *definitionMutex) Unlock() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.writer {
		panic("definition write released without ownership")
	}
	m.writer = false
	m.versionedWriter = false
	m.statementWriter = false
	m.notifyLocked()
}

// Only ACID catalog rows have private versions. Keep cursor-stability
// writers and physical maintenance out for the whole reader lifetime,
// including writers that arrive after a scan has selected its partition.
// A fresh statement can finish independently of another fresh statement.
// Never wait for explicit transactions, maintenance or mixed row/schema work.
// The caller holds tx.schemas.mu, so repeat the admission check on each wake.
func (m *definitionMutex) acquireCatalogRead(tx *TxContext, db *database) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for m.writer && !m.versionedWriter {
		if !m.statementWriter || !tx.schemaWriteWaitableLocked(db, tx.schemas.leases.Load()) {
			panic("catalog read conflicts with an unversioned schema writer; retry transaction")
		}
		wait := m.waitLocked()
		m.mu.Unlock()
		ctx := scanQueryContext(tx, context.Background())
		select {
		case <-wait:
		case <-ctx.Done():
		}
		m.mu.Lock()
		if err := ctx.Err(); err != nil {
			panic(err)
		}
	}
	m.catalogReaders++
}

func (m *definitionMutex) releaseCatalogRead() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.catalogReaders == 0 {
		panic("catalog read released without ownership")
	}
	m.catalogReaders--
	if m.catalogReaders == 0 {
		m.notifyLocked()
	}
}

// Definition leases belong to the actual transaction, rather than a parser or
// reusable executor. Getters still read immutable metadata without locks; one
// lease protects the definitions used by a complete transaction.
type schemaLease struct {
	// Serialize private header use with a delegated amendment's statement undo.
	// Never held across network delivery or a reduction callback.
	delegated sync.Mutex
	lends     map[clusterObjectPeer]int
	// First predecessors borrowed from recordProcedure's journal. After a
	// rewind to before the first edit the restored slot itself owns the value.
	// Name reservations survive a savepoint, never the writer lease.
	procedureBefore map[string]*ProcedureDescription // db.schemalock
	procedureBytes  atomic.Uint64
	db              *database
	write           bool
	access          atomic.Pointer[WriteAccess]
	dirty           bool
	previousPending bool
	reader          atomic.Pointer[mosi.ReadLease]
	readLocked      atomic.Bool
	catalogRead     bool // transactionSchemas.mu
	description     atomic.Pointer[schemaDescriptionLease]
}

type transactionSchemas struct {
	mu                    sync.Mutex
	leases                atomic.Pointer[map[*database]*schemaLease]
	undo                  []schemaProjection
	creationSource        atomic.Pointer[schemaCreationSource] // derived pointer to the SAME surviving creation journal object
	maintenance           map[*table]bool
	compatibleHeaders     []*tableWriteLease // release ordering only, never native row authority
	nativeInputs          atomic.Pointer[map[*table]*tableWriteLease]
	allocators            atomic.Pointer[map[*table]*catalogAllocatorReset]
	checkStates           map[*table]map[*checkDeclaration]schemaCheckState
	memoryMu              sync.Mutex
	memoryBytes           map[*database]uint
	memoryLeaseHigh       int
	memoryMaintenanceHigh int
	memoryCheckHigh       int
	memoryInputHigh       int
	memoryAllocatorHigh   int
}

// Nil at a native DDL boundary denotes its own autocommit operation. An
// explicit context always retains the caller's original transaction.
func schemaAutocommit(body func(*TxContext)) {
	tx := NewTxContext(TxACID)
	tx.autoCommit = true
	defer func() {
		if tx.State == TxActive && !tx.decisionStarted {
			tx.Rollback()
		}
	}()
	body(tx)
	if err := tx.Commit(); err != nil {
		panic(err)
	}
}

// A ready lease is the actual original transaction's retained definition and
// native database/MOSI authority. A placeholder, imported worker or equal name
// grants nothing. This is setup-only and never a row-reader callback.
func (tx *TxContext) readySchemaLease(db *database) *schemaLease {
	if tx == nil || tx.transactionState == nil || db == nil || tx.remoteObject != nil ||
		tx.remoteInvocation || tx.coordinator != nil || GetDatabase(db.Name) != db {
		return nil
	}
	lease := tx.schemaLease(db)
	if lease == nil || lease.db != db || !lease.write || lease.access.Load() == nil {
		return nil
	}
	return lease
}

// Reset admission captures the actual running schema statement BEFORE the
// resource/state locks. Never acquire operation.mu beneath scope.mu/state.mu.
// Its caller retains borrowMutation across the whole reset constructor.
func (tx *TxContext) schemaResetStatement(endpoints []*table) *nativeMutationOperation {
	if len(endpoints) != 1 || endpoints[0] == nil || tx == nil || tx.mutationOperation == nil ||
		tx.readySchemaLease(endpoints[0].schema) == nil {
		return nil
	}
	operation := tx.mutationOperation
	operation.mu.Lock()
	defer operation.mu.Unlock()
	statement := operation.statement
	if operation.invocation != tx || operation.state != tx.transactionState || operation.undoOwner != nil ||
		operation.closed || operation.producerDone || statement == nil || !statement.running || statement.finished ||
		statement.schemaLease == nil || tx.readySchemaLease(statement.database) != statement.schemaLease {
		return nil
	}
	return operation
}

// Every endpoint is acquired before the ONE savepoint. Nested schema helpers
// and existing initialized-column producers retain their actual checked owner.
// The closure must finish every constructor before runProducer drains/undoes.
func withSchemaStatement[T any](tx *TxContext, databases []*database, effect schemaMutationEffect, body func(*TxContext) T) T {
	if effect != schemaMutationDefinitions && effect != schemaMutationScalarAppend && effect != schemaMutationTriggerDefinitions && effect != schemaMutationSystemPrograms && effect != schemaMutationCompatibleHeader && effect != schemaMutationClear {
		panic("unsupported native schema statement effect")
	}
	// User headers and native system programs register the SAME producer
	// before a definition-writer wait; unrelated declarations keep their order.
	earlyProducer := (effect == schemaMutationTriggerDefinitions || effect == schemaMutationSystemPrograms) && !tx.hasStatementUndo()
	var lease *schemaLease
	if !earlyProducer {
		for _, db := range databases {
			tx.writeSchema(db)
		}
		if tx.hasStatementUndo() {
			return body(tx)
		}
	}
	if len(databases) == 0 {
		panic("schema statement requires a database")
	}
	if !earlyProducer {
		lease = tx.readySchemaLease(databases[0])
		if lease == nil {
			panic("schema statement requires its original ready writer")
		}
	}
	operation, err := newNativeMutationBinding(tx, tx.Session)
	if err != nil {
		panic(err)
	}
	var result T
	operation.runProducer(func(binding *TxContext) scm.Scmer {
		if earlyProducer {
			for _, db := range databases {
				binding.writeSchema(db)
			}
			lease = binding.readySchemaLease(databases[0])
			if lease == nil {
				panic("schema statement requires its original ready writer")
			}
		}
		operation.beginSchemaStatement(lease.db, lease)
		operation.prepareSchemaStatement(lease)
		result = body(binding)
		return scm.NewNil()
	})
	return result
}

// Native declaration operators share one ownership/undo boundary. Calls from
// a frontend retain its context; context-free administration gets autocommit.
type schemaMutationEffect uint8

const (
	schemaMutationDefinitions schemaMutationEffect = iota
	schemaMutationScalarAppend
	schemaMutationTriggerDefinitions
	schemaMutationSystemPrograms
	schemaMutationCompatibleHeader
	schemaMutationClear
)

func schemaMutation[T any](tx *TxContext, tables []*table, effect schemaMutationEffect, body func(*TxContext) T) T {
	if effect != schemaMutationDefinitions && effect != schemaMutationScalarAppend && effect != schemaMutationTriggerDefinitions && effect != schemaMutationSystemPrograms && effect != schemaMutationCompatibleHeader && effect != schemaMutationClear {
		panic("unsupported native schema mutation effect")
	}
	if tx == nil {
		for _, t := range tables {
			if t != nil && !t.RuntimeOnly {
				var result T
				schemaAutocommit(func(current *TxContext) { result = schemaMutation(current, tables, effect, body) })
				return result
			}
		}
	}
	// The table exclusion is acquired before any definition-writer wait.
	// It grants no native schema/data permission and is not an ADD profile.
	if tx != nil && effect == schemaMutationTriggerDefinitions {
		finish := tx.beginTriggerDeclarationPublication(tables)
		defer finish()
	}
	ordinary := false
	for _, t := range tables {
		ordinary = ordinary || t != nil && !t.RuntimeOnly
	}
	if tx != nil && ordinary && !tx.hasStatementUndo() {
		databases := make([]*database, 0, len(tables))
		seen := make(map[*database]bool)
		for _, t := range tables {
			if t != nil && !t.RuntimeOnly && !seen[t.schema] {
				seen[t.schema] = true
				databases = append(databases, t.schema)
			}
		}
		// Use the established schema lock order, never endpoint argument order.
		sort.Slice(databases, func(i, j int) bool { return definitionPrecedes(databases[i], databases[j]) })
		return withSchemaStatement(tx, databases, effect, func(binding *TxContext) T { return schemaMutation(binding, tables, effect, body) })
	}
	if tx != nil && ordinary {
		defer tx.refreshSchemaMemory()
		// Reuse the native producer/decision admission, not another schema
		// authority. This prevents same-owner COMMIT/checked row producers
		// overtaking a declaration while preserving typed native inputs.
		finish := tx.beginCatalogConstruction(catalogValidationConstruction, nil, tables...)
		defer finish()
	}
	if tx != nil {
		seen := make(map[*table]bool)
		for _, t := range tables {
			if t != nil && !t.RuntimeOnly && !seen[t] {
				seen[t] = true
				projection := tx.recordSchema(t, false, nil)
				if effect == schemaMutationClear {
					tx.schemas.mu.Lock()
					tx.schemas.undo[projection].rowsCleared = true
					tx.schemas.mu.Unlock()
				}
				if effect == schemaMutationCompatibleHeader {
					// This effect changes only immutable headers. Already-admitted raw
					// INSERTs own their packed/delta mappings, even if ALTER rolls back.
					tx.schemas.mu.Lock()
					tx.schemas.undo[projection].shards = nil
					tx.schemas.mu.Unlock()
				}
				if effect == schemaMutationScalarAppend {
					tx.claimSchemaHeaderInput(t, tableScalarAppendAdmission)
				} else if effect == schemaMutationCompatibleHeader {
					input := tx.claimSchemaHeaderInput(t, tableCompatibleHeaderAdmission)
					tx.schemas.mu.Lock()
					tx.schemas.compatibleHeaders = append(tx.schemas.compatibleHeaders, input)
					tx.schemas.mu.Unlock()
				} else {
					tx.claimSchemaNativeInput(t)
				}
			}
		}
	}
	if tx != nil && effect == schemaMutationSystemPrograms {
		for _, endpoint := range tables {
			if endpoint != nil && !endpoint.RuntimeOnly {
				tx.requireSchemaSystemProgramMutation(endpoint)
			}
		}
	}
	return body(tx)
}

// This setup-only purpose selects the SAME existing native schema lease.
// It is not a public/native data capability. NativeHeaders additionally needs
// the actual counted original trigger metadata lease at the call boundary.
type schemaReadPurpose uint8

const (
	schemaReadDefinitions schemaReadPurpose = iota
	schemaReadNativeHeaders
	schemaReadDescriptions
)

func validateSchemaReadPurpose(tx *TxContext, db *database, purpose schemaReadPurpose, headerLease *triggerDeclarationLease, descriptionLease *schemaDescriptionLease) {
	switch purpose {
	case schemaReadDefinitions:
		if headerLease != nil || descriptionLease != nil {
			panic("definition read cannot borrow a weak schema receipt")
		}
	case schemaReadNativeHeaders:
		if headerLease == nil || descriptionLease != nil {
			panic("native header read requires only its actual counted lease")
		}
		headerLease.requireSchemaRead(tx, db)
	case schemaReadDescriptions:
		if descriptionLease == nil || headerLease != nil {
			panic("schema description requires only its actual namespace receipt")
		}
		descriptionLease.requireSchemaRead(tx, db)
	default:
		panic("unsupported native schema read purpose")
	}
}

func (tx *TxContext) readSchema(db *database, purpose schemaReadPurpose, headerLease *triggerDeclarationLease, descriptionLease *schemaDescriptionLease) {
	validateSchemaReadPurpose(tx, db, purpose, headerLease, descriptionLease)
	admitted := false
	defer func() {
		if admitted {
			validateSchemaReadPurpose(tx, db, purpose, headerLease, descriptionLease)
		}
	}()
	if tx == nil || tx.State != TxActive || db == nil || db == systemSchemaDB {
		return
	}
	// Serializable header consumers retain existing full definition exclusion;
	// this purpose creates no replacement serializable metadata witness.
	needsDefinitions := purpose == schemaReadDefinitions
	if purpose == schemaReadNativeHeaders || purpose == schemaReadDescriptions {
		switch tx.Mode {
		case TxCursorStability, TxACID:
		default:
			panic("unsupported native header read isolation")
		}
		if tx.serializable.Load() != nil {
			needsDefinitions = true
		}
	}
	if purpose == schemaReadNativeHeaders || purpose == schemaReadDescriptions {
		if err := scanQueryContext(tx, context.Background()).Err(); err != nil {
			panic(err)
		}
	}
	scope := &tx.schemas
	if leases := scope.leases.Load(); leases != nil {
		if lease := (*leases)[db]; lease != nil &&
			(lease.write || !needsDefinitions || lease.readLocked.Load()) {
			tx.refreshSchemaAuthority(lease)
			admitted = true
			return
		}
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	previous := scope.leases.Load()
	var lease *schemaLease
	if previous != nil {
		lease = (*previous)[db]
	}
	if lease != nil && (lease.write || !needsDefinitions || lease.readLocked.Load()) {
		admitted = true
		return
	}
	writer := false
	if previous != nil {
		for _, held := range *previous {
			writer = writer || held.write
		}
	}
	// An earlier metadata lease retains its actual namespace authority while a
	// different writer may own definitions. Do not wait for its definition mutex
	// during upgrade: use the same checked retry contract as mixed writers.
	checkedDefinition := writer || lease != nil
	upgradingMetadata := lease != nil && !lease.write && !lease.readLocked.Load()
	if upgradingMetadata && GetDatabase(db.Name) != db {
		panic("native schema read belongs to a replaced database")
	}
	var reader *mosi.ReadLease
	if lease != nil {
		reader = lease.reader.Load()
	}
	definitionLocked := false
	for {
		if r := activeReplication(db); writer && r != nil && validReplicaDatabase(db.Name) && !r.resourceCell(mosiResource{Database: db.Name}).ownstate.ReadReady() {
			panic("schema access conflicts with another schema transaction; retry transaction")
		}
		db.readAuthority(tx)
		if needsDefinitions {
			if checkedDefinition {
				if !db.definitionMu.TryRLock() {
					panic("schema access conflicts with another schema transaction; retry transaction")
				}
			} else {
				if err := db.definitionMu.RLockContext(scanQueryContext(tx, context.Background())); err != nil {
					panic(err)
				}
			}
			definitionLocked = true
		}
		if r := activeReplication(db); reader == nil && tx.coordinator == nil && r != nil && validReplicaDatabase(db.Name) {
			var wait <-chan struct{}
			reader, wait = r.resourceCell(mosiResource{Database: db.Name}).ownstate.TryRetainRead()
			if reader == nil {
				if definitionLocked {
					db.definitionMu.RUnlock()
					definitionLocked = false
				}
				if checkedDefinition {
					panic("schema access conflicts with a pending handover; retry transaction")
				}
				if wait != nil {
					ctx := scanQueryContext(tx, context.Background())
					select {
					case <-wait:
					case <-ctx.Done():
						panic(ctx.Err())
					}
				}
				continue
			}
		}
		if upgradingMetadata && GetDatabase(db.Name) != db {
			if definitionLocked {
				db.definitionMu.RUnlock()
			}
			// A newly acquired MOSI read is not yet attached to the real lease.
			if lease.reader.Load() != reader {
				reader.Release()
			}
			panic("native schema read belongs to a replaced database")
		}
		break
	}
	if lease != nil {
		// Keep the actual lease object: an upgrade must not strand a concurrent
		// same-T authority refresh on a replaced, unowned reader container.
		lease.reader.Store(reader)
		lease.readLocked.Store(definitionLocked)
		// Once the stronger admission is held it also excludes every
		// unversioned writer, including during a later same-owner upgrade.
		if definitionLocked && lease.catalogRead {
			db.definitionMu.releaseCatalogRead()
			lease.catalogRead = false
		}
		admitted = true
		return
	}
	next := make(map[*database]*schemaLease)
	if previous != nil {
		maps.Copy(next, *previous)
	}
	lease = &schemaLease{db: db}
	lease.reader.Store(reader)
	lease.readLocked.Store(definitionLocked)
	next[db] = lease
	scope.leases.Store(&next)
	admitted = true
}

// A parked transaction retains its local definition, not MOSI authority over
// physical topology. Renew the shared authority for each executing statement
// and for the decision. Changed incoming definitions must exclude that local
// projection before publication; an incompatible parked transaction aborts.
func (tx *TxContext) refreshSchemaAuthority(lease *schemaLease) {
	if lease.write || tx.coordinator != nil || lease.reader.Load() != nil {
		return
	}
	r := activeReplication(lease.db)
	if r == nil || !validReplicaDatabase(lease.db.Name) {
		return
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	if lease.reader.Load() != nil {
		return
	}
	for {
		lease.db.readAuthority(tx)
		reader, wait := r.resourceCell(mosiResource{Database: lease.db.Name}).ownstate.TryRetainRead()
		if reader != nil {
			lease.reader.Store(reader)
			return
		}
		if wait != nil {
			ctx := scanQueryContext(tx, context.Background())
			select {
			case <-wait:
			case <-ctx.Done():
				panic(ctx.Err())
			}
		}
	}
}

func (tx *TxContext) releaseStatementSchemaAuthority() {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	if leases := tx.schemas.leases.Load(); leases != nil {
		for _, lease := range *leases {
			if !lease.write {
				lease.reader.Swap(nil).Release()
			}
		}
	}
}

func (tx *TxContext) refreshSchemaAuthorities() {
	if leases := tx.schemas.leases.Load(); leases != nil {
		for _, lease := range *leases {
			tx.refreshSchemaAuthority(lease)
		}
	}
}

func (tx *TxContext) schemaLease(db *database) *schemaLease {
	if tx != nil && tx.transactionState != nil {
		if leases := tx.schemas.leases.Load(); leases != nil {
			return (*leases)[db]
		}
	}
	return nil
}

func (tx *TxContext) hasSchemaWriter(db *database) bool {
	lease := tx.schemaLease(db)
	return lease != nil && lease.write
}

// Remote workers retain definitions only until their invocation has joined.
// The original coordinator owns the transaction's cluster-wide read proof.
func (tx *TxContext) releaseRemoteSchemaReads() {
	if tx.coordinator == nil {
		return
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	tx.mu.Lock()
	idle := tx.remoteActive == 0
	tx.mu.Unlock()
	if !idle {
		return
	}
	if leases := tx.schemas.leases.Swap(nil); leases != nil {
		for _, lease := range *leases {
			if lease.readLocked.Swap(false) {
				lease.db.definitionMu.RUnlock()
			}
			if lease.catalogRead {
				lease.db.definitionMu.releaseCatalogRead()
			}
			lease.reader.Swap(nil).Release()
		}
	}
}

// The SQL frontend can assign its own object IDs to this stable incarnation.
// Renames and shard rebuilds retain it; replacement tables receive a new one.
// Legacy definitions without an identity explicitly report absence.
func (t *table) NativeIdentity(tx *TxContext, purpose schemaReadPurpose, headerLease *triggerDeclarationLease) scm.Scmer {
	var db *database
	if t != nil {
		db = t.schema
	}
	if purpose == schemaReadNativeHeaders && (t == nil || headerLease == nil || headerLease.table != t) {
		panic("native header identity requires its actual endpoint receipt")
	}
	if purpose != schemaReadDefinitions && purpose != schemaReadNativeHeaders {
		panic("unsupported native schema read purpose")
	}
	if purpose == schemaReadDefinitions && headerLease != nil {
		panic("definition read cannot borrow a header receipt")
	}
	if db == nil {
		return scm.NewNil()
	}
	if db.sharedRuntimeCache(scm.NewString(t.Name), tx) != t {
		// Refuse already invalid handles before waiting for their definition.
		// This grants no read authority; reattest after the admitted read.
		t.requireVisibleNativeIdentity(tx)
		validateSchemaReadPurpose(tx, db, purpose, headerLease, nil)
		tx.readSchema(db, purpose, headerLease, nil)
	} else {
		validateSchemaReadPurpose(tx, db, purpose, headerLease, nil)
	}
	t.requireVisibleNativeIdentity(tx)
	if t.RuntimeIdentity == "" {
		return scm.NewNil()
	}
	if id, err := uuid.Parse(t.RuntimeIdentity); err != nil || id == uuid.Nil {
		panic("native relation identity is invalid")
	}
	return scm.NewString(t.RuntimeIdentity)
}

func (t *table) requireVisibleNativeIdentity(tx *TxContext) {
	db := t.schema
	if db != systemSchemaDB && databases.Get(db.Name) != db {
		panic("native relation identity belongs to a replaced database")
	}
	if t.retired.Load() || db.tables.Get(t.Name) != t {
		panic("native relation identity does not belong to the current definition")
	}
	if !t.visibleIn(tx, db.catalogView().version) {
		panic("native relation identity is not visible in the current transaction")
	}
}

// Fresh declarations may wait while retaining earlier read-only definition
// dependencies. All waiting upgrades follow this order; an inverted dependency
// or an earlier writer must fail rather than create a cross-database cycle.
// The frontend catalog's fixed definitions precede every tenant definition.
func definitionPrecedes(left, right *database) bool {
	if left.Name == "system" || right.Name == "system" {
		return left.Name == "system" && right.Name != "system"
	}
	return left.Name < right.Name
}

func (tx *TxContext) writeSchema(db *database) {
	if tx.State != TxActive || tx.decisionStarted {
		panic("schema mutation requires an active original transaction")
	}
	if tx.coordinator != nil {
		panic("logical schema changes must execute on the original transaction coordinator")
	}
	// Selected adapter absence is a real pre-stage fact too. Refuse a changed
	// mode BEFORE readSchema can acquire new rights beneath reserved headers.
	if tx.schemaMutationMOSI(db) != nil {
		tx.requireSchemaMutationMOSIAdapter(db, effectiveSchemaReplication(db))
	}
	// Keep an existing lease's OLD readSchema -> relinquish route. A missing
	// target lease must acquire native M before any new definition read; the
	// retainer samples again under schemas.mu so a concurrent same-original
	// real read is not released and then needlessly reacquired in this gap.
	if tx.schemaLease(db) == nil {
		if !tx.retainSchemaMutationMOSI(db) {
			tx.readSchema(db, schemaReadDefinitions, nil, nil)
		}
	} else {
		tx.readSchema(db, schemaReadDefinitions, nil, nil)
		tx.retainSchemaMutationMOSI(db)
	}
	// An uncertain earlier decision must be recovered before a new writer
	// captures any publication or undo state. The original checkpoint and
	// table-input fences remain responsible for their later boundaries.
	if db.schemaRecoveryRequired.Load() {
		panic("schema checkpoint requires recovery of the uncertain original transaction")
	}
	scope := &tx.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	previous := scope.leases.Load()
	var lease *schemaLease
	if previous != nil {
		lease = (*previous)[db]
	}
	if lease != nil && lease.write {
		return
	}
	waitable := tx.relinquishSchemaReadForWriteLocked(db, lease, previous)
	// Do not wait for another transaction while retaining row/UNIQUE rights.
	// A conflicting reader makes this schema change retryable as a whole.
	if waitable {
		db.definitionAdmission.Lock()
	} else if !db.definitionAdmission.TryLock() {
		panic("schema change conflicts with pending definition admission; retry transaction")
	}
	if lease != nil && lease.readLocked.Load() {
		db.definitionMu.RUnlock()
		lease.readLocked.Store(false)
	}
	next := make(map[*database]*schemaLease)
	if previous != nil {
		maps.Copy(next, *previous)
	}
	// Keep a retained shared proof until admission succeeds or rollback ends.
	// Another DDL must not validate this transaction's uncommitted CS values.
	versioned := tx.Mode == TxACID && tx.hasLocalCatalog(db)
	acquired := db.definitionMu.tryWrite(versioned, waitable)
	var waitError error
	// A fresh autocommit declaration holds no data/generation rights which
	// another reader or maintenance operation might need before it can finish.
	// Wait there; a mixed script or explicit transaction must instead retry.
	if !acquired && waitable {
		waitError = db.definitionMu.writeContext(scanQueryContext(tx, context.Background()), versioned, waitable)
		acquired = waitError == nil
	}
	if !acquired {
		if lease != nil && !lease.readLocked.Load() {
			db.definitionMu.RLock()
			lease.readLocked.Store(true)
		}
		db.definitionAdmission.Unlock()
		if waitError != nil {
			panic(waitError)
		}
		panic("schema change conflicts with another transaction; retry transaction")
	}
	db.definitionAdmission.Unlock()
	next = maps.Clone(next)
	write := &schemaLease{db: db, write: true, previousPending: db.schemaExportPending.Load()}
	if lease != nil {
		write.reader.Store(lease.reader.Swap(nil))
		write.description.Store(lease.description.Load())
		write.catalogRead = lease.catalogRead
	}
	next[db] = write
	scope.leases.Store(&next)
	// Waiting for the definition writer may have joined an uncertain decision.
	// The installed original lease owns cleanup on this refusal, as it does
	// for a failing GetWrite below; no journal has been captured yet.
	if db.schemaRecoveryRequired.Load() {
		panic("schema checkpoint requires recovery of the uncertain original transaction")
	}
	access := db.GetWrite(tx)
	write.access.Store(&access)
	write.reader.Swap(nil).Release()
	if !db.catalog.rootReady.Load() {
		// Migrate only accepted definitions before staging any DDL. Earlier
		// data work keeps its original transaction, snapshot and journals.
		db.schemalock.Lock()
		db.commitSchemaLocked(tx, true, true, db.schemalock.Unlock)
	}
}

// A physical plan compiled against private declarations belongs to the same
// existing native transaction cache, including autocommit multi-command work.
func (tx *TxContext) ownsSchemaDefinitions() bool {
	if tx == nil {
		return false
	}
	if leases := tx.schemas.leases.Load(); leases != nil {
		for _, lease := range *leases {
			if lease.write {
				return true
			}
		}
	}
	return false
}

func (tx *TxContext) schemaBoundary() int {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	return len(tx.schemas.undo)
}

func (tx *TxContext) markSchemaDirty(db *database) {
	tx.schemas.mu.Lock()
	lease := (*tx.schemas.leases.Load())[db]
	if lease == nil || !lease.write {
		tx.schemas.mu.Unlock()
		panic("schema mutation requires the original transaction's definition lease")
	}
	lease.dirty = true
	tx.schemas.undo = append(tx.schemas.undo, schemaProjection{
		database: db, revisionOnly: true, revision: db.catalog.revision.Load(),
	})
	revision := uuid.NewString()
	db.catalog.revision.Store(&revision)
	db.schemaExportPending.Store(true)
	tx.schemas.mu.Unlock()
}

// Frontends may own declarations stored in ordinary relations, such as SQL
// views. Their explicit publication epoch joins those row changes in this same
// transaction. Native catalog edits derive their epoch from the actual rows.
func (tx *TxContext) markExternalSchemaDirty(db *database) {
	tx.markSchemaDirty(db)
	var rows catalogRows
	_, rows[catalogDatabases] = catalogShardRecords(tx, db.catalog.live[catalogDatabases], catalogRelationColumns(catalogDatabases), nil)
	if len(rows[catalogDatabases]) != 1 {
		panic("schema revision requires one admitted database declaration")
	}
	rows[catalogDatabases][0][1] = scm.NewString(*db.catalog.revision.Load())
	db.editCatalogLocked(tx, &rows, 1<<catalogDatabases, nil, catalogReplace)
}

// changedOnly retains the checkpoint/export selection. Known descriptive
// completion also owns unchanged original write journals, including real DDL
// no-ops captured before the table-local existence check.
func (tx *TxContext) schemaWriters(changedOnly bool) []*database {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	var result []*database
	if leases := tx.schemas.leases.Load(); leases != nil {
		for db, lease := range *leases {
			if lease.write && (!changedOnly || lease.dirty) {
				result = append(result, db)
			}
		}
	}
	return result
}

func (tx *TxContext) prepareSchemaCommit(finalization *nativeFinalization) {
	finalization.require(tx.transactionState)
	tx.requireSchemaChecksReady()
	tx.prepareSchemaEngineChanges(finalization)
	tables := make(map[*database][]*table)
	seen := make(map[*table]bool)
	add := func(t *table) {
		if t != nil && !t.RuntimeOnly && !seen[t] {
			seen[t] = true
			tables[t.schema] = append(tables[t.schema], t)
		}
	}
	tx.schemas.mu.Lock()
	for _, before := range tx.schemas.undo {
		add(before.table)
	}
	tx.schemas.mu.Unlock()
	tx.mu.Lock()
	for shard := range tx.shardTransactions() {
		add(shard.t)
	}
	tx.mu.Unlock()
	for _, db := range tx.schemaWriters(true) {
		if len(tables[db]) == 0 {
			continue
		}
		func() {
			db.schemalock.Lock()
			defer db.schemalock.Unlock()
			db.checkpointCatalogLocked(tx, tables[db]...)
		}()
	}
}

func (tx *TxContext) exportCommittedSchemas() error {
	// A clear skips row programs. Revoke any membership rebuilt against
	// the old rows before releasing the schema writer. Rewound clears
	// have already disappeared from this transaction's projection list.
	for _, before := range tx.schemas.undo {
		if before.rowsCleared {
			invalidateDependentCaches(before.table, true)
		}
	}
	if selected := tx.schemas.allocators.Load(); selected != nil {
		for t, branch := range *selected {
			if !t.retired.Load() {
				branch.publishSchemaAllocator()
			}
		}
	}
	tx.refreshSchemaMemory()
	for _, db := range tx.schemaWriters(true) {
		if err := persistenceCall(func() {
			db.schemalock.Lock()
			db.commitSchemaLocked(tx, true, false, db.schemalock.Unlock)
		}); err != nil {
			return markCommitOutcomeUnknown(err)
		}
	}
	return nil
}

// Release accepted native capabilities before running fresh-operation lifecycle
// bodies. The existing schema journal/memory charge remains owned until those
// bodies and the native resource finalizer have drained.
func (tx *TxContext) releaseSchemaAuthority() {
	scope := &tx.schemas
	scope.memoryMu.Lock()
	defer scope.memoryMu.Unlock()
	scope.mu.Lock()
	defer scope.mu.Unlock()
	// A successor can enter as soon as definitionMu is released. Retire the
	// predecessor header under that same writer after publication or undo.
	// Resource cleanup still owns pending decisions and Close is idempotent.
	if !tx.decisionPending() {
		// Once the definition writer unlocks, a new reader can resolve the
		// committed name. Clear its private CREATE marker under that writer,
		// before resource closers or lifecycle callbacks can observe the slot.
		if tx.State == TxCommitted && scope.creationSource.Load() != nil {
			for _, change := range scope.undo {
				if change.created && change.table != nil {
					change.table.creator.CompareAndSwap(tx.transactionState, nil)
				}
			}
		}
		for _, input := range scope.compatibleHeaders {
			input.Close()
		}
	}
	scope.compatibleHeaders = nil
	// Definition admission precedes table maintenance acquisition. Release in
	// reverse order: the next admitted DDL must not see our maintenance lock.
	for t := range scope.maintenance {
		t.maintenanceMu.Unlock()
	}
	scope.maintenance = nil
	if leases := scope.leases.Swap(nil); leases != nil {
		for _, lease := range *leases {
			if lease.write && tx.State == TxAborted {
				lease.db.schemaExportPending.Store(lease.previousPending)
			}
			if access := lease.access.Swap(nil); access != nil {
				access.Release()
			}
			if lease.write {
				// Aborts restored the working slots before releasing this writer.
				lease.db.procedureWriter.CompareAndSwap(lease, nil)
				lease.db.definitionMu.Unlock()
			} else if lease.readLocked.Swap(false) {
				lease.db.definitionMu.RUnlock()
			}
			if lease.catalogRead {
				lease.db.definitionMu.releaseCatalogRead()
			}
			lease.reader.Swap(nil).Release()
		}
	}

}

func (tx *TxContext) releaseSchemas() {
	tx.releaseSchemaAuthority()
	scope := &tx.schemas
	scope.memoryMu.Lock()
	defer scope.memoryMu.Unlock()
	scope.mu.Lock()
	defer scope.mu.Unlock()
	for _, before := range scope.undo {
		if p := before.descriptionPublication; p != nil {
			p.owner.CompareAndSwap(tx.transactionState, nil)
		}
		if before.procedure != nil {
			before.procedure.releaseSourceMemory(before.database)
		}
		if before.table != nil && !before.created {
			releaseSchemaTriggerDefinitions(before.table.schema, before.triggers)
		}
		if before.created && before.table != nil {
			before.table.creator.CompareAndSwap(tx.transactionState, nil)
		}
	}
	scope.undo = nil
	scope.creationSource.Store(nil)
	scope.nativeInputs.Store(nil)
	scope.allocators.Store(nil)
	scope.checkStates = nil
	scope.memoryLeaseHigh, scope.memoryMaintenanceHigh, scope.memoryCheckHigh, scope.memoryInputHigh, scope.memoryAllocatorHigh = 0, 0, 0, 0, 0
	tx.clearSchemaMemoryLocked()
}

func (tx *TxContext) claimSchemaMaintenance(t *table) {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	if tx.schemas.maintenance[t] {
		return
	}
	if !t.maintenanceMu.TryLock() {
		panic("schema change conflicts with table maintenance; retry transaction")
	}
	if tx.schemas.maintenance == nil {
		tx.schemas.maintenance = make(map[*table]bool)
	}
	tx.schemas.maintenance[t] = true
}

func (tx *TxContext) ownsSchemaMaintenance(t *table) bool {
	if tx == nil {
		return false
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	return tx.schemas.maintenance[t]
}

// All statements keep using their original physical transaction journals.
// Build a persistent successor only after the script has finished its DML;
// native commit then forwards the original decision to that successor.
func (tx *TxContext) prepareSchemaEngineChanges(finalization *nativeFinalization) {
	finalization.require(tx.transactionState)
	tx.schemas.mu.Lock()
	changes := append([]schemaProjection(nil), tx.schemas.undo...)
	tx.schemas.mu.Unlock()
	seen := make(map[*table]bool)
	for _, before := range changes {
		t := before.table
		if !before.engine || seen[t] || t.retired.Load() || (before.mode == Safe || before.mode == Logged) || (t.PersistencyMode != Safe && t.PersistencyMode != Logged) {
			continue
		}
		seen[t] = true
		if t.schema.tables.Get(t.Name) != t {
			continue // this original transaction also dropped the table
		}
		shards := append([]*storageShard(nil), t.ActiveShards()...)
		for i, shard := range shards {
			shards[i] = shard.rebuild(true, shardRebuildOptions{finalization: finalization})
		}
		t.mu.Lock()
		if t.ShardMode == ShardModePartition {
			t.PShards = shards
		} else {
			t.Shards = shards
		}
		t.publishTopologyLocked()
		t.mu.Unlock()
		t.schema.persistence.SyncNamespace()
	}
}

// Only declaration containers are captured. Data rows and native transaction
// journals are never copied or replaced by schema rollback.
type schemaProjection struct {
	descriptionPrevious    *schemaDescriptionPublication
	descriptionPublication *schemaDescriptionPublication
	database               *database
	revisionOnly           bool
	revision               *string
	procedureName          string
	procedure              *ProcedureDescription
	table                  *table
	scopedForeign          bool
	scopedForeignInitial   bool
	scopedForeignReturned  bool
	scopedForeignPrograms  []scopedForeignProgramPreimage
	scopedForeignEndpoints []*table
	created                bool
	creationSource         *schemaCreationSource
	dropped                bool
	engine                 bool
	columnRetirement       bool
	rowsCleared            bool
	triggerUndoConsumed    bool
	name                   string
	columns                []*column
	columnNames            *tableColumnNamesSnapshot
	showColumns            *tableShowColumnsSnapshot
	mutableColumnSources   bool // frozen original header profile; never a permission
	visibleName            *string
	logicalIndexes         []logicalIndexDeclaration
	checks                 []*checkDeclaration
	unique                 []uniqueKey
	foreign                []foreignKey
	triggers               []TriggerDescription
	retiredColumns         map[string]bool
	collation              string
	charset                string
	comment                string
	mode                   PersistencyMode
	initializer            *scm.Scmer
	allocatorBranch        *catalogAllocatorReset
	shards                 []schemaShardProjection
	checkStates            map[*checkDeclaration]schemaCheckState
}

func (tx *TxContext) recordProcedure(db *database, name string) {
	tx.writeSchema(db)
	defer tx.refreshSchemaMemory()
	db.schemalock.RLock()
	before := db.procedures.Get(name)
	if before != nil {
		before.retainSourceMemory(db)
	}
	db.schemalock.RUnlock()
	tx.schemas.mu.Lock()
	tx.schemas.undo = append(tx.schemas.undo, schemaProjection{database: db, procedureName: name, procedure: before})
	tx.schemas.mu.Unlock()
}

type schemaShardProjection struct {
	cold    bool
	shard   *storageShard
	columns map[string]ColumnStorage
	delta   map[string]int
	logfile PersistenceLogfile
}

// This immutable source cut belongs to the SAME schemaProjection that records
// an actual CREATE. An empty ordinary set means CREATE-first row admission;
// pointer publication in transactionSchemas is only a derived journal view.
// It contains no transaction/session/operation or duplicate declaration graph.
type schemaCreationSource struct {
	database      *database // allocation/accounting owner of the first actual CREATE
	transactionID uint64
	ordinary      []*table
}

func (source *schemaCreationSource) restricted() bool {
	return source != nil && len(source.ordinary) == 0
}

// The real schema statement already prepared this savepoint before any
// constructor. Capture outside database/table/shard locks, never from a row.
func (tx *TxContext) captureSchemaCreationSource(db *database) *schemaCreationSource {
	if tx == nil || tx.transactionState == nil || tx.mutationOperation == nil || db == nil || tx.readySchemaLease(db) == nil {
		panic("schema CREATE requires its prepared original statement")
	}
	operation := tx.mutationOperation
	operation.mu.Lock()
	root := operation
	if operation.undoOwner != nil {
		root = operation.undoOwner
	}
	operation.mu.Unlock()
	root.mu.Lock()
	statement := root.statement
	if root.state != tx.transactionState || statement == nil || !statement.ready || !statement.running || statement.finished ||
		statement.transactionID != tx.ID || statement.savepoint.owner != tx.transactionState {
		root.mu.Unlock()
		panic("schema CREATE requires its prepared original statement")
	}
	tx.mu.Lock()
	valid := tx.State == TxActive && !tx.decisionStarted && tx.checkedMutation == root
	tx.mu.Unlock()
	savepoint := statement.savepoint
	root.mu.Unlock()
	if !valid {
		panic("schema CREATE lost its original statement owner")
	}
	if source := tx.schemas.creationSource.Load(); source != nil {
		return source
	}
	source := &schemaCreationSource{database: db, transactionID: tx.ID}
	ordinary := make(map[*table]bool)
	add := func(t *table) {
		if ordinarySchemaSourceTarget(tx.transactionState, t) {
			ordinary[t] = true
		}
	}
	// Real pre-construction row journals remain source history even after an
	// earlier original-T DROP. Zero-length/read-only/catalog entries alone are
	// not row authority: a genuine zero-row producer uses its typed lease below.
	for _, lens := range savepoint.shardLens {
		if lens.InsertLen != 0 || lens.DeletedLen != 0 || lens.DeleteLen != 0 || lens.UndeleteLen != 0 || lens.RepartitionLen != 0 {
			add(lens.shard.t)
		}
	}
	resources := tx.resourceScope()
	resources.mu.Lock()
	var leases []*tableWriteLease
	for _, entry := range resources.entries {
		select {
		case <-entry.done:
			if entry.failure == nil {
				if lease, ok := entry.value.Any().(*tableWriteLease); ok && lease != nil {
					leases = append(leases, lease)
				}
			}
		default:
		}
	}
	resources.mu.Unlock()
	for _, lease := range leases {
		owner := lease.owner
		if owner == nil {
			continue
		}
		owner.mu.Lock()
		target := lease.target
		live := lease.owner == owner && lease.transaction == tx.transactionState && target != nil && &target.writeAdmission == owner
		if lease.declaration {
			live = live && owner.declaration == tx.transactionState && nativeWriteSource(lease.source.Load()) == nativeOrdinaryWriteSource
		} else {
			capability := owner.writers[tx.transactionState]
			live = live && capability.leases != 0 && nativeWriteSource(lease.source.Load()) == nativeOrdinaryWriteSource
		}
		owner.mu.Unlock()
		if live {
			add(target)
		}
	}
	for t := range ordinary {
		source.ordinary = append(source.ordinary, t)
	}
	sort.Slice(source.ordinary, func(i, j int) bool {
		left, right := source.ordinary[i], source.ordinary[j]
		if left.schema.Name != right.schema.Name {
			return left.schema.Name < right.schema.Name
		}
		return left.RuntimeIdentity < right.RuntimeIdentity
	})
	return source
}

// This is history classification under an actual native lease, not target
// admission. A saved endpoint never grants rights to a replacement or another
// database. All ordinary targets still use their normal mode/current guards.
func ordinarySchemaSourceTarget(state *transactionState, t *table) bool {
	return state != nil && t != nil && t.schema != nil && t.creator.Load() != state &&
		!t.RuntimeOnly && !t.Ephemeral && !t.ScopedSchema && t.dataOwner == nil && !nativeCatalogRelation(t) &&
		state.coordinator == nil && activeReplication(t.schema) == nil && !sharedClusterDatabase(t.schema.Name) && GetDatabase(t.schema.Name) == t.schema
}

func (tx *TxContext) ownsSchemaCreatedTable(t *table) bool {
	return tx != nil && tx.transactionState != nil && tx.State == TxActive && t != nil && !t.RuntimeOnly && !t.Ephemeral && !t.ScopedSchema && t.dataOwner == nil &&
		t.creator.Load() == tx.transactionState && !t.retired.Load() && t.schema != nil &&
		GetDatabase(t.schema.Name) == t.schema && t.schema.tables.Get(t.Name) == t && tx.readySchemaLease(t.schema) != nil
}

// Called only by the cold native producer factory/input preparation. No journal
// traversal, locks or new source factories are introduced in physical row code.
func (tx *TxContext) schemaCreationRowSource(t *table) bool {
	source := tx.schemas.creationSource.Load()
	if !source.restricted() || tx.State != TxActive || tx.decisionStarted || tx.remoteObject != nil || tx.remoteInvocation ||
		tx.coordinator != nil || tx.relationData != nil || t == nil || t.Ephemeral || t.ScopedSchema || t.RuntimeOnly || nativeCatalogRelation(t) ||
		GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t || t.retired.Load() ||
		activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name) {
		return false
	}
	if tx.ownsSchemaCreatedTable(t) {
		return true
	}
	tx.schemas.mu.Lock()
	var created []*table
	for _, before := range tx.schemas.undo {
		if before.created && before.creationSource == source && before.table != nil && before.table.schema == t.schema {
			created = append(created, before.table)
		}
	}
	tx.schemas.mu.Unlock()
	for _, candidate := range created {
		// DROP is not schema undo: this introducing journal entry still owns
		// its original database source until rewind/decision. The checked
		// target ABOVE remains current; a stale dropped handle gains nothing.
		if candidate.creator.Load() == tx.transactionState && tx.readySchemaLease(candidate.schema) != nil {
			return true
		}
	}
	return false
}

// A target list cannot manufacture a public source before invoking its user
// producer. The lexical MEMORY owner is independent and was already attested
// by this factory's actual beginCallerInput/session admission.
func (tx *TxContext) admitSchemaCreationProducer(targets []*table) {
	if tx == nil || tx.transactionState == nil || !tx.schemas.creationSource.Load().restricted() {
		return
	}
	for _, target := range targets {
		if target != nil && target.Ephemeral && target.PersistencyMode == Memory {
			continue
		}
		if tx.ownsSchemaCreatedTable(target) {
			continue
		}
		if len(targets) == 1 && tx.schemaCreationRowSource(target) {
			continue
		}
		panic("catalog transaction mutations require an owned unpublished table")
	}
}

// Physical row admission consumes only immutable original-T source/input facts.
// Raw callbacks remain refused after a correct checked writer populated journals.
func (tx *TxContext) admitSchemaCreationMutation(t *table) {
	source := tx.schemas.creationSource.Load()
	if !source.restricted() {
		return
	}
	// Only the native editor reaches catalog row writers: it attests the
	// selected tenant/generation and original schema owner. Public native
	// producers are rejected above and public sinks still requireCatalogDML.
	if nativeCatalogRelation(t) {
		return
	}
	if t != nil && t.Ephemeral && t.PersistencyMode == Memory {
		return
	}
	if tx.ownsSchemaCreatedTable(t) {
		return
	}
	if input := tx.mutationInputFor(t); input != nil && input.creationSource == source {
		return
	}
	panic("catalog transaction mutations require an owned unpublished table")
}

func (tx *TxContext) recordSchema(t *table, created bool, creationSource *schemaCreationSource) int {
	if tx == nil || t.RuntimeOnly {
		return -1
	}
	tx.writeSchema(t.schema)
	// A new failed-statement preimage must not resurrect an earlier DROP or
	// replace its same-original successor when native statement undo rewinds.
	if !created && tx.ownsSchemaRetirement(t, t.Name, t.schema.tables.Get(t.Name)) {
		panic("catalog declaration cannot use an endpoint in pending table retirement")
	}
	tx.claimSchemaMaintenance(t)
	if !created {
		defer tx.refreshSchemaMemory()
	}
	projection := schemaProjection{table: t, created: created, creationSource: creationSource, name: t.Name, allocatorBranch: tx.schemaAllocator(t), checkStates: tx.schemaCheckStates(t)}
	captured := false
	defer func() {
		if !captured && len(projection.triggers) != 0 {
			releaseSchemaTriggerDefinitions(t.schema, projection.triggers)
		}
	}()
	if !created {
		t.schema.schemalock.Lock()
		defer t.schema.schemalock.Unlock()
		projection.columns = schemaLogicalColumns(t.Columns)
		projection.columnNames = t.columnNamesSnapshot.Load()
		projection.showColumns = t.showColumnsSnapshot.Load()
		// TEMP/runtime descriptors can be edited in place. Freeze this fact
		// at the actual original journal capture, before any effects; pointer
		// equality after rollback cannot attest their old descriptive values.
		for _, c := range t.Columns {
			projection.mutableColumnSources = projection.mutableColumnSources || c.IsTemp || c.RuntimeOnly || isRuntimeComputedColumn(c)
		}
		runtimeFields := schemaCurrentRuntimeFields(t.Columns)
		projection.visibleName = t.publishedName.Load()
		projection.logicalIndexes = append([]logicalIndexDeclaration(nil), t.LogicalIndexes...)
		projection.checks = append([]*checkDeclaration(nil), t.Checks...)
		projection.unique = append([]uniqueKey(nil), t.Unique...)
		projection.foreign = append([]foreignKey(nil), t.Foreign...)
		projection.retiredColumns = maps.Clone(t.DroppedColumns)
		projection.collation, projection.charset, projection.comment = t.Collation, t.Charset, t.Comment
		projection.mode, projection.initializer = t.PersistencyMode, t.OnInit.Load()
		for _, shard := range t.ActiveShards() {
			if shard == nil {
				continue
			}
			shard.mu.RLock()
			projection.shards = append(projection.shards, schemaShardProjection{
				shard: shard, cold: shard.state() == COLD, columns: maps.Clone(shard.columns), delta: maps.Clone(shard.deltaColumns), logfile: shard.logfile,
			})
			shard.mu.RUnlock()
			stored := &projection.shards[len(projection.shards)-1]
			for name := range runtimeFields {
				delete(stored.columns, name)
				delete(stored.delta, name)
			}
		}
		t.mu.Lock()
		// Keep the same table owner through registration of this preimage;
		// otherwise an independent publisher could miss a captured-but-not-yet
		// appended projection and its accepted header would later be erased.
		defer t.mu.Unlock()
		t.ensureSchemaTriggerSlotsLocked()
		projection.triggers = schemaLogicalTriggers(t.Triggers)
		retainSchemaTriggerDefinitions(t.schema, projection.triggers)
		tx.captureSchemaDescription(&projection)
	}
	tx.schemas.mu.Lock()
	if created {
		if creationSource == nil || creationSource.transactionID != tx.ID {
			tx.schemas.mu.Unlock()
			panic("schema CREATE lost its prepared original source")
		}
		if previous := tx.schemas.creationSource.Load(); previous != nil && previous != creationSource {
			tx.schemas.mu.Unlock()
			panic("schema CREATE changed its original source cut")
		}
		t.creator.Store(tx.transactionState)
	}
	index := len(tx.schemas.undo)
	tx.schemas.undo = append(tx.schemas.undo, projection)
	if created {
		tx.schemas.creationSource.Store(creationSource)
	}
	captured = true
	tx.schemas.mu.Unlock()
	return index
}

func (tx *TxContext) recordEngineChange(t *table) {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	for i := len(tx.schemas.undo) - 1; i >= 0; i-- {
		if tx.schemas.undo[i].table == t {
			tx.schemas.undo[i].engine = true
			return
		}
	}
	panic("engine change requires the original schema undo boundary")
}

// Destructive engine transitions follow the accepted catalog/legacy export.
// Until then all predecessor files and WAL handles remain recoverable.
func (tx *TxContext) finishSchemaEngineChanges() {
	tx.schemas.mu.Lock()
	changes := append([]schemaProjection(nil), tx.schemas.undo...)
	tx.schemas.mu.Unlock()
	seen := make(map[*table]bool)
	for _, before := range changes {
		t := before.table
		if !before.engine || seen[t] || t.retired.Load() {
			continue
		}
		seen[t] = true
		mode := t.PersistencyMode
		wasPersisted := before.mode != Memory && before.mode != Cache
		isPersisted := mode != Memory && mode != Cache
		// Promotion already built a native persistent generation before commit.
		if !wasPersisted && isPersisted || mode == before.mode {
			continue
		}
		for _, shard := range t.ActiveShards() {
			shard.mu.Lock()
			func() {
				defer shard.mu.Unlock()
				transitionShardEngine(shard, before.mode, mode)
			}()
		}
	}
}

func (tx *TxContext) recordDrop(index int) {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	tx.schemas.undo[index].dropped = true
}

// Both endpoint copies and their generated trigger programs belong to the
// same declaration change. The caller already owns the definition writer.
func (db *database) relatedSchemaTables(name string) []*table {
	var result []*table
	for _, candidate := range db.tables.GetAll() {
		if candidate.Name == name {
			continue
		}
		for _, fk := range candidate.Foreign {
			if fk.Tbl1 == name || fk.Tbl2 == name {
				result = append(result, candidate)
				break
			}
		}
	}
	return result
}

func (tx *TxContext) exportedSchemaDrops() []*table {
	tx.schemas.mu.Lock()
	var tables []*table
	seen := make(map[*table]bool)
	for _, change := range tx.schemas.undo {
		if change.dropped && !seen[change.table] {
			seen[change.table] = true
			tables = append(tables, change.table)
		}
	}
	tx.schemas.mu.Unlock()
	// Only an accepted export can transfer cleanup to the decision finalizer.
	return tables
}

func (tx *TxContext) retireSchemaDrops() {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	for _, change := range tx.schemas.undo {
		if change.dropped {
			t := change.table
			// Close topology admission before publishing retirement. The terminal
			// directory carries only completion channels, never old payloads.
			for previous := t.topology.Load(); previous != nil && !previous.dropped; previous = t.topology.Load() {
				terminal := &tableShardTopology{dropped: true, previousDrained: previous.drained,
					retirementDependencies: previous.retirementDependencies}
				if t.topology.CompareAndSwap(previous, terminal) {
					previous.retire()
					break
				}
			}
			t.retired.Store(true)
		}
	}
}

// The actual schema undo owns this cold lifecycle boundary. Caller holds
// table.mu while arming it, the same owner used by lifecycle publication.
func (tx *TxContext) recordSchemaColumnRetirement(t *table) {
	scope := &tx.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	for i := len(scope.undo) - 1; i >= 0; i-- {
		if scope.undo[i].table == t {
			scope.undo[i].columnRetirement = true
			return
		}
	}
	panic("column retirement lost its original schema undo")
}

// Called only at a lifecycle header publication boundary, never from a row.
// Abort/accepted-export still retain this original lease until native drain.
func (tx *TxContext) schemaColumnRetirementPending(t *table) bool {
	if tx == nil || !tx.hasSchemaWriter(t.schema) {
		return false
	}
	scope := &tx.schemas
	scope.mu.Lock()
	defer scope.mu.Unlock()
	for _, before := range scope.undo {
		if before.table == t && before.columnRetirement {
			return true
		}
	}
	return false
}

// Caller holds this table's schema lock after restoring its logical fields.
// Select the actual still-retained original journal entry, not an independently
// supplied SHOW snapshot. Trigger restoration has already consumed this exact
// entry, but its metadata roots remain owned until restoreSchemas clears it.
func (tx *TxContext) publishRestoredSchemaMetadata(t *table, index int) {
	scope := &tx.schemas
	scope.mu.Lock()
	if index < 0 || index >= len(scope.undo) || scope.undo[index].table != t || scope.undo[index].created || !scope.undo[index].triggerUndoConsumed {
		scope.mu.Unlock()
		panic("schema metadata restoration lost its original journal entry")
	}
	before := scope.undo[index]
	scope.mu.Unlock()
	if t.showColumnsSnapshot.Load() == before.showColumns && t.columnNamesSnapshot.Load() == before.columnNames {
		return
	}
	t.publishRestoredShowColumnsSnapshot(before.columnNames, before.showColumns, before.mutableColumnSources)
}

func (tx *TxContext) restoreSchemas(boundary int) {
	defer tx.refreshSchemaMemory()
	scope := &tx.schemas
	scope.mu.Lock()
	undo := append([]schemaProjection(nil), scope.undo[boundary:]...)
	scope.mu.Unlock()
	var abandoned []*table
	var retiredInputs []*table
	var retiredScopedLifetimes []*table
	for i := len(undo) - 1; i >= 0; i-- {
		func() {
			before := &undo[i]
			if before.database == nil && before.table == nil {
				return
			}
			if before.database != nil {
				db := before.database
				if before.revisionOnly {
					db.catalog.revision.Store(before.revision)
					return
				}
				db.schemalock.Lock()
				current := db.procedures.Get(before.procedureName)
				if current != before.procedure {
					if before.procedure == nil {
						db.procedures.Remove(before.procedureName)
					} else {
						before.procedure.retainSourceMemory(db)
						db.procedures.Set(before.procedureName, before.procedure)
					}
					if current != nil {
						current.releaseSourceMemory(db)
					}
				}
				db.schemalock.Unlock()
				if before.procedure != nil {
					before.procedure.releaseSourceMemory(db)
				}
				return
			}
			t, db := before.table, before.table.schema
			if before.scopedForeign {
				if before.scopedForeignInitial {
					retiredScopedLifetimes = append(retiredScopedLifetimes, t)
				}
				if tx.restoreScopedForeign(before, boundary+i) {
					abandoned = append(abandoned, t)
				}
				return
			}
			tx.setSchemaCheckStates(t, before.checkStates)
			db.schemalock.Lock()
			if db.tables.Get(t.Name) == t {
				db.tables.Remove(t.Name)
			}
			if !before.created {
				t.Name = before.name
				t.publishedName.Store(before.visibleName)
				currentColumns := t.Columns
				runtimeFields := schemaCurrentRuntimeFields(currentColumns)
				beforeNames := make(map[string]bool, len(before.columns))
				for _, c := range before.columns {
					beforeNames[c.Name] = true
				}
				removed := false
				abandonedColumns := make(map[string]bool)
				// Physical retirements from an earlier rewind remain retired,
				// except when this exact predecessor restores that live column.
				for name := range t.DroppedColumns {
					if !beforeNames[name] {
						abandonedColumns[name] = true
					}
				}
				for _, c := range currentColumns {
					if !c.RuntimeOnly && !beforeNames[c.Name] {
						removed = true
						abandonedColumns[c.Name] = true
					}
				}
				if removed {
					retiredInputs = append(retiredInputs, t)
				}
				t.Columns = schemaRestoreColumns(before.columns, currentColumns)
				t.Unique, t.Foreign = before.unique, before.foreign
				t.LogicalIndexes, t.Checks = before.logicalIndexes, before.checks
				t.DroppedColumns = maps.Clone(before.retiredColumns)
				// Rewind logical declarations, never physical incarnation identity.
				// An admitted native writer may already have emitted a packed/WAL
				// cell for an abandoned ADD; its physical name must not be reused.
				// nil is the legacy unknown-history contract. Never turn it
				// into a claimed complete directory during rollback.
				if t.DroppedColumns != nil {
					for name := range abandonedColumns {
						t.DroppedColumns[name] = true
					}
				}
				t.Collation, t.Charset, t.Comment = before.collation, before.charset, before.comment
				// Eviction reads the engine independently of schema ownership.
				// Only ChangeEngine owns a mode transition. Even writing the
				// same value here would race with a concurrent shard offer.
				if before.engine {
					t.PersistencyMode = before.mode
				}
				t.OnInit.Store(before.initializer)
				tx.selectSchemaAllocator(t, before.allocatorBranch)
				t.mu.Lock()
				before.triggers = tx.consumeSchemaTriggerUndoLocked(t, boundary+i)
				t.replaceSchemaTriggersLocked(schemaRestoreTriggers(before.triggers, t.Triggers))
				t.mu.Unlock()
				t.refreshForeignMemoryLocked()
				t.refreshCheckMemoryLocked()
				for _, stored := range before.shards {
					stored.shard.mu.Lock()
					if before.engine && before.mode != Safe && before.mode != Logged && stored.logfile != stored.shard.logfile {
						if stored.shard.logfile != nil {
							stored.shard.logfile.Close()
						}
						stored.shard.logfile = stored.logfile
					}
					columns, delta := maps.Clone(stored.columns), maps.Clone(stored.delta)
					// A cold shard can be opened by validation after capture.
					// An absent slot means a new column; a present nil slot
					// tells the loader to read the persisted column. Keep
					// the physical slots of the surviving declarations and
					// any replayed rows without forcing a load during undo.
					if stored.cold && stored.shard.state() != COLD {
						if columns == nil {
							columns = make(map[string]ColumnStorage)
						}
						for name := range beforeNames {
							if _, ok := columns[name]; !ok {
								columns[name] = stored.shard.columns[name]
							}
						}
						delta = maps.Clone(stored.shard.deltaColumns)
					}
					for name := range runtimeFields {
						if value, present := stored.shard.columns[name]; present {
							if columns == nil {
								columns = make(map[string]ColumnStorage)
							}
							columns[name] = value
						}
						if position, present := stored.shard.deltaColumns[name]; present {
							if delta == nil {
								delta = make(map[string]int)
							}
							delta[name] = position
						}
					}
					// Published delta rows keep their packed coordinates. Retire
					// an abandoned field's slot instead of handing its old values
					// to a later, unrelated nullable declaration.
					for name := range abandonedColumns {
						if position, present := stored.shard.deltaColumns[name]; present {
							if delta == nil {
								delta = make(map[string]int)
							}
							delta[name] = position
						}
					}
					stored.shard.columns, stored.shard.deltaColumns = columns, delta
					stored.shard.mu.Unlock()
				}
				// The original journal owns the restored semantic predecessor.
				// SHOW/statistics and independent runtime fields keep their current
				// publication; do not rebuild an unchanged semantic identity merely
				// because this transaction temporarily published an FK amendment.
				tx.publishRestoredSchemaMetadata(t, boundary+i)
				tx.restoreSchemaDescription(before)
				db.tables.Set(t.Name, t)
			} else {
				t.retired.Store(true)
				t.creator.CompareAndSwap(tx.transactionState, nil)
				abandoned = append(abandoned, t)
			}
			db.publishTableNamesLocked()
			db.schemalock.Unlock()
			if !before.created {
				releaseSchemaTriggerDefinitions(db, before.triggers)
			}
		}()
		// Keep each original undo proof and graph until that exact header has
		// been restored. A concurrent lifecycle publisher must not pass through
		// a cleared undo slot while the retired declaration is still installed.
		scope.mu.Lock()
		scope.undo[boundary+i] = schemaProjection{}
		scope.mu.Unlock()
		undo[i] = schemaProjection{}
	}
	scope.mu.Lock()
	scope.undo = scope.undo[:boundary]
	var creationSource *schemaCreationSource
	for _, before := range scope.undo {
		if before.created {
			creationSource = before.creationSource
			break
		}
	}
	scope.creationSource.Store(creationSource)
	scope.mu.Unlock()
	for _, t := range retiredScopedLifetimes {
		t.releaseScopedForeignLifetime()
	}
	// Existing declaration lifecycle retires dependencies whose logical input
	// disappeared. It runs outside all schema/table/shard locks.
	for _, t := range retiredInputs {
		t.ExecuteTableLifecycleTriggers(AfterDropColumn, tx, nil)
	}
	// All definitions are restored before releasing cache/WAL resources.
	// These UUIDs were never admitted by the transaction; orphan collection
	// can reclaim their files without touching a predecessor's persistence.
	for _, t := range abandoned {
		GlobalCache.Remove(t)
		for _, c := range t.Columns {
			if c.IsTemp {
				GlobalCache.Remove(c)
			}
		}
		for _, shard := range t.ActiveShards() {
			if shard == nil {
				continue
			}
			GlobalCache.Remove(shard)
			shard.mu.Lock()
			if shard.logfile != nil {
				if err := persistenceCall(shard.logfile.Close); err != nil {
					fmt.Println("unpublished schema WAL cleanup:", err)
				}
				shard.logfile = nil
			}
			shard.mu.Unlock()
		}
	}
}

// Proven implicit append and compatible header amendments retain the SAME
// native declaration owner without strong/checked-row/private-input authority.
// Its separate resource never enters schemas.nativeInputs or the strong key.
func (tx *TxContext) claimSchemaHeaderInput(t *table, kind tableAdmissionKind) *tableWriteLease {
	if kind != tableScalarAppendAdmission && kind != tableCompatibleHeaderAdmission {
		panic("unsupported native header declaration profile")
	}
	if tx == nil || !tx.autoCommit || tx.State != TxActive || !nativeLocalStoredTarget(t) || tx.readySchemaLease(t.schema) == nil {
		panic("scalar append requires its original implicit schema owner")
	}
	key := fmt.Sprintf("schema-append-input/%p", t)
	if kind == tableCompatibleHeaderAdmission {
		key = fmt.Sprintf("schema-compatible-header-input/%p", t)
	}
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		lease, err := t.writeAdmission.admit(scanQueryContext(tx, context.Background()), tx.transactionState, kind, false, t)
		if err != nil {
			panic(err)
		}
		return scm.NewAny(lease)
	}))
	lease, ok := value.Any().(*tableWriteLease)
	if !ok || lease == nil {
		panic("scalar append resource requires its actual native lease")
	}
	owner := &t.writeAdmission
	owner.mu.Lock()
	valid := lease.target == t && lease.owner == owner && lease.transaction == tx.transactionState &&
		lease.headerOnly && !lease.declaration && owner.declaration == tx.transactionState && owner.declarationGuardedInput
	owner.mu.Unlock()
	if !valid {
		panic("scalar append resource belongs to another native input")
	}
	return lease
}

// The schema journal owns declarations; native input admission still belongs to
// the existing table writer capability. Retain that exact capability in the
// original transaction resource owner, never a second catalog amendment view.
func (tx *TxContext) claimSchemaNativeInput(t *table) *tableWriteLease {
	if tx == nil || t == nil || t.RuntimeOnly {
		return nil
	}
	tx.writeSchema(t.schema)
	key := fmt.Sprintf("schema-native-input/%p", t)
	lease := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		admitted, err := t.writeAdmission.admit(scanQueryContext(tx, context.Background()), tx.transactionState, tableValidatedDeclarationAdmission, false, t)
		if err != nil {
			panic(err)
		}
		return scm.NewAny(admitted)
	})).Any().(*tableWriteLease)
	for {
		before := tx.schemas.nativeInputs.Load()
		if before != nil && (*before)[t] == lease {
			return lease
		}
		next := make(map[*table]*tableWriteLease)
		if before != nil {
			maps.Copy(next, *before)
		}
		next[t] = lease
		if tx.schemas.nativeInputs.CompareAndSwap(before, &next) {
			return lease
		}
	}
}

func (tx *TxContext) ownsSchemaNativeInput(t *table) bool {
	if tx == nil || tx.State != TxActive {
		return false
	}
	inputs := tx.schemas.nativeInputs.Load()
	if inputs == nil {
		return false
	}
	lease := (*inputs)[t]
	return lease != nil && lease.transaction == tx.transactionState && lease.declaration
}

// A schema DROP detaches its original native directory slot before the row
// decision. Serializable reads retain that exact old endpoint, not a right to
// read its replacement. Existing transaction resources retain the actual input
// lease through savepoint rewind; only the surviving schema undo proves DROP.
// No namespace proof is inferred from a public name or UUID alone.
func (tx *TxContext) ownsSchemaRetirement(t *table, name string, current *table) bool {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || t == nil || t.schema == nil ||
		t.Name != name || t.retired.Load() || t.RuntimeOnly || t.Ephemeral || t.ScopedSchema || t.dataOwner != nil ||
		nativeCatalogRelation(t) || tx.readySchemaLease(t.schema) == nil || !tx.ownsSchemaNativeInput(t) {
		return false
	}
	inputs := tx.schemas.nativeInputs.Load()
	if inputs == nil {
		return false
	}
	lease := (*inputs)[t]
	if lease == nil || lease.target != t || lease.owner != &t.writeAdmission {
		return false
	}
	// A nonempty reused physical slot must be this SAME original owner's
	// actual registered constructor. An unrelated or stale generation rejects.
	if current != nil && (current == t || current.schema != t.schema || !tx.ownsSchemaCreatedTable(current)) {
		return false
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	for _, before := range tx.schemas.undo {
		if before.table == t && before.name == name && before.dropped && !before.created {
			return t.schema.tables.Get(name) == current
		}
	}
	return false
}

// Epoch selection is transactional; each selected branch keeps its own existing
// nontransactional reservation cursor. Rewind chooses a prior branch object,
// never restores an earlier value into a surviving cursor.
func (tx *TxContext) schemaAllocator(t *table) *catalogAllocatorReset {
	if tx == nil {
		return nil
	}
	if selected := tx.schemas.allocators.Load(); selected != nil {
		return (*selected)[t]
	}
	return nil
}
func (tx *TxContext) selectSchemaAllocator(t *table, branch *catalogAllocatorReset) {
	for {
		before := tx.schemas.allocators.Load()
		next := make(map[*table]*catalogAllocatorReset)
		if before != nil {
			maps.Copy(next, *before)
		}
		if branch == nil {
			delete(next, t)
		} else {
			next[t] = branch
		}
		if tx.schemas.allocators.CompareAndSwap(before, &next) {
			return
		}
	}
}

// Pending CHECK enable/trust belongs only to this original schema journal. It
// is not a durable disabled-CHECK feature: accepted catalog rows must contain
// fully enabled, validated definitions, exactly as in the historical domains.
func (tx *TxContext) schemaCheckStates(t *table) map[*checkDeclaration]schemaCheckState {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	return maps.Clone(tx.schemas.checkStates[t])
}
func (tx *TxContext) setSchemaCheckStates(t *table, states map[*checkDeclaration]schemaCheckState) {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	if len(states) == 0 {
		delete(tx.schemas.checkStates, t)
		return
	}
	if tx.schemas.checkStates == nil {
		tx.schemas.checkStates = make(map[*table]map[*checkDeclaration]schemaCheckState)
	}
	tx.schemas.checkStates[t] = maps.Clone(states)
}
func (tx *TxContext) requireSchemaChecksReady() {
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	for t, states := range tx.schemas.checkStates {
		if t.schema.tables.Get(t.Name) != t {
			continue
		}
		for _, definition := range t.Checks {
			if state, exists := states[definition]; exists && (!state.enabled || !state.trusted) {
				panic("pending check declaration must be enabled and validated before commit: " + definition.Id)
			}
		}
	}
}

func (tx *TxContext) requireSchemaSystemProgramMutation(t *table) {
	if t != nil && t.RuntimeOnly {
		t.requireTriggerDeclarationMutationLocked(tx)
		return
	}
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted ||
		t == nil || t.schema == nil || t.retired.Load() || GetDatabase(t.schema.Name) != t.schema ||
		t.schema.tables.Get(t.Name) != t || tx.readySchemaLease(t.schema) == nil {
		panic("system program mutation requires its original ready schema writer")
	}
	inputs := tx.schemas.nativeInputs.Load()
	if inputs == nil {
		panic("system program mutation requires its actual native endpoint input")
	}
	lease := (*inputs)[t]
	if lease == nil || lease.target != t || lease.owner != &t.writeAdmission ||
		lease.transaction != tx.transactionState || !lease.declaration || lease.headerOnly {
		panic("system program mutation requires its actual native endpoint input")
	}
	owner := &t.writeAdmission
	owner.mu.Lock()
	owned := owner.declaration == tx.transactionState
	owner.mu.Unlock()
	if !owned {
		panic("system program mutation lost its original native endpoint declaration")
	}
}
