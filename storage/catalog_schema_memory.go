/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"maps"
	"slices"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// This is a DDL lifetime ledger, not another declaration directory. The only
// published state is numeric database metadata ownership. Sizing visits captured
// immutable headers outside schema/table/shard locks, never a row or reader.
type schemaMemoryObject struct {
	pointer unsafe.Pointer
	kind    uint8
}
type schemaMemoryGraph struct {
	objects map[schemaMemoryObject]uint
	values  map[scm.Scmer]uint
}

const (
	schemaMemoryString uint8 = iota + 1
	schemaMemoryColumn
	schemaMemoryVector
	schemaMemoryMap
	schemaMemoryDefinition
	schemaMemoryAllocator
)

func (g *schemaMemoryGraph) object(pointer unsafe.Pointer, kind uint8, bytes uint) {
	if pointer == nil || bytes == 0 {
		return
	}
	if g.objects == nil {
		g.objects = make(map[schemaMemoryObject]uint)
	}
	key := schemaMemoryObject{pointer, kind}
	g.objects[key] = max(g.objects[key], bytes)
}
func (g *schemaMemoryGraph) text(value string) {
	if len(value) != 0 {
		g.object(unsafe.Pointer(unsafe.StringData(value)), schemaMemoryString, uint(len(value)))
	}
}
func schemaMemoryVectorOf[T any](g *schemaMemoryGraph, values []T) {
	if cap(values) != 0 {
		g.object(unsafe.Pointer(unsafe.SliceData(values)), schemaMemoryVector, uint(cap(values))*uint(unsafe.Sizeof(*new(T))))
	}
}
func schemaMemoryMapOf[K comparable, V any](g *schemaMemoryGraph, values map[K]V) {
	if values == nil {
		return
	}
	// Go maps are reference values. This address identifies the existing map;
	// the estimate uses the same native metadata bucket convention as before.
	pointer := *(*unsafe.Pointer)(unsafe.Pointer(&values))
	g.object(pointer, schemaMemoryMap, max(uint(64), publicCatalogMapFootprint(len(values))))
}
func (g *schemaMemoryGraph) strings(values []string, container bool) {
	if container {
		schemaMemoryVectorOf(g, values)
	}
	for _, value := range values {
		g.text(value)
	}
}
func (g *schemaMemoryGraph) value(value scm.Scmer) {
	if value.GetTag() == scm.TagString {
		g.text(value.String())
		return
	}
	if value.IsSlice() {
		values := value.Slice()
		key := schemaMemoryObject{unsafe.Pointer(unsafe.SliceData(values)), schemaMemoryVector}
		if _, visited := g.objects[key]; visited {
			return
		}
		schemaMemoryVectorOf(g, values)
		for _, child := range values {
			g.value(child)
		}
		return
	}
	if value.IsFastDict() {
		if dict := value.FastDict(); dict != nil {
			if g.objects != nil {
				if _, visited := g.objects[schemaMemoryObject{unsafe.Pointer(dict), schemaMemoryDefinition}]; visited {
					return
				}
			}
			g.object(unsafe.Pointer(dict), schemaMemoryDefinition, uint(unsafe.Sizeof(*dict))+publicCatalogMapFootprint((cap(dict.Pairs)+1)/2))
			schemaMemoryVectorOf(g, dict.Pairs)
			for _, child := range dict.Pairs {
				g.value(child)
			}
		}
		return
	}
	// Callable payload estimates follow the existing native ComputeSize owner.
	// Source/statement definitions have their own reference-counted aggregate and
	// are deliberately excluded below. Scalar inline slots already belong to the
	// surrounding declaration/container, so only retained payload is additional.
	bytes := scm.ComputeSize(value)
	if bytes > uint(unsafe.Sizeof(value)) {
		if g.values == nil {
			g.values = make(map[scm.Scmer]uint)
		}
		g.values[value] = max(g.values[value], bytes-uint(unsafe.Sizeof(value)))
	}
}
func (g *schemaMemoryGraph) statistics(stats *columnPlannerStatistics) {
	if stats == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(stats), schemaMemoryDefinition}
	if _, visited := g.objects[key]; visited {
		return
	}
	g.object(unsafe.Pointer(stats), schemaMemoryDefinition, uint(unsafe.Sizeof(*stats)))
	g.text(stats.Source)
	g.value(stats.MinEstimate)
	g.value(stats.MaxEstimate)
	if frequency := stats.KeyFrequency; frequency != nil {
		g.object(unsafe.Pointer(frequency), schemaMemoryDefinition, uint(unsafe.Sizeof(*frequency)))
		schemaMemoryVectorOf(g, frequency.top)
	}
}
func (g *schemaMemoryGraph) column(c *column) {
	if c == nil || c.RuntimeOnly {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(c), schemaMemoryColumn}
	if _, visited := g.objects[key]; visited {
		return
	}
	g.object(unsafe.Pointer(c), schemaMemoryColumn, uint(unsafe.Sizeof(*c)))
	for _, text := range []string{c.Name, c.visibleName, c.Typ, c.Collation, c.Comment, c.DefaultExpression, c.DefaultName} {
		g.text(text)
	}
	schemaMemoryVectorOf(g, c.Typdimensions)
	g.strings(c.EnumValues, true)
	schemaMemoryMapOf(g, c.DeclarationProperties)
	for key, value := range c.DeclarationProperties {
		g.text(key)
		g.value(value)
	}
	schemaMemoryMapOf(g, c.InitialValues)
	for identity := range c.InitialValues {
		g.text(identity)
	}
	if c.generatedIDs != nil {
		g.object(unsafe.Pointer(c.generatedIDs), schemaMemoryDefinition, uint(unsafe.Sizeof(*c.generatedIDs)))
	}
	if c.ComputorDefinition != nil {
		g.object(unsafe.Pointer(c.ComputorDefinition), schemaMemoryDefinition, uint(unsafe.Sizeof(*c.ComputorDefinition)))
		g.text(c.ComputorDefinition.Function)
	}
	g.strings(c.ComputorInputCols, true)
	g.strings(c.ComputorDependencies, true)
	g.strings(c.OrcSortCols, true)
	schemaMemoryVectorOf(g, c.OrcSortDirs)
	g.strings(c.OrcFilterCols, true)
	g.strings(c.OrcMapCols, true)
	for _, value := range []scm.Scmer{c.Default, c.InitialValue, c.OnUpdate, c.Computor, c.OrcFilterFn, c.OrcMapReduceFn, c.OrcReduceInit} {
		g.value(value)
	}

	g.statistics(c.PlannerStats.Load())
}
func (g *schemaMemoryGraph) allocatorState(state *tableAllocatorState) {
	if state != nil {
		g.object(unsafe.Pointer(state), schemaMemoryAllocator, uint(unsafe.Sizeof(*state)))
		g.text(state.Table)
		g.text(state.Epoch)
	}
}
func (g *schemaMemoryGraph) allocator(branch *catalogAllocatorReset) {
	if branch == nil {
		return
	}
	g.object(unsafe.Pointer(branch), schemaMemoryAllocator, uint(unsafe.Sizeof(*branch)))
	g.text(branch.column)
	g.allocatorState(branch.state.Load())
}
func (g *schemaMemoryGraph) projection(p schemaProjection, containers bool) {
	g.names(p.columnNames)
	g.show(p.showColumns)
	if publication := p.descriptionPublication; publication != nil {
		g.object(unsafe.Pointer(publication), schemaMemoryDefinition, uint(unsafe.Sizeof(*publication)))
		g.description(publication.base)
		g.value(publication.baseConstraints)
		g.acceptedMetadata(publication.accepted.Load())
		// The independently refreshed composed child belongs to table metadata,
		// not this immutable original journal graph.
	}
	if source := p.creationSource; source != nil && p.table != nil && source.database == p.table.schema {
		g.object(unsafe.Pointer(source), schemaMemoryDefinition, uint(unsafe.Sizeof(*source)))
		schemaMemoryVectorOf(g, source.ordinary)
		// Endpoint objects remain in their ordinary/native data lifetime; do not
		// recursively duplicate entire borrowed table/row/header graphs here.
	}
	if containers {
		schemaMemoryVectorOf(g, p.columns)
		schemaMemoryVectorOf(g, p.logicalIndexes)
		schemaMemoryVectorOf(g, p.checks)
		schemaMemoryVectorOf(g, p.unique)
		schemaMemoryVectorOf(g, p.foreign)
		schemaMemoryVectorOf(g, p.scopedForeignPrograms)
		schemaMemoryVectorOf(g, p.scopedForeignEndpoints)
		schemaMemoryVectorOf(g, p.triggers)
		schemaMemoryVectorOf(g, p.shards)
		schemaMemoryMapOf(g, p.retiredColumns)
		schemaMemoryMapOf(g, p.checkStates)
	}
	g.text(p.name)
	g.text(p.collation)
	g.text(p.charset)
	g.text(p.comment)
	if p.initializer != nil {
		g.object(unsafe.Pointer(p.initializer), schemaMemoryDefinition, uint(unsafe.Sizeof(*p.initializer)))
		g.value(*p.initializer)
	}
	if p.visibleName != nil {
		g.object(unsafe.Pointer(p.visibleName), schemaMemoryDefinition, uint(unsafe.Sizeof(*p.visibleName)))
		g.text(*p.visibleName)
	}
	for _, c := range p.columns {
		g.column(c)
	}
	for _, index := range p.logicalIndexes {
		g.text(index.Name)
		g.text(index.Placement)
		g.strings(index.Columns, true)
		g.strings(index.Included, true)
		schemaMemoryVectorOf(g, index.Descending)
		if index.Key != nil {
			g.object(unsafe.Pointer(index.Key), schemaMemoryDefinition, uint(unsafe.Sizeof(*index.Key)))
			g.text(index.Key.Id)
			g.text(index.Key.ConstraintName)
			g.strings(index.Key.Cols, true)
		}
	}
	for _, key := range p.unique {
		g.text(key.Id)
		g.text(key.ConstraintName)
		g.strings(key.Cols, true)
	}
	for _, program := range p.scopedForeignPrograms {
		g.text(program.trigger.Name)
		g.value(program.trigger.Func)
		g.value(program.trigger.FuncPlan)
		g.value(program.trigger.VectorFunc)
	}
	for _, fk := range p.foreign {
		if lifetime := fk.scopedLifetime; lifetime != nil {
			g.object(unsafe.Pointer(lifetime), schemaMemoryDefinition, uint(unsafe.Sizeof(*lifetime)))
			g.object(unsafe.Pointer(lifetime.mode), schemaMemoryDefinition, uint(unsafe.Sizeof(*lifetime.mode)))
		}
		g.text(fk.Id)
		g.text(fk.Tbl1)
		g.text(fk.Tbl2)
		g.strings(fk.Cols1, true)
		g.strings(fk.Cols2, true)
	}
	for _, check := range p.checks {
		if check == nil {
			continue
		}
		g.object(unsafe.Pointer(check), schemaMemoryDefinition, uint(unsafe.Sizeof(*check)))
		g.text(check.Id)
		g.text(check.Language)
		g.text(check.Source)
		g.strings(check.Columns, true)
	}
	for _, trigger := range p.triggers {
		if trigger.undoSlot != nil {
			g.object(unsafe.Pointer(trigger.undoSlot), schemaMemoryDefinition, uint(unsafe.Sizeof(*trigger.undoSlot)))
		}
		if schemaRuntimeTrigger(trigger) {
			continue
		}
		// A statement definition's complete source/callable graph is already
		// charged once by sourceDefinitionMemory while either header/undo owns it.
		if trigger.statementDefinition != nil {
			continue
		}
		g.text(trigger.Name)
		g.text(trigger.Source)
		g.text(trigger.Language)
		g.strings(trigger.StatementEvents, true)
		if recipe := trigger.nativeRecipe; recipe != nil {
			g.object(unsafe.Pointer(recipe), schemaMemoryDefinition, uint(unsafe.Sizeof(*recipe)))
			g.value(recipe.body)
			g.value(recipe.template)
			g.value(recipe.vectorTemplate)
			schemaMemoryVectorOf(g, recipe.sites)
			for _, path := range recipe.sites {
				schemaMemoryVectorOf(g, path)
			}
		}
		if trigger.initialFKFootprint != nil {
			bytes := trigger.initialFKFootprint.bytes
			if bytes >= uint(len(trigger.Name)) {
				bytes -= uint(len(trigger.Name))
			} else {
				bytes = uint(unsafe.Sizeof(*trigger.initialFKFootprint))
			}
			g.object(unsafe.Pointer(trigger.initialFKFootprint), schemaMemoryDefinition, bytes)
		} else {
			g.value(trigger.Func)
			g.value(trigger.FuncPlan)
			g.value(trigger.VectorFunc)
		}
	}
	for name := range p.retiredColumns {
		g.text(name)
	}
	for _, shard := range p.shards {
		if containers {
			schemaMemoryMapOf(g, shard.columns)
			schemaMemoryMapOf(g, shard.delta)
		}
		for name := range shard.columns {
			g.text(name)
		}
		for name := range shard.delta {
			g.text(name)
		}
		// ColumnStorage/WAL payload belongs to its existing physical generation,
		// not each schema undo pointer retaining that generation.
	}
	g.allocator(p.allocatorBranch)
}
func (g *schemaMemoryGraph) extra(active *schemaMemoryGraph) uint {
	var bytes uint
	for key, retained := range g.objects {
		if n := active.objects[key]; retained > n {
			bytes += retained - n
		}
	}
	for key, retained := range g.values {
		if n := active.values[key]; retained > n {
			bytes += retained - n
		}
	}
	return bytes
}

func (g *schemaMemoryGraph) names(names *tableColumnNamesSnapshot) {
	if names == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(names), schemaMemoryDefinition}
	if _, visited := g.objects[key]; visited {
		return
	}
	g.object(unsafe.Pointer(names), schemaMemoryDefinition, uint(unsafe.Sizeof(*names)))
	schemaMemoryVectorOf(g, names.declarations)
	for _, c := range names.declarations {
		g.column(c)
	}
	schemaMemoryMapOf(g, names.exact)
	schemaMemoryMapOf(g, names.visible)
	schemaMemoryMapOf(g, names.folded)
	for _, directory := range []map[string]tableColumnName{names.exact, names.visible, names.folded} {
		for name, entry := range directory {
			g.text(name)
			g.text(entry.name)
			g.value(entry.computation)
		}
	}
	schemaMemoryMapOf(g, names.initialByShard)
	initial := func(input *nativeColumnInitialInput) {
		if input == nil {
			return
		}
		key := schemaMemoryObject{unsafe.Pointer(input), schemaMemoryDefinition}
		if _, visited := g.objects[key]; visited {
			return
		}
		g.object(unsafe.Pointer(input), schemaMemoryDefinition, uint(unsafe.Sizeof(*input)))
		schemaMemoryMapOf(g, input.fields)
		for name, field := range input.fields {
			g.text(name)
			g.value(field.Value)
			switch storage := field.main.(type) {
			case *StorageConst:
				g.object(unsafe.Pointer(storage), schemaMemoryDefinition, uint(unsafe.Sizeof(*storage)))
				g.value(storage.value)
			case *StorageSparse:
				g.object(unsafe.Pointer(storage), schemaMemoryDefinition, uint(unsafe.Sizeof(*storage)))
			}
		}
	}
	initial(names.appendedInitialInput)
	for _, input := range names.initialByShard {
		initial(input)
	}
}
func (g *schemaMemoryGraph) show(snapshot *tableShowColumnsSnapshot) {
	if snapshot == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(snapshot), schemaMemoryDefinition}
	if _, visited := g.objects[key]; visited {
		return
	}
	g.object(unsafe.Pointer(snapshot), schemaMemoryDefinition, uint(unsafe.Sizeof(*snapshot)))
	g.value(snapshot.value)
	g.value(snapshot.plannerValue)
	if metadata := snapshot.metadata; metadata != nil {
		g.object(unsafe.Pointer(metadata), schemaMemoryDefinition, uint(unsafe.Sizeof(*metadata)))
		g.names(metadata.columnNames)
		g.metadataHeader(metadata.header)
		g.description(metadata.description)
		if statistics := metadata.statistics; statistics != nil {
			g.object(unsafe.Pointer(statistics), schemaMemoryDefinition, uint(unsafe.Sizeof(*statistics)))
		}
		for _, value := range []scm.Scmer{metadata.indexRows, metadata.storageConstraints, metadata.constraints, metadata.columnRows, metadata.declarations} {
			g.value(value)
		}
		if directory := metadata.foreignByID; directory != nil {
			g.object(unsafe.Pointer(directory), schemaMemoryDefinition, directory.metadataMemory())
		}
		if columns := metadata.columns; columns != nil {
			g.object(unsafe.Pointer(columns), schemaMemoryDefinition, uint(unsafe.Sizeof(*columns)))
			g.strings(columns.names, true)
			schemaMemoryVectorOf(g, columns.distinctEstimates)
			schemaMemoryVectorOf(g, columns.rawDistinctEstimates)
			schemaMemoryVectorOf(g, columns.plannerStatistics)
			for _, stats := range columns.plannerStatistics {
				g.statistics(stats)
			}
		}
		g.show(metadata.catalogPrevious)
	}
}
func (g *schemaMemoryGraph) merge(other *schemaMemoryGraph) {
	for key, bytes := range other.objects {
		g.object(key.pointer, key.kind, bytes)
	}
	for key, bytes := range other.values {
		if g.values == nil {
			g.values = make(map[scm.Scmer]uint)
		}
		g.values[key] = max(g.values[key], bytes)
	}
}

// Runtime caches retain their independent current publication until eviction.
// These are the same derived headers omitted by the authoritative catalog writer.
func schemaRuntimeTrigger(header TriggerDescription) bool {
	return header.scopedForeignLifetime != nil || header.cacheTarget != nil || header.Acquire != nil || restoredTriggerRequiresRuntimeTarget(header.Name) || header.needsRegeneration || header.nativeRecipe.runtimeOnly()
}
func schemaLogicalColumns(columns []*column) []*column {
	result := make([]*column, 0, len(columns))
	for _, c := range columns {
		if !c.RuntimeOnly {
			result = append(result, c)
		}
	}
	return result
}
func schemaLogicalTriggers(headers []TriggerDescription) []TriggerDescription {
	result := make([]TriggerDescription, 0, len(headers))
	for _, header := range headers {
		if !schemaRuntimeTrigger(header) {
			result = append(result, header)
		}
	}
	return result
}
func schemaRestoreColumns(previous, current []*column) []*column {
	// A constraint-only rewind can leave every column in its original
	// slot. Keep the table's vector rather than allocating space for both
	// versions. Any independent runtime field still takes the merge below.
	if slices.Equal(previous, current) {
		return current
	}
	result := make([]*column, 0, len(previous)+len(current))
	next := 0
	for _, c := range current {
		if c.RuntimeOnly {
			result = append(result, c)
		} else if next < len(previous) {
			result = append(result, previous[next])
			next++
		}
	}
	return append(result, previous[next:]...)
}
func schemaRestoreTriggers(previous, current []TriggerDescription) []TriggerDescription {
	result := append([]TriggerDescription(nil), previous...)
	for _, header := range current {
		if schemaRuntimeTrigger(header) {
			result = append(result, header)
		}
	}
	slices.SortStableFunc(result, func(a, b TriggerDescription) int {
		if a.Priority < b.Priority {
			return -1
		}
		if a.Priority > b.Priority {
			return 1
		}
		return 0
	})
	return result
}
func schemaCurrentRuntimeFields(columns []*column) map[string]bool {
	fields := make(map[string]bool)
	for _, c := range columns {
		if c.RuntimeOnly {
			fields[c.Name] = true
		}
	}
	return fields
}

// Capture ordinary immutable declaration references. Copies protect the sizing
// walk from independent cache publishers; its temporary arrays are not charges.
type schemaMemoryActiveHeader struct {
	declaration schemaProjection
	allocators  [2]*tableAllocatorState
	detached    bool
	containers  schemaMemoryGraph
	names       *tableColumnNamesSnapshot
	show        *tableShowColumnsSnapshot
}

func captureSchemaMemoryActive(t *table) schemaMemoryActiveHeader {
	db := t.schema
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	p := schemaProjection{table: t, name: t.Name, visibleName: t.publishedName.Load(), collation: t.Collation, charset: t.Charset, comment: t.Comment, initializer: t.OnInit.Load()}
	detached := db.tables.Get(t.Name) != t
	p.columns = schemaLogicalColumns(t.Columns)
	p.logicalIndexes = append([]logicalIndexDeclaration(nil), t.LogicalIndexes...)
	p.checks = append([]*checkDeclaration(nil), t.Checks...)
	p.unique = append([]uniqueKey(nil), t.Unique...)
	p.foreign = append([]foreignKey(nil), t.Foreign...)
	p.retiredColumns = maps.Clone(t.DroppedColumns)
	t.mu.Lock()
	p.triggers = schemaLogicalTriggers(t.Triggers)
	t.mu.Unlock()
	captured := schemaMemoryActiveHeader{declaration: p, allocators: [2]*tableAllocatorState{t.Allocator, t.allocator.Load()}, detached: detached, names: t.columnNamesSnapshot.Load(), show: t.showColumnsSnapshot.Load()}
	schemaMemoryVectorOf(&captured.containers, t.Columns)
	schemaMemoryVectorOf(&captured.containers, t.LogicalIndexes)
	schemaMemoryVectorOf(&captured.containers, t.Unique)
	schemaMemoryVectorOf(&captured.containers, t.Foreign)
	schemaMemoryVectorOf(&captured.containers, t.Checks)
	schemaMemoryVectorOf(&captured.containers, t.Shards)
	schemaMemoryVectorOf(&captured.containers, t.PShards)
	schemaMemoryVectorOf(&captured.containers, t.PDimensions)
	schemaMemoryMapOf(&captured.containers, t.DroppedColumns)
	t.mu.Lock()
	schemaMemoryVectorOf(&captured.containers, t.Triggers)
	for _, trigger := range t.Triggers {
		if trigger.undoSlot != nil {
			captured.containers.object(unsafe.Pointer(trigger.undoSlot), schemaMemoryDefinition, uint(unsafe.Sizeof(*trigger.undoSlot)))
		}
	}
	t.mu.Unlock()
	return captured
}

// An untouched introduction retains its name and private creation-source cut,
// not the current table's declaration graph. A revision-only entry has neither.
// Test allocation presence: an empty slice/map can still retain a container.
func schemaMemoryIntroductionRoots(p schemaProjection) bool {
	if p.table == nil {
		if p.database == nil || !p.revisionOnly || p.revision == nil || p.created || p.creationSource != nil || p.name != "" {
			return false
		}
	} else if !p.created || p.creationSource == nil || p.database != nil || p.revisionOnly || p.revision != nil {
		return false
	}
	return p.descriptionPrevious == nil && p.descriptionPublication == nil &&
		p.procedureName == "" && p.procedure == nil &&
		!p.scopedForeign && !p.scopedForeignInitial && !p.scopedForeignReturned &&
		cap(p.scopedForeignPrograms) == 0 && cap(p.scopedForeignEndpoints) == 0 &&
		!p.dropped && !p.engine && !p.columnRetirement && !p.triggerUndoConsumed &&
		cap(p.columns) == 0 && p.columnNames == nil && p.showColumns == nil &&
		!p.mutableColumnSources && p.visibleName == nil &&
		cap(p.logicalIndexes) == 0 && cap(p.checks) == 0 && cap(p.unique) == 0 &&
		cap(p.foreign) == 0 && cap(p.triggers) == 0 && p.retiredColumns == nil &&
		p.collation == "" && p.charset == "" && p.comment == "" && p.mode == 0 &&
		p.initializer == nil && p.allocatorBranch == nil && cap(p.shards) == 0 && p.checkStates == nil
}

// Prove the WHOLE captured history before abbreviating any active graph. The
// retained graph then contains only names plus private source objects/vectors;
// current names cancel every shared identity, while source cuts remain charged.
// Mixed/detached/unproved histories keep the full existing sizing walk. These
// captures are refresh-local borrows, never a new retained metadata directory.
func schemaMemoryIntroductionHeaders(undo []schemaProjection, allocators *map[*table]*catalogAllocatorReset) map[*table]schemaMemoryActiveHeader {
	if allocators != nil && len(*allocators) != 0 {
		return nil
	}
	for _, p := range undo {
		if !schemaMemoryIntroductionRoots(p) {
			return nil
		}
	}
	headers := make(map[*table]schemaMemoryActiveHeader)
	for _, p := range undo {
		if p.table == nil {
			continue
		}
		captured, found := headers[p.table]
		if !found {
			captured = captureSchemaMemoryActive(p.table)
			headers[p.table] = captured
		}
		name := captured.declaration.name
		if captured.detached || len(name) != len(p.name) || unsafe.StringData(name) != unsafe.StringData(p.name) {
			return nil
		}
	}
	return headers
}

// No graph traversal runs under schemas.mu either. memoryMu orders DDL-only
// refresh/release; row operations and metadata readers never acquire it.
func (tx *TxContext) refreshSchemaMemory() {
	if tx == nil || !tx.ownsSchemaDefinitions() {
		return
	}
	scope := &tx.schemas
	scope.memoryMu.Lock()
	defer scope.memoryMu.Unlock()
	scope.mu.Lock()
	undo := append([]schemaProjection(nil), scope.undo...)
	undoCapacity := cap(scope.undo)
	inputs := scope.nativeInputs.Load()
	allocators := scope.allocators.Load()
	var procedureBytes uint
	leaseCount, maintenanceCount, checkCount := 0, len(scope.maintenance), len(scope.checkStates)
	var owner *database
	if leases := scope.leases.Load(); leases != nil {
		leaseCount = len(*leases)
		for db, lease := range *leases {
			procedureBytes += uint(lease.procedureBytes.Load())
			if lease.write && (owner == nil || db.Name < owner.Name) {
				owner = db
			}
		}
	}
	scope.memoryLeaseHigh = max(scope.memoryLeaseHigh, leaseCount)
	scope.memoryMaintenanceHigh = max(scope.memoryMaintenanceHigh, maintenanceCount)
	scope.memoryCheckHigh = max(scope.memoryCheckHigh, checkCount)
	if inputs != nil {
		scope.memoryInputHigh = max(scope.memoryInputHigh, len(*inputs))
	}
	if allocators != nil {
		scope.memoryAllocatorHigh = max(scope.memoryAllocatorHigh, len(*allocators))
	}
	headerBytes := uint(cap(scope.compatibleHeaders)) * uint(unsafe.Sizeof((*tableWriteLease)(nil)))
	directoryBytes := headerBytes + procedureBytes + publicCatalogMapFootprint(scope.memoryLeaseHigh) + publicCatalogMapFootprint(scope.memoryMaintenanceHigh) + publicCatalogMapFootprint(scope.memoryCheckHigh) + publicCatalogMapFootprint(scope.memoryInputHigh) + publicCatalogMapFootprint(scope.memoryAllocatorHigh)
	for _, states := range scope.checkStates {
		directoryBytes += max(uint(64), publicCatalogMapFootprint(len(states)))
	}
	scope.mu.Unlock()
	if owner == nil {
		tx.clearSchemaMemoryLocked()
		return
	}
	retained := make(map[*database]*schemaMemoryGraph)
	active := make(map[*database]*schemaMemoryGraph)
	tables := make(map[*table]bool)
	for _, p := range undo {
		if p.table != nil {
			tables[p.table] = true
		}
	}
	introductions := schemaMemoryIntroductionHeaders(undo, allocators)
	for t := range tables {
		db := t.schema
		if active[db] == nil {
			active[db] = new(schemaMemoryGraph)
		}
		captured, introduced := introductions[t]
		if !introduced {
			captured = captureSchemaMemoryActive(t)
		}
		if captured.detached {
			if retained[db] == nil {
				retained[db] = new(schemaMemoryGraph)
			}
			retained[db].object(unsafe.Pointer(t), schemaMemoryDefinition, uint(unsafe.Sizeof(*t)))
			retained[db].projection(captured.declaration, false)
			retained[db].merge(&captured.containers)
			retained[db].names(captured.names)
			retained[db].show(captured.show)
			for _, state := range captured.allocators {
				retained[db].allocatorState(state)
			}
		} else if introductions != nil {
			active[db].text(captured.declaration.name)
		} else {
			active[db].projection(captured.declaration, false)
			active[db].merge(&captured.containers)
			active[db].names(captured.names)
			active[db].show(captured.show)
			for _, state := range captured.allocators {
				active[db].allocatorState(state)
			}
		}
	}
	for _, p := range undo {
		db := p.database
		if p.table != nil {
			db = p.table.schema
		}
		if db == nil {
			continue
		}
		if retained[db] == nil {
			retained[db] = new(schemaMemoryGraph)
		}
		retained[db].projection(p, true)
	}
	if allocators != nil {
		for t, branch := range *allocators {
			if retained[t.schema] == nil {
				retained[t.schema] = new(schemaMemoryGraph)
			}
			retained[t.schema].allocator(branch)
		}
	}
	counts := make(map[*database]uint)
	for db, graph := range retained {
		if active[db] == nil {
			active[db] = new(schemaMemoryGraph)
		}
		counts[db] = graph.extra(active[db])
	}
	counts[owner] += uint(undoCapacity)*uint(unsafe.Sizeof(schemaProjection{})) + directoryBytes
	if inputs != nil {
		counts[owner] += uint(len(*inputs)) * uint(unsafe.Sizeof(tableWriteLease{}))
	}
	// The numeric accounting directory itself belongs to this same owner.
	counts[owner] += max(uint(64), publicCatalogMapFootprint(len(counts)))
	next := maps.Clone(counts)
	for db, before := range scope.memoryBytes {
		db.adjustMetadataMemory(before, counts[db])
		delete(counts, db)
	}
	for db, after := range counts {
		db.adjustMetadataMemory(0, after)
	}
	scope.memoryBytes = next
}
func (tx *TxContext) clearSchemaMemoryLocked() {
	for db, bytes := range tx.schemas.memoryBytes {
		db.adjustMetadataMemory(bytes, 0)
	}
	tx.schemas.memoryBytes = nil
}

// Cold schema/diagnostic accounting of the immutable data-only description.
func (g *schemaMemoryGraph) description(description *schemaTableDescription) {
	if description == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(description), schemaMemoryDefinition}
	if _, present := g.objects[key]; present {
		return
	}
	g.object(unsafe.Pointer(description), schemaMemoryDefinition, uint(unsafe.Sizeof(*description)))
	schemaMemoryVectorOf(g, description.columns)
	schemaMemoryMapOf(g, description.exact)
	schemaMemoryMapOf(g, description.folded)
	for _, column := range description.columns {
		g.text(column.physical)
		g.text(column.visible)
		g.value(column.value)
	}
}

// The permanent directory belongs to the current native database publication,
// not the using transaction's transient source/resource counter. This cold
// diagnostic visits only its own typed map containers and scalar name payloads;
// it never follows table, row, procedure or transaction graphs. Column/header
// payloads retain the existing table/original-journal owners above.
func (db *database) schemaDescriptionDirectoryMemory() uint {
	parent := db.legacyCatalog.Load()
	if parent == nil {
		return 0
	}
	directory := parent.descriptions.Load()
	if directory == nil {
		return 0
	}
	var owned, borrowed schemaMemoryGraph
	owned.object(unsafe.Pointer(&parent.descriptions), schemaMemoryDefinition, uint(unsafe.Sizeof(parent.descriptions)))
	owned.object(unsafe.Pointer(directory), schemaMemoryDefinition, uint(unsafe.Sizeof(*directory)))
	schemaMemoryMapOf(&owned, directory.exact)
	schemaMemoryMapOf(&owned, directory.names)
	schemaMemoryMapOf(&owned, directory.folded)
	schemaMemoryMapOf(&owned, directory.tables)
	schemaMemoryMapOf(&owned, directory.constraints)
	schemaMemoryMapOf(&owned, directory.procedures)
	for name := range directory.procedures {
		owned.text(name) // each accepted name owns its cloned scalar bytes
	}
	for name := range directory.exact {
		owned.text(name)
	}
	for t, name := range directory.names {
		owned.text(name)
		if original := t.schemaDescription.Load(); original != nil && original.owner.Load() != nil {
			// This exact captured name is still owned by its real original
			// schema journal. An uncertain detached base has no such owner.
			borrowed.text(name)
		}
	}
	for key, name := range directory.folded {
		owned.text(key)
		owned.text(name)
	}
	// Native namespace scalars remain borrowed from their original owner.
	for name := range parent.exact {
		borrowed.text(name)
	}
	for _, name := range parent.names {
		borrowed.text(name)
	}
	for key, name := range parent.folded {
		borrowed.text(key)
		borrowed.text(name)
	}
	return owned.extra(&borrowed)
}
