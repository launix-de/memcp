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
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload", "doubled"}, want)
	target.schema.save(nil, nil)
	restored := reloadTableFromPersistence(t, target.schema.Name, persistence)
	assertSchemaCompositionRows(t, restored, nil, []string{"id", "payload", "doubled"}, want)
}
