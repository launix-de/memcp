/*
	Copyright (C) 2026 MemCP Contributors

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"fmt"
	"github.com/launix-de/memcp/scm"
	"testing"
)

func sourceBoundaryArguments(width int, columns scm.Scmer) []scm.Scmer {
	args := []scm.Scmer{scm.NewString("range"), scm.NewString(".source-map"), scm.NewInt(-2), scm.NewInt(-3),
		scm.NewBool(false), scm.NewBool(true), scm.NewString("utf8mb4_general_ci"), scm.NewBool(true), scm.NewInt(2), columns}
	if width == 13 {
		args = append(args, scm.NewNil(), scm.NewString(""), scm.NewBool(true))
	}
	return args
}

func TestNativeScanBoundaryConsumesOnlyListSourceMetadata(t *testing.T) {
	Init(scm.Globalenv)
	constructor := scm.Eval(scm.NewSymbol("scan_boundary"), &scm.Globalenv)
	direct := scm.NewSlice([]scm.Scmer{scm.NewString("visible_name"), scm.NewString("schema_name")})
	located := scm.Read(t.Name(), `("visible_name" "schema_name")`, true)
	if !located.IsSourceInfo() || !located.WithoutSourceInfo().IsSlice() {
		t.Fatal("fixture did not retain actual parser list metadata")
	}
	annotate := scm.Eval(scm.NewSymbol("source"), &scm.Globalenv)
	nested := scm.Apply(annotate, scm.NewString(t.Name()), scm.NewInt(1), scm.NewInt(1), located)
	if !nested.IsSourceInfo() || !nested.WithoutSourceInfo().IsSlice() {
		t.Fatal("native source constructor did not preserve nested list metadata")
	}
	for _, width := range []int{10, 13} {
		for _, columns := range []scm.Scmer{direct, located, nested} {
			got := ScanBoundaryFromScmer(scm.Apply(constructor, sourceBoundaryArguments(width, columns)...))
			names := got.MapColumns()
			if got.ColumnName() != ".source-map" || got.Analyzer() != RangeMatcher || got.LowerSlot() != -2 || got.UpperSlot() != -3 ||
				got.LowerInclusive() || !got.UpperInclusive() || got.Collation() != "utf8mb4_general_ci" || !got.NullSafe() ||
				got.MapperSlot() != 2 || len(names) != 2 || names[0] != "visible_name" || names[1] != "schema_name" ||
				got.Order() != nil || got.OrderMetadata() != "" || got.Mandatory() != (width == 13) {
				t.Fatal("native list admission changed complete access contract")
			}
		}
	}
}

func TestNativeScanBoundarySourceMetadataDoesNotAdmitNonLists(t *testing.T) {
	Init(scm.Globalenv)
	constructor := scm.Eval(scm.NewSymbol("scan_boundary"), &scm.Globalenv)
	annotate := scm.Eval(scm.NewSymbol("source"), &scm.Globalenv)
	located := scm.Apply(annotate, scm.NewString(t.Name()), scm.NewInt(1), scm.NewInt(1), scm.NewInt(7))
	nested := scm.Apply(annotate, scm.NewString(t.Name()), scm.NewInt(1), scm.NewInt(1), located)
	if !located.IsSourceInfo() || located.WithoutSourceInfo().IsSlice() {
		t.Fatal("fixture did not retain actual parser non-list metadata")
	}
	for _, width := range []int{10, 13} {
		for i, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(7), scm.NewBool(false), scm.NewString("not a list"), located, nested} {
			t.Run(fmt.Sprintf("%d/%d", width, i), func(t *testing.T) {
				failure := schemaSourceCaught(func() { scm.Apply(constructor, sourceBoundaryArguments(width, value)...) })
				if failure != "not slice" {
					t.Fatal("non-list escaped the unchanged strict constructor refusal")
				}
			})
		}
	}
}

func TestNativeScanBoundaryLiteralConstructorsKeepSourceModeContract(t *testing.T) {
	Init(scm.Globalenv)
	for _, sourceMode := range []bool{false, true} {
		for _, width := range []int{8, 10, 13} {
			t.Run(fmt.Sprintf("%t/%d", sourceMode, width), func(t *testing.T) {
				source := `(scan_boundary "range" ".source-map" -2 -3 false true "utf8mb4_general_ci" true`
				if width >= 10 {
					source += ` 2 (quote ("visible_name" "schema_name"))`
				}
				if width == 13 {
					source += ` nil "" true`
				}
				source += `)`
				got := ScanBoundaryFromScmer(scm.Eval(scm.Optimize(scm.Read(t.Name(), source, sourceMode), &scm.Globalenv, nil), &scm.Globalenv))
				if got.ColumnName() != ".source-map" || got.Analyzer() != RangeMatcher || got.LowerSlot() != -2 || got.UpperSlot() != -3 ||
					got.LowerInclusive() || !got.UpperInclusive() || got.Collation() != "utf8mb4_general_ci" || !got.NullSafe() ||
					got.Order() != nil || got.OrderMetadata() != "" || got.Mandatory() != (width == 13) {
					t.Fatal("source mode changed full native boundary contract")
				}
				names := got.MapColumns()
				if width == 8 {
					if got.MapperSlot() != -1 || len(names) != 0 {
						t.Fatal("legacy eight-field defaults changed")
					}
				} else if got.MapperSlot() != 2 || len(names) != 2 || names[0] != "visible_name" || names[1] != "schema_name" {
					t.Fatal("source mode lost mapped boundary input")
				}
			})
		}
	}
}
