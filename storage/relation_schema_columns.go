/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/launix-de/memcp/scm"
)

// An original decision owns the pending immutable header and its existing
// table declaration lease. Physical columns remain in the committed layout
// until the row decision; old input/reader descriptors are never rewritten.
type relationSchemaLayout struct {
	table   *table
	scope   *relationScope
	lease   *tableWriteLease
	view    *tableShowColumnsSnapshot
	retired map[string]bool
	keys    []uniqueKey
}

type relationSchemaLayoutChange struct {
	before *relationSchemaLayout
	after  *relationSchemaLayout
}

func (tx *transactionState) scopedRelationLayout(t *table) *relationSchemaLayout {
	if tx != nil {
		if layouts := tx.relationSchemaLayouts.Load(); layouts != nil {
			return (*layouts)[t]
		}
	}
	return nil
}

// Undo consumes the SAME completed native layout resource even after the row
// decision sets TxAborted. A selected header or table flag alone is no lease.
// The resource decision has drained constructors before this cold lookup.
func (tx *transactionState) retainedScopedRelationDDL(t *table) *relationSchemaLayout {
	layout := tx.scopedRelationLayout(t)
	if layout == nil {
		return nil
	}
	if t == nil || !t.Ephemeral || !t.ScopedSchema || t.PersistencyMode != Memory || layout.table != t ||
		layout.scope == nil || layout.scope != t.relationLifetime || !layout.scope.transactionalSchema || layout.scope.dataPolicy != relationCallerData {
		panic("scoped declaration undo lost its original relation scope")
	}
	resources := tx.resourceScope()
	resources.mu.Lock()
	defer resources.mu.Unlock()
	entry := resources.entries[fmt.Sprintf("relation-schema-layout/%p", t)]
	if entry == nil {
		panic("scoped declaration undo lost its native layout resource")
	}
	select {
	case <-entry.done:
	default:
		panic("scoped declaration undo requires a completed layout constructor")
	}
	lease, ok := entry.value.Any().(*tableWriteLease)
	if entry.failure != nil || !ok || lease == nil || lease != layout.lease ||
		lease.owner != &t.writeAdmission || lease.transaction != tx || !lease.declaration || lease.ddlTable.Load() != t {
		panic("scoped declaration undo lost its retained native DDL lease")
	}
	return layout
}

func (tx *TxContext) scopedColumnMutationAllowed(t *table) bool {
	return tx != nil && tx.State == TxActive && tx.mutationOperation != nil && tx.scopedRelationLayout(t) != nil
}

// Caller owns tx.mu. Readers borrow one immutable native header at operator
// setup, just as public column declarations do; there is no row-loop lock.
func (tx *transactionState) storeScopedRelationLayout(layout *relationSchemaLayout) {
	current := make(map[*table]*relationSchemaLayout)
	if previous := tx.relationSchemaLayouts.Load(); previous != nil {
		current = maps.Clone(*previous)
	}
	current[layout.table] = layout
	tx.relationSchemaLayouts.Store(&current)
}

// Match the existing native scratch/input owner: a supplied handle or an
// Ephemeral flag alone conveys neither a connection nor a lexical namespace.
// Both declaration construction and physical inputs attest this same slot.
func (tx *TxContext) requireScopedRelationOwner(t *table) *relationScope {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted ||
		tx.coordinator != nil || tx.remoteObject != nil || tx.remoteInvocation || tx.relationData != nil ||
		t == nil || !t.Ephemeral || !t.ScopedSchema || t.PersistencyMode != Memory || t.dataOwner != nil ||
		activeReplication(t.schema) != nil || sharedClusterDatabase(t.schema.Name) {
		panic("column declaration requires its original local caller-owned relation")
	}
	scope := t.relationLifetime
	if scope == nil || !scope.transactionalSchema || scope.dataPolicy != relationCallerData ||
		tx.Session.IsNil() || scope.owner != relationScopeOwnerFor(tx.Session) || !scope.owns(t) {
		panic("column declaration belongs to another native relation scope owner")
	}
	if GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t ||
		!t.visibleIn(tx, t.schema.catalogView().version) {
		panic("column declaration lost its native relation generation")
	}
	// A retained handle to an earlier DROP/recreate generation cannot mutate
	// the replacement or a table outside this caller's current lexical slots.
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.closing || scope.schemaClosed.Load() {
		panic("relation scope is closed")
	}
	found := false
	if slots := scope.schemaSlots.Load(); slots != nil {
		for _, slot := range *slots {
			view := slot.view.Load()
			if view != nil && view.visible(tx) == t {
				if view.constructing || view.owner != nil && view.owner != tx.transactionState {
					panic("relation schema slot has an unfinished native owner")
				}
				found = true
			}
		}
	}
	if !found {
		panic("column declaration is outside its native lexical generation")
	}
	return scope
}

func (tx *TxContext) requireScopedColumnOwner(t *table) *relationScope {
	if t != nil && (t.mutationReadOnly || t.transitionRelation != nil) {
		panic("native result relation is read-only")
	}
	return tx.requireScopedRelationOwner(t)
}

// The existing column layout owner admits only retirement and removal of an
// exact named default. Both publish immutable headers in the SAME schema
// journal; no public catalog decision, row rewrite or independent owner exists.
func (tx *TxContext) alterScopedColumn(t *table, name, operation string, ifExists bool, expectedInput scm.Scmer, comparison *bool) bool {
	if operation != "drop" && operation != "drop_default" {
		panic("unsupported scoped stored-column declaration operation")
	}
	retiring := operation == "drop"
	if !retiring && comparison != nil {
		panic("column name comparison is only valid for column DROP")
	}
	scope := tx.requireScopedColumnOwner(t)
	finish := tx.beginCatalogConstruction(catalogValidationConstruction, nil, t)
	defer finish()
	releaseScope := scope.beginUse()
	defer releaseScope()
	tx.requireDeclarationEndpoint(t, maintenanceAlter)
	lease := tx.admitScopedRelationLayout(t, scope)
	access := t.schema.GetWrite(tx)
	defer access.Release()
	tx.requireScopedColumnOwner(t)
	t.schema.schemalock.Lock()
	defer t.schema.schemalock.Unlock()
	t.mu.Lock()
	lifecycle := false
	for _, tr := range t.Triggers {
		lifecycle = lifecycle || tr.Timing == AfterDropColumn
	}
	t.mu.Unlock()
	if retiring && lifecycle {
		panic("transactional column retirement requires lifecycle consumers to be removed")
	}
	before := tx.scopedRelationLayout(t)
	columns := before.view.metadata.columnNames.declarations
	ordinal := -1
	if retiring {
		ordinal = columnDropOrdinal(columns, name, comparison)
	} else {
		for i, c := range columns {
			if c.DefaultName != "" && strings.EqualFold(c.DefaultName, name) {
				ordinal = i
				break
			}
		}
	}
	if ordinal < 0 {
		if !retiring || ifExists {
			return false
		}
		panic("drop column does not exist: " + t.Name + "." + name)
	}
	c := columns[ordinal]
	if !expectedInput.IsNil() {
		requireExpectedStoredColumnInput(c, expectedInput)
	}
	retired := before.retired
	if retiring {
		// Direct native retirement keeps the existing atomic default cleanup.
		// SQL's explicit dependency guard still requires DROP CONSTRAINT first.
		if !c.Default.IsNil() || c.DefaultName != "" || c.DefaultExpression != "" || c.DefaultDeferred {
			columns = append([]*column(nil), columns...)
			c = cloneStoredColumnDeclaration(c)
			c.Alter("default", scm.NewNil())
			columns[ordinal] = c
		}
		d := &catalogColumnDrop{t.Name, t.RuntimeIdentity, c.Name, c.displayName(), ordinal, storedColumnTypeOf(c)}
		if err := validateColumnDropShape(d); err != nil {
			panic(err)
		}
		projection := newCatalogNativeProjection(t.schema)
		projection.keys[t] = before.keys
		projection.indexes[t] = before.view.metadata.logicalIndexes
		columns = t.projectStoredColumnDrop(d, columns, projection)
		retired = maps.Clone(before.retired)
		if retired == nil {
			retired = make(map[string]bool)
		}
		retired[c.Name] = true
	} else {
		if c.IsTemp || isRuntimeComputedColumn(c) {
			panic("default removal requires an ordinary stored declaration")
		}
		c = cloneStoredColumnDeclaration(c)
		c.Alter("drop_default", scm.NewNil())
		columns = append([]*column(nil), columns...)
		columns[ordinal] = c
	}
	view, _ := replaceStoredColumnMetadata(t, before.view, columns, t.columnNamesSnapshot.Load())
	after := &relationSchemaLayout{table: t, scope: scope, lease: lease, view: view, retired: retired, keys: before.keys}
	change := &relationSchemaChange{scope: scope, layout: &relationSchemaLayoutChange{before, after}}
	// Reattest the completion boundary after validation: another operator may
	// have entered while this builder was preparing its immutable header. All
	// gates below are existing cold input/statement owners; no wait, callback or
	// schema acquisition occurs while they are held.
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tr := range t.Triggers {
		if retiring && tr.Timing == AfterDropColumn {
			panic("column retirement acquired a lifecycle consumer")
		}
	}
	t.writeAdmission.mu.Lock()
	defer t.writeAdmission.mu.Unlock()
	if t.writeAdmission.declaration != tx.transactionState || t.writeAdmission.statement != nil ||
		t.writeAdmission.writers[tx.transactionState].unframedCallbacks {
		panic("column declaration input is in use by a native producer")
	}
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.dataInputs[tx.transactionState] != 0 {
		panic("column declaration input is in use by the original caller")
	}
	tx.noteStatementMutation(t)
	scope.schemaDecisions++
	tx.mu.Lock()
	tx.relationSchemaChanges = append(tx.relationSchemaChanges, change)
	tx.storeScopedRelationLayout(after)
	tx.mu.Unlock()
	return true
}

func (tx *transactionState) restoreScopedRelationLayout(change *relationSchemaLayoutChange) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.storeScopedRelationLayout(change.before)
}

// Ordinary query preparation may install native temporary computed columns
// while borrowing this same endpoint's DDL lease. They retain their existing
// query/cache lifetime, not the SQL stored-column decision or its row Undo.
func (tx *TxContext) refreshScopedRuntimeColumns(t *table) {
	t.schema.schemalock.Lock()
	defer t.schema.schemalock.Unlock()
	before := tx.scopedRelationLayout(t)
	if before == nil {
		return
	}
	columns := append([]*column(nil), before.view.metadata.columnNames.declarations...)
	for _, c := range t.columnDeclarations() {
		if !c.IsTemp {
			continue
		}
		found := false
		for _, previous := range columns {
			found = found || previous.Name == c.Name
		}
		if !found {
			columns = append(columns, c)
		}
	}
	if len(columns) == len(before.view.metadata.columnNames.declarations) {
		return
	}
	view, _ := replaceStoredColumnMetadata(t, before.view, columns, t.columnNamesSnapshot.Load())
	after := *before
	after.view = view
	tx.mu.Lock()
	tx.storeScopedRelationLayout(&after)
	tx.mu.Unlock()
}

// The resource decision has already joined checked producers and row Undo.
// Its retained endpoint DDL lease prevents a rebuild from discarding original
// columns before this boundary. No shard payload is deleted or reinterpreted.
func (tx *transactionState) publishScopedRelationLayouts() {
	layouts := tx.relationSchemaLayouts.Load()
	if layouts == nil {
		return
	}
	for t, layout := range *layouts {
		// A property-only change owns a selected header too. Baseline journal
		// entries after rewind retain the exact published header and need no
		// publication. This uses the existing immutable view, not a new tracker.
		if layout.view.metadata.columnNames == t.columnNamesSnapshot.Load() && sameLogicalIndexes(layout.view.metadata.logicalIndexes, t.LogicalIndexes) && sameUniqueKeys(layout.keys, t.Unique) {
			continue
		}
		access := t.schema.GetWrite(nil)
		func() {
			defer access.Release()
			t.schema.schemalock.Lock()
			defer t.schema.schemalock.Unlock()
			if GetDatabase(t.schema.Name) != t.schema || t.schema.tables.Get(t.Name) != t || !layout.scope.owns(t) {
				panic("relation column decision lost its native generation")
			}
			t.Columns = append([]*column(nil), layout.view.metadata.columnNames.declarations...)
			t.Unique = layout.keys
			t.LogicalIndexes = layout.view.metadata.logicalIndexes
			if len(layout.retired) != 0 && t.DroppedColumns == nil {
				t.DroppedColumns = make(map[string]bool)
			}
			for name := range layout.retired {
				t.DroppedColumns[name] = true
			}
			t.publishShowColumnsSnapshot(true)
		}()
	}
}

// Shared finite scoped-header setup, owned by the existing native schema journal.
func (tx *TxContext) admitScopedRelationLayout(t *table, scope *relationScope) *tableWriteLease {
	tx.getOrComputeResource(fmt.Sprintf("relation-schema-retirement/%p", scope), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.NewAny(&relationSchemaRetirement{scope})
	}))
	// The actual endpoint owner upgrades only this already-attested scoped
	// transaction's completed writer. A raw retained callback or active producer
	// refuses the change before any header publication, without waiting on T.
	value := tx.getOrComputeResource(fmt.Sprintf("relation-schema-layout/%p", t), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		lease, err := t.writeAdmission.admit(scanQueryContext(tx, context.Background()), tx.transactionState, tableScopedDeclarationAdmission, false, t)
		if err != nil {
			panic(err)
		}
		ready := false
		defer func() {
			if !ready {
				_ = lease.Close()
			}
		}()
		lease.retainDDL(t, tx.transactionState)
		tx.requireScopedColumnOwner(t)
		layout := &relationSchemaLayout{table: t, scope: scope, lease: lease, view: t.catalogVisibleMetadata(), keys: append([]uniqueKey(nil), t.Unique...)}
		// Even a later validation refusal retains this exact endpoint resource
		// through T. Its baseline journal entry keeps scope close from waiting
		// for that resource before the original decision can release it.
		scope.mu.Lock()
		scope.schemaDecisions++
		scope.mu.Unlock()
		tx.mu.Lock()
		tx.relationSchemaChanges = append(tx.relationSchemaChanges, &relationSchemaChange{scope: scope,
			layout: &relationSchemaLayoutChange{layout, layout}})
		tx.storeScopedRelationLayout(layout)
		tx.mu.Unlock()
		ready = true
		return scm.NewAny(lease)
	}))
	lease, ok := value.Any().(*tableWriteLease)
	if !ok || lease == nil || lease.owner != &t.writeAdmission || lease.transaction != tx.transactionState {
		panic("column declaration lost its native endpoint lease")
	}
	return lease
}
