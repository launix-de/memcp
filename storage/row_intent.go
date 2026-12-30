/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "time"
import "context"
import "github.com/launix-de/go-mysqlstack/sqldb"

func rowLockConflict() {
	panic(sqldb.NewSQLError1(1205, "HY000", "Lock wait timeout exceeded; try restarting transaction"))
}

func staleLockTarget() {
	panic(sqldb.NewSQLError1(1213, "40001", "Concurrent row replacement; retry transaction"))
}

// The scan supplies a query-local physical coordinate under its ordinary read
// lease. Do not retain a mapper, record-ref or SQL key beyond this call. Wait
// only after dropping every physical mutex. A committed replacement invalidates
// the mapper values, so never follow a key to another version after waiting.
func (tx *TxContext) lockRow(row recMapTarget, nowait bool) {
	if tx == nil {
		panic("row_lock requires an active transaction")
	}
	// Freeze the actual state and request while the reusable connection slot
	// is bound. Never follow a waiter into a later BEGIN on the same connection.
	tx.bindingMu.Lock()
	owner := tx.transactionState
	unsupported := tx.bindingAttempt != nil || owner == nil || (owner.autoCommit && !tx.queryActive.Load()) || tx.postAbort != nil
	ss, seq := tx.QuerySessionState()
	ctx := scanQueryContext(tx, context.Background())
	tx.bindingMu.Unlock()
	if unsupported {
		panic("row_lock requires an active transaction")
	}
	s := row.shard
	if s == nil || s.t == nil || s.t.RuntimeOnly || s.t.mutationReadOnly || s.t.isEphemeralQueryTable() || s.t.callerRelationScope() != nil || nativeCatalogRelation(s.t) {
		panic("row_lock requires a stored base row")
	}
	if owner.coordinator != nil || sharedClusterSource(s.t) || activeReplication(s.t.schema) != nil {
		panic("row_lock requires local transaction and shard ownership")
	}
	// A temporary view of the same state cannot rebind the original executor.
	bound := &TxContext{transactionState: owner}
	var deadline time.Time
	var retry *time.Timer
	for {
		if ss != nil && seq != 0 && ss.IsKilledSeq(seq) {
			panic(context.Canceled)
		}
		if err := ctx.Err(); err != nil {
			panic(err)
		}
		if owner.visibilityClosed.Load() {
			panic("row_lock lost its original transaction")
		}
		switch bound.tryLockRow(row) {
		case rowLockGranted:
			return
		case rowLockOccupied:
			if nowait {
				rowLockConflict()
			}
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(5 * time.Second)
			if ss != nil {
				ss.BeginLockWait()
				defer ss.EndLockWait()
			}
			retry = time.NewTimer(time.Millisecond)
			defer retry.Stop()
		}
		if !time.Now().Before(deadline) {
			rowLockConflict()
		}
		select {
		case <-ctx.Done():
			panic(ctx.Err())
		case <-retry.C:
			retry.Reset(time.Millisecond)
		}
	}
}

// NOWAIT rejects a competing row owner. A busy bookkeeping mutex can
// also belong to a sibling worker of the very same scan. Retry acquisition
// without holding either mutex and keep cancellation and the deadline active.
type rowLockResult uint8

const (
	rowLockBusy rowLockResult = iota
	rowLockOccupied
	rowLockGranted
)

// Try-lock in native forward order, including the decision owner's directory.
// There is no waiting edge against commit's UUID ordering. Private builders
// receive the intent through the same snapshot and catch-up as visibility.
func (tx *TxContext) tryLockRow(row recMapTarget) rowLockResult {
	if !tx.mu.TryLock() {
		return rowLockBusy
	}
	defer tx.mu.Unlock()
	if tx.mutationAdmissionClosed || tx.State != TxActive || tx.decisionStarted || tx.visibilityClosed.Load() || tx.rollbackOnly.Load() {
		panic("row_lock requires an active transaction")
	}
	if tx.writeHeld[row.shard] != 0 {
		panic("row_lock cannot run under a borrowed mutation writer")
	}
	var local [2]recMapTarget
	chain := local[:0]
	defer func() {
		for i := len(chain) - 1; i >= 0; i-- {
			chain[i].shard.mu.Unlock()
		}
	}()
	for {
		s, id := row.shard, row.recid
		if !s.mu.TryLock() {
			return rowLockBusy
		}
		chain = append(chain, row)
		if s.t.retired.Load() || uint64(id) >= uint64(s.main_count)+uint64(len(s.deltaRows())) {
			staleLockTarget()
		}
		if s.rowConflict(tx, id, true) || s.forwardInProgress(id) {
			return rowLockOccupied
		}
		if !tx.IsVisible(s, id) {
			staleLockTarget()
		}
		next := s.loadNext()
		if next == nil || !s.nextReady.Load() {
			if generation := s.generation.Load(); generation != nil && generation.retired.Load() {
				staleLockTarget()
			}
			break
		}
		mapped, ok := s.translateNextRecid(id)
		if !ok {
			staleLockTarget()
		}
		row = recMapTarget{next, mapped}
	}
	// The visibility directory already retires with the decision. A pure
	// locking read must not enroll a WAL participant, invalidate caches or
	// change the public row's visibility. Repartition checks these masks too.
	for _, target := range chain {
		tx.reserveRowLocked(target.shard, target.recid)
	}
	return rowLockGranted
}

func (tx *TxContext) reserveRowLocked(s *storageShard, id uint32) {
	p := tx.retainVisibilityProjection(s)
	if p == nil {
		panic("row_lock lost its original transaction")
	}
	if !p.reserved.AtomicGet(uint(id)) {
		setOwnedVisibilityBit(&p.reserved, uint(id), true)
		s.hasRowIntents.Store(true)
		tx.forwardVisibilityLocked(s, id)
	}
}

// A locking read must also respect an earlier ordinary writer. ACID leaves
// its old coordinate public until commit. Cursor stability publishes its new
// coordinate immediately, but retains undo ownership until decision.
func (s *storageShard) rowConflict(tx *TxContext, id uint32, read bool) bool {
	var self *transactionState
	if tx != nil {
		self = tx.transactionState
	}
	conflict := false
	if read {
		s.overlays.Range(func(key, value any) bool {
			if key != self {
				st := value.(*storageShardTransaction)
				conflict = st.DeleteMask.AtomicGet(uint(id)) || st.InsertMask.AtomicGet(uint(id))
			}
			return !conflict
		})
		if conflict {
			return true
		}
	}
	hasReservations := false
	s.visibilityProjections.Range(func(key, value any) bool {
		p := value.(*transactionVisibilityProjection)
		hasReservations = hasReservations || p.reserved.DataPtr() != nil
		if key != self {
			conflict = p.reserved.AtomicGet(uint(id)) || read && (p.hidden.AtomicGet(uint(id)) || p.inserted.AtomicGet(uint(id)))
		}
		return !conflict
	})
	// The shard lock excludes new reservation writers. Restore the fast path
	// lazily after the last holder leaves, without taking any lock on commit.
	if !read && !hasReservations {
		s.hasRowIntents.Store(false)
	}
	return conflict
}

func (s *storageShard) checkRowWriteLocked(tx *TxContext, id uint32) {
	if s.hasRowIntents.Load() && s.rowConflict(tx, id, false) {
		rowLockConflict()
	}
}

// DELETE drops its source writer before mirroring to ready generations.
// Publish this short-lived coordinate before checking those successors. A
// reservation writer in a successor finishes first or forces a retry. Later
// readers see the marker even if another rebuild completes before forwarding.
func (s *storageShard) beginForwardedDeleteLocked(tx *TxContext, id uint32) *recMapTarget {
	s.checkRowWriteLocked(tx, id)
	if !s.nextReady.Load() {
		return nil
	}
	target := &recMapTarget{s, id}
	s.t.forwardingDeletes.Store(target, true)
	done := false
	defer func() {
		if !done {
			s.t.forwardingDeletes.Delete(target)
		}
	}()
	for s.nextReady.Load() {
		next := s.loadNext()
		if next == nil {
			break
		}
		mapped, ok := s.translateNextRecid(id)
		if !ok {
			staleLockTarget()
		}
		// Exclude reservation writers, but not ordinary readers such as cache
		// accounting. Never wait here: commit can lock shards in UUID order.
		if !next.mu.TryRLock() {
			staleLockTarget()
		}
		conflict := next.hasRowIntents.Load() && next.rowConflict(tx, mapped, false)
		next.mu.RUnlock()
		if conflict {
			rowLockConflict()
		}
		s, id = next, mapped
	}
	done = true
	return target
}

func (s *storageShard) forwardInProgress(id uint32) bool {
	found := false
	s.t.forwardingDeletes.Range(func(k, _ any) bool {
		target := *k.(*recMapTarget)
		for target.shard != s && target.shard.nextReady.Load() {
			mapped, ok := target.shard.translateNextRecid(target.recid)
			if !ok {
				break
			}
			next := target.shard.loadNext()
			if next == nil {
				break
			}
			target = recMapTarget{next, mapped}
		}
		found = target.shard == s && target.recid == id
		return !found
	})
	return found
}

// A CS replacement becomes public immediately. Retain the old coordinate as
// well so undo of an UPDATE to a savepoint cannot lose the reservation.
func (s *storageShard) inheritRowReservationLocked(tx *TxContext, id uint32, target *storageShard, newID uint32) {
	if s.hasRowIntents.Load() {
		if p := tx.visibilityProjection(s); p != nil && p.reserved.AtomicGet(uint(id)) {
			tx.reserveRowLocked(target, newID)
		}
	}
}

// Repartition has no identity-preserving successor mapping. Its existing
// publication drain also needs inherited reservations after a prior rebuild.
func (s *storageShard) hasRepartitionOwner() bool {
	if s.activeTransactions.Load() != 0 {
		return true
	}
	if !s.hasRowIntents.Load() {
		return false
	}
	active := false
	s.visibilityProjections.Range(func(key, value any) bool {
		active = value.(*transactionVisibilityProjection).reserved.DataPtr() != nil && !key.(*transactionState).visibilityClosed.Load()
		return !active
	})
	return active
}
