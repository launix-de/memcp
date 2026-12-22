/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"strings"

	"github.com/launix-de/memcp/scm"
)

// A nil name selects all declared keys. Physical indexes remain ordinary
// evictable access paths. Neither operation changes an enforcing declaration.
func (t *table) maintainIndexes(tx *TxContext, name *string, rebuild bool) int {
	if tx == nil || tx.transactionState == nil || tx.State != TxActive {
		panic("index maintenance requires an active transaction")
	}
	if t == nil || t.schema == nil || t.RuntimeOnly || t.ScopedSchema || sharedClusterDatabase(t.schema.Name) {
		panic("index maintenance requires a local stored table")
	}
	tx.readSchema(t.schema, schemaReadDefinitions, nil, nil)
	if tx.hasSchemaWriter(t.schema) || !t.committedAt(t.schema.catalogView().version) {
		panic("index maintenance requires committed definitions")
	}
	tx.requireDeclarationEndpoint(t, maintenanceAlter)
	read, input, finish := t.readDataContext(tx, scanAccess{})
	defer finish.release()
	// Validate the entire selection before installing any physical path.
	var keys []logicalIndexDeclaration
	for _, d := range t.LogicalIndexes {
		if name == nil || strings.EqualFold(d.Name, *name) {
			keys = append(keys, d)
		}
	}
	for _, k := range t.Unique {
		if !indexOwnsKey(t.LogicalIndexes, k.Id) && (name == nil || k.matchesName(*name)) {
			keys = append(keys, logicalIndexDeclaration{Name: k.Id, Columns: k.Cols})
		}
	}
	if name != nil && len(keys) != 1 {
		panic("unknown or ambiguous index: " + *name)
	}
	for _, d := range keys {
		for _, col := range d.Columns {
			if entry, ok := input.names.exact[col]; !ok || entry.computed {
				panic("index maintenance requires stored columns: " + col)
			}
		}
	}
	ctx := scanQueryContext(read, context.Background())
	for _, shard := range input.topology.shards {
		if shard == nil {
			continue
		}
		func() {
			access := shard.GetRead(read, false)
			defer access.Release()
			for _, d := range keys {
				if err := ctx.Err(); err != nil {
					panic(err)
				}
				access.shard.maintainIndex(read, input, d, rebuild)
			}
		}()
	}
	if t.topology.Load() != input.topology {
		panic("index maintenance topology changed; retry")
	}
	return len(keys)
}

func (s *storageShard) maintainIndex(tx *TxContext, input nativeTableInput, d logicalIndexDeclaration, rebuild bool) {
	initial := s.initializedColumnInput(input)
	n := len(d.Columns)
	candidate := &StorageIndex{t: s, columnInput: initial, Cols: d.Columns,
		ColOrder: make([]func(scm.Scmer, scm.Scmer) bool, n), ColOrderMeta: make([]string, n)}
	for i, c := range d.Columns {
		s.getColumnStorageInput(c, false, initial, tx)
		order, meta := canonicalColumnOrder(input, c, len(d.Descending) > 0 && d.Descending[i])
		candidate.ColOrder[i], candidate.ColOrderMeta[i] = scm.OrderRelationLess(order), meta
	}
	// Match complete key definitions, including direction and collation. A
	// covering prefix or an expression index may belong to a different name.
	idx := func() *StorageIndex {
		s.mu.RLock()
		defer s.mu.RUnlock()
		idx := func() *StorageIndex {
			s.indexMutex.Lock()
			defer s.indexMutex.Unlock()
			for _, old := range s.Indexes {
				if len(old.Cols) == n && indexDefinitionPrefix(candidate, old) {
					return old
				}
			}
			s.Indexes = append(s.Indexes, candidate)
			return candidate
		}()
		cols := idx.buildGetters(tx, nil, input)
		defer releaseIndexGetters(cols)
		idx.mu.Lock()
		defer idx.mu.Unlock()
		old := idx.baseState
		if rebuild || old == nil || !old.active {
			idx.buildIndex(cols, tx, input)
		} else {
			// The compressed main permutation is immutable. Repack the mutable
			// B-tree into a fresh generation without touching in-flight readers.
			next := &storageIndexState{mainIndexes: old.mainIndexes, mainIndexPositions: old.mainIndexPositions,
				minVals: old.minVals, maxVals: old.maxVals, collationKeyFns: old.collationKeyFns,
				collationKeyReverse: old.collationKeyReverse, directDelta: old.directDelta,
				precomputedDelta: old.precomputedDelta, active: true}
			idx.buildDeltaIndex(next, cols)
			idx.baseState = next
		}
		return idx
	}()
	GlobalCache.AddItem(idx, int64(idx.ComputeSize()), TypeIndex, indexCleanup, indexLastUsed, indexGetScore)
}
