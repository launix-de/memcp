/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestAdditiveMaintenanceRequiresCompleteEqualityPredicate(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		want        bool
	}{
		{"plain equality", "", true},
		{"range residual", `(and BASE (<= src.val (outer 1 bound)))`, false},
		{"OR residual", `(or BASE (nil? src.val))`, false},
		{"NULL residual", `(and BASE (nil? src.val))`, false},
		{"constant equality", `(and BASE (equal? src.val 7))`, false},
		{"SQL nullable equality", `(equal?? src.ref_id (outer 1 ref_id))`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := nestedScanAst("keys", "items", "ref_id")
			if tc.extra != "" {
				filter := scan.Slice()[6].Slice()
				base := filter[2]
				expr := scm.Read(t.Name(), tc.extra, true)
				var replace func(scm.Scmer) scm.Scmer
				replace = func(v scm.Scmer) scm.Scmer {
					v = stripSourceInfo(v)
					if v.IsSymbol() && v.String() == "BASE" {
						return base
					}
					if v.IsSlice() {
						items := make([]scm.Scmer, len(v.Slice()))
						for i, child := range v.Slice() {
							items[i] = replace(child)
						}
						return scm.NewSlice(items)
					}
					return v
				}
				filter[2] = replace(expr)
				filter[1] = scm.NewSlice([]scm.Scmer{scm.NewSymbol("src.ref_id"), scm.NewSymbol("src.val")})
				scan.Slice()[5] = listAst(scm.NewString("ref_id"), scm.NewString("val"))
			}
			refs := extractScanJoinInfo(lambdaAst([]string{"ref_id", "bound"}, scan))
			if len(refs) != 1 || refs[0].completeEqualityJoins != tc.want {
				t.Fatalf("complete equality maintenance = %#v, want %v", refs, tc.want)
			}
			if !isAdditiveAggregate(scan.Slice()) {
				t.Fatal("fixture lost its additive reducer; predicate admission was not exercised")
			}
		})
	}
}

func TestCompiledAdditiveMaintenanceRejectsNonEqualityDimensions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		filter string
		want   bool
	}{
		{"equality", `(equal? src.ref_id (outer 1 ref_id))`, true},
		{"range", `(and (equal? src.ref_id (outer 1 ref_id)) (<= src.val (outer 1 bound)))`, false},
		{"NULL equality", `(equal?? src.ref_id (outer 1 ref_id))`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := nestedScanAst("keys", "items", "ref_id")
			cols := listAst(scm.NewString("ref_id"), scm.NewString("val"))
			filter := lambdaAst([]string{"src.ref_id", "src.val"}, scm.Read(t.Name(), tc.filter, true))
			schema, values := compiledScanAccessExpressions(cols, filter)
			scan.Slice()[3], scan.Slice()[4] = schema, values
			scan.Slice()[5] = listAst()
			scan.Slice()[6] = lambdaAst(nil, scm.NewBool(true))
			refs := extractScanJoinInfo(lambdaAst([]string{"ref_id", "bound"}, scan))
			if len(refs) != 1 || refs[0].completeEqualityJoins != tc.want {
				t.Fatalf("compiled equality maintenance = %#v, want %v", refs, tc.want)
			}
		})
	}
}

func TestIncrementFlushPublishesAfterAllSiblingValues(t *testing.T) {
	left, _ := newAdaptiveLookupProxyForTest(1)
	right, _ := newAdaptiveLookupProxyForTest(1)
	right.shard = left.shard
	right.colName = "other"
	left.shard.columns["other"] = right
	dependent, _ := newAdaptiveLookupProxyForTest(1)
	calls := 0
	left.shard.t.Triggers = []TriggerDescription{{
		Name: "increment-dependent", Timing: AfterInvalidate, IsSystem: true,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			calls++
			if left.GetValue(0).Int() != 2 || right.GetValue(0).Int() != 3 {
				t.Fatal("dependent callback observed a partially updated sibling batch")
			}
			dependent.InvalidateAll()
			return scm.NewBool(true)
		}),
	}}
	mr := &ShardMapReducer{incrementBatch: map[*StorageComputeProxy]map[uint32]scm.Scmer{
		left: {0: scm.NewInt(2)}, right: {0: scm.NewInt(3)},
	}}
	mr.FlushSideEffects()
	if calls != 2 || dependent.compressed || dependent.validMask.Get(0) {
		t.Fatalf("increment waves=%d, dependent compressed=%v valid=%v", calls, dependent.compressed, dependent.validMask.Get(0))
	}
	if left.GetValue(0).Int() != 2 || right.GetValue(0).Int() != 3 {
		t.Fatal("propagation invalidated or changed the incremented source values")
	}
	mr.FlushSideEffects()
	if calls != 2 {
		t.Fatal("completed batch was replayed")
	}
}

func TestRepeatedSourceComputorDoesNotBorrowFirstDeltaMapper(t *testing.T) {
	oldBasepath := Basepath
	Basepath = t.TempDir()
	defer func() { Basepath = oldBasepath }()
	Init(scm.Globalenv)
	LoadDatabases()
	defer databases.Remove("tadditivepairing")
	CreateDatabase("tadditivepairing", false)
	base, _ := CreateTable(nil, "tadditivepairing", "base", Safe, false)
	src, _ := CreateTable(nil, "tadditivepairing", "src", Safe, false)
	for _, name := range []string{"ref_id", "other_ref", "cached", "single"} {
		base.CreateColumn(nil, name, "INT", nil, nil)
	}
	for _, name := range []string{"ref_id", "val"} {
		src.CreateColumn(nil, name, "INT", nil, nil)
	}
	a := nestedScanAst("tadditivepairing", "src", "ref_id")
	b := nestedScanAst("tadditivepairing", "src", "other_ref")
	repeated := lambdaAst([]string{"ref_id", "other_ref"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), a, b}))
	base.registerComputeTriggers("cached", repeated)
	for i := 0; i < 2; i++ {
		prefix := fmt.Sprintf(".cache:base:cached|scan%d|src|", i)
		tr, found := findTriggerByPrefixAndTiming(src.Triggers, prefix, AfterUpdate)
		if !found {
			t.Fatalf("missing repeated-source trigger %d", i)
		}
		plan := triggerPlanStringForTest(tr)
		if !strings.Contains(plan, `"$invalidate:cached"`) || strings.Contains(plan, `"$increment:cached"`) {
			t.Fatalf("repeated-source mapper was treated as one proven delta: %s", plan)
		}
	}
	single := nestedScanAst("tadditivepairing", "src", "ref_id")
	single.Slice()[8] = lambdaAst([]string{"acc", "val"}, scm.Read(t.Name(), "(+ acc (if (nil? val) 0 1))", false))
	base.registerComputeTriggers("single", scm.Eval(lambdaAst([]string{"ref_id"}, single), &scm.Globalenv))
	tr, found := findTriggerByPrefixAndTiming(src.Triggers, ".cache:base:single|scan0|src|", AfterUpdate)
	if !found || !strings.Contains(triggerPlanStringForTest(tr), `"$increment:single"`) {
		t.Fatal("complete unique-source equality stopped using additive maintenance")
	}
}

func TestAdditiveMaintenanceOwnsWholeResultAndExactPlus(t *testing.T) {
	scan := nestedScanAst("keys", "items", "ref_id")
	source := tableRef{schema: "keys", table: "items"}
	if (computeSources{}).directComputorScan(lambdaAst([]string{"ref_id"}, scan), source) == nil {
		t.Fatal("direct additive result lost its scan owner")
	}
	for _, body := range []scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("*"), scm.NewInt(2), scan}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("if"), scm.NewBool(true), scan, scm.NewInt(0)}),
	} {
		if (computeSources{}).directComputorScan(lambdaAst([]string{"ref_id"}, body), source) != nil {
			t.Fatal("transformed whole computor borrowed an inner scan delta")
		}
	}
	calls := 0
	pretendPlus := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		calls++
		return scm.NewInt(7)
	})
	if isAdditiveReduce(pretendPlus) || calls != 0 {
		t.Fatal("reducer admission evaluated an opaque callback or guessed its semantics")
	}
	if !isAdditiveReduce(scm.NewSymbol("+")) || !isAdditiveReduce(scm.Globalenv.Vars["+"]) {
		t.Fatal("native symbolic/resolved plus identity was lost")
	}
	scan.Slice()[8] = lambdaAst([]string{"acc", "val"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("*"), scm.NewSymbol("acc"), scm.NewSymbol("val")}))
	if isAdditiveAggregate(scan.Slice()) {
		t.Fatal("multiplicative mapper was admitted by an additive shard combiner")
	}
}

func TestMixedMaintenanceRetainsPhaseOrderAndFinalFreshness(t *testing.T) {
	incremented, _ := newAdaptiveLookupProxyForTest(1)
	invalidated, _ := newAdaptiveLookupProxyForTest(1)
	invalidated.shard = incremented.shard
	invalidated.colName = "other"
	dependent, _ := newAdaptiveLookupProxyForTest(1)
	var observed []int64
	incremented.shard.t.Triggers = []TriggerDescription{{
		Name: "mixed-maintenance-dependent", Timing: AfterInvalidate, IsSystem: true,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			value := incremented.GetValue(0)
			observed = append(observed, value.Int())
			dependent.SetValue(0, value)
			return scm.NewBool(true)
		}),
	}}
	mr := &ShardMapReducer{
		invalidateBatch: map[*StorageComputeProxy]map[uint32]struct{}{invalidated: {0: {}}},
		incrementBatch:  map[*StorageComputeProxy]map[uint32]scm.Scmer{incremented: {0: scm.NewInt(2)}},
	}
	mr.FlushSideEffects()
	// Invalidation notifications retain their original phase before increments.
	// The new later notification must refresh an already materialized dependent.
	if len(observed) != 2 || observed[0] != 0 || observed[1] != 2 || dependent.GetValue(0).Int() != 2 {
		t.Fatalf("maintenance phases=%v final dependent=%v", observed, dependent.GetValue(0))
	}
}

func TestDeltaMaintenanceStoredFieldAuthority(t *testing.T) {
	table := &table{schema: newDatabase(), Name: "source", Columns: []*column{
		{Name: "stored"},
		{Name: "runtime", Computor: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewInt(1) })},
		{Name: "declared", ComputorDefinition: &computedColumnDefinition{}},
	}}
	if table.computeMaintenanceStoredColumns([]string{"stored"}) {
		t.Fatal("unpublished field directory supplied maintenance authority")
	}
	table.publishColumnNamesSnapshot()
	if !table.computeMaintenanceStoredColumns([]string{"stored"}) {
		t.Fatal("published stored field was refused")
	}
	for _, name := range []string{"runtime", "declared", "missing"} {
		if table.computeMaintenanceStoredColumns([]string{name}) {
			t.Fatalf("non-stored/missing field %s supplied OLD/NEW authority", name)
		}
	}
}

func TestDeltaMapperRequiresClosedIntegerIndicator(t *testing.T) {
	for _, tc := range []struct {
		name, expression string
		want             bool
	}{
		{"literal zero", "0", true},
		{"literal one", "1", true},
		{"nonnull counter", "(if (nil? val) 0 1)", true},
		{"nested indicator", "(if (nil? val) 0 (if (> val 0) 1 0))", true},
		{"nullable identity", "val", false},
		{"float constant", "1.0", false},
		{"arithmetic map", "(* val 2)", false},
		{"nullable branch", "(if (nil? val) nil 1)", false},
		{"missing else", "(if (nil? val) 1)", false},
		{"free outer payload", "(outer 1 factor)", false},
		{"free symbolic payload", "factor", false},
		{"session payload", `(session "test:delta")`, false},
		{"accumulator dependency", "acc", false},
		{"nested binder", "((lambda (value) value) val)", false},
		{"quoted parameter", "(quote val)", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := &table{schema: newDatabase(), Name: "items", Columns: []*column{{Name: "val", AllowNull: true}}}
			source.publishColumnNamesSnapshot()
			scan := nestedScanAst("keys", "items", "ref_id")
			delta := scm.Read(t.Name(), tc.expression, false)
			scan.Slice()[8] = lambdaAst([]string{"acc", "val"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), scm.NewSymbol("acc"), delta}))
			computor := scm.Eval(lambdaAst([]string{"ref_id"}, scan), &scm.Globalenv)
			if got := additiveDeltaMapperSupported(scan.Slice(), source, computor); got != tc.want {
				t.Fatalf("closed integer indicator = %v, want %v", got, tc.want)
			}
		})
	}
	calls := 0
	shadow := &scm.Env{Vars: map[scm.Symbol]scm.Scmer{"nil?": scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		calls++
		return scm.NewBool(false)
	})}, Outer: &scm.Globalenv}
	source := &table{schema: newDatabase(), Name: "items", Columns: []*column{{Name: "val", AllowNull: true}}}
	source.publishColumnNamesSnapshot()
	scan := nestedScanAst("keys", "items", "ref_id")
	scan.Slice()[8] = lambdaAst([]string{"acc", "val"}, scm.Read(t.Name(), "(+ acc (if (nil? val) 0 1))", false))
	computor := scm.Eval(lambdaAst([]string{"ref_id"}, scan), shadow)
	if additiveDeltaMapperSupported(scan.Slice(), source, computor) || calls != 0 {
		t.Fatal("captured callback identity was guessed or executed")
	}
	if got := scanMapColumns(scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{scm.NewString("physical.val")})})); len(got) != 1 || got[0] != "physical.val" {
		t.Fatal("quoted physical map field was replaced by alias guessing")
	}
}
