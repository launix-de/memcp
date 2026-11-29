/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "strings"
import "sort"

// Only this actual native lease carries the admitted CHECK binding profile.
// Metadata/generation and original writer ownership are reattested by the
// immutable view producer; active enforcement/history vetoes still dominate.
func (changes *publicCatalogChanges) retainedCheckInputTables() map[*table]struct{} {
	var result map[*table]struct{}
	for t, lease := range changes.leases {
		if lease == nil || lease.inputProfile != nativeCheckRetirementRowInput {
			continue
		}
		baseline, tracked := changes.baselines[t]
		if changes.owner == nil || !tracked || t.schema != changes.db || GetDatabase(changes.db.Name) != changes.db ||
			changes.db.tables.Get(t.Name) != t || t.RuntimeIdentity == "" ||
			t.showColumnsSnapshot.Load().metadata.declarations != baseline.declarations {
			panic("retained CHECK input lost its native generation or declaration")
		}
		owner := &t.writeAdmission
		owner.mu.Lock()
		valid := lease.owner == owner && lease.transaction == changes.owner && lease.declaration &&
			owner.declaration == changes.owner && owner.declarationGuardedInput
		owner.mu.Unlock()
		if !valid {
			panic("retained CHECK input lost its original declaration lease")
		}
		if result == nil {
			result = make(map[*table]struct{})
		}
		result[t] = struct{}{}
	}
	return result
}

func (tx *TxContext) retiredCheck(t *table, name string) *catalogCheckDropAmendment {
	for _, entry := range tx.publicForeignAmendments() {
		if drop := entry.checkDrop; drop != nil && drop.table == t && strings.EqualFold(drop.declaration.Check.Id, name) {
			return drop
		}
	}
	return nil
}

// CHECK flags are pending transaction state, not durable declaration fields.
// The one schema undo journal captures this map with the table declaration.
// Commit refuses disabled/untrusted entries that still belong to t.Checks.
type schemaCheckState struct {
	definition *checkDeclaration
	enabled    bool
	trusted    bool
}

// Caller owns schemaMutation's native declaration/input leases. Prepare all
// targets and validate rows before returning any effect. The returned closure
// takes its own publication locks; the mixed FK/CHECK caller invokes it outside
// locks only after every member of that statement has passed validation.
func (tx *TxContext) prepareSchemaCheckStates(t *table, names []string, enabled, validate bool) func() {
	if len(names) != 0 && (activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name)) {
		panic("CHECK state requires standalone native callback ownership")
	}
	if validate && !enabled {
		panic("CHECK validation requires enabled state")
	}
	states := tx.schemaCheckStates(t)
	type proposal struct {
		before   schemaCheckState
		after    schemaCheckState
		programs []foreignKeyTrigger
	}
	var proposals []proposal
	seen := make(map[*checkDeclaration]bool)
	for _, name := range names {
		var definition *checkDeclaration
		for _, candidate := range t.Checks {
			if strings.EqualFold(candidate.Id, name) {
				if definition != nil {
					panic("ambiguous native CHECK state target: " + name)
				}
				definition = candidate
			}
		}
		before, pending := states[definition]
		if definition == nil || !pending || before.definition != definition {
			panic("committed CHECK state requires an owned pending declaration")
		}
		if seen[definition] {
			panic("duplicate native CHECK state target: " + name)
		}
		seen[definition] = true
		after := schemaCheckState{definition: definition, enabled: enabled, trusted: enabled && (before.trusted || validate)}
		var programs []foreignKeyTrigger
		if enabled || validate {
			programs = buildCheckTriggers(t, definition, t.columnNamesForTx(tx))
		}
		if validate {
			validateExistingCheckRows(tx, t, definition, programs[0].trigger.Func)
		}
		proposals = append(proposals, proposal{before, after, programs})
	}
	return func() {
		if len(proposals) == 0 {
			return
		}
		db := t.schema
		access := db.GetWrite(tx)
		defer access.Release()
		current := tx.schemaCheckStates(t)
		previous := tx.schemaCheckStates(t)
		for _, proposal := range proposals {
			if current[proposal.before.definition] != proposal.before {
				panic("pending CHECK state changed during validation")
			}
			current[proposal.after.definition] = proposal.after
		}
		// Catalog row projection reads this original-T state at schema save.
		// Serialize it with actual publication, outside table/schema locks, and
		// restore before releasing that owner if publication refuses.
		tx.setSchemaCheckStates(t, current)
		accepted := false
		defer func() {
			if !accepted {
				tx.setSchemaCheckStates(t, previous)
			}
		}()

		db.schemalock.Lock()
		locked := true
		defer func() {
			if locked {
				db.schemalock.Unlock()
			}
		}()
		if db.tables.Get(t.Name) != t {
			panic("CHECK state endpoint generation was replaced")
		}
		func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.requireTriggerDeclarationMutationLocked(tx)
			for _, proposal := range proposals {
				t.validateSchemaCheckHeadersLocked(proposal.before.definition, proposal.before.enabled)
			}
			headers := make([]TriggerDescription, 0, len(t.Triggers)+2*len(proposals))
			for _, header := range t.Triggers {
				if !seen[header.checkDefinition] {
					headers = append(headers, header)
				}
			}
			// Verify every prospective name before changing any header.
			for _, proposal := range proposals {
				for _, program := range proposal.programs {
					for _, existing := range headers {
						if existing.Name == program.trigger.Name {
							panic("CHECK trigger name already exists: " + existing.Name)
						}
					}
					headers = append(headers, program.trigger)
				}
			}
			sort.SliceStable(headers, func(i, j int) bool { return headers[i].Priority < headers[j].Priority })
			tx.noteStatementMutation(t)
			accepted = true
			t.replaceSchemaTriggersLocked(headers)
		}()
		t.publishShowColumnsSnapshot(true)
		locked = false
		db.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
	}
}

// Caller holds table.mu. The declaration owns exactly its two system timings,
// or no timing while disabled in its original pending transaction. A user or
// unrelated system program with the same spelling never grants replacement.
func (t *table) validateSchemaCheckHeadersLocked(definition *checkDeclaration, enabled bool) {
	seen := make(map[TriggerTiming]bool, 2)
	for _, header := range t.Triggers {
		if header.checkDefinition == definition {
			if !header.IsSystem || (header.Timing != BeforeInsert && header.Timing != BeforeUpdate) ||
				header.Name != definition.triggerName(header.Timing) || seen[header.Timing] {
				panic("CHECK native timing ownership changed: " + definition.Id)
			}
			seen[header.Timing] = true
		} else if header.Name == definition.triggerName(BeforeInsert) || header.Name == definition.triggerName(BeforeUpdate) {
			panic("CHECK trigger name belongs to another native program: " + header.Name)
		}
	}
	if enabled && len(seen) != 2 || !enabled && len(seen) != 0 {
		panic("CHECK native enforcement headers changed: " + definition.Id)
	}
}
