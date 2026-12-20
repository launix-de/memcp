/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

type schemaDescriptionLease struct {
	database    *database
	transaction *transactionState
	namespace   *databaseLocalDeclarationLease
	closed      atomic.Bool
	once        sync.Once
	bytes       uint
}

func (lease *schemaDescriptionLease) requireSchemaRead(tx *TxContext, db *database) {
	if lease == nil || lease.closed.Load() || lease.database != db || tx == nil || tx.transactionState != lease.transaction || tx.State != TxActive || tx.decisionStarted ||
		lease.namespace == nil || lease.namespace.maintenance || databases.Get(db.Name) != db ||
		tx.remoteObject != nil || tx.remoteInvocation || tx.coordinator != nil || activeReplication(db) != nil || sharedClusterDatabase(db.Name) {
		panic("native schema description lost its actual local original admission")
	}
	if ctx := scanQueryContext(tx, nil); ctx != nil && ctx.Err() != nil {
		panic(ctx.Err())
	}
}

func (*schemaDescriptionLease) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("native schema description admission cannot be persisted")
}

func (*schemaDescriptionLease) String() string { return "<native schema description admission>" }

func (lease *schemaDescriptionLease) Close() error {
	lease.once.Do(func() {
		lease.closed.Store(true)
		// Fields remain immutable: an admitted native reader may be checking
		// its receipt while terminal resource drain publishes closed=true.
		if lease.namespace != nil {
			_ = lease.namespace.Close()
		}
		lease.database.adjustMetadataMemory(lease.bytes, 0)
	})
	return nil
}

// The local catalog stores ACID rows privately even when their writer
// requires serializable validation for its own reads.
func (tx *TxContext) hasLocalCatalog(db *database) bool {
	if db == nil || db == systemSchemaDB || databases.Get(db.Name) != db || tx.remoteObject != nil || tx.remoteInvocation || tx.coordinator != nil {
		return false
	}
	if replicationStarting.Load() || replication.Load() != nil || sharedClusterDatabase(db.Name) {
		return false
	}
	view := db.legacyCatalog.Load()
	return view != nil && view.descriptions.Load() != nil
}

// False means retain the existing full read/materialization path. A published
// directory is only a candidate: the pinned factory separately attests actual
// initialization completion under its existing owner, never a raw state read.
func (tx *TxContext) canDescribeLocally(db *database) bool {
	return tx.serializable.Load() == nil && tx.hasLocalCatalog(db)
}

func (tx *TxContext) admitSchemaDescription(db *database) {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted {
		panic("schema description requires its active original transaction")
	}
	if lease := tx.schemaLease(db); lease != nil {
		if lease.write || lease.readLocked.Load() {
			tx.readSchema(db, schemaReadDefinitions, nil, nil)
			db.GetRead(tx).Release() // existing full input admission may still be cold
			return
		}
		if description := lease.description.Load(); description != nil {
			tx.readSchema(db, schemaReadDescriptions, nil, description)
			return
		}
	}
	if !tx.canDescribeLocally(db) {
		tx.readSchema(db, schemaReadDefinitions, nil, nil)
		db.GetRead(tx).Release()
		return
	}
	key := fmt.Sprintf("native-schema-description:%p", db)
	value := tx.getOrComputeResource(key, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		description := &schemaDescriptionLease{database: db, transaction: tx.transactionState}
		ready := false
		defer func() {
			if !ready {
				_ = description.Close()
			}
		}()
		// The existing schema->namespace owner rechecks registered locality and
		// excludes backend/mode/database replacement. No table or row lock spans it.
		description.namespace = db.admitLocalCatalog(false)
		if !tx.canDescribeLocally(db) {
			panic("native schema description input changed during admission")
		}
		// The actual local pin excludes published mode/backend replacement.
		// Remaining COLD->SHARED writes belong to initializeSchemaSnapshot:
		// its catalogMu publishes schemaInitializing before releasing for I/O.
		// Check that flag FIRST under the same owner. A failed initializer can
		// have deferred a name directory without completing runtime admission.
		db.catalogMu.Lock()
		initialized := !db.schemaInitializing.Load() && db.srState != COLD
		db.catalogMu.Unlock()
		if !initialized {
			// Drop the temporary pin before the established full loader, which
			// may itself need native maintenance/publication authority.
			_ = description.Close()
			tx.readSchema(db, schemaReadDefinitions, nil, nil)
			db.GetRead(tx).Release()
			ready = true
			return scm.NewNil()
		}
		tx.readSchema(db, schemaReadDescriptions, nil, description)
		description.bytes = uint(unsafe.Sizeof(*description))
		db.adjustMetadataMemory(0, description.bytes)
		ready = true
		return scm.NewAny(description)
	}))
	if value.IsNil() {
		return // actual factory took the existing full initialization path
	}
	description, ok := value.Any().(*schemaDescriptionLease)
	if !ok || description == nil {
		panic("schema description requires its actual native resource")
	}
	description.requireSchemaRead(tx, db)
	lease := tx.schemaLease(db)
	if lease == nil {
		panic("schema description lost its original schema lease")
	}
	lease.description.Store(description)
}

// The caller has admitted a schema description. Keep the table inside the
// native lookup, paired with the directory that selected its generation.
func (db *database) lookupDescription(requested string, ignoreCase bool) (*schemaDescriptionDirectory, *table) {
	view := db.catalogView().descriptions.Load()
	if view == nil {
		panic("native schema description lost its accepted directory")
	}
	t := view.exact[requested]
	if ignoreCase {
		canonical, present := view.folded[scm.CaseFoldKey(requested)]
		if present && canonical == "" {
			panic("ambiguous table name: " + requested)
		}
		if present {
			t = view.exact[canonical]
		}
	}
	return view, t
}

// A reset selects a private epoch until the schema decision publishes it.
// A local observer reads only the immutable generation and the atomic allocator
// snapshot. It never follows a provisional name or upgrades to row admission.
func describeTableIDs(tx *TxContext, schema, name string, ignoreCase bool) scm.Scmer {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted {
		panic("schema description requires its active original transaction")
	}
	db := GetDatabase(schema)
	if db == nil {
		return scm.NewNil()
	}
	tx.admitSchemaDescription(db)
	if db.schemaRecoveryRequired.Load() {
		panic("native schema description requires recovery of its original publication")
	}
	lease := tx.schemaLease(db)
	if lease == nil || lease.write || lease.readLocked.Load() {
		// Writers, serializable readers and distributed sources retain full
		// admission, including transaction-local epochs and cluster authority.
		t := db.GetTableForTx(name, ignoreCase, tx)
		if t == nil {
			return scm.NewNil()
		}
		return t.observeTableIDs(tx)
	}
	_, t := db.lookupDescription(name, ignoreCase)
	if t == nil {
		return scm.NewNil()
	}
	if t.RuntimeIdentity == "" {
		panic("table allocator current-value provenance is unavailable for a legacy table without native identity")
	}
	return tableAllocatorObservation(t.localTableAllocator())
}

// DescribeTable is an effectful generic descriptive-input constructor, not a table constructor.
// A public name is resolved only in the selected immutable namespace. Missing
// accepted CREATE never falls through to a stronger name/table lookup. A caller
// may instead present a real already-owned table input; that path reuses its
// existing NativeIdentity/input and scope lifetime, never new weak rights.
func DescribeTable(tx *TxContext, schema string, input scm.Scmer, ignoreCase bool) *schemaTableDescriptionInput {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted {
		panic("schema description requires its active original transaction")
	}
	if !input.IsString() && !input.IsCustom(TagTable) {
		panic("schema description requires a public name or an actual native table input")
	}
	db := GetDatabase(schema)
	if db == nil {
		return nil
	}
	var name string
	var description *schemaTableDescription
	var constraints scm.Scmer
	var identity string
	if input.IsCustom(TagTable) {
		t := TableFromScmer(input)
		if t == nil || t.schema != db {
			panic("schema description input belongs to another database")
		}
		t.NativeIdentity(tx, schemaReadDefinitions, nil)
		name = t.visibleNameAt(tx, db.catalogView())
		identity = t.RuntimeIdentity
		if layout := tx.scopedRelationLayout(t); layout != nil {
			description, constraints = layout.view.metadata.description, layout.view.metadata.constraints
		} else if snapshot := t.declarationMetadataForTx(tx, nil); snapshot != nil {
			description, constraints = snapshot.metadata.description, snapshot.metadata.constraints
		}
	} else {
		if !input.IsString() {
			panic("schema description requires a public name or an actual native table input")
		}
		tx.admitSchemaDescription(db)
		if db.schemaRecoveryRequired.Load() {
			panic("native schema description requires recovery of its original publication")
		}
		requested := input.String()
		if tx.readySchemaLease(db) != nil {
			// The caller ALREADY owns the actual definition writer. No descriptor
			// is used to obtain this right, and CREATE/DROP/rename use its working cut.
			t := db.GetTableForTx(requested, ignoreCase, tx)
			if t == nil {
				return nil
			}
			name = t.rawVisibleName()
			identity = t.RuntimeIdentity
			if snapshot := t.declarationMetadataForTx(tx, nil); snapshot != nil {
				description, constraints = snapshot.metadata.description, snapshot.metadata.constraints
			}
		} else {
			view, t := db.lookupDescription(requested, ignoreCase)
			if t == nil {
				return nil
			}
			name, description, constraints = view.names[t], view.tables[t], view.constraints[t]
			// Incarnation is immutable generation data, not a live native input.
			identity = t.RuntimeIdentity
		}
	}
	if description == nil {
		return nil
	}
	return &schemaTableDescriptionInput{name: name, identity: identity, description: description, constraints: constraints}
}

// DescribeTables enumerates only the native descriptive namespace. Admission and
// serializable/remote handling stay with the same original owner as DescribeTable.
// A private writer sees its working names; other readers see the accepted cut.
func DescribeTables(tx *TxContext, schema string) scm.Scmer {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive || tx.decisionStarted {
		panic("schema description requires its active original transaction")
	}
	db := GetDatabase(schema)
	if db == nil {
		return scm.NewSlice(nil)
	}
	tx.admitSchemaDescription(db)
	if db.schemaRecoveryRequired.Load() {
		panic("native schema description requires recovery of its original publication")
	}
	if tx.readySchemaLease(db) != nil {
		return db.ShowTables(tx)
	}
	directory := db.catalogView().descriptions.Load()
	if directory == nil {
		panic("native schema description lost its accepted directory")
	}
	result := make([]scm.Scmer, 0, len(directory.names))
	for _, name := range directory.names {
		result = append(result, scm.NewString(name))
	}
	return scm.NewSlice(result)
}

// A captured immutable descriptive value has no DB, Tx, table, lease, Proc or
// native-input authority. Its pure header graph may outlive rollback/drop as
// ordinary old data; it cannot re-resolve or admit a current generation.
type schemaTableDescriptionInput struct {
	name        string
	identity    string
	description *schemaTableDescription
	constraints scm.Scmer
}

// Derive the existing generic Go-value tag from its actual value owner. Reject
// all other representations BEFORE Any(), which can decode e.g. BSON data.
var schemaDescriptionInputTag = scm.NewAny((*schemaTableDescriptionInput)(nil)).GetTag()

func (*schemaTableDescriptionInput) MarshalJSON() ([]byte, error) {
	return nil, fmt.Errorf("captured schema description is lexical data, not a persistent input recipe")
}

func (*schemaTableDescriptionInput) String() string { return "<captured schema description data>" }

// DescribeColumn is a pure indexed read of already constructed immutable data.
// It performs no namespace lookup, authority refresh, locking, loading, resource
// acquisition, traversal, callback or accounting. Missing input stays nil.
func DescribeColumn(input *schemaTableDescriptionInput, column string, ignoreCase bool) scm.Scmer {
	if input == nil {
		return scm.NewNil()
	}
	return scm.NewSlice([]scm.Scmer{scm.NewString(input.name), input.description.column(column, ignoreCase)})
}

// Enumerating k published declaration columns costs O(k), without native table
// lookups, callbacks, statistics, row access or authority upgrades.
func DescribeColumns(input *schemaTableDescriptionInput) scm.Scmer {
	if input == nil {
		return scm.NewSlice(nil)
	}
	result := make([]scm.Scmer, len(input.description.columns))
	for i, column := range input.description.columns {
		result[i] = column.value
	}
	return scm.NewSlice(result)
}

func DescribeConstraints(input *schemaTableDescriptionInput) scm.Scmer {
	if input == nil || input.constraints.IsNil() {
		return emptyTableConstraints
	}
	return input.constraints
}

// DescribeIdentity is a pure scalar projection of the SAME captured namespace
// and generation as DescribeColumn. The UUID is descriptive data, never a
// TagTable, lease, native-input receipt or means of re-resolving a current row.
// Preserve NativeIdentity's absent/invalid value contract without borrowing
// that execution owner's full definition admission.
func DescribeIdentity(input *schemaTableDescriptionInput) scm.Scmer {
	if input == nil || input.identity == "" {
		return scm.NewNil()
	}
	if id, err := uuid.Parse(input.identity); err != nil || id == uuid.Nil {
		panic("native relation identity is invalid")
	}
	return scm.NewString(input.identity)
}
