/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"sort"
	"sync/atomic"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// catalogShardRecords is a raw catalog/stored-row owner: its delta branch
// intentionally reads stored row slots, not StorageComputeProxy values. Use
// the ordinary native projection consumer for computed main AND delta rows.
func assertStoredComputationProjectedRows(t *testing.T, target *table, want [][]scm.Scmer) {
	t.Helper()
	collect := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		rows := append([]scm.Scmer(nil), a[0].Slice()...)
		row := scm.NewSlice(append([]scm.Scmer(nil), a[1:]...))
		return scm.NewSlice(append(rows, row))
	})
	merge := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		rows := append([]scm.Scmer(nil), a[0].Slice()...)
		return scm.NewSlice(append(rows, a[1].Slice()...))
	})
	result := target.scan(nil, scm.NewSlice(nil), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
		[]string{"id", "payload", "doubled"}, collect, scm.NewSlice(nil), merge, false)
	rows := result.Slice()
	sort.Slice(rows, func(i, j int) bool { return rows[i].Slice()[0].Int() < rows[j].Slice()[0].Int() })
	if len(rows) != len(want) {
		t.Fatalf("full computed projection has %d rows, want %d", len(rows), len(want))
	}
	for i, expected := range want {
		if !scm.Equal(rows[i], scm.NewSlice(expected)) {
			t.Fatalf("full computed projection row%d = %v, want %v", i, rows[i], expected)
		}
	}
}

// A post-startup query timer would miss eager recomputation during recovery.
// Count calls through a named, serializable function so the reopened recipe
// is observable even before the first SELECT. Keep the arithmetic unchanged.
func TestStoredComputationReopenDoesNotRecompute(t *testing.T) {
	target, persistence := createDurabilityTestTable(t, "stored_computation_reopen", 3)
	var calls atomic.Int64
	scm.Declare(&scm.Globalenv, &scm.Declaration{
		Name: "test_record_reopen_input",
		Fn: func(args ...scm.Scmer) scm.Scmer {
			calls.Add(1)
			return args[0]
		},
		Type: &scm.TypeDescriptor{Kind: "func", Params: []*scm.TypeDescriptor{{Kind: "any"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})
	compute := scm.Eval(scm.Read("reopen counter", "(lambda (id) (* (test_record_reopen_input id) 2))", true), &scm.Globalenv)
	if !scm.ToBool(nativeCreateColumn(NewTableScmer(target), scm.NewString("doubled"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil), scm.NewSlice([]scm.Scmer{scm.NewString("id")}), compute)) {
		t.Fatal("declaring stored computation failed")
	}
	want := [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(2)},
		{scm.NewInt(2), scm.NewString("row-00000002"), scm.NewInt(4)},
		{scm.NewInt(3), scm.NewString("row-00000003"), scm.NewInt(6)},
	}
	assertStoredComputationProjectedRows(t, target, want)
	if calls.Load() < int64(len(want)) {
		t.Fatal("counter did not observe initial computation")
	}
	if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("checkpoint failed: %v", result.err)
	}
	target.schema.save(nil, nil)
	calls.Store(0)
	restored := reloadTableFromPersistence(t, target.schema.Name, persistence)
	if n := calls.Load(); n != 0 {
		t.Fatalf("reopening recomputed %d values", n)
	}
	assertStoredComputationProjectedRows(t, restored, want)
	if n := calls.Load(); n != 0 {
		t.Fatalf("first projection recomputed %d values", n)
	}
}
