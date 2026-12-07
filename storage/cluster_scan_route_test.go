/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"context"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/storage/mosi"
)

func TestClusterScanRouteKeepsItsCapturedRequestAcrossGrant(t *testing.T) {
	cluster := &nodeCluster{self: clusterMember{ID: "receiver"}}
	cluster.initializeManager()
	r := cluster.manager
	resource := mosiResource{Database: "route_snapshot", Table: "items", Shard: uuid.NewString()}
	cell := r.resourceCell(resource)
	cell.ownstate.Initialize(mosi.IO)
	r.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch = resource, "old-owner", "IO", 13
		return true
	})
	pending, action := cell.ownstate.Request(mosi.M)
	if action != mosi.Send {
		t.Fatal("fixture did not start a native write acquisition", action)
	}
	record, observed := cluster.report(resource)
	if record.State != "IO" || observed != mosi.MR {
		t.Fatal("report lost the pending publication's retained permission", record, observed)
	}
	// Complete the real native grant between the old report and the old second
	// Phase read. There is no scheduler timing or production test hook here.
	granted, err := cell.ownstate.Grant(pending.Flight().ID(), mosi.M, func() error {
		r.updateRecord(resource, func(current *replicaRecord) bool {
			current.Owner, current.State, current.Epoch = r.id, "M", 14
			return true
		})
		return nil
	})
	if !granted || err != nil || cell.ownstate.Phase() != mosi.M {
		t.Fatal("native grant did not finish", granted, err, cell.ownstate.Phase())
	}
	// This is the exact old guard, documenting its deterministic counterexample.
	oldWouldRedirect := !mosi.ParsePhase(record.State).Readable() && !cell.ownstate.Phase().Requested() &&
		record.Owner != "" && record.Owner != r.id && record.Owner != "coordinator" && record.Owner != "capacity-source"
	if !oldWouldRedirect {
		t.Fatal("fixture did not cross the old mixed-observation refusal")
	}
	publication := cell.ownstate.Snapshot()
	if redirect := remoteScanRedirectForReport(record, observed, r.id, "coordinator", "capacity-source"); redirect != nil {
		t.Fatal("completed local acquisition was bounced using its predecessor route", *redirect)
	}
	if cell.ownstate.Snapshot() != publication || record.Owner != "old-owner" || record.Epoch != 13 {
		t.Fatal("route decision changed native permission or the captured record")
	}
	fresh, permission := cluster.report(resource)
	if fresh.Owner != r.id || fresh.Epoch != 14 || fresh.State != "M" || permission != mosi.M {
		t.Fatal("fresh report did not expose the completed grant", fresh, permission)
	}
}

func TestClusterScanRoutePreservesNativeHandoffAndExclusions(t *testing.T) {
	for _, fixture := range []struct {
		name, owner, handoff, sender, acquireFrom, want string
		initial, request                                mosi.Phase
		pending, backend                                bool
	}{
		{name: "foreign cold owner", owner: "old-owner", want: "old-owner"},
		{name: "outgoing handoff", owner: "old-owner", handoff: "successor", want: "successor"},
		{name: "handoff to this receiver", owner: "old-owner", handoff: "receiver"},
		{name: "sender owns cold payload", owner: "old-owner", sender: "old-owner"},
		{name: "capacity source owns cold payload", owner: "old-owner", acquireFrom: "old-owner"},
		{name: "no known owner"},
		{name: "pending native write", owner: "old-owner", pending: true, request: mosi.M},
		{name: "pending native read", owner: "old-owner", pending: true, request: mosi.S},
		{name: "pending write retains S", owner: "old-owner", initial: mosi.S, pending: true, request: mosi.M},
		{name: "existing M", owner: "old-owner", initial: mosi.M},
		{name: "existing O", owner: "old-owner", initial: mosi.O},
		{name: "existing S", owner: "old-owner", initial: mosi.S},
		{name: "backend S", owner: "old-owner", backend: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			cluster := &nodeCluster{self: clusterMember{ID: "receiver"}}
			cluster.initializeManager()
			r := cluster.manager
			resource := mosiResource{Database: "route_controls", Table: "items", Shard: uuid.NewString()}
			cell := r.resourceCell(resource)
			cell.ownstate.Initialize(fixture.initial)
			if fixture.backend {
				cell.ownstate.RestoreBackend(mosi.S)
			}
			if fixture.pending {
				cell.ownstate.Request(fixture.request)
			}
			r.updateRecord(resource, func(record *replicaRecord) bool {
				record.Resource, record.Owner, record.Handoff, record.Epoch = resource, fixture.owner, fixture.handoff, 13
				return true
			})
			record, observed := cluster.report(resource)
			publication := cell.ownstate.Snapshot()
			redirect := remoteScanRedirectForReport(record, observed, r.id, fixture.sender, fixture.acquireFrom)
			if fixture.want == "" {
				if redirect != nil {
					t.Fatal("native admission exclusion became a redirect", *redirect)
				}
			} else if redirect == nil || *redirect != (clusterScanRedirect{Owner: fixture.want, Epoch: 13, Generation: resource.Shard}) {
				t.Fatal("redirect lost its actual handoff, epoch or generation", redirect)
			}
			if cell.ownstate.Snapshot() != publication {
				t.Fatal("routing changed native permission")
			}
		})
	}
}

func TestClusterScanReportWireStillReturnsOnlyTheRecord(t *testing.T) {
	cluster := &nodeCluster{self: clusterMember{ID: "receiver"}, databases: map[string]bool{"route_wire": true}}
	cluster.initializeManager()
	resource := mosiResource{Database: "route_wire", Table: "items", Shard: uuid.NewString()}
	cell := cluster.manager.resourceCell(resource)
	cell.ownstate.Initialize(mosi.IO)
	cell.ownstate.Request(mosi.M)
	cluster.manager.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch = resource, "old-owner", "IO", 13
		return true
	})
	want, observed := cluster.report(resource)
	if observed != mosi.MR {
		t.Fatal("fixture has no pending native request")
	}
	payload, err := marshalNode(resource)
	if err != nil {
		t.Fatal(err)
	}
	value, err := cluster.handle(nil, context.Background(), "coordinator", "cluster.report", payload)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := value.(replicaRecord)
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatal("control reply leaked local permission or changed its record", value)
	}
	encoded, err := marshalNode(got)
	if err != nil {
		t.Fatal(err)
	}
	var decoded replicaRecord
	if err := unmarshalNode(encoded, &decoded); err != nil || !reflect.DeepEqual(decoded, want) {
		t.Fatal("existing wire record roundtrip changed", decoded, err)
	}
}
