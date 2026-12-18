/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify it under
the terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
This program is distributed WITHOUT ANY WARRANTY; without even the implied
warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See
<https://www.gnu.org/licenses/> for a copy of the GNU General Public License.
*/

package storage

import "io"
import "fmt"
import "sync"
import "bytes"
import "context"
import "reflect"
import "runtime"
import "strings"
import "sync/atomic"
import "crypto/sha256"
import "encoding/json"
import "encoding/binary"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// The receiver owns one private backend writer per active transfer. Packet
// memory is bounded by the connection queue; schema JSON uses the existing
// byte-slice persistence API, while column/blob bytes go directly to writers.
type replicaImport struct {
	catalogInput    *replicaCatalogInput // native format fact, never serialized or permission
	untrusted       bool
	columnAdmission *replicaColumnAdmission
	header          mosiPacket
	engine          PersistenceEngine
	home            *database // physical staging owner; permissions use header.Resource
	// Set at unpublished construction from completed local data placement.
	// Duplicate immutable columns are consumed without reopening their files.
	knownContent bool
	superseded   bool
	discard      bool // authenticated obsolete background stream; no backend is opened
	writer       io.WriteCloser
	schema       bytes.Buffer
	routes       bytes.Buffer
	objectKind   string
	objectName   string
}

type replicaStep struct {
	peer     string
	resource mosiResource
	epoch    uint64
	content  string
	done     chan struct{}
	once     sync.Once
	err      error
}

// Source preparation follows native lifecycle -> MOSI handover ownership.
// The caller releases this capability before sending packets; the idempotent
// local release also supports deferred cleanup of preparation failures.
func replicaPersistenceDatabase(resource mosiResource) *database {
	if isCatalogResource(resource) {
		return catalogBackendDatabase()
	}
	return databases.Get(resource.Database)
}

func replicaPersistenceRead(resource mosiResource) (func(), error) {
	if resource.Shard == "" {
		return func() {}, nil
	}
	db := replicaPersistenceDatabase(resource)
	if db == nil {
		return nil, fmt.Errorf("missing shard database")
	}
	db.persistenceLifecycle.RLock()
	released := false
	return func() {
		if !released {
			released = true
			db.persistenceLifecycle.RUnlock()
		}
	}, nil
}

// A request ID names one operation, not just a peer/resource pair. An old
// epoch or a different installed content cannot complete its acknowledgement.
func (step *replicaStep) matches(source string, packet mosiPacket) bool {
	return step.peer == source && step.resource == packet.Resource && step.epoch == packet.Epoch && (step.content == "" || step.content == packet.Content)
}

func (step *replicaStep) finish(err error) { step.once.Do(func() { step.err = err; close(step.done) }) }

// publishLocal changes only execution permission. In particular, handing M to
// an attached slave leaves the master's outward clusterstate unchanged. The
// wire adapter must explicitly publish an outer revocation AFTER this call.
func (r *replicationManager) publishLocal(resource mosiResource, phase mosi.Phase) {
	c := r.resourceCell(resource)
	if phase != mosi.M {
		if capture := c.liveTransfer.Load(); capture != nil {
			for _, shard := range capture.shards {
				shard.mu.Lock()
				if shard.logfile != nil {
					shard.logfile.Close()
					shard.logfile = nil
				}
				shard.mu.Unlock()
			}
		}
	}
	if phase == mosi.IO {
		if copy := c.liveCopy.Swap(nil); copy != nil {
			copy.release()
		}
	}
	c.ownstate.Publish(phase)
	if phase == mosi.IO && resource.Shard != "" {
		// Cached analytic results must stop being reusable before a remote
		// writer changes this source. This is publication work, not a scan/read
		// counter. Revoke local reads first: otherwise a cache can initialize
		// again from old S payloads after its invalidation and survive the ACK.
		if shard := c.current.Load(); shard != nil {
			invalidateDependentCaches(shard.t, true)
		}
	}
	if capture := c.liveTransfer.Load(); capture != nil {
		capture.releaseMaintenance()
	}
}

func (r *replicationManager) localRecord(resource mosiResource, phase mosi.Phase, content string) {
	r.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.State = resource, phase.String()
		if content != "" {
			record.Content = content
		}
		return true
	})
}

// establishAuthority publishes an unpublished resource from the existing
// declaration/recovery proof. record.State is the LOCAL permission, not the
// aggregate rights of the master's domain. A known remote owner still belongs
// to that root domain; an unknown backup owner establishes no outward rights.
//
// This root/leaf mapping is the current replication adapter only. Cluster join
// must supply real outward grants instead of deriving M from the master role.
// Recursive groups apply this same pair at each boundary; peer routing and
// directory ownership belong to their adapters, never to query admission.
func (r *replicationManager) establishAuthority(c *replicaCell, record replicaRecord) {
	own := mosi.ParsePhase(record.State)
	outer := own
	if r.master {
		outer = mosi.IO
		if record.Owner != "" {
			outer = mosi.M
		}
	}
	c.clusterstate.Establish(outer)
	c.ownstate.Establish(own)
}

func (r *replicationManager) declareShard(shard *storageShard, owner string, local bool) *replicaCell {
	if shard.catalogOwner == "" {
		r.restoreTableRoutes(shard.t)
	}
	if r.cluster != nil {
		return r.cluster.declareShard(shard, local)
	}
	resource := r.shardResource(shard)
	c := r.declareShardResource(resource, owner, local)
	c.current.CompareAndSwap(nil, shard)
	shard.coherence.CompareAndSwap(nil, c)
	return c
}

// A native table declaration introduces its data UUIDs before runtime columns
// need to be materialized. Registration supplies authority, never a payload.
func (r *replicationManager) declareShardResource(resource mosiResource, owner string, local bool) *replicaCell {
	c := r.resourceCell(resource)
	initialized := false
	record := r.updateRecord(resource, func(record *replicaRecord) bool {
		// Schema loading may retain predecessor files while data is in flight.
		// Update its table name without reverting an already forwarded UUID.
		publication := *c.resource.Load()
		if publication.Table != resource.Table {
			publication.Table = resource.Table
			r.publishCellsLocked(c, &publication)
		}
		if record.Owner != "" {
			changed := record.Resource != resource
			record.Resource = resource
			if r.master && !r.restoring[resource.Database] {
				if r.confirmed == nil {
					r.confirmed = make(map[string]string)
				}
				r.confirmed[r.resourceKey(resource)] = record.Owner
			}
			return changed
		}
		record.Resource, record.Owner, record.Epoch = resource, owner, 1
		record.State = "IO"
		if local {
			record.State, record.Content = "M", resource.Shard
		}
		if r.master {
			schemaKey := mosiResource{Database: resource.Database}.key()
			known := !r.restoring[resource.Database] || r.confirmed[schemaKey] != "" && (owner == r.id || r.peers[owner].recovered()) && len(r.recoveryReports[resource.key()]) == 0
			if !known {
				record.Owner, record.State = "", "IO"
			} else {
				if r.confirmed == nil {
					r.confirmed = make(map[string]string)
				}
				r.confirmed[r.resourceKey(resource)] = record.Owner
			}
		}
		initialized = true
		return true
	})
	if initialized {
		r.establishAuthority(c, record)
	}
	return c
}

// replicationShards snapshots the tenant's native partitions, irrespective of
// their physical backend or whether Go declarations have caught up with MOSI.
func (db *database) replicationShards() (shards []*storageShard) {
	for _, relation := range systemSchemaTables {
		if relation != nil {
			for _, shard := range relation.activeTopology().shards {
				if shard != nil && shard.catalogOwner == db.Name {
					shards = append(shards, shard)
				}
			}
		}
	}
	for _, table := range db.tables.GetAll() {
		if table.isEphemeralQueryTable() {
			continue
		}
		for _, shard := range table.ActiveShards() {
			if shard != nil {
				shards = append(shards, shard)
			}
		}
	}
	return
}

func (r *replicationManager) schemaShards(db *database, owner string, local bool) {
	for _, shard := range db.replicationShards() {
		r.declareShard(shard, owner, local)
	}
}

func (r *replicationManager) findShard(resource mosiResource) *storageShard {
	if isCatalogResource(resource) {
		return r.findCatalogShard(resource)
	}
	db := databases.Get(resource.Database)
	if db == nil {
		return nil
	}
	db.ensureLoaded()
	table := db.loadCatalogTable(resource.Table)
	if table == nil {
		return nil
	}
	for _, shard := range table.ActiveShards() {
		if shard != nil && r.resourceKey(mosiResource{Database: resource.Database, Table: resource.Table, Shard: shard.uuid.String()}) == r.resourceKey(resource) {
			return shard
		}
	}
	return nil
}

func (r *replicationManager) shardCell(shard *storageShard) *replicaCell {
	if c := shard.coherence.Load(); c != nil {
		return c.resolved()
	}
	if shard.catalogOwner == "" {
		r.restoreTableRoutes(shard.t)
	}
	resource := shard.replicationResource()
	c := r.resourceCell(resource)
	c.current.CompareAndSwap(nil, shard)
	shard.coherence.CompareAndSwap(nil, c)
	return c
}

// schemaTransferData captures the current native declaration owner. Runtime
// relations participate in coherence but never enter backend recovery metadata.
func (r *replicationManager) schemaTransferData(db *database) []byte {
	if r.cluster == nil {
		return db.persistence.ReadSchema()
	}
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	data, err := db.marshalSchema(true)
	if err != nil {
		panic(err)
	}
	// The live declaration document intentionally has no durable catalog root.
	// Carry the tenant's actual resource names in the authenticated stream.
	// They identify native inputs, never permissions, storage paths or payloads.
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		panic(err)
	}
	partitions := make(map[string]uuid.UUID, len(catalogRelations))
	for i, relation := range catalogRelations {
		// A live handoff can advance the system partition independently of
		// the declaration owner's last local checkpoint.
		topology := systemSchemaTables[i].activeTopology()
		shard := topology.shards[catalogPartitionIndex(topology.dimensions[0], scm.NewString(db.Name))]
		if shard == nil || shard.catalogOwner != db.Name || shard.t != systemSchemaTables[i] || shard.catalogPrivate.Load() {
			panic("cluster schema lost its catalog partition")
		}
		partitions[relation.name] = shard.uuid
	}
	document["live_catalog_shards"] = marshalCatalogValue(partitions)
	return marshalCatalogValue(document)
}

// Decode the complete directory before entering the cold loader. Physical
// generations belong to the transport digest, not the parked reader's logical
// declaration comparison. A live directory is never a durable checkpoint.
func clusterCatalogDirectory(data []byte) ([]byte, []uuid.UUID, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, nil, err
	}
	raw, present := document["live_catalog_shards"]
	if !present {
		return nil, nil, fmt.Errorf("cluster schema lacks its catalog directory")
	}
	var partitions map[string]uuid.UUID
	if err := json.Unmarshal(raw, &partitions); err != nil || len(partitions) != len(catalogRelations) {
		return nil, nil, fmt.Errorf("incomplete cluster catalog directory")
	}
	ids := make([]uuid.UUID, len(catalogRelations))
	seen := make(map[uuid.UUID]bool, len(ids))
	for i, relation := range catalogRelations {
		id := partitions[relation.name]
		if id == uuid.Nil || seen[id] {
			return nil, nil, fmt.Errorf("invalid cluster catalog partition for %s", relation.name)
		}
		ids[i], seen[id] = id, true
	}
	delete(document, "live_catalog_shards")
	return marshalCatalogValue(document), ids, nil
}

// prepareResource rebuilds exactly one logical shard, never its siblings. Its
// sealed MOSI handover is already owned and native transactions have drained. The
// existing rebuild forwards mutations and retains old reader generations.
func (r *replicationManager) prepareResource(resource mosiResource) (content string, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("replication prepare: %v", failure)
		}
	}()
	if resource == globalResource && r.cluster != nil {
		return r.cluster.prepareGlobal()
	}
	db := databases.Get(resource.Database)
	if db == nil {
		return "", fmt.Errorf("database does not exist")
	}
	if !isCatalogResource(resource) {
		db.ensureLoaded()
	}
	if resource.Shard == "" {
		if r.cluster == nil {
			r.schemaShards(db, r.id, true)
			if !r.master {
				db.prepareReplicaCatalog()
			}
		}
		db.save(nil, nil)
		return r.schemaDigest(r.schemaTransferData(db))
	}
	c := r.resourceCell(resource)
	shard := c.publishedShard()
	if shard == nil {
		shard = r.findShard(resource)
	}
	if shard == nil {
		return "", fmt.Errorf("shard does not exist")
	}
	table := shard.t
	if r.cluster != nil {
		c.current.CompareAndSwap(nil, shard)
		shard.coherence.CompareAndSwap(nil, c)
	}
	if r.cluster != nil && (isCatalogResource(resource) || !c.writesDrained() || ((table.PersistencyMode == Memory || table.PersistencyMode == Cache || table.PersistencyMode == Sloppy) && shard.state() != COLD)) {
		table.maintenanceMu.Lock()
		transferred := false
		defer func() {
			if !transferred {
				table.maintenanceMu.Unlock()
			}
		}()
		capture, err := r.captureLiveShard(c, shard)
		if err != nil {
			return "", err
		}
		capture.maintenanceRelease = table.maintenanceMu.Unlock
		transferred = true
		if previous := c.liveTransfer.Swap(capture); previous != nil {
			previous.release()
		}
		return shard.uuid.String(), nil
	}
	if r.cluster != nil && shard.state() == COLD {
		// Backend-only authority is current by invariant. There are no local
		// deltas to rebuild: transfer its reference and native commit authority.
		// In particular, a coordinator must not load a shard it is delegating.
		if table.PersistencyMode == Memory || table.PersistencyMode == Cache {
			return "", fmt.Errorf("volatile data needs a separate replication store")
		}
		return shard.uuid.String(), nil
	}
	lease := GlobalMaintenanceRAMBudget.Acquire(estimateTableMaintenanceBytes(table))
	defer lease.Release()
	table.maintenanceMu.Lock()
	defer table.maintenanceMu.Unlock()
	shard.ensureLoaded() // replay a recovered WAL before testing delta-free state
	force := false
	for _, column := range shard.t.columnDeclarations() {
		if !column.Computor.IsNil() {
			continue
		}
		reader := shard.home().persistence.ReadColumn(shard.uuid.String(), column.Name)
		if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
			force = true
		}
		reader.Close()
	}
	var rebuilt *storageShard
	if isCatalogResource(resource) && shard.catalogVersion < catalogFormatVersion {
		for {
			encoding, err := admitCanonicalCatalogRebuild(c, shard)
			if err != nil {
				return "", err
			}
			rebuilt = shard.rebuild(true, shardRebuildOptions{catalogEncoding: encoding})
			if rebuilt == shard {
				return "", fmt.Errorf("canonical catalog rebuild did not advance its source")
			}
			if rebuilt.catalogVersion == catalogFormatVersion {
				break
			}
			if rebuilt.catalogVersion != shard.catalogVersion {
				return "", fmt.Errorf("canonical catalog successor has an unrelated codec")
			}
			// A completed ordinary rebuild may already own next. Publish that
			// real raw successor and re-admit it under the SAME handover.
			shard.flushRebuildSuccessor(rebuilt)
			if err := r.replaceShard(shard.replicationResource(), shard, rebuilt); err != nil {
				return "", err
			}
			shard, c = rebuilt, c.resolved()
		}
	} else {
		rebuilt = shard.rebuild(force)
	}
	shard.flushRebuildSuccessor(rebuilt)
	if table.PersistencyMode != Memory && table.PersistencyMode != Cache && table.Name != ".blobs" {
		if _, valid := readBlobManifest(rebuilt.home().persistence.ReadColumn(rebuilt.uuid.String(), blobManifestColumn)); !valid {
			if _, valid := backfillBlobManifest(rebuilt, true); !valid {
				return "", fmt.Errorf("invalid shard blob manifest")
			}
		}
	}
	if rebuilt != shard {
		if r.cluster == nil && !isCatalogResource(resource) && table.PersistencyMode != Memory && table.PersistencyMode != Cache {
			// The source keeps this generation too: writes acknowledged after
			// reclaim append to its WAL, even if the tenant root still names
			// its predecessor. Persist local placement before publishing it;
			// preparing a handover must not checkpoint independent catalog rows.
			rebuilt.home().persistence.SyncNamespace()
			if err := r.saveBackup(resource, rebuilt.uuid.String(), nil); err != nil {
				return "", err
			}
		}
		if err := r.replaceShard(resource, shard, rebuilt); err != nil {
			return "", err
		}
	}
	c.current.Store(rebuilt)
	return rebuilt.uuid.String(), nil
}

// replaceShard publishes a point update to one table's immutable runtime topology.
// The transfer owns its content/route backup; receiving data cannot checkpoint
// or take write authority over the independent catalog partitions. Old pointers
// and files remain owned by their existing snapshots.
func (r *replicationManager) replaceShard(resource mosiResource, previous, replacement *storageShard) error {
	if isCatalogResource(resource) {
		return r.replaceCatalogShard(resource, previous, replacement)
	}
	db := databases.Get(resource.Database)
	if db == nil {
		return fmt.Errorf("missing database for shard patch")
	}
	table := db.tables.Get(resource.Table)
	if table == nil {
		return fmt.Errorf("missing table for shard patch")
	}
	cell := r.resourceCell(resource)
	if previous != replacement {
		cell.retainShard(previous)
		r.forwardResource(resource, mosiResource{Database: resource.Database, Table: resource.Table, Shard: replacement.uuid.String()})
		cell = cell.resolved()
		replacement.coherence.Store(cell)
	}
	table.mu.Lock()
	replace := func(shards []*storageShard) []*storageShard {
		result := append([]*storageShard(nil), shards...)
		for i, shard := range result {
			if shard == previous || (shard != nil && r.resourceCell(mosiResource{Database: resource.Database, Table: resource.Table, Shard: shard.uuid.String()}) == cell) {
				result[i] = replacement
			}
		}
		return result
	}
	table.Shards, table.PShards = replace(table.Shards), replace(table.PShards)
	table.publishTopologyLocked()
	table.mu.Unlock()
	return nil
}

// replicaTransfer binds one immutable content before releasing source write
// ownership. The active outgoing registry protects its backend objects from
// reclamation; no writer lock is retained by the network.
type replicaTransfer struct {
	catalogInput *replicaCatalogInput // actual retained source format/home, not a permission
	routes       []shardForward
	engine       PersistenceEngine
	schema       []byte
	shard        *storageShard
	columns      []*column
	content      string
	volatile     bool
	blobTable    bool
	payload      ReadAccess // existing eviction lease, only for volatile streamed RAM
	manager      *replicationManager
	database     string
	released     bool // exclusively owned by the sending caller
}

// Caller owns the database persistence lifecycle while binding the content.
func (r *replicationManager) captureResource(resource mosiResource, content string) (*replicaTransfer, error) {
	db := databases.Get(resource.Database)
	if db == nil {
		return nil, fmt.Errorf("missing database")
	}
	transfer := &replicaTransfer{engine: db.persistence, content: content, routes: r.shardRoutes(resource)}
	complete := false
	defer func() {
		if !complete {
			transfer.release()
		}
	}()
	if resource.Shard == "" {
		transfer.schema = append([]byte(nil), r.schemaTransferData(db)...)
		actual, err := r.schemaDigest(transfer.schema)
		if err != nil {
			return nil, err
		}
		if content != "" && actual != content {
			return nil, fmt.Errorf("schema content changed before transfer")
		}
		// A durable checkpoint can precede native active-topology publication
		// (overflow rebuild). Publish its exact UUID edges before a peer can
		// acquire one of the successor UUIDs advertised in this schema.
		if err := r.restoreSchemaRoutes(transfer.schema); err != nil {
			return nil, err
		}
		transfer.routes = r.shardRoutes(resource)
		transfer.content = actual
		complete = true
		return transfer, nil
	}
	cell := r.resourceCell(resource)
	shard := cell.current.Load()
	diagnosticSelectedHistory := false
	if shard != nil && content != "" && shard.uuid.String() != content {
		shard = nil
		if history := cell.retiredShards.Load(); history != nil {
			for _, entry := range *history {
				if previous := entry.Value(); previous != nil && previous.uuid.String() == content {
					shard = previous
					diagnosticSelectedHistory = true
					break
				}
			}
		}
	}
	if shard == nil {
		return nil, fmt.Errorf("missing transfer content")
	}
	transfer.shard, transfer.content = shard, shard.uuid.String()
	transfer.engine = shard.home().persistence
	if isCatalogResource(resource) && shard.catalogVersion != 0 {
		input, err := captureReplicaCatalogInput(mosiPacket{Resource: resource, Content: transfer.content}, transfer.engine, shard.home(), shard)
		if err != nil {
			return nil, err
		}
		transfer.catalogInput = input
	}
	transfer.columns = shard.t.columnDeclarations()
	transfer.volatile = shard.t.PersistencyMode == Memory || shard.t.PersistencyMode == Cache
	transfer.blobTable = shard.t.Name == ".blobs"
	if transfer.volatile {
		transfer.payload = shard.getRead(nil, shardReadOptions{snapshot: true})
	}
	transfer.manager, transfer.database = r, resource.Database
	r.transfers.Store(transfer, shard.home().Name)
	diagnosticCatalogStaticCapture(resource, content, transfer, diagnosticSelectedHistory)
	complete = true
	return transfer, nil
}

// The sender is the sole release owner. GC sees only the registry entry;
// ordinary queries and local write admission never inspect or update it.
func (transfer *replicaTransfer) release() {
	if transfer.released {
		return
	}
	transfer.released = true
	transfer.payload.Release()
	if transfer.manager != nil {
		transfer.manager.transfers.Delete(transfer)
	}
}

func (r *replicationManager) hasTransfers(database string) bool {
	found := false
	r.transfers.Range(func(key, value any) bool {
		found = value.(string) == database || key.(*replicaTransfer).database == database
		return !found
	})
	return found
}

func (r *replicationManager) sendResource(peer *mosiPeer, header mosiPacket, transfer *replicaTransfer) (err error) {
	defer runtime.KeepAlive(transfer)
	defer transfer.release()

	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("replication transfer: %v", failure)
		}
	}()
	header.Content = transfer.content
	if header.Resource.Shard != "" {
		header.Forwards = transfer.routes
	}
	header.Kind = "begin"
	header.CatalogInput = nil
	if transfer.catalogInput != nil {
		descriptor := transfer.catalogInput.descriptor()
		header.CatalogInput = &descriptor
	}
	if err := peer.post(header); err != nil {
		return err
	}
	header.CatalogInput = nil // the content descriptor belongs only to begin
	header.Forwards = nil     // routes are introduced once, before streaming payload
	if header.Resource.Shard == "" {
		if len(transfer.routes) != 0 {
			routes, err := json.Marshal(transfer.routes)
			if err != nil {
				return err
			}
			if err := peer.sendObject(header, "routes", "", io.NopCloser(bytes.NewReader(routes))); err != nil {
				return err
			}
		}
		if err := peer.sendObject(header, "schema", "", io.NopCloser(bytes.NewReader(transfer.schema))); err != nil {
			return err
		}
	} else {
		shard := transfer.shard
		volatile := transfer.volatile
		for _, column := range transfer.columns {
			if !r.master && column.IsTemp {
				continue
			}
			if column.Computor.IsNil() {
				var reader io.ReadCloser
				if volatile {
					reader = replicaColumnStream(shard.getColumnStorageInput(column.Name, false, shard.initializedColumnInput(shard.t.bindColumnInput(nil)), nil))
				} else {
					reader = transfer.engine.ReadColumn(header.Content, column.Name)
				}
				if err := peer.sendObject(header, "column", column.Name, reader); err != nil {
					return err
				}
			}
		}
		manifest := transfer.engine.ReadColumn(header.Content, blobManifestColumn)
		if missing, ok := manifest.(interface{ Missing() bool }); !ok || !missing.Missing() {
			if err := peer.sendObject(header, "column", blobManifestColumn, manifest); err != nil {
				return err
			}
		} else {
			manifest.Close()
		}
		references := make(map[string]struct{})
		if volatile {
			for _, column := range transfer.columns {
				if column.Computor.IsNil() {
					appendColumnBlobReferences(shard.getColumnStorageInput(column.Name, false, shard.initializedColumnInput(shard.t.bindColumnInput(nil)), nil), references, shard.main_count)
				}
			}
		} else if !transfer.blobTable {
			var valid bool
			references, valid = readBlobManifest(transfer.engine.ReadColumn(header.Content, blobManifestColumn))
			if !valid {
				return fmt.Errorf("invalid shard blob manifest")
			}
		}
		for hash := range references {
			if err := peer.sendObject(header, "blob", hash, transfer.engine.ReadBlob(hash)); err != nil {
				return err
			}
		}
	}
	header.Kind = "end"
	return peer.post(header)
}

// Volatile table modes have no committed column file. Serialize an immutable
// rebuilt content through a pipe, retaining the same bounded packet path.
func replicaColumnStream(column ColumnStorage) io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		defer func() {
			if failure := recover(); failure != nil {
				writer.CloseWithError(fmt.Errorf("column serialization: %v", failure))
			} else {
				writer.Close()
			}
		}()
		column.Serialize(writer)
	}()
	return reader
}

func (r *replicationManager) startImport(packet mosiPacket) (*replicaImport, error) {
	if packet.CatalogInput != nil {
		if err := r.rejectCatalogDescriptorConflict(packet); err != nil {
			return nil, err
		}
	}
	db := databases.Get(packet.Resource.Database)
	home := replicaPersistenceDatabase(packet.Resource)
	var engine PersistenceEngine
	if isCatalogResource(packet.Resource) {
		if _, valid := catalogResourceRelation(packet.Resource); !valid {
			return nil, fmt.Errorf("unknown catalog relation")
		}
		systemSchema()
		engine = catalogBackendDatabase().persistence
	} else if db != nil {
		if packet.Resource.Shard != "" {
			// Complete lazy catalog publication before registering the import or
			// acquiring importPublication at completion. Startup GC may own the
			// same loadOnce; a discovered database is not yet a loaded schema.
			db.ensureLoaded()
			db.loadCatalogTable(packet.Resource.Table)
		}
		engine = db.persistence
	} else {
		engine = createPersistenceFromConfig(packet.Resource.Database, databaseBackendConfig(packet.Resource.Database))
	}
	if engine == nil {
		return nil, fmt.Errorf("invalid local backend")
	}
	r.mu.Lock()
	known := packet.Resource.Shard != "" && packet.Content != "" && (r.directory.Records[r.resourceKey(packet.Resource)].Content == packet.Content || r.backups[r.resourceKey(packet.Resource)].Content == packet.Content)
	r.mu.Unlock()
	if cell := r.lookupCell(packet.Resource); !known && packet.Resource.Shard != "" && cell != nil {
		if history := cell.retiredShards.Load(); history != nil {
			for _, entry := range *history {
				if shard := entry.Value(); shard != nil && shard.uuid.String() == packet.Content {
					known = true
					break
				}
			}
		}
	}
	transfer := &replicaImport{header: packet, engine: engine, home: home, knownContent: known}
	if packet.CatalogInput != nil {
		if err := r.rejectCatalogDescriptorConflict(packet); err != nil {
			return nil, err
		}
		input, err := bindReplicaCatalogDescriptor(packet, engine, home)
		if err != nil {
			return nil, err
		}
		transfer.catalogInput = input
		if cell := r.lookupCell(packet.Resource); cell != nil {
			if current := cell.current.Load(); current != nil && current.uuid.String() == packet.Content &&
				current.t == systemSchemaTables[input.relation] && current.catalogOwner == input.database && current.catalogHome != nil &&
				(current.catalogVersion == 0 || current.catalogVersion == input.version) && current.catalogHome.persistence != nil && current.catalogHome.persistence.StorageIdentity() == input.storage {
				transfer.knownContent = true // actual completed local UUID: never reopen existing immutable columns
			}
		}
	}
	return transfer, nil
}

func (transfer *replicaImport) abort() {
	if transfer.writer != nil {
		abortPersistenceWrite(transfer.writer)
		transfer.writer = nil
	}
}

func (transfer *replicaImport) packet(packet mosiPacket) error {
	if packet.Resource != transfer.header.Resource || packet.Epoch != transfer.header.Epoch || packet.Content != transfer.header.Content {
		return fmt.Errorf("transfer header changed")
	}
	switch packet.Kind {
	case "object":
		if transfer.writer != nil || transfer.objectKind != "" {
			return fmt.Errorf("unfinished object")
		}
		transfer.objectKind, transfer.objectName = packet.ObjectKind, packet.Object
		switch packet.ObjectKind {
		case "schema", "routes":
			if packet.Resource.Shard != "" {
				return fmt.Errorf("schema in shard transfer")
			}
		case "column":
			if packet.Resource.Shard == "" {
				return fmt.Errorf("column in schema transfer")
			}
			db := databases.Get(packet.Resource.Database)
			if db == nil {
				return fmt.Errorf("unknown column database")
			}
			var table *table
			if relation, catalog := catalogResourceRelation(packet.Resource); catalog {
				table = systemSchemaTables[relation]
			} else {
				db.ensureLoaded()
				table = db.tables.Get(packet.Resource.Table)
			}
			if table == nil {
				return fmt.Errorf("unknown column table")
			}
			if transfer.untrusted && packet.Object == blobManifestColumn {
				for _, column := range table.columnDeclarations() {
					if column.Name == blobManifestColumn {
						return fmt.Errorf("blob manifest conflicts with a declared column")
					}
				}
			}
			if packet.Object != blobManifestColumn {
				found := false
				for _, column := range table.columnDeclarations() {
					if column.Name == packet.Object && column.Computor.IsNil() {
						found = true
						break
					}
				}
				if !found {
					return fmt.Errorf("unknown transferred column")
				}
			}
			if _, err := uuid.Parse(packet.Content); err != nil {
				return err
			}
			if transfer.knownContent {
				// WriteColumn may truncate immediately: backends expect a private
				// new content. Reconnect backups can resend an already completed
				// UUID, whose immutable payload must survive even an aborted resend.
				// A volatile content may have no local column files yet; those
				// still need their first installation through the normal writer.
				exists, err := func() (bool, error) {
					existing := transfer.engine.ReadColumn(packet.Content, packet.Object)
					defer existing.Close()
					if missing, ok := existing.(interface{ Missing() bool }); ok && missing.Missing() {
						return false, nil
					}
					var marker [1]byte
					n, err := existing.Read(marker[:])
					if err != nil && err != io.EOF {
						return false, err
					}
					return n != 0, nil
				}()
				if err != nil {
					return err
				}
				if exists {
					return nil
				}
			}
			transfer.writer = transfer.engine.WriteColumn(packet.Content, packet.Object)
			if transfer.untrusted && packet.Object != blobManifestColumn {
				transfer.columnAdmission = &replicaColumnAdmission{}
			}
		case "blob":
			if !validBlobHash(packet.Object) {
				return fmt.Errorf("invalid blob hash")
			}
			transfer.writer = transfer.engine.WriteBlob(packet.Object)
		default:
			return fmt.Errorf("invalid object kind")
		}
	case "chunk":
		if packet.ObjectKind != transfer.objectKind || packet.Object != transfer.objectName {
			return fmt.Errorf("object header changed")
		}
		data, err := decodeMosiChunk(packet)
		if err != nil {
			return err
		}
		if transfer.columnAdmission != nil {
			if err := transfer.columnAdmission.write(data); err != nil {
				return err
			}
		}
		if transfer.objectKind == "routes" {
			_, err = transfer.routes.Write(data)
		} else if transfer.objectKind == "schema" {
			_, err = transfer.schema.Write(data)
		} else if transfer.writer != nil {
			_, err = transfer.writer.Write(data)
		} else if !transfer.knownContent || transfer.objectKind != "column" {
			return fmt.Errorf("chunk outside object")
		}
		return err
	case "object_end":
		if packet.ObjectKind != transfer.objectKind || packet.Object != transfer.objectName {
			return fmt.Errorf("object header changed")
		}
		if transfer.objectKind == "" {
			return fmt.Errorf("object end without object")
		}
		if transfer.columnAdmission != nil {
			if !transfer.columnAdmission.done {
				return fmt.Errorf("incomplete replicated column header")
			}
			transfer.columnAdmission = nil
		}
		if transfer.writer != nil {
			finishColumnWrite(transfer.writer, true)
			transfer.writer = nil
		}
		transfer.objectKind = ""
	default:
		return fmt.Errorf("invalid transfer packet")
	}
	return nil
}

func validBlobHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for _, c := range hash {
		if c < '0' || c > '9' {
			if c < 'a' || c > 'f' {
				return false
			}
		}
	}
	return true
}

func (r *replicationManager) finishImport(source string, transfer *replicaImport) error {
	if transfer.objectKind != "" {
		return fmt.Errorf("incomplete resource transfer")
	}
	if transfer.catalogInput != nil {
		header := transfer.header
		descriptor := transfer.catalogInput.descriptor()
		header.CatalogInput = &descriptor
		if err := r.rejectCatalogDescriptorConflict(header); err != nil {
			return err
		}
	}
	resource := transfer.header.Resource
	if resource.Shard == "" {
		var routes []shardForward
		if transfer.routes.Len() != 0 {
			if err := json.Unmarshal(transfer.routes.Bytes(), &routes); err != nil {
				return err
			}
		}
		for _, route := range routes {
			if route.From.Database != resource.Database || route.To.Database != resource.Database {
				return fmt.Errorf("foreign schema forwarding")
			}
			r.forwardResource(route.From, route.To)
		}
		_, solicited := r.steps.Load(transfer.header.ID)
		backup := r.master && r.cluster == nil && source != r.id && !solicited
		return r.installSchema(source, resource.Database, transfer.engine, transfer.schema.Bytes(), backup)
	}
	actual := resource
	actual.Shard = transfer.header.Content
	if source != r.id && r.canonicalResource(actual).Shard != actual.Shard {
		// A newer successor was already published while these bytes were in
		// flight. ACK the captured transfer without reverting current data.
		transfer.superseded = true
		return nil
	}
	db := databases.Get(resource.Database)
	if db == nil {
		return fmt.Errorf("schema must arrive before shard")
	}
	// Network transfers initialized this catalog before import registration;
	// local backup restoration also enters here without startImport.
	var table *table
	if relation, catalog := catalogResourceRelation(resource); catalog {
		systemSchema()
		table = systemSchemaTables[relation]
	} else {
		db.ensureLoaded()
		table = db.tables.Get(resource.Table)
	}
	if table == nil {
		return fmt.Errorf("unknown shard table")
	}
	shard := new(storageShard)
	encoded, _ := json.Marshal(transfer.header.Content)
	if err := json.Unmarshal(encoded, shard); err != nil {
		return err
	}
	shard.t = table
	var nativeRows [][]scm.Scmer
	if isCatalogResource(resource) {
		if transfer.catalogInput == nil {
			shard.catalogOwner, shard.catalogHome = db.Name, catalogBackendDatabase()
			shard.catalogPrivate.Store(true)
		} else {
			shard.catalogOwner = db.Name
			shard.catalogPrivate.Store(true)
			if err := transfer.catalogInput.bindPrivateDecoder(transfer, shard); err != nil {
				return err
			}
		}
		relation, _ := catalogResourceRelation(resource)
		if transfer.untrusted || relation == catalogTables {
			_, nativeRows = catalogShardRecords(nil, shard, catalogRelationColumns(relation), nil)
		}
		if transfer.untrusted {
			if err := validateReplicaCatalogRows(db.Name, relation, nativeRows); err != nil {
				return err
			}
		}
		// Client bytes are admitted before their UUID edges can redirect a
		// previously accepted catalog root to this new physical generation.
		shard.home().persistence.SyncNamespace()
		for _, route := range transfer.header.Forwards {
			r.forwardResource(route.From, route.To)
		}
	} else {
		// A completed data placement can become durable through the system
		// configuration WAL, independently of this backend's schema directory.
		// Persist the staged column names before publishing that placement.
		transfer.engine.SyncNamespace()
	}
	c := r.resourceCell(resource)
	publication := c.ownstate.Snapshot()
	readable := publication.Phase().Readable() || publication.Phase().Requested() && publication.Retained().Readable() || publication.Phase() == mosi.IS && publication.Backend().Readable()
	if current := c.current.Load(); current != nil && current.uuid == shard.uuid && current.t == table && readable {
		return nil
	}
	if table.PersistencyMode == Memory || table.PersistencyMode == Cache {
		// Ordinary volatile loaders deliberately start empty. A received
		// content instead instantiates its staged column streams privately,
		// before publication, without changing backend or table-mode semantics.
		for _, column := range table.columnDeclarations() {
			if !column.Computor.IsNil() {
				shard.columns[column.Name] = nil
				continue
			}
			reader := transfer.engine.ReadColumn(shard.uuid.String(), column.Name)
			var magic uint8
			if err := binary.Read(reader, binary.LittleEndian, &magic); err != nil {
				reader.Close()
				return err
			}
			typ, valid := storages[magic]
			if !valid {
				reader.Close()
				return fmt.Errorf("invalid column storage type")
			}
			storage := reflect.New(typ).Interface().(ColumnStorage)
			count, valid := deserializeReferenceStorage(storage, reader)
			reader.Close()
			if !valid {
				return fmt.Errorf("invalid column stream")
			}
			if count > shard.main_count {
				shard.main_count = count
			}
			shard.columns[column.Name] = shard.attachColumnRuntime(column.Name, storage)
		}
		shard.plannerMainRows.Store(shard.main_count)
		shard.setState(WRITE)
	}
	shard.coherence.Store(c)
	previous := c.current.Load()
	if err := r.replaceShard(resource, previous, shard); err != nil {
		return err
	}
	c.current.Store(shard)
	if relation, native := catalogResourceRelation(resource); native && relation == catalogTables && transfer.untrusted && r.master && r.cluster == nil {
		var declarations catalogRows
		declarations[catalogTables] = nativeRows
		for name, raw := range catalogRecordsFromRows(db.Name, &declarations).Tables {
			var topology struct {
				Shards, PShards []*storageShard
				Forwards        map[string]string `json:"shard_forwards"`
			}
			if err := json.Unmarshal(raw, &topology); err != nil {
				return err
			}
			for from := range topology.Forwards {
				// Announce previously unknown history without redirecting an
				// existing data authority. The data transfer validates its own
				// ownership before any forwarding edge can be installed.
				r.declareShardResource(mosiResource{Database: db.Name, Table: name, Shard: from}, source, false)
			}
			for _, data := range append(topology.Shards, topology.PShards...) {
				if data != nil {
					r.declareShardResource(mosiResource{Database: db.Name, Table: name, Shard: data.uuid.String()}, source, false)
				}
			}
		}
	}
	return nil
}

func schemaImportMaintenance(db *database) (release func(), err error) {
	defer func() {
		if failure := recover(); failure != nil {
			err = fmt.Errorf("native schema installation admission: %v", failure)
		}
	}()
	return db.admitNativeMaintenance(db.admitLocalCatalog(true)), nil
}

// A parked schema reader can receive a post-rebuild description before
// acquiring the corresponding data. Only an invalidated predecessor can
// defer this check to the normal data flight. A hint in shard_forwards
// explains a positional UUID change but never publishes a route or payload.
func (r *replicationManager) parkedRebuildLayout(current, next *table) bool {
	before, after := current.schemaTopology.Load(), next.schemaTopology.Load()
	if before == nil || after == nil || before.mode != after.mode || len(before.shards) != len(after.shards) ||
		!bytes.Equal(r.replicaDeclaration(current, false), r.replicaDeclaration(next, false)) {
		return false
	}
	seen := make(map[string]int)
	changed := false
	for i, old := range before.shards {
		successor := after.shards[i]
		if old == nil || successor == nil {
			if old != successor {
				return false
			}
			continue
		}
		if old.uuid == uuid.Nil || successor.uuid == uuid.Nil {
			return false
		}
		from := r.canonicalResource(r.shardResource(old))
		to := r.canonicalResource(r.shardResource(successor))
		for _, resource := range []mosiResource{from, to} {
			if resource.Database != current.schema.Name || resource.Table != current.Name || !resource.valid() {
				return false
			}
			if slot, exists := seen[resource.Shard]; exists && slot != i {
				return false
			}
			seen[resource.Shard] = i
		}
		if from == to {
			continue
		}
		if to.Shard != successor.uuid.String() || after.forwards[from.Shard] != to.Shard {
			return false
		}
		if _, continues := after.forwards[to.Shard]; continues {
			return false
		}
		prior := r.lookupCell(from)
		if prior == nil || prior.ownstate.Phase() != mosi.IO {
			return false
		}
		if target := r.lookupCell(to); target != nil && target.ownstate.Phase() != mosi.IO {
			return false
		}
		changed = true
	}
	return changed
}

// A rootless cluster transfer may renew a parked reader's physical rights
// only if the private loader (including recovery) produced exactly the live
// declarations. The transfer digest alone does not bind shard identities,
// allocator epochs or the objects that would survive installation.
// Caller holds catalog publication, definition read and schema ownership.
func (r *replicationManager) retainsClusterDefinitions(db, incoming *database) bool {
	if db.Name != incoming.Name || db.incarnationID() == "" || db.incarnationID() != incoming.incarnationID() ||
		db.catalogVersion != incoming.catalogVersion {
		return false
	}
	for _, current := range db.tables.GetAll() {
		if !current.isEphemeralQueryTable() && (db.tables.Get(current.Name) != current || incoming.tables.Get(current.Name) == nil) {
			return false
		}
	}
	for _, next := range incoming.tables.GetAll() {
		current := db.tables.Get(next.Name)
		if current == nil || current.isEphemeralQueryTable() || incoming.tables.Get(next.Name) != next ||
			current.RuntimeIdentity == "" || current.RuntimeIdentity != next.RuntimeIdentity ||
			current.CatalogVersion.Load() != next.CatalogVersion.Load() {
			return false
		}
		left, right := current.localTableAllocator(), next.localTableAllocator()
		if left.Version != right.Version || left.Epoch != right.Epoch ||
			(!r.sameReplicaDeclaration(current, next) && !r.parkedRebuildLayout(current, next)) {
			return false
		}
	}
	sources := db.procedures.GetAll()
	if len(sources) != len(incoming.procedures.GetAll()) {
		return false
	}
	for _, current := range sources {
		next := incoming.procedures.Get(current.Name)
		if next == nil || !bytes.Equal(marshalCatalogValue(current), marshalCatalogValue(next)) {
			return false
		}
	}
	return true
}

func (r *replicationManager) installSchema(source, name string, engine PersistenceEngine, data []byte, backup bool) error {
	native := readCatalogRoot(data) != nil
	if !native {
		data = stripCatalogRoot(data)
	}

	// Cluster peers and the upstream master are trusted code authorities. A
	// replication slave is not: validate before decoding any runtime values or
	// publishing schema bytes, including after a solicited ownership recall.
	if !native && r.master && r.cluster == nil && source != r.id {
		var err error
		data, err = validateReplicaSchema(data)
		if err != nil {
			return err
		}
	}
	var identity struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return err
	}
	if identity.Name != name {
		return fmt.Errorf("schema identity mismatch")
	}
	var catalogIDs []uuid.UUID
	if r.cluster != nil && !native {
		var err error
		data, catalogIDs, err = clusterCatalogDirectory(data)
		if err != nil {
			return err
		}
	}
	probe := newDatabase()
	if err := json.Unmarshal(data, probe); err != nil {
		return err
	}
	if err := validateIncomingCatalogAuthority(nil, probe); err != nil {
		return err
	}
	// Construct metadata privately through the existing loader; no data shards
	// are read at this boundary. Existing unchanged tables stay in their live
	// database, preserving ongoing DML and runtime content ownership.
	db := databases.Get(name)
	definitionChanged := true
	sharedClusterRead := false
	var declarationCut *catalogSnapshot
	var declarationRevision, declarationIncarnation string
	schemaOwned := false
	defer func() {
		if schemaOwned {
			db.schemalock.Unlock()
		}
	}()
	var initial *database
	if native && db == nil {
		// Fixed catalog partitions need their logical tenant while the schema
		// flight is still pending. No runtime table directory is published yet.
		initial = newDatabase()
		initial.Name, initial.persistence, initial.srState = name, clusterSchemaView{engine, data}, COLD
		databases.Set(name, initial)
		defer func() {
			if initial != nil {
				databases.Remove(name)
			}
		}()
	}
	if len(catalogIDs) != 0 && db == nil {
		return fmt.Errorf("cluster schema lost its mounted database")
	}
	if db != nil {
		if len(catalogIDs) != 0 {
			db.loadOnce.Do(func() {
				// Loading a rootless document normally creates private RAM
				// partitions. Publishing those as new local modifiers would
				// split one tenant into a different MOSI domain on every peer.
				db.initializeSchemaSnapshot(data, backup, catalogNamespacePrivate)
				for i, id := range catalogIDs {
					shard := loadDiskShard(db, catalogBackendDatabase(), catalogRelationID(i), id, catalogFormatVersion, false)
					r.declareShard(shard, source, false)
					db.catalog.live[i] = shard
					// The rendered document is not a fingerprint of native rows.
					db.catalog.liveFP[i] = [32]byte{}
				}
				publishCatalogShards(db.Name, &db.catalog.live)
				db.publishInitializedCatalog(nil, db.tables.GetAll())()
			})
		} else if native || r.cluster != nil {
			db.loadOnce.Do(func() { db.initializeSchemaSnapshot(data, backup, catalogNamespaceCurrent) })
		} else {
			db.ensureLoaded()
		}
		if err := validateIncomingCatalogAuthority(db, probe); err != nil {
			return err
		}
		// GetWrite holds this SAME owner until its original decision completes.
		// Cold load above may itself need GetWrite; never acquire it before load.
		if !db.catalogPublicationMu.TryLock() {
			return fmt.Errorf("schema installation conflicts with native catalog publication; retry installation")
		}
		defer db.catalogPublicationMu.Unlock()
		if databases.Get(name) != db {
			return fmt.Errorf("schema installation database was replaced")
		}
		if db.schemaRecoveryRequired.Load() {
			return fmt.Errorf("schema installation requires recovery of its original publication")
		}
		// A completed uncertain original may have released its capabilities but
		// still retain an immutable preimage. Never erase it from a same-revision
		// import; creator-only CREATE is excluded by publication ownership above.
		for _, current := range db.tables.GetAll() {
			if current.schemaDescription.Load() != nil || publicSchemaDescriptionTable(current) && current.creator.Load() != nil {
				return fmt.Errorf("schema installation conflicts with an original declaration publication")
			}
		}
		// Definition admission precedes persistence/schema ownership. An
		// unchanged native revision only moves physical ownership; it does not
		// replace a transaction's logical declaration.
		definitionChanged = !native
		if native {
			current := db.catalog.revision.Load()
			definitionChanged = current == nil || *current != readCatalogRoot(data).Revision
			if !definitionChanged && current != nil && *current != "" && db.catalog.rootReady.Load() {
				// These are the installed loader/export owner's canonical facts,
				// under the existing publication cut, never a pending writer view.
				declarationCut = db.legacyCatalog.Load()
				declarationRevision, declarationIncarnation = *current, db.incarnationID()
			}
		}
		if definitionChanged {
			if db.definitionMu.TryLock() {
				defer db.definitionMu.Unlock()
				releaseMaintenance, err := schemaImportMaintenance(db)
				if err != nil {
					return err
				}
				defer releaseMaintenance()
			} else if !native && r.cluster != nil && !backup && db.definitionMu.TryRLock() {
				// Cluster peers send live schema documents without a local
				// catalog root. A shared lease permits verification only.
				defer db.definitionMu.RUnlock()
				sharedClusterRead = true
			} else {
				return fmt.Errorf("schema change conflicts with a retained transaction definition; retry transaction (definition lease)")
			}
		}
		db.persistenceLifecycle.Lock()
		defer db.persistenceLifecycle.Unlock()
		if databases.Get(name) != db || db.persistence == nil || engine == nil || db.persistence.StorageIdentity() != engine.StorageIdentity() {
			return fmt.Errorf("schema installation database or backend was replaced")
		}
		db.schemalock.Lock()
		schemaOwned = true
		// A queued local checkpoint must finish before the incoming schema is
		// installed. Schema ownership prevents another old snapshot registering.
		db.saveMu.Lock()
		for db.saveInFlight {
			db.getSaveCond().Wait()
		}
		db.saveMu.Unlock()
		// Native callbacks/definitions cannot be replaced while borrowed.
		for _, table := range db.tables.GetAll() {
			if table.triggerDeclarationsInUse() {
				return fmt.Errorf("native trigger declarations are in use; retry after the transaction finishes")
			}
		}
	}
	if sharedClusterRead {
		local, err := db.marshalSchema(true)
		if err != nil {
			return err
		}
		before, err := r.schemaDigest(local)
		if err != nil {
			return err
		}
		after, err := r.schemaDigest(data)
		if err != nil || before != after {
			return fmt.Errorf("schema change conflicts with a retained transaction definition; retry transaction (declaration digest)")
		}
	}
	if db != nil && r.cluster == nil && !native {
		var err error
		data, err = r.replicaSchemaForLocalData(db, data)
		if err != nil {
			return err
		}
	}
	replacement := newDatabase()
	replacement.Name, replacement.persistence, replacement.srState = name, engine, COLD
	replacement.persistence = clusterSchemaView{engine, data}
	var admittedDocument []byte
	var admittedRoot *catalogRoot
	var admittedRows catalogRows
	if native && backup {
		replacement.loadOnce.Do(func() { admittedDocument = replacement.initializeSchemaSnapshot(data, true, catalogNamespacePrivate) })
	} else {
		replacement.loadOnce.Do(func() { replacement.initializeSchemaSnapshot(nil, false, catalogNamespacePrivate) })
	}
	replacement.persistence = engine
	if err := validateIncomingCatalogAuthority(db, replacement); err != nil {
		return err
	}
	if native && r.cluster == nil {
		if backup {
			admittedRows = catalogRowsFromDocument(admittedDocument)
		} else {
			admittedRows = replacement.catalogRowsLocked(nil)
			admittedDocument = catalogDocumentFromRows(name, &admittedRows)
		}
		admittedRoot = readCatalogRoot(data)
		// A transfer may resolve a checkpoint UUID to its admitted successor.
		// Persist those completed immutable files, without compacting the remote
		// owner's partitions or turning a safety copy into a local modifier.
		for i, relation := range catalogRelations {
			previous := admittedRoot.Shards[relation.name]
			current := replacement.catalog.committed[i].uuid.String()
			admittedRoot.Shards[relation.name] = current
			if previous != current {
				if admittedRoot.Forwards == nil {
					admittedRoot.Forwards = make(map[string]string)
				}
				for from, to := range admittedRoot.Forwards {
					if to == previous {
						admittedRoot.Forwards[from] = current
					}
				}
				admittedRoot.Forwards[previous] = current
			}
		}
	}
	if native && r.master && r.cluster == nil && source != r.id {
		if _, err := validateReplicaSchema(admittedDocument); err != nil {
			return err
		}
	}
	if r.cluster == nil && !native {
		engine.WriteSchema(data)
	}
	// Private initializeSchemaSnapshot ALWAYS loads the actual native rows:
	// loadCatalogDocument/recovery computes this canonical revision from them.
	// The advertised root string alone is not an unchanged-cut proof; neither
	// is an equal name or an absent/changed incarnation.
	retainDeclarationData := false
	if native && db != nil && !definitionChanged && declarationCut != nil && declarationRevision != "" && declarationIncarnation != "" {
		acceptedRevision := replacement.catalog.revision.Load()
		currentRevision := db.catalog.revision.Load()
		retainDeclarationData = acceptedRevision != nil && *acceptedRevision == declarationRevision &&
			currentRevision != nil && *currentRevision == declarationRevision &&
			replacement.incarnationID() == declarationIncarnation && db.incarnationID() == declarationIncarnation &&
			db.legacyCatalog.Load() == declarationCut && declarationCut.version == db.catalogVersion
	}
	var adopted []*table
	if db == nil {
		databases.Set(name, replacement)
		initial = nil
		db = replacement
		adopted = db.tables.GetAll()
	} else {
		defer replacement.closeTransactionLog()
		if sharedClusterRead {
			if !r.retainsClusterDefinitions(db, replacement) {
				return fmt.Errorf("schema change conflicts with a retained transaction definition; retry transaction (loaded definitions)")
			}
			// A schema grant cannot redirect a data cell. Retain every original
			// table, route and payload. The subsequent read of the old UUID uses
			// the normal owner, epoch and flight validation in installReferenceSchema.
			for _, next := range replacement.tables.GetAll() {
				db.tables.Get(next.Name).mergeImportedAllocator(next.localTableAllocator(), atomic.LoadUint64(&next.Auto_increment))
			}
			return nil
		}
		if native {
			db.catalogMu.Lock()
			db.catalog.live = replacement.catalog.live
			db.catalog.liveFP = replacement.catalog.liveFP
			db.catalog.committed = replacement.catalog.committed
			db.catalog.committedFP = replacement.catalog.committedFP
			db.catalog.forwards = replacement.catalog.forwards
			db.catalog.revision.Store(replacement.catalog.revision.Load())
			db.catalog.liveVersion.Add(1)
			publishCatalogShards(db.Name, &db.catalog.live)
			db.catalogMu.Unlock()
		} else if r.cluster == nil {
			rows := replacement.catalogRowsLocked(nil)
			db.editCatalogLocked(nil, &rows, catalogAllRelations, nil, catalogReplace)
			publishCatalogShards(db.Name, &db.catalog.live)
		}
		for _, table := range db.tables.GetAll() {
			if (native || r.cluster != nil) && table.isEphemeralQueryTable() {
				continue
			}
			if replacement.tables.Get(table.Name) == nil {
				r.retireTablePayload(table)
				table.releaseStatementTriggerMemory(db)
				db.tables.Remove(table.Name)
			}
		}
		for _, table := range replacement.tables.GetAll() {
			r.restoreTableRoutes(table)
			previous := db.tables.Get(table.Name)
			if previous != nil && previous.RuntimeIdentity == table.RuntimeIdentity && native && r.cluster == nil {
				declarations := scm.NewNil()
				if retainDeclarationData && previous.RuntimeIdentity != "" &&
					!previous.RuntimeOnly && !previous.Ephemeral && !previous.ScopedSchema && previous.callerRelationScope() == nil &&
					previous.creator.Load() == nil && previous.schemaDescription.Load() == nil && previous.committedAt(declarationCut.version) &&
					db.legacyCatalog.Load() == declarationCut {
					// Select the accepted/public side of any native publication
					// lineage, never the current writer's working snapshot.
					if public := previous.catalogVisibleMetadata(); public != nil && public.metadata != nil &&
						public.metadata.catalogVersion <= declarationCut.version && db.legacyCatalog.Load() == declarationCut {
						declarations = public.metadata.declarations
					}
				}
				db.materializeCatalogTableLocked(previous, &admittedRows, declarations)
				previous.mergeImportedAllocator(table.localTableAllocator(), atomic.LoadUint64(&table.Auto_increment))
				resolve := func(shards []*storageShard) []*storageShard {
					result := append([]*storageShard(nil), shards...)
					for i, incoming := range result {
						if incoming == nil {
							continue
						}
						// shardCell can publish an empty cell's first payload. Bind
						// its immutable runtime table before that publication.
						incoming.t = previous
						cell := r.shardCell(incoming)
						if current := cell.publishedShard(); current != nil && current.t == previous {
							result[i] = current
						} else {
							incoming.coherence.Store(cell)
						}
					}
					return result
				}
				previous.mu.Lock()
				previous.ShardMode, previous.PDimensions = table.ShardMode, table.PDimensions
				previous.Shards, previous.PShards = resolve(table.Shards), resolve(table.PShards)
				previous.publishTopologyLocked()
				previous.mu.Unlock()
				continue
			}
			if previous != nil && r.cluster != nil {
				merged, err := r.mergeClusterInsertTopology(previous, table)
				if err != nil {
					return err
				}
				if merged {
					continue
				}
			}
			if previous != nil && r.sameReplicaDeclaration(previous, table) {
				previous.mergeImportedAllocator(table.localTableAllocator(), atomic.LoadUint64(&table.Auto_increment))
				previous.CatalogVersion.Store(table.CatalogVersion.Load())
				if r.cluster != nil {
					for _, incoming := range table.ActiveShards() {
						if incoming == nil {
							continue
						}
						var old *storageShard
						for _, candidate := range previous.ActiveShards() {
							if candidate != nil && r.resourceKey(r.shardResource(candidate)) == r.resourceKey(r.shardResource(incoming)) {
								old = candidate
								break
							}
						}
						if old == nil {
							continue
						}
						resource := r.shardResource(old)
						cell := r.shardCell(old)
						if old != nil && old.uuid != incoming.uuid {
							if r.canonicalResource(r.shardResource(incoming)).Shard != incoming.uuid.String() {
								// A schema reference captured before the rebuild may
								// still name its predecessor. It cannot replace the
								// successor already installed through data coherence.
								continue
							}
							if cell.ownstate.Phase() == mosi.M {
								return fmt.Errorf("shared schema conflicts with a local modifier")
							}
							incoming.t = previous
							incoming.coherence.Store(cell)
							if err := r.replaceShard(resource, old, incoming); err != nil {
								return err
							}
							cell.current.Store(incoming)
						}
					}
				}
				continue
			}

			// TODO: a changed declaration (including CREATE/DROP TRIGGER)
			// must retain the currently owned shard payload and its live deltas
			// when publishing the new metadata. Replacing that payload from a
			// schema checkpoint can expose stale rows to subsequent mutations.
			table.schema = db
			table.moveStatementTriggerMemoryOwner(db)
			if previous != nil {
				previous.releaseStatementTriggerMemory(db)
			}
			for _, shard := range table.ActiveShards() {
				if shard == nil {
					continue
				}
				cell := r.shardCell(shard)
				if old := cell.current.Load(); old != shard {
					cell.retainShard(old)
					cell.current.Store(shard)
				}
			}
			db.tables.Set(table.Name, table)
			adopted = append(adopted, table)
			if table.Name == ".blobs" {
				db.blobRefState().table.Store(table)
			}
		}
		for _, definition := range db.procedures.GetAll() {
			if replacement.procedures.Get(definition.Name) == nil {
				db.procedures.Remove(definition.Name)
				definition.releaseSourceMemory(db)
			}
		}
		for _, definition := range replacement.procedures.GetAll() {
			definition.moveSourceMemoryOwner(db)
			if previous := db.procedures.Set(definition.Name, definition); previous != nil && previous != definition {
				previous.releaseSourceMemory(db)
			}
		}
		if db.incarnationID() != replacement.incarnationID() {
			db.catalogProofVersion.Store(0)
		}
		db.catalogVersion = replacement.catalogVersion
		db.incarnation.Store(replacement.incarnation.Load())
		db.publishTableNamesLocked(db.catalogView().pendingNames)
	}
	// A live schema grant describes declarations. The independent catalog
	// cells retain their payload, permission and publication owner. Replaying
	// the rendered declarations as catalog writes would request M during a
	// shared schema read and can overwrite an already installed successor.
	var registerAdoptedCaches func()
	if len(catalogIDs) != 0 {
		registerAdoptedCaches = db.adoptedCacheRegistration(adopted)
	} else {
		registerAdoptedCaches = db.publishInitializedCatalog(readCatalogRoot(data), adopted)
	}
	r.schemaShards(db, source, false)
	if native && r.cluster == nil {
		if !schemaOwned {
			db.schemalock.Lock()
			schemaOwned = true
		}
		db.catalogMu.Lock()
		db.catalog.forwards = admittedRoot.Forwards
		db.catalogMu.Unlock()
		schemaOwned = false
		db.commitSchemaSnapshot(attachCatalogRoot(admittedDocument, admittedRoot), true, db.schemalock.Unlock)
	}
	if schemaOwned {
		schemaOwned = false
		db.schemalock.Unlock()
	}
	registerAdoptedCaches()
	return nil
}

// Runtime feedback and physical rebuild UUIDs are independent of declaration
// identity. Receiving a metadata checkpoint must not replace an unchanged live
// table and detach its transaction, cache or content owners.
func (r *replicationManager) sameReplicaDeclaration(previous, incoming *table) bool {
	return bytes.Equal(r.replicaDeclaration(previous, true), r.replicaDeclaration(incoming, true))
}

// retireTablePayload releases catalog ownership while native cursors and
// in-flight cluster handles keep their exact immutable generations alive.
func (r *replicationManager) retireTablePayload(table *table) {
	for _, shard := range table.ActiveShards() {
		if shard == nil {
			continue
		}
		cell := r.shardCell(shard)
		cell.retainShard(shard)
		cell.current.CompareAndSwap(shard, nil)
	}
}

func (r *replicationManager) replicaDeclaration(table *table, includeTopology bool) []byte {
	encoded, _ := json.Marshal(table)
	var fields map[string]json.RawMessage
	if json.Unmarshal(encoded, &fields) != nil {
		return encoded
	}
	for _, key := range []string{"Auto_increment", "allocator", "planner_row_estimate", "key_frequencies", "filter_feedback", "shard_forwards", "catalog_version"} {
		delete(fields, key)
	}
	for _, key := range []string{"Shards", "PShards"} {
		if !includeTopology {
			delete(fields, key)
			continue
		}
		var shards []*storageShard
		if json.Unmarshal(fields[key], &shards) == nil {
			identities := make([]string, len(shards))
			for i, shard := range shards {
				if shard != nil {
					identities[i] = r.canonicalResource(mosiResource{Database: table.schema.Name, Table: table.Name, Shard: shard.uuid.String()}).Shard
				}
			}
			fields[key], _ = json.Marshal(identities)
		}
	}
	var columns []map[string]json.RawMessage
	if json.Unmarshal(fields["Columns"], &columns) == nil {
		for _, column := range columns {
			delete(column, "PartitioningScore")
			// ADD recovery extents belong to physical UUIDs. Rebuild materializes
			// their values without changing the column's SQL declaration/default.
			delete(column, "initial_value")
			delete(column, "initial_values")
		}
		fields["Columns"], _ = json.Marshal(columns)
	}
	result, _ := json.Marshal(fields)
	return result
}

// replicaRecoveryPending represents control-plane admission, not a failed data operation.
// No packet was posted on the not-yet-recovered replacement connection.
type replicaRecoveryPending struct {
	peer   *mosiPeer
	detail string
}

func (p *replicaRecoveryPending) Error() string { return p.detail }

func (r *replicationManager) step(ctx context.Context, peerID string, packet mosiPacket) error {
	peer := r.peer(peerID)
	// Directory recovery may replace a connection after coordination captured
	// its epoch. Never send that operation on an unrecovered replacement.
	if peer == nil {
		return fmt.Errorf("%s: %s step to missing peer %s for %s", mosi.NetworkError, packet.Kind, peerID, packet.Resource.key())
	}
	if !peer.recovered() {
		return &replicaRecoveryPending{peer: peer,
			detail: fmt.Sprintf("%s: %s step awaiting recovery of %s for %s", mosi.NetworkError, packet.Kind, peerID, packet.Resource.key())}
	}
	step := &replicaStep{peer: peerID, resource: packet.Resource, epoch: packet.Epoch, content: packet.Content, done: make(chan struct{})}
	r.steps.Store(packet.ID, step)
	defer r.steps.Delete(packet.ID)
	if err := peer.post(packet); err != nil {
		return fmt.Errorf("%s step to %s for %s: %w", packet.Kind, peerID, packet.Resource.key(), err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-peer.done:
		return fmt.Errorf("%s: connection closed during %s step to %s for %s", mosi.NetworkError, packet.Kind, peerID, packet.Resource.key())
	case <-step.done:
		return step.err
	}
}

func (r *replicationManager) transmitResource(ctx context.Context, peerID string, header mosiPacket) error {
	if r.cluster != nil {
		cell := r.resourceCell(header.Resource)
		capture := cell.liveTransfer.Load()
		if capture != nil {
			defer func() { cell.liveTransfer.CompareAndSwap(capture, nil); capture.release() }()
			peer := r.peer(peerID)
			if peer == nil {
				return fmt.Errorf(mosi.NetworkError)
			}
			ref, err := capture.export(peer)
			if err != nil {
				return err
			}
			header.Capture = &ref
		}
		if header.Resource == globalResource {
			data := r.resourceCell(globalResource).global.Load()
			if data == nil {
				return fmt.Errorf("missing global payload")
			}
			encoded, err := json.Marshal(data)
			if err != nil {
				return err
			}
			header.Object = string(encoded)
		} else if header.Resource.Shard == "" {
			if err := r.cluster.transferSchemaLocations(ctx, peerID, header); err != nil {
				return err
			}
			return r.transmitSchemaContent(ctx, peerID, header)
		} else if !isCatalogResource(header.Resource) && (header.Resource.Shard != header.Content || header.State == "M") {
			// Preparation may have published a new physical UUID. Make its
			// current owner routable before the reference wakes the requester;
			// the final post-handover update alone leaves an observable gap.
			// Catalog payloads, including rebuilt UUID successors, supply the
			// enclosing schema handover itself. Their native reference carries
			// the UUID edges; waiting for parent registration before admitting
			// that reference would wait on our own schema ACK. Post-handover
			// registration publishes their new location through the same path.
			r.mu.Lock()
			entry := r.directory.Records[r.resourceKey(header.Resource)]
			r.mu.Unlock()
			if err := r.cluster.registerLocations(ctx, r.cluster.locationUpdates(entry)); err != nil {
				return err
			}
		}
		header.Kind = "reference"
		if header.Resource.Shard != "" {
			header.Forwards = r.shardRoutes(header.Resource)
		}
		return r.step(ctx, peerID, header)
	}
	return r.transmitSchemaContent(ctx, peerID, header)
}

func (r *replicationManager) transmitSchemaContent(ctx context.Context, peerID string, header mosiPacket) error {
	peer := r.peer(peerID)
	if peer == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	release, err := replicaPersistenceRead(header.Resource)
	if err != nil {
		return err
	}
	transfer, err := r.captureResource(header.Resource, header.Content)
	release()
	if err != nil {
		return err
	}
	// Bind the ACK to the captured content even when the caller asked for
	// the current resource without already knowing its physical UUID/hash.
	header.Content = transfer.content
	step := &replicaStep{peer: peerID, resource: header.Resource, epoch: header.Epoch, content: header.Content, done: make(chan struct{})}
	r.steps.Store(header.ID, step)
	defer r.steps.Delete(header.ID)
	if err := r.sendResource(peer, header, transfer); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-peer.done:
		return fmt.Errorf(mosi.NetworkError)
	case <-step.done:
		return step.err
	}
}

// A completed backup can advance readers of the same immutable data. The
// resource directory serializes this point publication with ownership changes;
// receivers install the shard and topology before acknowledging it.
func (r *replicationManager) distributeRebuild(resource mosiResource) {
	cell := r.resourceCell(resource)
	releaseCoordination := cell.coordinate(context.Background())
	defer releaseCoordination()
	r.mu.Lock()
	record := r.directory.Records[r.resourceKey(resource)]
	readers := make([]string, 0, len(record.Readers))
	for id := range record.Readers {
		if id != r.id && id != record.Owner {
			readers = append(readers, id)
		}
	}
	r.mu.Unlock()
	for _, id := range readers {
		peer := r.peer(id)
		if peer == nil {
			continue
		}
		ctx, cancel := mosiPacketContext(peer)
		_ = r.transmitResource(ctx, id, mosiPacket{ID: uuid.NewString(), Resource: resource, Epoch: record.Epoch, Content: record.Content})
		cancel()
	}
}

// Called only after the connection reader and its handlers have stopped.
func (r *replicationManager) abortImports(source string) {
	r.imports.Range(func(key, value any) bool {
		if strings.HasPrefix(key.(string), source+"/") {
			value.(*replicaImport).abort()
			r.imports.Delete(key)
		}
		return true
	})
}

// Completed data placement names safety copies independently of RAM ownership.
// Both masters and slaves can checkpoint data before their independent catalog
// partition: GC must retain those generations on either side of replication.
func replicationBackupRecords(db *database, storageIdentity string) ([]replicaRecord, error) {
	r := replication.Load()
	if r == nil {
		return nil, nil
	}
	// The actual physical backend identity is bound once by the caller under
	// its lifecycle capability, before entering importPublication. This root
	// snapshot and its deletion proof remain inside that publication cut.
	r.mu.Lock()
	backups := make([]replicaBackup, 0, len(r.backups))
	for _, backup := range r.backups {
		backups = append(backups, backup)
	}
	r.mu.Unlock()
	var records []replicaRecord
	for _, backup := range backups {
		if backup.Native != nil {
			if err := backup.Native.validate(mosiPacket{Resource: backup.Resource, Content: backup.Content}); err != nil {
				return nil, err
			}
			// Only the explicitly recorded physical namespace selects this GC
			// root. Codec, logical resource owner and copy origin select no home.
			if backup.Native.Home != db.Name {
				continue
			}
			if db.persistence == nil {
				return nil, fmt.Errorf("catalog backup lost its recorded cleanup placement")
			}
			if storageIdentity == "" || storageIdentity != backup.Native.Storage {
				return nil, fmt.Errorf("catalog backup requires its recorded cleanup backend")
			}
			records = append(records, replicaRecord{Resource: backup.Resource, Content: backup.Content})
			continue
		}
		// Permanent descriptor-absent backups keep their original dispatch.
		if isCatalogResource(backup.Resource) {
			if db.Name == "system" {
				records = append(records, replicaRecord{Resource: backup.Resource, Content: backup.Content})
			}
			continue
		}
		if backup.Resource.Database == db.Name {
			if table := db.tables.Get(backup.Resource.Table); table != nil && table.PersistencyMode != Memory && table.PersistencyMode != Cache {
				records = append(records, replicaRecord{Resource: backup.Resource, Content: backup.Content})
			}
		}
	}
	return records, nil
}

func (r *replicationManager) restoreBackup(record replicaRecord) error {
	if record.Resource.Shard == "" {
		return nil
	}
	db := databases.Get(record.Resource.Database)
	if db == nil {
		return fmt.Errorf("missing backup database")
	}
	var table *table
	if relation, catalog := catalogResourceRelation(record.Resource); catalog {
		systemSchema()
		table = systemSchemaTables[relation]
	} else {
		table = db.tables.Get(record.Resource.Table)
	}
	if table == nil {
		return nil
	} // resource was dropped through its schema
	if record.Content == "" {
		return fmt.Errorf("slave has no completed shard backup")
	}
	header := mosiPacket{Resource: record.Resource, Content: record.Content}
	r.mu.Lock()
	backup := r.backups[r.resourceKey(record.Resource)]
	r.mu.Unlock()
	var input *replicaCatalogInput
	var home *database
	if backup.Native != nil {
		if backup.Content != record.Content {
			return fmt.Errorf("catalog backup content changed")
		}
		var err error
		input, err = backup.Native.restore(header)
		if err != nil {
			return err
		}
		home = input.home
	} else {
		home = replicaPersistenceDatabase(record.Resource)
	}
	if home == nil || home.persistence == nil {
		return fmt.Errorf("missing backup backend")
	}
	transfer := &replicaImport{header: header, engine: home.persistence, home: home, catalogInput: input}
	return r.finishImport(r.id, transfer)
}

// A schema transfer publishes declarations and logical topology. Physical UUIDs
// still name this backend's own data: a peer's schema must not redirect a local
// modifier away from its current content and WAL before data arrives.
func (r *replicationManager) replicaSchemaForLocalData(db *database, data []byte) ([]byte, error) {
	local := make(map[string]string)
	for _, table := range db.tables.GetAll() {
		for _, shard := range table.ActiveShards() {
			if shard != nil {
				local[r.resourceKey(mosiResource{Database: db.Name, Table: table.Name, Shard: shard.uuid.String()})] = shard.uuid.String()
			}
		}
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	var tables map[string]json.RawMessage
	if err := json.Unmarshal(document["tables"], &tables); err != nil {
		return nil, err
	}
	for name, encoded := range tables {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return nil, err
		}
		for _, key := range []string{"Shards", "PShards"} {
			if len(fields[key]) == 0 {
				continue
			}
			var shards []json.RawMessage
			if err := json.Unmarshal(fields[key], &shards); err != nil {
				return nil, err
			}
			for index, raw := range shards {
				if bytes.Equal(raw, []byte("null")) {
					continue
				}
				var identity storageShard
				if err := json.Unmarshal(raw, &identity); err != nil {
					return nil, err
				}
				if content, exists := local[r.resourceKey(mosiResource{Database: db.Name, Table: name, Shard: identity.uuid.String()})]; exists {
					replacement, err := json.Marshal(content)
					if err != nil {
						return nil, err
					}
					shards[index] = replacement
				}
			}
			fields[key], _ = json.Marshal(shards)
		}
		tables[name], _ = json.Marshal(fields)
	}
	document["tables"], _ = json.Marshal(tables)
	return json.Marshal(document)
}

// Schema coherence covers declarations, partitioning and writer-lane shape.
// Rebuild UUID forwarding is data-resource topology, not a schema mutation.
// Digest only the captured schema bytes; never consult a mutable routing view.
func (r *replicationManager) schemaDigest(data []byte) (string, error) {
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		return "", err
	}
	// Catalog exports omit nil declaration cells; legacy writers spell them
	// as null. Normalize only record fields, preserving JSON values inside
	// defaults and executable code without changing their meaning.
	omitNullFields := func(fields map[string]json.RawMessage) {
		for key, value := range fields {
			if string(value) == "null" {
				delete(fields, key)
			}
		}
	}
	omitNullFields(document)
	if encoded := document["procedures"]; len(encoded) != 0 {
		var procedures []map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &procedures); err != nil {
			return "", err
		}
		for _, procedure := range procedures {
			omitNullFields(procedure)
		}
		document["procedures"], _ = json.Marshal(procedures)
	}
	// The catalog root is node-local storage topology, not declarations.
	delete(document, "catalog")
	var tables map[string]json.RawMessage
	if err := json.Unmarshal(document["tables"], &tables); err != nil {
		return "", err
	}
	for name, encoded := range tables {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			return "", err
		}
		omitNullFields(fields)
		for _, key := range []string{"Auto_increment", "allocator", "planner_row_estimate", "key_frequencies", "filter_feedback", "shard_forwards", "catalog_version"} {
			delete(fields, key)
		}
		for _, key := range []string{"Shards", "PShards"} {
			if len(fields[key]) == 0 {
				continue
			}
			var shards []*storageShard
			if err := json.Unmarshal(fields[key], &shards); err != nil {
				return "", err
			}
			ids := make([]bool, len(shards))
			for i, shard := range shards {
				if shard != nil {
					ids[i] = true
				}
			}
			fields[key], _ = json.Marshal(ids)
		}
		var columns []map[string]json.RawMessage
		if err := json.Unmarshal(fields["Columns"], &columns); err != nil {
			return "", err
		}
		for _, column := range columns {
			delete(column, "PartitioningScore")
			omitNullFields(column)
		}
		fields["Columns"], _ = json.Marshal(columns)
		omitNullFields(fields)
		tables[name], _ = json.Marshal(fields)
	}
	document["tables"], _ = json.Marshal(tables)
	normalized, err := json.Marshal(document)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(normalized)), nil
}

// Complete local ordinary data can retain writes committed by the restarting
// master after a modifier surrendered ownership. Never choose an old slave copy
// over this content/WAL merely because the master's RAM directory was lost.
func (r *replicationManager) completeLocalShard(resource mosiResource) (string, error) {
	db := databases.Get(resource.Database)
	if db == nil {
		return "", nil
	}
	if isCatalogResource(resource) {
		// Recovery already owns this partition's coordination boundary. Loading
		// the tenant's declarations here would scan and acquire the same catalog
		// again. Verify its immutable local files on the physical backend only.
		shard := r.findCatalogShard(resource)
		if shard == nil {
			return "", nil
		}
		home := shard.home()
		home.persistenceLifecycle.RLock()
		defer home.persistenceLifecycle.RUnlock()
		relation, _ := catalogResourceRelation(resource)
		for _, name := range catalogRelationColumns(relation) {
			reader := home.persistence.ReadColumn(shard.uuid.String(), name)
			var marker [1]byte
			n, err := reader.Read(marker[:])
			reader.Close()
			if err != nil && err != io.EOF {
				return "", err
			}
			if n == 0 {
				return "", nil
			}
		}
		return shard.uuid.String(), nil
	}
	// This verifies surrendered local bytes before recovery publishes their
	// rights. Decode column declarations privately, as for the hello inventory.
	db.loadOnce.Do(func() { db.initializeSchemaSnapshot(nil, true, catalogNamespaceCurrent) })
	db.persistenceLifecycle.RLock()
	defer db.persistenceLifecycle.RUnlock()
	if resource.Shard == "" {
		return r.schemaDigest(db.persistence.ReadSchema())
	}
	table := db.tables.Get(resource.Table)
	if table == nil || table.PersistencyMode == Memory || table.PersistencyMode == Cache {
		return "", nil
	}
	// The authenticated surrender names the completed physical generation.
	// A schema root can still name its rebuild predecessor; requiring the Go
	// projection to list this UUID would hide the recipient's newer files/WAL.
	content := resource.Shard
	for _, column := range table.columnDeclarations() {
		if !column.Computor.IsNil() {
			continue
		}
		reader := db.persistence.ReadColumn(content, column.Name)
		if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
			reader.Close()
			return "", nil
		}
		var marker [1]byte
		n, err := reader.Read(marker[:])
		reader.Close()
		if err != nil && err != io.EOF {
			return "", err
		}
		if n == 0 {
			return "", nil
		}
	}
	if resource.Table != ".blobs" {
		references, valid := readBlobManifest(db.persistence.ReadColumn(content, blobManifestColumn))
		if !valid {
			return "", nil
		}
		for hash := range references {
			reader := db.persistence.ReadBlob(hash)
			if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
				reader.Close()
				return "", nil
			}
			var marker [1]byte
			_, err := reader.Read(marker[:])
			reader.Close()
			if err != nil && err != io.EOF {
				return "", err
			}
		}
	}
	return content, nil
}

// A source may checkpoint successor UUIDs before swapping its active topology.
// Apply only the routing metadata from that completed native checkpoint; no
// backend contents or former MOSI permission are proof of current authority.
func (r *replicationManager) restoreSchemaRoutes(data []byte) error {
	var schema struct {
		Name   string
		Tables map[string]struct {
			Forwards map[string]string `json:"shard_forwards"`
		}
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		return err
	}
	for name, table := range schema.Tables {
		for from, to := range table.Forwards {
			r.forwardResource(mosiResource{Database: schema.Name, Table: name, Shard: from}, mosiResource{Database: schema.Name, Table: name, Shard: to})
		}
	}
	return nil
}
