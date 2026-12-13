/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "fmt"
import "sort"
import "strings"
import "context"
import "github.com/launix-de/memcp/storage/mosi"

// Location is routing metadata in the existing MOSI resource directory. It is
// never a grant, a proof that backup files are current, or a second directory.
// Schema transfers carry bounded batches before installing their reference.
type clusterSchemaLocations struct {
	Header  mosiPacket      `json:"header"`
	Entries []replicaRecord `json:"entries"`
	After   string          `json:"after,omitempty"`
}

func locationRecord(record replicaRecord) replicaRecord {
	return replicaRecord{Resource: record.Resource, Owner: record.Owner, Epoch: record.Epoch, Content: record.Content}
}

// Native UUID aliases can outlive the schema checkpoint which first named
// them. Carry their current routing owner too, without creating another grant
// or copying the cell's permission/readers. Historical requests still resolve
// their exact generation at the real shard owner.
func (cluster *nodeCluster) schemaLocations(database, after string) []replicaRecord {
	r := cluster.manager
	r.mu.Lock()
	entries := make(map[string]replicaRecord)
	for key, record := range r.directory.Records {
		if record.Resource.Database == database && record.Resource.Shard != "" && record.Owner != "" && key > after {
			entries[key] = locationRecord(record)
		}
	}
	if snapshot := r.cellSnapshot.Load(); snapshot != nil {
		for key, binding := range *snapshot {
			if !strings.HasPrefix(key, database+"/") || key <= after {
				continue
			}
			resource := binding.resource
			if resource == nil {
				continue
			}
			record := r.directory.Records[resource.key()]
			if record.Owner != "" {
				record = locationRecord(record)
				record.Resource.Shard = strings.TrimPrefix(key, database+"/")
				entries[key] = record
			}
		}
	}
	r.mu.Unlock()
	result := make([]replicaRecord, 0, len(entries))
	for _, entry := range entries {
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Resource.key() < result[j].Resource.key() })
	return result
}

// The schema handover's directory ownership serializes this snapshot with
// incoming location updates. Resource rights remain with their native cells.
func (cluster *nodeCluster) transferSchemaLocations(ctx context.Context, target string, header mosiPacket) error {
	for _, resource := range cluster.bootstrapResources {
		if resource.Database == header.Resource.Database {
			cluster.bootstrapCell(resource)
		}
	}
	entries := cluster.schemaLocations(header.Resource.Database, "")
	peer := cluster.peer(target)
	if peer == nil {
		return fmt.Errorf(mosi.NetworkError)
	}
	for start := 0; start < len(entries); start += 64 {
		end := min(start+64, len(entries))
		request := clusterSchemaLocations{Header: header, Entries: entries[start:end]}
		if err := cluster.service.control(ctx, peer, "cluster.schema_locations", request, nil, true); err != nil {
			return err
		}
	}
	return nil
}

// A restarted schema owner recovers its RAM directory from the same live
// participants which prove its native authority. This is schema discovery,
// once per recovery, never a broadcast for each cold shard. Entries restore
// routes only; even a reported owner cannot grant backend permission here.
func (cluster *nodeCluster) recoverSchemaLocations(ctx context.Context, database string, links []*clusterLink) error {
	for _, link := range links {
		request := clusterSchemaLocations{Header: mosiPacket{Resource: mosiResource{Database: database}}}
		for {
			var page clusterSchemaLocations
			if err := cluster.service.control(ctx, link.peer, "cluster.schema_locations", request, &page, true); err != nil {
				return err
			}
			if page.Header.Resource != request.Header.Resource || len(page.Entries) > 64 {
				return fmt.Errorf("invalid schema location recovery")
			}
			for _, entry := range page.Entries {
				if !entry.Resource.valid() || entry.Resource.Database != database || entry.Resource.Shard == "" || entry.Resource.key() <= request.After || entry.Owner == "" || entry.Epoch == 0 {
					return fmt.Errorf("invalid recovered shard location")
				}
				cluster.installLocationHint(entry)
			}
			if len(page.Entries) < 64 {
				break
			}
			request.After = page.Entries[len(page.Entries)-1].Resource.key()
		}
	}
	return nil
}

func (cluster *nodeCluster) installSchemaLocations(source string, request clusterSchemaLocations) error {
	if !request.Header.Resource.valid() || request.Header.Resource.Shard != "" || !cluster.databases[request.Header.Resource.Database] || len(request.Entries) > 64 {
		return fmt.Errorf("invalid schema locations")
	}
	schema := cluster.manager.resourceCell(request.Header.Resource)
	schema.acquire.Lock()
	defer schema.acquire.Unlock()
	cluster.manager.mu.Lock()
	record := cluster.manager.directory.Records[request.Header.Resource.Database]
	cluster.manager.mu.Unlock()
	if _, err := cluster.referenceSource(source, request.Header, schema, record); err != nil {
		return err
	}
	for _, entry := range request.Entries {
		if !entry.Resource.valid() || entry.Resource.Shard == "" || entry.Resource.Database != request.Header.Resource.Database || entry.Owner == "" || entry.Epoch == 0 {
			return fmt.Errorf("invalid shard location")
		}
	}
	for _, entry := range request.Entries {
		cluster.installLocationHint(entry)
	}
	return nil
}

func (cluster *nodeCluster) installLocationHint(entry replicaRecord) {
	r := cluster.manager
	cell := r.resourceCell(entry.Resource).resolved()
	cell.acquire.Lock()
	defer cell.acquire.Unlock()
	r.updateRecord(entry.Resource, func(current *replicaRecord) bool {
		// Hints must never replace native grants, an active acquisition, or a newer
		// handover. Only the authoritative native path publishes local permissions.
		phase := cell.ownstate.Phase()
		if phase != mosi.IO || current.Epoch > entry.Epoch || current.Epoch == entry.Epoch && current.Owner != "" && current.Owner != entry.Owner {
			return false
		}
		if entry.Epoch > current.Epoch {
			// This accepted successor supersedes the earlier outgoing handover.
			// Retaining its route would pair the new epoch with an old recipient.
			current.Handoff = ""
		}
		current.Owner, current.Epoch, current.Content = entry.Owner, entry.Epoch, entry.Content
		return true
	})
}

// A rebuild changes physical UUIDs without moving the shard owner. A cold
// directory miss may consume the existing schema checkpoint's forwarding edges;
// this changes identity routing only, never MOSI permission or backend freshness.
func (cluster *nodeCluster) shardLocation(resource mosiResource) (replicaRecord, error) {
	r := cluster.manager
	lookup := func() replicaRecord {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.directory.Records[r.resourceKey(resource)]
	}
	entry := lookup()
	if entry.Owner == "" {
		db := GetDatabase(resource.Database)
		if db == nil {
			return entry, fmt.Errorf("unknown location schema")
		}
		access := db.GetRead(nil)
		defer access.Release()
		if err := r.restoreSchemaRoutes(db.persistence.ReadSchema()); err != nil {
			return entry, err
		}
		entry = lookup()
	}
	if entry.Owner == "" {
		return entry, fmt.Errorf("schema owner has no shard location")
	}
	return locationRecord(entry), nil
}

func (cluster *nodeCluster) locateViaSchema(ctx context.Context, resource mosiResource) (string, error) {
	schemaOwner, err := cluster.locate(ctx, mosiResource{Database: resource.Database})
	if err != nil {
		return "", err
	}
	var record replicaRecord
	if schemaOwner == cluster.self.ID {
		record, err = cluster.shardLocation(resource)
		if err != nil {
			return "", err
		}
	} else {
		peer := cluster.peer(schemaOwner)
		if peer == nil {
			return "", fmt.Errorf(mosi.NetworkError)
		}
		if err := cluster.service.control(ctx, peer, "cluster.location", resource, &record, true); err != nil {
			return "", err
		}
		if !record.Resource.valid() || record.Resource.Database != resource.Database || record.Resource.Table != resource.Table || record.Owner == "" {
			return "", fmt.Errorf("invalid schema owner location")
		}
		cluster.installLocationHint(record)
	}
	// The hint may have lost to a newer native owner or an active acquisition.
	// Route through the accepted publication, never the rejected wire value.
	record, _ = cluster.report(record.Resource)
	if record.Resource != resource {
		// A direct lookup can return a rebuild successor. Retain the accepted
		// URI/epoch for the requested alias too; otherwise the next owner group
		// repeats its stale route despite a successful admission. This is only
		// a location hint, never UUID forwarding or a native permission grant.
		alias := locationRecord(record)
		alias.Resource = resource
		if record.State == "M" || record.State == "O" {
			alias.Owner = cluster.self.ID
		}
		if alias.Owner != "" {
			cluster.installLocationHint(alias)
		}
	}
	if record.State == "M" || record.State == "O" {
		return cluster.self.ID, nil
	}
	if record.Handoff != "" {
		return record.Handoff, nil
	}
	if record.Owner == cluster.self.ID {
		cell := cluster.manager.resourceCell(record.Resource)
		if cell.ownstate.Phase() == mosi.IO {
			if cell.ownstate.Initialized() {
				return "", fmt.Errorf("local invalid state has no backend authority")
			}
			// A schema hint naming this restarted node is not a grant. Recover
			// its native owner and reader set before coordinating any write.
			return cluster.locate(ctx, record.Resource)
		}
	}
	return record.Owner, nil
}

// A shared schema can still name any pre-rebuild UUID. Publish those routes
// with the current UUID in one hint batch before waking the acquiring peer.
// These are locations only: aliases here do not merge cells or grant rights.
func (cluster *nodeCluster) locationUpdates(entry replicaRecord) []replicaRecord {
	entries := []replicaRecord{locationRecord(entry)}
	for _, route := range cluster.manager.shardRoutes(entry.Resource) {
		alias := locationRecord(entry)
		alias.Resource = route.From
		entries = append(entries, alias)
	}
	return entries
}

// Called after native handover has released its directory lock. The schema
// directory serializes registration against its own handover snapshot. A stale
// schema route forwards to its successor rather than recording at a former owner.
func (cluster *nodeCluster) registerLocations(ctx context.Context, entries []replicaRecord) error {
	database := entries[0].Resource.Database
	owner, err := cluster.locate(ctx, mosiResource{Database: database})
	if err != nil {
		return err
	}
	if owner != cluster.self.ID {
		peer := cluster.peer(owner)
		if peer == nil {
			return fmt.Errorf(mosi.NetworkError)
		}
		return cluster.service.control(ctx, peer, "cluster.location_update", entries, nil, true)
	}
	schema := cluster.manager.resourceCell(mosiResource{Database: database})
	releaseCoordination := schema.coordinate(ctx)
	cluster.manager.mu.Lock()
	currentOwner := cluster.manager.directory.Records[database].Owner
	cluster.manager.mu.Unlock()
	if currentOwner != cluster.self.ID {
		releaseCoordination()
		return cluster.registerLocations(ctx, entries)
	}
	defer releaseCoordination()
	for _, entry := range entries {
		cluster.installLocationHint(entry)
	}
	return nil
}

func (cluster *nodeCluster) coordinate(ctx context.Context, source string, packet mosiPacket) error {
	if source != cluster.self.ID {
		if _, err := cluster.ensurePeer(ctx, source); err != nil {
			return err
		}
	}
	before, _ := cluster.report(packet.Resource)
	if err := cluster.manager.coordinate(ctx, source, packet); err != nil {
		return err
	}
	if packet.Resource.Shard != "" {
		cluster.manager.mu.Lock()
		entry := cluster.manager.directory.Records[cluster.manager.resourceKey(packet.Resource)]
		cluster.manager.mu.Unlock()
		// A read grant changes native permissions, but keeps the same route.
		// Its caller may be installing the schema which owns the location
		// directory, so registering that unchanged route would wait on itself.
		if before.Owner == entry.Owner && before.Resource == entry.Resource && (before.Content == entry.Content || before.Content == "" && entry.Content == entry.Resource.Shard) {
			return nil
		}
		return cluster.registerLocations(ctx, cluster.locationUpdates(entry))
	}
	return nil
}

func (cluster *nodeCluster) handleLocations(ctx context.Context, source, method string, data []byte) (any, error) {
	if err := cluster.requireMember(source); err != nil {
		return nil, err
	}
	switch method {
	case "cluster.schema_locations":
		var request clusterSchemaLocations
		if err := unmarshalNode(data, &request); err != nil {
			return nil, err
		}
		if request.Header.ID == "" {
			resource := request.Header.Resource
			if !resource.valid() || resource.Shard != "" || !cluster.databases[resource.Database] {
				return nil, fmt.Errorf("invalid schema location inventory")
			}
			entries := cluster.schemaLocations(resource.Database, request.After)
			return clusterSchemaLocations{Header: request.Header, Entries: entries[:min(len(entries), 64)]}, nil
		}
		return nil, cluster.installSchemaLocations(source, request)
	case "cluster.location_update":
		var entries []replicaRecord
		if err := unmarshalNode(data, &entries); err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("empty shard location update")
		}
		for _, entry := range entries {
			if !entry.Resource.valid() || entry.Resource.Shard == "" || !cluster.databases[entry.Resource.Database] || entry.Resource.Database != entries[0].Resource.Database || entry.Owner == "" || entry.Epoch == 0 {
				return nil, fmt.Errorf("invalid shard location update")
			}
		}
		return nil, cluster.registerLocations(ctx, entries)
	case "cluster.location":
		var resource mosiResource
		if err := unmarshalNode(data, &resource); err != nil {
			return nil, err
		}
		if !resource.valid() || resource.Shard == "" || !cluster.databases[resource.Database] {
			return nil, fmt.Errorf("invalid shard location request")
		}
		// Schema discovery may broadcast. Per-shard routing consults exactly this
		// owner and, if needed, follows the existing resource-owner forwarding edge.
		owner, err := cluster.locate(ctx, mosiResource{Database: resource.Database})
		if err != nil {
			return nil, err
		}
		if owner != cluster.self.ID {
			peer := cluster.peer(owner)
			if peer == nil {
				return nil, fmt.Errorf(mosi.NetworkError)
			}
			var entry replicaRecord
			err := cluster.service.control(ctx, peer, method, resource, &entry, true)
			return entry, err
		}
		cluster.bootstrapCell(resource)
		return cluster.shardLocation(resource)
	}
	return nil, fmt.Errorf("unknown location method")
}
