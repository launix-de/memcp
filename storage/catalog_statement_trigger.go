/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sort"
	"strings"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// The existing catalog decision owns the exact containing table generation.
// A nil header is a deletion; event programs are regenerated from source.
type catalogStatementTriggerDeclaration struct {
	Table    string              `json:"table"`
	Identity string              `json:"identity"`
	Name     string              `json:"name"`
	Header   *TriggerDescription `json:"header,omitempty"`
}

type catalogStatementTriggerSlot struct {
	table       *table
	identity    string
	tableName   string // immutable physical containing-table key
	baseline    *statementTriggerDefinition
	head        *statementTriggerDefinition
	reservation *statementTriggerDefinition
}

type catalogStatementTriggerAmendment struct {
	slot    *catalogStatementTriggerSlot
	before  *statementTriggerDefinition
	current *statementTriggerDefinition
}

// All constructors/compiler callbacks have returned before this native catalog
// stage. Its existing resource admission orders publication and savepoint Undo.
type schemaStatementTriggerChange struct {
	definition                 *statementTriggerDefinition
	name                       string
	replace, mustExist, ignore bool
	expected                   *statementTriggerDefinition
}

func (tx *TxContext) stageStatementTrigger(t *table, definition *statementTriggerDefinition, name string, replace, mustExist, ignore bool, expected *statementTriggerDefinition) bool {
	return tx.stageSchemaStatementTriggers(t, []schemaStatementTriggerChange{{definition, name, replace, mustExist, ignore, expected}})
}

// Source compilation is complete before entering this owner. The actual table
// declaration and its retained source definitions share schema undo; there is
// no pending catalog header, reservation slot or second publication program.
func (tx *TxContext) stageSchemaStatementTriggers(t *table, changes []schemaStatementTriggerChange) bool {
	if t == nil || t.schema == nil {
		panic("statement trigger requires a native table")
	}
	for _, change := range changes {
		if change.definition != nil {
			if change.definition.header.Name != change.name {
				panic("statement trigger source/name mismatch")
			}
			if err := validateStatementTrigger(change.definition.header); err != nil {
				panic(err)
			}
		}
	}
	return schemaMutation(tx, []*table{t}, schemaMutationTriggerDefinitions, func(tx *TxContext) bool {
		if t.RuntimeOnly || t.Ephemeral || t.ScopedSchema || t.mutationReadOnly {
			panic("statement trigger declaration requires an ordinary writable table")
		}
		for _, change := range changes {
			if change.definition != nil && (activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name)) {
				panic("statement trigger declaration requires standalone native callback ownership")
			}
		}
		tx.requireDeclarationEndpoint(t, maintenanceAlter)
		db := t.schema
		access := db.GetWrite(tx)
		defer access.Release()
		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if db.tables.Get(t.Name) != t || t.RuntimeIdentity == "" {
			panic("statement trigger declaration lost its native table generation")
		}
		// Native database-wide trigger names are resolved before effects.
		for _, other := range db.tables.GetAll() {
			if other == t {
				continue
			}
			func() {
				other.mu.Lock()
				defer other.mu.Unlock()
				for _, header := range other.Triggers {
					for _, change := range changes {
						if header.Name == change.name {
							panic("trigger name belongs to another native table: " + change.name)
						}
					}
				}
			}()
		}
		changed := false
		func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.requireTriggerDeclarationMutationLocked(tx)
			headers := append([]TriggerDescription(nil), t.Triggers...)
			for _, change := range changes {
				definition, name := change.definition, change.name
				if definition != nil && (definition.compiledTableName != t.rawVisibleName() || definition.compiledIdentity != t.RuntimeIdentity) {
					panic("statement trigger target changed during source compilation")
				}
				index := -1
				var current *statementTriggerDefinition
				for i, header := range headers {
					if header.Name != name {
						continue
					}
					if index != -1 || !header.Timing.isStatement() || header.IsSystem || header.Hidden {
						panic("statement trigger cannot replace another native trigger role: " + name)
					}
					index, current = i, header.statementDefinition
				}
				if change.expected != nil && current != change.expected {
					panic("statement trigger definition changed during state amendment: " + name)
				}
				if (change.mustExist || definition == nil) && current == nil {
					if definition == nil && change.ignore {
						continue
					}
					panic("statement trigger does not exist: " + name)
				}
				if definition != nil && current != nil && !change.replace {
					panic(newCatalogDeclarationProfileConflict("statement-trigger-exists", "statement trigger already exists: "+name))
				}
				if index != -1 {
					headers = append(headers[:index:index], headers[index+1:]...)
				}
				if definition != nil {
					if definition.header.Timing == ReplaceStatement {
						for _, other := range headers {
							if other.Timing != ReplaceStatement {
								continue
							}
							for _, event := range other.StatementEvents {
								for _, requested := range definition.header.StatementEvents {
									if event == requested {
										panic("native statement event already has a replacement producer: " + event)
									}
								}
							}
						}
					}
					headers = append(headers, definition.triggerHeader())
				}
				changed = true
			}
			if changed {
				tx.noteStatementMutation(t)
				sort.SliceStable(headers, func(i, j int) bool { return headers[i].Priority < headers[j].Priority })
				t.replaceSchemaTriggersLocked(headers)
			}
		}()
		if !changed {
			return false
		}
		t.publishShowColumnsSnapshot(true)
		locked = false
		db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
		return true
	})
}

// Caller owns changes.mu. A retained reservation is an actual resource owned
// by this original transaction, even when savepoint rewind leaves no live head.
// Attest it once before deriving the immutable checked-input directory.
func (changes *publicCatalogChanges) statementInputTables() map[*table]struct{} {
	if len(changes.statementTriggers) == 0 {
		return nil
	}
	inputs := make(map[*table]struct{}, len(changes.statementTriggers))
	for _, slot := range changes.statementTriggers {
		t := slot.table
		lease := changes.leases[t]
		if changes.owner == nil || t.schema != changes.db || GetDatabase(changes.db.Name) != changes.db ||
			changes.db.tables.Get(slot.tableName) != t || t.RuntimeIdentity != slot.identity || lease == nil {
			panic("statement trigger input lost its retained native endpoint")
		}
		owner := &t.writeAdmission
		owner.mu.Lock()
		valid := lease.owner == owner && lease.transaction == changes.owner && lease.declaration && owner.declaration == changes.owner
		owner.mu.Unlock()
		if !valid {
			panic("statement trigger input lost its original declaration lease")
		}
		inputs[t] = struct{}{}
	}
	return inputs
}

// Exact reservation admission precedes this non-failing header publication.
func (t *table) setStatementTriggerLocked(definition *statementTriggerDefinition) {
	name := definition.header.Name
	for i, current := range t.Triggers {
		if current.Name == name {
			t.Triggers[i] = definition.triggerHeader()
			t.refreshTriggerMemoryLocked()
			return
		}
	}
	t.insertTriggerLocked(definition.triggerHeader())
}

func (t *table) removeStatementTriggerHeaderLocked(name string) {
	for i, current := range t.Triggers {
		if current.Name == name {
			copy(t.Triggers[i:], t.Triggers[i+1:])
			clear(t.Triggers[len(t.Triggers)-1:])
			t.Triggers = t.Triggers[:len(t.Triggers)-1]
			t.refreshTriggerMemoryLocked()
			return
		}
	}
}

func (changes *publicCatalogChanges) validateStatementTriggersLocked() error {
	for name, slot := range changes.statementTriggers {
		if changes.db.tables.Get(slot.tableName) != slot.table || slot.table.RuntimeIdentity != slot.identity {
			return fmt.Errorf("statement trigger containing table changed: %s", name)
		}
		expected := slot.head
		if expected == nil {
			expected = slot.reservation
		}
		slot.table.mu.Lock()
		found := false
		for _, header := range slot.table.Triggers {
			if header.Name == name && header.statementDefinition == expected {
				found = true
				break
			}
		}
		slot.table.mu.Unlock()
		if !found || expected.previousCommitted.Load() != slot.baseline {
			return fmt.Errorf("statement trigger reservation changed: %s", name)
		}
	}
	return nil
}

func (tx *TxContext) publicStatementTriggerDeclarations() []catalogStatementTriggerDeclaration {
	changes := tx.publicCatalogChanges()
	if changes == nil {
		return nil
	}
	changes.mu.Lock()
	defer changes.mu.Unlock()
	result := make([]catalogStatementTriggerDeclaration, 0, len(changes.statementTriggers))
	for name, slot := range changes.statementTriggers {
		if slot.head == nil {
			continue
		}
		var header *TriggerDescription
		if !slot.head.removed {
			value := slot.head.triggerHeader()
			header = &value
		}
		result = append(result, catalogStatementTriggerDeclaration{Table: slot.tableName, Identity: slot.identity, Name: name, Header: header})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// Version publication, not the per-table header writes, makes all recipes live.
func (changes *publicCatalogChanges) publishStatementTriggersLocked(version uint64) {
	for _, slot := range changes.statementTriggers {
		if slot.head == nil {
			continue
		}
		if !slot.head.removed {
			slot.head.memory.retain(changes.db)
		}
		slot.head.publicationVersion.Store(version)
		if slot.baseline != nil {
			slot.baseline.memory.release(changes.db)
		}
	}
}

func (changes *publicCatalogChanges) finishStatementTriggerPublicationLocked() {
	for _, slot := range changes.statementTriggers {
		if slot.head != nil && slot.head.removed {
			slot.table.mu.Lock()
			slot.table.removeStatementTriggerHeaderLocked(slot.head.header.Name)
			slot.table.mu.Unlock()
		}
	}
}

func (changes *publicCatalogChanges) restoreStatementTriggerLocked(amendment *catalogStatementTriggerAmendment) {
	slot := amendment.slot
	slot.head = amendment.before
	current := slot.head
	if current == nil {
		current = slot.reservation
	}
	slot.table.mu.Lock()
	slot.table.setStatementTriggerLocked(current)
	slot.table.mu.Unlock()
	amendment.current.memory.release(changes.db)
	changes.statementTriggerHistoryBytes -= uint(unsafe.Sizeof(*amendment))
}

// Both terminal resource close and exact private-constructor cancellation use
// this same header/source-memory owner. Caller owns changes.mu and schema.
func (changes *publicCatalogChanges) closeStatementTriggerSlotLocked(slot *catalogStatementTriggerSlot, committed bool) {
	slot.table.mu.Lock()
	if !committed || slot.head == nil {
		if slot.baseline == nil {
			slot.table.removeStatementTriggerHeaderLocked(slot.reservation.header.Name)
		} else {
			slot.table.setStatementTriggerLocked(slot.baseline)
		}
	} else {
		slot.head.previousCommitted.Store(nil)
	}
	slot.table.mu.Unlock()
	if slot.baseline != nil {
		slot.baseline.memory.release(changes.db)
	}
	slot.reservation.memory.release(changes.db)
}

func (changes *publicCatalogChanges) closeStatementTriggersLocked() {
	if len(changes.statementTriggers) == 0 {
		return
	}
	access := changes.db.GetWrite(nil)
	defer access.Release()
	changes.db.schemalock.Lock()
	defer changes.db.schemalock.Unlock()
	committed := changes.owner.State == TxCommitted
	for _, slot := range changes.statementTriggers {
		changes.closeStatementTriggerSlotLocked(slot, committed)
	}
	if history := changes.owner.catalogAmendments.Load(); history != nil {
		for _, amendment := range *history {
			if amendment.statementTrigger != nil {
				amendment.statementTrigger.current.memory.release(changes.db)
			}
		}
	}
	changes.statementTriggers = nil
}

// Recovery constructs private, uncompiled headers and validates every target
// before applying any delta. A name alone never authorizes a new incarnation.
func (db *database) recoverStatementTriggerDeclarations(declarations []catalogStatementTriggerDeclaration) {
	for _, declaration := range declarations {
		t := db.tables.Get(declaration.Table)
		if t == nil || t.RuntimeIdentity != declaration.Identity {
			panic("native statement trigger decision lost its containing table identity")
		}
		for _, other := range db.tables.GetAll() {
			for _, header := range other.Triggers {
				if header.Name == declaration.Name && (other != t || !header.Timing.isStatement() || header.IsSystem) {
					panic("native statement trigger decision conflicts with an existing declaration")
				}
			}
		}
	}
	for _, declaration := range declarations {
		t := db.tables.Get(declaration.Table)
		for _, header := range t.Triggers {
			if header.Name == declaration.Name {
				header.statementDefinition.memory.release(db)
				break
			}
		}
		if declaration.Header == nil {
			t.removeStatementTriggerHeaderLocked(declaration.Name)
		} else {
			definition := declaration.Header.statementDefinition
			definition.memory.retain(db)
			t.setStatementTriggerLocked(definition)
		}
	}
}

func createStatementTrigger(t *table, name string, timing TriggerTiming, language, source string, events []string, replace, mustExist bool, tx *TxContext) bool {
	if mustExist && !replace {
		panic("must-exist statement trigger update requires replacement")
	}
	if t == nil || t.schema == nil {
		panic("statement trigger creation requires a native table")
	}
	if tx == nil {
		return schemaMutation(nil, []*table{t}, schemaMutationTriggerDefinitions, func(current *TxContext) bool {
			return createStatementTrigger(t, name, timing, language, source, events, replace, mustExist, current)
		})
	}
	t.refusePendingTriggerDeclaration(tx)
	t.NativeIdentity(tx, schemaReadDefinitions, nil)
	tx.requireDeclarationEndpoint(t, maintenanceAlter)
	header := TriggerDescription{Name: name, Timing: timing, Language: language, Source: source, StatementEvents: events}
	if err := validateStatementTrigger(header); err != nil {
		panic(err)
	}
	definition := newStatementTriggerDefinition(header)
	definition.compiledTableName, definition.compiledIdentity = strings.Clone(t.visibleNameAt(tx, t.schema.catalogView())), strings.Clone(t.RuntimeIdentity)
	definition.memory.bytes += uint(len(definition.compiledTableName) + len(definition.compiledIdentity))
	// Validate the complete source recipe before acquiring publication locks.
	// All programs are immutable and carry explicit runtime invocation inputs.
	for _, event := range events {
		definition.callable(t, parseNativeMutationEvent(event))
	}
	return tx.stageStatementTrigger(t, definition, name, replace, mustExist, false, nil)
}

func dropStatementTrigger(db *database, name string, ignore bool, tx *TxContext) bool {
	if db == nil {
		panic("statement trigger removal requires a native database")
	}
	if tx == nil {
		var result bool
		schemaAutocommit(func(current *TxContext) { result = dropStatementTrigger(db, name, ignore, current) })
		return result
	}
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	db.GetRead(tx)
	db.ensureLoaded()
	for _, t := range db.tables.GetAll() {
		t.mu.Lock()
		found := false
		var expected *statementTriggerDefinition
		for _, header := range t.Triggers {
			if header.Name == name && header.Timing.isStatement() {
				found = true
				expected = header.statementDefinition
				break
			}
		}
		t.mu.Unlock()
		if found {
			return tx.stageStatementTrigger(t, nil, name, true, true, ignore, expected)
		}
	}
	if ignore {
		return false
	}
	panic("statement trigger does not exist: " + name)
}

// State belongs to the same durable, versioned declaration as source and
// events. No definition is dropped, and engine-generated FK/cache programs are
// outside this user statement-trigger API. Nil names selects that exact role.
func setStatementTriggersEnabled(t *table, names []string, enabled bool, tx *TxContext) bool {
	if t == nil || t.schema == nil {
		panic("statement trigger state requires a native table")
	}
	if tx == nil {
		return schemaMutation(nil, []*table{t}, schemaMutationTriggerDefinitions, func(current *TxContext) bool {
			return setStatementTriggersEnabled(t, names, enabled, current)
		})
	}
	t.NativeIdentity(tx, schemaReadDefinitions, nil)
	tx.requireDeclarationEndpoint(t, maintenanceAlter)
	t.mu.Lock()
	headers := t.visibleTriggerDescriptionsLocked(tx)
	t.mu.Unlock()
	selected := make([]TriggerDescription, 0, len(headers))
	if names == nil {
		for _, header := range headers {
			if header.Timing.isStatement() && !header.IsSystem && !header.Hidden {
				selected = append(selected, header)
			}
		}
	} else {
		seen := make(map[string]bool, len(names))
		for _, name := range names {
			if seen[name] {
				continue
			}
			seen[name] = true
			found := false
			for _, header := range headers {
				if header.Name == name && header.Timing.isStatement() && !header.IsSystem && !header.Hidden {
					selected = append(selected, header)
					found = true
					break
				}
			}
			if !found {
				panic("statement trigger does not belong to target table: " + name)
			}
		}
	}
	// Prepare the entire cohort, then publish one immutable header vector. A
	// later stale/missing target cannot leave the earlier member disabled.
	changes := make([]schemaStatementTriggerChange, 0, len(selected))
	for _, header := range selected {
		previous := header.statementDefinition
		header.Disabled = !enabled
		definition := newStatementTriggerDefinition(header)
		definition.compiledTableName, definition.compiledIdentity = strings.Clone(t.visibleNameAt(tx, t.schema.catalogView())), strings.Clone(t.RuntimeIdentity)
		definition.memory.bytes += uint(len(definition.compiledTableName) + len(definition.compiledIdentity))
		changes = append(changes, schemaStatementTriggerChange{definition: definition, name: header.Name, replace: true, mustExist: true, expected: previous})
	}
	if len(changes) != 0 {
		tx.stageSchemaStatementTriggers(t, changes)
	}
	return true
}

func initStatementTriggerDeclarations(en *scm.Env) {
	scm.Declare(en, &scm.Declaration{Name: "statement_trigger_state", Fn: func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 4 || (!a[1].IsNil() && !a[1].IsSlice()) || !a[2].IsBool() {
			panic("statement_trigger_state requires table, names or nil, enabled and transaction")
		}
		var names []string
		if !a[1].IsNil() {
			names = make([]string, len(a[1].Slice()))
			for i, value := range a[1].Slice() {
				if !value.IsString() {
					panic("statement trigger names must be strings")
				}
				names[i] = value.String()
			}
		}
		return scm.NewBool(setStatementTriggersEnabled(TableFromScmer(a[0]), names, a[2].Bool(), scmerToTxContext(a[3])))
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
		Description: "Changes durable native statement-trigger enabled state in the original schema transaction. Nil names selects all user statement triggers on this table; system and row triggers are never modified.",
		Params:      []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "any", Label: "names"}, {Kind: "bool", Label: "enabled"}, {Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(en, &scm.Declaration{Name: "createstatementtrigger", Fn: func(a ...scm.Scmer) scm.Scmer {
		if len(a) != 9 || !a[2].IsString() || !a[5].IsSlice() {
			panic("createstatementtrigger requires table, name, timing, language, source, events, replace, must-exist and transaction")
		}
		var timing TriggerTiming
		switch a[2].String() {
		case "after_statement":
			timing = AfterStatement
		case "replace_statement":
			timing = ReplaceStatement
		default:
			panic("unknown native statement trigger timing")
		}
		events := make([]string, len(a[5].Slice()))
		for i, event := range a[5].Slice() {
			if !event.IsString() {
				panic("statement trigger events must be strings")
			}
			events[i] = event.String()
		}
		return scm.NewBool(createStatementTrigger(TableFromScmer(a[0]), a[1].String(), timing, a[3].String(), a[4].String(), events, a[6].Bool(), a[7].Bool(), scmerToTxContext(a[8])))
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
		Description: "Changes one native statement trigger source recipe and explicit events in the original schema transaction, including savepoint rollback. A nil administrative transaction autocommits through that same owner.",
		Params:      []*scm.TypeDescriptor{{Kind: "table", Label: "table"}, {Kind: "string", Label: "name"}, {Kind: "string", Label: "timing"}, {Kind: "string", Label: "language"}, {Kind: "string", Label: "source"}, {Kind: "list", Label: "events"}, {Kind: "bool", Label: "replace"}, {Kind: "bool", Label: "must_exist"}, {Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(en, &scm.Declaration{Name: "dropstatementtrigger", Fn: func(a ...scm.Scmer) scm.Scmer {
		return scm.NewBool(dropStatementTrigger(GetDatabase(a[0].String()), a[1].String(), a[2].Bool(), scmerToTxContext(a[3])))
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true,
		Description: "Stages native statement trigger removal under its actual containing-table/name owner, with savepoint and catalog decision semantics.",
		Params:      []*scm.TypeDescriptor{{Kind: "string", Label: "database"}, {Kind: "string", Label: "name"}, {Kind: "bool", Label: "if_exists"}, {Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
}
