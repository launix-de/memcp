/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "maps"
import "sort"
import "unsafe"
import "strings"
import "unicode/utf8"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"

// V16 remains the historical fresh nullable-only reader domain. New appends
// retain the existing V19 immutable historical-prefix recipe, including genuine
// NULL without a future DEFAULT. Neither profile installs a private packed slot.
type catalogColumnAppend struct {
	Table               string                           `json:"table"`
	Identity            string                           `json:"identity"`
	Ordinal             int                              `json:"ordinal"`
	Name                string                           `json:"name"`
	Type                storedColumnType                 `json:"type"`
	EnumValues          []string                         `json:"enum_values,omitempty"`
	Properties          columnDeclarationProperties      `json:"properties,omitempty"`
	Comment             string                           `json:"comment,omitempty"`
	Initialization      *catalogColumnInitialization     `json:"initialization,omitempty"`
	NameBinding         *columnNameBinding               `json:"name_binding,omitempty"`
	ExclusiveProperties []string                         `json:"exclusive_properties,omitempty"`
	RowInitialization   *catalogColumnDefaultDeclaration `json:"row_initialization,omitempty"`
	GeneratedIDs        *columnIDGeneration              `json:"generated_ids,omitempty"`
}

func (d catalogColumnAppend) column() *column {
	c := &column{Name: d.Name, Typ: d.Type.Type, Typdimensions: append([]int(nil), d.Type.Dimensions...), AllowNull: d.Type.Nullable, Collation: d.Type.Collation, EnumValues: append([]string(nil), d.EnumValues...), DeclarationProperties: maps.Clone(d.Properties), Comment: d.Comment}
	if d.NameBinding != nil {
		c.visibleName = d.NameBinding.Visible
	}
	if d.Initialization != nil {
		c.Default, c.DefaultName = d.Initialization.Default, d.Initialization.DefaultName
		c.InitialValue, c.InitialValues = d.Initialization.Value, maps.Clone(d.Initialization.Extents)
	}
	if d.RowInitialization != nil {
		r := d.RowInitialization
		c.Default, c.DefaultName, c.DefaultExpression, c.DefaultDeferred = r.Value, r.Name, r.Expression, r.Deferred
	}
	if d.GeneratedIDs != nil {
		c.AutoIncrement, c.generatedIDs = true, d.GeneratedIDs
	}
	c.UpdateSanitizer()
	if d.Initialization != nil && c.sanitizer != nil {
		c.Default = c.sanitizer(c.Default)
		c.InitialValue = c.sanitizer(c.InitialValue)
	}
	return c
}

// Fresh declarations own these scalar strings; same-slot clones normally
// borrow them. This finite payload walk never traverses executable values.
func columnAppendStrings(name, typ, collation, comment string, labels []string, properties columnDeclarationProperties) uint {
	bytes := uint(len(name) + len(typ) + len(collation) + len(comment))
	for _, label := range labels {
		bytes += uint(len(label))
	}
	for key, value := range properties {
		bytes += uint(len(key)) + scm.ComputeSize(value) - uint(unsafe.Sizeof(scm.Scmer{}))
	}
	return bytes
}

func (d *catalogColumnAppend) containers() uint {
	bytes := uint(unsafe.Sizeof(*d)) + uint(cap(d.ExclusiveProperties))*uint(unsafe.Sizeof("")) + uint(cap(d.Type.Dimensions))*uint(unsafe.Sizeof(int(0))) + uint(cap(d.EnumValues))*uint(unsafe.Sizeof(""))
	if d.Properties != nil {
		bytes += 64 + 64*uint(len(d.Properties))
	}
	if d.NameBinding != nil {
		bytes += uint(unsafe.Sizeof(*d.NameBinding)) + uint(len(d.NameBinding.Visible)+len(d.NameBinding.Storage))
	}
	if d.RowInitialization != nil {
		bytes += uint(unsafe.Sizeof(*d.RowInitialization))
	}
	return bytes
}

func (d *catalogColumnAppend) memory() uint {
	if d == nil {
		return 0
	}
	// A decoded durable envelope owns independent scalar payloads as well.
	extra := uint(0)
	if d.GeneratedIDs != nil {
		extra += uint(unsafe.Sizeof(*d.GeneratedIDs))
	}
	for _, key := range d.ExclusiveProperties {
		extra += uint(len(key))
	}
	if r := d.RowInitialization; r != nil {
		extra += uint(len(r.Table)+len(r.Identity)+len(r.Column)+len(r.Name)+len(r.Expression)) + scm.ComputeSize(r.Value) - uint(unsafe.Sizeof(scm.Scmer{}))
	}
	return extra + d.containers() + uint(len(d.Table)+len(d.Identity)) + columnAppendStrings(d.Name, d.Type.Type, d.Type.Collation, d.Comment, d.EnumValues, d.Properties) + d.Initialization.memory()
}

func (tx *TxContext) appendPublicColumn(t *table, name, typ string, dimensions []int, options []scm.Scmer) bool {
	return schemaMutation(tx, []*table{t}, schemaMutationDefinitions, func(tx *TxContext) bool {
		tx.requireDeclarationEndpoint(t, maintenanceAlter)
		if t.Ephemeral || t.ScopedSchema || t.RuntimeOnly {
			panic("stored ADD requires an ordinary native declaration")
		}
		for i := 0; i+1 < len(options); i += 2 {
			switch scm.String(options[i]) {
			case "null", "fill_existing", "name_ignorecase", "collate", "properties", "comment", "enum_values", "default", "default_name":
			default:
				panic("transactional nullable append requires an ordinary column without default or computation")
			}
		}
		definition := decodeColumnDefinition(name, typ, dimensions, options)
		c := definition.column
		if name == "" || c.IsTemp || c.AutoIncrement || len(definition.unique) != 0 || (!c.AllowNull && !definition.hasDefault) {
			panic("transactional append requires a fresh nullable column without a default")
		}
		if definition.hasDefault {
			if err := validateColumnInitialScalar(c.Default); err != nil {
				panic(err)
			}
			if c.sanitizer != nil {
				c.Default = c.sanitizer(c.Default)
			}
			if err := validateColumnInitialScalar(c.Default); err != nil {
				panic(err)
			}
		}
		requireTableMaintenance(t.schema.Name, t.Name, maintenanceAlter)
		return tx.appendSchemaColumn(t, c, definition.hasDefault, definition.fillExisting, nil)
	})
}

func (changes *publicCatalogChanges) stageColumnAppend(tx *TxContext, t *table, c *column, initialized, fillExisting bool, initializer *nativeColumnInitializer) bool {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	tx.requireColumnPropertyLayout(t)
	if initializer != nil && initializer.rowBased && len(tx.publicColumnPropertyRemovals(tx.publicForeignAmendments())) != 0 {
		panic("row-initialized append cannot share unordered property retirement")
	}
	if tx.ownsTableDrop(t) {
		panic("column append cannot share retirement of its endpoint")
	}
	defer changes.refreshMemoryLocked()
	accepted := false
	finishLease := changes.acquireStoredColumnLease(tx, t, true)
	defer func() { finishLease(accepted) }()
	restore := t.guardCatalogDeclarationInput(tx.transactionState)
	defer func() {
		if !accepted {
			restore()
			// Another constructor may have published history while DDL was waiting.
			// Recompute from that actual history rather than restoring a stale guard.
			changes.publishViews(tx.publicForeignAmendments(), changes.views.Load().tables)
		}
	}()
	if !initialized && (initializer == nil || !initializer.rowBased) {
		tx.requireNoColumnAppendRows(t)
	}
	// The validated lease rejects old raw callbacks and closes new writer input
	// before waiting for a rebuild's existing DDL owner. No schema, decision,
	// shard or amendment mutex is retained during the wait. Construction still
	// excludes rewind/decision, and every actual row entry checks that owner.
	lease := changes.leases[t]
	changes.mu.Unlock()
	// Every append shares this same retained lease, including a nullable-only
	// sibling. A temporary DDL waiter could otherwise wait for an initialized
	// sibling until decision while its own construction prevents that decision.
	func() {
		// Re-enter the amendment owner before any constructor cleanup, including
		// retainDDL's lost-lease panic. The wait itself holds no amendment lock.
		defer changes.mu.Lock()
		lease.retainDDL(t, tx.transactionState)
	}()
	if changes.leases[t] != lease {
		panic("append constructor lost its native declaration lease while waiting")
	}
	tx.requireColumnPropertyLayout(t)
	if initializer != nil && initializer.rowBased && len(tx.publicColumnPropertyRemovals(tx.publicForeignAmendments())) != 0 {
		panic("row-initialized append cannot share unordered property retirement")
	}
	if tx.ownsTableDrop(t) {
		panic("column append cannot share retirement of its endpoint")
	}
	// Metadata/generations and retained guards can change during maintenance or
	// another same-T constructor. Re-attest before publishing the private input.
	t.guardCatalogDeclarationInput(tx.transactionState)
	if !initialized && (initializer == nil || !initializer.rowBased) {
		tx.requireNoColumnAppendRows(t)
	}
	var initialization *catalogColumnInitialization
	if (initialized || c.AllowNull) && (initializer == nil || !initializer.rowBased) {
		// A nullable declaration already proves NULL for its historical rows.
		// Retain the actual frozen generation extents through the SAME V19
		// prefix owner, without inventing a DEFAULT or scanning/replacing rows.
		// Fresh-target admission above and raw-writer exclusion remain intact;
		// later checked producers consume this complete immutable input.
		initialization = captureColumnInitialization(tx, t, c, fillExisting)
	}
	access := changes.db.GetWrite(tx)
	accessHeld := true
	defer func() {
		if accessHeld {
			access.Release()
		}
	}()
	changes.db.schemalock.Lock()
	metadataHeld := true
	defer func() {
		if metadataHeld {
			changes.db.schemalock.Unlock()
		}
	}()
	changes.validateConstraintStateEndpointsLocked(tx)
	if t.schema != changes.db || changes.db.tables.Get(t.Name) != t || !t.committedAt(changes.db.catalogView().version) || t.DroppedColumns == nil {
		panic("nullable append requires the current public generation with complete retirement history")
	}
	if _, err := uuid.Parse(t.RuntimeIdentity); err != nil {
		panic("nullable append requires native generation identity")
	}

	for _, entry := range tx.publicForeignAmendments() {
		if a := entry.column; a != nil && a.table == t && a.drop != nil {
			panic("column append cannot join retirement on the same endpoint")
		}
	}
	observed := t.showColumnsSnapshot.Load()
	base := changes.views.Load().tables[t]
	if base == nil {
		base = observed
	}
	columns := base.metadata.columnNames.declarations
	for _, previous := range columns {
		if strings.EqualFold(previous.displayName(), c.displayName()) {
			return false
		}
	}
	t.allocateColumnStorage(c, columns)
	if initializer != nil {
		initializer.column = c
		initializer.prepareIDBranch(columns)
	}
	if initializer != nil && initializer.rowBased {
		c = validateAppendedPropertyClaims(t, columns, c, initializer.exclusiveProperties)
		initializer.column = c
	}
	if c.DefaultName != "" {
		if changes.db.hasDeclarationNameLocked(c.DefaultName, nil, nil) || tx.pendingUniqueDeclarationName(c.DefaultName) {
			panic("declaration name already exists: " + c.DefaultName)
		}
		for _, view := range changes.views.Load().tables {
			for _, previous := range view.metadata.columnNames.declarations {
				if strings.EqualFold(previous.DefaultName, c.DefaultName) {
					panic("declaration name already exists: " + c.DefaultName)
				}
			}
		}
	}
	d := &catalogColumnAppend{Table: t.Name, Identity: t.RuntimeIdentity, Ordinal: len(columns), Name: c.Name, Type: storedColumnTypeOf(c), EnumValues: append([]string(nil), c.EnumValues...), Properties: maps.Clone(c.DeclarationProperties), Comment: c.Comment, Initialization: initialization}
	if c.displayName() != c.Name {
		d.NameBinding = &columnNameBinding{Version: 1, Storage: c.Name, Visible: c.displayName()}
	}
	if initializer != nil && initializer.rowBased {
		d.ExclusiveProperties = append([]string(nil), initializer.exclusiveProperties...)
		if initializer.ids != nil {
			d.GeneratedIDs = c.generatedIDs
		} else {
			d.RowInitialization = &catalogColumnDefaultDeclaration{Table: t.Name, Identity: t.RuntimeIdentity, Column: c.Name, Value: c.Default, Expression: c.DefaultExpression, Name: c.DefaultName, Deferred: c.DefaultDeferred}
		}
		initializer.lease, initializer.before = lease, base.metadata.columnNames
	}
	columns = append(append([]*column(nil), columns...), c)
	if initializer != nil && initializer.rowBased {
		initializer.after = t.buildColumnNamesSnapshot(columns, observed.metadata.columnNames)
		previousViews := changes.views.Load()
		// User scalar code and parallel scans run outside catalog/schema and
		// amendment locks. The original construction+validated DDL lease remain.
		metadataHeld = false
		changes.db.schemalock.Unlock()
		accessHeld = false
		access.Release()
		changes.mu.Unlock()
		func() {
			defer changes.mu.Lock()
			initializer.run()
		}()
		access = changes.db.GetWrite(tx)
		accessHeld = true
		changes.db.schemalock.Lock()
		metadataHeld = true
		currentPublic := t.showColumnsSnapshot.Load()
		if changes.views.Load() != previousViews || changes.leases[t] != lease || changes.db.tables.Get(t.Name) != t || currentPublic == nil || currentPublic.metadata.columnNames != observed.metadata.columnNames {
			panic("row-initialized append lost its exact declaration predecessor")
		}
	}
	view, bytes := replaceStoredColumnMetadata(t, base, columns, observed.metadata.columnNames)
	amendment := &catalogStoredColumnAmendment{appendDeclaration: d, table: t, columns: columns, previous: changes.views.Load().tables[t], columnBytes: storedColumnBytes(c) + columnAppendStrings(c.Name, c.Typ, c.Collation, c.Comment, c.EnumValues, c.DeclarationProperties)}
	amendment.retainedBytes = uint(unsafe.Sizeof(*amendment)) + uint(cap(columns))*uint(unsafe.Sizeof((*column)(nil))) + amendment.columnBytes + bytes + d.containers() + d.Initialization.containers() + 128
	if initializer != nil {
		amendment.allocator = initializer.allocator
		if initializer.allocator != nil {
			amendment.retainedBytes += initializer.allocator.bytes
		}
	}
	history := appendCatalogDeclarationHistory(tx.publicForeignAmendments(), catalogDeclarationAmendment{column: amendment})
	if err := tx.validateColumnAppendTableProgram(history, tx.catalogIntentTables()); err != nil {
		panic(err)
	}
	changes.requireColumnPropertyDecision(tx, history)
	views := maps.Clone(changes.views.Load().tables)
	views[t] = view
	if _, exists := changes.baselines[t]; !exists {
		changes.baselines[t] = foreignBaseline(observed)
	}
	changes.baselinesHighWater = max(changes.baselinesHighWater, len(changes.baselines))
	changes.viewsHighWater = max(changes.viewsHighWater, len(views))
	changes.amendmentBytes += amendment.retainedBytes
	changes.historyBytes = uint(unsafe.Sizeof(history)) + uint(cap(history))*uint(unsafe.Sizeof(catalogDeclarationAmendment{}))
	tx.noteStatementMutation(t)
	tx.catalogAmendments.Store(&history)
	changes.publishViews(history, views)
	accepted = true
	return true
}

// Construction has closed mutation admission. Inspect the actual original-T
// journals, including retained/forwarded generations, not today's shard list.
func (tx *TxContext) requireNoColumnAppendRows(t *table) {
	tx.mu.Lock()
	shards := tx.shardTransactions()
	for _, action := range tx.repartitionDeletes {
		if action.table == t {
			tx.mu.Unlock()
			panic("nullable append follows row effects on its endpoint")
		}
	}
	tx.mu.Unlock()
	seen := make(map[*storageShardTransaction]bool)
	var inspect func(*storageShardTransaction)
	inspect = func(st *storageShardTransaction) {
		if st == nil || seen[st] {
			return
		}
		seen[st] = true
		if st.clusterShard == nil {
			panic("nullable append requires complete native row journal identity")
		}
		if st.clusterShard.t != t {
			return
		}
		st.mu.Lock()
		dirty := len(st.InsertRecids) != 0 || len(st.DeletedRecids) != 0 || len(st.DeleteRecids) != 0 || len(st.UndeleteRecids) != 0 || st.remoteObject != nil
		st.mu.Unlock()
		if dirty {
			panic("nullable append follows row effects on its endpoint")
		}
		inspect(st.endpoint)
		inspect(st.forwarded.Load())
	}
	for shard, st := range shards {
		if shard.t == t {
			inspect(st)
		}
	}
}

func (tx *TxContext) publicColumnAppends() []catalogColumnAppend {
	var result []catalogColumnAppend
	for _, entry := range tx.publicForeignAmendments() {
		if c := entry.column; c != nil && c.appendDeclaration != nil {
			result = append(result, *c.appendDeclaration)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Table == result[j].Table {
			return result[i].Ordinal < result[j].Ordinal
		}
		return result[i].Table < result[j].Table
	})
	return result
}

// This is an invocation input, never a public sparse-column/index installation.
func (tx *TxContext) pendingNullColumns(t *table) map[string]struct{} {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive {
		return nil
	}
	if changes := tx.publicCatalogChanges(); changes != nil {
		if views := changes.views.Load(); views != nil {
			return views.nullColumns[t]
		}
	}
	return nil
}

func (tx *TxContext) pendingNullColumn(t *table, name string) bool {
	_, found := tx.pendingNullColumns(t)[name]
	return found
}

func validateCatalogColumnAppend(db *database, d catalogColumnAppend, columns []*column) *table {
	t := db.tables.Get(d.Table)
	if t == nil || t.RuntimeIdentity != d.Identity || !t.committedAt(db.catalogView().version) || t.DroppedColumns == nil || d.Ordinal != len(columns) {
		panic("nullable append lost its exact fresh predecessor")
	}
	for name := range t.DroppedColumns {
		if strings.EqualFold(name, d.Name) {
			panic("nullable append name was retired")
		}
	}
	for _, c := range columns {
		if strings.EqualFold(c.Name, d.Name) {
			panic("nullable append name already exists")
		}
	}
	if d.GeneratedIDs != nil {
		for _, c := range columns {
			if c.AutoIncrement {
				panic("generated-ID append predecessor already has an identity")
			}
		}
	}
	if d.RowInitialization != nil {
		validateAppendedPropertyClaims(t, columns, d.column(), d.ExclusiveProperties)
	}
	return t
}

// This is the same finite declaration program used by the original decision,
// including a constructor's not-yet-published suffix. Existing surviving CREATE
// intents were attested by the common declaration entry; savepoint retirement
// removes canceled intents from that exact directory.
func (tx *TxContext) validateColumnAppendTableProgram(history []catalogDeclarationAmendment, intents []*table) error {
	var record catalogDecisionRecord
	for _, entry := range history {
		if entry.column != nil && entry.column.appendDeclaration != nil {
			record.ColumnAppends = append(record.ColumnAppends, *entry.column.appendDeclaration)
		}
		if entry.tableDrop != nil {
			record.TableDrops = append(record.TableDrops, entry.tableDrop.declaration)
		}
	}
	if len(record.ColumnAppends) == 0 || len(record.TableDrops) == 0 {
		return nil
	}
	record.Tables = intents
	record.NativeDeclarations = tx.publicNativeDeclarations(history)
	return record.validateColumnAppendTableProfile()
}

// V19 appends and whole-table retirements can commute only on disjoint native
// endpoints inside an already recognized V23 owned/name decision. No old reader
// gains a new domain, and neither a fake name action nor a second Tx supplies
// this proof. V22 already owns unrelated CREATE+append without table retirement.
func (record *catalogDecisionRecord) validateColumnAppendTableProfile() error {
	if len(record.ColumnAppends) == 0 || len(record.TableDrops) == 0 {
		return nil
	}
	for _, declaration := range record.ColumnAppends {
		if !declaration.Type.Nullable || declaration.Initialization == nil || declaration.RowInitialization != nil || declaration.GeneratedIDs != nil {
			return fmt.Errorf("table retirement requires an ordinary nullable prefix append")
		}
		for _, drop := range record.TableDrops {
			if declaration.Table == drop.Name || declaration.Identity == drop.Identity {
				return fmt.Errorf("column append cannot share retirement of its endpoint")
			}
		}
	}
	if len(record.Tables) == 0 && !record.hasNameDeclarationActions() && !record.hasOwnedKeyDeclarationActions() {
		return newCatalogDeclarationProfileConflict("owned-namespace", "nullable append and table retirement require an existing owned namespace decision")
	}
	return nil
}

func (changes *publicCatalogChanges) validateColumnAppendsLocked() error {
	tx := &TxContext{transactionState: changes.owner}
	if err := tx.validateColumnAppendTableProgram(tx.publicForeignAmendments(), tx.catalogIntentTables()); err != nil {
		return err
	}
	columns := make(map[*table][]*column)
	for _, d := range tx.publicColumnAppends() {
		t := changes.db.tables.Get(d.Table)
		if t == nil {
			return fmt.Errorf("nullable append endpoint was removed")
		}
		current := columns[t]
		if current == nil {
			current = t.columnDeclarations()
		}
		validateCatalogColumnAppend(changes.db, d, current)
		columns[t] = append(append([]*column(nil), current...), d.column())
	}
	return nil
}

func (db *database) recoverColumnAppends(declarations []catalogColumnAppend) {
	for _, d := range declarations {
		t := db.tables.Get(d.Table)
		if t == nil {
			panic("nullable append endpoint was removed")
		}
		validateCatalogColumnAppend(db, d, t.Columns)
		t.Columns = append(append([]*column(nil), t.Columns...), d.column())
		db.initializeRecoveryColumnMetadata(t)
	}
}

// New writers carry one ordered append sequence per exact table generation.
// Earlier domains and their readers never acquire absent-predecessor semantics.
func validateColumnAppendShape(appends []catalogColumnAppend) error {
	seen := make(map[string]bool)
	last := make(map[string]int)
	identities := make(map[string]string)
	for _, d := range appends {
		key := d.Table + "\x00" + scm.CaseFoldKey(d.Name)
		if d.Table == "" || d.Name == "" || d.Ordinal < 0 || seen[key] || d.Type.Type == "" || (!d.Type.Nullable && d.Initialization == nil && d.RowInitialization == nil && d.GeneratedIDs == nil) || d.Type.Collation == "" || !utf8.ValidString(d.Table) || !utf8.ValidString(d.Name) || !utf8.ValidString(d.Type.Type) || !utf8.ValidString(d.Type.Collation) || !utf8.ValidString(d.Comment) {
			return fmt.Errorf("invalid native nullable append")
		}
		if identity, err := uuid.Parse(d.Identity); err != nil || identity == uuid.Nil {
			return fmt.Errorf("invalid native nullable append identity")
		}
		if previous, found := last[d.Table]; found && (d.Ordinal != previous+1 || identities[d.Table] != d.Identity) {
			return fmt.Errorf("nullable append lost its ordered predecessor")
		}
		if d.Initialization != nil {
			if err := validateColumnInitialization(d); err != nil {
				return err
			}
		}
		if d.GeneratedIDs != nil && (d.GeneratedIDs.validate() != nil || d.Type.Nullable || d.Initialization != nil || d.RowInitialization != nil) {
			return fmt.Errorf("invalid generated-ID append declaration")
		}
		if d.NameBinding != nil && (d.NameBinding.Version != 1 || d.NameBinding.Storage != d.Name || d.NameBinding.Visible == "" || !utf8.ValidString(d.NameBinding.Visible)) {
			return fmt.Errorf("invalid appended column name binding")
		}
		if err := validateColumnRowInitialization(d); err != nil {
			return err
		}
		seen[key], last[d.Table], identities[d.Table] = true, d.Ordinal, d.Identity
	}
	return nil
}

// appendSchemaColumn is the native ADD publication kernel. Its caller owns the
// original construction (including a typed initializer when supplied). The
// schema journal is the sole declaration undo owner; physical replacement rows
// continue to use the existing checked statement/visibility journal.
func (tx *TxContext) appendSchemaColumn(t *table, c *column, initialized, fillExisting bool, initializer *nativeColumnInitializer) bool {
	tx.recordSchema(t, false, nil)
	lease := tx.claimSchemaNativeInput(t)
	tx.requireDeclarationEndpoint(t, maintenanceAlter)
	columns := t.columnDeclarations()
	for _, previous := range columns {
		if strings.EqualFold(previous.displayName(), c.displayName()) {
			return false
		}
	}
	if c.IsTemp || isRuntimeComputedColumn(c) {
		panic("stored ADD cannot acquire a cache lifecycle")
	}
	// The maintenance capability excludes topology replacement while prefix
	// extents and any realized historical values retain their exact generations.
	t.allocateColumnStorage(c, columns)
	if c.DefaultName != "" {
		access := t.schema.GetRead(tx)
		t.schema.schemalock.RLock()
		conflict := t.schema.hasDeclarationNameLocked(c.DefaultName, nil, nil)
		t.schema.schemalock.RUnlock()
		access.Release()
		if conflict {
			panic("declaration name already exists: " + c.DefaultName)
		}
	}
	if initializer != nil {
		initializer.column = c
		initializer.prepareIDBranch(columns)
		if initializer.rowBased {
			c = validateAppendedPropertyClaims(t, columns, c, initializer.exclusiveProperties)
			initializer.column = c
		}
	}
	updated := append(append([]*column(nil), columns...), c)
	if initializer != nil && initializer.rowBased {
		initializer.lease, initializer.before = lease, t.columnNamesSnapshot.Load()
		initializer.after = t.buildColumnNamesSnapshot(updated, initializer.before)
		initializer.run()
	} else {
		captureColumnInitialization(tx, t, c, fillExisting)
		if !c.AllowNull && c.InitialValue.IsNil() {
			t.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					requireStoredColumnNotNull(t, c.Name, c.InitialValue)
					return scm.NewBool(true)
				}), scm.NewBool(true),
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), false)
		}
	}
	access := t.schema.GetWrite(tx)
	defer access.Release()
	t.schema.schemalock.Lock()
	locked := true
	defer func() {
		if locked {
			t.schema.schemalock.Unlock()
		}
	}()
	if t.schema.tables.Get(t.Name) != t || len(t.Columns) != len(columns) {
		panic("stored ADD lost its original declaration input")
	}
	for i, before := range columns {
		if t.Columns[i] != before {
			panic("stored ADD declaration changed during initialization")
		}
	}
	t.Columns = updated
	if initializer != nil && initializer.allocator != nil {
		tx.selectSchemaAllocator(t, initializer.allocator)
	}
	t.publishShowColumnsSnapshot(true)
	tx.noteStatementMutation(t)
	locked = false
	t.schema.saveLockedAndUnlock(tx, t.schemaSaveMode(), t)
	return true
}
