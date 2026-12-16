/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"
import "fmt"
import "github.com/launix-de/memcp/scm"

func TestStoredColumnRetirementFencesLifecyclePublication(t *testing.T) {
	for _, savepoint := range []bool{false, true} {
		name := "rollback"
		if savepoint {
			name = "savepoint"
		}
		t.Run(name, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "tcolumnretirelifecycle", 1)
			tx := NewTxContext(TxACID)
			defer func() {
				if tx.State == TxActive {
					tx.Rollback()
				}
			}()
			sp := tx.CreateSavepoint()
			if !tx.dropPublicColumn(tbl, "payload", false, scm.NewNil(), nil) {
				t.Fatal("stored declaration was not retired")
			}
			trigger := TriggerDescription{Name: ".retire-lifecycle-proof", Timing: AfterDropColumn, IsSystem: true,
				Func: scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: scm.NewBool(true), En: &scm.Globalenv})}
			var failure any
			func() { defer func() { failure = recover() }(); tbl.AddTrigger(trigger) }()
			if failure == nil {
				t.Fatal("late lifecycle publication was accepted")
			}
			if len(tbl.Triggers) != 0 || len(tbl.columnDeclarationsForTx(tx)) != 1 || len(tbl.Columns) != 1 {
				t.Fatal("rejected lifecycle changed the trigger list or selected/public declarations")
			}
			if savepoint {
				tx.RollbackToSavepoint(sp)
			} else {
				tx.Rollback()
			}
			tbl.AddTrigger(trigger)
			if len(tbl.Triggers) != 1 || tbl.Triggers[0].Name != trigger.Name || len(tbl.columnDeclarationsForTx(tx)) != 2 {
				t.Fatal("retirement rewind did not reopen the native lifecycle publication owner")
			}
			if tx.State == TxActive {
				tx.Rollback()
			}
			assertInitializedColumn(t, tbl, "payload", scm.NewString("row-00000001"), 1)
		})
	}
}

func TestStoredColumnRetirementAndLifecyclePublicationHaveOneWinner(t *testing.T) {
	for trial := 0; trial < 8; trial++ {
		t.Run(fmt.Sprintf("race-%d", trial), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "schema-column-lifecycle-race", 1)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			// Retain the actual original schema/input before releasing both
			// contenders; neither goroutine invents a declaration capability.
			tx.recordSchema(target, false, nil)
			tx.claimSchemaNativeInput(target)
			trigger := TriggerDescription{Name: ".concurrent-column-lifecycle", Timing: AfterDropColumn, IsSystem: true,
				Func: scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: scm.NewBool(true), En: &scm.Globalenv})}
			start := make(chan struct{})
			retired, published := make(chan any, 1), make(chan any, 1)
			go func() {
				var failure any
				defer func() { failure = recover(); retired <- failure }()
				<-start
				if !tx.dropPublicColumn(target, "payload", false, scm.NewNil(), nil) {
					panic("stored declaration was not retired")
				}
			}()
			go func() {
				var failure any
				defer func() { failure = recover(); published <- failure }()
				<-start
				target.AddTrigger(trigger)
			}()
			close(start)
			dropFailure, triggerFailure := <-retired, <-published
			if (dropFailure == nil) == (triggerFailure == nil) {
				t.Fatalf("retirement/publication did not select one actual owner: drop=%v trigger=%v", dropFailure, triggerFailure)
			}
			if dropFailure == nil {
				if fmt.Sprint(triggerFailure) != "native lifecycle publication conflicts with pending column retirement" || len(target.Columns) != 1 || len(target.Triggers) != 0 {
					t.Fatalf("late lifecycle publication crossed accepted retirement: %v", triggerFailure)
				}
			} else {
				if fmt.Sprint(dropFailure) != "transactional column retirement requires lifecycle consumers to be removed" || len(target.Columns) != 2 || len(target.Triggers) != 1 || target.Triggers[0].Name != trigger.Name {
					t.Fatalf("retirement crossed an existing lifecycle consumer: %v", dropFailure)
				}
			}
			tx.Rollback()
			if len(target.Columns) != 2 {
				t.Fatal("rollback did not restore the complete declaration")
			}
			assertInitializedColumn(t, target, "payload", scm.NewString("row-00000001"), 1)
		})
	}
}

func TestSchemaColumnRetirementIntrinsicallyRetiresDefaultAtomically(t *testing.T) {
	for _, kind := range []string{"constant", "named", "deferred"} {
		t.Run(kind, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "column_intrinsic_default_"+kind, 0)
			recipe := []scm.Scmer{scm.NewString("fallback"), scm.NewString(""), scm.NewString(""), scm.NewBool(false)}
			if kind == "named" {
				recipe[2] = scm.NewString("DF_payload")
			}
			if kind == "deferred" {
				recipe[0] = scm.NewNil()
				recipe[1] = scm.NewString("CAST('future' AS TEXT)")
				recipe[2] = scm.NewString("DF_future")
				recipe[3] = scm.NewBool(true)
			}
			target.AlterColumn(nil, "payload", "default_declaration", scm.NewSlice(recipe))
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(11), scm.NewString("committed")}}, nil, scm.NewNil(), false, nil)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(12), scm.NewString("private")}}, nil, scm.NewNil(), false, nil, tx)
			before := target.schema.catalogRowsLocked(tx)
			point := tx.CreateSavepoint()
			if !tx.dropPublicColumn(target, "payload", false, scm.NewSlice(recipe), nil) {
				t.Fatal("defaulted column was not retired")
			}
			if len(target.Columns) != 1 || target.Columns[0].Name != "id" {
				t.Fatal("retirement left an intermediate default-cleared header")
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id"}, [][]scm.Scmer{{scm.NewInt(11)}, {scm.NewInt(12)}})
			tx.RollbackToSavepoint(point)
			if len(target.Columns) != 2 {
				t.Fatal("rewind did not restore the retiring column")
			}
			requireExpectedStoredColumnInput(target.Columns[1], scm.NewSlice(recipe))
			after := target.schema.catalogRowsLocked(tx)
			if catalogFingerprint(catalogColumns, before[catalogColumns]) != catalogFingerprint(catalogColumns, after[catalogColumns]) {
				t.Fatal("rewind changed authoritative default declarations")
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(11), scm.NewString("committed")}, {scm.NewInt(12), scm.NewString("private")}})
			tx.Rollback()
			requireExpectedStoredColumnInput(target.Columns[1], scm.NewSlice(recipe))
			assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(11), scm.NewString("committed")}})
		})
	}
}

func TestRejectedColumnRetirementNeverPublishesDefaultClearPrefix(t *testing.T) {
	for _, guard := range []string{"key", "foreign", "lifecycle", "expected-input"} {
		t.Run(guard, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "column_default_refusal_"+guard, 0)
			recipe := scm.NewSlice([]scm.Scmer{scm.NewString("keep"), scm.NewString(""), scm.NewString("DF_kept"), scm.NewBool(false)})
			target.AlterColumn(nil, "payload", "default_declaration", recipe)
			if guard == "key" {
				createTableKey(target, uniqueKey{Id: "payload_dependency", Cols: []string{"payload"}}, nil)
			}
			if guard == "foreign" {
				parent, _ := CreateTable(nil, target.schema.Name, "default_retirement_parent", Safe, false)
				parent.CreateColumn(nil, "id", "INT", nil, nil)
				parent.CreateColumn(nil, "payload", "TEXT", nil, nil)
				createTableKey(parent, uniqueKey{Id: "parent_payload_unique", Cols: []string{"payload"}}, nil)
				parent.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("unchanged")}}, nil, scm.NewNil(), false, nil)
				var setup *TxContext
				setup.stageCatalogForeign(target, parent, foreignKey{Id: "payload_foreign", Tbl1: target.Name, Cols1: []string{"payload"}, Tbl2: parent.Name, Cols2: []string{"payload"}, Updatemode: RESTRICT, Deletemode: RESTRICT}, nil, true, foreignUniqueReference)
			}
			if guard == "lifecycle" {
				target.AddTrigger(TriggerDescription{Name: ".default_retirement_lifecycle", Timing: AfterDropColumn, IsSystem: true, Func: scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: scm.NewBool(true), En: &scm.Globalenv})})
			}
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(21), scm.NewString("unchanged")}}, nil, scm.NewNil(), false, nil)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			before := target.schema.catalogRowsLocked(tx)
			expected := recipe
			if guard == "expected-input" {
				expected = scm.NewSlice([]scm.Scmer{scm.NewString("stale"), scm.NewString(""), scm.NewString("DF_kept"), scm.NewBool(false)})
			}
			var failure any
			func() {
				defer func() { failure = recover() }()
				tx.dropPublicColumn(target, "payload", false, expected, nil)
			}()
			if failure == nil {
				t.Fatal("dependency/stale recipe did not refuse the retirement")
			}
			if len(target.Columns) != 2 {
				t.Fatal("refused retirement changed the full declaration")
			}
			requireExpectedStoredColumnInput(target.Columns[1], recipe)
			after := target.schema.catalogRowsLocked(tx)
			for _, rel := range []catalogRelationID{catalogColumns, catalogKeys, catalogKeyColumns, catalogForeignKeys, catalogForeignKeyColumns, catalogTriggers} {
				if catalogFingerprint(rel, before[rel]) != catalogFingerprint(rel, after[rel]) {
					t.Fatalf("refusal published a default-clear/dependency prefix in %s", catalogRelations[rel].name)
				}
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(21), scm.NewString("unchanged")}})
			if guard == "foreign" {
				parent := target.schema.GetTableForTx("default_retirement_parent", false, tx)
				assertSchemaCompositionRows(t, parent, tx, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("unchanged")}})
			}

		})
	}
}

func TestSchemaColumnRetirementRestoresExactNativeCalendarDefault(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "column_native_calendar_default", 0)
	value := scm.NewDateWithZone(1700000000, 17)
	recipe := scm.NewSlice([]scm.Scmer{value, scm.NewString(""), scm.NewString(""), scm.NewBool(false)})
	target.CreateColumn(nil, "created_at", "DATETIME", nil, []scm.Scmer{scm.NewString("default"), value})
	target.Insert([]string{"id", "payload", "created_at"}, [][]scm.Scmer{{scm.NewInt(31), scm.NewString("committed"), value}}, nil, scm.NewNil(), false, nil)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	point := tx.CreateSavepoint()
	if !tx.dropPublicColumn(target, "created_at", false, recipe, nil) {
		t.Fatal("native-date default retirement failed")
	}
	tx.RollbackToSavepoint(point)
	if len(target.Columns) != 3 {
		t.Fatal("native-date column was not restored")
	}
	restored := target.Columns[2]
	requireExpectedStoredColumnInput(restored, recipe)
	if restored.Default.GetTag() != scm.TagDate || restored.Default.Int() != value.Int() || restored.Default.DateZone() != value.DateZone() {
		t.Fatal("schema Undo changed the exact native default calendar tag/zone")
	}
	assertSchemaCompositionRows(t, target, tx, []string{"id", "payload", "created_at"}, [][]scm.Scmer{{scm.NewInt(31), scm.NewString("committed"), value}})
	tx.Rollback()
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload", "created_at"}, [][]scm.Scmer{{scm.NewInt(31), scm.NewString("committed"), value}})
}
