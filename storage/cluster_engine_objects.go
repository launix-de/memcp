/*
Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "fmt"
import "sort"
import "sync"
import "time"
import "weak"
import "context"
import "runtime"
import "strconv"
import "strings"
import "sync/atomic"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"

// Native objects keep their own authority/visibility rules. A registry reference
// retains an object; it is never an independent grant of current shard M.
func (tx *TxContext) ClusterObjectType() string { return tx.transactionState.ClusterObjectType() }
func (tx *TxContext) ClusterObjectID() string   { return tx.transactionState.ClusterObjectID() }
func (tx *TxContext) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	return tx.transactionState.executeClusterRequest(ctx, r)
}
func (*transactionState) ClusterObjectType() string { return "transaction" }

// An imported transaction root is a routing endpoint at its original
// coordinator, including when a MOSI snapshot exports it directly.
func (tx *transactionState) ClusterForwardedHandle() *scm.ClusterHandle { return tx.coordinator }

func (tx *transactionState) ClusterObjectID() string {
	if tx.clusterID != "" {
		return tx.clusterID
	}
	if number := tx.clusterNumber.Load(); number != 0 {
		return strconv.FormatUint(number, 10)
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(walBootID+fmt.Sprint(tx.ID))).String()
}
func (tx *transactionState) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	if err := ctx.Err(); err != nil {
		return scm.NewNil(), err
	}
	if r.Method == "checkpoint_decision" {
		if tx.coordinator != nil {
			return tx.coordinator.Call(ctx, r)
		}
		if len(r.Arguments) != 3 || !r.Arguments[0].IsString() || !r.Arguments[1].IsString() || !r.Arguments[2].IsBool() {
			return scm.NewNil(), fmt.Errorf("invalid checkpoint decision request")
		}
		return scm.NewBool(true), tx.checkpointDecision(r.Arguments[0].String(), r.Arguments[1].String(), r.Arguments[2].Bool())
	}
	if r.Method == "catalog_position" || r.Method == "catalog_retire" {
		if tx.coordinator != nil {
			return tx.coordinator.Call(ctx, r)
		}
		if tx.State != TxActive || tx.decisionStarted {
			return scm.NewNil(), fmt.Errorf("native catalog transaction is finishing")
		}
		scope := tx.resourceScope()
		if r.Method == "catalog_position" {
			scope.mu.Lock()
			defer scope.mu.Unlock()
			if scope.constructing != 0 {
				return scm.NewNil(), fmt.Errorf("native catalog construction is still active")
			}
			count := 0
			if intents := tx.catalogIntents.Load(); intents != nil {
				count = len(*intents)
			}
			return scm.NewSlice([]scm.Scmer{scm.NewInt(int64(count)), scm.NewInt(int64((&TxContext{transactionState: tx}).catalogDeclarationPosition()))}), nil
		}
		if len(r.Arguments) != 2 || r.Arguments[0].Int() < 0 || r.Arguments[1].Int() < 0 {
			return scm.NewNil(), fmt.Errorf("invalid native catalog savepoint")
		}
		tx.beginResourceDecision()
		defer tx.finishResourceDecision()
		(&TxContext{transactionState: tx, invocationContext: ctx}).retireCatalogSavepoint(int(r.Arguments[0].Int()), int(r.Arguments[1].Int()))
		return scm.NewBool(true), nil
	}
	if r.Method == "private_table" || r.Method == "private_column" || r.Method == "private_reduce" || r.Method == "private_default" {
		return tx.privateDefinitionRequest(ctx, r)
	}
	if r.Method == "catalog_column" {
		if tx.coordinator != nil {
			return tx.coordinator.Call(ctx, r)
		}
		return tx.applyCatalogColumn(ctx, r.Arguments)
	}
	if r.Method == "catalog_key" {
		if tx.coordinator != nil {
			return tx.coordinator.Call(ctx, r)
		}
		return tx.applyCatalogKey(ctx, r.Arguments)
	}
	if r.Method == "catalog_create" {
		if tx.coordinator != nil {
			return tx.coordinator.Call(ctx, r)
		}
		if len(r.Arguments) != 5 {
			return scm.NewNil(), fmt.Errorf("native catalog creation requires five declaration arguments")
		}
		invocation := &TxContext{transactionState: tx, invocationContext: ctx}
		arguments := append(append([]scm.Scmer(nil), r.Arguments...), scm.NewAny(invocation))
		created := nativeCreateTable(arguments...)
		view, err := tx.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
		if err != nil {
			return scm.NewNil(), err
		}
		return scm.NewSlice([]scm.Scmer{created, view.(scm.Scmer)}), nil
	}
	if r.Method == "enlist" {
		if tx.coordinator != nil {
			if len(r.Arguments) == 2 {
				if st, ok := r.Arguments[0].Any().(*storageShardTransaction); ok {
					tx.mu.Lock()
					if service := nodeScans.Load(); service != nil && st.ownerURI() == service.authNodeID() {
						if native := (&TxContext{transactionState: tx}).ownedShardLocked(st.shardUUID); native != nil {
							st = native
						}
					}
					proxy := (&TxContext{transactionState: tx}).bindShardEndpointLocked(st)
					if proxy != st {
						proxy.forwarded.Store(st)
					}
					tx.mu.Unlock()
					r.Arguments[0] = scm.NewAny(proxy)
				}
			}
			return tx.coordinator.Call(ctx, r)
		}
		if len(r.Arguments) != 2 {
			return scm.NewNil(), fmt.Errorf("transaction enlist expects one native shard participant")
		}
		participant, ok := r.Arguments[0].Any().(*storageShardTransaction)
		if !ok || participant.clusterTxID != tx.ClusterObjectID() {
			return scm.NewNil(), fmt.Errorf("participant belongs to another transaction")
		}
		if tx.Mode == TxCursorStability {
			tx.decisionMu.Lock()
			defer tx.decisionMu.Unlock()
		}
		tx.mu.Lock()
		defer tx.mu.Unlock()
		if tx.State != TxActive {
			return scm.NewNil(), fmt.Errorf("transaction is no longer active")
		}
		if tx.participants == nil {
			tx.participants = make(map[uuid.UUID]*storageShardTransaction)
		}
		participant.decisionToken = r.Arguments[1].String()
		local := false
		if cluster := activeNodeCluster(); cluster != nil && participant.ownerURI() == cluster.self.ID {
			if directory := tx.shards.Load(); directory != nil {
				directory.Range(func(key, value any) bool {
					if key.(*storageShard).uuid == participant.shardUUID {
						local = true
						return false
					}
					return true
				})
			}
		}
		if local {
			delete(tx.participants, participant.shardUUID)
		} else {
			tx.participants[participant.shardUUID] = participant
		}
		tx.participantEpoch++
		return scm.NewBool(true), nil
	}
	if r.Method != "view" {
		return scm.NewNil(), fmt.Errorf("unsupported native transaction request %q", r.Method)
	}
	(&TxContext{transactionState: tx}).ensureClusterIdentity()
	if registerTransactionState(tx) != tx {
		return scm.NewNil(), fmt.Errorf("conflicting native transaction identity")
	}
	identity := tx.catalogIdentity.Load()
	if identity == nil {
		identity = new(catalogIdentity)
	}
	return scm.NewSlice([]scm.Scmer{scm.NewInt(int64(tx.Mode)), scm.NewBool(tx.autoCommit),
		scm.NewInt(int64(tx.ID)), scm.NewString(tx.durableID()), scm.NewInt(int64(tx.SnapshotEpoch)),
		scm.NewInt(int64(tx.sourceSessionID)), scm.NewString(tx.ClusterObjectID()),
		scm.NewString(identity.Database), scm.NewString(identity.Decision), scm.NewString(identity.Installation), scm.NewString(identity.Namespace), scm.NewString(identity.Incarnation)}), nil
}
func (*storageShard) ClusterObjectType() string { return "shard" }
func (s *storageShard) ClusterObjectID() string { return s.uuid.String() }
func (s *storageShard) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	if err := ctx.Err(); err != nil {
		return scm.NewNil(), err
	}
	if r.Method == "view" {
		return scm.NewSlice([]scm.Scmer{scm.NewString(s.t.schema.Name), scm.NewString(s.t.Name), scm.NewString(s.uuid.String()), scm.NewInt(int64(s.t.filterSchemaFingerprint()))}), nil
	}
	if r.Method == "scan" {
		switch input := r.Payload.(type) {
		case remoteScanTask:
			session, _ := ctx.Value(clusterObjectSessionKey{}).(*scanRPCSession)
			if session == nil {
				return nil, fmt.Errorf("missing cluster scan invocation")
			}
			return s.t.schema.executeScanTask(ctx, session, input, s)
		case shardScanInvocation:
			var finishInput nativeTableReadRelease
			input.tx, input.access.columnInput, finishInput = s.t.readDataContext(input.tx, input.access)
			defer finishInput.release()
			// Advisory accounting follows the native generation, not a second
			// wire snapshot. Each kernel owns its actual fixed input boundary.
			inputCount := int64(s.plannerMainRows.Load()) + int64(s.plannerDeltaRows.Load())
			// This is the sole native reduction entry. Preparation already owns
			// the generation and TX scope; no second GetRead or decoder lives here.
			if input.tx == nil {
				return nil, fmt.Errorf("missing prepared scan transaction")
			}
			if input.operator == shardOrdered {
				run := s.prepareOrderedRun(input)
				return scanResult{res: scm.NewAny(run), outCount: int64(len(run.rows)), inputCount: int64(run.universe), candidateCount: run.candidates}, nil
			}
			if input.operator == shardExists {
				found := s.scanExists(input.access, input.conditionCols, input.condition, input.tx, SessionStateFromTx(input.tx), nil)
				var count int64
				if found {
					count = 1
				}
				return scanResult{res: scm.NewBool(found), outCount: count, inputCount: inputCount}, nil
			}
			if input.operator == shardUniqueProbe {
				_, found := s.GetRecordidForUnique(input.access, input.tx, true, nil)
				return scanResult{res: scm.NewBool(found), inputCount: inputCount}, nil
			}
			if input.operator == shardUniqueReserve {
				committed, err := s.serveUniqueScan(ctx, input)
				if busy, ok := err.(uniqueReservationBusy); ok {
					return scanResult{res: scm.NewSlice([]scm.Scmer{scm.NewString("busy"), scm.NewString(busy.shard.Resource.Shard), scm.NewBool(busy.capacity), scm.NewBool(busy.retry)})}, nil
				}
				if err != nil {
					return nil, err
				}
				if !committed {
					return nil, fmt.Errorf("UNIQUE reservation aborted")
				}
				return scanResult{res: scm.NewBool(true), inputCount: inputCount}, nil
			}
			if input.operator == shardMutationExtent {
				extent := s.captureMutationExtent(input.tx)
				return scanResult{res: scm.NewSlice([]scm.Scmer{scm.NewString(extent.Shard.String()), scm.NewInt(int64(extent.Main)), scm.NewInt(int64(extent.Delta))})}, nil
			}
			if input.operator == shardUniqueAdmit || input.operator == shardUniqueTryAdmit {
				return scanResult{res: scm.NewBool(true)}, nil
			}
			if input.operator >= shardLookupOne {
				var value scm.Scmer
				var count int
				var stopped atomic.Bool
				column, hasValue := "", len(input.callbackCols) > 0
				if hasValue {
					column = input.callbackCols[0]
				}
				switch input.operator {
				case shardLookupOne:
					value, count = s.scanLookupOne(input.access, column, hasValue, input.tx)
				case shardLookupMany:
					value, count = s.scanLookupMany(input.access, column, hasValue, input.tx, &stopped)
				case shardLookupMapOne:
					var values []scm.Scmer
					values, count = s.scanLookupMapOne(input.access, input.callbackCols, input.tx)
					value = scm.NewSlice(values)
				case shardLookupMapMany:
					var values []scm.Scmer
					values, count = s.scanLookupMapMany(input.access, input.callbackCols, input.tx, &stopped)
					value = scm.NewSlice(values)
				}
				return scanResult{res: value, outCount: int64(count), inputCount: inputCount}, nil
			}
			value, count, candidates := s.scan(input.access, input.conditionCols, input.condition, input.callbackCols, input.mapReduce, input.neutral, input.stride, input.batchdata, input.tx, SessionStateFromTx(input.tx), input.writeAcquired)
			return scanResult{res: value, outCount: count, inputCount: inputCount, candidateCount: candidates}, nil
		}
		return nil, fmt.Errorf("missing typed scan invocation")
	}
	return scm.NewNil(), fmt.Errorf("unsupported shard request %q", r.Method)
}

type clusterObjectSessionKey struct{}

// The imported generation is a regular native scan source. Its one-shard
// topology contains only a routing stub; GetRead delegates before payload use.
// The peer handle retained by the executor owns the historical generation.
type remoteShardObject struct {
	handle scm.ClusterHandle
	source *table
}

func (object *remoteShardObject) prepareSource(ctx context.Context, peer *mosiPeer) error {
	view := object.handle.View.Slice()
	if len(view) != 4 {
		return fmt.Errorf("invalid shard source view")
	}
	id, err := uuid.Parse(view[2].String())
	if err != nil {
		return err
	}
	resource := mosiResource{Database: view[0].String(), Table: view[1].String(), Shard: id.String()}
	tbl := &table{Name: resource.Table, schema: &database{Name: resource.Database}}
	shard := &storageShard{t: tbl, uuid: id}
	ref := object.handle.Reference
	executor := &peerScanExecutor{input: &ref, inputLease: scm.NewAny(object), peer: peer, ctx: context.Background(), prepared: remoteScanShard{Schema: uint64(view[3].Int()), Resource: resource}}
	shard.scanTarget.Store(&shardScanTarget{resource: resource, executor: executor})
	tbl.Shards = []*storageShard{shard}
	tbl.publishColumnNamesSnapshot()
	tbl.publishTopologyLocked()
	object.source = tbl
	return nil
}

func (*remoteShardObject) ClusterObjectType() string { return "shard" }
func (s *remoteShardObject) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	if r.Method == "view" {
		return s.handle.View, nil
	}
	return s.handle.Call(ctx, r)
}

// The overlay is a native TX participant, not a serialized TxContext. Its
// read view is tied to the exact physical UUID and reconstructed privately.
// This exports visibility, not private column payload or commit authority.
func (*storageShardTransaction) ClusterObjectType() string { return "tx-shard" }
func (st *storageShardTransaction) ClusterObjectID() string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(st.clusterTxID+"/"+st.shardUUID.String())).String()
}
func (st *storageShardTransaction) executeClusterRequest(ctx context.Context, r scm.ClusterRequest) (any, error) {
	if next := st.forwarded.Load(); next != nil {
		return next.executeClusterRequest(ctx, r)
	}
	if err := ctx.Err(); err != nil {
		return scm.NewNil(), err
	}
	if r.Method == "view" && st.transaction != nil {
		tx := &TxContext{transactionState: st.transaction}
		tx.ensureClusterIdentity()
		tx.mu.Lock()
		tx.bindShardEndpointLocked(st)
		tx.mu.Unlock()
	}
	if r.Method != "view" {
		if st.remoteObject != nil {
			return st.remoteObject.Call(ctx, r)
		}
		if err := st.waitAuthority(ctx); err != nil {
			return nil, err
		}

		if len(r.Arguments) < 1 || st.decisionToken == "" || r.Arguments[0].String() != st.decisionToken {
			return scm.NewNil(), fmt.Errorf("transaction decision requires the enlisted participant capability")
		}
		if st.transaction.coordinator == nil && ctx.Value(clusterObjectSessionKey{}) != nil {
			// A stale participant reference can reach a generation now owned by
			// its coordinator. Its frontend already owns the decision; admitting a
			// second decision here would recursively wait for that same operation.
			// waitAuthority above joins the handover/enlistment before acknowledging.
			switch r.Method {
			case "prepare", "commit", "rollback", "rollback-savepoint":
				return scm.NewBool(true), nil
			case "savepoint":
				st.transaction.mu.Lock()
				depth := st.transaction.Depth
				st.transaction.mu.Unlock()
				return (Savepoint{Depth: depth}).clusterView(), nil
			}
		}
		tx := &TxContext{transactionState: st.transaction}
		tx.finalizationMu.Lock()
		defer tx.finalizationMu.Unlock()
		finalization := &nativeFinalization{state: tx.transactionState}
		if r.Method == "prepare" || r.Method == "commit" || r.Method == "rollback" {
			// A broken connection cancels the task, but its bounded shard loop
			// may still be finishing. Stop admission and join that native work
			// before publishing or undoing any of its transaction overlays.
			tx.mu.Lock()
			tx.remoteAdmissionClosed = true
			idle := tx.remoteIdle
			active := tx.remoteActive != 0
			tx.mu.Unlock()
			if active {
				select {
				case <-idle:
				case <-ctx.Done():
					return scm.NewNil(), ctx.Err()
				}
			}
		}
		release, err := tx.lockDecision(ctx, r.Method != "savepoint", tx.beforeDecision(r.Method))
		if err != nil {
			return scm.NewNil(), err
		}
		var dropped []*table
		defer func() {
			if cleanup := tx.finishResourceCommit(dropped); cleanup != nil {
				panic(cleanup)
			}
		}()
		defer release()
		switch r.Method {
		case "prepare":
			if tx.State != TxActive || tx.Mode != TxACID {
				return scm.NewNil(), fmt.Errorf("participant cannot prepare this transaction")
			}
			if err := tx.prepareACID(ctx); err != nil {
				return scm.NewNil(), err
			}
			return scm.NewBool(true), nil
		case "savepoint":
			sp := tx.createSavepointLocked()
			return sp.clusterView(), nil
		case "rollback-savepoint":
			if len(r.Arguments) != 2 {
				return scm.NewNil(), fmt.Errorf("participant rollback requires a native savepoint")
			}
			view := r.Arguments[1].Slice()
			if len(view) != 5 {
				return scm.NewNil(), fmt.Errorf("invalid native savepoint")
			}
			sp := Savepoint{Depth: uint32(view[0].Int()), catalogCount: int(view[2].Int()), catalogDeclarationCount: int(view[3].Int()), relationSchemaCount: int(view[4].Int()), owner: tx.transactionState}
			tx.mu.Lock()
			for _, row := range view[1].Slice() {
				parts := row.Slice()
				if len(parts) != 6 {
					tx.mu.Unlock()
					return scm.NewNil(), fmt.Errorf("invalid native shard savepoint")
				}
				for shard := range tx.shardTransactions() {
					if shard.uuid.String() == parts[0].String() {
						lens := shardSavepoint{int(parts[1].Int()), int(parts[2].Int()), int(parts[3].Int()), int(parts[4].Int()), int(parts[5].Int())}
						sp.shardLens = append(sp.shardLens, savedShardJournal{shard, lens})
						break
					}
				}
			}
			tx.mu.Unlock()
			tx.rollbackToSavepointLocked(sp)
			return scm.NewBool(true), nil
		case "commit":
			if tx.State == TxCommitted {
				return scm.NewBool(true), nil
			}
			if tx.State != TxActive {
				return scm.NewNil(), fmt.Errorf("participant transaction is not active")
			}
			if tx.prepared != nil {
				engine := tx.catalogDecisionBackend()
				if engine == nil || !readDistributedDecision(engine, tx.commitAuthorityID()) {
					return scm.NewNil(), fmt.Errorf("participant has no shared commit decision")
				}
				tx.decisionStarted, tx.commitDecided = true, true
			}
			if err := tx.commitLocked(finalization, &dropped); err != nil {
				return scm.NewNil(), err
			}
			return scm.NewBool(true), nil
		case "rollback":
			if tx.State == TxActive {
				tx.rollbackLocked()
			}
			return scm.NewBool(true), nil
		}
		return scm.NewNil(), fmt.Errorf("unsupported native shard participant request %q", r.Method)
	}
	// Native routing references carry identity only. Private masks and complete
	// journals move with the physical shard through its MOSI snapshot.
	return scm.NewSlice([]scm.Scmer{scm.NewString(st.shardUUID.String()), scm.NewString(st.clusterTxID), scm.NewString(st.ownerURI())}), nil
}

// One endpoint per owner drives the peer's existing native transaction. Multiple
// shard participants on that peer retain their individual physical generations.
func (tx *TxContext) remoteParticipantSnapshot() (map[string]*storageShardTransaction, uint64) {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if len(tx.participants) == 0 {
		return nil, tx.participantEpoch
	}
	owners := make(map[string]*storageShardTransaction, len(tx.participants))
	for _, participant := range tx.participants {
		owners[participant.ownerURI()] = participant
	}
	return owners, tx.participantEpoch
}
func (tx *TxContext) remoteParticipantOwners() map[string]*storageShardTransaction {
	owners, _ := tx.remoteParticipantSnapshot()
	return owners
}

func (tx *TxContext) captureRemoteSavepoints() map[string]scm.Scmer {
	owners := tx.remoteParticipantOwners()
	if len(owners) == 0 {
		return nil
	}
	ctx := scanQueryContext(tx, context.Background())
	views := make(map[string]scm.Scmer, len(owners))
	for owner, participant := range owners {
		raw, err := participant.executeClusterRequest(ctx, scm.ClusterRequest{Method: "savepoint", Arguments: []scm.Scmer{scm.NewString(participant.decisionToken)}})
		if err != nil {
			panic(err)
		}
		views[owner] = raw.(scm.Scmer)
	}
	return views
}

func (tx *TxContext) rollbackRemoteSavepoints(sp Savepoint) {
	owners := tx.remoteParticipantOwners()
	if len(owners) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var failure error
	view := sp.clusterView()
	for _, participant := range owners {
		_, err := participant.executeClusterRequest(ctx, scm.ClusterRequest{Method: "rollback-savepoint", Arguments: []scm.Scmer{scm.NewString(participant.decisionToken), view}})
		if err != nil && failure == nil {
			failure = err
		}
	}
	if failure != nil {
		panic(failure)
	}
}

// Native transaction decisions address registered shard owners. Each owner
// runs its existing transaction implementation, including all local overlays,
// WAL barriers, rebuild forwarding and cleanup. No mutation is replayed here.
func (tx *TxContext) finishRemoteParticipants(method string) error {
	owners, epoch := tx.remoteParticipantSnapshot()
	participants := make([]*storageShardTransaction, 0, len(owners))
	for _, participant := range owners {
		participants = append(participants, participant)
	}
	if len(participants) == 0 {
		return nil
	}
	if method == "commit" && tx.Mode == TxACID && !tx.commitDecided {
		return fmt.Errorf("ACID participant has no shared commit decision")
	}
	sort.Slice(participants, func(i, j int) bool {
		return participants[i].ownerURI() < participants[j].ownerURI()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	var failure error
	completed := false
	for _, participant := range participants {
		_, err := participant.executeClusterRequest(ctx, scm.ClusterRequest{Method: method, Arguments: []scm.Scmer{scm.NewString(participant.decisionToken)}})
		if err != nil && failure == nil {
			failure = err
		}
		if err == nil {
			completed = true
		}
	}
	if failure != nil {
		if method == "commit" && completed {
			return markCommitOutcomeUnknown(failure)
		}
		return failure
	}
	tx.mu.Lock()
	if tx.participantEpoch == epoch {
		tx.participants = nil
	}
	tx.mu.Unlock()
	return nil
}

// Enlist before the first mutation callback. The coordinator's imported native
// participant retains this overlay and generation across statement boundaries;
// the weak transaction directory alone never owns an uncommitted write.
func (st *storageShardTransaction) registerParticipant(ctx context.Context) error {
	if st.transaction.coordinator == nil {
		return nil
	}
	st.enlist.Do(func() {
		// Live handover enlists the decoded overlay before publishing M.
		// Keep that capability: existing endpoints already carry it.
		if st.decisionToken == "" {
			st.decisionToken = uuid.NewString()
		}
		_, st.enlistError = st.transaction.coordinator.Call(ctx, scm.ClusterRequest{
			Method: "enlist", Arguments: []scm.Scmer{scm.NewAny(st), scm.NewString(st.decisionToken)},
		})
	})
	if st.enlistError != nil {
		// Enlistment precedes this participant's first callback. A failed setup
		// must release its empty native generation even if no owner received the
		// handle. Ambiguous delivery can retain the object, never a write effect.
		state := st.transaction
		state.mu.Lock()
		state.discardUnenlistedShardLocked(st.clusterShard, st)
		state.mu.Unlock()
	}
	return st.enlistError
}

// The native transaction owns its weak per-peer identity directory. Runtime
// imports may have distinct reference tokens or views without cloning overlays.
// A writing participant must additionally be retained by its registered owner.
var importedTransactions sync.Map // stable native transaction ID -> weak per-peer state

type importedTransactionCleanup struct {
	key   string
	state weak.Pointer[transactionState]
}

func importTransactionState(handle scm.ClusterHandle) scm.Scmer {
	view := handle.View.Slice()
	if len(view) != 12 {
		panic("invalid native transaction view")
	}
	state := &transactionState{ID: atomic.AddUint64(&txIDCounter, 1), Mode: TxMode(view[0].Int()), State: TxActive,
		autoCommit: view[1].Bool(), SnapshotEpoch: uint64(view[4].Int()), sourceSessionID: uint64(view[5].Int()),
		clusterID: view[6].String(), coordinator: &handle}
	if !view[7].IsNil() && view[7].String() != "" {
		identity := &catalogIdentity{Database: view[7].String(), Decision: view[8].String(), Installation: view[9].String(), Namespace: view[10].String(), Incarnation: view[11].String()}
		if state.Mode != TxACID || !validDatabaseName(identity.Database) {
			panic("invalid native catalog transaction view")
		}
		for _, id := range []string{identity.Decision, identity.Installation, identity.Incarnation} {
			if _, err := uuid.Parse(id); err != nil {
				panic("invalid native catalog authority")
			}
		}
		if identity.Namespace != "" {
			if _, err := uuid.Parse(identity.Namespace); err != nil {
				panic("invalid native catalog namespace")
			}
		}
		state.catalogIdentity.Store(identity)
	}
	durableID := view[3].String()
	state.walTxID.Store(&durableID)
	return scm.NewAny(&TxContext{transactionState: registerTransactionState(state), remoteObject: &handle})
}

func registerTransactionState(state *transactionState) *transactionState {
	key := state.ClusterObjectID()
	for {
		entry := weak.Make(state)
		previous, loaded := importedTransactions.LoadOrStore(key, entry)
		if loaded {
			if existing := previous.(weak.Pointer[transactionState]).Value(); existing != nil {
				if incoming := state.catalogIdentity.Load(); incoming != nil {
					scope := existing.resourceScope()
					scope.mu.Lock()
					existing.mu.Lock()
					current := existing.catalogIdentity.Load()
					if current == nil {
						if existing.State != TxActive || existing.decisionStarted || existing.rollbackOnly.Load() ||
							!scope.catalogReadOnlyLocked() || existing.shards.Load() != nil || existing.readViews.Load() != nil || existing.visibilityProjections.Load() != nil ||
							len(existing.participants) != 0 || existing.participantEpoch != 0 || len(existing.endpoints) != 0 ||
							len(existing.writeHeld) != 0 || existing.mutationOperations != 0 || existing.checkedMutation != nil ||
							existing.relationDataOrigins != 0 {
							existing.mu.Unlock()
							scope.mu.Unlock()
							panic("catalog promotion reached a participant with existing row effects")
						}
						existing.Mode = TxACID
						existing.SnapshotEpoch = state.SnapshotEpoch
						existing.catalogIdentity.Store(incoming)
					} else if current.Database != incoming.Database || current.Incarnation != incoming.Incarnation || current.Decision != incoming.Decision || current.Installation != incoming.Installation || current.Namespace != incoming.Namespace {
						existing.mu.Unlock()
						scope.mu.Unlock()
						panic("conflicting native catalog authority")
					}
					existing.mu.Unlock()
					scope.mu.Unlock()
				}
				return existing
			}
			if !importedTransactions.CompareAndSwap(key, previous, entry) {
				continue
			}
		}
		runtime.AddCleanup(state, func(cleanup importedTransactionCleanup) {
			importedTransactions.CompareAndDelete(cleanup.key, cleanup.state)
		}, importedTransactionCleanup{key, entry})
		return state
	}
}

func init() {
	scm.ClusterObjectResolver = resolveRuntimeClusterObject

	scm.RegisterClusterObjectType("tx-shard", func(handle scm.ClusterHandle) scm.Scmer {
		view := handle.View.Slice()
		if len(view) != 3 {
			panic("invalid TX shard view")
		}
		id, err := uuid.Parse(view[0].String())
		if err != nil {
			panic(err)
		}
		st := &storageShardTransaction{shardUUID: id, clusterTxID: view[1].String(), participantOwner: view[2].String(), readOnly: true, remoteObject: &handle}
		return scm.NewAny(st)
	})
	scm.RegisterClusterObjectType("transaction", importTransactionState)
	scm.RegisterClusterObjectType("shard", func(handle scm.ClusterHandle) scm.Scmer { return scm.NewAny(&remoteShardObject{handle: handle}) })
}

func (origin *TxContext) BindClusterInvocation(value scm.Scmer) (scm.Scmer, error) {
	target, ok := value.Any().(*TxContext)
	if !ok {
		return scm.NewNil(), fmt.Errorf("missing native invocation transaction")
	}
	if target.remoteObject != nil && target.ClusterObjectID() != origin.ClusterObjectID() {
		return scm.NewNil(), fmt.Errorf("one invocation cannot mix independent transaction coordinators")
	}
	if target.transactionState == origin.transactionState {
		return scm.NewAny(target), nil
	}
	// Borrow cancellation and cleanup, never the outer operator's commit
	// authority. In particular an anonymous scan must not COMMIT an explicitly
	// captured transaction when its own invocation completes.
	bound := origin.newInvocation()
	if bound.remoteObject == nil {
		bound.retainRemoteInvocation()
	}
	ctx := scanQueryContext(target, context.Background())
	if scope := definitionScope(ctx); scope != nil && scope.matches(bound) {
		scope.captured.Store(true)
	}
	ss := &scm.SessionState{ID: origin.sourceSessionID}
	seq := ss.BeginQuery("Cluster", "captured transaction")
	ss.SetQueryContext(seq, ctx)
	bound.beginQuery(ss, seq, "captured transaction")
	stop := context.AfterFunc(ctx, func() { ss.KillQuery(seq) })
	cleanup := func() { stop(); bound.endQuery(seq) }
	if !target.RetainQueryWork(cleanup) {
		cleanup()
		return scm.NewNil(), fmt.Errorf("native invocation is finishing")
	}
	return scm.NewAny(bound), nil
}

func (tx *TxContext) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	if tx.postAbort != nil {
		return scm.NewNil(), fmt.Errorf("post-decision execution requires its actual local continuation authority")
	}
	if tx.relationData != nil {
		return scm.NewNil(), fmt.Errorf("independent private execution views cannot be serialized")
	}
	return tx.transactionState.Serialize(ctx)
}

func (tx *transactionState) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	if tx.coordinator != nil {
		return scm.ClusterReferenceExpression(tx.coordinator.Reference), nil
	}
	return ctx.ReferenceExpression(tx)
}

// The originating session owns this routing endpoint. Shard references retain
// the physical inputs; foreign actors must always address the original root.
func (tx *transactionState) ClusterObjectPath() string {
	return "transactions/" + tx.ClusterObjectID()
}

func resolveTransactionRoot(ref scm.ClusterReference) (*transactionState, error) {
	index := strings.LastIndex(ref.URI, "/transactions/")
	if index < 0 {
		return nil, fmt.Errorf("invalid transaction root URI")
	}
	entry, ok := importedTransactions.Load(ref.URI[index+len("/transactions/"):])
	if ok {
		if state := entry.(weak.Pointer[transactionState]).Value(); state != nil && state.coordinator == nil {
			return state, nil
		}
	}
	return nil, fmt.Errorf("expired transaction root")
}

func (service *nodeScanService) importTransactionRoot(ctx context.Context, peer *mosiPeer, ref scm.ClusterReference) (scm.Scmer, error) {
	if ref.Incarnation == "" || ref.Owner == "" {
		return scm.NewNil(), fmt.Errorf("invalid transaction root")
	}
	if ref.Owner == service.authNodeID() {
		if ref.Incarnation != service.id {
			return scm.NewNil(), fmt.Errorf("expired transaction root incarnation")
		}
		state, err := resolveTransactionRoot(ref)
		if err != nil {
			return scm.NewNil(), err
		}
		return scm.NewAny(&TxContext{transactionState: state}), nil
	}
	if ref.Owner != peer.objectPeer.ID {
		index := strings.LastIndex(ref.URI, "/transactions/")
		if index < 0 {
			return scm.NewNil(), fmt.Errorf("invalid transaction root URI")
		}
		var err error
		peer, err = service.objectEndpoint(ctx, ref.URI[:index])
		if err != nil {
			return scm.NewNil(), err
		}
	}
	if peer.objectPeer.ID != ref.Owner || peer.objectPeer.Boot != ref.Incarnation {
		return scm.NewNil(), fmt.Errorf("foreign transaction root")
	}
	frozen := schemeValue(ref.View)
	view, err := frozen.reconstruct(scm.ProcedureDecode{})
	if err != nil {
		return scm.NewNil(), err
	}
	return scm.ReconstructClusterObject(scm.ClusterHandle{Reference: ref, View: view, Call: service.objectCaller(peer, ref, nil)})
}

func (s *storageShard) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	return ctx.ReferenceExpression(s)
}

func (s *remoteShardObject) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	return ctx.ReferenceExpression(s)
}

func (st *storageShardTransaction) Serialize(ctx *scm.SerializationContext) (scm.Scmer, error) {
	return ctx.ReferenceExpression(st)
}

func (tx *TxContext) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return tx.executeClusterRequest(ctx, request) })
}

func (tx *TxContext) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := tx.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}

func (tx *transactionState) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return tx.executeClusterRequest(ctx, request) })
}

func (tx *transactionState) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := tx.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}

func (s *storageShard) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return s.executeClusterRequest(ctx, request) })
}

func (s *storageShard) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := s.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}

func (s *remoteShardObject) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return s.executeClusterRequest(ctx, request) })
}

func (s *remoteShardObject) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := s.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}

func (st *storageShardTransaction) HandleClusterRequest(ctx context.Context, payload []byte) {
	scm.ReceiveClusterValue(ctx, payload, func(request scm.ClusterRequest) (any, error) { return st.executeClusterRequest(ctx, request) })
}

func (st *storageShardTransaction) ClusterView(ctx context.Context) (scm.Scmer, error) {
	value, err := st.executeClusterRequest(ctx, scm.ClusterRequest{Method: "view"})
	return scm.ClusterViewValue(value, err)
}
