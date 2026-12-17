/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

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
	"encoding/json"
	"fmt"
	"testing"

	"github.com/launix-de/memcp/scm"
)

var benchmarkBoundaries analyzedBoundaries

func TestInterpolationUsesIndexOrder(t *testing.T) {
	order := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString("bin"), scm.NewBool(false))
	less := scm.OrderRelationLess(order.Func())
	values := []scm.Scmer{scm.NewNil(), scm.NewString("3"), scm.NewBool(false), scm.NewString("false"), scm.NewBool(true), scm.NewString("true"), scm.NewString("view")}
	for _, key := range values {
		want := 0
		for want < len(values) && less(values[want], key) {
			want++
		}
		for _, min := range []scm.Scmer{scm.NewNil(), values[1]} {
			got := interpolationSearch(0, len(values), key, min, values[len(values)-1], func(i int) scm.Scmer { return values[i] }, less)
			if got != want {
				t.Fatalf("key %v: got %d, want %d", key, got, want)
			}
		}
	}
}

func testEqualScanAccess(column string, value scm.Scmer) (scm.Scmer, []scm.Scmer) {
	return scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerScan, 0, -1),
		newScanBoundarySpec(column, EqualMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false),
	}), []scm.Scmer{value}
}

func testUpperScanAccess(column string, value scm.Scmer, inclusive bool) (scm.Scmer, []scm.Scmer) {
	return scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerScan, 0, -1),
		newScanBoundarySpec(column, RangeMatcher, -1, 0, false, inclusive, "", false, -1, nil, nil, "", false),
	}), []scm.Scmer{value}
}

func TestCompileScanAccessReadsRuntimeValuesWithoutAllocation(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"), scm.NewString("tenant"), scm.NewString("created_at"),
	})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("tenant"), scm.NewSymbol("created")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("and"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("tenant"), scm.NewSymbol("wanted_tenant")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("created"), scm.NewSymbol("minimum_created")}),
		}),
	})
	schema, bindingExprs, ok := compileScanAccess(columns, filter)
	if !ok || len(bindingExprs) != 2 {
		t.Fatalf("compileScanAccess returned ok=%v bindings=%d", ok, len(bindingExprs))
	}
	values := []scm.Scmer{scm.NewInt(7), scm.NewInt(100)}
	access, valid := scanAccessFromScheme(schema, values, nil)
	if !valid || access.len() != 2 {
		t.Fatalf("scanAccessFromScheme returned valid=%v boundaries=%d", valid, access.len())
	}
	if access.boundaryColumn(0) != "tenant" || access.boundaryAnalyzer(0) != EqualMatcher || access.boundValue(0, false).Int() != 7 {
		t.Fatal("unexpected compiled equality")
	}
	if access.boundaryColumn(1) != "created_at" || access.boundaryAnalyzer(1) != RangeMatcher ||
		access.boundValue(1, false).Int() != 100 || !access.boundaryLowerInclusive(1) {
		t.Fatal("unexpected compiled range")
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		_, _ = scanAccessFromScheme(schema, values, nil)
	}); allocs != 0 {
		t.Fatalf("compiled scan access view allocated %.2f times per run, want 0", allocs)
	}
}

func TestCompileScanAccessKeepsRangeEndpointsInAdjacentValues(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("score")})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("score")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("and"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("score"), scm.NewSymbol("minimum")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("<"), scm.NewSymbol("score"), scm.NewSymbol("maximum")}),
		}),
	})
	schema, bindingExprs, ok := compileScanAccess(columns, filter)
	if !ok || len(bindingExprs) != 2 {
		t.Fatalf("range access compilation returned ok=%v bindings=%d", ok, len(bindingExprs))
	}
	items := schema.Slice()
	if len(items) != scanAccessSchemaHeaderSize+1 || !items[scanAccessSchemaHeaderSize].IsCustom(TagScanBoundary) {
		t.Fatalf("range schema = %s, want one Scheme boundary object", scm.String(schema))
	}
	boundary := ScanBoundaryFromScmer(items[scanAccessSchemaHeaderSize])
	if boundary.Analyzer() != RangeMatcher || boundary.LowerSlot() != 0 || boundary.UpperSlot() != 1 ||
		!boundary.LowerInclusive() || boundary.UpperInclusive() {
		t.Fatalf("range boundary has slots [%d,%d] and inclusiveness [%v,%v]",
			boundary.LowerSlot(), boundary.UpperSlot(), boundary.LowerInclusive(), boundary.UpperInclusive())
	}
	values := []scm.Scmer{scm.NewInt(10), scm.NewInt(20)}
	access, valid := scanAccessFromScheme(schema, values, nil)
	if !valid || access.boundValue(0, false).Int() != 10 || access.boundValue(0, true).Int() != 20 {
		t.Fatal("range endpoints were not resolved from the adjacent values array")
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		_, _ = scanAccessFromScheme(schema, values, nil)
	}); allocs != 0 {
		t.Fatalf("range access binding allocated %.2f objects, want 0", allocs)
	}
}

func TestScanBoundarySurvivesPersistedProcedureRoundTrip(t *testing.T) {
	registerScanBoundaryFormats()
	orderValue := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString("utf8mb4"), scm.NewBool(true))
	order := serialTestCallable(orderValue)
	boundary := newScanBoundarySpec("tenant", EqualMatcher, 0, 0, true, true,
		"utf8mb4_general_ci", true, 1, []string{"document"}, order, "utf8mb4:desc", true)
	procedure := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice(nil),
		Body: scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("quote"),
			scm.NewSlice([]scm.Scmer{scm.NewInt(1), boundary}),
		}),
		En: &scm.Globalenv,
	})
	encoded, err := json.Marshal(procedure)
	if err != nil {
		t.Fatal(err)
	}
	var decoded scm.Scmer
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	items := decoded.Proc().Body.Slice()[1].Slice()
	restored := ScanBoundaryFromScmer(items[1])
	if restored.ColumnName() != "tenant" || restored.Analyzer() != EqualMatcher ||
		restored.LowerSlot() != 0 || restored.UpperSlot() != 0 || !restored.NullSafe() ||
		restored.MapperSlot() != 1 || len(restored.MapColumns()) != 1 || restored.MapColumns()[0] != "document" ||
		restored.Order() == nil || restored.OrderMetadata() != "utf8mb4:desc" || !restored.Mandatory() {
		t.Fatalf("persisted boundary was not restored: %#v", restored)
	}
	if collation, reverse, ok := scm.LookupCollate(restored.Order()); !ok || collation != "utf8mb4" || !reverse {
		t.Fatalf("persisted boundary order = (%q, %t, %t), want (utf8mb4, true, true)", collation, reverse, ok)
	}
}

func TestScanBoundaryProcedureWireRoundTrip(t *testing.T) {
	Init(scm.Globalenv)
	for _, name := range []string{"unordered", "collation", "declared"} {
		t.Run(name, func(t *testing.T) {
			var order func(...scm.Scmer) scm.Scmer
			metadata := ""
			switch name {
			case "collation":
				order = serialTestCallable(scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString("utf8mb4"), scm.NewBool(true)))
				metadata = "utf8mb4:desc"
			case "declared":
				order = scanJoinKeyLess
				metadata = orderRelationMeta(order)
			}
			boundary := newScanBoundarySpec("tenant", RangeMatcher, -2, -3, false, true,
				"utf8mb4_general_ci", true, 2, []string{"document", "tenant"}, order, metadata, true)
			proc := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), En: &scm.Globalenv,
				Body: scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{boundary, boundary})})})
			encoded, err := scm.MarshalProcedure(proc)
			if err != nil {
				t.Fatal(err)
			}
			restored, err := scm.UnmarshalProcedure(encoded)
			if err != nil {
				t.Fatalf("%v; wire=%s", err, encoded)
			}
			values := scm.Apply(restored).Slice()
			if len(values) != 2 || !values[0].IsCustom(TagScanBoundary) || values[0].Custom(TagScanBoundary) != values[1].Custom(TagScanBoundary) {
				t.Fatal("boundary type or capture alias lost", values)
			}
			got := ScanBoundaryFromScmer(values[0])
			if got.Analyzer() != RangeMatcher || got.ColumnName() != "tenant" || got.LowerSlot() != -2 || got.UpperSlot() != -3 ||
				got.LowerInclusive() || !got.UpperInclusive() || got.Collation() != "utf8mb4_general_ci" || !got.NullSafe() ||
				got.MapperSlot() != 2 || fmt.Sprint(got.MapColumns()) != "[document tenant]" || !got.Mandatory() || got.OrderMetadata() != metadata {
				t.Fatalf("boundary properties changed: %#v", got)
			}
			if (got.Order() == nil) != (order == nil) {
				t.Fatal("order relation presence changed")
			}
			if order != nil && got.Order()(scm.NewString("a"), scm.NewString("b")).Bool() != order(scm.NewString("a"), scm.NewString("b")).Bool() {
				t.Fatal("order relation changed")
			}
		})
	}
}

func TestScanBoundaryProcedureWireRejectsNonportableOrder(t *testing.T) {
	Init(scm.Globalenv)
	offset := int64(1)
	order := func(values ...scm.Scmer) scm.Scmer { return scm.NewBool(values[0].Int()+offset < values[1].Int()) }
	boundary := newScanBoundarySpec("id", EqualMatcher, 0, 0, true, true, "", false, -1, nil, order, "private order", false)
	proc := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), En: &scm.Globalenv, Body: boundary})
	if _, err := scm.MarshalProcedure(proc); err == nil {
		t.Fatal("process-local order relation crossed the wire")
	}
}

func TestScanAccessValuesExprCachesConstantsAndBindsDynamicValues(t *testing.T) {
	static := scanAccessValuesExpr([]scm.Scmer{scm.NewString("ready"), scm.NewInt(7)})
	staticItems, ok := scmerSlice(static)
	if !ok || len(staticItems) != 2 || !scanSymbolIs(staticItems[0], "quote") {
		t.Fatalf("constant access values = %s, want quoted cached vector", scm.String(static))
	}
	dynamic := scanAccessValuesExpr([]scm.Scmer{scm.NewSymbol("outer_id")})
	dynamicItems, ok := scmerSlice(dynamic)
	if !ok || len(dynamicItems) != 2 || !scanSymbolIs(dynamicItems[0], "list") {
		t.Fatalf("dynamic access values = %s, want runtime list", scm.String(dynamic))
	}
	local := scanAccessValuesExpr([]scm.Scmer{scm.NewNthLocalVar(1)})
	localItems, ok := scmerSlice(local)
	if !ok || len(localItems) != 2 || !scanSymbolIs(localItems[0], "list") {
		t.Fatalf("optimized local access values = %s, want runtime list", scm.String(local))
	}
}

func TestCompileScanAccessCarriesComputedFormulaRuntimeConstants(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("doc")})
	path := scm.NewSlice([]scm.Scmer{scm.NewSymbol("session"), scm.NewString("v1")})
	wanted := scm.NewSlice([]scm.Scmer{scm.NewSymbol("session"), scm.NewString("v2")})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("doc")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("equal??"),
			scm.NewSlice([]scm.Scmer{
				scm.Globalenv.Vars[scm.Symbol("json_value")], scm.NewSymbol("doc"), path, scm.NewString("UNSIGNED"),
			}),
			wanted,
		}),
	})
	schema, bindings, ok := compileScanAccess(columns, filter)
	if !ok || len(bindings) != 2 {
		t.Fatalf("computed access compilation returned ok=%v bindings=%d", ok, len(bindings))
	}
	items := schema.Slice()
	meta, _ := decodeScanAccessHeader(items[0])
	if meta.projections != 1 || items[len(items)-1].String() != "doc" {
		t.Fatalf("computed access schema omitted mapper columns: %s", scm.String(schema))
	}
	boundary := ScanBoundaryFromScmer(items[scanAccessSchemaHeaderSize])
	if mapperSlot := boundary.MapperSlot(); mapperSlot != 1 {
		t.Fatalf("computed mapper slot = %d, want 1", mapperSlot)
	}

	mapper := scm.Eval(scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("doc")}),
		scm.NewSlice([]scm.Scmer{
			scm.Globalenv.Vars[scm.Symbol("json_value")], scm.NewSymbol("doc"), scm.NewString("$.tenant"), scm.NewString("UNSIGNED"),
		}),
	}), &scm.Globalenv)
	descriptor := compileComputedScanIndex(mapper, []string{"doc"})
	access, valid := scanAccessFromScheme(schema, []scm.Scmer{scm.NewInt(17), descriptor}, nil)
	mapCols, mapFn := access.boundaryMap(0)
	if !valid || access.boundaryColumn(0) != ".(json_value doc \"$.tenant\" \"UNSIGNED\")" ||
		len(mapCols) != 1 || mapCols[0] != "doc" || !mapFn.IsProc() {
		t.Fatalf("unexpected computed access boundary: valid=%v", valid)
	}
}

func TestCompileScanAccessRejectsDisjunction(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("id")})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("id")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("or"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("id"), scm.NewInt(1)}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("id"), scm.NewInt(2)}),
		}),
	})
	if _, _, ok := compileScanAccess(columns, filter); ok {
		t.Fatal("compileScanAccess accepted a disjunction")
	}
}

func TestCompileScanAccessEncodesBatchSlots(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"), scm.NewString("id"), scm.NewString("#0"),
	})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("id"), scm.NewSymbol("batch_id")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("id"), scm.NewSymbol("batch_id")}),
	})
	schema, bindings, ok := compileScanAccessMode(columns, filter, true)
	if !ok || len(bindings) != 0 {
		t.Fatalf("batch access compilation returned ok=%v bindings=%d", ok, len(bindings))
	}
	access, valid := scanAccessFromScheme(schema, nil, nil)
	bound, _ := access.boundaryParts(0)
	if !valid || access.len() != 1 || bound.lowerSlot != -2 || bound.upperSlot != -2 {
		t.Fatalf("unexpected compiled batch boundary: valid=%v", valid)
	}
	batchData := []scm.Scmer{scm.NewInt(7), scm.NewInt(11)}
	boundAccess := access.withBatch(1, batchData, 1)
	indexBounds := newScanIndexBounds(boundAccess)
	if indexBounds.lower(access, 0).Int() != 11 || indexBounds.upperLast().Int() != 11 {
		t.Fatalf("batch index view = [%v,%v], want [11,11]", indexBounds.lower(access, 0), indexBounds.upperLast())
	}
	if allocs := testing.AllocsPerRun(1000, func() {
		boundAccess = access.withBatch(1, batchData, 1)
		indexBounds = newScanIndexBounds(boundAccess)
	}); allocs != 0 {
		t.Fatalf("batch index binding allocated %.2f objects, want zero", allocs)
	}
}

func TestRuntimeScanAccessRejectsNullBatchProbe(t *testing.T) {
	access := runtimeScanAccess(analyzedBoundaries{{
		col: "id", matcher: EqualMatcher,
		lowerBatch: true, lowerBatchSubidx: 0,
		upperBatch: true, upperBatchSubidx: 0,
		lowerInclusive: true, upperInclusive: true,
	}})
	if !access.impossibleBatch(1, []scm.Scmer{scm.NewNil()}, 0) {
		t.Fatal("runtime batch equality accepted a NULL probe")
	}
	if access.impossibleBatch(1, []scm.Scmer{scm.NewInt(7)}, 0) {
		t.Fatal("runtime batch equality rejected a non-NULL probe")
	}
}

func TestCompileScanAccessKeepsCandidateHooksAfterSortedPrefix(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"), scm.NewString("text"), scm.NewString("tenant"), scm.NewString("$recset_contains"),
	})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("text"), scm.NewSymbol("tenant"), scm.NewSymbol("in_set")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("and"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("strlike"), scm.NewSymbol("text"), scm.NewSymbol("pattern"), scm.NewString("utf8mb4_unicode_ci")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("tenant"), scm.NewSymbol("wanted_tenant")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("in_set"), scm.NewSymbol("allowed_rows")}),
		}),
	})
	schema, bindings, ok := compileScanAccess(columns, filter)
	if !ok || len(bindings) != 3 {
		t.Fatalf("hook access compilation returned ok=%v bindings=%d", ok, len(bindings))
	}
	values := []scm.Scmer{scm.NewInt(7), scm.NewNil(), scm.NewString("prefix%")}
	access, valid := scanAccessFromScheme(schema, values, nil)
	if !valid || access.len() != 3 {
		t.Fatalf("compiled hooks returned valid=%v boundaries=%d", valid, access.len())
	}
	if access.boundaryAnalyzer(0) != EqualMatcher || access.boundaryColumn(0) != "tenant" {
		t.Fatal("equality is not the leading physical boundary")
	}
	if access.boundaryAnalyzer(1) != RecSetMatcher {
		t.Fatal("compiled access omitted the RecSet hook")
	}
	if access.boundaryAnalyzer(2) != LikeMatcher || access.boundaryCollation(2) != "utf8mb4_unicode_ci" ||
		access.boundValue(2, false).String() != "prefix%" {
		t.Fatal("unexpected LIKE hook")
	}
}

func TestPruneScanResidualDropsExactProbesAndKeepsLike(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"), scm.NewString("id"), scm.NewString("age"), scm.NewString("name"),
	})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("id"), scm.NewSymbol("age"), scm.NewSymbol("name")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("and"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), scm.NewSymbol("id"), scm.NewSymbol("wanted_id")}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol(">="), scm.NewSymbol("age"), scm.NewInt(18)}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("strlike"), scm.NewSymbol("name"), scm.NewString("A%")}),
		}),
	})

	residualColumns, residualFilter := pruneScanResidual(columns, filter, false)
	columnItems, ok := scanStaticColumns(residualColumns)
	if !ok || len(columnItems) != 1 || columnItems[0].String() != "name" {
		t.Fatalf("residual columns = %s, want only name", scm.SerializeToString(residualColumns, &scm.Globalenv))
	}
	params, body, ok := scanLambdaParts(residualFilter)
	if !ok || len(params) != 1 || !params[0].SymbolEquals("name") {
		t.Fatalf("residual filter params = %s, want only name", scm.SerializeToString(residualFilter, &scm.Globalenv))
	}
	bodyItems, ok := scmerSlice(body)
	if !ok || len(bodyItems) != 3 || !scanSymbolIs(bodyItems[0], "strlike") {
		t.Fatalf("residual filter body = %s, want LIKE", scm.SerializeToString(body, &scm.Globalenv))
	}
}

func TestPruneScanResidualKeepsSecondRangeColumn(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"), scm.NewString("a"), scm.NewString("b"),
	})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("a"), scm.NewSymbol("b")}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("and"),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("<="), scm.NewSymbol("a"), scm.NewInt(2)}),
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("<="), scm.NewSymbol("b"), scm.NewInt(1)}),
		}),
	})

	residualColumns, residualFilter := pruneScanResidual(columns, filter, false)
	columnItems, ok := scanStaticColumns(residualColumns)
	if !ok || len(columnItems) != 2 || columnItems[0].String() != "a" || columnItems[1].String() != "b" {
		t.Fatalf("upper-only range lost NULL rejection or second column: %s", scm.SerializeToString(residualColumns, &scm.Globalenv))
	}
	_, body, ok := scanLambdaParts(residualFilter)
	bodyItems, sliced := scmerSlice(body)
	if !ok || !sliced || len(bodyItems) != 3 || !scanSymbolIs(bodyItems[0], "and") {
		t.Fatalf("upper-only range must retain both scalar predicates: %s", scm.SerializeToString(residualFilter, &scm.Globalenv))
	}
	// An upper-only NULL-first index interval does not reject NULL itself.
	// Keep the original test input and exercise its complete filter semantics.
	predicate := scm.Eval(residualFilter, &scm.Globalenv)
	for _, row := range []struct {
		a, b scm.Scmer
		keep bool
	}{
		{scm.NewNil(), scm.NewInt(0), false},
		{scm.NewInt(2), scm.NewInt(0), true},
		{scm.NewInt(3), scm.NewInt(0), false},
		{scm.NewInt(1), scm.NewInt(2), false},
		{scm.NewInt(0), scm.NewNil(), false},
	} {
		if got := scm.ToBool(scm.Apply(predicate, row.a, row.b)); got != row.keep {
			t.Fatalf("residual changed row (%v,%v): got %v want %v", row.a, row.b, got, row.keep)
		}
	}
}

func TestPruneLowerRangeStillKeepsSecondRangeColumn(t *testing.T) {
	columns := scm.Read(t.Name(), `(list "a" "b")`, true)
	filter := scm.Read(t.Name(), `(lambda (a b) (and (>= a 2) (<= b 1)))`, true)
	residualColumns, residualFilter := pruneScanResidual(columns, filter, false)
	columnItems, ok := scanStaticColumns(residualColumns)
	if !ok || len(columnItems) != 1 || columnItems[0].String() != "b" {
		t.Fatalf("covered lower bound should leave only the second column: %s", scm.SerializeToString(residualColumns, &scm.Globalenv))
	}
	predicate := scm.Eval(residualFilter, &scm.Globalenv)
	for _, row := range []struct {
		b    scm.Scmer
		keep bool
	}{
		{scm.NewInt(0), true}, {scm.NewInt(1), true}, {scm.NewInt(2), false}, {scm.NewNil(), false},
	} {
		if got := scm.ToBool(scm.Apply(predicate, row.b)); got != row.keep {
			t.Fatalf("second range residual changed %v: got %v want %v", row.b, got, row.keep)
		}
	}
}

func TestCompileScanAccessKeepsPointProbeWithDuplicatePredicate(t *testing.T) {
	columns := scm.Read(t.Name(), `(list "id")`, true)
	filter := scm.Read(t.Name(), `(lambda (id) (and (equal?? id wanted) (equal?? id wanted)))`, true)
	schema, bindings, compiled := compileScanAccess(columns, filter)
	if !compiled || len(bindings) != 1 {
		t.Fatalf("duplicate equality compiled=%v bindings=%d", compiled, len(bindings))
	}
	access, valid := scanAccessFromScheme(schema, []scm.Scmer{scm.NewInt(7)}, nil)
	if !valid || access.len() != 1 || access.boundaryColumn(0) != "id" {
		t.Fatalf("duplicate equality access = %#v", access)
	}
}

func TestPruneScanResidualKeepsConflictingDuplicatePredicate(t *testing.T) {
	columns := scm.Read(t.Name(), `(list "id")`, true)
	filter := scm.Read(t.Name(), `(lambda (id) (and (equal?? id 1) (equal?? id 2)))`, true)
	residualColumns, residualFilter := pruneScanResidual(columns, filter, false)
	columnItems, ok := scanStaticColumns(residualColumns)
	if !ok || len(columnItems) != 1 || columnItems[0].String() != "id" {
		t.Fatalf("conflicting residual columns = %s", scm.SerializeToString(residualColumns, &scm.Globalenv))
	}
	_, body, ok := scanLambdaParts(residualFilter)
	items, sliced := scmerSlice(body)
	if !ok || !sliced || len(items) != 3 || !scanSymbolIs(items[0], "equal??") || scm.ToInt(items[2]) != 2 {
		t.Fatalf("conflicting residual = %s, want id = 2", scm.SerializeToString(residualFilter, &scm.Globalenv))
	}
}

func TestScanAccessNullProbeIsImpossibleWithoutTreatingNilCheckAsImpossible(t *testing.T) {
	exactSchema, _ := testEqualScanAccess("id", scm.NewNil())
	exact, valid := scanAccessFromScheme(exactSchema, []scm.Scmer{scm.NewNil()}, nil)
	if !valid || !exact.impossible() {
		t.Fatal("runtime NULL equality probe must be impossible")
	}
	nilCheckSchema := scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerScan, 0, -1),
		newScanBoundarySpec("id", EqualMatcher, -1, -1, true, true, "", false, -1, nil, nil, "", false),
	})
	nilCheck, valid := scanAccessFromScheme(nilCheckSchema, nil, nil)
	if !valid || nilCheck.impossible() {
		t.Fatal("IS NULL access must remain executable")
	}
	if !nilCheck.boundValue(0, false).IsNil() || !nilCheck.boundValue(0, true).IsNil() {
		t.Fatal("IS NULL access must bind explicit NULL endpoints")
	}
	nullSafeCall := scm.Read(t.Name(), `(scan nil table_value
		'(369435906932736) '()
		(list "id") (lambda (id) (equal?? id wanted_id))
		(list "id") (lambda (acc id) id) nil nil false)`, true)
	nullSafeItems, ok := scmerSlice(nullSafeCall)
	if !ok {
		t.Fatal("failed to parse null-safe scan")
	}
	nullSafeSchema, _, compiled := compileScanAccess(nullSafeItems[5], nullSafeItems[6])
	nullSafe, valid := scanAccessFromScheme(nullSafeSchema, []scm.Scmer{scm.NewNil()}, nil)
	if !compiled || !valid || nullSafe.impossible() {
		t.Fatal("null-safe equality must retain its residual NULL match")
	}
	_, residual := pruneScanResidual(nullSafeItems[5], nullSafeItems[6], false)
	if _, body, lambda := scanLambdaParts(residual); !lambda || scanExprIsTrue(body) {
		t.Fatal("null-safe equality must not be pruned from the residual filter")
	}
	constantColumns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{scm.NewString("id")})})
	constantFilter := scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("id")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("id"), scm.NewInt(42)})})
	prunedColumns, prunedFilter := pruneScanResidual(constantColumns, constantFilter, false)
	if columns, ok := scanStaticColumns(prunedColumns); !ok || len(columns) != 0 {
		t.Fatalf("constant non-NULL equality retained columns: %#v", prunedColumns)
	}
	if _, body, lambda := scanLambdaParts(prunedFilter); !lambda || !scanExprIsTrue(body) {
		t.Fatal("constant non-NULL equality must be pruned from the residual filter")
	}
}

func TestCompileScanAccessAcceptsParsedSourceInfo(t *testing.T) {
	call := scm.Read(t.Name(), `(scan nil table_value
		'(369435906932736) '()
		(list "id") (lambda (id) (equal?? id wanted_id))
		(list "id") (lambda (acc id) id) nil nil false)`, true)
	items, ok := scmerSlice(call)
	if !ok || len(items) < 5 {
		t.Fatalf("unexpected parsed scan expression: %s", scm.SerializeToString(call, &scm.Globalenv))
	}
	if _, bindings, compiled := compileScanAccess(items[5], items[6]); !compiled || len(bindings) != 1 {
		t.Fatalf("parsed scan access compiled=%v bindings=%d", compiled, len(bindings))
	}
}

func TestCompileScanAccessPreservesSQLEqualityCollation(t *testing.T) {
	columns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewString("name")})
	filter := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("name")}),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal??"), scm.NewSymbol("name"), scm.NewString("alpha")}),
	})
	schema, values, compiled := compileScanAccess(columns, filter)
	access, valid := scanAccessFromScheme(schema, values, nil)
	if !compiled || !valid || access.len() != 1 {
		t.Fatalf("SQL equality access compiled=%v valid=%v boundaries=%d", compiled, valid, access.len())
	}
	if got := access.boundaryCollation(0); got != "utf8mb4_general_ci" {
		t.Fatalf("SQL equality access collation = %q, want utf8mb4_general_ci", got)
	}
}

func TestComputedScanAccessReusesCanonicalBinaryIndexOrder(t *testing.T) {
	const computedColumn = ".(json_value doc \"$.tenant\" \"UNSIGNED\")"
	schema := scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerCoveredScan, 1, -1),
		newScanBoundarySpec(computedColumn, EqualMatcher, 0, 0, true, true,
			"utf8mb4_general_ci", true, 1, []string{"doc"}, nil, "", false),
		scm.NewString("doc"),
	})
	values := []scm.Scmer{
		scm.NewInt(17),
		scm.NewSlice([]scm.Scmer{scm.NewString(computedColumn), scm.NewNil()}),
	}
	access, valid := scanAccessFromScheme(schema, values, nil)
	if !valid {
		t.Fatal("computed scan access did not compile")
	}
	table := &table{Name: "documents", Columns: []*column{{Name: "doc", Collation: "utf8mb4_general_ci"}}}
	index := &StorageIndex{Cols: []string{computedColumn}, ColOrderMeta: []string{"bin:asc"}}
	access.columnInput = nativeTableInput{table: table, names: &tableColumnNamesSnapshot{declarations: table.Columns}}
	if !indexOrderMatchesScanAccess(index, 0, access) {
		t.Fatal("computed access did not reuse its canonical binary index order")
	}
}

func TestSortedBoundariesCoverCondition(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewSymbol("value"),
		scm.NewString("needle"),
	})
	condition := buildProc([]string{"value"}, body)
	bounds := extractBoundaries([]string{"meta_key"}, condition)
	if !sortedBoundariesCoverCondition([]string{"meta_key"}, condition, runtimeScanAccess(bounds)) {
		t.Fatal("simple equality should be covered by its extracted boundary")
	}
	bounds[0].upper = scm.NewString("other")
	if sortedBoundariesCoverCondition([]string{"meta_key"}, condition, runtimeScanAccess(bounds)) {
		t.Fatal("different boundary must not cover the condition")
	}
}

func TestSortedBoundariesCoverRuntimeNullSafeEquality(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewSymbol("value"),
		scm.NewString("needle"),
	})
	condition := buildProc([]string{"value"}, body)
	bounds := extractBoundaries([]string{"meta_key"}, condition)
	if len(bounds) != 1 || !bounds[0].nullSafe || bounds[0].collation != "utf8mb4_general_ci" {
		t.Fatalf("NULL-aware equality boundary = %#v", bounds)
	}
	if !sortedBoundariesCoverCondition([]string{"meta_key"}, condition, runtimeScanAccess(bounds)) {
		t.Fatal("non-NULL equal?? should be covered by its identical runtime boundary")
	}

	nullBody := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewSymbol("value"),
		scm.NewNil(),
	})
	nullCondition := buildProc([]string{"value"}, nullBody)
	nullBounds := extractBoundaries([]string{"meta_key"}, nullCondition)
	if sortedBoundariesCoverCondition([]string{"meta_key"}, nullCondition, runtimeScanAccess(nullBounds)) {
		t.Fatal("runtime NULL equal?? must retain its residual predicate")
	}
}

func TestSortedBoundariesDoNotCoverAfterRangeSuffix(t *testing.T) {
	condition := buildProc([]string{"row_number"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("<="), scm.NewSymbol("row_number"), scm.NewInt(1),
	}))
	access := runtimeScanAccess(analyzedBoundaries{
		{col: "ID", matcher: RangeMatcher, upper: scm.NewInt(2), upperInclusive: true},
		{col: "row_number", matcher: RangeMatcher, upper: scm.NewInt(1), upperInclusive: true},
	})
	if sortedBoundariesCoverCondition([]string{"row_number"}, condition, access) {
		t.Fatal("a boundary after the first range dimension is not enforced by the index prefix")
	}
}

func TestCoveredScanAccessSuppressesReadResiduals(t *testing.T) {
	plannerAccess := scanAccess{plannerFilterCovered: true}
	if !scanAccessCoversResidual(plannerAccess) {
		t.Fatal("planner coverage should suppress read residuals, including autocommit")
	}
	if !scanAccessCoversResidual(coveredRuntimeScanAccess(nil)) {
		t.Fatal("mandatory internal boundaries should remain unconditionally covered")
	}
}

func TestBoundaryConstantThroughCapturedCallable(t *testing.T) {
	dictionary := scm.NewFastDictValue(1)
	dictionary.Set(scm.NewString("id"), scm.NewInt(424), nil)
	lookup := scm.NewFastDict(dictionary)
	outerEnv := &scm.Env{VarsNumbered: []scm.Scmer{lookup}, Outer: &scm.Globalenv}
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewNthLocalVar(0),
		scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("outer"),
				scm.NewInt(1),
				scm.NewNthLocalVar(0),
			}),
			scm.NewString("id"),
		}),
	})
	condition := scm.NewProcStruct(scm.Proc{
		Params:       scm.NewSlice([]scm.Scmer{scm.NewSymbol("id")}),
		Body:         body,
		En:           outerEnv,
		NumVars:      1,
		NumberedOnly: true,
	})

	bounds := extractBoundaries([]string{"ID"}, condition)
	if len(bounds) != 1 || bounds[0].col != "ID" || bounds[0].matcher != EqualMatcher || bounds[0].lower.Int() != 424 {
		t.Fatalf("captured callable boundary = %#v, want ID = 424", bounds)
	}
}

func TestBoundaryConstantThroughJITInlineCapture(t *testing.T) {
	dictionary := scm.NewFastDictValue(1)
	dictionary.Set(scm.NewString("id"), scm.NewInt(424), nil)
	factory := scm.EvalAllJIT(t.Name(), `(lambda (lookup)
		(lambda (id) (equal?? id (lookup "id"))))`, &scm.Globalenv)
	condition := scm.Apply(factory, scm.NewFastDict(dictionary))
	if condition.Proc().Compiled == nil {
		t.Skip("requires GOEXPERIMENT=jit")
	}

	base, captures := condition.Proc().JITCapturedLocals()
	if base != 1 || len(captures) != 1 {
		t.Fatalf("JIT captures = base %d, count %d; want base 1, count 1", base, len(captures))
	}
	bounds := extractBoundaries([]string{"ID"}, condition)
	if len(bounds) != 1 || bounds[0].col != "ID" || bounds[0].matcher != EqualMatcher || bounds[0].lower.Int() != 424 {
		t.Fatalf("JIT captured callable boundary = %#v, want ID = 424", bounds)
	}
}

func TestComputedBoundaryThroughCapturedCallable(t *testing.T) {
	dictionary := scm.NewFastDictValue(2)
	dictionary.Set(scm.NewString("offset"), scm.NewInt(1), nil)
	dictionary.Set(scm.NewString("value"), scm.NewInt(18), nil)
	lookup := scm.NewFastDict(dictionary)
	outerEnv := &scm.Env{VarsNumbered: []scm.Scmer{lookup}, Outer: &scm.Globalenv}
	captured := func(key string) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{
				scm.NewSymbol("outer"),
				scm.NewInt(1),
				scm.NewNthLocalVar(0),
			}),
			scm.NewString(key),
		})
	}
	computed := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("+"),
		scm.NewNthLocalVar(0),
		captured("offset"),
	})
	condition := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("number")}),
		Body: scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("equal??"),
			computed,
			captured("value"),
		}),
		En:           outerEnv,
		NumVars:      1,
		NumberedOnly: true,
	})

	bounds := extractBoundaries([]string{"number"}, condition)
	if len(bounds) != 1 || bounds[0].matcher != EqualMatcher || bounds[0].lower.Int() != 18 {
		t.Fatalf("captured computed boundary = %#v, want computed value = 18", bounds)
	}
	if bounds[0].col != ".(+ number 1)" {
		t.Fatalf("computed column = %q, want stable materialized expression", bounds[0].col)
	}
	if bounds[0].mapFn.IsNil() || scm.Apply(bounds[0].mapFn, scm.NewInt(17)).Int() != 18 {
		t.Fatal("computed index mapper did not retain the materialized expression")
	}
}

func TestCapturedConstantDoesNotBecomeComputedColumn(t *testing.T) {
	outerEnv := &scm.Env{VarsNumbered: []scm.Scmer{scm.NewInt(1)}, Outer: &scm.Globalenv}
	captured := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("outer"),
		scm.NewInt(1),
		scm.NewNthLocalVar(0),
	})
	condition := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("number")}),
		Body: scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("equal??"),
			scm.NewInt(1),
			captured,
		}),
		En:           outerEnv,
		NumVars:      1,
		NumberedOnly: true,
	})

	if bounds := extractBoundaries([]string{"number"}, condition); len(bounds) != 0 {
		t.Fatalf("captured constant boundary = %#v, want no computed column", bounds)
	}
}

func BenchmarkExtractBoundariesEqual(b *testing.B) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal?"),
		scm.NewSymbol("x"),
		scm.NewInt(42),
	})
	condition := buildProc([]string{"x"}, body)
	columns := []string{"id"}
	var storage [4]analyzedBoundary
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkBoundaries = extractBoundariesInto(storage[:0], columns, condition)
	}
}

func BenchmarkExtractBoundariesAnd(b *testing.B) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("and"),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("equal?"),
			scm.NewSymbol("tenant"),
			scm.NewInt(42),
		}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol(">="),
			scm.NewSymbol("created"),
			scm.NewInt(100),
		}),
	})
	condition := buildProc([]string{"tenant", "created"}, body)
	columns := []string{"tenant", "created"}
	var storage [4]analyzedBoundary
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchmarkBoundaries = extractBoundariesInto(storage[:0], columns, condition)
	}
}

func TestSimpleAndBoundariesReuseCallerStorage(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("and"),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("equal?"),
			scm.NewSymbol("tenant"),
			scm.NewInt(42),
		}),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol(">="),
			scm.NewSymbol("created"),
			scm.NewInt(100),
		}),
	})
	condition := buildProc([]string{"tenant", "created"}, body)
	columns := []string{"tenant_id", "created_at"}
	var storage [4]analyzedBoundary

	got := extractBoundariesInto(storage[:0], columns, condition)
	if len(got) != 2 {
		t.Fatalf("simple AND boundaries = %d, want 2", len(got))
	}
	if &got[0] != &storage[0] {
		t.Fatal("simple AND did not reuse caller-owned boundary storage")
	}
	if got[0].col != "tenant_id" || got[0].matcher != EqualMatcher || got[0].lower.Int() != 42 {
		t.Fatalf("unexpected equality boundary: %#v", got[0])
	}
	if got[1].col != "created_at" || got[1].matcher != RangeMatcher || got[1].lower.Int() != 100 || !got[1].lowerInclusive {
		t.Fatalf("unexpected range boundary: %#v", got[1])
	}

	allocs := testing.AllocsPerRun(1000, func() {
		benchmarkBoundaries = extractBoundariesInto(storage[:0], columns, condition)
	})
	if allocs != 0 {
		t.Fatalf("simple AND extraction allocated %.2f times per run, want 0", allocs)
	}
}

// buildProc constructs a Proc with the given param names and body AST.
func buildProc(params []string, body scm.Scmer) scm.Scmer {
	paramSlice := make([]scm.Scmer, len(params))
	for i, p := range params {
		paramSlice[i] = scm.NewSymbol(p)
	}
	return scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice(paramSlice),
		Body:   body,
		En:     &scm.Env{Vars: make(scm.Vars)},
	})
}

// TestBoundaryEqual verifies that equal? produces EqualMatcher.
func TestBoundaryEqual(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal?"),
		scm.NewSymbol("x"),
		scm.NewString("hello"),
	})
	cond := buildProc([]string{"x"}, body)
	bounds := extractBoundaries([]string{"name"}, cond)
	if len(bounds) != 1 {
		t.Fatalf("expected 1 boundary, got %d", len(bounds))
	}
	if bounds[0].matcher.Kind() != "equal" {
		t.Errorf("expected equal matcher, got %q", bounds[0].matcher.Kind())
	}
	if bounds[0].col != "name" {
		t.Errorf("expected col 'name', got %q", bounds[0].col)
	}
	if bounds[0].lower.String() != "hello" {
		t.Errorf("expected lower 'hello', got %v", bounds[0].lower)
	}
}

func TestBoundaryEqualResolvesNestedOuterNumberedVar(t *testing.T) {
	root := &scm.Env{Vars: make(scm.Vars), VarsNumbered: []scm.Scmer{scm.NewInt(33)}}
	middle := &scm.Env{Vars: make(scm.Vars), VarsNumbered: []scm.Scmer{scm.NewInt(22)}, Outer: root}
	immediate := &scm.Env{Vars: make(scm.Vars), VarsNumbered: []scm.Scmer{scm.NewInt(11)}, Outer: middle}
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewNthLocalVar(0),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("outer"),
			scm.NewInt(3),
			scm.NewNthLocalVar(0),
		}),
	})
	cond := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("key")}),
		Body:   body,
		En:     immediate,
	})

	bounds := extractBoundaries([]string{"k0"}, cond)
	if len(bounds) != 1 {
		t.Fatalf("expected nested outer key to produce one boundary, got %d", len(bounds))
	}
	if bounds[0].col != "k0" || bounds[0].matcher.Kind() != "equal" {
		t.Fatalf("unexpected nested outer boundary: %#v", bounds[0])
	}
	if got := scm.ToInt(bounds[0].lower); got != 33 {
		t.Fatalf("nested outer boundary = %d, want 33", got)
	}
}

func TestBoundaryEqualMissingOuterFrameIsNotExtracted(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		scm.NewNthLocalVar(0),
		scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("outer"),
			scm.NewInt(2),
			scm.NewNthLocalVar(0),
		}),
	})
	cond := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("key")}),
		Body:   body,
		En:     &scm.Env{Vars: make(scm.Vars)},
	})

	if bounds := extractBoundaries([]string{"k0"}, cond); len(bounds) != 0 {
		t.Fatalf("missing outer frame produced boundaries: %#v", bounds)
	}
}

// TestBoundaryRange verifies that < produces RangeMatcher.
func TestBoundaryRange(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("<"),
		scm.NewSymbol("x"),
		scm.NewInt(100),
	})
	cond := buildProc([]string{"x"}, body)
	bounds := extractBoundaries([]string{"age"}, cond)
	if len(bounds) != 1 {
		t.Fatalf("expected 1 boundary, got %d", len(bounds))
	}
	if bounds[0].matcher.Kind() != "range" {
		t.Errorf("expected range matcher, got %q", bounds[0].matcher.Kind())
	}
}

func TestComputedBoundaryRejectsQueryBinding(t *testing.T) {
	jsonValue := scm.Globalenv.Vars[scm.Symbol("json_value")]
	if declaration := scm.DeclarationForValue(jsonValue); declaration == nil || !declaration.IsFoldable() {
		t.Fatal("json_value must expose Const metadata through DeclarationForValue")
	}
	path := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("session"),
		scm.NewString("v1"),
	})
	extraction := scm.NewSlice([]scm.Scmer{
		jsonValue,
		scm.NewSymbol("payload"),
		path,
		scm.NewString("UNSIGNED"),
	})
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"),
		extraction,
		scm.NewInt(17),
	})
	condition := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("payload")}),
		Body:   body,
		En:     &scm.Globalenv,
	})

	bounds := extractBoundaries([]string{"payload"}, condition)
	if len(bounds) != 0 {
		t.Fatalf("query-bound expression produced a shared computed index: %#v", bounds)
	}
}

func TestComputedBoundaryRejectsNonConstDeclaredCall(t *testing.T) {
	params := []scm.Scmer{scm.NewSymbol("payload")}
	expression := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("concat"),
		scm.NewSymbol("payload"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("uuid")}),
	})
	if isRawDataset(params, expression) {
		t.Fatal("row expression containing non-Const uuid call must not be indexable")
	}
}

func TestParameterizedBooleanFallbackDoesNotCreateVariantIndex(t *testing.T) {
	params := scm.NewSlice([]scm.Scmer{scm.NewSymbol("id")})
	values := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("list"),
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("session"), scm.NewString("v1")}),
	})
	body := scm.NewSlice([]scm.Scmer{
		scm.Globalenv.Vars[scm.Symbol("sql_in")],
		values,
		scm.NewSymbol("id"),
	})
	condition := scm.NewProcStruct(scm.Proc{Params: params, Body: body, En: &scm.Globalenv})

	if bounds := extractBoundaries([]string{"id"}, condition); len(bounds) != 0 {
		t.Fatalf("parameterized boolean fallback produced computed bounds: %#v", bounds)
	}
}

func TestComputedProcedureRejectsImplicitSessionRead(t *testing.T) {
	read := scm.NewSlice([]scm.Scmer{scm.NewSymbol("session"), scm.NewString("v1")})
	proc := scm.NewProcStruct(scm.Proc{
		Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("value")}),
		Body:   scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewSymbol("value"), read}),
		En:     &scm.Globalenv,
	})

	if !hasImplicitComputeContext(proc) {
		t.Fatal("implicit session read was accepted by a shared computed procedure")
	}
}

func TestScanBufferSizeUsesSmallBufferOnlyForBoundUniqueKey(t *testing.T) {
	tbl := &table{Unique: []uniqueKey{{Id: "PRIMARY", Cols: []string{"tenant_id", "id"}}}}
	point := func(col string, value scm.Scmer) analyzedBoundary {
		return analyzedBoundary{
			col: col, matcher: EqualMatcher,
			lower: value, lowerInclusive: true,
			upper: value, upperInclusive: true,
		}
	}

	if got := tbl.scanBufferSize(runtimeScanAccess(analyzedBoundaries{point("tenant_id", scm.NewInt(9)), point("id", scm.NewInt(42))})); got != uniquePointScanBufferSize {
		t.Fatalf("fully bound unique key buffer = %d, want %d", got, uniquePointScanBufferSize)
	}
	if got := tbl.scanBufferSize(runtimeScanAccess(analyzedBoundaries{point("id", scm.NewInt(42))})); got != defaultScanBufferSize {
		t.Fatalf("partially bound unique key buffer = %d, want %d", got, defaultScanBufferSize)
	}
	if got := tbl.scanBufferSize(runtimeScanAccess(analyzedBoundaries{point("tenant_id", scm.NewInt(9)), point("id", scm.NewNil())})); got != defaultScanBufferSize {
		t.Fatalf("NULL unique key buffer = %d, want %d", got, defaultScanBufferSize)
	}
	rangeBoundary := point("id", scm.NewInt(42))
	rangeBoundary.matcher = RangeMatcher
	if got := tbl.scanBufferSize(runtimeScanAccess(analyzedBoundaries{point("tenant_id", scm.NewInt(9)), rangeBoundary})); got != defaultScanBufferSize {
		t.Fatalf("range-bound unique key buffer = %d, want %d", got, defaultScanBufferSize)
	}
}

func TestWidenDistinctEqualityPointsProducesRange(t *testing.T) {
	left := analyzedBoundaries{{
		col: "actor_id", matcher: EqualMatcher,
		lower: scm.NewInt(7), lowerInclusive: true,
		upper: scm.NewInt(7), upperInclusive: true,
	}}
	right := analyzedBoundaries{{
		col: "actor_id", matcher: EqualMatcher,
		lower: scm.NewInt(8), lowerInclusive: true,
		upper: scm.NewInt(8), upperInclusive: true,
	}}

	got := widenBounds(left, right)
	if len(got) != 1 {
		t.Fatalf("expected one widened boundary, got %d", len(got))
	}
	if got[0].matcher.Kind() != "range" {
		t.Fatalf("widened matcher = %q, want range", got[0].matcher.Kind())
	}
	if got[0].lower.String() != "7" || got[0].upper.String() != "8" {
		t.Fatalf("widened bounds = [%v..%v], want [7..8]", got[0].lower, got[0].upper)
	}
}

func TestWidenNullAndValueEqualityPointsProducesRange(t *testing.T) {
	left := analyzedBoundaries{{
		col: "actor_id", matcher: EqualMatcher,
		lower: scm.NewNil(), lowerInclusive: true,
		upper: scm.NewNil(), upperInclusive: true,
	}}
	right := analyzedBoundaries{{
		col: "actor_id", matcher: EqualMatcher,
		lower: scm.NewInt(8), lowerInclusive: true,
		upper: scm.NewInt(8), upperInclusive: true,
	}}

	got := widenBounds(left, right)
	if len(got) != 1 {
		t.Fatalf("expected one widened boundary, got %d", len(got))
	}
	if got[0].matcher.Kind() != "range" {
		t.Fatalf("NULL/value widened matcher = %q, want range", got[0].matcher.Kind())
	}
	if !got[0].lower.IsNil() || got[0].upper.Int() != 8 {
		t.Fatalf("NULL/value widened bounds = [%v,%v], want [NULL,8]", got[0].lower, got[0].upper)
	}
	if !got[0].lowerInclusive || !got[0].upperInclusive {
		t.Fatal("NULL/value widened bounds must include both original points")
	}
}

func TestEffectiveBoundaryInclusivenessUsesIndexedRange(t *testing.T) {
	bounds := analyzedBoundaries{
		{col: "discount", matcher: RangeMatcher, lowerInclusive: true, upperInclusive: true},
		{col: "quantity", matcher: RangeMatcher, lowerInclusive: false, upperInclusive: false},
	}
	access := runtimeScanAccess(bounds)
	indexBounds := newScanIndexBounds(access)
	lowerInclusive, upperInclusive := effectiveBoundaryInclusiveness(access, &indexBounds)
	if !lowerInclusive || !upperInclusive {
		t.Fatalf("effective boundary inclusiveness = (%t, %t), want (true, true)", lowerInclusive, upperInclusive)
	}
}

// TestBoundaryLikePrefixIsRange verifies that prefix LIKE "foo%" becomes RangeMatcher.
func TestBoundaryLikePrefixIsRange(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("strlike"),
		scm.NewSymbol("x"),
		scm.NewString("foo%"),
		scm.NewString("utf8mb4_bin"),
	})
	cond := buildProc([]string{"x"}, body)
	bounds := extractBoundaries([]string{"name"}, cond)
	if len(bounds) != 1 {
		t.Fatalf("expected 1 boundary, got %d", len(bounds))
	}
	if bounds[0].matcher.Kind() != "range" {
		t.Errorf("expected range matcher for prefix LIKE, got %q", bounds[0].matcher.Kind())
	}
}

// TestBoundaryLikeNonPrefix verifies that "%Klaus%" produces LikeMatcher.
func TestBoundaryLikeNonPrefix(t *testing.T) {
	body := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("strlike"),
		scm.NewSymbol("x"),
		scm.NewString("%Klaus%"),
	})
	cond := buildProc([]string{"x"}, body)
	bounds := extractBoundaries([]string{"name"}, cond)
	if len(bounds) != 1 {
		t.Fatalf("expected 1 boundary, got %d", len(bounds))
	}
	if bounds[0].matcher.Kind() != "like" {
		t.Errorf("expected like matcher, got %q", bounds[0].matcher.Kind())
	}
	if !bounds[0].matcher.IsPointLike() {
		t.Error("LIKE matcher should be point-like")
	}
	if bounds[0].matcher.IsSorted() {
		t.Error("LIKE matcher should not be sorted")
	}
}

func TestRecSetFilterBoundariesKeepLikeAndMembershipHooks(t *testing.T) {
	owner := &recSet{}
	schema := scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerScan, 0, -1),
		newScanBoundarySpec("search", LikeMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false),
	})
	access := recSetScanAccess(owner, schema, []scm.Scmer{scm.NewString("%needle%")})
	if access.len() != 2 {
		t.Fatalf("combined RecSet/LIKE boundaries = %d, want 2", access.len())
	}
	if access.boundaryAnalyzer(0) != LikeMatcher || access.boundaryAnalyzer(1) != RecSetMatcher {
		t.Fatalf("combined matcher order = (%s, %s), want (like, recset)",
			access.boundaryAnalyzer(0).Kind(), access.boundaryAnalyzer(1).Kind())
	}
	if !access.boundValue(1, false).IsCustom(TagRecSet) || RecSetFromScmer(access.boundValue(1, false)) != owner {
		t.Fatal("RecSet boundary did not retain the exact input membership")
	}
}

// TestMatcherIsPointLike verifies IsPointLike for all matcher types.
func TestMatcherIsPointLike(t *testing.T) {
	if !EqualMatcher.IsPointLike() {
		t.Error("EqualMatcher should be point-like")
	}
	if !LikeMatcher.IsPointLike() {
		t.Error("LikeMatcher should be point-like")
	}
	if RangeMatcher.IsPointLike() {
		t.Error("RangeMatcher should not be point-like")
	}
}

// TestMatcherIsSorted verifies IsSorted for all matcher types.
func TestMatcherIsSorted(t *testing.T) {
	if !EqualMatcher.IsSorted() {
		t.Error("EqualMatcher should be sorted")
	}
	if !RangeMatcher.IsSorted() {
		t.Error("RangeMatcher should be sorted")
	}
	if LikeMatcher.IsSorted() {
		t.Error("LikeMatcher should not be sorted")
	}
}

// TestRowWithinBoundsEqual verifies sorted (equal) column matching via lower/upper.
func TestRowWithinBoundsEqual(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"id"}, ColMatchers: []IndexAnalyzer{EqualMatcher}}
	access := runtimeScanAccess(analyzedBoundaries{{col: "id", matcher: EqualMatcher, lower: scm.NewInt(5), upper: scm.NewInt(5)}})
	indexBounds := newScanIndexBounds(access)

	inRange, _ := idx.rowWithinBounds(access, &indexBounds, 1, 0, 1, 0, true, true, func(i int) scm.Scmer { return scm.NewInt(5) })
	if !inRange {
		t.Error("expected match for equal value")
	}
	inRange, beyond := idx.rowWithinBounds(access, &indexBounds, 1, 0, 1, 0, true, true, func(i int) scm.Scmer { return scm.NewInt(10) })
	if inRange {
		t.Error("expected no match for different value")
	}
	if !beyond {
		t.Error("expected beyond=true for value > equal point")
	}
}

// TestRowWithinBoundsLike verifies that LIKE columns are skipped in rowWithinBounds.
func TestRowWithinBoundsLike(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"name"}, ColMatchers: []IndexAnalyzer{LikeMatcher}}
	access := runtimeScanAccess(analyzedBoundaries{{col: "name", matcher: LikeMatcher, lower: scm.NewString("%Klaus%"), upper: scm.NewString("%Klaus%")}})

	// rowWithinBounds skips non-sorted columns entirely
	indexBounds := newScanIndexBounds(access)
	inRange, _ := idx.rowWithinBounds(access, &indexBounds, 1, -1, 0, 0, true, true, func(i int) scm.Scmer { return scm.NewString("anything") })
	if !inRange {
		t.Error("expected inRange=true (LIKE skipped in rowWithinBounds)")
	}
}

// Ordering-only keys carry no restriction and must not read row values.
func TestRowWithinBoundsUnboundedDoesNotRead(t *testing.T) {
	for _, width := range []int{1, 65} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			cols := make([]string, width)
			boundaries := make(analyzedBoundaries, width)
			for i := range cols {
				cols[i] = fmt.Sprint(i)
				boundaries[i] = analyzedBoundary{col: cols[i], matcher: RangeMatcher}
			}
			idx := &StorageIndex{Cols: cols}
			access := runtimeScanAccess(boundaries)
			indexBounds := newScanIndexBounds(access)
			_, last, sorted, unbounded := idx.boundKernel(access, width)
			if last != -1 {
				t.Fatalf("ordering-only index has a constrained slot %d", last)
			}
			inRange, beyond := idx.rowWithinBounds(access, &indexBounds, width, last, sorted, unbounded, true, true, func(i int) scm.Scmer {
				t.Errorf("unbounded column %d was read", i)
				return scm.NewNil()
			})
			if !inRange || beyond {
				t.Fatalf("unbounded row = (%v,%v), want (true,false)", inRange, beyond)
			}
		})
	}
}

// A real constraint past the mask width must still prevent a full-range scan.
func TestSortedConstraintBeyondMask(t *testing.T) {
	const width = 65
	cols := make([]string, width)
	boundaries := make(analyzedBoundaries, width)
	for i := range cols {
		cols[i] = fmt.Sprint(i)
		boundaries[i] = analyzedBoundary{col: cols[i], matcher: EqualMatcher, lower: scm.NewInt(1), upper: scm.NewInt(1)}
	}
	boundaries[width-1] = analyzedBoundary{col: cols[width-1], matcher: RangeMatcher, lower: scm.NewInt(5)}
	idx := &StorageIndex{Cols: cols}
	access := runtimeScanAccess(boundaries)
	limits := newScanIndexBounds(access)
	if limits.len() != width {
		t.Fatalf("usable index width = %d, want %d", limits.len(), width)
	}
	_, last, sorted, unbounded := idx.boundKernel(access, limits.len())
	if last != width-1 {
		t.Fatalf("last constrained slot = %d, want %d", last, width-1)
	}
	for _, value := range []int64{4, 5, 6} {
		inRange, beyond := idx.rowWithinBounds(access, &limits, width, last, sorted, unbounded, true, true, func(i int) scm.Scmer {
			if i != width-1 {
				return scm.NewInt(1)
			}
			return scm.NewInt(value)
		})
		if inRange != (value >= 5) || beyond {
			t.Errorf("value %d: inRange=%v, beyond=%v", value, inRange, beyond)
		}
	}
}

func TestRowWithinBoundsRangeEndpoints(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"restricted"}}
	access := runtimeScanAccess(analyzedBoundaries{
		{col: "restricted", matcher: RangeMatcher, lower: scm.NewInt(5), upper: scm.NewInt(10)},
	})
	indexBounds := newScanIndexBounds(access)
	_, last, sorted, unbounded := idx.boundKernel(access, 1)
	for _, tc := range []struct {
		value           int64
		inclusive       bool
		inRange, beyond bool
	}{
		{4, true, false, false}, {5, true, true, false},
		{5, false, false, false}, {7, false, true, false},
		{10, true, true, false}, {10, false, false, true},
		{11, true, false, true},
	} {
		reads := 0
		inRange, beyond := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded, tc.inclusive, tc.inclusive, func(i int) scm.Scmer {
			if i != 0 {
				t.Fatalf("unexpected range column %d", i)
			}
			reads++
			return scm.NewInt(tc.value)
		})
		if inRange != tc.inRange || beyond != tc.beyond || reads != 1 {
			t.Errorf("value %d inclusive %v = (%v,%v), %d reads", tc.value, tc.inclusive, inRange, beyond, reads)
		}
	}
}

func TestRowWithinBoundsNullPointStillReads(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"point"}}
	access := runtimeScanAccess(analyzedBoundaries{{col: "point", matcher: EqualMatcher, nullSafe: true}})
	indexBounds := newScanIndexBounds(access)
	_, last, sorted, unbounded := idx.boundKernel(access, 1)
	for _, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(1)} {
		reads := 0
		inRange, _ := idx.rowWithinBounds(access, &indexBounds, 1, last, sorted, unbounded, true, true, func(i int) scm.Scmer {
			reads++
			return value
		})
		if inRange != value.IsNil() || reads != 1 {
			t.Errorf("NULL point against %v: inRange=%v, reads=%d", value, inRange, reads)
		}
	}
}

// TestMatcherKindEqual verifies index deduplication by kind.
func TestMatcherKindEqual(t *testing.T) {
	if !matcherKindEqual(EqualMatcher, EqualMatcher) {
		t.Error("same matcher should be kind-equal")
	}
	if matcherKindEqual(EqualMatcher, LikeMatcher) {
		t.Error("different matchers should not be kind-equal")
	}
	if matcherKindEqual(RangeMatcher, LikeMatcher) {
		t.Error("range and like should not be kind-equal")
	}
}

func TestSortedIndexMatchersAreInterchangeable(t *testing.T) {
	for _, query := range []IndexAnalyzer{EqualMatcher, RangeMatcher} {
		for _, indexed := range []IndexAnalyzer{nil, EqualMatcher, RangeMatcher} {
			if !indexMatcherCompatible(query, indexed) {
				t.Fatalf("query matcher %v did not accept sorted index matcher %v", query, indexed)
			}
		}
		if indexMatcherCompatible(query, LikeMatcher) {
			t.Fatalf("query matcher %v accepted a custom LIKE index", query)
		}
	}
}

func TestEqualityPrefixRequiresActiveSortedIndex(t *testing.T) {
	idx := &StorageIndex{Cols: []string{"a", "b"}}
	shard := &storageShard{Indexes: []*StorageIndex{idx}}

	if shard.hasEqualityIndexPrefix(nil, []string{"a"}) {
		t.Fatal("inactive sorted index must not select the sparse RecSet lookup path")
	}
	idx.baseState = new(storageIndexState)
	idx.baseState.active = true
	if !shard.hasEqualityIndexPrefix(nil, []string{"a"}) {
		t.Fatal("active sorted compound index must cover its equality prefix")
	}
	idx.ColMatchers = []IndexAnalyzer{LikeMatcher, nil}
	if shard.hasEqualityIndexPrefix(nil, []string{"a"}) {
		t.Fatal("custom analyzer index must not cover an equality prefix")
	}
}

func TestSnapshotDropsLegacySortedMatcherMetadata(t *testing.T) {
	legacy := &StorageIndex{
		Cols:        []string{"status", "id"},
		ColMatchers: []IndexAnalyzer{EqualMatcher, RangeMatcher},
	}
	snapshot := snapshotIndexesForRebuild([]*StorageIndex{legacy}, 0.9)
	if len(snapshot) != 1 {
		t.Fatalf("snapshot count = %d, want 1", len(snapshot))
	}
	if len(snapshot[0].ColMatchers) != 0 {
		t.Fatalf("snapshot retained sorted matcher metadata: %#v", snapshot[0].ColMatchers)
	}
}

// Exact probes must preserve BIGINT identity even when adjacent values have
// the same float64 representation, and must not mutate the bound value list.
func TestInIndexCandidatesPrecisionAndImmutableBinding(t *testing.T) {
	if InMatcher.IsSorted() || InMatcher.IsPointLike() {
		t.Fatal("multi-value membership must not imply one constant ordered key")
	}
	values := []scm.Scmer{scm.NewInt(9007199254740993), scm.NewNil(), scm.NewInt(2), scm.NewInt(9007199254740992), scm.NewInt(2)}
	reader := ColumnReaderFunc(func(id uint32) scm.Scmer { return values[id] })
	hook := InMatcher.Deploy(IndexDeployContext{MainCount: uint32(len(values)), Column: reader}, true)
	source, ok := hook.(IndexCandidateSource)
	if !ok {
		t.Fatal("integer column did not deploy a candidate source")
	}
	bound := []scm.Scmer{scm.NewInt(9007199254740993), scm.NewInt(2), scm.NewInt(9007199254740992), scm.NewInt(2), scm.NewNil()}
	original := append([]scm.Scmer(nil), bound...)
	iterator := source.BindCandidates(scm.NewSlice(bound), reader, 10000)
	if iterator == nil {
		t.Fatal("small IN list declined candidate enumeration")
	}
	var ids []uint32
	buf := make([]uint32, 2)
	for {
		count := iterator(buf)
		if count == 0 {
			break
		}
		ids = append(ids, buf[:count]...)
	}
	if len(ids) != 4 {
		t.Fatalf("candidate IDs = %v, want four distinct matching rows", ids)
	}
	seen := make(map[uint32]bool)
	for _, id := range ids {
		if seen[id] || id == 1 {
			t.Fatalf("duplicate or NULL candidate in %v", ids)
		}
		seen[id] = true
	}
	for i := range bound {
		if bound[i] != original[i] {
			t.Fatalf("binding was modified at %d", i)
		}
	}
	// A stopped consumer simply does not pull again; a fresh cursor gives one
	// requested row without materializing the complete candidate result.
	one := make([]uint32, 1)
	if source.BindCandidates(scm.NewSlice(bound), reader, 10000)(one) != 1 || one[0] != 0 {
		t.Fatalf("first pull = %v, want original first bound value's row", one)
	}
	if source.BindCandidates(scm.NewSlice([]scm.Scmer{scm.NewString("2")}), reader, 10000) != nil {
		t.Fatal("string SQL coercion must decline exact integer probes")
	}
	if source.BindCandidates(scm.NewSlice(bound), reader, 1) != nil {
		t.Fatal("probe work did not respect small index span")
	}
}

func TestInIndexCandidatesExactIntegralFloats(t *testing.T) {
	reader := ColumnReaderFunc(func(id uint32) scm.Scmer { return scm.NewFloat(float64(id)) })
	hook := InMatcher.Deploy(IndexDeployContext{MainCount: 1024, Column: reader}, true)
	source, ok := hook.(IndexCandidateSource)
	if !ok {
		t.Fatal("StorageSeq-style integral floats declined deployment")
	}
	iterator := source.BindCandidates(scm.NewSlice([]scm.Scmer{scm.NewFloat(900), scm.NewInt(2), scm.NewFloat(2)}), reader, 1024)
	if iterator == nil {
		t.Fatal("exact mixed integer representations declined probes")
	}
	var ids []uint32
	buf := make([]uint32, 4)
	for {
		count := iterator(buf)
		if count == 0 {
			break
		}
		ids = append(ids, buf[:count]...)
	}
	if len(ids) != 2 || ids[0] != 900 || ids[1] != 2 {
		t.Fatalf("candidates = %v", ids)
	}
	for _, value := range []scm.Scmer{scm.NewFloat(2.5), scm.NewFloat(9007199254740992)} {
		if source.BindCandidates(scm.NewSlice([]scm.Scmer{value}), reader, 1024) != nil {
			t.Fatalf("unsafe integer representation admitted: %v", value)
		}
	}
}

func TestComputedBoundaryMaterializesArrayAsData(t *testing.T) {
	for _, values := range [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(3)},
		{scm.NewInt(2), scm.NewInt(4), scm.NewNil()},
	} {
		dictionary := scm.NewFastDictValue(1)
		dictionary.Set(scm.NewString("values"), scm.NewSlice(values), nil)
		outerEnv := &scm.Env{VarsNumbered: []scm.Scmer{scm.NewFastDict(dictionary)}, Outer: &scm.Globalenv}
		lookup := scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("outer"), scm.NewInt(1), scm.NewNthLocalVar(0)}),
			scm.NewString("values"),
		})
		mapper := scm.NewProcStruct(scm.Proc{
			Params: scm.NewSlice([]scm.Scmer{scm.NewSymbol("id")}),
			Body:   scm.NewSlice([]scm.Scmer{scm.NewSymbol("sql_in"), lookup, scm.NewSymbol("id")}),
			En:     outerEnv,
		})
		compiled := compileComputedScanIndex(mapper, []string{"id"}).Slice()
		for _, id := range []int64{1, 2, 3, 4, 5} {
			got := scm.Apply(compiled[1], scm.NewInt(id))
			want := scm.Apply(scm.Globalenv.Vars[scm.Symbol("sql_in")], scm.NewSlice(values), scm.NewInt(id))
			if !scm.Equal(got, want) {
				t.Fatalf("computed IN(%v, %d) = %s, want %s", values, id, scm.String(got), scm.String(want))
			}
		}
	}
}

func TestPreparedCoveredPredicateStillChecksMutationsAndNulls(t *testing.T) {
	falseCondition := buildProc([]string{"value"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("<"), scm.NewSymbol("value"), scm.NewInt(4),
	}))
	falseCondition.Proc().En = &scm.Globalenv
	covered := scanAccess{plannerFilterCovered: true}
	_, readCovered := prepareScanCondition([]string{"ID"}, falseCondition, covered, false)
	if !readCovered {
		t.Fatal("complete read proof was not consumed")
	}
	mutation, mutationCovered := prepareScanCondition([]string{"ID"}, falseCondition, covered, true)
	if mutationCovered || mutation.Call([]scm.Scmer{scm.NewInt(8)}).Bool() {
		t.Fatal("a historical read proof suppressed the visible mutation predicate")
	}
	condition := buildProc([]string{"value"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal??"), scm.NewSymbol("value"), scm.NewNil(),
	}))
	condition.Proc().En = &scm.Globalenv
	access := runtimeScanAccess(extractBoundaries([]string{"ID"}, condition))
	program, coveredNull := prepareScanCondition([]string{"ID"}, condition, access, false)
	if coveredNull {
		t.Fatal("a widened NULL bound suppressed its residual check")
	}
	for _, value := range []scm.Scmer{scm.NewNil(), scm.NewInt(0)} {
		got, want := program.Call([]scm.Scmer{value}), scm.Apply(condition, value)
		if !scm.Equal(got, want) {
			t.Fatalf("residual NULL comparison returned %s, want %s", scm.String(got), scm.String(want))
		}
	}
}

func TestScanAccessKeepsValuesWithTheirBoundarySegments(t *testing.T) {
	schema, values := testEqualScanAccess("base", scm.NewInt(1))
	access, ok := scanAccessFromScheme(schema, values, nil)
	if !ok {
		t.Fatal("invalid compiled access")
	}
	segment := func(name string, value int64) scanAccessSegment {
		item, slots := testEqualScanAccess(name, scm.NewInt(value))
		return scanAccessSegment{items: item.Slice()[scanAccessSchemaHeaderSize:], values: slots}
	}
	// Every segment addresses its own slot zero.
	wantValue := map[string]int64{"base": 1, "inserted": 2, "suffix": 3, "extra": 4}
	check := func(want ...string) {
		t.Helper()
		if access.len() != len(want) {
			t.Fatalf("got %d boundaries for %q", access.len(), want)
		}
		for i, name := range want {
			box, slots := access.boundaryParts(i)
			if box.column != name || slots[box.lowerSlot].Int() != wantValue[name] {
				t.Fatalf("wrong column or operand at position %d in %q", i, want)
			}
		}
	}
	check("base")
	r := access.ensureRuntime()
	r.suffix = segment("suffix", 3)
	r.extra = segment("extra", 4)
	check("base", "suffix", "extra")
	r.inserted = segment("inserted", 2)
	check("inserted", "base", "suffix", "extra")
	r.insertAt = 1
	check("base", "inserted", "suffix", "extra")
}
