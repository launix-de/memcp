/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"sort"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestPublicStoredComputationRetainsOriginalCatalogDecision(t *testing.T) {
	target, persistence := createDurabilityTestTable(t, "public_computed_original_owner", 3)
	compute := scm.Eval(scm.Read("stored computed owner test", "(lambda (id) (* id 2))", true), &scm.Globalenv)
	result := nativeCreateColumn(NewTableScmer(target), scm.NewString("doubled"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil), scm.NewSlice([]scm.Scmer{scm.NewString("id")}), compute)
	if !scm.ToBool(result) {
		t.Fatal("public original computed declaration did not complete")
	}
	if target.RuntimeOnly || target.isEphemeralQueryTable() {
		t.Fatal("fixture unexpectedly uses internal runtime table ownership")
	}
	var derived *column
	for _, c := range target.Columns {
		if c.Name == "doubled" {
			derived = c
		}
	}
	if derived == nil || derived.IsTemp || derived.RuntimeOnly || derived.Computor.IsNil() {
		t.Fatal("actual persisted computed declaration is missing or classified as a cache")
	}
	want := [][]scm.Scmer{
		{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(2)},
		{scm.NewInt(2), scm.NewString("row-00000002"), scm.NewInt(4)},
		{scm.NewInt(3), scm.NewString("row-00000003"), scm.NewInt(6)},
	}
	assertStoredComputationProjectedRows(t, target, want)
	// Produce real COMPUTOR bytes through the existing native checkpoint,
	// after the first oracle has independently proved declaration completion.
	if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
		t.Fatalf("native computed wire producer did not complete: %v", result.err)
	}
	assertStoredComputationProjectedRows(t, target, want)
	target.schema.save(nil, nil)
	restored := reloadTableFromPersistence(t, target.schema.Name, persistence)
	assertStoredComputationProjectedRows(t, restored, want)
}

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
