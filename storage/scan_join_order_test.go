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

import "testing"
import "strings"
import "sync/atomic"
import "github.com/launix-de/memcp/scm"

func setupScanJoinOrderTable(t testing.TB, database string, name string, columns []string, rows [][]scm.Scmer) *table {
	t.Helper()
	table, _ := CreateTable(nil, database, name, Memory, true)
	for _, column := range columns {
		table.CreateColumn(nil, column, "INT", nil, nil)
	}
	table.Insert(columns, rows, nil, scm.NewNil(), false, nil)
	return table
}

func BenchmarkScanJoinOrderBatchedPointProbe(b *testing.B) {
	const rowsN = 8_000
	database := "bench_scan_join_order_point_probe"
	databases.Remove(database)
	CreateDatabase(database, true)
	postRows := make([][]scm.Scmer, rowsN)
	metaRows := make([][]scm.Scmer, rowsN)
	for i := range postRows {
		id := scm.NewInt(int64(i + 1))
		postRows[i] = []scm.Scmer{id, scm.NewInt(1)}
		metaRows[i] = []scm.Scmer{id, id, scm.NewInt(1)}
	}
	posts := setupScanJoinOrderTable(b, database, "posts", []string{"id", "enabled"}, postRows)
	posts.Unique = append(posts.Unique, uniqueKey{Id: "PRIMARY", Cols: []string{"id"}})
	meta := setupScanJoinOrderTable(b, database, "meta", []string{"meta_id", "post_id", "kind"}, metaRows)
	result := GetDatabase(database).rebuild(true, false, true)
	if len(result.errors) > 0 {
		b.Fatalf("rebuild errors: %v", result.errors)
	}
	trueFn := scanJoinTrue()
	filterAST := scm.Read("scan join order benchmark filter", "(lambda (kind) (equal?? kind 1))", true)
	filterColumns := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{scm.NewString("kind")})})
	accessSchema, accessValues, ok := compileScanAccess(filterColumns, filterAST)
	if !ok {
		b.Fatal("point access did not compile")
	}
	accessSchema = markCoveredScanAccessSchema(accessSchema,
		scm.Read("scan join order benchmark residual", "(lambda () true)", true))
	_, descending := integerOrder(true)
	spec := scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: meta, filter: trueFn, accessSchema: accessSchema, accessValues: accessValues},
			{table: posts, filter: trueFn, accessSchema: emptyScanAccessSchema,
				sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "post_id"}}, targetKeyCols: []string{"id"}},
		},
		orderCols:    []scanJoinOrderColumn{{table: 0, column: "meta_id"}},
		orderDirs:    []func(...scm.Scmer) scm.Scmer{descending},
		limit:        20,
		mapCols:      []scanJoinOrderColumn{{table: 1, column: "id"}},
		mapReduceFn:  scm.Globalenv.Vars[scm.Symbol("scan_count")],
		neutral:      scm.NewInt(0),
		batchedProbe: true,
	}
	for range 3 {
		scanJoinOrder(nil, spec)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scanJoinOrder(nil, spec)
	}
}

func TestScanJoinOrderFiltersJoinsAndBrakesInDriverOrder(t *testing.T) {
	database := "tscanjoinorder"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)

	orders := setupScanJoinOrderTable(t, database, "orders", []string{"id", "customer_id"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
		{scm.NewInt(3), scm.NewInt(10)},
		{scm.NewInt(4), scm.NewInt(30)},
		{scm.NewInt(5), scm.NewInt(10)},
	})
	customers := setupScanJoinOrderTable(t, database, "customers", []string{"id", "region"}, [][]scm.Scmer{
		{scm.NewInt(10), scm.NewInt(1)},
		{scm.NewInt(20), scm.NewInt(2)},
		{scm.NewInt(30), scm.NewInt(1)},
	})
	tags := setupScanJoinOrderTable(t, database, "tags", []string{"customer_id", "tag", "enabled"}, [][]scm.Scmer{
		{scm.NewInt(10), scm.NewInt(100), scm.NewInt(1)},
		{scm.NewInt(10), scm.NewInt(101), scm.NewInt(1)},
		{scm.NewInt(20), scm.NewInt(200), scm.NewInt(1)},
		{scm.NewInt(30), scm.NewInt(300), scm.NewInt(0)},
	})

	_, descending := integerOrder(true)
	equalOne := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		return scm.NewBool(values[0].Int() == 1)
	})
	got := make([][2]int64, 0)
	mapReduceFn := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		got = append(got, [2]int64{values[1].Int(), values[2].Int()})
		return values[0]
	})

	scanJoinOrder(nil, scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: orders, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
			{table: customers, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), filterCols: []string{"region"}, filter: equalOne,
				sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "customer_id"}}, targetKeyCols: []string{"id"}},
			{table: tags, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), filterCols: []string{"enabled"}, filter: equalOne,
				sourceKeyCols: []scanJoinOrderColumn{{table: 1, column: "id"}}, targetKeyCols: []string{"customer_id"}},
		},
		orderCols:     []scanJoinOrderColumn{{table: 0, column: "id"}},
		orderDirs:     []func(...scm.Scmer) scm.Scmer{descending},
		offset:        1,
		limit:         3,
		mapCols:       []scanJoinOrderColumn{{table: 0, column: "id"}, {table: 2, column: "tag"}},
		mapReduceFn:   mapReduceFn,
		neutral:       scm.NewNil(),
		notFoundValue: scm.NewNil(),
		batchedProbe:  true,
	})

	want := [][2]int64{{5, 101}, {3, 100}, {3, 101}}
	if len(got) != len(want) {
		t.Fatalf("joined rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("joined rows = %v, want %v", got, want)
		}
	}
}

func TestScanJoinOrderAppliesLimitPerJoinedPartition(t *testing.T) {
	database := "tscanjoinorderpartlimit"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)

	orders := setupScanJoinOrderTable(t, database, "orders", []string{"id", "customer_id"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
		{scm.NewInt(3), scm.NewInt(10)},
		{scm.NewInt(4), scm.NewInt(30)},
		{scm.NewInt(5), scm.NewInt(10)},
	})
	customers := setupScanJoinOrderTable(t, database, "customers", []string{"id"}, [][]scm.Scmer{
		{scm.NewInt(10)}, {scm.NewInt(20)}, {scm.NewInt(30)},
	})
	_, ascending := integerOrder(false)
	_, descending := integerOrder(true)
	run := func(offset, limit int) []int64 {
		got := make([]int64, 0, 3)
		scanJoinOrder(nil, scanJoinOrderSpec{
			inputs: []scanJoinOrderInput{
				{table: orders, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
				{table: customers, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1),
					sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "customer_id"}}, targetKeyCols: []string{"id"}},
			},
			orderCols:          []scanJoinOrderColumn{{table: 0, column: "customer_id"}, {table: 0, column: "id"}},
			orderDirs:          []func(...scm.Scmer) scm.Scmer{ascending, descending},
			limitPartitionCols: 1,
			offset:             offset,
			limit:              limit,
			mapCols:            []scanJoinOrderColumn{{table: 0, column: "id"}},
			mapReduceFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				got = append(got, values[1].Int())
				return values[0]
			}),
			neutral: scm.NewNil(),
		})
		return got
	}

	if got, want := run(0, 1), []int64{5, 2, 4}; !equalInt64s(got, want) {
		t.Fatalf("partition-local joined Top-K = %v, want %v", got, want)
	}
	if got, want := run(1, 1), []int64{3}; !equalInt64s(got, want) {
		t.Fatalf("partition-local joined OFFSET/LIMIT = %v, want %v", got, want)
	}
}

func TestScanJoinOrderDoesNotJoinNullKeys(t *testing.T) {
	database := "tscanjoinordernull"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"id", "key_col"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewNil()},
	})
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"key_col"}, [][]scm.Scmer{
		{scm.NewNil()},
	})
	_, ascending := integerOrder(false)
	result := scanJoinOrder(nil, scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: left, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
			{table: right, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "key_col"}}, targetKeyCols: []string{"key_col"}},
		},
		orderCols:     []scanJoinOrderColumn{{table: 0, column: "id"}},
		orderDirs:     []func(...scm.Scmer) scm.Scmer{ascending},
		limit:         1,
		mapCols:       []scanJoinOrderColumn{{table: 0, column: "id"}},
		mapReduceFn:   scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return values[1] }),
		neutral:       scm.NewNil(),
		notFoundValue: scm.NewString("missing"),
	})
	if result.String() != "missing" {
		t.Fatalf("NULL equi-join result = %v, want missing", result)
	}
}

func TestScanJoinOrderDeclarationSupportsOrderFromJoinedTable(t *testing.T) {
	Init(scm.Globalenv)
	database := "tscanjoinorderdeclare"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"id", "key_col"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
	})
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"key_col", "rank_col"}, [][]scm.Scmer{
		{scm.NewInt(10), scm.NewInt(200)},
		{scm.NewInt(20), scm.NewInt(100)},
	})
	ascendingValue, _ := integerOrder(false)
	got := make([]int64, 0, 1)
	mapReduceFn := scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		got = append(got, values[1].Int())
		return values[0]
	})
	trueFn := scanJoinTrue()
	ref := func(tableIndex int64, column string) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewInt(tableIndex), scm.NewString(column)})
	}

	scm.Apply(scm.Globalenv.Vars[scm.Symbol("scan_join_order")],
		scm.NewNil(),
		scm.NewSlice([]scm.Scmer{NewTableScmer(left), NewTableScmer(right)}),
		scm.NewSlice([]scm.Scmer{
			newScanAccessSchema(scanAccessConsumerScan, nil, -1),
			newScanAccessSchema(scanAccessConsumerScan, nil, -1),
		}),
		scm.NewSlice(nil),
		scm.NewSlice([]scm.Scmer{scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{trueFn, trueFn}),
		scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{
			scm.NewSlice([]scm.Scmer{scm.NewInt(0), scm.NewString("key_col"), scm.NewString("key_col")}),
		})}),
		scm.NewSlice(nil), scm.NewNil(),
		scm.NewSlice([]scm.Scmer{ref(1, "rank_col")}),
		scm.NewSlice([]scm.Scmer{ascendingValue}),
		scm.NewInt(0), scm.NewInt(0), scm.NewInt(1),
		scm.NewSlice([]scm.Scmer{ref(0, "id")}), mapReduceFn, scm.NewNil())

	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("declared joined-table order returned %v, want [2]", got)
	}
}

func repartitionScanJoinOrderTable(t *testing.T, table *table, dimensions []shardDimension) {
	t.Helper()
	RebuildTable(table, true, false, nil)
	if !table.beginManualRepartition() {
		t.Fatal("manual repartition was not claimed")
	}
	table.repartition(dimensions)
}

func TestScanJoinOrderPrunesCompatibleJoinKeyShardPairs(t *testing.T) {
	oldAnalyzeMinItems := Settings.AnalyzeMinItems
	Settings.AnalyzeMinItems = 1 << 30
	t.Cleanup(func() { Settings.AnalyzeMinItems = oldAnalyzeMinItems })
	database := "tscanjoinorderpartition"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	leftRows := make([][]scm.Scmer, 120)
	rightRows := make([][]scm.Scmer, 120)
	for i := range leftRows {
		leftRows[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewInt(int64(i))}
		rightRows[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewInt(int64(1000 - i))}
	}
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"id", "key_col"}, leftRows)
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"key_col", "rank_col"}, rightRows)
	dimension := shardDimension{Column: "key_col", NumPartitions: 4, Pivots: []scm.Scmer{
		scm.NewInt(29), scm.NewInt(59), scm.NewInt(89),
	}}
	repartitionScanJoinOrderTable(t, left, []shardDimension{dimension})
	repartitionScanJoinOrderTable(t, right, []shardDimension{{
		Column: "key_col", NumPartitions: dimension.NumPartitions, Pivots: append([]scm.Scmer(nil), dimension.Pivots...),
	}})

	_, descending := integerOrder(true)
	spec := scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: left, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
			{table: right, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "key_col"}}, targetKeyCols: []string{"key_col"}},
		},
		orderCols:   []scanJoinOrderColumn{{table: 0, column: "id"}},
		orderDirs:   []func(...scm.Scmer) scm.Scmer{descending},
		limit:       5,
		mapCols:     []scanJoinOrderColumn{{table: 0, column: "id"}},
		mapReduceFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return values[1] }),
	}
	streams := func() [][]*scanJoinOrderShardStream {
		for i := range spec.inputs {
			var finishInput nativeTableReadRelease
			spec.inputs[i].dataTx, spec.inputs[i].columnInput, finishInput = spec.inputs[i].table.readDataContext(nil, scanAccess{})
			defer finishInput.release()
		}
		prepareScanJoinOrderSpec(nil, &spec)
		streams := make([][]*scanJoinOrderShardStream, 2)
		streams[0] = collectScanJoinOrderShardStreams(nil, &spec.inputs[0], []scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{descending})
		_, ascending := integerOrder(false)
		streams[1] = collectScanJoinOrderShardStreams(nil, &spec.inputs[1], []scm.Scmer{scm.NewString("key_col")}, []func(...scm.Scmer) scm.Scmer{ascending})
		return streams
	}()
	allPairs := len(streams[0]) * len(streams[1])
	combinations := scanJoinOrderShardCombinations(&spec, streams)
	if len(combinations) >= allPairs {
		t.Fatalf("compatible join partitioning retained %d of %d shard pairs", len(combinations), allPairs)
	}
	if len(combinations) != 4 {
		t.Fatalf("compatible join partitioning produced %d runners, want 4", len(combinations))
	}

	got := make([]int64, 0, 5)
	spec.mapReduceFn = scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
		got = append(got, values[1].Int())
		return values[0]
	})
	scanJoinOrder(nil, spec)
	want := []int64{119, 118, 117, 116, 115}
	if !equalInt64s(got, want) {
		t.Fatalf("partitioned global Top-K = %v, want %v", got, want)
	}
}

func TestScanJoinOrderRejectsCombineWithLimit(t *testing.T) {
	database := "tscanjoinorderreduce2limit"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	table := setupScanJoinOrderTable(t, database, "rows", []string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}})
	_, ascending := integerOrder(false)
	defer func() {
		if recover() == nil {
			t.Fatal("reduce2 with LIMIT did not panic")
		}
	}()
	scanJoinOrder(nil, scanJoinOrderSpec{
		inputs:      []scanJoinOrderInput{{table: table, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)}},
		orderCols:   []scanJoinOrderColumn{{table: 0, column: "id"}},
		orderDirs:   []func(...scm.Scmer) scm.Scmer{ascending},
		limit:       1,
		mapCols:     []scanJoinOrderColumn{{table: 0, column: "id"}},
		mapReduceFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return values[1] }),
		combineFn:   scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return values[1] }),
	})
}

func TestScanJoinOrderCombineCombinesUnlimitedRunnerPartials(t *testing.T) {
	database := "tscanjoinorderreduce2"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"key_col", "amount"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)},
		{scm.NewInt(2), scm.NewInt(20)},
		{scm.NewInt(3), scm.NewInt(30)},
		{scm.NewInt(4), scm.NewInt(40)},
	})
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"key_col"}, [][]scm.Scmer{
		{scm.NewInt(1)}, {scm.NewInt(2)}, {scm.NewInt(3)}, {scm.NewInt(4)},
	})
	dimension := shardDimension{Column: "key_col", NumPartitions: 2, Pivots: []scm.Scmer{scm.NewInt(2)}}
	repartitionScanJoinOrderTable(t, left, []shardDimension{dimension})
	repartitionScanJoinOrderTable(t, right, []shardDimension{{
		Column: "key_col", NumPartitions: dimension.NumPartitions, Pivots: append([]scm.Scmer(nil), dimension.Pivots...),
	}})
	var localReduceCalls atomic.Int64
	var globalReduceCalls atomic.Int64
	result := scanJoinOrder(nil, scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: left, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
			{table: right, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "key_col"}}, targetKeyCols: []string{"key_col"}},
		},
		limit:   -1,
		mapCols: []scanJoinOrderColumn{{table: 0, column: "amount"}},
		mapReduceFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			localReduceCalls.Add(1)
			return scm.NewInt(values[0].Int() + values[1].Int())
		}),
		combineFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			globalReduceCalls.Add(1)
			return scm.NewInt(values[0].Int() + values[1].Int())
		}),
		neutral: scm.NewInt(0),
	})
	if result.Int() != 100 {
		t.Fatalf("reduce2 joined sum = %v, want 100", result)
	}
	if localReduceCalls.Load() != 4 {
		t.Fatalf("runner-local reduce calls = %d, want 4", localReduceCalls.Load())
	}
	if globalReduceCalls.Load() != 2 {
		t.Fatalf("global reduce2 calls = %d, want 2", globalReduceCalls.Load())
	}
}

func TestScanJoinOrderUsesSerialCountPipeline(t *testing.T) {
	database := "tscanjoinorderserialcount"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"key_col"}, [][]scm.Scmer{
		{scm.NewInt(1)}, {scm.NewInt(2)}, {scm.NewInt(3)},
	})
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"key_col"}, [][]scm.Scmer{
		{scm.NewInt(1)}, {scm.NewInt(2)}, {scm.NewInt(3)},
	})
	mapReduceFn := scm.Eval(scm.Optimize(scm.Read("scan_join_order count mapreducer", "(lambda (acc value) (+ acc 1))", true), &scm.Globalenv, nil), &scm.Globalenv)
	result := scanJoinOrder(nil, scanJoinOrderSpec{
		inputs: []scanJoinOrderInput{
			{table: left, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
			{table: right, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "key_col"}}, targetKeyCols: []string{"key_col"}},
		},
		limit:       -1,
		mapCols:     []scanJoinOrderColumn{{table: 0, column: "key_col"}},
		mapReduceFn: mapReduceFn,
		neutral:     scm.NewInt(0),
	})
	if result.Int() != 3 {
		t.Fatalf("serial COUNT pipeline result = %v, want 3", result)
	}
}

func TestScanJoinOrderCandidateInputPrunesBeforeProjection(t *testing.T) {
	const database = "tjoin_candidate_projection"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	left := setupScanJoinOrderTable(t, database, "left_rows", []string{"id"}, [][]scm.Scmer{{scm.NewInt(5)}, {scm.NewInt(7)}})
	rows := make([][]scm.Scmer, 100)
	for i := range rows {
		rows[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewInt(int64(i * 2))}
	}
	right := setupScanJoinOrderTable(t, database, "right_rows", []string{"id", "amount"}, rows)
	spec := scanJoinOrderSpec{inputs: []scanJoinOrderInput{
		{table: left, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1)},
		{table: right, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "id"}}, targetKeyCols: []string{"id"}},
	}, limit: -1, mapCols: []scanJoinOrderColumn{{table: 1, column: "amount"}}}
	streams := func() [][]*scanJoinOrderShardStream {
		for i := range spec.inputs {
			var finishInput nativeTableReadRelease
			spec.inputs[i].dataTx, spec.inputs[i].columnInput, finishInput = spec.inputs[i].table.readDataContext(nil, scanAccess{})
			defer finishInput.release()
		}
		prepareScanJoinOrderSpec(nil, &spec)
		streams := make([][]*scanJoinOrderShardStream, 2)
		streams[0] = collectScanJoinOrderShardStreams(nil, &spec.inputs[0], nil, nil)
		input := &spec.inputs[1]
		input.candidateCols, input.candidate = scanJoinOrderCandidateInput(&spec, 1, streams)
		if input.candidate.IsNil() {
			t.Fatal("small outer key set did not become a projection filter")
		}
		streams[1] = collectScanJoinOrderShardStreams(nil, input, nil, nil)
		return streams
	}()
	count := 0
	for _, stream := range streams[1] {
		count += len(stream.records)
	}
	if count != 2 {
		t.Fatalf("transport/projection retained %d inner rows, want two matched keys", count)
	}
	// A large source must not build an unbounded transport helper. Skipping a
	// hint leaves the full native join authoritative rather than truncating keys.
	wide := strings.Repeat("x", 33*1024)
	streams[0][0].records[0].values[0] = scm.NewString(wide)
	if _, candidate := scanJoinOrderCandidateInput(&spec, 1, streams); !candidate.IsNil() {
		t.Fatal("oversized hint exceeded its construction budget")
	}
}

func TestScanJoinOrderSparseCompositeProbePreservesRows(t *testing.T) {
	database := "tscanjoinordersparsecomposite"
	databases.Remove(database)
	t.Cleanup(func() { databases.Remove(database) })
	CreateDatabase(database, true)
	rows := make([][]scm.Scmer, 50000)
	for i := range rows {
		id := scm.NewInt(int64(i + 1))
		rows[i] = []scm.Scmer{id, id, scm.NewInt(1)}
	}
	rows[2][1] = scm.NewNil()
	rows[3][1] = scm.NewInt(1)
	rows[4][1], rows[4][2] = scm.NewInt(1), scm.NewInt(2)
	rows[5][1], rows[5][2] = scm.NewInt(1), scm.NewNil()
	driver := setupScanJoinOrderTable(t, database, "driver", []string{"id", "k1", "k2"}, rows)
	inner := setupScanJoinOrderTable(t, database, "inner", []string{"k1", "k2", "value"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(1), scm.NewInt(110)},
		{scm.NewInt(1), scm.NewInt(1), scm.NewInt(111)},
		{scm.NewInt(2), scm.NewInt(1), scm.NewInt(220)},
		{scm.NewInt(1), scm.NewInt(2), scm.NewInt(120)},
		{scm.NewNil(), scm.NewInt(1), scm.NewInt(999)},
		{scm.NewInt(1), scm.NewNil(), scm.NewInt(1999)},
	})
	_, descending := integerOrder(true)
	run := func(offset, limit int) [][2]int64 {
		var got [][2]int64
		scanJoinOrder(nil, scanJoinOrderSpec{
			inputs: []scanJoinOrderInput{
				{table: driver, accessSchema: emptyScanAccessSchema},
				{table: inner, accessSchema: emptyScanAccessSchema,
					sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "k1"}, {table: 0, column: "k2"}},
					targetKeyCols: []string{"k1", "k2"}},
			},
			orderCols: []scanJoinOrderColumn{{table: 0, column: "id"}},
			orderDirs: []func(...scm.Scmer) scm.Scmer{descending},
			offset:    offset, limit: limit, batchedProbe: true,
			mapCols: []scanJoinOrderColumn{{table: 0, column: "id"}, {table: 1, column: "value"}},
			mapReduceFn: scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				got = append(got, [2]int64{values[1].Int(), values[2].Int()})
				return values[0]
			}),
			neutral: scm.NewNil(), notFoundValue: scm.NewNil(),
		})
		return got
	}
	assertRows := func(got [][2]int64, wantIDs []int64, want map[[2]int64]int) {
		t.Helper()
		if len(got) != len(wantIDs) {
			t.Fatalf("joined rows = %v, want driver order %v", got, wantIDs)
		}
		for i, row := range got {
			if row[0] != wantIDs[i] || want[row] == 0 {
				t.Fatalf("joined rows changed order, multiplicity or composite key: %v", got)
			}
			want[row]--
		}
		for _, remaining := range want {
			if remaining != 0 {
				t.Fatalf("joined rows lost a match: %v", got)
			}
		}
	}
	assertRows(run(0, 10), []int64{5, 4, 4, 2, 1, 1}, map[[2]int64]int{
		{5, 120}: 1, {4, 110}: 1, {4, 111}: 1, {2, 220}: 1, {1, 110}: 1, {1, 111}: 1,
	})
	assertRows(run(3, 10), []int64{2, 1, 1}, map[[2]int64]int{
		{2, 220}: 1, {1, 110}: 1, {1, 111}: 1,
	})
	assertRows(run(6, 2), nil, nil)
	assertRows(run(0, 0), nil, nil)
}

func TestScanJoinOrderCandidateInputRepeatedKeysAcrossShards(t *testing.T) {
	target := &table{}
	target.PlannerRowEstimate.value.Store(100000)
	spec := scanJoinOrderSpec{inputs: []scanJoinOrderInput{
		{readColIndex: map[string]int{"fk": 0}},
		{table: target, sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "fk"}}, targetKeyCols: []string{"id"}},
	}}
	streams := make([][]*scanJoinOrderShardStream, 2)
	for shard := 0; shard < 2; shard++ {
		stream := &scanJoinOrderShardStream{}
		for i := 0; i < 4096; i++ {
			stream.records = append(stream.records, &scanJoinOrderRecord{values: []scm.Scmer{scm.NewInt(int64(i % 128))}})
		}
		streams[0] = append(streams[0], stream)
	}
	last := streams[0][1]
	last.records = append(last.records, &scanJoinOrderRecord{values: []scm.Scmer{scm.NewNil()}}, &scanJoinOrderRecord{values: []scm.Scmer{scm.NewInt(50000)}})
	cols, candidate := scanJoinOrderCandidateInput(&spec, 1, streams)
	if len(cols) != 1 || cols[0] != "id" || candidate.IsNil() {
		t.Fatal("duplicate records exhausted the distinct key budget")
	}
	for _, tc := range []struct {
		key  scm.Scmer
		want bool
	}{{scm.NewInt(0), true}, {scm.NewInt(127), true}, {scm.NewInt(128), false}, {scm.NewNil(), false}, {scm.NewInt(50000), true}} {
		if got := scm.ToBool(scm.Apply(candidate, tc.key)); got != tc.want {
			t.Fatalf("key %v matched %v, want %v", tc.key, got, tc.want)
		}
	}
	// Distinct values that exceed the wire budget must discard the whole
	// optional predicate, including any earlier shard's accepted keys.
	for shard, stream := range streams[0] {
		for i, record := range stream.records {
			record.values[0] = scm.NewInt(int64(10000*shard + i))
		}
	}
	if _, candidate := scanJoinOrderCandidateInput(&spec, 1, streams); !candidate.IsNil() {
		t.Fatal("oversized distinct domain left a partial predicate")
	}
}

func TestScanJoinOrderCandidateInputScopesRepeatedKeysToOneColumn(t *testing.T) {
	target := &table{}
	target.PlannerRowEstimate.value.Store(100000)
	spec := scanJoinOrderSpec{inputs: []scanJoinOrderInput{
		{readColIndex: map[string]int{"x": 0, "y": 1}},
		{table: target, sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "x"}, {table: 0, column: "y"}}, targetKeyCols: []string{"a", "b"}},
	}}
	one, two, three := scm.NewInt(1), scm.NewInt(2), scm.NewInt(3)
	stream := &scanJoinOrderShardStream{records: []*scanJoinOrderRecord{
		{values: []scm.Scmer{one, two}},
		{values: []scm.Scmer{two, three}},
		{values: []scm.Scmer{two, three}},
	}}
	streams := [][]*scanJoinOrderShardStream{{stream}, nil}
	_, candidate := scanJoinOrderCandidateInput(&spec, 1, streams)
	if candidate.IsNil() || !scm.ToBool(scm.Apply(candidate, one, two)) || !scm.ToBool(scm.Apply(candidate, two, three)) {
		t.Fatal("a key from the first column suppressed the same value in the second")
	}
	if scm.ToBool(scm.Apply(candidate, three, two)) || scm.ToBool(scm.Apply(candidate, two, one)) {
		t.Fatal("the predicate mixed distinct column domains")
	}
}

func TestScanJoinOrderCandidateInputSignedIntegerEndpoints(t *testing.T) {
	target := &table{}
	target.PlannerRowEstimate.value.Store(100000)
	spec := scanJoinOrderSpec{inputs: []scanJoinOrderInput{
		{readColIndex: map[string]int{"fk": 0}},
		{table: target, sourceKeyCols: []scanJoinOrderColumn{{table: 0, column: "fk"}}, targetKeyCols: []string{"id"}},
	}}
	stream := &scanJoinOrderShardStream{}
	for i := 0; i < 1024; i++ {
		for _, key := range []int64{-1 << 63, 0, 1<<63 - 1} {
			stream.records = append(stream.records, &scanJoinOrderRecord{values: []scm.Scmer{scm.NewInt(key)}})
		}
	}
	_, candidate := scanJoinOrderCandidateInput(&spec, 1, [][]*scanJoinOrderShardStream{{stream}, nil})
	if candidate.IsNil() {
		t.Fatal("repeated signed endpoints exhausted the candidate budget")
	}
	for _, key := range []int64{-1 << 63, -1<<63 + 1, -1, 0, 1, 1<<63 - 2, 1<<63 - 1} {
		want := key == -1<<63 || key == 0 || key == 1<<63-1
		if got := scm.ToBool(scm.Apply(candidate, scm.NewInt(key))); got != want {
			t.Fatalf("key %d matched %v, want %v", key, got, want)
		}
	}
}
