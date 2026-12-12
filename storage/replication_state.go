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
import "maps"
import "strings"
import "github.com/launix-de/memcp/storage/mosi"

type replicaRecord struct {
	Forwards       []shardForward                `json:"forwards,omitempty"`
	Handoff        string                        `json:"handoff,omitempty"`
	InitialClaimed bool                          `json:"initial_claimed,omitempty"`
	Epoch          uint64                        `json:"epoch"`
	State          string                        `json:"state"`
	Owner          string                        `json:"owner,omitempty"`
	Readers        map[string]bool               `json:"readers,omitempty"`
	Resource       mosiResource                  `json:"resource"`
	Content        string                        `json:"content,omitempty"`
	Requests       map[string]replicaRequestMark `json:"requests,omitempty"`
}

type replicaRequestMark struct {
	Boot      string `json:"boot,omitempty"` // RAM-only request-number domain; owned by the immutable directory entry
	Sequence  uint64 `json:"sequence"`
	Write     bool   `json:"write"`
	ID        string `json:"id,omitempty"`
	Completed bool   `json:"completed,omitempty"`
}

type replicaDirectory struct {
	Records     map[string]replicaRecord `json:"records"`
	Users       map[string]replicaAuth   `json:"users"`
	Retired     map[string]bool          `json:"retired"`
	Initialized map[string]bool          `json:"initialized,omitempty"`
	Sequence    uint64                   `json:"sequence,omitempty"`
}

// updateRecord publishes one immutable runtime directory entry. MOSI rights,
// ownership, epochs and request sequences are never written to a backend.
func (r *replicationManager) updateRecord(resource mosiResource, update func(*replicaRecord) bool) replicaRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	record := r.directory.Records[r.resourceKey(resource)]
	if record.State == "" {
		record.Resource, record.State = resource, "IO"
	}
	record.Readers, record.Requests = maps.Clone(record.Readers), maps.Clone(record.Requests)
	if update(&record) {
		record.Resource = r.canonicalResource(resource)
		r.directory.Records[r.resourceKey(resource)] = record
	}
	return record
}

func (r *replicationManager) storeConfig(entry replicaConfigEntry) error {
	if entry.Kind != "users" && entry.Kind != "retired" {
		return fmt.Errorf("not persistent replication configuration: %s", entry.Kind)
	}
	if entry.Kind == "users" && entry.Auth == nil {
		return fmt.Errorf("missing saved user proof")
	}
	r.configPublication.Lock()
	defer r.configPublication.Unlock()
	if r.config != nil {
		if err := r.writeConfigLocked(entry); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch entry.Kind {
	case "users":
		r.directory.Users[entry.Name] = *entry.Auth
	case "retired":
		r.directory.Retired[entry.Name] = entry.Value

	}
	return nil
}

// CONTRACT: a routing snapshot owns immutable (cell, target) bindings. Every
// exposed canonical target is registered in that same publication. Native cell
// identity is initialized before first publication and may advance only after
// the complete alias snapshot is visible. Discovery and transfer recipes
// must never consult a later mutable identity through an older map. Both UUID
// forwarding and schema renames publish here before advancing native identity.
// Publication owns all copying, outside read/row paths.
type replicaCellBinding struct {
	cell     *replicaCell
	resource *mosiResource
}

// publishCellsLocked runs under r.mu; target overrides only current.
func (r *replicationManager) publishCellsLocked(current *replicaCell, target *mosiResource) {
	snapshot := make(map[string]replicaCellBinding, len(r.cells))
	for name, cell := range r.cells {
		cell = cell.resolved()
		resource := cell.resource.Load()
		if cell == current {
			resource = target
		}
		r.cells[name] = cell
		snapshot[name] = replicaCellBinding{cell, resource}
	}
	r.cellSnapshot.Store(&snapshot)
	if current != nil {
		current.resource.Store(target)
	}
}

func (r *replicationManager) resourceCell(resource mosiResource) *replicaCell {
	name := resource.key()
	if snapshot := r.cellSnapshot.Load(); snapshot != nil {
		if c := (*snapshot)[name].cell; c != nil {
			return c.resolved()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cells[name]
	if c == nil {
		c = &replicaCell{engine: r}
		c.resource.Store(&resource)
		r.cells[name] = c
		r.publishCellsLocked(nil, nil)
	}
	return c
}

// canonicalResource follows the same UUID successor relation as shard.next.
// The immutable lookup snapshot contains only routing aliases, not payload
// references; old query owners alone retain old shard objects.
func (r *replicationManager) canonicalResource(resource mosiResource) mosiResource {
	if snapshot := r.cellSnapshot.Load(); snapshot != nil {
		if current := (*snapshot)[resource.key()].resource; current != nil {
			return *current
		}
	}
	return resource
}

func (r *replicationManager) resourceKey(resource mosiResource) string {
	return r.canonicalResource(resource).key()
}

type shardForward struct {
	From mosiResource `json:"from"`
	To   mosiResource `json:"to"`
}

// forwardResource publishes a UUID route at rebuild/import publication, outside
// row loops. The successor borrows the existing authority and pending flight;
// M/O and reader directories are never cloned into independent writers.
func (r *replicationManager) forwardResource(from, to mosiResource) {
	if from == to {
		return
	}
	if !from.valid() || !to.valid() || from.Shard == "" || to.Shard == "" || from.Database != to.Database {
		panic(fmt.Sprintf("invalid shard forwarding: %+v -> %+v", from, to))
	}
	cell := r.resourceCell(from)
	r.mu.Lock()
	defer r.mu.Unlock()
	cell = cell.resolved()
	to = r.canonicalResource(to)
	current := *cell.resource.Load()
	if current == to {
		return
	}
	if existing := r.cells[to.key()]; existing != nil && existing.resolved() != cell {
		existing = existing.resolved()
		// A newer revocation wins over an older granted reader. Comparing only
		// permission strength can resurrect S after an invalidation reached a
		// successor placeholder before its native UUID edge was learned.
		primary, other := cell, existing
		sourceEpoch := r.directory.Records[current.key()].Epoch
		targetEpoch := r.directory.Records[to.key()].Epoch
		if targetEpoch > sourceEpoch || targetEpoch == sourceEpoch &&
			(authorityRank(existing.ownstate.Phase()) > authorityRank(cell.ownstate.Phase()) || existing.ownstate.Phase().Requested() && cell.ownstate.Phase().Requested()) {
			primary, other = existing, cell
		}
		if other.ownstate.Phase() == mosi.M && primary.ownstate.Phase() == mosi.M {
			panic("conflicting shard write authorities")
		}
		if shard := other.current.Load(); shard != nil {
			primary.current.CompareAndSwap(nil, shard)
		}
		if retired := other.retiredShards.Load(); retired != nil {
			for _, entry := range *retired {
				primary.retainShard(entry.Value())
			}
		}
		other.forwardingDone()
		other.forward.Store(primary)
		close(other.forwardDone)
		cell = primary
	}
	r.cells[to.key()] = cell

	if record, exists := r.directory.Records[current.key()]; exists {
		record.Resource = to
		if target, present := r.directory.Records[to.key()]; present {
			requests := maps.Clone(target.Requests)
			if requests == nil {
				requests = make(map[string]replicaRequestMark)
			}
			for peer, request := range record.Requests {
				previous, exists := requests[peer]
				// Request numbers are ordered only within one process incarnation.
				// A forwarded stale mark must not erase the live process's replay
				// suppression merely because its predecessor had a larger number.
				if !exists || previous.Boot == request.Boot && previous.Sequence < request.Sequence ||
					previous.Boot != request.Boot && r.cluster != nil && r.cluster.requestIncarnation(peer, request.Boot) {
					requests[peer] = request
				}
			}
			if target.Epoch > record.Epoch {
				record = target
			}
			record.Requests = requests
		}
		r.directory.Records[to.key()] = record
		delete(r.directory.Records, current.key())
	}
	if owner := r.confirmed[current.key()]; owner != "" {
		r.confirmed[to.key()] = owner
		delete(r.confirmed, current.key())
	}
	for _, claims := range r.initialClaims {
		if claims[current.key()] {
			claims[to.key()] = true
			delete(claims, current.key())
		}
	}
	if reports := r.recoveryReports[current.key()]; reports != nil {
		r.recoveryReports[to.key()] = reports
		delete(r.recoveryReports, current.key())
	}
	if backup, exists := r.backups[current.key()]; exists {
		r.backups[to.key()] = backup
		delete(r.backups, current.key())
	}
	r.publishCellsLocked(cell, &to)
}

// routes are captured with an outgoing transfer. They name actual old/new UUIDs
// so a peer can resolve a pre-rebuild stub without another logical identity.
func (r *replicationManager) shardRoutes(resource mosiResource) []shardForward {
	var routes []shardForward
	if snapshot := r.cellSnapshot.Load(); snapshot != nil {
		bound := (*snapshot)[resource.key()].resource
		for key, binding := range *snapshot {
			to := binding.resource
			if to.Database != resource.Database || to.Shard == "" || key == to.key() {
				continue
			}
			if resource.Shard != "" {
				if bound == nil || *to != *bound {
					continue
				}
			}
			from := *to
			from.Shard = strings.TrimPrefix(key, to.Database+"/")
			routes = append(routes, shardForward{from, *to})
		}
	}
	return routes
}

var errObsoleteReplicaBackup = fmt.Errorf("obsolete replica backup epoch")

// Incoming transfers may introduce a rebuild successor before its column bytes.
// Only the authenticated current modifier may redirect a known resource. The
// wire request keeps its original UUID so in-flight ACK matching stays exact.
func (r *replicationManager) validateForwards(source string, packet mosiPacket) error {
	if len(packet.Forwards) == 0 {
		return nil
	}
	for _, route := range packet.Forwards {
		if !route.From.valid() || !route.To.valid() || route.From.Shard == "" || route.To.Shard == "" || route.From.Database != packet.Resource.Database || route.From.Table != packet.Resource.Table || route.To.Database != packet.Resource.Database || route.To.Table != packet.Resource.Table || route.To.Shard != packet.Content {
			return fmt.Errorf("invalid transfer forwarding for %s table %s content %s: %v", packet.Resource.key(), packet.Resource.Table, packet.Content, route)
		}
	}
	// Cluster references validate their pending flight/owner in installReference;
	// trusted peer routing may legitimately arrive from a newer owner than our
	// URI hint. Replica clients instead need the current directory's proof.
	if r.cluster == nil && r.master {
		if value, expected := r.steps.Load(packet.ID); expected {
			if !value.(*replicaStep).matches(source, packet) {
				return fmt.Errorf("unexpected forwarding source")
			}
		} else if r.cluster == nil {
			if err := r.authorizePacket(packet); err != nil {
				return err
			}
		}
		r.restoreResourceRoutes(packet.Resource)
		// A receiver can know the current UUID without retaining every older
		// alias. The current resource's owner/epoch is the same authority proof
		// used for an ordinary transfer; historical routes are an alternative.
		current := r.transferOwnerRecord(source, packet)
		if _, solicited := r.steps.Load(packet.ID); !solicited && packet.Epoch < current.Epoch {
			// Syntax and client authorization were checked above. An immutable
			// background copy may outlive its owner's handover; it supplies no
			// authority and must be consumed without publishing its old routes.
			return errObsoleteReplicaBackup
		}
		if current.Owner != source || current.Epoch != packet.Epoch {
			return fmt.Errorf("forwarding from non-owner for %s table %s (epoch %d, directory epoch %d, routes %v)", packet.Resource.key(), packet.Resource.Table, packet.Epoch, current.Epoch, packet.Forwards)
		}
	} else if r.cluster == nil && source != "" {
		return fmt.Errorf("forwarding from non-master")
	}
	return nil
}

// After forwarding syntax has been validated, either the current UUID or an
// advertised predecessor proves ownership. Keep these checks inert: native
// catalog routes cannot publish until their declarations have been admitted.
func (r *replicationManager) transferOwnerRecord(source string, packet mosiPacket) replicaRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.directory.Records[r.resourceKey(packet.Resource)]
	if current.Owner == source && current.Epoch == packet.Epoch {
		return current
	}
	for _, route := range packet.Forwards {
		record := r.directory.Records[r.resourceKey(route.From)]
		if record.Owner == source && record.Epoch == packet.Epoch {
			return record
		}
	}
	return current
}

func authorityRank(phase mosi.Phase) int {
	switch phase {
	case mosi.M:
		return 4
	case mosi.O:
		return 3
	case mosi.S:
		return 2
	}
	if phase.Requested() {
		return 1
	}
	return 0
}

func (r *replicationManager) shardResource(shard *storageShard) mosiResource {
	return shard.replicationResource()
}
func (r *replicationManager) lookupCell(resource mosiResource) *replicaCell {
	if snapshot := r.cellSnapshot.Load(); snapshot != nil {
		if cell := (*snapshot)[resource.key()].cell; cell != nil {
			return cell.resolved()
		}
	}
	return nil
}

// UUID edges are native topology, not restored permissions. Loading them before
// peer reports prevents a stale stub from reversing a newer durable rebuild.
func (r *replicationManager) restoreTableRoutes(table *table) {
	if table == nil || table.schema == nil || table.schemaTopology.Load() == nil {
		return
	}
	table.replicaRoutes.Do(func() {
		if topology := table.schemaTopology.Load(); topology != nil {
			for from, to := range topology.forwards {
				r.forwardResource(mosiResource{Database: table.schema.Name, Table: table.Name, Shard: from}, mosiResource{Database: table.schema.Name, Table: table.Name, Shard: to})
			}
		}
	})
}
func (r *replicationManager) restoreResourceRoutes(resource mosiResource) {
	// Schema and fixed catalog identities exist before runtime tables can be
	// loaded. Asking for Go table routes here would recursively load the very
	// catalog shard whose authority is being acquired.
	if resource.Shard == "" || isCatalogResource(resource) {
		return
	}
	if db := databases.Get(resource.Database); db != nil {
		db.ensureLoaded()
		if table := db.loadCatalogTable(resource.Table); table != nil {
			r.restoreTableRoutes(table)
		}
	}
}
