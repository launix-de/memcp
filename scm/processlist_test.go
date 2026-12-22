/*
Copyright (C) 2024-2026  Carl-Philip Hänsch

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

package scm

import (
	"strings"
	"testing"
	"time"
)

func TestSessionStateTouchUpdatesLastUsed(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	defer UnregisterSession(ss.ID)

	before := ss.LastUsedNano()
	time.Sleep(time.Millisecond)
	ss.Touch()
	after := ss.LastUsedNano()
	if after <= before {
		t.Fatalf("expected LastUsedNano to advance, before=%d after=%d", before, after)
	}
}

func TestProcessListLockStateTracksActiveWaits(t *testing.T) {
	ss := &SessionState{}
	ss.SetState("executing")
	if got := ss.processListState(); got != "executing" {
		t.Fatalf("idle lock counter changed process state: got %q", got)
	}

	ss.BeginLockWait()
	if got := ss.processListState(); got != "Waiting for table lock" {
		t.Fatalf("active lock wait not reported: got %q", got)
	}
	ss.EndLockWait()
	if got := ss.processListState(); got != "executing" {
		t.Fatalf("completed lock wait remained visible: got %q", got)
	}
}

func TestEvictHTTPSessionReleasesLocksAndKillsQuery(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	key := "sid"
	httpStates.Store(key, ss)

	var unlocked int
	var cancelled bool
	ss.AddLock(func() { unlocked++ })
	seq := ss.BeginQuery("Query", "SELECT 1")
	ss.SetCancel(seq, func() { cancelled = true })

	var evictions HTTPSessionEvictions
	if !evictions.Evict(key, ss) {
		t.Fatalf("expected eviction to succeed")
	}
	evictions.Close()
	if unlocked != 1 {
		t.Fatalf("expected one lock release, got %d", unlocked)
	}
	if !cancelled {
		t.Fatalf("expected active query to be cancelled")
	}
	if _, ok := processList.Load(ss.ID); ok {
		t.Fatalf("expected evicted session to be removed from process list")
	}
}

func TestSessionStateReportsHeldLocks(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	defer UnregisterSession(ss.ID)
	if ss.HasLocks() {
		t.Fatal("new session unexpectedly reports a table lock")
	}
	ss.AddLock(func() {})
	if !ss.HasLocks() {
		t.Fatal("registered table lock is not visible to physical planning")
	}
	ss.ReleaseAllLocks()
	if ss.HasLocks() {
		t.Fatal("released table lock remained visible")
	}
}

func TestKillQueryMarksOnlyCurrentGeneration(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	defer UnregisterSession(ss.ID)

	seq1 := ss.BeginQuery("Query", "SELECT 1")
	seq2 := ss.BeginQuery("Query", "SELECT 2")
	if !ss.KillQuery(seq1) {
		t.Fatalf("expected first query generation to be killable")
	}
	if !ss.IsKilledSeq(seq1) {
		t.Fatalf("expected seq1 to be marked killed")
	}
	if ss.IsKilledSeq(seq2) {
		t.Fatalf("expected seq2 to remain alive")
	}
	ss.EndQuery(seq1, "Sleep", "")
	ss.EndQuery(seq2, "Sleep", "")
}

func TestKillSessionLogsKilledQuery(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	defer UnregisterSession(ss.ID)

	seq := ss.BeginQuery("Query", "SELECT 42")
	defer ss.EndQuery(seq, "Sleep", "")

	var msgs []string
	oldTracePrint := TracePrintFunc
	TracePrintFunc = func(msg string) {
		msgs = append(msgs, msg)
	}
	defer func() {
		TracePrintFunc = oldTracePrint
	}()

	ss.SetCancel(seq, func() {})
	if !KillSession(ss.ID) {
		t.Fatalf("expected session kill to succeed")
	}
	if len(msgs) != 1 {
		t.Fatalf("expected one kill log message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0], "kill session") || !strings.Contains(msgs[0], "SELECT 42") {
		t.Fatalf("unexpected kill log: %q", msgs[0])
	}
}

func TestSetQueryInfoRejectsStaleGeneration(t *testing.T) {
	ss := RegisterSession("u", "h", "db")
	defer UnregisterSession(ss.ID)

	stale := ss.BeginQuery("Query", "POST /sql/db")
	current := ss.BeginQuery("Query", "SELECT 2")
	defer ss.EndQuery(stale, "Sleep", "")
	defer ss.EndQuery(current, "Sleep", "")

	if ss.SetQueryInfo(stale, "SELECT 1") {
		t.Fatal("expected stale generation update to be rejected")
	}
	if info := strPtr(&ss.Info); info != "SELECT 2" {
		t.Fatalf("expected current query info to remain unchanged, got %q", info)
	}
	if !ss.SetQueryInfo(current, "SELECT 2 FROM dual") {
		t.Fatal("expected current generation update to succeed")
	}
	if info := strPtr(&ss.Info); info != "SELECT 2 FROM dual" {
		t.Fatalf("expected updated query info, got %q", info)
	}
}

func TestHTTPSessionEvictionCanCallBackIntoCacheOwner(t *testing.T) {
	key := t.Name()
	old := RegisterSession("u", "host", "db")
	next := RegisterSession("u", "host", "db")
	defer UnregisterSession(next.ID)
	defer httpStates.Delete(key)
	httpStates.Store(key, old)
	// Model a synchronous cache deregistration. The eviction loop cannot
	// service this request until Evict returns.
	remove := make(chan struct{})
	old.AddLock(func() { remove <- struct{}{} })
	var evictions HTTPSessionEvictions
	returned := make(chan bool, 1)
	go func() { returned <- evictions.Evict(key, old) }()
	select {
	case ok := <-returned:
		if !ok {
			t.Fatal("did not evict the registered session")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("eviction loop did not return")
	}
	if _, loaded := httpStates.LoadOrStore(key, next); loaded {
		t.Fatal("old session still reachable after eviction")
	}
	if evictions.Evict(key, old) {
		t.Fatal("stale registration evicted the replacement")
	}
	select {
	case <-remove:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not deregister its resource")
	}
	evictions.Close()
	if _, ok := processList.Load(old.ID); ok {
		t.Fatal("shutdown returned before cleanup completed")
	}
	if evictions.Evict(key, next) {
		t.Fatal("shutdown still admits evictions")
	}
	if current, _ := httpStates.Load(key); current != next {
		t.Fatal("replacement session lost")
	}
}
