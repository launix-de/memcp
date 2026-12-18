/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "testing"
import "github.com/launix-de/memcp/scm"

// A source declaration owns stored row input, not the lifetime of query caches.
// Preparing a derived field after the checked producer binds its input must
// retain actual read/invalidation behavior for the columns this UPDATE changes.
func TestOrdinaryDeclarationUpdateRetainsLateDerivedComputor(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "declaration-late-derived-input", 3)
	target.CreateColumn(nil, "value", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(10)})
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	defer rollbackStatementAdmissionTransaction(tx)
	target.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(3)})
	var warmed int64
	withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"value"}}, tx, tx.Session,
		scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			bound := scmerToTxContext(a[0])
			input := bound.mutationInputFor(target)
			if input == nil || input.event != nativeMutationUpdate {
				panic("late-cache fixture lacks its checked UPDATE input")
			}
			for _, c := range input.columns {
				if c.Name == "late_double" {
					panic("derived field existed before producer input setup")
				}
			}
			computor := scm.Eval(scm.Read("late derived native fixture", `(lambda (value) (* value 2))`, true), &scm.Globalenv)
			nativeCreateColumn(NewTableScmer(target), scm.NewString("late_double"), scm.NewString("INT"), scm.NewSlice(nil),
				scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)}),
				scm.NewSlice([]scm.Scmer{scm.NewString("value")}), computor, txContextScmer(bound))
			plus := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewInt(a[0].Int() + a[1].Int()) })
			// Warm every exact original tuple under the SAME bound source before
			// any UPDATE callback. Unknown late-field errors remain real failures.
			warmed = target.scan(bound, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "payload", "value", "flag", "late_double"},
				scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
					id := a[1].Int()
					if !a[1].IsInt() || id < 1 || id > 3 || !a[2].IsString() || a[2].String() != fmt.Sprintf("row-%08d", id) ||
						!a[3].IsInt() || a[3].Int() != 10 || !a[4].IsInt() || a[4].Int() != 3 || !a[5].IsInt() || a[5].Int() != 20 {
						panic("late derived warm changed a complete original typed row")
					}
					return scm.NewInt(a[0].Int() + 1)
				}), scm.NewInt(0), plus, false).Int()
			return target.scan(bound, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
				scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "value", "$update"},
				scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
					scm.Apply(a[3], scm.NewSlice([]scm.Scmer{scm.NewString("value"), scm.NewInt(a[2].Int() + a[1].Int())}))
					return scm.NewInt(a[0].Int() + 1)
				}), scm.NewInt(0), plus, false)
		}))
	if warmed != 3 {
		t.Fatalf("warm original rows = %d, want3", warmed)
	}
	var changed, original [][]scm.Scmer
	for id := int64(1); id <= 3; id++ {
		payload := scm.NewString(fmt.Sprintf("row-%08d", id))
		changed = append(changed, []scm.Scmer{scm.NewInt(id), payload, scm.NewInt(10 + id), scm.NewInt(3), scm.NewInt((10 + id) * 2)})
		original = append(original, []scm.Scmer{scm.NewInt(id), payload, scm.NewInt(10), scm.NewInt(20)})
	}
	assertDeclarationEventRows(t, target, tx, []string{"id", "payload", "value", "flag", "late_double"}, changed)
	tx.Rollback()
	assertDeclarationEventRows(t, target, nil, []string{"id", "payload", "value", "late_double"}, original)
}

// Unlike a per-record cache, the aggregate's physical cache row survives the
// source UPDATE. A stale warm value therefore cannot hide behind a new RecID.
// The shared computor reads committed source rows (nil), so inspect it only
// after this original transaction's actual commit/rollback decision.
func TestOrdinaryDeclarationRetainsLateExternalCacheHeaders(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			source, _ := createDurabilityTestTable(t, "declaration-late-cache-header", 3)
			source.CreateColumn(nil, "value", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(10)})
			cache, _ := CreateTable(nil, source.schema.Name, ".late:declaration-cache", Cache, false)
			cache.RuntimeOnly = true
			cache.CreateColumn(nil, "id", "INT", nil, nil)
			cache.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(0)}}, nil, scm.NewNil(), false, nil)
			t.Cleanup(func() {
				if cache.schema.tables.Get(cache.Name) == cache {
					DropTable(nil, cache.schema.Name, cache.Name, true)
				}
				GlobalCache.Stat()
			})
			tx := NewTxContext(TxACID)
			tx.Session = scm.NewSession()
			scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
			defer rollbackStatementAdmissionTransaction(tx)
			source.CreateColumn(tx, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(3)})
			withTableMutation([]*table{source}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: []string{"value"}}, tx, tx.Session,
				scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
					bound := scmerToTxContext(a[0])
					input := bound.mutationInputFor(source)
					if input == nil || len(input.afterUpdate) != 0 {
						panic("late cache fixture lacks its empty initial UPDATE program packet")
					}
					formula := fmt.Sprintf(`(lambda () (scan nil (table %q false %q false nil) (list) (list) (list) (lambda () true) (list "value") (lambda (acc value) (+ acc value)) 0 +))`, source.schema.Name, source.Name)
					computor := scm.Eval(scm.Read("late external cache fixture", formula, true), &scm.Globalenv)
					nativeCreateColumn(NewTableScmer(cache), scm.NewString("total"), scm.NewString("INT"), scm.NewSlice(nil),
						scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)}), scm.NewSlice(nil), computor, scm.NewNil())
					if got := catalogRuntimeDropTotal(cache); got != 30 {
						panic("late aggregate did not warm its exact committed original source")
					}
					lateHeader := false
					for _, header := range source.GetTriggers(AfterUpdate, nil, nativeTriggerProfileFor(bound), nil) {
						lateHeader = lateHeader || header.cacheTarget == cache
					}
					if !lateHeader {
						panic("late aggregate did not register an actual source dependency header")
					}
					return source.scan(bound, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
						scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "value", "$update"},
						scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
							scm.Apply(a[3], scm.NewSlice([]scm.Scmer{scm.NewString("value"), scm.NewInt(a[2].Int() + a[1].Int())}))
							return scm.NewInt(a[0].Int() + 1)
						}), scm.NewInt(0), scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewInt(a[0].Int() + a[1].Int()) }), false)
				}))
			var pending [][]scm.Scmer
			for id := int64(1); id <= 3; id++ {
				pending = append(pending, []scm.Scmer{scm.NewInt(id), scm.NewString(fmt.Sprintf("row-%08d", id)), scm.NewInt(10 + id), scm.NewInt(3)})
			}
			assertDeclarationEventRows(t, source, tx, []string{"id", "payload", "value", "flag"}, pending)
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			} else {
				tx.Rollback()
			}
			columns, want := []string{"id", "payload", "value"}, make([][]scm.Scmer, 0, 3)
			for id := int64(1); id <= 3; id++ {
				value := int64(10)
				if commit {
					value += id
				}
				row := []scm.Scmer{scm.NewInt(id), scm.NewString(fmt.Sprintf("row-%08d", id)), scm.NewInt(value)}
				if commit {
					row = append(row, scm.NewInt(3))
				}
				want = append(want, row)
			}
			if commit {
				columns = append(columns, "flag")
			}
			assertDeclarationEventRows(t, source, nil, columns, want)
			total := int64(30)
			if commit {
				total = 36
			}
			assertDeclarationEventRows(t, cache, nil, []string{"id", "total"}, [][]scm.Scmer{{scm.NewInt(0), scm.NewInt(total)}})
		})
	}
}
