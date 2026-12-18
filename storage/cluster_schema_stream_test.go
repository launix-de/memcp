/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/storage/mosi"
)

// A restarted receiver must initialize from the authenticated captured schema,
// not recursively enter cold backend loading while holding its schema flight.
type clusterStreamColdPersistence struct{ PersistenceEngine }

func (clusterStreamColdPersistence) ReadSchema() []byte {
	panic("cold schema stream unexpectedly entered backend schema loading")
}

type clusterSchemaStreamFixture struct {
	source, receiver *nodeCluster
	out, back        *mosiPeer
	original, cold   *database
	header           mosiPacket
	cell             *replicaCell
	ctx              context.Context
	cancel           context.CancelFunc
	done             chan error
}

func newClusterSchemaStreamFixture(t *testing.T, original *database, wanted mosi.Phase) *clusterSchemaStreamFixture {
	t.Helper()
	makeNode := func() *nodeCluster {
		node := &nodeCluster{self: clusterMember{ID: "memcp://" + uuid.NewString(), Boot: uuid.NewString()}}
		node.initializeManager()
		return node
	}
	f := &clusterSchemaStreamFixture{source: makeNode(), receiver: makeNode(), original: original,
		out:  &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})},
		back: &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}}
	f.source.view.Store(&clusterView{links: []*clusterLink{{member: f.receiver.self, peer: f.out}}})
	f.receiver.view.Store(&clusterView{links: []*clusterLink{{member: f.source.self, peer: f.back}}})
	resource := mosiResource{Database: original.Name}
	f.source.manager.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch = resource, f.source.self.ID, "M", 4
		return true
	})
	sourceCell := f.source.manager.resourceCell(resource)
	sourceCell.ownstate.Establish(mosi.M)
	sourceCell.clusterstate.Establish(mosi.M)
	f.receiver.manager.updateRecord(resource, func(record *replicaRecord) bool {
		record.Resource, record.Owner, record.State, record.Epoch = resource, f.source.self.ID, "IO", 4
		return true
	})
	f.cell = f.receiver.manager.resourceCell(resource)
	f.cell.ownstate.Establish(mosi.IO)
	f.cell.clusterstate.Establish(mosi.IO)
	pending, _ := f.cell.ownstate.Request(wanted)
	owner := f.source.self.ID
	if wanted == mosi.M {
		owner = f.receiver.self.ID
	}
	f.header = mosiPacket{ID: pending.Flight().ID(), Resource: resource, State: wanted.String(), Owner: owner, Epoch: 4}
	f.ctx, f.cancel = context.WithTimeout(context.Background(), 5*time.Second)
	f.done = make(chan error, 1)
	t.Cleanup(func() {
		f.cancel()
		close(f.out.done)
		close(f.back.done)
		if f.done != nil {
			select {
			case <-f.done:
			case <-time.After(time.Second):
				t.Error("schema sender did not join after cancellation")
			}
		}
		f.receiver.manager.abortImports(f.source.self.ID)
		f.cell.ownstate.Fail(f.header.ID, context.Canceled, wanted)
		if f.cold != nil {
			f.cold.closeTransactionLog()
		}
		databases.Set(original.Name, original)
		publishCatalogShards(original.Name, &original.catalog.live)
	})
	return f
}

func (f *clusterSchemaStreamFixture) packet(t *testing.T, peer *mosiPeer) mosiPacket {
	t.Helper()
	message, err := peer.outgoing.next(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if message.Channel != "mosi" {
		t.Fatal("unexpected schema transfer channel")
	}
	packet, err := decodeMosiPacket(message.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return *packet
}

// Capture all actual encoded network packets before simulating the receiving
// node's separate cold runtime directory. The sender then waits for the real ACK.
func (f *clusterSchemaStreamFixture) capture(t *testing.T) []mosiPacket {
	t.Helper()
	go func() {
		f.done <- f.source.manager.transmitResource(f.ctx, f.receiver.self.ID, f.header)
		close(f.done)
	}()
	packets := []mosiPacket{}
	for {
		packet := f.packet(t, f.out)
		packets = append(packets, packet)
		if len(packets) == 1 && (packet.Kind != "begin" || packet.Content == "") {
			t.Fatal("shared schema was sent as a cold local reference instead of captured content")
		}
		if packet.Kind == "end" {
			break
		}
	}
	f.cold = newDatabase()
	f.cold.Name, f.cold.persistence, f.cold.srState = f.original.Name, clusterStreamColdPersistence{f.original.persistence}, COLD
	databases.Set(f.original.Name, f.cold)
	return packets
}

func TestClusterSchemaStreamInstallsColdAndRestartedReceiverBeforeGrant(t *testing.T) {
	base, _ := createDurabilityTestTable(t, "cluster-schema-stream-restart", 1)
	for _, wanted := range []mosi.Phase{mosi.S, mosi.M} {
		t.Run(wanted.String(), func(t *testing.T) {
			// Each round discards the previous node's runtime directory/boot and
			// reopens the same accepted shared backend as a cold restarted node.
			f := newClusterSchemaStreamFixture(t, base.schema, wanted)
			packets := f.capture(t)
			sawSchema := false
			for _, packet := range packets {
				if packet.Kind == "object" && packet.ObjectKind == "schema" {
					sawSchema = true
				}
				if packet.Kind == "end" {
					if !sawSchema || f.cold.srState != COLD || len(f.cold.tables.GetAll()) != 0 || f.cell.ownstate.Phase().Readable() {
						t.Fatal("schema metadata or permission was published before complete content")
					}
				}
				if err := f.receiver.manager.receivePacket(f.source.self.ID, &packet); err != nil {
					t.Fatal(err)
				}
			}
			loaded := f.cold.tables.Get(base.Name)
			if loaded == nil || loaded.RuntimeIdentity != base.RuntimeIdentity || len(loaded.Columns) != len(base.Columns) ||
				loaded.Columns[0].Name != "id" || loaded.Columns[1].Name != "payload" {
				t.Fatal("schema grant did not install the captured native declarations")
			}
			if f.cell.ownstate.Phase() != wanted || f.cell.clusterstate.Phase() != wanted {
				t.Fatal("complete schema failed to publish matching local/outward permission")
			}
			for i, original := range f.original.catalog.live {
				got := f.cold.catalog.live[i]
				if got == nil || got == original || got.replicationResource() != original.replicationResource() {
					t.Fatalf("receiver replaced the catalog identity for %s", catalogRelations[i].name)
				}
				cell := f.receiver.manager.lookupCell(got.replicationResource())
				if cell == nil || got.coherence.Load() != cell || cell.ownstate.Phase().Readable() || cell.clusterstate.Phase().Readable() {
					t.Fatalf("schema grant must bind %s without granting shard rights", catalogRelations[i].name)
				}
			}
			ack := f.packet(t, f.back)
			if ack.Kind != "ack" || ack.Content != packets[0].Content || ack.Epoch != f.header.Epoch {
				t.Fatal("schema ACK did not bind the captured generation")
			}
			wrong := ack
			wrong.Epoch++
			if err := f.source.manager.receivePacket(f.receiver.self.ID, &wrong); err == nil {
				t.Fatal("wrong-epoch ACK completed schema transfer")
			}
			select {
			case <-f.done:
				t.Fatal("mismatched ACK released schema sender")
			default:
			}
			if err := f.source.manager.receivePacket(f.receiver.self.ID, &ack); err != nil {
				t.Fatal(err)
			}
			if err := <-f.done; err != nil {
				t.Fatal(err)
			}
			if _, pending := f.source.manager.steps.Load(f.header.ID); pending {
				t.Fatal("completed schema stream retained its operation")
			}
		})
	}
}

func TestClusterSchemaStreamRejectsIncompleteOrChangedAuthority(t *testing.T) {
	for _, kind := range []string{"stale-epoch", "changed-header", "wrong-digest", "truncated-object"} {
		t.Run(kind, func(t *testing.T) {
			base, _ := createDurabilityTestTable(t, "cluster-schema-stream-"+kind, 0)
			f := newClusterSchemaStreamFixture(t, base.schema, mosi.S)
			packets := f.capture(t)
			var failure error
			changed := false
			for _, packet := range packets {
				switch kind {
				case "stale-epoch":
					packet.Epoch--
				case "changed-header":
					if packet.Kind == "chunk" {
						packet.Epoch++
						changed = true
					}
				case "wrong-digest":
					packet.Content = strings.Repeat("0", 64)
				case "truncated-object":
					if packet.Kind == "object_end" && packet.ObjectKind == "schema" {
						changed = true
						continue
					}
				}
				failure = f.receiver.manager.receivePacket(f.source.self.ID, &packet)
				if failure != nil {
					break
				}
			}
			want := map[string]string{
				"stale-epoch": "stale shared reference", "changed-header": "transfer header changed",
				"wrong-digest": "shared schema changed", "truncated-object": "incomplete resource transfer",
			}[kind]
			if failure == nil || !strings.Contains(failure.Error(), want) || (kind == "changed-header" || kind == "truncated-object") && !changed {
				t.Fatalf("malformed schema stream did not reach %s: %v", want, failure)
			}
			if f.cell.ownstate.Phase().Readable() || f.cold.srState != COLD || len(f.cold.tables.GetAll()) != 0 {
				t.Fatal("rejected schema stream published metadata or a grant")
			}
			f.receiver.manager.abortImports(f.source.self.ID)
			if _, retained := f.receiver.manager.imports.Load(f.source.self.ID + "/" + f.header.ID); retained {
				t.Fatal("aborted schema transfer retained its staging owner")
			}
			select {
			case <-f.back.outgoing.ready:
				t.Fatal("rejected schema stream produced an acknowledgement")
			default:
			}
			f.cancel()
			if err := <-f.done; err == nil {
				t.Fatalf("%s: sender completed without a matching ACK", kind)
			}
		})
	}
}

func TestClusterSchemaDirectoryRequiresDistinctCompletePartitions(t *testing.T) {
	ids := make(map[string]uuid.UUID)
	for _, relation := range catalogRelations {
		ids[relation.name] = uuid.New()
	}
	first, second := catalogRelations[0].name, catalogRelations[1].name
	check := func(want bool) {
		t.Helper()
		wire := marshalCatalogValue(map[string]any{"live_catalog_shards": ids, "name": "tenant"})
		doc, got, err := clusterCatalogDirectory(wire)
		if (err == nil) != want {
			t.Fatalf("expected valid=%v, got %v", want, err)
		}
		if !want {
			return
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(doc, &fields) != nil || len(fields) != 1 || string(fields["name"]) != `"tenant"` {
			t.Fatalf("transport identities leaked into declaration: %s", doc)
		}
		for i, relation := range catalogRelations {
			if got[i] != ids[relation.name] {
				t.Fatalf("wrong input for %s", relation.name)
			}
		}
	}
	check(true)
	ids[first] = ids[second]
	check(false)
	ids[first] = uuid.Nil
	check(false)
	delete(ids, first)
	check(false)
	ids["foreign"] = uuid.New()
	check(false)
}

func TestClusterSchemaDirectoryUsesPublishedSuccessor(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "cluster-schema-catalog-successor", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.cluster = &nodeCluster{manager: r, self: clusterMember{ID: r.id}}
	r.schemaShards(db, r.id, true)
	before := db.catalog.live[catalogColumns]
	after := newCatalogShard(db, catalogColumns, nil)
	if err := r.replaceCatalogShard(before.replicationResource(), before, after); err != nil {
		t.Fatal(err)
	}
	if before.uuid == after.uuid || db.catalog.live[catalogColumns] != before {
		t.Fatal("expected a physical successor independent of the local declaration")
	}
	_, ids, err := clusterCatalogDirectory(r.schemaTransferData(db))
	if err != nil || ids[catalogColumns] != after.uuid {
		t.Fatalf("schema stream did not follow the published catalog generation: %v", err)
	}
}
