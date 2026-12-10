/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

// A cold schema publisher freezes these logical fields with the SAME declaration
// vector. It is descriptive data, never an input or a mutation capability.
type schemaMetadataHeader struct {
	name, collation, charset, comment string
	mode                              PersistencyMode
	unique                            []uniqueKey
	foreign                           []foreignKey
}

func (t *table) schemaMetadataHeader() *schemaMetadataHeader {
	return &schemaMetadataHeader{name: t.Name, collation: t.Collation, charset: t.Charset,
		comment: t.Comment, mode: t.PersistencyMode, unique: metadataUniqueHeaders(t.Unique),
		foreign: metadataForeignHeaders(t.Foreign)}
}

func metadataUniqueHeaders(keys []uniqueKey) []uniqueKey {
	result := append([]uniqueKey(nil), keys...)
	for i := range result {
		result[i].Cols = append([]string(nil), keys[i].Cols...)
	}
	return result
}

// Full SHOW needs only scalar declaration fields, not scoped child/input roots.
func metadataForeignHeaders(foreign []foreignKey) []foreignKey {
	result := append([]foreignKey(nil), foreign...)
	for i := range result {
		result[i].scopedLifetime = nil
		result[i].Cols1 = append([]string(nil), foreign[i].Cols1...)
		result[i].Cols2 = append([]string(nil), foreign[i].Cols2...)
	}
	return result
}

// This PRIVATE native publication root shares the original schema undo graph;
// it is never inserted into a captured pure schemaTableDescriptionInput.
// Its independent retain covers ownerless uncertain publications after undo drain.
type schemaAcceptedMetadata struct {
	show     *tableShowColumnsSnapshot
	triggers []TriggerDescription
}

func newSchemaAcceptedMetadata(before *schemaProjection) *schemaAcceptedMetadata {
	image := &schemaAcceptedMetadata{show: before.showColumns, triggers: before.triggers}
	retainSchemaTriggerDefinitions(before.table.schema, image.triggers)
	return image
}

func (publication *schemaDescriptionPublication) releaseAcceptedMetadata() {
	if image := publication.accepted.Swap(nil); image != nil {
		releaseSchemaTriggerDefinitions(publication.table.schema, image.triggers)
	}
	publication.metadata.Store(nil)
}

func (publication *schemaDescriptionPublication) ownedMetadata(tx *TxContext) bool {
	return tx != nil && tx.transactionState != nil && tx.State == TxActive &&
		publication.owner.Load() == tx.transactionState
}

// Native source/input paths keep declarationMetadataForTx, including expectedBase
// and scoped layouts. Only metadata API callers use this accepted-cut selector.
func (t *table) descriptiveMetadataForTx(tx *TxContext) *tableShowColumnsSnapshot {
	return t.acceptedSchemaMetadata(tx, func() *tableShowColumnsSnapshot { return t.declarationMetadataForTx(tx, nil) })
}

// The caller retains its EXISTING native read/admission contract. Raw Constraints
// and full diagnostic metadata did not acquire the stronger declaration input;
// guarded metadata APIs still do. Only the accepted-cut selection is shared.
func (t *table) acceptedSchemaMetadata(tx *TxContext, read func() *tableShowColumnsSnapshot) *tableShowColumnsSnapshot {
	for {
		publication := t.schemaDescription.Load()
		working := read()
		if t.schemaDescription.Load() != publication {
			continue
		}
		if publication == nil {
			// A complete BEGIN/edit/ROLLBACK can take publication nil->p->nil
			// during read(). Compare the ACTUAL returned semantic cut, not only
			// the publication pointer. Statistics-only wrappers keep these roots.
			if tx != nil && tx.scopedRelationLayout(t) != nil {
				return working
			}
			current := t.catalogVisibleMetadata()
			if working == current {
				return working
			}
			if working != nil && current != nil && working.metadata.declarations == current.metadata.declarations &&
				working.metadata.columnNames == current.metadata.columnNames && working.metadata.header == current.metadata.header {
				return working
			}
			continue
		}
		if publication.ownedMetadata(tx) {
			return working
		}
		accepted := publication.metadata.Load()
		if t.schemaDescription.Load() != publication {
			continue
		}
		if accepted != nil {
			return accepted
		}
		if image := publication.accepted.Load(); image != nil && image.show == nil && t.schemaDescription.Load() == publication {
			panic("schema metadata lost its captured declaration publication")
		}
		// Detachment may clear the image before this reader rechecks its publication.
		// Retry that exact owner; never fall through to a pending working header.
	}
}

// Caller owns table.mu. Runtime program collection, native header borrowing and
// persistedDeclaration deliberately keep visibleTriggerDescriptionsLocked.
func (t *table) descriptiveTriggerHeadersLocked(tx *TxContext) []TriggerDescription {
	for {
		publication := t.schemaDescription.Load()
		if publication == nil || publication.ownedMetadata(tx) {
			return t.visibleTriggerDescriptionsLocked(tx)
		}
		image := publication.accepted.Load()
		if t.schemaDescription.Load() != publication {
			continue
		}
		if image != nil {
			return t.visibleDescriptiveTriggerHeaders(acceptedTriggerHeaders(image.triggers, t.Triggers), tx)
		}
	}
}

// The original independent publication already owns table.mu and schemas.mu.
// Apply its actual SLOT delta to the accepted image, not to a later working undo.
func (publication *schemaDescriptionPublication) reconcileAcceptedTriggerMetadata(db *database, old, next *TriggerDescription) {
	for {
		current := publication.accepted.Load()
		if current == nil {
			return
		}
		headers := append([]TriggerDescription(nil), current.triggers...)
		if old != nil {
			for i, header := range headers {
				if old.undoSlot != nil && header.undoSlot == old.undoSlot {
					copy(headers[i:], headers[i+1:])
					headers = headers[:len(headers)-1]
					break
				}
			}
		}
		if next != nil {
			i := len(headers)
			for j, header := range headers {
				if header.Priority > next.Priority {
					i = j
					break
				}
			}
			headers = append(headers, TriggerDescription{})
			copy(headers[i+1:], headers[i:])
			headers[i] = *next
		}
		image := &schemaAcceptedMetadata{show: current.show, triggers: headers}
		retainSchemaTriggerDefinitions(db, image.triggers)
		if publication.accepted.CompareAndSwap(current, image) {
			releaseSchemaTriggerDefinitions(db, current.triggers)
			return
		}
		// Exact native finalization may detach an ownerless image independently.
		// Never resurrect that detached root or leak this attempted source retain.
		releaseSchemaTriggerDefinitions(db, image.triggers)
	}
}

// One column is borrowed from an immutable publication. No mutable column field
// or native initializer is read while composing this metadata-only view.
type schemaMetadataColumn struct {
	snapshot *tableShowColumnsSnapshot
	ordinal  int
}

func metadataColumnSame(base *tableShowColumnsSnapshot, i int, current *tableShowColumnsSnapshot, j int) bool {
	left, right := base.metadata.description.columns[i], current.metadata.description.columns[j]
	a, b := base.metadata.columnNames.exact[left.physical], current.metadata.columnNames.exact[right.physical]
	return left.physical == right.physical && left.visible == right.visible &&
		base.metadata.columnNames.declarations[i] == current.metadata.columnNames.declarations[j] &&
		a.name == b.name && a.computed == b.computed && a.computation == b.computation
}

// Schema fields always come from accepted; independently refreshed statistics
// may be borrowed only for the SAME actual frozen column binding.
func acceptedMetadataRow(base scm.Scmer, statistics scm.Scmer) scm.Scmer {
	if base == statistics {
		return base
	}
	fields := append([]scm.Scmer(nil), base.Slice()...)
	stats := statistics.Slice()
	for i := 0; i < len(fields); i += 2 {
		if !columnDescriptionStatistic(fields[i].String()) {
			continue
		}
		for j := 0; j < len(stats); j += 2 {
			if fields[i] == stats[j] {
				fields[i+1] = stats[j+1]
				break
			}
		}
	}
	return scm.NewSlice(fields)
}

// Cold publisher only: accepted logical fields and CURRENT runtime fields use
// the existing schema-description order. Names/rows/ordinals are built together.
func composeAcceptedMetadata(base, current *tableShowColumnsSnapshot) *tableShowColumnsSnapshot {
	if base == nil || current == nil || base == current {
		return base
	}
	if base.metadata == nil || current.metadata == nil || base.metadata.description == nil || current.metadata.description == nil {
		return base
	}
	logical := make([]schemaMetadataColumn, 0, len(base.metadata.description.columns))
	for i, column := range base.metadata.description.columns {
		if !column.runtime {
			logical = append(logical, schemaMetadataColumn{base, i})
		}
	}
	selected := make([]schemaMetadataColumn, 0, len(logical)+len(current.metadata.description.columns))
	next := 0
	for i, column := range current.metadata.description.columns {
		if column.runtime {
			selected = append(selected, schemaMetadataColumn{current, i})
		} else if next < len(logical) {
			selected = append(selected, logical[next])
			next++
		}
	}
	selected = append(selected, logical[next:]...)
	names := &tableColumnNamesSnapshot{exact: make(map[string]tableColumnName), visible: make(map[string]tableColumnName), folded: make(map[string]tableColumnName)}
	rows := make([]scm.Scmer, len(selected))
	columns := &tableShowColumnsMetadata{names: make([]string, len(selected)), distinctEstimates: make([]uint64, len(selected)), rawDistinctEstimates: make([]uint64, len(selected)), plannerStatistics: make([]*columnPlannerStatistics, len(selected))}
	description := &schemaTableDescription{columns: make([]schemaColumnDescription, len(selected)), exact: make(map[string]int), folded: make(map[string]int)}
	for i, pick := range selected {
		source, ordinal := pick.snapshot, pick.ordinal
		column := source.metadata.description.columns[ordinal]
		entry := source.metadata.columnNames.exact[column.physical]
		rows[i] = source.metadata.columnRows.Slice()[ordinal]
		statsSource, statsOrdinal := source, ordinal
		if source == base {
			if actual, found := current.metadata.columnNames.exact[column.physical]; found && metadataColumnSame(base, ordinal, current, actual.ordinal) {
				rows[i] = acceptedMetadataRow(rows[i], current.metadata.columnRows.Slice()[actual.ordinal])
				statsSource, statsOrdinal = current, actual.ordinal
			}
		}
		entry.ordinal = i
		names.declarations = append(names.declarations, source.metadata.columnNames.declarations[ordinal])
		names.exact[column.physical], names.visible[column.visible] = entry, entry
		if _, found := names.folded[scm.CaseFoldKey(column.visible)]; !found {
			names.folded[scm.CaseFoldKey(column.visible)] = entry
		}
		names.hasDeclaredComputations = names.hasDeclaredComputations || entry.computed
		description.columns[i] = column
		columns.names[i] = column.visible
		if info := statsSource.metadata.columns; info != nil {
			columns.distinctEstimates[i] = info.distinctEstimates[statsOrdinal]
			if statsOrdinal < len(info.rawDistinctEstimates) {
				columns.rawDistinctEstimates[i] = info.rawDistinctEstimates[statsOrdinal]
			}
			columns.plannerStatistics[i] = info.plannerStatistics[statsOrdinal]
		}
	}
	description.index()
	metadata := *base.metadata
	metadata.columnNames, metadata.columnRows, metadata.columns, metadata.description = names, scm.NewSlice(rows), columns, description
	metadata.declarations = buildTableDeclarations(metadata.columnRows, metadata.constraints)
	metadata.statistics = current.metadata.statistics
	result := *base
	result.metadata, result.value, result.rowEstimate = &metadata, metadata.columnRows, current.rowEstimate
	return &result
}

// No reader constructs the view or scans undo. Every cold declaration/runtime
// and statistics publisher carries its actual current frozen snapshot here.
func (t *table) publishSchemaMetadata() {
	for {
		publication := t.schemaDescription.Load()
		if publication == nil {
			return
		}
		image := publication.accepted.Load()
		if image == nil {
			return
		}
		previous := publication.metadata.Load()
		current := t.showColumnsSnapshot.Load()
		composed := composeAcceptedMetadata(image.show, current)
		if t.schemaDescription.Load() != publication || publication.accepted.Load() != image {
			continue
		}
		if t.showColumnsSnapshot.Load() != current {
			continue
		}
		if publication.metadata.CompareAndSwap(previous, composed) {
			if t.schemaDescription.Load() != publication {
				publication.metadata.CompareAndSwap(composed, nil)
				return
			}
			if publication.accepted.Load() == image && t.showColumnsSnapshot.Load() == current {
				return
			}
		}
	}
}

func (g *schemaMemoryGraph) acceptedMetadata(image *schemaAcceptedMetadata) {
	if image == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(image), schemaMemoryDefinition}
	if _, seen := g.objects[key]; seen {
		return
	}
	g.object(unsafe.Pointer(image), schemaMemoryDefinition, uint(unsafe.Sizeof(*image)))
	g.show(image.show)
	g.projection(schemaProjection{triggers: image.triggers}, true)
}

// Keep the declaration header charged with its existing immutable SHOW packet.
func (g *schemaMemoryGraph) metadataHeader(header *schemaMetadataHeader) {
	if header == nil {
		return
	}
	key := schemaMemoryObject{unsafe.Pointer(header), schemaMemoryDefinition}
	if _, seen := g.objects[key]; seen {
		return
	}
	g.object(unsafe.Pointer(header), schemaMemoryDefinition, uint(unsafe.Sizeof(*header)))
	g.projection(schemaProjection{name: header.name, collation: header.collation, charset: header.charset, comment: header.comment, unique: header.unique, foreign: header.foreign}, true)
}

// Full SHOW uses compatible frozen advisory estimates from the selected metadata
// columns; it does not seek a pending mutable declaration in t.Columns.
func plannerDistinctForMetadata(snapshot *tableShowColumnsSnapshot, columns []string, rowEstimate uint) (float64, float64, string) {
	if snapshot == nil || snapshot.metadata == nil || snapshot.metadata.columns == nil || len(columns) == 0 {
		return 0, 0, "unknown"
	}
	estimate, confidence := 1.0, 1.0
	for _, name := range columns {
		entry, found := snapshot.metadata.columnNames.exact[name]
		if !found {
			return 0, 0, "unknown"
		}
		stats := snapshot.metadata.columns.plannerStatistics[entry.ordinal]
		distinct := uint64(0)
		if entry.ordinal < len(snapshot.metadata.columns.rawDistinctEstimates) {
			distinct = snapshot.metadata.columns.rawDistinctEstimates[entry.ordinal]
		}
		if stats == nil || distinct == 0 {
			return 0, 0, "unknown"
		}
		estimate *= float64(distinct)
		confidence *= stats.Confidence
	}
	if estimate > float64(rowEstimate) {
		estimate = float64(rowEstimate)
	}
	return estimate, confidence, "rebuild_independence"
}

// Both sources are priority-ordered. Stable merge preserves the existing
// schemaRestoreTriggers ordering (accepted logical headers before runtime ties).
func acceptedTriggerHeaders(accepted, current []TriggerDescription) []TriggerDescription {
	runtime := make([]TriggerDescription, 0)
	for _, header := range current {
		if schemaRuntimeTrigger(header) {
			runtime = append(runtime, header)
		}
	}
	result := make([]TriggerDescription, 0, len(accepted)+len(runtime))
	i, j := 0, 0
	for i < len(accepted) && j < len(runtime) {
		if accepted[i].Priority <= runtime[j].Priority {
			result = append(result, accepted[i])
			i++
		} else {
			result = append(result, runtime[j])
			j++
		}
	}
	result = append(result, accepted[i:]...)
	return append(result, runtime[j:]...)
}

// Preserve the legacy replay visibility rule for an accepted native image too;
// the current schema publication itself does not manufacture historical heads.
func (t *table) visibleDescriptiveTriggerHeaders(headers []TriggerDescription, tx *TxContext) []TriggerDescription {
	result := make([]TriggerDescription, 0, len(headers))
	for _, header := range headers {
		if header.Timing.isStatement() {
			definition := header.statementDefinition.visible(t.schema, tx)
			if definition == nil {
				continue
			}
			header = definition.triggerHeader()
		}
		result = append(result, header)
	}
	return result
}

// Only container allocations newly owned by a prepared header are transferred;
// scalar text remains borrowed from its native declarations.
func metadataHeaderContainerBytes(header *schemaMetadataHeader) uint {
	if header == nil {
		return 0
	}
	bytes := uint(unsafe.Sizeof(*header)) + uint(cap(header.unique))*uint(unsafe.Sizeof(uniqueKey{})) + uint(cap(header.foreign))*uint(unsafe.Sizeof(foreignKey{}))
	for _, key := range header.unique {
		bytes += uint(cap(key.Cols)) * uint(unsafe.Sizeof(""))
	}
	for _, fk := range header.foreign {
		bytes += uint(cap(fk.Cols1)+cap(fk.Cols2)) * uint(unsafe.Sizeof(""))
	}
	return bytes
}
