/*
Copyright (C) 2026  Carl-Philip Haensch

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
	"slices"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func serialTestCallable(value scm.Scmer) func(...scm.Scmer) scm.Scmer {
	return scanSortDirections([]scm.Scmer{value})[0]
}

func persistableTestOrder(reverse bool) (scm.Scmer, func(...scm.Scmer) scm.Scmer) {
	value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("collate")], scm.NewString("utf8mb4"), scm.NewBool(reverse))
	return value, serialTestCallable(value)
}

// The access descriptor is immutable data. Assert its complete native contract
// instead of the historical short spelling, which omitted its actual order.
func TestScanOrderOptimizerCompilesOrderIntoAccessSchema(t *testing.T) {
	Init(scm.Globalenv)
	expr := scm.Read(t.Name(), `(lambda (table_value)
		(scan_order nil table_value '() '() '() (lambda () true)
			'("rank") (list (collate "utf8mb4" false)) 0 0 10
			'("rank") (lambda (acc rank) rank) nil false nil '() nil))`, true)
	optimized := scm.Optimize(expr, &scm.Globalenv, nil)
	requireStaticRankOrderBoundary(t, optimized)
}

func TestScanOrderBatchAcceptOptimizerCompilesOrderIntoAccessSchema(t *testing.T) {
	Init(scm.Globalenv)
	expr := scm.Read(t.Name(), `(lambda (table_value)
		(scan_order_batch_accept nil table_value '() '()
			(lambda (input) input) '("rank") (list (collate "utf8mb4" false)) 0 0 10
			'("rank") (lambda (acc rank) rank) nil false nil))`, true)
	optimized := scm.Optimize(expr, &scm.Globalenv, nil)
	requireStaticRankOrderBoundary(t, optimized)
}

func TestExtendBoundariesRejectsPartiallyCoveredOrder(t *testing.T) {
	lookupSort := buildProc([]string{"foreign_id", "$tx"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("nested_lookup"),
		scm.NewSymbol("foreign_id"),
		scm.NewSymbol("$tx"),
	}))
	original := analyzedBoundaries{{
		col: "tenant_id", matcher: EqualMatcher,
		lower: scm.NewInt(7), lowerInclusive: true,
		upper: scm.NewInt(7), upperInclusive: true,
	}}

	got, covered := extendBoundariesWithSortCols(original,
		[]scm.Scmer{lookupSort, scm.NewString("id")}, nil)

	if covered {
		t.Fatal("ORDER BY must not enable early LIMIT when its first key is not index-covered")
	}
	if len(got) != len(original) {
		t.Fatalf("partial ORDER BY coverage changed boundaries: got %d, want %d", len(got), len(original))
	}
}

func TestCompileScanOrderAccessStoresOrderInStaticSchema(t *testing.T) {
	directionValue, direction := persistableTestOrder(false)
	schemaExpr, valuesExpr, compiled := compileScanOrderAccess(
		scm.NewSlice(nil), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("static ORDER BY did not compile into scan access")
	}
	schema, ok := scanStaticListElements(schemaExpr)
	if !ok || len(schema) != scanAccessSchemaHeaderSize+1 {
		t.Fatalf("compiled schema has invalid shape: %s", scm.String(schemaExpr))
	}
	meta, valid := decodeScanAccessHeader(schema[0])
	if !valid || meta.count != 1 {
		t.Fatalf("compiled schema boundary count = %d, valid = %t", meta.count, valid)
	}
	boundary := ScanBoundaryFromScmer(schema[scanAccessSchemaHeaderSize])
	if boundary.ColumnName() != "rank" || boundary.Analyzer() != RangeMatcher || boundary.Order() == nil {
		t.Fatalf("compiled ORDER BY boundary = %#v", boundary)
	}
	if boundary.OrderMetadata() != orderRelationMeta(direction) {
		t.Fatalf("compiled order metadata = %q, want %q", boundary.OrderMetadata(), orderRelationMeta(direction))
	}
	values, ok := scanStaticListElements(valuesExpr)
	if !ok || len(values) != 0 {
		t.Fatalf("direct ORDER BY added runtime values: %s", scm.String(valuesExpr))
	}

	access, ok := scanAccessFromScheme(scm.NewSlice(schema), values, nil)
	if !ok {
		t.Fatal("compiled ORDER BY schema was rejected by runtime")
	}
	access, _ = extendScanAccessWithSortCols(access,
		[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{direction})
	if access.runtime != nil {
		t.Fatal("runtime rebuilt an ORDER BY segment already present in the static schema")
	}
}

func TestCompileScanOrderAccessKeepsUnpersistableOrderAtRuntime(t *testing.T) {
	directionValue, _ := integerOrder(false)
	schema := scm.NewSlice(nil)
	values := scm.NewSlice(nil)
	schemaExpr, valuesExpr, compiled := compileScanOrderAccess(
		schema, values,
		scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if compiled || schemaExpr != schema || valuesExpr != values {
		t.Fatalf("unpersistable callback order was compiled: schema=%s values=%s",
			scm.String(schemaExpr), scm.String(valuesExpr))
	}
}

func TestCompileScanOrderAccessPreservesPointPrefixAndRuntimeValues(t *testing.T) {
	directionValue, _ := persistableTestOrder(true)
	point := newScanBoundarySpec("tenant", EqualMatcher, 0, 0, true, true,
		"", false, -1, nil, nil, "", false)
	schema := scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerCoveredScan, 0, -1), point,
	})
	wantedTenant := scm.NewSymbol("wanted_tenant")
	values := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), wantedTenant})

	schemaExpr, valuesExpr, compiled := compileScanOrderAccess(
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), schema}), values,
		scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("point-prefix ORDER BY did not compile into scan access")
	}
	compiledSchema, _ := scanStaticListElements(schemaExpr)
	meta, valid := decodeScanAccessHeader(compiledSchema[0])
	if !valid || meta.count != 2 || meta.consumer != scanAccessConsumerCoveredScan {
		t.Fatalf("compiled point-prefix metadata = %#v, valid = %t", meta, valid)
	}
	if got := ScanBoundaryFromScmer(compiledSchema[1]).ColumnName(); got != "tenant" {
		t.Fatalf("first boundary = %q, want tenant", got)
	}
	if got := ScanBoundaryFromScmer(compiledSchema[2]).ColumnName(); got != "rank" {
		t.Fatalf("second boundary = %q, want rank", got)
	}
	compiledValues, ok := scanStaticListElements(valuesExpr)
	if !ok || len(compiledValues) != 1 || !compiledValues[0].SymbolEquals("wanted_tenant") {
		t.Fatalf("runtime values changed: %s", scm.String(valuesExpr))
	}
}

func TestCompileScanOrderAccessPreservesOptimizedLocalValuesExpression(t *testing.T) {
	directionValue, _ := persistableTestOrder(true)
	point := newScanBoundarySpec("tenant", EqualMatcher, 0, 0, true, true,
		"", false, -1, nil, nil, "", false)
	schema := scm.NewSlice([]scm.Scmer{
		newScanAccessHeader(1, scanAccessConsumerCoveredScan, 0, -1), point,
	})
	values := scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), scm.NewNthLocalVar(1)})

	_, valuesExpr, compiled := compileScanOrderAccess(
		scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), schema}), values,
		scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("point-prefix ORDER BY did not compile into scan access")
	}
	if valuesExpr != values {
		t.Fatalf("compiled ORDER BY rewrote optimized local values: got %s, want %s",
			scm.String(valuesExpr), scm.String(values))
	}
}

func TestCompileScanOrderAccessStoresComputedOrderMapper(t *testing.T) {
	Init(scm.Globalenv)
	directionValue, _ := persistableTestOrder(false)
	computed := scm.Eval(scm.Optimize(scm.Read(t.Name(), `(lambda (rank) (+ rank 1))`, true), &scm.Globalenv, nil), &scm.Globalenv)
	proc := computed.Proc()
	if !isRawDataset(proc.Params.Slice(), proc.Body) {
		t.Fatal("computed ORDER BY fixture is not indexable")
	}
	schemaExpr, valuesExpr, compiled := compileScanOrderAccess(
		scm.NewSlice(nil), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{computed}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("computed ORDER BY did not compile into scan access")
	}
	schema, _ := scanStaticListElements(schemaExpr)
	boundary := ScanBoundaryFromScmer(schema[scanAccessSchemaHeaderSize])
	if boundary.MapperSlot() != 0 || len(boundary.MapColumns()) != 1 || boundary.MapColumns()[0] != "rank" {
		t.Fatalf("computed order boundary has invalid mapper metadata: slot=%d columns=%v",
			boundary.MapperSlot(), boundary.MapColumns())
	}
	values, ok := scanStaticListElements(valuesExpr)
	if !ok || len(values) != 1 {
		t.Fatalf("computed ORDER BY values = %s", scm.String(valuesExpr))
	}
	descriptor, ok := scanStaticListElements(values[0])
	if !ok || len(descriptor) != 3 || !descriptor[0].SymbolEquals("compile_scan_computed_index") {
		t.Fatalf("computed ORDER BY mapper descriptor = %s", scm.String(values[0]))
	}
}

func TestCompileScanOrderAccessListCompilesEveryOrderedInput(t *testing.T) {
	directionValue, _ := persistableTestOrder(false)
	emptySchema := scm.NewSlice(nil)
	schemasExpr, valuesExpr, compiled := compileScanOrderAccessList(
		scm.NewSlice([]scm.Scmer{emptySchema, emptySchema}), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
			scm.NewSlice([]scm.Scmer{scm.NewString("rank")}),
		}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("multi-source ORDER BY did not compile into scan access")
	}
	schemas, ok := scanStaticListElements(schemasExpr)
	if !ok || len(schemas) != 2 {
		t.Fatalf("compiled multi-source schemas have invalid shape: %s", scm.String(schemasExpr))
	}
	for i, schemaValue := range schemas {
		schema, static := scanStaticListElements(schemaValue)
		if !static || len(schema) != scanAccessSchemaHeaderSize+1 {
			t.Fatalf("compiled schema %d has invalid shape: %s", i, scm.String(schemaValue))
		}
		if got := ScanBoundaryFromScmer(schema[scanAccessSchemaHeaderSize]).ColumnName(); got != "rank" {
			t.Fatalf("compiled schema %d order column = %q, want rank", i, got)
		}
	}
	values, ok := scanStaticListElements(valuesExpr)
	if !ok || len(values) != 0 {
		t.Fatalf("direct multi-source ORDER BY added runtime values: %s", scm.String(valuesExpr))
	}
}

func TestCompileScanJoinDriverOrderAccessOnlyCompilesDriver(t *testing.T) {
	directionValue, _ := persistableTestOrder(true)
	emptySchema := scm.NewSlice(nil)
	schemasExpr, _, compiled := compileScanJoinDriverOrderAccess(
		scm.NewSlice([]scm.Scmer{emptySchema, emptySchema}), scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{scm.NewInt(0), scm.NewString("rank")}),
		}),
		scm.NewSlice([]scm.Scmer{directionValue}),
	)
	if !compiled {
		t.Fatal("join driver ORDER BY did not compile into scan access")
	}
	schemas, _ := scanStaticListElements(schemasExpr)
	driver, _ := scanStaticListElements(schemas[0])
	if len(driver) != scanAccessSchemaHeaderSize+1 || ScanBoundaryFromScmer(driver[1]).ColumnName() != "rank" {
		t.Fatalf("compiled join driver schema = %s", scm.String(schemas[0]))
	}
	inner, _ := scanStaticListElements(schemas[1])
	if len(inner) != 0 {
		t.Fatalf("join inner schema unexpectedly received final order: %s", scm.String(schemas[1]))
	}
}

func TestCoveredOrderedLimitBrakesInsideIndexBatch(t *testing.T) {
	const rows = 4096
	const limit = 20
	tbl := setupScanParallelTestTable(t, "tcoveredorderedlimit")
	tbl.CreateColumn(nil, "bucket", "VARCHAR(16)", nil, nil)
	tbl.CreateColumn(nil, "rank", "INT", nil, nil)
	values := make([][]scm.Scmer, rows)
	for i := range values {
		values[i] = []scm.Scmer{
			scm.NewInt(int64(i)),
			scm.NewString("target"),
			scm.NewInt(int64(i)),
		}
	}
	tbl.Insert([]string{"id", "bucket", "rank"}, values, nil, scm.NewNil(), false, nil)
	RebuildTable(tbl, true, false, nil)

	equalSymbol := scm.Symbol("equal?")
	equalFn := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(scm.Equal(values[0], values[1]))
	})
	condition := buildProc([]string{"bucket"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal?"),
		scm.NewSymbol("bucket"),
		scm.NewString("target"),
	}))
	condition.Proc().En.Vars[equalSymbol] = equalFn
	_, order := integerOrder(false)
	bounds := extractBoundaries([]string{"bucket"}, condition)
	var covered bool
	bounds, covered = extendBoundariesWithSortCols(bounds,
		[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order})
	if !covered {
		t.Fatal("bucket/rank index does not cover ORDER BY")
	}
	shard := tbl.ActiveShards()[0]
	shard.mu.RLock()
	var buildBuf [8]uint32
	_, columnInput101, finishColumnInput101 := shard.t.readDataContext(nil, scanAccess{})
	defer finishColumnInput101.release()
	columnAccess101 := runtimeScanAccess(bounds)
	columnAccess101.columnInput = columnInput101
	shard.iterateIndexForce(nil, columnAccess101, nil, len(shard.deltaRows()), buildBuf[:], false,
		func([]uint32) bool { return false })
	shard.mu.RUnlock()
	run := func(acceptCols []string, accept scm.Scmer) *shardqueue {
		_, columnInput1, finishColumnInput1 := shard.t.readDataContext(nil, scanAccess{})
		defer finishColumnInput1.release()
		columnAccess1 := coveredRuntimeScanAccess(bounds)
		columnAccess1.columnInput = columnInput1
		queue := shard.scan_order(columnAccess1,
			[]string{"bucket"}, condition, acceptCols, accept,
			[]scm.Scmer{scm.NewString("rank")}, []func(...scm.Scmer) scm.Scmer{order},
			0, 0, limit, nil, nil, nil)
		t.Cleanup(queue.closeReaders)
		return queue
	}
	queue := run(nil, scm.NewNil())
	if queue.candidateCount != limit {
		t.Fatalf("covered ordered LIMIT examined %d candidates, want %d",
			queue.candidateCount, limit)
	}

	// A residual predicate does not prove coverage. It can still start with a
	// small batch, provided continuation refills/grows rather than truncating.
	acceptAll := buildProc([]string{"bucket"}, scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("equal?"),
		scm.NewSymbol("bucket"),
		scm.NewString("target"),
	}))
	acceptAll.Proc().En.Vars[equalSymbol] = equalFn
	queue = run([]string{"bucket"}, acceptAll)
	if queue.candidateCount != limit {
		t.Fatalf("all-accepting residual loaded an oversized first batch: %d candidates",
			queue.candidateCount)
	}
	for _, threshold := range []int64{5, 3000, rows} {
		accept := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			return scm.NewBool(values[0].Int() >= threshold)
		})
		queue = run([]string{"rank"}, accept)
		want := min(limit, rows-int(threshold))
		if len(queue.items) != want {
			t.Fatalf("residual threshold %d returned %d rows, want %d", threshold, len(queue.items), want)
		}
		for i, id := range queue.items {
			if int64(id) != threshold+int64(i) {
				t.Fatalf("residual threshold %d item %d = %d", threshold, i, id)
			}
		}
		if queue.candidateCount < threshold+int64(want) {
			t.Fatalf("residual threshold %d failed to refill: %d candidates", threshold, queue.candidateCount)
		}
	}

	// Visibility is checked after index iteration. A short covered batch may be
	// refilled, but must still return LIMIT live rows after deleted entries.
	shard.mu.Lock()
	for recid := uint(0); recid < 5; recid++ {
		shard.deletions.Set(recid, true)
	}
	shard.mu.Unlock()
	queue = run(nil, scm.NewNil())
	if len(queue.items) != limit {
		t.Fatalf("covered ordered LIMIT returned %d live rows after deletions, want %d",
			len(queue.items), limit)
	}
	if queue.candidateCount <= limit {
		t.Fatalf("covered ordered LIMIT did not refill deleted candidates: examined %d",
			queue.candidateCount)
	}
}

func TestOrderedComparisonReaderLifetime(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "torderedreaderownership")
	tbl.CreateColumn(nil, "label", "TEXT", nil, nil)
	inputs := []string{"report zebra", "report alpha", "report middle"}
	values := make([][]scm.Scmer, len(inputs))
	for i, value := range inputs {
		values[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewString(value)}
	}
	tbl.Insert([]string{"id", "label"}, values, nil, scm.NewNil(), false, nil)
	RebuildTable(tbl, true, false, nil)
	shard := tbl.ActiveShards()[0]
	// Keep a genuine current compressed dictionary as this generation's
	// comparison column rather than relying on adaptive format selection.
	var source StorageString
	source.prepare()
	for i, value := range inputs {
		source.scan(uint32(i), scm.NewString(value))
	}
	source.init(uint32(len(inputs)))
	for i, value := range inputs {
		source.build(uint32(i), scm.NewString(value))
	}
	source.finish()
	shard.mu.Lock()
	shard.columns["label"] = &source
	shard.mu.Unlock()
	_, order := persistableTestOrder(false)
	sortcols := []scm.Scmer{scm.NewString("label")}
	sortdirs := []func(...scm.Scmer) scm.Scmer{order}
	func() {
		_, columnInput, finishInput := shard.t.readDataContext(nil, scanAccess{})
		defer finishInput.release()
		run := func() *shardqueue {
			columnAccess2 := scanAccess{}
			columnAccess2.columnInput = columnInput
			return shard.scan_order(columnAccess2, nil, trueCondition(), nil, scm.NewNil(),
				sortcols, sortdirs, 0, 0, 2, nil, nil, nil)
		}
		queue := run()
		if queue.scols[0](queue.items[0]).String() != inputs[1] {
			t.Fatal("shard return released the queue's comparison reader")
		}
		consumeDirectScanOrder(queue, &scanOrderTableSpec{columnInput: columnInput, callback: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			return scm.NewInt(1)
		})}, nil, 0, 0, 1, scm.NewInt(0), false, scm.NewInt(0))

		queue = run()
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("consumer panic was lost")
				}
			}()
			consumeDirectScanOrder(queue, &scanOrderTableSpec{columnInput: columnInput, callback: scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				panic("consumer failed")
			})}, nil, 0, 0, 1, scm.NewInt(0), false, scm.NewInt(0))
		}()

	}()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("comparison panic was lost")
			}
		}()
		_, columnInput3, finishColumnInput3 := shard.t.readDataContext(nil, scanAccess{})
		defer finishColumnInput3.release()
		columnAccess3 := scanAccess{}
		columnAccess3.columnInput = columnInput3
		shard.scan_order(columnAccess3, nil, trueCondition(), nil, scm.NewNil(), sortcols,
			[]func(...scm.Scmer) scm.Scmer{func(...scm.Scmer) scm.Scmer { panic("comparison failed") }},
			0, 0, 2, nil, nil, nil)
	}()

	// Exercise the cross-shard consumer too: its heap may discard an exhausted
	// queue before completion, so release ownership cannot live only in the heap.
	for _, fail := range []bool{false, true} {
		func() {
			defer func() {
				if recovered := recover(); (recovered != nil) != fail {
					t.Fatalf("global consumer panic = %v, fail = %v", recovered, fail)
				}
			}()
			spec := scanOrderTableSpec{table: tbl, condition: trueCondition(),
				accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1),
				sortcols:     sortcols, perTableOffset: -1, perTableLimit: -1,
				callback: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					if fail {
						panic("global consumer failed")
					}
					return scm.NewInt(1)
				})}
			scanOrderMulti(nil, []scanOrderTableSpec{spec}, sortdirs, 0, 0, 1,
				scm.NewInt(0), false, scm.NewInt(0))
		}()

	}
}

func TestDirectScanOrderOuterRowSupportsWideProjection(t *testing.T) {
	columns := make([]string, directScanOrderColumns+1)
	callback := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewInt(int64(len(values)))
	})
	result := directScanOrderNullResult(columns, callback, scm.NewNil(), true, scm.NewNil())
	if got, want := result.Int(), int64(len(columns)+1); got != want {
		t.Fatalf("outer callback received %d arguments, want %d", got, want)
	}
}

func TestExplicitScanReadSetSurvivesHeaderTransforms(t *testing.T) {
	Init(scm.Globalenv)
	readColumns := scm.NewSlice([]scm.Scmer{scm.NewString("allowed"), scm.NewString("priority"), scm.NewString("weight")})
	feedback := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewInt(0)}), scm.NewInt(0), scm.NewString("allowed"), scm.NewFloat(0.1),
	})
	for _, withFeedback := range []bool{false, true} {
		name := "without_feedback"
		spec := scm.NewNil()
		if withFeedback {
			name, spec = "with_feedback", feedback
		}
		t.Run(name, func(t *testing.T) {
			boundary := newScanBoundarySpec("allowed", EqualMatcher, 0, 0, true, true, "", false, -1, nil, nil, "", false)
			schema := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_access_schema")],
				scm.NewSlice([]scm.Scmer{boundary}), scm.NewSlice(nil), spec, scm.NewBool(false), readColumns)
			metadataOnly := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_access_schema")],
				scm.NewSlice(nil), scm.NewSlice(nil), spec, scm.NewBool(false), readColumns)
			if len(metadataOnly.Slice()) != 1 || !scm.Equal(metadataOnly.Slice()[0].Slice()[2], readColumns) {
				t.Fatalf("readset-only schema was dropped without access boundaries: %s", scm.String(metadataOnly))
			}
			original := scm.SerializeToString(schema, &scm.Globalenv)
			shifted := shiftCompiledScanAccessSlots(schema, 3)
			covered := scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_access_cover")], schema, scm.NewBool(true))
			marked := markCoveredScanAccessSchema(schema, lambdaAst(nil, scm.NewBool(true)))
			direction, _ := persistableTestOrder(false)
			ordered, _, ok := compileScanOrderAccess(
				scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), schema}), listAst(scm.NewInt(1)),
				scm.NewSlice([]scm.Scmer{scm.NewString("rank")}), scm.NewSlice([]scm.Scmer{direction}))
			if !ok {
				t.Fatal("order compilation rejected explicit read metadata")
			}
			orderItems, _ := scanStaticListElements(ordered)
			for _, value := range []scm.Scmer{schema, shifted, covered, marked, scm.NewSlice(orderItems)} {
				items := value.Slice()
				header := items[0]
				if !header.IsSlice() || len(header.Slice()) != 3 || !scm.Equal(header.Slice()[2], readColumns) {
					t.Fatalf("header transformation lost explicit read columns: %s", scm.String(value))
				}
				meta, valid := decodeScanAccessHeader(header)
				if !valid || meta.projections != 0 || len(items) != 1+meta.count {
					t.Fatalf("read metadata became runtime projection/boundary reads: %#v, %s", meta, scm.String(value))
				}
				if withFeedback == header.Slice()[1].IsNil() {
					t.Fatalf("header transformation changed feedback presence: %s", scm.String(value))
				}
			}
			if got := ScanBoundaryFromScmer(shifted.Slice()[1]).LowerSlot(); got != 3 {
				t.Fatalf("boundary slot shift = %d, want 3", got)
			}
			if withFeedback {
				shiftedSpec := shifted.Slice()[0].Slice()[1].Slice()
				if shiftedSpec[0].Slice()[0].Int() != 3 || shiftedSpec[1].Int() != 3 {
					t.Fatal("readset preservation prevented feedback slot relocation")
				}
			}
			if scm.SerializeToString(schema, &scm.Globalenv) != original {
				t.Fatal("header transformation mutated its shared input")
			}
		})
	}
}

func requireStaticRankOrderBoundary(t *testing.T, expression scm.Scmer) {
	t.Helper()
	found := false
	var visit func(scm.Scmer)
	visit = func(value scm.Scmer) {
		value = value.WithoutSourceInfo()
		if value.IsCustom(TagScanBoundary) {
			boundary := ScanBoundaryFromScmer(value)
			if boundary.ColumnName() != "rank" {
				return
			}
			found = true
			if boundary.Analyzer() != RangeMatcher || boundary.LowerSlot() != -1 || boundary.UpperSlot() != -1 ||
				!boundary.LowerInclusive() || !boundary.UpperInclusive() || boundary.Collation() != "" || boundary.NullSafe() ||
				boundary.MapperSlot() != -1 || len(boundary.MapColumns()) != 0 || boundary.Mandatory() ||
				boundary.OrderMetadata() != "utf8mb4:asc" || boundary.Order() == nil {
				t.Fatal("static order boundary lost its complete native access contract")
			}
			name, reverse, ok := scm.LookupCollate(boundary.Order())
			if !ok || name != "utf8mb4" || reverse {
				t.Fatal("static order boundary lost its canonical ascending collation")
			}
			order := boundary.Order()
			if !order(scm.NewString("a"), scm.NewString("b")).Bool() || order(scm.NewString("b"), scm.NewString("a")).Bool() || order(scm.NewString("a"), scm.NewString("a")).Bool() {
				t.Fatal("static order boundary changed comparison behavior")
			}
			return
		}
		if value.IsProc() {
			visit(value.Proc().Body)
			return
		}
		if value.IsSlice() {
			for _, item := range value.Slice() {
				visit(item)
			}
		}
	}
	visit(expression)
	if !found {
		t.Fatal("optimizer omitted the static rank order boundary")
	}
}

func TestScanStaticListRecognizesOnlyTheNativeListConstructor(t *testing.T) {
	column := scm.NewString("rank")
	constructor := scm.NewFunc(scm.List)
	for _, test := range []struct {
		name string
		head scm.Scmer
		size int
	}{
		{"constructor", constructor, 1},
		{"column", scm.NewString("list"), 2},
		{"unregistered callable", scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.List(values...) }), 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			items, ok := scanStaticListElements(scm.NewSlice([]scm.Scmer{test.head, column}))
			if !ok || len(items) != test.size || items[len(items)-1] != column {
				t.Fatalf("unexpected static list elements: %v", items)
			}
		})
	}
}

func TestLocalSourceBoundaryKeepsCompleteAccessContract(t *testing.T) {
	Init(scm.Globalenv)
	for _, kind := range []string{"plain", "mapped", "mandatory", "collation", "declared"} {
		t.Run(kind, func(t *testing.T) {
			mapper := -1
			var columns []string
			var order func(...scm.Scmer) scm.Scmer
			metadata := ""
			mandatory := false
			if kind != "plain" {
				mapper = 2
				columns = []string{"visible_name", "schema_name"}
			}
			if kind == "mandatory" {
				mandatory = true
			}
			if kind == "collation" {
				order = serialTestCallable(scm.Collate(scm.NewString("unicode-string"), scm.NewBool(true)))
				metadata = "unicode-string:desc"
			}
			if kind == "declared" {
				order = scanJoinKeyLess
				metadata = orderRelationMeta(order)
			}
			boundary := newScanBoundarySpec(".source-map", RangeMatcher, -2, -3, false, true, "utf8mb4_general_ci", true, mapper, columns, order, metadata, mandatory)
			original := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), En: &scm.Globalenv, Body: scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), boundary})})
			wire := scm.SerializeToString(original, &scm.Globalenv)
			restored := scm.Eval(scm.Optimize(scm.Read(t.Name(), wire, true), &scm.Globalenv, nil), &scm.Globalenv)
			got := ScanBoundaryFromScmer(scm.Apply(restored))
			if got.ColumnName() != ".source-map" || got.Analyzer() != RangeMatcher || got.LowerSlot() != -2 || got.UpperSlot() != -3 || got.LowerInclusive() || !got.UpperInclusive() || got.Collation() != "utf8mb4_general_ci" || !got.NullSafe() || got.MapperSlot() != mapper || fmt.Sprint(got.MapColumns()) != fmt.Sprint(columns) || got.Mandatory() != mandatory || got.OrderMetadata() != metadata {
				t.Fatalf("complete boundary contract changed: %s", wire)
			}
			if (got.Order() == nil) != (order == nil) {
				t.Fatal("ordering presence changed")
			}
			if order != nil && got.Order()(scm.NewString("a"), scm.NewString("b")).Bool() != order(scm.NewString("a"), scm.NewString("b")).Bool() {
				t.Fatal("ordering behavior changed")
			}
			if kind == "plain" && !strings.Contains(wire, `(scan_boundary "range" ".source-map" -2 -3 false true "utf8mb4_general_ci" true)`) {
				t.Fatal("lossless historical compact spelling changed")
			}
		})
	}
}

func TestLocalSourceBoundaryKeepsOldConstructorsAndQuotedData(t *testing.T) {
	Init(scm.Globalenv)
	for _, wire := range []string{
		`(scan_boundary "equal" "id" 0 0 true true "" false)`,
		`(scan_boundary "equal" ".mapped" 0 0 true true "" false 1 '("label"))`,
		`(scan_boundary "equal" ".mapped" 0 0 true true "" false 1 '("label") (collate "unicode-string" false) "unicode-string:asc" true)`,
	} {
		value := scm.Eval(scm.Read(t.Name(), wire, true), &scm.Globalenv)
		got := ScanBoundaryFromScmer(value)
		if got.ColumnName() == "id" {
			if got.MapperSlot() != -1 || len(got.MapColumns()) != 0 || got.Mandatory() || got.Order() != nil {
				t.Fatal("historical eight-field defaults changed")
			}
		} else if got.MapperSlot() != 1 || fmt.Sprint(got.MapColumns()) != "[label]" {
			t.Fatal("historical mapped constructor changed")
		}
	}
	raw := scm.Read(t.Name(), `(scan_boundary "equal" "id" 0 0 true true "" false)`, false)
	proc := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), En: &scm.Globalenv, Body: scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), raw})})
	restored := scm.Eval(scm.Read(t.Name(), scm.SerializeToString(proc, &scm.Globalenv), true), &scm.Globalenv)
	if got := scm.Apply(restored).WithoutSourceInfo(); !got.IsSlice() || !scm.Equal(got, raw) {
		t.Fatal("quoted constructor lookalike became an executable boundary")
	}
}

func TestLocalSourceBoundaryRejectsLostPrivateOrder(t *testing.T) {
	Init(scm.Globalenv)
	offset := int64(1)
	private := func(v ...scm.Scmer) scm.Scmer { return scm.NewBool(v[0].Int()+offset < v[1].Int()) }
	boundary := newScanBoundarySpec("id", RangeMatcher, -1, -1, true, true, "", false, -1, nil, private, "private", false)
	defer func() {
		if recover() == nil {
			t.Fatal("unportable order was silently dropped from local source")
		}
	}()
	scm.SerializeToString(boundary, &scm.Globalenv)
}

func TestOrderedLimitMatchesFullSortAcrossRunBoundaries(t *testing.T) {
	// Equal scores require the physical row identity as the final tie key.
	scores := [...]int{3, 5, 3, 4, 5, 6}
	less := func(a, b uint32) bool {
		if scores[a] == scores[b] {
			return a < b
		}
		return scores[a] > scores[b]
	}
	want := []uint32{5, 1, 4, 3, 0, 2}
	input := slices.Clone(want)
	var check func(int)
	check = func(start int) {
		if start < len(input) {
			for i := start; i < len(input); i++ {
				input[start], input[i] = input[i], input[start]
				check(start + 1)
				input[start], input[i] = input[i], input[start]
			}
			return
		}
		original := slices.Clone(input)
		for keep := 0; keep <= len(input)+1; keep++ {
			got := topKByOrder(input, keep, less)
			if !slices.Equal(got, want[:min(keep, len(want))]) || !slices.Equal(input, original) {
				t.Fatalf("rows %v keep %d returned %v and left %v", original, keep, got, input)
			}
		}
	}
	check(0)
}
