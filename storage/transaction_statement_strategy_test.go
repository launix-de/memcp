/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "fmt"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestStatementStrategyOverrideRetainsRequestDefaultAndIdentity(t *testing.T) {
	for _, requestMode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(requestMode), func(t *testing.T) {
			session := scm.NewSession()
			var original *TxContext
			WithQueryRequest(session, nil, 0, "native strategy inputs", requestMode, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				for i, strategy := range []scm.Scmer{scm.NewNil(), scm.NewString("acid"), scm.NewString("cursor-stability"), scm.NewNil()} {
					expected := requestMode
					if i == 1 {
						expected = TxACID
					} else if i == 2 {
						expected = TxCursorStability
					}
					scm.Apply(args[0], scm.NewString("opaque statement"), scm.NewBool(false), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
						tx := scmerToTxContext(values[0])
						if original == nil {
							original = tx
						}
						if tx != original || tx.Mode != expected || !tx.autoCommit || txRequiresQueryLocalCache(tx) != (expected == TxACID) {
							t.Fatalf("statement %d changed its strategy/owner/cache contract: mode=%v", i, tx.Mode)
						}
						return scm.NewBool(true)
					}), scm.NewNil(), strategy)
				}
				return scm.NewBool(true)
			}))
		})
	}
}

func TestStatementStrategyCannotReplaceExplicitOriginal(t *testing.T) {
	session := scm.NewSession()
	tx := transactionForSession(session)
	tx.beginSessionTransaction(session, TxACID)
	defer tx.rollbackSessionTransaction(session)
	original := tx.transactionState
	WithQueryRequest(session, nil, 0, "explicit original", TxCursorStability, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		return scm.Apply(args[0], scm.NewString("opaque statement"), scm.NewBool(false), scm.NewFunc(func(values ...scm.Scmer) scm.Scmer {
			actual := scmerToTxContext(values[0])
			if actual != tx || actual.transactionState != original || actual.Mode != TxACID || actual.autoCommit {
				t.Fatal("implicit strategy override replaced the actual explicit original")
			}
			return scm.NewBool(true)
		}), scm.NewNil(), scm.NewString("cursor-stability"))
	}))
}

func TestInvalidStatementStrategyCannotRunBodyOrResetOriginal(t *testing.T) {
	for _, strategy := range []scm.Scmer{scm.NewString("unsupported"), scm.NewBool(true)} {
		session := scm.NewSession()
		tx := transactionForSession(session)
		original := tx.transactionState
		called := false
		failure := schemaSourceCaught(func() {
			WithQueryRequest(session, nil, 0, "bad native strategy", TxCursorStability, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				return scm.Apply(args[0], scm.NewString("opaque statement"), scm.NewBool(false), scm.NewFunc(func(...scm.Scmer) scm.Scmer {
					called = true
					return scm.NewBool(true)
				}), scm.NewNil(), strategy)
			}))
		})
		if failure != "unsupported implicit transaction strategy" || called || tx.transactionState != original || tx.queryActive.Load() {
			t.Fatalf("invalid strategy changed native ownership or ran its body: %v", failure)
		}
		tx.Rollback()
	}
}
