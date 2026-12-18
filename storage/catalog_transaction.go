/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"github.com/launix-de/memcp/scm"
	"sync/atomic"
)

// The normal catalog reserves names for both committed and unpublished tables.
// One immutable publication determines visibility and case-folded lookup, so a
// multi-table decision never becomes a sequence of individually visible names.
type catalogSnapshot struct {
	descriptions atomic.Pointer[schemaDescriptionDirectory]
	version      uint64
	exact        map[string]*table
	names        map[*table]string
	pendingExact map[string]map[string]*table
	pendingNames map[string]map[*table]string
	folded       map[string]string
	pending      map[string]map[string]string
}
type catalogVersion struct{ atomic.Uint64 }

func (v *catalogVersion) MarshalJSON() ([]byte, error) { return json.Marshal(v.Load()) }
func (v *catalogVersion) UnmarshalJSON(data []byte) error {
	var value uint64
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	v.Store(value)
	return nil
}

func (db *database) catalogView() *catalogSnapshot {
	if view := db.legacyCatalog.Load(); view != nil {
		return view
	}
	return &catalogSnapshot{version: db.catalogVersion}
}

// Pair the immutable logical cut with its runtime directory. DROP detaches
// physical entries after the cut; an old cut cannot consume a partial detach.
func (db *database) catalogTablesSnapshot() (*catalogSnapshot, []*table) {
	for {
		view := db.legacyCatalog.Load()
		tables := db.tables.GetAll()
		if db.legacyCatalog.Load() != view {
			continue
		}
		if view == nil {
			view = &catalogSnapshot{version: db.catalogVersion}
		}
		return view, tables
	}
}

// A live zero-version constructor is private under both native visibility
// profiles. Reject a foreign handle before waiting for its creator's schema
// writer. A negative answer grants no rights and still requires full binding.
func (t *table) foreignPrivateConstructor(tx *TxContext) bool {
	creator := t.creator.Load()
	return creator != nil && t.CatalogVersion.Load() == 0 && (tx == nil || tx.transactionState != creator)
}

func (t *table) committedAt(version uint64) bool {
	if t.droppedAt(version) {
		return false
	}
	if t.ScopedSchema {
		if t.CatalogVersion.Load() != 0 {
			return true
		}
		owner := t.creator.Load()
		return owner != nil && owner.relationSchemaDecision.Load() == relationSchemaCommitted
	}
	if t.CreatorTxID == "" {
		return true
	}
	return t.CatalogVersion.Load() != 0 && t.CatalogVersion.Load() <= version
}
func (t *table) visibleIn(tx *TxContext, version uint64) bool {
	if tx.ownsTableDrop(t) || t.droppedAt(version) {
		return false
	}
	// Current ordinary CREATE is private to its actual schema Undo owner.
	// Empty legacy CreatorTxID alone does not make that live constructor public.
	if t.CreatorTxID == "" && t.creator.Load() != nil {
		return tx.ownsSchemaCreatedTable(t)
	}
	if t.committedAt(version) {
		return true
	}
	return tx != nil && tx.State == TxActive && (tx.ownsPendingTable(t) || tx.ownsScopedTable(t))
}

// NativeIdentity projects the existing persisted generation identity. A stale
// handle or another transaction's unpublished generation cannot become an
// authority merely because its former name still exists in the catalog.
// Local legacy identities are checkpointed by the load producer. Other schemas
// may still lack one; a getter must never allocate one on their publisher's behalf.

// A registered canonical cache is an independent native runtime object. Its
// immutable constructor profile excludes private/scoped relations and durable
// dot-prefixed tables; spelling or a caller's runtime_only flag grants nothing.
// The existing query reader retains its cache lifetime, not the user Tx journal.
func (db *database) sharedRuntimeCache(address scm.Scmer, tx *TxContext) *table {
	name := scm.String(address)
	var t *table
	if address.IsSlice() {
		// Select the version's actual installed generation, not a v1 name hint.
		// The complete registered-cache and native authority checks follow.
		fields := nativeTableAddressFields(address)
		t = db.nativeAddressTable(fields[0].String(), fields[2].String(), fields[3].String())
		if t != nil {
			name = t.Name
		}
	} else {
		t = db.tables.Get(name)
	}
	if t == nil || t.runtimeCacheDatabase != db || t.runtimeCacheIncarnation != db.incarnationID() ||
		t.schema != db || !t.RuntimeOnly || !t.isEphemeralQueryTable() ||
		t.Ephemeral || t.ScopedSchema || t.relationLifetime != nil || t.dataOwner != nil ||
		t.transitionRelation != nil || t.RuntimeIdentity == "" || t.CreatorTxID != "" || t.CatalogDecisionID != "" ||
		t.creator.Load() != nil || t.retired.Load() || t.dropVersion.Load() != 0 {
		return nil
	}
	if GetDatabase(db.Name) != db {
		panic("runtime cache database was replaced")
	}
	// Preserve real tenant authority before reattesting the registered object.
	// This may acquire a missing MOSI grant; it never joins definitionMu.
	db.GetRead(tx).Release()
	if GetDatabase(db.Name) != db {
		panic("runtime cache database was replaced")
	}
	if address.IsSlice() && db.resolveNativeAddress(address, tx) != t {
		return nil
	}
	if !tx.retainQueryTable(t) || db.tables.Get(name) != t || t.retired.Load() {
		return nil
	}
	t.requireCatalogDataVisibility(tx)
	return t
}

func (db *database) GetTableForTx(name string, ignoreCase bool, tx *TxContext) *table {
	db.ensureLoaded()
	if cache := db.sharedRuntimeCache(scm.NewString(name), tx); cache != nil {
		return cache
	}
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	return db.loadedTableForTx(name, ignoreCase, tx)
}

// The caller owns a definition read or exclusive schema initialization.
func (db *database) loadedTableForTx(name string, ignoreCase bool, tx *TxContext) *table {
	var selected *table
	if len(name) != 0 && name[0] == '.' {
		selected = db.tables.Get(name)
		if selected != nil && selected.isHiddenFromShowTables() && selected.visibleIn(tx, db.catalogVersion) {
			return selected
		}
	}
	if ignoreCase {
		if names := db.foldedTableNames.Load(); names != nil {
			if physical, found := (*names)[scm.CaseFoldKey(name)]; found {
				if physical == "" {
					panic("ambiguous table name: " + name)
				}
				selected = db.tables.Get(physical)
			}
		}
	} else if names := db.exactTableNames.Load(); names != nil {
		selected = (*names)[name]
	}
	if selected != nil && !selected.retired.Load() && selected.visibleIn(tx, db.catalogVersion) {
		return selected
	}
	return db.getLegacyTempTable(name, tx, db.catalogVersion)
}

func (tx *TxContext) hasCatalogIntents() bool {
	return tx != nil && (tx.catalogIntents.Load() != nil || tx.publicDeclarationPosition() != 0)
}

func (db *database) showTableMetadata(tx *TxContext) scm.Scmer {
	db.ensureLoaded()
	view, tables := db.catalogTablesSnapshot()
	rows := make([]scm.Scmer, 0, len(tables))
	for _, t := range tables {
		if !t.visibleIn(tx, view.version) || t.isHiddenFromShowTables() {
			continue
		}
		engine := showEngineStr(t)
		stats := t.statistics()
		memory := showBuildMemory(t.residentMemory()).Slice()
		rows = append(rows, scm.NewSlice(append(memory, []scm.Scmer{
			scm.NewString("name"), scm.NewString(t.visibleNameAt(tx, view)),
			scm.NewString("engine"), scm.NewString(engine),
			scm.NewString("row_count"), scm.NewInt(stats.rowCount),
			scm.NewString("collation"), scm.NewString(t.Collation),
			scm.NewString("comment"), scm.NewString(t.Comment),
		}...)))
	}
	return scm.NewSlice(rows)
}

func (db *database) incarnationID() string {
	if id := db.incarnation.Load(); id != nil {
		return *id
	}
	return ""
}

func (tx *transactionState) pendingCatalogKey() string {
	if identity := tx.catalogIdentity.Load(); identity != nil {
		return identity.Decision
	}
	return ""
}
func (tx *transactionState) ownsPendingTable(t *table) bool {
	if tx == nil || t == nil || t.schema == nil {
		return false
	}
	identity := tx.catalogIdentity.Load()
	durable := tx.walTxID.Load()
	return identity != nil && durable != nil && *durable == t.CreatorTxID && identity.Decision == t.CatalogDecisionID && identity.Incarnation == t.CreatorIncarnation && identity.Namespace == t.CreatorNamespace && identity.Database == t.schema.Name
}

func (tx *TxContext) catalogIntentTables() []*table {
	if intents := tx.catalogIntents.Load(); intents != nil {
		return *intents
	}
	return nil
}

func (tx *transactionState) ownsScopedTable(t *table) bool {
	if tx == nil || t == nil || !t.ScopedSchema {
		return false
	}
	durable := tx.walTxID.Load()
	return durable != nil && *durable == t.CreatorTxID
}
