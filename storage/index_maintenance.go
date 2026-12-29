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
	ctx := scanQueryContext(tx, context.Background())
	next := idx.prepareMaintenance(tx, input, rebuild)
	size := idx.generationSize(next)
	for {
		if err := ctx.Err(); err != nil {
			panic(err)
		}
		extent, added := idx.catchUpMaintenance(next)
		size += added
		if idx.publishMaintenance(ctx, input, next, extent, size) {
			break
		}
	}
}

// The caller pins the stored column definitions, main extent and topology.
// Only immutable permutations and bounds are shared with an older generation.
func (idx *StorageIndex) prepareMaintenance(tx *TxContext, input nativeTableInput, rebuild bool) *storageIndexState {
	next := &storageIndexState{directDelta: true, active: true}
	if !rebuild {
		func() {
			idx.mu.Lock()
			defer idx.mu.Unlock()
			if old := idx.baseState; old != nil && old.active && old.directDelta {
				next.mainIndexes, next.mainIndexPositions = old.mainIndexes, old.mainIndexPositions
				next.minVals, next.maxVals = old.minVals, old.maxVals
				next.collationKeyFns, next.collationKeyReverse = old.collationKeyFns, old.collationKeyReverse
			} else {
				rebuild = true
			}
		}()
	}
	if rebuild {
		cols := func() []colGetter {
			idx.t.mu.RLock()
			defer idx.t.mu.RUnlock()
			return idx.buildGetters(tx, nil, input)
		}()
		defer releaseIndexGetters(cols)
		idx.buildMainOrder(next, cols, tx, input)
	}
	idx.initDeltaTree(next)
	return next
}

// The B-tree contains exactly one entry per physical delta row, even for
// duplicate keys and rolled-back inserts. Its length is our append cursor.
func (idx *StorageIndex) catchUpMaintenance(next *storageIndexState) (*deltaStorage, uint) {
	s := idx.t
	slots := make(map[string]int, len(idx.Cols))
	s.mu.RLock()
	extent := s.insertRows.Load()
	for _, col := range idx.Cols {
		if slot, ok := s.deltaColumns[col]; ok {
			slots[col] = slot
		}
	}
	s.mu.RUnlock()
	next.buildSlots = slots
	if extent == nil {
		return nil, 0
	}
	first := next.deltaBtree.Len()
	return extent, idx.appendIndexRows(next, nil, extent.rows[first:], first)
}

// Writers publish their row extent before inserting into each registered
// index, holding the shard writer lock through the last insertion. A changed
// pointer requires another capture under the shard read lock. Otherwise a
// later writer must acquire idx.mu and will append to the new generation.
func (idx *StorageIndex) publishMaintenance(ctx context.Context, input nativeTableInput, next *storageIndexState, extent *deltaStorage, size uint) bool {
	// The absolute registration must precede every later writer's byte
	// increment. Queue it in publication order and let the cache owner
	// examine the index only after unlock, just like other cache owners.
	idx.mu.Lock()
	var finish func()
	defer func() {
		idx.mu.Unlock()
		if finish != nil {
			finish()
		}
	}()
	if err := ctx.Err(); err != nil {
		panic(err)
	}
	if idx.t.t.topology.Load() != input.topology {
		panic("index maintenance topology changed; retry")
	}
	if idx.t.insertRows.Load() != extent {
		return false
	}
	var ok bool
	finish, ok = GlobalCache.enqueueIndexLocked(idx, size)
	if !ok {
		return false
	}
	next.buildSlots = nil
	idx.baseState = next
	return true
}
