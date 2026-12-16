/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestLikeSuffixModeRetainsResidualInsteadOfExactOldIndex(t *testing.T) {
	base := []scm.Scmer{scm.NewSymbol("strlike"), scm.NewSymbol("x"), scm.NewString("foo%"), scm.NewString("utf8mb4_bin")}
	if bounds := extractBoundaries([]string{"name"}, buildProc([]string{"x"}, scm.NewSlice(base))); len(bounds) != 1 {
		t.Fatalf("old exact prefix boundary missing: %d", len(bounds))
	}
	for _, mode := range []bool{false, true} {
		body := append(append([]scm.Scmer(nil), base...), scm.NewString("\\"), scm.NewBool(mode))
		if bounds := extractBoundaries([]string{"name"}, buildProc([]string{"x"}, scm.NewSlice(body))); len(bounds) != 1 || bounds[0].matcher.Kind() != "range" {
			t.Fatalf("mode=%v lost its safe prefix range: %v", mode, bounds)
		}
	}
}

func TestLikeSuffixModeCannotEraseItsResidual(t *testing.T) {
	base := []scm.Scmer{scm.NewSymbol("strlike"), scm.NewSymbol("x"), scm.NewString("foo"), scm.NewString("bin")}
	access := runtimeScanAccess(analyzedBoundaries{{col: "name", matcher: LikeMatcher, lower: scm.NewString("foo"), upper: scm.NewString("foo")}})
	if !singleLikeBoundaryCoversCondition([]string{"name"}, buildProc([]string{"x"}, scm.NewSlice(base)), access, 0) {
		t.Fatal("old exact LIKE no longer covers its own residual")
	}
	for _, mode := range []bool{false, true} {
		body := append(append([]scm.Scmer(nil), base...), scm.NewString("\\"), scm.NewBool(mode))
		if singleLikeBoundaryCoversCondition([]string{"name"}, buildProc([]string{"x"}, scm.NewSlice(body)), access, 0) {
			t.Fatalf("mode=%v allowed old exact index to erase a new predicate", mode)
		}
	}
}
