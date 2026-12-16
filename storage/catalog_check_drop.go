/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "slices"
import "unsafe"
import "strings"
import "github.com/launix-de/memcp/scm"

// Removal retains the exact inert predecessor recipe and native incarnation.
// It never serializes a compiled program or reinterprets an ADD-only envelope.
type catalogCheckDropAmendment struct {
	declaration   catalogCheckDeclaration
	table         *table
	previous      *tableShowColumnsSnapshot
	retainedBytes uint
	retiredBytes  uint
	rowInput      bool
}

func checkMetadataContains(snapshot *tableShowColumnsSnapshot, name string) bool {
	constraints := snapshot.nativeConstraints().Slice()
	if len(constraints) == 6 {
		for _, row := range constraints[5].Slice() {
			if strings.EqualFold(foreignMetadataValue(row, "Id").String(), name) {
				return true
			}
		}
	}
	return false
}

func (tx *TxContext) dropCatalogCheck(t *table, name string) bool {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted {
		panic("check removal requires an active native transaction")
	}
	// Dispatch another constraint kind on a read-only miss.
	t.schema.GetRead(tx)
	if !checkMetadataContains(t.declarationMetadataForTx(tx, nil), name) {
		return false
	}
	return schemaMutation(tx, []*table{t}, schemaMutationSystemPrograms, func(tx *TxContext) bool {
		tx.requireDeclarationEndpoint(t, maintenanceAlter)
		db := t.schema
		access := db.GetWrite(tx)
		defer access.Release()
		states := tx.schemaCheckStates(t)
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if db.tables.Get(t.Name) != t {
			panic("check removal endpoint generation was replaced")
		}
		var definition *checkDeclaration
		var checks []*checkDeclaration
		for _, check := range t.Checks {
			if strings.EqualFold(check.Id, name) {
				if definition != nil {
					panic("ambiguous native CHECK declaration: " + name)
				}
				definition = check
			} else {
				checks = append(checks, check)
			}
		}
		if definition == nil {
			panic("check declaration changed during removal admission")
		}
		func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			tx.requireSchemaSystemProgramMutation(t)
			state, pending := states[definition]
			t.validateSchemaCheckHeadersLocked(definition, !pending || state.enabled)
			headers := make([]TriggerDescription, 0, len(t.Triggers))
			for _, header := range t.Triggers {
				if header.checkDefinition != definition {
					headers = append(headers, header)
				}
			}
			tx.noteStatementMutation(t)
			t.replaceSchemaTriggersLocked(headers)
			t.Checks = checks
			t.refreshCheckMemoryLocked()
		}()
		t.publishShowColumnsSnapshot(true)
		locked = false
		db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
		delete(states, definition)
		tx.setSchemaCheckStates(t, states)
		return true
	})
}

func removeCheckMetadata(base *tableShowColumnsSnapshot, name string, published bool) (*tableShowColumnsSnapshot, uint) {
	var result tableShowColumnsSnapshot
	var metadata tableShowColumnsSnapshotMetadata
	metadata.header = base.metadata.header // inherit only frozen header data; private views keep planner graphs absent
	if published {
		result, metadata = *base, *base.metadata
	} else {
		metadata.columnNames, metadata.columnRows = base.metadata.columnNames, base.metadata.columnRows
		// Constraint retirement does not retire an unrelated named index. The
		// original-T sys.indexes view must retain the same immutable directory.
		metadata.logicalIndexes, metadata.indexRows = base.metadata.logicalIndexes, base.metadata.indexRows
	}
	result.metadata = &metadata
	old := base.nativeConstraints().Slice()
	constraints := append([]scm.Scmer(nil), old...)
	rows := make([]scm.Scmer, 0, len(old[5].Slice()))
	for _, row := range old[5].Slice() {
		if foreignMetadataValue(row, "Id").String() != name {
			rows = append(rows, row)
		}
	}
	constraints[5] = scm.NewSlice(rows)
	metadata.constraints = scm.NewSlice(constraints)
	metadata.storageConstraints = metadata.constraints
	metadata.foreignByID = buildForeignMetadataDirectory(metadata.constraints)
	declarations := append([]scm.Scmer(nil), base.metadata.declarations.Slice()...)
	declarations[3] = metadata.constraints
	metadata.declarations = scm.NewSlice(declarations)
	bytes := foreignMetadataContainers(&result, nil, nil, declarations)
	bytes += uint(cap(rows)) * uint(unsafe.Sizeof(scm.Scmer{}))
	return &result, bytes
}

func (t *table) reserveCheckDrop(transaction *transactionState, definition *checkDeclaration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	owner := &t.writeAdmission
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.declaration != transaction || transaction == nil {
		panic("check removal lost its native declaration owner")
	}
	for _, timing := range []TriggerTiming{BeforeInsert, BeforeUpdate} {
		name := definition.triggerName(timing)
		if _, exists := owner.triggerNames[name]; exists {
			panic("check removal trigger name already reserved: " + name)
		}
		found := false
		for _, trigger := range t.Triggers {
			if trigger.Name == name {
				if !trigger.IsSystem || trigger.Timing != timing || trigger.checkDefinition != definition {
					panic("check removal lost its actual native trigger: " + name)
				}
				found = true
			}
		}
		if !found {
			panic("check removal trigger is missing: " + name)
		}
	}
	if owner.triggerNames == nil {
		owner.triggerNames = make(map[string]struct{})
	}
	owner.triggerNames[definition.triggerName(BeforeInsert)] = struct{}{}
	owner.triggerNames[definition.triggerName(BeforeUpdate)] = struct{}{}
	owner.triggerNamesHighWater = max(owner.triggerNamesHighWater, len(owner.triggerNames))
}

func (tx *TxContext) publicCheckDrops() []catalogCheckDeclaration {
	var result []catalogCheckDeclaration
	for _, entry := range tx.publicForeignAmendments() {
		if entry.checkDrop != nil {
			result = append(result, entry.checkDrop.declaration)
		}
	}
	return result
}

func validateCatalogCheckDrop(db *database, declaration catalogCheckDeclaration) (*table, *checkDeclaration) {
	validateCatalogCheck(db, declaration, nil)
	t := db.tables.Get(declaration.Table)
	for _, definition := range t.Checks {
		if definition.Id == declaration.Check.Id && definition.Language == declaration.Check.Language &&
			definition.Source == declaration.Check.Source && slices.Equal(definition.Columns, declaration.Check.Columns) {
			return t, definition
		}
	}
	panic("check removal predecessor declaration changed")
}

func (tx *TxContext) validatePublicCheckDrops(db *database) error {
	for _, declaration := range tx.publicCheckDrops() {
		t, definition := validateCatalogCheckDrop(db, declaration)
		t.mu.Lock()
		for _, timing := range []TriggerTiming{BeforeInsert, BeforeUpdate} {
			name := definition.triggerName(timing)
			owner := &t.writeAdmission
			owner.mu.Lock()
			_, reserved := owner.triggerNames[name]
			owned := owner.declaration == tx.transactionState
			owner.mu.Unlock()
			if !reserved || !owned {
				t.mu.Unlock()
				return fmt.Errorf("check removal lost its native trigger reservation")
			}
			found := false
			for _, trigger := range t.Triggers {
				found = found || trigger.Name == name && trigger.IsSystem && trigger.Timing == timing && trigger.checkDefinition == definition
			}
			if !found {
				t.mu.Unlock()
				return fmt.Errorf("check removal predecessor trigger changed")
			}
		}
		t.mu.Unlock()
	}
	return nil
}

// Accepted native publication/recovery already owns schema and endpoint
// admission. Retire only headers belonging to this exact native recipe.
func (t *table) removeCheckHeaders(definition *checkDeclaration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := t.Triggers[:0]
	for _, trigger := range t.Triggers {
		if trigger.checkDefinition != definition && !(trigger.checkDefinition == nil && inertCheckTrigger(definition, trigger)) {
			kept = append(kept, trigger)
		}
	}
	clear(t.Triggers[len(kept):])
	t.Triggers = kept
	t.refreshTriggerMemoryLocked()
}

func (db *database) recoverPublicCheckDrops(declarations []catalogCheckDeclaration) {
	for _, declaration := range declarations {
		t, definition := validateCatalogCheckDrop(db, declaration)
		t.Checks = slices.DeleteFunc(t.Checks, func(check *checkDeclaration) bool { return check == definition })
		t.removeCheckHeaders(definition)
		t.refreshCheckMemoryLocked()
	}
}
