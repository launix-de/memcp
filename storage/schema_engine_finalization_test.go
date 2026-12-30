/* Copyright (C) 2026 Carl-Philip Haensch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "fmt"
import "context"
import "testing"
import "github.com/launix-de/memcp/scm"

// Exercise the native decision owner, not a hand-built permission/held flag.
// The hosted native test runner owns the suite timeout; no orphaned goroutine
// or asynchronous transaction cleanup is introduced by this test helper.
func runSchemaEngineFinalization(t *testing.T, operation func() error) {
	t.Helper()
	if err := operation(); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaEngineCheckpointUsesOriginalFinalizerAndRestarts(t *testing.T) {
	for _, from := range []PersistencyMode{Memory, Sloppy} {
		for _, to := range []PersistencyMode{Safe, Logged} {
			for _, mode := range []TxMode{TxCursorStability, TxACID} {
				t.Run(fmt.Sprintf("from-%d-to-%d-mode-%d", from, to, mode), func(t *testing.T) {
					target, _ := createDurabilityTestTable(t, "engine-finalizer-recovery", 1)
					target.ChangeEngine(nil, from)
					tx := NewTxContext(mode)
					original := tx.transactionState
					target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("same-original-decision")}}, nil, scm.NewNil(), false, nil, tx)
					target.ChangeEngine(tx, to)
					runSchemaEngineFinalization(t, tx.Commit)
					if tx.transactionState != original || tx.State != TxCommitted || target.PersistencyMode != to {
						t.Fatal("engine preparation replaced or failed its original transaction")
					}
					want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")},
						{scm.NewInt(2), scm.NewString("same-original-decision")}}
					assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, want)
					// Reopen through the ordinary current namespace/WAL owner. The
					// root and original decision must both admit the successor rows.
					db := target.schema
					cold := newDatabase()
					cold.Name, cold.persistence, cold.srState = db.Name, db.persistence, COLD
					previous := databases.Set(db.Name, cold)
					defer func() {
						databases.Set(db.Name, previous)
						publishCatalogShards(db.Name, &db.catalog.live)
						cold.closeTransactionLog()
					}()
					cold.ensureLoaded()
					loaded := cold.GetTable(target.Name)
					if loaded.PersistencyMode != to {
						t.Fatal("restart lost the accepted engine declaration")
					}
					assertSchemaCompositionRows(t, loaded, nil, []string{"id", "payload"}, want)
				})
			}
		}
	}
}

func checkSchemaRecoveryOwners(projection checkpointRecoveryProjection, states ...*transactionState) error {
	expected := make(map[string]bool, len(states))
	for _, state := range states {
		expected[state.durableID()] = true
	}
	if len(projection) != len(expected) {
		return fmt.Errorf("checkpoint lost an actual inserted row owner")
	}
	for _, cell := range projection {
		if len(cell.inserts) != 1 || len(cell.deletes) != 0 || !expected[cell.inserts[0]] {
			return fmt.Errorf("checkpoint changed actual insert/delete recovery ownership")
		}
		delete(expected, cell.inserts[0])
	}
	if len(expected) != 0 {
		return fmt.Errorf("checkpoint omitted a native decision")
	}
	return nil
}

func TestCheckpointBorrowsOnlyItsExactHeldNativeFinalizer(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "checkpoint-exact-finalizer", 1)
	owner, other := NewTxContext(TxCursorStability), NewTxContext(TxCursorStability)
	defer owner.Rollback()
	defer other.Rollback()
	for i, tx := range []*TxContext{owner, other} {
		target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(int64(i + 2)), scm.NewString("pending")}}, nil, scm.NewNil(), false, nil, tx)
	}
	source := target.ActiveShards()[0]
	runSchemaEngineFinalization(t, func() error {
		return owner.withMutationDecision("checkpoint owner test", func(actual *TxContext, finalization *nativeFinalization) error {
			// A held mutex alone is not a capability. Ordinary capture must
			// still return its outside-shard wait when no token is supplied.
			source.mu.Lock()
			_, missing := source.captureCheckpointRecoveryLocked(nil)
			source.mu.Unlock()
			if missing == nil {
				return fmt.Errorf("capture inferred a finalizer from active/held state")
			}
			var blocked func()
			if err := other.withMutationDecision("foreign checkpoint owner test", func(foreign *TxContext, foreignFinalization *nativeFinalization) error {
				source.mu.Lock()
				_, wrong := source.captureCheckpointRecoveryLocked(foreignFinalization)
				source.mu.Unlock()
				if wrong == nil {
					return fmt.Errorf("a foreign token borrowed the original owner's mutex")
				}
				source.mu.Lock()
				_, blocked = source.captureCheckpointRecoveryLocked(finalization)
				source.mu.Unlock()
				if blocked == nil {
					return fmt.Errorf("own token skipped a different held decision")
				}
				return nil
			}); err != nil {
				return err
			}
			blocked() // foreign actual finalizer has now released; own remains held
			source.mu.Lock()
			projection, retry := source.captureCheckpointRecoveryLocked(finalization)
			source.mu.Unlock()
			if retry != nil {
				return fmt.Errorf("capture waited on its exact enclosing finalizer")
			}
			if err := checkSchemaRecoveryOwners(projection, actual.transactionState, other.transactionState); err != nil {
				return err
			}
			if actual.finalizationMu.TryLock() {
				actual.finalizationMu.Unlock()
				return fmt.Errorf("capture released its borrowed native decision")
			}
			if !other.finalizationMu.TryLock() {
				return fmt.Errorf("capture retained a foreign finalizer after returning")
			}
			other.finalizationMu.Unlock()
			if reserved, exists := actual.recoveryDecisionDatabases.Load(target.schema); !exists || reserved != true {
				return fmt.Errorf("borrowed recovery omitted its SAFE decision reservation")
			}
			return nil
		})
	})
}

func TestCheckpointBorrowedFinalizerStillObtainsCoordinatorReservation(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "checkpoint-coordinator-finalizer", 1)
	target.ChangeEngine(nil, Logged)
	strict, _ := CreateTable(nil, target.schema.Name, "strict_items", Safe, false)
	strict.CreateColumn(nil, "id", "INT", nil, nil)
	tx := NewTxContext(TxCursorStability)
	defer tx.Rollback()
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("pending")}}, nil, scm.NewNil(), false, nil, tx)
	strict.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(2)}}, nil, scm.NewNil(), false, nil, tx)
	var requests []bool
	tx.coordinator = &scm.ClusterHandle{Call: func(_ context.Context, request scm.ClusterRequest) (scm.Scmer, error) {
		if request.Method != "checkpoint_decision" || len(request.Arguments) != 3 ||
			request.Arguments[0].String() != target.schema.Name || request.Arguments[1].String() != target.schema.incarnationID() ||
			!request.Arguments[2].IsBool() || len(requests) >= 2 || request.Arguments[2].Bool() != (len(requests) == 1) {
			return scm.NewNil(), fmt.Errorf("checkpoint changed its actual coordinator reservation")
		}
		requests = append(requests, request.Arguments[2].Bool())
		return scm.NewBool(true), nil
	}}
	defer func() { tx.coordinator = nil }()
	runSchemaEngineFinalization(t, func() error {
		return tx.withMutationDecision("checkpoint coordinator test", func(actual *TxContext, finalization *nativeFinalization) error {
			// The SAME database must be reserved again when its required
			// checkpoint durability rises from LOGGED to SAFE.
			for index, source := range []*storageShard{target.ActiveShards()[0], strict.ActiveShards()[0]} {
				source.mu.Lock()
				_, reserve := source.captureCheckpointRecoveryLocked(finalization)
				source.mu.Unlock()
				if reserve == nil || len(requests) != index {
					return fmt.Errorf("checkpoint did not defer coordinator admission outside shard lock")
				}
				reserve() // keep RPC and reservation, without relocking the same native finalizer
				source.mu.Lock()
				projection, retry := source.captureCheckpointRecoveryLocked(finalization)
				source.mu.Unlock()
				if retry != nil || len(requests) != index+1 {
					return fmt.Errorf("checkpoint reservation was omitted or unnecessarily repeated")
				}
				if err := checkSchemaRecoveryOwners(projection, actual.transactionState); err != nil {
					return err
				}
			}
			if reserved, exists := actual.recoveryDecisionDatabases.Load(target.schema); !exists || reserved != true {
				return fmt.Errorf("SAFE checkpoint did not upgrade its actual database reservation")
			}
			return nil
		})
	})
}

func TestEnginePreparationRefusesARealForeignFinalizerBeforeWork(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "engine-foreign-finalizer", 1)
	target.ChangeEngine(nil, Memory)
	owner, other := NewTxContext(TxCursorStability), NewTxContext(TxCursorStability)
	defer owner.Rollback()
	defer other.Rollback()
	target.ChangeEngine(owner, Safe)
	before := target.ActiveShards()[0]
	want := [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}
	assertSchemaCompositionRows(t, target, owner, []string{"id", "payload"}, want)
	if err := other.withMutationDecision("foreign engine test", func(_ *TxContext, finalization *nativeFinalization) error {
		requirePanic(t, func() { owner.prepareSchemaEngineChanges(finalization) })
		requirePanic(t, func() { owner.prepareSchemaEngineChanges(nil) })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if target.ActiveShards()[0] != before || before.loadNext() != nil || owner.State != TxActive {
		t.Fatal("foreign finalizer changed the engine source before refusal")
	}
	assertSchemaCompositionRows(t, target, owner, []string{"id", "payload"}, want)
	owner.Rollback()
	assertSchemaCompositionRows(t, target, nil, []string{"id", "payload"}, want)
	if target.PersistencyMode != Memory {
		t.Fatal("foreign finalizer disturbed original engine rollback")
	}
}

func TestDefaultRollbackLeavesEvictionModeAlone(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-default-eviction", 1)
	tbl.ChangeEngine(nil, Memory)
	tx := NewTxContext(TxCursorStability)
	defer func() {
		if tx.State == TxActive {
			tx.Rollback()
		}
	}()

	sp := tx.CreateSavepoint()
	tbl.AlterColumn(tx, "id", "add_default", scm.NewSlice([]scm.Scmer{
		scm.NewInt(17), scm.NewString(""), scm.NewString("DF_id"),
	}))
	if tbl.Columns[0].DefaultName != "DF_id" {
		t.Fatal("default was not installed")
	}

	// Like the cache manager, read the live shard without a schema lease.
	// Keep the read unordered with respect to the undo for the race detector.
	shard := tbl.ActiveShards()[0]
	offer := make(chan evictionOffer, 1)
	go func() { offer <- shard.evictionOffer(1) }()
	tx.RollbackToSavepoint(sp)
	if got := <-offer; got != (evictionOffer{}) {
		t.Fatalf("MEMORY offered for eviction during default rollback: %+v", got)
	}
	if tbl.Columns[0].hasDefault() || tbl.Columns[0].DefaultName != "" || tbl.PersistencyMode != Memory {
		t.Fatal("default rollback changed the engine or retained the default")
	}

	tbl.ChangeEngine(tx, Safe)
	if tbl.PersistencyMode != Safe {
		t.Fatal("engine change was not installed")
	}
	tx.Rollback()
	if tbl.PersistencyMode != Memory {
		t.Fatal("rollback failed to restore the previous engine")
	}
}
