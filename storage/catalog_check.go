/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

type catalogCheckDeclaration struct {
	Table    string            `json:"table"`
	Identity string            `json:"identity"`
	Check    *checkDeclaration `json:"check"`
}

type catalogCheckAmendment struct {
	declaration   catalogCheckDeclaration
	table         *table
	previous      *tableShowColumnsSnapshot
	programs      []foreignKeyTrigger
	reservations  []foreignKeyTrigger
	rowInput      bool
	retainedBytes uint
}

func (tx *TxContext) stageCatalogCheck(t *table, definition *checkDeclaration) bool {
	if tx == nil || tx.transactionState == nil {
		panic("check declaration requires an active native transaction")
	}
	return schemaMutation(tx, []*table{t}, schemaMutationTriggerDefinitions, func(tx *TxContext) bool {
		if t.RuntimeOnly || t.Ephemeral || t.ScopedSchema || t.mutationReadOnly {
			panic("check declaration requires an ordinary writable table")
		}
		if activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name) {
			panic("CHECK declaration requires standalone native callback ownership")
		}
		requireCheckInvocation(tx)
		tx.requireDeclarationEndpoint(t, maintenanceAlter)
		definition = ownCheckDeclaration(definition.Id, definition.Language, definition.Source, definition.Columns)
		names := t.columnNamesForTx(tx)
		validateCheckColumns(definition, names)
		// The original transaction holds the definition and validated native-input
		// leases. User compiler callbacks and row scans run outside header locks.
		programs := buildCheckTriggers(t, definition, names)
		validateExistingCheckRows(tx, t, definition, programs[0].trigger.Func)

		db := t.schema
		access := db.GetWrite(tx)
		defer access.Release()
		states := tx.schemaCheckStates(t)
		if states == nil {
			states = make(map[*checkDeclaration]schemaCheckState)
		}
		states[definition] = schemaCheckState{definition: definition, enabled: true, trusted: true}
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if db.tables.Get(t.Name) != t || t.columnNamesForTx(tx) != names {
			panic("check declaration input changed during validation")
		}
		if db.hasDeclarationNameLocked(definition.Id, nil, nil) {
			panic("declaration name already exists: " + definition.Id)
		}
		func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.requireTriggerDeclarationMutationLocked(tx)
			validateForeignTriggerProgramsLocked(programs)
			tx.noteStatementMutation(t)
			t.Checks = append(append([]*checkDeclaration(nil), t.Checks...), definition)
			for _, program := range programs {
				t.insertTriggerLocked(program.trigger)
			}
			t.refreshCheckMemoryLocked()
		}()
		t.publishShowColumnsSnapshot(true)
		locked = false
		db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
		tx.setSchemaCheckStates(t, states)
		return true
	})
}

func validateCatalogCheck(db *database, declaration catalogCheckDeclaration, names *tableColumnNamesSnapshot) {
	if _, err := uuid.Parse(declaration.Identity); err != nil {
		panic("invalid check endpoint identity")
	}
	t := db.tables.Get(declaration.Table)
	if t == nil || t.RuntimeIdentity != declaration.Identity || !t.committedAt(db.catalogView().version) {
		panic("check declaration endpoint generation was replaced")
	}
	if names == nil {
		names = t.columnNamesSnapshot.Load()
	}
	validateCheckColumns(declaration.Check, names)
}

func validateExistingCheckRows(tx *TxContext, t *table, definition *checkDeclaration, predicate scm.Scmer) {
	requireCheckInvocation(tx)
	validate := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		row := t.rowToDictWithColumns(dataset(values[1:]), definition.Columns)
		scm.Apply(predicate, scm.NewNil(), row, txSessionScmer(tx), txContextScmer(tx))
		return scm.NewBool(true)
	})
	t.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), definition.Columns, validate, scm.NewBool(true),
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), false)
}

func (tx *TxContext) publicCheckDeclarations() []catalogCheckDeclaration {
	var result []catalogCheckDeclaration
	for _, entry := range tx.publicForeignAmendments() {
		if entry.check != nil {
			result = append(result, entry.check.declaration)
		}
	}
	return result
}

// The decoded durable envelope and actual live catalog own distinct allocations.
func (db *database) recoverPublicCheckDeclarations(declarations []catalogCheckDeclaration) {
	for _, declaration := range declarations {
		validateCatalogCheck(db, declaration, nil)
		if db.hasDeclarationNameLocked(declaration.Check.Id, nil, nil) {
			panic("check recovery declaration name already exists")
		}
		t := db.tables.Get(declaration.Table)
		definition := declaration.Check
		t.Checks = append(t.Checks, ownCheckDeclaration(definition.Id, definition.Language, definition.Source, definition.Columns))
		t.refreshCheckMemoryLocked()
	}
}

func constraintProgramBytes(trigger TriggerDescription) uint {
	if trigger.initialFKFootprint == nil {
		return 0
	}
	return trigger.initialFKFootprint.bytes
}

func (state *catalogConstraintState) name() string {
	if state.addition != nil {
		return state.addition.declaration.Foreign.Id
	}
	return state.check.declaration.Check.Id
}

func (state *catalogConstraintState) owns(t *table) bool {
	if state.addition != nil {
		return state.addition.declaration.ChildIdentity == t.RuntimeIdentity && state.addition.declaration.Foreign.Tbl1 == t.Name
	}
	return state.check != nil && state.check.table == t && state.check.declaration.Identity == t.RuntimeIdentity
}

func (state *catalogConstraintState) endpoints() []*table {
	if state.addition != nil {
		return state.addition.endpoints[:]
	}
	return []*table{state.check.table}
}

func (state *catalogConstraintState) validate(db *database, keys map[*table][]uniqueKey, views map[*table]*tableShowColumnsSnapshot, scope catalogForeignEndpointScope) {
	if state.addition != nil {
		validateCatalogForeign(db, state.addition.declaration, keys, views, scope, nil)
	} else {
		var names *tableColumnNamesSnapshot
		if view := views[state.check.table]; view != nil {
			names = view.metadata.columnNames
		}
		validateCatalogCheck(db, state.check.declaration, names)
	}
}

func (tx *TxContext) validatePublicChecks(db *database) error {
	for _, entry := range tx.publicForeignAmendments() {
		if entry.check == nil {
			continue
		}
		validateCatalogCheck(db, entry.check.declaration, entry.check.table.columnNamesForTx(tx))
		var predecessor *checkDeclaration
		if drop := tx.retiredCheck(entry.check.table, entry.check.declaration.Check.Id); drop != nil {
			_, predecessor = validateCatalogCheckDrop(db, drop.declaration)
		}
		if db.hasDeclarationNameLocked(entry.check.declaration.Check.Id, nil, nil, predecessor) || tx.pendingUniqueDeclarationName(entry.check.declaration.Check.Id) {
			return fmt.Errorf("public declaration conflict: check name already exists")
		}
		for _, program := range entry.check.programs {
			tx.publicCatalogChanges().validateForeignReservation(tx, program)
		}
	}
	return nil
}
