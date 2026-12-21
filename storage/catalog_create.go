/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "strconv"
import "strings"
import "time"
import "sync/atomic"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"

// This private context describes the actual outer API entry, not admission.
// A nil-entry constructor is not returned until its owning autocommit succeeds.
type nativeTableConstruction struct {
	implicit      bool
	relationInput bool
}

// newRelationInput owns its fresh name and returns the generation directly.
// Only ordinary physical columns and table-local unique keys can enter this
// scope. Source programs, foreign endpoints and user DDL keep full admission.
func newRelationInput(args ...scm.Scmer) scm.Scmer {
	if len(args) != 4 || !args[1].IsString() {
		panic("new_relation_input requires transaction, database, scope and columns")
	}
	scope := relationScopeFromValue(args[2])
	if scope.transactionalSchema || scope.dataPolicy != relationCallerData {
		panic("relation input requires a caller-owned scope")
	}
	for _, item := range mustScmerSlice(args[3], "columns") {
		fields := mustScmerSlice(item, "column definition")
		if len(fields) == 3 && fields[0].String() == "unique" {
			continue
		}
		if len(fields) != 5 || fields[0].String() != "column" {
			panic("relation input requires physical columns or local keys")
		}
		options := mustScmerSlice(fields[4], "column options")
		if len(options) != 0 && (len(options) != 2 || options[0].String() != "collate" || !options[1].IsString()) {
			panic("relation input supports only a column collation")
		}
	}
	options := scm.NewSlice([]scm.Scmer{
		scm.NewString("engine"), scm.NewString("memory"), scm.NewString("ephemeral"), scm.NewBool(true),
		scm.NewString("scope"), args[2],
	})
	return createNativeTable(&nativeTableConstruction{relationInput: true}, args[0], args[1],
		scm.NewString("."+uuid.NewString()+"#input"), args[3], options)
}

func nativeCreateTable(a ...scm.Scmer) scm.Scmer {
	currentTx := scm.NewNil()
	if len(a) > 5 {
		currentTx = a[5]
		a = a[:5]
	}
	return createNativeTable(nil, currentTx, a...)
}

// Re-enter admission with the actual statement binding. The declaration
// arguments and the original caller's ownership stay unchanged.
func createNativeTable(construction *nativeTableConstruction, currentTx scm.Scmer, a ...scm.Scmer) scm.Scmer {
	ifnotexists := len(a) > 4 && scm.ToBool(a[4])
	tx := scmerToTxContext(currentTx)
	if construction == nil {
		construction = &nativeTableConstruction{implicit: tx == nil}
	}
	db := GetDatabase(scm.String(a[0]))
	if db == nil {
		panic("database " + scm.String(a[0]) + " does not exist")
	}
	db.ensureLoaded()
	tblName := scm.String(a[1])

	// Software contract:
	// createtable(..., ifnotexists=true) is the hot-path guard used by
	// planner-generated keytable/prejoin initializers. When the table is
	// already present, the fast path must stay extremely cheap:
	// - no schema save
	// - no table-definition rebuild
	// - no options/columns parsing
	//
	// We still confirm under schemalock after the optimistic probe so the
	// result stays race-free under concurrent creators.
	if ifnotexists && db.tables.Get(tblName) != nil {
		if existing := db.GetTableForTx(tblName, false, tx); existing != nil {
			if !existing.Ephemeral && (existing.OnInit.Load() != nil || existing.onInitComplete.Load()) && scmerToTxContext(currentTx).retainQueryTable(existing) {
				// This also reruns persisted oninit for data-empty MEMORY/CACHE
				// tables after restart. The local barrier affects no other table.
				existing.awaitCreationInitialization(currentTx)
				atomic.StoreUint64(&existing.lastAccessed, uint64(time.Now().UnixNano()))
				return scm.NewBool(false)
			}
			// Legacy CACHE/MEMORY schemas did not persist oninit. Parse this
			// invocation so its current closed callback can repair the table.
		}
	}
	// parse options only after the fast existing-table probe
	options := mustScmerSlice(a[3], "options")
	var autoIncrement uint64
	engine := Settings.DefaultEngine
	collation := ""
	charset := ""
	comment := ""
	nameIgnoreCase := false
	oninit := scm.NewNil()
	ephemeral := false
	runtimeOnly := false
	var relationOwner *relationScope
	scopeKey := ""
	for i := 0; i+1 < len(options); i += 2 {
		key := scm.String(options[i])
		val := options[i+1]
		switch key {
		case "engine":
			engine = scm.String(val)
		case "ephemeral":
			ephemeral = scm.ToBool(val)
		case "runtime_only":
			runtimeOnly = scm.ToBool(val)
		case "scope_key":
			scopeKey = scm.String(val)
		case "scope":
			relationOwner = relationScopeFromValue(val)
		case "collation":
			collation = scm.String(val)
		case "charset":
			charset = scm.String(val)
		case "comment":
			comment = scm.String(val)
		case "name_ignorecase":
			nameIgnoreCase = scm.ToBool(val)
		case "auto_increment":
			nextAutoIncrement, _ := strconv.ParseUint(scm.String(val), 0, 64)
			if nextAutoIncrement > 0 {
				autoIncrement = nextAutoIncrement - 1
			}
		case "oninit":
			oninit = val
		default:
			panic("unknown option: " + key)
		}
	}
	inlineForeign := false
	// Inline self references have no joint CREATE/FK validation owner yet.
	// Reject before allocating the table, opening logs or publishing callbacks.
	for _, definition := range mustScmerSlice(a[2], "columns") {
		fields := mustScmerSlice(definition, "column definition")
		if len(fields) > 3 && scm.String(fields[0]) == "foreign" {
			inlineForeign = true
			parent := scm.String(fields[3])
			if parent == tblName || (nameIgnoreCase && scm.CaseFoldKey(parent) == scm.CaseFoldKey(tblName)) {
				panic("inline self foreign declarations require a separate transactional ALTER")
			}
		}
	}
	pm := parsePersistencyMode(engine)
	// User declarations and row effects use this original native schema
	// decision. Canonical caches and lexical MEMORY inputs keep their distinct
	// existing lifetime owners, independently of the using transaction.
	queryCache := pm == Cache && strings.HasPrefix(tblName, ".")
	scopedMemory := ephemeral && pm == Memory && relationOwner != nil
	if runtimeOnly && !queryCache && !scopedMemory {
		panic("runtime-only tables require an internal cache or scoped memory owner")
	}
	runtimeOnly = runtimeOnly || queryCache || scopedMemory
	scopedForeign := scopedMemory && inlineForeign
	if scopedForeign && (activeReplication(db) != nil || sharedClusterDatabase(db.Name)) {
		panic("scoped foreign declarations require a local native lifetime")
	}
	declarationEffects := !runtimeOnly || scopedForeign
	// A validated global cache constructor publishes only its own native
	// runtime generation. It retains tenant MOSI and the existing persistence
	// lifecycle/publication owners, independently of user definition Undo.
	// All private/scoped and ordinary declarations retain their original lease.
	sharedQueryCache := queryCache && !ephemeral && relationOwner == nil && scopeKey == ""
	if construction.relationInput && (!scopedMemory || declarationEffects || !oninit.IsNil()) {
		panic("relation input cannot publish schema effects")
	}
	if sharedQueryCache {
		db.GetRead(tx).Release()
	} else if construction.relationInput && tx != nil && tx.canDescribeLocally(db) {
		// Pin the namespace only. The new relation belongs to its scope;
		// this read does not authorize opening an existing table.
		tx.admitSchemaDescription(db)
	} else {
		tx.readSchema(db, schemaReadDefinitions, nil, nil)
	}
	if declarationEffects && tx != nil {
		defer tx.refreshSchemaMemory()
	}
	if declarationEffects {
		if tx == nil {
			var result scm.Scmer
			schemaAutocommit(func(current *TxContext) {
				result = createNativeTable(construction, txContextScmer(current), a...)
			})
			return result
		}
		if !tx.hasStatementUndo() {
			effect := schemaMutationDefinitions
			if scopedForeign {
				effect = schemaMutationSystemPrograms
			}
			return withSchemaStatement(tx, []*database{db}, effect, func(binding *TxContext) scm.Scmer {
				return createNativeTable(construction, txContextScmer(binding), a...)
			})
		}
		finish := tx.beginCatalogConstruction(catalogDeclarationConstruction, nil)
		defer finish()
		tx.writeSchema(db)
	}
	if ephemeral {
		if pm != Memory || relationOwner == nil {
			panic("ephemeral relations require MEMORY and a relation scope")
		}
		finish := relationOwner.beginUse()
		defer finish()
	} else if relationOwner != nil {
		panic("relation scope requires ephemeral MEMORY")
	}
	var scopedChange *relationSchemaChange
	scopedComplete := false
	if relationOwner != nil && relationOwner.transactionalSchema {
		if !oninit.IsNil() || len(getCreateTableTriggers(db.Name, tblName)) != 0 {
			panic("transactional relation schemas require declarations without initialization callbacks")
		}
		for _, definition := range mustScmerSlice(a[2], "columns") {
			fields := mustScmerSlice(definition, "column definition")
			if len(fields) > 0 && scm.String(fields[0]) == "foreign" {
				panic("transactional relation schemas do not cross foreign catalog owners")
			}
		}
		change, finish := relationOwner.beginSchemaChange(scopeKey, tx, true, ifnotexists)
		defer finish()
		if change == nil {
			return scm.NewBool(false)
		}
		scopedChange = change
		defer func() {
			if !scopedComplete {
				change.cancel()
			}
		}()
	} else if scopeKey != "" {
		panic("relation scope slot requires transactional schema policy")
	}
	if relationOwner != nil && relationOwner.dataPolicy == relationIndependentData {
		if !oninit.IsNil() || len(getCreateTableTriggers(db.Name, tblName)) != 0 || activeReplication(db) != nil || sharedClusterDatabase(db.Name) {
			panic("independent private data requires a local MEMORY relation without external initialization")
		}
		for _, definition := range mustScmerSlice(a[2], "columns") {
			fields := mustScmerSlice(definition, "column definition")
			if len(fields) != 0 && scm.String(fields[0]) == "foreign" {
				panic("independent private data does not cross foreign data owners")
			}
		}
	}
	var scopedParents []*table
	var scopedMode *databaseLocalDeclarationLease
	if scopedForeign {
		scopedMode = db.admitLocalCatalog(false)
		defer func() {
			if scopedMode != nil {
				_ = scopedMode.Close()
			}
		}()
		scopedParents = tx.prepareScopedForeignParents(db, relationOwner, mustScmerSlice(a[2], "columns"), nameIgnoreCase)
	}
	var creationSource *schemaCreationSource
	if !runtimeOnly {
		creationSource = tx.captureSchemaCreationSource(db)
	}

	// Acquire schema ownership before native lifecycle locks or opening
	// unpublished shard logs. A remote schema grant may need to install
	// metadata through that same lifecycle boundary.
	var schemaAccess WriteAccess
	if declarationEffects || scopedMemory {
		// Workers resolve a captured MEMORY table against the live schema.
		// Pin local mode or publish the generation through the same database
		// writer as retirement. Its scope still owns cleanup and durability.
		var local *databaseLocalDeclarationLease
		if !declarationEffects && db != systemSchemaDB {
			local, _ = db.tryAdmitSelectedLocalSchema(false)
		}
		if local != nil {
			schemaAccess = WriteAccess{release: func() { _ = local.Close() }}
		} else {
			schemaAccess = db.GetWrite(tx)
		}
		defer func() { schemaAccess.Release() }()
	}

	db.persistenceLifecycle.RLock()
	persistenceLifecycleLocked := true
	unlockPersistenceLifecycle := func() {
		if persistenceLifecycleLocked {
			persistenceLifecycleLocked = false
			db.persistenceLifecycle.RUnlock()
		}
	}
	defer unlockPersistenceLifecycle()
	if sharedQueryCache && GetDatabase(db.Name) != db {
		panic("runtime cache database was replaced before publication")
	}

	newTable := new(table)
	newTable.schema = db
	newTable.Name = tblName
	if db.tables.Get(tblName) != nil {
		newTable.Name = "native-table:" + uuid.NewString()
		if strings.HasPrefix(tblName, ".") {
			newTable.Name = "." + newTable.Name
		}
		logical := tblName
		newTable.publishedName.Store(&logical)
	}
	newTable.RuntimeIdentity = uuid.NewString()
	newTable.RuntimeOnly = runtimeOnly
	if !runtimeOnly {
		tx.recordSchema(newTable, true, creationSource)
	}
	newTable.DroppedColumns = make(map[string]bool)

	newTable.PersistencyMode = pm
	newTable.Ephemeral = ephemeral
	newTable.relationLifetime = relationOwner
	newTable.relationInput = construction.relationInput
	if scopedChange != nil {
		newTable.ScopedSchema = true
		newTable.CreatorTxID = tx.durableID()
		newTable.creator.Store(tx.transactionState)
		scopedChange.created = newTable
	}
	if relationOwner != nil && relationOwner.dataPolicy == relationIndependentData {
		newTable.dataOwner = relationOwner
	}
	newTable.ShardMode = ShardModeFree
	newTable.lastAccessed = uint64(time.Now().UnixNano())
	newTable.Shards = make([]*storageShard, 1)
	newTable.Shards[0] = NewShard(newTable)
	newTable.publishTopologyLocked()
	newTable.Collation = collation
	newTable.Charset = charset
	newTable.Comment = comment
	newTable.Auto_increment = autoIncrement
	newTable.initializeNewAllocator(autoIncrement + 1)
	if !oninit.IsNil() {
		closedOnInit := scm.CloseProcedure(oninit)
		newTable.OnInit.Store(&closedOnInit)
	}

	for _, coldef := range mustScmerSlice(a[2], "columns") {
		def := mustScmerSlice(coldef, "column definition")
		if len(def) == 0 {
			continue
		}
		head := scm.String(def[0])
		switch head {
		case "unique":
			cols := scmerSliceToStrings(mustScmerSlice(def[2], "unique columns"))
			key := uniqueKey{Id: scm.String(def[1]), Cols: cols}
			if len(def) > 3 {
				key = uniqueKeyOptions(key, def[3])
			}
			newTable.Unique = append(newTable.Unique, key)
		case "foreign":
			cols1 := scmerSliceToStrings(mustScmerSlice(def[2], "foreign cols1"))
			cols2 := scmerSliceToStrings(mustScmerSlice(def[4], "foreign cols2"))
			var updatemode foreignKeyMode
			if len(def) > 5 {
				updatemode = getForeignKeyMode(def[5])
			}
			var deletemode foreignKeyMode
			if len(def) > 6 {
				deletemode = getForeignKeyMode(def[6])
			}
			parentName := scm.String(def[3])
			if def[3].IsSlice() {
				parentName = db.resolveNativeAddress(def[3], tx).Name
			} else if parent := db.GetTableForTx(parentName, nameIgnoreCase, tx); parent != nil {
				parentName = parent.Name
			} else if db.tables.Get(parentName) != nil {
				panic("foreign target is not present in the visible native namespace")
			}
			newTable.Foreign = append(newTable.Foreign, ownForeignPayload(foreignKey{
				Id:         scm.String(def[1]),
				Tbl1:       newTable.Name,
				Cols1:      cols1,
				Tbl2:       parentName,
				Cols2:      cols2,
				Updatemode: updatemode,
				Deletemode: deletemode,
			}))
		case "column":
			colname := scm.String(def[1])
			typename := scm.String(def[2])
			dimVals := mustScmerSlice(def[3], "column dimensions")
			dimensions := make([]int, len(dimVals))
			for i, d := range dimVals {
				dimensions[i] = scm.ToInt(d)
			}
			typeparams := mustScmerSlice(def[4], "column typeparams")
			column, ok := newTable.createColumnLocked(colname, typename, dimensions, typeparams, false, tx)
			if !ok {
				panic("column " + newTable.Name + "." + colname + " already exists")
			}
			if len(def) != 5 && len(def) != 7 {
				panic("column declaration requires five or seven fields")
			}
			if len(def) == 7 {
				for i := 0; i+1 < len(typeparams); i += 2 {
					if scm.String(typeparams[i]) == "default" || scm.String(typeparams[i]) == "default_expression" {
						panic("declared computation cannot have a default")
					}
				}
				declareColumnComputor(column, def[5], def[6])
			}
		default:
			panic("unknown column definition: " + head)
		}
	}
	if !runtimeOnly {
		related := make(map[*table]bool)
		for _, fk := range newTable.Foreign {
			if parent := db.tables.Get(fk.Tbl2); parent != nil {
				related[parent] = true
			}
		}
		for _, candidate := range db.relatedSchemaTables(newTable.Name) {
			related[candidate] = true
		}
		for candidate := range related {
			tx.recordSchema(candidate, false, nil)
		}
	}
	newTable.bindDeclaredComputations()
	validateUniqueConstraintNames(newTable.Unique)
	newTable.publishShowColumnsSnapshot(true)
	scopedForeignProjection := -1
	if scopedForeign {
		// The FK delta belongs to the original statement, not the child lifetime.
		planned := newTable.Foreign
		newTable.Foreign = nil
		newTable.publishShowColumnsSnapshot(true)
		scopedForeignProjection = tx.recordScopedForeign(newTable, scopedParents, true)
		newTable.Foreign = planned
		newTable.publishShowColumnsSnapshot(true)
	}

	existing := func() *table {
		db.schemalock.Lock()
		resolved := false
		defer func() {
			// Folded lookup can reject an ambiguous namespace. Only a
			// successful lookup hands schema ownership to publication below.
			if !resolved {
				db.schemalock.Unlock()
			}
		}()
		existing := db.namespaceOccupant(tx, tblName, nameIgnoreCase, nil)
		resolved = true
		return existing
	}()
	if existing != nil {
		if scopedChange != nil {
			db.schemalock.Unlock()
			panic("scoped schema declaration requires a fresh physical generation")
		}
		if !existing.visibleIn(tx, db.catalogView().version) || (existing.visibleNameAt(tx, db.catalogView()) != tblName && !(nameIgnoreCase && scm.CaseFoldKey(existing.visibleNameAt(tx, db.catalogView())) == scm.CaseFoldKey(tblName))) {
			db.schemalock.Unlock()
			panic("table name is reserved by another native transaction")
		}
		if existing.Ephemeral && (relationOwner == nil || !relationOwner.owns(existing)) {
			db.schemalock.Unlock()
			panic("relation scope does not own the existing relation")
		}
		if !scmerToTxContext(currentTx).retainQueryTable(existing) {
			db.schemalock.Unlock()
			panic("cache table retired during creation")
		}
		// Keep the hot ifnotexists path free of schema saves. Planner-created
		// helper tables deliberately re-issue createtable on every query; if
		// the table already exists, "created=false" is the only signal the
		// caller needs to skip collect/materialization work.
		atomic.StoreUint64(&existing.lastAccessed, uint64(time.Now().UnixNano()))
		if existing.OnInit.Load() == nil && !oninit.IsNil() {
			closedOnInit := scm.CloseProcedure(oninit)
			existing.OnInit.Store(&closedOnInit)
			existing.publishReadProgramSnapshot()
			// The current shared-cache factory may restore the initializer which
			// the native loader deliberately discarded. This attaches a runtime
			// program to that same admitted generation; it changes no persisted
			// columns, keys, engine or source declaration. In particular, a legacy
			// cache remains a legacy descriptor: do not mint RuntimeOnly/cache
			// registration authority or put its repair in the using transaction.
			restoredSharedCache := sharedQueryCache && existing.schema == db &&
				db.tables.Get(existing.Name) == existing && existing.PersistencyMode == Cache &&
				!existing.Ephemeral && !existing.ScopedSchema && existing.relationLifetime == nil &&
				existing.dataOwner == nil && existing.transitionRelation == nil &&
				existing.CreatorTxID == "" && existing.CatalogDecisionID == "" && existing.creator.Load() == nil
			if restoredSharedCache || existing.hasTransientSchemaLifetime(existing) {
				// Callback effects below retain their own native transaction owner.
				db.schemalock.Unlock()
			} else {
				db.saveLockedAndUnlock(tx, schemaSaveBuffered, existing)
			}
		} else {
			db.schemalock.Unlock()
		}
		unlockPersistenceLifecycle()
		// The competing creator may have published the table after our
		// optimistic probe. Its table-local barrier includes oninit.
		existing.awaitCreationInitialization(currentTx)
		if !ifnotexists {
			panic("Table " + tblName + " already exists")
		}
		return scm.NewBool(false)
	}

	// Lock before publication. Every if-not-exists observer therefore waits
	// until oninit and registered create-table triggers have both completed.
	var declarationNames []string
	for _, c := range newTable.Columns {
		if c.DefaultName != "" && newTable.hasDeclarationName(c.DefaultName, c, true) {
			db.schemalock.Unlock()
			panic("declaration name already exists: " + c.DefaultName)
		}
		declarationNames = append(declarationNames, c.DefaultName)
	}
	for _, key := range newTable.Unique {
		// Internal key IDs, including PRIMARY, remain table-local. Only an
		// explicit declaration name enters the shared catalog namespace.
		declarationNames = append(declarationNames, key.ConstraintName)
	}
	for _, check := range newTable.Checks {
		declarationNames = append(declarationNames, check.Id)
	}
	for _, foreign := range newTable.Foreign {
		if newTable.hasNonForeignDeclarationName(foreign.Id, nil, true) {
			db.schemalock.Unlock()
			panic("declaration name already exists: " + foreign.Id)
		}
		declarationNames = append(declarationNames, foreign.Id)
	}
	// Publication owns the actual directory, including reserved pending sibling
	// generations. Reject folded collisions before publishing a child or its
	// generated programs; exact trigger spelling is not a namespace proof.
	var declarationView *publicCatalogViews
	if changes := tx.publicCatalogChanges(); changes != nil {
		declarationView = changes.views.Load()
	}
	seenDeclarations := make(map[string]bool, len(declarationNames))
	for _, name := range declarationNames {
		if name == "" {
			continue
		}
		folded := scm.CaseFoldKey(name)
		if seenDeclarations[folded] || db.hasDeclarationNameLocked(name, nil, declarationView) {
			db.schemalock.Unlock()
			panic("declaration name already exists: " + name)
		}
		seenDeclarations[folded] = true
	}
	for _, foreign := range newTable.Foreign {
		if reserved := db.tables.Get(foreign.Tbl2); reserved != nil && !reserved.committedAt(db.catalogView().version) {
			db.schemalock.Unlock()
			panic("foreign-key target is reserved by a native transaction")
		}
	}
	// Retain the unpublished carrier before cache registration can offer
	// it for eviction. The caller still has initialization work to do.
	scmerToTxContext(currentTx).retainQueryTable(newTable)
	newTable.creationMu.Lock()
	guardCreation := scopedChange != nil || construction.relationInput
	if guardCreation {
		createTableTriggerMu.Lock()
		for _, registration := range Settings.CreateTableTriggers {
			if registration.Schema == db.Name && registration.Table == tblName {
				createTableTriggerMu.Unlock()
				newTable.creationMu.Unlock()
				db.schemalock.Unlock()
				panic("transactional table creation with initialization callbacks is not supported")
			}
		}
	}
	if db.tables.Get(newTable.Name) != nil {
		newTable.Name = "native-table:" + uuid.NewString()
		if strings.HasPrefix(tblName, ".") {
			newTable.Name = "." + newTable.Name
		}
		logical := tblName
		newTable.publishedName.Store(&logical)
		for i := range newTable.Foreign {
			newTable.Foreign[i].Tbl1 = newTable.Name
		}
	}
	if sharedQueryCache {
		newTable.runtimeCacheDatabase, newTable.runtimeCacheIncarnation = db, db.incarnationID()
	}
	if prev := db.tables.Set(newTable.Name, newTable); prev != nil {
		if guardCreation {
			createTableTriggerMu.Unlock()
		}
		newTable.creationMu.Unlock()
		db.schemalock.Unlock()
		panic("Table " + tblName + " already exists")
	}

	// Freeze the actual namespace-bound header, not the constructor's early name.
	for {
		initial := newTable.showColumnsSnapshot.Load()
		privateSnapshot, privateMetadata := *initial, *initial.metadata
		privateMetadata.header = newTable.schemaMetadataHeader()
		privateSnapshot.metadata = &privateMetadata
		if newTable.showColumnsSnapshot.CompareAndSwap(initial, &privateSnapshot) {
			break
		}
	}
	// The constructor's early raw packet was private and could precede a
	// parent's name publication. Bind it only at this actual schema cut, using
	// the original transaction's selected endpoint and namespace descriptions.
	if len(newTable.Foreign) != 0 {
		snapshot, _ := newTable.projectConstraintNames(newTable.showColumnsSnapshot.Load(), tx.publicDeclarationViews(), tx.namespaceView(db))
		newTable.showColumnsSnapshot.Store(snapshot)
	}
	if !newTable.isHiddenFromShowTables() {
		db.publishTableNamesLocked(db.catalogView().pendingNames)
	}
	if guardCreation {
		createTableTriggerMu.Unlock()
	}
	if relationOwner != nil {
		relationOwner.adopt(newTable)
	}
	if scopedChange != nil {
		scopedChange.publish(newTable)
	}

	if scopedForeign {
		lifetime := newScopedForeignLifetime(newTable, scopedMode)
		newTable.scopedForeignLifetime.Store(lifetime)
		scopedMode = nil
		newTable.Foreign[0].payloadFootprint += scopedForeignLifetimeBytes()
		for i := range newTable.Foreign {
			newTable.Foreign[i].scopedLifetime = lifetime
		}
		newTable.refreshForeignMemoryLocked()
	}
	for _, fk := range newTable.Foreign {
		if t2 := newTable.schema.tables.Get(fk.Tbl2); t2 != nil {
			t2.Foreign = append(append([]foreignKey(nil), t2.Foreign...), sharedForeignMirror(fk))
			installFKTriggers(newTable.schema, newTable, t2, fk)
			t2.publishShowColumnsSnapshot(true)
		}
	}
	// add constraints that are added onto us (forward-declared FKs)
	forwardedConstraints := false
	for _, t2 := range newTable.schema.tables.GetAll() {
		if t2 != newTable {
			for _, foreign := range t2.Foreign {
				if foreign.Tbl2 == newTable.Name {
					newTable.Foreign = append(newTable.Foreign, sharedForeignMirror(foreign))
					forwardedConstraints = true
					installFKTriggers(newTable.schema, t2, newTable, foreign)
				}
			}
		}
	}
	// Only new incoming declarations need another metadata publication.
	if forwardedConstraints {
		newTable.publishShowColumnsSnapshot(true)
	}

	mode := newTable.schemaSaveMode()
	if newTable.isEphemeralQueryTable() {
		mode = schemaSaveBuffered
	}
	if scopedForeign {
		// The actual child lifetime owns these endpoint obligations; their
		// marked declarations/programs never enter durable parent rows. Other
		// initializer/original-T work keeps its own dirty/checkpoint owner.
		db.schemalock.Unlock()
	} else if runtimeOnly || newTable.hasTransientSchemaLifetime(newTable) {
		// The exact scope has adopted this MEMORY generation. Durable schema
		// excludes it, and the final Foreign directory proves that this
		// publication did not amend a surviving endpoint's declaration.
		db.schemalock.Unlock()
	} else {
		proposals := append([]*table{newTable}, db.relatedSchemaTables(newTable.Name)...)
		db.saveLockedAndUnlock(tx, mode, proposals...)
	}
	// Dependency/oninit callbacks acquire their own schema rights.
	// End publication ownership before invoking nested DDL.
	schemaAccess.Release()
	schemaAccess = WriteAccess{}
	unlockPersistenceLifecycle()

	registerCreatedTable(newTable)

	var thisCallPanic any
	func() {
		defer func() {
			thisCallPanic = recover()
			// A transient per-query cancellation ("query killed") is
			// not a genuine initialization failure: caching it as
			// creationPanic would permanently break this table for
			// every future caller, even though a fresh attempt would
			// very likely succeed. Only deterministic OnInit/trigger
			// failures are cached and replayed to later callers.
			if thisCallPanic != nil && thisCallPanic != "query killed" && !deferredCachePreparation(thisCallPanic) {
				newTable.creationPanic = thisCallPanic
			}
			// Publish the shared outcome before releasing concurrent creators.
			newTable.creationMu.Unlock()
		}()
		if !oninit.IsNil() {
			scm.Apply(oninit, currentTx)
		}
		newTable.onInitComplete.Store(true)
		if !guardCreation {
			executeRegisteredCreateTableTriggers(newTable, tx)
		}
	}()
	if thisCallPanic != nil {
		panic(thisCallPanic)
	}
	if scopedForeignProjection >= 0 {
		tx.schemas.mu.Lock()
		tx.schemas.undo[scopedForeignProjection].scopedForeignReturned = !construction.implicit
		tx.schemas.mu.Unlock()
	}
	scopedComplete = true
	if construction.relationInput {
		return NewTableScmer(newTable)
	}
	return scm.NewBool(true)
}
