/* Copyright (C) 2026 Carl-Philip Haensch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sync"
	"testing"

	"github.com/launix-de/memcp/scm"
)

// Exercise the actual registered native trigger, mutation owner and carrier
// contents. No test-side key equality implements the generated predicate.
func TestKeytableCleanupSeparatesNullFromZero(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, composite := range []bool{false, true} {
			for _, deletion := range []bool{false, true} {
				t.Run(fmt.Sprintf("mode%d/composite%t/delete%t", mode, composite, deletion), func(t *testing.T) {
					base := setupScanParallelTestTable(t, "keytable_null_identity")
					base.CreateColumn(nil, "k", "INT", nil, nil)
					carrier, _ := CreateTable(nil, base.schema.Name, ".grp:null_cleanup", Memory, false)
					carrier.CreateColumn(nil, "k", "INT", nil, nil)
					columns := []string{"k"}
					pairs := []scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewString("k"), scm.NewString("k")})}
					if composite {
						base.CreateColumn(nil, "k2", "INT", nil, nil)
						carrier.CreateColumn(nil, "k2", "INT", nil, nil)
						columns = append(columns, "k2")
						pairs = append(pairs, scm.NewSlice([]scm.Scmer{scm.NewString("k2"), scm.NewString("k2")}))
					}
					carrier.Unique = []uniqueKey{{Id: "group_key", Cols: columns, NullsNotDistinct: true}}
					scm.Apply(scm.Globalenv.Vars["register_keytable_cleanup"], NewTableScmer(base), NewTableScmer(carrier),
						scm.NewString("items"), scm.NewSlice(pairs))
					inputColumns := append([]string{"id"}, columns...)
					rows := [][]scm.Scmer{{scm.NewInt(1), scm.NewNil()}, {scm.NewInt(2), scm.NewInt(1)}}
					if deletion {
						rows = append(rows, []scm.Scmer{scm.NewInt(3), scm.NewInt(0)})
					}
					if composite {
						for i := range rows {
							rows[i] = append(rows[i], scm.NewInt(7))
						}
					}
					base.Insert(inputColumns, rows, nil, scm.NewNil(), false, nil)
					initial := []scm.Scmer{scm.NewNil(), scm.NewInt(1)}
					if deletion {
						initial = append(initial, scm.NewInt(0))
					}
					assertNullCleanupKeys(t, carrier, nil, columns, initial)
					tx := NewTxContext(mode)
					tx.Session = scm.NewSession()
					scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
					defer rollbackStatementAdmissionTransaction(tx)
					if deletion {
						mutateNullCleanupRow(t, base, tx, 1, scm.NewNil(), true)
						assertNullCleanupKeys(t, carrier, tx, columns, []scm.Scmer{scm.NewInt(0), scm.NewInt(1)})
					} else {
						sp := tx.CreateSavepoint()
						mutateNullCleanupRow(t, base, tx, 1, scm.NewInt(0), false)
						assertNullCleanupKeys(t, carrier, tx, columns, []scm.Scmer{scm.NewInt(0), scm.NewInt(1)})
						tx.RollbackToSavepoint(sp)
						assertNullCleanupKeys(t, carrier, tx, columns, initial)
						mutateNullCleanupRow(t, base, tx, 1, scm.NewInt(0), false)
						mutateNullCleanupRow(t, base, tx, 1, scm.NewNil(), false)
						assertNullCleanupKeys(t, carrier, tx, columns, initial)
					}
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
					if deletion {
						assertNullCleanupKeys(t, carrier, nil, columns, []scm.Scmer{scm.NewInt(0), scm.NewInt(1)})
					} else {
						assertNullCleanupKeys(t, carrier, nil, columns, initial)
					}
				})
			}
		}
	}
}

func mutateNullCleanupRow(t *testing.T, tbl *table, tx *TxContext, id int64, value scm.Scmer, remove bool) {
	t.Helper()
	event, columns := nativeMutationUpdate, []string{"k"}
	if remove {
		event, columns = nativeMutationDelete, nil
	}
	result := withTableMutation([]*table{tbl}, nativeMutationDescriptor{event: event, columns: columns}, tx, tx.Session,
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			binding := scmerToTxContext(args[0])
			return tbl.scan(binding, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
				[]string{"id"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewBool(args[0].Int() == id) }),
				[]string{"$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					if remove {
						scm.Apply(args[1])
					} else {
						scm.Apply(args[1], scm.NewSlice([]scm.Scmer{scm.NewString("k"), value}))
					}
					return scm.NewInt(args[0].Int() + 1)
				}), scm.NewInt(0), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					return scm.NewInt(args[0].Int() + args[1].Int())
				}), false)
		}))
	if result.Int() != 1 {
		t.Fatalf("mutated %d rows, want 1", result.Int())
	}
}

func assertNullCleanupKeys(t *testing.T, tbl *table, tx *TxContext, columns []string, expected []scm.Scmer) {
	t.Helper()
	var mu sync.Mutex
	var rows [][]scm.Scmer
	tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), columns,
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			defer mu.Unlock()
			rows = append(rows, append([]scm.Scmer(nil), args[1:]...))
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	if len(rows) != len(expected) {
		t.Fatalf("carrier has %d complete keys, want %d", len(rows), len(expected))
	}
	for _, want := range expected {
		matches := 0
		for _, row := range rows {
			if len(row) != len(columns) {
				t.Fatal("carrier row width changed")
			}
			if row[0].IsNil() == want.IsNil() && (want.IsNil() || (row[0].IsInt() && row[0].Int() == want.Int())) {
				if len(row) == 2 && (!row[1].IsInt() || row[1].Int() != 7) {
					t.Fatal("composite suffix changed")
				}
				matches++
			}
		}
		if matches != 1 {
			t.Fatal("carrier lost or duplicated an exact NULL/integer coordinate")
		}
	}
}

// A point probe must preserve the whole duplicate group until its last source
// row is removed, without merging the neighboring zero-valued group.
func TestKeytableCleanupKeepsDuplicateNullUntilLastRow(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, composite := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode%d/composite%t", mode, composite), func(t *testing.T) {
				base := setupScanParallelTestTable(t, "keytable_duplicate_null")
				base.CreateColumn(nil, "k", "INT", nil, nil)
				carrier, _ := CreateTable(nil, base.schema.Name, ".grp:duplicate_null", Memory, false)
				carrier.CreateColumn(nil, "k", "INT", nil, nil)
				columns := []string{"k"}
				pairs := []scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewString("k"), scm.NewString("k")})}
				if composite {
					base.CreateColumn(nil, "k2", "INT", nil, nil)
					carrier.CreateColumn(nil, "k2", "INT", nil, nil)
					columns = append(columns, "k2")
					pairs = append(pairs, scm.NewSlice([]scm.Scmer{scm.NewString("k2"), scm.NewString("k2")}))
				}
				carrier.Unique = []uniqueKey{{Id: "group_key", Cols: columns, NullsNotDistinct: true}}
				scm.Apply(scm.Globalenv.Vars["register_keytable_cleanup"], NewTableScmer(base), NewTableScmer(carrier), scm.NewString("items"), scm.NewSlice(pairs))
				rows := [][]scm.Scmer{{scm.NewInt(1), scm.NewNil()}, {scm.NewInt(2), scm.NewNil()}, {scm.NewInt(3), scm.NewInt(0)}}
				if composite {
					for i := range rows {
						rows[i] = append(rows[i], scm.NewInt(7))
					}
				}
				base.Insert(append([]string{"id"}, columns...), rows, nil, scm.NewNil(), false, nil)
				original := []scm.Scmer{scm.NewNil(), scm.NewInt(0)}
				assertNullCleanupKeys(t, carrier, nil, columns, original)
				tx := NewTxContext(mode)
				tx.Session = scm.NewSession()
				scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
				defer rollbackStatementAdmissionTransaction(tx)
				mutateNullCleanupRow(t, base, tx, 1, scm.NewNil(), true)
				assertNullCleanupKeys(t, carrier, tx, columns, original)
				savepoint := tx.CreateSavepoint()
				mutateNullCleanupRow(t, base, tx, 2, scm.NewNil(), true)
				assertNullCleanupKeys(t, carrier, tx, columns, []scm.Scmer{scm.NewInt(0)})
				tx.RollbackToSavepoint(savepoint)
				assertNullCleanupKeys(t, carrier, tx, columns, original)
				mutateNullCleanupRow(t, base, tx, 2, scm.NewNil(), true)
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				assertNullCleanupKeys(t, carrier, nil, columns, []scm.Scmer{scm.NewInt(0)})
			})
		}
	}
}
