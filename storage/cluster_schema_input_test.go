/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"testing"

	"github.com/launix-de/memcp/scm"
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

func TestCapturedInputLoadsPublishedCatalogDescriptor(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "t_delegated_cold_catalog", 1)
	db := public.schema
	input := remoteScanShard{Schema: public.filterSchemaFingerprint(), Resource: mosiResource{Database: db.Name, Table: public.Name}}
	scope := &scanDefinitionScope{scanDefinition: &scanDefinition{"tx", db.incarnationID(), public.RuntimeIdentity}, database: db.Name}
	// Model an installed catalog partition without its Go descriptor.
	db.tables.Remove(public.Name)
	if scope.input(db, input) != nil || db.tables.Get(public.Name) != nil {
		t.Fatal("an unbound scan materialized a descriptor")
	}
	scope.captured.Store(true)
	got := scope.input(db, input)
	if got == nil || got == public || got != db.tables.Get(public.Name) || got.RuntimeIdentity != public.RuntimeIdentity {
		t.Fatal("missing or incorrect public generation on first delegated read")
	}
	input.Schema++
	if scope.input(db, input) != nil {
		t.Fatal("materialization admitted a different declaration")
	}
}

func TestCanceledPrivateDefaultRetainsOriginalDeclaration(t *testing.T) {
	public, _ := schemaMOSIFixture(t, "delegated-cancel", false)
	db := public.schema
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	private, _ := CreateTable(tx, db.Name, "pending", Safe, false)
	private.CreateColumn(tx, "v", "INT", nil, nil)
	tx.alterCatalogColumn(private, "v", "default", scm.NewInt(17))
	before := private.columnDeclarations()[0]
	lease := tx.readySchemaLease(db)
	peer := clusterObjectPeer{ID: "reader", Boot: "first"}
	lease.lends = map[clusterObjectPeer]int{peer: 1}
	session := &scanRPCSession{peer: &mosiPeer{objectPeer: peer}}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), clusterObjectSessionKey{}, session))
	request := scm.ClusterRequest{Method: "private_default", Arguments: []scm.Scmer{
		scm.NewString(db.Name), scm.NewString(db.incarnationID()), scm.NewString(private.Name),
		scm.NewString(private.RuntimeIdentity), scm.NewString("v"), scm.NewString("default"), scm.NewInt(33),
	}}
	// Enter the inner admission point directly, after RPC dispatch.
	cancel()
	_, err := tx.privateDefinitionRequest(ctx, request)
	delete(lease.lends, peer)
	if err != context.Canceled || private.columnDeclarations()[0] != before || before.Default.Int() != 17 || tx.readySchemaLease(db) != lease {
		t.Fatalf("cancellation lost the prior writer state: %v", err)
	}
	tx.alterCatalogColumn(private, "v", "default", scm.NewInt(42))
	if private.columnDeclarations()[0].Default.Int() != 42 {
		t.Fatal("original transaction could not continue after cancellation")
	}
}

func TestExplicitScanDefinitionDriver(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "t_explicit_definition", 1)
	db := public.schema
	input := remoteScanShard{Schema: public.filterSchemaFingerprint(), Resource: mosiResource{Database: db.Name, Table: public.Name, Shard: "11111111-1111-4111-8111-111111111111"}}
	task := makeRemoteScanTask(t, input)
	task.Transaction = &scm.ClusterReference{Type: "transaction", Owner: "origin"}
	task.Definition = &scanDefinition{"writer", db.incarnationID(), public.RuntimeIdentity}
	reader := nodeReader{encodeScanTask(task)}
	wire := reader.scanTask()
	if wire.Transaction == nil || wire.Definition == nil || *wire.Definition != *task.Definition || wire.Transaction.Owner != "origin" {
		t.Fatal("lost the explicit driver or its definition")
	}
	scope := &scanDefinitionScope{scanDefinition: wire.Definition, database: db.Name, sender: "origin"}
	anonymous := &TxContext{transactionState: &transactionState{autoCommit: true}}
	if !scope.bindDriver(anonymous, true) || scope.bindDriver(anonymous, false) || scope.captured.Load() {
		t.Fatal("anonymous admission proved a writer capture")
	}
	driver := &TxContext{transactionState: &transactionState{clusterID: "other", coordinator: &scm.ClusterHandle{Reference: *wire.Transaction}}}
	if scope.bindDriver(driver, false) || scope.captured.Load() {
		t.Fatal("borrowed another transaction's writer")
	}
	driver.clusterID = "writer"
	driver.coordinator.Reference.Owner = "other"
	if scope.bindDriver(driver, false) || scope.captured.Load() {
		t.Fatal("borrowed another coordinator's writer")
	}
	driver.coordinator.Reference.Owner = "origin"
	if !scope.bindDriver(driver, false) || scope.input(db, wire.Shard) != public {
		t.Fatal("explicit writer could not read its unchanged input")
	}
}
