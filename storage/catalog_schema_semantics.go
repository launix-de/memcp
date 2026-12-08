/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

// Schema rollback retains immutable source definitions independently of the
// currently published table header. Native row/completion/input owners remain
// unchanged; these references account only the declaration/source graph.
func retainSchemaTriggerDefinitions(db *database, triggers []TriggerDescription) {
	for _, header := range triggers {
		if header.statementDefinition != nil {
			header.statementDefinition.memory.retain(db)
		}
	}
}

func releaseSchemaTriggerDefinitions(db *database, triggers []TriggerDescription) {
	for _, header := range triggers {
		if header.statementDefinition != nil {
			header.statementDefinition.memory.release(db)
		}
	}
}

// Caller holds t.mu. Equal declarations may retain their existing compiled
// definition object; changed declarations transfer only their actual references.
func (t *table) replaceSchemaTriggersLocked(triggers []TriggerDescription) {
	t.ensureSchemaTriggerSlotsLocked()
	used := make(map[*schemaTriggerSlot]bool)
	for i := range triggers {
		if triggers[i].undoSlot == nil {
			for _, old := range t.Triggers {
				if old.Name == triggers[i].Name && old.IsSystem == triggers[i].IsSystem && !used[old.undoSlot] {
					triggers[i].undoSlot = old.undoSlot
					break
				}
			}
		}
		if triggers[i].undoSlot == nil || used[triggers[i].undoSlot] {
			triggers[i].undoSlot = newSchemaTriggerSlot()
		}
		used[triggers[i].undoSlot] = true
	}
	counts := make(map[*statementTriggerDefinition]int)
	for _, header := range t.Triggers {
		if header.statementDefinition != nil {
			counts[header.statementDefinition]--
		}
	}
	for _, header := range triggers {
		if header.statementDefinition != nil {
			counts[header.statementDefinition]++
		}
	}
	for definition, count := range counts {
		for count > 0 {
			definition.memory.retain(t.schema)
			count--
		}
		for count < 0 {
			definition.memory.release(t.schema)
			count++
		}
	}
	t.Triggers = triggers
	t.refreshTriggerMemoryLocked()
}

// dropTableKey edits the admitted native declaration rows, retaining FK/index
// ownership checks and the same immutable runtime key directory.
func dropTableKey(t *table, name string, tx *TxContext) bool {
	return schemaMutation(tx, []*table{t}, schemaMutationDefinitions, func(tx *TxContext) bool {
		requireTableMaintenance(t.schema.Name, t.rawVisibleName(), maintenanceAlter)
		if indexOwnsKey(t.LogicalIndexes, name) {
			panic("standalone index requires DROP INDEX")
		}
		t, access := t.schemaWrite(tx)
		defer access.Release()
		t.schema.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				t.schema.schemalock.Unlock()
			}
		}()
		t.ddlMu.Lock()
		defer t.ddlMu.Unlock()
		for i, key := range t.Unique {
			if !key.matchesName(name) {
				continue
			}
			if dependency := t.foreignUniqueDependency(i); dependency != nil {
				panic("unique declaration is required by foreign key " + dependency.Id + ": " + name + "; drop the foreign key constraint first")
			}
			keys := append([]uniqueKey(nil), t.Unique[:i]...)
			keys = append(keys, t.Unique[i+1:]...)
			t.Unique = keys
			t.publishShowColumnsSnapshot(true)
			locked = false
			t.schema.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
			return true
		}
		return false
	})
}
