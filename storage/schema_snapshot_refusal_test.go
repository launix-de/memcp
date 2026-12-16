/* Copyright (C) 2026 Carl-Philip Haensch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestSchemaRefusalRetainsUnchangedPublicationAndIndependentMaintenance(t *testing.T) {
	for _, publication := range []string{"unchanged", "runtime_column", "statistics"} {
		t.Run(publication, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "refusal_snapshot_"+publication, 1)
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			owner := tx.transactionState
			before, names := target.showColumnsSnapshot.Load(), target.columnNamesSnapshot.Load()
			var maintained *tableShowColumnsSnapshot
			var maintainedToken uint64
			requirePanic(t, func() {
				schemaMutation(tx, []*table{target}, schemaMutationDefinitions, func(binding *TxContext) bool {
					switch publication {
					case "runtime_column":
						// Cache declarations have their independent lifetime even while
						// an original user schema statement is being unwound.
						target.CreateColumn(nil, ".cache:refusal_survivor", "INT", nil,
							[]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)})
					case "statistics":
						target.refreshShowColumnsStatistics()
					}
					maintained = target.showColumnsSnapshot.Load()
					maintainedToken = target.plannerStatsToken.Load()
					panic("synthetic schema admission refusal")
				})
			})
			if tx.State != TxActive || tx.transactionState != owner {
				t.Fatal("refusal lost the original active transaction")
			}
			if publication == "unchanged" {
				if target.showColumnsSnapshot.Load() != before || target.columnNamesSnapshot.Load() != names {
					t.Fatal("refusal replaced an unchanged immutable publication")
				}
			} else if maintained == before || target.showColumnsSnapshot.Load() == before || target.plannerStatsToken.Load() < maintainedToken {
				t.Fatal("refusal rewound an independent metadata publication")
			}
			foundRuntime := false
			stored := 0
			for _, column := range target.columnDeclarations() {
				if column.RuntimeOnly {
					if column.Name != ".cache:refusal_survivor" {
						t.Fatal("refusal introduced another runtime coordinate")
					}
					foundRuntime = true
				} else {
					stored++
				}
			}
			if stored != 2 || foundRuntime != (publication == "runtime_column") {
				t.Fatal("refusal changed stored declarations or lost the independent runtime column")
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id", "payload"},
				[][]scm.Scmer{{scm.NewInt(1), scm.NewString(fmt.Sprintf("row-%08d", 1))}})
		})
	}
}
