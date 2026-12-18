/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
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
	// The ordinary projection below could silently recompute every result.
	// Prove that the first read can use the persisted values before any
	// projection has a chance to warm them again.
	hits := 0
	for _, shard := range restored.ActiveShards() {
		func() {
			read := shard.GetRead(nil, false)
			defer read.Release()
			if shard.main_count == 0 {
				return
			}
			ids := shard.ensureColumnLoaded("id", false, nil)
			stored := shard.ensureColumnLoaded("doubled", false, nil)
			proxy, ok := stored.(*StorageComputeProxy)
			if !ok {
				t.Fatalf("reopened computation has storage %T", stored)
			}
			for row := uint32(0); row < shard.main_count; row++ {
				id := ids.GetValue(row).Int()
				value, present := proxy.cachedValue(row, nil)
				if !present || !scm.Equal(value, scm.NewInt(2*id)) {
					t.Fatalf("cold reopen of id %d: cached=%t value=%v", id, present, value)
				}
				hits++
			}
		}()
	}
	if hits != len(want) {
		t.Fatalf("reopened %d computed values, want %d", hits, len(want))
	}
	assertStoredComputationProjectedRows(t, restored, want)
}
