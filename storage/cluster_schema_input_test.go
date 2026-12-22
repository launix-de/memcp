/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"github.com/launix-de/memcp/scm"
	"testing"
)

func TestDelegatedDefinitionRequiresMatchingCaptureAndGeneration(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_delegated_definition", 1)
	db := table.schema
	input := remoteScanShard{Schema: table.filterSchemaFingerprint(), Resource: mosiResource{Database: db.Name, Table: table.Name, Shard: "11111111-1111-4111-8111-111111111111"}}
	task := makeRemoteScanTask(t, input)
	ordinary := nodeReader{encodeScanTask(task)}
	if ordinary.scanTask().Definition != nil {
		t.Fatal("ordinary task borrowed a definition")
	}
	task.Definition = &scanDefinition{"tx", db.incarnationID(), table.RuntimeIdentity}
	reader := nodeReader{encodeScanTask(task)}
	wire := reader.scanTask()
	if wire.Definition == nil || *wire.Definition != *task.Definition || wire.Shard != input || string(wire.Neutral) != "0" {
		t.Fatal("delegated definition did not survive the scan codec")
	}
	scope := &scanDefinitionScope{scanDefinition: wire.Definition, database: db.Name, sender: "coordinator"}
	if scope.input(db, input) != nil {
		t.Fatal("accepted a definition without its captured transaction")
	}
	bound := &TxContext{transactionState: &transactionState{clusterID: "tx", coordinator: &scm.ClusterHandle{Reference: scm.ClusterReference{Owner: "other"}}}}
	if scope.matches(bound) {
		t.Fatal("accepted a different coordinator")
	}
	bound.coordinator.Reference.Owner = scope.sender
	scope.captured.Store(scope.matches(bound))
	if scope.input(db, input) != table {
		t.Fatal("rejected the unchanged public input")
	}
	scope.table = "replacement"
	if scope.input(db, input) != nil {
		t.Fatal("accepted another table under the same name")
	}
	scope.table = table.RuntimeIdentity
	scope.incarnation = "replacement"
	if scope.input(db, input) != nil {
		t.Fatal("accepted another database under the same name")
	}
	scope.incarnation = db.incarnationID()
	input.Schema++
	if scope.input(db, input) != nil {
		t.Fatal("accepted another declaration")
	}
}

func TestDelegatedDefinitionKeepsPrivateDecisionOpen(t *testing.T) {
	tx := NewTxContext(TxACID)
	first := tx.retainPrivateDataOrigin()
	second := tx.retainPrivateDataOrigin()
	requirePanic(t, tx.beginResourceDecision)
	first()
	requirePanic(t, tx.beginResourceDecision)
	second()
	tx.beginResourceDecision()
	tx.finishResourceDecision()
	tx.Rollback()
}

func TestPrivateReductionRejectsWritableAndLocalAccessors(t *testing.T) {
	ordinary := []string{"id", "payload"}
	if !privateReductionColumns(ordinary, nil) {
		t.Fatal("rejected stored columns")
	}
	for _, column := range []string{"$update", "$increment:n", "$set:n", "$invalidate:n", "$local"} {
		invalid := []string{"id", column}
		if privateReductionColumns(ordinary, invalid) || privateReductionColumns(invalid, ordinary) {
			t.Fatalf("accepted %q", column)
		}
	}
}

func TestPrivateReductionRequiresCurrentParticipant(t *testing.T) {
	tx := NewTxContext(TxACID)
	peer := clusterObjectPeer{ID: "reader", Boot: "first"}
	db := new(database)
	lease := &schemaLease{db: db, write: true, lends: map[clusterObjectPeer]int{peer: 1}}
	held := map[*database]*schemaLease{db: lease}
	tx.schemas.leases.Store(&held)
	for _, other := range []clusterObjectPeer{{ID: peer.ID, Boot: "restart"}, {ID: "different", Boot: peer.Boot}} {
		if release := tx.retainDelegatedQuery(other); release != nil {
			release()
			t.Fatal("borrowed another participant's private input")
		}
	}
	release := tx.retainDelegatedQuery(peer)
	if release == nil {
		t.Fatal("current participant unavailable")
	}
	delete(lease.lends, peer)
	if late := tx.retainDelegatedQuery(peer); late != nil {
		late()
		t.Fatal("retained an expired participant")
	}
	requirePanic(t, tx.beginResourceDecision)
	release()
	tx.schemas.leases.Store(nil)
	tx.Rollback()
}
