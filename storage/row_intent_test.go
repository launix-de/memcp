/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "time"
import "context"
import "strings"
import "testing"
import "github.com/launix-de/memcp/scm"

func expectRowLockError(t *testing.T, message string, operation func()) {
	t.Helper()
	defer func() {
		failure := recover()
		if failure == nil || !strings.Contains(fmt.Sprint(failure), message) {
			t.Fatalf("expected %q, got %v", message, failure)
		}
	}()
	operation()
}

func lockTestRow(tx *TxContext, s *storageShard, id uint32) {
	read := s.GetRead(tx, false)
	defer read.Release()
	tx.lockRow(recordRefFromScmer(newRecordRef(s, id)), true)
}

func rowIntentUpdate(s *storageShard, tx *TxContext, id uint32, value string) {
	s.UpdateFunction(id, false, false, tx, nil)(scm.NewSlice([]scm.Scmer{scm.NewString("payload"), scm.NewString(value)}))
}

func TestRowIntentTransactionBoundary(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentboundary", 2)
	s := table.ActiveShards()[0]
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, commit := range []bool{false, true} {
			a, b := NewTxContext(mode), NewTxContext(mode)
			lockTestRow(a, s, 0)
			lockTestRow(a.newInvocation(), s, 0)
			lockTestRow(b, s, 1)
			if !b.IsVisible(s, 0) {
				t.Fatal("ordinary reader lost a locked row")
			}
			expectRowLockError(t, "Lock wait timeout", func() { lockTestRow(b, s, 0) })
			expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(s, b, 0, "blocked") })
			expectRowLockError(t, "Lock wait timeout", func() { s.UpdateFunction(0, false, false, b, nil)() })
			expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(s, nil, 0, "blocked") })
			expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(s, b, 0, "row-00000001") })
			if commit {
				if err := a.Commit(); err != nil {
					t.Fatal(err)
				}
			} else {
				a.Rollback()
			}
			lockTestRow(b, s, 0)
			b.Rollback()
			if got := table.Count(); got != 2 {
				t.Fatalf("remaining row count %v", got)
			}
		}
	}
}

func TestRowIntentOwnerUpdateAndExistingWriter(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, lockFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode%d/locked%v", mode, lockFirst), func(t *testing.T) {
				table, _ := createDurabilityTestTable(t, "intentupdate", 2)
				s := table.ActiveShards()[0]
				a, b := NewTxContext(mode), NewTxContext(TxACID)
				if lockFirst {
					lockTestRow(a, s, 0)
				}
				rowIntentUpdate(s, a, 0, "replacement")
				if !a.IsVisible(s, 2) || a.IsVisible(s, 0) {
					t.Fatal("owner did not replace the original row")
				}
				conflictID := uint32(0)
				if mode == TxCursorStability {
					conflictID = 2
				}
				expectRowLockError(t, "Lock wait timeout", func() { lockTestRow(b, s, conflictID) })
				if lockFirst {
					expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(s, b, conflictID, "other") })
				}
				lockTestRow(a, s, 2)
				a.Rollback()
				lockTestRow(b, s, 0)
				if b.IsVisible(s, 2) {
					t.Fatal("rollback retained a replacement")
				}
				b.Rollback()
			})
		}
	}
}

func TestRowIntentRebuildAndOldCallbacks(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentrebuild", 3)
	old := table.ActiveShards()[0]
	old.UpdateFunction(0, false, false, nil, nil)()
	a, b := NewTxContext(TxACID), NewTxContext(TxCursorStability)
	lockTestRow(a, old, 1)
	next := old.rebuild(true)
	first, ok := old.translateNextRecid(1)
	if !ok || first == 1 {
		t.Fatal("expected a translated first survivor")
	}
	second, ok := old.translateNextRecid(2)
	if !ok {
		t.Fatal("missing second survivor")
	}
	expectRowLockError(t, "Lock wait timeout", func() { lockTestRow(b, next, first) })
	expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(next, b, first, "blocked") })
	lockTestRow(b, next, second)
	expectRowLockError(t, "Lock wait timeout", func() { old.UpdateFunction(2, false, false, a, nil)() })
	expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(old, a, 2, "blocked") })
	if !a.IsVisible(old, 2) || !a.IsVisible(next, second) {
		t.Fatal("failed write changed a generation")
	}
	a.Rollback()
	lockTestRow(b, next, first)
	b.Rollback()
}

type rowWaitContext struct {
	context.Context
	waiting chan struct{}
}

func (c rowWaitContext) Done() <-chan struct{} {
	select {
	case c.waiting <- struct{}{}:
	default:
	}
	return c.Context.Done()
}

func TestRowIntentWaitCancellationAndStaleVersion(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentwait", 2)
	s := table.ActiveShards()[0]
	a, b := NewTxContext(TxACID), NewTxContext(TxACID)
	lockTestRow(a, s, 0)
	ctx, cancel := context.WithCancel(context.Background())
	waiter := b.newInvocation()
	waiting := make(chan struct{}, 1)
	waiter.invocationContext = rowWaitContext{ctx, waiting}
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		waiter.lockRow(recMapTarget{s, 0}, false)
	}()
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("did not enter the lock wait")
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("wait returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled wait did not return")
	}
	rowIntentUpdate(s, a, 0, "committed")
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	expectRowLockError(t, "Concurrent row replacement", func() { lockTestRow(b, s, 0) })
	lockTestRow(b, s, 2)
	b.Rollback()
}

func TestRowIntentMapCallbackAndWaitingReader(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentmap", 2)
	s := table.ActiveShards()[0]
	a, b := NewTxContext(TxACID), NewTxContext(TxCursorStability)
	lock := scm.Globalenv.Vars[scm.Symbol("row_lock")]
	matched := table.scan(a, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewBool(values[0].Int() == 1) }), []string{"$record_ref", "id"},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			scm.Apply(lock, scm.NewAny(a), values[1], scm.NewBool(false))
			return scm.NewInt(values[0].Int() + values[2].Int())
		}), scm.NewInt(0),
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(values[0].Int() + values[1].Int()) }), false)
	if matched.Int() != 1 {
		t.Fatalf("locked IDs sum = %v", matched)
	}
	lockTestRow(b, s, 1)
	waiting := make(chan struct{}, 1)
	b.invocationContext = rowWaitContext{context.Background(), waiting}
	done := make(chan any, 1)
	go func() { defer func() { done <- recover() }(); b.lockRow(recMapTarget{s, 0}, false) }()
	select {
	case <-waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("reader failed to wait")
	}
	if err := a.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatalf("after commit: %v", failure)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader did not resume after commit")
	}
	expectRowLockError(t, "Lock wait timeout", func() { rowIntentUpdate(s, nil, 0, "blocked") })
	b.Rollback()
}

func TestRowIntentNoWaitSeparatesBookkeepingFromOwnership(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentparallel", 2)
	s := table.ActiveShards()[0]
	a, b := NewTxContext(TxACID), NewTxContext(TxACID)
	defer a.Rollback()
	defer b.Rollback()
	read := s.GetRead(a, false)
	defer read.Release()
	row := recMapTarget{s, 0}
	// A sibling holding the transaction directory has no claim on the row.
	a.mu.Lock()
	result := a.tryLockRow(row)
	a.mu.Unlock()
	if result != rowLockBusy {
		t.Fatalf("directory contention reported as %v", result)
	}
	s.mu.Lock()
	result = a.tryLockRow(row)
	s.mu.Unlock()
	if result != rowLockBusy {
		t.Fatalf("shard contention reported as %v", result)
	}
	sibling := &storageShard{}
	a.EnterShardWrite(sibling)
	func() {
		defer a.ExitShardWrite(sibling)
		a.lockRow(row, true)
	}()
	if result := b.tryLockRow(row); result != rowLockOccupied {
		t.Fatalf("competing row owner reported as %v", result)
	}
	expectRowLockError(t, "Lock wait timeout", func() { b.lockRow(row, true) })
	a.EnterShardWrite(s)
	defer a.ExitShardWrite(s)
	expectRowLockError(t, "borrowed mutation writer", func() { a.lockRow(row, true) })
}

func TestForwardedDeleteAllowsSuccessorReaders(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "intentforwardread", 2)
	source := table.ActiveShards()[0]
	next := source.rebuild(true)
	mapped, ok := source.translateNextRecid(1)
	if !ok {
		t.Fatal("missing mapping for surviving row")
	}
	writer, holder := NewTxContext(TxCursorStability), NewTxContext(TxACID)
	defer writer.Rollback()
	defer holder.Rollback()
	probe := func() {
		source.mu.Lock()
		defer source.mu.Unlock()
		next.mu.RLock()
		defer next.mu.RUnlock()
		marker := source.beginForwardedDeleteLocked(writer, 1)
		if marker == nil {
			t.Fatal("forwarding marker missing")
		}
		table.forwardingDeletes.Delete(marker)
	}
	probe()
	lockTestRow(holder, next, mapped)
	expectRowLockError(t, "Lock wait timeout", probe)
	if next.forwardInProgress(mapped) {
		t.Fatal("rejected delete retained its forwarding marker")
	}
}
