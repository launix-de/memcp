/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/storage/mosi"
)

// A later authenticated schema location may arrive while the outgoing owner's
// old installation ACK is pending. Its old Handoff must not survive the new
// epoch, because both native coordination and scan routing prefer Handoff.
func TestClusterNewerSchemaLocationSupersedesEarlierHandoff(t *testing.T) {
	cluster := &nodeCluster{self: clusterMember{ID: "receiver"}, databases: map[string]bool{"location_handoff": true}}
	cluster.initializeManager()
	r := cluster.manager
	resource := mosiResource{Database: "location_handoff", Table: "items", Shard: uuid.NewString()}
	cell := r.resourceCell(resource)
	cell.ownstate.Initialize(mosi.IO)
	r.updateRecord(resource, func(record *replicaRecord) bool {
		record.Owner, record.Handoff, record.Epoch = r.id, "previous-recipient", 12
		record.State, record.Content = "IO", "previous-content"
		return true
	})
	before, observed := cluster.report(resource)
	oldRedirect := remoteScanRedirectForReport(before, observed, r.id, "coordinator", "capacity-source")
	if oldRedirect == nil || *oldRedirect != (clusterScanRedirect{Owner: "previous-recipient", Epoch: 12, Generation: resource.Shard}) {
		t.Fatal("fixture did not expose the earlier outgoing route", oldRedirect)
	}
	own, backend := cell.ownstate.Snapshot(), cell.clusterstate.Snapshot()
	schemaResource := mosiResource{Database: resource.Database}
	schema := r.resourceCell(schemaResource)
	r.updateRecord(schemaResource, func(record *replicaRecord) bool {
		record.Owner, record.Epoch = "schema-owner", 5
		return true
	})
	pending, action := schema.ownstate.Request(mosi.S)
	if action != mosi.Send {
		t.Fatal("fixture did not start schema acquisition", action)
	}
	schemaPublication := schema.ownstate.Snapshot()
	request := clusterSchemaLocations{
		Header:  mosiPacket{Resource: schemaResource, ID: pending.Flight().ID(), Epoch: 5},
		Entries: []replicaRecord{{Resource: resource, Owner: "current-owner", Epoch: 14, Content: resource.Shard}},
	}
	if err := cluster.installSchemaLocations("foreign", request); err == nil {
		t.Fatal("foreign schema source replaced the route")
	}
	unchanged, _ := cluster.report(resource)
	if !reflect.DeepEqual(unchanged, before) {
		t.Fatal("rejected location changed the complete record", unchanged, before)
	}
	if err := cluster.installSchemaLocations("schema-owner", request); err != nil {
		t.Fatal("authenticated successor location rejected", err)
	}
	want := before
	want.Owner, want.Handoff, want.Epoch, want.Content = "current-owner", "", 14, resource.Shard
	got, observed := cluster.report(resource)
	if !reflect.DeepEqual(got, want) || observed != mosi.IO {
		t.Fatal("newer location retained a predecessor route or changed authority", got, observed, want)
	}
	redirect := remoteScanRedirectForReport(got, observed, r.id, "coordinator", "capacity-source")
	if redirect == nil || *redirect != (clusterScanRedirect{Owner: "current-owner", Epoch: 14, Generation: resource.Shard}) {
		t.Fatal("scan did not follow the accepted successor epoch", redirect)
	}
	if cell.ownstate.Snapshot() != own || cell.clusterstate.Snapshot() != backend || schema.ownstate.Snapshot() != schemaPublication {
		t.Fatal("routing hint changed native permission or the schema acquisition")
	}
}

func TestClusterLocationHintPreservesNonSupersededHandoffAndPermissions(t *testing.T) {
	for _, fixture := range []struct {
		name, hintOwner, wantOwner, wantHandoff, wantContent string
		hintEpoch, wantEpoch                                 uint64
		initial, request                                     mosi.Phase
		pending                                              bool
	}{
		{name: "older location", hintOwner: "new-owner", hintEpoch: 11, wantOwner: "old-owner", wantHandoff: "recipient", wantEpoch: 12, wantContent: "old-content"},
		{name: "conflicting same epoch", hintOwner: "new-owner", hintEpoch: 12, wantOwner: "old-owner", wantHandoff: "recipient", wantEpoch: 12, wantContent: "old-content"},
		{name: "same owner same epoch", hintOwner: "old-owner", hintEpoch: 12, wantOwner: "old-owner", wantHandoff: "recipient", wantEpoch: 12, wantContent: "new-content"},
		{name: "native S", initial: mosi.S, hintOwner: "new-owner", hintEpoch: 14, wantOwner: "old-owner", wantHandoff: "", wantEpoch: 12, wantContent: "old-content"},
		{name: "native O", initial: mosi.O, hintOwner: "new-owner", hintEpoch: 14, wantOwner: "receiver", wantHandoff: "", wantEpoch: 12, wantContent: "old-content"},
		{name: "native M", initial: mosi.M, hintOwner: "new-owner", hintEpoch: 14, wantOwner: "receiver", wantHandoff: "", wantEpoch: 12, wantContent: "old-content"},
		{name: "pending read", pending: true, request: mosi.S, hintOwner: "new-owner", hintEpoch: 14, wantOwner: "old-owner", wantHandoff: "recipient", wantEpoch: 12, wantContent: "old-content"},
		{name: "pending write", pending: true, request: mosi.M, hintOwner: "new-owner", hintEpoch: 14, wantOwner: "old-owner", wantHandoff: "recipient", wantEpoch: 12, wantContent: "old-content"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			cluster := &nodeCluster{self: clusterMember{ID: "receiver"}}
			cluster.initializeManager()
			r := cluster.manager
			resource := mosiResource{Database: "location_controls", Table: "items", Shard: uuid.NewString()}
			cell := r.resourceCell(resource)
			cell.ownstate.Initialize(fixture.initial)
			if fixture.pending {
				_, action := cell.ownstate.Request(fixture.request)
				if action != mosi.Send {
					t.Fatal("fixture did not start native acquisition", action)
				}
			}
			initialOwner, initialHandoff := "old-owner", "recipient"
			if fixture.initial.Readable() {
				initialHandoff = ""
			}
			if fixture.initial == mosi.M || fixture.initial == mosi.O {
				initialOwner = r.id
			}
			r.updateRecord(resource, func(record *replicaRecord) bool {
				record.Owner, record.Handoff, record.Epoch = initialOwner, initialHandoff, 12
				record.State, record.Content = fixture.initial.String(), "old-content"
				return true
			})
			before := r.directory.Records[resource.key()]
			own, backend := cell.ownstate.Snapshot(), cell.clusterstate.Snapshot()
			cluster.installLocationHint(replicaRecord{Resource: resource, Owner: fixture.hintOwner, Epoch: fixture.hintEpoch, Content: "new-content"})
			want := before
			want.Owner, want.Handoff, want.Epoch, want.Content = fixture.wantOwner, fixture.wantHandoff, fixture.wantEpoch, fixture.wantContent
			got := r.directory.Records[resource.key()]
			if !reflect.DeepEqual(got, want) {
				t.Fatal("hint changed a protected record or discarded an active handoff", got, want)
			}
			if cell.ownstate.Snapshot() != own || cell.clusterstate.Snapshot() != backend {
				t.Fatal("location changed native permission")
			}
		})
	}
}
