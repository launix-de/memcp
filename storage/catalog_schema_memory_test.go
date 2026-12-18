/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

func TestSchemaUndoMemorySharesPayloadAndReleasesAtRewind(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-memory-shared", 0)
	payload := strings.Repeat("retained-default/", 16384)
	tbl.AlterColumn(nil, "payload", "default", scm.NewString(payload))
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	point := tx.CreateSavepoint()
	// These distinct immutable headers deliberately share one large value graph.
	for i := 0; i < 24; i++ {
		tbl.AlterColumn(tx, "payload", "comment", scm.NewString(fmt.Sprintf("revision-%d", i)))
	}
	tbl.AlterColumn(tx, "payload", "default", scm.NewString("small"))
	retained := tbl.schema.metadataMemoryBytes.Load() - baseline
	if retained < uint64(len(payload)) {
		t.Fatalf("retained default was not charged: %d", retained)
	}
	// An independent bound: one actual payload plus a generous header/container
	// budget. Charging that payload again for every undo header exceeds it.
	if retained > uint64(len(payload)+(512<<10)) {
		t.Fatalf("shared default graph was charged repeatedly: %d", retained)
	}
	tx.RollbackToSavepoint(point)
	if got := tbl.schema.metadataMemoryBytes.Load() - baseline; got >= uint64(len(payload)) {
		t.Fatalf("rewind retained a detached payload charge: %d", got)
	}
	tx.schemas.mu.Lock()
	tail := tx.schemas.undo[:cap(tx.schemas.undo)]
	for i := len(tx.schemas.undo); i < len(tail); i++ {
		if tail[i].table != nil || tail[i].procedure != nil || tail[i].columns != nil {
			tx.schemas.mu.Unlock()
			t.Fatal("rewound schema backing array still owns a predecessor")
		}
	}
	tx.schemas.mu.Unlock()
	tx.Rollback()
	if actual := tbl.schema.metadataMemoryBytes.Load(); actual != baseline {
		t.Fatalf("terminal schema undo charge: %d, baseline %d", actual, baseline)
	}
}

func TestSchemaUndoMemoryKeepsDistinctEqualAllocations(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-memory-distinct", 0)
	first := strings.Repeat("separate-owners/", 16384)
	second := strings.Clone(first)
	if unsafe.StringData(first) == unsafe.StringData(second) {
		t.Fatal("fixture did not allocate separate value owners")
	}
	tbl.AlterColumn(nil, "payload", "default", scm.NewString(first))
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tbl.AlterColumn(tx, "payload", "default", scm.NewString(second))
	tbl.AlterColumn(tx, "payload", "default", scm.NewString("small"))
	if retained := tbl.schema.metadataMemoryBytes.Load() - baseline; retained < uint64(len(first)+len(second)) {
		t.Fatalf("value equality hid distinct retained allocations: %d", retained)
	}
	tx.Rollback()
	if got := tbl.schema.metadataMemoryBytes.Load(); got != baseline {
		t.Fatalf("rollback leaked schema graph charge: %d", got-baseline)
	}
}

func TestSchemaUndoSourceMemoryKeepsOneActualDefinitionOwner(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-source-memory", 0)
	db := tbl.schema
	definition := &ProcedureDescription{Name: "owned_source", Language: "scm", Source: strings.Repeat("source/", 32768), Parameters: scm.NewNil()}
	if err := definition.initializeSourceMemory(); err != nil {
		t.Fatal(err)
	}
	definition.retainSourceMemory(db)
	db.procedures.Set(definition.Name, definition)
	baseline := db.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.recordProcedure(db, definition.Name)
	if extra := db.metadataMemoryBytes.Load() - baseline; extra > 64<<10 {
		t.Fatalf("undo duplicated an already owned source graph: %d", extra)
	}
	db.procedures.Remove(definition.Name)
	definition.releaseSourceMemory(db)
	if db.metadataMemoryBytes.Load() < baseline {
		t.Fatal("removing the active header lost the undo source owner")
	}
	tx.Rollback()
	if db.procedures.Get(definition.Name) != definition || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("source ownership did not transfer back on rollback")
	}
	db.procedures.Remove(definition.Name)
	definition.releaseSourceMemory(db)
	if db.metadataMemoryBytes.Load() != 0 {
		t.Fatal("source and schema undo owners did not drain")
	}
}

func TestSchemaUndoPreservesCurrentRuntimeCacheLifecycle(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-runtime-cache", 1)
	options := scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)})
	if !tbl.CreateColumn(nil, ".old_cache", "INT", nil, options.Slice()) {
		t.Fatal("old cache was not created")
	}
	old := tbl.Columns[len(tbl.Columns)-1]
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	point := tx.CreateSavepoint()
	tbl.AlterColumn(tx, "payload", "comment", scm.NewString("private comment"))
	if !tbl.CreateColumn(tx, "added_logical", "INT", nil, nil) {
		t.Fatal("logical declaration was not added")
	}
	compute := scm.Eval(scm.Read("runtime cache undo", `(lambda (id) (+ id 1))`, true), &scm.Globalenv)
	nativeCreateColumn(NewTableScmer(tbl), scm.NewString(".live_cache"), scm.NewString("INT"), scm.NewSlice(nil), options, scm.NewSlice([]scm.Scmer{scm.NewString("id")}), compute, scm.NewNil())
	var live *column
	for _, c := range tbl.Columns {
		if c.displayName() == ".live_cache" {
			live = c
		}
	}
	if live == nil {
		t.Fatal("new runtime cache was not published")
	}
	shard := tbl.ActiveShards()[0]
	shard.mu.RLock()
	liveStorage := shard.columns[live.Name]
	shard.mu.RUnlock()
	if result := old.evict(evictFull, 0, nil); !result.success || !result.fullyEvicted {
		t.Fatalf("old cache was not evicted: %+v", result)
	}
	tx.RollbackToSavepoint(point)
	foundLive := false
	for _, c := range tbl.Columns {
		if c == old || c.displayName() == "added_logical" {
			t.Fatal("undo resurrected evicted cache or retained logical ADD")
		}
		if c == live {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatal("undo retired a current independently owned cache")
	}
	shard.mu.RLock()
	restoredStorage, oldStorage := shard.columns[live.Name], shard.columns[old.Name]
	shard.mu.RUnlock()
	if restoredStorage != liveStorage || oldStorage != nil {
		t.Fatal("schema undo replaced runtime cache payload ownership")
	}
	got := tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{live.Name},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(values[0].Int() + values[1].Int()) }), scm.NewInt(0),
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(values[0].Int() + values[1].Int()) }), false)
	if got.Int() != 2 {
		t.Fatalf("valid retained cache dependency returned %v", got)
	}
	tx.Rollback()
	GlobalCache.Remove(old)
}

func TestSchemaUndoMemoryRetainsRetiredPlannerMetadata(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-planner-metadata", 0)
	var prior *column
	for _, c := range tbl.Columns {
		if c.Name == "payload" {
			prior = c
		}
	}
	stats := &columnPlannerStatistics{Source: strings.Repeat("retained-advisory/", 16384), KeyFrequency: &keyFrequencyStatistics{top: []keyFrequencyEntry{{key: 1, count: 2}}}}
	prior.PlannerStats.Store(stats)
	tbl.schema.schemalock.Lock()
	tbl.publishShowColumnsSnapshot(true)
	tbl.schema.schemalock.Unlock()
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	before := storedColumnTypeOf(prior)
	shape := func(collation string) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewString(before.Type), scm.NewSlice(nil), scm.NewBool(before.Nullable), scm.NewString(collation)})
	}
	input := scm.NewSlice([]scm.Scmer{prior.Default, scm.NewString(prior.DefaultExpression), scm.NewString(prior.DefaultName), scm.NewBool(prior.DefaultDeferred)})
	tx.alterPublicStoredColumn(tbl, prior.Name, "comparison_declaration", scm.NewSlice([]scm.Scmer{shape("utf8mb4_bin"), shape(before.Collation), scm.NewNil(), input}))
	if retained := tbl.schema.metadataMemoryBytes.Load() - baseline; retained < uint64(len(stats.Source)) {
		t.Fatalf("retired column statistics lost their actual undo owner: %d", retained)
	}
	tx.Rollback()
	if got := tbl.schema.metadataMemoryBytes.Load(); got != baseline {
		t.Fatalf("retired planner metadata charge survived rollback: %d", got-baseline)
	}
}

// This reference assembles the complete active/undo graph without consulting
// introduction eligibility. It keeps sharing across tables, not scalar totals.
func schemaMemoryFullReference(tx *TxContext) map[*database]uint {
	scope := &tx.schemas
	scope.memoryMu.Lock()
	defer scope.memoryMu.Unlock()
	scope.mu.Lock()
	undo := append([]schemaProjection(nil), scope.undo...)
	capacity := cap(scope.undo)
	inputs, allocators := scope.nativeInputs.Load(), scope.allocators.Load()
	var owner *database
	if leases := scope.leases.Load(); leases != nil {
		for db, lease := range *leases {
			if lease.write && (owner == nil || db.Name < owner.Name) {
				owner = db
			}
		}
	}
	directories := publicCatalogMapFootprint(scope.memoryLeaseHigh) + publicCatalogMapFootprint(scope.memoryMaintenanceHigh) + publicCatalogMapFootprint(scope.memoryCheckHigh) + publicCatalogMapFootprint(scope.memoryInputHigh) + publicCatalogMapFootprint(scope.memoryAllocatorHigh)
	for _, states := range scope.checkStates {
		directories += max(uint(64), publicCatalogMapFootprint(len(states)))
	}
	scope.mu.Unlock()
	if owner == nil {
		return nil
	}
	active, retained := make(map[*database]*schemaMemoryGraph), make(map[*database]*schemaMemoryGraph)
	graph := func(directory map[*database]*schemaMemoryGraph, db *database) *schemaMemoryGraph {
		if directory[db] == nil {
			directory[db] = new(schemaMemoryGraph)
		}
		return directory[db]
	}
	tables := make(map[*table]bool)
	for _, p := range undo {
		if p.table != nil {
			tables[p.table] = true
		}
	}
	for target := range tables {
		captured := captureSchemaMemoryActive(target)
		current := graph(active, target.schema)
		if captured.detached {
			current = graph(retained, target.schema)
			current.object(unsafe.Pointer(target), schemaMemoryDefinition, uint(unsafe.Sizeof(*target)))
		}
		current.projection(captured.declaration, false)
		current.merge(&captured.containers)
		current.names(captured.names)
		current.show(captured.show)
		for _, state := range captured.allocators {
			current.allocatorState(state)
		}
	}
	for _, p := range undo {
		db := p.database
		if p.table != nil {
			db = p.table.schema
		}
		if db != nil {
			graph(retained, db).projection(p, true)
		}
	}
	if allocators != nil {
		for target, branch := range *allocators {
			graph(retained, target.schema).allocator(branch)
		}
	}
	counts := make(map[*database]uint)
	for db, all := range retained {
		counts[db] = all.extra(graph(active, db))
	}
	counts[owner] += uint(capacity)*uint(unsafe.Sizeof(schemaProjection{})) + directories
	if inputs != nil {
		counts[owner] += uint(len(*inputs)) * uint(unsafe.Sizeof(tableWriteLease{}))
	}
	counts[owner] += max(uint(64), publicCatalogMapFootprint(len(counts)))
	return counts
}

func schemaMemoryAssertFullReference(t *testing.T, tx *TxContext) {
	t.Helper()
	tx.refreshSchemaMemory()
	want := schemaMemoryFullReference(tx)
	tx.schemas.memoryMu.Lock()
	defer tx.schemas.memoryMu.Unlock()
	if !maps.Equal(tx.schemas.memoryBytes, want) {
		t.Fatalf("schema owner charge differs from full graph: got %v, want %v", tx.schemas.memoryBytes, want)
	}
}

func schemaMemoryCreate(t *testing.T, tx *TxContext, db *database, name string, payload scm.Scmer) *table {
	t.Helper()
	column := func(name, typ string, options ...scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString(name), scm.NewString(typ), scm.NewSlice(nil), scm.NewSlice(options)})
	}
	columns := scm.NewSlice([]scm.Scmer{column("id", "INT"), column("payload", "TEXT", scm.NewString("default"), payload)})
	if !scm.ToBool(nativeCreateTable(scm.NewString(db.Name), scm.NewString(name), columns, scm.NewSlice(nil), scm.NewBool(false), txContextScmer(tx))) {
		t.Fatal("original native CREATE was refused")
	}
	created := db.GetTableForTx(name, false, tx)
	if created == nil || !tx.ownsSchemaCreatedTable(created) {
		t.Fatal("CREATE did not retain its actual original owner")
	}
	return created
}

func TestSchemaCreateMemoryMatchesFullGraphThroughRewindAndRelease(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-memory-reference", 0)
	db := public.schema
	baseline := db.metadataMemoryBytes.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	first := schemaMemoryCreate(t, tx, db, "first_created", scm.NewString(strings.Repeat("current-only/", 32768)))
	tx.schemas.mu.Lock()
	introduced := append([]schemaProjection(nil), tx.schemas.undo...)
	tx.schemas.mu.Unlock()
	if schemaMemoryIntroductionHeaders(introduced, tx.schemas.allocators.Load()) == nil {
		t.Fatal("actual fresh native declarations did not establish the retained-root proof")
	}
	point := tx.CreateSavepoint()
	for i := 0; i < 8; i++ {
		schemaMemoryCreate(t, tx, db, fmt.Sprintf("created_%d", i), scm.NewString("same logical default"))
		schemaMemoryAssertFullReference(t, tx)
	}
	if db.tables.Get(first.Name) != first || tx.schemas.creationSource.Load() == nil {
		t.Fatal("accounting changed the current namespace or source cut")
	}
	tx.RollbackToSavepoint(point)
	schemaMemoryAssertFullReference(t, tx)
	if db.tables.Get(first.Name) != first || db.tables.Get("created_0") != nil || tx.schemas.creationSource.Load() == nil {
		t.Fatal("rewind did not preserve exactly the surviving introduction")
	}
	tx.Rollback()
	if db.tables.Get(first.Name) != nil || tx.schemas.creationSource.Load() != nil || tx.schemas.memoryBytes != nil || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("original rollback retained a namespace, source or memory charge")
	}
	acceptedTx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(acceptedTx)
	accepted := schemaMemoryCreate(t, acceptedTx, db, "accepted_created", scm.NewString("accepted default"))
	schemaMemoryAssertFullReference(t, acceptedTx)
	if err := acceptedTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if db.tables.Get(accepted.Name) != accepted || !accepted.committedAt(db.catalogView().version) || accepted.creator.Load() != nil || acceptedTx.schemas.memoryBytes != nil || acceptedTx.schemas.creationSource.Load() != nil || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("acceptance lost the real table or retained its transient schema owner")
	}
}

func TestSchemaCreateMemoryContainerPreimagesUseFullGraph(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-memory-containers", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	created := schemaMemoryCreate(t, tx, public.schema, "created", scm.NewString("value"))
	tx.schemas.mu.Lock()
	index := -1
	for i, p := range tx.schemas.undo {
		if p.table == created && p.created {
			index = i
			break
		}
	}
	if index < 0 {
		tx.schemas.mu.Unlock()
		t.Fatal("fixture did not capture an actual introduction")
	}
	original := tx.schemas.undo[index]
	tx.schemas.mu.Unlock()
	if original.table != created || !original.created {
		t.Fatal("fixture did not capture an actual introduction")
	}
	zeroCapacity := original
	zeroCapacity.columns = make([]*column, 0)
	zeroCapacity.triggers = make([]TriggerDescription, 0)
	zeroCapacity.shards = make([]schemaShardProjection, 0)
	if !schemaMemoryIntroductionRoots(zeroCapacity) {
		t.Fatal("zero-capacity containers invented a retained allocation")
	}
	schemaMemoryAssertFullReference(t, tx)
	unchangedCharge := tx.schemas.memoryBytes[public.schema]
	tx.schemas.mu.Lock()
	tx.schemas.undo[index] = zeroCapacity
	tx.schemas.mu.Unlock()
	schemaMemoryAssertFullReference(t, tx)
	if tx.schemas.memoryBytes[public.schema] != unchangedCharge {
		t.Fatal("zero-capacity containers changed the actual owner charge")
	}
	tx.schemas.mu.Lock()
	tx.schemas.undo[index] = original
	tx.schemas.mu.Unlock()
	tests := []struct {
		name    string
		edit    func(*schemaProjection)
		minimum uint
	}{
		{"empty column backing", func(p *schemaProjection) { p.columns = make([]*column, 0, 3) }, 3 * uint(unsafe.Sizeof((*column)(nil)))},
		{"empty trigger backing", func(p *schemaProjection) { p.triggers = make([]TriggerDescription, 0, 2) }, 2 * uint(unsafe.Sizeof(TriggerDescription{}))},
		{"empty shard backing", func(p *schemaProjection) { p.shards = make([]schemaShardProjection, 0, 2) }, 2 * uint(unsafe.Sizeof(schemaShardProjection{}))},
		{"empty retired map", func(p *schemaProjection) { p.retiredColumns = make(map[string]bool) }, 64},
		{"empty check map", func(p *schemaProjection) { p.checkStates = make(map[*checkDeclaration]schemaCheckState) }, 64},
		{"revision with retained scalar", func(p *schemaProjection) {
			revision := "native-revision"
			*p = schemaProjection{database: public.schema, revisionOnly: true, revision: &revision, comment: strings.Repeat("not-rootless/", 4096)}
		}, 4096},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			schemaMemoryAssertFullReference(t, tx)
			before := tx.schemas.memoryBytes[public.schema]
			modified := original
			test.edit(&modified)
			tx.schemas.mu.Lock()
			tx.schemas.undo[index] = modified
			tx.schemas.mu.Unlock()
			defer func() {
				tx.schemas.mu.Lock()
				tx.schemas.undo[index] = original
				tx.schemas.mu.Unlock()
				tx.refreshSchemaMemory()
			}()
			schemaMemoryAssertFullReference(t, tx)
			if got := tx.schemas.memoryBytes[public.schema]; got < before+test.minimum {
				t.Fatalf("retained allocation was hidden: got %d, before %d, minimum %d", got, before, test.minimum)
			}
		})
	}
}

func TestSchemaCreateMemoryRequiresWholeAttachedNameIdentity(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-memory-attachment", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	shared := scm.NewString(strings.Repeat("shared-current/", 32768))
	first := schemaMemoryCreate(t, tx, public.schema, "first_created", shared)
	second := schemaMemoryCreate(t, tx, public.schema, "second_created", shared)
	var firstPayload, secondPayload *column
	for _, c := range first.Columns {
		if c.Name == "payload" {
			firstPayload = c
		}
	}
	for _, c := range second.Columns {
		if c.Name == "payload" {
			secondPayload = c
		}
	}
	if firstPayload == nil || secondPayload == nil || !firstPayload.Default.IsString() || !secondPayload.Default.IsString() || unsafe.StringData(firstPayload.Default.String()) != unsafe.StringData(secondPayload.Default.String()) {
		t.Fatal("fixture did not retain one shared default allocation")
	}
	schemaMemoryAssertFullReference(t, tx)
	name := first.Name
	copyName := strings.Clone(name)
	if unsafe.StringData(name) == unsafe.StringData(copyName) {
		t.Fatal("fixture did not allocate a distinct equal name")
	}
	public.schema.schemalock.Lock()
	priorDefault := firstPayload.Default
	// An equal-name replacement can leave its original backing in another
	// active scalar. Name TEXT equality cannot prove that whole graph absent.
	firstPayload.Default = scm.NewString(name)
	first.Name = copyName
	public.schema.schemalock.Unlock()
	schemaMemoryAssertFullReference(t, tx)
	public.schema.schemalock.Lock()
	first.Name = name
	firstPayload.Default = priorDefault
	public.schema.tables.Remove(second.Name)
	public.schema.schemalock.Unlock()
	defer func() {
		public.schema.schemalock.Lock()
		public.schema.tables.Set(second.Name, second)
		public.schema.schemalock.Unlock()
	}()
	schemaMemoryAssertFullReference(t, tx)
	// The detached table's payload is shared by the first active table. A
	// partial shortcut before discovering detachment would charge it again.
	if got := tx.schemas.memoryBytes[public.schema]; got >= uint(len(shared.String())) {
		t.Fatalf("whole-history sharing was lost after detachment: %d", got)
	}
}

func TestSchemaCreateMemoryMixedRenameAndDynamicPreimage(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-memory-mixed", 0)
	baseline := public.schema.metadataMemoryBytes.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	created := schemaMemoryCreate(t, tx, public.schema, "created", scm.NewString("value"))
	storageName, identity := created.Name, created.RuntimeIdentity
	point := tx.CreateSavepoint()
	if !RenameTable(created, "renamed", false, created.RuntimeIdentity, tx) {
		t.Fatal("actual original-T rename was refused")
	}
	schemaMemoryAssertFullReference(t, tx)
	if public.schema.GetTableForTx("renamed", false, tx) != created || public.schema.GetTableForTx("created", false, tx) != nil {
		t.Fatal("rename did not publish its logical original-transaction namespace")
	}
	// Display names belong to the catalog view; the native storage address and
	// generation remain the same through rename and its savepoint rewind.
	if created.Name != storageName || created.RuntimeIdentity != identity || public.schema.tables.Get(storageName) != created || public.schema.tables.Get("renamed") != nil {
		t.Fatal("display rename changed its native storage address or generation")
	}
	tx.RollbackToSavepoint(point)
	schemaMemoryAssertFullReference(t, tx)
	if public.schema.GetTableForTx("created", false, tx) != created || public.schema.GetTableForTx("renamed", false, tx) != nil ||
		created.Name != storageName || created.RuntimeIdentity != identity || public.schema.tables.Get(storageName) != created {
		t.Fatal("rename rewind did not restore its logical predecessor and native identity")
	}
	var previous *column
	for _, c := range public.Columns {
		if c.Name == "payload" {
			previous = c
		}
	}
	if previous == nil {
		t.Fatal("fixture lacks its stored payload declaration")
	}
	public.AlterColumn(tx, "payload", "default", scm.NewString("replacement"))
	for _, current := range public.Columns {
		if current.Name == "payload" && current == previous {
			t.Fatal("fixture did not retain an immutable predecessor column")
		}
	}
	schemaMemoryAssertFullReference(t, tx)
	before := tx.schemas.memoryBytes[public.schema]
	stats := &columnPlannerStatistics{Source: strings.Repeat("fresh-retained-stat/", 16384)}
	previous.PlannerStats.Store(stats)
	schemaMemoryAssertFullReference(t, tx)
	if got := tx.schemas.memoryBytes[public.schema]; got < before+uint(len(stats.Source)) {
		t.Fatalf("dynamic retired metadata was frozen: before %d, got %d", before, got)
	}
	tx.Rollback()
	if public.schema.tables.Get(storageName) != nil || public.schema.metadataMemoryBytes.Load() != baseline {
		t.Fatal("mixed original rollback did not drain its created/retained graph")
	}
}

func TestSchemaCreateMemoryRetainsSelectedAllocatorBranch(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "schema-create-memory-allocator", 0)
	public.AlterColumn(nil, "id", "auto_increment", scm.NewBool(true))
	baseline := public.schema.metadataMemoryBytes.Load()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	schemaMemoryCreate(t, tx, public.schema, "created", scm.NewString("value"))
	point := tx.CreateSavepoint()
	original := public.currentTableAllocator(tx)
	if !public.resetTableIDs("id", tableAllocatorToken(original), -8, -7, true, tx) {
		t.Fatal("actual original allocator branch was refused")
	}
	branch := tx.schemaAllocator(public)
	if branch == nil || branch.state.Load().Current != -8 {
		t.Fatal("allocator selection was not retained")
	}
	schemaMemoryAssertFullReference(t, tx)
	tx.RollbackToSavepoint(point)
	schemaMemoryAssertFullReference(t, tx)
	if tx.schemaAllocator(public) != nil || tableAllocatorToken(public.currentTableAllocator(tx)) != tableAllocatorToken(original) {
		t.Fatal("allocator rewind changed the original epoch")
	}
	tx.Rollback()
	if public.schema.metadataMemoryBytes.Load() != baseline || tx.schemas.memoryBytes != nil {
		t.Fatal("allocator/schema charge did not drain")
	}
}

func TestForeignStateRewindReleasesUndoPayloads(t *testing.T) {
	child, _ := createDurabilityTestTable(t, "foreign_state_memory", 0)
	parent, _ := CreateTable(nil, child.schema.Name, "state_parent", Safe, false)
	parent.CreateColumn(nil, "payload", "TEXT", nil, nil)
	createTableKey(parent, uniqueKey{Id: "parent_unique", Cols: []string{"payload"}}, nil)
	db := child.schema
	baseline := db.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	fk := foreignKey{Id: "state_fk", Tbl1: child.Name, Cols1: []string{"payload"}, Tbl2: parent.Name, Cols2: []string{"payload"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	tx.stageCatalogForeign(child, parent, fk, nil, true, foreignUniqueReference)
	point := tx.CreateSavepoint()
	schemaMemoryAssertFullReference(t, tx)
	staged := db.metadataMemoryBytes.Load()
	tx.stageConstraintState(child, []string{fk.Id}, false, false, false)
	tx.stageConstraintState(child, []string{fk.Id}, false, true, true)
	schemaMemoryAssertFullReference(t, tx)
	grown := db.metadataMemoryBytes.Load()
	if grown <= staged {
		t.Fatalf("state history was not charged: %d -> %d", staged, grown)
	}
	tx.RollbackToSavepoint(point)
	// The backing array can keep its capacity. Only live projections may
	// own payloads, and the complete owner graph must agree at each step.
	schemaMemoryAssertFullReference(t, tx)
	if restored := db.metadataMemoryBytes.Load(); restored >= grown {
		t.Fatalf("rewind did not release state history: %d -> %d", grown, restored)
	}
	tx.schemas.mu.Lock()
	for _, entry := range tx.schemas.undo[len(tx.schemas.undo):cap(tx.schemas.undo)] {
		if entry.table != nil || entry.procedure != nil || entry.columns != nil {
			tx.schemas.mu.Unlock()
			t.Fatal("foreign state survived in a discarded projection")
		}
	}
	tx.schemas.mu.Unlock()
	tx.Rollback()
	if got := db.metadataMemoryBytes.Load(); got != baseline {
		t.Fatalf("foreign undo charge survived rollback: %d, baseline %d", got, baseline)
	}
}
