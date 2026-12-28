/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestDeclaredIndexMaintenanceGenerations(t *testing.T) {
	const rows = 32
	tbl, _ := createDurabilityTestTable(t, "tmaintainindexes", rows)
	ddl := NewTxContext(TxACID)
	defer func() {
		if ddl.State == TxActive {
			ddl.Rollback()
		}
	}()
	for _, d := range []logicalIndexDeclaration{
		{Name: "ix_up", Columns: []string{"id"}},
		{Name: "ix_down", Columns: []string{"id"}, Descending: []bool{true}, Included: []string{"payload"}},
	} {
		if !mutateLogicalIndex(tbl, d, "add", ddl) {
			t.Fatalf("could not create %s", d.Name)
		}
	}
	if err := ddl.Commit(); err != nil {
		t.Fatal(err)
	}
	if result := RebuildTable(tbl, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("prepare main rows: %+v", result)
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(50), scm.NewString("delta")}}, nil, scm.NewNil(), false, nil)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	if got := tbl.maintainIndexes(tx, nil, true); got != 2 {
		t.Fatalf("selected %d declarations", got)
	}
	shard := tbl.ActiveShards()[0]
	// Identify both physical keys by their actual order, independently of
	// directory position. The included column must not become a sort key.
	current := func(idx *StorageIndex) *storageIndexState {
		t.Helper()
		idx.mu.Lock()
		defer idx.mu.Unlock()
		state := idx.baseState
		if state == nil || !state.active || state.mainIndexes.count != rows || len(state.mainIndexes.chunk) == 0 || state.deltaBtree.Len() != 1 {
			t.Fatalf("incomplete generation for %v", idx.Cols)
		}
		return state
	}
	var up, down *StorageIndex
	for _, idx := range shard.indexDirectorySnapshot() {
		if len(idx.Cols) != 1 || idx.Cols[0] != "id" {
			continue
		}
		state := current(idx)
		var ids [rows]uint32
		state.mainIndexes.GetValuesUInt32Range(0, rows, ids[:], 1)
		descending := idx.lessAt(0, scm.NewInt(2), scm.NewInt(1))
		for i, id := range ids {
			expected := i
			if descending {
				expected = rows - 1 - i
			}
			if int(id) != expected {
				t.Fatalf("descending=%v position=%d recid=%d", descending, i, id)
			}
		}
		if descending {
			down = idx
		} else {
			up = idx
		}
	}
	if up == nil || down == nil {
		t.Fatal("opposite declared orders did not produce both indexes")
	}
	untouched, first := current(up), current(down)
	name := "IX_DOWN"
	if got := tbl.maintainIndexes(tx, &name, false); got != 1 {
		t.Fatalf("reorganize selected %d", got)
	}
	second := current(down)
	if first == second || second.deltaBtree == first.deltaBtree || &first.mainIndexes.chunk[0] != &second.mainIndexes.chunk[0] || current(up) != untouched {
		t.Fatal("reorganization must replace only the requested delta tree and share the main permutation")
	}
	if got := tbl.maintainIndexes(tx, &name, true); got != 1 {
		t.Fatalf("rebuild selected %d", got)
	}
	third := current(down)
	if third.deltaBtree == second.deltaBtree || &third.mainIndexes.chunk[0] == &second.mainIndexes.chunk[0] || current(up) != untouched {
		t.Fatal("rebuild must replace both parts of only the named key")
	}
	missing := "not_declared"
	requirePanic(t, func() { tbl.maintainIndexes(tx, &missing, true) })
	if current(up) != untouched || current(down) != third {
		t.Fatal("failed selection replaced an index")
	}
	if got := tbl.maintainIndexes(tx, nil, false); got != 2 || current(up) == untouched || current(down) == third {
		t.Fatal("ALL did not visit both indexes")
	}
}
