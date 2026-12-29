/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/launix-de/memcp/scm"
)

// A low-priority rebuild never queues for publication ahead of a writer.
// The budget belongs to the entire selection. Charge only contention, not
// sorting, loading or catching up. The serial owner is the only consumer.
type indexMaintenanceWait struct {
	ctx       context.Context
	remaining time.Duration
}

func (w *indexMaintenanceWait) readLock(mu *sync.RWMutex) {
	if w == nil {
		mu.RLock()
		return
	}
	w.acquire(mu.TryRLock, mu.RUnlock)
}

func (w *indexMaintenanceWait) writeLock(mu *sync.RWMutex) {
	if w == nil {
		mu.Lock()
		return
	}
	w.acquire(mu.TryLock, mu.Unlock)
}

const indexWaitExpired = "index maintenance lock wait expired"

func (w *indexMaintenanceWait) acquire(attempt func() bool, release func()) {
	if err := w.ctx.Err(); err != nil {
		panic(err)
	}
	if attempt() {
		return
	}
	if w.remaining == 0 {
		panic(indexWaitExpired)
	}
	start := time.Now()
	// A low-priority caller cannot join the mutex queue without delaying
	// foreground writes. Retry outside all locks. Shorten the final delays to
	// keep checking availability before the deadline, even for short budgets.
	pause := time.Millisecond
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-w.ctx.Done():
			panic(w.ctx.Err())
		case <-timer.C:
		}
		if err := w.ctx.Err(); err != nil {
			panic(err)
		}
		if time.Since(start) >= w.remaining {
			panic(indexWaitExpired)
		}
		if attempt() {
			elapsed := time.Since(start)
			if elapsed >= w.remaining {
				release()
				panic(indexWaitExpired)
			}
			w.remaining -= elapsed
			return
		}
		left := w.remaining - time.Since(start)
		timer.Reset(min(pause, left, max(time.Microsecond, left/2)))
		pause = min(20*time.Millisecond, 2*pause)
	}
}

// A nil name selects all declared keys. Physical indexes remain ordinary
// evictable access paths. Neither operation changes an enforcing declaration.
func (t *table) maintainIndexes(tx *TxContext, name *string, rebuild bool, wait *indexMaintenanceWait) int {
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
			access := shard.getRead(read, shardReadOptions{indexWait: wait})
			defer access.Release()
			for _, d := range keys {
				if err := ctx.Err(); err != nil {
					panic(err)
				}
				access.shard.maintainIndex(read, input, d, rebuild, wait)
			}
		}()
	}
	if t.topology.Load() != input.topology {
		panic("index maintenance topology changed; retry")
	}
	return len(keys)
}

// The index builder captures its getters later under the shard read lock.
// An initialized column already supplies its own main storage to that capture.
func (s *storageShard) prepareMaintenanceColumn(name string, initial *nativeColumnInitialInput, tx *TxContext, wait *indexMaintenanceWait) {
	if initial != nil {
		if _, ok := initial.fields[name]; ok {
			return
		}
	}
	wait.readLock(&s.mu)
	cs, present := s.columns[name]
	s.mu.RUnlock()
	if !present || cs == nil || s.needsRuntimeAttach(name, cs) {
		s.resolveUnloadedColumn(name, cs, present, tx, wait)
	}
}

func (s *storageShard) maintainIndex(tx *TxContext, input nativeTableInput, d logicalIndexDeclaration, rebuild bool, wait *indexMaintenanceWait) {
	initial := s.initializedColumnInput(input)
	n := len(d.Columns)
	candidate := &StorageIndex{t: s, columnInput: initial, Cols: d.Columns,
		ColOrder: make([]func(scm.Scmer, scm.Scmer) bool, n), ColOrderMeta: make([]string, n)}
	for i, c := range d.Columns {
		s.prepareMaintenanceColumn(c, initial, tx, wait)
		order, meta := canonicalColumnOrder(input, c, len(d.Descending) > 0 && d.Descending[i])
		candidate.ColOrder[i], candidate.ColOrderMeta[i] = scm.OrderRelationLess(order), meta
	}
	// Match complete key definitions, including direction and collation. A
	// covering prefix or an expression index may belong to a different name.
	idx := func() *StorageIndex {
		if wait == nil {
			s.mu.RLock()
			s.indexMutex.Lock()
		} else {
			wait.acquire(func() bool {
				if !s.mu.TryRLock() {
					return false
				}
				if s.indexMutex.TryLock() {
					return true
				}
				s.mu.RUnlock()
				return false
			}, func() { s.indexMutex.Unlock(); s.mu.RUnlock() })
		}
		defer s.mu.RUnlock()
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
	next := idx.prepareMaintenance(tx, input, rebuild, wait)
	size := idx.generationSize(next)
	for {
		if err := ctx.Err(); err != nil {
			panic(err)
		}
		extent, added := idx.catchUpMaintenance(next, wait)
		size += added
		if idx.publishMaintenance(ctx, input, next, extent, size, wait) {
			break
		}
	}
}

// The caller pins the stored column definitions, main extent and topology.
// Only immutable permutations and bounds are shared with an older generation.
func (idx *StorageIndex) prepareMaintenance(tx *TxContext, input nativeTableInput, rebuild bool, wait *indexMaintenanceWait) *storageIndexState {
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
			wait.readLock(&idx.t.mu)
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
func (idx *StorageIndex) catchUpMaintenance(next *storageIndexState, wait *indexMaintenanceWait) (*deltaStorage, uint) {
	s := idx.t
	slots := make(map[string]int, len(idx.Cols))
	wait.readLock(&s.mu)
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
func (idx *StorageIndex) publishMaintenance(ctx context.Context, input nativeTableInput, next *storageIndexState, extent *deltaStorage, size uint, wait *indexMaintenanceWait) bool {
	// The absolute registration must precede every later writer's byte
	// increment. Queue it in publication order and let the cache owner
	// examine the index only after unlock, just like other cache owners.
	if wait == nil {
		idx.mu.Lock()
	} else {
		wait.acquire(idx.mu.TryLock, idx.mu.Unlock)
	}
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
