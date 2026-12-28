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
import "runtime"
import "strings"
import "encoding/binary"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

// Version 22 combines native redirect progress with shared lambda code and binary parameters.
const scanWireVersion = 24

type remoteScanShard struct {
	Schema   uint64       `json:"schema"`
	Resource mosiResource `json:"resource"`
}
type remoteScanDescriptor struct {
	remoteScanShard
	Object *scm.ClusterReference `json:"object,omitempty"`
}

type remoteScanDescription []remoteScanDescriptor

func (description remoteScanDescription) ClusterObjectOffers() []scm.ClusterReference {
	var result []scm.ClusterReference
	for _, part := range description {
		if part.Object != nil {
			result = append(result, referenceOffers(*part.Object)...)
		}
	}
	return result
}

type remoteScanDescribe struct {
	Version  int    `json:"version"`
	Database string `json:"database"`
	Table    string `json:"table"`
}

type remoteScanTask struct {
	Definition    *scanDefinition
	bindings      *scm.SerializationContext
	AcquireFrom   string                `json:"acquire_from,omitempty"` // owner not to route back to: it refused capacity or named this peer its successor
	Order         *remoteScanOrder      `json:"order,omitempty"`
	Operator      shardScanOperator     `json:"operator"`
	Stride        int                   `json:"stride,omitempty"`
	Batch         []schemeValue         `json:"batch,omitempty"`
	Input         *scm.ClusterReference `json:"input,omitempty"`
	Transaction   *scm.ClusterReference `json:"transaction,omitempty"`
	Access        remoteScanAccess      `json:"access"`
	Version       int                   `json:"version"`
	Shard         remoteScanShard       `json:"shard"`
	FilterColumns []string              `json:"filter_columns"`
	Filter        []byte                `json:"filter"`
	MapColumns    []string              `json:"map_columns"`
	MapReducer    []byte                `json:"mapreducer"`
	Neutral       []byte                `json:"neutral"`
}
type remoteScanResult struct {
	bindings       *scm.SerializationContext
	Redirect       *clusterScanRedirect `json:"redirect,omitempty"` // routing refusal before acquiring payload or executing callbacks
	Rejected       bool                 `json:"rejected,omitempty"` // capacity refusal before executing scan callbacks
	Version        int                  `json:"version"`
	Shard          remoteScanShard      `json:"shard"`
	Value          []byte               `json:"value"`
	OutCount       int64                `json:"out_count"`
	InputCount     int64                `json:"input_count"`
	CandidateCount int64                `json:"candidate_count"`
}

// The authenticated connection owns operation cancellation and duplicate suppression.
// The return channel also identifies the invocation cancellation scope.
type scanRPCSession struct {
	peer      *mosiPeer
	peerReady chan struct{}
	tasks     scanTaskRegistry
	service   *nodeScanService // immutable connection-owned role adapter
	remoteID  string           // authenticated identity, never taken from an RPC assertion
}

func newScanRPCSession() *scanRPCSession {
	return &scanRPCSession{peerReady: make(chan struct{})}
}
func (s *scanRPCSession) bindPeer(peer *mosiPeer) { s.peer = peer; close(s.peerReady) }
func (s *scanRPCSession) handle(ctx context.Context, method string, data []byte) (any, error) {

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Control traffic (membership, owner discovery and residency hints) must
	// not consume compute slots. Saturated shard execution is neither evidence
	// of a dead owner nor a reason to reject the protocol needed to finish it.
	if method == "scan.cancel" {
		<-s.peerReady
		return s.channelMessage(ctx, method, data)
	}
	if strings.HasPrefix(method, "object.") {
		return s.handleObject(ctx, method, data)
	}
	if strings.HasPrefix(method, "cluster.") {
		if s.service == nil || s.service.cluster == nil {
			return nil, fmt.Errorf("cluster membership is not enabled")
		}
		return s.service.cluster.executeClusterRequest(context.WithValue(ctx, clusterObjectSessionKey{}, s), scm.ClusterRequest{Method: method, Payload: data})
	}

	switch method {
	case "scan.describe":
		var request remoteScanDescribe
		if err := unmarshalNode(data, &request); err != nil {
			return nil, err
		}
		object := GetDatabase(request.Database)
		if object == nil {
			return nil, fmt.Errorf("unknown remote database")
		}
		return object.executeClusterRequest(context.WithValue(ctx, clusterObjectSessionKey{}, s), scm.ClusterRequest{Method: method, Payload: request})
	case "insert.execute":
		var request remoteInsertTask
		if err := unmarshalNode(data, &request); err != nil {
			return nil, err
		}
		object := GetDatabase(request.Database)
		if object == nil {
			return nil, fmt.Errorf("unknown remote database")
		}
		return object.executeClusterRequest(context.WithValue(ctx, clusterObjectSessionKey{}, s), scm.ClusterRequest{Method: method, Payload: request})
	case "scan.execute":
		var request remoteScanTask
		if err := unmarshalNode(data, &request); err != nil {
			return nil, err
		}
		object := GetDatabase(request.Shard.Resource.Database)
		if object == nil {
			return nil, fmt.Errorf("unknown remote database")
		}
		return object.executeClusterRequest(context.WithValue(ctx, clusterObjectSessionKey{}, s), scm.ClusterRequest{Method: method, Payload: request})
	}
	return nil, fmt.Errorf("unknown remote scan method")
}

// The database handler owns the sole scan preparation path, including shared-
// backend tasks and optionally retained historical inputs. It reconstructs TX
// and captures once, acquires one native read generation, then delegates the
// prepared invocation to that shard's HandleClusterRequest. No transport adapter
// prepares, reacquires or directly executes a scan.
func (database *database) executeScanTask(ctx context.Context, s *scanRPCSession, request remoteScanTask, input *storageShard) (any, error) {
	if request.Version != scanWireVersion || !request.Shard.Resource.valid() || request.Shard.Resource.Shard == "" {
		return nil, fmt.Errorf("invalid remote scan contract")
	}
	if request.Operator > shardUniqueTryAdmit || request.Stride < 0 || (request.Operator != shardReduce && request.Stride != 0) || (request.Stride == 0 && len(request.Batch) != 0) || (request.Stride > 0 && len(request.Batch)%request.Stride != 0) {
		return nil, fmt.Errorf("invalid remote scan invocation")
	}
	if request.Operator == shardUniqueTryAdmit && (input != nil || !request.Access.Mutation) {
		return nil, fmt.Errorf("partition admission requires the current write generation")
	}
	if (request.Access.MutationExtent != nil || len(request.Access.CursorExtent) != 0) && (request.Operator != shardReduce || !request.Access.Mutation || !scanMutates(request.MapColumns)) {
		return nil, fmt.Errorf("partition extent requires a mutation scan")
	}
	if (request.Operator == shardOrdered) != (request.Order != nil) {
		return nil, fmt.Errorf("missing or unexpected ordered scan contract")
	}
	for _, cols := range [][]string{request.FilterColumns, request.MapColumns} {
		for _, col := range cols {
			if slot, batch := parseBatchPseudoColName(col); batch && slot >= request.Stride {
				return nil, fmt.Errorf("batch column outside its input row")
			}
			if strings.HasPrefix(col, "$") && !(request.Access.Mutation && (col == "$update" || strings.HasPrefix(col, "$increment:"))) {
				return nil, fmt.Errorf("remote scan rejects query-local or mutation columns")
			}
		}
	}
	if request.Definition != nil {
		if input != nil || request.Access.Mutation || !request.Operator.readsPublicDefinition() || !sharedClusterDatabase(request.Shard.Resource.Database) {
			return nil, fmt.Errorf("invalid borrowed scan definition")
		}
		ctx = context.WithValue(ctx, scanDefinitionKey{}, &scanDefinitionScope{scanDefinition: request.Definition, database: request.Shard.Resource.Database, sender: s.peer.objectPeer.ID})
	}
	invocation, err := s.beginInvocation(ctx, request.Transaction, "remote shard reduction")
	if err != nil {
		return nil, err
	}
	defer invocation.close()
	tx, decode := invocation.tx, invocation.decode
	if scope := definitionScope(ctx); scope != nil && !scope.bindDriver(tx, invocation.anonymous) {
		return nil, fmt.Errorf("remote scan definition requires its original writer")
	}
	if len(request.Access.CursorExtent) != 0 && (request.Access.MutationExtent != nil || input != nil || tx.Mode != TxCursorStability) {
		return nil, fmt.Errorf("invalid cursor mutation owner")
	}
	filter, err := scm.UnmarshalProcedure(request.Filter, decode)
	if err != nil {
		return nil, err
	}
	reducer, err := scm.UnmarshalProcedure(request.MapReducer, decode)
	if err != nil {
		return nil, err
	}
	var order *shardOrderInvocation
	if request.Order != nil {
		order, err = request.Order.bind(decode)
		if err != nil {
			return nil, err
		}
	}
	batch := make([]scm.Scmer, len(request.Batch))
	for i, item := range request.Batch {
		var err error
		batch[i], err = item.reconstruct(decode)
		if err != nil {
			return nil, err
		}
	}
	neutral, err := schemeValue(request.Neutral).reconstruct(decode)
	if err != nil {
		return nil, err
	}
	var output remoteScanResult
	withInput := func(execute func(*storageShard) error) error {
		return withRemoteScanShard(&request.Shard, tx, request.Access.Mutation, request.Operator, s.peer.objectPeer.ID, request.AcquireFrom, execute)
	}
	if input != nil {
		withInput = func(execute func(*storageShard) error) error {
			shard := input
			if shard.uuid.String() != request.Shard.Resource.Shard || shard.t.filterSchemaFingerprint() != request.Shard.Schema || shard.t.schema.Name != request.Shard.Resource.Database || shard.t.Name != request.Shard.Resource.Table {
				return fmt.Errorf("retained input generation/schema mismatch")
			}
			lease := shard.getRead(tx, shardReadOptions{snapshot: true})
			defer lease.Release()
			return execute(shard)
		}
	}
	err = withInput(func(shard *storageShard) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		access, err := request.Access.bind(decode)
		if err != nil {
			return err
		}
		for _, item := range request.Access.Boundaries {
			boundary := ScanBoundaryFromScmer(item)
			for _, slot := range []int{boundary.LowerSlot(), boundary.UpperSlot()} {
				if slot <= -2 && -slot-2 >= request.Stride {
					return fmt.Errorf("batch boundary outside its input row")
				}
			}
		}
		// Only the native shard handler executes the operator. The database owns
		// resolution/acquisition; the transport knows neither placement nor scans.
		value, err := shard.executeClusterRequest(ctx, scm.ClusterRequest{Method: "scan", Payload: shardScanInvocation{writeAcquired: request.Access.Mutation && input == nil, order: order, operator: request.Operator, stride: request.Stride, batchdata: batch, tx: tx, access: access, conditionCols: request.FilterColumns, condition: filter, callbackCols: request.MapColumns, mapReduce: reducer, neutral: neutral}})
		if err != nil {
			return err
		}
		result := value.(scanResult)
		var offered []scm.ClusterReference
		var bindings *scm.SerializationContext
		bindings = (&scm.SerializationContext{}).WithExport(func(envelope *scm.SerializationContext, object scm.ClusterObject, view scm.Scmer) (scm.ClusterReference, error) {
			ref, err := s.service.exportObject(s.peer, object, view, envelope)
			if err == nil {
				offered = append(offered, ref)
			}
			return ref, err
		})
		bindings = bindings.WithPeer(s.peer.valuePeer())
		encoded, err := freezeScanValue(result.res, bindings)
		if err != nil {
			s.service.cancelObjectOffers(s.peer, offered)
			return err
		}
		output = remoteScanResult{bindings: bindings, Version: scanWireVersion, Shard: request.Shard, Value: []byte(encoded), OutCount: result.outCount, InputCount: result.inputCount, CandidateCount: result.candidateCount}
		return nil
	})
	if busy, ok := err.(uniqueReservationBusy); ok {
		value, encodeErr := freezeScanValue(scm.NewSlice([]scm.Scmer{scm.NewString("busy"), scm.NewString(busy.shard.Resource.Shard), scm.NewBool(busy.capacity), scm.NewBool(busy.retry)}))
		if encodeErr != nil {
			return nil, encodeErr
		}
		output = remoteScanResult{Version: scanWireVersion, Shard: request.Shard, Value: []byte(value)}
		err = nil
	}
	if _, capacity := err.(clusterCapacityRejection); capacity {
		return remoteScanResult{Rejected: true}, nil
	}
	if redirect, ok := err.(clusterScanRedirect); ok {
		return remoteScanResult{Redirect: &redirect}, nil
	}
	if err != nil {
		return nil, err
	}
	reply, err := boundedScanReply(output)
	if err == nil {
		err = invocation.commit(ctx)
	}
	if err != nil {
		s.service.cancelObjectOffers(s.peer, output.ClusterObjectOffers())
	}
	if err == nil && sharedClusterDatabase(database.Name) {
		s.service.cluster.received.Add(1) // completed remote task, outside all row loops
	}
	return reply, err
}

// The measured faster path retains the first encoding. The frame encoder
// still bounds the actual outer message, including headers, at send time.
type encodedReply struct {
	bindings *scm.SerializationContext
	data     []byte
	offers   []scm.ClusterReference
}

func (reply encodedReply) ClusterObjectOffers() []scm.ClusterReference { return reply.offers }
func boundedScanReply(value any) (any, error) {
	data, err := marshalNode(value)
	if err != nil {
		return nil, err
	}
	if len(data) > 192*1024 {
		return nil, fmt.Errorf("result exceeds node frame limit")
	}
	var offers []scm.ClusterReference
	if source, ok := value.(interface{ ClusterObjectOffers() []scm.ClusterReference }); ok {
		offers = source.ClusterObjectOffers()
	}
	var bindings *scm.SerializationContext
	if source, ok := value.(interface {
		serializationBindings() *scm.SerializationContext
	}); ok {
		bindings = source.serializationBindings()
	}
	return encodedReply{data: data, offers: offers, bindings: bindings}, nil
}

// remoteScanRedirectForReport consumes one report's route and raw permission.
// It makes no acquisition: the existing native boundary still grants all rights.
func remoteScanRedirectForReport(record replicaRecord, observed mosi.Phase, self, sender, acquireFrom string) *clusterScanRedirect {
	local := mosi.ParsePhase(record.State).Readable()
	acquiring := observed.Requested()
	owner := record.Owner
	if record.Handoff != "" {
		owner = record.Handoff
	}
	if !local && !acquiring && owner != "" && owner != self && owner != sender && owner != acquireFrom {
		return &clusterScanRedirect{Owner: owner, Epoch: record.Epoch, Generation: record.Resource.Shard}
	}
	return nil
}

// Acquire through the same schema/shard MOSI and generation lifetime boundaries
// as a local scan. Routing hints follow its current generation; physical input
// IDs are retained only by the explicit native object path.
func withRemoteScanShard(expected *remoteScanShard, tx *TxContext, mutation bool, operator shardScanOperator, sender, acquireFrom string, execute func(*storageShard) error) (err error) {
	// A shared-backend worker either admits this generation once or refuses
	// before scan callbacks. Capacity refusal alone permits choosing another peer.
	ownerBound := operator == shardUniqueReserve
	tryWrite := operator == shardUniqueTryAdmit
	shared := sharedClusterDatabase(expected.Resource.Database)
	if tryWrite && (!shared || !mutation) {
		return fmt.Errorf("partition admission requires shared write access")
	}
	ctx := scanQueryContext(tx, context.Background())
	var db *database
	var tbl, borrowed *table
	if scope := definitionScope(ctx); scope != nil {
		if scope.sender != sender || scope.database != expected.Resource.Database || tx == nil || !(tx.coordinator == nil && tx.autoCommit || scope.matches(tx)) {
			return fmt.Errorf("remote scan definition belongs to a different invocation")
		}
		db = GetDatabase(expected.Resource.Database)
		if !shared || mutation || !operator.readsPublicDefinition() || db == nil || !scope.captured.Load() {
			return fmt.Errorf("cannot retain remote scan definition")
		}
		// A registered peer may still be opening its local catalog. Join
		// the same load barrier as findShard before taking definitionMu.
		db.ensureLoaded()
		if !db.definitionMu.TryRLock() {
			return fmt.Errorf("cannot retain remote scan definition")
		}
		defer db.definitionMu.RUnlock()
		borrowed = scope.input(db, *expected)
		if borrowed == nil {
			return fmt.Errorf("remote input does not match the retained definition")
		}
		tbl = borrowed
	} else {
		if shared {
			acquireClusterRead(ctx, mosiResource{Database: expected.Resource.Database})
		}
		db = GetDatabase(expected.Resource.Database)
		if db == nil {
			return fmt.Errorf("remote schema disappeared")
		}
		schemaLease := db.GetRead(tx)
		defer schemaLease.Release()
		tbl = db.GetTableForTx(expected.Resource.Table, false, tx)
	}
	if tbl == nil {
		return fmt.Errorf("remote table disappeared")
	}
	if expected.Schema == 0 || tbl.filterSchemaFingerprint() != expected.Schema {
		return fmt.Errorf("remote scan schema changed")
	}
	// Resolve the logical resource before looking for a physical generation.
	// A cold candidate may know only the old UUID; its ordinary MOSI acquisition
	// installs the current content and forwarding route from the actual owner.
	var sourceCell *replicaCell
	if r := activeReplication(tbl.schema); r != nil && (shared || r.lookupCell(expected.Resource) != nil) {
		if shared {
			// A task can arrive through a stale owner hint. Follow the native
			// forwarding route before acquiring rights: recalling a shard from
			// this transaction's own participant would wait for its own end.
			r.restoreResourceRoutes(expected.Resource)
			record, observed := r.cluster.report(expected.Resource)
			// Owner-group reservations refuse before shard acquisition. Even
			// joining MR can depend on another group held by this coordinator.
			if ownerBound && r.resourceCell(record.Resource).ownstate.Phase() != mosi.M {
				return uniqueReservationBusy{shard: *expected}
			}
			// Retained permission and an in-flight request belong to the same
			// report. A grant between observations cannot create a stale redirect.
			// A handover still routes to its recipient before the final owner ACK;
			// sender/capacity exclusions and owner-bound admission remain unchanged.
			if redirect := remoteScanRedirectForReport(record, observed, r.id, sender, acquireFrom); redirect != nil {
				return *redirect
			}
		}
		wanted := mosi.S
		if mutation {
			wanted = mosi.M
		}
		if ownerBound && shared {
			// Its native handler owns nonblocking GetWrite for the whole group.
			// Reacquiring S here could wait after the M check raced a handover.
			sourceCell = r.resourceCell(expected.Resource)
		} else if tryWrite {
			// A partition UPDATE already owns the source. Neither direction of
			// a concurrent swap may wait for the other transaction to finish.
			if !r.cluster.tryAcquire(ctx, expected.Resource, mosi.M) {
				return uniqueReservationBusy{shard: *expected}
			}
			sourceCell = r.resourceCell(expected.Resource).resolved()
		} else {
			sourceCell = r.obtain(expected.Resource, wanted, replicationUser(tx), tx)
		}
	}
	declarations := tbl.columnNamesSnapshot.Load()
	for {
		topology := tbl.activeTopology()
		var selected *storageShard
		if sourceCell != nil {
			selected = sourceCell.publishedShard()
		}
		// A newly declared native shard can already have a routing/permission
		// cell before its first payload publication. Its topology remains the
		// owner of that existing physical generation.
		if selected == nil {
			resource := expected.Resource
			if sourceCell != nil {
				// Acquisition already resolved UUID forwarding. An unpublished
				// payload binds to that native identity, not the sender's alias.
				resource = *sourceCell.resolved().resource.Load()
			}
			selected = findScanShard(tbl, resource)
			if selected == nil {
				return fmt.Errorf("remote shard disappeared: requested %s, acquired %s, %d active shards", expected.Resource.key(), resource.key(), len(topology.shards))
			}
		}
		if !topology.acquireOperation() {
			continue
		}
		selected.activeScanners.Add(1)
		if tbl.topology.Load() != topology {
			selected.activeScanners.Add(-1)
			topology.releaseOperation()
			continue
		}
		return func() error {
			defer topology.releaseOperation()
			defer selected.activeScanners.Add(-1)
			// Ordinary tasks acquire the current native generation. Acquiring
			// MOSI rights can install a replacement even for the same UUID; a
			// snapshot read of selected would then consume its revoked payload.
			// Only an explicit input object above retains historical physical IDs.
			var lease ReadAccess
			var capacity, busy bool
			shard := selected
			if !ownerBound {
				func() {
					defer func() {
						if failure := recover(); failure != nil {
							if _, delegated := failure.(shardReadDelegation); shared && delegated {
								capacity = true
							} else {
								panic(failure)
							}
						}
					}()
					if mutation {
						write, admitted := selected.getWrite(tx, !tryWrite, nil)
						if !admitted {
							busy = true
							return
						}
						lease = ReadAccess{shard: write.shard, mutation: &write}
					} else {
						lease = selected.getRead(tx, shardReadOptions{borrowedDefinition: borrowed})
					}
				}()
				if busy {
					return uniqueReservationBusy{shard: *expected}
				}
				if capacity {
					return clusterCapacityRejection{}
				}
				defer lease.Release()
				shard = lease.shard
			}
			// The reservation handler supplies GetWrite; other operators use
			// the prepared read/write lease above. Never take both admissions.
			if err := execute(shard); err != nil {
				return err
			}
			if tbl.columnNamesSnapshot.Load() != declarations || tbl.filterSchemaFingerprint() != expected.Schema || db.tables.Get(tbl.Name) != tbl {
				return fmt.Errorf("remote scan schema changed")
			}
			return nil
		}()
	}
}

type peerScanExecutor struct {
	acquireFrom string
	input       *scm.ClusterReference
	inputLease  scm.Scmer // keeps the imported old-generation handle until its query is unreachable
	peer        *mosiPeer
	ctx         context.Context
	prepared    remoteScanShard
}

func (origin *peerScanExecutor) ExecuteShardScan(resource mosiResource, invocation shardScanInvocation) scanResult {
	executor := *origin
	executor.ctx = scanQueryContext(invocation.tx, origin.ctx)
	defer runtime.KeepAlive(executor.inputLease)
	condition := invocation.condition
	if condition.IsNil() {
		condition = scm.Eval(scm.Read("remote unconditional filter", "(lambda args true)", true), &scm.Globalenv)
	}
	owner := invocation.tx
	if owner != nil {
		owner.ensureClusterIdentity()
	}
	if owner == nil || !owner.queryActive.Load() {
		owner = NewTxContext(TxCursorStability)
		owner.beginQuery(nil, 0, "remote operator")
		defer owner.endQuery(0)
	}
	bindings := &scm.SerializationContext{Invocation: scm.NewAny(owner)}
	if tx := invocation.tx; tx != nil && tx.queryActive.Load() {
		if existing := tx.remoteBindings.Load(); existing != nil {
			bindings = existing
		} else if !tx.remoteBindings.CompareAndSwap(nil, bindings) {
			bindings = tx.remoteBindings.Load()
		}
	}
	var offers []scm.ClusterReference
	submitted := false
	defer func() {
		if !submitted {
			executor.peer.scanService.cancelObjectOffers(executor.peer, offers)
		}
	}()
	var captured *transactionState
	bindings = bindings.WithExport(func(envelope *scm.SerializationContext, object scm.ClusterObject, view scm.Scmer) (scm.ClusterReference, error) {
		if state, ok := object.(*transactionState); ok && invocation.tx == nil && state.coordinator == nil && (&TxContext{transactionState: state}).readySchemaLease(GetDatabase(resource.Database)) != nil {
			if captured != nil && state != captured {
				return scm.ClusterReference{}, fmt.Errorf("conflicting captured schema writers")
			}
			captured = state
		}
		ref, err := executor.peer.scanService.exportObject(executor.peer, object, view, envelope)
		if err == nil {
			offers = append(offers, ref)
		}
		return ref, err
	})
	bindings = executor.peer.scanService.handleBindings(bindings, executor.peer)
	filter, err := scm.MarshalProcedure(condition, bindings)
	if err != nil {
		panic(err)
	}
	mapReduce := invocation.mapReduce
	if invocation.operator != shardReduce {
		mapReduce = scm.Eval(scm.Read("remote exists", "(lambda args false)", true), &scm.Globalenv)
	}
	reducer, err := scm.MarshalProcedure(mapReduce, bindings)
	if err != nil {
		panic(err)
	}
	neutral, err := freezeScanValue(invocation.neutral, bindings)
	if err != nil {
		panic(err)
	}
	task := remoteScanTask{bindings: bindings, AcquireFrom: executor.acquireFrom, Operator: invocation.operator, Stride: invocation.stride, Input: executor.input, Version: scanWireVersion, Shard: executor.prepared, FilterColumns: invocation.conditionCols, Filter: filter, MapColumns: invocation.callbackCols, MapReducer: reducer, Neutral: []byte(neutral)}
	if invocation.order != nil {
		task.Order, err = freezeScanOrder(invocation.order, bindings)
		if err != nil {
			panic(err)
		}
	}
	for _, item := range invocation.batchdata {
		value, err := freezeScanValue(item, bindings)
		if err != nil {
			panic(err)
		}
		task.Batch = append(task.Batch, value)
	}
	task.Access, err = freezeScanAccess(invocation.access, bindings)
	if err != nil {
		panic(err)
	}
	task.Access.Mutation = task.Access.Mutation || scanMutates(invocation.callbackCols) || invocation.operator == shardUniqueAdmit || invocation.operator == shardUniqueTryAdmit
	if invocation.tx != nil {
		// Physical scans must retain a modified generation's row visibility.
		// UNIQUE key-domain operations address the current native participant
		// through Transaction below, without transmitting physical input IDs.
		if invocation.operator < shardUniqueProbe {
			if db := GetDatabase(resource.Database); db != nil {
				if r := activeReplication(db); r != nil {
					if shard := r.findShard(resource); shard != nil && invocation.tx.getShardTx(shard) != nil {
						panic("remote modified input requires its transaction participant")
					}
				}
			}
		}
		view, err := scm.ClusterObjectValue(invocation.tx.transactionState, executor.ctx, scm.ClusterRequest{Method: "view"})
		if err != nil {
			panic(err)
		}
		ref, err := executor.peer.scanService.exportObject(executor.peer, invocation.tx.transactionState, view, bindings)
		if err != nil {
			panic(err)
		}
		offers = append(offers, ref)
		task.Transaction = &ref
		// A capacity refusal can delegate even when the caller holds the
		// database writer. Keep its transaction for row visibility and lend
		// only the unchanged public input, never a write or snapshot.
		if task.Input == nil && !task.Access.Mutation && task.Operator.readsPublicDefinition() && invocation.tx.readySchemaLease(GetDatabase(resource.Database)) != nil {
			captured = invocation.tx.transactionState
		}
	}
	if resource != task.Shard.Resource {
		panic("remote scan resource mismatch")
	}
	if captured != nil {
		var release func()
		task.Definition, release = (&TxContext{transactionState: captured}).lendScanDefinition(task.Shard, executor.peer.objectPeer)
		if release != nil {
			defer release()
		}
	}
	submitted = true
	response := executor.dispatch(task, offers...)
	if response.Version != scanWireVersion || response.Shard != task.Shard {
		panic("mismatched remote scan response")
	}
	defer executor.peer.scanService.discardObjectOffers(executor.peer, response.ClusterObjectOffers())
	value, err := schemeValue(response.Value).reconstruct(scm.ProcedureDecode{ResolveHandle: executor.peer.scanService.handleResolver(executor.ctx, executor.peer, scm.NewAny(owner)), Resolve: func(ref scm.ClusterReference) (scm.Scmer, error) {
		return executor.peer.scanService.importObject(executor.ctx, executor.peer, ref)
	}})
	if err != nil {
		panic(err)
	}
	return scanResult{res: value, outCount: response.OutCount, inputCount: response.InputCount, candidateCount: response.CandidateCount}
}

// Old UUIDs remain usable while a query/transfer retains that exact shard.
// The weak directory is populated at native rebuild publication, never by rows.
func findScanShard(table *table, resource mosiResource) *storageShard {
	for _, shard := range table.activeTopology().shards {
		if shard != nil && shard.uuid.String() == resource.Shard {
			return shard
		}
	}
	var cell *replicaCell
	if r := replication.Load(); r != nil {
		cell = r.lookupCell(resource)
	}
	if cell == nil {
		if cluster := activeNodeCluster(); cluster != nil {
			cell = cluster.manager.lookupCell(resource)
		}
	}
	if cell != nil {
		if current := cell.current.Load(); current != nil && current.t == table && current.uuid.String() == resource.Shard {
			return current
		}
		if retired := cell.retiredShards.Load(); retired != nil {
			for _, entry := range *retired {
				if shard := entry.Value(); shard != nil && shard.t == table && shard.uuid.String() == resource.Shard {
					return shard
				}
			}
		}
	}
	return nil
}

// bindProcedureScanContext is storage policy, not a Scheme language rule. It
// rebinds only storage scan invocations to the current worker's cancellation/TX
// scope before compilation. A standalone SCM function named scan is untouched.
func bindProcedureScanContext(value, queryContext scm.Scmer) scm.Scmer {
	plain := value.WithoutSourceInfo()
	if !plain.IsSlice() {
		return value
	}
	items := plain.Slice()
	if len(items) == 0 {
		return value
	}
	if storageProcedureSymbol(items[0], "quote") {
		return value
	}
	if len(items) >= 2 && storageProcedureSymbol(items[0], "lambda_rebind") {
		callee := items[1].WithoutSourceInfo()
		if callee.IsSlice() && len(callee.Slice()) == 2 && storageProcedureSymbol(callee.Slice()[0], "cluster_value") {
			result := make([]scm.Scmer, len(items)+1)
			for i, item := range items {
				result[i] = bindProcedureScanContext(item, queryContext)
			}
			result[len(items)] = queryContext
			return scm.NewSlice(result)
		}
	}
	var result []scm.Scmer
	for i, item := range items {
		rebound := bindProcedureScanContext(item, queryContext)
		if rebound != item && result == nil {
			result = append([]scm.Scmer(nil), items...)
		}
		if result != nil {
			result[i] = rebound
		}
	}
	if len(items) > 1 {
		// Native declarations own execution-argument metadata. Rebinding does
		// not enumerate operators or inspect which functions a lambda may call.
		declaration := scm.DeclarationForValue(items[0])
		if declaration != nil && declaration.Type != nil && len(declaration.Type.Params) > 0 {
			label := declaration.Type.Params[0].Label
			if label == "tx" || label == "transaction" {
				arg := items[1].WithoutSourceInfo()
				rebound := arg.IsSlice() && len(arg.Slice()) > 0 && storageProcedureSymbol(arg.Slice()[0], "node_query_context")
				if _, native := arg.Any().(*TxContext); native {
					rebound = true
				}
				if arg.IsNil() || storageProcedureSymbol(arg, "nil") || rebound {
					if result == nil {
						result = append([]scm.Scmer(nil), items...)
					}
					result[1] = queryContext
				}
			}
		}
	}
	if result == nil {
		return value
	}
	return scm.NewSlice(result)
}

func storageProcedureSymbol(value scm.Scmer, name string) bool {
	value = value.WithoutSourceInfo()
	return value.IsSymbol() && value.String() == name
}
func prepareScanProcedure(binding scm.Scmer) func(scm.Scmer) (scm.Scmer, error) {
	return func(expression scm.Scmer) (scm.Scmer, error) {
		return bindProcedureScanContext(expression, binding), nil
	}
}

// Shared execution scope for native remote operators. The imported transaction
// owns effects; this invocation owns cancellation and releases its executor.
type remoteInvocation struct {
	tx        *TxContext
	decode    scm.ProcedureDecode
	anonymous bool
	close     func()
}

func (inv *remoteInvocation) commit(ctx context.Context) error {
	if !inv.anonymous {
		return ctx.Err()
	}
	inv.tx.endStatement()
	if err := ctx.Err(); err != nil {
		return err
	}
	return inv.tx.Commit()
}
func (s *scanRPCSession) beginInvocation(ctx context.Context, transaction *scm.ClusterReference, description string) (*remoteInvocation, error) {
	id, _ := ctx.Value(remoteScanContextKey{}).(string)
	if id == "" {
		return nil, fmt.Errorf("remote execution requires an invocation scope")
	}
	ss := &scm.SessionState{}
	seq := ss.BeginQuery("Cluster", description)
	ss.SetQueryContext(seq, ctx)
	var tx *TxContext
	if transaction != nil {
		value, err := s.service.importObject(ctx, s.peer, *transaction)
		if err != nil {
			return nil, err
		}
		origin, ok := value.Any().(*TxContext)
		if !ok || (origin.Mode != TxCursorStability && origin.Mode != TxACID) {
			return nil, fmt.Errorf("invalid transaction object")
		}
		// The peer endpoint is shared, never its mutable executor. Even if two
		// subscans import the same serialized capture, beginQuery/endQuery must
		// belong to distinct native participants with independent cancellation.
		tx = origin.newInvocation()
		if tx.remoteObject == nil {
			tx.retainRemoteInvocation()
		}
	} else {
		tx = NewTxContext(TxCursorStability)
		tx.autoCommit = true
	}
	ss.ID = tx.sourceSessionID
	tx.beginQuery(ss, seq, description)

	stop := context.AfterFunc(ctx, func() { ss.KillQuery(seq) })

	s.service.executions.Store(id, tx)

	binding := scm.NewAny(tx)
	decode := scm.ProcedureDecode{ResolveHandle: s.service.handleResolver(ctx, s.peer, scm.NewAny(tx)), Prepare: prepareScanProcedure(binding), Resolve: func(ref scm.ClusterReference) (scm.Scmer, error) {
		value, err := s.service.importObject(ctx, s.peer, ref)
		if err != nil {
			return scm.NewNil(), err
		}
		return scm.BindClusterInvocation(value, scm.NewAny(tx))
	}}

	return &remoteInvocation{tx: tx, decode: decode, anonymous: transaction == nil, close: func() {
		stop()
		s.service.executions.Delete(id)
		defer tx.endQuery(seq)
		if transaction == nil && tx.State == TxActive {
			tx.Rollback()
		}
	}}, nil
}

// Scan handlers encode their fixed parameters directly. Only expressions and
// database values use Scheme; none of these headers is a named metadata map.
func (w *mosiWriter) blob(b []byte)   { w.data = appendNodeBlob(w.data, b) }
func (w *mosiWriter) integer(n int64) { w.data = binary.AppendVarint(w.data, n) }
func (r *nodeReader) integer() int64 {
	n, k := binary.Varint(r.data)
	if k <= 0 {
		panic("truncated signed integer")
	}
	r.data = r.data[k:]
	return n
}
func (w *mosiWriter) texts(values []string) {
	w.number(uint64(len(values)))
	for _, v := range values {
		w.text(v)
	}
}
func (r *nodeReader) texts() []string {
	n := r.uint()
	if n > uint64(len(r.data)) {
		panic("truncated strings")
	}
	if n == 0 {
		return nil
	}
	values := make([]string, int(n))
	for i := range values {
		values[i] = string(r.blob())
	}
	return values
}
func (w *mosiWriter) blobs(values [][]byte) {
	w.number(uint64(len(values)))
	for _, v := range values {
		w.blob(v)
	}
}
func (r *nodeReader) blobs() [][]byte {
	n := r.uint()
	if n > uint64(len(r.data)) {
		panic("truncated blobs")
	}
	if n == 0 {
		return nil
	}
	values := make([][]byte, int(n))
	for i := range values {
		values[i] = r.blob()
	}
	return values
}
func (w *mosiWriter) values(values []schemeValue) {
	w.number(uint64(len(values)))
	for _, v := range values {
		w.blob(v)
	}
}
func (r *nodeReader) values() []schemeValue {
	n := r.uint()
	if n > uint64(len(r.data)) {
		panic("truncated values")
	}
	if n == 0 {
		return nil
	}
	values := make([]schemeValue, int(n))
	for i := range values {
		values[i] = r.blob()
	}
	return values
}
func (w *mosiWriter) reference(ref *scm.ClusterReference) {
	if ref == nil {
		w.number(0)
	} else {
		w.data = appendReferences(w.data, []scm.ClusterReference{*ref})
	}
}
func (r *nodeReader) reference() *scm.ClusterReference {
	refs := r.references()
	if len(refs) > 1 {
		panic("invalid reference")
	}
	if len(refs) == 0 {
		return nil
	}
	return &refs[0]
}
func (w *mosiWriter) shard(s remoteScanShard) { w.number(s.Schema); w.resource(s.Resource) }
func (r *nodeReader) shard() remoteScanShard {
	return remoteScanShard{Schema: r.uint(), Resource: r.resource()}
}
func (w *mosiWriter) access(a remoteScanAccess) {
	flags := byte(0)
	if a.Mutation {
		flags |= 1
	}
	if a.Covered {
		flags |= 2
	}
	if a.MutationExtent != nil {
		flags |= 4
	}
	if len(a.CursorExtent) != 0 {
		flags |= 8
	}
	w.data = append(w.data, flags)
	if len(a.CursorExtent) != 0 {
		w.blob(a.CursorExtent)
	}
	if a.MutationExtent != nil {
		w.blob(a.MutationExtent.Shard[:])
		w.number(uint64(a.MutationExtent.Main))
		w.number(uint64(a.MutationExtent.Delta))
	}
	w.blobs(a.Orders)
	w.values(a.Values)
	w.number(uint64(len(a.Boundaries)))
	for _, b := range a.Boundaries {
		source, err := freezeScanValue(b)
		if err != nil {
			panic(err)
		}
		w.blob(source)
	}
}
func (r *nodeReader) access() remoteScanAccess {
	flags := r.octet()
	if flags&^15 != 0 {
		panic("invalid scan access flags")
	}
	a := remoteScanAccess{Mutation: flags&1 != 0, Covered: flags&2 != 0}
	if flags&8 != 0 {
		a.CursorExtent = r.blob()
		if len(a.CursorExtent) == 0 {
			panic("empty cursor mutation owner")
		}
	}
	if flags&4 != 0 {
		key := r.blob()
		main, delta := r.uint(), r.uint()
		extent := new(partitionMutationExtent)
		if len(key) != len(extent.Shard) || main > uint64(^uint32(0)) || delta > uint64(^uint32(0))-main {
			panic("invalid mutation extent")
		}
		copy(extent.Shard[:], key)
		extent.Main, extent.Delta = uint32(main), uint32(delta)
		a.MutationExtent = extent
	}
	a.Orders, a.Values = r.blobs(), r.values()
	n := r.uint()
	if n > uint64(len(r.data)) {
		panic("truncated scan boundaries")
	}
	if n > 0 {
		a.Boundaries = make([]scm.Scmer, int(n))
	}
	for i := range a.Boundaries {
		v, err := schemeValue(r.blob()).reconstruct()
		if err != nil {
			panic(err)
		}
		a.Boundaries[i] = v
	}
	return a
}
func (w *mosiWriter) order(o *remoteScanOrder) {
	w.integer(int64(o.BatchSize))
	w.values(o.Columns)
	w.blobs(o.Directions)
	w.texts(o.AcceptColumns)
	w.blob(o.Accept)
	w.texts(o.Projected)
	w.integer(int64(o.PartitionColumns))
	w.integer(int64(o.Offset))
	w.integer(int64(o.Limit))
}
func (r *nodeReader) order() *remoteScanOrder {
	return &remoteScanOrder{BatchSize: int(r.integer()), Columns: r.values(), Directions: r.blobs(), AcceptColumns: r.texts(), Accept: r.blob(), Projected: r.texts(), PartitionColumns: int(r.integer()), Offset: int(r.integer()), Limit: int(r.integer())}
}
func encodeScanTask(p remoteScanTask) []byte {
	w := mosiWriter{data: make([]byte, 0, 128)}
	flags := byte(0)
	if p.Order != nil {
		flags |= 1
	}
	if p.Input != nil {
		flags |= 2
	}
	if p.Transaction != nil {
		flags |= 4
	}
	if p.AcquireFrom != "" {
		flags |= 8
	}
	if len(p.Batch) != 0 {
		flags |= 16
	}
	if p.Stride != 0 {
		flags |= 32
	}
	if p.Definition != nil {
		flags |= 64
	}
	w.data = append(w.data, flags, byte(p.Operator))
	w.number(uint64(p.Version))
	w.shard(p.Shard)
	if flags&64 != 0 {
		w.text(p.Definition.transaction)
		w.text(p.Definition.incarnation)
		w.text(p.Definition.table)
	}
	if flags&1 != 0 {
		w.order(p.Order)
	}
	if flags&2 != 0 {
		w.reference(p.Input)
	}
	if flags&4 != 0 {
		w.reference(p.Transaction)
	}
	if flags&8 != 0 {
		w.text(p.AcquireFrom)
	}
	if flags&16 != 0 {
		w.values(p.Batch)
	}
	if flags&32 != 0 {
		w.integer(int64(p.Stride))
	}
	w.access(p.Access)
	w.texts(p.FilterColumns)
	w.blob(p.Filter)
	w.texts(p.MapColumns)
	w.blob(p.MapReducer)
	w.data = append(w.data, p.Neutral...)
	return w.data
}
func (r *nodeReader) scanTask() remoteScanTask {
	flags := r.octet()
	if flags&^127 != 0 {
		panic("invalid scan task flags")
	}
	p := remoteScanTask{Operator: shardScanOperator(r.octet()), Version: int(r.uint()), Shard: r.shard()}
	if flags&64 != 0 {
		p.Definition = &scanDefinition{string(r.blob()), string(r.blob()), string(r.blob())}
	}
	if flags&1 != 0 {
		p.Order = r.order()
	}
	if flags&2 != 0 {
		p.Input = r.reference()
	}
	if flags&4 != 0 {
		p.Transaction = r.reference()
	}
	if flags&8 != 0 {
		p.AcquireFrom = string(r.blob())
	}
	if flags&16 != 0 {
		p.Batch = r.values()
	}
	if flags&32 != 0 {
		p.Stride = int(r.integer())
	}
	p.Access = r.access()
	p.FilterColumns = r.texts()
	p.Filter = r.blob()
	p.MapColumns = r.texts()
	p.MapReducer = r.blob()
	p.Neutral = r.data
	r.data = nil
	return p
}
func encodeScanResult(p remoteScanResult) []byte {
	w := mosiWriter{data: make([]byte, 0, 128)}
	flags := byte(0)
	if p.Rejected {
		flags |= 1
	}
	if p.Redirect != nil {
		flags |= 2
	}
	w.data = append(w.data, flags)
	if flags&2 != 0 {
		w.text(p.Redirect.Owner)
		w.number(p.Redirect.Epoch)
		w.text(p.Redirect.Generation)
	}
	w.number(uint64(p.Version))
	w.shard(p.Shard)
	w.integer(p.OutCount)
	w.integer(p.InputCount)
	w.integer(p.CandidateCount)
	w.data = append(w.data, p.Value...)
	return w.data
}
func (r *nodeReader) scanResult() remoteScanResult {
	flags := r.octet()
	if flags&^3 != 0 {
		panic("invalid scan result flags")
	}
	p := remoteScanResult{Rejected: flags&1 != 0}
	if flags&2 != 0 {
		p.Redirect = &clusterScanRedirect{Owner: string(r.blob()), Epoch: r.uint(), Generation: string(r.blob())}
	}
	p.Version = int(r.uint())
	p.Shard = r.shard()
	p.OutCount = r.integer()
	p.InputCount = r.integer()
	p.CandidateCount = r.integer()
	p.Value = r.data
	if err := scm.RetainClusterValues(p.Value); err != nil {
		panic(err)
	}
	r.data = nil
	return p
}

func (w *mosiWriter) insert(p remoteInsertTask) {
	w.number(uint64(p.Version))
	w.text(p.Database)
	w.text(p.Table)
	w.number(p.Schema)
	flags := byte(0)
	if p.MergeNull {
		flags |= 1
	}
	if p.Transaction != nil {
		flags |= 2
	}
	w.data = append(w.data, flags)
	if flags&2 != 0 {
		w.reference(p.Transaction)
	}
	w.texts(p.Columns)
	w.texts(p.CollisionColumns)
	w.blob(p.Collision)
	w.data = append(w.data, p.Rows...)
}
func (r *nodeReader) insert() remoteInsertTask {
	p := remoteInsertTask{Version: int(r.uint()), Database: string(r.blob()), Table: string(r.blob()), Schema: r.uint()}
	flags := r.octet()
	if flags&^3 != 0 {
		panic("invalid insert flags")
	}
	p.MergeNull = flags&1 != 0
	if flags&2 != 0 {
		p.Transaction = r.reference()
	}
	p.Columns = r.texts()
	p.CollisionColumns = r.texts()
	p.Collision = r.blob()
	p.Rows = r.data
	r.data = nil
	return p
}
func (w *mosiWriter) description(parts remoteScanDescription) {
	w.number(uint64(len(parts)))
	for _, p := range parts {
		w.shard(p.remoteScanShard)
		w.reference(p.Object)
	}
}
func (r *nodeReader) description() remoteScanDescription {
	n := r.uint()
	if n > uint64(len(r.data))/4 {
		panic("truncated shard descriptions")
	}
	parts := make(remoteScanDescription, int(n))
	for i := range parts {
		parts[i] = remoteScanDescriptor{remoteScanShard: r.shard(), Object: r.reference()}
	}
	return parts
}

func (task remoteScanTask) serializationBindings() *scm.SerializationContext { return task.bindings }
func (result remoteScanResult) serializationBindings() *scm.SerializationContext {
	return result.bindings
}

func (value encodedReply) serializationBindings() *scm.SerializationContext { return value.bindings }
