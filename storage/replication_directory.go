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

import "fmt"
import "context"
import "encoding/json"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/storage/mosi"

func (r *replicationManager) acceptGrant(packet mosiPacket) error {
	c := r.resourceCell(packet.Resource)
	c.acquire.Lock()
	defer c.acquire.Unlock()
	if err := r.grantAcquired(c, packet); err != nil {
		return err
	}
	r.finishAcquisition(packet)
	return nil
}

// The caller owns this cell's inbound publication boundary. Cluster references
// install data and publish the matching grant before acknowledging the owner.
func (r *replicationManager) grantAcquired(c *replicaCell, packet mosiPacket) error {
	c = c.resolved()
	phase := mosi.ParsePhase(packet.State)
	if !phase.Readable() {
		return fmt.Errorf("invalid MOSI grant")
	}
	publication := c.ownstate.Snapshot()
	grantID, ready := packet.ID, false
	if r.cluster != nil && r.issuedAcquisition(c, packet) {
		// A reply for a predecessor flight proves rights for this same native
		// resource. UUID folding changes its waiter, never the wire operation.
		if !publication.Phase().Requested() {
			var action mosi.Action
			publication, action = c.ownstate.Request(phase)
			ready = action == mosi.Ready
		}
		if publication.Phase().Requested() {
			grantID = publication.Flight().ID()
		}
	}
	if r.cluster != nil && packet.State != "M" && publication.Phase() == mosi.MR && publication.Flight().ID() == grantID {
		// A read grant superseded by this flight's write upgrade still proves
		// the reader epoch registered by its owner. Keep that control metadata
		// so a subsequent invalidation can revoke the registered reader; never
		// grant S or wake the MR waiters from this weaker response.
		r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
			if packet.Epoch < record.Epoch {
				return false
			}
			record.Resource, record.Owner, record.Epoch = packet.Resource, packet.Owner, packet.Epoch
			return true
		})
		return nil
	}
	install := func() error {
		r.mu.Lock()
		current := r.directory.Records[r.resourceKey(packet.Resource)]
		r.mu.Unlock()
		if packet.Epoch < current.Epoch {
			return fmt.Errorf("stale grant epoch")
		}
		r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
			record.Resource, record.State, record.Epoch, record.Owner = packet.Resource, packet.State, packet.Epoch, packet.Owner
			record.Readers = packet.Readers
			record.Handoff = ""
			if packet.State == "M" {
				record.InitialClaimed = true
			}
			if packet.Content != "" {
				record.Content = packet.Content
			}
			return true
		})
		// The content is installed and the directory accepted this grant.
		// Publish outward permission before Grant wakes local query/write waiters.
		// A future delegating slave must grant its own descendants through their
		// directory; it must never treat this outer M as unconditional local M.
		c.clusterstate.Publish(phase)
		return nil
	}
	if ready && publication.Phase() == phase {
		// A second queued wire request may confirm rights already obtained
		// through its predecessor. Its newer directory epoch still matters.
		return install()
	}
	_, err := c.ownstate.Grant(grantID, phase, install)
	return err
}

func (r *replicationManager) invalidateResource(ctx context.Context, source string, packet mosiPacket) error {
	if err := r.acceptRevocationRoutes(source, packet); err != nil {
		return err
	}
	if r.cluster == nil && (r.master || source != "") {
		return fmt.Errorf("invalidation from non-master")
	}
	c := r.resourceCell(packet.Resource)
	// Serialize only inbound authority publication against a newer grant. Local
	// read/write admission never takes acquire, and it is released before send.
	if err := func() error {
		c.acquire.Lock()
		defer c.acquire.Unlock()
		r.mu.Lock()
		epoch := r.directory.Records[r.resourceKey(packet.Resource)].Epoch
		r.mu.Unlock()
		if packet.Epoch > epoch {
			if r.cluster == nil || c.ownstate.Phase() != mosi.IO {
				return fmt.Errorf("future invalidation epoch %d > %d in %s", packet.Epoch, epoch, c.ownstate.Phase())
			}
			// A restarted peer has no saved permissions. Revoking its already
			// invalid resource is safe and lets the live owner's reader directory
			// drain without inventing rights from the shared backend.
			r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
				record.Epoch, record.Owner = packet.Epoch, source
				return true
			})
		}
		if packet.Epoch < epoch {
			return nil
		}
		var handover *mosi.Handover
		var err error
		if packet.TryRead {
			handover = c.ownstate.TryHandover(c.writesDrained, true)
			if handover == nil {
				return errClusterReadBusy
			}
		} else {
			handover, err = c.ownstate.BeginHandover(ctx, c.drainWrites, true)
		}
		if err != nil {
			return err
		}
		defer handover.Release()
		r.localRecord(packet.Resource, mosi.IO, "")
		r.publishLocal(packet.Resource, mosi.IO)
		// No inward holder may retain stronger rights after an outward ACK.
		// Current slaves are leaves; a grouped slave must first recall its children.
		c.clusterstate.Publish(mosi.IO)
		return nil
	}(); err != nil {
		return err
	}
	peer := r.peer(source)
	if peer == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	return peer.post(mosiPacket{Kind: "ack", Resource: packet.Resource, ID: packet.ID, Epoch: packet.Epoch})
}

func (r *replicationManager) offerResource(ctx context.Context, source string, packet mosiPacket) error {
	if r.cluster == nil && (r.master || source != "") {
		return fmt.Errorf("recall from non-master")
	}
	if r.cluster == nil {
		// The master authorizes recalled content like any slave write. Resolve
		// the proof before ownership changes so a missing user fails the recall.
		user, auth, err := r.proof("", packet.Resource.Database)
		if err != nil {
			return err
		}
		packet.User, packet.Hash = user, auth.Hash
	}
	c := r.resourceCell(packet.Resource)
	// Older safety-copy packets must be enqueued before this ownership offer.
	// Waiting for a sender never closes local write admission.
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	releasePersistence, err := replicaPersistenceRead(packet.Resource)
	if err != nil {
		return err
	}
	defer releasePersistence()
	c.acquire.Lock()
	authorityLocked := true
	defer func() {
		if authorityLocked {
			c.acquire.Unlock()
		}
	}()
	var handover *mosi.Handover
	if packet.TryRead {
		handover = c.ownstate.TryHandover(c.writesDrained, packet.State == "IO")
		if handover == nil {
			return errClusterReadBusy
		}
	} else {
		handover, err = c.ownstate.BeginHandover(ctx, c.drainWrites, packet.State == "IO")
	}
	if err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			handover.Release()
		}
	}()
	r.mu.Lock()
	record := r.directory.Records[r.resourceKey(packet.Resource)]
	r.mu.Unlock()
	if record.Epoch != packet.Epoch {
		return fmt.Errorf("stale recall")
	}
	content, err := r.prepareResource(packet.Resource)
	if capture := c.liveTransfer.Load(); capture != nil {
		defer func() { c.liveTransfer.CompareAndSwap(capture, nil); capture.release() }()
	}
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	phase := mosi.ParsePhase(packet.State)
	r.localRecord(packet.Resource, phase, content)
	r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
		record.Readers = packet.Readers
		record.Handoff = ""
		if phase == mosi.IO {
			record.Handoff = packet.Owner
		}
		return true
	})
	r.publishLocal(packet.Resource, phase)
	// Local writes have drained before the enclosing permission is reduced.
	// The root master does not take this path when delegating to its slave.
	c.clusterstate.Publish(phase)
	packet.Content = content
	if r.cluster != nil {
		handover.Release()
		locked = false
		c.acquire.Unlock()
		authorityLocked = false
		releasePersistence()
		packet.Kind, packet.From, packet.To = "reference", r.id, source
		if packet.Resource == globalResource {
			data, err := json.Marshal(c.global.Load())
			if err != nil {
				return err
			}
			packet.Object = string(data)
		}
		if packet.Resource.Shard != "" {
			packet.Forwards = r.shardRoutes(packet.Resource)
		}
		return r.transmitResource(ctx, source, packet)
	}
	transfer, err := r.captureResource(packet.Resource, content)
	if err != nil {
		return err
	}
	handover.Release()
	locked = false
	c.acquire.Unlock()
	authorityLocked = false
	releasePersistence()
	return r.sendResource(r.peer(source), packet, transfer)
}

func (r *replicationManager) coordinate(ctx context.Context, requester string, packet mosiPacket) error {
	for {
		err := r.coordinateAttempt(ctx, requester, packet)
		pending, ok := err.(*replicaRecoveryPending)
		if !ok {
			return err
		}
		if packet.TryRead {
			return errClusterReadBusy
		}
		// A connected replacement must finish recovery before this flight
		// captures its authority epoch. The attempt released coordination;
		// hello can now use that same boundary to install the recovered state.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pending.peer.done:
			return fmt.Errorf("%s: connection closed during participant recovery", mosi.NetworkError)
		case <-pending.peer.recoveryDone:
		}
	}
}

func (r *replicationManager) coordinateAttempt(ctx context.Context, requester string, packet mosiPacket) error {
	if r.cluster == nil && sharedClusterDatabase(packet.Resource.Database) {
		return fmt.Errorf("replication of a cluster-owned database requires an enclosing domain handover")
	}

	if !r.master {
		return fmt.Errorf("resource request to non-master")
	}
	if r.cluster == nil && requester != r.id {
		if err := r.authorizePacket(packet); err != nil {
			return err
		}
	}
	if r.cluster == nil && requester != r.id && packet.Resource.Shard != "" {
		if err := r.acceptRequestRoutes(requester, packet); err != nil {
			return err
		}
	}
	if !r.resourceKnown(packet.Resource) {
		return fmt.Errorf("%s: unknown authority for %s", mosi.NetworkError, packet.Resource.key())
	}
	c := r.resourceCell(packet.Resource)
	var coordination *mosi.Coordination
	for {
		c = c.resolved()
		if packet.TryRead {
			coordination = c.clusterstate.TryCoordinate()
			if coordination == nil {
				return errClusterReadBusy
			}
		} else {
			var err error
			coordination, err = c.clusterstate.Coordinate(ctx)
			if err != nil {
				return err
			}
		}
		r.mu.Lock()
		owner := r.directory.Records[r.resourceKey(packet.Resource)].Owner
		peer := r.peers[owner]
		r.mu.Unlock()
		if r.cluster != nil || peer == nil || peer.recovered() {
			break
		}
		// A connected owner has not necessarily installed its hello reply yet.
		// Let native recovery finish before capturing a recall's authority epoch.
		// Recovery owns this same directory, so release it while waiting.
		coordination.Release()
		if packet.TryRead {
			return errClusterReadBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-peer.done:
			return fmt.Errorf(mosi.NetworkError)
		case <-peer.recoveryDone:
		}
	}
	defer coordination.Release()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if r.cluster != nil {
		if packet.Boot != "" && !r.cluster.requestIncarnation(requester, packet.Boot) {
			return fmt.Errorf("stale cluster request incarnation")
		}
		// Discovery may race an earlier handover while this request waits for
		// directory ownership. The old owner forwards to the successor; it must
		// never become a permanent coordinator recalling the actual owner.
		r.mu.Lock()
		entry := r.directory.Records[r.resourceKey(packet.Resource)]
		owner := entry.Owner
		if entry.Handoff != "" {
			// A queued request may resume after M reached the recipient but
			// before the source's final ACK publication. The old owner field
			// cannot authorize a new local grant during that interval.
			owner = entry.Handoff
		}
		r.mu.Unlock()
		if owner != "" && owner != r.id {
			if packet.TryRead {
				return errClusterReadBusy
			}
			peer := r.peer(owner)
			if peer == nil {
				return fmt.Errorf("%s: missing routed owner %s for %s", mosi.NetworkError, owner, packet.Resource.key())
			}
			packet.From, packet.To = requester, owner
			return peer.post(packet)
		}
	}
	if r.cluster == nil {
		// A star master retains its outward root claim while delegating inward
		// to a slave. Cluster peers instead receive authority through owner
		// discovery and grants; merely coordinating cannot establish outer M.
		c.clusterstate.Establish(mosi.M)
	}
	// Catalog loading may itself declare shards and acquire r.mu.
	localShard := c.current.Load()
	if localShard == nil && packet.Resource.Shard != "" {
		localShard = r.findShard(packet.Resource)
	}
	write := packet.Kind == "write" || packet.Kind == "begin"
	stale := false
	record := r.updateRecord(packet.Resource, func(record *replicaRecord) bool {
		if record.Owner == "" {
			record.Resource, record.Owner, record.State, record.Epoch = packet.Resource, r.id, "M", 1
			if localShard != nil && packet.Resource.Shard != "" {
				record.Content = localShard.uuid.String()
				c.current.Store(localShard)
			}
		}
		mark := record.Requests[requester]
		sameSequence := packet.Sequence == mark.Sequence
		differentFlight := mark.ID != "" && mark.ID != packet.ID
		completed := mark.Completed && mark.Write == write
		if mark.Boot == packet.Boot && (packet.Sequence < mark.Sequence || sameSequence && (differentFlight || mark.Write && !write || completed)) {
			stale = true
			return false
		}
		if record.Requests == nil {
			record.Requests = make(map[string]replicaRequestMark)
		}
		record.Requests[requester] = replicaRequestMark{Sequence: packet.Sequence, Write: write, ID: packet.ID, Boot: packet.Boot}
		return true
	})
	if stale {
		if mark := record.Requests[requester]; r.cluster != nil && (mark.ID != packet.ID || mark.Write && !write) {
			// UUID folding can send two flights to this same native owner. A
			// superseded flight still needs a terminal reply, otherwise its
			// protocol capability and any original waiters would live forever.
			state, wanted := "S", mosi.S
			if write {
				state, wanted = "M", mosi.M
			}
			failure := mosiPacket{Kind: "failure", Resource: packet.Resource, ID: packet.ID, State: state, Error: errClusterAcquisitionSuperseded.Error()}
			if requester == r.id {
				c.resolved().ownstate.Fail(packet.ID, errClusterAcquisitionSuperseded, wanted)
				r.finishAcquisition(failure)
				return nil
			}
			if peer := r.peer(requester); peer != nil {
				return peer.post(failure)
			}
			return fmt.Errorf(mosi.NetworkError)
		}
		return nil
	}
	originalOwner, originalEpoch := record.Owner, record.Epoch
	// The successor remains private while network handover runs.
	readers := make(map[string]bool, len(record.Readers))
	for id, present := range record.Readers {
		readers[id] = present
	}
	record.Readers = readers
	if record.Owner != requester {
		oldState := "IO"
		if !write {
			oldState = "O"
		}
		if record.Owner == r.id {
			releasePersistence, err := replicaPersistenceRead(packet.Resource)
			if err != nil {
				return err
			}
			defer releasePersistence()
			var handover *mosi.Handover
			if packet.TryRead {
				handover = c.ownstate.TryHandover(c.writesDrained, write)
				if handover == nil {
					return errClusterReadBusy
				}
				if shard := c.publishedShard(); shard != nil && shard.state() == WRITE {
					// A cache proof alone does not justify compacting a modified
					// payload and dropping its warm computed state. Keep the task
					// at this owner; ordinary required acquisitions still prepare
					// and transfer it through the path below.
					handover.Release()
					return errClusterReadBusy
				}
			} else {
				handover, err = c.ownstate.BeginHandover(ctx, c.drainWrites, write)
			}
			if err != nil {
				return err
			}
			handoverHeld := true
			defer func() {
				if handoverHeld {
					handover.Release()
				}
			}()
			content, err := r.prepareResource(packet.Resource)
			if capture := c.liveTransfer.Load(); capture != nil {
				defer func() { c.liveTransfer.CompareAndSwap(capture, nil); capture.release() }()
			}
			if err == nil && requester != r.id && r.cluster == nil {
				input, inputErr := r.completedCatalogInput(packet.Resource, content)
				if inputErr != nil {
					err = inputErr
				} else {
					err = r.saveBackup(packet.Resource, content, input)
				}
			}
			if err == nil {
				r.localRecord(packet.Resource, mosi.ParsePhase(oldState), content)
			}
			if err == nil {
				if r.cluster != nil && write {
					// Route concurrent lookups toward the successor while its
					// installation ACK is pending. This is not a grant; local IO
					// remains revoked and the successor still waits for its M grant.
					r.updateRecord(packet.Resource, func(current *replicaRecord) bool {
						current.Handoff = requester
						return true
					})
				}
				r.publishLocal(packet.Resource, mosi.ParsePhase(oldState))
				record.Content = content
			}
			handover.Release()
			handoverHeld = false
			releasePersistence()
			if err != nil {
				return err
			}
		} else {
			knownReaders := make(map[string]bool, len(record.Readers)+1)
			for reader, present := range record.Readers {
				knownReaders[reader] = present
			}
			if !write {
				knownReaders[requester] = true
			}
			if err := r.step(ctx, record.Owner, mosiPacket{Kind: "recall", ID: uuid.NewString(), Resource: packet.Resource, Epoch: record.Epoch, State: oldState, Readers: knownReaders, Owner: requester, TryRead: packet.TryRead}); err != nil {
				return err
			}
			r.mu.Lock()
			record.Content = r.directory.Records[r.resourceKey(packet.Resource)].Content
			r.mu.Unlock()
		}
	}
	if write {
		for reader := range record.Readers {
			if reader == requester {
				continue
			}
			if reader == r.id {
				var handover *mosi.Handover
				var err error
				if packet.TryRead {
					handover = c.ownstate.TryHandover(c.writesDrained, true)
					if handover == nil {
						return errClusterReadBusy
					}
				} else {
					handover, err = c.ownstate.BeginHandover(ctx, c.drainWrites, true)
				}
				if err != nil {
					return err
				}
				r.publishLocal(packet.Resource, mosi.IO)
				handover.Release()
			} else {
				var routes []shardForward
				if packet.Resource.Shard != "" {
					routes = r.shardRoutes(packet.Resource)
				}
				if err := r.step(ctx, reader, mosiPacket{Kind: "invalidate", ID: uuid.NewString(), Resource: r.canonicalResource(packet.Resource), Epoch: record.Epoch, Forwards: routes, TryRead: packet.TryRead}); err != nil {
					return err
				}
			}
		}
		record.Readers = make(map[string]bool)
		record.Owner, record.Epoch = requester, record.Epoch+1
	} else if requester != record.Owner {
		record.Readers[requester] = true
	}
	grantState := "S"
	if write {
		grantState = "M"
	} else if requester == record.Owner {
		grantState = "O"
	}
	// The destination durably installs the complete content before the
	// directory commits its new owner. A crash during transfer leaves ownership
	// at the old modifier, never at an incomplete destination copy.
	if requester != r.id && requester != originalOwner {
		header := mosiPacket{ID: packet.ID, Resource: packet.Resource, Epoch: record.Epoch, Content: record.Content}
		if r.cluster != nil {
			header.State, header.Owner = grantState, record.Owner
		}
		if err := r.transmitResource(ctx, requester, header); err != nil {
			return err
		}
	}
	if r.cluster != nil && record.Owner != r.id {
		record.Readers = nil
	}
	record.State = "IO"
	if record.Owner == r.id {
		record.State = "O"
		if len(record.Readers) == 0 {
			record.State = "M"
		}
	} else if record.Readers[r.id] {
		record.State = "S"
	}
	record = r.updateRecord(packet.Resource, func(current *replicaRecord) bool {
		// updateRecord cloned the latest published request directory. Complete
		// only that private successor; the earlier pending record may be retained
		// by diagnostics or recovery while this handover was awaiting an ACK.
		mark := current.Requests[requester]
		mark.Completed = true
		current.Requests[requester] = mark
		if r.cluster != nil && current.Epoch > originalEpoch {
			// The reference has already woken its new owner. It may have
			// granted this node fresh rights before our ACK worker resumed.
			// Complete replay suppression without overwriting that authority.
			return true
		}
		record.Requests = current.Requests
		*current = record
		if r.master {
			if r.confirmed == nil {
				r.confirmed = make(map[string]string)
			}
			r.confirmed[r.resourceKey(packet.Resource)] = record.Owner
			if write && requester != r.id {
				if r.initialClaims == nil {
					r.initialClaims = make(map[string]map[string]bool)
				}
				if r.initialClaims[requester] == nil {
					r.initialClaims[requester] = make(map[string]bool)
				}
				r.initialClaims[requester][packet.Resource.key()] = true
			}
		}
		return true
	})
	if record.State == "M" {
		if err := r.clearBackup(packet.Resource); err != nil {
			return err
		}
	}
	if requester == r.id {
		if r.cluster != nil {
			packet.State, packet.Owner, packet.Epoch = grantState, record.Owner, record.Epoch
			err := r.grantAcquired(c.resolved(), packet)
			if err == nil {
				r.finishAcquisition(packet)
			}
			return err
		}
		_, err := c.ownstate.Grant(packet.ID, mosi.ParsePhase(grantState), func() error { return nil })
		return err
	}
	peer := r.peer(requester)
	if peer == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	if r.cluster != nil && requester != originalOwner {
		// Source admission was reduced before sending the reference. Never
		// republish that old downgrade after a possible newer inbound grant.
		return nil // The reference ACK already confirms publication of this grant.
	}
	r.publishLocal(packet.Resource, mosi.ParsePhase(record.State))
	return peer.post(mosiPacket{Kind: "grant", ID: packet.ID, Resource: packet.Resource, Epoch: record.Epoch, State: grantState, Content: record.Content, Owner: record.Owner, Readers: func() map[string]bool {
		if r.cluster != nil {
			return nil
		}
		return record.Readers
	}()})
}

// An owner can rebuild while retaining M. Its next request can name the native
// successor before the coordinator has recalled its data. Learn that edge from
// the authenticated current owner, never invent local authority for an unknown
// UUID. Reader hints alone cannot redirect another participant's resource.
func (r *replicationManager) acceptRequestRoutes(source string, packet mosiPacket) error {
	if len(packet.Forwards) == 0 {
		return nil
	}
	for _, route := range packet.Forwards {
		if !route.From.valid() || route.From.Shard == "" || route.From.Database != packet.Resource.Database || route.From.Table != packet.Resource.Table || route.To != packet.Resource {
			return fmt.Errorf("invalid request forwarding")
		}
	}
	r.mu.Lock()
	target := r.canonicalResource(packet.Resource)
	targetRecord := r.directory.Records[target.key()]
	known := targetRecord.Owner != ""
	targetCell := r.lookupCell(target)
	var authority *replicaCell
	var retained *replicaCell
	if !known || targetRecord.Owner == source {
		for _, route := range packet.Forwards {
			from := r.canonicalResource(route.From)
			record := r.directory.Records[from.key()]
			if from != route.From && record.Owner == r.id {
				if candidate := r.lookupCell(from); retained != nil && retained != candidate {
					r.mu.Unlock()
					return fmt.Errorf("request forwarding crosses retained shard authorities")
				} else {
					retained = candidate
				}
			}
			if record.Owner == source {
				authority = r.lookupCell(from)
				break
			}
		}
	}
	r.mu.Unlock()
	if known && authority == nil {
		return nil // an old request cannot reverse an already learned successor
	}
	if authority == nil {
		if retained != nil {
			// A former owner can request a private checkpoint UUID after its
			// predecessor has already advanced here. Its known historical edge
			// identifies our current authority; the request cannot reverse it.
			for _, route := range packet.Forwards {
				if cell := r.lookupCell(route.From); cell != nil && cell != retained {
					return fmt.Errorf("request forwarding crosses shard authorities")
				}
			}
			r.forwardResource(packet.Resource, *retained.resource.Load())
			return nil
		}
		return fmt.Errorf("request forwarding from non-owner: %s table %s, routes %v, canonical %v", packet.Resource.key(), packet.Resource.Table, packet.Forwards, target)
	}
	for _, route := range packet.Forwards {
		if cell := r.lookupCell(route.From); cell != nil && cell != authority && cell != targetCell {
			return fmt.Errorf("request forwarding crosses shard authorities")
		}
	}
	for _, route := range packet.Forwards {
		r.forwardResource(route.From, route.To)
	}
	return nil
}

// Revocation must follow the same native UUID edges as data installation. A
// reader may still hold a predecessor when its owner rebuilds before the next
// write. Only its recorded owner at that epoch may connect those identities.
func (r *replicationManager) acceptRevocationRoutes(source string, packet mosiPacket) error {
	if len(packet.Forwards) == 0 {
		return nil
	}
	var authority *replicaCell
	for _, route := range packet.Forwards {
		if !route.From.valid() || route.From.Shard == "" || route.From.Database != packet.Resource.Database || route.From.Table != packet.Resource.Table || route.To != packet.Resource {
			return fmt.Errorf("invalid revocation forwarding")
		}
		if cell := r.lookupCell(route.From); cell != nil {
			if authority != nil && authority != cell {
				return fmt.Errorf("revocation crosses shard authorities")
			}
			authority = cell
		}
	}
	if r.cluster != nil {
		if authority == nil || authority.ownstate.Phase() == mosi.IO {
			// A restarted process has no predecessor permission to revoke.
			// Do not fabricate UUID edges or rights from an owner's hint; the
			// ordinary invalidation can acknowledge its already-invalid target.
			return nil
		}
		r.mu.Lock()
		record := r.directory.Records[r.resourceKey(*authority.resource.Load())]
		r.mu.Unlock()
		if record.Owner != source || packet.Epoch != record.Epoch {
			return fmt.Errorf("revocation forwarding from non-owner")
		}
	} else if r.master || source != "" {
		return fmt.Errorf("revocation forwarding from non-master")
	}
	for _, route := range packet.Forwards {
		r.forwardResource(route.From, route.To)
	}
	return nil
}
