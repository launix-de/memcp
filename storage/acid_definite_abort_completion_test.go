/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"sort"
	"testing"

	"github.com/launix-de/memcp/scm"
)

type acidAbortCompletionResource struct{ closes int }

func (resource *acidAbortCompletionResource) Close() error {
	resource.closes++
	return nil
}

func acidAbortCompletionRows(t *testing.T, target *table, tx *TxContext, columns []string, want [][]scm.Scmer) {
	t.Helper()
	rows := ordinaryNativeResultRows(target, tx, columns)
	sort.Slice(rows, func(i, j int) bool { return rows[i][0].Int() < rows[j][0].Int() })
	if !columnLifecycleRowsEqual(rows, want) {
		t.Fatalf("complete native INT/TEXT rows = %v, want %v", rows, want)
	}
}

// The fault occurs at actual COLUMN DELETE intent emission during COMMIT,
// after the schema producer/savepoint has returned successfully. Both the
// schema-only and mixed row/schema owner must finish its original abort.
func TestDefiniteACIDCommitAbortRestoresOriginalSchemaAndDrainsOwner(t *testing.T) {
	for _, profile := range []string{"schema_only", "staged_row"} {
		t.Run(profile, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "acid_definite_abort_"+profile, 1)
			before := target.showColumnsSnapshot.Load().metadata.declarations
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			resource := &acidAbortCompletionResource{}
			tx.getOrComputeResource("acid-definite-abort-completion", scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				return scm.NewAny(resource)
			}))

			probe := &compatibleHeaderWALProbe{mode: "abort", hook: func() {}}
			restore := compatibleHeaderInstallWALProbe(t, target.schema, probe)
			defer restore()
			if !target.DropColumn(tx, "payload", scm.NewNil(), nil) || tx.State != TxActive || len(target.Columns) != 1 || probe.columnSeen || probe.faultSeen {
				t.Fatal("actual column producer did not stage before the COMMIT-only WAL fault")
			}
			if target.showColumnsSnapshot.Load().metadata.declarations == before {
				t.Fatal("column retirement did not publish a distinct pending semantic packet")
			}
			// Use the supported declaration-before-row ordering. This row still
			// belongs to the SAME original decision and predates its WAL failure.
			if profile == "staged_row" {
				target.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(2)}}, nil, scm.NewNil(), false, nil, tx)
			}
			wantPending := [][]scm.Scmer{{scm.NewInt(1)}}
			if profile == "staged_row" {
				wantPending = append(wantPending, []scm.Scmer{scm.NewInt(2)})
			}
			acidAbortCompletionRows(t, target, tx, []string{"id"}, wantPending)
			err := tx.Commit()
			restore()
			if err == nil || commitOutcomeUnknown(err) || !probe.columnSeen || !probe.faultSeen || probe.commitSeen || tx.State != TxAborted || target.schema.schemaRecoveryRequired.Load() {
				t.Fatalf("fault did not take the definite pre-authority abort: err=%v column=%t fault=%t commit=%t state=%v recovery=%t", err, probe.columnSeen, probe.faultSeen, probe.commitSeen, tx.State, target.schema.schemaRecoveryRequired.Load())
			}
			if len(target.Columns) != 2 || target.Columns[0].Name != "id" || target.Columns[1].Name != "payload" || target.showColumnsSnapshot.Load().metadata.declarations != before {
				t.Fatal("definite abort lost its original full column/semantic preimage")
			}
			tx.schemas.memoryMu.Lock()
			tx.schemas.mu.Lock()
			schemaDrained := tx.schemas.leases.Load() == nil && len(tx.schemas.undo) == 0 && len(tx.schemas.maintenance) == 0 && tx.schemas.nativeInputs.Load() == nil && len(tx.schemas.memoryBytes) == 0
			tx.schemas.mu.Unlock()
			tx.schemas.memoryMu.Unlock()
			tx.resources.mu.Lock()
			resourcesDrained := tx.resources.closed && len(tx.resources.entries) == 0 && tx.resources.constructing == 0
			tx.resources.mu.Unlock()
			target.writeAdmission.mu.Lock()
			_, writerRetained := target.writeAdmission.writers[tx.transactionState]
			admissionDrained := !writerRetained && target.writeAdmission.declaration == nil && target.writeAdmission.statement == nil
			target.writeAdmission.mu.Unlock()
			if !schemaDrained || !resourcesDrained || !admissionDrained || resource.closes != 1 || tx.shards.Load() != nil || tx.decisionPending() {
				t.Fatalf("original abort owner was not drained: schema=%t resources=%t admission=%t closes=%d", schemaDrained, resourcesDrained, admissionDrained, resource.closes)
			}
			ddl := target.ddlMu.TryLock()
			if ddl {
				target.ddlMu.Unlock()
			}
			definition := target.schema.definitionMu.TryLock()
			if definition {
				target.schema.definitionMu.Unlock()
			}
			maintenance := target.maintenanceMu.TryLock()
			if maintenance {
				target.maintenanceMu.Unlock()
			}
			if !ddl || !definition || !maintenance {
				t.Fatal("definite abort retained its original schema/DDL/maintenance authority")
			}
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
		})
	}
}
