/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "context"
import "fmt"
import "sort"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// A transaction/shard overlay inherits its exact native generation's MOSI
// authority. There is no independent flag which could diverge from the shard.
func (st *storageShardTransaction) MOSIState() mosi.Phase {
	if st.clusterShard != nil {
		if cell := st.clusterShard.coherence.Load(); cell != nil {
			return cell.resolved().ownstate.Phase()
		}
	}
	if st.readOnly {
		return mosi.S
	}
	return mosi.M
}

// Acquire the native write admissions before closing transaction migration.
// A handover needed to obtain M must still be able to move this transaction's
// overlays. Once every current generation is pinned, the decision lock joins
// already-running migrations and protects the journals through publication.
func (tx *TxContext) lockDecision(ctx context.Context, write bool, before func() error) (func(), error) {
	for {
		// Remote CS decisions run without a local writer or migration closure.
		// After admission, validate that no transfer enlisted another owner.
		if before != nil {
			if err := before(); err != nil {
				return nil, err
			}
		}
		var epoch uint64
		if before != nil {
			tx.mu.Lock()
			epoch = tx.participantEpoch
			tx.mu.Unlock()
		}
		var releaseRights func()
		var protected map[*storageShard]*storageShardTransaction
		complete := true
		if write {
			tx.mu.Lock()
			protected = tx.shardTransactions()
			tx.mu.Unlock()
			shards := make([]*storageShard, 0, len(protected))
			for shard := range protected {
				shards = append(shards, shard)
			}
			releaseRights, complete = tx.claimDecisionRights(shards, true)
		}
		tx.decisionMu.Lock()
		if tx.migrations != 0 {
			done := tx.migrationDone
			tx.decisionMu.Unlock()
			if releaseRights != nil {
				releaseRights()
			}
			select {
			case <-done:
			case <-ctx.Done():
				panic(ctx.Err())
			}
			continue
		}
		// An incoming handover can add or replace native overlays during
		// acquisition. Retry the whole directory in UUID order, outside the
		// decision lock, rather than acquiring a late M under that lock.
		if write {
			tx.mu.Lock()
			complete = complete && (before == nil || tx.participantEpoch == epoch && len(tx.participants) == 0)
			for shard, overlay := range tx.shardTransactions() {
				complete = complete && protected[shard] == overlay
			}
			tx.mu.Unlock()
			if !complete {
				tx.decisionMu.Unlock()
				releaseRights()
				continue
			}
		}
		return func() {
			if releaseRights != nil {
				releaseRights()
			}
			tx.decisionMu.Unlock()
		}, nil
	}
}

// Cursor-stability effects already have native visibility. Finish their remote
// owners before pinning local publication; ACID uses its separate prepare proof.
func (tx *TxContext) beforeDecision(method string) func() error {
	if tx.Mode != TxCursorStability || method != "commit" && method != "rollback" {
		return nil
	}
	return func() error { return tx.finishRemoteParticipants(method) }
}

func (tx *transactionState) beginMigration() (func(), error) {
	if !tx.decisionMu.TryLock() {
		return nil, errClusterReadBusy
	}
	if tx.migrations == 0 {
		tx.migrationDone = make(chan struct{})
	}
	tx.migrations++
	tx.decisionMu.Unlock()
	return func() {
		tx.decisionMu.Lock()
		tx.migrations--
		if tx.migrations == 0 {
			close(tx.migrationDone)
		}
		tx.decisionMu.Unlock()
	}, nil
}

func (tx *TxContext) bindShardEndpointLocked(st *storageShardTransaction) *storageShardTransaction {
	if tx.endpoints == nil {
		tx.endpoints = make(map[uuid.UUID]*storageShardTransaction)
	}
	endpoint := tx.endpoints[st.shardUUID]
	if endpoint == nil {
		endpoint = st
		tx.endpoints[st.shardUUID] = st
	}
	if st.endpoint == nil {
		st.endpoint = endpoint
	}
	if endpoint != st && st.clusterShard != nil && !st.readOnly {
		endpoint.forwarded.Store(st)
	}
	return endpoint
}
func (tx *TxContext) ownedShardLocked(id uuid.UUID) *storageShardTransaction {
	var result *storageShardTransaction
	if directory := tx.shards.Load(); directory != nil {
		directory.Range(func(key, value any) bool {
			if key.(*storageShard).uuid == id {
				result = value.(*storageShardTransaction)
				return false
			}
			return true
		})
	}
	return result
}
func (st *storageShardTransaction) ClusterForwardedHandle() *scm.ClusterHandle {
	if next := st.forwarded.Load(); next != nil {
		return next.ClusterForwardedHandle()
	}
	return st.remoteObject
}

func (st *storageShardTransaction) ClusterEndpoint() scm.ClusterObject {
	if st.endpoint != nil {
		return st.endpoint
	}
	return st
}
func (st *storageShardTransaction) ownerURI() string {
	if next := st.forwarded.Load(); next != nil {
		return next.ownerURI()
	}
	if st.participantOwner != "" {
		return st.participantOwner
	}
	if st.remoteObject != nil {
		return st.remoteObject.Reference.Owner
	}
	if service := nodeScans.Load(); service != nil {
		return service.authNodeID()
	}
	return ""
}
func (st *storageShardTransaction) waitAuthority(ctx context.Context) error {
	if st.clusterShard == nil || !sharedClusterSource(st.clusterShard.t) {
		return nil
	}
	cell := st.clusterShard.coherence.Load()
	if cell == nil {
		return fmt.Errorf("transaction shard has no coherence cell")
	}
	cell = cell.resolved()
	if pending := cell.ownstate.Snapshot().Flight(); pending != nil {
		select {
		case <-pending.Done():
			return pending.Err()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// Decision publication and undo acquire native write rights once per shard.
func (tx *TxContext) claimDecisionRights(shards []*storageShard, wait bool) (func(), bool) {
	sort.Slice(shards, func(i, j int) bool { return shards[i].uuid.String() < shards[j].uuid.String() })
	var releases []func()
	complete := false
	release := func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}
	defer func() {
		if !complete {
			release()
		}
	}()
	for _, shard := range shards {
		if r := activeReplication(shard.t.schema); r != nil && validReplicaDatabase(shard.t.schema.Name) && !shard.t.isEphemeralQueryTable() {
			cell := r.shardCell(shard)
			if r.cluster != nil || !wait {
				_, done, admitted := r.writeResource(*cell.resource.Load(), tx, false, nil)
				if !admitted {
					// Never wait for another shard while retaining a partial set of
					// writers. Native UUIDs can change during a handover/rebuild;
					// sorting a stale generation directory cannot prevent that cycle.
					release()
					releases = nil
					if !wait {
						return func() {}, false
					}
					_, done, _ := r.writeResource(*cell.resource.Load(), tx, true, nil)
					done()
					return func() {}, false
				}
				releases = append(releases, done)
			} else {
				_, done, _ := r.writeResource(*cell.resource.Load(), tx, true, nil)
				releases = append(releases, done)
			}
		}
		shard.ensureMutationLog()
	}
	complete = true
	return release, true
}
