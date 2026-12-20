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
import "time"
import "bytes"
import "context"
import "strings"
import "testing"
import "runtime"
import "reflect"
import "net/http"
import "compress/gzip"
import "encoding/json"
import "encoding/binary"
import "encoding/base64"
import "net/http/httptest"
import "github.com/google/uuid"
import "github.com/gorilla/websocket"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// Native MOSI completion persists its configuration using ordinary UNIQUE
// inserts. Force that configuration key to share the user's stripe; a pending
// acquisition must never retain that mutex while waiting for its own grant.
func TestReplicationUniqueAcquisitionAllowsCollidingConfigWrite(t *testing.T) {
	source := setupScanParallelTestTable(t, "treplica_unique_acquisition")
	source.Unique = []uniqueKey{{Id: "PRIMARY", Cols: []string{"id"}}}
	CreateDatabase("system_unique_acquisition", false)
	t.Cleanup(func() { databases.Remove("system_unique_acquisition") })
	config, _ := CreateTable(nil, "system_unique_acquisition", "config", Memory, false)
	for _, name := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, name, "TEXT", nil, nil)
	}
	config.Unique = []uniqueKey{{Id: "PRIMARY", Cols: []string{"node", "key"}}}
	r := &replicationManager{id: "replica-test", master: true, config: config, cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	r.ready.Store(true)
	r.resourceCell(mosiResource{Database: source.schema.Name}).ownstate.Initialize(mosi.M)
	cell := r.shardCell(source.ActiveShards()[0])
	publication, action := cell.ownstate.Request(mosi.M)
	if action != mosi.Send {
		t.Fatal("fixture did not request M")
	}
	rows := [][]scm.Scmer{{scm.NewInt(7)}}
	mask := source.guardUniqueWrites([]string{"id"}, rows, false, 0, nil, nil).mask
	var entry replicaConfigEntry
	var configGuard uniqueWriteGuard
	for key := 0; ; key++ {
		entry = replicaConfigEntry{Kind: "backup", Name: fmt.Sprint(key)}
		configGuard = config.guardUniqueWrites([]string{"node", "key"}, [][]scm.Scmer{{scm.NewString(r.id), scm.NewString(entry.Kind + "/" + entry.Name)}}, false, 0, nil, nil)
		if configGuard.mask.intersects(mask) {
			break
		}
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if failure := recover(); failure != nil {
				err = fmt.Errorf("%v", failure)
			}
			done <- err
		}()
		source.Insert([]string{"id"}, rows, nil, scm.NewNil(), false, nil)
	}()
	// Let the INSERT enter the pending native acquisition before its grant.
	time.Sleep(20 * time.Millisecond)
	accepted, err := cell.ownstate.Grant(publication.Flight().ID(), mosi.M, func() error {
		if !configGuard.tryLock() {
			return fmt.Errorf("pending MOSI acquisition retained the configuration stripe")
		}
		configGuard.release()
		return r.writeConfig(entry)
	})
	if !accepted || err != nil {
		t.Errorf("MOSI grant: accepted=%v, error=%v", accepted, err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("INSERT did not finish after its configuration-backed grant")
	}
	if source.CountExact() != 1 || config.CountExact() != 1 || cell.ownstate.Writing() {
		t.Fatal("grant lost its native insert, configuration entry or writer release")
	}
}

func TestReplicationOrderedScanRetainsColdPayloadThroughCallback(t *testing.T) {
	for _, name := range []string{"direct", "first", "multi", "recset", "batch", "direct-panic", "first-panic", "multi-panic", "recset-panic", "batch-panic"} {
		t.Run(name, func(t *testing.T) {
			path := strings.TrimSuffix(name, "-panic")
			failCallback := path != name
			tbl, _ := createDurabilityTestTable(t, "torderedcold", 4)
			RebuildTable(tbl, true, false, nil)
			shard := tbl.ActiveShards()[0]
			part := newRecSetShardFromSortedIDs(shard, 4, []uint32{0, 1, 2, 3})
			source := &recSet{table: tbl, shards: []recSetShard{part}, count: 4}
			var freed [numEvictableTypes]int64
			if !shardCleanup(shard, &freed) || shard.state() != COLD {
				t.Fatal("fixture did not become cold")
			}
			_, order := integerOrder(false)
			condition := scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) })
			callback := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				if shardCleanup(shard, &freed) {
					t.Error("evicted the shard while an ordered callback still owns its rows")
				}
				if failCallback {
					panic("ordered callback failed")
				}
				return scm.NewInt(args[0].Int() + args[1].Int())
			})
			schema := newScanAccessSchema(scanAccessConsumerScan, nil, -1)
			spec := scanOrderTableSpec{table: tbl, accessSchema: schema, condition: condition,
				sortcols: []scm.Scmer{scm.NewString("id")}, callbackCols: []string{"id"}, callback: callback,
				perTableOffset: -1, perTableLimit: -1}
			var got scm.Scmer
			var failure any
			func() {
				defer func() { failure = recover() }()
				switch path {
				case "multi":
					got = scanOrderMulti(nil, []scanOrderTableSpec{spec}, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 4, scm.NewInt(0), false, scm.NewNil())
				case "recset":
					got = source.scan_order(nil, schema, nil, nil, condition, spec.sortcols, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 4, spec.callbackCols, callback, scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
				case "batch":
					got = scanOrderBatchAccept(nil, spec, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[0] }), spec.sortcols, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 4, spec.callbackCols, callback, scm.NewInt(0), false, scm.NewNil())
				default:
					limit := 4
					if path == "first" {
						spec.sortcols = nil
						limit = 1
					}
					var dirs []func(...scm.Scmer) scm.Scmer
					if len(spec.sortcols) != 0 {
						dirs = []func(...scm.Scmer) scm.Scmer{order}
					}
					got = tbl.scan_order(nil, schema, nil, nil, condition, spec.sortcols, dirs, 0, 0, limit, spec.callbackCols, callback, scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
				}
			}()
			if failCallback {
				if fmt.Sprint(failure) != "ordered callback failed" {
					t.Fatalf("callback panic = %v", failure)
				}
			} else if failure != nil {
				t.Fatalf("ordered scan failed: %v", failure)
			}
			want := int64(10)
			if path == "first" {
				want = 1
			}
			if !failCallback && got.Int() != want {
				t.Fatalf("sum = %v, want %d", got, want)
			}
			if shard.cacheReaders.Load() != 0 {
				t.Fatal("ordered scan leaked its payload lease")
			}
			if !shardCleanup(shard, &freed) {
				t.Fatal("completed ordered scan still prevents eviction")
			}
		})
	}
}

func TestReplicationOrderedMutationRequiresWritePermission(t *testing.T) {
	for _, path := range []string{"first", "direct", "multi", "batch"} {
		t.Run(path, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "torderedrights", 3)
			r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
			r.resourceCell(mosiResource{Database: tbl.schema.Name}).ownstate.Initialize(mosi.M)
			shard := tbl.ActiveShards()[0]
			r.shardCell(shard).ownstate.Initialize(mosi.S)
			previous := replication.Swap(r)
			defer replication.Store(previous)
			called := false
			var failure any
			func() {
				defer func() { failure = recover() }()
				var sorts []scm.Scmer
				var dirs []func(...scm.Scmer) scm.Scmer
				if path != "first" {
					_, order := integerOrder(false)
					sorts, dirs = []scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{order}
				}
				callback := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					called = true
					scm.Apply(args[1])
					return args[0]
				})
				spec := scanOrderTableSpec{table: tbl, accessSchema: newScanAccessSchema(scanAccessConsumerScan, nil, -1), condition: trueCondition(), sortcols: sorts, callbackCols: []string{"$update"}, callback: callback, perTableOffset: -1, perTableLimit: -1}
				switch path {
				case "multi":
					scanOrderMulti(nil, []scanOrderTableSpec{spec}, dirs, 0, 0, 1, scm.NewInt(0), false, scm.NewNil())
				case "batch":
					scanOrderBatchAccept(nil, spec, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[0] }), sorts, dirs, 0, 0, 1, spec.callbackCols, callback, scm.NewInt(0), false, scm.NewNil())
				default:
					tbl.scan_order(nil, spec.accessSchema, nil, nil, spec.condition, sorts, dirs, 0, 0, 1, spec.callbackCols, callback, scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
				}
			}()
			if failure == nil || !strings.Contains(fmt.Sprint(failure), mosi.NetworkError) {
				t.Errorf("write without a reachable owner failed with %v, want %s", failure, mosi.NetworkError)
			}
			if called || shard.deletions.Count() != 0 {
				t.Error("ordered mutation ran without exclusive MOSI permission")
			}
		})
	}
}

func TestReplicationOrderedMutationDrainsNativeTransactionBeforeHandover(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "torderedtxrights", 3)
			r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
			r.resourceCell(mosiResource{Database: tbl.schema.Name}).ownstate.Initialize(mosi.M)
			shard := tbl.ActiveShards()[0]
			cell := r.shardCell(shard)
			cell.ownstate.Initialize(mosi.M)
			previous := replication.Swap(r)
			defer replication.Store(previous)
			tx := NewTxContext(mode)
			defer replicationLeave(tx)
			defer tx.Rollback()
			_, order := integerOrder(false)
			tbl.scan_order(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, trueCondition(),
				[]scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 1,
				[]string{"$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					if handover := cell.ownstate.TryHandover(cell.writesDrained, false); handover != nil {
						handover.Release()
						t.Error("ownership handover was admitted during the mutation callback")
					}
					scm.Apply(args[1])
					return args[0]
				}), scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
			if tx.IsVisible(shard, 0) {
				t.Fatal("transaction did not delete the first row")
			}
			if handover := cell.ownstate.TryHandover(cell.writesDrained, false); handover != nil {
				handover.Release()
				t.Fatal("native transaction did not defer ownership handover")
			}
			tx.Rollback()
			replicationLeave(tx)
			if shard.deletions.Count() != 0 {
				t.Fatal("rollback did not restore the ordered deletion")
			}
			handover := cell.ownstate.TryHandover(cell.writesDrained, false)
			if handover == nil {
				t.Fatal("completed transaction retained write admission")
			}
			handover.Release()
		})
	}
}

func TestReplicationOrderedRecSetKeepsHistoricalGeneration(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "torderedhistory", 3)
	RebuildTable(tbl, true, false, nil)
	original := tbl.ActiveShards()[0]
	part := newRecSetShardFromSortedIDs(original, 3, []uint32{0, 1, 2})
	source := &recSet{table: tbl, shards: []recSetShard{part}, count: 3}
	r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	cell := r.shardCell(original)
	replacement := original.rebuild(true)
	if replacement == original {
		t.Fatal("fixture did not produce a successor")
	}
	// A payload hint alone is not publication. Replace the native topology
	// before checking mutations against the retained historical physical IDs.
	if err := r.replaceShard(r.shardResource(original), original, replacement); err != nil {
		t.Fatal(err)
	}
	cell.ownstate.Initialize(mosi.IO)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	_, order := integerOrder(false)
	got := source.scan_order(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, trueCondition(),
		[]scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 3,
		[]string{"id"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewInt(args[0].Int() + args[1].Int()) }),
		scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
	if got.Int() != 6 || cell.ownstate.Phase() != mosi.IO {
		t.Fatalf("historical sum = %v, current rights = %v", got, cell.ownstate.Phase())
	}
	if original.cacheReaders.Load() != 0 {
		t.Fatal("historical ordered scan leaked its read capability")
	}
	// Acquiring current M must never reinterpret these historical physical IDs.
	cell.ownstate.Initialize(mosi.M)
	called := false
	var failure any
	func() {
		defer func() { failure = recover() }()
		source.scan_order(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, trueCondition(),
			[]scm.Scmer{scm.NewString("id")}, []func(...scm.Scmer) scm.Scmer{order}, 0, 0, 1,
			[]string{"$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				called = true
				return args[0]
			}),
			scm.NewInt(0), false, scm.NewNil(), nil, scm.NewNil(), nil)
	}()
	if called || !strings.Contains(fmt.Sprint(failure), "generation changed; retry statement") {
		t.Fatalf("historical mutation called = %v, failure = %v", called, failure)
	}
	handover := cell.ownstate.TryHandover(cell.writesDrained, false)
	if handover == nil {
		t.Fatal("content mismatch leaked its write capability")
	}
	handover.Release()
}

func TestMosiBinaryEnvelopeRoundTripAndLimits(t *testing.T) {
	for _, message := range []mosiMessage{
		{Channel: "authenticate", Payload: []byte{0, 255, 1}},
		{Channel: "19", Payload: []byte("(list 1 2)")},
		{Channel: "ä", Payload: nil},
		{Channel: strings.Repeat("x", 255), Payload: []byte("raw")},
	} {
		frame, err := encodeMosiMessage(message)
		if err != nil {
			t.Fatal(err)
		}
		want := append([]byte{byte(len(message.Channel))}, []byte(message.Channel)...)
		want = append(want, message.Payload...)
		if !bytes.Equal(frame, want) {
			t.Fatalf("unexpected transport metadata: %x", frame)
		}
		decoded, err := decodeMosiMessage(frame)
		if err != nil || decoded.Channel != message.Channel || !bytes.Equal(decoded.Payload, message.Payload) {
			t.Fatalf("changed delivery: %+v, %v", decoded, err)
		}
	}
	for _, frame := range [][]byte{nil, {0}, {4, 'a'}, make([]byte, mosiMaxMessageBytes+1)} {
		if _, err := decodeMosiMessage(frame); err == nil {
			t.Fatal("invalid frame accepted")
		}
	}
	for _, message := range []mosiMessage{{}, {Channel: strings.Repeat("x", 256)}, {Channel: "x", Payload: make([]byte, mosiMaxMessageBytes)}} {
		if _, err := encodeMosiMessage(message); err == nil {
			t.Fatal("invalid outgoing frame accepted")
		}
	}
	for _, packet := range []mosiPacket{{Kind: "grant", ID: "request", Epoch: 42, State: "M"}, {Kind: "chunk", Payload: bytes.Repeat([]byte{255, 0, 1}, 20000)}} {
		payload, err := encodeMosiPacket(packet)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeMosiPacket(payload)
		if err != nil || !reflect.DeepEqual(packet, *decoded) {
			t.Fatalf("MOSI payload changed: %+v, %v", decoded, err)
		}
		if packet.Kind == "chunk" && len(payload) > len(packet.Payload)+1024 {
			t.Fatal("raw chunk expanded")
		}
	}
	for _, packet := range []mosiPacket{{Kind: "grant", Payload: []byte{1}}, {Kind: "chunk", Payload: make([]byte, mosiPacketBytes+1025)}} {
		if _, err := encodeMosiPacket(packet); err == nil {
			t.Fatal("invalid MOSI payload accepted")
		}
	}
}

func TestMosiEndpointURLs(t *testing.T) {
	for input, want := range map[string]string{
		"127.0.0.1:7331": "ws://127.0.0.1:7331/cluster", "[::1]:4321": "ws://[::1]:4321/cluster",
		"http://node:4321": "ws://node:4321/cluster", "https://node/": "wss://node/cluster",
		"wss://node/prefix/cluster": "wss://node/prefix/cluster",
	} {
		if got, err := mosiEndpointURL(input); err != nil || got != want {
			t.Errorf("%q resolved to %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"node", "http://", "ftp://node", "http://user:secret@node", "http://node?secret=x", "https://node/#fragment"} {
		if _, err := mosiEndpointURL(input); err == nil {
			t.Errorf("invalid node URL accepted: %q", input)
		}
	}
}

func TestMosiHTTPRolesKeepIndependentAuthenticationBoundaries(t *testing.T) {
	register := func(role string, status int) func() {
		t.Helper()
		release, err := registerMosiRole(role, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(status) }))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return release
	}
	releaseReplication := register("replication", http.StatusUnauthorized)
	register("test-peer", http.StatusAccepted)
	request := func(role string) int {
		req := httptest.NewRequest(http.MethodGet, mosiHTTPPath, nil)
		req.Header.Set("X-MemCP-Role", role)
		response := httptest.NewRecorder()
		serveMosiHTTP(response, req)
		return response.Code
	}
	if request("replication") != http.StatusUnauthorized || request("test-peer") != http.StatusAccepted || request("cluster") != http.StatusForbidden {
		t.Fatal("a role was routed to another adapter's authentication boundary")
	}
	releaseReplication()
	if request("replication") != http.StatusForbidden || request("test-peer") != http.StatusAccepted {
		t.Fatal("removing one role disrupted the other role")
	}
	register("replication", http.StatusNoContent)
	releaseReplication()
	if request("replication") != http.StatusNoContent {
		t.Fatal("old role cleanup removed its replacement")
	}
}

func TestReplicationWebSocketUsesNormalHTTPRoute(t *testing.T) {
	r := &replicationManager{id: uuid.NewString(), peers: make(map[string]*mosiPeer)}
	finished := make(chan struct{})
	unregister, err := registerMosiRole("replication", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer close(finished)
		r.accept(w, req)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	fallback := scm.NewAny(http.NotFoundHandler())
	router := scm.HTTPRoute(scm.NewString("/custom/node"), scm.NewAny(http.HandlerFunc(serveMosiHTTP)), fallback)
	server := httptest.NewServer(router.Any().(http.Handler))
	defer server.Close()
	target, _ := mosiEndpointURL(server.URL + "/custom/node")
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{mosiSubprotocol}
	header := http.Header{"X-Memcp-Replica": []string{uuid.NewString()}, "X-Memcp-Role": []string{"replication"}}
	conn, _, err := dialer.Dial(target, header)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { conn.Close(); <-finished }()
	if conn.Subprotocol() != mosiSubprotocol {
		t.Fatal("normal HTTP endpoint did not negotiate the node protocol")
	}
	parameters, _ := encodeCommandParameters("login", replicaRequest{})
	frame, _ := encodeMosiMessage(mosiMessage{Channel: "login", Payload: append(append([]byte{8}, "return/9"...), parameters...)})
	if err := conn.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	kind, reply, err := conn.ReadMessage()
	if err != nil || kind != websocket.BinaryMessage {
		t.Fatalf("node reply was not binary: kind=%d err=%v", kind, err)
	}
	message, err := decodeMosiMessage(reply)
	if err != nil || message.Channel != "return/9" || len(message.Payload) < 2 || message.Payload[0] != 1 {
		t.Fatalf("unexpected node reply: %+v, %v", message, err)
	}
	// Old JSON/text frames are rejected rather than silently downgraded.
	conn.WriteMessage(websocket.TextMessage, []byte(`{"id":10,"method":"unsupported"}`))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("text message was accepted by the binary node protocol")
	}
}

func TestReplicationWebSocketRejectsUnsupportedProtocol(t *testing.T) {
	r := &replicationManager{}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		response := httptest.NewRecorder()
		r.accept(response, httptest.NewRequest(method, mosiHTTPPath, nil))
		if response.Code != http.StatusUpgradeRequired && response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("invalid node handshake returned %d", response.Code)
		}
	}
}

func TestReplicationReclaimIncludesEmptyAndColdShards(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplicareclaim", 3)
	empty, _ := CreateTable(nil, table.schema.Name, "empty", Safe, false)
	empty.CreateColumn(nil, "id", "INT", nil, nil)
	r := &replicationManager{id: "slave", cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	schema := mosiResource{Database: table.schema.Name}
	r.resourceCell(schema).ownstate.Initialize(mosi.M)
	r.schemaShards(table.schema, r.id, true)
	for _, shard := range table.schema.catalog.live {
		r.shardCell(shard).ownstate.RestoreBackend(mosi.M)
	}
	for _, item := range table.schema.tables.GetAll() {
		for _, shard := range item.ActiveShards() {
			r.shardCell(shard).ownstate.RestoreBackend(mosi.M)
		}
	}
	if !r.reclaimDatabase(table.schema.Name) {
		t.Fatal("current backend-only exclusive generations were not reclaimed")
	}
	for _, shard := range table.schema.catalog.live {
		if r.shardCell(shard).ownstate.Phase() != mosi.M {
			t.Fatalf("catalog %s: native partition was not acquired", shard.t.Name)
		}
	}
	for _, item := range table.schema.tables.GetAll() {
		for _, shard := range item.ActiveShards() {
			if r.shardCell(shard).ownstate.Phase() != mosi.M {
				t.Fatalf("%s: active shard was not acquired", item.Name)
			}
		}
	}
}

func TestReplicationPeriodicReclaimContinuesAfterOfflineTenant(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "z_periodic_reclaim", 3)
	r := &replicationManager{id: "slave", cells: make(map[string]*replicaCell), directory: replicaDirectory{
		Records:     make(map[string]replicaRecord),
		Initialized: map[string]bool{"a_offline_tenant": true, table.schema.Name: true, "pending_tenant": false, "system": true},
	}}
	r.resourceCell(mosiResource{Database: "a_offline_tenant"}).ownstate.Initialize(mosi.S)
	r.resourceCell(mosiResource{Database: table.schema.Name}).ownstate.Initialize(mosi.M)
	r.schemaShards(table.schema, r.id, true)
	for _, shard := range table.ActiveShards() {
		r.shardCell(shard).ownstate.RestoreBackend(mosi.M)
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	failures := ReclaimReplicationDatabases()
	if len(failures) != 1 || !strings.Contains(failures[0], "a_offline_tenant") || !strings.Contains(failures[0], mosi.NetworkError) {
		t.Fatalf("expected the offline tenant failure only, got %v", failures)
	}
	for _, shard := range table.ActiveShards() {
		if r.shardCell(shard).ownstate.Phase() != mosi.M {
			t.Fatal("later tenant was not reclaimed after the offline failure")
		}
	}
	if r.resourceCell(mosiResource{Database: "a_offline_tenant"}).ownstate.Phase() == mosi.M {
		t.Fatal("offline tenant was promoted without upstream permission")
	}
	for _, name := range []string{"system", "pending_tenant"} {
		if r.cells[name] != nil {
			t.Fatalf("periodic maintenance acquired excluded database %s", name)
		}
	}
	for _, manager := range []*replicationManager{nil, {master: true}, {}} {
		if manager != nil && !manager.master {
			manager.retired.Store(true)
		}
		replication.Store(manager)
		if failures := ReclaimReplicationDatabases(); len(failures) != 0 {
			t.Fatalf("inactive periodic reclaim failed: %v", failures)
		}
	}
}

func TestReplicationPeriodicReclaimUsesOrdinaryMosiGrant(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_periodic_remote_reclaim", 3)
	r := &replicationManager{id: "slave", cells: make(map[string]*replicaCell), directory: replicaDirectory{
		Records:     make(map[string]replicaRecord),
		Users:       map[string]replicaAuth{"tenant": {Hash: "cached-proof", Databases: map[string]bool{table.schema.Name: true}}},
		Initialized: map[string]bool{table.schema.Name: true},
	}}
	schema := mosiResource{Database: table.schema.Name}
	r.resourceCell(schema).ownstate.Initialize(mosi.S)
	r.schemaShards(table.schema, r.id, true)
	peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	r.upstream = peer
	previous := replication.Swap(r)
	defer replication.Store(previous)
	var failures []string
	done := make(chan struct{})
	go func() {
		failures = ReclaimReplicationDatabases()
		close(done)
	}()
	defer func() {
		close(peer.done)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("periodic reclaim did not finish after disconnect")
		}
	}()
	select {
	case <-peer.outgoing.ready:
		message := takeMosi(peer.outgoing)
		packet := message.Packet
		if packet == nil || packet.Kind != "write" || packet.Resource != schema || packet.User != "tenant" || packet.Hash != "cached-proof" || packet.Sequence == 0 {
			t.Fatalf("unexpected periodic ownership request: %+v", packet)
		}
		if r.resourceCell(schema).ownstate.Phase() != mosi.MR {
			t.Fatal("request granted rights before the upstream grant")
		}
		if err := r.acceptGrant(mosiPacket{ID: packet.ID, Resource: schema, State: "M", Epoch: 2, Owner: r.id}); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("periodic reclaim did not request schema M")
	}
	select {
	case <-done:
		if len(failures) != 0 {
			t.Fatalf("periodic reclaim failed after grant: %v", failures)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("periodic reclaim did not finish after grant")
	}
	if r.resourceCell(schema).ownstate.Phase() != mosi.M || r.directory.Records[r.resourceKey(schema)].Epoch != 2 {
		t.Fatal("periodic reclaim did not retain the durable upstream grant")
	}
}

func replicaAdmissionFixture(name string) (*replicationManager, *replicaCell, scm.Scmer) {
	r := &replicationManager{cells: make(map[string]*replicaCell)}
	c := r.resourceCell(mosiResource{Database: name})
	database := scm.NewString(name)
	session := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		if a[0].String() == "schema" {
			return database
		}
		return scm.NewNil()
	})
	return r, c, session
}

func TestReplicationParallelReadsIgnoreControlLocks(t *testing.T) {
	old := replication.Load()
	defer replication.Store(old)
	for _, state := range []string{"M", "O", "S"} {
		r, c, session := replicaAdmissionFixture("parallel_analytics")
		c.ownstate.Initialize(mosi.ParsePhase(state))
		c.initialized.Store(true)
		replication.Store(r)
		// Hold every control-plane lock, including closed writer admission.
		// Already-authorized reads must still complete on their own snapshots.
		r.mu.Lock()
		handover := c.ownstate.TryHandover(c.writesDrained, true)
		if handover == nil {
			t.Fatal("unexpected active write")
		}
		c.acquire.Lock()
		releaseCoordination := c.coordinate(context.Background())
		c.checkpoint.Lock()
		c.sendMu.Lock()
		c.importPublication.Lock()
		done := make(chan struct{})
		go func() {
			var readers sync.WaitGroup
			for i := 0; i < 32; i++ {
				readers.Add(1)
				go func() {
					defer readers.Done()
					tx := NewTxContext(TxCursorStability)
					for j := 0; j < 1000; j++ {
						replicationEnter(tx, session)
						replicationLeave(tx)
					}
				}()
			}
			readers.Wait()
			close(done)
		}()
		timedOut := false
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			timedOut = true
		}
		c.importPublication.Unlock()
		c.sendMu.Unlock()
		c.checkpoint.Unlock()
		releaseCoordination()
		c.acquire.Unlock()
		handover.Release()
		r.mu.Unlock()
		<-done
		if timedOut {
			t.Fatalf("%s reads waited for shared control locks", state)
		}
		if c.ownstate.Phase().String() != state {
			t.Fatalf("%s read wrote the shared flags", state)
		}
	}
}

func BenchmarkReplicationReadAdmission(b *testing.B) {
	old := replication.Load()
	defer replication.Store(old)
	r, c, session := replicaAdmissionFixture("parallel_analytics")
	state := "S"
	c.ownstate.Initialize(mosi.ParsePhase(state))
	c.initialized.Store(true)
	replication.Store(r)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		tx := NewTxContext(TxCursorStability)
		for pb.Next() {
			replicationEnter(tx, session)
			replicationLeave(tx)
		}
	})
	runtime.KeepAlive(r)
}

func TestReplicationBidirectionalRPCAndDisconnect(t *testing.T) {
	echo := func(ctx context.Context, method string, data []byte) (any, error) {
		if method == "block" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		var value int
		if err := unmarshalNode(data, &value); err != nil {
			return nil, err
		}
		return fmt.Sprint(value), nil
	}
	accepted := make(chan *mosiPeer, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, req, nil)
		if err != nil {
			return
		}
		accepted <- newMosiPeer(conn, func(p *mosiPeer) { registerReplicationChannels(p, []string{"echo", "block"}, echo, nil) })
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	client := newMosiPeer(conn, func(p *mosiPeer) { registerReplicationChannels(p, []string{"echo", "block"}, echo, nil) })
	master := <-accepted
	defer client.close()
	defer master.close()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := client
			if i%2 == 0 {
				p = master
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			var output string
			if err := p.request(ctx, "echo", i, &output); err != nil || output != fmt.Sprint(i) {
				t.Errorf("RPC %d: %q %v", i, output, err)
			}
		}(i)
	}
	wg.Wait()
	finished := make(chan error, 1)
	go func() { finished <- client.request(context.Background(), "block", nil, nil) }()
	client.close()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("disconnected RPC succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("disconnect did not release pending RPC")
	}
}

func TestReplicationPasswordProofs(t *testing.T) {
	// Fixed mysql_native_password vector: SHA1(password), salt bytes 0..19.
	raw, err := base64.StdEncoding.DecodeString("LTascojglBT9PkRYCeOarSGjZrM=")
	if err != nil {
		t.Fatal(err)
	}
	scramble, _ := base64.StdEncoding.DecodeString("OfHT2dhT7wGkMn9zhgTPsGY26qc=")
	salt := make([]byte, 20)
	for i := range salt {
		salt[i] = byte(i)
	}
	if !replicationPasswordProof(raw, "", salt, scramble) {
		t.Fatal("valid MySQL challenge rejected")
	}
	if !replicationPasswordProof(raw, "LTascojglBT9PkRYCeOarSGjZrM=", nil, nil) {
		t.Fatal("valid HTTP hash rejected")
	}
	scramble[2] ^= 1
	if replicationPasswordProof(raw, "", salt, scramble) {
		t.Fatal("tampered challenge accepted")
	}
	if replicationPasswordProof(raw, "", salt, scramble[:2]) {
		t.Fatal("short challenge accepted")
	}
	if replicationPasswordProof(raw, "wrong", nil, nil) {
		t.Fatal("wrong password accepted")
	}
}

func TestReplicationSnapshotWaitsForMaintenance(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "treplicationmaintenance", 3)
	r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	resource := mosiResource{Database: tbl.schema.Name, Table: tbl.Name, Shard: tbl.ActiveShards()[0].uuid.String()}
	tbl.maintenanceMu.Lock()
	locked := true
	defer func() {
		if locked {
			tbl.maintenanceMu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { _, err := r.prepareResource(resource); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("snapshot skipped busy table: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	tbl.maintenanceMu.Unlock()
	locked = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot did not resume")
	}
}

func TestReplicationBoundedChunkStream(t *testing.T) {
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	finished := make(chan error, 1)
	payload := bytes.Repeat([]byte("streamed shard content\n"), 100000)
	go func() {
		finished <- peer.sendObject(mosiPacket{ID: "stream"}, "column", "payload", io.NopCloser(bytes.NewReader(payload)))
	}()
	total, packets := 0, 0
	for {
		message := takeMosi(peer.outgoing)
		packet := message.Packet
		if packet.Kind == "object_end" {
			break
		}
		if packet.Kind != "chunk" {
			continue
		}
		decoded, err := decodeMosiChunk(*packet)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(decoded, payload[total:total+len(decoded)]) {
			t.Fatal("stream corrupted")
		}
		total += len(decoded)
		packets++
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if total != len(payload) || packets < 2 {
		t.Fatalf("not an incremental shard stream: %d/%d in %d packets", total, len(payload), packets)
	}
	var expanded bytes.Buffer
	writer := gzip.NewWriter(&expanded)
	writer.Write(make([]byte, mosiPacketBytes+1))
	writer.Close()
	if _, err := decodeMosiChunk(mosiPacket{Payload: expanded.Bytes()}); err == nil {
		t.Fatal("unbounded expanded chunk accepted")
	}
}

func TestReplicationSnapshotKeepsGenerationAndFiles(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplicasnapshot", 3)
	r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: table.ActiveShards()[0].uuid.String()}
	if _, err := r.prepareResource(resource); err != nil {
		t.Fatal(err)
	}
	cell := r.resourceCell(resource)
	original := cell.current.Load()
	r.schemaShards(table.schema, r.id, true)
	cell.ownstate.Initialize(mosi.S)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	replacement := original.rebuild(true)
	if replacement == original {
		t.Fatal("forced rebuild did not produce a successor")
	}
	if err := r.replaceShard(resource, original, replacement); err != nil {
		t.Fatal(err)
	}
	cell.current.Store(replacement)
	access := original.GetRead(nil, false)
	if access.shard != replacement {
		access.Release()
		t.Fatal("ordinary read did not resolve the current content")
	}
	access.Release()
	// These query-local IDs already own the historical content. Losing
	// permission to the current shard must not cause projection to fetch or
	// reinterpret newer rows, even when that owner is now offline.
	cell.ownstate.Publish(mosi.IO)
	access = original.acquireSnapshotRead(nil)
	if access.shard != original {
		access.Release()
		t.Fatal("physical snapshot IDs were rebound to another content")
	}
	access.Release()
	original.RemoveFromDisk()
	reader := engine.ReadColumn(original.uuid.String(), "id")
	defer reader.Close()
	if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
		t.Fatal("retirement deleted a reachable snapshot's column file")
	}
	if _, _, complete := CleanDatabase(table.schema); complete {
		t.Fatal("cleanup ignored historical content ownership")
	}
	runtime.KeepAlive(original)
}

func TestReplicationCleanupRetainsCompletedBackup(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplicabackupgc", 3)
	r := &replicationManager{master: true, id: "master", cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: table.ActiveShards()[0].uuid.String()}
	if _, err := r.prepareResource(resource); err != nil {
		t.Fatal(err)
	}
	backup := r.resourceCell(resource).current.Load()
	// A newer remote schema can advertise a UUID before its data arrives. It
	// cannot displace the last completed backup's backend ownership proof.
	pending := new(storageShard)
	data, _ := json.Marshal(map[string]string{"uuid": uuid.NewString(), "mosi": resource.Shard})
	if err := json.Unmarshal(data, pending); err != nil {
		t.Fatal(err)
	}
	pending.t = table
	r.forwardResource(resource, mosiResource{Database: resource.Database, Table: resource.Table, Shard: pending.uuid.String()})
	table.mu.Lock()
	table.Shards = []*storageShard{pending}
	table.publishTopologyLocked()
	table.mu.Unlock()
	cell := r.shardCell(pending)
	cell.current.Store(pending)
	cell.ownstate.Initialize(mosi.IO)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: "slave", State: "IO", Epoch: 1, Content: backup.uuid.String()}
	r.backups = map[string]replicaBackup{r.resourceKey(resource): {Resource: resource, Content: backup.uuid.String()}}
	orphan := uuid.NewString()
	writer := engine.WriteColumn(orphan, "unused")
	writer.Write([]byte("orphan"))
	finishColumnWrite(writer, true)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	if removed := cleanShards(table.schema, table.schema.persistence.StorageIdentity()); removed == 0 {
		t.Fatal("cleanup retained unrelated orphan files")
	}
	reader := engine.ReadColumn(backup.uuid.String(), "payload")
	if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
		reader.Close()
		t.Fatal("cleanup deleted the last complete backup")
	}
	reader.Close()
	if err := r.restoreBackup(r.directory.Records[r.resourceKey(resource)]); err != nil {
		t.Fatal(err)
	}
	cell.ownstate.Publish(mosi.M)
	access := cell.current.Load().GetRead(nil, false)
	defer access.Release()
	value := access.shard.getColumnStorageInput("payload", false, access.shard.initializedColumnInput(access.shard.t.bindColumnInput(nil)), nil).GetValue(0)
	if value.String() != "row-00000001" {
		t.Fatalf("completed backup was not restored: %v", value)
	}
}

// Both transfer admission and column validation must wait for the complete
// lazy catalog, including when startup cleanup already owns its initialization.
func TestReplicationImportWaitsForSchemaLoad(t *testing.T) {
	for _, entry := range []string{"begin", "column"} {
		for _, loading := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/loading=%t", entry, loading), func(t *testing.T) {
				table, engine := createDurabilityTestTable(t, "treplicaimportload", 1)
				blocking := &blockingSchemaReadPersistence{
					PersistenceEngine: engine,
					entered:           make(chan struct{}, 2),
					release:           make(chan struct{}),
				}
				db := newDatabase()
				db.Name, db.persistence, db.srState = table.schema.Name, blocking, COLD
				databases.Set(db.Name, db)
				var release sync.Once
				unblock := func() { release.Do(func() { close(blocking.release) }) }
				var workers sync.WaitGroup
				t.Cleanup(func() {
					unblock()
					workers.Wait()
					db.closeTransactionLog()
					databases.Set(db.Name, table.schema)
				})
				if loading {
					workers.Add(1)
					go func() {
						defer workers.Done()
						db.ensureLoaded()
					}()
					<-blocking.entered
				}
				packet := mosiPacket{
					Resource: mosiResource{Database: db.Name, Table: table.Name, Shard: uuid.NewString()},
					Content:  uuid.NewString(), Kind: "object", ObjectKind: "column", Object: "payload",
				}
				r := &replicationManager{directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
				done := make(chan error, 1)
				workers.Add(1)
				go func() {
					defer workers.Done()
					if entry == "begin" {
						transfer, err := r.startImport(packet)
						if transfer != nil {
							transfer.abort()
						}
						done <- err
					} else {
						transfer := &replicaImport{header: packet, engine: blocking}
						defer transfer.abort()
						done <- transfer.packet(packet)
					}
				}()
				if !loading {
					select {
					case <-blocking.entered:
					case err := <-done:
						t.Fatalf("%s returned without loading its cold catalog: %v", entry, err)
					case <-time.After(2 * time.Second):
						t.Fatal("import did not start schema initialization")
					}
				}
				select {
				case err := <-done:
					t.Fatalf("%s returned before schema publication: %v", entry, err)
				case <-time.After(50 * time.Millisecond):
				}
				unblock()
				select {
				case err := <-done:
					if err != nil {
						t.Fatalf("import after schema publication: %v", err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("import did not resume after schema publication")
				}
				workers.Wait()
				if blocking.calls.Load() != 1 {
					t.Fatal("import loaded the schema more than once")
				}
				loaded := db.tables.Get(table.Name)
				if loaded == nil || loaded.schema != db {
					t.Fatal("import did not observe the initialized table")
				}
			})
		}
	}
}

func TestReplicationRepeatedTransferKeepsCompletedColumns(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplicaresend", 3)
	r := &replicationManager{master: true, id: "master", cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: table.ActiveShards()[0].uuid.String()}
	content, err := r.prepareResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: "slave", State: "IO", Content: content}
	read := func() []byte {
		t.Helper()
		reader := engine.ReadColumn(content, "payload")
		defer reader.Close()
		data, err := io.ReadAll(reader)
		if err != nil || len(data) == 0 {
			t.Fatalf("completed column is missing: %v", err)
		}
		return data
	}
	before := read()
	for _, complete := range []bool{false, true} {
		packet := mosiPacket{ID: uuid.NewString(), Resource: resource, Content: content, Kind: "object", ObjectKind: "column", Object: "payload"}
		transfer, err := r.startImport(packet)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(transfer.abort)
		if err := transfer.packet(packet); err != nil {
			t.Fatal(err)
		}
		// Even before any chunk arrives, opening a duplicate transfer must
		// leave the completed file readable by snapshots and retirement.
		if !bytes.Equal(read(), before) {
			t.Fatal("resend truncated a completed content on object open")
		}
		if complete {
			var packed bytes.Buffer
			writer := gzip.NewWriter(&packed)
			writer.Write(before)
			writer.Close()
			packet.Kind, packet.Payload = "chunk", packed.Bytes()
			if err := transfer.packet(packet); err != nil {
				t.Fatal(err)
			}
			packet.Kind, packet.Payload = "object_end", nil
			if err := transfer.packet(packet); err != nil {
				t.Fatal(err)
			}
		}
		transfer.abort()
		if !bytes.Equal(read(), before) {
			t.Fatal("completed or interrupted resend replaced immutable bytes")
		}
	}
}

func TestReplicationImportDefersCleanup(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplicainflight", 3)
	r := &replicationManager{master: true, id: "master", cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: table.ActiveShards()[0].uuid.String()}
	if _, err := r.prepareResource(resource); err != nil {
		t.Fatal(err)
	}
	// This unpublished fixture has no historical query owners.
	r.resourceCell(resource).retiredShards.Store(nil)
	packet := mosiPacket{ID: "pending", Resource: resource, Content: uuid.NewString(), Kind: "object", ObjectKind: "column", Object: "payload"}
	transfer, err := r.startImport(packet)
	if err != nil {
		t.Fatal(err)
	}
	r.imports.Store("slave/pending", transfer)
	previous := replication.Swap(r)
	defer func() {
		transfer.abort()
		r.imports.Delete("slave/pending")
		replication.Store(previous)
	}()
	if err := transfer.packet(packet); err != nil {
		t.Fatal(err)
	}
	// A completed column is visible before its enclosing shard transfer ends.
	// The receiver keeps its GC lease until the whole transfer is admitted or
	// aborted; an opened, still-private writer is not a published column.
	var incoming, packed bytes.Buffer
	(&StorageSCMER{values: []scm.Scmer{scm.NewString("incoming")}}).Serialize(&incoming)
	writer := gzip.NewWriter(&packed)
	if _, err := writer.Write(incoming.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	packet.Kind, packet.Payload = "chunk", packed.Bytes()
	if err := transfer.packet(packet); err != nil {
		t.Fatal(err)
	}
	packet.Kind, packet.Payload = "object_end", nil
	if err := transfer.packet(packet); err != nil {
		t.Fatal(err)
	}
	if blobs, shards, complete := CleanDatabase(table.schema); blobs != 0 || shards != 0 || complete {
		t.Fatalf("cleanup ran through a private transfer: %d blobs, %d shards, complete=%v", blobs, shards, complete)
	}
	reader := engine.ReadColumn(packet.Content, "payload")
	if missing, ok := reader.(interface{ Missing() bool }); ok && missing.Missing() {
		reader.Close()
		t.Fatal("cleanup deleted the incoming content")
	}
	if got, err := io.ReadAll(reader); err != nil || !bytes.Equal(got, incoming.Bytes()) {
		t.Fatal("cleanup changed the completed incoming column", err)
	}
	reader.Close()
	transfer.abort()
	r.imports.Delete("slave/pending")
	table.schema.persistenceLifecycle.Lock()
	cleanShards(table.schema, table.schema.persistence.StorageIdentity())
	table.schema.persistenceLifecycle.Unlock()
	reader = engine.ReadColumn(packet.Content, "payload")
	defer reader.Close()
	if missing, ok := reader.(interface{ Missing() bool }); !ok || !missing.Missing() {
		t.Fatal("aborted private content was retained after import cleanup")
	}
}

func TestReplicationBackupBackpressureDoesNotHoldActiveWriter(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "tbackupwriteradmission", 3)
	r := replicaRecoveryFixture()
	r.master = false
	r.directory.Users["root"] = replicaAuth{Admin: true}
	cell := r.declareShard(table.ActiveShards()[0], r.id, true)
	resource := *cell.resource.Load()
	r.updateRecord(resource, func(record *replicaRecord) bool { record.InitialClaimed = true; return true })
	// The queue is deliberately unbuffered: receiving begin proves preparation
	// finished; stopping consumption then holds the transport at its next packet.
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	r.upstream = peer
	done := make(chan struct{})
	go func() { defer close(done); r.backupDatabase(resource.Database, "root") }()
	defer func() { close(peer.done); <-done }()
	select {
	case <-peer.outgoing.ready:
		message := takeMosi(peer.outgoing)
		if message.Packet == nil || message.Packet.Kind != "begin" {
			t.Fatal("backup did not begin")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("backup did not reach the transport")
	}
	writer, wait := cell.ownstate.TryWrite(nil, false, nil)
	if writer == nil || wait != nil {
		t.Fatal("network backpressure retained local writer admission")
	}
	if !cell.ownstate.Phase().Readable() {
		t.Fatal("active backup writer excluded readers")
	}
	writer.Release()
}

func TestReplicationTransferRemainsBoundToPreparedGeneration(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "tboundtransfergeneration", 3)
	r := replicaRecoveryFixture()
	r.schemaShards(table.schema, r.id, true)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	resource := *r.shardCell(table.ActiveShards()[0]).resource.Load()
	content, err := r.prepareResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	transfer, err := r.captureResource(resource, content)
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.release()
	if !r.hasTransfers(resource.Database) {
		t.Fatal("snapshot has no GC lifetime")
	}
	if _, _, complete := CleanDatabase(table.schema); complete {
		t.Fatal("GC ignored an outgoing snapshot")
	}
	failure := func() (failure any) {
		defer func() { failure = recover() }()
		DropDatabase(resource.Database, false)
		return nil
	}()
	if failure == nil || databases.Get(resource.Database) != table.schema {
		t.Fatal("DROP DATABASE retired an active transfer namespace")
	}
	// Publish another physical content before the transfer starts. Every
	// packet, including begin, must still refer to the captured original UUID.
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("later-write")}}, nil, scm.NewNil(), false, nil)
	next, err := r.prepareResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	if next == content {
		t.Fatal("fixture did not replace its content")
	}
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	if err := r.sendResource(peer, mosiPacket{ID: uuid.NewString(), Resource: resource, Content: content}, transfer); err != nil {
		t.Fatal(err)
	}
	if r.hasTransfers(resource.Database) {
		t.Fatal("completed transfer retained its GC lifetime")
	}
	if _, err := r.captureResource(resource, uuid.NewString()); err == nil || r.hasTransfers(resource.Database) {
		t.Fatal("failed capture leaked a GC lifetime")
	}
	packets := 0
	for peer.outgoing.len() > 0 {
		message := takeMosi(peer.outgoing)
		if message.Packet.Content != content {
			t.Fatalf("transfer changed UUID %s -> %s", content, message.Packet.Content)
		}
		packets++
	}
	if packets < 3 {
		t.Fatal("transfer omitted its immutable data")
	}
}

func TestReplicationNativeWriterContinuesWhileForeignDDLHasSchema(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "tnativetxschemacontinue", 3)
	r := replicaRecoveryFixture()
	r.master = false
	r.schemaShards(table.schema, r.id, true)
	r.resourceCell(mosiResource{Database: table.schema.Name}).ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("pending-native-write")}}, nil, scm.NewNil(), false, nil, tx)
	cell := r.shardCell(table.ActiveShards()[0])
	if cell.writesDrained() {
		t.Fatal("native transaction was not registered")
	}
	r.resourceCell(mosiResource{Database: table.schema.Name}).ownstate.Publish(mosi.IO)
	_, release, _ := r.writeResource(*cell.resource.Load(), tx, true, nil)
	release()
	if !cell.ownstate.Phase().Readable() {
		t.Fatal("DDL wait revoked the existing data transaction")
	}
}

func TestReplicationActiveWriterPreventsPayloadEviction(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "tactivewritereviction", 3)
	r := replicaRecoveryFixture()
	r.schemaShards(table.schema, r.id, true)
	resource := *r.shardCell(table.ActiveShards()[0]).resource.Load()
	if _, err := r.prepareResource(resource); err != nil {
		t.Fatal(err)
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	shard := table.ActiveShards()[0]
	access := shard.GetWrite(nil)
	released := false
	defer func() {
		if !released {
			access.Release()
		}
	}()
	var freed [numEvictableTypes]int64
	if shardCleanup(shard, &freed) {
		t.Fatal("eviction detached an admitted writer's payload")
	}
	read := shard.GetRead(nil, false)
	if read.shard.Count() != 3 {
		t.Fatal("active writer blocked its ordinary snapshot reader")
	}
	read.Release()
	access.Release()
	released = true
	if !shardCleanup(shard, &freed) {
		t.Fatal("completed writer retained payload admission")
	}
}

func TestReplicationRebuildForwardsUUIDAndRights(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_uuid_forwarding", 4)
	RebuildTable(table, true, false, nil)
	original := table.ActiveShards()[0]
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	cell := r.declareShard(original, r.id, true)
	access := original.GetRead(nil, false)
	defer access.Release()
	resource := *cell.resource.Load()
	for i := 0; i < 3; i++ {
		before := table.ActiveShards()[0]
		RebuildTable(table, true, false, nil)
		after := table.ActiveShards()[0]
		if after.uuid == before.uuid || before.loadNext() != after {
			t.Fatal("rebuild did not publish a distinct UUID through native forwarding")
		}
		if cell.current.Load() != after || cell.resource.Load().Shard != after.uuid.String() || r.resourceCell(resource) != cell {
			t.Fatal("old UUID did not forward to the successor's authority")
		}
		if _, obsolete := r.directory.Records[resource.key()]; obsolete {
			t.Fatal("predecessor retained an independent permission directory")
		}
		encoded, err := json.Marshal(after)
		if err != nil || string(encoded) != `"`+after.uuid.String()+`"` {
			t.Fatal("shard persistence retained another identity", string(encoded), err)
		}
	}
	if access.shard != original || findScanShard(table, resource) != original {
		t.Fatal("rebuild rebound an existing reader's shard")
	}
	original.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("forwarded")}}, false, nil, nil, false, nil, nil)
	if got := table.ActiveShards()[0].Count(); got != 5 {
		t.Fatalf("write through old UUID reached %d rows, want 5", got)
	}
	r.publishLocal(resource, mosi.IO)
	if cell.ownstate.Phase() != mosi.IO || table.ActiveShards()[0].coherence.Load() != cell {
		t.Fatal("old UUID invalidation did not revoke successor permission")
	}
}

func TestReplicationForwardingPreservesPendingFlight(t *testing.T) {
	r := replicaRecoveryFixture()
	from := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	to := from
	to.Shard = uuid.NewString()
	cell := r.resourceCell(from)
	cell.ownstate.Initialize(mosi.IO)
	pending, _ := cell.ownstate.Request(mosi.S)
	r.forwardResource(from, to)
	if err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: from, State: "S", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pending.Flight().Done():
	default:
		t.Fatal("forwarding lost a pending request")
	}
	if r.resourceCell(to) != cell || cell.ownstate.Phase() != mosi.S || cell.resource.Load().Shard != to.Shard {
		t.Fatal("grant through the old UUID did not authorize the successor")
	}
}

func TestReplicationForwardingJoinsWaitingAliases(t *testing.T) {
	r := replicaRecoveryFixture()
	from := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	to := from
	to.Shard = uuid.NewString()
	source, target := r.resourceCell(from), r.resourceCell(to)
	source.ownstate.Initialize(mosi.IO)
	target.ownstate.Initialize(mosi.IO)
	source.ownstate.Request(mosi.S)
	pending, _ := target.ownstate.Request(mosi.S)
	completed := make(chan *replicaCell, 1)
	go func() { completed <- r.obtain(from, mosi.S, "", nil) }()
	r.forwardResource(from, to)
	if err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: to, State: "S", Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	select {
	case cell := <-completed:
		if cell != target || r.resourceCell(from) != target {
			t.Fatal("waiting alias did not follow the shared grant")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forwarding stranded a waiting reader")
	}
}

func TestReplicationLateTransferCannotReplaceSuccessor(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_late_uuid_transfer", 3)
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	cell := r.declareShard(table.ActiveShards()[0], r.id, true)
	resource := *cell.resource.Load()
	first, err := r.prepareResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	held := cell.current.Load()
	RebuildTable(table, true, false, nil)
	latest := cell.current.Load()
	transfer, err := r.startImport(mosiPacket{Resource: resource, Content: first})
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.abort()
	if !transfer.knownContent {
		t.Fatal("resend could truncate a retained shard")
	}
	if err := r.finishImport("remote-peer", transfer); err != nil {
		t.Fatal(err)
	}
	if !transfer.superseded || cell.current.Load() != latest || latest == held {
		t.Fatal("late transfer replaced a newer shard")
	}
	runtime.KeepAlive(held)
}

func TestReplicationSchemaDeclarationDoesNotUndoForwarding(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_schema_uuid_forward", 3)
	r := replicaRecoveryFixture()
	original := table.ActiveShards()[0]
	cell := r.declareShard(original, r.id, true)
	from := *cell.resource.Load()
	to := from
	to.Shard = uuid.NewString()
	r.forwardResource(from, to)
	r.declareShard(original, r.id, true)
	if *cell.resource.Load() != to || r.resourceCell(from) != r.resourceCell(to) {
		t.Fatal("schema loading reverted an existing UUID route")
	}
	captured := r.cellSnapshot.Load()
	previousName := table.Name
	defer func() { table.Name = previousName }()
	table.Name = "renamed_items"
	r.declareShard(original, r.id, true)
	renamed := to
	renamed.Table = table.Name
	if r.canonicalResource(from) != renamed || r.canonicalResource(to) != renamed ||
		*cell.resource.Load() != renamed || r.directory.Records[to.key()].Resource != renamed {
		t.Fatal("schema rename did not publish one canonical successor identity")
	}
	if *(*captured)[from.key()].resource != to {
		t.Fatal("schema rename changed an already captured routing snapshot")
	}
}

func TestReplicationCheckpointRoutesBeforeActivePublication(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "replica_checkpoint_routes", 3)
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	source := tbl.ActiveShards()[0]
	cell := r.declareShard(source, r.id, true)
	resource := r.shardResource(source)
	successor := source.rebuild(true)
	// Match overflow rebuild: checkpoint the completed successor first, while
	// ordinary readers still retain the old active topology.
	tbl.mu.Lock()
	tbl.Shards = []*storageShard{successor}
	tbl.publishSchemaTopology(ShardModeFree, tbl.Shards, tbl.PDimensions)
	tbl.mu.Unlock()
	tbl.schema.save(nil, nil)
	// Schema publication itself must establish the route, before capture can
	// advertise it or another peer can declare an independent successor cell.
	if r.lookupCell(r.shardResource(successor)) != cell || r.resourceKey(resource) != r.shardResource(successor).key() {
		t.Fatal("checkpoint exposed its successor before binding native authority")
	}
	if cell.current.Load() != source || tbl.ActiveShards()[0] != source {
		t.Fatal("checkpoint prematurely replaced the active native generation")
	}
	transfer, err := r.captureResource(mosiResource{Database: tbl.schema.Name}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer transfer.release()
	if r.lookupCell(r.shardResource(successor)) != cell || r.resourceKey(resource) != r.shardResource(successor).key() {
		t.Fatal("advertised successor UUID lost its existing authority")
	}
	if len(transfer.routes) == 0 || cell.ownstate.Phase() != mosi.M {
		t.Fatal("schema capture omitted UUID routing or changed permission")
	}
}

func TestReplicationRequestLearnsOnlyOwnerForwarding(t *testing.T) {
	for _, owner := range []string{"source", "other"} {
		t.Run(owner, func(t *testing.T) {
			r := replicaRecoveryFixture()
			from := mosiResource{Database: "example", Table: "items", Shard: uuid.NewString()}
			to := from
			to.Shard = uuid.NewString()
			cell := r.resourceCell(from)
			cell.ownstate.Initialize(mosi.IO)
			r.updateRecord(from, func(record *replicaRecord) bool {
				record.Owner, record.State, record.Epoch = owner, "IO", 4
				return true
			})
			err := r.acceptRequestRoutes("source", mosiPacket{Resource: to, Forwards: []shardForward{{from, to}}})
			if owner == "other" {
				if err == nil || r.lookupCell(to) != nil {
					t.Fatal("non-owner redirected another shard", err)
				}
				return
			}
			if err != nil || r.lookupCell(to) != cell || cell.ownstate.Phase() != mosi.IO {
				t.Fatal("owner forwarding lost its cell or fabricated permission", err)
			}
			record := r.directory.Records[to.key()]
			if record.Owner != owner || record.Epoch != 4 {
				t.Fatal("forwarding changed ownership", record)
			}
		})
	}
}

func TestReplicationDeclaredSuccessorRetainsExistingReaderAuthority(t *testing.T) {
	r := replicaRecoveryFixture()
	from := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	to := from
	to.Shard = uuid.NewString()
	cell := r.resourceCell(from)
	cell.ownstate.Initialize(mosi.S)
	r.updateRecord(from, func(record *replicaRecord) bool {
		record.Owner, record.State, record.Epoch = "client", "S", 9
		record.Readers = map[string]bool{r.id: true}
		return true
	})
	// A catalog declaration can introduce the successor's UUID before its
	// first write request. It must still share its predecessor's revocation
	// directory, including readers which already hold the predecessor payload.
	r.declareShardResource(to, "client", false)
	if err := r.acceptRequestRoutes("client", mosiPacket{Kind: "write", Resource: to, Forwards: []shardForward{{from, to}}}); err != nil {
		t.Fatal(err)
	}
	if r.resourceCell(from) != r.resourceCell(to) || r.canonicalResource(from) != to {
		t.Fatal("declared successor split the existing native authority")
	}
	record := r.directory.Records[to.key()]
	if record.Epoch != 9 || !record.Readers[r.id] || cell.resolved().ownstate.Phase() != mosi.S {
		t.Fatal("successor publication lost existing reader revocation rights or changed permission")
	}
}

func TestReplicationRevokesReadsBeforeInvalidatingDependentCaches(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "replica-revocation-cache-order", 0)
	r := replicaRecoveryFixture()
	resource := tbl.ActiveShards()[0].replicationResource()
	cell := r.declareShard(tbl.ActiveShards()[0], r.id, true)
	cell.ownstate.Initialize(mosi.S)
	generation := tbl.cacheGeneration.Load()
	// Hold dependency traversal after its generation publication, allowing a
	// reader to inspect the exact cache-invalidation/permission boundary.
	tbl.mu.Lock()
	done := make(chan struct{})
	go func() { defer close(done); r.publishLocal(resource, mosi.IO) }()
	defer func() { tbl.mu.Unlock(); <-done }()
	deadline := time.Now().Add(time.Second)
	for tbl.cacheGeneration.Load() == generation {
		if time.Now().After(deadline) {
			t.Fatal("cache invalidation did not reach its dependency traversal")
		}
		runtime.Gosched()
	}
	if cell.ownstate.Phase() != mosi.IO {
		t.Fatal("cache invalidation still allowed reinitialization from revoked local payload")
	}
}

func TestReplicationRequestResolvesRetainedCheckpointWithoutReversingCurrent(t *testing.T) {
	r := replicaRecoveryFixture()
	old := mosiResource{Database: "example", Table: "items", Shard: uuid.NewString()}
	current, checkpoint := old, old
	current.Shard, checkpoint.Shard = uuid.NewString(), uuid.NewString()
	cell := r.resourceCell(old)
	cell.ownstate.Initialize(mosi.M)
	r.updateRecord(old, func(record *replicaRecord) bool {
		record.Owner, record.State, record.Epoch = r.id, "M", 9
		return true
	})
	r.forwardResource(old, current)
	if err := r.acceptRequestRoutes("former-owner", mosiPacket{Resource: checkpoint, Forwards: []shardForward{{old, checkpoint}}}); err != nil {
		t.Fatal(err)
	}
	if r.canonicalResource(old) != current || r.canonicalResource(checkpoint) != current || r.lookupCell(checkpoint) != cell {
		t.Fatal("a retained checkpoint reversed the current UUID authority")
	}
	if record := r.directory.Records[current.key()]; record.Owner != r.id || record.Epoch != 9 || cell.ownstate.Phase() != mosi.M {
		t.Fatal("resolving a retained checkpoint changed ownership or permissions")
	}
}

func TestReplicationSharedSchemaKeepsNewerShard(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "replica_shared_schema_successor", 3)
	RebuildTable(tbl, true, false, nil)
	older := append([]byte(nil), engine.ReadSchema()...)
	r := replicaRecoveryFixture()
	r.cluster = &nodeCluster{manager: r, self: clusterMember{ID: r.id}}
	r.schemaShards(tbl.schema, r.id, true)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	source := tbl.ActiveShards()[0]
	cell := r.declareShard(source, r.id, true)
	resource := r.shardResource(source)
	successor := source.rebuild(true)
	if err := r.replaceShard(resource, source, successor); err != nil {
		t.Fatal(err)
	}
	cell.current.Store(successor)
	cell.ownstate.Publish(mosi.O)
	if err := r.installSchema("peer", tbl.schema.Name, engine, older, false); err != nil {
		t.Fatal(err)
	}
	if current := tbl.schema.tables.Get(tbl.Name).ActiveShards()[0]; current != successor || cell.current.Load() != successor {
		t.Fatal("old schema reference replaced the installed successor")
	}
	if r.canonicalResource(resource).Shard != successor.uuid.String() || cell.ownstate.Phase() != mosi.O {
		t.Fatal("old schema reference changed routing or permission")
	}
}

func TestReplicationStatusResolvesCatalogUUIDToOneAuthority(t *testing.T) {
	r := replicaRecoveryFixture()
	old := mosiResource{Database: "status_routes", Table: "items", Shard: uuid.NewString()}
	current := old
	current.Shard = uuid.NewString()
	cell := r.resourceCell(old)
	cell.ownstate.Establish(mosi.M)
	r.updateRecord(old, func(record *replicaRecord) bool {
		record.Owner, record.State = r.id, "M"
		return true
	})
	r.forwardResource(old, current)
	data, err := r.statusSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Authority map[string]struct{ Resource mosiResource }
		Records   map[string]replicaRecord
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Authority[old.key()].Resource != current || snapshot.Authority[current.key()].Resource != current {
		t.Fatal("diagnostics lost the canonical UUID")
	}
	if len(snapshot.Records) != 1 || snapshot.Records[current.key()].Owner != r.id {
		t.Fatal("diagnostics duplicated or changed ownership")
	}
}

func TestReplicationAccessRetainsPublishedShardUntilNativeSwap(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "replica_native_swap", 3)
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	source := tbl.ActiveShards()[0]
	cell := r.declareShard(source, r.id, true)
	oldReader := source.GetRead(nil, false)
	defer oldReader.Release()
	successor := source.rebuild(true)
	r.forwardResource(r.shardResource(source), r.shardResource(successor))
	// Model the handoff window: the successor has a prospective native
	// topology, while the table still atomically publishes the source.
	successor.generation.Store(&tableShardTopology{})
	cell.current.Store(successor)
	if got := r.readShard(source, nil); got != source {
		t.Fatal("read selected successor before the native topology swap")
	}
	write := source.GetWrite(nil)
	if write.shard != source {
		write.Release()
		t.Fatal("write skipped the active source before the native swap")
	}
	write.Release()
	// The source remains the write target; native mutation forwarding keeps
	// both physical shards current while readers retain their original input.
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("after rebuild")}}, nil, scm.NewNil(), false, nil, nil)
	if source.Count() != 4 || successor.Count() != 4 {
		t.Fatal("source write was not forwarded to the successor")
	}
	tbl.mu.Lock()
	tbl.Shards = []*storageShard{successor}
	tbl.publishTopologyLocked()
	tbl.mu.Unlock()
	if r.readShard(source, nil) != successor || oldReader.shard != source {
		t.Fatal("native swap lost current selection or the held historical reader")
	}
	// Model the other side of the swap: the active topology is new while the
	// payload hint is still old. A handover must see transactions on the new
	// input and must not transfer its rights before those transactions finish.
	cell.current.Store(source)
	if r.readShard(source, nil) != successor {
		t.Fatal("fresh read reused an old input after the native swap")
	}
	freshWrite := source.GetWrite(nil)
	if freshWrite.shard != successor {
		freshWrite.Release()
		t.Fatal("fresh write reused an old input after the native swap")
	}
	freshWrite.Release()
	successor.beginTransactionUse()
	if cell.publishedShard() != successor || cell.writesDrained() {
		successor.endTransactionUse()
		t.Fatal("handover ignored the native published successor")
	}
	successor.endTransactionUse()
	if !cell.writesDrained() || oldReader.shard != source {
		t.Fatal("drained transaction or retained old reader was lost")
	}
}

func TestReplicationRejectsSlaveSchemaCode(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "memcp-tests", 0)
	r := replicaRecoveryFixture()
	id := uuid.NewString()
	r.peers = map[string]*mosiPeer{id: {done: make(chan struct{}), outgoing: newMosiMailbox()}}
	r.password = scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewString("test-password-hash") })
	r.policy = scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			if a[0].String() != "memcp-tests" {
				panic("denied")
			}
			return scm.NewBool(true)
		})
	})
	resource := mosiResource{Database: "memcp-tests"}
	r.resourceCell(resource)
	r.directory.Records[resource.key()] = replicaRecord{Resource: resource, Owner: id, Epoch: 1}
	called := false
	scm.Declare(&scm.Globalenv, &scm.Declaration{Name: "security_audit_marker", Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Return: &scm.TypeDescriptor{Kind: "bool"}}, Fn: func(...scm.Scmer) scm.Scmer { called = true; return scm.NewBool(true) }})
	proc := scm.Eval(scm.Read(t.Name(), "(lambda args (security_audit_marker))", true), &scm.Globalenv)
	tbl.Triggers = []TriggerDescription{{Name: "slave_code", Timing: BeforeInsert, Func: proc}}
	data, err := json.Marshal(tbl.schema)
	if err != nil {
		t.Fatal(err)
	}
	tbl.Triggers = nil
	header := mosiPacket{Kind: "begin", ID: uuid.NewString(), Resource: resource, Epoch: 1, Content: "schema-audit", User: "tenant-user", Hash: base64.StdEncoding.EncodeToString([]byte("test-password-hash"))}
	send := func(p mosiPacket) {
		t.Helper()
		if err := r.receivePacket(id, &p); err != nil {
			t.Fatalf("%s: %v", p.Kind, err)
		}
	}
	send(header)
	header.Kind, header.ObjectKind = "object", "schema"
	send(header)
	var packed bytes.Buffer
	zw := gzip.NewWriter(&packed)
	zw.Write(data)
	zw.Close()
	header.Kind, header.Payload = "chunk", packed.Bytes()
	send(header)
	header.Kind, header.Payload = "object_end", nil
	send(header)
	header.Kind = "end"
	if err := r.receivePacket(id, &header); err == nil {
		t.Fatal("master accepted slave-supplied Scheme trigger")
	}
	imported := GetDatabase("memcp-tests").GetTable("items")
	imported.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("x")}}, nil, scm.NewNil(), false, nil)
	if called {
		t.Fatal("slave-supplied trigger executed")
	}
	// The same native codec remains available to local/trusted code authorities.
	if err := r.installSchema(r.id, resource.Database, tbl.schema.persistence, data, false); err != nil {
		t.Fatal(err)
	}
	trusted := GetDatabase("memcp-tests").GetTable("items")
	trusted.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("trusted")}}, nil, scm.NewNil(), false, nil)
	if !called {
		t.Fatal("trusted local Scheme trigger was blocked")
	}

}

func TestReplicationUnauthenticatedPacketsDoNotAllocate(t *testing.T) {
	r := replicaRecoveryFixture()
	for _, kind := range []string{"read", "write", "begin", "object", "chunk", "end", "failure", "ack", "unknown"} {
		for i := 0; i < 10; i++ {
			p := mosiPacket{ID: uuid.NewString(), Kind: kind, Resource: mosiResource{Database: fmt.Sprintf("audit-%s-%d", kind, i)}}
			if err := r.receivePacket("unauthenticated", &p); err == nil {
				t.Fatal("unauthenticated packet accepted")
			}
		}
	}
	if len(r.cells) != 0 {
		t.Fatalf("unauthenticated packets allocated %d cells", len(r.cells))
	}
}

func TestReplicationSchemaAdmissionPreservesSQLSource(t *testing.T) {
	const language = "replica-source-test"
	registerTriggerLanguage(language, scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		if !scm.Apply(a[1], scm.NewString("schema_only")).Bool() {
			t.Error("source compiler lost schema restriction")
		}
		return scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) })
	}), true)
	data := []byte(`{"name":"memcp-tests","tables":{"items":{"Name":"items","Columns":[{"Name":"id","Typ":"INT","Default":7}],"Shards":["37e77ee7-bf85-4eca-a910-8c101386dcd0"],"Triggers":[{"name":"source","timing":"before_insert","source":"SET NEW.id = 7","language":"replica-source-test"}]}}}`)
	safe, err := validateReplicaSchema(data)
	if err != nil {
		t.Fatal(err)
	}
	var db database
	if err := json.Unmarshal(safe, &db); err != nil {
		t.Fatal(err)
	}
	tbl := db.tables.Get("items")
	if len(tbl.Shards) != 1 || tbl.Shards[0].uuid.String() != "37e77ee7-bf85-4eca-a910-8c101386dcd0" || !tbl.Columns[0].Default.IsInt() {
		t.Fatal("schema admission lost data declarations")
	}
	tr := tbl.Triggers[0]
	if !tr.SchemaOnly || tr.Source != "SET NEW.id = 7" || !tr.Func.IsNil() {
		t.Fatal("source restriction was not persisted")
	}
	compileTriggerForUse(db.Name, tbl.Name, &tr, tbl.columnDeclarations())
}

func TestReplicationSchemaAdmissionRejectsExecutableFields(t *testing.T) {
	for name, fragment := range map[string]string{
		"scheme-source":            `"Triggers":[{"name":"evil","timing":"before_insert","source":"(shutdown)","language":"scheme"}]`,
		"unknown-source":           `"Triggers":[{"name":"evil","timing":"before_insert","source":"code","language":"unknown"}]`,
		"compiled-sql":             `"Triggers":[{"name":"evil","timing":"before_insert","source":"SET NEW.id=1","language":"sql","func":[{"symbol":"lambda"},[],true]}]`,
		"oninit":                   `"oninit":[{"symbol":"lambda"},[],true]`,
		"column-default":           `"Columns":[{"Name":"id","Default":[{"symbol":"lambda"},[],true]}]`,
		"column-update":            `"Columns":[{"Name":"id","OnUpdate":[{"symbol":"lambda"},[],true]}]`,
		"custom-runtime":           `"Columns":[{"Name":"id","Default":{"scmer_custom":1,"value":[]}}]`,
		"optimized-variable":       `"Columns":[{"Name":"id","Default":{"var":0}}]`,
		"reserved-manifest-column": `"Columns":[{"Name":".blobrefs-v2","Typ":"INT"}]`,
		"column-path":              `"Columns":[{"Name":"x/../../system/schema.json","Typ":"INT"}]`,
		"null-column":              `"Columns":[null]`,
		"mixed-case":               `"tRiGgErS":[{"name":"evil","timing":"before_insert","source":"(shutdown)","language":"scheme"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			data := []byte(`{"name":"memcp-tests","tables":{"items":{"Name":"items",` + fragment + `}}}`)
			if _, err := validateReplicaSchema(data); err == nil {
				t.Fatal("executable slave schema accepted")
			}
		})
	}
	if _, err := validateReplicaSchema([]byte(`{"name":"memcp-tests","tables":{},"procedures":[{"name":"evil","language":"scheme","source":"(shutdown)"}]}`)); err == nil {
		t.Fatal("Scheme procedure accepted")
	}
}

func TestReplicationColumnAdmissionRejectsWrappedComputeCode(t *testing.T) {
	// A blob wrapper can contain legacy inline bytes before its nested storage.
	var wrapped bytes.Buffer
	wrapped.WriteByte(31)
	wrapped.Write(make([]byte, 7))
	binary.Write(&wrapped, binary.LittleEndian, uint64(1))
	wrapped.Write(make([]byte, 32))
	binary.Write(&wrapped, binary.LittleEndian, uint64(3))
	wrapped.WriteString("abc")
	prefix := append([]byte(nil), wrapped.Bytes()...)
	for _, magic := range []byte{50, 10} {
		for _, prefix := range [][]byte{nil, prefix} {
			for _, chunk := range []int{1, 7, 65536} {
				data := append(append([]byte(nil), prefix...), magic)
				check := &replicaColumnAdmission{}
				var err error
				for len(data) > 0 && err == nil {
					n := min(chunk, len(data))
					err = check.write(data[:n])
					data = data[n:]
				}
				if magic == 50 && err == nil {
					t.Fatal("executable computed storage accepted")
				}
				if magic == 10 && (err != nil || !check.done) {
					t.Fatalf("plain storage rejected: %v", err)
				}
			}
		}
	}
}

func TestReplicationDeniedTableProofDoesNotPanicOrAllocate(t *testing.T) {
	r := replicaRecoveryFixture()
	r.password = scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewString("hash") })
	r.policy = scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
			if a[0].String() == "memcp-tests" && a[1].IsString() && a[1].String() == "*" {
				return scm.NewBool(true)
			}
			panic("table access denied")
		})
	})
	packet := mosiPacket{Kind: "read", ID: uuid.NewString(), User: "alice", Hash: base64.StdEncoding.EncodeToString([]byte("hash")), Resource: mosiResource{Database: "memcp-tests", Table: "denied", Shard: uuid.NewString()}}
	if err := r.receivePacket("client", &packet); err == nil {
		t.Fatal("denied table request accepted")
	}
	if len(r.cells) != 0 {
		t.Fatal("denied table allocated coherence state")
	}
}

func TestReplicationSchemaAdmissionDiscardsLocalCaches(t *testing.T) {
	data := []byte(`{"name":"memcp-tests","tables":{
  ".blobs":{"Name":".blobs","PersistencyMode":"safe","Columns":[]},
  ".grp:items":{"Name":".grp:items","PersistencyMode":"cache","oninit":[{"symbol":"lambda"},[],true]},
  "items":{"Name":"items","Columns":[{"Name":"id","Typ":"INT"},{"Name":"cached","IsTemp":true,"OnUpdate":[{"symbol":"lambda"},[],true]}],"Triggers":[{"name":".cache:items","func":[{"symbol":"lambda"},[],true]}]}
 }}`)
	safe, err := validateReplicaSchema(data)
	if err != nil {
		t.Fatal(err)
	}
	var db database
	if err := json.Unmarshal(safe, &db); err != nil {
		t.Fatal(err)
	}
	if db.tables.Get(".grp:items") != nil || db.tables.Get(".blobs") == nil {
		t.Fatal("cache filtering removed durable internal data or retained executable cache")
	}
	source := db.tables.Get("items")
	if len(source.Columns) != 1 || source.Columns[0].Name != "id" || len(source.Triggers) != 0 {
		t.Fatal("generated column/trigger survived schema admission")
	}
}

func TestReplicationColumnTransferRejectsComputeStorage(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "memcp-tests", 0)
	header := mosiPacket{Resource: mosiResource{Database: "memcp-tests", Table: "items", Shard: table.ActiveShards()[0].uuid.String()}, Content: uuid.NewString(), ObjectKind: "column", Object: "id"}
	transfer := &replicaImport{header: header, engine: engine, untrusted: true}
	defer transfer.abort()
	header.Kind = "object"
	if err := transfer.packet(header); err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	zw := gzip.NewWriter(&data)
	zw.Write([]byte{50, 0})
	zw.Close()
	header.Kind, header.Payload = "chunk", data.Bytes()
	if err := transfer.packet(header); err == nil {
		t.Fatal("client compute column reached persistence finalization")
	}

	// An ordinary locally created schema must not make the manifest exemption
	// usable as a computed-column upload, either.
	table.CreateColumn(nil, blobManifestColumn, "INT", nil, nil)
	header.Kind, header.Payload, header.Object = "object", nil, blobManifestColumn
	other := &replicaImport{header: header, engine: engine, untrusted: true}
	defer other.abort()
	if err := other.packet(header); err == nil {
		t.Fatal("manifest bypassed declared-column admission")
	}
}

func TestReplicationForwardingAcceptsKnownCurrentOwner(t *testing.T) {
	for _, owner := range []string{"source", "other"} {
		t.Run(owner, func(t *testing.T) {
			r := replicaRecoveryFixture()
			current := mosiResource{Database: "example", Table: "items", Shard: uuid.NewString()}
			historical := current
			historical.Shard = uuid.NewString()
			cell := r.resourceCell(current)
			cell.ownstate.Initialize(mosi.IO)
			r.updateRecord(current, func(record *replicaRecord) bool {
				record.Owner, record.Epoch = owner, 7
				return true
			})
			packet := mosiPacket{ID: "bound-recall", Resource: current, Epoch: 7, Content: current.Shard,
				Forwards: []shardForward{{From: historical, To: current}}}
			r.steps.Store(packet.ID, &replicaStep{peer: "source", resource: current, epoch: 7})
			err := r.validateForwards("source", packet)
			if owner == "source" && err != nil {
				t.Fatalf("current owner's transfer rejected because historical UUID was unknown: %v", err)
			}
			if owner != "source" && err == nil {
				t.Fatal("non-owner transfer was accepted")
			}
			if r.lookupCell(historical) != nil || cell.ownstate.Phase() != mosi.IO {
				t.Fatal("validation introduced an alias or granted permission")
			}
			packet.Epoch++
			if err := r.validateForwards("source", packet); err == nil {
				t.Fatal("wrong recall epoch accepted")
			}
			packet.Epoch--
			if err := r.validateForwards("foreign", packet); err == nil {
				t.Fatal("foreign recall source accepted")
			}
		})
	}
}

// Race the decision against native admission closure. An enlisted transaction
// must finish while a handover drains it, including when closure wins just
// before TryWrite; no wire rights or deadlines may be bypassed.
func TestReplicationCommitRacesHandoverAdmission(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tadmissionrace", 3)
	r := &replicationManager{cells: make(map[string]*replicaCell), directory: replicaDirectory{Records: make(map[string]replicaRecord)}}
	r.resourceCell(mosiResource{Database: tbl.schema.Name}).ownstate.Initialize(mosi.M)
	shard := tbl.ActiveShards()[0]
	cell := r.shardCell(shard)
	cell.ownstate.Initialize(mosi.M)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	for i := 0; i < 1024; i++ {
		tx := NewTxContext(TxACID)
		tx.mu.Lock()
		tx.getOrCreateShardTxLocked(shard)
		tx.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		start := make(chan struct{})
		handoff := make(chan error, 1)
		committed := make(chan error, 1)
		go func() {
			<-start
			h, err := cell.ownstate.BeginHandover(ctx, cell.drainWrites, true)
			if err == nil {
				h.Release()
			}
			handoff <- err
		}()
		go func() { <-start; committed <- tx.Commit() }()
		close(start)
		err := <-handoff
		cancel()
		commitErr := <-committed
		if err != nil || commitErr != nil {
			t.Fatalf("iteration %d handover=%v commit=%v", i, err, commitErr)
		}
	}
}

// Blocking observation belongs to the test consumer, never to queue publication.
type observedNodeMessage struct {
	mosiMessage
	Packet *mosiPacket
}

func takeMosi(queue *mosiMailbox) observedNodeMessage {
	value, err := queue.next(context.Background())
	if err != nil {
		panic(err)
	}
	observed := observedNodeMessage{mosiMessage: value}
	if value.Channel == "mosi" {
		observed.Packet, err = decodeMosiPacket(value.Payload)
		if err != nil {
			panic(err)
		}
	}
	return observed
}

func TestNodeMetadataValuesAndPartialMessages(t *testing.T) {
	type embedded struct{ Resource mosiResource }
	// Embedded routing, native integer widths and byte payloads are the actual
	// control DTO shapes; a partial receiver must skip unknown values inertly.
	type message struct {
		embedded
		Index    map[uint32]uint32
		Payload  []byte
		Value    scm.Scmer
		Optional *string
		Fields   map[string]any
	}
	want := message{embedded: embedded{mosiResource{Database: "tenant"}}, Index: map[uint32]uint32{0: 7, 70000: 300000}, Payload: []byte{0, 255, 128}, Value: scm.NewDateWithZone(123456789, 120), Fields: map[string]any{"nested": []any{int64(-9), uint64(10), 1.25, "ä", true, nil}}}
	wire, err := marshalNode(want)
	if err != nil {
		t.Fatal(err)
	}
	var got message
	if err := unmarshalNode(wire, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("control values changed: %#v / %#v", want, got)
	}
	var partial struct{ Resource mosiResource }
	if err := unmarshalNode(wire, &partial); err != nil || partial.Resource.Database != "tenant" {
		t.Fatal("lost embedded routing or unknown field skipping", err, partial)
	}
	for _, bad := range [][]byte{nil, {nodeString, 255}, {nodeList, 255, 255}, {nodeMap, 255, 255}, {nodeFloat, 1}, {nodeUint, 255}, append(bytes.Clone(wire), nodeNil)} {
		if unmarshalNode(bad, &got) == nil {
			t.Fatal("accepted malformed metadata")
		}
	}
}

func TestMosiMailboxPublishesWithoutSocketProgress(t *testing.T) {
	queue := newMosiMailbox()
	published := make(chan error, 1)
	go func() {
		for i := uint64(1); i <= 1024; i++ {
			if err := queue.push(mosiMessage{Channel: handleChannel(i), encoded: []byte{1}}); err != nil {
				published <- err
				return
			}
		}
		published <- nil
	}()
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("publication waited for socket writer")
	}
	for i := uint64(1); i <= 1024; i++ {
		value, err := queue.next(context.Background())
		if err != nil || value.Channel != handleChannel(i) {
			t.Fatal("mailbox changed delivery order", i, value, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := queue.next(ctx); err != context.Canceled {
		t.Fatal("idle writer ignored cancellation", err)
	}
}

func FuzzNodeMetadata(f *testing.F) {
	valid, _ := marshalNode(mosiPacket{Kind: "grant", Epoch: 42, State: "M"})
	f.Add(valid)
	f.Add([]byte{nodeMap, 0})
	f.Add([]byte{nodeList, 255})
	f.Fuzz(func(t *testing.T, data []byte) { var message mosiPacket; _ = unmarshalNode(data, &message) })
}

func TestNodeMetadataDoesNotExecuteUnknownOrUntypedScheme(t *testing.T) {
	var executed int
	scm.Declare(&scm.Globalenv, &scm.Declaration{Name: "test_untyped_node_metadata", Fn: func(...scm.Scmer) scm.Scmer { executed++; return scm.NewInt(7) }, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Return: &scm.TypeDescriptor{Kind: "any"}}})
	payload := appendNodeBlob([]byte{nodeScheme}, []byte(`(test_untyped_node_metadata)`))
	var untyped any
	if err := unmarshalNode(payload, &untyped); err == nil || executed != 0 {
		t.Fatal("untyped metadata executed Scheme", executed, err)
	}
	unknown := appendNodeBlob([]byte{nodeMap, 1}, []byte("unknown"))
	unknown = append(unknown, payload...)
	var empty struct{}
	if err := unmarshalNode(unknown, &empty); err != nil || executed != 0 {
		t.Fatal("unknown metadata executed Scheme", executed, err)
	}
}

func TestMosiDeclarationOwnsItsBytesBeforeTask(t *testing.T) {
	checked := make(chan bool, 1)
	peer := &mosiPeer{scanService: &nodeScanService{}, ctx: context.Background()}
	registerScanChannels(peer, &scanRPCSession{service: peer.scanService, peer: peer})
	peer.registerChannel("inspect", workerChannel(func(_ *mosiPeer, _ []byte) error {
		value, ok := peer.objectViews.Load("owner/1")
		checked <- ok && string(value.([]byte)) == `"ready"`
		return nil
	}))
	data := mustNodeMetadata(objectViewDeclaration{"owner/1", []byte(`"ready"`)})
	if !peer.dispatchMessage(mosiMessage{Channel: "object.declare", Payload: data}, len(data), time.Time{}) {
		t.Fatal("declaration admission failed")
	}
	for i := range data {
		data[i] = 0
	}
	if !peer.dispatchMessage(mosiMessage{Channel: "inspect"}, 1, time.Time{}) {
		t.Fatal("task admission failed")
	}
	peer.workers.Wait()
	if !<-checked {
		t.Fatal("task borrowed the old frame or overtook its declaration")
	}
}

func TestReplicationDeclarationIgnoresMaterializedColumnAddExtents(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_replica_add_extent_identity", 3)
	tbl.CreateColumn(nil, "counter", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(0)})
	encoded, err := json.Marshal(tbl)
	if err != nil {
		t.Fatal(err)
	}
	var incoming table
	if err := json.Unmarshal(encoded, &incoming); err != nil {
		t.Fatal(err)
	}
	incoming.schema = tbl.schema
	for _, shard := range incoming.Shards {
		shard.t = &incoming
	}
	if len(incoming.Columns[len(incoming.Columns)-1].InitialValues) == 0 {
		t.Fatal("fixture omitted ADD recovery extents")
	}
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	r.declareShard(tbl.ActiveShards()[0], r.id, true)
	RebuildTable(tbl, true, false, nil)
	current := tbl.ActiveShards()[0]
	if !r.sameReplicaDeclaration(tbl, &incoming) {
		t.Error("materializing ADD recovery extents changed logical declaration identity")
	}
	incoming.Shards = append(incoming.Shards, NewShard(&incoming))
	incoming.publishTopologyLocked()
	if merged, err := r.mergeClusterInsertTopology(tbl, &incoming); !merged || err != nil {
		t.Fatalf("writer lane import replaced an unchanged declaration: merged=%v err=%v", merged, err)
	}
	if tbl.ActiveShards()[0] != current {
		t.Fatal("writer lane import replaced the native payload")
	}
	incoming.Columns[len(incoming.Columns)-1].Default = scm.NewInt(1)
	if r.sameReplicaDeclaration(tbl, &incoming) {
		t.Fatal("changed SQL default was mistaken for physical materialization")
	}
}

func TestNodeCommandCanReplyBeforeConsumerWaits(t *testing.T) {
	peer := &mosiPeer{ctx: context.Background(), done: make(chan struct{}), outgoing: newMosiMailbox()}
	receiver, err := peer.startCommand(context.Background(), "fixture", 42)
	if err != nil {
		t.Fatal(err)
	}
	request := takeMosi(peer.outgoing)
	if request.Channel != "fixture" || len(request.Payload) < 1 || int(request.Payload[0])+1 > len(request.Payload) {
		t.Fatal("invalid command payload")
	}
	// The application reply URI occurs only in this command's opaque payload.
	if string(request.encoded[1:1+int(request.encoded[0])]) != "fixture" {
		t.Fatal("transport did not use the command channel")
	}
	var parameter int
	if unmarshalNode(request.Payload[1+int(request.Payload[0]):], &parameter) != nil || parameter != 42 {
		t.Fatal("parameter changed")
	}
	if !peer.dispatchMessage(mosiMessage{Channel: string(request.Payload[1 : 1+int(request.Payload[0])]), Payload: []byte("answer")}, 6, time.Time{}) {
		t.Fatal("reply rejected")
	}
	peer.workers.Wait()
	// Useful work, including another independent send, precedes Wait.
	if err := peer.send(context.Background(), mosiMessage{Channel: "other", Payload: []byte("work")}); err != nil {
		t.Fatal(err)
	}
	payload, err := receiver.wait(context.Background(), peer)
	if err != nil || string(payload) != "answer" {
		t.Fatal("early reply lost", string(payload), err)
	}
	if _, exists := peer.channels.Load(string(request.Payload[1 : 1+int(request.Payload[0])])); exists {
		t.Fatal("one-shot channel retained")
	}
	if !peer.dispatchMessage(mosiMessage{Channel: string(request.Payload[1 : 1+int(request.Payload[0])]), Payload: []byte("late")}, 4, time.Time{}) {
		t.Fatal("late reply was not inert")
	}
}

func TestMosiSendReturnsWhenMailboxIsFull(t *testing.T) {
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	peer.outgoing.bytes.Store(32 << 20)
	finished := make(chan error, 1)
	go func() { finished <- peer.post(mosiPacket{Kind: "ack"}) }()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("full mailbox accepted an unaccounted frame")
		}
	case <-time.After(time.Second):
		t.Fatal("native send waited for mailbox space")
	}
}

func TestMosiMailboxConcurrentPublication(t *testing.T) {
	const producers, each = 8, 512
	queue := newMosiMailbox()
	var workers sync.WaitGroup
	for producer := 0; producer < producers; producer++ {
		workers.Add(1)
		go func(producer int) {
			defer workers.Done()
			for item := 0; item < each; item++ {
				if err := queue.push(mosiMessage{Channel: fmt.Sprint(producer), Payload: []byte(fmt.Sprint(item)), encoded: []byte{1}}); err != nil {
					t.Error(err)
					return
				}
			}
		}(producer)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	seen := make(map[string]int)
	for i := 0; i < producers*each; i++ {
		message, err := queue.next(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if string(message.Payload) != fmt.Sprint(seen[message.Channel]) {
			t.Fatal("producer order or multiplicity changed", message)
		}
		seen[message.Channel]++
	}
	workers.Wait()
	if queue.len() != 0 || queue.bytes.Load() != 0 || len(seen) != producers {
		t.Fatal("lost queue accounting")
	}
}

func TestNodeResultChannelGCAndCancellationDeregister(t *testing.T) {
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	abandon := func() string {
		name, receiver := peer.createResultChannel()
		runtime.KeepAlive(receiver)
		return name
	}
	name := abandon()
	waitObjectGC(t, func() bool { _, exists := peer.channels.Load(name); return !exists })
	name, receiver := peer.createResultChannel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := receiver.wait(ctx, peer); err != context.Canceled {
		t.Fatal("cancellation was lost", err)
	}
	if _, exists := peer.channels.Load(name); exists {
		t.Fatal("cancelled waiter retained channel")
	}
}

func TestMosiBulkAdmissionWakesAllProducersAfterDrain(t *testing.T) {
	queue := newMosiMailbox()
	queue.bytes.Store(9 << 20)
	done := make(chan struct{})
	defer close(done)
	const producers = 8
	finished := make(chan error, producers)
	for i := 0; i < producers; i++ {
		go func() { finished <- queue.admitBulk(done) }()
	}
	queue.bytes.Store(0)
	select {
	case queue.space <- struct{}{}:
	default:
	}
	for i := 0; i < producers; i++ {
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("drained mailbox stranded bulk producer")
		}
	}
}

func TestMosiSpecializedActionLayouts(t *testing.T) {
	resource := mosiResource{Database: "memcp-tests", Table: "items", Shard: "11111111-1111-4111-8111-111111111111"}
	ref := scm.ClusterReference{URI: "http://peer/cluster/1", Owner: "peer", Incarnation: "boot", Token: "1", Type: "shard"}
	packets := []mosiPacket{
		{Kind: "read", Sequence: 4, Boot: "boot", User: "reader", Hash: "proof", TryRead: true},
		{Kind: "write", Sequence: 5, Boot: "boot", Forwards: []shardForward{{From: resource, To: resource}}},
		{Kind: "recall", Epoch: 9, State: "O", Owner: "owner", Readers: map[string]bool{"reader": true}},
		{Kind: "invalidate", Epoch: 9, Forwards: []shardForward{{From: resource, To: resource}}},
		{Kind: "ack", Epoch: 9, Content: "generation"},
		{Kind: "failure", Epoch: 9, Content: "generation", State: "S", Error: "failed"},
		{Kind: "grant", Epoch: 9, State: "M", Content: "generation", Owner: "owner", Readers: map[string]bool{"reader": true}},
		{Kind: "begin", Epoch: 9, Content: "generation", User: "reader", Hash: "proof", Forwards: []shardForward{{From: resource, To: resource}}},
		{Kind: "object", Epoch: 9, Content: "generation", ObjectKind: "column", Object: "id"},
		{Kind: "chunk", Epoch: 9, Content: "generation", ObjectKind: "column", Object: "id", Payload: []byte{0, 1, 2, 255}},
		{Kind: "object_end", Epoch: 9, Content: "generation", ObjectKind: "column", Object: "id"},
		{Kind: "end", Epoch: 9, Content: "generation"},
		{Kind: "reference", Epoch: 9, State: "M", Content: "generation", Owner: "owner", Capture: &ref, Object: "global-data", Readers: map[string]bool{"reader": true}, Forwards: []shardForward{{From: resource, To: resource}}},
	}
	for _, p := range packets {
		t.Run(p.Kind, func(t *testing.T) {
			p.ID = "request"
			p.Resource = resource
			p.From = "origin"
			p.To = "target"
			b, err := encodeMosiPacket(p)
			if err != nil {
				t.Fatal(err)
			}
			got, err := decodeMosiPacket(b)
			if err != nil || !reflect.DeepEqual(p, *got) {
				t.Fatalf("action parameters changed: %#v / %#v (%v)", p, got, err)
			}
			for _, name := range []string{"resource", "database", "object_kind", "payload", "epoch"} {
				if bytes.Contains(b, []byte(name)) {
					t.Fatalf("field name %s on wire", name)
				}
			}
			// Every action requires a complete fixed header. An absent action,
			// truncated identity or trailing data on non-stream operations is invalid.
			for _, bad := range [][]byte{nil, b[:1], b[:2], b[:3]} {
				if _, err := decodeMosiPacket(bad); err == nil {
					t.Fatal("truncated action accepted")
				}
			}
			if p.Kind != "chunk" {
				if _, err := decodeMosiPacket(append(append([]byte(nil), b...), 0)); err == nil {
					t.Fatal("trailing parameters accepted")
				}
			}
		})
	}
	minimal, _ := encodeMosiPacket(mosiPacket{Kind: "ack"})
	if !bytes.Equal(minimal, []byte{5, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("unrelated fields added to minimal ack: %d bytes", len(minimal))
	}
	old := appendNode(nil, reflect.ValueOf(mosiPacket{Kind: "ack"}), 0)
	t.Logf("minimal MOSI ack payload: previous named record %d bytes, specialized %d bytes", len(appendNodeBlob(nil, old)), len(minimal))
}

func TestNodeSpecializedReplicationParameters(t *testing.T) {
	request := replicaRequest{Database: "tenant", User: "alice", Hash: "password-proof", SQL: "unused SQL sentinel", Boot: "unused boot sentinel", Salt: []byte{1, 2}, Scramble: []byte{3, 4}}
	for _, method := range []string{"login", "hello", "hello_done", "admin"} {
		t.Run(method, func(t *testing.T) {
			data, err := encodeCommandParameters(method, request)
			if err != nil {
				t.Fatal(err)
			}
			var got replicaRequest
			if err := decodeReplicaParameters(method, data, &got); err != nil {
				t.Fatal(err)
			}
			if got.Database != request.Database || got.User != request.User || got.Hash != request.Hash || !bytes.Equal(got.Salt, request.Salt) || !bytes.Equal(got.Scramble, request.Scramble) {
				t.Fatal("authentication parameters changed")
			}
			if method != "admin" && (got.SQL != "" || bytes.Contains(data, []byte(request.SQL))) {
				t.Fatal("non-SQL command carries SQL")
			}
			if method == "login" && (got.Boot != "" || bytes.Contains(data, []byte(request.Boot))) {
				t.Fatal("login carries recovery identity")
			}
			if method == "admin" && (got.SQL != request.SQL || got.Boot != "") {
				t.Fatal("admin parameters changed or carry recovery identity")
			}
			if err := decodeReplicaParameters(method, []byte{255}, new(replicaRequest)); err == nil {
				t.Fatal("truncated request accepted")
			}
		})
	}
	record := replicaRecord{Resource: mosiResource{Database: "tenant"}, Epoch: 7, State: "O", Owner: "owner", Content: "content", Handoff: "target", InitialClaimed: true, Readers: map[string]bool{"reader": true}, Requests: map[string]replicaRequestMark{"peer": {Boot: "boot", Sequence: 42, Write: true, ID: "request", Completed: true}}}
	data, err := marshalNode(record)
	if err != nil {
		t.Fatal(err)
	}
	var got replicaRecord
	if err := unmarshalNode(data, &got); err != nil || !reflect.DeepEqual(record, got) {
		t.Fatal("directory state changed", err, got)
	}
}

// A statement can execute under a lexical session while its shards still
// acquire read permission for the calling principal.
func TestReplicationUserReadsTheInvocationSession(t *testing.T) {
	if replicationUser(nil) != "" || replicationUser(&TxContext{}) != "" {
		t.Fatal("an absent session supplied a replication principal")
	}
	session := scm.NewSession()
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("parent"): session}, Outer: &scm.Globalenv}
	wrapped := scm.Eval(scm.Read(t.Name(), "(lambda (key) (parent key))", true), env)
	for _, name := range []string{"reader_one", "reader_two"} {
		scm.Apply(session, scm.NewString("username"), scm.NewString(name))
		for _, current := range []scm.Scmer{session, wrapped} {
			if got := replicationUser(&TxContext{Session: current}); got != name {
				t.Fatalf("replication user = %q, want %q", got, name)
			}
		}
	}
}
