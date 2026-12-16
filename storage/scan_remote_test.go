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
import "sync"
import "time"
import "bytes"
import "reflect"
import "context"
import "runtime"
import "strings"
import "testing"
import "net/http"
import "sync/atomic"
import "encoding/json"
import "net/http/httptest"
import "github.com/google/uuid"
import "github.com/gorilla/websocket"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

const testScanSecret = "scan-test-secret-32-bytes-constant"

func TestOrderedFinishWindowCancelsFetchesAndJoinsReplies(t *testing.T) {
	count := orderedFinishWindow + 5
	queues := make([]*shardqueue, count)
	started := make(chan time.Time, count)
	ackStarted := make(chan struct{}, count)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var active, maximum, acknowledgements atomic.Int32
	for i := range queues {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		remote := &remoteOrderQueue{ctx: ctx, cancel: cancel, next: 16, total: 32,
			rows: map[uint32][]scm.Scmer{1: {scm.NewInt(1)}}}
		remote.run = &remoteOrderedRun{handle: scm.ClusterHandle{Call: func(ctx context.Context, request scm.ClusterRequest) (scm.Scmer, error) {
			if request.Method == "ack" {
				ackStarted <- struct{}{}
				<-ctx.Done()
				acknowledgements.Add(1)
				return scm.NewNil(), ctx.Err()
			}
			if request.Method != "finish" {
				t.Errorf("unexpected cleanup method %q", request.Method)
			}
			for _, queue := range queues {
				if queue.remote.ctx.Err() == nil {
					t.Error("finish preceded cancellation of another shard's fetch")
				}
			}
			deadline, ok := ctx.Deadline()
			if !ok || ctx.Err() != nil {
				t.Error("finish did not receive an independent cleanup deadline")
			}
			n := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); n > old; old = maximum.Load() {
				if maximum.CompareAndSwap(old, n) {
					break
				}
			}
			started <- deadline
			select {
			case <-release:
				return scm.NewNil(), nil
			case <-ctx.Done():
				return scm.NewNil(), ctx.Err()
			}
		}}}
		queues[i] = &shardqueue{remote: remote}
		remote.prefetch()
	}
	for range count {
		select {
		case <-ackStarted:
		case <-time.After(time.Second):
			t.Fatal("speculative fetch did not start")
		}
	}
	done := make(chan any, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		defer func() { done <- recover() }()
		closeOrderedQueues(queues)
	}()
	defer func() {
		releaseOnce.Do(func() { close(release) })
		<-joined
	}()
	var deadline time.Time
	for range orderedFinishWindow {
		select {
		case current := <-started:
			if deadline.IsZero() {
				deadline = current
			} else if !deadline.Equal(current) {
				t.Fatal("finish collectors have different cleanup deadlines")
			}
		case failure := <-done:
			t.Fatal("cleanup returned before its finish replies", failure)
		case <-time.After(time.Second):
			t.Fatal("independent finish requests waited for an earlier reply")
		}
	}
	select {
	case <-started:
		t.Fatal("cleanup exceeded its in-flight window")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case failure := <-done:
		if failure != nil {
			t.Fatal(failure)
		}
	case <-time.After(time.Second):
		t.Fatal("cleanup did not join its collectors")
	}
	for range count - orderedFinishWindow {
		if current := <-started; !deadline.Equal(current) {
			t.Fatal("a later finish batch received a new timeout")
		}
	}
	if maximum.Load() != orderedFinishWindow || active.Load() != 0 || acknowledgements.Load() != int32(count) {
		t.Fatal("cleanup left an active callback or missed fetch completion")
	}
	for _, queue := range queues {
		if queue.remote.cancel != nil || queue.remote.pending != nil || queue.remote.rows != nil {
			t.Fatal("cleanup retained invocation-owned state")
		}
	}
}

func TestOrderedFinishPanicStillJoinsOtherQueues(t *testing.T) {
	queues := make([]*shardqueue, orderedFinishWindow+5)
	var finished atomic.Int32
	for i := range queues {
		ctx, cancel := context.WithCancel(context.Background())
		remote := &remoteOrderQueue{ctx: ctx, cancel: cancel, rows: map[uint32][]scm.Scmer{1: {scm.NewInt(1)}}}
		remote.run = &remoteOrderedRun{handle: scm.ClusterHandle{Call: func(context.Context, scm.ClusterRequest) (scm.Scmer, error) {
			finished.Add(1)
			if i == 0 {
				panic("finish response panic")
			}
			return scm.NewNil(), fmt.Errorf("finish rejected")
		}}}
		queues[i] = &shardqueue{remote: remote}
	}
	var failure any
	func() {
		defer func() { failure = recover() }()
		closeOrderedQueues(queues)
	}()
	if failure != "finish response panic" || finished.Load() != int32(len(queues)) {
		t.Fatal("cleanup panic escaped before other shard jobs finished", failure, finished.Load())
	}
	for _, queue := range queues {
		if queue.remote.cancel != nil || queue.remote.rows != nil {
			t.Fatal("cleanup panic retained a shard job")
		}
	}
}

func TestOrderedLocalCleanupDoesNotAllocate(t *testing.T) {
	queues := []*shardqueue{{}, {}}
	if allocations := testing.AllocsPerRun(100, func() { closeOrderedQueues(queues) }); allocations != 0 {
		t.Fatalf("local cleanup allocated %g objects", allocations)
	}
}

func TestRemoteOutputBatchesSplitBeforeDispatch(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_wide_output", 0)
	values := make([][]scm.Scmer, 64)
	want := make(map[string]int, len(values))
	for i := range values {
		payload := strings.Repeat("wide-output-", 3000) + fmt.Sprint(i)
		values[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewString(payload)}
		want[payload]++
	}
	tbl.Insert([]string{"id", "payload"}, values, nil, scm.NewNil(), false, nil)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int, len(values))
	result := scm.NewBool(true)
	output := scm.NewClusterCallback(context.Background(), func(args ...scm.Scmer) scm.Scmer {
		got[args[0].String()]++
		return result
	}, &result)
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("output"): output}, Outer: &scm.Globalenv}
	mapReduce := scm.Eval(scm.Read(t.Name(), `(lambda (acc payload) (output payload))`, true), env)
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	invocation := shardScanInvocation{mapReduce: mapReduce, callbackCols: []string{"payload"}, neutral: scm.NewInt(0)}
	response := invocation.delegate(stub, shardReadDelegation{target})
	if response.err.r != nil {
		t.Fatal(response.err.r)
	}
	if response.outCount != 64 || len(got) != len(want) {
		t.Fatal("wide output lost rows", response.outCount, len(got))
	}
	for value, count := range want {
		if got[value] != count {
			t.Fatal("split output changed multiplicity", got[value], count)
		}
	}
	select {
	case <-peer.done:
		t.Fatal("unsent oversized batch closed the connection")
	default:
	}
}

func TestRemoteScanWithoutCombinerExecutesCallbackAndSubscanOnWorker(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_callback_worker", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	var calls, nestedSum, outputSum atomic.Int64
	const callback = "test_remote_callback_subscan"
	scm.Declare(&scm.Globalenv, &scm.Declaration{Name: callback, Fn: func(args ...scm.Scmer) scm.Scmer {
		tx := scmerToTxContext(args[0])
		if tx == nil || tx.queryInfo.Load() == nil || *tx.queryInfo.Load() != "remote shard reduction" {
			panic("MapReducer returned to the coordinator")
		}
		// A nested ordinary scan starts with the worker's invocation context.
		// Its result and side effect must occur exactly once per outer row.
		condition := scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) })
		add := scm.Globalenv.Vars[scm.Symbol("+")]
		sum := tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, condition, []string{"id"}, add, scm.NewInt(0), add, false)
		calls.Add(1)
		nestedSum.Add(sum.Int())
		return args[1]
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "any"}}, Return: &scm.TypeDescriptor{Kind: "any"}}})
	output := scm.NewClusterCallback(context.Background(), func(args ...scm.Scmer) scm.Scmer {
		outputSum.Add(args[0].Int())
		return scm.NewBool(true)
	}, nil)
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("output"): output}, Outer: &scm.Globalenv}
	mapReduce := scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (output (test_remote_callback_subscan nil id)))`, true), env)
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	invocation := shardScanInvocation{mapReduce: mapReduce, callbackCols: []string{"id"}, neutral: scm.NewInt(0)}
	result := invocation.delegate(stub, shardReadDelegation{target})
	if result.err.r != nil {
		t.Fatal(result.err.r)
	}
	if result.outCount != 4 || calls.Load() != 4 || nestedSum.Load() != 40 || outputSum.Load() != 10 {
		t.Fatalf("rows=%d callbacks=%d nested sum=%d output sum=%d", result.outCount, calls.Load(), nestedSum.Load(), outputSum.Load())
	}
	if tbl.ActiveShards()[0].cacheReaders.Load() != 0 || tbl.activeTopology().operations.Load() != 0 {
		t.Fatal("worker callback or nested scan retained its input")
	}
}

// A cancelled delegated scan must join callbacks which already entered the
// owner's native sink before query-owned output state can be released.
func TestRemoteMutationWithoutSourceTransactionFinalizesNativeState(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint("failure=", fail), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "tremote_no_tx", 4)
			peer, service, _ := setupRemoteScanConnection(t)
			var parts remoteScanDescription
			if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
				t.Fatal(err)
			}
			body := `(lambda (acc update) (begin (update) (+ acc 1)))`
			if fail {
				body = `(lambda (acc update) (begin (update) (error "remote mutation failure")))`
			}
			stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
			target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
			stub.scanTarget.Store(target)
			invocation := shardScanInvocation{mapReduce: scm.Eval(scm.Read(t.Name(), body, true), &scm.Globalenv), callbackCols: []string{"$update"}, neutral: scm.NewInt(0)}
			result := invocation.delegate(stub, shardReadDelegation{target})
			if fail && result.err.r == nil {
				t.Fatal("remote mutation failure was swallowed")
			}
			if !fail && (result.err.r != nil || result.res.Int() != 4) {
				t.Fatalf("remote delete: %+v", result)
			}
			shard := tbl.ActiveShards()[0]
			want := uint32(0)
			if fail {
				want = 4
			}
			if shard.Count() != want || shard.activeTransactions.Load() != 0 {
				t.Fatalf("remote mutation left count=%d active transactions=%d; want count=%d and no active transaction", shard.Count(), shard.activeTransactions.Load(), want)
			}
		})
	}
}

func TestRemoteCallbackCancellationJoinsOwnerInvocation(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		t.Run(fmt.Sprint("buffered=", buffered), func(t *testing.T) {
			for _, disconnect := range []bool{false, true} {
				t.Run(fmt.Sprint("disconnect=", disconnect), func(t *testing.T) {
					testRemoteCallbackCancellationJoinsOwnerInvocation(t, buffered, disconnect)
				})
			}
		})
	}
}

func testRemoteCallbackCancellationJoinsOwnerInvocation(t *testing.T, buffered, disconnect bool) {
	tbl, _ := createDurabilityTestTable(t, "tremote_callback_join", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, release, callbackDone := make(chan struct{}, 4), make(chan struct{}), make(chan struct{}, 4)
	var batchResult *scm.Scmer
	if buffered {
		result := scm.NewBool(true)
		batchResult = &result
	}
	output := scm.NewClusterCallback(ctx, func(args ...scm.Scmer) scm.Scmer {
		entered <- struct{}{}
		<-release
		callbackDone <- struct{}{}
		return scm.NewBool(true)
	}, batchResult)
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("output"): output}, Outer: &scm.Globalenv}
	reducer := scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (output id))`, true), env)
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: ctx, prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	invocation := shardScanInvocation{mapReduce: reducer, callbackCols: []string{"id"}, neutral: scm.NewInt(0)}
	done := make(chan struct{})
	ownerEntered := false
	go func() {
		defer close(done)
		invocation.delegate(stub, shardReadDelegation{target})
	}()
	defer func() {
		close(release)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("scan did not finish after releasing output")
		}
		if ownerEntered {
			select {
			case <-callbackDone:
			case <-time.After(5 * time.Second):
				t.Error("owner callback did not finish after releasing output")
			}
		}
	}()
	select {
	case <-entered:
		ownerEntered = true
	case <-done:
		t.Fatal("scan finished before entering its output callback")
	case <-time.After(5 * time.Second):
		t.Fatal("output callback did not start")
	}
	if disconnect {
		peer.close()
	} else {
		cancel()
	}
	select {
	case <-done:
		t.Error("cancelled scan returned while owner callback was still running")
	case <-time.After(100 * time.Millisecond):
		// The invocation correctly waits for the native sink; release it in
		// the deferred cleanup and require the scan to join there.
	}
}

func setupRemoteScanConnection(t *testing.T) (*mosiPeer, *nodeScanService, string) {
	t.Helper()
	old := nodeScans.Swap(nil)
	if err := startNodeScans(testScanSecret); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/cluster", serveMosiHTTP)
	server := httptest.NewServer(mux)
	client := &nodeScanService{id: uuid.NewString(), secret: []byte(testScanSecret), peers: make(map[*mosiPeer]bool)}
	peer, _, err := client.connect(context.Background(), server.URL+"/cluster")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.stop()
		StopNodeScans()
		nodeScans.Store(old)
		server.Close()
	})
	return peer, client, server.URL + "/cluster"
}
func makeRemoteScanTask(t *testing.T, shard remoteScanShard) remoteScanTask {
	t.Helper()
	encode := func(source string) []byte {
		data, err := scm.MarshalProcedure(scm.Eval(scm.Read(t.Name(), source, true), &scm.Globalenv))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	return remoteScanTask{Version: scanWireVersion, Shard: shard, FilterColumns: []string{"id"}, Filter: encode(`(lambda (id) (> id 1))`), MapColumns: []string{"id"}, MapReducer: encode(`(lambda (acc id) (+ acc id))`), Neutral: []byte(`0`)}
}
func TestRemoteScanRPCExecutesReductionWithNativeExtent(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremotescanrpc", 4)
	RebuildTable(tbl, true, false, nil)
	peer, _, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 {
		t.Fatal("expected one shard")
	}
	// Describing a generation does not freeze its append-only delta. The native
	// operator captures its input extent when execution starts.
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1000), scm.NewString("future")}}, nil, scm.NewNil(), false, nil)
	task := makeRemoteScanTask(t, parts[0].remoteScanShard)
	var response remoteScanResult
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err != nil {
		t.Fatal(err)
	}
	value, err := schemeValue(response.Value).reconstruct()
	if err != nil {
		t.Fatal(err)
	}
	if value.Int() != 1009 || response.OutCount != 4 || response.Shard != parts[0].remoteScanShard {
		t.Fatalf("wrong reduction or task identity: %+v", response)
	}

	task.Shard.Resource.Shard = uuid.NewString()
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err == nil || !strings.Contains(err.Error(), "shard disappeared") {
		t.Fatalf("stale generation: %v", err)
	}
	for _, shard := range tbl.ActiveShards() {
		if shard.activeScanners.Load() != 0 || shard.cacheReaders.Load() != 0 {
			t.Fatal("RPC leaked a scan or payload lease")
		}
	}
	if tbl.activeTopology().operations.Load() != 0 {
		t.Fatal("RPC leaked topology registration")
	}
}

// A factory is a normal serialized closure in the existing initializer slot.
// Each remote invocation constructs its own state; captures are materialized
// through the same decoder as the filter and reducer before execution begins.
func TestRemoteScanInitializerFactory(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremotescaninitializer", 4)
	peer, _, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	factory := scm.Eval(scm.Read(t.Name(), `(begin (define initial 10) (lambda () initial))`, true), &scm.Globalenv)
	for i := 0; i < 2; i++ {
		task := makeRemoteScanTask(t, parts[0].remoteScanShard)
		var err error
		encoded, failure := freezeScanValue(factory, new(scm.SerializationContext))
		task.Neutral, err = []byte(encoded), failure
		if err != nil {
			t.Fatal(err)
		}
		var response remoteScanResult
		if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err != nil {
			t.Fatal(err)
		}
		value, err := schemeValue(response.Value).reconstruct()
		if err != nil || value.Int() != 19 {
			t.Fatalf("result=%s err=%v", scm.String(value), err)
		}
	}
}

func TestRemoteScanTransportsListsAndRejectsWrongSecret(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremotescanreject", 2)
	peer, _, endpoint := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	task := makeRemoteScanTask(t, parts[0].remoteScanShard)
	task.Neutral = []byte(`'()`)
	data, err := scm.MarshalProcedure(scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (append acc (list id)))`, true), &scm.Globalenv))
	if err != nil {
		t.Fatal(err)
	}
	task.MapReducer = data
	var response remoteScanResult
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err != nil {
		t.Fatal(err)
	}
	list, err := schemeValue(response.Value).reconstruct()
	if err != nil || len(list.Slice()) != 1 || list.Slice()[0].Slice()[0].Int() != 2 {
		t.Fatal("list result changed", list, err)
	}
	wrong := &nodeScanService{id: uuid.NewString(), secret: []byte("different-node-secret"), peers: make(map[*mosiPeer]bool)}
	if _, _, err := wrong.connect(context.Background(), endpoint); err == nil {
		wrong.stop()
		t.Fatal("wrong node secret accepted")
	}
	// An unauthenticated node may receive a public challenge, never the secret
	// or a scan result. Sending a task instead of proof closes that connection.
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{mosiSubprotocol}
	address, _ := mosiEndpointURL(endpoint)
	conn, _, err := dialer.Dial(address, http.Header{"X-Memcp-Role": []string{"scan"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, challenge, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(challenge), testScanSecret) {
		t.Fatal("challenge leaked the node secret")
	}
	if err := scanAuthMessage(conn, "scan.execute", task); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("unauthenticated scan received a response")
	}
}

func TestClusterAuthenticationRejectsReplayedProof(t *testing.T) {
	_, _, endpoint := setupRemoteScanConnection(t)
	address, _ := mosiEndpointURL(endpoint)
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{mosiSubprotocol}
	dial := func() *websocket.Conn {
		conn, _, err := dialer.Dial(address, http.Header{"X-Memcp-Role": []string{"scan"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	first := dial()
	var original scanChallenge
	if err := readScanAuth(first, "scan.challenge", &original); err != nil {
		t.Fatal(err)
	}
	client := scanChallenge{Version: scanWireVersion, Node: uuid.NewString(), Boot: uuid.NewString(), Nonce: uuid.NewString(), Return: "scan.accept"}
	client.Proof = scanAuthProof([]byte(testScanSecret), "client", original, client)
	first.Close()
	second := dial()
	var fresh scanChallenge
	if err := readScanAuth(second, "scan.challenge", &fresh); err != nil {
		t.Fatal(err)
	}
	if fresh.Nonce == original.Nonce {
		t.Fatal("authentication reused its server nonce")
	}
	if err := scanAuthMessage(second, "scan.proof", client); err != nil {
		t.Fatal(err)
	}
	if _, _, err := second.ReadMessage(); err == nil {
		t.Fatal("a proof for an older challenge authenticated a fresh connection")
	}
}

func TestRemoteScanMessagesHaveNoRPCHandle(t *testing.T) {
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox()}
	id := uuid.NewString()
	if err := postScanMessage(context.Background(), peer, "scan.cancel", id); err != nil {
		t.Fatal(err)
	}
	message := takeMosi(peer.outgoing)
	if message.Channel != "scan.cancel" {
		t.Fatal("fire-and-forget message allocated an RPC handle")
	}
	var decoded string
	if err := unmarshalNode(message.Payload, &decoded); err != nil || decoded != id {
		t.Fatal("return channel identity changed")
	}
}

func TestRemoteScanReturnChannelDeliversResultsAndPanics(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_scan_return_channel", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	executor := &peerScanExecutor{peer: peer, ctx: context.Background()}
	result := executor.dispatch(makeRemoteScanTask(t, parts[0].remoteScanShard))
	value, err := schemeValue(result.Value).reconstruct()
	if err != nil || value.Int() != 9 {
		t.Fatalf("wrong return channel result: %v, %v", value, err)
	}
	task := makeRemoteScanTask(t, parts[0].remoteScanShard)

	task.MapReducer, err = scm.MarshalProcedure(scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (error "worker panic"))`, true), &scm.Globalenv))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			failure := recover()
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "worker panic") {
				t.Fatalf("worker panic not forwarded: %v", failure)
			}
		}()
		executor.dispatch(task)
	}()
	service.handles.Range(func(key, value any) bool {
		t.Errorf("completed return channel retained: %v", key)
		return true
	})
}

func TestRemoteScanCancellationBeforeDispatchAndAfterCompletion(t *testing.T) {
	var registry scanTaskRegistry
	id := uuid.NewString()
	registry.cancelTask(id)
	if _, err := registry.begin(context.Background(), id); err == nil {
		t.Fatal("cancel-before-dispatch admitted work")
	}
	id = uuid.NewString()
	scope, err := registry.begin(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	registry.cancelTask(id)
	if scope.ctx.Err() != context.Canceled {
		t.Fatal("active scope did not forward cancellation")
	}
	registry.finish(id)
	registry.cancelTask(id)
	if _, err := registry.begin(context.Background(), id); err == nil {
		t.Fatal("late cancellation permitted replay")
	}
	for i := 0; i < 2048; i++ {
		registry.cancelTask(uuid.NewString())
	}
	if len(registry.active) != 0 || len(registry.terminal) != 1024 {
		t.Fatalf("unbounded cancellation state: %d/%d", len(registry.active), len(registry.terminal))
	}
}

func TestRemoteScanNativePartialValuesKeepTupleKeysAndNULL(t *testing.T) {
	key := scm.NewSlice([]scm.Scmer{scm.NewNil(), scm.NewInt(7)})
	dict := scm.NewFastDictValue(1)
	dict.Set(key, scm.NewSlice([]scm.Scmer{scm.NewInt(42), scm.NewNil()}), nil)
	data, err := freezeScanValue(scm.NewFastDict(dict))
	if err != nil {
		t.Fatal(err)
	}
	result, err := schemeValue(data).reconstruct()
	if err != nil {
		t.Fatal(err)
	}
	if !scm.Equal(scm.Apply(scm.Globalenv.Vars[scm.Symbol("get_assoc")], result, key), scm.NewSlice([]scm.Scmer{scm.NewInt(42), scm.NewNil()})) {
		t.Fatal("native grouped partial lost its domain/payload", result)
	}
	if _, err := freezeScanValue(scm.NewAny(new(int))); err == nil {
		t.Fatal("runtime pointer entered the partial-result codec")
	}
}

func TestRemoteScanAccessKeepsBoundedNULLAndMandatoryConstraints(t *testing.T) {
	registerScanBoundaryFormats()
	// An unbounded endpoint and a bound SQL NULL must remain distinguishable.
	// Losing mandatory/null-safe flags could otherwise widen the remote scan.
	schema := []scm.Scmer{
		newScanAccessHeader(1, "value", 0, -1),
		newScanBoundarySpec("id", EqualMatcher, 0, -1, true, false, "", true, -1, nil, nil, "", true),
	}
	access := exactScanAccess(schema, []scm.Scmer{scm.NewNil()})
	access.plannerFilterCovered = true
	frozen, err := freezeScanAccess(access)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var received remoteScanAccess
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatal(err)
	}
	bound, err := received.bind()
	if err != nil {
		t.Fatal(err)
	}
	boundary, _ := bound.boundaryParts(0)
	if bound.len() != 1 || boundary.ColumnName() != "id" || !boundary.Mandatory() || !boundary.NullSafe() || boundary.UpperSlot() != -1 || !bound.boundValue(0, false).IsNil() || !bound.runtime.filterCovered {
		t.Fatal("remote access lost its native constraints", string(data))
	}
	received.Boundaries[0] = newScanBoundarySpec("id", EqualMatcher, 4, -1, true, false, "", true, -1, nil, nil, "", true)
	if _, err := received.bind(); err == nil {
		t.Fatal("accepted boundary outside its operand frame")
	}
}

func TestRemoteScanPartialStripsParserLocationsBeforeChoosingCodec(t *testing.T) {
	parsed := scm.Read(t.Name(), `(42 (7))`, true)
	data, err := freezeScanValue(parsed)
	if err != nil {
		t.Fatal(err)
	}
	value, err := schemeValue(data).reconstruct()
	if err != nil {
		t.Fatal(err)
	}
	want := scm.NewSlice([]scm.Scmer{scm.NewInt(42), scm.NewSlice([]scm.Scmer{scm.NewInt(7)})})
	if !scm.Equal(value, want) {
		t.Fatal("parser metadata changed the reduction value", value)
	}
}

func TestRemoteScanRetainsUUIDAcrossRebuild(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_remote_uuid_rebuild", 4)
	RebuildTable(table, true, false, nil)
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	held := table.ActiveShards()[0]
	r.declareShard(held, r.id, true)
	access := held.GetRead(nil, false)
	defer access.Release()
	peer, client, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, table.schema.Name, table.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1000), scm.NewString("after-horizon")}}, nil, scm.NewNil(), false, nil)
	RebuildTable(table, true, false, nil)
	current := table.ActiveShards()[0]
	if held.uuid == current.uuid {
		t.Fatal("fixture did not rebuild")
	}
	var freed [numEvictableTypes]int64
	if !shardCleanup(current, &freed) || current.state() != COLD {
		t.Fatal("successor did not become cold")
	}
	var result remoteScanResult
	historicalTask := makeRemoteScanTask(t, parts[0].remoteScanShard)
	retained, err := client.importObject(context.Background(), peer, *parts[0].Object)
	if err != nil {
		t.Fatal(err)
	}
	ref := retained.Any().(*remoteShardObject).handle.Reference
	historicalTask.Input = &ref
	defer runtime.KeepAlive(retained)
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", historicalTask, &result, true); err != nil {
		t.Fatal(err)
	}
	value, err := schemeValue(result.Value).reconstruct()
	if err != nil || value.Int() != 1009 || result.OutCount != 4 || result.Shard.Resource.Shard != held.uuid.String() {
		t.Fatalf("remote scan lost its retained generation or forwarded inserts: %+v, %v", result, err)
	}
	if current.state() != COLD {
		t.Fatal("historical scan loaded an unrelated successor payload")

	}
	// A UUID routing hint without the retained input must instead follow
	// native GetRead to the current owner generation after handover.
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", makeRemoteScanTask(t, parts[0].remoteScanShard), &result, true); err != nil {
		t.Fatal(err)
	}
	if current.state() == COLD {
		t.Fatal("ordinary scan consumed the historical payload instead of native GetRead's current generation")
	}
}

func TestProcedureWireNestedScanContextRebindSkipsQuotedData(t *testing.T) {
	Init(scm.Globalenv)
	input := scm.Read(t.Name(), `(lambda () (list (scan nil source) (scan (node_query_context "previous-hop") source) (quote (scan nil literal))))`, true)
	binding := scm.Read(t.Name(), `(node_query_context "current-hop")`, true)
	bound := scm.SerializeToString(bindProcedureScanContext(input, binding), nil)
	if strings.Count(bound, "current-hop") != 2 || strings.Contains(bound, "previous-hop") || !strings.Contains(bound, "(scan nil literal)") {
		t.Fatalf("nested scope rebinding changed quoted data or retained its parent: %s", bound)
	}
}

func TestRemoteScanNativeExistsAndBatch(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_remote_operator_contract", 4)
	RebuildTable(table, true, false, nil)
	peer, _, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, table.schema.Name, table.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	// Specialized kernels capture their extent at execution, just like native
	// reduction; inserts before dispatch belong to that same generation.
	table.ActiveShards()[0].Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(500), scm.NewString("before-dispatch")}}, false, nil, nil, false, nil, nil)
	procedure := func(source string) []byte {
		result, err := scm.MarshalProcedure(scm.Eval(scm.Read(t.Name(), source, true), &scm.Globalenv))
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	for _, test := range []struct {
		filter string
		match  bool
	}{
		{`(lambda (id) (> id 1))`, true},
		{`(lambda (id) (> id 100))`, true}, // newly appended delta row
		{`(lambda (id) (> id 500))`, false},
	} {
		task := makeRemoteScanTask(t, parts[0].remoteScanShard)

		task.Operator = shardExists
		task.Filter = procedure(test.filter)
		var result remoteScanResult
		if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &result, true); err != nil {
			t.Fatal(err)
		}
		value, err := schemeValue(result.Value).reconstruct()
		if err != nil || scm.ToBool(value) != test.match {
			t.Fatal("remote EXISTS lost native match/miss semantics", result, err)
		}
	}
	task := makeRemoteScanTask(t, parts[0].remoteScanShard)

	task.Stride = 2
	for _, value := range []int64{2, 10, 4, 20} {
		frozen, err := freezeScanValue(scm.NewInt(value))
		if err != nil {
			t.Fatal(err)
		}
		task.Batch = append(task.Batch, frozen)
	}
	task.FilterColumns = []string{"id", "#0"}
	task.Filter = procedure(`(lambda (id key) (equal? id key))`)
	task.MapColumns = []string{"id", "#1"}
	task.MapReducer = procedure(`(lambda (acc id delta) (+ acc id delta))`)
	task.Access.Boundaries = []scm.Scmer{newScanBoundarySpec("id", EqualMatcher, -2, -2, true, true, "", false, -1, nil, nil, "", true)}
	var result remoteScanResult
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &result, true); err != nil {
		t.Fatal(err)
	}
	value, err := schemeValue(result.Value).reconstruct()
	if err != nil || value.Int() != 36 {
		t.Fatal("remote batch lost row bindings", value, result, err)
	}
}

func TestRemoteScanComputedAndBatchBoundaryRoundTrip(t *testing.T) {
	mapper := scm.Eval(scm.Read(t.Name(), `(lambda (id) (mod id 7))`, true), &scm.Globalenv)
	descriptor := scm.NewSlice([]scm.Scmer{scm.NewString("id-mod-7"), mapper})
	access := scanAccess{runtime: &scanAccessRuntime{suffix: scanAccessSegment{
		items:  []scm.Scmer{newScanBoundarySpec("", EqualMatcher, -2, -2, true, true, "", false, 0, []string{"id"}, nil, "", true)},
		values: []scm.Scmer{descriptor},
	}}}
	frozen, err := freezeScanAccess(access, new(scm.SerializationContext))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(frozen)
	if err != nil {
		t.Fatal(err)
	}
	var received remoteScanAccess
	if err := json.Unmarshal(data, &received); err != nil {
		t.Fatal(err)
	}
	bound, err := received.bind(scm.ProcedureDecode{})
	if err != nil {
		t.Fatal(err)
	}
	columns, restored := bound.boundaryMap(0)
	boundary, _ := bound.boundaryParts(0)
	if boundary.LowerSlot() != -2 || boundary.UpperSlot() != -2 || bound.boundaryColumn(0) != "id-mod-7" || len(columns) != 1 || columns[0] != "id" || scm.Apply(restored, scm.NewInt(16)).Int() != 2 {
		t.Fatal("computed boundary/batch key lost its native contract", string(data))
	}
}

func TestRemoteScanNativeLookupKinds(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_remote_lookup_contract", 4)
	RebuildTable(table, true, false, nil)
	peer, _, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, table.schema.Name, table.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	table.ActiveShards()[0].Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("before-dispatch")}}, false, nil, nil, false, nil, nil)
	for _, operator := range []shardScanOperator{shardLookupOne, shardLookupMany, shardLookupMapOne, shardLookupMapMany} {
		for _, key := range []int64{2, 99, 100} {
			task := makeRemoteScanTask(t, parts[0].remoteScanShard)
			task.Operator = operator
			task.MapColumns = []string{"id"}
			var err error
			task.Access, err = freezeScanAccess(exactScanAccess(newExactScanAccessSchema([]string{"id"}), []scm.Scmer{scm.NewInt(key)}))
			if err != nil {
				t.Fatal(err)
			}
			if operator >= shardLookupMapOne {

				neutral, failure := freezeScanValue(scm.NewNil())
				task.Neutral, err = []byte(neutral), failure
				if err != nil {
					t.Fatal(err)
				}
			}
			var result remoteScanResult
			if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &result, true); err != nil {
				t.Fatal(err)
			}
			value, err := schemeValue(result.Value).reconstruct()
			if err != nil {
				t.Fatal(err)
			}
			if key == 100 {
				if result.OutCount != 0 {
					t.Fatal("lookup miss lost native cardinality", result)
				}
			} else {
				if operator >= shardLookupMapOne {
					value = value.Slice()[0]
				}
				if result.OutCount != 1 || value.Int() != key {
					t.Fatal("lookup changed projected value/cardinality", value, result)
				}
			}
		}
	}
}

func TestRemoteAdmissionWhileLoadingColdExtent(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_admission_cold_extent", 4)
	RebuildTable(tbl, true, false, nil)
	encoded, err := json.Marshal(tbl.ActiveShards()[0])
	if err != nil {
		t.Fatal(err)
	}
	var cold storageShard
	if err := json.Unmarshal(encoded, &cold); err != nil {
		t.Fatal(err)
	}
	cold.t = tbl
	lease := cold.GetWrite(nil)
	defer lease.Release()
	tx := NewTxContext(TxCursorStability)
	defer tx.Rollback()
	start := make(chan struct{})
	var workers sync.WaitGroup
	workers.Add(2)
	go func() {
		defer workers.Done()
		<-start
		read := cold.GetRead(nil, false)
		read.Release()
	}()
	go func() {
		defer workers.Done()
		<-start
		for range 4096 {
			result, err := cold.executeClusterRequest(context.Background(), scm.ClusterRequest{Method: "scan", Payload: shardScanInvocation{operator: shardUniqueAdmit, tx: tx}})
			if err != nil || !result.(scanResult).res.Bool() {
				t.Error("cold loading interrupted native admission", result, err)
				return
			}
		}
	}()
	close(start)
	workers.Wait()
	if cold.main_count != 4 || cold.plannerMainRows.Load() != 4 {
		t.Fatal("cold load did not publish its durable extent")
	}
}

func TestRemoteUniqueChannelRetainsGuardThroughUpdateAndFinish(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_remote_unique_channel", 4)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{40}, []scm.Scmer{scm.NewString("collate"), scm.NewString("utf8mb4_general_ci")})
	tbl.Unique = []uniqueKey{{Id: "PRIMARY", Cols: []string{"id"}}, {Id: "label", Cols: []string{"label"}}}
	tbl.Insert([]string{"id", "label"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("ſail")}}, nil, scm.NewNil(), false, nil)
	var triggerCalls atomic.Int32
	tbl.AddTrigger(TriggerDescription{Name: "observe_unlocked_key", Timing: AfterUpdate, Func: scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		guard := tbl.guardUniqueWrites([]string{"id"}, [][]scm.Scmer{{scm.NewInt(2)}}, false, 0, nil, nil)
		if !guard.tryLock() {
			panic("AFTER trigger retained the UNIQUE stripe")
		}
		guard.unlock()
		triggerCalls.Add(1)
		return scm.NewNil()
	})})
	peer, _, _ := setupRemoteScanConnection(t)
	shard := tbl.ActiveShards()[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan *clusterReceiver, 1)
	var afterEvents []uniqueAfterTrigger
	receiver := newClusterReceiver(-1, func(_ context.Context, value scm.Scmer) (scm.Scmer, error) {
		if value.IsSlice() {
			message := value.Slice()
			afterEvents = append(afterEvents, decodeUniqueAfterTriggers(message[1], nil)...)
			return scm.NewNil(), nil
		}
		ready <- value.Any().(*clusterReceiver)
		return scm.NewNil(), nil
	})
	receiver.Seal()
	defer receiver.Close()
	columns := scm.NewSlice([]scm.Scmer{scm.NewString("id")})
	rows := scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{scm.NewInt(2)})})
	invocation := shardScanInvocation{operator: shardUniqueReserve, neutral: scm.NewSlice([]scm.Scmer{
		scm.NewAny(receiver), columns, rows, scm.NewBool(false), scm.NewBool(true), uniqueStringArray([]string{shard.uuid.String()}),
	})}
	executor := &peerScanExecutor{peer: peer, ctx: ctx, prepared: remoteScanShard{Schema: tbl.filterSchemaFingerprint(), Resource: mosiResource{Database: tbl.schema.Name, Table: tbl.Name, Shard: shard.uuid.String()}}}
	done := make(chan scanResult, 1)
	go func() {
		defer func() {
			if failure := recover(); failure != nil {
				done <- scanResult{err: scanError{r: failure}}
			}
		}()
		done <- executor.ExecuteShardScan(executor.prepared.Resource, invocation)
	}()
	var commands *clusterReceiver
	select {
	case commands = <-ready:
	case result := <-done:
		t.Fatalf("reservation ended before ready: %+v", result.err)
	case <-time.After(5 * time.Second):
		t.Fatal("reservation did not publish its channel")
	}
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("reservation did not join after cancellation")
		}
	}()
	guard := tbl.guardUniqueWrites([]string{"id"}, [][]scm.Scmer{{scm.NewInt(2)}}, false, 0, nil, nil)
	if guard.tryLock() {
		guard.unlock()
		t.Fatal("remote worker released its UNIQUE guard after ready")
	}
	collated, err := callUniqueChannel(ctx, commands, scm.NewString("probe"), scm.NewString(shard.uuid.String()),
		uniqueStringArray([]string{"label"}), scm.NewSlice([]scm.Scmer{scm.NewString("sail")}), uniqueStringArray([]string{"id"}))
	if err != nil || !collated.Slice()[0].Bool() || collated.Slice()[2].Slice()[0].Int() != 5 {
		t.Fatalf("remote collated UNIQUE lookup: %v %v", collated, err)
	}
	projection := scm.NewSlice([]scm.Scmer{scm.NewString("payload")})
	value, err := callUniqueChannel(ctx, commands, scm.NewString("probe"), scm.NewString(shard.uuid.String()), columns, rows.Slice()[0], projection)
	if err != nil || !value.Slice()[0].Bool() {
		t.Fatalf("reserved lookup: %v %v", value, err)
	}
	id := value.Slice()[1]
	changed, err := callUniqueChannel(ctx, commands, scm.NewString("update"), scm.NewString(shard.uuid.String()), id,
		scm.NewSlice([]scm.Scmer{scm.NewString("payload"), scm.NewString("changed under reservation")}))
	if err != nil || !changed.Bool() {
		t.Fatalf("reserved update: %v %v", changed, err)
	}
	value, err = callUniqueChannel(ctx, commands, scm.NewString("probe"), scm.NewString(shard.uuid.String()), columns, rows.Slice()[0], projection)
	if err != nil || value.Slice()[2].Slice()[0].String() != "changed under reservation" {
		t.Fatalf("updated value: %v %v", value, err)
	}
	id = value.Slice()[1]
	if changed, err := callUniqueChannel(ctx, commands, scm.NewString("set"), scm.NewString(shard.uuid.String()), id,
		scm.NewString("payload"), scm.NewString("set under reservation")); err != nil || !changed.Bool() {
		t.Fatalf("reserved column set: %v %v", changed, err)
	}
	value, err = callUniqueChannel(ctx, commands, scm.NewString("probe"), scm.NewString(shard.uuid.String()), columns, rows.Slice()[0], projection)
	if err != nil || value.Slice()[2].Slice()[0].String() != "set under reservation" {
		t.Fatalf("column-set value: %v %v", value, err)
	}

	if _, err := callUniqueChannel(ctx, commands, scm.NewString("finish")); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err.r != nil || !result.res.Bool() {
			t.Fatalf("reservation finish: %+v", result.err)
		}
		done <- result // the cleanup also joins completion
	case <-time.After(5 * time.Second):
		t.Fatal("reservation did not finish")
	}
	if triggerCalls.Load() != 0 || len(afterEvents) != 2 {
		t.Fatalf("completion lost or prematurely executed AFTER events: calls=%d events=%d", triggerCalls.Load(), len(afterEvents))
	}
	guard.lock()
	guard.unlock()
	for _, event := range afterEvents {
		event.table.ExecuteTriggers(event.timing, event.old, event.new, event.tx, nil)
	}
	if triggerCalls.Load() != 2 {
		t.Fatalf("AFTER calls = %d, want 2", triggerCalls.Load())
	}
	if _, err := callUniqueChannel(ctx, commands, scm.NewString("update"), scm.NewString(shard.uuid.String()), id, scm.NewSlice(nil)); err == nil {
		t.Fatal("finished reservation accepted another mutation")
	}
}

// A remote ordered run uses the native sort, retains its captured physical IDs,
// and feeds bounded pages into the same coordinator merge. Projection callbacks
// execute only on selected rows; the worker releases its payload before paging.
func TestRemoteScanOrderedRunPagesAndNativeExtent(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremoteorderedrun", 700)
	RebuildTable(tbl, true, false, nil)
	source := tbl.ActiveShards()[0]
	peer, _, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := peer.scanService.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	source.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(9999), scm.NewString("future")}}, false, nil, nil, false, nil, nil)
	executor := &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}
	stub := &storageShard{uuid: source.uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: executor}
	stub.scanTarget.Store(target)
	_, direction := persistableTestOrder(true)
	calls := 0
	maxBuffered := 0
	var queue *shardqueue
	callback := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		calls++
		maxBuffered = max(maxBuffered, len(queue.remote.rows))
		return scm.NewInt(args[0].Int() + args[1].Int())
	})
	spec := scanOrderTableSpec{remoteBatchSize: 256, table: tbl, condition: scm.Eval(scm.Read(t.Name(), "(lambda () true)", true), &scm.Globalenv), sortcols: []scm.Scmer{scm.NewString("id")}, callbackCols: []string{"id"}, callback: callback, perTableOffset: -1, perTableLimit: -1}
	queue = delegateOrderedQueue(nil, stub, scanAccess{}, &spec, []func(...scm.Scmer) scm.Scmer{direction}, 0, 5, 605, shardReadDelegation{target})
	if source.cacheReaders.Load() != 0 {
		t.Fatal("remote run retained native payload after preparation")
	}
	// A current routing stub is not the identity of these retained physical IDs.
	captured := queue.orderedInputUUID()
	queue.shard = &storageShard{uuid: uuid.New(), t: tbl}
	if queue.orderedInputUUID() != captured {
		t.Fatal("routing metadata rebound the captured generation")
	}
	pageCalls := 0 // the first page arrived with the run reference
	original := queue.remote.run.handle.Call
	queue.remote.run.handle.Call = func(ctx context.Context, request scm.ClusterRequest) (scm.Scmer, error) {
		if request.Method == "ack" {
			pageCalls++
		}
		return original(ctx, request)
	}
	value, _, _ := consumeDirectScanOrder(queue, &spec, nil, 0, 5, 600, scm.NewInt(0), false, scm.NewNil())
	if pageCalls != 2 {
		t.Fatalf("paging made %d roundtrips, want two requests after the piggybacked page", pageCalls)
	}
	// Descending 9999,700..1: skip five, consume 696..97. The insert before
	// execution participates in the native ordered input.
	if calls != 600 || value.Int() != int64((696+97)*600/2) {
		t.Fatalf("calls=%d sum=%v", calls, value)
	}
	if maxBuffered > 2*spec.remoteBatchSize {
		t.Fatalf("coordinator accumulated %d projected rows beyond its two batch windows", maxBuffered)
	}
	if queue.remote.next <= 256 {
		t.Fatal("ordered scan did not consume multiple bounded pages")
	}
	if queue.remote.pending != nil || queue.remote.cancel != nil || queue.remote.rows != nil {
		t.Fatal("ordered scan did not finish and join its shard job")
	}
}

func TestRemoteOrderedBatchFanoutAndCredit(t *testing.T) {
	if orderedScanBatchSize(1, -1) != maxOrderedBatch || orderedScanBatchSize(1000, -1) != minOrderedBatch || orderedScanBatchSize(1, 3) != minOrderedBatch {
		t.Fatal("ordered window did not adapt to fanout and LIMIT")
	}
	run := &orderedScanRun{shard: &storageShard{uuid: uuid.New()}, batchSize: 16, columns: []string{"id"}, universe: 64}
	for id := 0; id < 64; id++ {
		run.rows = append(run.rows, scm.NewSlice([]scm.Scmer{scm.NewInt(int64(id)), scm.NewInt(int64(id))}))
	}
	view, err := scm.ClusterObjectValue(run, context.Background(), scm.ClusterRequest{Method: "view"})
	if err != nil {
		t.Fatal(err)
	}
	ack := func(consumed, start int) scm.ClusterRequest {
		return scm.ClusterRequest{Method: "ack", Arguments: []scm.Scmer{scm.NewInt(int64(consumed)), scm.NewInt(int64(start))}}
	}
	if _, err := run.executeClusterRequest(context.Background(), ack(7, 16)); err == nil {
		t.Fatal("job accepted credit before half the batch was consumed")
	}
	started := make(chan scm.ClusterRequest, 1)
	allow := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	remote := &remoteOrderQueue{ctx: ctx, cancel: cancel, batchSize: 16, total: 64, columns: map[string]int{"id": 0}, rows: make(map[uint32][]scm.Scmer)}
	remote.run = &remoteOrderedRun{scm.ClusterHandle{View: view, Call: func(ctx context.Context, request scm.ClusterRequest) (scm.Scmer, error) {
		if request.Method == "ack" {
			started <- request
			select {
			case <-allow:
			case <-ctx.Done():
				return scm.NewNil(), ctx.Err()
			}
		}
		return scm.ClusterObjectValue(run, ctx, request)
	}}}
	defer remote.close(nil)
	queue := &shardqueue{remote: remote, universe: 64}
	remote.fetch(queue)
	for i := 0; i < 7; i++ {
		queue.consumeOrdered(1, true)
	}
	if remote.pending != nil {
		t.Fatal("coordinator requested a successor before the half-window")
	}
	queue.consumeOrdered(1, true)
	select {
	case request := <-started:
		if request.Arguments[0].Int() != 8 || request.Arguments[1].Int() != 16 {
			t.Fatal("ACK did not identify consumed credit and the next batch")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("half-window consumption did not prefetch")
	}
	// A delayed peer must not prevent consumption of the remaining current batch.
	for i := 0; i < 7; i++ {
		queue.consumeOrdered(1, true)
	}
	if len(queue.items) != 1 || len(remote.rows) != 1 {
		t.Fatal("coordinator retained already discarded rows")
	}
	close(allow)
	queue.consumeOrdered(1, true)
	if len(queue.items) != 16 || queue.items[0] != 16 || remote.pending != nil {
		t.Fatal("successor batch was not installed in order")
	}
	if _, err := run.executeClusterRequest(ctx, ack(8, 16)); err == nil {
		t.Fatal("job accepted a repeated ACK")
	}
}

func TestRemoteOrderedLimitJoinsPendingBatch(t *testing.T) {
	run := &orderedScanRun{shard: &storageShard{uuid: uuid.New()}, batchSize: 16, universe: 64}
	for id := 0; id < 64; id++ {
		run.rows = append(run.rows, scm.NewSlice([]scm.Scmer{scm.NewInt(int64(id))}))
	}
	view, err := scm.ClusterObjectValue(run, context.Background(), scm.ClusterRequest{Method: "view"})
	if err != nil {
		t.Fatal(err)
	}
	started, joined := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	remote := &remoteOrderQueue{ctx: ctx, cancel: cancel, batchSize: 16, total: 64, columns: map[string]int{}, rows: make(map[uint32][]scm.Scmer)}
	remote.run = &remoteOrderedRun{scm.ClusterHandle{View: view, Call: func(ctx context.Context, request scm.ClusterRequest) (scm.Scmer, error) {
		if request.Method == "ack" {
			close(started)
			<-ctx.Done()
			close(joined)
			return scm.NewNil(), ctx.Err()
		}
		return scm.ClusterObjectValue(run, ctx, request)
	}}}
	queue := &shardqueue{remote: remote, universe: 64}
	remote.fetch(queue)
	queue.consumeOrdered(8, true)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("successor receive did not start")
	}
	queue.closeReaders() // the same cleanup used for LIMIT, errors and cancellation
	select {
	case <-joined:
	default:
		t.Fatal("LIMIT released the queue before joining its pending receive")
	}
	if !run.closed || run.rows != nil || remote.pending != nil || remote.rows != nil {
		t.Fatal("finished job retained buffered answers")
	}
	if _, err := run.executeClusterRequest(context.Background(), scm.ClusterRequest{Method: "view"}); err == nil {
		t.Fatal("finished shard job was reopened")
	}
	queue.closeReaders() // idempotent cleanup after nested error unwinding
}

func TestRemoteScanPortableKeyPredicate(t *testing.T) {
	Init(scm.Globalenv)
	filter := scm.Eval(scm.Read(t.Name(), "(lambda (value) (> value 10))", true), &scm.Globalenv)
	predicate := newScanKeyPredicate([]scanJoinOrderDriverConstraint{{positions: []int{0}, keys: [][]scm.Scmer{{scm.NewInt(2)}, {scm.NewInt(4)}}}}, filter, 1)
	encoded, err := scm.MarshalProcedure(predicate)
	if err != nil {
		t.Fatalf("%v; wire=%s", err, encoded)
	}
	if !strings.Contains(string(encoded), "scan_key_predicate") {
		t.Fatal("key predicate lost portable constructor")
	}
	restored, err := scm.UnmarshalProcedure(encoded, scm.ProcedureDecode{})
	if err != nil {
		t.Fatalf("%v; wire=%s", err, encoded)
	}
	for _, sample := range []struct {
		key, extra int64
		want       bool
	}{{2, 11, true}, {2, 9, false}, {3, 11, false}, {4, 12, true}} {
		if got := scm.ToBool(scm.Apply(restored, scm.NewInt(sample.key), scm.NewInt(sample.extra))); got != sample.want {
			t.Errorf("%+v = %v", sample, got)
		}
	}
	if scm.ToBool(scm.Apply(restored, scm.NewNil(), scm.NewInt(11))) {
		t.Fatal("NULL matched a join key")
	}
}

func TestRemoteScanLargeDictionaryUsesBulkSerialize(t *testing.T) {
	dict := scm.NewFastDictValue(256)
	for i := 0; i < 256; i++ {
		dict.Set(scm.NewSlice([]scm.Scmer{scm.NewNil(), scm.NewInt(int64(i))}), scm.NewSlice([]scm.Scmer{scm.NewInt(int64(i)), scm.NewNil()}), nil)
	}
	encoded, err := freezeScanValue(scm.NewFastDict(dict))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(encoded), "set_assoc") != 1 {
		t.Fatal("dictionary was not serialized as one bulk construction")
	}
	value, err := encoded.reconstruct()
	if err != nil {
		t.Fatal(err)
	}
	if !value.IsFastDict() {
		t.Fatal("large dictionary reconstructed as a linear association")
	}
	for i := 0; i < 256; i++ {
		key := scm.NewSlice([]scm.Scmer{scm.NewNil(), scm.NewInt(int64(i))})
		got, ok := value.FastDict().Get(key)
		if !ok || got.Slice()[0].Int() != int64(i) || !got.Slice()[1].IsNil() {
			t.Fatal("tuple/NULL semantics changed", i, got)
		}
	}
}

func TestRemoteOperationCannotReplayAfterHistoryEviction(t *testing.T) {
	var registry scanTaskRegistry
	first, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := registry.begin(context.Background(), first.String()); err != nil {
		t.Fatal(err)
	}
	registry.finish(first.String())
	for i := 0; i < 2048; i++ {
		id, err := uuid.NewV7()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := registry.begin(context.Background(), id.String()); err != nil {
			t.Fatal(err)
		}
		registry.finish(id.String())
	}
	if _, err := registry.begin(context.Background(), first.String()); err == nil {
		t.Fatal("evicted operation became executable again")
	}
}

func TestRemoteScanReconnectRejectsOldOperationIdentity(t *testing.T) {
	first, client, endpoint := setupRemoteScanConnection(t)
	if first.operationPrefix == "" {
		t.Fatal("query connection lacks its authenticated binding")
	}
	oldID := (&scanRPCSession{peer: first}).operationID(37)
	first.close()
	first.wait()
	next, _, err := client.connect(context.Background(), endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer next.close()
	if next.objectPeer != first.objectPeer || next.operationPrefix == first.operationPrefix {
		t.Fatal("reconnect lost incarnation identity or reused an old operation domain")
	}
	payload, err := encodeInvocation("scan.describe", oldID, nil, mustNodeMetadata(remoteScanDescribe{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := next.send(context.Background(), mosiMessage{Channel: "scan.describe", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-next.done: // invalid one-way command closes its authenticated stream
	case <-time.After(time.Second):
		t.Fatal("old operation entered the new connection")
	}
}

func TestRemoteScanRoutesForwardedUUIDWithoutHistoricalPayload(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_remote_forwarded_uuid", 4)
	RebuildTable(tbl, true, false, nil)
	r := replicaRecoveryFixture()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	current := tbl.ActiveShards()[0]
	r.declareShard(current, r.id, true)
	resource := mosiResource{Database: tbl.schema.Name, Table: tbl.Name, Shard: current.uuid.String()}
	alias := resource
	alias.Shard = uuid.NewString()
	r.forwardResource(alias, resource)
	if findScanShard(tbl, alias) != nil {
		t.Fatal("fixture unexpectedly retains a historical physical payload")
	}
	peer, _, _ := setupRemoteScanConnection(t)
	task := makeRemoteScanTask(t, remoteScanShard{Schema: tbl.filterSchemaFingerprint(), Resource: alias})
	var response remoteScanResult
	if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err != nil {
		t.Fatal(err)
	}
	value, err := schemeValue(response.Value).reconstruct()
	if err != nil || value.Int() != 9 || response.OutCount != 3 || response.Shard != task.Shard {
		t.Fatalf("forwarded task lost native contents or request identity: %+v, %v", response, err)
	}
}

func TestRemoteScanResolvesNativeShardBeforeFirstPayloadPublication(t *testing.T) {
	for _, forwarded := range []bool{false, true} {
		t.Run(fmt.Sprint(forwarded), func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "t_remote_native_publication", 4)
			RebuildTable(tbl, true, false, nil)
			r := replicaRecoveryFixture()
			previous := replication.Swap(r)
			defer replication.Store(previous)
			current := tbl.ActiveShards()[0]
			cell := r.declareShard(current, r.id, true)
			cell.current.Store(nil)
			peer, _, _ := setupRemoteScanConnection(t)
			resource := *cell.resource.Load()
			if forwarded {
				alias := resource
				alias.Shard = uuid.NewString()
				r.forwardResource(alias, resource)
				resource = alias
			}
			task := makeRemoteScanTask(t, remoteScanShard{Schema: tbl.filterSchemaFingerprint(), Resource: resource})
			var response remoteScanResult
			if err := peer.scanService.control(context.Background(), peer, "scan.execute", task, &response, true); err != nil {
				t.Fatal(err)
			}
			value, err := schemeValue(response.Value).reconstruct()
			if err != nil || value.Int() != 9 || response.OutCount != 3 {
				t.Fatalf("native topology lost its unpublished payload binding: %+v, %v", response, err)
			}
		})
	}
}

func TestHandleWireContainsOnlySlotAndPayload(t *testing.T) {
	payload, err := freezeScanValue(scm.NewInt(7))
	if err != nil {
		t.Fatal(err)
	}
	frame, err := encodeMosiMessage(mosiMessage{Channel: "19", Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frame, append([]byte("\x0219"), payload...)) {
		t.Fatalf("handle frame contains more than recipient and payload: %q", frame)
	}
	decoded, err := decodeMosiMessage(frame)
	if err != nil || decoded.Channel != "19" {
		t.Fatal("handle frame lost fire-and-forget semantics", decoded, err)
	}
}

func TestRemoteScanCapturesNativeClosureWithoutWrappingBuiltins(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_native_closure", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	captured := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { calls.Add(1); return scm.NewInt(args[0].Int() + 7) })
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("captured"): captured}, Outer: &scm.Globalenv}
	mapper := scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (+ acc (captured id)))`, true), env)
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	result := (shardScanInvocation{mapReduce: mapper, callbackCols: []string{"id"}, neutral: scm.NewInt(0)}).delegate(stub, shardReadDelegation{target})
	if result.err.r != nil || result.res.Int() != 38 || calls.Load() != 4 {
		t.Fatal("native closure capture failed", result.err.r, result.res, calls.Load())
	}
	builtin, err := scm.MarshalProcedure(scm.Eval(scm.Read(t.Name(), `(lambda (a b) (+ a b))`, true), &scm.Globalenv))
	if err != nil || strings.Contains(string(builtin), "remote_closure") {
		t.Fatal("builtin was exported as a remote closure", string(builtin), err)
	}
	remaining := 0
	service.handles.Range(func(_, _ any) bool { remaining++; return true })
	if remaining != 0 {
		t.Fatalf("completed scan retained %d closure slots", remaining)
	}
}

func TestRemoteScanCapturedOuterUpdateReturnsToItsShard(t *testing.T) {
	outer, _ := createDurabilityTestTable(t, "tremote_outer_update", 1)
	inner, _ := createDurabilityTestTable(t, "tremote_inner_update", 1)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, inner.schema.Name, inner.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	update := scm.NewFunc(outer.ActiveShards()[0].UpdateFunction(0, false, false, nil, nil))
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("outer_update"): update}, Outer: &scm.Globalenv}
	mapper := scm.Eval(scm.Read(t.Name(), `(lambda (acc update) (begin (outer_update (list "payload" "outer")) (update (list "payload" "inner")) (+ acc 1)))`, true), env)
	stub := &storageShard{uuid: inner.ActiveShards()[0].uuid, t: inner}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	result := (shardScanInvocation{mapReduce: mapper, callbackCols: []string{"$update"}, neutral: scm.NewInt(0)}).delegate(stub, shardReadDelegation{target})
	if result.err.r != nil || result.res.Int() != 1 {
		t.Fatal("nested update failed", result.err.r, result.res)
	}
	for _, item := range []struct {
		tbl  *table
		want string
	}{{outer, "outer"}, {inner, "inner"}} {
		values := []string{}
		item.tbl.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"payload"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { values = append(values, args[1].String()); return args[0] }), scm.NewNil(), scm.NewNil(), false)
		if len(values) != 1 || values[0] != item.want {
			t.Fatalf("%s update reached wrong shard: %v", item.want, values)
		}
	}
}

func TestHandleDeliveryIsIndependentAndCleanupJoinsRunningHandler(t *testing.T) {
	peer, client, _ := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	source := objectOwnerPeer(t, owner, client)
	tx := NewTxContext(TxCursorStability)
	tx.beginQuery(nil, 1, "handle owner")
	entered, release, progress := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer func() { once.Do(func() { close(release) }); tx.endQuery(1) }()
	bindings := owner.handleBindings(&scm.SerializationContext{Invocation: scm.NewAny(tx)}, source)
	export := func(handler scm.Handle) scm.Handle {
		expression, err := bindings.HandleExpression(handler)
		if err != nil {
			t.Fatal(err)
		}
		args := expression.Slice()
		if len(args) != 2 || !args[1].IsInt() {
			t.Fatal("handle address repeated peer metadata", scm.String(expression))
		}
		handle, err := client.handleResolver(context.Background(), peer, scm.NewNil())(uint64(args[1].Int()))
		if err != nil {
			t.Fatal(err)
		}
		return handle
	}
	first := export(scm.HandleFunc(func(scm.Scmer) { close(entered); <-release }))
	second := export(scm.HandleFunc(func(scm.Scmer) { close(progress) }))
	first.Handle(scm.NewInt(1))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("fire-and-forget handler did not start")
	}
	second.Handle(scm.NewInt(2))
	select {
	case <-progress:
	case <-time.After(time.Second):
		t.Fatal("blocked handler serialized an independent delivery")
	}
	finished := make(chan struct{})
	go func() { tx.endQuery(1); close(finished) }()
	select {
	case <-finished:
		t.Fatal("query cleanup did not join its running native handler")
	case <-time.After(50 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("completed handler stranded query cleanup")
	}
	remaining := 0
	owner.handles.Range(func(_, _ any) bool { remaining++; return true })
	if remaining != 0 {
		t.Fatalf("finished query retained %d slots", remaining)
	}
}

func TestRemoteNativeClosureCanReturnAnotherClosure(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_returned_closure", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	makeOffset := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		id := args[0].Int()
		return scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(id + values[0].Int()) })
	})
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("make_offset"): makeOffset}, Outer: &scm.Globalenv}
	mapper := scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (+ acc ((make_offset id) 7)))`, true), env)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: ctx, prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	result := (shardScanInvocation{mapReduce: mapper, callbackCols: []string{"id"}, neutral: scm.NewInt(0)}).delegate(stub, shardReadDelegation{target})
	if result.err.r != nil || result.res.Int() != 38 {
		t.Fatal("returned native closure lost its owner", result.err.r, result.res)
	}
	for _, node := range []*nodeScanService{service, nodeScans.Load()} {
		remaining := 0
		node.handles.Range(func(_, _ any) bool { remaining++; return true })
		if remaining != 0 {
			t.Fatalf("returned closure retained %d slots after its query", remaining)
		}
	}
}

func TestRemoteNativeClosureCanInvokeOutputArgument(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_output_argument", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	var sum atomic.Int64
	constant := scm.NewBool(true)
	output := scm.NewClusterCallback(context.Background(), func(args ...scm.Scmer) scm.Scmer { sum.Add(args[0].Int()); return constant }, &constant)
	apply := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.Apply(args[0], args[1]) })
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("apply_output"): apply, scm.Symbol("output"): output}, Outer: &scm.Globalenv}
	mapper := scm.Eval(scm.Read(t.Name(), `(lambda (acc id) (begin (if (not (apply_output output id)) (error "output result lost")) (+ acc 1)))`, true), env)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stub := &storageShard{uuid: tbl.ActiveShards()[0].uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: ctx, prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	result := (shardScanInvocation{mapReduce: mapper, callbackCols: []string{"id"}, neutral: scm.NewInt(0)}).delegate(stub, shardReadDelegation{target})
	if result.err.r != nil || result.res.Int() != 4 || sum.Load() != 10 {
		t.Fatal("output argument lost its ABI or owner", result.err.r, result.res, sum.Load())
	}
}

func TestRemoteValuePreservesEveryStringByte(t *testing.T) {
	payload := make([]byte, 4096)
	for i := range payload {
		payload[i] = byte(i)
	}
	wire, err := freezeScanValue(scm.NewString(string(payload)))
	if err != nil {
		t.Fatal(err)
	}
	value, err := wire.reconstruct()
	if err != nil || !bytes.Equal([]byte(value.String()), payload) {
		t.Fatal("binary WebSocket text payload changed string bytes", err)
	}
}

// Deliver test code through the real FIFO before decoding it. Returning Marshal
// bytes directly to the other service bypasses proactive declaration delivery.
func unmarshalTestProcedureDelivery(t *testing.T, sender, receiver *mosiPeer, wire []byte, bindings *scm.SerializationContext, decode scm.ProcedureDecode) scm.Scmer {
	t.Helper()
	type outcome struct {
		value scm.Scmer
		err   error
	}
	result := make(chan outcome, 1)
	channel := "test.decode/" + uuid.NewString()
	unregister := receiver.registerChannel(channel, workerChannel(func(_ *mosiPeer, payload []byte) error {
		value, err := scm.UnmarshalProcedure(payload, decode)
		result <- outcome{value, err}
		return nil
	}))
	defer unregister()
	offers := serializedReferences(schemeValue(wire))
	sender.scanService.commitObjectOffers(sender, offers)
	if err := sender.send(context.Background(), mosiMessage{Channel: channel, Payload: wire}); err != nil {
		sender.scanService.cancelObjectOffers(sender, offers)
		t.Fatal(err)
	}
	bindings.Queued()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.value
	case <-time.After(time.Second):
		t.Fatal("procedure delivery did not complete")
		return scm.NewNil()
	}
}

func TestClosureRelayUsesPeerRelativeOneShotSlots(t *testing.T) {
	_, _, ownerURL := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	relay, err := newNodeScanService(testScanSecret)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	toOwner, _, err := relay.connect(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(relay.accept))
	consumer, err := newNodeScanService(testScanSecret)
	if err != nil {
		t.Fatal(err)
	}
	toRelay, _, err := consumer.connect(ctx, server.URL+"/cluster")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		consumer.stop()
		server.Close()
		relay.stop()
	})
	ownerTx, relayTx, consumerTx := NewTxContext(TxCursorStability), NewTxContext(TxCursorStability), NewTxContext(TxCursorStability)
	for _, tx := range []*TxContext{ownerTx, relayTx, consumerTx} {
		tx.beginQuery(nil, 1, "closure relay")
		defer tx.endQuery(1)
	}
	fn := scm.NewClusterCallback(ctx, func(args ...scm.Scmer) scm.Scmer { return scm.NewInt(args[0].Int() + 7) }, nil)
	env := &scm.Env{Vars: scm.Vars{scm.Symbol("host_fn"): fn}, Outer: &scm.Globalenv}
	proc := scm.Eval(scm.Read(t.Name(), `(lambda (value) (host_fn value))`, false), env)
	ownerPeer := objectOwnerPeer(t, owner, relay)
	ownerBindings := owner.handleBindings(&scm.SerializationContext{Invocation: scm.NewAny(ownerTx)}, ownerPeer)
	wire, err := scm.MarshalProcedure(proc, ownerBindings)
	if err != nil {
		t.Fatal(err)
	}
	imported := unmarshalTestProcedureDelivery(t, ownerPeer, toOwner, wire, ownerBindings, scm.ProcedureDecode{ResolveHandle: relay.handleResolver(ctx, toOwner, scm.NewAny(relayTx))})
	relayPeer := objectOwnerPeer(t, relay, consumer)
	relayBindings := relay.handleBindings(&scm.SerializationContext{Invocation: scm.NewAny(relayTx)}, relayPeer)
	wire, err = scm.MarshalProcedure(imported, relayBindings)
	if err != nil {
		t.Fatal(err)
	}
	remote := unmarshalTestProcedureDelivery(t, relayPeer, toRelay, wire, relayBindings, scm.ProcedureDecode{ResolveHandle: consumer.handleResolver(ctx, toRelay, scm.NewAny(consumerTx))})
	for i := int64(0); i < 128; i++ {
		if got := scm.Apply(remote, scm.NewInt(i)); got.Int() != i+7 {
			t.Fatal("relay changed function result", i, got)
		}
	}
	// Keep both query owners live: return slots must disappear on each reply,
	// rather than merely being cleaned up at endQuery after all output.
	deadline := time.Now().Add(time.Second)
	for {
		count := 0
		relay.handles.Range(func(_, _ any) bool { count++; return true })
		if count == 1 {
			break
		} // the one reusable callable forwarding slot
		if time.Now().After(deadline) {
			t.Fatalf("relay retained %d slots after completed calls", count)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRemoteControlHandlesCrossReplayWindow(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_remote_control_replay", 1)
	peer, client, _ := setupRemoteScanConnection(t)
	client.nextHandle.Store(9800)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for index := 0; index < 1100; index++ {
		var parts remoteScanDescription
		if err := client.control(ctx, peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
			t.Fatalf("control %d after handle boundary/replay pruning: %v", index, err)
		}
	}
}

func TestRemoteUniqueOperationsUseCurrentTransactionParticipant(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_unique_native_participant", 3)
	tbl.Unique = []uniqueKey{{Id: "PRIMARY", Cols: []string{"id"}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cluster := globalTestCluster(t, tbl.schema.Name)
	cluster.ctx, cluster.cancel = ctx, cancel
	service := &nodeScanService{id: cluster.self.Boot, cluster: cluster}
	cluster.service = service
	service.objectRegistry().endpoint = "http://127.0.0.1/cluster"
	t.Cleanup(service.stop)
	oldService := nodeScans.Swap(service)
	defer nodeScans.Store(oldService)
	mounts := sharedClusterMounts.Swap(&map[string]bool{tbl.schema.Name: true})
	defer sharedClusterMounts.Store(mounts)
	cluster.manager.resourceCell(mosiResource{Database: tbl.schema.Name}).ownstate.Initialize(mosi.M)
	shard := tbl.ActiveShards()[0]
	cluster.declareShard(shard, true)
	tx := NewTxContext(TxCursorStability)
	defer tx.Rollback()
	tbl.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(42)}}, nil, scm.NewNil(), false, nil, tx)
	if tx.getShardTx(shard) == nil {
		t.Fatal("fixture did not modify its native participant")
	}
	peer := &mosiPeer{ctx: ctx, done: make(chan struct{}), outgoing: newMosiMailbox(), scanService: service, objectPeer: clusterObjectPeer{ID: "peer", Boot: "boot"}}
	expected := remoteScanShard{Schema: tbl.filterSchemaFingerprint(), Resource: cluster.manager.shardResource(shard)}
	for _, operator := range []shardScanOperator{shardUniqueProbe, shardUniqueReserve, shardUniqueAdmit, shardUniqueTryAdmit} {
		done := make(chan any, 1)
		go func() {
			defer func() { done <- recover() }()
			executor := peerScanExecutor{peer: peer, ctx: ctx, prepared: expected}
			executor.ExecuteShardScan(expected.Resource, shardScanInvocation{operator: operator, tx: tx})
		}()
		answered := false
		for !answered {
			select {
			case failure := <-done:
				t.Fatalf("native participant operation rejected before dispatch: %v", failure)
			case <-peer.outgoing.ready:
				message := takeMosi(peer.outgoing)
				if message.Channel != "scan.execute" {
					continue
				}
				var envelope struct {
					Return, Method string
					Data           []byte
				}
				if err := decodeTestInvocation(message.Channel, message.Payload, &envelope); err != nil || envelope.Method != "scan.execute" {
					t.Fatal("invalid native request", err)
				}
				var task remoteScanTask
				if err := unmarshalNode(envelope.Data, &task); err != nil || task.Transaction == nil || task.Input != nil || task.Operator != operator {
					t.Fatal("operation lost its native transaction identity", err)
				}
				entry, _ := service.handles.Load(controlReturnSlot(envelope.Return))
				deliverTestCompletion(t, entry, scanCompletion{Data: mustNodeMetadata(remoteScanResult{Version: scanWireVersion, Shard: expected, Value: []byte("false")})})
				answered = true
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		if failure := <-done; failure != nil {
			t.Fatal(failure)
		}
	}
	// Ordinary scan input still requires its retained generation contract.
	var failure any
	func() {
		defer func() { failure = recover() }()
		executor := peerScanExecutor{peer: peer, ctx: ctx, prepared: expected}
		executor.ExecuteShardScan(expected.Resource, shardScanInvocation{operator: shardExists, tx: tx})
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "modified input requires its transaction participant") {
		t.Fatal("ordinary physical input bypassed generation validation", failure)
	}
}

// Raw WebSocket helpers for unauthenticated/replay attack fixtures only.
func scanAuthMessage(conn *websocket.Conn, method string, input any) error {
	data, err := marshalNode(input)
	if err != nil {
		return err
	}
	frame, err := encodeMosiMessage(mosiMessage{Channel: method, Payload: data})
	if err != nil {
		return err
	}
	return conn.WriteMessage(websocket.BinaryMessage, frame)
}

func readScanAuth(conn *websocket.Conn, method string, output any) error {
	started := time.Now()
	kind, frame, err := conn.ReadMessage()
	if err != nil {
		return err
	}
	if kind != websocket.BinaryMessage {
		return fmt.Errorf("binary node authentication required")
	}
	if profile := activeClusterReceiveIO(); profile != nil {
		profile.stats.operations.Add(1)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ready := time.Now().Add(profile.latency)
		if !profile.transfer(ctx, len(frame), started) || !profile.wait(ctx, ready) {
			return fmt.Errorf("node authentication throttle deadline")
		}
	}
	message, err := decodeMosiMessage(frame)
	if err != nil || message.Channel != method {
		return fmt.Errorf("invalid node authentication")
	}
	return unmarshalNode(message.Payload, output)
}

func TestClusterAuthenticationBindsItsReturnChannel(t *testing.T) {
	_, _, endpoint := setupRemoteScanConnection(t)
	address, _ := mosiEndpointURL(endpoint)
	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{mosiSubprotocol}
	conn, _, err := dialer.Dial(address, http.Header{"X-Memcp-Role": []string{"scan"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var server scanChallenge
	if err := readScanAuth(conn, "scan.challenge", &server); err != nil {
		t.Fatal(err)
	}
	client := scanChallenge{Version: scanWireVersion, Node: uuid.NewString(), Boot: uuid.NewString(), Nonce: uuid.NewString(), Return: "my-result"}
	if !validScanChallenge(client) {
		t.Fatal("attack fixture is otherwise invalid")
	}
	client.Proof = scanAuthProof([]byte(testScanSecret), "client", server, client)
	client.Return = "redirected-result"
	if err := scanAuthMessage(conn, server.Return, client); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("tampered return-channel URI was authenticated")
	}
}

func TestHandleGCReleasesCallbackBeforeQueryEnds(t *testing.T) {
	peer, client, _ := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	source := objectOwnerPeer(t, owner, client)
	tx := NewTxContext(TxCursorStability)
	tx.beginQuery(nil, 1, "GC handle owner")
	defer tx.endQuery(1)
	called := make(chan struct{}, 1)
	bindings := owner.handleBindings(&scm.SerializationContext{Invocation: scm.NewAny(tx)}, source)
	expression, err := bindings.HandleExpression(scm.HandleFunc(func(scm.Scmer) { called <- struct{}{} }))
	if err != nil {
		t.Fatal(err)
	}
	slot := uint64(expression.Slice()[1].Int())
	first, err := client.handleResolver(context.Background(), peer, scm.NewNil())(slot)
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.handleResolver(context.Background(), peer, scm.NewNil())(slot)
	if err != nil {
		t.Fatal(err)
	}
	if first.(*remoteHandle).lease != second.(*remoteHandle).lease {
		t.Fatal("duplicate import created separate lifetimes")
	}
	first = nil
	runtime.GC()
	second.Handle(scm.NewInt(1))
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("live duplicate was revoked")
	}
	runtime.KeepAlive(second)
	second = nil
	waitObjectGC(t, func() bool {
		_, handleAlive := owner.handles.Load(slot)
		_, channelAlive := owner.channels.Load(handleChannel(slot))
		return !handleAlive && !channelAlive
	})
	if _, alive := owner.channels.Load(handleChannel(slot)); alive {
		t.Fatal("GC retained the raw channel registration")
	}
}

func TestHandleGCPropagatesThroughForwardingPeer(t *testing.T) {
	peer, relay, _ := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	source := objectOwnerPeer(t, owner, relay)
	bindings := owner.handleBindings(&scm.SerializationContext{}, source)
	expression, err := bindings.HandleExpression(scm.HandleFunc(func(scm.Scmer) {}))
	if err != nil {
		t.Fatal(err)
	}
	originalSlot := uint64(expression.Slice()[1].Int())
	original, err := relay.handleResolver(context.Background(), peer, scm.NewNil())(originalSlot)
	if err != nil {
		t.Fatal(err)
	}
	// Send the reference back through a relay registration. No receiver registry
	// may strongly root its imported proxy, or this release chain would stop.
	forward := relay.handleBindings(&scm.SerializationContext{}, peer)
	expression, err = forward.HandleExpression(original)
	if err != nil {
		t.Fatal(err)
	}
	forwardedSlot := uint64(expression.Slice()[1].Int())
	final, err := owner.handleResolver(context.Background(), source, scm.NewNil())(forwardedSlot)
	if err != nil {
		t.Fatal(err)
	}
	original = nil
	runtime.GC()
	final.Handle(scm.NewNil())
	runtime.KeepAlive(final)
	final = nil
	waitObjectGC(t, func() bool {
		_, first := owner.handles.Load(originalSlot)
		_, second := relay.handles.Load(forwardedSlot)
		return !first && !second
	})
}

func TestHandleCloseKeepsPreviouslyAcceptedDeliveries(t *testing.T) {
	peer, client, _ := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	source := objectOwnerPeer(t, owner, client)
	const count = 128
	seen := make(chan int64, count)
	expression, err := owner.handleBindings(&scm.SerializationContext{}, source).HandleExpression(scm.HandleFunc(func(value scm.Scmer) { seen <- value.Int() }))
	if err != nil {
		t.Fatal(err)
	}
	slot := uint64(expression.Slice()[1].Int())
	imported, err := client.handleResolver(context.Background(), peer, scm.NewNil())(slot)
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		imported.Handle(scm.NewInt(int64(i)))
	}
	runtime.KeepAlive(imported)
	imported = nil
	runtime.GC()
	values := make(map[int64]bool)
	deadline := time.After(2 * time.Second)
	for len(values) != count {
		select {
		case value := <-seen:
			if value < 0 || value >= count || values[value] {
				t.Fatal("invalid or duplicate delivery", value)
			}
			values[value] = true
		case <-deadline:
			t.Fatalf("Close dropped accepted callbacks: %d/%d", len(values), count)
		}
	}
	waitObjectGC(t, func() bool { _, alive := owner.handles.Load(slot); return !alive })
}

func TestHandleFinalResultCombinesValueAndRelease(t *testing.T) {
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox(), objectPeer: clusterObjectPeer{"owner", "boot"}}
	service := &nodeScanService{peers: map[*mosiPeer]bool{peer: true}}
	defer service.stopObjects()
	imported, err := service.handleResolver(context.Background(), peer, scm.NewNil())(17)
	if err != nil {
		t.Fatal(err)
	}
	scm.SendHandleResult(imported, scm.NewInt(42))
	message := takeMosi(peer.outgoing)
	if message.Channel != "17" || len(message.Payload) == 0 || message.Payload[0] != handleFinalValue {
		t.Fatal("result did not carry its final release", message)
	}
	value, err := schemeValue(message.Payload[1:]).reconstruct()
	if err != nil || value.Int() != 42 {
		t.Fatal(value, err)
	}
	registry := service.objectRegistry()
	registry.mu.Lock()
	remaining := len(registry.remoteHandles)
	releases := len(registry.releases)
	registry.mu.Unlock()
	if remaining != 0 || releases != 0 || peer.outgoing.count.Load() != 0 {
		t.Fatal("single result retained an import or queued a second release", remaining, releases)
	}
}

func TestClosedReturnHandleDoesNotReconstructAlreadyLookedUpDelivery(t *testing.T) {
	service := &nodeScanService{}
	defer service.stopObjects()
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox(), objectPeer: clusterObjectPeer{"sender", "boot"}}
	receiver := scm.NewResultReceiver()
	expression, err := service.handleBindings(&scm.SerializationContext{}, peer).HandleExpression(receiver)
	if err != nil {
		t.Fatal(err)
	}
	slot := uint64(expression.Slice()[1].Int())
	previous, exists := service.channels.Load(handleChannel(slot))
	if !exists {
		t.Fatal("missing return channel")
	}
	var reconstructed atomic.Int32
	name := "test_expired_return_constructor"
	scm.Declare(&scm.Globalenv, &scm.Declaration{Name: name, Fn: func(...scm.Scmer) scm.Scmer { reconstructed.Add(1); return scm.NewInt(42) }, Type: &scm.TypeDescriptor{Kind: "func", Return: &scm.TypeDescriptor{Kind: "any"}}})
	// This is a valid portable-value constructor in a result tail. A reader
	// which looked up the receiver before cancellation must not evaluate it
	// after the consumer has closed that receiver.
	payload := append([]byte{handleValue}, []byte("(serialized_value 1 ("+name+"))")...)
	receiver.Close()
	previous.(scm.ClusterRequestHandler).HandleClusterRequest(&channelDelivery{Context: context.Background(), peer: peer}, payload)
	peer.workers.Wait()
	if reconstructed.Load() != 0 {
		t.Fatal("closed return channel reconstructed expired delivery")
	}
}

func TestReturnHandleQueryCleanupJoinsAdmittedDecoding(t *testing.T) {
	service := &nodeScanService{}
	defer service.stopObjects()
	peer := &mosiPeer{done: make(chan struct{}), outgoing: newMosiMailbox(), objectPeer: clusterObjectPeer{"sender", "boot"}}
	tx := NewTxContext(TxCursorStability)
	tx.beginQuery(nil, 1, "return decoder")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	defer func() { once.Do(func() { close(release) }); tx.endQuery(1) }()
	receiver := scm.NewResultReceiver()
	defer runtime.KeepAlive(receiver)
	expression, err := service.handleBindings(&scm.SerializationContext{Invocation: scm.NewAny(tx)}, peer).HandleExpression(receiver)
	if err != nil {
		t.Fatal(err)
	}
	slot := uint64(expression.Slice()[1].Int())
	name := "test_admitted_return_constructor"
	scm.Declare(&scm.Globalenv, &scm.Declaration{Name: name, Fn: func(...scm.Scmer) scm.Scmer { close(entered); <-release; return scm.NewInt(42) }, Type: &scm.TypeDescriptor{Kind: "func", Return: &scm.TypeDescriptor{Kind: "any"}}})
	payload := append([]byte{handleValue}, []byte("(serialized_value 1 ("+name+"))")...)
	peer.channels = &service.channels
	if !peer.dispatchMessage(mosiMessage{Channel: handleChannel(slot), Payload: payload}, len(payload), time.Time{}) {
		t.Fatal("delivery refused")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("result constructor did not start")
	}
	receiver.Close()
	finished := make(chan struct{})
	go func() { tx.endQuery(1); close(finished) }()
	select {
	case <-finished:
		t.Fatal("query cleanup overtook an admitted result constructor")
	case <-time.After(50 * time.Millisecond):
	}
	once.Do(func() { close(release) })
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("completed result constructor stranded cleanup")
	}
	peer.workers.Wait()
}

func TestRemoteScanSpecializedPayloadLayouts(t *testing.T) {
	address := "0000000000000001"
	parameters := []byte{7, 8, 9}
	request, err := encodeInvocation("cluster.report", address, nil, parameters)
	if err != nil {
		t.Fatal(err)
	}
	want := append(appendNodeBlob(nil, []byte(address)), parameters...)
	if !bytes.Equal(request, want) {
		t.Fatal("report has fields beyond its return address and parameters")
	}
	got, refs, body, err := decodeInvocation("cluster.report", request)
	if err != nil || got != address || len(refs) != 0 || !bytes.Equal(body, parameters) {
		t.Fatal("report parameters changed", err)
	}
	if _, err := encodeInvocation("cluster.report", address, []scm.ClusterReference{{Token: "unused"}}, parameters); err == nil {
		t.Fatal("unrelated capture grants accepted")
	}
	completion, err := encodeScanCompletion(scanCompletion{Data: parameters})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(completion, append([]byte{scanCompletionMarker, 0}, parameters...)) {
		t.Fatal("success result has unrelated metadata")
	}
	if _, _, _, err := decodeInvocation("scan.execute", []byte{200}); err == nil {
		t.Fatal("truncated invocation accepted")
	}
	if err := decodeScanCompletion([]byte{scanCompletionMarker, 128}, new(scanCompletion)); err == nil {
		t.Fatal("unknown completion flags accepted")
	}
	task := remoteScanTask{Version: scanWireVersion, Operator: shardScanOperator(0), Shard: remoteScanShard{Schema: 3, Resource: mosiResource{Database: "memcp-tests", Table: "items", Shard: "11111111-1111-4111-8111-111111111111"}}, Filter: []byte("filter-code"), MapReducer: []byte("reducer-code"), Neutral: []byte("0")}
	encoded, err := marshalNode(task)
	if err != nil {
		t.Fatal(err)
	}
	var restored remoteScanTask
	if err := unmarshalNode(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.Shard != task.Shard || !bytes.Equal(restored.MapReducer, task.MapReducer) || !bytes.Equal(restored.Neutral, task.Neutral) {
		t.Fatal("scan parameters changed")
	}
	old := appendNode(nil, reflect.ValueOf(task), 0)
	t.Logf("scan task parameter payload: previous named record %d bytes, specialized %d bytes", len(old), len(encoded))
	for _, name := range []string{"filter_columns", "mapreducer", "transaction", "operator", "schema"} {
		if bytes.Contains(encoded, []byte(name)) {
			t.Fatalf("field name %s on wire", name)
		}
	}
}

func TestRemoteScanDirectionUsesNativeValueContract(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		comparator := scm.Collate(scm.NewString("utf8mb4"), scm.NewBool(reverse)).Func()
		ctx := (&scm.SerializationContext{}).WithPeer(&scm.SerializationPeer{Declare: func(string, []byte, bool) error { t.Fatal("native relation was declared as a lambda"); return nil }})
		encoded, err := freezeScanDirection(comparator, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte("lambda")) || bytes.Contains(encoded, []byte("cluster_value")) {
			t.Fatal("invented code for native relation", string(encoded))
		}
		value, err := schemeValue(encoded).reconstruct()
		ctx.Queued()
		if err != nil {
			t.Fatal(err)
		}
		name, gotReverse, ok := scm.LookupCollate(value.Func())
		if !ok || name != "utf8mb4" || gotReverse != reverse {
			t.Fatal("relation identity lost")
		}
	}
	if _, err := freezeScanDirection(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }, nil); err == nil {
		t.Fatal("nonportable comparator accepted")
	}
}

func TestProjectedKeyLookupRoundTrip(t *testing.T) {
	Init(scm.Globalenv)
	a, b := scm.NewString("a"), scm.NewString("b")
	zero, two := scm.NewInt(0), scm.NewInt(2)
	for _, values := range [][]scm.Scmer{nil, {a, zero, b, two}} {
		keys := recSetProjectKeys{width: 2, values: values}
		local := keys.lookupPredicate()
		encoded, err := scm.MarshalProcedure(local)
		if err != nil {
			t.Fatal(err)
		}
		remote, err := scm.UnmarshalProcedure(encoded, scm.ProcedureDecode{})
		if err != nil {
			t.Fatal(err)
		}
		for _, predicate := range []scm.Scmer{local, remote} {
			for _, sample := range []struct {
				x, y scm.Scmer
				want bool
			}{{a, zero, len(values) > 0}, {b, two, len(values) > 0}, {a, two, false}, {b, zero, false}, {scm.NewNil(), zero, false}, {a, scm.NewNil(), false}} {
				if got := scm.ToBool(scm.Apply(predicate, sample.x, sample.y)); got != sample.want {
					t.Fatalf("projected key %+v returned %v", sample, got)
				}
			}
			func() {
				defer func() {
					if recover() != "recset key lookup received the wrong number of key values" {
						t.Fatal("missing lookup arity error")
					}
				}()
				scm.Apply(predicate, a)
			}()
		}
	}
}

func TestProjectedUnionPreservesInputs(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tprojectedunion", 4)
	RebuildTable(tbl, true, false, nil)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("duplicate")}, {scm.NewInt(5), scm.NewNil()}}, nil, scm.NewNil(), false, nil)
	project := func(condition, column string) scm.Scmer {
		filter := scm.Eval(scm.Read(t.Name(), condition, true), &scm.Globalenv)
		return tbl.scanProjectedKeys(nil, scm.NewSlice(nil), nil, []string{"id"}, filter, []string{column})
	}
	left := project("(lambda (id) (< id 3))", "id")
	right := project("(lambda (id) (> id 1))", "id")
	input := unionProjectedKeys([]scm.Scmer{right, left, right})
	union := projectedKeysFromScmer(input)
	keys := sourceProjectKeys(nil, input, []string{"id"})
	if !keys.buildNumericLookup() || keys.numericSpan != 5 || union.keys.numericSpan != 0 {
		t.Fatal("numeric lookup must be private to the ordered consumer")
	}
	if got := projectJoin(nil, input, []string{"id"}, tbl, []string{"id"}).count; got != 6 {
		t.Fatalf("expected all six target rows including the duplicate, got %d", got)
	}
	t.Run("mismatched columns", func(t *testing.T) {
		defer func() {
			if recover() != "incompatible projected key columns" {
				t.Fatal("expected column mismatch")
			}
		}()
		sourceProjectKeys(nil, input, []string{"payload"})
	})
	if union.keys.count() != 5 || projectedKeysFromScmer(left).keys.count() != 2 || projectedKeysFromScmer(right).keys.count() != 4 {
		t.Fatal("incorrect distinct counts after union")
	}
	for i := int64(1); i <= 5; i++ {
		if !union.keys.contains([]scm.Scmer{scm.NewInt(i)}) {
			t.Fatalf("missing id %d", i)
		}
	}
	payload := project("(lambda (id) (> id 0))", "payload")
	if projectedKeysFromScmer(payload).keys.count() != 5 {
		t.Fatal("null payload entered key projection")
	}
	defer func() {
		if recover() != "incompatible projected key union" {
			t.Fatal("expected column mismatch")
		}
	}()
	unionProjectedKeys([]scm.Scmer{left, payload})
}

func TestPartitionMutationExtentRoundTrip(t *testing.T) {
	for _, n := range []uint32{0, 7} {
		id := uuid.New()
		extent := partitionMutationExtent{Shard: id, Main: 13, Delta: n}
		access := scanAccess{runtime: &scanAccessRuntime{mutation: true, mutationExtent: &extent}}
		encoded, err := freezeScanAccess(access)
		if err != nil {
			t.Fatal(err)
		}
		var writer mosiWriter
		writer.access(encoded)
		reader := nodeReader{data: writer.data}
		received, err := reader.access().bind()
		if err != nil || len(reader.data) != 0 || !received.runtime.mutation || received.runtime.mutationExtent == nil || *received.runtime.mutationExtent != extent {
			t.Fatalf("mutation extent %v lost on transfer: %v", extent, err)
		}
		shard := &storageShard{uuid: id, main_count: 13}
		if got := shard.mutationUpper(received, int(n)+1); got != 13+n {
			t.Fatalf("newly appended row in mutation input: %d", got)
		}
		mustReject := func(delta int) {
			t.Helper()
			defer func() {
				if recover() == nil {
					t.Fatal("accepted a changed partition generation")
				}
			}()
			shard.mutationUpper(received, delta)
		}
		if n > 0 {
			mustReject(int(n) - 1)
		}
		shard.main_count++
		mustReject(int(n))
		shard.main_count--
		shard.uuid = uuid.New()
		mustReject(int(n))
	}
}

// A peer may replace a row before this scan gets its writer. A row appended
// by this scan after admission, on the other hand, must not be revisited.
func TestCursorPartitionExtentAtRemoteWriterAdmission(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tremote_cursor_extent", 4)
	peer, service, _ := setupRemoteScanConnection(t)
	var parts remoteScanDescription
	if err := service.control(context.Background(), peer, "scan.describe", remoteScanDescribe{scanWireVersion, tbl.schema.Name, tbl.Name}, &parts, true); err != nil {
		t.Fatal(err)
	}
	shard := tbl.ActiveShards()[0]
	stub := &storageShard{uuid: shard.uuid, t: tbl}
	target := &shardScanTarget{resource: parts[0].Resource, executor: &peerScanExecutor{peer: peer, ctx: context.Background(), prepared: parts[0].remoteScanShard}}
	stub.scanTarget.Store(target)
	count := func(owner scm.Scmer, want int64) {
		t.Helper()
		mapper := scm.Eval(scm.Read(t.Name(), "(lambda (acc update) (+ acc 1))", true), &scm.Globalenv)
		invocation := shardScanInvocation{mapReduce: mapper, callbackCols: []string{"$update"}, neutral: scm.NewInt(0),
			access: scanAccess{runtime: &scanAccessRuntime{mutation: true, cursorExtent: owner}}}
		result := invocation.delegate(stub, shardReadDelegation{target})
		if result.err.r != nil || !result.res.IsInt() || result.res.Int() != want {
			t.Fatalf("remote writer saw %v, want %d, error %v", result.res, want, result.err.r)
		}
	}
	waiting := newCursorExtentOwner(context.Background())
	arriving := newCursorExtentOwner(context.Background())
	shard.registerCursorExtent(nil, arriving)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("arrived")}}, nil, scm.NewNil(), false, nil)
	count(arriving, 4)
	count(waiting, 5)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(6), scm.NewString("later")}}, nil, scm.NewNil(), false, nil)
	count(waiting, 5)
	count(newCursorExtentOwner(context.Background()), 6)
}
