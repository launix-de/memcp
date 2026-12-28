/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"sync/atomic"
)

// A delegated reduction can capture the transaction retaining M for the
// database containing its public input. Requesting S from that same writer
// would wait for the reduction itself. The sender retains the writer through
// the response and lends only the unchanged input definition to this task.
// The shard still acquires its own current generation and MOSI read rights.
type scanDefinition struct {
	transaction, incarnation, table string
}

type scanDefinitionKey struct{}

// Ordered scans finish projecting their rows before returning the run.
// Neither operator can use the loan for a mutation or a retained snapshot.
func (operator shardScanOperator) readsPublicDefinition() bool {
	return operator == shardReduce || operator == shardOrdered
}

func (tx *TxContext) lendScanDefinition(input remoteScanShard, peer clusterObjectPeer) (*scanDefinition, func()) {
	db := GetDatabase(input.Resource.Database)
	lease := tx.readySchemaLease(db)
	if lease == nil || !sharedClusterDatabase(db.Name) {
		return nil, nil
	}
	lease.delegated.Lock()
	defer lease.delegated.Unlock()
	release := tx.retainPrivateDataOrigin()
	ok := false
	defer func() {
		if !ok {
			release()
		}
	}()
	if tx.readySchemaLease(db) != lease || tx.schemaMutationMOSI(db) == nil {
		panic("remote input lost its schema writer")
	}
	tx.requireSchemaMutationMOSIAdapter(db, effectiveSchemaReplication(db))
	t := db.tables.Get(input.Resource.Table)
	if t == nil || t.RuntimeIdentity == "" || db.incarnationID() == "" || !publicScanDefinition(db, t, input) {
		panic("captured schema writer requires an unchanged public scan input")
	}
	tx.schemas.mu.Lock()
	defer tx.schemas.mu.Unlock()
	for _, before := range tx.schemas.undo {
		if before.table == t {
			panic("cannot lend an amended scan definition")
		}
	}
	if peer.ID == "" || peer.Boot == "" {
		panic("missing scan peer identity")
	}
	if lease.lends == nil {
		lease.lends = make(map[clusterObjectPeer]int)
	}
	lease.lends[peer]++
	ok = true
	return &scanDefinition{tx.ClusterObjectID(), db.incarnationID(), t.RuntimeIdentity}, func() {
		lease.delegated.Lock()
		lease.lends[peer]--
		if lease.lends[peer] == 0 {
			delete(lease.lends, peer)
		}
		lease.delegated.Unlock()
		release()
	}
}

func publicScanDefinition(db *database, t *table, input remoteScanShard) bool {
	return t != nil && t.schema == db && t.Name == input.Resource.Table && db.Name == input.Resource.Database &&
		!t.RuntimeOnly && !t.Ephemeral && !t.ScopedSchema && t.creator.Load() == nil && !t.retired.Load() &&
		t.visibleIn(nil, db.catalogVersion) && input.Schema != 0 && t.filterSchemaFingerprint() == input.Schema
}

// Only the captured coordinator can resolve its unpublished names. The
// anonymous driver's executor never receives this transaction's authority.
type scanDefinitionScope struct {
	*scanDefinition
	database, sender string
	captured         atomic.Bool
}

func (scope *scanDefinitionScope) matches(tx *TxContext) bool {
	return tx != nil && tx.coordinator != nil && tx.ClusterObjectID() == scope.transaction &&
		tx.coordinator.Reference.Owner == scope.sender
}

// A driver without an imported transaction must prove a separate capture
// during decoding. An explicit driver must itself be the retaining writer.
func (scope *scanDefinitionScope) bindDriver(tx *TxContext, anonymous bool) bool {
	if anonymous {
		return tx != nil && tx.autoCommit && tx.coordinator == nil
	}
	if !scope.matches(tx) {
		return false
	}
	scope.captured.Store(true)
	return true
}

func (scope *scanDefinitionScope) input(db *database, input remoteScanShard) *table {
	if !scope.captured.Load() || db == nil || db.Name != scope.database || scope.incarnation == "" ||
		input.Resource.Database != db.Name || input.Resource.Table == "" || input.Schema == 0 || scope.table == "" ||
		db.incarnationID() != scope.incarnation || GetDatabase(db.Name) != db || db.schemaRecoveryRequired.Load() {
		return nil
	}
	// A received catalog partition can precede its runtime table.
	// Resolve the public descriptor only after validating the namespace.
	t := db.loadCatalogTable(input.Resource.Table)
	if !publicScanDefinition(db, t, input) || t.RuntimeIdentity != scope.table {
		return nil
	}
	return t
}

func definitionScope(ctx context.Context) *scanDefinitionScope {
	scope, _ := ctx.Value(scanDefinitionKey{}).(*scanDefinitionScope)
	return scope
}

// A transaction root can outlive a reduction. Check the authenticated
// participant before resolving a procedure and the exact database again
// after decoding its arguments.
func (state *transactionState) retainDelegatedQuery(peer clusterObjectPeer) func() {
	if state.coordinator != nil {
		return nil
	}
	if held := state.schemas.leases.Load(); held != nil {
		for _, lease := range *held {
			if !lease.write {
				continue
			}
			lease.delegated.Lock()
			if lease.lends[peer] > 0 {
				defer lease.delegated.Unlock()
				return state.retainPrivateDataOrigin()
			}
			lease.delegated.Unlock()
		}
	}
	return nil
}
