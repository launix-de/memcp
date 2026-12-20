/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// Pending FK/CHECK state belongs to its original unpublished addition.
// Committed FKs use the same native history's exact retirement/redeclaration
// owner; all endpoints stay leased through the original transaction decision.
// CHECK transitions retain their pending-only profile. The accepted FK state
// selects enforcement, including absence of programs when disabled.
type catalogConstraintState struct {
	addition *catalogForeignAmendment
	check    *catalogCheckAmendment
	enabled  bool
	trusted  bool
}

type catalogConstraintStateView struct {
	table    *table
	previous *tableShowColumnsSnapshot
}

type catalogConstraintStateAmendment struct {
	previous      []*catalogConstraintState
	current       []*catalogConstraintState
	views         []catalogConstraintStateView
	retainedBytes uint
}

func (tx *TxContext) stageConstraintState(child *table, names []string, all, enabled, validate bool) bool {
	if tx == nil || tx.State != TxActive || tx.decisionStarted || validate && !enabled {
		panic("invalid native constraint state request")
	}
	tx.readSchema(child.schema, schemaReadDefinitions, nil, nil)
	resolved := constraintStateNames(child.declarationMetadataForTx(tx, nil), names, all)
	type target struct {
		before, after foreignKey
		parent        *table
		programs      []foreignKeyTrigger
	}
	var targets []target
	var checkNames []string
	endpoints := []*table{child}
	seen := make(map[string]bool)
	for _, name := range resolved {
		folded := scm.CaseFoldKey(name)
		if seen[folded] {
			panic("duplicate native constraint state target: " + name)
		}
		seen[folded] = true
		found := false
		for _, fk := range child.Foreign {
			if fk.Tbl1 != child.Name || !strings.EqualFold(fk.Id, name) {
				continue
			}
			if found {
				panic("foreign state has ambiguous native predecessors")
			}
			parent := child.schema.tables.Get(fk.Tbl2)
			if parent == nil {
				panic("foreign state lost its parent endpoint")
			}
			after := fk
			after.Disabled, after.Untrusted = !enabled, fk.Untrusted || !enabled
			if enabled && validate {
				after.Untrusted = false
			}
			targets = append(targets, target{before: fk, after: after, parent: parent})
			if !slices.Contains(endpoints, parent) {
				endpoints = append(endpoints, parent)
			}
			found = true
		}
		if !found {
			checkNames = append(checkNames, name)
		}
	}
	return schemaMutation(tx, endpoints, schemaMutationSystemPrograms, func(tx *TxContext) bool {
		db := child.schema
		for _, endpoint := range endpoints {
			tx.requireDeclarationEndpoint(endpoint, maintenanceAlter)
		}
		// The complete mixed cohort is prepared before any FK or CHECK effect.
		applyChecks := tx.prepareSchemaCheckStates(child, checkNames, enabled, validate)
		var oldPrograms, programs []foreignKeyTrigger
		for i := range targets {
			current := &targets[i]
			validateCatalogForeignDrop(db, catalogForeignDeclaration{child.RuntimeIdentity, current.parent.RuntimeIdentity, current.before}, catalogForeignEndpointScope{owner: tx.transactionState})
			if enabled && validate {
				validateExistingForeignRows(tx, child, current.before, newForeignKeyLookup(current.parent, current.before.Cols2), tx.claimSchemaNativeInput(current.parent))
			}
			current.programs = buildFKTriggers(db, child, current.parent, current.after)
			captureForeignProgramFootprints(current.programs)
			oldPrograms = append(oldPrograms, foreignDropPrograms(child, current.parent, current.before)...)
			programs = append(programs, current.programs...)
		}
		// A generated system program can replace only its exact predecessor. User
		// headers, unrelated system headers and retained declaration readers reject
		// the whole cohort while all work remains private.
		for _, endpoint := range endpoints {
			func() {
				endpoint.mu.Lock()
				defer endpoint.mu.Unlock()
				tx.requireSchemaSystemProgramMutation(endpoint)
				for _, old := range oldPrograms {
					if old.table != endpoint {
						continue
					}
					found := false
					for _, header := range endpoint.Triggers {
						if header.Name == old.trigger.Name {
							if !header.IsSystem || header.Timing != old.trigger.Timing {
								panic("foreign state predecessor program changed")
							}
							found = true
						}
					}
					if !found {
						panic("foreign state predecessor program is missing")
					}
				}
				for _, proposed := range programs {
					if proposed.table != endpoint {
						continue
					}
					for _, header := range endpoint.Triggers {
						if header.Name != proposed.trigger.Name {
							continue
						}
						exact := false
						for _, old := range oldPrograms {
							exact = exact || old.table == endpoint && old.trigger.Name == header.Name && old.trigger.Timing == header.Timing && header.IsSystem
						}
						if !exact {
							panic("foreign state conflicts with an existing trigger")
						}
					}
				}
			}()
		}
		applyChecks()
		access := db.GetWrite(tx)
		defer access.Release()
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		for _, current := range targets {
			validateCatalogForeignDrop(db, catalogForeignDeclaration{child.RuntimeIdentity, current.parent.RuntimeIdentity, current.before}, catalogForeignEndpointScope{owner: tx.transactionState})
		}
		for _, current := range targets {
			removeFKTriggers(child, current.parent, current.before)
			child.Foreign = append([]foreignKey(nil), child.Foreign...)
			removeForeignMetadata(child, current.before)
			if current.parent != child {
				current.parent.Foreign = append([]foreignKey(nil), current.parent.Foreign...)
				removeForeignMetadata(current.parent, current.before)
			}
			child.Foreign = append(child.Foreign, current.after)
			if current.parent != child {
				current.parent.Foreign = append(current.parent.Foreign, sharedForeignMirror(current.after))
			}
		}
		func() {
			unlock := lockForeignTriggerTables(programs)
			defer unlock()
			for _, program := range programs {
				program.table.insertTriggerLocked(program.trigger)
			}
		}()
		for _, endpoint := range endpoints {
			endpoint.publishShowColumnsSnapshot(true)
		}
		tx.noteStatementMutation(child)
		locked = false
		db.saveLockedAndUnlock(tx, child.schemaSaveMode(), endpoints...)
		return true
	})
}

func (changes *publicCatalogChanges) stageConstraintState(tx *TxContext, child *table, names []string, all, enabled, validate bool) bool {
	if changes.owner != tx.transactionState || changes.db != child.schema || tx.coordinator != nil {
		panic("foreign state requires its original native catalog owner")
	}
	// Resolve committed versus pending membership at the same existing header
	// owner. The selected stage repeats the complete proof before any effects.
	resolved, committed := func() ([]string, bool) {
		changes.mu.Lock()
		defer changes.mu.Unlock()
		return changes.constraintStateTargetsLocked(tx, child, names, all)
	}()
	if !all {
		names = resolved
	}
	if committed {
		return changes.stageCommittedForeignState(tx, child, names, all, enabled, validate)
	}
	return changes.stagePendingConstraintState(tx, child, names, all, enabled, validate)
}

func (changes *publicCatalogChanges) stagePendingConstraintState(tx *TxContext, child *table, names []string, all, enabled, validate bool) bool {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	defer changes.refreshMemoryLocked()
	db := changes.db
	var targets []*catalogConstraintState
	var lookups []*foreignKeyLookup
	func() {
		access := db.GetWrite(tx)
		defer access.Release()
		db.schemalock.RLock()
		defer db.schemalock.RUnlock()
		requireTableMaintenance(db.Name, child.Name, maintenanceAlter)
		if GetDatabase(db.Name) != db || activeReplication(db) != nil || db.tables.Get(child.Name) != child {
			panic("foreign state lost its native endpoint owner")
		}
		// Resolve ALL against the complete actual child-owned native declaration
		// directory, including committed rows. Incoming parent mirrors are not owned
		// constraints. A committed/unknown target rejects the WHOLE operation.
		if all {
			snapshot := child.declarationMetadataForTx(tx, nil)
			constraints := snapshot.nativeConstraints().Slice()
			if (len(constraints) != 4 && len(constraints) != 6) || constraints[0].String() != "Unique" || constraints[2].String() != "ForeignKeys" || len(constraints) == 6 && constraints[4].String() != "Checks" {
				panic("foreign state ALL requires a complete supported constraint directory")
			}
			for _, row := range constraints[3].Slice() {
				if foreignMetadataValue(row, "Role").String() == "referencing" {
					names = append(names, foreignMetadataValue(row, "Id").String())
				}
			}
			if len(constraints) == 6 {
				for _, row := range constraints[5].Slice() {
					names = append(names, foreignMetadataValue(row, "Id").String())
				}
			}
		}
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			pending := changes.constraintStates[name]
			if seen[name] || pending == nil || !pending.owns(child) {
				panic("foreign state target is not an owned pending declaration: " + name)
			}
			seen[name] = true
			targets = append(targets, pending)
		}
		changes.validateConstraintStateEndpointsLocked(tx)
		for _, target := range targets {
			target.validate(db, tx.publicUniqueKeys(), tx.publicDeclarationViews(), catalogForeignEndpointScope{owner: tx.transactionState})
			var lookup *foreignKeyLookup
			if target.addition != nil {
				declaration := target.addition.declaration
				lookup = newForeignKeyLookup(db.tables.Get(declaration.Foreign.Tbl2), declaration.Foreign.Cols2)
			}
			lookups = append(lookups, lookup)
		}
	}()
	// Endpoint declaration leases already exclude DML/maintenance through Close.
	// The existing streaming scan releases its physical reader lock before this
	// nonmutating callback; no SQL query, row bag or secondary executor is used.
	if validate {
		for i, target := range targets {
			if target.addition != nil {
				validateExistingForeignRows(tx, child, target.addition.declaration.Foreign, lookups[i], changes.leases[lookups[i].table])
			} else {
				validateExistingCheckRows(tx, child, target.check.declaration.Check, target.check.programs[0].trigger.Func)
			}
		}
	}
	if len(targets) == 0 {
		return true
	}
	amendment := &catalogConstraintStateAmendment{}
	updates := make(map[string]*catalogConstraintState, len(targets))
	endpoints := make(map[*table]bool)
	for _, before := range targets {
		current := &catalogConstraintState{addition: before.addition, check: before.check, enabled: enabled, trusted: before.trusted && enabled}
		if !enabled {
			current.trusted = false
		}
		if validate {
			current.trusted = true
		}
		amendment.previous = append(amendment.previous, before)
		amendment.current = append(amendment.current, current)
		updates[before.name()] = current
		for _, table := range before.endpoints() {
			if table != nil {
				endpoints[table] = true
			}
		}
	}
	views := maps.Clone(changes.views.Load().tables)
	amendment.retainedBytes = uint(unsafe.Sizeof(*amendment))
	for table := range endpoints {
		previous := views[table]
		if previous == nil {
			panic("pending foreign state lost its private endpoint view")
		}
		amendment.views = append(amendment.views, catalogConstraintStateView{table: table, previous: previous})
		var bytes uint
		views[table], bytes = replaceConstraintStateMetadata(previous, updates)
		amendment.retainedBytes += bytes
	}
	amendment.retainedBytes += uint(cap(amendment.previous)+cap(amendment.current)) * uint(unsafe.Sizeof((*catalogConstraintState)(nil)))
	amendment.retainedBytes += uint(len(amendment.current)) * uint(unsafe.Sizeof(catalogConstraintState{}))
	amendment.retainedBytes += uint(cap(amendment.views)) * uint(unsafe.Sizeof(catalogConstraintStateView{}))
	history := appendCatalogDeclarationHistory(tx.publicForeignAmendments(), catalogDeclarationAmendment{constraintState: amendment})
	access := db.GetWrite(tx)
	defer access.Release()
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	changes.validateConstraintStateEndpointsLocked(tx)
	for _, target := range targets {
		target.validate(db, tx.publicUniqueKeys(), tx.publicDeclarationViews(), catalogForeignEndpointScope{owner: tx.transactionState})
	}
	// The entire target set and all validations completed before this sole private
	// publication. Construction admission excludes transaction decision/rewind.
	tx.noteStatementMutation(nil)
	for name, state := range updates {
		changes.constraintStates[name] = state
	}
	changes.amendmentBytes += amendment.retainedBytes
	changes.historyBytes = uint(unsafe.Sizeof(history)) + uint(cap(history))*uint(unsafe.Sizeof(catalogDeclarationAmendment{}))
	tx.catalogAmendments.Store(&history)
	changes.publishViews(history, views)
	return true
}

// Caller owns the existing schema publication lock; endpoint declaration leases
// remain held by this same resource across the outside-lock historical scan.
func (changes *publicCatalogChanges) validateConstraintStateEndpointsLocked(tx *TxContext) {
	db := changes.db
	identity := tx.catalogIdentity.Load()
	if GetDatabase(db.Name) != db || identity == nil || identity.database != db || identity.Incarnation != db.incarnationID() || activeReplication(db) != nil {
		panic("foreign state lost its native catalog owner")
	}
	for table, before := range changes.baselines {
		table.requireUnusedStatementDeclarations()
		if db.tables.Get(table.Name) != table || table.showColumnsSnapshot.Load().metadata.declarations != before.declarations {
			panic("public declaration conflict: endpoint declaration changed")
		}
	}
}

func replaceConstraintStateMetadata(base *tableShowColumnsSnapshot, updates map[string]*catalogConstraintState) (*tableShowColumnsSnapshot, uint) {
	result := &tableShowColumnsSnapshot{metadata: &tableShowColumnsSnapshotMetadata{header: base.metadata.header}}
	result.metadata.columnNames = base.metadata.columnNames
	result.metadata.columnRows = base.metadata.columnRows
	result.metadata.logicalIndexes, result.metadata.indexRows = base.metadata.logicalIndexes, base.metadata.indexRows
	old := base.nativeConstraints().Slice()
	constraints := append([]scm.Scmer(nil), old...)
	var ownedRows uint
	var foreignRows []scm.Scmer
	var checkRowsBytes uint
	for index := 2; index < len(constraints); index += 2 {
		rows := append([]scm.Scmer(nil), old[index+1].Slice()...)
		for i, row := range rows {
			state := updates[foreignMetadataValue(row, "Id").String()]
			if state == nil {
				continue
			}
			// Accepted constraint rows may omit both flags when trusted.
			// Materialize missing fields only on the owner's immutable copy.
			fields := append([]scm.Scmer(nil), row.Slice()...)
			hasEnabled, hasTrusted := false, false
			for j := 0; j < len(fields); j += 2 {
				switch fields[j].String() {
				case "Enabled":
					hasEnabled = true
					fields[j+1] = scm.NewBool(state.enabled)
				case "Trusted":
					hasTrusted = true
					fields[j+1] = scm.NewBool(state.trusted)
				}
			}
			if !hasEnabled {
				fields = append(fields, scm.NewString("Enabled"), scm.NewBool(state.enabled))
			}
			if !hasTrusted {
				fields = append(fields, scm.NewString("Trusted"), scm.NewBool(state.trusted))
			}
			rows[i] = scm.NewSlice(fields)
			ownedRows += uint(cap(fields)) * uint(unsafe.Sizeof(scm.Scmer{}))
		}
		constraints[index+1] = scm.NewSlice(rows)
		if index == 2 {
			foreignRows = rows
		} else {
			checkRowsBytes += uint(cap(rows)) * uint(unsafe.Sizeof(scm.Scmer{}))
		}
	}
	result.metadata.constraints = scm.NewSlice(constraints)
	result.metadata.storageConstraints = result.metadata.constraints
	result.metadata.foreignByID = buildForeignMetadataDirectory(result.metadata.constraints)
	declarations := append([]scm.Scmer(nil), base.metadata.declarations.Slice()...)
	declarations[3] = result.metadata.constraints
	result.metadata.declarations = scm.NewSlice(declarations)
	return result, ownedRows + checkRowsBytes + foreignMetadataContainers(result, nil, foreignRows, declarations)
}

func (changes *publicCatalogChanges) validateConstraintStatesLocked() error {
	for name, state := range changes.constraintStates {
		if state.check != nil && (!state.enabled || !state.trusted) {
			return fmt.Errorf("pending check declaration must be enabled and validated before commit: %s", name)
		}
	}
	return nil
}
