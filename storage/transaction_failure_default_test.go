/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "errors"
import "context"
import "testing"
import "github.com/launix-de/memcp/scm"

// Real BEGIN, request entry, checked producer, Undo and recovery supply all
// lifecycle facts. The test never constructs a restored error or assigns State.
func TestRequestFailureDefaultAndExplicitDispositions(t *testing.T) {
	cases := []struct {
		name, failure, disposition string
		legacy, active, cleared    bool
	}{
		{"nil-checked", "checked", "", false, false, false},
		{"nil-untouched", "untouched", "", false, false, false},
		{"nil-unrestored", "raw", "", false, false, false},
		{"abort-checked", "checked", "abort", false, false, false},
		{"abort-untouched", "untouched", "abort", false, false, false},
		{"rollback-checked", "checked", "rollback", false, false, true},
		{"restored-checked", "checked", "restored-only", false, true, false},
		{"restored-untouched", "untouched", "restored-only", false, false, false},
		{"restored-unrestored", "raw", "restored-only", false, false, false},
		{"legacy-nil-checked", "checked", "", true, false, false},
		{"legacy-explicit-checked", "checked", "restored-only", true, true, false},
	}
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, test := range cases {
			t.Run(fmt.Sprintf("mode-%d/%s", mode, test.name), func(t *testing.T) {
				target, _ := createDurabilityTestTable(t, "request-failure-default", 1)
				session := scm.NewSession()
				scm.Apply(session, scm.NewString("username"), scm.NewString("root"))
				begin := "tx_begin"
				if mode == TxACID {
					begin = "tx_begin_acid"
				}
				scm.Apply(scm.Globalenv.Vars[scm.Symbol(begin)], session)
				tx := transactionForSession(session)
				original, id := tx.transactionState, tx.ID
				t.Cleanup(func() { scm.Apply(scm.Globalenv.Vars["tx_rollback"], session) })
				run := func(text string, recovery bool, body, policy scm.Scmer) scm.Scmer {
					if test.legacy {
						return WithAutocommit(session, nil, 0, text, body, policy)
					}
					return WithQueryRequest(session, nil, 0, text, mode, scm.NewFunc(func(request ...scm.Scmer) scm.Scmer {
						arguments := []scm.Scmer{scm.NewString(text), scm.NewBool(recovery), body}
						if !policy.IsNil() {
							arguments = append(arguments, policy)
						}
						return scm.Apply(request[0], arguments...)
					}))
				}
				run("prior statement", false, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
					return callerStatementInsert(target, scmerToTxContext(values[0]), 7, "prior-private")
				}), scm.NewNil())
				cause := errors.New("native request controlled failure")
				calls, completion := 0, ""
				var policy scm.Scmer
				if test.disposition != "" {
					policy = scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						calls++
						completion = values[1].String()
						disposition := test.disposition
						if disposition == "restored-only" {
							disposition = "abort"
							if completion == "restored" {
								disposition = "preserve"
							}
						}
						return scm.NewString(disposition)
					})
				}
				var generation uint64
				var failure any
				func() {
					defer func() { failure = recover() }()
					run("failing statement", false, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						current := scmerToTxContext(values[0])
						generation = current.statementGeneration.Load()
						if test.failure == "checked" {
							return withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert}, current, session,
								scm.NewFunc(func(bound ...scm.Scmer) scm.Scmer {
									target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(8), scm.NewString("must-undo")}}, nil, scm.NewNil(), false, nil, scmerToTxContext(bound[0]))
									panic(cause)
								}))
						}
						if test.failure == "raw" {
							target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(8), scm.NewString("must-undo")}}, nil, scm.NewNil(), false, nil, current)
						}
						panic(cause)
					}), policy)
				}()
				observed, ok := failure.(error)
				if !ok || !errors.Is(observed, cause) || tx.transactionState != original || tx.ID != id || tx.Mode != mode {
					t.Fatalf("failure replaced its cause/original/mode: %v", failure)
				}
				var restored *nativeStatementRestoredError
				if (errors.As(observed, &restored) && restored.restoredBy(id, generation)) != (test.failure == "checked") {
					t.Fatal("actual checked producer did not attest exactly its own restored statement")
				}
				wantCompletion := map[string]string{"checked": "restored", "untouched": "untouched", "raw": "unrestored"}[test.failure]
				if test.disposition == "" {
					if calls != 0 {
						t.Fatal("nil default called a failure policy")
					}
				} else if calls != 1 || completion != wantCompletion {
					t.Fatalf("policy completion/calls = %q/%d, want %q/1", completion, calls, wantCompletion)
				}
				marker := !session.Func()(scm.NewString("transaction")).IsNil()
				if marker == test.cleared || (tx.State == TxActive) != test.active || (!test.active && tx.State != TxAborted) {
					t.Fatalf("wrong failure state/marker: state=%v marker=%v", tx.State, marker)
				}
				baseline := map[int64]string{1: "row-00000001"}
				if test.active {
					retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001", 7: "prior-private"})
					observer := baseline
					if mode == TxCursorStability {
						observer = map[int64]string{1: "row-00000001", 7: "prior-private"}
					}
					retirementAssertRows(t, target, nil, observer)
					run("next statement", false, scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						return callerStatementInsert(target, scmerToTxContext(values[0]), 9, "continued-private")
					}), scm.NewNil())
					retirementAssertRows(t, target, tx, map[int64]string{1: "row-00000001", 7: "prior-private", 9: "continued-private"})
				} else {
					retirementAssertRows(t, target, nil, baseline)
					if marker {
						called := false
						denied := schemaSourceCaught(func() {
							run("ordinary after failure", false, scm.NewFunc(func(...scm.Scmer) scm.Scmer { called = true; return scm.NewNil() }), scm.NewNil())
						})
						if called || denied != "transaction is aborted; ROLLBACK required" {
							t.Fatalf("aborted marker admitted ordinary work: %v", denied)
						}
					}
				}
				// Use the original recovery owner, never reset or assign a marker.
				run("ROLLBACK", true, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					scm.Apply(scm.Globalenv.Vars["tx_rollback"], session)
					return scm.NewBool(true)
				}), scm.NewNil())
				if !session.Func()(scm.NewString("transaction")).IsNil() {
					t.Fatal("full recovery did not release the explicit admission marker")
				}
				retirementAssertRows(t, target, nil, baseline)
			})
		}
	}
}

func TestCancelledRequestExcludesFrontendContinuation(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "request-failure-cancel", 1)
			session := scm.NewSession()
			scm.Apply(session, scm.NewString("username"), scm.NewString("root"))
			begin := "tx_begin"
			if mode == TxACID {
				begin = "tx_begin_acid"
			}
			scm.Apply(scm.Globalenv.Vars[scm.Symbol(begin)], session)
			tx := transactionForSession(session)
			t.Cleanup(func() { scm.Apply(scm.Globalenv.Vars["tx_rollback"], session) })
			callerStatementInsert(target, tx, 7, "prior-private")
			original := tx.transactionState
			state := &scm.SessionState{}
			sequence := state.BeginQuery("Query", "cancel request failure")
			defer state.EndQuery(sequence, "Sleep", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			state.SetQueryContext(sequence, ctx)
			calls := 0
			failure := schemaSourceCaught(func() {
				WithQueryRequest(session, state, sequence, "cancel request failure", mode,
					scm.NewFunc(func(request ...scm.Scmer) scm.Scmer {
						return scm.Apply(request[0], scm.NewString("cancel request failure"), scm.NewBool(false),
							scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
								cancel()
								scmerToTxContext(values[0]).checkQueryCancellation()
								return scm.NewNil()
							}), scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewString("preserve") }))
					}))
			})
			err, ok := failure.(error)
			if !ok || !errors.Is(err, context.Canceled) || calls != 0 || tx.State != TxAborted || tx.transactionState != original || session.Func()(scm.NewString("transaction")).IsNil() {
				t.Fatalf("cancellation was continued or changed native cause/owner: %v calls=%d", failure, calls)
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}
