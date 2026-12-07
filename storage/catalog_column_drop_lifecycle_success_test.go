/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "testing"
import "github.com/launix-de/memcp/scm"

// Compare complete native INT, TEXT and NULL rows without coercion or a
// physical string-tag requirement. NULL never matches another semantic kind.
func columnLifecycleRowsEqual(actual, want [][]scm.Scmer) bool {
	if len(actual) != len(want) {
		return false
	}
	for i, row := range actual {
		if len(row) != len(want[i]) {
			return false
		}
		for j, value := range row {
			expected := want[i][j]
			switch {
			case expected.IsNil():
				if !value.IsNil() {
					return false
				}
			case expected.IsInt():
				if !value.IsInt() || value.Int() != expected.Int() {
					return false
				}
			case expected.IsString():
				if !value.IsString() || value.String() != expected.String() {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

func TestColumnLifecycleRowsEqualKeepsNullAndKindsDistinct(t *testing.T) {
	want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewNil()}}
	if !columnLifecycleRowsEqual(want, want) {
		t.Fatal("complete native INT/TEXT/NULL row did not match")
	}
	for _, value := range []scm.Scmer{scm.NewInt(0), scm.NewString(""), scm.NewString("nil"), scm.NewBool(false)} {
		actual := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), value}}
		if columnLifecycleRowsEqual(actual, want) || columnLifecycleRowsEqual(want, actual) {
			t.Fatalf("NULL matched another native kind: %v", value)
		}
	}
	for _, actual := range [][][]scm.Scmer{
		nil,
		{{scm.NewInt(1), scm.NewString("row-00000001")}},
		{{scm.NewInt(2), scm.NewString("row-00000001"), scm.NewNil()}},
		{{scm.NewInt(1), scm.NewString("changed"), scm.NewNil()}},
		{{scm.NewString("1"), scm.NewString("row-00000001"), scm.NewNil()}},
		{want[0], want[0]},
	} {
		if columnLifecycleRowsEqual(actual, want) {
			t.Fatalf("different complete rows matched: %v", actual)
		}
	}
}

func TestPublicColumnRetirementLifecycleRunsAfterOwnedSuccess(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "column_lifecycle_owned_success", 1)
	calls, released, nilTx := 0, false, false
	var original *transactionState
	probe := &compatibleHeaderWALProbe{mode: "accepted"}
	probe.hook = func() {
		target.writeAdmission.mu.Lock()
		original = target.writeAdmission.declaration
		target.writeAdmission.mu.Unlock()
	}
	restore := compatibleHeaderInstallWALProbe(t, target.schema, probe)
	defer restore()
	target.AddTrigger(TriggerDescription{Name: "owned_success", Timing: AfterDropColumn,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			calls++
			nilTx = len(args) == 4 && args[3].IsNil()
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
			target.writeAdmission.mu.Lock()
			noDeclaration := target.writeAdmission.declaration == nil
			target.writeAdmission.mu.Unlock()
			if original != nil {
				original.resources.mu.Lock()
				drained := original.resources.closed && len(original.resources.entries) == 0 && original.resources.constructing == 0
				original.resources.mu.Unlock()
				original.mu.Lock()
				finished := original.State == TxCommitted && original.mutationDecisionAttempts == 0
				original.mu.Unlock()
				released = ddl && definition && maintenance && noDeclaration && drained && finished
			}
			return scm.NewNil()
		})})
	if !target.DropColumn(nil, "payload", scm.NewNil(), nil) {
		t.Fatal("actual public nil retirement did not change its declaration")
	}
	if calls != 1 || !released || !nilTx || !probe.columnSeen || !probe.commitSeen {
		t.Fatalf("lifecycle did not follow actual owned commit/drain: calls=%d released=%t nilTx=%t column=%t commit=%t", calls, released, nilTx, probe.columnSeen, probe.commitSeen)
	}
	want := [][]scm.Scmer{{scm.NewInt(1)}}
	if rows := ordinaryNativeResultRows(target, nil, []string{"id"}); !columnLifecycleRowsEqual(rows, want) || len(target.Columns) != 1 || target.Columns[0].Name != "id" {
		t.Fatalf("accepted retirement changed surviving complete rows/header: %v", rows)
	}
	if (*TxContext)(nil).dropPublicColumn(target, "payload", true, scm.NewNil(), nil) || calls != 1 {
		t.Fatal("no-op retirement dispatched a second lifecycle event")
	}
}

func TestPublicColumnRetirementExplicitOwnerKeepsLifecycleRefusal(t *testing.T) {
	for _, auto := range []bool{false, true} {
		t.Run(fmt.Sprint(auto), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "column_lifecycle_explicit", 1)
			calls := 0
			target.AddTrigger(TriggerDescription{Name: "explicit_refusal", Timing: AfterDropColumn,
				Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewNil() })})
			tx := NewTxContext(TxACID)
			tx.autoCommit = auto
			defer tx.Rollback()
			failure := compatibleHeaderFailure(func() { target.DropColumn(tx, "payload", scm.NewNil(), nil) })
			if fmt.Sprint(failure) != "transactional column retirement requires lifecycle consumers to be removed" || calls != 0 || tx.State != TxActive || len(target.Columns) != 2 {
				t.Fatalf("explicit owner borrowed a nil lifecycle boundary: %v calls=%d", failure, calls)
			}
			want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}
			if rows := ordinaryNativeResultRows(target, tx, []string{"id", "payload"}); !columnLifecycleRowsEqual(rows, want) {
				t.Fatalf("pre-effect refusal changed full original rows: %v", rows)
			}
			tx.Rollback()
			if rows := ordinaryNativeResultRows(target, nil, []string{"id", "payload"}); !columnLifecycleRowsEqual(rows, want) || calls != 0 {
				t.Fatalf("refusal rollback changed full committed rows/lifecycle: %v", rows)
			}
		})
	}
}

// The existing native WAL probes distinguish a failed preparation, uncertain
// authority Flush and an export failure AFTER the actual accepted decision.
// None can return normally through the public lifecycle continuation.
func TestPublicColumnRetirementFailureNeverDispatchesLifecycle(t *testing.T) {
	for _, mode := range []string{"abort", "unknown", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "column_lifecycle_failure_"+mode, 1)
			calls := 0
			target.AddTrigger(TriggerDescription{Name: "failure_no_event", Timing: AfterDropColumn,
				Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewNil() })})
			probe := &compatibleHeaderWALProbe{mode: mode, hook: func() {}}
			restore := compatibleHeaderInstallWALProbe(t, target.schema, probe)
			defer restore()
			backend := target.schema.persistence
			defer func() { target.schema.persistence = backend }()
			if mode == "checkpoint" {
				target.schema.persistence = &compatibleHeaderCheckpointFailure{backend, probe}
			}
			failure := compatibleHeaderFailure(func() { target.DropColumn(nil, "payload", scm.NewNil(), nil) })
			target.schema.persistence = backend
			restore()
			if failure == nil || !probe.columnSeen || !probe.faultSeen || calls != 0 {
				t.Fatalf("failure crossed the normal-success lifecycle boundary: mode=%s calls=%d column=%t fault=%t failure=%v", mode, calls, probe.columnSeen, probe.faultSeen, failure)
			}
			if mode == "abort" {
				if probe.commitSeen || len(target.Columns) != 2 || target.schema.schemaRecoveryRequired.Load() {
					t.Fatalf("definite pre-decision failure was treated as accepted retirement: commit_seen=%t columns=%d recovery_required=%t", probe.commitSeen, len(target.Columns), target.schema.schemaRecoveryRequired.Load())
				}
				want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}
				if rows := ordinaryNativeResultRows(target, nil, []string{"id", "payload"}); !columnLifecycleRowsEqual(rows, want) {
					t.Fatalf("definite abort did not restore complete original values: %v", rows)
				}
			} else {
				err, typed := failure.(error)
				if !probe.commitSeen || !typed || !commitOutcomeUnknown(err) {
					t.Fatal("actual unknown/export failure did not preserve its native error carrier")
				}
			}
		})
	}
}
