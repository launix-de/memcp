/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "sort"
import "testing"
import "github.com/launix-de/memcp/scm"

// Read through the real native consumer, including declaration-owned values.
func assertDeclarationEventRows(t *testing.T, target *table, tx *TxContext, columns []string, want [][]scm.Scmer) {
	t.Helper()
	merge := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		return scm.NewSlice(append(append([]scm.Scmer(nil), a[0].Slice()...), a[1].Slice()...))
	})
	got := target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), columns,
		scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			row := scm.NewSlice(append([]scm.Scmer(nil), a[1:]...))
			return scm.NewSlice(append(append([]scm.Scmer(nil), a[0].Slice()...), row))
		}), scm.NewSlice(nil), merge, false).Slice()
	sort.Slice(got, func(i, j int) bool { return got[i].Slice()[0].Int() < got[j].Slice()[0].Int() })
	if len(got) != len(want) {
		t.Fatalf("complete rows = %d, want %d", len(got), len(want))
	}
	for i, entry := range got {
		row := entry.Slice()
		if len(row) != len(want[i]) {
			t.Fatal("complete row width changed")
		}
		for j, value := range row {
			expected := want[i][j]
			if value.IsInt() != expected.IsInt() || value.IsString() != expected.IsString() ||
				value.IsNil() != expected.IsNil() || !scm.Equal(value, expected) {
				t.Fatalf("complete typed row changed at %d/%d", i, j)
			}
		}
	}
}

func TestOrdinaryDeclarationRejectsMismatchedCheckedSink(t *testing.T) {
	for _, mode := range []TxMode{TxACID, TxCursorStability} {
		for _, sink := range []string{"update", "insert"} {
			t.Run(fmt.Sprintf("%d/%s", mode, sink), func(t *testing.T) {
				target, _ := createDurabilityTestTable(t, "ordinary-declaration-event", 1)
				tx := NewTxContext(mode)
				tx.Session = scm.NewSession()
				scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
				defer rollbackStatementAdmissionTransaction(tx)
				target.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("null"), scm.NewBool(false), scm.NewString("default"), scm.NewInt(3)})
				if !tx.schemaDeclarationRowSource(target) {
					t.Fatal("original strong declaration source was not selected")
				}
				failure := schemaSourceCaught(func() {
					if sink == "update" {
						schemaSourcePayload(target, tx, nativeMutationInsert, "forbidden")
					} else {
						withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"payload"}}, tx, tx.Session,
							scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
								return scm.NewInt(int64(target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("forbidden")}}, nil, scm.NewNil(), false, nil, scmerToTxContext(a[0]))))
							}))
					}
				})
				wantFailure := "private declaration input requires its checked UPDATE producer"
				if sink == "insert" {
					wantFailure = "private declaration input requires its checked INSERT producer without collision callbacks"
				}
				if failure != wantFailure || tx.State != TxActive {
					t.Fatalf("sink refusal/state = %v/%v", failure, tx.State)
				}
				assertDeclarationEventRows(t, target, tx, []string{"id", "payload", "flag"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewInt(3)}})
				assertDeclarationEventRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
				tx.Rollback()
				assertDeclarationEventRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			})
		}
	}
}

func TestOrdinaryDeclarationRetainsMatchingCheckedUpdateAndInsert(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "ordinary-declaration-matching-event", 1)
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	defer rollbackStatementAdmissionTransaction(tx)
	target.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(3)})
	if result := schemaSourcePayload(target, tx, nativeMutationUpdate, "changed"); result.Int() != 1 {
		t.Fatal("matching UPDATE did not visit its whole row")
	}
	withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert}, tx, tx.Session,
		scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			if input := scmerToTxContext(a[0]).mutationInputFor(target); input == nil || input.event != nativeMutationInsert {
				t.Fatal("matching INSERT did not retain its actual event input")
			}
			return scm.NewInt(int64(target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("new")}}, nil, scm.NewNil(), false, nil, scmerToTxContext(a[0]))))
		}))
	assertDeclarationEventRows(t, target, tx, []string{"id", "payload", "flag"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("changed"), scm.NewInt(3)}, {scm.NewInt(2), scm.NewString("new"), scm.NewInt(3)}})
	tx.Rollback()
	assertDeclarationEventRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}
