/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "errors"
import "testing"
import "context"
import "github.com/launix-de/memcp/scm"

// Native BEGIN, activation, real observation and actual foreign commit supply
// every lifecycle fact. No test assigns State or fabricates a validation flag.
func failedSerializableInspectionOriginal(t *testing.T, name string) (*table, *TxContext, scm.Scmer) {
	t.Helper()
	target, _ := createDurabilityTestTable(t, name, 1)
	session := scm.NewSession()
	scm.Apply(scm.Globalenv.Vars["tx_begin_acid"], session)
	reader := transactionForSession(session)
	t.Cleanup(func() { rollbackStatementAdmissionTransaction(reader) })
	scm.Apply(scm.Globalenv.Vars["tx_serializable"], scm.NewAny(reader))
	retirementReadWitness(t, target, reader)
	writer := NewTxContext(TxACID)
	t.Cleanup(func() { rollbackStatementAdmissionTransaction(writer) })
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("foreign-committed")}}, nil, scm.NewNil(), false, nil, writer)
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if reader.State != TxActive || !reader.serializable.Load().failed.Load() {
		t.Fatal("actual committed foreign row did not invalidate the active native observation")
	}
	return target, reader, session
}

func TestTerminalSerializableInspectionRetainsFailureAndNativeAdmission(t *testing.T) {
	target, reader, session := failedSerializableInspectionOriginal(t, "terminal-inspection-native")
	original, validation := reader.transactionState, reader.serializable.Load()
	cause := schemaSourceCaught(func() {
		WithQueryRequest(session, nil, 0, "active native validation", TxACID, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			return scm.Apply(args[0], scm.NewString("active native validation"), scm.NewBool(false), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
				return scm.Apply(scm.Globalenv.Vars["tx_check"], values[0])
			}))
		}))
	})
	if !isSerializationFailure(cause) || reader.State != TxAborted || reader.transactionState != original ||
		reader.serializable.Load() != validation || !validation.failed.Load() ||
		session.Func()(scm.NewString("transaction")).IsNil() {
		t.Fatalf("mandatory validation failure did not retain the same aborted explicit owner: %v", cause)
	}
	var ordinaryRan bool
	cause = schemaSourceCaught(func() {
		WithQueryRequest(session, nil, 0, "ordinary work after abort", TxACID, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			return scm.Apply(args[0], scm.NewString("ordinary work after abort"), scm.NewBool(false), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
				ordinaryRan = true
				return scm.NewBool(true)
			}))
		}))
	})
	if ordinaryRan || cause != "transaction is aborted; ROLLBACK required" {
		t.Fatalf("terminal inspection admitted ordinary work: ran=%v failure=%v", ordinaryRan, cause)
	}
	answer := WithQueryRequest(session, nil, 0, "trusted state inspection", TxACID, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		return scm.Apply(args[0], scm.NewString("trusted state inspection"), scm.NewBool(true), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			scm.Apply(scm.Globalenv.Vars["tx_check"], values[0])
			return scm.Apply(scm.Globalenv.Vars["tx_state"], values[0])
		}))
	}))
	if answer.String() != "aborted" || reader.transactionState != original || reader.serializable.Load() != validation || !validation.failed.Load() {
		t.Fatal("inspection reset or replaced the failed original native owner")
	}
	if !isSerializationFailure(reader.validateSerializableReads()) {
		t.Fatal("inspection cleared stored-data validation failure")
	}
	cause = schemaSourceCaught(func() { retirementAssertRows(t, target, reader, nil) })
	// Native retirement has closed the original local-mode resource directory
	// before this retained scan can reach its later SSI validator.
	if cause != "transaction resource scope is closed" || reader.State != TxAborted ||
		reader.transactionState != original || reader.serializable.Load() != validation || !validation.failed.Load() ||
		!isSerializationFailure(reader.validateSerializableReads()) {
		t.Fatalf("retained read lost its exact closed-scope refusal or changed the failed original: %v", cause)
	}
	if _, err := newNativeMutationBinding(reader, session); err == nil {
		t.Fatal("terminal request inspection granted native mutation authority")
	}
	scm.Apply(scm.Globalenv.Vars["tx_rollback"], session)
	if !session.Func()(scm.NewString("transaction")).IsNil() || reader.transactionState != original || reader.State != TxAborted {
		t.Fatal("full native rollback did not clear the explicit marker without replacing its terminal owner")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001", 2: "foreign-committed"})
}

func TestFailedNativeCommitStillAllowsOnlyTerminalInspection(t *testing.T) {
	target, reader, session := failedSerializableInspectionOriginal(t, "terminal-inspection-commit")
	original, validation := reader.transactionState, reader.serializable.Load()
	if err := reader.Commit(); !isSerializationFailure(err) {
		t.Fatalf("native failed commit did not report actual SSI conflict: %v", err)
	}
	if reader.State != TxAborted || reader.transactionState != original || reader.serializable.Load() != validation || !validation.failed.Load() {
		t.Fatal("failed native commit lost its original terminal/poisoned lifecycle")
	}
	if !scm.Apply(scm.Globalenv.Vars["tx_check"], scm.NewAny(reader)).Bool() || !isSerializationFailure(reader.validateSerializableReads()) {
		t.Fatal("terminal inspection changed the underlying mandatory validation")
	}
	if _, err := newNativeMutationBinding(reader, session); err == nil {
		t.Fatal("failed-commit inspection reopened the terminal native producer")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001", 2: "foreign-committed"})
	scm.Apply(scm.Globalenv.Vars["tx_rollback"], session)
}

func TestCanceledTerminalSerializableInspectionStillRejectsCurrentRequest(t *testing.T) {
	_, reader, session := failedSerializableInspectionOriginal(t, "terminal-inspection-cancel")
	if err := reader.Commit(); !isSerializationFailure(err) {
		t.Fatal(err)
	}
	original := reader.transactionState
	func() {
		ss := &scm.SessionState{}
		seq := ss.BeginQuery("Query", "cancelled terminal inspection")
		ctx, cancel := context.WithCancel(context.Background())
		ss.SetQueryContext(seq, ctx)
		reader.beginQuery(ss, seq, "cancelled terminal inspection")
		defer ss.EndQuery(seq, "Sleep", "")
		defer reader.endQuery(seq)
		cancel()
		cause := schemaSourceCaught(func() { scm.Apply(scm.Globalenv.Vars["tx_check"], scm.NewAny(reader)) })
		failure, ok := cause.(error)
		if !ok || !errors.Is(failure, context.Canceled) || reader.State != TxAborted || reader.transactionState != original || !reader.serializable.Load().failed.Load() {
			t.Fatalf("terminal SSI distinction hid real request cancellation: %v", cause)
		}
	}()
	scm.Apply(scm.Globalenv.Vars["tx_rollback"], session)
}
