/*
	Copyright (C) 2026 MemCP Contributors

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Read the actual shared producer and its small definition dependency set. This
// avoids a second test implementation of the callback or cache constructor.
func loadGroupCacheCellPrograms(t *testing.T) scm.Scmer {
	t.Helper()
	data, err := os.ReadFile("../lib/queryplan-physical-expr.scm")
	if err != nil {
		t.Fatal(err)
	}
	wanted := map[string]bool{
		"group_cache_dimension_names":    true,
		"make_group_cache":               true,
		"group_cache_coordinate_names":   true,
		"group_key_col_name":             true,
		"group_cache_cell_access":        true,
		"compiled_scan_access_header":    true,
		"group_cache_schema":             true,
		"group_cache_relation":           true,
		"group_cache_create":             true,
		"group_cache_ensure_cells":       true,
		"group_cache_cell_skip_prewarm":  false,
		"group_cache_cell_unset_payload": false,
	}
	old, existed := make(map[scm.Symbol]scm.Scmer), make(map[scm.Symbol]bool)
	for name := range wanted {
		key := scm.Symbol(name)
		old[key], existed[key] = scm.Globalenv.Vars[key]
	}
	t.Cleanup(func() {
		for name := range wanted {
			key := scm.Symbol(name)
			if existed[key] {
				scm.Globalenv.Vars[key] = old[key]
			} else {
				delete(scm.Globalenv.Vars, key)
			}
		}
	})
	parsed := scm.Read(t.Name(), "(begin\n"+string(data)+"\n)", false)
	found := make(map[string]bool)
	for _, form := range parsed.Slice()[1:] {
		if !form.IsSlice() {
			continue
		}
		fields := form.Slice()
		if len(fields) != 3 || !fields[0].SymbolEquals("define") || !fields[1].IsSymbol() {
			continue
		}
		name := fields[1].String()
		if _, ok := wanted[name]; !ok {
			continue
		}
		if found[name] {
			t.Fatalf("duplicate actual cache-cell definition %s", name)
		}
		scm.Eval(form, &scm.Globalenv)
		found[name] = true
	}
	for name, required := range wanted {
		if required && !found[name] {
			t.Fatalf("missing actual cache-cell producer dependency %s", name)
		}
	}
	return scm.Globalenv.Vars[scm.Symbol("group_cache_ensure_cells")]
}

// This bounded check looks for the exact native value supplied to the actual
// producer's invocation. It does not infer a procedure's general effects from
// parameter spelling or claim to be a publication-admission classifier.
func requireCacheCellProgramWithoutInvocation(t *testing.T, program, transaction, want scm.Scmer) {
	t.Helper()
	if !program.IsProc() {
		t.Fatalf("fixture retained unexpected callback kind: %v", program.GetTag())
	}
	seen := make(map[*scm.Env]bool)
	for env := program.Proc().En; env != nil && env != &scm.Globalenv; env = env.Outer {
		if seen[env] {
			t.Fatal("unexpected cyclic callback environment")
		}
		seen[env] = true
		for _, value := range env.Vars {
			if value == transaction {
				t.Fatal("constant cache-cell program retained its actual native transaction")
			}
		}
		for _, value := range env.VarsNumbered {
			if value == transaction {
				t.Fatal("constant cache-cell program retained a numbered native transaction")
			}
		}
	}
	if got := scm.Apply(program); !scm.Equal(got, want) {
		t.Fatalf("constant cache-cell program changed its complete result: got %v, want %v", got, want)
	}
}

func cacheCellProgramColumn(t *testing.T, cache *table) *column {
	t.Helper()
	cache.schema.schemalock.RLock()
	defer cache.schema.schemalock.RUnlock()
	for _, col := range cache.Columns {
		if col.Name == "payload" {
			return col
		}
	}
	t.Fatal("actual cache-cell producer omitted its payload declaration")
	return nil
}

func requireCacheCellProgramRows(t *testing.T, cache *table, keys []int64) {
	t.Helper()
	rows := cache.scan(nil, scm.NewSlice(nil), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
		[]string{"k0", "payload"}, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			row := scm.NewSlice([]scm.Scmer{values[1], values[2]})
			return scm.NewSlice(append(values[0].Slice(), row))
		}), scm.NewSlice(nil), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			return scm.NewSlice(append(values[0].Slice(), values[1].Slice()...))
		}), false).Slice()
	sort.Slice(rows, func(i, j int) bool { return rows[i].Slice()[0].Int() < rows[j].Slice()[0].Int() })
	if len(rows) != len(keys) {
		t.Fatalf("complete cache rows: got %d, want %d", len(rows), len(keys))
	}
	for i, row := range rows {
		values := row.Slice()
		if len(values) != 2 || values[0].Int() != keys[i] || !values[1].IsNil() {
			t.Fatalf("cache row %d changed its key/NULL payload: %v", i, row)
		}
	}
}

func TestCacheCellProgramsDoNotRetainTheCreatingTransaction(t *testing.T) {
	const dbName = "test_cache_cell_program_owner"
	const cacheName = ".grp:cell-program-owner"
	setupScanParallelTestTable(t, dbName)
	ensure := loadGroupCacheCellPrograms(t)
	cacheDescription := scm.Apply(scm.Globalenv.Vars[scm.Symbol("make_group_cache")],
		scm.NewString(dbName), scm.NewString(cacheName),
		scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewSymbol(scm.Symbol("point"))})}))
	sources := scm.NewSlice([]scm.Scmer{scm.NewString(dbName), scm.NewString("items")})
	first := NewTxContext(TxCursorStability)
	defer first.Rollback()
	first.beginQuery(nil, 1, "cache-cell program creator")
	firstValue := txContextScmer(first)
	if got := scm.Apply(ensure, cacheDescription, scm.NewString("payload"), firstValue, sources); !got.IsBool() || !got.Bool() {
		t.Fatalf("first actual cache preparation returned %v", got)
	}
	cache := GetDatabase(dbName).GetTable(cacheName)
	if cache == nil || !cache.acquireCacheUse() {
		t.Fatal("actual cache-cell producer did not retain a usable native carrier")
	}
	defer cache.releaseCacheUse()
	col := cacheCellProgramColumn(t, cache)
	originalProgram := col.Computor
	requireCacheCellProgramWithoutInvocation(t, originalProgram, firstValue, scm.NewNil())
	filter, ok := scm.Globalenv.Vars[scm.Symbol("group_cache_cell_skip_prewarm")]
	if !ok {
		t.Fatal("module omitted its retained prewarm program")
	}
	requireCacheCellProgramWithoutInvocation(t, filter, firstValue, scm.NewBool(false))
	cache.Insert([]string{"k0"}, [][]scm.Scmer{{scm.NewInt(1)}, {scm.NewInt(2)}},
		nil, scm.NewNil(), false, nil)
	first.endQuery(1)
	first.Rollback()
	requireCacheCellProgramRows(t, cache, []int64{1, 2})
	second := NewTxContext(TxCursorStability)
	defer second.Rollback()
	second.beginQuery(nil, 2, "warm cache-cell program user")
	secondValue := txContextScmer(second)
	if got := scm.Apply(ensure, cacheDescription, scm.NewString("payload"), secondValue, sources); !got.IsBool() || !got.Bool() {
		t.Fatalf("warm actual cache preparation returned %v", got)
	}
	if current := GetDatabase(dbName).GetTable(cacheName); current != cache {
		t.Fatal("warm program reuse replaced the native carrier")
	}
	col = cacheCellProgramColumn(t, cache)
	if col.Computor != originalProgram {
		t.Fatal("same constant cache-cell definition was rebound to a new invocation")
	}
	requireCacheCellProgramWithoutInvocation(t, col.Computor, firstValue, scm.NewNil())
	requireCacheCellProgramWithoutInvocation(t, col.Computor, secondValue, scm.NewNil())
	requireCacheCellProgramWithoutInvocation(t, filter, secondValue, scm.NewBool(false))
	second.endQuery(2)
	second.Rollback()
	cache.Insert([]string{"k0"}, [][]scm.Scmer{{scm.NewInt(3)}}, nil, scm.NewNil(), false, nil)
	requireCacheCellProgramRows(t, cache, []int64{1, 2, 3})
}

func TestCacheCellProgramChangeKeepsImplicitTransactionRejection(t *testing.T) {
	tbl := setupScanParallelTestTable(t, "test_cache_cell_program_guard")
	tx := NewTxContext(TxCursorStability)
	defer tx.Rollback()
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("tx"): txContextScmer(tx)}, Outer: &scm.Globalenv}
	callback := scm.Eval(scm.Read(t.Name(), `(lambda () tx)`, false), env)
	var failure any
	func() {
		defer func() { failure = recover() }()
		tbl.ComputeColumn(nil, "rejected", nil, callback, nil, scm.NewNil())
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "computed-column function must not read tx or session implicitly") {
		t.Fatalf("implicit transaction callback changed its native rejection: %v", failure)
	}
}
