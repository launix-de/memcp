/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func namedDropFailure(operation func()) (failure any) {
	defer func() { failure = recover() }()
	operation()
	return nil
}

// Native scans own row visibility and inputs; this oracle never reconstructs
// transaction deltas or storage rows from metadata snapshots.
func namedDropRows(t *testing.T, target *table, tx *TxContext, columns []string) [][]scm.Scmer {
	t.Helper()
	var mu sync.Mutex
	var rows [][]scm.Scmer
	target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), columns,
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			rows = append(rows, append([]scm.Scmer(nil), args[1:]...))
			mu.Unlock()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	sort.Slice(rows, func(i, j int) bool { return rows[i][0].Int() < rows[j][0].Int() })
	return rows
}

func TestNamedColumnDropNamespaceAndStrictBoolean(t *testing.T) {
	columns := []*column{{Name: "physical_a", visibleName: "K"}, {Name: "physical_b", visibleName: "K"}}
	exact, folded := false, true
	for _, c := range []struct {
		name string
		mode *bool
		want int
	}{
		{"physical_a", nil, 0}, {"K", nil, -1}, {"physical_a", &exact, -1},
		{"K", &exact, 1}, {"k", &exact, -1}, {"K", &folded, 1}, {"k", &folded, 0},
	} {
		if got := columnDropOrdinal(columns, c.name, c.mode); got != c.want {
			t.Errorf("lookup %q mode%v = %d, want %d", c.name, c.mode, got, c.want)
		}
	}
	if columnDropNameComparison(nil, 0) != nil || columnDropNameComparison([]scm.Scmer{scm.NewNil()}, 0) != nil {
		t.Fatal("nil/omission changed the physical namespace")
	}
	for _, value := range []bool{false, true} {
		mode := columnDropNameComparison([]scm.Scmer{scm.NewBool(value)}, 0)
		if mode == nil || *mode != value {
			t.Fatal("explicit false/true did not retain its named namespace")
		}
	}
	for _, value := range []scm.Scmer{scm.NewInt(0), scm.NewString("false")} {
		if failure := namedDropFailure(func() { columnDropNameComparison([]scm.Scmer{value}, 0) }); failure != "column name comparison requires bool or nil" {
			t.Fatalf("comparison truth coercion was accepted: %v", failure)
		}
	}
}

func TestNamedColumnDropRawBoundaryAndTrueNilLifecycle(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "named-drop-nil-lifecycle", 1)
	if !(*TxContext)(nil).renamePublicColumn(target, "payload", "visible", "payload", storedColumnTypeOf(target.Columns[1]), false) {
		t.Fatal("real rename did not retain its physical predecessor")
	}
	if namedDropFailure(func() { target.DropColumn(nil, "visible", scm.NewNil(), nil) }) == nil {
		t.Fatal("raw physical DROP guessed a visible name")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("raw refusal changed complete native rows")
	}
	calls, nilTx := 0, false
	target.AddTrigger(TriggerDescription{Name: "named-nil-lifecycle", Timing: AfterDropColumn,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			calls++
			nilTx = len(args) == 4 && args[3].IsNil()
			return scm.NewNil()
		})})
	exact := false
	if !target.DropColumn(nil, "visible", scm.NewNil(), &exact) || calls != 1 || !nilTx {
		t.Fatal("named DROP lost true-nil commit/lifecycle semantics")
	}
	if target.DropColumnIfExists(nil, "visible", scm.NewNil(), &exact) || calls != 1 {
		t.Fatal("named absent IF EXISTS mutated or replayed a lifecycle callback")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id"}), [][]scm.Scmer{{scm.NewInt(1)}}) {
		t.Fatal("named retirement changed surviving complete rows")
	}
}

func TestNamedColumnDropRetiredNameUsesCurrentWorkingDeclaration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "named-drop-retired-name", 2)
	if !target.DropColumn(nil, "payload", scm.NewNil(), nil) || !target.CreateColumn(nil, "payload", "TEXT", nil, nil) {
		t.Fatal("real retirement/re-add fixture failed")
	}
	storage, ok := target.ResolveColumnName("payload", false)
	if !ok || storage == "payload" || !target.DroppedColumns["payload"] {
		t.Fatal("re-add did not receive a distinct actual physical incarnation")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id", storage}), [][]scm.Scmer{{scm.NewInt(1), scm.NewNil()}, {scm.NewInt(2), scm.NewNil()}}) {
		t.Fatal("re-add restored retired text instead of complete NULL rows")
	}
	exact := false
	if !target.DropColumn(nil, "payload", scm.NewNil(), &exact) || !target.DroppedColumns[storage] {
		t.Fatal("named exact mode did not retire the current physical incarnation")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id"}), [][]scm.Scmer{{scm.NewInt(1)}, {scm.NewInt(2)}}) {
		t.Fatal("named re-add retirement lost surviving rows")
	}
}

func TestNamedColumnDropOriginalRollbackAndSavepoint(t *testing.T) {
	for _, savepoint := range []bool{false, true} {
		t.Run(fmt.Sprint(savepoint), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "named-drop-rewind", 1)
			owner := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(owner)
			point := owner.CreateSavepoint()
			if !owner.renamePublicColumn(target, "payload", "visible", "payload", storedColumnTypeOf(target.Columns[1]), false) {
				t.Fatal("actual original rename failed")
			}
			exact := false
			if !target.DropColumn(owner, "visible", scm.NewNil(), &exact) || len(target.Columns) != 1 {
				t.Fatal("named drop ignored its current original working declaration")
			}
			if savepoint {
				owner.RollbackToSavepoint(point)
			} else {
				owner.Rollback()
			}
			if len(target.Columns) != 2 || target.Columns[1].Name != "payload" || target.Columns[1].displayName() != "payload" {
				t.Fatal("rewind did not restore exact native name/physical layout")
			}
			var readTx *TxContext
			if savepoint {
				readTx = owner
			}
			if !columnLifecycleRowsEqual(namedDropRows(t, target, readTx, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
				t.Fatal("rewind lost complete native values")
			}
		})
	}
}

func TestNamedColumnDropKeepsExpectedInputCheck(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "named-drop-expected-input", 1)
	if !(*TxContext)(nil).renamePublicColumn(target, "payload", "visible", "payload", storedColumnTypeOf(target.Columns[1]), false) {
		t.Fatal("actual rename failed")
	}
	exact := false
	expected := scm.NewSlice([]scm.Scmer{scm.NewInt(7), scm.NewString(""), scm.NewString(""), scm.NewBool(false)})
	if namedDropFailure(func() { target.DropColumn(nil, "visible", expected, &exact) }) == nil {
		t.Fatal("named selection bypassed the existing expected default-input recipe")
	}
	if len(target.Columns) != 2 || !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("failed expected-input attestation changed declaration/rows")
	}
}

func TestNamedColumnDropRuntimeCacheUsesExistingOwner(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "named-drop-cache", 0)
	target, _ := CreateTable(nil, source.schema.Name, ".prejoin:named-drop", Cache, false)
	target.CreateColumn(nil, "id", "INT", nil, nil)
	target.CreateColumn(nil, "payload", "TEXT", nil, nil)
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("kept")}, {scm.NewInt(2), scm.NewNil()}}, nil, scm.NewNil(), false, nil)
	exact := false
	if !target.RuntimeOnly || target.DropColumnIfExists(nil, "absent", scm.NewNil(), &exact) || !target.DropColumn(nil, "payload", scm.NewNil(), &exact) {
		t.Fatal("runtime cache did not retain actual native DROP/noop ownership")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id"}), [][]scm.Scmer{{scm.NewInt(1)}, {scm.NewInt(2)}}) {
		t.Fatal("runtime named DROP changed complete surviving rows")
	}
}

func TestNamedColumnDropScopedHeaderAndForeignOwner(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "named-drop-scoped", 0)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	scope := newRelationScope(relationScopeOwnerFor(owner.Session), nil, relationCallerData, true)
	t.Cleanup(scope.close)
	definitions := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("Payload"), scm.NewString("TEXT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
	})
	options := scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("memory"), scm.NewString("ephemeral"), scm.NewBool(true), scm.NewString("scope"), scm.NewAny(scope), scm.NewString("scope_key"), scm.NewString("named_drop_slot")})
	if !nativeCreateTable(scm.NewString(anchor.schema.Name), scm.NewString(".named-drop-scoped"), definitions, options, scm.NewBool(false), txContextScmer(owner)).Bool() {
		t.Fatal("actual scoped constructor failed")
	}
	target := scope.schemaTable("named_drop_slot", owner)
	target.Insert([]string{"id", "Payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("kept")}, {scm.NewInt(2), scm.NewNil()}}, nil, scm.NewNil(), false, nil, owner)
	point := owner.CreateSavepoint()
	exact, folded := false, true
	if target.DropColumnIfExists(owner, "payload", scm.NewNil(), &exact) {
		t.Fatal("named exact mode folded a scoped name")
	}
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	if namedDropFailure(func() { target.DropColumn(foreign, "Payload", scm.NewNil(), &exact) }) == nil {
		t.Fatal("named lookup replaced the actual scoped original/connection owner")
	}
	if !target.DropColumn(owner, "payload", scm.NewNil(), &folded) || target.DropColumnIfExists(owner, "payload", scm.NewNil(), &folded) {
		t.Fatal("scoped named DROP reread the public preimage instead of its selected working layout")
	}
	owner.RollbackToSavepoint(point)
	if !columnLifecycleRowsEqual(namedDropRows(t, target, owner, []string{"id", "Payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("kept")}, {scm.NewInt(2), scm.NewNil()}}) {
		t.Fatal("scoped rewind lost complete text/NULL rows")
	}
}

func TestNamedColumnDropSelectsAfterActualWriterWait(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "named-drop-after-writer", 1)
	owner := statementAdmissionTransaction(false)
	owner.writeSchema(target.schema)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan any, 1)
	joined := false
	defer func() {
		cancel()
		rollbackStatementAdmissionTransaction(owner)
		if !joined {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("named DROP did not retire after actual writer release/cancellation")
			}
		}
	}()
	folded := true
	go func() {
		done <- namedDropFailure(func() {
			schemaAutocommit(func(current *TxContext) {
				current.invocationContext = ctx
				if !target.DropColumn(current, "payload", scm.NewNil(), &folded) {
					panic("current named target was not retired")
				}
			})
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		target.schema.definitionMu.mu.Lock()
		waiting = target.schema.definitionMu.changed != nil
		target.schema.definitionMu.mu.Unlock()
		if waiting {
			break
		}
		select {
		case result := <-done:
			joined = true
			t.Fatalf("named DROP bypassed actual writer wait: %v", result)
		default:
			runtime.Gosched()
		}
	}
	if !waiting {
		t.Fatal("named DROP never reached actual definition wait")
	}
	if !owner.renamePublicColumn(target, "payload", "keeper", "payload", storedColumnTypeOf(target.Columns[1]), false) || !target.CreateColumn(owner, "payload", "TEXT", nil, nil) {
		t.Fatal("actual ready writer did not replace the visible target")
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		joined = true
		if result != nil {
			t.Fatal(result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("named DROP did not complete after actual writer publication")
	}
	if !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) || !target.ShowColumn("payload", false, nil).IsNil() || target.ShowColumn("keeper", false, nil).IsNil() {
		t.Fatal("a pre-lease name lookup retired the renamed predecessor instead of the current target")
	}
}

func TestNamedColumnDropBuiltinRejectsUnrelatedOrCoercedMode(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "named-drop-builtin-guard", 1)
	call := scm.Globalenv.Vars[scm.Symbol("altertable")]
	if failure := namedDropFailure(func() {
		scm.Apply(call, NewTableScmer(target), scm.NewString("engine"), scm.NewString("memory"), scm.NewNil(), scm.NewNil(), scm.NewNil())
	}); failure != "column name comparison is only valid for column DROP" {
		t.Fatalf("unrelated sixth operand was ignored: %v", failure)
	}
	if failure := namedDropFailure(func() {
		scm.Apply(call, NewTableScmer(target), scm.NewString("drop"), scm.NewString("payload"), scm.NewNil(), scm.NewNil(), scm.NewInt(0))
	}); failure != "column name comparison requires bool or nil" {
		t.Fatalf("numeric false was coerced into a named request: %v", failure)
	}
	if target.PersistencyMode != Safe || len(target.Columns) != 2 || !columnLifecycleRowsEqual(namedDropRows(t, target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("invalid namespace request changed native state")
	}
}
