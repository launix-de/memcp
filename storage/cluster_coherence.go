/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify it under
terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
This program is distributed WITHOUT ANY WARRANTY; without even the implied
warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See
<https://www.gnu.org/licenses/> for a copy of the GNU General Public License.
*/
package storage

import "fmt"
import "time"
import "errors"
import "context"
import "encoding/json"
import "github.com/launix-de/memcp/storage/mosi"

var errClusterReadBusy = fmt.Errorf("cluster read acquisition would wait for a writer")
var errClusterAcquisitionSuperseded = fmt.Errorf("cluster acquisition superseded by a newer native request")

// An issued request outlives its initiating query and any UUID forwarding.
// Only pending wire replies are retained; this is not another rights directory.
// The original cell follows native forwarding, so unrelated resources cannot
// use a known request ID to install content or obtain a grant.
type replicaAcquisition struct {
	cell  *replicaCell
	read  bool
	write bool
}

func (r *replicationManager) issueAcquisition(c *replicaCell, packet mosiPacket) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.acquisitions == nil {
		r.acquisitions = make(map[string]replicaAcquisition)
	}
	request := r.acquisitions[packet.ID]
	request.cell = c
	if packet.Kind == "write" {
		request.write = true
	} else {
		request.read = true
	}
	r.acquisitions[packet.ID] = request
}

func (r *replicationManager) issuedAcquisition(c *replicaCell, packet mosiPacket) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	request, exists := r.acquisitions[packet.ID]
	return exists && request.cell.resolved() == c.resolved() &&
		(packet.State == "" || packet.State == "M" && request.write || packet.State != "M" && request.read)
}

func (r *replicationManager) finishAcquisition(packet mosiPacket) {
	if r.cluster == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	request, exists := r.acquisitions[packet.ID]
	if !exists {
		return
	}
	if packet.State == "M" {
		request.write = false
	} else {
		request.read = false
	}
	if request.read || request.write {
		r.acquisitions[packet.ID] = request
	} else {
		delete(r.acquisitions, packet.ID)
	}
}

// tryRead acquires ordinary MOSI S without materializing a payload. A cache
// needs these rights even when its producer delegates all shard work. If a
// writer cannot relinquish M, the existing cache scope uses its direct producer
// instead of publishing a shared value from an unprotected source.
func (cluster *nodeCluster) tryAcquire(ctx context.Context, resource mosiResource, wanted mosi.Phase) bool {
	c := cluster.manager.resourceCell(resource).resolved()
	if wanted == mosi.M && c.ownstate.Phase() == mosi.M || wanted == mosi.S && c.ownstate.ReadReady() {
		return true
	}
	restoreCommits := !c.ownstate.Initialized()
	owner, err := cluster.locate(ctx, resource)
	if err != nil {
		panic(err)
	}
	c = c.resolved()
	resource = *c.resource.Load()
	publication, action := c.ownstate.Request(wanted)
	if action == mosi.Ready {
		if restoreCommits && resource != globalResource {
			db := GetDatabase(resource.Database)
			if db == nil {
				panic(mosi.NetworkError)
			}
			if err := db.importClusterCommits(owner); err != nil {
				panic(err)
			}
		}
		return true
	}
	if action != mosi.Send && action != mosi.Upgrade {
		return false // another acquisition owns this flight; never wait for it
	}
	kind := "read"
	if wanted == mosi.M {
		kind = "write"
	}
	packet := mosiPacket{Kind: kind, Resource: resource, From: cluster.self.ID,
		To: owner, ID: publication.Flight().ID(), Sequence: cluster.manager.requestSequence(publication.Flight()),
		Boot: cluster.self.Boot, TryRead: true}
	cluster.manager.issueAcquisition(c, packet)
	granted := false
	if owner == cluster.self.ID {
		err = cluster.coordinate(ctx, cluster.self.ID, packet)
		granted = err == nil
		if err == errClusterReadBusy {
			err = nil
		}
	} else if peer := cluster.peer(owner); peer != nil {
		err = cluster.service.control(ctx, peer, "cluster.try_read", packet, &granted, true)
	} else {
		err = fmt.Errorf(mosi.NetworkError)
	}
	if err != nil {
		c.ownstate.Fail(packet.ID, err, wanted)
		panic(err)
	}
	if !granted {
		cluster.manager.finishAcquisition(mosiPacket{ID: packet.ID, State: wanted.String()})
	}
	if !granted || (wanted == mosi.M && c.resolved().ownstate.Phase() != mosi.M || wanted == mosi.S && !c.resolved().ownstate.Phase().Readable()) {
		c.ownstate.Fail(packet.ID, errClusterReadBusy, wanted)
		return false
	}
	return true
}

func (cluster *nodeCluster) handleTryRead(ctx context.Context, source string, data []byte) (any, error) {
	if err := cluster.requireMember(source); err != nil {
		return nil, err
	}
	var packet mosiPacket
	if err := unmarshalNode(data, &packet); err != nil {
		return nil, err
	}
	if !packet.Resource.valid() || !cluster.databases[packet.Resource.Database] || (packet.Kind != "read" && packet.Kind != "write") ||
		!packet.TryRead || packet.ID == "" || !cluster.requestIncarnation(packet.From, packet.Boot) {
		return nil, fmt.Errorf("invalid opportunistic cluster read")
	}
	owner, err := cluster.locate(ctx, packet.Resource)
	if err != nil {
		return nil, err
	}
	if owner != cluster.self.ID {
		peer := cluster.peer(owner)
		if peer == nil {
			return nil, fmt.Errorf(mosi.NetworkError)
		}
		var granted bool
		err := cluster.service.control(ctx, peer, "cluster.try_read", packet, &granted, true)
		return granted, err
	}
	err = cluster.coordinate(ctx, packet.From, packet)
	if err == errClusterReadBusy {
		return false, nil
	}
	return err == nil, err
}

// Owner routing, not a permanent database directory: only an O/M holder
// coordinates its shard and keeps the S-reader set. Other nodes retain a URI
// hint only for resources they actually touched. A stale hint forwards a request
// to the new owner; discovery broadcasts only when no hint exists. Small meshes
// route directly; From/To URIs preserve the contract for future neighbour hops.
func (cluster *nodeCluster) peer(id string) *mosiPeer {
	view := cluster.view.Load()
	for _, link := range view.links {
		if link.member.ID == id {
			select {
			case <-link.peer.done:
			default:
				return link.peer
			}
		}
	}
	// A joining peer can already issue authenticated requests on its inbound
	// connection before our discovery loop has opened the opposite link.
	if cluster.service != nil {
		for _, member := range view.members {
			if member.ID == id {
				return cluster.service.objectConnection(clusterObjectPeer{member.ID, member.Boot})
			}
		}
	}
	return nil
}
func (cluster *nodeCluster) bootstrapCell(resource mosiResource) {
	resource = cluster.manager.canonicalResource(resource)
	if _, ok := cluster.bootstrapResources[resource.key()]; !ok {
		return
	}
	c := cluster.manager.resourceCell(resource)
	if c.ownstate.Initialized() {
		return
	}
	c.acquire.Lock()
	defer c.acquire.Unlock()
	if c.ownstate.Initialized() {
		return
	}
	cluster.manager.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch = resource, cluster.self.ID, "M", 1
		record.Readers = map[string]bool{}
		return true
	})
	c.clusterstate.Establish(mosi.M)
	c.ownstate.Establish(mosi.M)
}
func (cluster *nodeCluster) locate(ctx context.Context, resource mosiResource) (string, error) {
	r := cluster.manager
	r.restoreResourceRoutes(resource)
	resource = r.canonicalResource(resource)
	cluster.bootstrapCell(resource)
	own, _ := cluster.report(resource)
	phase := mosi.ParsePhase(own.State)
	if phase == mosi.M || phase == mosi.O {
		return r.id, nil
	}
	if own.Handoff != "" {
		return own.Handoff, nil
	}
	if own.Owner != "" && own.Owner != r.id && cluster.peerAvailable(own.Owner) {
		return own.Owner, nil
	}
	if resource.Shard != "" {
		// Restart recovery of our own former authority still needs authenticated
		// live reports. Ordinary cold placement consults only the schema owner.
		cell := r.resourceCell(resource)
		if own.Owner != r.id || cell.ownstate.Initialized() {
			return cluster.locateViaSchema(ctx, resource)
		}
	}
	view := cluster.view.Load()
	if cluster.seed != "" && len(view.members) == 1 {
		return "", fmt.Errorf(mosi.NetworkError)
	}
	owner := ""
	var epoch uint64
	authoritative := false
	reports := map[string]replicaRecord{r.id: own}
	complete := len(view.links) == len(view.members)-1
	for _, link := range view.links {
		var answer replicaRecord
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := cluster.service.control(probe, link.peer, "cluster.report", resource, &answer, true)
		cancel()
		if err != nil {
			complete = false
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue // discovery failure neither retires a peer nor grants rights
		}
		reports[link.member.ID] = answer
		actual := answer.State == "M" || answer.State == "O"
		if actual {
			if authoritative && owner != link.member.ID {
				// Replies are sampled sequentially. A handover can advance the
				// owner between samples; the larger epoch supplies the current
				// route. Two owners at one epoch remain a protocol conflict.
				if answer.Epoch == epoch {
					return "", fmt.Errorf("conflicting cluster owners")
				}
				if answer.Epoch < epoch {
					continue
				}
			}
			owner, epoch, authoritative = link.member.ID, answer.Epoch, true
		} else if !authoritative && answer.Owner != "" && answer.Epoch >= epoch {
			owner, epoch = answer.Owner, answer.Epoch
		}
	}
	if owner == "" {
		return "", fmt.Errorf("%s: no live owner for %s", mosi.NetworkError, resource.key())
	}
	// Discovery spans replies from several live nodes. Ownership may have
	// advanced since our initial report. Re-sample routing only: this must never
	// establish a permission from IO or turn an in-flight handover into recovery.
	// An unchanged directory hint must not override a newer live peer report,
	// especially when the hinted owner is unavailable.
	latest, _ := cluster.report(resource)
	latestPhase := mosi.ParsePhase(latest.State)
	if latestPhase == mosi.M || latestPhase == mosi.O {
		return r.id, nil
	}
	if latest.Handoff != "" {
		return latest.Handoff, nil
	}
	if latest.Owner != "" && latest.Owner != r.id && (latest.Owner != own.Owner || latest.Epoch > own.Epoch) {
		return latest.Owner, nil
	}
	if owner == r.id && !authoritative {
		// A live IO publication is a revocation, not a restarted owner. The
		// directory may still name us while a handover awaits installation ACK;
		// reconstructing M here would resurrect revoked rights and stale schema.
		if r.resourceCell(resource).ownstate.Initialized() {
			return "", fmt.Errorf("cluster ownership handover is incomplete")
		}
		// Recover a restarted owner only from a complete live roster. An unreachable
		// permission holder never disappears because of a timeout or membership hint.
		if !complete {
			return "", fmt.Errorf(mosi.NetworkError)
		}
		readers := map[string]bool{}
		for id, record := range reports {
			if record.Handoff != "" {
				return "", fmt.Errorf("interrupted owner handover")
			}
			if record.Epoch > epoch && record.Owner != "" && record.Owner != r.id {
				return "", fmt.Errorf("newer foreign ownership")
			}
			if record.State == "S" {
				readers[id] = true
			}
		}
		// Recovery publishes one native object, just like reference installation.
		// Concurrent cold waiters must not replace its payload after it became
		// readable. Existing admitted readers/writers bypass this boundary.
		c := r.resourceCell(resource)
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		if resource.Shard != "" {
			c.acquire.Lock()
			release = c.acquire.Unlock
			if c.ownstate.Initialized() {
				if phase := c.ownstate.Phase(); phase == mosi.M || phase == mosi.O {
					return r.id, nil
				}
				return "", fmt.Errorf("cluster ownership changed during recovery")
			}
		}
		content, contentEpoch, liveContent := own.Content, own.Epoch, false
		for _, record := range reports {
			if record.Owner == r.id && record.Content != "" && (content == "" || record.Epoch > contentEpoch || record.Epoch == contentEpoch && record.State == "S" && !liveContent) {
				content, contentEpoch, liveContent = record.Content, record.Epoch, record.State == "S"
			}
		}
		if resource.Shard != "" && content != "" {
			// The schema checkpoint may predate the owner's last rebuild. The
			// completed live proof authorizes its current reference, not the old
			// checkpoint. A canonical UUID route does not prove that its native
			// generation is installed. Bind the proven content before granting M/O;
			// column loading and WAL replay still use ordinary GetRead/GetWrite.
			db := GetDatabase(resource.Database)
			if db == nil {
				return "", fmt.Errorf("recovery schema disappeared")
			}
			engine := db.persistence
			if isCatalogResource(resource) {
				engine = catalogBackendDatabase().persistence
			}
			if err := db.importClusterCommits(r.id); err != nil {
				return "", err
			}
			if err := r.finishImport(r.id, &replicaImport{header: mosiPacket{Resource: resource, Content: content}, engine: engine}); err != nil {
				return "", err
			}
			resource = r.canonicalResource(resource)
		}
		state := mosi.M
		if len(readers) > 0 {
			state = mosi.O
		}
		if resource.Shard == "" && resource != globalResource {
			if err := cluster.recoverSchemaLocations(ctx, resource.Database, view.links); err != nil {
				return "", err
			}
		}
		retry := false
		r.updateRecord(resource, func(record *replicaRecord) bool {
			// Identity and permission publish under the same native directory
			// boundary as forwarding. A newer cell/grant requires fresh discovery;
			// the old cold waiter must not initialize an unlocked successor.
			if c.resolved() != c || *c.resource.Load() != resource || c.ownstate.Initialized() || record.Owner != r.id && record.Epoch > epoch {
				retry = true
				return false
			}
			record.Resource, record.Owner, record.State, record.Epoch = resource, r.id, state.String(), max(record.Epoch, epoch, 1)
			record.Readers = readers
			if resource.Shard != "" && content != "" {
				record.Content = content
			}
			c.clusterstate.Establish(state)
			c.ownstate.Establish(state)
			return true
		})
		if retry {
			if release != nil {
				release()
				release = nil
			}
			return cluster.locate(ctx, resource)
		}
	} else {
		cell := r.resourceCell(resource)
		r.updateRecord(resource, func(record *replicaRecord) bool {
			// Discovery is advisory and spans network waits. A grant/handover
			// may have advanced after the final report too. Never overwrite its
			// owner or reader directory with that older observation.
			phase := cell.resolved().ownstate.Snapshot()
			permission := phase.Phase()
			if permission.Requested() {
				permission = phase.Retained()
			}
			if permission == mosi.M || permission == mosi.O {
				owner = r.id
				return false
			}
			if record.Handoff != "" {
				owner = record.Handoff
				return false
			}
			if record.Owner != own.Owner || record.Epoch != own.Epoch {
				if record.Owner != "" {
					owner = record.Owner
				}
				return false
			}
			record.Resource, record.Owner, record.Epoch = resource, owner, epoch
			return true
		})
	}
	return owner, nil
}
func (cluster *nodeCluster) obtain(parent context.Context, resource mosiResource, wanted mosi.Phase) *replicaCell {
	r := cluster.manager
	c := r.resourceCell(resource)
	if c.ownstate.ReadReady() && (wanted != mosi.M || c.ownstate.Phase() == mosi.M) {
		return c
	}
	restoreCommits := !c.ownstate.Initialized()
	ctx, cancel := context.WithTimeout(parent, 30*time.Minute)
	defer cancel()
	owner := ""
	var err error
	for {
		c = c.resolved()
		resource = *c.resource.Load()
		// Once granted, native S/M needs no new owner discovery. A missing
		// contact hint cannot invalidate the permission just received.
		if owner == "" || !c.ownstate.ReadReady() || wanted == mosi.M && c.ownstate.Phase() != mosi.M {
			// Forwarding may wake an acquisition on a newer UUID with a different
			// owner. Route that identity using its current native directory entry;
			// an earlier owner need not know this successor at all.
			owner, err = cluster.locate(ctx, resource)
			if err != nil {
				// A rebuild can forward this shard while its location RPC is in
				// flight. Check the published binding under forwardResource's lock
				// before attributing the old lookup failure to the successor.
				r.mu.Lock()
				current := c.resolved()
				changed := current != c || *current.resource.Load() != resource
				phase := current.ownstate.Phase()
				r.mu.Unlock()
				if ctx.Err() == nil {
					if changed {
						c, owner = current, ""
						continue
					}
					// A concurrent acquisition can finish on the same UUID
					// during discovery. Require the actual grant and keep
					// cold recovery on its WAL commit proof path.
					if !restoreCommits && (phase == mosi.M || wanted != mosi.M && phase.Readable()) {
						return current
					}
				}
				fmt.Println("cluster owner lookup failed:", resource.key(), err)
				panic(mosi.NetworkError)
			}
			// A local outgoing handover can expose its new UUID before the
			// destination installs the reference. Queue another local acquisition
			// behind that native directory operation; it forwards after the ACK.
			r.mu.Lock()
			current := r.directory.Records[r.resourceKey(resource)]
			if current.Owner == r.id && current.Handoff != "" {
				owner = r.id
			}
			r.mu.Unlock()
			if owner != r.id {
				if _, err := cluster.ensurePeer(ctx, owner); err != nil {
					panic(fmt.Errorf("%s: %w", mosi.NetworkError, err))
				}
			}
		}
		if current := c.resolved(); current != c || *current.resource.Load() != resource {
			c, owner = current, ""
			continue
		}
		publication, action := c.ownstate.Request(wanted)
		if action == mosi.Ready {
			if restoreCommits && resource != globalResource {
				// Restart recovery may establish local authority without a new
				// reference packet. Restore native WAL commit proofs here too,
				// before any backend content can be materialized.
				db := GetDatabase(resource.Database)
				if db == nil || db.importClusterCommits(owner) != nil {
					panic(mosi.NetworkError)
				}
			}
			return c
		}
		if action == mosi.Send || action == mosi.Upgrade {
			packet := mosiPacket{Kind: "read", Resource: resource, From: r.id, To: owner, ID: publication.Flight().ID(), Sequence: r.requestSequence(publication.Flight()), Boot: cluster.self.Boot}
			if publication.Phase() == mosi.MR {
				packet.Kind = "write"
			}
			r.issueAcquisition(c, packet)
			if owner == r.id {
				c := c
				go func() {
					// The shared MR/SR flight belongs to the protocol. One waiter
					// cancelling cannot revoke every other reader's acquisition.
					operation, finish := context.WithTimeout(cluster.ctx, 30*time.Minute)
					defer finish()
					if failure := cluster.coordinate(operation, r.id, packet); failure != nil {
						c.ownstate.Fail(packet.ID, failure, wanted)
					}
				}()
			} else {
				peer := cluster.peer(owner)
				if peer == nil {
					err = fmt.Errorf(mosi.NetworkError)
				} else {
					err = peer.post(packet)
				}
				if err != nil {
					c.ownstate.Fail(packet.ID, err, wanted)
				}
			}
		}
		var disconnected <-chan struct{}
		if owner != r.id {
			if peer := cluster.peer(owner); peer != nil {
				disconnected = peer.done
			} else {
				c.ownstate.Fail(publication.Flight().ID(), fmt.Errorf(mosi.NetworkError), wanted)
			}
		}
		select {
		case <-c.forwardingDone():
			continue
		case <-publication.Flight().Done():
			if c.forward.Load() != nil {
				continue
			}
			if publication.Flight().Err() != nil {
				if publication.Flight().Err() == errClusterReadBusy || publication.Flight().Err() == errClusterAcquisitionSuperseded {
					continue // a cache's declined try-read cannot fail a normal waiter
				}
				fmt.Println("cluster acquisition failed:", resource.key(), publication.Flight().Err())
				panic(mosi.NetworkError)
			}
		case <-ctx.Done():
			// Leave the shared flight alive for other waiters and the node
			// reader to complete. Cancellation is local to this invocation.
			panic(ctx.Err())
		case <-disconnected:
			c.ownstate.Fail(publication.Flight().ID(), fmt.Errorf(mosi.NetworkError), wanted)
			panic(mosi.NetworkError)
		}
	}
}

// report returns the route and raw permission from one directory-owned
// publication. Requested permission is local metadata, never a wire grant.
func (cluster *nodeCluster) report(resource mosiResource) (replicaRecord, mosi.Phase) {
	cluster.bootstrapCell(resource)
	r := cluster.manager
	r.mu.Lock()
	// Routing publication owns identity changes. Sample existence, the current
	// routing binding and its permission under that same directory ownership;
	// separate lookup and permission reads can straddle an authority handover.
	c := r.cells[resource.key()]
	if c == nil {
		r.mu.Unlock()
		return replicaRecord{Resource: resource, State: "IO"}, mosi.IO
	}
	c = c.resolved()
	resource = r.canonicalResource(resource)
	record := r.directory.Records[resource.key()]
	// Sample permission while the existing directory owner still protects the
	// routing hint. Copying an old record, unlocking, then observing new IO could
	// omit the successor published before that revocation and falsely report an
	// interrupted handover. This cold report adds no query admission lock.
	publication := c.ownstate.Snapshot()
	r.mu.Unlock()
	phase := publication.Phase()
	if phase == mosi.IS {
		phase = publication.Backend()
	}
	if phase.Requested() {
		phase = publication.Retained()
	}
	record.State = phase.String()
	record.Resource = resource
	return record, publication.Phase()
}

func (cluster *nodeCluster) receive(source string, packet *mosiPacket, connection *mosiPeer) error {
	if packet.Resource != globalResource && !cluster.databases[packet.Resource.Database] {
		return fmt.Errorf("resource outside cluster domain")
	}
	if packet.From != "" {
		source = packet.From
	}
	if packet.To != "" && packet.To != cluster.self.ID {
		peer := cluster.peer(packet.To)
		if peer == nil {
			return fmt.Errorf(mosi.NetworkError)
		}
		return peer.post(*packet)
	}
	r := cluster.manager
	switch packet.Kind {
	case "reference":
		return cluster.installReference(source, *packet)
	case "read", "write":
		if packet.Boot == "" || !cluster.requestIncarnation(source, packet.Boot) {
			// An owner hint may forward a new peer's first request before
			// periodic gossip reaches this owner. Refresh contact hints from
			// the authenticated forwarder, then authenticate the source itself.
			if packet.Boot == "" || connection == nil || connection.objectPeer.ID == "" || source == connection.objectPeer.ID && packet.Boot != connection.objectPeer.Boot {
				return fmt.Errorf("stale cluster request incarnation")
			}
			if err := cluster.exchange(&clusterLink{member: clusterMember{ID: connection.objectPeer.ID}, peer: connection}); err != nil {
				return err
			}
			if _, err := cluster.ensurePeer(connection.ctx, source); err != nil {
				return err
			}
			if !cluster.requestIncarnation(source, packet.Boot) {
				return fmt.Errorf("stale cluster request incarnation")
			}
		}
		copy := *packet
		connection.workers.Add(1)
		go func() {
			defer connection.workers.Done()
			ctx, cancel := mosiPacketContext(connection)
			defer cancel()
			var err error
			func() {
				defer func() {
					if failure := recover(); failure != nil {
						err = fmt.Errorf("%v", failure)
					}
				}()
				owner, lookupErr := cluster.locate(ctx, copy.Resource)
				if lookupErr != nil {
					err = fmt.Errorf("cluster owner lookup: %w", lookupErr)
					return
				}
				if owner == r.id {
					err = cluster.coordinate(ctx, source, copy)
					if err != nil {
						err = fmt.Errorf("cluster coordinate: %w", err)
					}
					return
				}
				peer := cluster.peer(owner)
				if peer == nil {
					err = fmt.Errorf(mosi.NetworkError)
					return
				}
				copy.From, copy.To = source, owner
				err = peer.post(copy)
			}()
			if err != nil {
				fmt.Println("cluster request failed:", copy.Kind, copy.Resource.key(), err)
				state := "S"
				if copy.Kind == "write" {
					state = "M"
				}
				if peer := cluster.peer(source); peer != nil {
					_ = peer.post(mosiPacket{Kind: "failure", ID: copy.ID, Resource: copy.Resource, State: state, Error: func() string {
						if errors.Is(err, errClusterReadBusy) {
							return errClusterReadBusy.Error()
						}
						return err.Error()
					}()})
				}
			}
		}()
		return nil
	}
	return r.receivePacket(source, packet)
}
func (cluster *nodeCluster) declareShard(shard *storageShard, local bool) *replicaCell {
	r := cluster.manager
	resource := shard.replicationResource()
	c := r.resourceCell(resource)
	c.current.CompareAndSwap(nil, shard)
	shard.coherence.CompareAndSwap(nil, c)
	if !local || c.ownstate.Initialized() {
		return c
	}
	// New shards are created under schema M, and immediately belong to their
	// creator. There is no registration at a permanent seed/directory server.
	r.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch, record.Content = resource, r.id, "M", 1, shard.uuid.String()
		record.Readers = map[string]bool{}
		return true
	})
	c.clusterstate.Establish(mosi.M)
	c.ownstate.Establish(mosi.M)
	return c
}

// Called under the existing resource acquisition lock for both reference data
// and its schema location batches. Forwarded acquisitions may arrive from a
// newer owner than the requester's hint, at the newer native authority epoch.
func (cluster *nodeCluster) referenceSource(source string, packet mosiPacket, c *replicaCell, record replicaRecord) (*replicaStep, error) {
	// Both direct references and streamed headers carry one complete grant
	// tuple. Reject malformed authority before installing any content.
	switch packet.State {
	case "":
		if packet.Owner != "" || len(packet.Readers) != 0 {
			return nil, fmt.Errorf("grant owner without MOSI state")
		}
	case "M", "O", "S":
		if err := validateClusterURI(packet.Owner); err != nil {
			return nil, fmt.Errorf("invalid shared reference owner: %w", err)
		}
		for reader := range packet.Readers {
			if err := validateClusterURI(reader); err != nil {
				return nil, fmt.Errorf("invalid shared reference reader: %w", err)
			}
		}
	default:
		return nil, fmt.Errorf("invalid shared reference state")
	}
	r := cluster.manager
	if packet.Epoch < record.Epoch {
		return nil, fmt.Errorf("stale shared reference")
	}
	var expected *replicaStep
	if value, exists := r.steps.Load(packet.ID); exists {
		expected = value.(*replicaStep)
		if !expected.matches(source, packet) {
			return nil, fmt.Errorf("unexpected shared reference source")
		}
	}
	publication := c.ownstate.Snapshot()
	if expected == nil {
		owner := record.Owner
		if record.Handoff != "" {
			owner = record.Handoff
		}
		issued := r.issuedAcquisition(c, packet)
		if publication.Phase().Requested() {
			if (publication.Flight().ID() != packet.ID && !issued) || (owner != source && packet.Epoch <= record.Epoch) {
				return nil, fmt.Errorf("unexpected shared reference request: resource=%s incoming=%s epoch=%d pending=%s epoch=%d owner=%s source=%s handoff=%s effective_owner=%s record_state=%s phase=%s retained=%s packet_state=%s packet_owner=%s issued=%t record_resource=%s", packet.Resource.key(), packet.ID, packet.Epoch, publication.Flight().ID(), record.Epoch, record.Owner, source, record.Handoff, owner, record.State, publication.Phase(), publication.Retained(), packet.State, packet.Owner, issued, record.Resource.key())
			}
		} else if (issued && owner != source && packet.Epoch <= record.Epoch) || (!issued && (publication.Phase() != mosi.S || record.Owner != source || record.Epoch != packet.Epoch)) {
			// Unsolicited O updates may refresh existing S readers only at the
			// exact recorded authority epoch. They never create a new grant.
			return nil, fmt.Errorf("unsolicited shared reference for %s in %s", packet.Resource.key(), publication.Phase())
		}
	}
	return expected, nil
}

func (cluster *nodeCluster) installReference(source string, packet mosiPacket) error {
	return cluster.installReferenceSchema(source, packet, nil)
}

// Streamed schema bytes use the same authenticated authority, digest and grant
// publication path as native shared references.
func (cluster *nodeCluster) installReferenceSchema(source string, packet mosiPacket, schema []byte) error {
	r := cluster.manager
	if !packet.Resource.valid() || packet.ID == "" {
		return fmt.Errorf("invalid shared reference")
	}
	if err := r.validateForwards(source, packet); err != nil {
		return err
	}
	// Find the already known authority without publishing the advertised edge.
	// A reference may name a successor which is not in our lookup directory yet.
	c := r.lookupCell(packet.Resource)
	if c == nil {
		for _, route := range packet.Forwards {
			if c = r.lookupCell(route.From); c != nil {
				break
			}
		}
	}
	if c == nil {
		return fmt.Errorf("unknown shared reference")
	}
	c.acquire.Lock()
	locked := true
	defer func() {
		if locked {
			c.acquire.Unlock()
		}
	}()
	r.mu.Lock()
	record := r.directory.Records[r.resourceKey(*c.resource.Load())]
	r.mu.Unlock()
	expected, err := cluster.referenceSource(source, packet, c, record)
	if err != nil {
		return err
	}
	if cluster.peer(source) == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	// Epoch, authenticated sender and flight have been checked.
	// Publish the observed owner version before merging native UUID cells. A
	// successor may already contain an older invalidation, while this exact
	// predecessor flight is receiving a newer grant. Merging first would discard
	// the pending flight and then ACK a grant that could never install. Live
	// payload decoding itself publishes UUID edges, so do this before decoding.
	// An older retained read proof does not survive this owner version.
	if packet.Epoch > record.Epoch && packet.Resource.Shard != "" {
		c.ownstate.Publish(mosi.IO)
		r.updateRecord(packet.Resource, func(current *replicaRecord) bool {
			current.Epoch = packet.Epoch
			return true
		})
	}
	db := GetDatabase(packet.Resource.Database)
	if db == nil && packet.Resource != globalResource {
		return fmt.Errorf("missing shared database")
	}
	var data []byte
	if packet.Capture != nil {
		if err := cluster.installLiveShard(c, packet); err != nil {
			return err
		}
	}
	if packet.Resource == globalResource {
		if err := cluster.installGlobal(c, packet); err != nil {
			return err
		}
	} else if packet.Resource.Shard == "" {
		data = schema
		if data == nil {
			data = r.schemaTransferData(db)
		}
		content, err := r.schemaDigest(data)
		if err != nil || content != packet.Content {
			return fmt.Errorf("shared schema changed")
		}
	} else {
		actual := packet.Resource
		actual.Shard = packet.Content
		if !actual.valid() || (!isCatalogResource(packet.Resource) && db.tables.Get(packet.Resource.Table) == nil) {
			return fmt.Errorf("invalid shared shard reference")
		}
		// Catalog WAL files live in system storage, but their transaction
		// authority is the logical database, just like its data shards.
		if err := db.importClusterCommits(source); err != nil {
			return err
		}
	}
	// Only the validated reference may publish its advertised UUID edges.
	for _, route := range packet.Forwards {
		r.forwardResource(route.From, route.To)
	}
	if packet.Resource == globalResource {
		// The immutable native payload was installed before granting rights.
	} else if packet.Resource.Shard == "" {
		if err := r.installSchema(source, db.Name, db.persistence, data, false); err != nil {
			return err
		}
		// The last schema checkpoint can predate an accepted independent ID
		// reservation. Restore its UUID WAL before publishing this schema grant,
		// even when no shard has ever been acquired by the new owner.
		if err := db.importClusterCommits(source); err != nil {
			return err
		}
	} else if packet.Capture == nil {
		if err := r.finishImport(source, &replicaImport{header: packet, engine: db.persistence}); err != nil {
			return err
		}
	}
	r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
		record.Content = packet.Content
		// Installation registers the reader before ACK, including an S flight
		// already upgraded to MR. Its later S grant must retain this epoch.
		if packet.State == "" && packet.Epoch > record.Epoch {
			record.Epoch = packet.Epoch
		}
		return true
	})
	if expected == nil && packet.State != "" {
		if err := r.grantAcquired(c.resolved(), packet); err != nil {
			return err
		}
	}
	if expected == nil && packet.State != "" {
		r.finishAcquisition(packet)
	}
	c.acquire.Unlock()
	locked = false
	if expected != nil {
		expected.finish(nil)
		if packet.Capture == nil {
			return nil
		}
	}
	peer := r.peer(source)
	if peer == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	return peer.post(mosiPacket{Kind: "ack", ID: packet.ID, Resource: packet.Resource, Epoch: packet.Epoch, Content: packet.Content})
}

// Bootstrap is explicit initialization of a fresh unjoined installation, never
// recovery of a restarted node. Snapshot only the resources present at startup;
// new shards created later by another owner cannot be fabricated from filenames.
func (cluster *nodeCluster) prepareBootstrap(fresh bool) error {
	cluster.bootstrapResources = make(map[string]mosiResource)
	if !fresh || cluster.seed != "" {
		return nil
	}
	cluster.bootstrapResources[globalResource.key()] = globalResource
	for name := range cluster.databases {
		db := GetDatabase(name)
		if db == nil {
			continue
		}
		schema := mosiResource{Database: name}
		cluster.bootstrapResources[schema.key()] = schema
		var snapshot database
		data := db.persistence.ReadSchema()
		if root := readCatalogRoot(data); root != nil {
			for _, relation := range catalogRelations {
				resource := mosiResource{Database: name, Table: catalogResourcePrefix + relation.name, Shard: root.Shards[relation.name]}
				cluster.bootstrapResources[resource.key()] = resource
			}
		}
		if len(data) == 0 {
			continue
		}
		if err := json.Unmarshal(data, &snapshot); err != nil {
			return err
		}
		for _, table := range snapshot.tables.GetAll() {
			if table.isEphemeralQueryTable() {
				continue
			}
			for _, shard := range table.ActiveShards() {
				if shard != nil {
					resource := mosiResource{Database: name, Table: table.Name, Shard: shard.uuid.String()}
					cluster.bootstrapResources[resource.key()] = resource
				}
			}
		}
	}
	return nil
}

// Shared schema construction consumes exactly the publisher's captured JSON.
// This is an invocation-local read view of the existing backend, not another
// persistence backend or a second on-disk catalog. Receivers never rewrite it.
type clusterSchemaView struct {
	PersistenceEngine
	data []byte
}

func (view clusterSchemaView) ReadSchema() []byte { return view.data }

func (cluster *nodeCluster) initializeManager() {
	r := &replicationManager{cluster: cluster, master: true, id: cluster.self.ID, boot: cluster.self.Boot, done: make(chan struct{}), cells: map[string]*replicaCell{}, backups: map[string]replicaBackup{}, confirmed: map[string]string{}, initialClaims: map[string]map[string]bool{}, directory: replicaDirectory{Records: map[string]replicaRecord{}, Users: map[string]replicaAuth{}, Retired: map[string]bool{}, Initialized: map[string]bool{}}}
	cluster.manager = r
}

func (cluster *nodeCluster) peerAvailable(id string) bool {
	if peer := cluster.peer(id); peer != nil {
		select {
		case <-peer.done:
		default:
			return true
		}
	}
	return false
}

func (cluster *nodeCluster) requestIncarnation(requester, boot string) bool {
	if requester == cluster.self.ID {
		return boot == cluster.self.Boot
	}
	if view := cluster.view.Load(); view != nil {
		for _, member := range view.members {
			if member.ID == requester {
				return member.Boot == boot
			}
		}
	}
	return false
}
