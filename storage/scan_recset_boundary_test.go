/*
Copyright (C) 2026  Carl-Philip Hänsch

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
package storage

import (
	"fmt"
	"sort"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func setupAdaptiveRecSetOrderTable(t *testing.T, database string, rows int) *table {
	t.Helper()
	tbl := setupScanParallelTestTable(t, database)
	tbl.CreateColumn(nil, "rank", "INT", nil, nil)
	values := make([][]scm.Scmer, rows)
	for i := range values {
		// RecID zero occurs in the middle of the rank index. A sequential
		// membership scan therefore has to pass half the table before its first
		// hit, while a RecSet-dominant traversal touches only the chosen IDs.
		values[i] = []scm.Scmer{
			scm.NewInt(int64(i)),
			scm.NewInt(int64((i + rows/2) % rows)),
		}
	}
	tbl.Insert([]string{"id", "rank"}, values, nil, scm.NewNil(), false, nil)
	RebuildTable(tbl, true, false, nil)
	return tbl
}

func recSetForIDs(tbl *table, ids map[int64]bool) *recSet {
	return tbl.scanRecSet(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(ids[values[0].Int()])
	}))
}

func scanOrderedRecSetIDs(tbl *table, source *recSet, limit int) []int64 {
	_, order := integerOrder(false)
	return scanOrderedRecSetIDsWithOrder(tbl, source, limit, order)
}

func scanOrderedRecSetIDsWithOrder(tbl *table, source *recSet, limit int, order func(...scm.Scmer) scm.Scmer) []int64 {
	return scanOrderedRecSetIDsWithCondition(tbl, source, limit, order,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }))
}

func scanOrderedRecSetIDsWithCondition(tbl *table, source *recSet, limit int, order func(...scm.Scmer) scm.Scmer, condition scm.Scmer) []int64 {
	result := make([]int64, 0, limit)
	source.scan_order(nil,
		newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
		[]string{"id"}, condition,
		[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order},
		0, 0, limit, []string{"id"},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			result = append(result, values[1].Int())
			return values[0]
		}),
		scm.NewNil(), false, scm.NewNil(), nil, scm.NewNil(), nil)
	return result
}

func buildRankOrderIndex(t *testing.T, tbl *table) func(...scm.Scmer) scm.Scmer {
	t.Helper()
	_, order := integerOrder(false)
	bounds, ok := extendBoundariesWithSortCols(nil,
		[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order})
	if !ok {
		t.Fatal("rank ORDER boundary was not constructed")
	}
	shard := tbl.ActiveShards()[0]
	shard.mu.RLock()
	defer shard.mu.RUnlock()
	var buf [8]uint32
	_, columnInput101, finishColumnInput101 := shard.t.readDataContext(nil, scanAccess{})
	defer finishColumnInput101.release()
	columnAccess101 := runtimeScanAccess(bounds)
	columnAccess101.columnInput = columnInput101
	shard.iterateIndexForce(nil, columnAccess101, nil, len(shard.deltaRows()), buf[:], false,
		func([]uint32) bool { return false })
	return order
}

func TestRecSetScanSourceAddsExactBoundary(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetboundary", 200)
	source := recSetForIDs(tbl, map[int64]bool{3: true, 103: true, 150: true})
	condition := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int() >= 100)
	})
	got := make([]int64, 0, 2)
	source.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"}, condition, []string{"id"},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			got = append(got, values[1].Int())
			return values[0]
		}), scm.NewNil(), scm.NewNil(), false, nil)

	if want := []int64{103, 150}; !equalInt64s(got, want) {
		t.Fatalf("RecSet boundary scan rows = %v, want %v", got, want)
	}
	if !source.scanExists(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int() == 150)
	})) {
		t.Fatal("scan_exists did not consume the RecSet boundary")
	}
}

func TestRepeatedUnorderedRecSetScanDoesNotBuildMembershipIndex(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetdirectrepeat", 2_000)
	source := recSetForIDs(tbl, map[int64]bool{3: true, 103: true, 1_503: true})
	condition := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int() >= 100)
	})

	for range 4 {
		got := make([]int64, 0, 2)
		source.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"}, condition, []string{"id"},
			scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				got = append(got, values[1].Int())
				return values[0]
			}), scm.NewNil(), scm.NewNil(), false, nil)
		if want := []int64{103, 1_503}; !equalInt64s(got, want) {
			t.Fatalf("repeated RecSet scan rows = %v, want %v", got, want)
		}
	}

	for _, index := range tbl.ActiveShards()[0].Indexes {
		if len(index.Cols) != 1 || index.Cols[0] != "$recset_contains" {
			continue
		}
		index.mu.Lock()
		active := index.baseState != nil && index.baseState.active
		var storedRows uint64
		if index.baseState != nil {
			storedRows = index.baseState.mainIndexes.count
		}
		index.mu.Unlock()
		if active || storedRows != 0 {
			t.Fatalf("repeated exact RecSet scan built a membership index: active=%t rows=%d", active, storedRows)
		}
	}
}

func TestSparseOrderedRecSetBuildsCompressedInversePositions(t *testing.T) {
	const rows = 20_000
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetsparseorder", rows)
	order := buildRankOrderIndex(t, tbl)
	source := recSetForIDs(tbl, map[int64]bool{0: true, 1: true, rows - 1: true})
	for _, index := range tbl.ActiveShards()[0].Indexes {
		index.mu.Lock()
		var inverseCount uint64
		if index.baseState != nil {
			inverseCount = index.baseState.mainIndexPositions.count
		}
		index.mu.Unlock()
		if inverseCount != 0 {
			t.Fatalf("building the forward index eagerly built %d inverse positions", inverseCount)
		}
	}

	if got, want := scanOrderedRecSetIDsWithOrder(tbl, source, 3, order), []int64{rows - 1, 0, 1}; !equalInt64s(got, want) {
		t.Fatalf("sparse ordered RecSet rows = %v, want %v", got, want)
	}

	shard := tbl.ActiveShards()[0]
	foundCompressedInverse := false
	for _, index := range shard.Indexes {
		index.mu.Lock()
		var inverseCount uint64
		if index.baseState != nil {
			inverseCount = index.baseState.mainIndexPositions.count
		}
		var inverseBytes uint
		if index.baseState != nil {
			inverseBytes = index.baseState.mainIndexPositions.ComputeSize()
		}
		index.mu.Unlock()
		if inverseCount > 0 {
			foundCompressedInverse = true
			if inverseBytes >= uint(rows*4) {
				t.Fatalf("inverse StorageInt uses %d bytes, expected compression below raw %d-byte uint32 array", inverseBytes, rows*4)
			}
		}
	}
	if !foundCompressedInverse {
		t.Fatal("sparse ordered RecSet did not build a compressed inverse index")
	}
}

func TestRepeatedLargeOrderedRecSetUsesInversePositions(t *testing.T) {
	const rows = 100_000
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetlargeinverse", rows)
	order := buildRankOrderIndex(t, tbl)
	ids := make(map[int64]bool, 2_912)
	for id := int64(0); id < 2_912; id++ {
		ids[id] = true
	}
	source := recSetForIDs(tbl, ids)
	want := []int64{0, 1, 2, 3, 4}

	// The first scan builds the compressed RecID-to-index-position map. The
	// second exercises its heap-backed path because the RecSet exceeds the
	// 1024-entry stack scratch buffer.
	for attempt := range 2 {
		if got := scanOrderedRecSetIDsWithOrder(tbl, source, len(want), order); !equalInt64s(got, want) {
			t.Fatalf("large ordered RecSet attempt %d rows = %v, want %v", attempt+1, got, want)
		}
	}
}

func TestDenseOrderedRecSetKeepsIndexDrivenTraversal(t *testing.T) {
	const rows = 4_000
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetdenseorder", rows)
	order := buildRankOrderIndex(t, tbl)
	source := tbl.scanRecSet(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"id"}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int()%10 != 0)
	}))

	got := scanOrderedRecSetIDsWithOrder(tbl, source, 3, order)
	if want := []int64{rows/2 + 1, rows/2 + 2, rows/2 + 3}; !equalInt64s(got, want) {
		t.Fatalf("dense ordered RecSet rows = %v, want %v", got, want)
	}

	for _, index := range tbl.ActiveShards()[0].Indexes {
		index.mu.Lock()
		var inverseCount uint64
		if index.baseState != nil {
			inverseCount = index.baseState.mainIndexPositions.count
		}
		var inverseBytes uint
		if index.baseState != nil {
			inverseBytes = index.baseState.mainIndexPositions.ComputeSize()
		}
		index.mu.Unlock()
		if inverseCount > 0 {
			t.Fatalf("dense ordered RecSet unexpectedly built %d-byte inverse index", inverseBytes)
		}
	}
}

func TestRecSetTraversalCrossoversUseEffectiveIndexSpan(t *testing.T) {
	const universe = int64(800_000)
	if !orderedRecSetDominates(1_024, universe, universe, 72) {
		t.Fatal("sparse LIMIT 72 RecSet should dominate a full ordered index span")
	}
	if orderedRecSetDominates(4_096, universe, universe, 72) {
		t.Fatal("dense LIMIT 72 RecSet should keep the ordered base-index iterator")
	}
	if orderedRecSetDominates(1_024, universe, 1_000, 72) {
		t.Fatal("a narrow access interval should dominate the RecSet sort kernel")
	}
	if !unorderedRecSetDominates(16_384, universe) {
		t.Fatal("sparse unordered scan should iterate its RecSet directly")
	}
	if unorderedRecSetDominates(100_000, 100_000) {
		t.Fatal("unordered scan should retain an equally narrow base-index interval")
	}
}

func TestOrderedRecSetSwitchesAfterResidualFilterRejectsPrefix(t *testing.T) {
	const rows = 20_000
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetadaptivefilter", rows)
	order := buildRankOrderIndex(t, tbl)
	ids := make(map[int64]bool, 1_024)
	for id := int64(0); id < 1_024; id++ {
		ids[id] = true
	}
	source := recSetForIDs(tbl, ids)
	condition := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int() >= 1_000)
	})

	got := scanOrderedRecSetIDsWithCondition(tbl, source, 3, order, condition)
	if want := []int64{1_000, 1_001, 1_002}; !equalInt64s(got, want) {
		t.Fatalf("adaptive residual-filter rows = %v, want %v", got, want)
	}

	foundInverse := false
	for _, index := range tbl.ActiveShards()[0].Indexes {
		index.mu.Lock()
		foundInverse = foundInverse || index.baseState != nil && index.baseState.mainIndexPositions.count > 0
		index.mu.Unlock()
	}
	if !foundInverse {
		t.Fatal("rejecting residual filter did not switch to the inverse RecSet kernel")
	}
}

func TestOrderedInverseRecSetInterlacesDeltaRows(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetorderdelta", 100)
	order := buildRankOrderIndex(t, tbl)
	tbl.Insert([]string{"id", "rank"}, [][]scm.Scmer{
		{scm.NewInt(100), scm.NewInt(75)},
		{scm.NewInt(101), scm.NewInt(25)},
	}, nil, scm.NewNil(), false, nil)
	source := recSetForIDs(tbl, map[int64]bool{
		0: true, 50: true, 100: true, 101: true,
	})

	got := scanOrderedRecSetIDsWithOrder(tbl, source, 4, order)
	if want := []int64{50, 101, 0, 100}; !equalInt64s(got, want) {
		t.Fatalf("inverse RecSet main/delta merge rows = %v, want %v", got, want)
	}
}

func TestSparseRecSetFilterAppliesPrunedAccessBoundary(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetprunedboundary", 200)
	source := recSetForIDs(tbl, map[int64]bool{3: true, 103: true, 150: true})
	equalSchema, equalValues := testEqualScanAccess("id", scm.NewInt(103))
	rangeSchema, rangeValues := testUpperScanAccess("id", scm.NewInt(103), true)
	for _, tc := range []struct {
		name   string
		schema scm.Scmer
		values []scm.Scmer
		want   []int64
	}{
		{"equality", equalSchema, equalValues, []int64{103}},
		{"range", rangeSchema, rangeValues, []int64{3, 103}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filtered := source.filterToRecSet(nil, nil, trueCondition(), tc.schema, tc.values)
			got := make([]int64, 0)
			filtered.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, trueCondition(), []string{"id"},
				scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { got = append(got, values[1].Int()); return values[0] }), scm.NewNil(), scm.NewNil(), false, nil)
			if !equalInt64s(got, tc.want) {
				t.Fatalf("filtered rows = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSparseOrderedRecSetAppliesNativeIndexRange(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetnativebounds", 20_000)
	schema, values := testUpperScanAccess("id", scm.NewInt(10_003), true)
	_, order := integerOrder(false)
	shard := tbl.ActiveShards()[0]
	access, _ := scanAccessFromScheme(schema, values, nil)
	func() {
		defer shard.GetRead(nil, false).Release()
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		var buffer [8]uint32
		_, columnInput102, finishColumnInput102 := shard.t.readDataContext(nil, scanAccess{})
		defer finishColumnInput102.release()
		columnAccess102 := access
		columnAccess102.columnInput = columnInput102
		shard.iterateIndexForce(nil, columnAccess102, nil, len(shard.deltaRows()), buffer[:], false, func([]uint32) bool { return false })
		for _, index := range shard.Indexes {
			if len(index.Cols) == 1 && index.Cols[0] == "id" {
				index.storeSavings(8)
			}
		}
	}()
	RebuildTable(tbl, true, false, nil)
	native := func() bool {
		shard := tbl.ActiveShards()[0]
		defer shard.GetRead(nil, false).Release()
		shard.mu.RLock()
		defer shard.mu.RUnlock()
		return shard.Indexes[0].Native
	}()
	if !native {
		t.Fatal("fixture did not physically sort by the ID index")
	}
	source := recSetForIDs(tbl, map[int64]bool{3: true, 10_003: true, 15_003: true})
	for attempt := range 4 {
		got := make([]int64, 0, 3)
		source.scan_order(nil, schema, values, nil, trueCondition(),
			[]scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{order},
			0, 0, 10, []string{"id"},
			scm.NewFunc(func(row ...scm.Scmer) scm.Scmer { got = append(got, row[1].Int()); return row[0] }),
			scm.NewNil(), false, scm.NewNil(), nil, scm.NewNil(), nil)
		if want := []int64{3, 10_003}; !equalInt64s(got, want) {
			t.Fatalf("attempt %d: sparse native-index range = %v, want %v", attempt, got, want)
		}
	}
}

func TestComputedScanProjectionDropsUnusedOperatorInput(t *testing.T) {
	Init(scm.Globalenv)
	params := []scm.Scmer{scm.NewSymbol("callback"), scm.NewSymbol("left"), scm.NewSymbol("right")}
	columns := []string{"$recset_contains", "a", "b"}
	for _, body := range []scm.Scmer{
		scm.Read(t.Name(), "(+ right left)", false),
		scm.NewSlice([]scm.Scmer{scm.Globalenv.Vars["+"], scm.NewNthLocalVar(2), scm.NewNthLocalVar(1)}),
	} {
		projected, kept, names, ok := projectComputedScanBindings(body, params, columns)
		if !ok || fmt.Sprint(names) != "[a b]" || len(kept) != 2 || kept[0].String() != "left" || kept[1].String() != "right" {
			t.Fatal("mapper inputs or original order changed")
		}
		if canonicalColName(body, params, columns) != canonicalColName(projected, kept, names) {
			t.Fatal("projection changed canonical formula identity")
		}
		actualCols, fn := buildComputedFn(body, scm.NewSlice(params), &scm.Globalenv, columns)
		if fmt.Sprint(actualCols) != "[a b]" || fn.IsNil() || scm.Apply(fn, scm.NewInt(5), scm.NewInt(7)).Int() != 12 {
			t.Fatal("projected mapper lost named/numbered parameter semantics")
		}
	}
}

func TestComputedScanProjectionPreservesQuotedDataAndPhysicalNames(t *testing.T) {
	Init(scm.Globalenv)
	params := []scm.Scmer{scm.NewSymbol("callback"), scm.NewSymbol("value")}
	body := scm.Read(t.Name(), "(list value (quote callback))", false)
	columns, fn := buildComputedFn(body, scm.NewSlice(params), &scm.Globalenv, []string{"$recset_contains", "$ordinary"})
	if fmt.Sprint(columns) != "[$ordinary]" || fn.IsNil() {
		t.Fatal("a physical name was guessed from its prefix")
	}
	want := scm.NewSlice([]scm.Scmer{scm.NewInt(9), scm.NewSymbol("callback")})
	if !scm.Equal(scm.Apply(fn, scm.NewInt(9)), want) {
		t.Fatal("quoted data or actual physical input changed")
	}
}

func TestComputedScanProjectionRejectsActuallyUsedOperatorInput(t *testing.T) {
	Init(scm.Globalenv)
	params := []scm.Scmer{scm.NewSymbol("callback"), scm.NewSymbol("value")}
	for _, body := range []scm.Scmer{
		scm.Read(t.Name(), "(list value callback)", false),
		scm.Read(t.Name(), "(callback value)", false),
		scm.NewSlice([]scm.Scmer{scm.Globalenv.Vars["list"], scm.NewNthLocalVar(1), scm.NewNthLocalVar(0)}),
	} {
		_, _, _, ok := projectComputedScanBindings(body, params, []string{"$recset_contains", "id"})
		if ok {
			t.Fatal("a real per-row callback became a physical index input")
		}
	}
	// A same-spelled global name does not change a local callable's authority.
	_, _, _, ok := projectComputedScanBindings(scm.Read(t.Name(), "(quote callback)", false), []scm.Scmer{scm.NewSymbol("callback"), scm.NewSymbol("quote")}, []string{"$recset_contains", "id"})
	if ok {
		t.Fatal("local callable quote was mistaken for inert syntax")
	}
}

func TestComputedScanProjectionKeepsOuterFrameBindings(t *testing.T) {
	Init(scm.Globalenv)
	env := &scm.Env{VarsNumbered: []scm.Scmer{scm.NewInt(10)}, Outer: &scm.Globalenv}
	params := []scm.Scmer{scm.NewSymbol("callback"), scm.NewSymbol("value")}
	body := scm.NewSlice([]scm.Scmer{scm.Globalenv.Vars["+"], scm.NewNthLocalVar(1), scm.NewSlice([]scm.Scmer{scm.NewSymbol("outer"), scm.NewInt(1), scm.NewNthLocalVar(0)})})
	original := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(params), Body: body, En: env, NumVars: 2})
	ctx, ok := conditionAnalyzeContext([]string{"$recset_contains", "id"}, original)
	if !ok {
		t.Fatal("original callback not admitted")
	}
	materialized := ctx.materializeComputedExpr(ctx.proc.Body)
	columns, fn := buildComputedFn(materialized, ctx.proc.Params, ctx.proc.En, []string{"$recset_contains", "id"})
	if fmt.Sprint(columns) != "[id]" || fn.IsNil() || scm.Apply(fn, scm.NewInt(5)).Int() != 15 {
		t.Fatal("projection shifted original caller frame or numbered slots")
	}
}

func TestRecSetSourceMembershipStillCallsItsRowCallback(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "tprojectionmembership", 200)
	source := recSetForIDs(tbl, map[int64]bool{1: true, 2: true, 3: true, 4: true, 5: true})
	other := recSetForIDs(tbl, map[int64]bool{2: true, 3: true, 4: true, 6: true})
	calls := 0
	var got []int64
	filter := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { calls++; return scm.Apply(values[0], NewRecSetScmer(other)) })
	source.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"$recset_contains"}, filter, []string{"id"},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { got = append(got, values[1].Int()); return values[0] }), scm.NewNil(), scm.NewNil(), false, nil)
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	if calls != 5 || !equalInt64s(got, []int64{2, 3, 4}) {
		t.Fatalf("source visibility/callback semantics changed: calls=%d ids=%v", calls, got)
	}
}

func TestColdOrderedRecSetAccountsForSelectedRows(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetcoldorder", 2000)
	source := recSetForIDs(tbl, map[int64]bool{2: true, 3: true, 5: true, 1500: true})
	schema, values := testUpperScanAccess("rank", scm.NewInt(1003), true)
	_, order := integerOrder(false)
	for _, limit := range []int{2, 6, 6, 2} {
		var got []int64
		source.scan_order(nil, schema, values, nil, trueCondition(),
			[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order},
			0, 0, limit, []string{"id"},
			scm.NewFunc(func(row ...scm.Scmer) scm.Scmer {
				got = append(got, row[1].Int())
				return row[0]
			}), scm.NewNil(), false, scm.NewNil(), nil, scm.NewNil(), nil)
		want := []int64{1500, 2, 3}
		want = want[:min(limit, len(want))]
		if !equalInt64s(got, want) {
			t.Fatalf("limit %d: got %v, want %v", limit, got, want)
		}
	}
	for _, index := range tbl.ActiveShards()[0].Indexes {
		if len(index.Cols) != 0 && index.Cols[0] == "rank" {
			if savings := index.loadSavings(); savings <= 0 || savings >= 1 {
				t.Fatalf("four sparse orders should earn positive credit below one full scan, got %v", savings)
			}
			return
		}
	}
	t.Fatal("rank access did not train an ordering index")
}

func TestColdOrderedRecSetCreditsBoundedWalk(t *testing.T) {
	tbl := setupAdaptiveRecSetOrderTable(t, "trecsetboundedwalk", 2000)
	ids := make(map[int64]bool)
	for id := int64(0); id < 32; id++ {
		ids[id] = true
	}
	source := recSetForIDs(tbl, ids)
	// A callback comparator is part of the index identity. Reuse it so
	// that only the requested window changes between measurements.
	_, order := integerOrder(false)
	var trained *StorageIndex
	credit := func(limit int) float64 {
		t.Helper()
		got := scanOrderedRecSetIDsWithOrder(tbl, source, limit, order)
		if len(got) != limit {
			t.Fatalf("limit %d: unexpected rows %v", limit, got)
		}
		for i, id := range got {
			if id != int64(i) {
				t.Fatalf("limit %d: unexpected order %v", limit, got)
			}
		}
		var rank *StorageIndex
		for _, index := range tbl.ActiveShards()[0].Indexes {
			if len(index.Cols) != 0 && index.Cols[0] == "rank" {
				if rank != nil {
					t.Fatal("multiple rank indexes for one ordering")
				}
				rank = index
			}
		}
		if rank == nil || (trained != nil && trained != rank) {
			t.Fatal("both windows must train the same rank index")
		}
		trained = rank
		return rank.loadSavings()
	}
	full := credit(len(ids))
	page := credit(4) - full
	if full <= 0 || page <= full || page >= 1 {
		t.Fatalf("expected more credit against a shorter walk, got full %v, page %v", full, page)
	}
}
