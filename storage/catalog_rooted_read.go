/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"context"
	"sync"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/storage/mosi"
)

// A rooted read retains actual native source/lifetime capabilities, never a
// runtime database projection or a right derived from a root's spelling.
// It is a cold setup receipt; ordinary row readers still acquire GetRead.
type catalogRootRead struct {
	source, view *database
	manager      *replicationManager
	anchor       []byte
	root         *catalogRoot
	anchorRoot   *catalogRoot
	generation   uint64
	committed    [catalogRelationCount]*storageShard
	liveVersion  uint64
	revision     *string
	saveSequence uint64
	shards       [catalogRelationCount]*storageShard
	cells        []*replicaCell
	schemaCell   *replicaCell
	shardCells   [catalogRelationCount]*replicaCell
	reads        []*mosi.ReadLease
	homes        []*database
	pins         []*storageShard
	local        *databaseLocalDeclarationLease
	definition   bool
	viewLifetime bool
	once         sync.Once
	context      context.Context
}

func (read *catalogRootRead) Close() error {
	if read == nil {
		return nil
	}
	read.once.Do(func() {
		for i := len(read.pins) - 1; i >= 0; i-- {
			read.pins[i].releaseCacheRead()
		}
		for i := len(read.reads) - 1; i >= 0; i-- {
			read.reads[i].Release()
		}
		if read.viewLifetime {
			read.view.persistenceLifecycle.RUnlock()
			read.viewLifetime = false
		}
		for i := len(read.homes) - 1; i >= 0; i-- {
			read.homes[i].persistenceLifecycle.RUnlock()
		}
		if read.definition {
			read.source.definitionMu.RUnlock()
		}
		if read.local != nil {
			read.local.Close()
		}
		read.source, read.view, read.manager, read.local = nil, nil, nil, nil
		read.anchor, read.root, read.anchorRoot, read.cells, read.reads, read.homes, read.pins = nil, nil, nil, nil, nil, nil, nil
		read.revision, read.schemaCell, read.context = nil, nil, nil
		read.shardCells = [catalogRelationCount]*replicaCell{}
		read.committed = [catalogRelationCount]*storageShard{}
		read.shards = [catalogRelationCount]*storageShard{}
	})
	return nil
}

func (read *catalogRootRead) retainHome(home *database) bool {
	if home == nil {
		return false
	}
	for _, held := range read.homes {
		if held == home {
			return true
		}
	}
	if !home.persistenceLifecycle.TryRLock() {
		return false
	}
	read.homes = append(read.homes, home)
	return true
}

func (read *catalogRootRead) retainCell(cell *replicaCell) bool {
	if cell == nil {
		return false
	}
	cell = cell.resolved()
	for _, held := range read.cells {
		if held == cell {
			return true
		}
	}
	lease, _ := cell.ownstate.TryRetainRead()
	if lease == nil {
		return false
	}
	read.cells = append(read.cells, cell)
	read.reads = append(read.reads, lease)
	return true
}

// Capture the EXISTING accepted root/queue owners before backend I/O. A
// generation/queue/committed-directory change is refusal evidence, not rights.
func (read *catalogRootRead) capturePosition() bool {
	source := read.source
	if !source.catalogPublicationMu.TryLock() {
		return false
	}
	defer source.catalogPublicationMu.Unlock()
	if !source.schemalock.TryLock() {
		return false
	}
	defer source.schemalock.Unlock()
	if !source.catalogMu.TryLock() {
		return false
	}
	defer source.catalogMu.Unlock()
	if !source.saveMu.TryLock() {
		return false
	}
	defer source.saveMu.Unlock()
	if source.saveInFlight || source.savePending != nil || source.savePanic != nil || source.saveRequested != source.saveCompleted ||
		source.schemaRecoveryRequired.Load() || source.schemaInitializing.Load() {
		return false
	}
	read.generation, read.committed = source.catalog.generation, source.catalog.committed
	read.liveVersion, read.revision = source.catalog.liveVersion.Load(), source.catalog.revision.Load()
	read.saveSequence = source.saveCompleted
	return true
}

// The native decoder refreshes only this REAL source's observed WAL cache.
// Read-only replay writes neither WAL nor schema and mints no decision/ID.
// Consume the stream completely before reporting a decoder failure, so the
// existing provider-owned replay worker also finishes on every failure path.
func (read *catalogRootRead) refreshWAL() bool {
	if err := read.context.Err(); err != nil {
		panic(err)
	}
	source := read.source
	if !source.transactionMu.TryLock() {
		return false
	}
	defer source.transactionMu.Unlock()
	if len(source.catalogDecisions) != 0 || len(source.catalogParticipants) != 0 {
		return false
	}
	_, entries, _ := source.persistence.ReplayLog(source.transactionLogKey(), true)
	var failure any
	for entry := range entries {
		if failure != nil {
			continue
		}
		func() {
			defer func() {
				if problem := recover(); problem != nil {
					failure = problem
				}
			}()
			if err := read.context.Err(); err != nil {
				failure = err
				return
			}
			if err := source.acceptDatabaseWALFrame(entry, source.committedTx, source.transactionGen); err != nil {
				failure = err
			}
		}()
	}
	if failure == nil {
		failure = read.context.Err()
	}
	if failure != nil {
		panic(failure)
	}
	return len(source.catalogDecisions) == 0 && len(source.catalogParticipants) == 0
}

// Only already admitted native generations enter this finite optimization.
// Missing rights, cluster log-union recovery, old/optional layouts, pending
// decisions and initializers keep their existing runtime/recovery owner.
// No acquisition, global cell creation or M declaration occurs here.
func (view *database) prepareRootedCatalogRead(tx *TxContext, document []byte) (_ *catalogRootRead, accepted bool) {
	if view == nil || systemSchemaDB == nil || replicationStarting.Load() {
		return nil, false
	}
	// The existing initializer publishes its flag under this same owner.
	// Read non-atomic runtime state only while initialization is excluded.
	if !view.catalogMu.TryLock() {
		return nil, false
	}
	cold := !view.schemaInitializing.Load() && view.srState == COLD
	view.catalogMu.Unlock()
	if !cold {
		return nil, false
	}
	source := GetDatabase(view.Name)
	if source == nil || source.schemaInitializing.Load() || sharedClusterDatabase(source.Name) {
		return nil, false
	}
	ctx := scanQueryContext(tx, context.Background())
	if err := ctx.Err(); err != nil {
		panic(err)
	}
	read := &catalogRootRead{source: source, view: view, manager: effectiveSchemaReplication(source), context: ctx}
	defer func() {
		if !accepted {
			read.Close()
		}
	}()
	if !source.definitionMu.TryRLock() {
		return nil, false
	}
	read.definition = true
	if read.manager != nil {
		read.schemaCell = read.manager.lookupCell(mosiResource{Database: source.Name})
		if read.manager.cluster != nil || read.manager.retired.Load() || !read.retainCell(read.schemaCell) {
			return nil, false
		}
	} else {
		// Same existing schema -> namespace owner and local lifetime pin.
		// An active/starting native adapter is never treated as standalone.
		if !source.schemalock.TryLock() {
			return nil, false
		}
		pinned := func() bool {
			defer source.schemalock.Unlock()
			if !databases.namespaceMu.TryLock() {
				return false
			}
			defer databases.namespaceMu.Unlock()
			if databases.ReadMap.Get(source.Name) != source || replication.Load() != nil || replicationStarting.Load() ||
				sharedClusterDatabase(source.Name) || source.localCatalogMaintenance.Load() != 0 {
				return false
			}
			read.local = source.admitLocalCatalogLocked(false)
			return true
		}()
		if !pinned {
			return nil, false
		}
	}
	if !read.retainHome(source) {
		return nil, false
	}
	if source != view {
		if !view.persistenceLifecycle.TryRLock() {
			return nil, false
		}
		read.viewLifetime = true // private view lifetime, never a physical-home grant
	}
	if source.persistence == nil || view.persistence == nil || source.persistence.StorageIdentity() != view.persistence.StorageIdentity() {
		return nil, false
	}
	if !read.capturePosition() {
		return nil, false
	}
	read.anchor = source.persistence.ReadSchema() // outside publication locks
	read.anchorRoot = readCatalogRoot(read.anchor)
	if read.anchorRoot == nil || read.anchorRoot.Version != catalogFormatVersion {
		return nil, false
	}
	if err := source.validateDocumentIdentity(read.anchor); err != nil {
		panic(err)
	}
	if document == nil {
		document = read.anchor
	}
	// A historical private native input is allowed only after every old and
	// current anchor UUID resolves to the SAME actually admitted native cell.
	// Standalone/cold publishers never stamp a stale root as the current cut.
	if (source == view || read.manager == nil) && !bytes.Equal(document, read.anchor) {
		return nil, false
	}
	if !bytes.Equal(document, read.anchor) {
		if err := source.validateDocumentIdentity(document); err != nil {
			panic(err)
		}
	}
	read.root = readCatalogRoot(document)
	if read.root == nil || read.root.Version != catalogFormatVersion {
		return nil, false
	}
	home := GetDatabase("system") // never construct a backend/UUID on a read
	if !read.retainHome(home) {
		return nil, false
	}
	source.initializeTransactionLog() // existing actual source WAL decoder
	if !read.refreshWAL() {
		return nil, false
	}
	if !source.catalogMu.TryLock() {
		return nil, false
	}
	defer source.catalogMu.Unlock()
	if source.catalog.generation != read.generation || source.catalog.committed != read.committed ||
		source.catalog.liveVersion.Load() != read.liveVersion || source.catalog.revision.Load() != read.revision {
		return nil, false
	}
	for i, relation := range catalogRelations {
		id, err := uuid.Parse(read.root.Shards[relation.name])
		if err != nil {
			panic(err) // readCatalogRoot already validates this required owner
		}
		if read.manager != nil {
			cell := read.manager.lookupCell(mosiResource{Database: source.Name, Table: catalogResourcePrefix + relation.name, Shard: id.String()})
			anchorCell := read.manager.lookupCell(mosiResource{Database: source.Name, Table: catalogResourcePrefix + relation.name, Shard: read.anchorRoot.Shards[relation.name]})
			if cell == nil || anchorCell == nil || cell.resolved() != anchorCell.resolved() || !read.retainCell(cell) {
				return nil, false
			}
			current := cell.resolved().publishedShard()
			if current == nil || current.t != systemSchemaTables[i] || current.catalogOwner != source.Name ||
				current.catalogVersion != read.root.Version || current.catalogHome == nil || current.catalogPrivate.Load() || !read.retainHome(current.home()) {
				return nil, false
			}
			read.shards[i] = current // actual successor/version/wrapped home
			read.shardCells[i] = cell.resolved()
			current.retainCacheRead()
			read.pins = append(read.pins, current)
			continue
		}
		if owner := source.catalog.committed[i]; owner != nil && owner.uuid == id && owner.catalogVersion != read.root.Version {
			return nil, false
		}
		if owner := source.catalog.committed[i]; owner != nil && owner.uuid == id && owner.catalogHome != nil &&
			owner.t == systemSchemaTables[i] && owner.catalogOwner == source.Name && !owner.catalogPrivate.Load() {
			ownerHome := owner.home()
			if !read.retainHome(ownerHome) || ownerHome.persistence == nil ||
				ownerHome.persistence.StorageIdentity() != home.persistence.StorageIdentity() {
				return nil, false
			}
			// A private codec projection must still open the disk decoder, but
			// pins the ACTUAL rooted generation that native retirement waits on.
			owner.retainCacheRead()
			read.pins = append(read.pins, owner)
			if source == view && source.catalog.live[i] == owner {
				read.shards[i] = owner
				continue
			}
		} else if source != view {
			return nil, false // no actual retained source for a private clone
		}
		read.shards[i] = loadDiskShard(source, home, catalogRelationID(i), id, read.root.Version, false)
	}
	return read, true
}

// Every lock in final installation is a try-lock. No WAL/native acquisition,
// callback or network runs while the final inventory/publication cut is held.
func (read *catalogRootRead) install(allowCreate bool) bool {
	if read == nil || read.source == nil || read.view == nil {
		return false
	}
	if err := read.context.Err(); err != nil {
		panic(err)
	}
	source, view := read.source, read.view
	if !source.catalogPublicationMu.TryLock() {
		return false
	}
	defer source.catalogPublicationMu.Unlock()
	if !source.schemalock.TryLock() {
		return false
	}
	defer source.schemalock.Unlock()
	if !source.catalogMu.TryLock() {
		return false
	}
	defer source.catalogMu.Unlock()
	if source != view {
		if !view.catalogMu.TryLock() {
			return false
		}
		defer view.catalogMu.Unlock()
	}
	if !source.saveMu.TryLock() {
		return false
	}
	idle := !source.saveInFlight && source.savePending == nil && source.savePanic == nil &&
		source.saveRequested == read.saveSequence && source.saveCompleted == read.saveSequence
	source.saveMu.Unlock()
	if !idle || source.schemaInitializing.Load() || view.schemaInitializing.Load() || view.srState != COLD || source.schemaRecoveryRequired.Load() ||
		effectiveSchemaReplication(source) != read.manager || source.catalog.generation != read.generation ||
		source.catalog.committed != read.committed || source.catalog.liveVersion.Load() != read.liveVersion || source.catalog.revision.Load() != read.revision {
		return false
	}
	for _, cell := range read.cells {
		if !cell.acquire.TryLock() {
			return false
		}
		defer cell.acquire.Unlock()
	}
	if source == view {
		for _, t := range systemSchemaTables {
			if !t.mu.TryLock() {
				return false
			}
			defer t.mu.Unlock()
		}
	}
	if !source.transactionMu.TryRLock() {
		return false
	}
	defer source.transactionMu.RUnlock()
	if len(source.catalogDecisions) != 0 || len(source.catalogParticipants) != 0 {
		return false // nonempty inventory belongs to actual recovery, not a guess
	}
	if !databases.namespaceMu.TryLock() {
		return false
	}
	defer databases.namespaceMu.Unlock()
	if databases.ReadMap.Get(source.Name) != source || replicationStarting.Load() ||
		effectiveSchemaReplication(source) != read.manager || source.persistence.StorageIdentity() != view.persistence.StorageIdentity() {
		return false
	}
	for _, held := range read.homes {
		if databases.ReadMap.Get(held.Name) != held {
			return false
		}
	}
	if read.manager != nil {
		schema := read.manager.lookupCell(mosiResource{Database: source.Name})
		if read.manager.retired.Load() || schema == nil || schema.resolved() != read.schemaCell {
			return false
		}
		for i, relation := range catalogRelations {
			id := read.root.Shards[relation.name]
			cell := read.manager.lookupCell(mosiResource{Database: source.Name, Table: catalogResourcePrefix + relation.name, Shard: id})
			anchorCell := read.manager.lookupCell(mosiResource{Database: source.Name, Table: catalogResourcePrefix + relation.name, Shard: read.anchorRoot.Shards[relation.name]})
			if cell == nil || anchorCell == nil || cell.resolved() != read.shardCells[i] || cell.resolved() != anchorCell.resolved() || cell.resolved().publishedShard() != read.shards[i] {
				return false
			}
		}
	}
	if view.catalog.live[0] != nil {
		for i, prepared := range read.shards {
			current := view.catalog.live[i]
			if current == nil || current.t != prepared.t || current.uuid != prepared.uuid || current.catalogVersion != prepared.catalogVersion ||
				current.catalogOwner != source.Name || current.catalogHome == nil || current.home().persistence.StorageIdentity() != prepared.home().persistence.StorageIdentity() ||
				read.manager != nil && current != prepared {
				return false
			}
		}
		return true
	}
	if !allowCreate {
		return false
	}
	revision := read.anchorRoot.Revision
	if read.revision != nil {
		revision = *read.revision // actual accepted source publication, revalidated above
	}
	view.catalog.revision.Store(&revision)
	view.catalog.forwards = read.anchorRoot.Forwards
	view.catalog.live, view.catalog.committed = read.shards, read.shards
	view.catalog.rootReady.Store(true)
	if source == view {
		for i, t := range systemSchemaTables {
			publishCatalogPartitionLocked(t, source.Name, read.shards[i])
		}
	}
	return true
}
