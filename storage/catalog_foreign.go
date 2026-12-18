/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "maps"
import "sync/atomic"
import "sort"
import "sync"
import "slices"
import "context"
import "strings"
import "unsafe"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"

// A public declaration delta retains stable native endpoint identities. Unlike
// CREATE records it never serializes or replaces a public table's row payload.
type catalogForeignDeclaration struct {
	ChildIdentity  string     `json:"child_identity"`
	ParentIdentity string     `json:"parent_identity"`
	Foreign        foreignKey `json:"foreign"`
}

// The immediate native API compiles on privately captured declaration inputs.
// This legacy non-self producer embeds names/ordered columns/modes only; its
// comparisons and supporting access resolve from the current table at DML time.
// Preserve endpoint identity across compilation without invalidating the program
// for unrelated column/key publication. Staged API8/9 owns stricter declaration
// preconditions separately and never uses this maintenance snapshot.
type foreignMaintenanceSnapshot struct {
	db          *database
	incarnation string
	tables      [2]*table
	names       [2]string
	identities  [2]string
}

func captureForeignMaintenance(child, parent *table) foreignMaintenanceSnapshot {
	db := child.schema
	access := db.GetWrite(nil)
	defer access.Release()
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	snapshot := foreignMaintenanceSnapshot{db: db, incarnation: db.incarnationID(), tables: [2]*table{child, parent}}
	for i, t := range snapshot.tables {
		if GetDatabase(db.Name) != db || t.schema != db || db.tables.Get(t.Name) != t || !t.committedAt(db.catalogView().version) {
			panic("foreign declaration endpoint generation was replaced")
		}
		requireTableMaintenance(db.Name, t.Name, maintenanceAlter)
		snapshot.names[i], snapshot.identities[i] = t.Name, t.RuntimeIdentity
	}
	return snapshot
}

// Caller owns schema publication. Other native maintenance may hold DDL before
// schema, so acquisition here is fail-fast rather than a blocking lock upgrade.
// The names are immutable captured strings, not live fields.
func (snapshot *foreignMaintenanceSnapshot) lockDDL() func() {
	tables := []*table{snapshot.tables[0]}
	if snapshot.tables[1] != snapshot.tables[0] {
		if snapshot.names[0] < snapshot.names[1] {
			tables = append(tables, snapshot.tables[1])
		} else {
			tables = []*table{snapshot.tables[1], snapshot.tables[0]}
		}
	}
	for i, t := range tables {
		if !t.ddlMu.TryLock() {
			for j := i - 1; j >= 0; j-- {
				tables[j].ddlMu.Unlock()
			}
			panic("foreign declaration conflict: endpoint maintenance is active; retry statement")
		}
	}
	return func() {
		for i := len(tables) - 1; i >= 0; i-- {
			tables[i].ddlMu.Unlock()
		}
	}
}

// Caller owns both endpoint DDL mutexes and the same schema publication owner.
func (snapshot *foreignMaintenanceSnapshot) validateLocked() {
	db := snapshot.db
	if GetDatabase(db.Name) != db || db.incarnationID() != snapshot.incarnation {
		panic("foreign declaration database was replaced during compilation")
	}
	for i, t := range snapshot.tables {
		// The same schema owner serializes lease creation with this final
		// legacy FK publication. Cache-system header churn remains separate.
		t.requireUnleasedTriggerDeclarations()
		if t.schema != db || db.tables.Get(snapshot.names[i]) != t || t.Name != snapshot.names[i] ||
			t.RuntimeIdentity != snapshot.identities[i] || !t.committedAt(db.catalogView().version) {
			panic("foreign declaration endpoint changed during compilation")
		}
	}
}

// This state belongs to the existing transaction resource/decision owner.
// The first profile admits declaration-only transactions: row mutations by
// this owner are rejected by ordinary catalog admission before native effects.
type publicCatalogViews struct {
	allocators      map[*table]*catalogAllocatorReset
	names           *catalogNamespaceView
	keys            map[*table][]uniqueKey
	checkedWriters  map[*table]nativeMutationInputProfile
	history         []catalogDeclarationAmendment
	foreignHistory  bool // immutable declaration summary; no data/header read
	blockedWriters  map[*table]struct{}
	tables          map[*table]*tableShowColumnsSnapshot
	columnWriters   map[*table]struct{}
	nullColumns     map[*table]map[string]struct{}
	appendedColumns map[*table]map[string]*column
	dropped         map[*table]struct{}
}

type publicCatalogChanges struct {
	mu                           sync.Mutex
	nameProjectionBytes          uint
	db                           *database
	owner                        *transactionState
	leases                       map[*table]*tableWriteLease
	baselines                    map[*table]publicForeignBaseline
	views                        atomic.Pointer[publicCatalogViews]
	memory                       *publicCatalogMemory
	anchor                       *tableWriteLease
	leasesHighWater              int
	baselinesHighWater           int
	viewsHighWater               int
	columnWritersHighWater       int
	checkedWritersHighWater      int
	blockedWritersHighWater      int
	historyBytes                 uint
	dbMemoryBytes                uint // numeric native resource/header charge at the database owner
	sourceBaselines              map[string]*ProcedureDescription
	sourceHeads                  map[string]*ProcedureDescription
	sourceReservations           map[string]*ProcedureDescription
	sourceHighWater              int
	constraintStates             map[string]*catalogConstraintState
	constraintStatesHighWater    int
	sourceHistoryBytes           uint
	statementTriggers            map[string]*catalogStatementTriggerSlot
	statementTriggerHighWater    int
	statementTriggerHistoryBytes uint
	amendmentBytes               uint
	tableDropBytes               uint
	tableDropsHighWater          int
	publication                  *publicForeignPublication
	modePin                      *databaseLocalDeclarationLease
}

// Caller holds changes.mu, which serializes these leases with resource close.
// Borrow only the exact endpoint and original transaction already retaining
// DDL; savepoint undo can use the same lease after the transaction is aborted.
func (changes *publicCatalogChanges) ownsRetainedDDLLocked(tx *TxContext, t *table) bool {
	if t == nil {
		return false
	}
	lease := changes.leases[t]
	if lease == nil || lease.ddlTable.Load() != t {
		return false
	}
	if tx == nil || changes.owner != tx.transactionState || changes.db != t.schema {
		panic("retained DDL requires its original catalog owner")
	}
	if lease.owner != &t.writeAdmission || lease.transaction != tx.transactionState || !lease.declaration {
		panic("private declaration lost its retained native DDL lease")
	}
	return true
}

func (changes *publicCatalogChanges) Close() error {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	if changes.owner == nil {
		return nil
	}
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		for _, entry := range *history {
			if drop := entry.tableDrop; drop != nil && drop.lease != nil {
				drop.lease.Close()
				drop.lease = nil
			}
		}
	}
	changes.closeNamespaceReservationsLocked()
	changes.closeSourcesLocked()
	changes.closeStatementTriggersLocked()
	changes.constraintStates = nil
	changes.views.Store(nil)
	changes.owner.mu.Lock()
	var private []catalogDeclarationAmendment
	if changes.owner.State == TxActive && !changes.owner.decisionStarted {
		if history := changes.owner.catalogAmendments.Load(); history != nil {
			for _, entry := range *history {
				if entry.table != nil {
					private = append(private, entry)
				}
			}
		}
	}
	if len(private) == 0 {
		changes.owner.catalogAmendments.Store(nil)
	} else {
		changes.owner.catalogAmendments.Store(&private)
	}
	changes.owner.mu.Unlock()
	changes.publication = nil
	changes.memory.snapshot.Store(nil)
	changes.memory.publicationBytes.Store(0)
	changes.memory.transferredProgramBytes.Store(0)
	changes.memory.transferredForeignBytes.Store(0)
	changes.memory.transferredCheckBytes.Store(0)
	changes.memory.retiredCheckBytes.Store(0)
	changes.memory.retiredForeignBytes.Store(0)
	changes.memory.transferredColumnBytes.Store(0)
	changes.memory.transferredKeyBytes.Store(0)
	changes.memory.retiredKeyBytes.Store(0)
	changes.memory.baselineWrapperBytes.Store(0)
	changes.db.adjustMetadataMemory(changes.dbMemoryBytes, 0)
	changes.dbMemoryBytes = 0
	for _, lease := range changes.leases {
		_ = lease.Close()
	}
	changes.leases = nil
	changes.baselines = nil
	changes.anchor = nil
	changes.owner.publicCatalog.CompareAndSwap(changes, nil)
	changes.owner = nil
	if changes.modePin != nil {
		_ = changes.modePin.Close()
		changes.modePin = nil
	}
	return nil
}

func (tx *TxContext) publicCatalogChanges() *publicCatalogChanges {
	if tx == nil {
		return nil
	}
	return tx.publicCatalog.Load()
}

type foreignReferenceKind uint8

const (
	foreignUniqueReference foreignReferenceKind = iota
	// The seven-argument native operation also supports computed lookup
	// columns. SQL declarations always require a matching unique key.
	foreignNativeLookup
)

func (tx *TxContext) stageCatalogForeign(child, parent *table, fk foreignKey, expected *foreignDeclarationExpectations, validateExisting bool, kind foreignReferenceKind) bool {
	if child == parent && tx == nil {
		panic("self foreign declaration requires an explicit native transaction")
	}
	if kind == foreignNativeLookup && (tx != nil || expected != nil || !validateExisting) {
		panic("native lookup requires immediate validated creation")
	}
	if child.schema != parent.schema {
		panic("foreign key endpoints must belong to the same schema")
	}
	return schemaMutation(tx, foreignEndpointTables(child, parent), schemaMutationSystemPrograms, func(tx *TxContext) bool {
		db := child.schema
		tx.requireDeclarationEndpoint(child, maintenanceAlter)
		tx.requireDeclarationEndpoint(parent, maintenanceAlter)
		requireSelfForeignModes(child, parent, fk)
		if child.Ephemeral || parent.Ephemeral || child.ScopedSchema || parent.ScopedSchema {
			panic("foreign declaration requires ordinary native table declarations")
		}
		fk = ownForeignPayload(fk)
		fk.Untrusted = !validateExisting
		declaration := catalogForeignDeclaration{child.RuntimeIdentity, parent.RuntimeIdentity, fk}
		var childBefore, parentBefore *tableShowColumnsSnapshot
		func() {
			access := db.GetWrite(tx)
			defer access.Release()
			db.schemalock.RLock()
			defer db.schemalock.RUnlock()
			scope := catalogForeignEndpointScope{owner: tx.transactionState}
			if kind == foreignNativeLookup {
				validateCatalogForeignEndpoints(db, declaration, nil, scope, nil)
			} else {
				validateCatalogForeign(db, declaration, nil, nil, scope, nil)
			}
			if expected != nil {
				expected.validate(child, parent, fk, nil)
			}
			if nativeDeclarationNameConflict(db, fk.Id, nil, nil, nativeForeignDirectory(effectiveForeignDeclarations(db, nil)), true, catalogForeignEndpointScope{owner: tx.transactionState}) {
				panic("declaration name already exists: " + fk.Id)
			}
			if catalogForeignCycle(db, nil, child.Name, parent.Name) {
				panic("cyclic foreign declarations are not supported")
			}
			childBefore, parentBefore = child.showColumnsSnapshot.Load(), parent.showColumnsSnapshot.Load()
		}()
		if validateExisting {
			validateExistingForeignRows(tx, child, fk, newForeignKeyLookup(parent, fk.Cols2), tx.claimSchemaNativeInput(parent))
		}
		programs := buildFKTriggers(db, child, parent, fk)
		captureForeignProgramFootprints(programs)
		access := db.GetWrite(tx)
		defer access.Release()
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if db.tables.Get(child.Name) != child || db.tables.Get(parent.Name) != parent || child.showColumnsSnapshot.Load().metadata.declarations != childBefore.metadata.declarations || parent.showColumnsSnapshot.Load().metadata.declarations != parentBefore.metadata.declarations {
			panic("foreign declaration input changed during validation")
		}
		func() {
			unlock := lockForeignTriggerTables(programs)
			defer unlock()
			validateForeignTriggerProgramsLocked(programs)
			child.Foreign = append(append([]foreignKey(nil), child.Foreign...), fk)
			if parent != child {
				parent.Foreign = append(append([]foreignKey(nil), parent.Foreign...), sharedForeignMirror(fk))
			}
			for _, program := range programs {
				program.table.insertTriggerLocked(program.trigger)
			}
		}()
		child.publishShowColumnsSnapshot(true)
		if parent != child {
			parent.publishShowColumnsSnapshot(true)
		}
		tx.noteStatementMutation(child)
		locked = false
		db.saveLockedAndUnlock(tx, schemaSaveModeForDurability(child.PersistencyMode == Safe || parent.PersistencyMode == Safe), child, parent)
		return true
	})
}

// The existing construction admission is held by this caller. A complete first
// declaration runs INSIDE the resource producer; a failed constructor retires
// its retained state before the factory wakes any other caller.

// The first call runs inside the native resource constructor; later callers
// reuse precisely the same admitted stage after the existing factory completes.
func (state *publicCatalogChanges) stageForeign(tx *TxContext, child, parent *table, fk foreignKey, expected *foreignDeclarationExpectations, validateExisting, rowInput bool) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	defer state.refreshMemoryLocked()
	// Recheck after entering the shared history owner: an unrelated DROP may
	// have been staged since the outer kind admission. This bounded profile
	// does not extend the table-retirement composition contract.
	if rowInput && tx.hasTableDrops() {
		panic("public foreign row-input declaration cannot join table removal")
	}
	endpoints := foreignEndpointTables(child, parent)
	sort.Slice(endpoints, func(i, j int) bool { return endpoints[i].Name < endpoints[j].Name })
	var acquired []*table
	accepted := false
	defer func() {
		if !accepted {
			for _, t := range acquired {
				if state.anchor == state.leases[t] {
					state.anchor = nil
				}
				_ = state.leases[t].Close()
				delete(state.leases, t)
				delete(state.baselines, t)
			}
		}
	}()
	owned := (catalogForeignEndpointScope{owner: tx.transactionState}).owns(child) || (catalogForeignEndpointScope{owner: tx.transactionState}).owns(parent)
	for _, t := range endpoints {
		if state.leases[t] != nil {
			continue
		}
		kind := tableCatalogDeclarationAdmission
		if owned || rowInput {
			kind = tableValidatedDeclarationAdmission
		}
		lease, err := t.writeAdmission.admit(scanQueryContext(tx, context.Background()), tx.transactionState, kind, false, t)
		if err != nil {
			panic(err)
		}
		state.leases[t] = lease
		state.leasesHighWater = max(state.leasesHighWater, len(state.leases))
		acquired = append(acquired, t)
		if state.anchor == nil {
			state.refreshMemoryLocked()
			lease.attachRetainedMemory(state.memory)
			state.anchor = lease
		}
	}
	var restore []func()
	if owned || rowInput {
		defer func() {
			if !accepted {
				for i := len(restore) - 1; i >= 0; i-- {
					restore[i]()
				}
			}
		}()
		for _, t := range endpoints {
			restore = append(restore, t.guardCatalogDeclarationInput(tx.transactionState))
		}
	}
	db := state.db
	declaration := catalogForeignDeclaration{child.RuntimeIdentity, parent.RuntimeIdentity, fk}
	var lookup *foreignKeyLookup
	var observed map[*table]*tableShowColumnsSnapshot
	foreignState := currentForeignAdditions(tx.publicForeignAmendments())
	func() {
		access := db.GetWrite(tx)
		defer access.Release()
		db.schemalock.Lock()
		defer db.schemalock.Unlock()
		state.validateStageLocked(tx, child, parent, declaration, expected, foreignState)
		observed = make(map[*table]*tableShowColumnsSnapshot, len(endpoints))
		for _, t := range endpoints {
			observed[t] = t.showColumnsSnapshot.Load()
		}
		lookup = newForeignKeyLookup(parent, fk.Cols2)
	}()
	// Both writer leases remain owned through the native transaction decision.
	// Existing rows and generated programs are inspected privately, outside the
	// schema mutex; no trigger body runs and no relational row bag is retained.
	if validateExisting {
		child.enterPendingCatalogData(tx, state.leases[child])
		validateExistingForeignRows(tx, child, fk, lookup, state.leases[parent])
	}
	programs := buildFKTriggers(db, child, parent, fk)
	captureForeignProgramFootprints(programs)
	reserved := state.reserveForeignPrograms(tx, programs)
	defer func() {
		if !accepted {
			releaseForeignTriggerPrograms(tx.transactionState, reserved)
		}
	}()
	amendment := &catalogForeignAmendment{declaration: declaration, programs: programs, reservations: reserved, rowInput: rowInput}
	amendment.retainedBytes = foreignAmendmentFootprint(amendment) + uint(unsafe.Sizeof(catalogConstraintState{}))
	views := maps.Clone(state.views.Load().tables)
	for i, t := range endpoints {
		amendment.endpoints[i] = t
		amendment.previous[i] = views[t]
		base := amendment.previous[i]
		if base == nil {
			base = observed[t]
		}
		var bytes uint
		views[t], bytes = appendConstraintMetadata(t, base, []foreignKey{fk}, nil, 0)
		amendment.retainedBytes += bytes
	}
	history := appendCatalogDeclarationHistory(tx.publicForeignAmendments(), catalogDeclarationAmendment{foreign: amendment})
	access := db.GetWrite(tx)
	defer access.Release()
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	state.validateStageLocked(tx, child, parent, declaration, expected, foreignState)
	for t, before := range observed {
		if t.showColumnsSnapshot.Load().metadata.declarations != before.metadata.declarations {
			panic("public declaration conflict: endpoint declaration changed during validation")
		}
	}
	for _, t := range endpoints {
		if _, exists := state.baselines[t]; !exists {
			state.baselines[t] = foreignBaseline(t.showColumnsSnapshot.Load())
		}
	}
	state.baselinesHighWater = max(state.baselinesHighWater, len(state.baselines))
	state.viewsHighWater = max(state.viewsHighWater, len(views))
	state.historyBytes = uint(unsafe.Sizeof(history)) + uint(cap(history))*uint(unsafe.Sizeof(catalogDeclarationAmendment{}))
	state.amendmentBytes += amendment.retainedBytes
	if state.constraintStates == nil {
		state.constraintStates = make(map[string]*catalogConstraintState)
	}
	state.constraintStates[fk.Id] = &catalogConstraintState{addition: amendment, enabled: true, trusted: validateExisting}
	state.constraintStatesHighWater = max(state.constraintStatesHighWater, len(state.constraintStates))
	tx.noteStatementMutation(child)
	tx.catalogAmendments.Store(&history)
	state.publishViews(history, views)
	accepted = true
	return true
}

// Caller holds this transaction's amendment mutex and the schema publication
// owner. Repeating the complete proof after validation preserves the same
// declaration semantics through optimistic maintenance and data reads.
func (state *publicCatalogChanges) validateStageLocked(tx *TxContext, child, parent *table, declaration catalogForeignDeclaration, expected *foreignDeclarationExpectations, foreignState map[catalogForeignIdentity]*catalogForeignAmendment) {
	db := state.db
	if activeReplication(db) != nil {
		panic("public foreign declaration requires distributed table admission")
	}
	identity := tx.catalogIdentity.Load()
	if GetDatabase(db.Name) != db || identity == nil || identity.database != db || identity.Incarnation != db.incarnationID() {
		panic("public declaration lost its native catalog owner")
	}
	for t, before := range state.baselines {
		t.requireUnusedStatementDeclarations()
		if db.tables.Get(t.Name) != t || t.showColumnsSnapshot.Load().metadata.declarations != before.declarations {
			panic("public declaration conflict: endpoint declaration changed")
		}
	}
	views := tx.publicDeclarationViews()
	validateCatalogForeign(db, declaration, tx.publicUniqueKeys(), views, catalogForeignEndpointScope{owner: tx.transactionState}, nil)
	fk := declaration.Foreign
	if expected != nil {
		expected.validate(child, parent, fk, views)
	}
	if nativeDeclarationNameConflict(db, fk.Id, nil, tx.publicUniqueKeys(), nativeForeignDirectory(effectiveForeignDeclarations(db, tx.publicForeignAmendments())), true, catalogForeignEndpointScope{owner: tx.transactionState}) {
		panic("declaration name already exists: " + fk.Id)
	}
	for _, existing := range tx.publicForeignAmendments() {
		if existing.foreign != nil && strings.EqualFold(existing.foreign.declaration.Foreign.Id, fk.Id) && foreignState[foreignIdentity(existing.foreign.declaration)] == existing.foreign || existing.check != nil && strings.EqualFold(existing.check.declaration.Check.Id, fk.Id) {
			panic("declaration name already exists: " + fk.Id)
		}
	}
	if catalogForeignCycle(db, foreignState, fk.Tbl1, fk.Tbl2) {
		panic("transactional cyclic foreign declarations are not supported")
	}
}

// Read-only validation belongs to the public metadata transaction. Its ordinary
// native scans preserve query cancellation, visibility and reader lifetimes;
// the endpoint admission owner prevents writers through publication/rollback.
func validateExistingForeignRows(tx *TxContext, child *table, fk foreignKey, parent *foreignKeyLookup, parentInput *tableWriteLease) {
	validate := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		for _, value := range values[1:] {
			if value.IsNil() {
				return scm.NewBool(true)
			}
		}
		parent.table.enterPendingCatalogData(tx, parentInput)
		if !parent.exists(tx, values[1:]) {
			panic(declarationValidationViolation("foreign", fk.Id, fmt.Sprintf("foreign key constraint %s failed: existing child row has no parent", fk.Id)))
		}
		return scm.NewBool(true)
	})
	child.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
		nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
		fk.Cols1, validate, scm.NewBool(true),
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), false)
}

func validateCatalogForeignEndpoints(db *database, declaration catalogForeignDeclaration, views map[*table]*tableShowColumnsSnapshot, scope catalogForeignEndpointScope, projected map[*table][]*column) *table {
	fk := declaration.Foreign
	child, parent := db.tables.Get(fk.Tbl1), db.tables.Get(fk.Tbl2)
	if child == nil || parent == nil || child.schema != db || parent.schema != db || child.RuntimeIdentity != declaration.ChildIdentity || parent.RuntimeIdentity != declaration.ParentIdentity ||
		(!child.committedAt(db.catalogVersion) && !scope.owns(child)) || (!parent.committedAt(db.catalogVersion) && !scope.owns(parent)) {
		panic("foreign declaration endpoint generation was replaced")
	}
	for _, identity := range []string{declaration.ChildIdentity, declaration.ParentIdentity} {
		if _, err := uuid.Parse(identity); err != nil {
			panic("invalid native foreign endpoint identity")
		}
	}
	if fk.Id == "" || len(fk.Cols1) == 0 || len(fk.Cols1) != len(fk.Cols2) || fk.Updatemode > SETNULL || fk.Deletemode > SETNULL {
		panic("invalid native foreign declaration")
	}
	requireSelfForeignModes(child, parent, fk)
	for endpoint, t := range []*table{child, parent} {
		cols := fk.Cols1
		if endpoint == 1 {
			cols = fk.Cols2
		}
		seen := make(map[string]bool)
		for _, name := range cols {
			if seen[name] {
				panic("duplicate foreign declaration column: " + name)
			}
			seen[name] = true
			column := catalogColumnInView(t, name, views, projected)
			if column == nil {
				panic("unknown foreign declaration column: " + name)
			}
			if child == parent && !foreignStoredComparisonColumn(column) {
				panic("self foreign declaration requires ordinary stored native columns: " + name)
			}
		}
	}
	return parent
}

func validateCatalogForeign(db *database, declaration catalogForeignDeclaration, keys map[*table][]uniqueKey, views map[*table]*tableShowColumnsSnapshot, scope catalogForeignEndpointScope, projected map[*table][]*column) {
	parent := validateCatalogForeignEndpoints(db, declaration, views, scope, projected)
	fk := declaration.Foreign
	for _, key := range uniqueKeysInView(parent, keys) {
		if slices.Equal(key.Cols, fk.Cols2) {
			return
		}
	}
	panic("foreign declaration requires an existing native unique target")
}

// An amendment retains only its two changed endpoint views. Program generation
// and the pure durable declaration share this existing native history entry;
// there is no second mutable foreign-key catalog to rebuild on every ADD.
type catalogForeignAmendment struct {
	declaration   catalogForeignDeclaration
	programs      []foreignKeyTrigger
	reservations  []foreignKeyTrigger
	endpoints     [2]*table
	previous      [2]*tableShowColumnsSnapshot
	retainedBytes uint
	// Original-T input admission, not a persisted SQL or recovery property.
	// Reprojection after publication/savepoint must retain these input guards.
	rowInput bool
}

func (tx *TxContext) publicForeignAmendments() []catalogDeclarationAmendment {
	if tx == nil || tx.publicCatalogChanges() == nil {
		return nil
	}
	if history := tx.catalogAmendments.Load(); history != nil {
		return *history
	}
	return nil
}

func (tx *TxContext) publicDeclarationPosition() int {
	return len(tx.publicForeignAmendments())
}

func (tx *TxContext) restorePublicDeclarations(keep int) {
	var comparisonTables map[*table]bool
	defer func() { invalidateColumnComparisonCaches(comparisonTables) }()
	changes := tx.publicCatalogChanges()
	if changes == nil {
		return
	}
	changes.mu.Lock()
	defer changes.mu.Unlock()
	defer changes.refreshMemoryLocked()
	private := false
	names := false
	for _, entry := range tx.publicForeignAmendments() {
		names = names || entry.tableRename != nil
		private = private || entry.table != nil
	}
	if private || names || len(changes.sourceBaselines) != 0 || len(changes.statementTriggers) != 0 {
		access := changes.db.GetWrite(nil)
		defer access.Release()
		changes.db.schemalock.Lock()
		defer changes.db.schemalock.Unlock()
	}
	history := tx.publicForeignAmendments()
	views := maps.Clone(changes.views.Load().tables)
	if keep < 0 || keep > len(history) {
		panic("invalid native public declaration boundary")
	}
	comparisonTables = columnComparisonTables(history[keep:])
	for i := len(history) - 1; i >= keep; i-- {
		if a := history[i].allocator; a != nil {
			changes.amendmentBytes -= a.bytes
			continue
		}
		if rename := history[i].tableRename; rename != nil {
			changes.amendmentBytes -= rename.bytes
			if rename.previous == nil {
				delete(views, rename.table)
			} else {
				views[rename.table] = rename.previous
			}
			continue
		}
		if before := history[i]; before.table != nil {
			t := before.table
			if (catalogForeignEndpointScope{owner: tx.transactionState}).owns(t) {
				func() {
					if !changes.ownsRetainedDDLLocked(tx, t) {
						t.ddlMu.Lock()
						defer t.ddlMu.Unlock()
					}
					t.Unique = append([]uniqueKey(nil), before.keys...)
					t.LogicalIndexes = append([]logicalIndexDeclaration(nil), before.indexes...)
					t.Columns = append([]*column(nil), before.columns...)
					t.publishShowColumnsSnapshot(true)
				}()
				if _, tracked := changes.baselines[t]; tracked {
					changes.baselines[t] = foreignBaseline(t.showColumnsSnapshot.Load())
				}
				if views[t] != nil {
					views[t] = t.showColumnsSnapshot.Load()
				}
			}
			continue
		}
		if drop := history[i].tableDrop; drop != nil {
			changes.restoreTableDropLocked(drop)
			continue
		}
		if key := history[i].publicKey; key != nil {
			changes.amendmentBytes -= key.retainedBytes
			if key.previous == nil {
				delete(views, key.table)
			} else {
				views[key.table] = key.previous
			}
			continue
		}
		if amendment := history[i].foreignDrop; amendment != nil {
			changes.amendmentBytes -= amendment.retainedBytes
			releaseForeignTriggerPrograms(tx.transactionState, amendment.reservations)
			if amendment.previousState != nil {
				changes.constraintStates[amendment.previousState.name()] = amendment.previousState
			}
			for j, t := range amendment.endpoints {
				if t == nil {
					continue
				}
				if amendment.previous[j] == nil {
					delete(views, t)
				} else {
					views[t] = amendment.previous[j]
				}
			}
			continue
		}
		if amendment := history[i].checkDrop; amendment != nil {
			changes.amendmentBytes -= amendment.retainedBytes
			for _, timing := range []TriggerTiming{BeforeInsert, BeforeUpdate} {
				amendment.table.releaseDeclarationTrigger(tx.transactionState, amendment.declaration.Check.triggerName(timing))
			}
			if amendment.previous == nil {
				delete(views, amendment.table)
			} else {
				views[amendment.table] = amendment.previous
			}
			continue
		}
		if amendment := history[i].column; amendment != nil {
			changes.amendmentBytes -= amendment.retainedBytes
			if amendment.previous == nil {
				delete(views, amendment.table)
			} else {
				views[amendment.table] = amendment.previous
			}
			continue
		}
		if trigger := history[i].statementTrigger; trigger != nil {
			changes.restoreStatementTriggerLocked(trigger)
			continue
		}
		if source := history[i].source; source != nil {
			changes.restoreSourceLocked(source)
			continue
		}
		if state := history[i].constraintState; state != nil {
			changes.amendmentBytes -= state.retainedBytes
			for _, before := range state.previous {
				changes.constraintStates[before.name()] = before
			}
			for _, before := range state.views {
				views[before.table] = before.previous
			}
			continue
		}
		if amendment := history[i].check; amendment != nil {
			delete(changes.constraintStates, amendment.declaration.Check.Id)
			changes.amendmentBytes -= amendment.retainedBytes
			// Replacement programs borrow the predecessor DROP's reservations.
			// Rewind releases only slots acquired by this exact ADD amendment.
			releaseForeignTriggerPrograms(tx.transactionState, amendment.reservations)
			if amendment.previous == nil {
				delete(views, amendment.table)
			} else {
				views[amendment.table] = amendment.previous
			}
			continue
		}
		amendment := history[i].foreign
		if amendment == nil {
			panic("unsupported public declaration history kind")
		}
		delete(changes.constraintStates, amendment.declaration.Foreign.Id)
		changes.amendmentBytes -= amendment.retainedBytes
		releaseForeignTriggerPrograms(tx.transactionState, amendment.reservations)
		for j, t := range amendment.endpoints {
			if t == nil {
				continue
			}
			if before := amendment.previous[j]; before != nil {
				views[t] = before
			} else {
				delete(views, t)
			}
		}
	}
	changes.publishViews(history[:keep], views)
	if names {
		changes.publishNamespaceReservationsLocked()
	}
	if keep == 0 {
		tx.catalogAmendments.Store(nil)
		changes.historyBytes = 0
	} else {
		remaining := append([]catalogDeclarationAmendment(nil), history[:keep]...)
		tx.catalogAmendments.Store(&remaining)
		changes.historyBytes = uint(unsafe.Sizeof(remaining)) + uint(cap(remaining))*uint(unsafe.Sizeof(catalogDeclarationAmendment{}))
	}
}

func (tx *TxContext) validatePublicDeclarations(db *database) error {
	changes := tx.publicCatalogChanges()
	if changes == nil {
		return nil
	}
	if activeReplication(db) != nil {
		return fmt.Errorf("public foreign declaration requires distributed table admission")
	}
	changes.mu.Lock()
	defer changes.mu.Unlock()
	for t, base := range changes.baselines {
		current := db.tables.Get(t.Name)
		if current != t || current.showColumnsSnapshot.Load().metadata.declarations != base.declarations {
			return fmt.Errorf("public declaration conflict: endpoint declaration changed")
		}
	}
	if err := changes.validateTableDropsLocked(); err != nil {
		return err
	}
	if err := changes.validateConstraintStatesLocked(); err != nil {
		return err
	}
	if err := changes.validateSourcesLocked(); err != nil {
		return err
	}
	if err := changes.validateStatementTriggersLocked(); err != nil {
		return err
	}
	if err := changes.validateColumnDefaultsLocked(); err != nil {
		return err
	}
	if err := changes.validateColumnAppendsLocked(); err != nil {
		return err
	}
	if err := changes.validateColumnDeclarationsLocked(); err != nil {
		return err
	}
	if err := changes.validateColumnPropertyRemovalsLocked(); err != nil {
		return err
	}
	// Validate the same ordered program used by publication and restart.
	// Reservation checks remain attached to actual final active additions.
	if actions := tx.publicNativeDeclarations(tx.publicForeignAmendments()); len(actions) > 0 {
		db.projectNativeDeclarations(actions, tx.publicDeclarationViews(), catalogNativeCurrent, catalogForeignEndpointScope{owner: tx.transactionState})
	}
	current := currentForeignAdditions(tx.publicForeignAmendments())
	for _, amendment := range tx.publicForeignAmendments() {
		if amendment.foreign == nil || current[foreignIdentity(amendment.foreign.declaration)] != amendment.foreign {
			continue
		}
		for _, program := range amendment.foreign.programs {
			changes.validateForeignReservation(tx, program)
		}
	}

	if err := tx.validatePublicForeignDrops(db); err != nil {
		return err
	}
	if err := tx.validatePublicCheckDrops(db); err != nil {
		return err
	}
	return tx.validatePublicChecks(db)
}

// The native schema owner prepares all programs and immutable descriptive data
// before the durable decision. Publication executes no trigger body/compiler.
type publicForeignEndpoint struct {
	table                *table
	columns              []*column
	retiredColumns       map[string]bool
	keys                 []uniqueKey
	indexes              []logicalIndexDeclaration
	indexChanged         bool
	keyChanged           bool
	keyBaselineBytes     uint
	checks               []*checkDeclaration
	checkDrops           []*checkDeclaration
	foreignDrops         []catalogForeignDeclaration
	foreign              []foreignKey
	snapshot             *tableShowColumnsSnapshot
	baselineWrapperBytes uint
}
type publicForeignPublication struct {
	tableNames          map[*table]string
	endpoints           []*publicForeignEndpoint
	programs            []foreignKeyTrigger
	changes             *publicCatalogChanges
	checkPayloadBytes   uint
	foreignPayloadBytes uint
	columnPayloadBytes  uint
	retiredForeignBytes uint
	retiredCheckBytes   uint
	keyTransferBytes    uint
	retiredKeyBytes     uint
}

func appendConstraintMetadata(t *table, base *tableShowColumnsSnapshot, additions []foreignKey, checks []*checkDeclaration, version uint64) (*tableShowColumnsSnapshot, uint) {
	// Private views carry the same immutable column/default directory while
	// changing constraints. Do not retain the planner/statistics owner graph.
	var result tableShowColumnsSnapshot
	var metadata tableShowColumnsSnapshotMetadata
	metadata.header = base.metadata.header // inherit only frozen header data; private views keep planner graphs absent
	if version != 0 {
		result, metadata = *base, *base.metadata
	}
	result.metadata = &metadata
	if version == 0 {
		// Keep the same private column/default declaration view while adding
		// constraints; native consumers borrow this directory by point lookup.
		metadata.columnNames = base.metadata.columnNames
		metadata.columnRows = base.metadata.columnRows
		metadata.logicalIndexes, metadata.indexRows = base.metadata.logicalIndexes, base.metadata.indexRows
	}
	rows := t.buildForeignConstraintMetadata(additions).Slice()
	if version == 0 {
		// Pending additions expose their actual validation state. Existing trusted
		// public headers retain their historical compact metadata shape.
		for i, row := range rows {
			if foreignMetadataValue(row, "Trusted").IsNil() {
				fields := append(row.Slice(), scm.NewString("Enabled"), scm.NewBool(true), scm.NewString("Trusted"), scm.NewBool(true))
				rows[i] = scm.NewSlice(fields)
			}
		}
	}
	old := base.nativeConstraints().Slice()
	all := append(append([]scm.Scmer(nil), old[3].Slice()...), rows...)
	constraints := append([]scm.Scmer(nil), old...)
	constraints[3] = scm.NewSlice(all)
	var checkRows []scm.Scmer
	var newCheckRows []scm.Scmer
	if len(checks) != 0 {
		newCheckRows = checkConstraintMetadata(checks, version == 0).Slice()
		if len(old) == 6 {
			checkRows = append([]scm.Scmer(nil), old[5].Slice()...)
		}
		checkRows = append(checkRows, newCheckRows...)
		if len(constraints) == 4 {
			constraints = append(constraints, scm.NewString("Checks"), scm.NewSlice(checkRows))
		} else {
			constraints[5] = scm.NewSlice(checkRows)
		}
	}
	metadata.constraints = scm.NewSlice(constraints)
	metadata.storageConstraints = metadata.constraints
	metadata.foreignByID = buildForeignMetadataDirectory(metadata.constraints)
	declarations := append([]scm.Scmer(nil), base.metadata.declarations.Slice()...)
	declarations[3] = metadata.constraints
	metadata.declarations = scm.NewSlice(declarations)
	if version != 0 {
		previous, previousMetadata := *base, *base.metadata
		previous.metadata = &previousMetadata
		previousMetadata.catalogVersion = 0
		previousMetadata.catalogPrevious = nil
		metadata.catalogVersion = version
		metadata.catalogPrevious = &previous
	}
	bytes := foreignMetadataContainers(&result, rows, all, declarations)
	bytes += uint(cap(checkRows)) * uint(unsafe.Sizeof(scm.Scmer{}))
	for _, row := range newCheckRows {
		bytes += uint(cap(row.Slice())+cap(row.Slice()[3].Slice())) * uint(unsafe.Sizeof(scm.Scmer{}))
	}
	if version != 0 {
		bytes += uint(unsafe.Sizeof(tableShowColumnsSnapshot{})) + uint(unsafe.Sizeof(tableShowColumnsSnapshotMetadata{}))
	}
	return &result, bytes
}

func (db *database) preparePublicConstraintPublication(checks []catalogCheckDeclaration, defaults []catalogColumnDefaultDeclaration, columns []catalogColumnDeclaration, appends []catalogColumnAppend, properties []catalogColumnPropertyRemoval, drops []catalogCheckDeclaration, nativeDeclarations []catalogNativeDeclaration, version uint64, programs map[string][]foreignKeyTrigger, changes *publicCatalogChanges) *publicForeignPublication {
	var declarations, foreignDrops []catalogForeignDeclaration
	var keyProjection map[*table][]uniqueKey
	var indexProjection map[*table][]logicalIndexDeclaration
	var propertyProjection map[*table][]*column
	var tableNames map[*table]string
	if len(nativeDeclarations) > 0 {
		projection := db.projectNativeDeclarations(nativeDeclarations, (&TxContext{transactionState: changes.owner}).publicDeclarationViews(), catalogNativeCurrent, catalogForeignEndpointScope{owner: changes.owner})
		declarations, foreignDrops, keyProjection, propertyProjection = projection.foreignAdds, projection.foreignDrops, projection.keys, projection.propertyColumns
		tableNames = projection.tableNames
		indexProjection = projection.indexes
	}
	publication := &publicForeignPublication{changes: changes, tableNames: tableNames}
	endpoints := make(map[*table]*publicForeignEndpoint)
	additions := make(map[*table][]foreignKey)
	for _, declaration := range foreignDrops {
		validateCatalogForeignDrop(db, declaration, catalogForeignEndpointScope{owner: changes.owner})
		fk := declaration.Foreign
		for _, t := range foreignEndpointTables(db.tables.Get(fk.Tbl1), db.tables.Get(fk.Tbl2)) {
			endpoint := endpoints[t]
			if endpoint == nil {
				endpoint = &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
				endpoints[t] = endpoint
				publication.endpoints = append(publication.endpoints, endpoint)
			}
			endpoint.foreignDrops = append(endpoint.foreignDrops, declaration)
			endpoint.foreign = slices.DeleteFunc(endpoint.foreign, func(current foreignKey) bool {
				return current.Id == fk.Id && current.Tbl1 == fk.Tbl1 && current.Tbl2 == fk.Tbl2
			})
		}
	}
	for _, declaration := range declarations {
		validateCatalogForeign(db, declaration, keyProjection, (&TxContext{transactionState: changes.owner}).publicDeclarationViews(), catalogForeignEndpointScope{owner: changes.owner}, nil)
		fk := declaration.Foreign
		publication.foreignPayloadBytes += fk.payloadFootprint
		child, parent := db.tables.Get(fk.Tbl1), db.tables.Get(fk.Tbl2)
		if !fk.Disabled {
			publication.programs = append(publication.programs, programs[fk.Id]...)
		}
		for _, t := range foreignEndpointTables(child, parent) {
			endpoint := endpoints[t]
			if endpoint == nil {
				endpoint = &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
				endpoints[t] = endpoint
				publication.endpoints = append(publication.endpoints, endpoint)
			}
			key := fk
			if t != child {
				key = sharedForeignMirror(key)
			}
			endpoint.foreign = append(endpoint.foreign, key)
			additions[t] = append(additions[t], fk)
		}
	}
	checkAdditions := make(map[*table][]*checkDeclaration)
	for _, declaration := range checks {
		t := db.tables.Get(declaration.Table)
		var names *tableColumnNamesSnapshot
		if view := changes.views.Load().tables[t]; view != nil {
			names = view.metadata.columnNames
		}
		validateCatalogCheck(db, declaration, names)
		endpoint := endpoints[t]
		if endpoint == nil {
			endpoint = &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
		endpoint.checks = append(endpoint.checks, declaration.Check)
		checkAdditions[t] = append(checkAdditions[t], declaration.Check)
		publication.checkPayloadBytes += declaration.Check.payloadFootprint
		publication.programs = append(publication.programs, programs[declaration.Check.Id]...)
	}
	for _, declaration := range drops {
		t, definition := validateCatalogCheckDrop(db, declaration)
		endpoint := endpoints[t]
		if endpoint == nil {
			endpoint = &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
		endpoint.checkDrops = append(endpoint.checkDrops, definition)
		kept := make([]*checkDeclaration, 0, len(endpoint.checks))
		for _, check := range endpoint.checks {
			if check != definition {
				kept = append(kept, check)
			}
		}
		endpoint.checks = kept
	}
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		for _, entry := range *history {
			if entry.foreignDrop != nil {
				publication.retiredForeignBytes += entry.foreignDrop.retiredBytes
			}
			if entry.checkDrop != nil {
				publication.retiredCheckBytes += entry.checkDrop.retiredBytes
			}
		}
	}
	for _, declaration := range defaults {
		t := validateCatalogColumnDefault(db, declaration, changes.views.Load().tables)
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	var lastKeys map[*table]map[string]*catalogPublicKeyAmendment
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		lastKeys = lastPublicKeyAmendments(*history)
	}
	for t, keys := range keyProjection {
		endpoint := endpoints[t]
		if endpoint == nil {
			endpoint = &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
		endpoint.keys, endpoint.keyChanged = keys, true
		if indexes, ok := indexProjection[t]; ok {
			endpoint.indexes, endpoint.indexChanged = indexes, true
			for _, old := range t.LogicalIndexes {
				at := logicalIndexPosition(indexes, old.Name)
				if at < 0 || !sameLogicalIndex(old, indexes[at]) {
					publication.retiredKeyBytes += old.memory()
				}
			}
			for _, index := range indexes {
				if a := lastKeys[t][scm.CaseFoldKey(index.Name)]; a != nil && a.index != nil && a.operation == "add" && sameLogicalIndex(index, a.index.Index) {
					publication.keyTransferBytes += index.memory()
				}
			}
		}
		publication.retiredKeyBytes += retiredUniquePayloads(t.Unique, keys)
		publication.keyTransferBytes += publicUniqueTransfer(lastKeys[t], keys)
	}
	for _, declaration := range columns {
		t, _ := validateCatalogColumnDeclaration(db, declaration)
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	for t := range propertyProjection {
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	for _, declaration := range properties {
		t, _ := validateCatalogColumnPropertyRemoval(db, declaration, false)
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	for _, d := range appends {
		t := db.tables.Get(d.Table)
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	var columnInputs map[*table]storedColumnPublicationInput
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		columnInputs = publicStoredColumnInputs(*history)
	}
	// Name-only neighbor amendments have no durable declaration of their own,
	// but their leased descriptions must publish with the renamed endpoint.
	for t := range columnInputs {
		if endpoints[t] == nil {
			endpoint := &publicForeignEndpoint{table: t, checks: append([]*checkDeclaration(nil), t.Checks...), foreign: append([]foreignKey(nil), t.Foreign...), baselineWrapperBytes: changes.baselines[t].wrapperBytes}
			endpoints[t] = endpoint
			publication.endpoints = append(publication.endpoints, endpoint)
		}
	}
	bytes := uint(unsafe.Sizeof(*publication)) + uint(cap(publication.endpoints))*uint(unsafe.Sizeof((*publicForeignEndpoint)(nil)))
	bytes += uint(cap(publication.programs)) * uint(unsafe.Sizeof(foreignKeyTrigger{}))
	for _, endpoint := range publication.endpoints {
		var snapshotBytes uint
		original := endpoint.table.showColumnsSnapshot.Load()
		base := original
		for _, declaration := range endpoint.foreignDrops {
			var removalBytes uint
			base, removalBytes = removeForeignDropMetadata(endpoint.table, base, declaration.Foreign, true)
			snapshotBytes += removalBytes
		}
		for _, definition := range endpoint.checkDrops {
			var removalBytes uint
			base, removalBytes = removeCheckMetadata(base, definition.Id, true)
			snapshotBytes += removalBytes
		}
		var finalBytes uint
		endpoint.snapshot, finalBytes = appendConstraintMetadata(endpoint.table, base, additions[endpoint.table], checkAdditions[endpoint.table], version)
		snapshotBytes += finalBytes
		if len(endpoint.foreignDrops) > 0 || len(endpoint.checkDrops) > 0 {
			// The single public version must fall back to the actual predecessor,
			// never to an intermediate private removal projection.
			previous, metadata := *original, *original.metadata
			previous.metadata = &metadata
			metadata.catalogVersion, metadata.catalogPrevious = 0, nil
			endpoint.snapshot.metadata.catalogPrevious = &previous
		}
		if endpoint.keyChanged {
			var keyBytes uint
			endpoint.snapshot, keyBytes = replaceUniqueMetadata(endpoint.snapshot, endpoint.keys, true)
			snapshotBytes += keyBytes
		}
		if endpoint.indexChanged {
			var owned uint
			endpoint.snapshot, owned = replaceLogicalIndexMetadata(endpoint.snapshot, endpoint.indexes)
			snapshotBytes += owned
		}
		if input := columnInputs[endpoint.table]; input.columns != nil {
			var columnBytes uint
			endpoint.columns = input.columns
			if history := changes.owner.catalogAmendments.Load(); history != nil {
				for _, entry := range *history {
					if a := entry.column; a != nil && a.table == endpoint.table && a.drop != nil {
						if endpoint.retiredColumns == nil {
							endpoint.retiredColumns = maps.Clone(endpoint.table.DroppedColumns)
						}
						endpoint.retiredColumns[a.drop.Storage] = true
					}
				}
			}
			endpoint.snapshot, columnBytes = replaceStoredColumnMetadata(endpoint.table, endpoint.snapshot, input.columns, nil)
			snapshotBytes += columnBytes
			publication.columnPayloadBytes += input.payloadBytes
		}
		// Prepare the header with this same native endpoint snapshot BEFORE decision.
		var header *schemaMetadataHeader
		if original.metadata.header != nil {
			copy := *original.metadata.header
			header = &copy
		} else {
			header = endpoint.table.schemaMetadataHeader()
		}
		keys := header.unique
		if endpoint.keyChanged {
			keys = endpoint.keys
		}
		header.unique = metadataUniqueHeaders(keys)
		header.foreign = metadataForeignHeaders(endpoint.foreign)
		endpoint.snapshot.metadata.header = header
		snapshotBytes += metadataHeaderContainerBytes(header)
		bytes += columnRetirementMapBytes(endpoint.retiredColumns)
		bytes += uint(unsafe.Sizeof(*endpoint)) + uint(cap(endpoint.foreign))*uint(unsafe.Sizeof(foreignKey{})) + uint(cap(endpoint.keys))*uint(unsafe.Sizeof(uniqueKey{})) + uint(cap(endpoint.indexes))*uint(unsafe.Sizeof(logicalIndexDeclaration{})) + uint(cap(endpoint.checks)+cap(endpoint.checkDrops))*uint(unsafe.Sizeof((*checkDeclaration)(nil))) + uint(cap(endpoint.foreignDrops))*uint(unsafe.Sizeof(catalogForeignDeclaration{})) + snapshotBytes
	}
	bytes += publication.projectNameMetadata()
	publication.retainKeyBaselineContainers()
	// Native decision preparation has drained construction. This retains the
	// actual publication containers until resource Close, not a temporary map.
	changes.publication = publication
	changes.memory.publicationBytes.Store(uint64(bytes))
	return publication
}

func (publication *publicForeignPublication) apply() {
	for t, value := range publication.tableNames {
		name := value
		t.invalidateSourceTriggerBindings()
		t.publishedName.Store(&name)
	}
	for _, endpoint := range publication.endpoints {
		if endpoint.columns != nil {
			if !sameTriggerColumns(endpoint.table.columnDeclarations(), endpoint.columns) {
				endpoint.table.invalidateSourceTriggerBindings()
			}
			endpoint.table.Columns = endpoint.columns
			if endpoint.retiredColumns != nil {
				endpoint.table.DroppedColumns = endpoint.retiredColumns
				publication.changes.memory.publicationBytes.Add(^uint64(columnRetirementMapBytes(endpoint.retiredColumns) - 1))
			}
			endpoint.table.columnNamesSnapshot.Store(endpoint.snapshot.metadata.columnNames)
		}
		for _, declaration := range endpoint.foreignDrops {
			fk := declaration.Foreign
			// The complete drop has one publication owner; remove both sets once.
			if endpoint.table.Name == fk.Tbl1 {
				removeFKTriggers(endpoint.table, publication.changes.db.tables.Get(fk.Tbl2), fk)
			}
		}
		if endpoint.indexChanged {
			endpoint.table.LogicalIndexes = endpoint.indexes
		}
		if endpoint.keyChanged {
			endpoint.table.Unique = endpoint.keys
		}
		endpoint.table.Foreign = endpoint.foreign
		endpoint.table.Checks = endpoint.checks
		for _, definition := range endpoint.checkDrops {
			endpoint.table.removeCheckHeaders(definition)
		}
		endpoint.table.refreshForeignMemoryLocked()
		endpoint.table.refreshCheckMemoryLocked()
	}
	publication.changes.memory.transferredForeignBytes.Add(uint64(publication.foreignPayloadBytes))
	publication.changes.memory.transferredCheckBytes.Add(uint64(publication.checkPayloadBytes))
	publication.changes.memory.retiredForeignBytes.Store(uint64(publication.retiredForeignBytes))
	publication.changes.memory.retiredCheckBytes.Store(uint64(publication.retiredCheckBytes))
	publication.changes.memory.transferredColumnBytes.Add(uint64(publication.columnPayloadBytes))
	publication.changes.memory.transferredKeyBytes.Add(uint64(publication.keyTransferBytes))
	publication.changes.memory.retiredKeyBytes.Store(uint64(publication.retiredKeyBytes))
	// Preserve user/runtime cache triggers registered concurrently with native
	// preparation. Only these already-compiled FK programs are added.
	for _, program := range publication.programs {
		program.table.mu.Lock()
		// Every name is reserved through this accepted native decision. Public
		// and system publishers cannot acquire it after prepare; publication
		// performs no newly failing declaration check after durable acceptance.
		program.table.insertTriggerLocked(program.trigger)
		publication.changes.memory.transferredProgramBytes.Add(uint64(constraintProgramBytes(program.trigger)))
		program.table.mu.Unlock()
	}
	for _, endpoint := range publication.endpoints {
		endpoint.table.showColumnsSnapshot.Store(endpoint.snapshot)
		endpoint.table.publishSchemaMetadata()
		endpoint.table.publishPlannerStatsToken()
	}
}

// Reservations use the same endpoint admission lease as historical validation.
// A failed batch releases its prefix; accepted names live in the amendment
// history until savepoint restoration or transaction resource retirement.
func reserveForeignTriggerPrograms(transaction *transactionState, programs []foreignKeyTrigger) (release func()) {
	var reserved []foreignKeyTrigger
	accepted := false
	defer func() {
		if !accepted {
			releaseForeignTriggerPrograms(transaction, reserved)
		}
	}()
	for _, program := range programs {
		program.table.reserveDeclarationTrigger(transaction, program.trigger.Name, false)
		reserved = append(reserved, program)
	}
	accepted = true
	return func() { releaseForeignTriggerPrograms(transaction, reserved) }
}

func releaseForeignTriggerPrograms(transaction *transactionState, programs []foreignKeyTrigger) {
	for _, program := range programs {
		program.table.releaseDeclarationTrigger(transaction, program.trigger.Name)
	}
}

func (publication *publicForeignPublication) retirePrevious() {
	// This runs only AFTER the durable version is visible. Subsequent retries
	// skip apply at that version, while crash replay uses the durable record.
	// References now owned by the real table must no longer be kept/charged by
	// this private publication. History still retains its own distinct wrappers.
	var baselineBytes uint
	for _, endpoint := range publication.endpoints {
		for {
			current := endpoint.table.showColumnsSnapshot.Load()
			if current.metadata.catalogPrevious == nil {
				break
			}
			replacement, metadata := *current, *current.metadata
			replacement.metadata = &metadata
			metadata.catalogVersion = 0
			metadata.catalogPrevious = nil
			if endpoint.table.showColumnsSnapshot.CompareAndSwap(current, &replacement) {
				break
			}
		}
		endpoint.snapshot = nil
		endpoint.columns = nil
		endpoint.retiredColumns = nil
		endpoint.keys = nil
		endpoint.indexes = nil
		endpoint.foreign = nil
		endpoint.checks = nil
		endpoint.checkDrops = nil
		endpoint.foreignDrops = nil
		baselineBytes += endpoint.baselineWrapperBytes + endpoint.keyBaselineBytes
	}
	clear(publication.programs)
	publication.programs = nil
	bytes := uint(unsafe.Sizeof(*publication)) + uint(cap(publication.endpoints))*uint(unsafe.Sizeof((*publicForeignEndpoint)(nil)))
	bytes += uint(len(publication.endpoints)) * uint(unsafe.Sizeof(publicForeignEndpoint{}))
	publication.changes.memory.publicationBytes.Store(uint64(bytes))
	publication.changes.memory.baselineWrapperBytes.Store(uint64(baselineBytes))
}

// Recovery constructs declarations before ordinary loader initialization. System
// programs and SHOW metadata are rebuilt by that loader after all rows/tables
// have their existing native back-references restored.
func (db *database) recoverPublicForeignDeclarations(declarations []catalogForeignDeclaration, scope catalogForeignEndpointScope) {
	for _, declaration := range declarations {
		validateCatalogForeign(db, declaration, nil, nil, scope, nil)
		fk := declaration.Foreign
		child, parent := db.tables.Get(fk.Tbl1), db.tables.Get(fk.Tbl2)
		child.Foreign = append(child.Foreign, fk)
		child.refreshForeignMemoryLocked()
		if parent != child {
			parent.Foreign = append(parent.Foreign, sharedForeignMirror(fk))
			parent.refreshForeignMemoryLocked()
		}
	}
}

func (t *table) catalogVisibleMetadata() *tableShowColumnsSnapshot {
	snapshot := t.showColumnsSnapshot.Load()
	if snapshot != nil && snapshot.metadata.catalogPrevious != nil && t.schema.catalogView().version < snapshot.metadata.catalogVersion {
		return snapshot.metadata.catalogPrevious
	}
	return snapshot
}

// The native declaration selector owns the canonical base and its original-T
// descriptive CHECK-state overlay. A producer may pin the base BEFORE that
// overlay; ordinary metadata callers pass nil and retain their existing view.
func (t *table) declarationMetadataForTx(tx *TxContext, expectedBase *tableShowColumnsSnapshot) *tableShowColumnsSnapshot {
	t.requireCatalogDataVisibility(tx)
	if tx != nil {
		if layout := tx.scopedRelationLayout(t); layout != nil {
			if expectedBase != nil {
				panic("native creation source lost its selected declaration cut")
			}
			return layout.view
		}
	}
	snapshot := t.catalogVisibleMetadata()
	// A native source pins its canonical declaration cut, not a freshly
	// allocated descriptive overlay. Statistics-only wrapper replacements
	// may share this SAME declaration vector and actual column directory.
	if expectedBase != nil && (snapshot == nil || snapshot.metadata.declarations != expectedBase.metadata.declarations ||
		snapshot.metadata.columnNames != expectedBase.metadata.columnNames) {
		panic("native creation source lost its selected declaration cut")
	}
	if tx != nil && tx.hasSchemaWriter(t.schema) {
		updates := make(map[string]*catalogConstraintState)
		for definition, state := range tx.schemaCheckStates(t) {
			if !state.enabled || !state.trusted {
				updates[definition.Id] = &catalogConstraintState{enabled: state.enabled, trusted: state.trusted}
			}
		}
		if len(updates) != 0 {
			snapshot, _ = replaceConstraintStateMetadata(snapshot, updates)
		}
	}
	return snapshot
}

// Existing and staged outbound references form one native dependency graph.
// The bounded first profile does not claim recursive cascade execution.
func catalogForeignCycle(db *database, pending map[catalogForeignIdentity]*catalogForeignAmendment, child, parent string) bool {
	// The caller has already admitted only RESTRICT/RESTRICT for this case.
	// It is not a recursive cascade edge; ordinary multi-table cycles retain
	// their existing graph rejection below.
	if child == parent {
		return false
	}
	visited := make(map[string]bool)
	var reaches func(string) bool
	reaches = func(name string) bool {
		if name == child {
			return true
		}
		if visited[name] {
			return false
		}
		visited[name] = true
		if t := db.tables.Get(name); t != nil {
			for _, fk := range t.Foreign {
				_, changed := pending[db.storedForeignIdentity(fk)]
				if fk.Tbl1 == name && !changed && reaches(fk.Tbl2) {
					return true
				}
			}
		}
		for _, amendment := range pending {
			if amendment == nil {
				continue
			}
			declaration := amendment.declaration
			if declaration.Foreign.Tbl1 == name && reaches(declaration.Foreign.Tbl2) {
				return true
			}
		}
		return false
	}
	return reaches(parent)
}

func (tx *TxContext) publicConstraintPrograms() map[string][]foreignKeyTrigger {
	history := tx.publicForeignAmendments()
	current := currentForeignAdditions(history)
	programs := make(map[string][]foreignKeyTrigger, len(history))
	for _, amendment := range history {
		if amendment.foreign != nil && current[foreignIdentity(amendment.foreign.declaration)] == amendment.foreign {
			programs[amendment.foreign.declaration.Foreign.Id] = amendment.foreign.programs
		}
		if amendment.check != nil {
			programs[amendment.check.declaration.Check.Id] = amendment.check.programs
		}
	}
	return programs
}

// Expected column facts are a bounded native declaration precondition supplied
// by a frontend. All fields are opaque storage declarations, not SQL policies.
type foreignColumnExpectation struct {
	name       string
	typ        string
	dimensions []int64
	collation  string
	nullable   bool
	computed   bool
}
type foreignDeclarationExpectations struct {
	child  []foreignColumnExpectation
	parent []foreignColumnExpectation
}

func decodeForeignOptions(value scm.Scmer) (*foreignDeclarationExpectations, bool) {
	if !value.IsSlice() || len(value.Slice())%2 != 0 {
		panic("foreign declaration options require key/value pairs")
	}
	validateExisting := true
	result := &foreignDeclarationExpectations{}
	seen := make(map[string]bool, 2)
	options := value.Slice()
	for i := 0; i < len(options); i += 2 {
		if !options[i].IsString() {
			panic("invalid foreign declaration options")
		}
		key := options[i].String()
		if key == "validate_existing" {
			if seen[key] || !options[i+1].IsBool() {
				panic("invalid foreign historical-validation option")
			}
			seen[key] = true
			validateExisting = options[i+1].Bool()
			continue
		}
		if !options[i+1].IsSlice() {
			panic("invalid foreign declaration options")
		}
		if (key != "expected_child" && key != "expected_parent") || seen[key] {
			panic("invalid foreign declaration expected endpoint")
		}
		seen[key] = true
		rows := options[i+1].Slice()
		facts := make([]foreignColumnExpectation, len(rows))
		for j, row := range rows {
			if !row.IsSlice() || len(row.Slice()) != 6 {
				panic("foreign expected column requires six declaration fields")
			}
			fields := row.Slice()
			if !fields[0].IsString() || !fields[1].IsString() || !fields[2].IsSlice() || !fields[3].IsString() || !fields[4].IsBool() || !fields[5].IsBool() {
				panic("invalid foreign expected column declaration fields")
			}
			dimensions := make([]int64, len(fields[2].Slice()))
			for k, dimension := range fields[2].Slice() {
				if !dimension.IsInt() {
					panic("foreign expected column dimensions must be integers")
				}
				dimensions[k] = dimension.Int()
			}
			facts[j] = foreignColumnExpectation{fields[0].String(), fields[1].String(), dimensions, fields[3].String(), fields[4].Bool(), fields[5].Bool()}
		}
		if key == "expected_child" {
			result.child = facts
		} else {
			result.parent = facts
		}
	}
	if seen["expected_child"] != seen["expected_parent"] {
		panic("foreign declaration options require both expected endpoint declarations")
	}
	if !seen["expected_child"] {
		result = nil
	}
	return result, validateExisting
}
func (expected *foreignDeclarationExpectations) validate(child, parent *table, fk foreignKey, views map[*table]*tableShowColumnsSnapshot) {
	for endpoint, t := range []*table{child, parent} {
		facts, names := expected.child, fk.Cols1
		if endpoint == 1 {
			facts, names = expected.parent, fk.Cols2
		}
		if len(facts) != len(names) {
			panic("foreign expected column count does not match its declaration")
		}
		for i, fact := range facts {
			if fact.name != names[i] {
				panic("foreign expected column name does not match its declaration")
			}
			current := catalogColumnInView(t, fact.name, views, nil)
			if current == nil || current.Typ != fact.typ || current.Collation != fact.collation || current.AllowNull != fact.nullable || isRuntimeComputedColumn(current) != fact.computed || len(current.Typdimensions) != len(fact.dimensions) {
				panic("foreign endpoint declaration changed before staging")
			}
			for j, dimension := range current.Typdimensions {
				if int64(dimension) != fact.dimensions[j] {
					panic("foreign endpoint declaration changed before staging")
				}
			}
		}
	}
}
