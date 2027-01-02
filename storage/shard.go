/*
Copyright (C) 2023-2027  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "fmt"
import "math"
import "sync"
import "time"
import "weak"
import "slices"
import "unsafe"
import "context"
import "reflect"
import "runtime"
import "strings"
import "sync/atomic"
import "encoding/json"
import "encoding/binary"
import "github.com/google/uuid"
import "github.com/carli2/hybridsort"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/NonLockingReadMap"
import "github.com/launix-de/memcp/storage/mosi"
import "github.com/launix-de/go-mysqlstack/sqldb"

type storageShard struct {
	// Weak lookup only: index hooks own and account for retained posting memory.
	// Keys are generation-owned source columns; rebuilds start a fresh registry.
	bigramIndexes sync.Map // weak source identity -> weak.Pointer[bigramIndex]
	// Immutable feedback cells; only whole-shard completions publish via CAS.
	filterFeedback filterFeedbackCache
	t              *table
	uuid           uuid.UUID // uuid.String()
	// catalogHome is immutable before publication for system_schema shards.
	// Rebuild successors inherit physical placement; ordinary shards persist
	// through their table.
	catalogHome *database
	// catalogOwner is the immutable logical tenant, independently of storage.
	catalogOwner string
	// Version of the persisted catalog base. Pre-v3 shards lack runtime_identity
	// and revision; pre-v5 databases lack incarnation. Deltas use current columns.
	catalogVersion int
	// A private rebuild/import generation has no published MOSI resource yet.
	catalogPrivate        atomic.Bool
	catalogNamespaceReady atomic.Bool
	// catalogDurable requests synced column files from the next rebuild of a
	// system_schema shard, matching the durability of its schema.json commit.
	catalogDurable bool
	// MOSI authority is forwarded together with rebuild successors.
	coherence      atomic.Pointer[replicaCell]
	localMutations atomic.Pointer[mosi.State] // standalone native mutation admission, shared by rebuild generations
	// Immutable query-local remote-stub routing, initialized before use.
	// Runtime-only; never copied to rebuild successors or historical generations.
	scanTarget atomic.Pointer[shardScanTarget]
	// main storage
	main_count uint32 // size of main storage
	// plannerMainRows and plannerDeltaRows publish only row counts. They may be
	// read without mu by the compiler and by ensureMainCount. Writers update
	// these counters under mu together with main_count.
	plannerMainRows   atomic.Uint32
	plannerDeltaRows  atomic.Uint64
	pendingInsertRows atomic.Int64 // free-routing reservations, one charge/release per batch
	// columns, deltaColumns and Indexes are shard-local
	// internals guarded by mu. Code outside this file
	// must treat s.mu as the only authority for shard-local state and must not
	// read Go maps here lock-free.
	columns map[string]ColumnStorage
	// Published alongside temp-column size accounting, under mu. Eviction uses
	// these exclusive per-shard portions without blocking on a computing column.
	tempColumnBytes map[*column]int64
	// delta storage
	deltaColumns map[string]int
	insertRows   atomic.Pointer[deltaStorage]        // immutable published slice header; append-only rows
	deletions    NonLockingReadMap.NonBlockingBitMap // items removed from main or inserts (based on main_count + i)
	// rollbackProtected keeps transaction-owned tombstones in a rebuild so a
	// later rollback or ACID commit can still change successor visibility.
	// Their UNIQUE keys remain reserved against competing DML. Guarded by mu.
	rollbackProtected NonLockingReadMap.NonBlockingBitMap
	writeOwners       map[uint64]uint32  // goroutine-local write ownership marker
	writeOwnMu        sync.Mutex         // guards writeOwners
	logfile           PersistenceLogfile // only in safe mode
	walNeedsDecision  atomic.Bool        // this generation may replay coordinator-qualified WAL
	// mu protects shard-local topology/runtime state:
	//   - columns / deltaColumns and delta publication by writers
	//   - Indexes
	//   - lazy-load attach state and next-shard dual-write publication helpers
	// Reads take RLock snapshots; mutations, log replay, rebuild publish and
	// repartition dual-write state updates take Lock.
	mu   sync.RWMutex
	next atomic.Pointer[storageShard] // rebuild successor published lock-free to concurrent writers
	// nextReady separates rebuild publication from direct maintenance forwarding.
	// While false, writers only mutate this shard; rebuild catches up from the
	// appended delta rows and pending delete recids before setting it true.
	nextReady             atomic.Bool
	nextPendingDeletes    []uint32                  // guarded by mu
	nextPendingVisibility []pendingVisibilityChange // same source publication owner
	// nextTranslation maps old recids on this shard to recids on the current
	// rebuild successor. Snapshot rows are installed during rebuild setup; delta
	// inserts extend the same map as they are mirrored into next.
	nextTranslationMu sync.RWMutex
	nextTranslation   map[uint32]uint32
	// indexes
	Indexes    []*StorageIndex // sorted keys
	indexMutex sync.Mutex

	// lazy-loading/shared-resource state
	srState      atomic.Uint32
	lastAccessed uint64 // UnixNano, atomic; updated on GetRead/GetExclusive for LRU eviction
	// GetRead leases retain the column directory through preparation and use.
	// The first lease synchronizes with eviction under mu; further leases and
	// releases are atomic. Cleanup checks the count while owning mu exclusively.
	// This is eviction lifetime ownership, not row synchronization or a query
	// snapshot: existing column/read-lock protocols still protect row access.
	// Scan and prepared RecMap operators retain once per shard/batch. Explicit
	// $recmap_call point access and remaining SQL projections still retain per
	// invocation. Exact nested scalar source windows with unconditional payload
	// demand use the batch mapper only after native window selection. The count is never persisted.
	cacheReaders atomic.Int32

	// Repartition generation tracking. Counters are atomic; generation points to
	// the immutable topology owning this shard and changes only on publication.
	activeScanners        atomic.Int32
	activeTransactions    atomic.Int32
	hasRowIntents         atomic.Bool // generation-local fast negative for ordinary writers
	prepared              atomic.Pointer[acidPreparation]
	overlays              sync.Map      // native transaction owners, one entry on first mutation
	visibilityProjections sync.Map      // non-owning native masks; never journals/participants
	visibilityIdentity    atomic.Uint64 // local input identity, including separate imported snapshots
	// Search only: open journals are strongly owned by transactionState.shards
	// and their existing generation pins, including imported native participants.
	// Those owners retain the Source -> Next chain until decision. A successor
	// must not itself retain completed transactions or retired source payloads.
	rebuildSource weak.Pointer[storageShard]
	generation    atomic.Pointer[tableShardTopology]

	// guards RemoveFromDisk against double execution (finalizer + explicit cleanup)
	cleanupOnce sync.Once
}

func (s *storageShard) beginTransactionUse() {
	if s.t != nil {
		s.t.pendingCacheMutations.Add(1)
	}
	s.activeTransactions.Add(1)
}

func (s *storageShard) endTransactionUse() {
	remaining := s.activeTransactions.Add(-1)
	if s.t != nil {
		s.t.pendingCacheMutations.Add(-1)
	}
	if remaining != 0 {
		return
	}
	s.t.signalTransactionDrain()
}

func (s *storageShard) loadNext() *storageShard {
	return s.next.Load()
}

func (s *storageShard) storeNext(next *storageShard) {
	s.next.Store(next)
}

func (s *storageShard) clearNext(next *storageShard) {
	s.next.CompareAndSwap(next, nil)
}

// nextForMaintenanceLocked returns a completed rebuild successor. While the
// successor is still being built, deleted recids are buffered on the source
// shard and inserts remain discoverable in its append-only delta suffix.
// Caller must hold s.mu.Lock().
func (s *storageShard) nextForMaintenanceLocked(deletedRecid *uint32) *storageShard {
	next := s.loadNext()
	if next == nil {
		return nil
	}
	if s.nextReady.Load() {
		return next
	}
	if deletedRecid != nil {
		s.nextPendingDeletes = append(s.nextPendingDeletes, *deletedRecid)
	}
	return nil
}

// syncNextVisibilityLocked mirrors the final visibility of one source recid
// when transaction commit/rollback changes it after the rebuild snapshot. A
// successor applies its own masks only for rows actually covered by its journal.
// heldByCaller describes actual write-lock ownership independently from that
// membership, so ACID's prelocked successors are never locked recursively.
// Caller must hold s.mu.Lock().
func (s *storageShard) syncNextVisibilityLocked(oldRecid uint32, trackedByTx map[*storageShard]struct{}, currentTx *TxContext, persist bool, heldByCaller map[*storageShard]uint32) {
	current := s
	currentRecid := oldRecid
	currentOwned := false
	// The caller owns the source lock. Each completed hop transfers the newly
	// acquired lock here until the next hop or function exit.
	defer func() {
		if currentOwned {
			current.mu.Unlock()
		}
	}()
	for {
		next := current.loadNext()
		if next == nil {
			break
		}
		if !current.nextReady.Load() {
			current.nextPendingDeletes = append(current.nextPendingDeletes, currentRecid)
			break
		}
		newRecid, ok := current.translateNextRecid(currentRecid)
		if !ok {
			break
		}
		covered := false
		if _, tracked := trackedByTx[next]; tracked && currentTx != nil {
			// A successor may own a later mutation without owning this older
			// checkpoint row's undo. Only its actual row masks apply independently.
			if overlay := currentTx.getShardTx(next); overlay != nil {
				covered = overlay.InsertMask.Get(uint(newRecid)) || overlay.DeletedMask.Get(uint(newRecid))
				if currentTx.Mode == TxACID {
					covered = overlay.DeleteMask.Get(uint(newRecid)) || overlay.hasStagedHistory(newRecid)
				}
			}
		}
		deleted := current.deletions.Get(uint(currentRecid))
		protected := current.rollbackProtected.Get(uint(currentRecid))
		func() {
			owned := heldByCaller[next] == 0
			if owned {
				next.mu.Lock()
			}
			transferred := false
			defer func() {
				if !transferred && owned {
					next.mu.Unlock()
				}
			}()
			if currentTx != nil {
				currentTx.projectVisibilityRow(current, currentRecid, next, newRecid)
				currentTx.forwardVisibilityLocked(next, newRecid)
			}
			if covered {
				return // local native undo owns global visibility, not its projection
			}
			wasDeleted := next.deletions.Get(uint(newRecid))
			next.deletions.Set(uint(newRecid), deleted)
			next.rollbackProtected.Set(uint(newRecid), protected)
			generation := next.generation.Load()
			// A transaction may span several completed rebuilds. Intermediate
			// generations still need their in-memory visibility forwarded so the
			// RecID translation chain remains valid, but retirement has closed their
			// WALs. Only the current (or not-yet-published) generation is durable state.
			persistNext := persist && (generation == nil || !generation.retired.Load())
			// Checkpoint intents can differ from the live bit. An undo/decision
			// must supersede those conditional records even when that bit agrees.
			projected := currentTx != nil && currentTx.recoveryNeedsDatabaseDecision.Load()
			if persistNext && (wasDeleted != deleted || projected) {
				txID := ""
				if currentTx != nil {
					txID = currentTx.durableID()
					currentTx.RegisterTouchedShard(next)
				}
				next.logVisibilityChangeLocked(newRecid, deleted, txID)
			}
			if currentOwned {
				current.mu.Unlock()
			}
			current = next
			currentRecid = newRecid
			currentOwned = owned
			transferred = true
		}()
		if covered {
			break
		}
	}
}

// logVisibilityChangeLocked persists a visibility transition without changing
// row identity. Caller must hold s.mu.Lock().
func (s *storageShard) logVisibilityChangeLocked(recid uint32, deleted bool, txID string) {
	if (s.t.PersistencyMode != Safe && s.t.PersistencyMode != Logged) || s.logfile == nil {
		return
	}
	if deleted {
		s.writeRecoveryEntry(LogEntryDelete{idx: recid, txID: txID})
		return
	}
	s.writeRecoveryEntry(LogEntryUndelete{idx: recid, txID: txID})
}

// catchUpRebuildLocked replays only mutations that happened after the rebuild
// snapshot. Caller holds both s.mu and next.mu. Inserts are recoverable from
// the append-only delta suffix; deletes are the small recid journal populated
// by nextForMaintenanceLocked.
func (s *storageShard) catchUpRebuildLocked(next *storageShard, snapshotInsertCount int, initial, pending checkpointRecoveryProjection) {
	seen := make(map[uint32]struct{}, len(s.nextPendingDeletes))
	syncNext := func(oldRecid uint32) {
		if _, duplicate := seen[oldRecid]; duplicate {
			return
		}
		seen[oldRecid] = struct{}{}
		newRecid, ok := s.translateNextRecid(oldRecid)
		if !ok {
			return
		}
		deleted := s.deletions.Get(uint(oldRecid))
		wasDeleted := next.deletions.Get(uint(newRecid))
		next.deletions.Set(uint(newRecid), deleted)
		next.rollbackProtected.Set(uint(newRecid), s.rollbackProtected.Get(uint(oldRecid)))
		// A rebuild may snapshot a row while an ACID transaction still keeps its
		// replacement hidden. The bounded catch-up then publishes the committed
		// visibility. Persist both directions: omitting the undelete transition
		// makes a correct in-memory commit reappear as deleted after WAL replay.
		if cell, exists := pending[oldRecid]; exists {
			next.writeCheckpointRecoveryLocked(newRecid, cell)
		} else if _, projected := initial[oldRecid]; projected || wasDeleted != deleted {
			next.logVisibilityChangeLocked(newRecid, deleted, "")
		}
	}

	if snapshotInsertCount < len(s.deltaRows()) {
		columns, rows := s.materializedInsertedRowsLocked(snapshotInsertCount)
		oldStart := s.main_count + uint32(snapshotInsertCount)
		newStart := next.insertReplica(columns, rows, true, nil)
		s.recordNextInsertRange(oldStart, newStart, len(rows))
		for i := range rows {
			syncNext(oldStart + uint32(i))
		}
	}

	for _, oldRecid := range s.nextPendingDeletes {
		syncNext(oldRecid)
	}
	s.nextPendingDeletes = nil
	if len(s.nextPendingVisibility) != 0 {
		// Buffered coordinates retain IDs, never completed transactions or their
		// old payloads, including when a private builder aborts. Decisions already
		// forwarded global visibility for owners which have since retired.
		owners := make(map[uint64]*transactionState)
		for owner := range s.visibilityOwners() {
			owners[owner.ID] = owner
		}
		for _, change := range s.nextPendingVisibility {
			if owner := owners[change.ownerID]; owner != nil {
				if translated, found := s.translateNextRecid(change.recid); found {
					(&TxContext{transactionState: owner}).projectVisibilityRow(s, change.recid, next, translated)
				}
			}
		}
	}
	s.nextPendingVisibility = nil
	// Enroll every remaining owner before publication
	// so the successor's WAL/payload cannot be evicted before a later undo.
	for owner := range s.visibilityOwners() {
		owner.retainVisibilityProjection(next)
	}
}

func (s *storageShard) setNextTranslation(m map[uint32]uint32) {
	s.nextTranslationMu.Lock()
	s.nextTranslation = m
	s.nextTranslationMu.Unlock()
}

func (s *storageShard) clearNextTranslation() {
	s.nextTranslationMu.Lock()
	s.nextTranslation = nil
	s.nextTranslationMu.Unlock()
}

func (s *storageShard) translateNextRecid(oldRecid uint32) (uint32, bool) {
	s.nextTranslationMu.RLock()
	defer s.nextTranslationMu.RUnlock()
	if s.nextTranslation == nil {
		return 0, false
	}
	newRecid, ok := s.nextTranslation[oldRecid]
	return newRecid, ok
}

func (s *storageShard) recordNextInsertRange(oldStartRecid, newStartRecid uint32, count int) {
	if count == 0 {
		return
	}
	s.nextTranslationMu.Lock()
	if s.nextTranslation == nil {
		s.nextTranslation = make(map[uint32]uint32, count)
	}
	for i := 0; i < count; i++ {
		s.nextTranslation[oldStartRecid+uint32(i)] = newStartRecid + uint32(i)
	}
	s.nextTranslationMu.Unlock()
}

// indexDirectorySnapshot borrows the append-only directory under its publication
// owner. Caller retains s.mu to exclude replacement/reordering; appended entries
// do not mutate the borrowed prefix. No index lock spans child accounting.
func (s *storageShard) indexDirectorySnapshot() []*StorageIndex {
	s.indexMutex.Lock()
	indexes := s.Indexes
	s.indexMutex.Unlock()
	return indexes
}

// exclusiveSizeLocked is EXCLUSIVE ownership for CacheManager registration, not
// the shard's resident total or the bytes a cascading eviction can release.
// Children have separate registrations and must not be charged twice globally.
// Caller must already hold s.mu (read or write).
func (s *storageShard) exclusiveSizeLocked() uint {
	// Fixed layout is exact; Go map bucket overhead remains an estimate.
	result := uint(unsafe.Sizeof(*s)) + 64*uint(len(s.columns)+len(s.deltaColumns)+len(s.tempColumnBytes))
	result += uint(cap(s.indexDirectorySnapshot())) * uint(unsafe.Sizeof((*StorageIndex)(nil)))
	if s.state() != COLD {
		for name, c := range s.columns {
			if c != nil && s.ownsColumnMemory(name) {
				result += ownedColumnMemory(c)
			}
		}
		result += s.deletions.ComputeSize()
		result += s.insertRows.Load().size()
		return result
	}
	result += s.deletions.ComputeSize()
	result += s.insertRows.Load().size()
	return result
}

func (s *storageShard) ComputeSize() uint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.residentMemoryLocked().total()
}

func (s *storageShard) exclusiveSize() uint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.exclusiveSizeLocked()
}

// residentMemoryLocked includes every child owner, irrespective of eviction
// eligibility or weight. It never loads a cold column. Caller holds s.mu.
func (s *storageShard) residentMemoryLocked() memoryOwnerSnapshot {
	m := memoryOwnerSnapshot{base: s.exclusiveSizeLocked()}
	for name, column := range s.columns {
		if column == nil {
			continue
		}
		if !s.ownsColumnMemory(name) {
			m.tempColumns += ownedColumnMemory(column)
		}
		visitColumnCaches(column, false, func(owner any) bool {
			if blob, ok := owner.(*blobRAMCache); ok {
				m.blobCaches += blob.cachedBytes()
			}
			return true
		})
	}
	for _, index := range s.indexDirectorySnapshot() {
		if index != nil {
			m.indexes += index.ComputeSize()
		}
	}
	return m
}

// Child ownership follows storage wrappers, not just the outer column type.
// These callbacks must not acquire a shard lock or call the public manager API.
func visitColumnCaches(column any, nonblocking bool, visit func(any) bool) bool {
	switch c := column.(type) {
	case *OverlayBlob:
		if c.ram != nil && !visit(c.ram) {
			return false
		}
		if c.Base != nil {
			return visitColumnCaches(c.Base, nonblocking, visit)
		}
	case *StorageComputeProxy:
		if nonblocking {
			if !c.mu.TryRLock() {
				return false
			}
		} else {
			c.mu.RLock()
		}
		defer c.mu.RUnlock()
		if c.main != nil {
			return visitColumnCaches(c.main, nonblocking, visit)
		}
	}
	return true
}

func (s *storageShard) ownsColumnMemory(name string) bool {
	if s.t == nil {
		return true
	}
	for _, column := range s.t.Columns {
		if column.Name == name {
			return !column.IsTemp
		}
	}
	return true
}

// ownedColumnMemory excludes child allocations which have their own cache
// registration. The column object still reports its complete diagnostic size;
// ownership is resolved only where the shard total is assembled.
func ownedColumnMemory(storage ColumnStorage) uint {
	if storage == nil {
		return 0
	}
	switch column := storage.(type) {
	case *StorageComputeProxy:
		return column.ownedMemory()
	case *StorageString:
		return column.payloadSize()
	case *OverlayBlob:
		size := uint(unsafe.Sizeof(*column)) + column.size
		if column.ram != nil {
			// The cache object survives eviction; its payload belongs to its
			// separate registration. No pair of mutable size snapshots here.
			size += uint(unsafe.Sizeof(*column.ram))
		}
		return size + ownedColumnMemory(column.Base)
	}
	size := storage.ComputeSize()
	materialized := uint(0)
	visitColumnCaches(storage, false, func(owner any) bool {
		if blob, ok := owner.(*blobRAMCache); ok {
			materialized += blob.cachedBytes()
		}
		return true
	})
	if materialized <= size {
		size -= materialized
	}
	return size
}

type shardStatsSnapshot struct {
	mainCount uint32
	delta     int
	deletions uint
	state     SharedState
	size      uint
}

// statsSnapshotRLocked reads one consistent shard-local statistics snapshot.
// The caller must already hold s.mu.RLock().
func (s *storageShard) statsSnapshotRLocked() shardStatsSnapshot {
	return shardStatsSnapshot{
		mainCount: s.main_count,
		delta:     len(s.deltaRows()),
		deletions: s.deletions.Count(),
		state:     s.state(),
		size:      s.exclusiveSizeLocked(),
	}
}

func (s *storageShard) statsSnapshot() shardStatsSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stats := s.statsSnapshotRLocked()
	return stats
}

func (s shardStatsSnapshot) rowCount() int64 {
	return int64(s.mainCount) + int64(s.delta) - int64(s.deletions)
}

func (u *storageShard) MarshalJSON() ([]byte, error) {
	return json.Marshal(u.uuid.String())
}
func (u *storageShard) UnmarshalJSON(data []byte) error {
	var identity string
	if len(data) > 0 && data[0] == '{' {
		// Read the shard UUID from old catalogs; the former mosi identity is
		// deliberately not restored. Permissions are reconstructed from peers.
		var legacy struct {
			UUID string `json:"uuid"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		identity = legacy.UUID
	} else if err := json.Unmarshal(data, &identity); err != nil {
		return err
	}
	var err error
	u.uuid, err = uuid.Parse(identity)
	if err != nil {
		return err
	}
	u.columns = make(map[string]ColumnStorage)
	u.deltaColumns = make(map[string]int)
	u.deletions.Reset()
	u.setState(COLD)
	return nil
}

// The recovery check for stored lookups and actual row replay must agree on
// transaction visibility, including decisions owned by another backend.
func (u *storageShard) replayDecision(localCommitted map[string]struct{}) func(string) bool {
	decisions := make(map[string]bool)
	return func(txID string) bool {
		if txID == "" {
			return true
		}
		if _, exists := localCommitted[txID]; exists {
			return true
		}
		if committed, exists := decisions[txID]; exists {
			return committed
		}
		// Storage placement does not own a catalog transaction. Its WAL is
		// on the system backend, but shares the tenant's original decision.
		committed := u.authorityDatabase().transactionCommitted(txID)
		decisions[txID] = committed
		return committed
	}
}

// A committed source mutation may have reached its WAL but not the dependent
// column checkpoint. Drain the read-only stream even once a change is known.
func (s *storageShard) hasCommittedLookupChanges() bool {
	local, entries, _ := s.home().persistence.ReplayLog(s.uuid.String(), true)
	committed := s.replayDecision(local)
	changed := false
	for entry := range entries {
		if changed {
			continue
		}
		switch e := entry.(type) {
		case LogEntryInsert:
			changed = committed(e.txID)
		case LogEntryDelete:
			changed = committed(e.txID)
		case LogEntryUndelete:
			changed = committed(e.txID)
		case LogEntryInsertHidden, LogEntryCommit:
			// A hidden insert becomes visible only through an undelete.
		default:
			panic("unknown source log entry")
		}
	}
	return changed
}

func (u *storageShard) load() {
	// The table identity is initialized before publication. Cold loading must
	// not rewrite it while schema checkpoints serialize this generation.
	t := u.t
	// mark columns for lazy loading (caller must hold u.mu.Lock)
	for _, col := range u.t.Columns {
		u.columns[col.Name] = nil
	}

	if t.PersistencyMode == Safe || t.PersistencyMode == Logged {
		// Replaying the log mutates inserts/deletions; caller holds u.mu.Lock
		var log chan interface{}
		localCommitted, log, logfile := u.home().persistence.ReplayLog(u.uuid.String(), false)
		u.logfile = logfile
		isCommitted := u.replayDecision(localCommitted)
		entryCount := 0
		for logentry := range log {
			entryCount++
			u.noteRecoveryEntry(logentry)
			switch l := logentry.(type) {
			case LogEntryDelete:
				if isCommitted(l.txID) {
					u.deletions.Set(uint(l.idx), true) // mark deletion
				}
			case LogEntryUndelete:
				if isCommitted(l.txID) {
					u.deletions.Set(uint(l.idx), false)
				}
			case LogEntryInsert:
				// WAL insert recids follow the persisted main rows. Resolve that
				// boundary only when replay actually contains inserts: eager loading
				// here would defeat cold-column loading for every empty WAL.
				u.ensureMainCount(true, nil)
				firstRecid := u.main_count + uint32(len(u.deltaRows()))
				u.insertDatasetFromLog(l.cols, l.values)
				if !isCommitted(l.txID) {
					for i := range l.values {
						u.deletions.Set(uint(firstRecid+uint32(i)), true)
					}
				}
			case LogEntryInsertHidden:
				// Hidden transactional inserts use the same RecID namespace. Without
				// the persisted boundary they would tombstone committed main rows and
				// expose uncommitted delta rows after a crash.
				u.ensureMainCount(true, nil)
				firstRecid := u.main_count + uint32(len(u.deltaRows()))
				u.insertDatasetFromLog(l.cols, l.values)
				for i := range l.values {
					u.deletions.Set(uint(firstRecid+uint32(i)), true)
				}
			case LogEntryCommit:
				// Already consumed while building the shard-local commit set.
			default:
				panic("unknown log sequence: " + fmt.Sprint(l))
			}
		}
		if entryCount > 0 {
			fmt.Println("restoring delta storage from database "+u.t.schema.Name+" shard "+u.uuid.String()+":", entryCount, "entries")
		}
		// Reconstruct Auto_increment counter from replayed delta rows so that
		// cross-connection INSERT sequences never re-use IDs after server restart.
		for _, col := range t.Columns {
			if !col.AutoIncrement {
				continue
			}
			colIdx, ok := u.deltaColumns[col.Name]
			if !ok {
				break
			}
			// A proven allocator records ordinary reservations independently of
			// row commit. A hidden WAL row can instead belong to a discarded
			// reset epoch. Its ID is not a reservation on the surviving cursor.
			// Historical tables without this proof still need all WAL highwaters.
			state := t.allocatorSnapshot()
			var maxVal uint64
			for i, entry := range u.deltaRows() {
				if state != nil && state.IssuedKnown && u.deletions.Get(uint(u.main_count)+uint(i)) {
					continue
				}
				row := entry.Slice()
				if colIdx < len(row) && !row[colIdx].IsNil() {
					// Match live INSERT: only positive explicit IDs advance the counter.
					if v := scm.ToInt(row[colIdx]); v > 0 && uint64(v) > maxVal {
						maxVal = uint64(v)
					}
				}
			}
			// WAL rows already contain allocated IDs. Recovery runs under the
			// shard lock and must never contact the distributed allocator: its
			// ownership handover can need this very shard to finish loading.
			t.mergeRecoveredAutoIncrement(maxVal)
			break // only one AUTO_INCREMENT column per table
		}
	}
}

func (u *storageShard) schemaColumn(colName string) *column {
	for _, c := range u.t.columnDeclarations() {
		if c.Name == colName {
			return c
		}
	}
	return nil
}

func (u *storageShard) makeComputedColumnProxy(colName string, col *column) ColumnStorage {
	if col == nil || (len(col.OrcSortCols) == 0 && col.Computor.IsNil()) {
		return nil
	}
	return &StorageComputeProxy{
		delta:     make(map[uint32]scm.Scmer),
		computor:  col.Computor,
		inputCols: col.ComputorInputCols,
		shard:     u,
		colName:   colName,
		count:     u.main_count,
		isOrdered: len(col.OrcSortCols) != 0,
	}
}

func (u *storageShard) attachColumnRuntime(colName string, columnstorage ColumnStorage) ColumnStorage {
	if blob, ok := columnstorage.(*OverlayBlob); ok {
		blob.SetSchema(u.home())
	}
	col := u.schemaColumn(colName)
	if proxy, ok := columnstorage.(*StorageComputeProxy); ok {
		// StorageComputeProxy persists only durable state. Runtime bindings to
		// the owning shard/column must be restored when the storage is loaded.
		proxy.shard = u
		proxy.colName = colName
		if col != nil && col.ComputorDefinition != nil {
			// Cache files own values, not the immutable declared recipe. Rebind
			// that definition even when an older cache payload serialized a
			// process-local callable through the legacy cache codec.
			proxy.computor = col.Computor
			proxy.inputCols = col.ComputorInputCols
		}
		if col != nil && len(col.OrcSortCols) > 0 {
			proxy.isOrdered = true
			u.t.hasOrderedColumns.Store(true)
		}
		return proxy
	}
	// Computed columns are a runtime contract, not a best-effort cache. Older or
	// partially rebuilt shards may still have a plain placeholder storage on
	// disk (`StorageSparse`, `const[nil]`, ...). Rehydrate those columns into an
	// lazy proxy so readers/rebuilds never publish the placeholder as a real
	// user-visible value column.
	if proxy := u.makeComputedColumnProxy(colName, col); proxy != nil {
		if len(col.OrcSortCols) != 0 {
			u.t.hasOrderedColumns.Store(true)
		}
		return proxy
	}
	return columnstorage
}

// Most loaded storages are already runtime-ready. Only blob/computed/ORC-backed
// columns require a re-attach step on access. Keeping plain columns on the
// read-only fast path avoids self-deadlocks when a scan callback recursively
// scans the same shard while already holding u.mu.RLock().
func (u *storageShard) needsRuntimeAttach(colName string, columnstorage ColumnStorage) bool {
	if columnstorage == nil {
		return false
	}
	if blob, ok := columnstorage.(*OverlayBlob); ok {
		return blob.schema != u.home()
	}
	if proxy, ok := columnstorage.(*StorageComputeProxy); ok {
		if proxy.shard != u || proxy.colName != colName {
			return true
		}
		col := u.schemaColumn(colName)
		return col != nil && len(col.OrcSortCols) > 0 && !proxy.isOrdered
	}
	col := u.schemaColumn(colName)
	return col != nil && isRuntimeComputedColumn(col)
}

// ensureColumnLoaded loads a single column storage when first accessed.
// If alreadyLocked is true, the caller must hold u.mu.Lock() and no locks
// are taken inside this function. Otherwise, it acquires the appropriate
// locks internally. Query read preflights pass currentTx for cancellable load
// admission; mutation, recovery and maintenance loads pass nil.
func (u *storageShard) ensureColumnLoaded(colName string, alreadyLocked bool, currentTx *TxContext) ColumnStorage {
	return u.ensureColumnLoadedWithWait(nil, colName, alreadyLocked, currentTx)
}

func (u *storageShard) ensureColumnLoadedWithWait(wait *indexMaintenanceWait, colName string, alreadyLocked bool, currentTx *TxContext) ColumnStorage {
	// New catalog fields have explicit historical sources. Resolve their old
	// physical column before acquiring this loader's write owner; a fallback
	// is used only after the requested file is proved absent below.
	legacySource, legacyField := "", false
	var legacyStorage ColumnStorage
	if u.catalogHome != nil && u.catalogVersion > 0 {
		legacySource, legacyField = catalogLegacyFieldSource(u.t.Name, colName, u.catalogVersion)
		if legacyField {
			anchor := legacySource
			if anchor == "" {
				anchor = "schema_name"
			}
			if alreadyLocked {
				// A caller already retaining the write owner must have run the
				// ordinary cold preflight; never release its lock for backend I/O.
				legacyStorage = u.columns[anchor]
			} else {
				legacyStorage = u.ensureColumnLoadedWithWait(wait, anchor, false, currentTx)
			}
		}
	}
	// Shared critical path which assumes u.mu is held (write).
	loadLocked := func() ColumnStorage {
		cs, present := u.columns[colName]
		if !present {
			panic("Column does not exist: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
		}
		if cs != nil {
			cs = u.attachColumnRuntime(colName, cs)
			u.columns[colName] = cs
			return cs
		}
		if u.catalogVersion > 0 && ((u.catalogVersion < 3 && ((u.t == systemSchemaTables[catalogTables] && colName == "runtime_identity") || (u.t == systemSchemaTables[catalogDatabases] && colName == "revision"))) || (u.catalogVersion < 5 && u.t == systemSchemaTables[catalogDatabases] && colName == "incarnation")) {
			u.ensureColumnLoadedWithWait(wait, "schema_name", true, nil)
			cs = &StorageConst{count: uint64(u.main_count), value: scm.NewNil()}
			u.columns[colName] = cs
			return cs
		}
		if col := u.schemaColumn(colName); col != nil && u.t.PersistencyMode != Memory && u.t.PersistencyMode != Cache && !isRuntimeComputedColumn(col) {
			if initial, exists := col.InitialValues[u.uuid.String()]; exists {
				value := col.InitialValue
				if col.recoverPersisted != nil && !value.IsNil() {
					value = col.recoverPersisted(value)
				}
				u.columns[colName] = &StorageConst{value: value, count: uint64(initial.MainRows)}
				if initial.MainRows > u.main_count {
					u.main_count = initial.MainRows
					u.plannerMainRows.Store(initial.MainRows)
				}
				return u.columns[colName]
			}
		}
		if u.t.PersistencyMode == Memory || u.t.PersistencyMode == Cache {
			if proxy := u.makeComputedColumnProxy(colName, u.schemaColumn(colName)); proxy != nil {
				u.columns[colName] = proxy
			} else {
				u.columns[colName] = new(StorageSparse)
			}
			return u.columns[colName]
		}
		// Resolve cancellation only for a cold-load preflight. Recovery,
		// maintenance and callers inside a shard mutation pass no transaction.
		if alreadyLocked {
			currentTx = nil
		}
		ss, seq := currentTx.QuerySessionState()
		release, err := acquireLoadSlot(tableLockQueryContext(ss, seq))
		if err != nil {
			panic("query killed")
		}
		defer release()
		f := u.home().persistence.ReadColumn(u.uuid.String(), colName)
		var magicbyte uint8
		if err := binary.Read(f, binary.LittleEndian, &magicbyte); err != nil {
			f.Close()
			if missing, ok := f.(interface{ Missing() bool }); ok && missing.Missing() {
				if u.catalogHome == nil {
					u.columns[colName] = new(StorageSparse)
					return u.columns[colName]
				}
				if legacyField {
					if legacyStorage == nil {
						panic("legacy catalog field requires its prepared source column")
					}
					if legacySource == "" {
						u.columns[colName] = &StorageConst{count: uint64(u.main_count), value: scm.NewNil()}
					} else {
						u.columns[colName] = legacyStorage
					}
					return u.columns[colName]
				}
			}
			// Only a proved absent user column represents sparse NULLs. Native
			// catalog roots and present-but-unreadable frames must fail closed.
			panic(fmt.Errorf("shard %s column %s is unreadable: %w", u.uuid, colName, err))
		}
		if u.catalogHome == nil {
			fmt.Println("loading storage "+u.t.schema.Name+" shard "+u.uuid.String()+" column "+colName+" of type", magicbyte)
		}
		columnstorage := reflect.New(storages[magicbyte]).Interface().(ColumnStorage)
		cnt := columnstorage.Deserialize(f)
		f.Close()
		if declaration := u.schemaColumn(colName); declaration != nil && declaration.recoverPersisted != nil && !isRuntimeComputedColumn(declaration) {
			columnstorage = restoreCalendarStorage(columnstorage, uint32(cnt), declaration.recoverPersisted)
		}
		if uint32(cnt) > u.main_count {
			u.main_count = uint32(cnt)
			u.plannerMainRows.Store(uint32(cnt))
		}
		columnstorage = u.attachColumnRuntime(colName, columnstorage)
		// Legacy lookups and those predating source WAL replay can be stale. Drop
		// only the untrusted values on this first load. The revision makes
		// their replacement eligible for the next ordinary checkpoint.
		if proxy, ok := columnstorage.(*StorageComputeProxy); ok {
			if c := u.schemaColumn(colName); c != nil && c.storedLookup.Load() &&
				(proxy.storedVersion < storageComputeProxyVersion || c.lookupRecovery[u.uuid]) {
				proxy.InvalidateAll()
			}
		}
		u.columns[colName] = columnstorage
		return columnstorage
	}

	if alreadyLocked {
		return loadLocked()
	}

	// Fast path under RLock
	wait.readLock(&u.mu)
	cs, present := u.columns[colName]
	u.mu.RUnlock()
	if !present {
		panic("Column does not exist: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
	}
	if cs != nil {
		if !u.needsRuntimeAttach(colName, cs) {
			return cs
		}
		wait.writeLock(&u.mu)
		defer u.mu.Unlock()
		cs = u.attachColumnRuntime(colName, u.columns[colName])
		u.columns[colName] = cs
		return cs
	}
	// Acquire write lock and load
	wait.writeLock(&u.mu)
	defer u.mu.Unlock()
	// Re-check after acquiring lock
	if cs = u.columns[colName]; cs != nil {
		return cs
	}
	return loadLocked()
}

// getColumnStorageRLocked returns the column storage without re-acquiring mu.
// The caller MUST already hold u.mu.RLock(). This avoids the reentrant-RLock
// deadlock that occurs when a concurrent writer is waiting for mu.Lock()
// (Go's write-preferring RWMutex queues new readers behind pending writers).
// Panics if the column is missing or not yet loaded from disk.
func (u *storageShard) getColumnStorageRLocked(colName string, input *nativeColumnInitialInput) ColumnStorage {
	if input != nil {
		if value, ok := input.fields[colName]; ok {
			return value.main
		}
	}
	cs, present := u.columns[colName]
	if !present {
		panic("Column does not exist: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
	}
	if cs == nil {
		panic("Column not loaded while shard RLocked: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
	}
	return cs
}

// getColumnStorageInput returns a stable column storage from captured initialization.
// currentTx retains only the existing cold-load cancellation context. Callers state
// whether they already hold u.mu; lock ownership is never inferred implicitly.
func (u *storageShard) getColumnStorageInput(colName string, alreadyLocked bool, input *nativeColumnInitialInput, currentTx *TxContext) ColumnStorage {
	if input != nil {
		if value, ok := input.fields[colName]; ok {
			return value.main
		}
	}
	if alreadyLocked {
		cs, present := u.columns[colName]
		if !present {
			// Shards can lag behind table schema changes (for example when a
			// column was added after the shard was created and the old shard was
			// later reloaded from disk). Mirror the fallback from the unlocked
			// path so scans can still proceed under the shard write lock.
			if col := u.schemaColumn(colName); col != nil {
				if proxy := u.makeComputedColumnProxy(colName, col); proxy != nil {
					u.columns[colName] = proxy
				} else {
					u.columns[colName] = initialMainStorage(col, u.uuid.String())
				}
				return u.columns[colName]
			}
			panic("Column does not exist: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
		}
		if cs != nil {
			if !u.needsRuntimeAttach(colName, cs) {
				return cs
			}
			cs = u.attachColumnRuntime(colName, cs)
			u.columns[colName] = cs
			return cs
		}
		return u.ensureColumnLoaded(colName, true, nil)
	}
	u.mu.RLock()
	cs, present := u.columns[colName]
	u.mu.RUnlock()
	if present && cs != nil && !u.needsRuntimeAttach(colName, cs) {
		return cs
	}
	return u.resolveUnloadedColumn(colName, cs, present, currentTx, nil)
}

// Only missing, cold or detached inputs require this path. Ordinary loaded
// reads acquire the shard lock directly, without consulting rebuild policy.
func (u *storageShard) resolveUnloadedColumn(colName string, cs ColumnStorage, present bool, currentTx *TxContext, wait *indexMaintenanceWait) ColumnStorage {
	if !present {
		if col := u.schemaColumn(colName); col != nil {
			wait.writeLock(&u.mu)
			if _, present2 := u.columns[colName]; !present2 {
				if proxy := u.makeComputedColumnProxy(colName, col); proxy != nil {
					u.columns[colName] = proxy
				} else {
					u.columns[colName] = initialMainStorage(col, u.uuid.String())
				}
			}
			cs2 := u.columns[colName]
			u.mu.Unlock()
			return cs2
		}
		panic("Column does not exist: `" + u.t.schema.Name + "`.`" + u.t.Name + "`.`" + colName + "`")
	}
	if cs != nil {
		wait.writeLock(&u.mu)
		defer u.mu.Unlock()
		cs = u.attachColumnRuntime(colName, u.columns[colName])
		u.columns[colName] = cs
		return cs
	}
	return u.ensureColumnLoadedWithWait(wait, colName, false, currentTx)
}

// ensureMainCount guarantees main_count is initialized by loading one column if needed.
// Unlocked callers race with cold loads and rebuilds that set main_count under
// mu, so readiness is checked through plannerMainRows, which every writer
// publishes together with main_count.
func (u *storageShard) ensureMainCount(alreadyLocked bool, currentTx *TxContext) {
	u.ensureMainCountWithWait(nil, alreadyLocked, currentTx)
}

func (u *storageShard) ensureMainCountWithWait(wait *indexMaintenanceWait, alreadyLocked bool, currentTx *TxContext) {
	if u.plannerMainRows.Load() != 0 {
		return
	}
	// Load the first column (if not yet loaded); Deserialize will set main_count.
	if alreadyLocked {
		for _, c := range u.t.columnDeclarations() {
			cs, ok := u.columns[c.Name]
			if ok && cs == nil {
				u.ensureColumnLoadedWithWait(wait, c.Name, true, nil)
				if u.main_count != 0 {
					return
				}
			}
		}
		return
	}
	for _, c := range u.t.columnDeclarations() {
		wait.readLock(&u.mu)
		cs, ok := u.columns[c.Name]
		u.mu.RUnlock()
		if ok && cs == nil {
			u.ensureColumnLoadedWithWait(wait, c.Name, false, currentTx)
			if u.plannerMainRows.Load() != 0 {
				return
			}
		}
	}
}

// SharedResource impl for shard with lazy load
func (s *storageShard) GetState() SharedState { return s.state() }

func (s *storageShard) state() SharedState { return SharedState(s.srState.Load()) }

func (s *storageShard) setState(state SharedState) { s.srState.Store(uint32(state)) }

// retainCacheRead closes the gap between loading columns and acquiring a scan's
// row-processing lock. An existing reader permits lock-free nesting: taking
// another RLock there could deadlock behind a writer waiting on the outer scan.
// An idle/LRU timestamp cannot replace this guard: preparation can pause or
// wait for a table lock without a bounded deadline. Cleanup may detach columns
// only after the last owner releases; that decision is checked under mu.
func (s *storageShard) retainCacheRead() {
	s.retainCacheReadWithWait(nil)
}

func (s *storageShard) retainCacheReadWithWait(wait *indexMaintenanceWait) {
	for {
		readers := s.cacheReaders.Load()
		if readers > 0 {
			if s.cacheReaders.CompareAndSwap(readers, readers+1) {
				return
			}
			continue
		}
		// A cleanup that already observed zero readers must finish before this
		// lease is published. Once published, every full eviction must defer.
		wait.readLock(&s.mu)
		s.cacheReaders.Add(1)
		s.mu.RUnlock()
		return
	}
}

func (s *storageShard) releaseCacheRead() {
	if s.cacheReaders.Add(-1) == 0 {
		if s.t != nil {
			s.t.signalTransactionDrain()
		}
		if sharedClusterSource(s.t) && !GlobalCache.canLoadClusterShard(s.t) {
			GlobalCache.reclaimShardRAM(s.t)
		}
	}
}

func (s *storageShard) persistenceInUse() bool {
	return s.activeTransactions.Load() != 0 || s.cacheReaders.Load() != 0
}

// Pending masks exclude eviction of a CURRENT checkpoint before its first
// later undo/forwarding write. Retired intermediates remain discardable: their
// non-owning projections must not retain obsolete compressed payloads or WALs.
func (s *storageShard) pendingVisibility() bool {
	if generation := s.generation.Load(); generation != nil && generation.retired.Load() {
		return false
	}
	active := false
	s.visibilityProjections.Range(func(key, _ any) bool {
		active = !key.(*transactionState).visibilityClosed.Load()
		return !active
	})
	return active
}

// mayDelegate describes the caller's ability to consume a shard-local result.
// Native catalog/uniqueness/maintenance readers need local payload; physical
// operator consumers can catch delegation and ship their complete invocation.
func (s *storageShard) GetRead(currentTx *TxContext, mayDelegate bool) ReadAccess {
	return s.getRead(currentTx, shardReadOptions{mayDelegate: mayDelegate})
}

// Physical query-local IDs retain their original immutable generation. Rights
// acquisition may install a successor, but must never reinterpret those IDs.
func (s *storageShard) getRead(currentTx *TxContext, options shardReadOptions) ReadAccess {
	if err := scanQueryContext(currentTx, context.Background()).Err(); err != nil {
		// Operator scans report the same cancellation before acquisition
		// as during a cold load. Local payload callers (including computed
		// column preparation) propagate the original context error.
		if options.mayDelegate && err == context.Canceled {
			panic("query killed")
		}
		panic(err)
	}
	// An unknown cold source is not permission to run its loaders for costing.
	if options.sampling != nil && (!options.sampling.hasLocalSource(s.t) || s.state() == COLD) {
		return ReadAccess{}
	}
	if options.borrowedDefinition != nil {
		if options.borrowedDefinition != s.t || options.mutation || options.snapshot || options.mayDelegate {
			panic("invalid delegated definition input")
		}
	} else if s.t != nil && !s.t.RuntimeOnly {
		currentTx.readSchema(s.t.schema, schemaReadDefinitions, nil, nil)
	}
	definitionWriter := s.t != nil && currentTx.hasSchemaWriter(s.authorityDatabase())
	if definitionWriter {
		options.mayDelegate = false
	}
	if s.t != nil && s.t.retired.Load() {
		// A later worker of one admitted scan is still covered by the same
		// drain. Neither a stale handle nor a rollback has such a predecessor.
		if !s.t.topology.Load().retainsScan(options.scanTopology) {
			panic("table handle belongs to a rolled-back or dropped definition")
		}
	}
	var relation *relationScope
	if source := s.t; source != nil && source.transitionRelation != nil {
		transition := source.transitionRelation
		relation = transition.borrowRead(currentTx)
		defer func() {
			if relation != nil {
				ReadAccess{relation: relation}.Release()
			}
		}()
	}
	if currentTx != nil {
		currentTx.noteNativeRowAccess(s.t)
	}
	admissionTable := s.t
	if options.mutation {
		admissionTable = nil
	}
	if currentTx != nil && sharedClusterSource(s.t) {
		if currentTx.decisionStarted {
			panic("transaction commit outcome is unknown; retry COMMIT")
		}
		currentTx.ensureClusterIdentity()
	}
	origin := s
	if target := s.scanTarget.Load(); target != nil && !definitionWriter {
		panic(shardReadDelegation{target})
	}
	if options.mayDelegate && !options.snapshot && sharedClusterSource(s.t) && s.state() == COLD {
		cluster := activeNodeCluster()
		if cluster == nil {
			panic("cluster is not initialized")
		}
		cluster.prepareLocalScan(s, currentTx, false, origin)
	}
	if sharedClusterSource(s.t) && s.state() == COLD && !GlobalCache.canLoadClusterShard(admissionTable) {
		panic(activeNodeCluster().shardRAMUnavailable(s, origin))
	}
	if !options.snapshot && s.t != nil {
		if r := s.replicationManager(); r != nil && validReplicaDatabase(s.authorityDatabase().Name) && !s.t.isEphemeralQueryTable() {
			s = r.readShard(s, currentTx)
		}
	}

	s.retainCacheReadWithWait(options.indexWait)
	ready := false
	defer func() {
		if !ready {
			s.releaseCacheRead()
		}
	}()
	if sharedClusterSource(s.t) && s.state() == COLD && !GlobalCache.canLoadClusterShard(admissionTable) {
		panic(activeNodeCluster().shardRAMUnavailable(s, origin))
	}
	if options.sampling != nil {
		if !options.sampling.bindLoaded(s) {
			return ReadAccess{}
		}
		ready = true
		result := ReadAccess{shard: s, relation: relation, sampling: options.sampling}
		relation = nil
		return result
	}
	s.ensureLoadedWithWait(options.indexWait)
	// Ensure main_count is initialized by loading at least one column
	s.ensureMainCountWithWait(options.indexWait, false, currentTx)
	if s.state() == COLD {
		s.setState(SHARED)
	}
	atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
	ready = true
	result := ReadAccess{shard: s, relation: relation}
	relation = nil
	return result
}
func (s *storageShard) GetWrite(currentTx *TxContext) WriteAccess {
	access, _ := s.getWrite(currentTx, true, nil)
	return access
}

// Both ordinary acquisition and multi-shard admission use this one native
// loading/participant boundary. Nonblocking admission performs no acquisition
// wait; callers must release any earlier writers before trying the blocking path.
func (s *storageShard) getWrite(currentTx *TxContext, blocking bool, initializer *nativeColumnInitializer) (WriteAccess, bool) {
	if s.t != nil && s.t.mutationReadOnly {
		panic("native result relation is read-only")
	}
	if currentTx != nil {
		currentTx.noteNativeRowAccess(s.t)
	}
	if initializer != nil {
		initializer.admitShard(s, currentTx)
	} else if currentTx != nil {
		currentTx.admitCatalogMutation(s.t)
	}
	if s.t != nil && !s.t.RuntimeOnly {
		currentTx.readSchema(s.t.schema, schemaReadDefinitions, nil, nil)
	}
	if s.t != nil && s.t.retired.Load() {
		panic("table handle belongs to a rolled-back or dropped definition")
	}
	origin := s
	// A write retains its generation until the transaction releases it. Such
	// pins may consume the node-wide shard budget; the per-table read reserve
	// must not make an otherwise fitting multi-shard transaction impossible.
	if sharedClusterSource(s.t) && s.state() == COLD && !GlobalCache.canLoadClusterShard(nil) {
		panic(activeNodeCluster().shardRAMUnavailable(s, origin))
	}
	if currentTx != nil && sharedClusterSource(s.t) {
		if currentTx.decisionStarted {
			panic("transaction commit outcome is unknown; retry COMMIT")
		}
		currentTx.ensureClusterIdentity()
	}
	for preparation := s.prepared.Load(); preparation != nil && (currentTx == nil || preparation.tx != currentTx.transactionState); preparation = s.prepared.Load() {
		if !blocking {
			return WriteAccess{}, false
		}
		select {
		case <-preparation.done:
		case <-scanQueryContext(currentTx, context.Background()).Done():
			panic(scanQueryContext(currentTx, context.Background()).Err())
		}
	}
	if s.scanTarget.Load() != nil {
		panic("remote shard writes require a transaction participant protocol")
	}
	var release func()
	ready := false
	defer func() {
		if !ready && release != nil {
			release()
		}
	}()
	if s.t != nil {
		if r := s.replicationManager(); r != nil && validReplicaDatabase(s.authorityDatabase().Name) && !s.t.isEphemeralQueryTable() {
			cell := r.shardCell(s)
			var admitted bool
			cell, release, admitted = r.writeResource(*cell.resource.Load(), currentTx, blocking, nil)
			if !admitted {
				return WriteAccess{}, false
			}
			if current := cell.publishedShard(); current != nil {
				s = current
			}
		}
	}
	if sharedClusterSource(s.t) && s.state() == COLD && !GlobalCache.canLoadClusterShard(nil) {
		panic(activeNodeCluster().shardRAMUnavailable(s, origin))
	}
	s.ensureLoaded()
	s.ensureMutationLog()
	if currentTx != nil && currentTx.coordinator != nil {
		currentTx.mu.Lock()
		participant := currentTx.getOrCreateShardTxLocked(s)
		currentTx.mu.Unlock()
		if err := participant.registerParticipant(scanQueryContext(currentTx, context.Background())); err != nil {
			panic(err)
		}
	}
	s.setState(WRITE)
	atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
	ready = true
	return WriteAccess{shard: s, release: release}, true
}

func (s *storageShard) ensureLoaded() {
	s.ensureLoadedWithWait(nil)
}

func (s *storageShard) ensureLoadedWithWait(wait *indexMaintenanceWait) {
	if s.state() != COLD {
		return
	}
	// Cluster placement checks the O(1) cache ledger before reaching this load.
	// No column-header reads or guessed payload/scratch reservations belong here.
	if !sharedClusterSource(s.t) {
		GlobalCache.CheckPressure(int64(len(s.t.columnDeclarations())) * int64(Settings.ShardSize) * 16)
	}
	// double-check under lock to prevent concurrent map writes in load()
	wait.writeLock(&s.mu)
	if s.state() != COLD {
		s.mu.Unlock()
		return
	}
	// materialize shard from disk (load expects caller to hold mu.Lock)
	s.load()
	// memory engine shards stay WRITE to bypass LRU later
	if s.t.PersistencyMode == Memory {
		s.setState(WRITE)
	} else {
		s.setState(SHARED)
	}
	s.mu.Unlock()
	atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
	s.registerLoadedShard()
}

func (s *storageShard) registerLoadedShard() {
	// register with CacheManager (skip Memory-engine shards and temp tables)
	if s.t.PersistencyMode == Cache && !s.t.isEphemeralQueryTable() {
		GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
	} else if s.t.PersistencyMode != Memory && !s.t.isEphemeralQueryTable() {
		GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeShard, shardCleanup, shardLastUsed, nil)
	}
}

// Payload eviction uses the same local admission state as mutation. The
// CacheManager never waits for a writer; it retries a busy generation later.
// Queries acquire no additional reader registration for this coordination.
func (s *storageShard) claimEviction() (*mosi.Handover, bool) {
	if cell := s.coherence.Load(); cell != nil && cell.current.Load() == s {
		handover := cell.ownstate.TryHandover(cell.writesDrained, false)
		return handover, handover != nil
	}
	return nil, true
}

// A source mutation can change a stored lookup without adding or removing
// any rows in this shard. A freshly loaded or rebuilt proxy starts at revision
// zero. Logical changes advance it, ordinary reads and warming do not.
// Caller holds s.mu. Consult only the published declarations and resident
// columns so testing a cold shard never loads its contents.
func (s *storageShard) hasPendingComputedWritesLocked() bool {
	if s.t == nil || s.t.RuntimeOnly || s.t.PersistencyMode == Cache || s.t.PersistencyMode == Memory {
		return false
	}
	for name, storage := range s.columns {
		if proxy, ok := storage.(*StorageComputeProxy); ok && proxy.revision.Load() != 0 {
			if col := s.schemaColumn(name); col != nil && !col.RuntimeOnly {
				return true
			}
		}
	}
	return false
}

// shardCleanup is called by the CacheManager when evicting a shard.
// Returns false if the shard lock cannot be acquired (non-blocking).
func shardCleanup(ptr any, freedByType *[numEvictableTypes]int64) bool {
	s := ptr.(*storageShard)
	if s.t != nil && !s.t.committedAt(s.t.schema.catalogView().version) {
		return false
	}
	// Safety: MEMORY-engine shards must NEVER be evicted (data would be lost permanently).
	if s.t != nil && s.t.PersistencyMode == Memory {
		return false
	}
	handover, available := s.claimEviction()
	if !available {
		return false
	}
	if handover != nil {
		defer handover.Release()
	}
	if !s.mu.TryLock() {
		return false // shard is in use, skip eviction
	}
	if s.persistenceInUse() || s.pendingVisibility() {
		s.mu.Unlock()
		return false // preparation/scan owns columns even outside its row lock
	}
	// An empty writable generation has no main payload to unload. Its live
	// descriptor is the native INSERT capability, including between routing
	// batches; turning it COLD would require RAM admission to recreate nothing.
	if s.state() == WRITE && s.main_count == 0 && len(s.deltaRows()) == 0 {
		s.mu.Unlock()
		return false
	}
	// Sloppy/Logged shards with pending deltas must be flushed to disk before eviction.
	// If there are deltas, we can't evict now — a rebuild is needed first.
	if len(s.deltaRows()) > 0 || s.deletions.Count() > 0 || s.hasPendingComputedWritesLocked() {
		s.mu.Unlock()
		return false // has unflushed deltas, skip eviction (rebuild will flush them)
	}
	if !s.evictChildrenLocked(freedByType) {
		s.mu.Unlock()
		return false
	}
	if s.logfile != nil {
		s.logfile.Close()
		s.logfile = nil
	}
	s.releaseTempColumnBytesLocked(freedByType)
	// release column storage (deregister compressed string dicts first)
	for col := range s.columns {
		s.columns[col] = nil
	}
	s.setState(COLD)
	if cell := s.coherence.Load(); cell != nil && s.t != nil && s.t.PersistencyMode != Cache && cell.current.Load() == s {
		cell.ownstate.BackendOnly()
	}
	s.mu.Unlock()
	return true
}

// A shard's full offer includes its children. Exclusive ledger bytes are NOT
// its reclamation potential. Children may be evicted separately first; the
// manager revalidates registrations and books their union only once.
func (s *storageShard) evictionOffer(currentSize int64) evictionOffer {
	if !s.mu.TryRLock() {
		return evictionOffer{}
	}
	defer s.mu.RUnlock()
	if s.persistenceInUse() || s.pendingVisibility() {
		return evictionOffer{}
	}
	if s.state() == WRITE && s.main_count == 0 && len(s.deltaRows()) == 0 {
		return evictionOffer{}
	}
	if s.t != nil && (s.t.PersistencyMode == Memory ||
		(s.t.PersistencyMode != Cache && (len(s.deltaRows()) > 0 || s.deletions.Count() > 0 || s.hasPendingComputedWritesLocked()))) {
		return evictionOffer{}
	}
	if !s.indexMutex.TryLock() {
		return evictionOffer{}
	}
	indexes := s.Indexes
	s.indexMutex.Unlock()
	full := currentSize
	for _, index := range indexes {
		if item := GlobalCache.itemMap[index]; item != nil {
			full += item.size
		}
	}
	for column, size := range s.tempColumnBytes {
		if item := GlobalCache.itemMap[column]; item != nil {
			full += min(size, item.size)
		}
	}
	for _, column := range s.columns {
		if !visitColumnCaches(column, true, func(owner any) bool {
			if item := GlobalCache.itemMap[owner]; item != nil {
				full += item.size
			}
			return true
		}) {
			return evictionOffer{}
		}
	}
	return evictionOffer{fullBytes: full}
}

func (s *storageShard) evict(mode evictionMode, currentSize int64, freedByType *[numEvictableTypes]int64) evictionResult {
	if mode != evictFull {
		return evictionResult{}
	}
	var ok bool
	if s.t != nil && s.t.PersistencyMode == Cache {
		ok = cacheShardCleanup(s, freedByType)
	} else {
		ok = shardCleanup(s, freedByType)
	}
	return evictionResult{success: ok, fullyEvicted: ok, freedBytes: currentSize}
}

// Called on the manager goroutine under the shard lock. A busy child remains
// registered and prevents parent release. Never book a failed TryLock as freed.
func (s *storageShard) evictChildrenLocked(freedByType *[numEvictableTypes]int64) bool {
	for _, index := range s.Indexes {
		if !index.evict(evictFull, 0, freedByType).success {
			return false
		}
		GlobalCache.removeInternal(index, freedByType)
	}
	for _, column := range s.columns {
		if !evictColumnCaches(column, freedByType) {
			return false
		}
	}
	return true
}

// Book temporary column payload only when this shard actually detaches it.
// Merely evicting child caches is insufficient: another shard may prevent a
// parent table eviction, leaving these column buffers resident and usable.
func (s *storageShard) releaseTempColumnBytesLocked(freedByType *[numEvictableTypes]int64) {
	for column, size := range s.tempColumnBytes {
		if item := GlobalCache.itemMap[column]; item != nil {
			freed := min(size, item.size)
			GlobalCache.updateSizeInternal(column, -freed)
			if freedByType != nil {
				freedByType[TypeTempColumn] += freed
			}
		}
	}
	clear(s.tempColumnBytes)
}

func evictColumnCaches(column ColumnStorage, freedByType *[numEvictableTypes]int64) bool {
	return visitColumnCaches(column, true, func(owner any) bool {
		if item := GlobalCache.itemMap[owner]; item != nil {
			result := item.object.evict(evictFull, item.size, freedByType)
			if !result.success || !result.fullyEvicted {
				return false
			}
			GlobalCache.removeInternal(owner, freedByType)
		}
		return true
	})
}

func shardLastUsed(ptr any) time.Time {
	return time.Unix(0, int64(atomic.LoadUint64(&ptr.(*storageShard).lastAccessed)))
}

// cacheShardCleanup is called by the CacheManager when evicting a Cache-engine shard.
// Unlike shardCleanup, it forcibly clears in-flight deltas since there is no disk backing.
func cacheShardCleanup(ptr any, freedByType *[numEvictableTypes]int64) bool {
	s := ptr.(*storageShard)
	handover, available := s.claimEviction()
	if !available {
		return false
	}
	if handover != nil {
		defer handover.Release()
	}
	if !s.mu.TryLock() {
		return false // shard is in use, retry later
	}
	if s.persistenceInUse() || s.pendingVisibility() {
		s.mu.Unlock()
		return false
	}
	if !s.evictChildrenLocked(freedByType) {
		s.mu.Unlock()
		return false
	}
	// clear in-memory data (no disk backing to flush to)
	s.releaseTempColumnBytesLocked(freedByType)
	s.publishDeltaRows(nil)
	s.plannerDeltaRows.Store(0)
	s.deletions.Reset()
	s.main_count = 0
	s.plannerMainRows.Store(0)
	for col := range s.columns {
		s.columns[col] = nil
	}
	s.t.cacheGeneration.Add(1)
	// COLD: on next access ensureLoaded re-initialises as empty and re-registers
	s.setState(COLD)
	s.mu.Unlock()
	return true
}

// home is the database whose backend, transaction log and blob store own
// this shard's files.
func (s *storageShard) home() *database {
	if s.catalogHome != nil {
		return s.catalogHome
	}
	if s.t == nil {
		return nil
	}
	return s.t.schema
}

// Native workspaces own no column, blob or WAL files. Their physical profile
// follows the immutable native generation, not current scope membership: an old
// pinned shard can finish retirement after its scope detached the table. Actual
// catalogue shards always retain their explicit durable backend in catalogHome.
// This is physical ownership only; it grants no read, DDL or mutation authority.
func (s *storageShard) volatilePhysicalGeneration() bool {
	if s.catalogHome != nil {
		return false
	}
	target := s.t
	if target.RuntimeOnly && target.isEphemeralQueryTable() {
		return true
	}
	return target.Ephemeral && target.PersistencyMode == Memory &&
		(target.relationLifetime != nil ||
			target.transitionRelation != nil && target.transitionRelation.table == target)
}

// durableColumns reports whether rebuild must sync column files before a
// schema.json commit may reference them.
func (s *storageShard) durableColumns() bool {
	return s.t.PersistencyMode == Safe || s.catalogDurable
}

func NewShard(t *table) *storageShard {
	result := new(storageShard)
	result.uuid, _ = uuid.NewRandom()
	result.t = t
	result.columns = make(map[string]ColumnStorage)
	result.deltaColumns = make(map[string]int)
	result.deletions.Reset()
	for _, column := range t.Columns {
		// Computation belongs to the table definition, not to the shards that
		// happened to exist when createcolumn first prepared its values.
		if proxy := result.makeComputedColumnProxy(column.Name, column); proxy != nil {
			result.columns[column.Name] = proxy
		} else {
			result.columns[column.Name] = new(StorageSparse)
		}
	}
	if (t.PersistencyMode == Safe || t.PersistencyMode == Logged) && !nativeCatalogRelation(t) {
		result.logfile = result.home().persistence.OpenLog(result.uuid.String())
	}
	// Newly created shards are live/writable, not cold
	result.setState(WRITE)
	if r := activeReplication(t.schema); r != nil && validReplicaDatabase(t.schema.Name) && !t.isEphemeralQueryTable() {
		r.declareShard(result, r.id, true)
	}
	return result
}

func (t *storageShard) Count() uint32 {
	return t.main_count + uint32(len(t.deltaRows())) - uint32(t.deletions.Count())
}

// SetShardWriteLocked updates the mapper's lock state after an external lock release.
func (m *ShardMapReducer) SetShardWriteLocked(locked bool) {
	m.shardWriteLocked = locked
}

// runWithWriteLockReleased lets trigger code execute without holding shard.mu.
// The ownership markers must disappear together with the physical lock:
// nested trigger queries use them to decide whether they have to acquire the
// shard lock themselves. Leaving either marker published makes a nested update
// believe it owns an unlocked RWMutex and can end in an unmatched Unlock.
func (t *storageShard) runWithWriteLockReleased(currentTx *TxContext, fn func()) {
	hadTxOwner := currentTx != nil && currentTx.HasShardWrite(t)
	if hadTxOwner {
		currentTx.ExitShardWrite(t)
	}
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		if hadTxOwner {
			currentTx.EnterShardWrite(t)
		}
	}()
	fn()
}

// hasWriteOwnerForTx identifies nested storage work which carries the same
// explicit transaction as the surrounding mutation. Such work already runs
// under the shard write lock and must not try to acquire its read side again.
func (t *storageShard) hasWriteOwnerForTx(currentTx *TxContext) bool {
	return currentTx != nil && currentTx.HasShardWrite(t)
}

// rowValueByRecidLocked reads a column value for a recid. Caller must hold t.mu.
func (t *storageShard) rowValueByRecidLocked(recid uint32, col string, tx *TxContext, initial *nativeColumnInitialInput) scm.Scmer {
	if recid < t.main_count {
		cs := t.getColumnStorageInput(col, true, initial, tx)
		return cs.GetValue(recid)
	}
	return t.getDeltaInput(int(recid-t.main_count), col, initial)
}

// resolveVisiblePrimaryRecidLocked maps a stale/deleted recid to the currently
// visible row with the same PRIMARY key. Caller must hold t.mu.
func (t *storageShard) resolveVisiblePrimaryRecidLocked(staleRecid uint32, input *nativeMutationInput, tx *TxContext, initial *nativeColumnInitialInput) (uint32, bool) {
	var primaryCols []string
	for _, uk := range mutationUniqueKeys(t.t, input) {
		if uk.Id == "PRIMARY" {
			primaryCols = uk.Cols
			break
		}
	}
	if len(primaryCols) == 0 {
		return 0, false
	}

	key := make([]scm.Scmer, len(primaryCols))
	for i, col := range primaryCols {
		key[i] = t.rowValueByRecidLocked(staleRecid, col, tx, initial)
	}

	limit := t.main_count + uint32(len(t.deltaRows()))
	for recid := limit; recid > 0; recid-- {
		candidate := recid - 1
		if candidate == staleRecid || t.deletions.Get(uint(candidate)) {
			continue
		}
		match := true
		for i, col := range primaryCols {
			if !scm.Equal(t.rowValueByRecidLocked(candidate, col, tx, initial), key[i]) {
				match = false
				break
			}
		}
		if match {
			return candidate, true
		}
	}
	return 0, false
}

func (t *storageShard) UpdateFunction(idx uint32, withTrigger bool, alreadyLocked bool, currentTx *TxContext, uniqueGuard *uniqueWriteGuard) func(...scm.Scmer) scm.Scmer {
	input := currentTx.mutationInputFor(t.t)
	initializedColumns := t.initializedColumnInput(t.t.bindColumnInput(currentTx))
	var eventWriter *nativeMutationEventWriter
	var assignments nativeMutationAssignments
	exactUpdate := false
	if withTrigger && currentTx != nil && currentTx.mutationOperation != nil {
		var event nativeMutationEvent
		eventWriter, event, assignments = currentTx.mutationOperation.eventWriter(t)
		exactUpdate = event == nativeMutationUpdate
	}
	declarations := mutationColumns(t.t, currentTx, input, eventWriter)
	update := t.UpdateFunctionBatch(idx, withTrigger, alreadyLocked, nil, nil, currentTx, uniqueGuard, eventWriter, declarations, input, initializedColumns, exactUpdate, assignments, true)
	return func(a ...scm.Scmer) scm.Scmer {
		if scope := t.t.callerRelationScope(); scope != nil && !t.t.callerInputBorrowed(currentTx) {
			leave := scope.beginDataUse(currentTx)
			defer leave()
		}
		if currentTx != nil && currentTx.mutationOperation != nil {
			leave := currentTx.mutationOperation.borrowMutation(currentTx)
			defer func() {
				failure := recover()
				leave(failure)
				if failure != nil {
					panic(failure)
				}
			}()
		}

		if currentTx != nil {
			currentTx.admitCatalogMutation(t.t)
			currentTx.noteNativeRowAccess(t.t)
		}
		t.t.beginContributionMutation()
		defer t.t.endContributionMutation()
		if uniqueGuard == nil && !alreadyLocked && (!exactUpdate || len(a) == 0) {
			guard, current, found := t.guardUniqueRow(idx, currentTx, input, initializedColumns)
			if !found {
				return scm.NewBool(false)
			}
			if guard != nil {
				defer guard.release()
				return t.UpdateFunctionBatch(current, withTrigger, alreadyLocked, nil, nil, currentTx, guard, eventWriter, declarations, input, initializedColumns, exactUpdate, assignments, true)(a...)
			}
		}
		return update(a...)
	}
}

// sameUpdateValue decides whether an already prepared native scalar can be
// discarded, not whether two SQL operands compare equal. Frontends own casts
// and declared types before this boundary. Coercion here would lose assigned
// text, integer precision, floating signs or date formatting. Physical string
// encodings still compare by their byte value without forcing a replacement.
func sameUpdateValue(a, b scm.Scmer) bool {
	if a.GetTag() != b.GetTag() && !(a.IsString() && b.IsString()) {
		return false
	}
	if a.IsBSON() {
		return scm.BSONBytesEqual(a, b)
	}
	if a.IsDate() {
		return a.Int() == b.Int() && a.DateNanosecond() == b.DateNanosecond() && a.DateZone() == b.DateZone()
	}
	if a.IsFloat() {
		return math.Float64bits(a.Float()) == math.Float64bits(b.Float())
	}
	return scm.Equal(a, b)
}

func isRuntimeComputedColumn(colDesc *column) bool {
	return len(colDesc.OrcSortCols) > 0 || !colDesc.Computor.IsNil() || len(colDesc.ComputorInputCols) > 0
}

func (t *storageShard) UpdateFunctionBatch(idx uint32, withTrigger bool, alreadyLocked bool, batch *triggerBatch, deletedRows *uint64, currentTx *TxContext, uniqueGuard *uniqueWriteGuard, eventWriter *nativeMutationEventWriter, declarations []*column, input *nativeMutationInput, initializedColumns *nativeColumnInitialInput, exactUpdate bool, assignments nativeMutationAssignments, borrowedScope bool) func(...scm.Scmer) scm.Scmer {
	return t.updateFunctionBatch(idx, withTrigger, alreadyLocked, batch, deletedRows, currentTx, uniqueGuard, eventWriter, declarations, input, initializedColumns, exactUpdate, assignments, borrowedScope, 0, false, scm.NewNil())
}

// Only the native catalog editor supplies the final write capability.
func (t *storageShard) updateFunctionBatch(idx uint32, withTrigger bool, alreadyLocked bool, batch *triggerBatch, deletedRows *uint64, currentTx *TxContext, uniqueGuard *uniqueWriteGuard, eventWriter *nativeMutationEventWriter, declarations []*column, input *nativeMutationInput, initializedColumns *nativeColumnInitialInput, exactUpdate bool, assignments nativeMutationAssignments, borrowedScope bool, repeatDistance int, catalogWrite bool, cursorExtent scm.Scmer) func(...scm.Scmer) scm.Scmer {
	if catalogWrite && !nativeCatalogRelation(t.t) {
		panic("catalog write capability requires a native catalog relation")
	}
	identityName := ""
	for _, declaration := range declarations {
		if declaration.AutoIncrement {
			identityName = declaration.Name
			break
		}
	}
	programInput := mutationTriggerProgramInput(input)
	boundUpdateTriggers, boundDeleteTriggers := false, false
	if programInput != nil {
		boundUpdateTriggers = len(programInput.beforeUpdate) != 0 || len(programInput.afterUpdate) != 0
		boundDeleteTriggers = len(programInput.beforeDelete) != 0 || len(programInput.afterDelete) != 0
	}
	initialUniqueGuard := uniqueGuard
	var originalState *transactionState
	if exactUpdate {
		originalState = currentTx.transactionState
	}
	// returns a callback with which you can delete or update an item
	return func(a ...scm.Scmer) scm.Scmer {
		if !catalogWrite {
			requireCatalogDML(t.t)
		}
		if scope := t.t.callerRelationScope(); scope != nil && !borrowedScope && !t.t.callerInputBorrowed(currentTx) {
			// Only a legacy or unmatched native invocation needs this borrow.
			// Normal admitted SQL batches keep their exact producer input.
			leave := scope.beginDataUse(currentTx)
			defer leave()
		}
		hasUpdateTriggers, hasDeleteTriggers := boundUpdateTriggers, boundDeleteTriggers
		if programInput == nil {
			// Legacy raw callbacks can outlive their original scan. Preserve
			// their existing public-header selection; only bound input is frozen.
			hasUpdateTriggers = len(t.t.Triggers) != 0
			hasDeleteTriggers = hasUpdateTriggers
		}

		if exactUpdate && (currentTx.transactionState != originalState || currentTx.State != TxActive) {
			panic("native mutation callback lost its original transaction")
		}
		if exactUpdate && len(a) == 0 {
			panic("native mutation callback does not match its declared UPDATE operation")
		}
		keys := mutationUniqueKeys(t.t, input)
		if input != nil && (len(a) == 0 && input.event != nativeMutationDelete || len(a) != 0 && input.event != nativeMutationUpdate) {
			panic("private declaration input requires its checked UPDATE producer")
		}
		if t.t.mutationReadOnly {
			panic("native result relation is read-only")
		}
		if withTrigger {
			event := nativeMutationDelete
			if len(a) != 0 {
				event = nativeMutationUpdate
			}
			t.t.requireStatementTriggerMutation(currentTx, event)
		}
		if currentTx != nil {
			currentTx.admitCatalogMutation(t.t)
			currentTx.noteNativeRowAccess(t.t)
		}
		uniqueGuard := initialUniqueGuard
		if exactUpdate && initialUniqueGuard != nil && initialUniqueGuard.mutation != nil {
			// This guard retains the scan's native BEFORE/MOSI writer and AFTER
			// queue. Key stripes acquired by one sink must not escape into the
			// next mapper/RHS; its physical replacement is already complete.
			defer func() {
				if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, initialUniqueGuard.releaseKeys)
				} else {
					initialUniqueGuard.releaseKeys()
				}
			}()
		}
		var retainedUnique *uniqueWriteGuard
		completed := false
		defer func() {
			if retainedUnique != nil {
				defer func() {
					if alreadyLocked && len(retainedUnique.afterTriggers) != 0 {
						t.runWithWriteLockReleased(currentTx, retainedUnique.release)
					} else {
						retainedUnique.release()
					}
				}()
				if retainedUnique.reservations != nil {
					retainedUnique.reservations.close(completed)
				}
			}
		}()
		//fmt.Println("update/delete", a)
		// FK checks are enforced via auto-generated system triggers (see createforeignkey)

		attestReplacement := exactUpdate
		result := false // result = true when update was possible; false if there was a RESTRICT
		var targetIdx uint32
		if !exactUpdate {
			targetIdx = idx
		}
		var maintenanceNext *storageShard
		var forwarding *recMapTarget
		if len(a) > 0 {
			// update command
			t.t.requireCheckMutation(currentTx, "UPDATE")
			var eventOldRow dataset
			var eventChunk nativeMutationEventChunk
			var finalValidators []TriggerDescription
			var triggerOldRow, triggerNewRow dataset // for AFTER UPDATE triggers
			var newRecid uint32                      // recid of the newly inserted row (for tx undo)
			var dualWriteCols []string               // captured for dual-write forwarding
			var dualWriteRow [][]scm.Scmer           // captured for dual-write forwarding
			var successorBarriers []replacementWALBarrier
			replacementComplete := false
			if currentTx == nil && t.t.PersistencyMode == Safe {
				defer func() {
					// Every acquired generation unwinds even if mutation or fsync
					// panics. The entries belong to this invocation, never a registry.
					defer func() {
						for _, barrier := range successorBarriers {
							if barrier.generation != nil {
								barrier.generation.releaseOperation()
							}
						}
					}()
					if !replacementComplete || !result {
						return
					}
					flush := func() {
						generation := t.generation.Load()
						if t.logfile != nil && (generation == nil || !generation.retired.Load()) {
							t.logfile.Flush(true)
						}
						for _, barrier := range successorBarriers {
							barrier.flush()
						}
					}
					if alreadyLocked {
						t.runWithWriteLockReleased(currentTx, flush)
					} else {
						flush()
					}
				}()
			}
			// Build a row in schema-column order from a delta-ordered row buffer.
			schemaRowFromDelta := func(deltaRow dataset) dataset {
				row := make(dataset, len(declarations))
				for i, colDesc := range declarations {
					if colidx, ok := t.deltaColumns[colDesc.Name]; ok && colidx < len(deltaRow) {
						row[i] = deltaRow[colidx]
					} else {
						row[i] = scm.NewNil()
					}
				}
				return row
			}
			func() {
				if !alreadyLocked {
					t.mu.Lock()         // write lock
					defer t.mu.Unlock() // write lock
				}
				if exactUpdate {
					// This coordinate belongs to this callback. Only its own successful
					// replacement below can advance it; another row with the same key
					// is never a substitute for the row used to evaluate the mapper.
					targetIdx = idx
					if !currentTx.IsVisible(t, targetIdx) {
						panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
					}
				}

				// For non-ACID updates, callbacks may race on stale recids that are
				// already deleted by a concurrent writer. Follow to the currently
				// visible row with the same PRIMARY key.
				if !exactUpdate && (currentTx == nil || currentTx.Mode != TxACID) && t.deletions.Get(uint(targetIdx)) {
					followed := false
					for attempt := 0; attempt < 256; attempt++ {
						if followIdx, ok := t.resolveVisiblePrimaryRecidLocked(targetIdx, input, currentTx, initializedColumns); ok {
							targetIdx = followIdx
							followed = true
							break
						}
						// If we own the lock from caller context we cannot release it
						// here; in this case, resolving failed for this recid.
						if alreadyLocked {
							break
						}
						// Another writer may be between temporary delete and
						// insert publication. Yield and retry.
						if attempt < 255 {
							t.mu.Unlock()
							runtime.Gosched()
							t.mu.Lock()
						}
					}
					if !followed {
						return
					}
				}

				t.checkRowWriteLocked(currentTx, targetIdx)
				// update statement -> also perform an insert
				// TODO: check if we can do in-place editing in the delta storage (if idx > t.main_count)
				changes := mustScmerSlice(a[0], "update changes")
				uniqueColsSet := make(map[string]bool)
				for _, uk := range keys {
					for _, col := range uk.Cols {
						uniqueColsSet[col] = true
					}
				}
				uniqueColsTouched := false
				// Build a complete row using schema columns (not only currently
				// loaded shard columns). Otherwise UPDATEs on a subset of columns
				// can write delta rows that miss PK/other fields.
				d2 := make([]scm.Scmer, 0, len(declarations))
				for _, colDesc := range declarations {
					if isRuntimeComputedColumn(colDesc) {
						continue
					}
					k := colDesc.Name
					cs := t.getColumnStorageInput(k, true, initializedColumns, currentTx)
					colidx, ok := t.deltaColumns[k]
					if !ok {
						colidx = len(t.deltaColumns)
						t.deltaColumns[k] = colidx
					}
					for len(d2) <= colidx {
						d2 = append(d2, scm.NewNil())
					}
					if targetIdx < t.main_count {
						d2[colidx] = cs.GetValue(targetIdx)
					} else {
						d2[colidx] = t.getDeltaInput(int(targetIdx-t.main_count), k, initializedColumns)
					}
				}
				buildPayload := func() ([]string, []scm.Scmer) {
					pCols := make([]string, 0, len(declarations))
					pRow := make([]scm.Scmer, 0, len(declarations))
					for _, colDesc := range declarations {
						if isRuntimeComputedColumn(colDesc) {
							continue
						}
						colName := colDesc.Name
						pos, ok := t.deltaColumns[colName]
						if !ok || pos >= len(d2) {
							continue
						}
						pCols = append(pCols, colName)
						pRow = append(pRow, d2[pos])
					}
					return pCols, pRow
				}
				identityPosition := -1
				previousIdentity := scm.NewNil()
				if identityName != "" {
					if position, exists := t.deltaColumns[identityName]; exists {
						identityPosition, previousIdentity = position, d2[position]
					}
				}
				// now d2 contains the old row values
				var oldDeltaRow dataset
				if hasUpdateTriggers {
					oldDeltaRow = append(dataset{}, d2...)
				}
				if eventWriter != nil {
					eventOldRow = schemaRowFromDelta(d2)
				}
				// copy slice for triggers before modifying (scheme values are immutable, but Go slice is modified)
				if withTrigger && hasUpdateTriggers {
					triggerOldRow = schemaRowFromDelta(d2)
				}
				for j := 0; j < len(changes); j += 2 {
					name := scm.String(changes[j])
					if assignments != nil {
						if _, declared := assignments[name]; !declared {
							panic("native UPDATE assignment is outside its declared columns: " + name)
						}
					}
					colidx, ok := t.deltaColumns[name]
					if !ok {
						panic("UPDATE on invalid column: " + name)
					}
					newVal := changes[j+1]
					// apply type sanitizer
					for _, colDesc := range declarations {
						if colDesc.Name == name && colDesc.sanitizer != nil {
							newVal = colDesc.sanitizer(newVal)
							break
						}
					}
					if !sameUpdateValue(d2[colidx], newVal) {
						d2[colidx] = newVal
						result = true // mark that something has changed
						if uniqueColsSet[name] {
							uniqueColsTouched = true
						}
					}
				}
				// Execute BEFORE UPDATE triggers (can modify d2)
				if withTrigger && triggerOldRow != nil {
					newSchemaRow := schemaRowFromDelta(d2)
					// Both paths hold shard.mu here: either the mapper supplied
					// it or this callback acquired it above. Trigger lookup and
					// execution must release it before taking any table locks.
					// An admitted UPDATE validates its original physical version
					// again below; a conflicting nested write never replays these
					// trigger effects or redirects the callback by PRIMARY key.
					t.runWithWriteLockReleased(currentTx, func() {
						// Releasing distributed keys can wait for peer callbacks.
						// Keep the native writer, but never wait under shard.mu.
						if uniqueGuard != nil {
							uniqueGuard.releaseKeys()
						}
						newSchemaRow, finalValidators = t.t.ExecuteBeforeUpdateTriggers(triggerOldRow, newSchemaRow, currentTx, input, declarations)
					})
					// Write trigger-mutated schema values back to delta row layout.
					for i, colDesc := range declarations {
						if colidx, ok := t.deltaColumns[colDesc.Name]; ok && colidx < len(d2) && i < len(newSchemaRow) {
							d2[colidx] = newSchemaRow[i]
						}
					}
					// BEFORE triggers may change typed/NOT NULL columns; sanitize again.
					for _, colDesc := range declarations {
						if colDesc.sanitizer == nil {
							continue
						}
						if pos, ok := t.deltaColumns[colDesc.Name]; ok && pos < len(d2) {
							d2[pos] = colDesc.sanitizer(d2[pos])
						}
					}
					// Recheck if anything changed after trigger modifications
					result = false
					for i, v := range d2 {
						if i < len(oldDeltaRow) && !sameUpdateValue(oldDeltaRow[i], v) {
							result = true
							break
						}
					}
					if !result && len(d2) != len(oldDeltaRow) {
						result = true
					}
				}

				// CHECK may consume invocation context. Even a same-value UPDATE
				// validates final normalized values before the physical no-op skip.
				if len(finalValidators) != 0 {
					newRow := schemaRowFromDelta(d2)
					t.runWithWriteLockReleased(currentTx, func() {
						t.t.validateFinalUpdateRow(declarations, triggerOldRow, newRow, finalValidators, currentTx)
					})
				}
				// Native AUTO_INCREMENT assignments share the same allocator as
				// INSERT. Only a changed identity input needs preparation; ordinary
				// row replacements/forwarding must never reserve again in the sink.
				if identityPosition >= 0 && !sameUpdateValue(previousIdentity, d2[identityPosition]) {
					// Releasing physical/key ownership creates a version boundary
					// even for a raw callback. Reuse the existing exact physical
					// replacement attestation after reservation, including forwarded
					// generations; this grants no new mutation input authority.
					attestReplacement = true
					value := d2[identityPosition]
					t.runWithWriteLockReleased(currentTx, func() {
						if uniqueGuard != nil {
							uniqueGuard.releaseKeys()
						}
						_, rows, _ := t.t.prepareInsertIDs([]string{identityName}, [][]scm.Scmer{{value}}, nil, declarations, currentTx)
						value = rows[0][0]
					})
					d2[identityPosition] = value
				}
				t.checkRowWriteLocked(currentTx, targetIdx)
				if attestReplacement && !currentTx.IsVisible(t, targetIdx) {
					panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
				}
				if !result { // only do a write if something changed
					// A matched UPDATE still dispatches AFTER callbacks. Preserve
					// its final NEW values even when no replacement is necessary;
					// a missing row would turn an unchanged FK key into NULL.
					if withTrigger && triggerOldRow != nil {
						triggerNewRow = schemaRowFromDelta(d2)
					}
					if attestReplacement || t.nextReady.Load() {
						locked := t.lockReplacementSuccessors(targetIdx, currentTx)
						defer unlockReplacementSuccessors(locked)
					}
					if eventWriter != nil {
						eventChunk = eventWriter.capture(nativeMutationUpdate, eventOldRow, schemaRowFromDelta(d2))
					}
					return // leave inner func to unlock
				}

				// Only re-run global unique collision scans when at least one
				// unique key column value actually changed.
				uniqueColsChanged := uniqueColsTouched
				if keys != nil && hasUpdateTriggers {
					// BEFORE UPDATE triggers may touch unique columns even if they
					// are not present in the explicit UPDATE assignment list.
					uniqueColsChanged = false
					for _, uk := range keys {
						for _, ucol := range uk.Cols {
							colidx, ok := t.deltaColumns[ucol]
							if ok && colidx < len(oldDeltaRow) && colidx < len(d2) && !sameUpdateValue(oldDeltaRow[colidx], d2[colidx]) {
								uniqueColsChanged = true
								break
							}
						}
						if uniqueColsChanged {
							break
						}
					}
				}

				// save new row for triggers (d2 now contains new values)
				if withTrigger && hasUpdateTriggers {
					triggerNewRow = schemaRowFromDelta(d2)
				}

				// Route the completed UPDATE image, including changes made by BEFORE.
				// A replacement in another partition is one UPDATE, never a pair
				// of logical INSERT and DELETE operations.
				var destination *storageShard
				if topology := t.generation.Load(); topology != nil && topology.mode == ShardModePartition {
					if target := topology.updateDestination(t.deltaColumns, d2); target != t && target.uuid != t.uuid {
						destination = target
					}
				}
				acidMode := currentTx != nil && currentTx.Mode == TxACID
				if destination != nil && sharedClusterSource(t.t) {
					if !acidMode {
						var write WriteAccess
						t.runWithWriteLockReleased(currentTx, func() {
							if destination.state() == COLD && !GlobalCache.canLoadClusterShard(nil) {
								panic(sqldb.NewSQLError1(1114, "HY000", "Insufficient local shard capacity for partition UPDATE"))
							}
							write = destination.localPartitionWriter(currentTx)
						})
						defer write.Release()
						if !cursorExtent.IsNil() {
							t.runWithWriteLockReleased(currentTx, func() {
								write.shard.registerCursorExtent(currentTx, cursorExtent)
							})
						}
					} else if uniqueGuard == nil {
						t.runWithWriteLockReleased(currentTx, func() {
							t.t.admitPartitionDestination(destination, currentTx)
						})
						if currentTx.State != TxActive || exactUpdate && currentTx.transactionState != originalState {
							panic("partition UPDATE lost its original transaction")
						}
					}
					t.checkPartitionUpdate()
					if currentTx != nil && !currentTx.IsVisible(t, targetIdx) || currentTx == nil && t.deletions.Get(uint(targetIdx)) {
						panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
					}
				}
				uniqueCheckNeeded := keys != nil && uniqueColsChanged || destination != nil && t.t.uniqueUsesMOSI()
				acquireUpdateKeys := func(needed uniqueWriteGuard) {
					if !exactUpdate || uniqueGuard != nil && (uniqueGuard.mutation == nil || uniqueGuard.held) {
						// Borrowed collision ownership keeps its existing nonblocking
						// extension contract; it may already hold other key stripes.
						if uniqueGuard == nil {
							if !needed.tryLock() {
								panic(sqldb.NewSQLError1(1213, "40001", "Concurrent UNIQUE key change; retry transaction"))
							}
							needed.ownedShard = t
							retainedUnique, uniqueGuard = &needed, &needed
						} else {
							uniqueGuard.extend(needed.mask)
						}
						return
					}
					// A first stripe miss can be another row sharing this bounded
					// hash domain. Wait without the physical mutex, after RHS/BEFORE,
					// rather than treating ordinary parallel work as a row conflict.
					if uniqueGuard == nil {
						needed.ownedShard = t
						retainedUnique, uniqueGuard = &needed, &needed
					} else {
						uniqueGuard.mask = needed.mask
					}
					t.runWithWriteLockReleased(currentTx, uniqueGuard.lock)
					if currentTx.transactionState != originalState || currentTx.State != TxActive {
						panic("native mutation callback lost its original transaction")
					}
					if !currentTx.IsVisible(t, targetIdx) {
						panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
					}
				}
				if attestReplacement && len(keys) != 0 && !uniqueCheckNeeded {
					payloadCols, payloadRow := buildPayload()
					oldRow := make([]scm.Scmer, len(payloadCols))
					for i, name := range payloadCols {
						oldRow[i] = t.rowValueByRecidLocked(targetIdx, name, currentTx, initializedColumns)
					}
					needed := t.t.guardUniqueWrites(payloadCols, [][]scm.Scmer{payloadRow, oldRow}, false, 0, currentTx, input)
					acquireUpdateKeys(needed)
				}

				// unique constraint checking
				if uniqueCheckNeeded {
					payloadCols, payloadRow := buildPayload()
					oldRow := make([]scm.Scmer, len(payloadCols))
					for i, name := range payloadCols {
						oldRow[i] = t.rowValueByRecidLocked(targetIdx, name, currentTx, initializedColumns)
					}
					needed := t.t.guardUniqueWrites(payloadCols, [][]scm.Scmer{payloadRow}, false, 0, currentTx, input)
					oldKeys := t.t.guardUniqueWrites(payloadCols, [][]scm.Scmer{oldRow}, false, 0, currentTx, input)
					needed.mask.include(oldKeys.mask)
					acquireUpdateKeys(needed)
					// The actual UPDATE source owns this exact physical record. A
					// staged replacement may remain visible through original-T masks,
					// so a temporary global deletion is neither authority nor exclusion.
					exclude := &recMapTarget{shard: t, recid: targetIdx}
					func() {
						t.mu.Unlock()
						defer t.mu.Lock()
						var targets []*storageShard
						if destination != nil {
							targets = []*storageShard{destination}
						}
						t.t.ProcessUniqueCollision(payloadCols, [][]scm.Scmer{payloadRow}, false, func(values [][]scm.Scmer, validate *uniqueWriteGuard) {
							if !validate.validReads() {
								panic(uniqueReadRetry{})
							}
						}, nil, func(errmsg string, data []scm.Scmer) {
							panic(sqldb.NewSQLError1(1062, "23000", "Duplicate entry in table %s: %s", t.t.Name, errmsg))
						}, 0, currentTx, uniqueGuard, targets, input, exclude)
					}()
				} else {
					// Keep old row visible until after we inserted the replacement in
					// non-ACID mode. This avoids transient "row disappears" gaps that
					// make concurrent UPDATE scans miss rows.
					if acidMode && !attestReplacement && destination == nil && !t.nextReady.Load() {
						t.deletions.Set(uint(targetIdx), true) // staged delete in ACID overlay flow
					}
				}

				t.checkRowWriteLocked(currentTx, targetIdx)
				payloadCols, payloadRow := buildPayload()
				if destination != nil {
					t.movePreparedUpdateLocked(targetIdx, destination, payloadCols, payloadRow, currentTx, uniqueGuard)
				} else {
					var locked []*storageShard
					if attestReplacement || t.nextReady.Load() {
						locked = t.lockReplacementSuccessors(targetIdx, currentTx)
						defer unlockReplacementSuccessors(locked)
					}
					newRecid = t.replacePreparedRowLocked(targetIdx, payloadCols, payloadRow, currentTx, false, false, &successorBarriers, locked, nil, repeatDistance)
					if exactUpdate {
						idx = newRecid
					}
					// Capture for dual-write forwarding (cols/d2 are closure-local).
					// Use repartitionDualWriteActive (set after Phase B snapshot)
					// so rows already in the snapshot are not dual-written again.
					if t.t.repartitionDualWriteActive.Load() && t.t.isRepartitionSource(t) {
						dualWriteCols = payloadCols
						dualWriteRow = [][]scm.Scmer{payloadRow}
					}
				}
				if eventWriter != nil {
					eventChunk = eventWriter.capture(nativeMutationUpdate, eventOldRow, schemaRowFromDelta(d2))
				}
			}()
			replacementComplete = true
			if eventWriter != nil {
				if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, func() { eventWriter.flush(eventChunk, uniqueGuard) })
				} else {
					eventWriter.flush(eventChunk, uniqueGuard)
				}
			}
			// Dual-write: forward the new row to the secondary shard set
			if result && dualWriteRow != nil {
				t.t.dualWriteInsertFromOld(t, newRecid, dualWriteCols, dualWriteRow, currentTx)
			}
			if withTrigger && triggerOldRow != nil {
				if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, func() {
						uniqueGuard.after(uniqueAfterTrigger{table: t.t, timing: AfterUpdate, old: triggerOldRow, new: triggerNewRow, tx: currentTx, input: input})
					})
				} else {
					uniqueGuard.after(uniqueAfterTrigger{table: t.t, timing: AfterUpdate, old: triggerOldRow, new: triggerNewRow, tx: currentTx, input: input})
				}
			}
		} else {
			// delete
			var eventChunk nativeMutationEventChunk
			defer func() {
				if forwarding != nil {
					t.t.forwardingDeletes.Delete(forwarding)
				}
			}()
			var eventDeletedRow dataset
			var triggerDeletedRow dataset // for BEFORE/AFTER DELETE trigger

			// Statement transitions need the complete OLD tuple independently of
			// row programs. Read it under the same source owner before deletion.
			maintainKeys := batch != nil && batch.membershipOnly
			if eventWriter != nil || withTrigger && hasDeleteTriggers || maintainKeys {
				readDeletedRow := func() dataset {
					row := make(dataset, len(declarations))
					for i, col := range declarations {
						// Ordered cache repair needs preparation outside this lock.
						// Preserve ordinary computed OLD inputs for cache maintenance.
						if col.IsTemp && len(col.OrcSortCols) > 0 {
							row[i] = scm.NewNil()
							continue
						}
						cs := t.getColumnStorageInput(col.Name, true, initializedColumns, currentTx)
						if idx < t.main_count {
							row[i] = cs.GetValue(idx)
						} else {
							row[i] = t.getDeltaInput(int(idx-t.main_count), col.Name, initializedColumns)
						}
					}
					return row
				}

				if eventWriter != nil && eventWriter.replacement {
					// Capture the complete candidate set without deleting rows or
					// running their native row/constraint/AFTER effects. The drained
					// statement owner invokes the replacement with these immutable rows.
					accepted := false
					func() {
						if !alreadyLocked {
							t.mu.Lock()
							defer t.mu.Unlock()
						}
						eventChunk, accepted = eventWriter.captureReplacementDelete(idx, readDeletedRow())
					}()
					if alreadyLocked {
						t.runWithWriteLockReleased(currentTx, func() { eventWriter.flush(eventChunk, uniqueGuard) })
					} else {
						eventWriter.flush(eventChunk, uniqueGuard)
					}
					if accepted && deletedRows != nil {
						*deletedRows++
					}
					completed = true
					return scm.NewBool(accepted)
				}

				if alreadyLocked {
					eventDeletedRow = readDeletedRow()
				} else {
					eventDeletedRow = func() dataset {
						t.mu.RLock()
						defer t.mu.RUnlock()
						return readDeletedRow()
					}()
				}
				if maintainKeys || withTrigger && hasDeleteTriggers {
					triggerDeletedRow = eventDeletedRow
				}
			}

			if withTrigger && triggerDeletedRow != nil {
				// Execute BEFORE DELETE triggers (can abort delete by returning false)
				beforeDeleteOk := true
				if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, func() {
						if uniqueGuard != nil {
							uniqueGuard.releaseKeys()
						}
						beforeDeleteOk = t.t.ExecuteBeforeDeleteTriggers(triggerDeletedRow, currentTx, input, declarations)
					})
				} else {
					if uniqueGuard != nil {
						uniqueGuard.releaseKeys()
					}
					beforeDeleteOk = t.t.ExecuteBeforeDeleteTriggers(triggerDeletedRow, currentTx, input, declarations)
				}
				if !beforeDeleteOk {
					return scm.NewBool(false) // trigger aborted delete
				}
			}

			if tx := currentTx; tx != nil && tx.Mode == TxACID {
				func() {
					if !alreadyLocked {
						t.mu.Lock()
						defer t.mu.Unlock()
					}
					forwarding = t.beginForwardedDeleteLocked(currentTx, idx)
					// UNIQUE readers borrow this same shard lock while reading
					// the staged-row journal. Match INSERT/UPDATE's source-write
					// owner before appending an UnstageRow visibility change.
					// Staged rows remain globally hidden until native decision.
					if !tx.UnstageRow(t, idx) {
						// Pre-existing committed row: apply its delete at commit.
						tx.AddToDeleteMask(t, idx)
					}
					// Capture only the successor here; forwarding, callbacks and
					// durability work run after this short write owner returns.
					if t.nextReady.Load() {
						maintenanceNext = t.loadNext()
					}
					if eventWriter != nil {
						eventChunk = eventWriter.capture(nativeMutationDelete, eventDeletedRow, nil)
					}
					result = true
				}()
			} else {
				func() {
					if !alreadyLocked {
						t.mu.Lock()         // write lock
						defer t.mu.Unlock() // write lock
					}

					forwarding = t.beginForwardedDeleteLocked(currentTx, idx)
					t.deletions.Set(uint(idx), true) // mark as deleted
					if currentTx != nil {
						t.rollbackProtected.Set(uint(idx), true)
						currentTx.LogDelete(t, idx)
					}
					if (t.t.PersistencyMode == Safe || t.t.PersistencyMode == Logged) && t.logfile != nil {
						txID := ""
						if currentTx != nil {
							txID = currentTx.durableID()
						}
						t.writeRecoveryEntry(LogEntryDelete{idx: idx, txID: txID})
					}
					maintenanceNext = t.nextForMaintenanceLocked(&idx)
					if eventWriter != nil {
						eventChunk = eventWriter.capture(nativeMutationDelete, eventDeletedRow, nil)
					}
					result = true
				}()
				// deferred sync (shard already registered via OpenMapReducer)
				if tx == nil && t.t.PersistencyMode == Safe && t.logfile != nil {
					defer t.logfile.Flush(true)
				}
			}
			if eventWriter != nil {
				if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, func() { eventWriter.flush(eventChunk, uniqueGuard) })
				} else {
					eventWriter.flush(eventChunk, uniqueGuard)
				}
			}
			if triggerDeletedRow != nil {
				if batch != nil {
					// Batch mode: collect row, trigger fires later via Flush()
					batch.Add(triggerDeletedRow)
				} else if alreadyLocked {
					t.runWithWriteLockReleased(currentTx, func() {
						uniqueGuard.after(uniqueAfterTrigger{table: t.t, timing: AfterDelete, old: triggerDeletedRow, tx: currentTx, input: input})
					})
				} else {
					uniqueGuard.after(uniqueAfterTrigger{table: t.t, timing: AfterDelete, old: triggerDeletedRow, tx: currentTx, input: input})
				}
			}
		}
		if result {
			if len(a) == 0 && deletedRows != nil {
				*deletedRows++
			}
			// Dual-write: forward DELETE to PShards during repartition
			if t.t.repartitionDualWriteActive.Load() && t.t.isRepartitionSource(t) {
				t.t.dualWriteDelete(t, idx, currentTx)
			}
			if maintenanceNext != nil {
				// Propagate to the rebuild successor shard via the stable
				// old→new recid translation published by rebuild().
				t.propagateDeleteToNext(maintenanceNext, idx, currentTx, uniqueGuard)
			}
		}
		completed = true
		return scm.NewBool(result) // maybe instead return UpdateFunction for newly inserted item??
	}
}

// replacementWALBarrier retains an already published generation through the
// nil-transaction SAFE barrier. Unpublished successors have no generation yet;
// their current maintenance owner retains the private build/publication window.
type replacementWALBarrier struct {
	shard      *storageShard
	generation *tableShardTopology
}

func (barrier replacementWALBarrier) flush() {
	generation := barrier.generation
	if generation == nil {
		// A private successor may have been published while source ownership
		// was released. Borrow its actual existing generation when available.
		generation = barrier.shard.generation.Load()
		if generation != nil {
			if !generation.acquireOperation() {
				return // retirement already made its successor durable
			}
			defer generation.releaseOperation()
		}
	}
	if generation == nil || !generation.retired.Load() {
		barrier.shard.logfile.Flush(true)
	}
}

// lockReplacementSuccessors attests one exact physical version through ready
// rebuild mappings. The caller owns the source write lock; the returned locks
// follow the existing forward-write order and cover only the final physical
// step, never mapper/trigger execution or a UNIQUE probe. A not-ready builder
// remains protected by the source lock and its existing catch-up buffer.
func (t *storageShard) lockReplacementSuccessors(recid uint32, tx *TxContext) (locked []*storageShard) {
	complete := false
	defer func() {
		if !complete {
			unlockReplacementSuccessors(locked)
		}
	}()
	current := t
	for {
		current.checkRowWriteLocked(tx, recid)
		if tx != nil && !tx.IsVisible(current, recid) || tx == nil && current.deletions.Get(uint(recid)) {
			panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
		}
		next := current.loadNext()
		if next == nil || !current.nextReady.Load() {
			complete = true
			return locked
		}
		mapped, found := current.translateNextRecid(recid)
		if !found {
			panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
		}
		next.mu.Lock()
		locked = append(locked, next)
		current, recid = next, mapped
	}
}

func unlockReplacementSuccessors(locked []*storageShard) {
	for index := len(locked) - 1; index >= 0; index-- {
		locked[index].mu.Unlock()
	}
}

// replacePreparedRowLocked is the physical copy-on-write step shared by an
// admitted UPDATE and its rebuild replica. The complete stored payload has
// already passed logical validation/default/trigger processing at the source.
// Caller holds t.mu; no logical callbacks or UNIQUE probes run in this step.
func (t *storageShard) replacePreparedRowLocked(oldRecid uint32, columns []string, row []scm.Scmer, currentTx *TxContext, replica, oldStaged bool, successorBarriers *[]replacementWALBarrier, lockedSuccessors []*storageShard, columnsInput *tableColumnNamesSnapshot, repeatDistance int) uint32 {
	acidMode := currentTx != nil && currentTx.Mode == TxACID
	generation := t.generation.Load()
	active := generation == nil || !generation.retired.Load()
	// A retired intermediate generation carries translation and visibility to
	// its ready successor, not another WAL/transaction participant incarnation.
	journal := currentTx != nil && (!replica || active)
	newRecid := t.main_count + uint32(len(t.deltaRows()))
	t.insertDataset(columns, [][]scm.Scmer{row}, nil, nil, currentTx, columnsInput, repeatDistance)
	// Forward/log actual stored values if the native append supplied an ID.
	// Ordinary complete replacement payloads already match and need no copy.
	stored := t.deltaRows()[newRecid-t.main_count].Slice()
	for i, column := range columns {
		if row[i] != stored[t.deltaColumns[column]] {
			row = append([]scm.Scmer(nil), row...)
			for j := i; j < len(columns); j++ {
				row[j] = stored[t.deltaColumns[columns[j]]]
			}
			break
		}
	}
	if !acidMode {
		// Atomic visibility switch under shard write lock:
		// make new row hidden first, then delete old, then publish new.
		t.deletions.Set(uint(newRecid), true)
		t.deletions.Set(uint(oldRecid), true)
		t.deletions.Set(uint(newRecid), false)
		// The shard write lock serializes replacement of the current
		// visible version. Stale callbacks resolve their target above;
		// this publication preserves PRIMARY-key uniqueness directly.
	}

	if currentTx != nil && currentTx.Mode == TxACID {
		// Check if old row was staged by this tx (in UndeleteMask)
		if currentTx.UnstageRow(t, oldRecid) {
			oldStaged = true
			// Row was staged by this tx → remove from UndeleteMask.
			// Keep shard.deletions[oldRecid]=true (already globally hidden).
			// Don't add to DeleteMask (not a pre-existing row).
		} else if !oldStaged {
			// Pre-existing committed row → undo temporary global deletion
			t.deletions.Set(uint(oldRecid), false)
			if journal {
				currentTx.AddToDeleteMask(t, oldRecid)
			}
		}
		// A checkpoint copy can inherit staged provenance without having its
		// own old-row overlay yet. Such an uncommitted version stays hidden.
		if oldStaged {
			t.deletions.Set(uint(oldRecid), true)
		}
		// Stage new version: hide globally, add to undelete mask
		t.deletions.Set(uint(newRecid), true)
		t.rollbackProtected.Set(uint(newRecid), true)
		if journal {
			currentTx.AddToUndeleteMask(t, newRecid)
		}
		// Only log the insert (delete applied at commit)
		if active && (t.t.PersistencyMode == Safe || t.t.PersistencyMode == Logged) && t.logfile != nil {
			t.writeRecoveryEntry(LogEntryInsertHidden{cols: columns, values: [][]scm.Scmer{row}, txID: currentTx.durableID()})
		}
	} else {
		// Cursor-stability / no-tx: existing behavior
		if journal {
			t.rollbackProtected.Set(uint(oldRecid), true)
			// Register undo state before WAL I/O. A storage panic must
			// be able to reverse every mutation already made in memory.
			currentTx.LogDelete(t, oldRecid)
			currentTx.LogInsert(t, newRecid)
			t.inheritRowReservationLocked(currentTx, oldRecid, t, newRecid)
		}
		if active && (t.t.PersistencyMode == Safe || t.t.PersistencyMode == Logged) && t.logfile != nil {
			txID := ""
			if currentTx != nil {
				txID = currentTx.durableID()
			}
			t.writeRecoveryEntry(LogEntryDelete{idx: oldRecid, txID: txID})
			t.writeRecoveryEntry(LogEntryInsert{cols: columns, values: [][]scm.Scmer{row}, txID: txID})
		}
	}
	if next := t.nextForMaintenanceLocked(&oldRecid); next != nil {
		t.propagateUpdateToNext(next, oldRecid, newRecid, columns, row, currentTx, oldStaged, successorBarriers, lockedSuccessors, columnsInput)
	}
	return newRecid
}

// propagateUpdateToNext mirrors a completed physical replacement while the
// source mutation lock still orders writers. Every new source version receives
// its own successor version; no logical UPDATE/default/trigger runs twice.
func (t *storageShard) propagateUpdateToNext(next *storageShard, oldRecid, replacementRecid uint32, columns []string, row []scm.Scmer, currentTx *TxContext, oldStaged bool, successorBarriers *[]replacementWALBarrier, lockedSuccessors []*storageShard, columnsInput *tableColumnNamesSnapshot) {
	targetRecid, ok := t.translateNextRecid(oldRecid)
	if !ok {
		panic("completed rebuild is missing a live row translation")
	}
	if len(lockedSuccessors) != 0 {
		if lockedSuccessors[0] != next {
			panic("replacement lost its attested native successor")
		}
		lockedSuccessors = lockedSuccessors[1:]
	} else {
		next.mu.Lock()
		defer next.mu.Unlock()
	}
	generation := next.generation.Load()
	if generation != nil && generation.acquireOperation() {
		if currentTx == nil && next.t.PersistencyMode == Safe && next.logfile != nil {
			*successorBarriers = append(*successorBarriers, replacementWALBarrier{next, generation})
		} else {
			defer generation.releaseOperation()
		}
	} else if generation == nil && currentTx == nil && next.t.PersistencyMode == Safe && next.logfile != nil {
		*successorBarriers = append(*successorBarriers, replacementWALBarrier{shard: next})
	}
	nextRecid := next.replacePreparedRowLocked(targetRecid, columns, row, currentTx, true, oldStaged, successorBarriers, lockedSuccessors, columnsInput, 0)
	// This is an exact native mutation result, never a post-write delta-length
	// guess or a key lookup. Publish it before another source writer can use the
	// replacement, and preserve it for commit/rollback and later generations.
	t.recordNextInsertRange(replacementRecid, nextRecid, 1)
}

// propagateDeleteToNext uses the old→new recid translation built by rebuild()
// and extended by mirrored delta inserts. This avoids the CountUntil bug during
// batch deletes without falling back to an O(n) PK scan.
func (t *storageShard) propagateDeleteToNext(next *storageShard, oldRecid uint32, currentTx *TxContext, uniqueGuard *uniqueWriteGuard) {
	targetRecid, ok := t.translateNextRecid(oldRecid)
	if !ok {
		next.mu.Lock()
		next.mu.Unlock()
		targetRecid, ok = t.translateNextRecid(oldRecid)
	}
	if !ok {
		return
	}
	next.UpdateFunction(targetRecid, false, false, currentTx, uniqueGuard)()
}

// shardColumnReader is invocation-owned. Its main reader retains the same
// prepared representation for main and computed delta rows; physical deltas
// remain owned by the shard. Any decoded lease is released by its caller or tx.
type shardColumnReader struct {
	shard    *storageShard
	main     ColumnReader
	column   string
	computed bool
	input    *nativeColumnInitialInput
}

func (r *shardColumnReader) GetValue(idx uint32) scm.Scmer {
	if idx < r.shard.main_count || r.computed {
		return r.main.GetValue(idx)
	}
	return r.shard.getDeltaInput(int(idx-r.shard.main_count), r.column, r.input)
}

func (r *shardColumnReader) GetValueMulti(rows []uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	for i, row := range rows {
		target[i*stride] = r.GetValue(row)
	}
}

func (r *shardColumnReader) GetValueRange(start, count uint32, target []scm.Scmer, stride int) {
	if stride <= 0 {
		stride = 1
	}
	for i := uint32(0); i < count; i++ {
		target[int(i)*stride] = r.GetValue(start + i)
	}
}

func (r *shardColumnReader) release() { ReleaseColumnReader(r.main) }

func (t *storageShard) ColumnReaderTx(tx *TxContext, col string, alreadyLocked bool, hints ColumnReadHints, columnInput nativeTableInput) ColumnReader {
	// Computed readers recursively bind their input columns. A mutation scan
	// initializes them while holding this shard's write lock, recorded explicitly
	// on the transaction, so re-entering the RWMutex here would self-deadlock.
	initializedColumns := t.initializedColumnInput(columnInput)
	writeLocked := tx != nil && tx.HasShardWrite(t)
	var cstorage ColumnStorage
	if alreadyLocked && !writeLocked {
		cstorage = t.getColumnStorageRLocked(col, initializedColumns)
	} else {
		cstorage = t.getColumnStorageInput(col, writeLocked, initializedColumns, tx)
	}
	reader := newCachedColumnReaderTx(cstorage, tx, alreadyLocked || writeLocked, hints, t.t, columnInput)
	_, computed := cstorage.(*StorageComputeProxy)
	return &shardColumnReader{shard: t, main: reader, column: col, computed: computed, input: initializedColumns}
}

// breakSentinel is the panic value injected by $break pseudo-column closures.
// scan_order.go catches this type to implement early-exit (LIMIT semantics inside ORC).
type breakSentinel struct{}

type mapArgGetter func(uint32, uint32) scm.Scmer

const inlineMapReducerColumns = 8

type mapReducerBulkBuffer struct {
	values []scm.Scmer
}

var mapReducerBulkBufferPools [inlineMapReducerColumns]sync.Pool

// shardMapReducerWorkspace supplies bounded caller-owned storage for the common
// read-only mapper. Wider projections fall back to sized heap slices; mutation
// pseudo-columns use the retained general mapper because their closures may
// legitimately outlive one streaming call.
type shardMapReducerWorkspace struct {
	mainCols        [inlineMapReducerColumns]ColumnStorage
	mainBulkReaders [inlineMapReducerColumns]ColumnReader
	mainValueFuncs  [inlineMapReducerColumns]scm.JITStorageGetValueFunc
	mainMultiFuncs  [inlineMapReducerColumns]scm.JITStorageGetValueMultiFunc
	args            [inlineMapReducerColumns + 1]scm.Scmer
}

var shardMapReducerWorkspacePool = sync.Pool{
	New: func() any { return new(shardMapReducerWorkspace) },
}

func acquireShardMapReducerWorkspace() *shardMapReducerWorkspace {
	return shardMapReducerWorkspacePool.Get().(*shardMapReducerWorkspace)
}

func releaseShardMapReducerWorkspace(workspace *shardMapReducerWorkspace) {
	clear(workspace.mainCols[:])
	clear(workspace.mainBulkReaders[:])
	clear(workspace.mainValueFuncs[:])
	clear(workspace.mainMultiFuncs[:])
	clear(workspace.args[:])
	shardMapReducerWorkspacePool.Put(workspace)
}

// ShardMapReducer pre-allocates args and applies a fused map-reducer over batches of record IDs.
// Local implementation of the streaming MapReducer pattern (see todos/cluster.md §15.7).
// Stream() partitions recid batches into main/delta runs and dispatches to
// processMainBlock/processDeltaBlock – tight loops suitable for JIT compilation.
// For remote shards, Stream() will be backed by an RPC returning the accumulator per batch.
type ShardMapReducer struct {
	cursorExtent       scm.Scmer
	uniqueGuard        *uniqueWriteGuard // current mutation callback owns logical UNIQUE keys
	shard              *storageShard
	currentTx          *TxContext
	acidMode           bool
	mainGetters        []mapArgGetter
	deltaGetters       []mapArgGetter
	mainCols           []ColumnStorage                   // direct main storage access (nil for $update/$invalidate/$increment cols)
	mainBulkReaders    []ColumnReader                    // physical map columns gathered once per Stream main-record run
	mainValueFuncs     []scm.JITStorageGetValueFunc      // scalar targets resolved once; avoids interface-to-func double dispatch
	mainMultiFuncs     []scm.JITStorageGetValueMultiFunc // batch targets resolved once for main-storage prefetch
	mainValuesCompiled bool                              // every mainValueFuncs entry is available
	mainBulkValues     []scm.Scmer                       // reusable row-major buffer for every physical map column
	projectionRows     int                               // invocation-local largest already-consumed main batch
	mainBulkBuffer     *mapReducerBulkBuffer             // non-nil when mainBulkValues belongs to a width bucket
	colNames           []string                          // column names for delta getDelta access
	isUpdate           []bool                            // true for $update columns
	isInvalidate       []bool                            // true for $invalidate: columns
	invalidateProxy    []*StorageComputeProxy            // proxy per $invalidate col (nil if not found)
	isIncrement        []bool                            // true for $increment: columns
	incrementProxy     []*StorageComputeProxy            // proxy per $increment col (nil if not found)
	isSet              []bool                            // true for $set: columns
	setProxy           []*StorageComputeProxy            // proxy per $set col (nil if not found)
	hasSetCol          bool
	isBreak            []bool // true for $break column
	hasBreakCol        bool
	// tagClosure hoisted fn ptrs — allocated once per mapper, reused per row
	setClosureFn      []*func(uint32, ...scm.Scmer) scm.Scmer // per $set col
	incrClosureFn     []*func(uint32, ...scm.Scmer) scm.Scmer // per $increment col
	invClosureFn      []*func(uint32, ...scm.Scmer) scm.Scmer // per $invalidate col
	noopClosureFn     *func(uint32, ...scm.Scmer) scm.Scmer   // shared noop
	breakClosureFn    *func(uint32, ...scm.Scmer) scm.Scmer   // shared break
	args              []scm.Scmer                             // pre-allocated [accumulator, column...] buffer
	mapProgram        scm.SerialProc
	mapReduceProgram  scm.SerialProc
	mapReduceScmer    scm.Scmer // original Scmer for network serialization
	eventWriter       *nativeMutationEventWriter
	assignments       nativeMutationAssignments
	mutationInput     *nativeMutationInput
	columnInput       *nativeColumnInitialInput
	readInput         nativeTableInput
	mutationColumns   []*column            // one effective declaration contract per native input
	exactUpdate       bool                 // bound once from the actual admitted mutation event
	dataInputReleases []func()             // operator-owned target data views, never row-owned leases
	mutationFrame     *nativeMutationFrame // borrowed row/UNIQUE/batch callback payload
	vectorProc        *scm.Proc
	vectorLoopBudget  int
	vectorMinRows     int
	filteredVector    *scm.JITVectorReducer
	vectorReducer     *scm.JITVectorReducer

	bufferReduceProc  *scm.Proc // source retained for a profitable typed main-buffer specialization
	bufferReduceFn    scm.JITMapReduceBufferFunc
	bufferValueTypes  []uint8
	bufferColumnCount int
	bufferMinRows     int
	// Scan-local estimate including the current batch. Zero means that only
	// this batch is known; never infer remaining work from shard population.
	bufferRemainingRows int
	nativeColumnReducer func(scm.Scmer, []scm.Scmer) scm.Scmer
	bufferProbe         bool
	bufferBatchOnly     bool
	bufferRejected      bool
	deleteBatch         *triggerBatch // when set, DELETE triggers are batched instead of per-row
	deletedRows         uint64        // applied DELETEs, published once when the mapper flushes
	// Batched side effects: collected during scan, flushed after lock release.
	// $increment calls are aggregated per (proxy, recid) → one update per unique target.
	incrementBatch  map[*StorageComputeProxy]map[uint32]scm.Scmer // proxy → recid → accumulated delta
	invalidateBatch map[*StorageComputeProxy]map[uint32]struct{}  // proxy -> matching rows to invalidate after scan
	mainCount       uint32
	repeatDistance  int // optional preceding delta batch, in records
	hasUpdateCol    bool
	hasIncrementCol bool
	// shardWriteLocked is true when the caller already holds shard.mu (write lock)
	// and registered write ownership before opening this mapper. When true,
	// processMainBlock/processDeltaBlock must NOT try to re-acquire the lock.
	shardWriteLocked bool
	directRead       bool
}

func mapReducerCanUseReadWorkspace(cols []string) bool {
	for _, col := range cols {
		if _, ok := parseBatchPseudoColName(col); ok {
			return false
		}
		if col == "$recset_contains" || col == "$recmap_call" || col == "$record_ref" || col == "$update" || col == "$break" ||
			len(col) > 12 && col[:12] == "$orc_stored:" ||
			len(col) >= 4 && col[:4] == "NEW." ||
			len(col) > 12 && col[:12] == "$invalidate:" ||
			len(col) > 11 && col[:11] == "$increment:" ||
			len(col) > 5 && col[:5] == "$set:" {
			return false
		}
	}
	return true
}

// prepareReadMapReducerStorage assigns caller-owned fixed storage for common
// narrow projections and allocation-backed slices for unusually wide ones.
func prepareReadMapReducerStorage(mr *ShardMapReducer, workspace *shardMapReducerWorkspace, width int) {
	if width <= inlineMapReducerColumns {
		mr.mainCols = workspace.mainCols[:width]
		mr.mainBulkReaders = workspace.mainBulkReaders[:width]
		mr.mainValueFuncs = workspace.mainValueFuncs[:width]
		mr.mainMultiFuncs = workspace.mainMultiFuncs[:width]
		mr.args = workspace.args[:width+1]
	} else {
		mr.mainCols = make([]ColumnStorage, width)
		mr.mainBulkReaders = make([]ColumnReader, width)
		mr.mainValueFuncs = make([]scm.JITStorageGetValueFunc, width)
		mr.mainMultiFuncs = make([]scm.JITStorageGetValueMultiFunc, width)
		mr.args = make([]scm.Scmer, width+1)
	}
}

func prepareMapReducerCallFrame(mr *ShardMapReducer) {
	mr.args = mr.mapReduceProgram.PrepareCallFrame(mr.args)
}

// initReadMapReducer initializes an ordinary read-only mapper without the
// per-column closures required by pseudo-column and mutation scans.
func (t *storageShard) initReadMapReducer(mr *ShardMapReducer, cols []string, mapReduceFn scm.Scmer, alreadyLocked bool, currentTx *TxContext, columnInput nativeTableInput) {
	mr.readInput = columnInput
	mr.columnInput = t.initializedColumnInput(columnInput)
	mr.shard = t
	mr.currentTx = currentTx
	mr.mutationInput = currentTx.mutationInputFor(t.t)
	mr.acidMode = currentTx != nil && currentTx.Mode == TxACID
	mr.colNames = cols
	mr.mapReduceProgram = scm.PrepareSerialProc(mapReduceFn)
	prepareMapReducerCallFrame(mr)
	mr.mapReduceScmer = mapReduceFn
	mr.mainCount = t.main_count
	mr.projectionRows = 0
	mr.shardWriteLocked = alreadyLocked
	mr.directRead = true
	if len(cols) == 1 {
		mr.nativeColumnReducer = mr.mapReduceProgram.NativeColumnReducer()
	}
	mr.mainValuesCompiled = true

	for i, colName := range cols {
		mainCol := t.getColumnStorageInput(colName, alreadyLocked, mr.columnInput, currentTx)
		mainReader := newCachedColumnReaderTx(mainCol, currentTx, false, ReadAuto|readOperatorOwned, t.t, columnInput)
		mr.mainCols[i] = mainCol
		mr.mainBulkReaders[i] = mainReader
		mr.mainValueFuncs[i] = compiledColumnGetValue(mainReader)
		mr.mainMultiFuncs[i] = compiledColumnGetValueMulti(mainReader)
		if mr.mainValueFuncs[i] == nil {
			mr.mainValuesCompiled = false
		}
	}
	if mr.hasUpdateCol && activeReplication(t.t.schema) == nil {
		for _, constraint := range mutationUniqueKeys(t.t, mr.mutationInput) {
			for _, column := range constraint.Cols {
				t.getColumnStorageInput(column, alreadyLocked, mr.columnInput, currentTx)
			}
		}
	}
	mr.prepareJITBufferReducer()
}

// Keep the existing batch policy for callbacks outside the calibration.
func (m *ShardMapReducer) needsScanEstimate() bool {
	return m.vectorProc != nil || m.bufferReduceProc != nil && !m.bufferBatchOnly && (m.mapReduceProgram.Kind == scm.SerialProcJIT ||
		(m.nativeColumnReducer != nil && !m.bufferProbe))
}

func (m *ShardMapReducer) prepareJITBufferReducer() {
	kind := m.mapReduceProgram.Kind
	buffer := kind == scm.SerialProcJIT || kind == scm.SerialProcNative
	vector := m.directRead && len(m.mainCols) > 0 && len(m.mainCols) <= 7 && m.mainCount > defaultScanBufferSize && scm.JITEnabled()
	if vector {
		for i, col := range m.mainCols {
			if _, ok := boundVectorColumn(col, m.mainBulkReaders[i]); !ok {
				vector = false
				break
			}
		}
	}
	if !buffer && !vector {
		return
	}
	proc := scm.PrepareJITBufferProc(m.mapReduceScmer, len(m.mainCols)+1)
	if proc == nil {
		return
	}
	costs := scm.CurrentJITCosts()
	expressionCost, eligible := scm.JITVectorExpressionCost(proc.Body)
	if vector && eligible {
		m.vectorLoopBudget = costs.VectorLoopBudget(expressionCost, false)
		m.vectorMinRows = costs.VectorReducerBreakEven(kind, expressionCost)
		// A native one-column callback already has a direct reader. Only
		// compete for a batch when the direct path can amortize compilation.
		if kind == scm.SerialProcNative && m.nativeColumnReducer != nil && len(m.mainCols) == 1 {
			m.vectorMinRows = max(m.vectorMinRows, costs.DirectReducerBreakEven(kind))
		}
		if m.vectorMinRows <= int(m.mainCount) {
			m.vectorProc = proc
		}
	}
	if !buffer {
		return
	}
	m.bufferValueTypes = make([]uint8, len(m.mainCols))
	for index, column := range m.mainCols {
		if column == nil || m.mainBulkReaders[index] == nil {
			return
		}
		valueType := column.JITValueType()
		if prepared, ok := m.mainBulkReaders[index].(interface{ JITBatchValueType() uint8 }); ok {
			valueType = prepared.JITBatchValueType()
		} else if prepared, ok := m.mainBulkReaders[index].(interface{ JITValueType() uint8 }); ok {
			valueType = prepared.JITValueType()
		}
		if valueType == scm.JITTypeUnknown {
			return
		}
		m.bufferValueTypes[index] = valueType
	}
	minimumRows := costs.MapReduceBufferBreakEven(expressionCost, len(m.mainCols))
	probe := minimumRows == math.MaxInt
	// Expression cost counts arguments, but an indirect lambda in operator
	// position can allocate a frame per row even for a two-unit expression.
	// Only extend the horizon for the numeric subset known to the probe.
	m.bufferBatchOnly = m.mapReduceProgram.Kind == scm.SerialProcJIT && expressionCost <= costs.BufferMaxUnits &&
		!scm.JITBufferProbeSafe(proc, len(m.mainCols)+1)
	if !m.bufferBatchOnly && m.directRead && len(m.mainCols) == 1 && expressionCost <= costs.BufferMaxUnits &&
		(m.mapReduceProgram.Kind == scm.SerialProcJIT || m.nativeColumnReducer != nil) {
		// A losing direct comparison is final. A generic probe would
		// charge the more expensive multi-column loop to this callback.
		minimumRows = costs.DirectReducerBreakEven(m.mapReduceProgram.Kind)
		probe = false
	} else if probe {
		minimumRows = costs.MapReduceBufferProbeBreakEven(expressionCost, len(m.mainCols), defaultScanBufferSize)
	}
	if minimumRows > int(m.mainCount) {
		return
	}
	m.bufferReduceProc = proc
	m.bufferColumnCount = len(m.mainCols)
	m.bufferMinRows = minimumRows
	m.bufferProbe = probe
}

// MapOne evaluates the mapper for one already-visible record. Ordered scans use
// this outside shard locks for predicates that must run after global ordering.
func (m *ShardMapReducer) beginUniqueRow(id uint32) (uint32, bool) {
	if m.exactUpdate {
		// RHS execution may construct/initialize another keyed relation. It
		// cannot run under this row's node-global key stripes. The actual sink
		// validates this exact version before its physical replacement instead.
		m.shard.mu.RLock()
		visible := m.currentTx.IsVisible(m.shard, id)
		m.shard.mu.RUnlock()
		return id, visible
	}
	guard, current, found := m.shard.guardUniqueRow(id, m.currentTx, m.mutationInput, m.columnInput)
	m.uniqueGuard = guard
	return current, found
}

func (m *ShardMapReducer) endUniqueRow() {
	m.closeMutationFrame()
	if m.uniqueGuard != nil {
		m.uniqueGuard.release()
		m.uniqueGuard = nil
	}
}

func (m *ShardMapReducer) MapOne(id uint32) scm.Scmer {
	if m.directRead {
		if id < m.mainCount {
			m.prepareProjectionReaders(1)
		}
		m.loadDirectReadArgs(id, 0, false)
		return m.mapProgram.Call(m.args[1:])
	}
	defer m.closeMutationFrame()
	if m.hasUpdateCol && !m.shardWriteLocked && m.uniqueGuard == nil {
		current, found := m.beginUniqueRow(id)
		if !found {
			return scm.NewNil()
		}
		id = current
		defer m.endUniqueRow()
	}
	getters := m.mainGetters
	if id >= m.mainCount {
		getters = m.deltaGetters
	}
	for i, getter := range getters {
		m.args[i+1] = getter(id, 0)
	}
	if m.mutationFrame == nil {
		return m.mapProgram.Call(m.args[1:])
	}
	return m.callMutationMapper(func() scm.Scmer { return m.mapProgram.Call(m.args[1:]) })
}

// Only operation-bound native writers use a rowframe. Legacy native/nil-Tx
// callbacks retain their existing owner; readers/$increment do not register.
func (m *ShardMapReducer) bindMutationCallback(body func(...scm.Scmer) scm.Scmer) scm.Scmer {
	if m.currentTx == nil || m.currentTx.mutationOperation == nil {
		return scm.NewFunc(body)
	}
	operation := m.currentTx.mutationOperation
	if m.mutationFrame == nil {
		m.mutationFrame = operation.newFrame()
	}
	return scm.NewFunc(m.mutationFrame.bind(func(_ *nativeMutationScope, values ...scm.Scmer) scm.Scmer {
		defer func() {
			if failure := recover(); failure != nil {
				operation.failStatement(failure)
				panic(failure)
			}
		}()
		return body(values...)
	}))
}

func (m *ShardMapReducer) closeMutationFrame() {
	if frame := m.mutationFrame; frame != nil {
		frame.close()
		m.mutationFrame = nil
	}
}

// Join escaped active calls BEFORE the physical producer reacquires a borrowed
// write lock, returns UNIQUE rights or pools its argument/batch storage. A
// frame-backed callback acquires its own shard lock; it never borrows this one.
func (m *ShardMapReducer) callMutationMapper(body func() scm.Scmer) scm.Scmer {
	if m.mutationFrame == nil {
		return body()
	}
	var result scm.Scmer
	call := func() {
		defer m.closeMutationFrame()
		result = body()
	}
	if m.shardWriteLocked {
		m.shard.runWithWriteLockReleased(m.currentTx, call)
	} else {
		call()
	}
	return result
}

// initMapReducer initializes the general mapper, including pseudo-columns and
// mutation metadata. Retained operators allocate it through OpenMapReducer.
func (t *storageShard) initMapReducer(mr *ShardMapReducer, cols []string, mapReduceFn scm.Scmer, alreadyLocked bool, stride int, batchdata []scm.Scmer, currentTx *TxContext, columnInput nativeTableInput) {
	*mr = ShardMapReducer{
		readInput:        columnInput,
		columnInput:      t.initializedColumnInput(columnInput),
		shard:            t,
		currentTx:        currentTx,
		mutationInput:    currentTx.mutationInputFor(t.t),
		acidMode:         currentTx != nil && currentTx.Mode == TxACID,
		mainGetters:      make([]mapArgGetter, len(cols)),
		deltaGetters:     make([]mapArgGetter, len(cols)),
		mainCols:         make([]ColumnStorage, len(cols)),
		mainBulkReaders:  make([]ColumnReader, len(cols)),
		mainMultiFuncs:   make([]scm.JITStorageGetValueMultiFunc, len(cols)),
		colNames:         cols,
		args:             make([]scm.Scmer, len(cols)+1),
		mapReduceProgram: scm.PrepareSerialProc(mapReduceFn),
		mapReduceScmer:   mapReduceFn,
		mainCount:        t.main_count,
		shardWriteLocked: alreadyLocked,
	}
	prepareMapReducerCallFrame(mr)
	needsMutationMetadata := false
	for _, col := range cols {
		if col == "$update" || col == "$break" || len(col) >= 4 && col[:4] == "NEW." ||
			len(col) > 12 && col[:12] == "$invalidate:" ||
			len(col) > 11 && col[:11] == "$increment:" ||
			len(col) > 5 && col[:5] == "$set:" {
			needsMutationMetadata = true
			break
		}
	}
	if needsMutationMetadata {
		mr.isUpdate = make([]bool, len(cols))
		mr.isInvalidate = make([]bool, len(cols))
		mr.invalidateProxy = make([]*StorageComputeProxy, len(cols))
		mr.isIncrement = make([]bool, len(cols))
		mr.incrementProxy = make([]*StorageComputeProxy, len(cols))
		mr.isSet = make([]bool, len(cols))
		mr.setProxy = make([]*StorageComputeProxy, len(cols))
		mr.isBreak = make([]bool, len(cols))
		mr.setClosureFn = make([]*func(uint32, ...scm.Scmer) scm.Scmer, len(cols))
		mr.incrClosureFn = make([]*func(uint32, ...scm.Scmer) scm.Scmer, len(cols))
		mr.invClosureFn = make([]*func(uint32, ...scm.Scmer) scm.Scmer, len(cols))
	}
	hasDeleteTriggers := false
	programInput := mutationTriggerProgramInput(mr.mutationInput)
	if programInput != nil {
		hasDeleteTriggers = len(programInput.afterDelete) != 0
	} else {
		for _, tr := range t.t.Triggers {
			if tr.Timing == AfterDelete {
				hasDeleteTriggers = true
				break
			}
		}
	}
	for i, col := range cols {
		if subidx, ok := parseBatchPseudoColName(col); ok {
			mainSubidx := subidx
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return batchdata[int(batchid)*stride+mainSubidx]
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if col == "$recset_contains" {
			fnptr := recSetContainsClosure(t, nil)
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(fnptr, id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if col == "$recmap_call" {
			fnptr, finishInput := recMapCallClosure(t, currentTx)
			mr.dataInputReleases = append(mr.dataInputReleases, finishInput)
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(fnptr, id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if col == "$record_ref" {
			getter := func(id uint32, _ uint32) scm.Scmer {
				return newRecordRef(t, id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if len(col) > 12 && col[:12] == "$orc_stored:" {
			proxy, ok := t.getColumnStorageInput(col[12:], alreadyLocked, mr.columnInput, currentTx).(*StorageComputeProxy)
			if !ok || !proxy.isOrdered {
				panic("$orc_stored requires an ordered computed column")
			}
			getter := func(id uint32, _ uint32) scm.Scmer {
				return proxy.storedORCValue(id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if col == "$update" {
			mr.isUpdate[i] = true
			mr.hasUpdateCol = true
			if hasDeleteTriggers {
				mr.deleteBatch = t.t.BeginTriggerBatch(AfterDelete, true, currentTx)
			}
		} else if len(col) >= 4 && col[:4] == "NEW." {
			mr.isUpdate[i] = true // NEW. columns always return nil
			mr.hasUpdateCol = true
		} else if len(col) > 12 && col[:12] == "$invalidate:" {
			mr.isInvalidate[i] = true
			cacheColName := col[12:]
			cs := t.getColumnStorageInput(cacheColName, alreadyLocked, mr.columnInput, currentTx)
			if proxy, ok := cs.(*StorageComputeProxy); ok {
				mr.invalidateProxy[i] = proxy
			}
		} else if len(col) > 11 && col[:11] == "$increment:" {
			mr.isIncrement[i] = true
			mr.hasIncrementCol = true
			cacheColName := col[11:]
			cs := t.getColumnStorageInput(cacheColName, alreadyLocked, mr.columnInput, currentTx)
			if proxy, ok := cs.(*StorageComputeProxy); ok {
				mr.incrementProxy[i] = proxy
			}
		} else if len(col) > 5 && col[:5] == "$set:" {
			mr.isSet[i] = true
			mr.hasSetCol = true
			cacheColName := col[5:]
			cs := t.getColumnStorageInput(cacheColName, alreadyLocked, mr.columnInput, currentTx)
			if proxy, ok := cs.(*StorageComputeProxy); ok {
				mr.setProxy[i] = proxy
			}
		} else if col == "$break" {
			mr.isBreak[i] = true
			mr.hasBreakCol = true
		} else {
			mr.mainCols[i] = t.getColumnStorageInput(col, alreadyLocked, mr.columnInput, currentTx)
		}
	}
	withRowPrograms := true
	if mr.hasUpdateCol && currentTx != nil && currentTx.mutationOperation != nil {
		var event nativeMutationEvent
		mr.eventWriter, event, mr.assignments = currentTx.mutationOperation.eventWriter(t)
		mr.exactUpdate = event == nativeMutationUpdate
		withRowPrograms = event != nativeMutationClear
		if !withRowPrograms && mr.deleteBatch != nil {
			if len(t.t.GetTriggers(AfterDelete, nil, nativeMembershipTriggers, nil)) == 0 {
				mr.deleteBatch = nil
			} else {
				mr.deleteBatch.membershipOnly = true
			}
		}
	}
	if slices.Contains(cols, "$update") {
		mr.mutationColumns = mutationColumns(t.t, currentTx, mr.mutationInput, mr.eventWriter)
	}
	// Pre-allocate tagClosure fn ptrs (hoisted, one per pseudo-col type per column).
	// These are allocated once here so processMainBlock/processDeltaBlock can use
	// NewClosure(ptr, effectiveID) per row without any heap allocation.
	if needsMutationMetadata {
		noopFn := func(id uint32, args ...scm.Scmer) scm.Scmer { return scm.NewBool(true) }
		mr.noopClosureFn = &noopFn
		breakFn := func(id uint32, args ...scm.Scmer) scm.Scmer { panic(breakSentinel{}) }
		mr.breakClosureFn = &breakFn
	}
	for i := range cols {
		if needsMutationMetadata && mr.isSet[i] {
			if proxy := mr.setProxy[i]; proxy != nil {
				fn := func(id uint32, args ...scm.Scmer) scm.Scmer {
					if len(args) > 0 {
						proxy.SetValue(id, args[0])
					}
					return scm.NewBool(true)
				}
				mr.setClosureFn[i] = &fn
			}
		}
		if needsMutationMetadata && mr.isIncrement[i] {
			if proxy := mr.incrementProxy[i]; proxy != nil {
				// Batch increments: aggregate per (proxy, recid) and flush after scan
				if mr.incrementBatch == nil {
					mr.incrementBatch = make(map[*StorageComputeProxy]map[uint32]scm.Scmer)
				}
				if mr.incrementBatch[proxy] == nil {
					mr.incrementBatch[proxy] = make(map[uint32]scm.Scmer)
				}
				proxyBatch := mr.incrementBatch[proxy]
				fn := func(id uint32, args ...scm.Scmer) scm.Scmer {
					if len(args) > 0 {
						if existing, ok := proxyBatch[id]; ok {
							// Aggregate: add deltas
							if existing.IsInt() && args[0].IsInt() {
								proxyBatch[id] = scm.NewInt(existing.Int() + args[0].Int())
							} else if existing.IsFloat() && args[0].IsFloat() {
								proxyBatch[id] = scm.NewFloat(existing.Float() + args[0].Float())
							} else {
								proxyBatch[id] = args[0] // can't aggregate, last wins
							}
						} else {
							proxyBatch[id] = args[0]
						}
					}
					return scm.NewBool(true)
				}
				mr.incrClosureFn[i] = &fn
			}
		}
		if needsMutationMetadata && mr.isInvalidate[i] {
			if proxy := mr.invalidateProxy[i]; proxy != nil {
				// Keep the exact matching record IDs. Lookup-cache maintenance scans
				// already paid to identify this subset; collapsing it to InvalidateAll
				// would discard that information and turn one source-row mutation into
				// a complete cache rebuild.
				if mr.invalidateBatch == nil {
					mr.invalidateBatch = make(map[*StorageComputeProxy]map[uint32]struct{})
				}
				if mr.invalidateBatch[proxy] == nil {
					mr.invalidateBatch[proxy] = make(map[uint32]struct{})
				}
				proxyBatch := mr.invalidateBatch[proxy]
				fn := func(id uint32, args ...scm.Scmer) scm.Scmer {
					proxyBatch[id] = struct{}{}
					return scm.NewBool(true)
				}
				mr.invClosureFn[i] = &fn
			}
		}
		if mr.mainGetters[i] != nil {
			continue
		}
		if needsMutationMetadata && mr.isInvalidate[i] {
			if fnptr := mr.invClosureFn[i]; fnptr != nil {
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				mr.mainGetters[i] = getter
				mr.deltaGetters[i] = getter
			} else {
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(mr.noopClosureFn, id)
				}
				mr.mainGetters[i] = getter
				mr.deltaGetters[i] = getter
			}
			continue
		}
		if needsMutationMetadata && mr.isIncrement[i] {
			// Both paths pass absolute record IDs. IncrementalUpdateTx owns
			// cached and not-yet-materialized values on either side of mainCount.
			fnptr := mr.incrClosureFn[i]
			if fnptr == nil {
				fnptr = mr.noopClosureFn
			}
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(fnptr, id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if needsMutationMetadata && mr.isSet[i] {
			if fnptr := mr.setClosureFn[i]; fnptr != nil {
				getter := func(id uint32, batchid uint32) scm.Scmer {
					if mr.currentTx != nil && mr.currentTx.mutationOperation != nil {
						return mr.bindMutationCallback(func(values ...scm.Scmer) scm.Scmer { return (*fnptr)(id, values...) })
					}
					return scm.NewClosure(fnptr, id)
				}
				mr.mainGetters[i] = getter
				mr.deltaGetters[i] = getter
			} else {
				getter := func(id uint32, batchid uint32) scm.Scmer {
					return scm.NewClosure(mr.noopClosureFn, id)
				}
				mr.mainGetters[i] = getter
				mr.deltaGetters[i] = getter
			}
			continue
		}
		if needsMutationMetadata && mr.isBreak[i] {
			getter := func(id uint32, batchid uint32) scm.Scmer {
				return scm.NewClosure(mr.breakClosureFn, id)
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		if needsMutationMetadata && mr.isUpdate[i] {
			getter := func(id uint32, batchid uint32) scm.Scmer {
				borrowedLock := mr.shardWriteLocked && (mr.currentTx == nil || mr.currentTx.mutationOperation == nil)
				return mr.bindMutationCallback(mr.shard.updateFunctionBatch(id, withRowPrograms, borrowedLock, mr.deleteBatch, &mr.deletedRows, mr.currentTx, mr.uniqueGuard, mr.eventWriter, mr.mutationColumns, mr.mutationInput, mr.columnInput, mr.exactUpdate, mr.assignments, false, mr.repeatDistance, false, mr.cursorExtent))
			}
			mr.mainGetters[i] = getter
			mr.deltaGetters[i] = getter
			continue
		}
		mainCol := mr.mainCols[i]
		mainReader := newCachedColumnReaderTx(mainCol, mr.currentTx, false, ReadAuto|readOperatorOwned, t.t, mr.readInput)
		mr.mainBulkReaders[i] = mainReader
		mr.mainMultiFuncs[i] = compiledColumnGetValueMulti(mainReader)
		colName := mr.colNames[i]
		mr.mainGetters[i] = func(id uint32, batchid uint32) scm.Scmer {
			return mainReader.GetValue(id)
		}
		if _, isProxy := mainCol.(*StorageComputeProxy); isProxy {
			mr.deltaGetters[i] = func(id uint32, batchid uint32) scm.Scmer {
				return mainReader.GetValue(id)
			}
		} else {
			mr.deltaGetters[i] = func(id uint32, batchid uint32) scm.Scmer {
				return mr.shard.getDeltaInput(int(id-mr.mainCount), colName, mr.columnInput)
			}
		}
	}
	mr.prepareJITBufferReducer()
}

// OpenMapReducer creates a retained MapReducer for operators whose mapper
// outlives one synchronous shard call.
func (t *storageShard) OpenMapReducer(cols []string, mapReduceFn scm.Scmer, alreadyLocked bool, stride int, batchdata []scm.Scmer, currentTx *TxContext, columnInput nativeTableInput) *ShardMapReducer {
	mr := new(ShardMapReducer)
	t.initMapReducer(mr, cols, mapReduceFn, alreadyLocked, stride, batchdata, currentTx, columnInput)
	return mr
}

// OpenMapper creates a retained mapper for materialization and predicates that
// do not participate in a reduction.
func (t *storageShard) OpenMapper(cols []string, mapFn scm.Scmer, alreadyLocked bool, currentTx *TxContext, columnInput nativeTableInput) *ShardMapReducer {
	mr := new(ShardMapReducer)
	t.initMapReducer(mr, cols, scm.NewNil(), alreadyLocked, 0, nil, currentTx, columnInput)
	mr.mapProgram = scm.PrepareSerialProc(mapFn)
	return mr
}

// Projection payload demand is established before this batch preparation.
// Batch preparation precedes row callbacks; explicit selected-point consumers
// may prepare their first demanded short payload.
func (m *ShardMapReducer) prepareProjectionReaders(rows int) {
	if !m.directRead || rows <= m.projectionRows {
		return
	}
	m.projectionRows = rows
	changed := false
	for i, col := range m.mainCols {
		if col == nil || projectionColumnReadHints(col, rows, m.currentTx) != ReadDecoded {
			continue
		}
		if _, ready := m.mainBulkReaders[i].(interface{ release() }); ready {
			continue
		}
		reader := newCachedColumnReaderTx(col, m.currentTx, false, ReadDecoded, m.shard.t, m.readInput)
		m.mainBulkReaders[i] = reader
		if i < len(m.mainValueFuncs) {
			m.mainValueFuncs[i] = compiledColumnGetValue(reader)
		}
		if i < len(m.mainMultiFuncs) {
			m.mainMultiFuncs[i] = compiledColumnGetValueMulti(reader)
		}
		changed = true
	}
	if !changed {
		return
	}
	m.mainValuesCompiled = true
	for _, fn := range m.mainValueFuncs {
		if fn == nil {
			m.mainValuesCompiled = false
			break
		}
	}
	m.vectorProc = nil
	m.vectorReducer = nil
	m.filteredVector = nil
	m.bufferReduceFn = nil
	m.bufferReduceProc = nil
	m.bufferValueTypes = nil
	m.prepareJITBufferReducer()
}

func (m *ShardMapReducer) prefetchMainColumns(recids []uint32) {
	m.prepareProjectionReaders(len(recids))
	width := len(m.mainBulkReaders)
	if width == 0 {
		return
	}
	hasReader := false
	for _, reader := range m.mainBulkReaders {
		if reader != nil {
			hasReader = true
			break
		}
	}
	if !hasReader {
		m.mainBulkValues = m.mainBulkValues[:0]
		return
	}
	needed := len(recids) * width
	if cap(m.mainBulkValues) < needed {
		if m.mainBulkBuffer == nil && width <= inlineMapReducerColumns && needed <= defaultScanBufferSize*width {
			pool := &mapReducerBulkBufferPools[width-1]
			if pooled := pool.Get(); pooled != nil {
				m.mainBulkBuffer = pooled.(*mapReducerBulkBuffer)
			} else {
				m.mainBulkBuffer = &mapReducerBulkBuffer{values: make([]scm.Scmer, defaultScanBufferSize*width)}
			}
			m.mainBulkValues = m.mainBulkBuffer.values[:needed]
		} else {
			m.mainBulkValues = make([]scm.Scmer, needed)
		}
	} else {
		m.mainBulkValues = m.mainBulkValues[:needed]
	}
	for i, reader := range m.mainBulkReaders {
		if reader == nil {
			continue
		}
		var getValueMulti scm.JITStorageGetValueMultiFunc
		// General operators and focused tests may construct a mapper without the
		// optional compiled-target side table. The ColumnReader remains the source
		// of truth; the side table only removes dispatch when setup populated it.
		if i < len(m.mainMultiFuncs) {
			getValueMulti = m.mainMultiFuncs[i]
		}
		if getValueMulti != nil {
			getValueMulti(recids, m.mainBulkValues[i:], width)
		} else {
			reader.GetValueMulti(recids, m.mainBulkValues[i:], width)
		}
	}
}

func (m *ShardMapReducer) loadDirectReadArgs(id uint32, rowOffset int, useBulkValues bool) {
	if id < m.mainCount {
		width := len(m.mainBulkReaders)
		if useBulkValues && width > 0 && len(m.mainBulkValues) >= (rowOffset+1)*width {
			copy(m.args[1:], m.mainBulkValues[rowOffset*width:(rowOffset+1)*width])
			return
		}
		if m.mainValuesCompiled {
			for i, getValue := range m.mainValueFuncs {
				m.args[i+1] = getValue(id)
			}
			return
		}
		for i, reader := range m.mainBulkReaders {
			if getValue := m.mainValueFuncs[i]; getValue != nil {
				m.args[i+1] = getValue(id)
			} else {
				m.args[i+1] = reader.GetValue(id)
			}
		}
		return
	}
	for i, mainCol := range m.mainCols {
		if _, isProxy := mainCol.(*StorageComputeProxy); isProxy {
			if getValue := m.mainValueFuncs[i]; getValue != nil {
				m.args[i+1] = getValue(id)
			} else {
				m.args[i+1] = m.mainBulkReaders[i].GetValue(id)
			}
		} else {
			m.args[i+1] = m.shard.getDeltaInput(int(id-m.mainCount), m.colNames[i], m.columnInput)
		}
	}
}

func (m *ShardMapReducer) reducePreparedBuffer(acc scm.Scmer, rows int) scm.Scmer {
	width := m.bufferColumnCount
	if m.directRead && width == 1 {
		return m.mapReduceProgram.ReduceColumn(acc, m.args, m.mainBulkValues[:rows], m.nativeColumnReducer)
	}
	if width == 0 {
		for range rows {
			m.args[0] = acc
			acc = m.mapReduceProgram.Function(m.args...)
		}
		return acc
	}
	for offset := 0; offset < rows*width; offset += width {
		m.args[0] = acc
		copy(m.args[1:], m.mainBulkValues[offset:offset+width])
		acc = m.mapReduceProgram.Function(m.args...)
	}
	runtime.KeepAlive(&m.mapReduceProgram)
	return acc
}

func consecutiveMainRows(ids []uint32, mainCount uint32) int {
	for i, id := range ids {
		if id >= mainCount || id != ids[0]+uint32(i) {
			return i
		}
	}
	return len(ids)
}

// Bind the exact readers used by this cursor. A filtered kernel is invoked
// before compaction, an unfiltered one after any selection or ordering.
func (m *ShardMapReducer) prepareVectorReducer(filterBudget int, filter *scm.Proc, predicates []scm.JITVectorColumn, acc scm.Scmer, rows int) bool {
	if !m.directRead || len(m.mainCols) > 7 {
		return false
	}
	values := vectorColumns(m.mainCols, m.mainBulkReaders)
	if len(values) != len(m.mainCols) {
		return false
	}
	proc := m.vectorProc
	if proc == nil {
		proc = m.bufferReduceProc
	}
	if proc == nil && len(values) > 0 {
		proc = scm.PrepareJITBufferProc(m.mapReduceScmer, len(values)+1)
	}
	if len(values) > 0 && proc == nil {
		return false
	}
	if filter == nil && (proc == nil || rows < m.vectorMinRows) {
		return false
	}
	kernel := scm.CompileJITVectorReducer(filterBudget+m.vectorLoopBudget, filter, predicates, m.mapReduceScmer, proc, values, acc)
	if filter != nil {
		m.filteredVector = kernel
	} else {
		m.vectorReducer = kernel
	}
	return kernel != nil
}

func (m *ShardMapReducer) reduceVisiblePrefix(acc scm.Scmer, ids []uint32) (scm.Scmer, int, int) {
	n := consecutiveMainRows(ids, m.mainCount)
	if n == 0 {
		return acc, 0, 0
	}
	return m.filteredVector.Reduce(acc, ids[0], n)
}

// A point lookup or arbitrary permutation must not trigger compilation.
// Consume the pending procedure once, retaining the existing buffer fallback.
func (m *ShardMapReducer) reduceDensePrefix(acc scm.Scmer, ids []uint32) (scm.Scmer, int) {
	if m.vectorReducer == nil {
		rows := max(len(ids), m.bufferRemainingRows)
		if m.bufferReduceFn != nil || m.bufferRejected || rows < m.vectorMinRows || len(ids) < defaultScanBufferSize {
			return acc, 0
		}
		if consecutiveMainRows(ids, m.mainCount) != len(ids) || !m.prepareVectorReducer(0, nil, nil, acc, rows) {
			m.vectorProc = nil
			return acc, 0
		}
		m.vectorProc = nil
	}
	n := consecutiveMainRows(ids, m.mainCount)
	if n == 0 {
		return acc, 0
	}
	result, consumed, _ := m.vectorReducer.Reduce(acc, ids[0], n)
	return result, consumed
}

func (m *ShardMapReducer) processJITBuffer(acc scm.Scmer, recids []uint32) (scm.Scmer, bool) {
	if m.bufferReduceProc == nil || m.bufferRejected || m.filteredVector != nil || m.vectorReducer != nil {
		return acc, false
	}
	remaining := max(len(recids), m.bufferRemainingRows)
	var compileNS int64
	if m.bufferReduceFn == nil && remaining >= m.bufferMinRows {
		if m.bufferProbe {
			// Do not walk the expression or validate replay types for short
			// scans that cannot amortize a compilation in the first place.
			if (!acc.IsNil() && !acc.IsInt() && !acc.IsFloat()) || !scm.JITBufferProbeSafe(m.bufferReduceProc, m.bufferColumnCount+1) {
				m.bufferRejected = true
				return acc, false
			}
			for _, valueType := range m.bufferValueTypes {
				if valueType != scm.NewInt(0).GetTag() && valueType != scm.NewFloat(0).GetTag() {
					m.bufferRejected = true
					return acc, false
				}
			}
		}
		started := time.Now()
		m.bufferReduceFn = scm.CompileJITMapReduceBuffer(m.bufferReduceProc, m.bufferValueTypes)
		compileNS = time.Since(started).Nanoseconds()
		if m.bufferReduceFn == nil {
			m.bufferRejected = true
		}
	}
	if m.bufferReduceFn == nil {
		return acc, false
	}
	if m.bufferProbe {
		started := time.Now()
		fused := m.bufferReduceFn(acc, m.mainBulkValues, len(recids))
		fusedNS := time.Since(started).Nanoseconds()
		started = time.Now()
		current := m.reducePreparedBuffer(acc, len(recids))
		currentNS := time.Since(started).Nanoseconds()
		if fused.GetTag() != current.GetTag() || !scm.Equal(fused, current) {
			m.bufferRejected = true
			m.bufferProbe = false
			m.bufferReduceFn = nil
			return current, true
		}
		// The startup model admits the trial; this actual expression must also
		// repay compilation and duplicate work over the remaining accepted rows.
		savedNS := float64(currentNS-fusedNS) / float64(len(recids))
		if fusedNS*100 >= currentNS*98 || savedNS*float64(remaining-len(recids)) <= 2*float64(compileNS+fusedNS) {
			m.bufferRejected = true
			m.bufferProbe = false
			m.bufferReduceFn = nil
			return current, true
		}
		m.bufferProbe = false
		return current, true
	}
	acc = m.bufferReduceFn(acc, m.mainBulkValues, len(recids))
	runtime.KeepAlive(m.bufferReduceProc)
	return acc, true
}

func (m *ShardMapReducer) processDirectReadBlock(acc scm.Scmer, recids []uint32) scm.Scmer {
	if len(recids) == 0 {
		return acc
	}
	switch m.mapReduceProgram.Kind {
	case scm.SerialProcConstant:
		return m.mapReduceProgram.Value
	case scm.SerialProcArgument:
		argument := int(m.mapReduceProgram.Argument)
		if argument == 0 {
			return acc
		}
		if argument < 0 || argument >= len(m.args) {
			panic("serial map-reducer argument outside callback columns")
		}
		if recids[len(recids)-1] < m.mainCount {
			m.prepareProjectionReaders(1)
		}
		m.loadDirectReadArgs(recids[len(recids)-1], 0, false)
		return m.args[argument]
	}
	if m.vectorReducer != nil || m.vectorProc != nil && m.filteredVector == nil {
		var n int
		acc, n = m.reduceDensePrefix(acc, recids)
		recids = recids[n:]
		if len(recids) == 0 {
			return acc
		}
	}
	if recids[0] < m.mainCount {
		m.prefetchMainColumns(recids)
	}
	if recids[0] < m.mainCount {
		if reduced, ok := m.processJITBuffer(acc, recids); ok {
			return reduced
		}
	}
	if m.mapReduceProgram.Kind == scm.SerialProcNative || m.mapReduceProgram.Kind == scm.SerialProcJIT {
		// The serial program and its prepared frame are fixed for the block.
		// Keep the full argument slice, including any prepared trailing slots.
		if recids[0] < m.mainCount && len(m.mainBulkReaders) == 1 {
			return m.mapReduceProgram.ReduceColumn(acc, m.args, m.mainBulkValues, m.nativeColumnReducer)
		}
		reduce, args := m.mapReduceProgram.Function, m.args
		for rowOffset, id := range recids {
			m.loadDirectReadArgs(id, rowOffset, true)
			args[0] = acc
			acc = reduce(args...)
		}
		runtime.KeepAlive(&m.mapReduceProgram)
		return acc
	}
	for rowOffset, id := range recids {
		m.loadDirectReadArgs(id, rowOffset, true)
		acc = m.callMapReduce(acc)
	}
	return acc
}

func withTxSession(currentTx *TxContext, fn func() scm.Scmer) scm.Scmer {
	if currentTx == nil || currentTx.Session.IsNil() {
		return fn()
	}
	return scm.WithSession(currentTx.Session, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return fn()
	}))
}

// Stream applies the fused map-reducer over a batch of record IDs. The recid list is
// partitioned order-preserving into runs of main-storage IDs and delta IDs.
// batchids is optional and, when present, must align 1:1 with recids.
func (m *ShardMapReducer) Stream(acc scm.Scmer, recids []uint32, batchids []uint32) scm.Scmer {
	i := 0
	n := len(recids)
	for i < n {
		j := i + 1
		if recids[i] < m.mainCount {
			for j < n && recids[j] < m.mainCount {
				j++
			}
			if batchids == nil {
				acc = m.processMainBlock(acc, recids[i:j])
			} else {
				acc = m.processMainBlockBatch(acc, recids[i:j], batchids[i:j])
			}
			m.bufferRemainingRows = max(0, m.bufferRemainingRows-(j-i))
		} else {
			for j < n && recids[j] >= m.mainCount {
				j++
			}
			if batchids == nil {
				acc = m.processDeltaBlock(acc, recids[i:j])
			} else {
				acc = m.processDeltaBlockBatch(acc, recids[i:j], batchids[i:j])
			}
		}
		i = j
	}
	return acc
}

func (m *ShardMapReducer) callMapReduce(acc scm.Scmer) scm.Scmer {
	m.args[0] = acc
	if m.mutationFrame == nil {
		return m.mapReduceProgram.CallPrepared(m.args)
	}
	return m.callMutationMapper(func() scm.Scmer { return m.mapReduceProgram.CallPrepared(m.args) })
}

// processMainBlock is a tight loop over main-storage records – no branching
// on main vs delta, direct ColumnStorage.GetValue calls. JIT candidate.
func (m *ShardMapReducer) processMainBlock(acc scm.Scmer, recids []uint32) scm.Scmer {
	if m.directRead {
		return m.processDirectReadBlock(acc, recids)
	}
	// $set changes a separately synchronized compute cache, not stored rows.
	// It must not upgrade an enclosing scan/index read lock to a shard write
	// lock or redirect the generation-owned cache slot to another row version.
	// Per-row lock: acquire write lock only around each row's mutation,
	// not for the whole batch. This allows nested read scans (e.g. EXISTS
	// inside UPDATE on the same table) to acquire RLock between rows.
	needsPerRowLock := (m.hasUpdateCol || m.hasIncrementCol) && !m.shardWriteLocked
	if !needsPerRowLock && !m.hasUpdateCol && !m.hasIncrementCol && !m.hasSetCol {
		m.prefetchMainColumns(recids)
		if reduced, ok := m.processJITBuffer(acc, recids); ok {
			return reduced
		}
	}
	bulkWidth := len(m.mainBulkReaders)
	hasBulkValues := bulkWidth > 0 && len(m.mainBulkValues) == len(recids)*bulkWidth
	for rowIndex, id := range recids {
		func() {
			effectiveID := id
			if m.hasUpdateCol && !m.shardWriteLocked && m.uniqueGuard == nil {
				current, found := m.beginUniqueRow(id)
				if !found {
					return
				}
				effectiveID = current
				defer m.endUniqueRow()
			}
			rowLocked := false
			// Acquire write lock per-row for mutation scans
			if needsPerRowLock {
				m.shard.mu.Lock()
				rowLocked = true
				defer func() {
					if rowLocked {
						m.shard.mu.Unlock()
					}
				}()
			}
			if m.hasUpdateCol || m.hasIncrementCol {
				if !m.acidMode {
					if m.shard.deletions.Get(uint(effectiveID)) {
						if m.exactUpdate {
							return
						}
						followedID, ok := m.shard.resolveVisiblePrimaryRecidLocked(effectiveID, m.mutationInput, m.currentTx, m.columnInput)
						if !ok {
							return
						}
						effectiveID = followedID
					}
				}
			}
			for i, getter := range m.mainGetters {
				if hasBulkValues && m.mainBulkReaders[i] != nil {
					m.args[i+1] = m.mainBulkValues[rowIndex*bulkWidth+i]
				} else {
					m.args[i+1] = getter(effectiveID, 0)
				}
			}
			// Release write lock before mapFn: allows nested scans on same shard.
			// $update closures will re-acquire the lock when called.
			if needsPerRowLock {
				m.shard.mu.Unlock()
				rowLocked = false
			}
			acc = m.callMapReduce(acc)
		}()
	}
	return acc
}

func (m *ShardMapReducer) processMainBlockBatch(acc scm.Scmer, recids []uint32, batchids []uint32) scm.Scmer {
	if m.directRead {
		return m.processDirectReadBlock(acc, recids)
	}
	needsPerRowLock := (m.hasUpdateCol || m.hasIncrementCol) && !m.shardWriteLocked
	if !needsPerRowLock && !m.hasUpdateCol && !m.hasIncrementCol && !m.hasSetCol {
		m.prefetchMainColumns(recids)
		if reduced, ok := m.processJITBuffer(acc, recids); ok {
			return reduced
		}
	}
	bulkWidth := len(m.mainBulkReaders)
	hasBulkValues := bulkWidth > 0 && len(m.mainBulkValues) == len(recids)*bulkWidth
	for rowidx, id := range recids {
		func() {
			effectiveID := id
			if m.hasUpdateCol && !m.shardWriteLocked && m.uniqueGuard == nil {
				current, found := m.beginUniqueRow(id)
				if !found {
					return
				}
				effectiveID = current
				defer m.endUniqueRow()
			}
			batchid := batchids[rowidx]
			rowLocked := false
			if needsPerRowLock {
				m.shard.mu.Lock()
				rowLocked = true
				defer func() {
					if rowLocked {
						m.shard.mu.Unlock()
					}
				}()
			}
			if m.hasUpdateCol || m.hasIncrementCol {
				if !m.acidMode {
					if m.shard.deletions.Get(uint(effectiveID)) {
						if m.exactUpdate {
							return
						}
						followedID, ok := m.shard.resolveVisiblePrimaryRecidLocked(effectiveID, m.mutationInput, m.currentTx, m.columnInput)
						if !ok {
							return
						}
						effectiveID = followedID
					}
				}
			}
			for i, getter := range m.mainGetters {
				if hasBulkValues && m.mainBulkReaders[i] != nil {
					m.args[i+1] = m.mainBulkValues[rowidx*bulkWidth+i]
				} else {
					m.args[i+1] = getter(effectiveID, batchid)
				}
			}
			if needsPerRowLock {
				m.shard.mu.Unlock()
				rowLocked = false
			}
			acc = m.callMapReduce(acc)
		}()
	}
	return acc
}

// processDeltaBlock handles delta-storage records via getDelta. JIT candidate.
func (m *ShardMapReducer) processDeltaBlock(acc scm.Scmer, recids []uint32) scm.Scmer {
	if m.directRead {
		return m.processDirectReadBlock(acc, recids)
	}
	// Same hoisting as processMainBlock (see comment there).
	needsPerRowLock := (m.hasUpdateCol || m.hasIncrementCol) && !m.shardWriteLocked
	for _, id := range recids {
		func() {
			effectiveID := id
			if m.hasUpdateCol && !m.shardWriteLocked && m.uniqueGuard == nil {
				current, found := m.beginUniqueRow(id)
				if !found {
					return
				}
				effectiveID = current
				defer m.endUniqueRow()
			}
			rowLocked := false
			if needsPerRowLock {
				m.shard.mu.Lock()
				rowLocked = true
				defer func() {
					if rowLocked {
						m.shard.mu.Unlock()
					}
				}()
			}
			if m.hasUpdateCol || m.hasIncrementCol {
				if !m.acidMode {
					if m.shard.deletions.Get(uint(effectiveID)) {
						if m.exactUpdate {
							return
						}
						followedID, ok := m.shard.resolveVisiblePrimaryRecidLocked(effectiveID, m.mutationInput, m.currentTx, m.columnInput)
						if !ok {
							return
						}
						effectiveID = followedID
					}
				}
			}
			for i, getter := range m.deltaGetters {
				m.args[i+1] = getter(effectiveID, 0)
			}
			if needsPerRowLock {
				m.shard.mu.Unlock()
				rowLocked = false
			}
			acc = m.callMapReduce(acc)
		}()
	}
	return acc
}

func (m *ShardMapReducer) processDeltaBlockBatch(acc scm.Scmer, recids []uint32, batchids []uint32) scm.Scmer {
	if m.directRead {
		return m.processDirectReadBlock(acc, recids)
	}
	needsPerRowLock := (m.hasUpdateCol || m.hasIncrementCol) && !m.shardWriteLocked
	for rowidx, id := range recids {
		func() {
			effectiveID := id
			if m.hasUpdateCol && !m.shardWriteLocked && m.uniqueGuard == nil {
				current, found := m.beginUniqueRow(id)
				if !found {
					return
				}
				effectiveID = current
				defer m.endUniqueRow()
			}
			batchid := batchids[rowidx]
			rowLocked := false
			if needsPerRowLock {
				m.shard.mu.Lock()
				rowLocked = true
				defer func() {
					if rowLocked {
						m.shard.mu.Unlock()
					}
				}()
			}
			if m.hasUpdateCol || m.hasIncrementCol {
				if !m.acidMode {
					if m.shard.deletions.Get(uint(effectiveID)) {
						if m.exactUpdate {
							return
						}
						followedID, ok := m.shard.resolveVisiblePrimaryRecidLocked(effectiveID, m.mutationInput, m.currentTx, m.columnInput)
						if !ok {
							return
						}
						effectiveID = followedID
					}
				}
			}
			for i, getter := range m.deltaGetters {
				m.args[i+1] = getter(effectiveID, batchid)
			}
			if needsPerRowLock {
				m.shard.mu.Unlock()
				rowLocked = false
			}
			acc = m.callMapReduce(acc)
		}()
	}
	return acc
}

// Close releases resources held by the MapReducer. Does NOT flush trigger
// batches — that must happen after all shard locks are released.
// Call FlushTriggerBatch() separately after the scan completes.
func (m *ShardMapReducer) Close() {
	defer m.closeDataInputs()
	m.closeMutationFrame()
	for _, reader := range m.mainBulkReaders {
		ReleaseColumnReader(reader)
	}
	if m.hasUpdateCol && m.currentTx != nil && m.currentTx.getShardTx(m.shard) != nil {
		m.currentTx.RegisterTouchedShard(m.shard)
	}
	clear(m.mainBulkValues)
	m.mainBulkValues = nil
	if m.mainBulkBuffer != nil {
		clear(m.mainBulkBuffer.values)
		width := cap(m.mainBulkBuffer.values) / defaultScanBufferSize
		mapReducerBulkBufferPools[width-1].Put(m.mainBulkBuffer)
		m.mainBulkBuffer = nil
	}
	m.readInput = nativeTableInput{}
	m.columnInput = nil
	m.vectorProc = nil
	m.vectorReducer = nil
	m.filteredVector = nil
	m.bufferReduceFn = nil
	m.bufferReduceProc = nil
	m.bufferValueTypes = nil
}

func (m *ShardMapReducer) closeDataInputs() {
	var pending []func()
	var first any
	for _, finish := range m.dataInputReleases {
		func() {
			defer func() {
				if failure := recover(); failure != nil {
					pending = append(pending, finish)
					if first == nil {
						first = failure
					}
				}
			}()
			finish()
		}()
	}
	m.dataInputReleases = pending
	if first != nil {
		panic(first)
	}
}

// FlushSideEffects flushes all batched side effects (triggers, increments,
// invalidations). Must be called AFTER the scan completes and all shard
// locks are released, to avoid deadlocks.
func (m *ShardMapReducer) FlushSideEffects() {
	// 1. Flush batched invalidations while preserving the row subset selected by
	// the maintenance scan. Propagation remains column-level for now: downstream
	// computed columns are invalidated through the existing cycle-safe
	// AfterInvalidate graph after this proxy has been updated.
	for proxy, recids := range m.invalidateBatch {
		invalidateComputedRows(proxy, recids, m.currentTx)
	}
	m.invalidateBatch = nil

	// 2. Flush batched increments (aggregated per proxy+recid)
	for proxy, batch := range m.incrementBatch {
		for recid, delta := range batch {
			proxy.IncrementalUpdateTx(m.currentTx, recid, delta)
		}
	}
	// All sibling values must be current before a dependent callback can read
	// them. Reuse the same transaction-local dependency wave as invalidations,
	// while preserving the incremented source values and exact row deltas.
	for proxy, batch := range m.incrementBatch {
		if len(batch) != 0 {
			withComputeInvalidationWave(proxy.shard.t, proxy.colName, m.currentTx, func() bool { return true })
		}
	}
	m.incrementBatch = nil

	// 3. Flush batched DELETE triggers (may trigger cascading scans)
	if m.deleteBatch != nil {
		m.deleteBatch.Flush()
		m.deleteBatch = nil
	}
	if m.deletedRows > 0 {
		m.shard.t.adjustPlannerRows(-int64(m.deletedRows))
		m.deletedRows = 0
	}
}

func (t *storageShard) Insert(columns []string, values [][]scm.Scmer, alreadyLocked bool, validatedSchema *tableColumnNamesSnapshot, onFirstInsertId func(int64), isIgnore bool, currentTx *TxContext, uniqueGuard *uniqueWriteGuard) uint32 {
	return t.insertValues(columns, values, alreadyLocked, validatedSchema, onFirstInsertId, isIgnore, currentTx, uniqueGuard, false)
}

func (t *storageShard) insertValues(columns []string, values [][]scm.Scmer, alreadyLocked bool, validatedSchema *tableColumnNamesSnapshot, onFirstInsertId func(int64), isIgnore bool, currentTx *TxContext, uniqueGuard *uniqueWriteGuard, catalogWrite bool) uint32 {
	if catalogWrite && !nativeCatalogRelation(t.t) {
		panic("catalog write capability requires a native catalog relation")
	}
	if !catalogWrite {
		requireCatalogDML(t.t)
	}
	var declarations []*column
	if validatedSchema != nil {
		declarations = validatedSchema.declarations
	} else if currentTx == nil {
		if names := t.t.rawInsertColumnNames(); names != nil {
			declarations = names.declarations
		} else {
			declarations = t.t.Columns // private, unpublished constructor only
		}
	} else {
		declarations = t.t.columnDeclarationsForTx(currentTx)
	}
	if t.t.mutationReadOnly {
		panic("native result relation is read-only")
	}
	if validatedSchema == nil && t.t.statementTriggerEvents.Load()&(1<<nativeMutationInsert) != 0 {
		panic("native statement INSERT requires the outer prepared table INSERT owner")
	}
	t.t.requireStatementTriggerMutation(currentTx, nativeMutationInsert)
	var eventWriter *nativeMutationEventWriter
	if currentTx != nil && currentTx.mutationOperation != nil {
		eventWriter, _, _ = currentTx.mutationOperation.eventWriter(t)
	}
	t.t.beginContributionMutation()
	defer t.t.endContributionMutation()
	ss := SessionStateFromTx(currentTx)
	// New writers wait for table-level locks. A UNIQUE batch admitted before
	// publication finishes before the table-lock owner may use its snapshot.
	if t.t.hasTableLock() && !uniqueGuard.admittedTo(t.t) {
		t.t.waitTableLock(ss, querySeqFromTx(currentTx), true)
	}
	// A validated table-level INSERT already finalized BEFORE output before
	// choosing its partition and reserving UNIQUE keys. Raw shard callers
	// provide no prepared declaration and still execute their triggers here.
	var beforeInsertTriggers []TriggerDescription
	if validatedSchema == nil {
		// Raw physical insertion has no final-row proof. In particular it
		// must not lazily compile a CHECK while a caller owns shard.mu.
		if t.t.hasCheckConstraints.Load() {
			panic("native final INSERT validation requires the outer table INSERT owner")
		}
		beforeInsertTriggers = t.t.GetTriggers(BeforeInsert, nil, nativeTriggerProfileFor(currentTx), nil)
		for _, trigger := range beforeInsertTriggers {
			if trigger.needsFinalInsertValues {
				panic("native final INSERT validation requires the outer table INSERT owner")
			}
		}
	}
	if len(beforeInsertTriggers) > 0 {
		preparedColumns := make([][]string, 0, len(values))
		preparedRows := make([][]scm.Scmer, 0, len(values))
		for _, row := range values {
			rowColumns, preparedRow, ok := t.t.executeBeforeInsertTriggerRow(columns, row, beforeInsertTriggers, isIgnore, currentTx, declarations)
			if !ok {
				continue
			}
			if currentTx == nil {
				validateInsertColumns(rowColumns, declarations)
			}
			sanitized := t.t.sanitizeInsertRows(rowColumns, [][]scm.Scmer{preparedRow}, isIgnore, declarations)
			if len(sanitized) == 0 {
				continue
			}
			preparedColumns = append(preparedColumns, rowColumns)
			preparedRows = append(preparedRows, sanitized[0])
		}
		if len(preparedRows) == 0 {
			return 0
		}
		if !alreadyLocked {
			for i, row := range preparedRows {
				cols, rows, assigned := t.t.prepareInsertIDs(preparedColumns[i], [][]scm.Scmer{row}, onFirstInsertId, declarations, currentTx)
				preparedColumns[i], preparedRows[i] = cols, rows[0]
				if assigned {
					onFirstInsertId = nil
				}
			}
		}
		if !alreadyLocked {
			t.lockForMutation(currentTx, uniqueGuard)
			defer t.mu.Unlock()
		}
		firstNewRecid := uint32(0)
		firstInsertId := onFirstInsertId
		for i, row := range preparedRows {
			recid := t.insertPreparedLocked(preparedColumns[i], [][]scm.Scmer{row}, firstInsertId, true, true, validatedSchema, currentTx, uniqueGuard, eventWriter)
			if i == 0 {
				firstNewRecid = recid
			}
			if firstInsertId != nil {
				firstInsertId = nil
			}
		}
		return firstNewRecid
	}

	if validatedSchema == nil {
		if currentTx == nil {
			validateInsertColumns(columns, declarations)
		}
		values = t.t.sanitizeInsertRows(columns, values, isIgnore, declarations)
		if len(values) == 0 {
			return 0 // all rows skipped by sanitizer in INSERT IGNORE mode
		}
	}

	if validatedSchema == nil && !alreadyLocked {
		var assigned bool
		columns, values, assigned = t.t.prepareInsertIDs(columns, values, onFirstInsertId, declarations, currentTx)
		if assigned {
			onFirstInsertId = nil
		}
	}

	if !alreadyLocked {
		t.lockForMutation(currentTx, uniqueGuard)
		defer t.mu.Unlock()
	}
	firstNewRecid := t.insertPreparedLocked(columns, values, onFirstInsertId, true, true, validatedSchema, currentTx, uniqueGuard, eventWriter)
	return firstNewRecid
}

// lockForMutation follows the table-lock-before-shard-lock order without a
// TOCTOU window. A lock that races the first check is visible in the atomic
// recheck after t.mu is acquired. Never wait for that owner while retaining
// t.mu: a cache initializer holding a READ table lock may need this shard to
// finish its snapshot before it can release the table lock.
func (t *storageShard) lockForMutation(currentTx *TxContext, guard *uniqueWriteGuard) {
	ss := SessionStateFromTx(currentTx)
	for {
		if t.t.hasTableLock() && !guard.admittedTo(t.t) {
			t.t.waitTableLock(ss, querySeqFromTx(currentTx), true)
		}
		t.mu.Lock()
		owner := t.t.tableLockOwner.Load()
		if guard.admittedTo(t.t) || t.t.tableLockState.Load() == 0 || owner == ss {
			return
		}
		t.mu.Unlock()
	}
}

func (t *storageShard) insertReplica(columns []string, values [][]scm.Scmer, alreadyLocked bool, currentTx *TxContext) uint32 {
	if len(values) == 0 {
		return 0
	}
	if !alreadyLocked {
		t.mu.Lock()
	}
	firstNewInsertIdx := len(t.deltaRows())
	firstNewRecid := t.insertPreparedLocked(columns, values, nil, false, false, nil, currentTx, nil, nil)
	if next := t.nextForMaintenanceLocked(nil); next != nil {
		// A writer may still hold an older immutable table-topology snapshot
		// after more than one rebuild generation has been published. Replica
		// inserts therefore continue through completed successor generations,
		// without re-running triggers, unique checks, or repartition routing.
		payloadCols, payloadVals := t.materializedInsertedRowsLocked(firstNewInsertIdx)
		firstNextRecid := next.insertReplica(payloadCols, payloadVals, false, currentTx)
		t.recordNextInsertRange(firstNewRecid, firstNextRecid, len(payloadVals))
	}
	if !alreadyLocked {
		t.mu.Unlock()
	}
	return firstNewRecid
}

func (t *storageShard) materializedInsertedRowsLocked(firstNewInsertIdx int) ([]string, [][]scm.Scmer) {
	idx2col := make([]string, len(t.deltaColumns))
	for name, idx := range t.deltaColumns {
		if idx < len(idx2col) {
			idx2col[idx] = name
		}
	}
	newRows := t.deltaRows()[firstNewInsertIdx:]
	logVals := make([][]scm.Scmer, len(newRows))
	for i, row := range newRows {
		rowCopy := make([]scm.Scmer, len(idx2col))
		copy(rowCopy, row.Slice())
		logVals[i] = rowCopy
	}
	return idx2col, logVals
}

func (t *storageShard) insertPreparedLocked(columns []string, values [][]scm.Scmer, onFirstInsertId func(int64), fireTriggers bool, propagateMaintenance bool, validatedSchema *tableColumnNamesSnapshot, currentTx *TxContext, uniqueGuard *uniqueWriteGuard, eventWriter *nativeMutationEventWriter) uint32 {
	// capture starting row index for undo logging
	firstNewRecid := t.main_count + uint32(len(t.deltaRows()))
	firstNewInsertIdx := len(t.deltaRows()) // for capturing actual rows after insertDataset fills auto-increment
	input := currentTx.mutationInputFor(t.t)
	declarations := mutationColumns(t.t, currentTx, input, eventWriter)
	fireRowTriggers := fireTriggers && len(t.t.Triggers) > 0 && (t.t.statementTriggerEvents.Load() == 0 || t.t.hasNonStatementTriggers.Load())
	if programInput := mutationTriggerProgramInput(input); programInput != nil {
		fireRowTriggers = fireTriggers && (len(programInput.beforeInsert) != 0 || len(programInput.afterInsert) != 0)
	}
	var triggerInsertRows []dataset
	t.insertDataset(columns, values, onFirstInsertId, validatedSchema, currentTx, nil, 0)
	if fireRowTriggers {
		newRows := t.deltaRows()[firstNewInsertIdx:]
		triggerInsertRows = make([]dataset, len(newRows))
		for i, entry := range newRows {
			deltaRow := entry.Slice()
			row := make(dataset, len(declarations))
			for j, colDesc := range declarations {
				if colidx, ok := t.deltaColumns[colDesc.Name]; ok && colidx < len(deltaRow) {
					row[j] = deltaRow[colidx]
				} else {
					row[j] = scm.NewNil()
				}
			}
			triggerInsertRows[i] = row
		}
	}
	needMaterializedRows := (t.t.PersistencyMode == Safe || t.t.PersistencyMode == Logged) && t.logfile != nil
	needMaterializedRows = needMaterializedRows || (propagateMaintenance && (t.loadNext() != nil || t.t.repartitionDualWriteActive.Load()))
	var payloadCols []string
	var payloadVals [][]scm.Scmer
	if needMaterializedRows {
		payloadCols, payloadVals = t.materializedInsertedRowsLocked(firstNewInsertIdx)
	}
	// Register visibility and undo state before WAL I/O. Persistence failures
	// panic, and the transaction rollback must already know every inserted row.
	if tx := currentTx; tx != nil {
		switch tx.Mode {
		case TxACID:
			for i := range values {
				recid := firstNewRecid + uint32(i)
				t.deletions.Set(uint(recid), true)
				t.rollbackProtected.Set(uint(recid), true)
				tx.AddToUndeleteMask(t, recid)
			}
			tx.RegisterTouchedShard(t)
		case TxCursorStability:
			for i := range values {
				tx.LogInsert(t, firstNewRecid+uint32(i))
			}
			tx.RegisterTouchedShard(t)
		}
	}
	if (t.t.PersistencyMode == Safe || t.t.PersistencyMode == Logged) && t.logfile != nil {
		// Log the actual inserted rows (not the original columns/values) so that
		// auto-incremented IDs and column defaults are preserved across restarts.
		txID := ""
		if currentTx != nil {
			txID = currentTx.durableID()
		}
		if currentTx != nil && currentTx.Mode == TxACID {
			t.writeRecoveryEntry(LogEntryInsertHidden{cols: payloadCols, values: payloadVals, txID: txID})
		} else {
			t.writeRecoveryEntry(LogEntryInsert{cols: payloadCols, values: payloadVals, txID: txID})
		}
	}
	if propagateMaintenance {
		if next := t.nextForMaintenanceLocked(nil); next != nil {
			// also insert into next storage
			firstNextRecid := next.insertReplica(payloadCols, payloadVals, false, currentTx)
			t.recordNextInsertRange(firstNewRecid, firstNextRecid, len(payloadVals))
		}
		if t.t.repartitionDualWriteActive.Load() && t.t.isRepartitionSource(t) {
			t.t.dualWriteInsertFromOld(t, firstNewRecid, payloadCols, payloadVals, currentTx)
		}
	}
	if currentTx == nil && t.t.PersistencyMode == Safe && t.logfile != nil {
		t.logfile.Flush(true) // write barrier; no tx means immediate sync
	}
	if eventWriter != nil {
		// Fix the accepted range before releasing the source lock. A concurrent
		// append is never part of this physical INSERT's logical event.
		accepted := t.deltaRows()[firstNewInsertIdx : firstNewInsertIdx+len(values)]
		for _, entry := range accepted {
			deltaRow := entry.Slice()
			row := make(dataset, len(declarations))
			for index, declaration := range declarations {
				if position, ok := t.deltaColumns[declaration.Name]; ok && position < len(deltaRow) {
					row[index] = deltaRow[position]
				}
			}
			chunk := eventWriter.capture(nativeMutationInsert, nil, row)
			if len(chunk.new) != 0 {
				t.runWithWriteLockReleased(currentTx, func() { eventWriter.flush(chunk, uniqueGuard) })
			}
		}
	}
	// execute AFTER INSERT triggers outside the shard write lock, matching the
	// AFTER UPDATE/DELETE paths and avoiding lock inversion with computed-column
	// invalidation on shared keytables.
	if fireRowTriggers {
		func() {
			t.mu.Unlock()
			defer t.lockForMutation(currentTx, uniqueGuard)
			for _, row := range triggerInsertRows {
				uniqueGuard.after(uniqueAfterTrigger{table: t.t, timing: AfterInsert, new: row, tx: currentTx, input: input})
			}
		}()
	}
	return firstNewRecid
}

// contract: must only be called inside full write mutex mu.Lock()
func (t *storageShard) insertDataset(columns []string, values [][]scm.Scmer, onFirstInsertId func(int64), validatedSchema *tableColumnNamesSnapshot, currentTx *TxContext, columnsInput *tableColumnNamesSnapshot, repeatDistance int) {
	previous := t.insertRows.Load()
	next := previous.reserve(len(values))
	firstNew := len(next.rows)
	defer t.discardUnpublishedDelta(previous, next)
	// Ordinary validation is a proof against an earlier declaration, not a
	// replacement for this append's actual-T view. Only historical column
	// initialization supplies an explicit complete target row declaration.
	snapshot := columnsInput
	if snapshot == nil {
		snapshot = t.t.columnNamesForTx(currentTx)
	}
	var declarations []*column
	if snapshot != nil {
		declarations = snapshot.declarations
	} else {
		declarations = t.t.Columns // private, unpublished constructors only
	}
	if validatedSchema == nil || validatedSchema != snapshot {
		validateInsertColumns(columns, declarations)
	}
	colidx := make([]int, len(columns))
	for i, col := range columns {
		// copy all dataset entries into packed array
		var ok bool
		colidx[i], ok = t.deltaColumns[col]
		if !ok {
			// acquire new column
			colidx[i] = len(t.deltaColumns)
			t.deltaColumns[col] = colidx[i]
		}
	}
	var aiColIdx = -1
	for _, c := range declarations {
		if c.AutoIncrement || c.hasDefault() {
			cidx, ok := t.deltaColumns[c.Name]
			if !ok {
				cidx = len(t.deltaColumns)
				t.deltaColumns[c.Name] = cidx
			}
			if c.AutoIncrement {
				aiColIdx = cidx
				position := slices.Index(columns, c.Name)
				for _, row := range values {
					if position < 0 || position >= len(row) || row[position].IsNil() {
						panic("native shard INSERT requires explicit IDs reserved before shard mutation")
					}
				}
			}
		}
	}

	defaultInputs := make(map[string]int)
	for _, c := range declarations {
		if c.DefaultExpression == "" {
			continue
		}
		for i, name := range columns {
			if name == c.Name {
				defaultInputs[c.Name] = i
				break
			}
		}
	}
	indexDeltaBytes := make(map[*StorageIndex]int64)
	var scratch deltaRowScratch
	newrow := scratch.rowBuffer(len(t.deltaColumns))
	for _, row := range values {
		clear(newrow)
		for _, c := range declarations {
			if !c.AutoIncrement && c.hasDefault() {
				if input, provided := defaultInputs[c.Name]; provided && input < len(row) {
					continue
				}
				// fill col with default
				cidx := t.deltaColumns[c.Name]
				newrow[cidx] = c.defaultValue()
			}
		}
		for j, colidx := range colidx {
			if j < len(row) {
				if colidx == aiColIdx && row[j].IsNil() {
					continue
				}
				newrow[colidx] = row[j]
			}
		}
		next.appendRow(newrow, repeatDistance)
	}
	t.publishDeltaStorage(previous, next)
	insertedBytes := int64(next.size()) - int64(previous.size())
	rows := next.rows
	for i, entry := range rows[firstNew:] {
		newrow := entry.Slice()
		recid := t.main_count + uint32(firstNew+i)
		// The row payload belongs to the shard; only native index overhead
		// is charged here. Computed-key indexes invalidate without callbacks.
		for _, index := range t.Indexes {
			indexDeltaBytes[index] += index.insertDelta(recid, newrow)
		}
	}
	t.plannerDeltaRows.Store(uint64(len(rows)))
	// Charge only the new allocation to each disjoint CacheManager owner. A
	// rebuild later replaces these deltas with each owner's absolute measured
	// size; insert must not traverse an ever-growing shard or index here.
	if t.t.isEphemeralQueryTable() {
		GlobalCache.UpdateSize(t.t, insertedBytes)
	} else {
		if t.t.PersistencyMode != Memory {
			GlobalCache.UpdateSizeAsync(t, insertedBytes)
		}
		// A MEMORY table owns its rows permanently, but its secondary
		// indexes have independent evictable allocations.
		for index, delta := range indexDeltaBytes {
			GlobalCache.UpdateSizeAsync(index, delta)
		}
	}
}

// initialColumnValues applies only to recovery of the captured generation and
// prefix. Presence in a newer WAL row, including an explicit NULL, is untouched.
type columnRecoveryValue struct {
	Value scm.Scmer
	columnInitialExtent
}

func (s *storageShard) initialColumnValues() map[string]columnRecoveryValue {
	result := make(map[string]columnRecoveryValue)
	for _, c := range s.t.columnDeclarations() {
		if initial, exists := c.InitialValues[s.uuid.String()]; exists {
			value := c.InitialValue
			if c.recoverPersisted != nil && !value.IsNil() {
				value = c.recoverPersisted(value)
			}
			result[c.Name] = columnRecoveryValue{value, initial}
		}
	}
	return result
}

// insertDatasetFromLog appends delta rows from a persisted log without applying
// defaults or auto-increment logic. Must only be called while holding t.mu.
func (t *storageShard) insertDatasetFromLog(columns []string, values [][]scm.Scmer) {
	previous := t.insertRows.Load()
	next := previous.reserve(len(values))
	firstNew := len(next.rows)
	defer t.discardUnpublishedDelta(previous, next)
	initial := t.initialColumnValues()
	// map provided column names to delta positions, extending deltaColumns if needed
	colidx := make([]int, len(columns))
	recoverers := make([]func(scm.Scmer) scm.Scmer, len(columns))
	recoverByName := make(map[string]func(scm.Scmer) scm.Scmer)
	for _, declaration := range t.t.columnDeclarations() {
		if declaration.recoverPersisted != nil {
			recoverByName[declaration.Name] = declaration.recoverPersisted
		}
	}
	for i, col := range columns {
		recoverers[i] = recoverByName[col]
		if idx, ok := t.deltaColumns[col]; ok {
			colidx[i] = idx
		} else {
			idx := len(t.deltaColumns)
			t.deltaColumns[col] = idx
			colidx[i] = idx
		}
	}
	for col := range initial {
		if _, exists := t.deltaColumns[col]; !exists {
			t.deltaColumns[col] = len(t.deltaColumns)
		}
	}
	var scratch deltaRowScratch
	newrow := scratch.rowBuffer(len(t.deltaColumns))
	for _, row := range values {
		clear(newrow)
		for j, pos := range colidx {
			if j < len(row) {
				value := row[j]
				if recoverers[j] != nil && !value.IsNil() {
					value = recoverers[j](value)
				}
				newrow[pos] = value
			}
		}
		for col, captured := range initial {
			if uint64(len(next.rows)) < uint64(captured.DeltaRows) {
				newrow[t.deltaColumns[col]] = captured.Value
			}
		}
		next.appendRow(newrow, 0)
	}
	t.publishDeltaStorage(previous, next)
	rows := next.rows
	for i, entry := range rows[firstNew:] {
		newrow := entry.Slice()
		recid := t.main_count + uint32(firstNew+i)
		for _, index := range t.Indexes {
			index.insertDelta(recid, newrow)
		}
	}
	t.plannerDeltaRows.Store(uint64(len(rows)))
}

const uniqueLookupInlineColumns = 8

type uniqueLookupScratch struct {
	mcols        [uniqueLookupInlineColumns]ColumnStorage
	declarations [uniqueLookupInlineColumns]*column
	ids          [8]uint32
}

var uniqueLookupScratchPool = sync.Pool{
	New: func() any { return new(uniqueLookupScratch) },
}

func acquireUniqueLookupScratch() *uniqueLookupScratch {
	return uniqueLookupScratchPool.Get().(*uniqueLookupScratch)
}

func releaseUniqueLookupScratch(scratch *uniqueLookupScratch, columns int) {
	if columns > uniqueLookupInlineColumns {
		columns = uniqueLookupInlineColumns
	}
	clear(scratch.mcols[:columns])
	clear(scratch.declarations[:columns])
	uniqueLookupScratchPool.Put(scratch)
}

func (t *storageShard) GetRecordidForUnique(access scanAccess, currentTx *TxContext, checkReservations bool, exclude *recMapTarget) (result uint32, present bool) {
	initializedColumns := t.initializedColumnInput(access.columnInput)
	access = t.t.uniqueAccess(access)
	columns := access.len()
	scratch := acquireUniqueLookupScratch()
	defer releaseUniqueLookupScratch(scratch, columns)
	declarations := scratch.declarations[:]
	if columns <= len(declarations) {
		declarations = declarations[:columns]
	} else {
		declarations = make([]*column, columns)
	}
	for i := range declarations {
		declarations[i] = t.t.uniqueColumnDeclaration(access.boundaryColumn(i))
	}
	mcols := scratch.mcols[:]
	if columns <= len(mcols) {
		mcols = mcols[:columns]
	} else {
		mcols = make([]ColumnStorage, columns)
	}
	t.mu.RLock()
	ready := true
	if t.main_count == 0 {
		// Empty live shards need no main-load preflight. Check all declarations
		// in this same snapshot so cold generations still establish their extent.
		for _, declaration := range t.t.columnDeclarations() {
			if column, present := t.columns[declaration.Name]; present && column == nil {
				ready = false
				break
			}
		}
	}
	for i := range mcols {
		name := access.boundaryColumn(i)
		column := t.columns[name]
		if column == nil || t.needsRuntimeAttach(name, column) {
			ready = false
			break
		}
		mcols[i] = column
	}
	if !ready {
		// Lazy loading/attachment may take the write lock. Release the snapshot
		// first; already loaded columns share the lookup's single read lock.
		t.mu.RUnlock()
		t.ensureMainCount(false, currentTx)
		for i := range mcols {
			mcols[i] = t.getColumnStorageInput(access.boundaryColumn(i), false, initializedColumns, currentTx)
		}
		t.mu.RLock()
	}
	defer t.mu.RUnlock()
	preparedIndex := t.prepareIndexReadLocked(access, currentTx)

	acidMode := currentTx != nil && currentTx.Mode == TxACID

	mainCount := t.main_count
	if exclude != nil && exclude.shard == t {
		if uint64(exclude.recid) >= uint64(mainCount)+uint64(len(t.deltaRows())) {
			panic("UNIQUE exclusion is outside its retained native generation")
		}
		sourceVisible := !t.deletions.Get(uint(exclude.recid))
		if acidMode {
			sourceVisible = currentTx.IsVisible(t, exclude.recid)
		}
		if !sourceVisible {
			panic("UNIQUE exclusion lost its original visible UPDATE source")
		}
	}

	// Use iterateIndex for O(log n) lookup (builds index lazily if needed)
	// Small buffer for existence check: stop early after first match
	t.iterateIndex(currentTx, access, preparedIndex, len(t.deltaRows()), scratch.ids[:], 1, nil, func(batch []uint32) bool {
		for _, idx := range batch {
			// Skip only this probe's already attested UPDATE source, then keep
			// looking: another equal record remains a real UNIQUE violation.
			if exclude != nil && exclude.shard == t && exclude.recid == idx {
				continue
			}
			visible := !t.deletions.Get(uint(idx))
			if acidMode {
				visible = currentTx.IsVisible(t, idx)
			}
			reserved := !visible && checkReservations && t.rollbackProtected.Get(uint(idx)) && !currentTx.releasedUniqueReservation(t, idx)
			// Historical versions without an active reservation cannot collide. Avoid
			// decoding their keys and repeating type/collation conversion on them.
			if !visible && !reserved {
				continue
			}
			// Verify all columns match (iterateIndex may return superset for range boundaries)
			matched := true
			if idx < mainCount {
				// Main storage: use ColumnStorage
				for j := 0; j < columns; j++ {
					v := access.boundValue(j, false)
					if !uniqueColumnValuesEqual(declarations[j], mcols[j].GetValue(idx), v) {
						matched = false
						break
					}
				}
			} else {
				// Delta storage: use getDelta
				for j := 0; j < columns; j++ {
					if !uniqueColumnValuesEqual(declarations[j], t.getDeltaInput(int(idx-mainCount), access.boundaryColumn(j), initializedColumns), access.boundValue(j, false)) {
						matched = false
						break
					}
				}
			}
			if !matched {
				continue
			}
			if visible {
				result, present = idx, true
				return false
			}
			// Transaction-owned tombstones retain their keys until commit or
			// rollback. Ordinary reads still hide them; DML must not admit a
			// competing insert or let a collision callback modify another
			// transaction's uncommitted row.
			if reserved {
				panic(sqldb.NewSQLError1(1213, "40001", "Concurrent UNIQUE reservation in table %s; retry transaction", t.t.Name))
			}
		}
		return true
	})

	return
}

type filteredRowEstimate struct {
	deferred   bool
	rows       int64
	capped     bool
	examined   int64
	universe   int64
	population string
	coverage   string
}

func (t *storageShard) EstimateFilteredRows(conditionCols []string, condition scm.Scmer, limit int, currentTx *TxContext, accessSchema scm.Scmer, accessValues []scm.Scmer, columnInput nativeTableInput, sampling *filterSampleInput) filteredRowEstimate {
	initializedColumns := t.initializedColumnInput(columnInput)
	ccols := make([]ColumnStorage, len(conditionCols))
	conditionGetters := make([]mapArgGetter, len(conditionCols))
	var bounds scanAccess
	var preparedIndex *StorageIndex
	var blob *OverlayBlob
	if sampling != nil {
		if !sampling.locked || sampling.shard != t || sampling.input.table != columnInput.table || sampling.input.names != columnInput.names || condition != sampling.condition || len(conditionCols) != len(sampling.conditionCols) {
			panic("filter sample requires its actual prepared input")
		}
		for i, col := range conditionCols {
			if col != sampling.conditionCols[i] {
				panic("filter sample condition columns changed after admission")
			}
		}
		ccols, bounds, preparedIndex = sampling.columns, sampling.access, sampling.index
		if sampling.blob != nil {
			blob = sampling.blob
			bounds = scanAccess{}
		}
	} else {
		if limit <= 0 {
			limit = 1024
		}
		t.ensureLoaded()
		t.ensureMainCount(false, currentTx)
		var compiled bool
		bounds, compiled = scanAccessFromScheme(accessSchema, accessValues, nil)
		bounds.columnInput = columnInput
		if !compiled {
			panic("scan_selectivity_estimate received an invalid compiled access schema")
		}
		if bounds.impossible() {
			return filteredRowEstimate{population: "shard_rows", coverage: "exact"}
		}
		preparedIndex = t.ensureScanAccessColumns(bounds, false, currentTx)
		for i, col := range conditionCols {
			if col == "$recset_contains" {
				fnptr := recSetContainsClosure(t, recSetBoundaryMatch(bounds, t.t))
				conditionGetters[i] = func(id uint32, _ uint32) scm.Scmer {
					return scm.NewClosure(fnptr, id)
				}
				continue
			}
			ccols[i] = t.getColumnStorageInput(col, false, initializedColumns, currentTx)
		}

	}
	conditionProgram := scm.PrepareSerialProc(condition)
	if sampling == nil {
		// Preserve ordinary runtime setup before taking its existing row lock.
		t.mu.RLock()
		defer t.mu.RUnlock()
	}

	acidMode := currentTx != nil && currentTx.Mode == TxACID
	mainCount := t.main_count
	visibleUniverse := int64(mainCount) + int64(len(t.deltaRows())) - int64(t.deletions.Count())
	count := int64(0)
	sampled := int64(0)
	capped := false
	indexRestricted := false
	candidateSpan := int64(-1)
	hookCandidates := int64(-1)
	hookUniverse := int64(0)
	cdataset := make([]scm.Scmer, len(conditionCols))

	var matches map[[32]byte]bool
	var test func(scm.Scmer) bool
	deferred := false
	if blob != nil {
		matches = make(map[[32]byte]bool)
		test = func(v scm.Scmer) bool { cdataset[0] = v; return scm.ToBool(conditionProgram.Call(cdataset)) }
	}
	var buf [256]uint32
	access := bounds
	indexBounds := newScanIndexBounds(access)
	t.iterateIndexEstimate(currentTx, access, preparedIndex, sampling, len(t.deltaRows()), buf[:], &candidateSpan, func(index *StorageIndex, active bool) {
		// Cold-index fallback now enforces the same exact sorted prefix before
		// invoking the sampling callback, so its candidates have the same
		// population semantics as an active index range.
		indexRestricted = indexBounds.len() > 0
		if active {
			if candidates, universe, ok := index.estimateHookCandidates(currentTx, access, sampling); ok {
				hookCandidates = int64(candidates) + int64(len(t.deltaRows()))
				hookUniverse = int64(universe) + int64(len(t.deltaRows()))
			}
		}
	}, func(batch []uint32) bool {
		if hookCandidates >= 0 {
			return false
		}
		clear(matches)
		for _, idx := range batch {
			if acidMode {
				if !currentTx.IsVisible(t, idx) {
					continue
				}
			} else if t.deletions.Get(uint(idx)) {
				continue
			}
			sampled++
			var matched bool
			if blob != nil && idx < mainCount {
				var available bool
				matched, available = blob.sampleMatch(idx, matches, test)
				if !available {
					deferred = true
					return false
				}
			} else {
				if idx < mainCount {
					for i, c := range ccols {
						if getter := conditionGetters[i]; getter != nil {
							cdataset[i] = getter(idx, 0)
						} else {
							cdataset[i] = c.GetValue(idx)
						}
					}
				} else {
					for i, col := range conditionCols {
						if getter := conditionGetters[i]; getter != nil {
							cdataset[i] = getter(idx, 0)
						} else if _, isProxy := ccols[i].(*StorageComputeProxy); isProxy {
							cdataset[i] = ccols[i].GetValue(idx)
						} else {
							cdataset[i] = t.getDeltaInput(int(idx-mainCount), col, initializedColumns)
						}
					}
				}
				matched = scm.ToBool(conditionProgram.Call(cdataset))
			}
			if matched {
				count++
				if count >= int64(limit) {
					capped = true
					return false
				}
			}
		}
		return true
	})
	if deferred {
		return filteredRowEstimate{deferred: true}
	}
	if hookCandidates >= 0 {
		return filteredRowEstimate{
			rows:       hookCandidates,
			examined:   hookUniverse,
			universe:   visibleUniverse,
			population: "index_hook_candidates",
			coverage:   "upper_bound",
		}
	}

	population := "table_rows"
	if indexRestricted {
		population = "index_candidates"
	}
	coverage := "exact"
	if capped {
		if population == "table_rows" {
			coverage = "sampled"
		} else if candidateSpan >= 0 {
			// The active sorted index already located both ends of its range.
			// That span is a conservative match upper bound even when residual
			// evaluation stopped at the row budget.
			if candidateSpan > count {
				count = candidateSpan
				coverage = "upper_bound"
			}
			capped = false
		} else {
			coverage = "lower_bound"
		}
	}
	return filteredRowEstimate{
		rows:       count,
		capped:     capped,
		examined:   sampled,
		universe:   visibleUniverse,
		population: population,
		coverage:   coverage,
	}
}

// A published batch owns its row directory and the distinct payload arrays.
// Each entry is the native slice descriptor for a single row, preserving its
// own width as columns are added. The directory itself stays a Go slice, so
// the descriptor's length limit applies only to rows, as in payload sizing.
// An index may borrow a payload, so choose sharing before index publication.
// Absolute registration and incremental growth use the same byte count.
type deltaStorage struct {
	rows         []scm.Scmer
	payloadBytes uint
	// Only the shard writer can use these precharged, unpublished cells.
	spare []scm.Scmer
}

func (d *deltaStorage) size() uint {
	if d == nil {
		return 0
	}
	return uint(unsafe.Sizeof(*d)) + uint(cap(d.rows))*uint(unsafe.Sizeof(scm.Scmer{})) + d.payloadBytes
}

func deltaPayloadSize(row scm.Scmer) uint {
	// The directory already pays for the descriptor, including unused capacity.
	return scm.ComputeSize(row) - uint(unsafe.Sizeof(row))
}

// deltaRows borrows a published immutable slice header. Writers append only beyond
// its visible extent; existing rows remain immutable across capacity growth.
func (t *storageShard) deltaRows() []scm.Scmer {
	if d := t.insertRows.Load(); d != nil {
		return d.rows
	}
	return nil
}

// Replacement paths (transfer, schema changes, initialization) build independent
// rows. They do not inherit sharing or accounting from the outgoing generation.
func (t *storageShard) publishDeltaRows(rows []scm.Scmer) {
	var payloadBytes uint
	for _, row := range rows {
		payloadBytes += deltaPayloadSize(row)
	}
	t.publishDeltaStorage(t.insertRows.Load(), &deltaStorage{rows: rows, payloadBytes: payloadBytes})
}

// reserve constructs a private header. Beyond the small-slice regime grow by
// one quarter, with a single allocation for a larger batch. Don't copy unused
// directory slots. No row count is narrowed to a compact descriptor length.
func (d *deltaStorage) reserve(n int) *deltaStorage {
	next := new(deltaStorage)
	if d != nil {
		*next = *d
	}
	rows := next.rows
	if n <= cap(rows)-len(rows) || cap(rows) < 256 {
		next.rows = slices.Grow(rows, n)
		return next
	}
	required, grown := len(rows)+n, cap(rows)+cap(rows)/4
	if required < len(rows) || grown < cap(rows) {
		next.rows = slices.Grow(rows, n)
		return next
	}
	next.rows = make([]scm.Scmer, len(rows), max(required, grown))
	copy(next.rows, rows)
	return next
}

const deltaPageCells = 64

// Reuse a single unpublished row for the batch. Small rows need no per-row
// temporary allocation, including when a repeated payload is found.
type deltaRowScratch [deltaPageCells / 2]scm.Scmer

func (scratch *deltaRowScratch) rowBuffer(width int) []scm.Scmer {
	if width > len(scratch) {
		return make([]scm.Scmer, width)
	}
	return scratch[:width:width]
}

// A retained index row can pin its entire page. Only pack cells with no
// individually owned backing, so neighbors cannot keep other objects alive.
func inlineDeltaRow(row []scm.Scmer) bool {
	for _, cell := range row {
		switch cell.GetTag() {
		case scm.TagNil, scm.TagBool, scm.TagInt, scm.TagFloat:
		default:
			return false
		}
	}
	return true
}

// appendRow runs under the shard write lock before publication to indexes.
// Never retain the caller's scratch. A repeated UPDATE may borrow an identical
// earlier payload, never its record ID, visibility or transaction ownership.
func (d *deltaStorage) appendRow(row []scm.Scmer, repeatDistance int) {
	i := len(d.rows)
	if repeatDistance > 0 && repeatDistance <= i {
		prior := d.rows[i-repeatDistance]
		if slices.Equal(prior.Slice(), row) {
			d.rows = append(d.rows, prior)
			return
		}
	}
	width := len(row)
	var cells []scm.Scmer
	if i >= deltaPageCells && width > 0 && width <= deltaPageCells/2 && inlineDeltaRow(row) {
		if len(d.spare) < width {
			// Prepay the entire page, even if a future width change strands
			// the unused tail. Published descriptors keep earlier pages live.
			d.spare = make([]scm.Scmer, (deltaPageCells/width)*width)
			d.payloadBytes += deltaPayloadSize(scm.NewSlice(d.spare))
		}
		cells = d.spare[:width:width]
		d.spare = d.spare[width:]
		copy(cells, row)
	} else {
		cells = make([]scm.Scmer, width)
		copy(cells, row)
		d.payloadBytes += deltaPayloadSize(scm.NewSlice(cells))
	}
	d.rows = append(d.rows, scm.NewSlice(cells))
}

// If a later default or callback panics, no uncommitted pointers may remain
// in the borrowed suffix of either array. Never clear a published generation.
func (t *storageShard) discardUnpublishedDelta(previous, next *deltaStorage) {
	if previous != nil && t.insertRows.Load() == previous {
		clear(next.rows[len(previous.rows):])
		clear(previous.spare)
	}
}

func (t *storageShard) publishDeltaStorage(previous, next *deltaStorage) {
	if !t.insertRows.CompareAndSwap(previous, next) {
		panic("concurrent delta publication without mutation ownership")
	}
}

func (t *storageShard) getDelta(idx int, col string) scm.Scmer {
	item := t.deltaRows()[idx].Slice()
	colidx, ok := t.deltaColumns[col]
	if ok {
		if colidx < len(item) {
			return item[colidx]
		}
	}
	// Computed / ORC columns have no physical delta slot. Their value contract is
	// defined by the column runtime, so delta rows must read through the proxy
	// instead of silently degrading to NULL.
	if cs, ok := t.columns[col]; ok {
		if proxy, ok := cs.(*StorageComputeProxy); ok {
			return proxy.GetValue(t.main_count + uint32(idx))
		}
	}
	return scm.NewNil()
}

// Close only at a completed physical retirement boundary. The final native
// admission check and Close share mu; payload/blob cleanup must happen outside it.
func (t *storageShard) closeRetiredLog() {
	// First-touch forwarding and first cache leases already own mu. Join
	// those admissions at the final check, but never wait or release blobs
	// while holding this physical shard mutex.
	for {
		if err := t.t.waitForShardDrain(context.Background(), t.persistenceInUse); err != nil {
			panic(err)
		}
		t.mu.Lock()
		if t.persistenceInUse() {
			t.mu.Unlock()
			continue
		}
		func() {
			defer t.mu.Unlock()
			if t.logfile != nil {
				t.logfile.Close()
				t.logfile = nil
			}
		}()
		break
	}
}

// Each index is registered separately and retains its shard. Successors
// receive copies of the definitions. Only retire the predecessor after its
// last reader has drained, outside shard and directory locks.
func (t *storageShard) deregisterRetiredIndexes() {
	t.mu.RLock()
	indexes := slices.Clone(t.indexDirectorySnapshot())
	t.mu.RUnlock()
	for _, index := range indexes {
		GlobalCache.Remove(index)
	}
}

func (t *storageShard) RemoveFromDisk() {
	if t.t.schema != nil && clusterRetainsShard(t) {
		return
	}
	if t.t.schema != nil && (replicationRetainsCatalogs(t.home().Name) || t.catalogOwner != "" && replicationRetainsCatalogs(t.catalogOwner)) {
		return
	}
	t.cleanupOnce.Do(func() {
		// Rebuild retirement may overlap a later ADD after releasing ddlMu.
		// Borrow one published directory, never the mutable declaration slice.
		columns := t.t.columnDeclarations()
		t.closeRetiredLog()
		t.deregisterRetiredIndexes()
		// Release blob refcounts before removing column files.
		// Skip for COLD shards (columns not loaded) -- orphaned blobs will be cleaned by (clean).
		for _, col := range columns {
			if cs, ok := t.columns[col.Name]; ok && cs != nil {
				if blob, ok := cs.(*OverlayBlob); ok {
					blob.ReleaseBlobs(uint(t.main_count))
				}
			}
		}
		if t.volatilePhysicalGeneration() {
			return
		}
		for _, col := range columns {
			t.home().persistence.RemoveColumn(t.uuid.String(), col.Name)
		}
		t.home().persistence.RemoveColumn(t.uuid.String(), blobManifestColumn)
		t.home().persistence.RemoveLog(t.uuid.String())
		t.home().catalog.forgetLookups(t.uuid)
	})
}

// discardUnpublishedShard removes files belonging to a generation that failed
// before schema.json ever referenced it. It is deliberately separate from
// RemoveFromDisk: published generations may only be retired by the explicit
// lifecycle paths documented in the storage contract.
func discardUnpublishedShard(s *storageShard) {
	if s == nil || s.t == nil || s.home() == nil || s.home().persistence == nil {
		return
	}
	if s.logfile != nil {
		s.logfile.Close()
		s.logfile = nil
	}
	if s.uuid == uuid.Nil {
		return
	}
	for _, col := range s.t.Columns {
		if storage, ok := s.columns[col.Name]; ok && storage != nil {
			if blob, ok := storage.(*OverlayBlob); ok {
				blob.ReleaseBlobs(uint(s.main_count))
			}
		}
	}
	for _, col := range s.t.Columns {
		s.home().persistence.RemoveColumn(s.uuid.String(), col.Name)
	}
	s.home().persistence.RemoveColumn(s.uuid.String(), blobManifestColumn)
	s.home().persistence.RemoveLog(s.uuid.String())
}

// removePersistence removes on-disk files (columns + logfile) for this shard
// without invalidating the shard itself. Unlike RemoveFromDisk (which uses
// sync.Once and is intended for shard disposal), this method allows the shard
// to continue living in RAM after its persistence has been stripped.
// Caller must hold s.mu.Lock().
//
// ⚠️  DATA SAFETY: This operation is IRREVERSIBLE and results in PERMANENT DATA
// LOSS for the on-disk representation of this shard. It must only be called
// from transitionShardEngine when the caller has explicitly requested
// ENGINE=memory via ALTER TABLE. Never call this from background cleanup,
// eviction, or any path triggered without explicit user intent.
func (s *storageShard) removePersistence() {
	if s.logfile != nil {
		s.logfile.Close()
		s.logfile = nil
	}
	for _, col := range s.t.Columns {
		s.home().persistence.RemoveColumn(s.uuid.String(), col.Name)
	}
	s.home().persistence.RemoveColumn(s.uuid.String(), blobManifestColumn)
	s.home().persistence.RemoveLog(s.uuid.String())
}

// transitionShardEngine handles the per-shard work when ALTER TABLE ENGINE=
// changes the persistency mode. Caller must hold s.mu.Lock() and the table's
// PersistencyMode must already be set to newMode.
//
// ⚠️  DATA SAFETY: The Persisted→Memory transition is IRREVERSIBLE. All
// column files and WAL for this shard are permanently deleted. This path is
// only reached from an explicit ALTER TABLE … ENGINE=memory statement.
// Do NOT add calls to this function from background or cleanup code paths.
//
// Transition safety matrix:
//   - Safe/Logged/Sloppy → Memory : permanent disk deletion (see removePersistence)
//   - Memory → Safe/Logged/Sloppy : safe; in-RAM data is serialised to disk
//   - Safe/Logged → Sloppy        : WAL removed; future writes lose crash safety
//   - Sloppy → Safe/Logged        : WAL opened; future writes become durable
//   - Safe ↔ Logged               : no-op at shard level
func transitionShardEngine(s *storageShard, oldMode, newMode PersistencyMode) {
	oldPersisted := oldMode != Memory && oldMode != Cache
	newPersisted := newMode != Memory && newMode != Cache

	switch {
	case oldPersisted && !newPersisted:
		// Persisted → Memory/Cache: IRREVERSIBLE — permanently delete on-disk files.
		// Only reached via explicit ALTER TABLE ENGINE=memory/cache.
		GlobalCache.Remove(s)
		s.removePersistence()
		if newMode == Cache && !s.t.isEphemeralQueryTable() {
			s.setState(SHARED)
			GlobalCache.AddItem(s, int64(s.exclusiveSizeLocked()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
		} else {
			s.setState(WRITE)
		}

	case !oldPersisted && newPersisted:
		// Memory/Cache → Persisted: materialize columns to disk, register with cache
		// (Cache→Persisted goes through the rebuild path in storage.go; this case
		// handles other non-persisted→persisted transitions that may arise.)
		if oldMode == Cache {
			GlobalCache.Remove(s)
		}
		s.ensureLoaded()
		// write each column to disk
		for colName, cs := range s.columns {
			if cs == nil {
				continue
			}
			f := s.home().persistence.WriteColumn(s.uuid.String(), colName)
			cs.Serialize(f)
			finishColumnWrite(f, newMode == Safe)
		}
		writeBlobManifest(s)
		// open logfile for Safe/Logged
		if newMode == Safe || newMode == Logged {
			s.logfile = s.home().persistence.OpenLog(s.uuid.String())
		}
		s.setState(SHARED)
		if !s.t.isEphemeralQueryTable() {
			GlobalCache.AddItem(s, int64(s.exclusiveSizeLocked()), TypeShard, shardCleanup, shardLastUsed, nil)
		}

	case oldMode == Memory && newMode == Cache:
		// Memory → Cache: register with CacheManager as TypeCacheEntry
		s.setState(SHARED)
		if !s.t.isEphemeralQueryTable() {
			GlobalCache.AddItem(s, int64(s.exclusiveSizeLocked()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
		}

	case oldMode == Cache && newMode == Memory:
		// Cache → Memory: deregister from CacheManager
		GlobalCache.Remove(s)
		s.setState(WRITE)

	case oldMode == Sloppy && (newMode == Safe || newMode == Logged):
		// Sloppy → Safe/Logged: open logfile
		s.logfile = s.home().persistence.OpenLog(s.uuid.String())

	case (oldMode == Safe || oldMode == Logged) && newMode == Sloppy:
		// Safe/Logged → Sloppy: close and remove logfile
		if s.logfile != nil {
			s.logfile.Close()
			s.logfile = nil
		}
		s.home().persistence.RemoveLog(s.uuid.String())

	default:
		// Safe ↔ Logged: no-op on shard level (both use logfiles identically)
	}
}

// replayRebuiltRows replays one column's values in rebuiltRowIDs order for
// shard rebuild's scan/build passes. mainRecids/mainMask (precomputed once
// per shard, shared across every column) identify which slots of
// rebuiltRowIDs are sourced from main storage; those are bulk-fetched from
// reader in a single GetValueMulti call instead of one GetValue per row.
// Delta-sourced slots still go through getDelta one row at a time, since
// that reads a plain Go map rather than a ColumnStorage.
func replayRebuiltRows(reader ColumnReader, mainRecids []uint32, mainMask []bool, rebuiltRowIDs []uint32, mainCount uint32, col string, getDelta func(int, string) scm.Scmer, emit func(uint32, scm.Scmer)) {
	buf := make([]scm.Scmer, len(mainRecids))
	if len(mainRecids) > 0 {
		reader.GetValueMulti(mainRecids, buf, 1)
	}
	bufIdx := 0
	for k, id := range rebuiltRowIDs {
		if mainMask[k] {
			emit(uint32(k), buf[bufIdx])
			bufIdx++
		} else {
			emit(uint32(k), getDelta(int(id-mainCount), col))
		}
	}
}

// Rebuild receives only operation-owned authorities. Neither option is a
// persisted format, a transaction reset, or an independent admission grant.
type shardRebuildOptions struct {
	catalogEncoding *catalogEncodingRebuild
	finalization    *nativeFinalization
}

// rebuild main storage from main+delta
func (t *storageShard) rebuild(all bool, options ...shardRebuildOptions) *storageShard {
	if len(options) > 1 {
		panic("multiple shard rebuild options")
	}
	var selected shardRebuildOptions
	if len(options) == 1 {
		selected = options[0]
	}
	encoding := selected.catalogEncoding
	if encoding != nil {
		encoding.validate(t)
		all = true
	}
	initializedColumns := t.initializedColumnInput(t.t.bindColumnInput(nil))
	if cell := t.coherence.Load(); cell != nil && cell.engine != nil && cell.engine.cluster != nil && cell.resolved().ownstate.Phase() != mosi.M {
		return t
	}
	// An unchanged cold shard already is a complete persistent generation:
	// its UUID references both the column files and any unreplayed WAL. Keep it
	// byte-for-byte instead of loading it merely for a periodic rebuild or
	// shutdown. A forced rebuild must materialize it before continuing.
	var columnSnapshot map[string]ColumnStorage
	var indexSnapshot []*StorageIndex
	var deltaColumnsSnapshot map[string]int
	var insertsSnapshot []scm.Scmer
	var mainCount uint32
	var needsCheckpoint bool
	var maxInsertIndex int
	var deletions NonLockingReadMap.NonBlockingBitMap
	var rollbackProtected NonLockingReadMap.NonBlockingBitMap
	var initialRecovery checkpointRecoveryProjection
	var visibilitySnapshot map[*transactionState]*transactionVisibilityCapture
	for {
		t.mu.Lock()
		if t.state() != COLD {
			if next := t.loadNext(); next != nil {
				t.mu.Unlock()
				// lock+unlock the next shard so we don't return too early (sync hazards)
				next.mu.Lock()
				next.mu.Unlock()
				if t.loadNext() != next || !t.nextReady.Load() {
					continue // the private builder failed; the source still owns recovery
				}
				return next // already rebuilding (happens on parallel inserts)
			}
			var retry func()
			initialRecovery, retry = t.captureCheckpointRecoveryLocked(selected.finalization)
			if retry != nil {
				t.mu.Unlock()
				retry()
				continue
			}

			maxInsertIndex = len(t.deltaRows())
			deletions = t.deletions.Copy()
			rollbackProtected = t.rollbackProtected.Copy()
			needsCheckpoint = all || maxInsertIndex > 0 || deletions.Count() > 0 || t.walNeedsDecision.Load() || t.hasPendingComputedWritesLocked()
			if !needsCheckpoint {
				// Keep one owner of the column map, indexes and lazy-loaded
				// storages. A replacement sharing those objects would guard
				// them with a different mutex while old readers are still live.
				t.mu.Unlock()
				return t
			}
			if needsCheckpoint {
				// Materialize cold columns before publishing t.next. The initial
				// snapshot and rebuild publication must become visible atomically;
				// only the bounded final catch-up reacquires the source afterward.
				var nilCols []string
				for col, storage := range t.columns {
					if storage == nil {
						nilCols = append(nilCols, col)
					}
				}
				if len(nilCols) > 0 {
					t.mu.Unlock()
					for _, col := range nilCols {
						t.ensureColumnLoaded(col, false, nil)
					}
					continue
				}
				columnSnapshot = make(map[string]ColumnStorage, len(t.columns))
				for col, storage := range t.columns {
					columnSnapshot[col] = storage
				}
				if initializedColumns != nil {
					for name, c := range initializedColumns.fields {
						if _, found := columnSnapshot[name]; !found {
							columnSnapshot[name] = &StorageConst{value: c.Value, count: uint64(c.MainRows)}
						}
					}
				}
				indexSnapshot = snapshotIndexesForRebuild(t.Indexes, 0.9)
				deltaColumnsSnapshot = make(map[string]int, len(t.deltaColumns))
				for col, index := range t.deltaColumns {
					deltaColumnsSnapshot[col] = index
				}
				insertsSnapshot = append([]scm.Scmer(nil), t.deltaRows()[:maxInsertIndex]...)
				mainCount = t.main_count
			}
			break
		}
		if !all {
			t.mu.Unlock()
			return t
		}
		t.mu.Unlock()
		t.ensureLoaded()
	}

	// concurrency! when rebuild is run in background, inserts and deletions into and from old delta storage must be duplicated to the ongoing process
	locked := true
	removedFromCache := false
	defer func() {
		if locked {
			t.mu.Unlock()
		}
	}()
	result := new(storageShard)
	result.t = t.t
	result.rebuildSource = weak.Make(t)
	result.catalogHome = t.catalogHome
	result.catalogOwner = t.catalogOwner
	if t.catalogOwner != "" {
		// Physical compaction preserves raw source encoding. Only an admitted
		// canonical producer changes cells before claiming the current version.
		result.catalogVersion = t.catalogVersion
		if encoding != nil {
			result.catalogVersion = catalogFormatVersion
		}
	}
	result.catalogPrivate.Store(t.catalogOwner != "")
	result.coherence.Store(t.coherence.Load())
	result.localMutations.Store(t.localMutationState())
	result.setState(WRITE) // mark as live so ensureLoaded() won't reset columns
	result.mu.Lock()       // interlock so no one will rebuild the shard twice
	visibilitySnapshot = t.captureVisibilityLocked()
	// Publish only after result.mu is held. A mutator that observes next can
	// therefore buffer on the source shard without touching partial state.
	t.nextPendingDeletes = nil
	t.nextPendingVisibility = nil
	t.nextReady.Store(false)
	t.storeNext(result)
	resultLocked := true
	defer func() {
		if resultLocked {
			result.mu.Unlock()
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			// If rebuild panics, ensure we don't leave a half-built shard reachable via t.next.
			// Otherwise, later rebuild/save cycles may publish a schema referencing a UUID whose
			// column files were never written.
			t.clearNext(result)
			t.clearNextTranslation()
			if result.logfile != nil {
				func() { defer func() { _ = recover() }(); result.logfile.Close() }()
			}
			if result.uuid != uuid.Nil && result.t != nil && result.home() != nil && result.home().persistence != nil {
				func() { defer func() { _ = recover() }(); result.home().persistence.RemoveLog(result.uuid.String()) }()
				for _, col := range result.t.Columns {
					func() {
						defer func() { _ = recover() }()
						result.home().persistence.RemoveColumn(result.uuid.String(), col.Name)
					}()
				}
				func() {
					defer func() { _ = recover() }()
					result.home().persistence.RemoveColumn(result.uuid.String(), blobManifestColumn)
				}()
			}
			// Re-register old shard with CacheManager if we deregistered it
			if removedFromCache && t.t != nil {
				if t.t.PersistencyMode == Cache && !t.t.isEphemeralQueryTable() {
					GlobalCache.AddItem(t, int64(t.exclusiveSize()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
				} else if t.t.PersistencyMode != Memory && !t.t.isEphemeralQueryTable() {
					GlobalCache.AddItem(t, int64(t.exclusiveSize()), TypeShard, shardCleanup, shardLastUsed, nil)
				}
			}
			panic(r)
		}
	}()

	// The expensive build can now run without blocking source mutations. Their
	// delta suffix and delete recids are replayed by the bounded final catch-up.

	{ // Non-checkpointing calls have already returned the original shard.
		result.uuid, _ = uuid.NewRandom() // new uuid, serialize

		var b strings.Builder
		b.WriteString("rebuilding shard for table ")
		b.WriteString(t.t.Name)
		b.WriteString("(")

		// prepare delta storage
		result.columns = make(map[string]ColumnStorage)
		result.deltaColumns = make(map[string]int)
		result.deletions.Reset()
		if result.t.PersistencyMode == Safe || result.t.PersistencyMode == Logged {
			// safe mode: also write all deltas to disk
			result.logfile = result.home().persistence.OpenLog(result.uuid.String())
		}
		t.mu.Unlock() // release lock, from now on, deletions+inserts should work
		locked = false

		// Deregister old shard from CacheManager early to prevent eviction
		// from destroying column data that rebuild reads from.
		GlobalCache.Remove(t)
		removedFromCache = true

		// transfer indexes early so we know which index is Native (physically sorted)
		rebuildIndexes(indexSnapshot, result, true)

		getDelta := func(idx int, col string) scm.Scmer {
			if value, ok := initialColumnValue(initializedColumns, col, idx); ok {
				return value
			}
			item := insertsSnapshot[idx].Slice()
			if colidx, ok := deltaColumnsSnapshot[col]; ok && colidx < len(item) {
				return item[colidx]
			}
			if proxy, ok := columnSnapshot[col].(*StorageComputeProxy); ok {
				return proxy.GetValue(mainCount + uint32(idx))
			}
			return scm.NewNil()
		}
		keepRecid := func(recid uint32) bool {
			return !deletions.Get(uint(recid)) || rollbackProtected.Get(uint(recid))
		}

		// compute sort permutation for the Native index (if any)
		var sortPerm []uint32
		for _, idx := range result.Indexes {
			if !idx.Native {
				continue
			}
			// check that all index columns exist in old shard
			allFound := true
			for _, col := range idx.Cols {
				if _, ok := columnSnapshot[col]; !ok {
					allFound = false
					break
				}
			}
			if !allFound {
				idx.Native = false
				break
			}
			sortPerm = make([]uint32, 0, int(mainCount)+maxInsertIndex)
			for i := uint32(0); i < mainCount; i++ {
				if keepRecid(i) {
					sortPerm = append(sortPerm, i)
				}
			}
			for i := 0; i < maxInsertIndex; i++ {
				if keepRecid(mainCount + uint32(i)) {
					sortPerm = append(sortPerm, mainCount+uint32(i))
				}
			}
			func() {
				readers := make(map[string]ColumnReader, len(idx.Cols))
				for _, name := range idx.Cols {
					reader := columnSnapshot[name].GetCachedReader(ReadDecoded)
					readers[name] = reader
					defer ReleaseColumnReader(reader)
				}
				hybridsort.HybridSort(sortPerm, func(idA, idB uint32) bool {
					for colIdx, colName := range idx.Cols {
						var va, vb scm.Scmer
						if idA < mainCount {
							va = readers[colName].GetValue(idA)
						} else {
							va = getDelta(int(idA-mainCount), colName)
						}
						if idB < mainCount {
							vb = readers[colName].GetValue(idB)
						} else {
							vb = getDelta(int(idB-mainCount), colName)
						}
						if encoding != nil {
							va = canonicalCatalogStoredCell(t.catalogVersion, t.t.Name, colName, va)
							vb = canonicalCatalogStoredCell(t.catalogVersion, t.t.Name, colName, vb)
						}
						if idx.lessAt(colIdx, va, vb) {
							return true
						}
						if idx.lessAt(colIdx, vb, va) {
							return false
						}
					}
					return false
				})
			}()
			break
		}

		rowCap := int(mainCount) + maxInsertIndex
		rebuiltRowIDs := make([]uint32, 0, rowCap)
		if sortPerm != nil {
			rebuiltRowIDs = append(rebuiltRowIDs, sortPerm...)
		} else {
			for idx := uint32(0); idx < mainCount; idx++ {
				if keepRecid(idx) {
					rebuiltRowIDs = append(rebuiltRowIDs, idx)
				}
			}
			for idx := 0; idx < maxInsertIndex; idx++ {
				globalID := mainCount + uint32(idx)
				if keepRecid(globalID) {
					rebuiltRowIDs = append(rebuiltRowIDs, globalID)
				}
			}
		}
		// mainRecids/mainMask precompute, once per rebuilt shard (not per column),
		// which slots of rebuiltRowIDs are sourced from main storage vs delta so
		// every column's scan/build replay can bulk-fetch its main-sourced values
		// in one GetValueMulti call instead of one GetValue per row.
		mainRecids := make([]uint32, 0, len(rebuiltRowIDs))
		mainMask := make([]bool, len(rebuiltRowIDs))
		for k, id := range rebuiltRowIDs {
			if id < mainCount {
				mainMask[k] = true
				mainRecids = append(mainRecids, id)
			}
		}

		nextTranslation := make(map[uint32]uint32, len(rebuiltRowIDs))
		for newRecid, oldRecid := range rebuiltRowIDs {
			nextTranslation[oldRecid] = uint32(newRecid)
		}
		t.setNextTranslation(nextTranslation)
		projectRebuildVisibility(result, nextTranslation, visibilitySnapshot)
		for oldRecid, newRecid := range nextTranslation {
			if rollbackProtected.Get(uint(oldRecid)) {
				result.rollbackProtected.Set(uint(newRecid), true)
			}
			if deletions.Get(uint(oldRecid)) {
				result.deletions.Set(uint(newRecid), true)
			}
			if cell, pending := initialRecovery[oldRecid]; pending {
				result.writeCheckpointRecoveryLocked(newRecid, cell)
			} else if deletions.Get(uint(oldRecid)) && result.logfile != nil {
				result.writeRecoveryEntry(LogEntryDelete{idx: newRecid})
			}
		}

		// copy column data in two phases: scan, build (if delta is non-empty)
		isFirst := true
		for col, c := range columnSnapshot {
			if isFirst {
				isFirst = false
			} else {
				b.WriteString(", ")
			}

			if oldProxy, ok := c.(*StorageComputeProxy); ok {
				if encoding != nil {
					panic("canonical native catalog source is not stored scalar content")
				}
				newProxy := cloneComputeProxyRows(oldProxy, result, rebuiltRowIDs)
				result.columns[col] = newProxy
				result.main_count = uint32(len(rebuiltRowIDs))
				result.plannerMainRows.Store(result.main_count)
				b.WriteString(col)
				b.WriteString(" ")
				b.WriteString(newProxy.String())
				if t.t.PersistencyMode != Memory && t.t.PersistencyMode != Cache {
					f := result.home().persistence.WriteColumn(result.uuid.String(), col)
					newProxy.Serialize(f)
					finishColumnWrite(f, t.durableColumns())
				}
				continue
			}

			var newcol ColumnStorage
			i := uint32(len(rebuiltRowIDs))
			func() {
				// Both replay passes consume the complete selected main extent.
				reader := c.GetCachedReader(ReadDecoded)
				defer ReleaseColumnReader(reader)
				newcol = buildColumnStorage(i, result.home(), result.catalogHome != nil || result.volatilePhysicalGeneration(), func(emit func(uint32, scm.Scmer)) {
					if encoding != nil {
						normalizedEmit := func(id uint32, value scm.Scmer) {
							emit(id, canonicalCatalogStoredCell(t.catalogVersion, t.t.Name, col, value))
						}
						replayRebuiltRows(reader, mainRecids, mainMask, rebuiltRowIDs, mainCount, col, getDelta, normalizedEmit)
					} else {
						replayRebuiltRows(reader, mainRecids, mainMask, rebuiltRowIDs, mainCount, col, getDelta, emit)
					}
				})
			}()

			result.columns[col] = newcol
			result.main_count = i
			result.plannerMainRows.Store(i)

			// write statistics
			b.WriteString(col) // colname
			b.WriteString(" ")
			b.WriteString(newcol.String()) // storage type (remove *storage.Storage, so it will only say SCMER, Sparse, Int or String)

			// write to disc (only if required)
			if t.t.PersistencyMode != Memory && t.t.PersistencyMode != Cache {
				f := result.home().persistence.WriteColumn(result.uuid.String(), col)
				newcol.Serialize(f) // col takes ownership of f, so they will defer f.Close() at the right time
				finishColumnWrite(f, t.durableColumns())
			}
		}
		b.WriteString(") -> ")
		b.WriteString(fmt.Sprint(result.main_count))
		// system_schema shards are rewritten with every schema commit; their
		// rebuilds are not table maintenance worth a log line each.
		if t.catalogHome == nil {
			fmt.Println(b.String())
		}

		// An ordered proxy can repair a missing value only through a published
		// table scan. This successor is still private and locked. Leave an
		// incomplete index with its existing lazy builder until publication.
		readyForIndex := func(name string) bool {
			cs := result.columns[name]
			if proxy, ok := cs.(*StorageComputeProxy); ok && proxy.isOrdered {
				// Cloning marks only rows in the new main extent as valid.
				return proxy.validMask.Count() == uint(result.main_count)
			}
			return cs != nil
		}
		for _, idx := range result.Indexes {
			if idx.loadSavings() >= 2.0 && (idx.baseState == nil || !idx.baseState.active) {
				// Verify all required columns exist before building the index.
				// A column may be absent from this shard if it was added after
				// the shard was created (e.g. ALTER TABLE ADD COLUMN).
				allFound := true
				for i, colName := range idx.Cols {
					if len(idx.ColMapFn) > i && !idx.ColMapFn[i].IsNil() {
						// computed column: check that all source columns exist
						for _, mc := range idx.ColMapCols[i] {
							if !readyForIndex(mc) {
								allFound = false
								break
							}
						}
					} else {
						// raw column: check the column itself exists
						if !readyForIndex(colName) {
							allFound = false
						}
					}
					if !allFound {
						break
					}
				}
				if allFound {
					func() {
						getters := idx.buildGetters(nil, nil, idx.t.t.bindColumnInput(nil))
						defer releaseIndexGetters(getters)
						idx.buildIndex(getters, nil, idx.t.t.bindColumnInput(nil))
					}()
					idx.registerCurrentGeneration(true)
				}
			}
		}

		// Do not persist schema from inside shard rebuild; callers
		// publish the new shard pointer and then save atomically at the
		// table/database level to avoid transient, inconsistent schemas.

		// Keep the old WAL until the caller has durably published the new shard
		// list and saved schema.json. Otherwise a crash between rebuild and
		// publish can leave schema.json pointing at the old shard UUID after its
		// WAL was already removed, losing rows that only existed in the old log.

		// The caller retains the old shard until the new schema generation is
		// durably committed, then removes it explicitly. A finalizer must never
		// delete files because the last committed schema may still reference them.

		// The manifest describes the finished main columns only; catch-up rows
		// remain in the delta/WAL. Persist it while this successor is private,
		// before nextReady admits writers that would wait for result.mu.
		writeBlobManifest(result)

		// Writers never wait for result.mu while the expensive generation is
		// built. Briefly stop source mutations, replay only the delta suffix and
		// buffered deletes, then switch subsequent mutations to direct forwarding.
		var inherited *acidPreparation
		for {
			t.mu.Lock()
			preparation := t.prepared.Load()
			if preparation != nil && preparation != inherited {
				intents := preparation.projectLocked(t, result)
				t.mu.Unlock()
				// result remains private. Source readers/writers retain their
				// ordinary generation while the prepared WAL barrier is flushed.
				preparation.persistProjected(result, intents)
				inherited = preparation
				continue
			}
			pendingRecovery, retry := t.captureCheckpointRecoveryLocked(selected.finalization)
			if retry != nil {
				t.mu.Unlock()
				retry()
				continue
			}
			t.catchUpRebuildLocked(result, maxInsertIndex, initialRecovery, pendingRecovery)
			result.tempColumnBytes = t.tempColumnBytes
			t.tempColumnBytes = nil
			// A forwarded DELETE probes the successor without waiting. Release the
			// private builder first, while the source still excludes mutations.
			result.mu.Unlock()
			resultLocked = false
			t.nextReady.Store(true)
			t.mu.Unlock()
			break
		}
	}
	// Register the new shard with CacheManager
	result.registerCachedStorage()
	return result
}

func (s *storageShard) registerCachedStorage() {
	atomic.StoreUint64(&s.lastAccessed, uint64(time.Now().UnixNano()))
	if s.t.PersistencyMode == Cache && !s.t.isEphemeralQueryTable() {
		GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeCacheEntry, cacheShardCleanup, shardLastUsed, nil)
	} else if s.t.PersistencyMode != Memory && !s.t.isEphemeralQueryTable() {
		GlobalCache.AddItem(s, int64(s.exclusiveSize()), TypeShard, shardCleanup, shardLastUsed, nil)
	}
}

// A live shared snapshot opens an append handle only after acquiring native M.
// Catalog constructors also defer opening until tenant authority and physical
// storage have both been bound; their synthetic table owns no backend.
func (s *storageShard) ensureMutationLog() {
	if (s.t.PersistencyMode != Safe && s.t.PersistencyMode != Logged) || (!sharedClusterSource(s.t) && s.catalogOwner == "") {
		return
	}
	if s.logfile != nil && (s.catalogOwner == "" || s.catalogNamespaceReady.Load()) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.logfile == nil {
		s.logfile = s.home().persistence.OpenLog(s.uuid.String())
	}
	if s.catalogOwner != "" && !s.catalogNamespaceReady.Load() {
		// A catalog's WAL can first appear after its tenant root was synced.
		// Sync its system-backend directory before accepting any mutation;
		// syncing only the tenant's decision log cannot preserve this entry.
		s.home().persistence.SyncNamespace()
		s.catalogNamespaceReady.Store(true)
	}
}

func (topology *tableShardTopology) updateDestination(positions map[string]int, row []scm.Scmer) *storageShard {
	bucket := 0
	for _, dim := range topology.dimensions {
		position, ok := positions[dim.Column]
		if !ok || position >= len(row) {
			panic("partition column missing from native UPDATE image")
		}
		bucket = bucket*dim.NumPartitions + computeShardDimensionIndex(dim, row[position])
	}
	return topology.shards[bucket]
}

// Cursor stability publishes rows immediately. Bring both physical writers
// together before key reservation so readers cannot observe half a move.
// An ACID participant can instead stage its invisible image remotely.
func (target *storageShard) localPartitionWriter(tx *TxContext) WriteAccess {
	cluster := activeNodeCluster()
	resource := cluster.manager.shardResource(target)
	if !cluster.tryAcquire(scanQueryContext(tx, cluster.ctx), resource, mosi.M) {
		panic(sqldb.NewSQLError1(1213, "40001", "Concurrent partition ownership change; retry transaction"))
	}
	write, ok := target.getWrite(tx, false, nil)
	if !ok {
		panic(sqldb.NewSQLError1(1213, "40001", "Partition UPDATE destination is busy; retry transaction"))
	}
	return write
}

// Revalidate the two physical endpoints under their own writers. A concurrent
// topology replacement must retry before using a stale row coordinate.
func (s *storageShard) checkPartitionUpdate() {
	topo := s.generation.Load()
	if topo == nil || topo != s.t.topology.Load() || topo.mode != ShardModePartition || s.loadNext() != nil || s.t.repartitionDualWriteActive.Load() {
		panic(sqldb.NewSQLError1(1213, "40001", "Partition changed during UPDATE; retry transaction"))
	}
}

// A remote target retains the same ACID decision through its reserved writer.
// It receives a complete stored image after assignment and constraint checks.
// The source alone owns logical effects. The normal append records the hidden
// insert, transaction participant and recovery entry before returning.
func (s *storageShard) appendPartitionUpdate(columns []string, row []scm.Scmer, tx *TxContext, guard *uniqueWriteGuard) {
	positions := make(map[string]int, len(columns))
	for _, column := range mutationColumns(s.t, tx, tx.mutationInputFor(s.t), nil) {
		if isRuntimeComputedColumn(column) {
			continue
		}
		i := len(positions)
		if i >= len(columns) || columns[i] != column.Name {
			panic("partition UPDATE declaration mismatch")
		}
		positions[column.Name] = i
	}
	if len(positions) != len(columns) || len(row) != len(columns) {
		panic("incomplete partition UPDATE image")
	}
	s.lockForMutation(tx, guard)
	defer s.mu.Unlock()
	s.checkPartitionUpdate()
	s.ensureMainCount(true, tx)
	if s.generation.Load().updateDestination(positions, row).uuid != s.uuid {
		panic("partition UPDATE reached a different destination")
	}
	s.insertPreparedLocked(columns, [][]scm.Scmer{row}, nil, false, true, nil, tx, guard, nil)
}

// The caller holds the source lock. Never block on another owner while
// holding it. Local moves publish under both locks, while remote ACID moves
// remain hidden on both sides until their common transaction decision.
func (s *storageShard) movePreparedUpdateLocked(id uint32, target *storageShard, columns []string, row []scm.Scmer, tx *TxContext, guard *uniqueWriteGuard) {
	s.checkPartitionUpdate()
	acid := tx != nil && tx.Mode == TxACID
	remote := false
	if guard != nil && guard.reservations != nil {
		set := guard.reservations
		if part := set.nativeShard(target); part != nil {
			target = part.shard
		} else {
			if !acid {
				panic(sqldb.NewSQLError1(1213, "40001", "Remote partition UPDATE requires an ACID transaction"))
			}
			s.runWithWriteLockReleased(tx, func() {
				set.call(target, "update_destination", uniqueStringArray(columns), uniqueRowArray([][]scm.Scmer{row}))
			})
			remote = true
		}
	} else {
		var access WriteAccess
		s.runWithWriteLockReleased(tx, func() {
			var ok bool
			access, ok = target.getWrite(tx, false, nil)
			if !ok {
				panic(sqldb.NewSQLError1(1213, "40001", "Partition UPDATE destination is busy; retry transaction"))
			}
		})
		defer access.Release()
		target = access.shard
	}
	s.checkPartitionUpdate()
	if tx != nil && !tx.IsVisible(s, id) || tx == nil && s.deletions.Get(uint(id)) {
		panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
	}
	s.checkRowWriteLocked(tx, id)
	if !remote {
		if !target.mu.TryLock() {
			panic(sqldb.NewSQLError1(1213, "40001", "Concurrent partition UPDATE; retry transaction"))
		}
		defer target.mu.Unlock()
		target.checkPartitionUpdate()
		target.ensureMainCount(true, tx)
		newID := target.insertPreparedLocked(columns, [][]scm.Scmer{row}, nil, false, true, nil, tx, guard, nil)
		if !acid && tx != nil {
			s.inheritRowReservationLocked(tx, id, target, newID)
		}
	}
	if acid {
		if !tx.UnstageRow(s, id) {
			tx.AddToDeleteMask(s, id)
		}
		return
	}
	s.deletions.Set(uint(id), true)
	var txID string
	if tx != nil {
		s.rollbackProtected.Set(uint(id), true)
		tx.LogDelete(s, id)
		txID = tx.durableID()
	}
	if (s.t.PersistencyMode == Safe || s.t.PersistencyMode == Logged) && s.logfile != nil {
		s.writeRecoveryEntry(LogEntryDelete{idx: id, txID: txID})
	}
}
