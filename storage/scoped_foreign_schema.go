/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sort"

	"github.com/launix-de/memcp/scm"
)

type scopedForeignProgramPreimage struct {
	table    *table
	trigger  TriggerDescription
	position int
}

// A scoped child keeps its independent row/lifetime owner. Only its FK delta
// joins the original public-parent schema statement and its ordinary undo.
func scopedForeignChild(t *table) bool {
	return t != nil && t.RuntimeOnly && t.Ephemeral && t.PersistencyMode == Memory &&
		t.relationLifetime != nil && !t.ScopedSchema && t.transitionRelation == nil &&
		t.dataOwner == nil && t.CatalogDecisionID == ""
}

// The existing scope close waits for native schema decisions, independently of
// its row-operation drain. Retain one such decision until this original native
// transaction resource completes. No scope mutex spans a definition wait.
type scopedForeignScopeRetention struct {
	scope    *relationScope
	owner    *transactionState
	released bool
}

func (pin *scopedForeignScopeRetention) closeAfterNativeInputs() error {
	if pin.owner.State == TxActive || pin.owner.decisionPending() {
		return fmt.Errorf("scoped foreign lifetime requires its completed native decision")
	}
	pin.scope.mu.Lock()
	if !pin.released {
		pin.scope.schemaDecisions--
		pin.released = true
	}
	closing := pin.scope.closing
	pin.scope.mu.Unlock()
	if closing {
		// The native resource owner has already closed every original input.
		pin.scope.close()
	}
	return nil
}

func (tx *TxContext) retainScopedForeignScope(scope *relationScope) {
	tx.getOrComputeResource(fmt.Sprintf("scoped-foreign-schema/%p", scope), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		scope.mu.Lock()
		defer scope.mu.Unlock()
		if scope.closing {
			panic("relation scope is closed")
		}
		scope.schemaDecisions++
		return scm.NewAny(&scopedForeignScopeRetention{scope: scope, owner: tx.transactionState})
	}))
}

// Called after the real statement writer, before allocating the child/shards or
// compiling/publishing any FK programs. A scope grants no public parent rights.
func (tx *TxContext) prepareScopedForeignParents(db *database, scope *relationScope, definitions []scm.Scmer, ignorecase bool) []*table {
	if tx.readySchemaLease(db) == nil || !tx.hasStatementUndo() {
		panic("scoped foreign declaration requires its original schema statement")
	}
	var parents []*table
	seen := make(map[*table]bool)
	for _, definition := range definitions {
		fields := mustScmerSlice(definition, "column definition")
		if len(fields) == 0 || fields[0].String() != "foreign" {
			continue
		}
		if len(fields) < 5 {
			panic("foreign declaration requires its complete endpoints")
		}
		var parent *table
		if fields[3].IsSlice() {
			parent = db.resolveNativeAddress(fields[3], tx)
		} else {
			parent = db.GetTableForTx(fields[3].String(), ignorecase, tx)
		}
		if parent == nil || parent.RuntimeOnly || parent.Ephemeral || parent.ScopedSchema {
			panic("scoped foreign declaration requires an existing ordinary parent")
		}
		tx.requireDeclarationEndpoint(parent, maintenanceAlter)
		if !seen[parent] {
			seen[parent] = true
			parents = append(parents, parent)
		}
	}
	sort.Slice(parents, func(i, j int) bool { return parents[i].Name < parents[j].Name })
	for _, parent := range parents {
		tx.recordSchema(parent, false, nil)
		tx.claimSchemaNativeInput(parent)
		tx.requireSchemaSystemProgramMutation(parent)
	}
	tx.retainScopedForeignScope(scope)
	return parents
}

// This is deliberately not recordSchema(RuntimeOnly): columns, allocator,
// shards, rows and scope lifetime are not restored by a public FK rollback.
func (tx *TxContext) recordScopedForeign(t *table, parents []*table, initial bool) int {
	if !scopedForeignChild(t) || tx.readySchemaLease(t.schema) == nil || !tx.hasStatementUndo() {
		panic("scoped foreign undo requires its original child and schema statement")
	}
	tx.claimSchemaMaintenance(t)
	db := t.schema
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	t.mu.Lock()
	t.ensureSchemaTriggerSlotsLocked()
	projection := schemaProjection{table: t, name: t.Name, scopedForeign: true, scopedForeignInitial: initial,
		foreign: append([]foreignKey(nil), t.Foreign...), triggers: schemaLogicalTriggers(t.Triggers),
		showColumns: t.showColumnsSnapshot.Load(), columnNames: t.columnNamesSnapshot.Load()}
	retainSchemaTriggerDefinitions(db, projection.triggers)
	t.mu.Unlock()
	projection.scopedForeignEndpoints = append([]*table{t}, parents...)
	for _, endpoint := range projection.scopedForeignEndpoints {
		endpoint.mu.Lock()
		for position, trigger := range endpoint.Triggers {
			if lifetime := trigger.scopedForeignLifetime; lifetime != nil && lifetime.child == t {
				projection.scopedForeignPrograms = append(projection.scopedForeignPrograms, scopedForeignProgramPreimage{table: endpoint, trigger: trigger, position: position})
			}
		}
		endpoint.mu.Unlock()
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	index := len(tx.schemas.undo)
	tx.schemas.undo = append(tx.schemas.undo, projection)
	return index
}

// Restore only this FK component, after ordinary row undo and under the same
// schema writer. A returned independent child survives explicit rollback; an
// unsuccessful constructor cannot leave an unreturned scoped generation.
func (tx *TxContext) restoreScopedForeign(before *schemaProjection, index int) bool {
	t, db := before.table, before.table.schema
	if !scopedForeignChild(t) || t.Name != before.name {
		panic("scoped foreign undo lost its exact native child")
	}
	db.schemalock.Lock()
	defer db.schemalock.Unlock()
	for _, endpoint := range before.scopedForeignEndpoints {
		endpoint.mu.Lock()
		kept := make([]TriggerDescription, 0, len(endpoint.Triggers))
		for _, trigger := range endpoint.Triggers {
			if lifetime := trigger.scopedForeignLifetime; lifetime == nil || lifetime.child != t {
				kept = append(kept, trigger)
			}
		}
		for _, program := range before.scopedForeignPrograms {
			if program.table == endpoint {
				position := min(program.position, len(kept))
				kept = append(kept, TriggerDescription{})
				copy(kept[position+1:], kept[position:])
				kept[position] = program.trigger
			}
		}
		endpoint.replaceSchemaTriggersLocked(kept)
		endpoint.mu.Unlock()
	}
	t.Foreign = before.foreign
	t.mu.Lock()
	before.triggers = tx.consumeSchemaTriggerUndoLocked(t, index)
	t.replaceSchemaTriggersLocked(schemaRestoreTriggers(before.triggers, t.Triggers))
	t.mu.Unlock()
	t.refreshForeignMemoryLocked()
	tx.publishRestoredSchemaMetadata(t, index)
	releaseSchemaTriggerDefinitions(db, before.triggers)
	if before.scopedForeignInitial && !before.scopedForeignReturned {
		if db.tables.Get(t.Name) == t {
			db.tables.Remove(t.Name)
		}
		t.relationLifetime.mu.Lock()
		delete(t.relationLifetime.tables, t)
		t.relationLifetime.mu.Unlock()
		t.retired.Store(true)
		if !t.isHiddenFromShowTables() {
			db.publishTableNamesLocked(db.catalogView().pendingNames)
		}
		return true
	}
	if before.dropped {
		if current := db.tables.Get(t.Name); current != nil && current != t {
			panic("scoped foreign undo cannot replace another native generation")
		}
		db.tables.Set(t.Name, t)
		if !t.isHiddenFromShowTables() {
			db.publishTableNamesLocked(db.catalogView().pendingNames)
		}
	}
	return false
}

// Scope close has already drained its data inputs. Public parent effects use a
// real schema statement and accepted DROP cleanup, never a post-hoc nil save.
func retireScopedForeignTable(tx *TxContext, db *database, target *table) bool {
	if !scopedForeignChild(target) || !target.relationLifetime.owns(target) {
		return false
	}
	db.schemalock.RLock()
	hasForeign := len(target.Foreign) != 0
	db.schemalock.RUnlock()
	if !hasForeign {
		return false
	}
	lifetime := target.scopedForeignLifetime.Load()
	lifetime.require()
	if !db.catalog.rootReady.Load() {
		panic("scoped foreign close lost its established native catalog root")
	}
	implicit := tx == nil
	retire := func(current *TxContext) bool {
		if !implicit {
			// An actual supplied original DROP joins its decision. Scope close
			// uses a separate zero-durable-effects frame after caller drain.
			current.retainScopedForeignScope(target.relationLifetime)
		}
		return withSchemaStatement(current, []*database{db}, schemaMutationSystemPrograms, func(current *TxContext) bool {
			if db.tables.Get(target.Name) != target || !target.relationLifetime.owns(target) {
				return false
			}
			parents := db.relatedSchemaTables(target.Name)
			return schemaMutation(current, parents, schemaMutationSystemPrograms, func(current *TxContext) bool {
				projection := current.recordScopedForeign(target, parents, false)
				access := db.GetWrite(current)
				defer access.Release()
				db.schemalock.Lock()
				defer db.schemalock.Unlock()
				if db.tables.Get(target.Name) != target {
					panic("scoped foreign retirement lost its exact native generation")
				}
				release := target.admitNativeMaintenance()
				defer release()
				target.requireUnleasedTriggerDeclarations(current)
				finish, _ := target.retireDroppedForeignDeclarationsLocked(current)
				defer finish()
				// Runtime obligations never entered durable parent rows. Do not
				// save/propose/markDirty, or create a checkpoint/export outcome.
				if !implicit {
					db.tables.Remove(target.Name)
					if !target.isHiddenFromShowTables() {
						db.publishTableNamesLocked(db.catalogView().pendingNames)
					}
					current.recordDrop(projection)
				}
				return true
			})
		})
	}
	if implicit {
		schemaAutocommit(func(current *TxContext) {
			retire(current)
			if len(current.schemaWriters(true)) != 0 {
				panic("runtime scoped close acquired a durable schema effect")
			}
		})
		// The existing exact-identity scope retirement now sees an FK-free
		// child and performs its usual transient disposal after this frame.
		return false
	}
	return retire(tx)
}

// A supplied active original caller cannot wait on its own public schema
// writer. A scope with real FK obligations joins that existing decision drain
// before closing starts; ordinary caller scratch retains its immediate policy.
func (scope *relationScope) retainScopedForeignClose(caller *TxContext) {
	scope.mu.Lock()
	tables := make([]*table, 0, len(scope.tables))
	for child := range scope.tables {
		tables = append(tables, child)
	}
	scope.mu.Unlock()
	for _, child := range tables {
		child.schema.schemalock.RLock()
		owned := false
		for _, foreign := range child.Foreign {
			if lifetime := foreign.scopedLifetime; lifetime != nil && lifetime.scope == scope && lifetime.child == child {
				lifetime.require()
				owned = true
				break
			}
		}
		child.schema.schemalock.RUnlock()
		if owned {
			caller.retainScopedForeignScope(scope)
			return
		}
	}
}
