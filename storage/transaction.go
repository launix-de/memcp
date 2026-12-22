/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "fmt"
import "context"
import "errors"

import "sync"
import "runtime"
import "strconv"
import "strings"
import "sync/atomic"
import "github.com/carli2/hybridsort"

import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import NonLockingReadMap "github.com/launix-de/NonLockingReadMap"

// TxMode selects the transaction isolation strategy.
type TxMode uint8

const (
	TxCursorStability TxMode = iota // default: direct writes + undo masks
	TxACID                          // current committed reads + private overlays + write-conflict validation
)

// TxState tracks the lifecycle of a transaction.
type TxState uint8

const (
	TxActive TxState = iota
	TxCommitted
	TxAborted
)

// storageShardTransaction holds all per-shard state for a transaction.
//
// All four NonBlockingBitMaps are embedded as values — they are zero-alloc
// (lazy) until the first Set call, so allocating a storageShardTransaction
// for a shard that is only read-checked costs only the struct allocation.
//
// The bitmaps are written exclusively under st.mu (plain Set is safe).
// Reads in the hot-path visibility check (IsVisible) happen lock-free via Get.
//
// Fields by transaction mode:
//
//	CursorStability  InsertMask / InsertRecids  — inserted rows (undo = delete)
//	                 DeletedMask / DeletedRecids — deleted rows  (undo = undelete)
//	ACID             DeleteMask  / DeleteRecids  — rows to delete at commit
//	                 UndeleteMask/ UndeleteRecids — staged rows visible to this tx
type storageShardTransaction struct {
	// Cluster endpoint identity belongs to this native TX/shard participant,
	// initialized with the existing overlay allocation under tx.mu. It retains
	// the physical generation, never a second write lock or row-loop counter.
	clusterShard     *storageShard // immutable physical lifetime owner, including after native commit
	transaction      *transactionState
	enlist           sync.Once
	enlistError      error
	decisionToken    string
	clusterTxID      string
	shardUUID        uuid.UUID
	remoteObject     *scm.ClusterHandle
	readOnly         bool
	participantOwner string                   // routing hint, never an ownership grant
	endpoint         *storageShardTransaction // stable native endpoint across physical handover
	forwarded        atomic.Pointer[storageShardTransaction]

	// cursor-stability undo bitmaps
	InsertMask  NonLockingReadMap.NonBlockingBitMap
	DeletedMask NonLockingReadMap.NonBlockingBitMap
	// ACID overlay bitmaps
	DeleteMask    NonLockingReadMap.NonBlockingBitMap
	UndeleteMask  NonLockingReadMap.NonBlockingBitMap
	stagedHistory atomic.Pointer[NonLockingReadMap.NonBlockingBitMap] // derived from actual UndeleteRecids

	// Recids for iteration at rollback/commit time.
	// Append-only; protected by mu.
	InsertRecids   []uint32
	DeletedRecids  []uint32
	DeleteRecids   []uint32
	UndeleteRecids []stagedVisibilityChange
	generation     *tableShardTopology

	mu sync.Mutex
}

// stagedVisibilityChange is one entry in the existing ACID visibility journal.
// Recording the previous bit makes savepoint rewind idempotent, including an
// UPDATE/DELETE which removes a row staged before the savepoint.
type stagedVisibilityChange struct {
	recid    uint32
	previous bool
}

// shardSavepoint records the Recids slice lengths for one shard at a savepoint.
type shardSavepoint struct {
	InsertLen      int
	DeletedLen     int
	DeleteLen      int
	UndeleteLen    int
	RepartitionLen int
}

// Capture is on the successful trigger path. Only rollback and handover
// need a lookup by physical generation, built by physicalLens.
type savedShardJournal struct {
	shard *storageShard
	shardSavepoint
}

// Savepoint captures the state of a transaction at a point in time.
// Used for nested transactions (trigger recovery, savepoints).
type Savepoint struct {
	shardLens               []savedShardJournal
	remote                  map[string]scm.Scmer
	Depth                   uint32
	catalogCount            int
	catalogDeclarationCount int
	relationSchemaCount     int
	owner                   *transactionState
	schemaBoundary          int
}

// Savepoint boundaries follow physical generation identity when a native shard
// moves between peers. The union contains no executable/physical planner data.
func (sp Savepoint) physicalLens() map[uuid.UUID]shardSavepoint {
	result := make(map[uuid.UUID]shardSavepoint, len(sp.shardLens))
	for _, entry := range sp.shardLens {
		result[entry.shard.uuid] = entry.shardSavepoint
	}
	for _, view := range sp.remote {
		for _, row := range view.Slice()[1].Slice() {
			parts := row.Slice()
			id, err := uuid.Parse(parts[0].String())
			if err != nil {
				panic(err)
			}
			result[id] = shardSavepoint{int(parts[1].Int()), int(parts[2].Int()), int(parts[3].Int()), int(parts[4].Int()), int(parts[5].Int())}
		}
	}
	return result
}

func (sp Savepoint) clusterView() scm.Scmer {
	rows := make([]scm.Scmer, 0)
	for id, lens := range sp.physicalLens() {
		rows = append(rows, scm.NewSlice([]scm.Scmer{scm.NewString(id.String()), scm.NewInt(int64(lens.InsertLen)), scm.NewInt(int64(lens.DeletedLen)), scm.NewInt(int64(lens.DeleteLen)), scm.NewInt(int64(lens.UndeleteLen)), scm.NewInt(int64(lens.RepartitionLen))}))
	}
	return scm.NewSlice([]scm.Scmer{scm.NewInt(int64(sp.Depth)), scm.NewSlice(rows), scm.NewInt(int64(sp.catalogCount)), scm.NewInt(int64(sp.catalogDeclarationCount)), scm.NewInt(int64(sp.relationSchemaCount))})
}

type repartitionDeleteAction struct {
	table    *table
	shard    *storageShard
	oldRecid uint32
}

// global transaction ID counter
var txIDCounter uint64

// Statement cache identities are process-local and never persisted.
var statementGenerationCounter atomic.Uint64

// GlobalCommitEpoch is advanced on each ACID commit.
var GlobalCommitEpoch uint64

// transactionState is the native transaction identity, overlays and decision
// state. Invocations on one peer share it while keeping their query cancellation,
// readers, callback cleanup and execution budgets private. The shard directory
// remains nil until the first mutation.
type transactionState struct {
	clusterID                string
	clusterNumber            atomic.Uint64
	coordinator              *scm.ClusterHandle
	decisionMu               sync.Mutex
	finalizationMu           sync.Mutex // native decision executor, including catalog publication and recovery
	migrations               int
	migrationDone            chan struct{}
	prepared                 *acidPreparation
	decisionStarted          bool
	commitDecided            bool
	remoteActive             int
	remoteIdle               chan struct{}
	remoteAdmissionClosed    bool
	sourceSessionID          uint64
	ID                       uint64
	Mode                     TxMode
	serializable             atomic.Pointer[serializableValidation]
	State                    TxState
	rollbackOnly             atomic.Bool // active private view retained until full rollback
	failurePolicyExecuting   atomic.Bool // observational callback owns the native decision binding
	failureTracking          atomic.Bool // optional request failure-completion observation
	statementMutationEntered atomic.Bool
	SnapshotEpoch            uint64 // original decision metadata; row visibility uses current committed state
	Depth                    uint32 // nesting depth for savepoints / triggers
	walTxID                  atomic.Pointer[string]
	shards                   atomic.Pointer[sync.Map]
	savepointCapacity        int                                                         // allocation hint only, protected by mu
	readViews                atomic.Pointer[map[*storageShard]*storageShardTransaction]  // immutable S copies
	visibilityProjections    atomic.Pointer[map[uint64]*transactionVisibilityProjection] // immutable native visibility directory
	visibilityClosed         atomic.Bool
	participants             map[uuid.UUID]*storageShardTransaction
	participantEpoch         uint64
	endpoints                map[uuid.UUID]*storageShardTransaction
	touchedShards            sync.Map // map[*storageShard]bool
	resources                transactionResources
	rowAccessed              atomic.Bool
	catalogIntents           atomic.Pointer[[]*table]
	catalogAmendments        atomic.Pointer[[]catalogDeclarationAmendment]
	publicCatalog            atomic.Pointer[publicCatalogChanges]
	publicCatalogEntered     atomic.Bool              // declaration-only phase survives a failed first resource constructor; reset allocates a new state
	sessionClose             *transactionSessionClose // finalizationMu owns an accepted-decision close continuation
	catalogIdentity          atomic.Pointer[catalogIdentity]
	catalogCommit            *catalogCommit
	autoCommit               bool
	writeHeld                map[*storageShard]uint32 // reentrant write-lock depth per shard
	repartitionDeletes       []repartitionDeleteAction
	invalidationDepth        uint32
	invalidationVisited      map[string]bool
	mu                       sync.Mutex

	relationSchemaChanges     []*relationSchemaChange
	relationSchemaRetirements []*relationSchemaChange
	relationSchemaDecision    atomic.Uint32
	relationSchemaLayouts     atomic.Pointer[map[*table]*relationSchemaLayout]

	// Native mutation producers borrow the actual state, never its reusable
	// executor. These fields are protected by mu; readers do not touch them.
	mutationOperations       int
	mutationDecisionAttempts int
	mutationAdmissionClosed  bool
	mutationSavepoints       int
	checkedMutation          *nativeMutationOperation
	relationDataOrigins      int // active borrows of this actual source authority by private data operations

	recoveryNeedsDatabaseDecision atomic.Bool // a checkpoint carries conditional records beyond the original WAL
	recoveryDecisionDatabases     sync.Map    // map[*database]bool, coarse checkpoint authority and required durability
	schemas                       transactionSchemas
}

// TxContext binds a native transaction to one invocation's execution resources.
type TxContext struct {
	*transactionState
	declarationInput *nativeMutationInput     // actual checked producer only; never serialized or adopted
	postAbort        *nativeAbortContinuation // immutable fresh-execution authority, never an original-T reset
	// Replication bindings are session-executor-owned, never shared by readers.
	// Native shard transaction generations supply the ownership-transfer drain.
	replicationActive   bool
	replicationWriting  bool
	invocationContext   context.Context
	Session             scm.Scmer
	SessionState        *scm.SessionState // owning connection; retained while the transaction object is parked
	querySeq            atomic.Uint64     // active request cancellation identity; zero while parked
	statementGeneration atomic.Uint64     // globally unique statement cache scope; zero while parked
	queryInfo           atomic.Pointer[string]
	queryActive         atomic.Bool
	queryMu             sync.Mutex         // serializes statements which reuse this transaction object
	queryColumns        map[*column]*table // statement cache leases, protected by mu
	queryWorkReleases   []func()           // joins precede every reader/column release
	queryReaderReleases []queryReaderLease // reader and cache-carrier leases, protected by mu
	// remoteBindings freezes session inputs once per statement, only on cold
	// remote dispatch. endStatement drops it after all shard workers finish.
	remoteBindings   atomic.Pointer[scm.SerializationContext]
	remoteObject     *scm.ClusterHandle // imported endpoint; private to this execution binding
	remoteInvocation bool               // owned by this executor between beginQuery and endQuery
	// fanoutLimit/fanoutInUse bound only additional multi-shard workers. A
	// single relevant shard never reads or writes this cache line.
	fanoutLimit atomic.Int32
	fanoutInUse atomic.Int32
	serialScans atomic.Int32

	// Set once on an unpublished, operation-owned binding. This binding must
	// never be reused by resetBinding; the producer owns its work/readers.
	mutationOperation *nativeMutationOperation
	relationData      *relationDataView // native invocation-only routing; never serialized or installed in a session
	// Independent decision bindings still name the real frontend executor for
	// accepted-decision recovery's existing queryMu/session-close owner.
	decisionExecutor *TxContext

	// Coarse execution-binding transitions only. Never held while waiting on
	// finalizationMu, joining work, or acquiring schema/shard/UNIQUE rights.
	bindingMu      sync.Mutex
	bindingAttempt *nativeMutationBindingAttempt
	// Operation-local execution bindings share the actual producer's scheduling
	// budget. Copying a fresh GOMAXPROCS budget per nested producer would widen it.
	fanoutOwner *TxContext
}

type queryReaderLease struct {
	source  *table
	release func()
}

// NewTxContext creates a new active transaction context with the given mode.
func NewTxContext(mode TxMode) *TxContext {
	tx := &TxContext{}
	tx.reset(mode)
	return tx
}

// newInvocation binds the same native transaction to a separate execution
// scope. It does not copy visibility masks or create a new transaction ID.
func (tx *TxContext) newInvocation() *TxContext {
	invocation := &TxContext{transactionState: tx.transactionState, Session: tx.Session, remoteObject: tx.remoteObject, relationData: tx.relationData, postAbort: tx.postAbort}
	invocation.fanoutLimit.Store(int32(runtime.GOMAXPROCS(0)))
	if tx.relationData != nil {
		invocation.fanoutOwner = tx
		if tx.fanoutOwner != nil {
			invocation.fanoutOwner = tx.fanoutOwner
		}
	}
	return invocation
}

// reset starts another transaction in the same allocation. Commit and
// Rollback leave the object parked in its Scheme session so the next statement
// can reuse it without retaining any state from the completed transaction.
func (tx *TxContext) reset(mode TxMode) {
	if tx.postAbort != nil {
		panic("post-decision execution cannot be rebound")
	}
	if err := tx.withMutationDecision("transaction reset", func(previous *TxContext, finalization *nativeFinalization) error {
		return tx.bindingAttempt.resetBinding(previous, mode, tx.Session)
	}); err != nil {
		panic(err)
	}
}

// Native transaction controls capture the reusable slot before waiting on the
// OLD state's finalizer. A busy attempt retains that slot through marker repair;
// it never prepares a decision or follows a newer executor state.
func (tx *TxContext) beginSessionTransaction(session scm.Scmer, mode TxMode) {
	if tx.postAbort != nil {
		panic("post-decision execution cannot open a replacement transaction")
	}
	if err := tx.withMutationDecision("BEGIN", func(previous *TxContext, finalization *nativeFinalization) error {
		if previous != nil {
			if previous.decisionPending() {
				return fmt.Errorf("transaction commit outcome is unknown; retry COMMIT")
			}
			if previous.State == TxActive {
				if err := previous.commit(finalization); err != nil {
					return fmt.Errorf("BEGIN failed to finish current statement: %w", err)
				}
			}
		}
		if err := tx.bindingAttempt.resetBinding(previous, mode, session); err != nil {
			return err
		}
		scm.Apply(session, scm.NewString("__memcp_tx"), scm.NewAny(tx))
		scm.Apply(session, scm.NewString("transaction"), scm.NewInt(1))
		return nil
	}); err != nil {
		panic(err)
	}
}

func (tx *TxContext) commitSessionTransaction(session scm.Scmer) {
	if err := tx.requireCommittable(); err != nil {
		panic(err)
	}
	if err := tx.withMutationDecision("COMMIT", func(decision *TxContext, finalization *nativeFinalization) error {
		if decision.State == TxAborted && !scm.Apply(session, scm.NewString("transaction")).IsNil() {
			return fmt.Errorf("transaction is aborted; ROLLBACK required")
		}
		if decision.State == TxActive || decision.decisionPending() {
			if err := decision.commit(finalization); err != nil {
				if !decision.decisionPending() {
					scm.Apply(session, scm.NewString("transaction"), scm.NewNil())
				}
				return fmt.Errorf("COMMIT failed: %w", err)
			}
		}
		scm.Apply(session, scm.NewString("transaction"), scm.NewNil())
		return nil
	}); err != nil {
		panic(err)
	}
}

func (tx *TxContext) rollbackSessionTransaction(session scm.Scmer) {
	if err := tx.withMutationDecision("ROLLBACK", func(decision *TxContext, finalization *nativeFinalization) error {
		defer func() {
			if decision.State != TxActive && !decision.decisionPending() {
				scm.Apply(session, scm.NewString("transaction"), scm.NewNil())
			}
		}()
		if decision.decisionPending() {
			return fmt.Errorf("native transaction decision is pending; retry COMMIT")
		}
		if decision.State == TxActive {
			decision.rollback()
		}
		return nil
	}); err != nil {
		panic(err)
	}
}

var walBootID = uuid.NewString()
var walTxSequence atomic.Uint64

func nextDurableTxID() string {
	return walBootID + "/" + strconv.FormatUint(walTxSequence.Add(1), 10)
}

func (tx *TxContext) durableID() string {
	if tx == nil {
		return ""
	}
	return tx.transactionState.durableID()
}

func (tx *transactionState) durableID() string {
	if txID := tx.walTxID.Load(); txID != nil {
		return *txID
	}
	candidate := nextDurableTxID()
	if tx.clusterNumber.Load() != 0 || tx.clusterID != "" {
		candidate = "cluster/" + tx.ClusterObjectID()
	}
	if tx.walTxID.CompareAndSwap(nil, &candidate) {
		return candidate
	}
	return *tx.walTxID.Load()
}

// withSerialScans suppresses new shard workers on this execution owner only.
// Count overlapping scopes so that a nested return or panic cannot reopen the
// budget. Existing worker reservations and the configured capacity are intact.
func (tx *TxContext) withSerialScans(fn scm.Scmer) scm.Scmer {
	if tx == nil {
		panic("serial scans require a transaction")
	}
	if tx.fanoutOwner != nil {
		return tx.fanoutOwner.withSerialScans(fn)
	}
	tx.serialScans.Add(1)
	defer tx.serialScans.Add(-1)
	return scm.Apply(fn)
}

// claimFanoutWorkers reserves at most half of the transaction's remaining
// fanout capacity. It never blocks: callers run synchronously when fewer than
// two workers can be claimed, preventing nested scans from waiting on their
// parents' reservations.
func (tx *TxContext) claimFanoutWorkers(maxWorkers int) int {
	if tx == nil || maxWorkers < 2 || tx.serialScans.Load() != 0 {
		return 0
	}
	if tx.fanoutOwner != nil {
		return tx.fanoutOwner.claimFanoutWorkers(maxWorkers)
	}
	for {
		limit := tx.fanoutLimit.Load()
		used := tx.fanoutInUse.Load()
		claim := (limit - used) / 2
		if claim > int32(maxWorkers) {
			claim = int32(maxWorkers)
		}
		if claim < 2 {
			return 0
		}
		if tx.fanoutInUse.CompareAndSwap(used, used+claim) {
			return int(claim)
		}
	}
}

func (tx *TxContext) releaseFanoutWorkers(workers int) {
	if workers <= 0 {
		return
	}
	if tx.fanoutOwner != nil {
		tx.fanoutOwner.releaseFanoutWorkers(workers)
		return
	}
	tx.fanoutInUse.Add(-int32(workers))
}

func (tx *TxContext) SessionValue(key string) scm.Scmer {
	if tx == nil || tx.Session.IsNil() {
		return scm.NewNil()
	}
	return scm.Apply(tx.Session, scm.NewString(key))
}

// QuerySessionState exposes cancellation state only while this transaction is
// executing a statement. A parked explicit transaction is intentionally not a
// process and therefore has no current query generation.
func (tx *TxContext) QuerySessionState() (*scm.SessionState, uint64) {
	if tx == nil || !tx.queryActive.Load() {
		return nil, 0
	}
	return tx.SessionState, tx.querySeq.Load()
}

func (tx *TxContext) beginQuery(ss *scm.SessionState, seq uint64, info string) {
	tx.bindingMu.Lock()
	defer tx.bindingMu.Unlock()
	if tx.bindingAttempt != nil {
		panic(newNativeMutationBusyError(tx.bindingAttempt.state, "query entry"))
	}
	if tx.remoteObject != nil {
		tx.retainRemoteInvocation()
	}
	tx.statementGeneration.Store(statementGenerationCounter.Add(1))
	tx.SessionState = ss
	if ss != nil && ss.ID != 0 {
		tx.mu.Lock()
		if tx.sourceSessionID == 0 {
			tx.sourceSessionID = ss.ID
		}
		tx.mu.Unlock()
	}
	tx.querySeq.Store(seq)
	infoPtr := &info
	tx.queryInfo.Store(infoPtr)
	tx.queryActive.Store(true)
	if ss != nil {
		ss.SetQueryInfoPointer(seq, infoPtr)
	}
}

// A captured transaction can execute at its original coordinator too. Its
// borrowed executor must participate in the same decision/drain admission as
// an imported endpoint, independently of the enclosing operator's transaction.
func (tx *TxContext) retainRemoteInvocation() {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.remoteAdmissionClosed || tx.State != TxActive {
		panic("native transaction participant is finishing")
	}
	if tx.remoteActive == 0 {
		tx.remoteIdle = make(chan struct{})
	}
	tx.remoteActive++
	tx.remoteInvocation = true
}

// retainQueryColumn runs during column publication under the schema lock.
// The owning statement releases both the table and column pin, including when
// execution panics. Persistent computors never capture this transaction.
func (tx *TxContext) retainQueryColumn(t *table, c *column) bool {
	if tx == nil {
		return true
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if !tx.queryActive.Load() || tx.queryColumns[c] != nil {
		return true
	}
	if !t.acquireColumnCacheUse(c) {
		return false
	}
	if tx.queryColumns == nil {
		tx.queryColumns = make(map[*column]*table)
	}
	tx.queryColumns[c] = t
	return true
}

// A planner cache carrier must survive the gap between CREATE IF NOT EXISTS
// and its subsequent column/dependency initialization. Reuse the statement's
// existing release ownership rather than retaining a cache by an idle-time hint.
func (tx *TxContext) retainQueryTable(t *table) bool {
	if tx == nil || !t.isEphemeralQueryTable() {
		return true
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if !tx.queryActive.Load() {
		return true
	}
	if !t.acquireCacheUse() {
		return false
	}
	tx.queryReaderReleases = append(tx.queryReaderReleases, queryReaderLease{t, t.releaseCacheUse})
	return true
}

// retainQueryReader registers a physical lease released after invocation work.
func (tx *TxContext) retainQueryReader(release func(), source *table) bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if !tx.queryActive.Load() {
		return false
	}
	tx.queryReaderReleases = append(tx.queryReaderReleases, queryReaderLease{source, release})
	return true
}

// RetainQueryWork registers work that must join before query state is released.
func (tx *TxContext) RetainQueryWork(join func()) bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.retainQueryWorkLocked(join)
}

// Caller owns the actual state.mu. Operation setup already holds that lock
// while capturing/registering its parent; do not recursively call the public
// RetainQueryWork there. Query end detaches the SAME list under the SAME owner.
func (tx *TxContext) retainQueryWorkLocked(join func()) bool {
	if !tx.queryActive.Load() {
		return false
	}
	tx.queryWorkReleases = append(tx.queryWorkReleases, join)
	return true
}

// endStatement joins invocation-owned output and releases physical readers.
// Request cancellation and process-list identity survive until endQuery below.
func (tx *TxContext) endStatement() {
	tx.bindingMu.Lock()
	tx.remoteBindings.Store(nil)
	tx.mu.Lock()
	tx.queryActive.Store(false)
	tx.statementGeneration.Store(0)
	columns := tx.queryColumns
	tx.queryColumns = nil
	work := tx.queryWorkReleases
	tx.queryWorkReleases = nil
	readers := tx.queryReaderReleases
	tx.queryReaderReleases = nil
	tx.mu.Unlock()
	tx.bindingMu.Unlock()
	var failure any
	releaseOwned := func(release func()) {
		defer func() {
			if recovered := recover(); recovered != nil && failure == nil {
				failure = recovered
			}
		}()
		release()
	}
	for _, join := range work {
		releaseOwned(join)
	}
	for _, release := range readers {
		releaseOwned(release.release)
	}
	for c, t := range columns {
		t.releaseColumnCacheUse(c)
	}
	tx.releaseStatementSchemaAuthority()
	if failure != nil {
		panic(failure)
	}
}
func (tx *TxContext) endQuery(seq uint64) {
	if tx.querySeq.CompareAndSwap(seq, 0) {
		defer func() {
			if tx.remoteInvocation {
				tx.mu.Lock()
				tx.remoteInvocation = false
				tx.remoteActive--
				if tx.remoteActive == 0 {
					close(tx.remoteIdle)
				}
				tx.mu.Unlock()
				tx.releaseRemoteSchemaReads()
			}
		}()
		defer func() {
			tx.queryInfo.Store(nil)
			if tx.SessionState != nil {
				tx.SessionState.FinishQueryExecution(seq)
			}
		}()
		tx.endStatement()
	}
}

func txSessionScmer(tx *TxContext) scm.Scmer {
	if tx == nil || tx.Session.IsNil() {
		return scm.NewFunc(func(a ...scm.Scmer) scm.Scmer { return scm.NewNil() })
	}
	return tx.Session
}

func txContextScmer(tx *TxContext) scm.Scmer {
	if tx == nil {
		return scm.NewNil()
	}
	return scm.NewAny(tx)
}

// ---------------------------------------------------------------------------
// Internal helpers
// ---------------------------------------------------------------------------

// The native directory uses sync.Map's published hash-trie nodes. Initialize it
// on first mutation, before exposing it to readers; visibility loads never take
// a mutex or perform lazy initialization. Coarse transaction decisions enumerate
// a private directory snapshot under the existing native transaction lock.
func (state *transactionState) shardTransactions() map[*storageShard]*storageShardTransaction {
	directory := state.shards.Load()
	if directory == nil {
		return nil
	}
	result := make(map[*storageShard]*storageShardTransaction)
	directory.Range(func(key, value any) bool {
		result[key.(*storageShard)] = value.(*storageShardTransaction)
		return true
	})
	return result
}

// getOrCreateShardTxLocked returns the shard overlay with tx.mu held. The first
// publication includes complete identity and generation ownership.
func (tx *TxContext) getOrCreateShardTxLocked(shard *storageShard) *storageShardTransaction {
	directory := tx.shards.Load()
	if directory != nil {
		if participant, found := directory.Load(shard); found {
			return participant.(*storageShardTransaction)
		}
	} else {
		directory = new(sync.Map)
	}
	st := &storageShardTransaction{clusterShard: shard, transaction: tx.transactionState,
		clusterTxID: tx.ClusterObjectID(), shardUUID: shard.uuid, generation: shard.generation.Load()}
	// Endpoint identities are needed only once an overlay is exported.
	if st.generation != nil {
		st.generation.pinTransaction()
	}
	shard.beginTransactionUse()
	shard.overlays.Store(tx.transactionState, st)
	directory.Store(shard, st)
	tx.shards.Store(directory)
	return st
}

// Failed enlistment has no mutation effects. Remove its empty overlay through
// the same publication owner before releasing its native generation pin.
func (state *transactionState) discardUnenlistedShardLocked(shard *storageShard, participant *storageShardTransaction) {
	state.releaseShardTransactionLocked(shard, participant)
}

// Caller owns state.mu and the lifecycle that made this exact participant
// obsolete. Public row journals otherwise stay registered until decision.
func (state *transactionState) releaseShardTransactionLocked(shard *storageShard, participant *storageShardTransaction) {
	directory := state.shards.Load()
	if directory == nil {
		return
	}
	current, found := directory.Load(shard)
	if !found || current != participant {
		return
	}
	directory.Delete(shard)
	shard.overlays.Delete(state)
	shard.endTransactionUse()
	if participant.generation != nil {
		participant.generation.releaseTransaction()
	}
}

func (tx *TxContext) addRepartitionDelete(table *table, shard *storageShard, oldRecid uint32) {
	tx.mu.Lock()
	tx.repartitionDeletes = append(tx.repartitionDeletes, repartitionDeleteAction{table: table, shard: shard, oldRecid: oldRecid})
	tx.mu.Unlock()
}

// finishRepartitionActions must run before activeTransactions is decremented:
// repartition publication waits for that counter and may otherwise pass its
// final pending-delete drain before the committed action is visible.
func (tx *TxContext) finishRepartitionActions(commit bool) {
	tx.mu.Lock()
	actions := tx.repartitionDeletes
	tx.repartitionDeletes = nil
	tx.mu.Unlock()
	if !commit {
		return
	}
	for _, action := range actions {
		action.table.dualWriteDelete(action.shard, action.oldRecid, nil)
	}
}

func (tx *TxContext) releaseActiveTransactionsLocked() {
	tx.releaseVisibilityProjections()
	// Break outgoing forwarding leases once every invocation has joined. Native
	// peer GC can then collect an entire handover chain, including empty actors.
	for _, endpoint := range tx.endpoints {
		endpoint.forwarded.Store(nil)
	}
	tx.endpoints = nil
	tx.readViews.Store(nil)
	for shard, st := range tx.shardTransactions() {
		shard.overlays.Delete(tx.transactionState)
		shard.endTransactionUse()
		if st.generation != nil {
			st.generation.releaseTransaction()
		}
	}
}

// getShardTx returns the storageShardTransaction for a shard, or nil if none exists.
func (tx *TxContext) getShardTx(shard *storageShard) *storageShardTransaction {
	if directory := tx.shards.Load(); directory != nil {
		if participant, found := directory.Load(shard); found {
			return participant.(*storageShardTransaction)
		}
	}
	if views := tx.readViews.Load(); views != nil {
		return (*views)[shard]
	}
	return nil
}

// ---------------------------------------------------------------------------
// Write-lock tracking (reentrant depth counter per shard)
// ---------------------------------------------------------------------------

// EnterShardWrite marks that the current transaction holds a write lock on shard.
func (tx *TxContext) EnterShardWrite(shard *storageShard) {
	tx.mu.Lock()
	if tx.writeHeld == nil {
		tx.writeHeld = make(map[*storageShard]uint32)
	}
	tx.writeHeld[shard]++
	tx.mu.Unlock()
}

// ExitShardWrite decrements the write-hold depth for a shard.
func (tx *TxContext) ExitShardWrite(shard *storageShard) {
	tx.mu.Lock()
	if d := tx.writeHeld[shard]; d <= 1 {
		delete(tx.writeHeld, shard)
	} else {
		tx.writeHeld[shard] = d - 1
	}
	tx.mu.Unlock()
}

// HasShardWrite returns true when this tx context currently holds a write lock
// on the shard. Used to avoid re-entering shard read locks from nested scans.
func (tx *TxContext) HasShardWrite(shard *storageShard) bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.writeHeld[shard] > 0
}

// ---------------------------------------------------------------------------
// Cursor-stability undo log
// ---------------------------------------------------------------------------

// LogInsert records that a row was inserted; on rollback it will be deleted.
// Cursor-stability only.
func (tx *TxContext) LogInsert(shard *storageShard, rowIndex uint32) {
	tx.mu.Lock()
	st := tx.getOrCreateShardTxLocked(shard)
	tx.mu.Unlock()
	st.mu.Lock()
	setOwnedVisibilityBit(&st.InsertMask, uint(rowIndex), true)
	st.InsertRecids = append(st.InsertRecids, rowIndex)
	st.mu.Unlock()
	tx.forwardVisibilityLocked(shard, rowIndex)
}

// LogDelete records that a row was deleted; on rollback it will be undeleted.
// Cursor-stability only.
func (tx *TxContext) LogDelete(shard *storageShard, rowIndex uint32) {
	tx.mu.Lock()
	st := tx.getOrCreateShardTxLocked(shard)
	tx.mu.Unlock()
	st.mu.Lock()
	setOwnedVisibilityBit(&st.DeletedMask, uint(rowIndex), true)
	st.DeletedRecids = append(st.DeletedRecids, rowIndex)
	st.mu.Unlock()
	tx.forwardVisibilityLocked(shard, rowIndex)
}

// ---------------------------------------------------------------------------
// ACID overlay masks
// ---------------------------------------------------------------------------

// AddToDeleteMask records that this ACID tx wants to delete a row at commit.
func (tx *TxContext) AddToDeleteMask(shard *storageShard, recid uint32) {
	tx.mu.Lock()
	st := tx.getOrCreateShardTxLocked(shard)
	tx.mu.Unlock()
	st.mu.Lock()
	if !st.DeleteMask.Get(uint(recid)) {
		setOwnedVisibilityBit(&st.DeleteMask, uint(recid), true)
		st.DeleteRecids = append(st.DeleteRecids, recid)
	}
	st.mu.Unlock()
	tx.forwardVisibilityLocked(shard, recid)
}

// AddToUndeleteMask records that this ACID tx can see a staged (inserted) row.
func (tx *TxContext) AddToUndeleteMask(shard *storageShard, recid uint32) {
	tx.mu.Lock()
	st := tx.getOrCreateShardTxLocked(shard)
	tx.mu.Unlock()
	st.mu.Lock()
	if !st.UndeleteMask.Get(uint(recid)) {
		st.UndeleteRecids = append(st.UndeleteRecids, stagedVisibilityChange{recid: recid})
		st.markStagedHistory(recid)
		setOwnedVisibilityBit(&st.UndeleteMask, uint(recid), true)
	}
	st.mu.Unlock()
	tx.forwardVisibilityLocked(shard, recid)
}

// UnstageRow removes recid from UndeleteMask (ACID UPDATE/DELETE of a staged row).
// Returns true if the row was staged by this tx and has been un-staged.
// Caller holds the shard write lock, as for AddToUndeleteMask: UNIQUE readers
// consume the journal under the matching shard read lock, without taking st.mu.
func (tx *TxContext) UnstageRow(shard *storageShard, recid uint32) bool {
	st := tx.getShardTx(shard)
	visible, _, _ := tx.projectedVisibility(shard, recid)
	if !visible {
		return false
	}
	if st == nil || st.readOnly {
		tx.mu.Lock()
		st = tx.getOrCreateShardTxLocked(shard)
		tx.mu.Unlock()
	}
	st.mu.Lock()
	st.UndeleteRecids = append(st.UndeleteRecids, stagedVisibilityChange{recid: recid, previous: true})
	st.markStagedHistory(recid)
	setOwnedVisibilityBit(&st.UndeleteMask, uint(recid), false)
	st.mu.Unlock()
	tx.forwardVisibilityLocked(shard, recid)
	return true
}

// ---------------------------------------------------------------------------
// Deferred fsync
// ---------------------------------------------------------------------------

// RegisterTouchedShard marks a shard as having pending writes for deferred sync.
// Only Safe-engine shards need an fsync; Memory/Cache/Sloppy shards are skipped.
func (tx *TxContext) RegisterTouchedShard(shard *storageShard) {
	if shard.t.PersistencyMode != Safe && shard.t.PersistencyMode != Logged {
		return
	}
	tx.durableID()
	if _, exists := tx.touchedShards.Load(shard); exists {
		return
	}
	// The existing overlay or forwarding writer's mu owns first admission.
	// Publish its physical lifetime before another registrant sees the key.
	shard.beginTransactionUse()
	if _, exists := tx.touchedShards.LoadOrStore(shard, true); exists {
		shard.endTransactionUse()
	}
}

func (tx *TxContext) releaseTouchedShard(shard *storageShard) {
	if _, exists := tx.touchedShards.LoadAndDelete(shard); exists {
		shard.endTransactionUse()
	}
}

// Decisions have joined their invocations before draining deferred WAL users.
func (tx *TxContext) releaseTouchedShards() {
	tx.touchedShards.Range(func(key, _ any) bool {
		tx.releaseTouchedShard(key.(*storageShard))
		return true
	})
	tx.touchedShards = sync.Map{}
}

// SyncTouchedShards flushes all pending log writes to durable storage. Only a
// standardized persistence panic is converted to an error; programmer panics
// keep their original crash semantics.
func (tx *TxContext) SyncTouchedShards() error {
	type databaseCommit struct {
		db      *database
		durable bool
	}
	shards := make([]*storageShard, 0, 1)
	databases := make(map[*database]databaseCommit)
	tx.touchedShards.Range(func(key, _ any) bool {
		shard := key.(*storageShard)
		shards = append(shards, shard)
		owner := shard.authorityDatabase()
		commit := databases[owner]
		commit.db = owner
		commit.durable = commit.durable || shard.t.PersistencyMode == Safe
		databases[owner] = commit
		return true
	})
	if tx.recoveryNeedsDatabaseDecision.Load() {
		tx.recoveryDecisionDatabases.Range(func(key, value any) bool {
			db := key.(*database)
			commit := databases[db]
			commit.db = db
			commit.durable = commit.durable || value.(bool)
			databases[db] = commit
			return true
		})
	}
	if len(shards) == 1 && !tx.recoveryNeedsDatabaseDecision.Load() {
		// The common OLTP case needs no coordinator fsync: the commit marker and
		// its mutations share one WAL and become durable through one barrier.
		shard := shards[0]
		durable := shard.t.PersistencyMode == Safe
		if err := persistenceCall(func() { shard.logfile.Write(LogEntryCommit{txID: tx.durableID()}) }); err != nil {
			return err
		}
		if err := persistenceCall(func() { shard.logfile.Flush(durable) }); err != nil {
			tx.releaseTouchedShards()
			return markCommitOutcomeUnknown(err)
		}
		tx.releaseTouchedShards()
		return nil
	}
	for _, shard := range shards {
		if shard.logfile != nil {
			durable := shard.t.PersistencyMode == Safe
			if err := persistenceCall(func() { shard.logfile.Flush(durable) }); err != nil {
				return err
			}
		}
	}
	authorityPublished := false
	if len(databases) > 1 {
		engine := nativeCommitDecisionBackend()
		if engine == nil {
			return fmt.Errorf("cross-database commit requires system storage")
		}
		if err := persistenceCall(func() {
			log := engine.SwapLog(distributedDecisionLog(tx.durableID()), []any{LogEntryCommit{txID: tx.durableID()}}, true)
			log.Close()
		}); err != nil {
			tx.touchedShards = sync.Map{}
			return markCommitOutcomeUnknown(err)
		}
		authorityPublished = true
	}
	// Keep the existing per-database proof readable for older binaries. These
	// mirrors follow the common decision and can never turn it into an abort.
	for _, commit := range databases {
		if err := commit.db.commitTransaction(tx.durableID(), commit.durable); err != nil {
			tx.releaseTouchedShards()
			if authorityPublished {
				return markCommitOutcomeUnknown(err)
			}
			return err
		}
		authorityPublished = true
	}
	tx.releaseTouchedShards()
	return nil
}

// ---------------------------------------------------------------------------
// Visibility (ACID)
// ---------------------------------------------------------------------------

// IsVisible determines whether a row is visible to this ACID transaction.
//
//	UndeleteMask wins, including non-owning projections of those original masks.
//	Otherwise: not globally deleted AND not locally (tx-level) deleted.
func (tx *TxContext) IsVisible(shard *storageShard, recid uint32) bool {
	visible, hidden, _ := tx.projectedVisibility(shard, recid)
	if visible {
		return true
	}
	return !hidden && !shard.deletions.Get(uint(recid))
}

// releasedUniqueReservation recognizes this transaction's own hidden old
// versions. A replacement may reuse their keys; other transactions must wait
// until their owner finishes. The caller holds the shard read lock, which also
// protects the staged-row list against physical mutations in that shard.
func (tx *TxContext) releasedUniqueReservation(shard *storageShard, recid uint32) bool {
	if tx == nil {
		return false
	}
	_, _, released := tx.projectedVisibility(shard, recid)
	return released
}

// ---------------------------------------------------------------------------
// Savepoints
// ---------------------------------------------------------------------------

// CreateSavepoint captures the current transaction state for later rollback.
func (tx *TxContext) CreateSavepoint() Savepoint {
	finish := tx.admitMutationSavepoint()
	defer finish()
	return tx.createMutationSavepoint()
}

// The statement owner calls this only before publishing its producer. Public
// savepoints use admitMutationSavepoint instead of borrowing that authority.
func (tx *TxContext) createMutationSavepoint() Savepoint {
	if tx.decisionStarted {
		panic("transaction commit outcome is unknown; retry COMMIT")
	}
	tx.beginMutationResourceDecision(tx.mutationOperation)
	defer tx.finishResourceDecision()

	release, _ := tx.lockDecision(context.Background(), false, nil)
	var sp Savepoint
	func() { defer release(); sp = tx.createSavepointLocked() }()
	if tx.coordinator != nil && tx.catalogIdentity.Load() != nil {
		count, err := tx.coordinator.Call(scanQueryContext(tx, context.Background()), scm.ClusterRequest{Method: "catalog_position"})
		if err != nil {
			panic(err)
		}
		position := count.Slice()
		if len(position) != 2 {
			panic("invalid native catalog savepoint position")
		}
		sp.catalogCount, sp.catalogDeclarationCount = int(position[0].Int()), int(position[1].Int())
	}
	return sp
}

func (tx *TxContext) createSavepointLocked() Savepoint {
	remote := tx.captureRemoteSavepoints()
	schemaBoundary := tx.schemaBoundary()
	scope := tx.resourceScope()
	scope.mu.Lock()
	defer scope.mu.Unlock()
	if scope.constructing != 0 {
		panic("native catalog construction is still active")
	}
	tx.mu.Lock()
	defer tx.mu.Unlock()
	sp := Savepoint{schemaBoundary: schemaBoundary, Depth: tx.Depth, remote: remote, owner: tx.transactionState, catalogDeclarationCount: tx.catalogDeclarationPosition(), relationSchemaCount: len(tx.relationSchemaChanges)}
	if intents := tx.catalogIntents.Load(); intents != nil {
		sp.catalogCount = len(*intents)
	}
	tx.Depth++
	// Each boundary owns its own backing array. Repartition deletes can
	// also refer to shards outside the ordinary transaction directory.
	var pending map[*storageShard]int
	if len(tx.repartitionDeletes) != 0 {
		pending = make(map[*storageShard]int)
		for _, action := range tx.repartitionDeletes {
			pending[action.shard]++
		}
	}
	if directory := tx.shards.Load(); directory != nil {
		sp.shardLens = make([]savedShardJournal, 0, tx.savepointCapacity)
		directory.Range(func(key, value any) bool {
			st := value.(*storageShardTransaction)
			st.mu.Lock()
			lens := shardSavepoint{
				InsertLen:   len(st.InsertRecids),
				DeletedLen:  len(st.DeletedRecids),
				DeleteLen:   len(st.DeleteRecids),
				UndeleteLen: len(st.UndeleteRecids),
			}
			st.mu.Unlock()
			shard := key.(*storageShard)
			if len(pending) != 0 {
				lens.RepartitionLen = pending[shard]
				delete(pending, shard)
			}
			sp.shardLens = append(sp.shardLens, savedShardJournal{shard, lens})
			return true
		})
		tx.savepointCapacity = len(sp.shardLens)
	}
	for shard, count := range pending {
		sp.shardLens = append(sp.shardLens, savedShardJournal{shard, shardSavepoint{RepartitionLen: count}})
	}
	return sp
}

// trackedShardSetLocked returns the rebuild generations whose transaction
// masks are applied independently. Caller must hold tx.mu.
func (tx *TxContext) trackedShardSetLocked() map[*storageShard]struct{} {
	tracked := make(map[*storageShard]struct{}, len(tx.shardTransactions()))
	for shard := range tx.shardTransactions() {
		tracked[shard] = struct{}{}
	}
	return tracked
}

// RollbackToSavepoint undoes all changes made since the savepoint was created.
func (tx *TxContext) RollbackToSavepoint(sp Savepoint) {
	finish := tx.admitMutationSavepoint()
	defer finish()
	tx.restoreMutationSavepoint(sp)
}

// The statement owner calls this only after its producer/work/frames drained,
// while its native table exclusions still protect the rows being restored.
func (tx *TxContext) restoreMutationSavepoint(sp Savepoint) {
	if sp.owner != nil && sp.owner != tx.transactionState {
		panic("savepoint belongs to another native transaction")
	}
	if tx.decisionStarted {
		panic("transaction commit outcome is unknown; retry COMMIT")
	}
	tx.beginMutationResourceDecision(tx.mutationOperation)
	defer tx.finishResourceDecision()

	release, _ := tx.lockDecision(context.Background(), true, nil)
	func() { defer release(); tx.rollbackToSavepointLocked(sp) }()
	tx.retireCatalogSavepoint(sp.catalogCount, sp.catalogDeclarationCount)
	tx.transactionState.finishRelationSchema(sp.relationSchemaCount, false)
}

func (tx *TxContext) rollbackToSavepointLocked(sp Savepoint) {
	defer tx.restoreSchemas(sp.schemaBoundary)
	tx.rollbackRemoteSavepoints(sp)
	tables := tx.contributionMutationTables()
	for _, table := range tables {
		defer table.endContributionMutation()
	}
	// Undo changes source visibility after callbacks may already have warmed
	// dependent values. Retire those values before publishing the restored
	// contribution revision, after the shard and transaction locks unwind.
	defer func() {
		for _, table := range tables {
			invalidateDependentCaches(table, true)
		}
	}()
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.Depth = sp.Depth
	saved := sp.physicalLens()
	counts := make(map[uuid.UUID]int)
	kept := tx.repartitionDeletes[:0]
	for _, action := range tx.repartitionDeletes {
		counts[action.shard.uuid]++
		if counts[action.shard.uuid] <= saved[action.shard.uuid].RepartitionLen {
			kept = append(kept, action)
		}
	}
	tx.repartitionDeletes = kept
	trackedShards := tx.trackedShardSetLocked()
	if tx.Mode == TxCursorStability {
		tx.restoreCursorStability(saved, trackedShards, true)
		return
	}
	for shard, st := range tx.shardTransactions() {
		lens := saved[shard.uuid] // New physical generations have an empty journal boundary.
		func() {
			st.mu.Lock()
			defer st.mu.Unlock()
			switch tx.Mode {
			case TxACID:
				// Rollback DeleteMask additions
				func() {
					if tx.writeHeld[shard] == 0 {
						shard.mu.Lock()
						defer shard.mu.Unlock()
					}
					for i := len(st.DeleteRecids) - 1; i >= lens.DeleteLen; i-- {
						recid := st.DeleteRecids[i]
						setOwnedVisibilityBit(&st.DeleteMask, uint(recid), false)
						tx.forwardVisibilityLocked(shard, recid)
						shard.syncNextVisibilityLocked(recid, trackedShards, tx, true, tx.writeHeld)
					}
				}()
				st.DeleteRecids = st.DeleteRecids[:lens.DeleteLen]
				remaining := make(map[uint32]int, len(st.UndeleteRecids))
				for _, change := range st.UndeleteRecids {
					remaining[change.recid]++
				}
				// Rewind actual visibility changes, not just inserted row IDs. Keep
				// the last entry until compensation succeeds: a failed restore can
				// retry the exact same previous bit without toggling it twice.
				for len(st.UndeleteRecids) > lens.UndeleteLen {
					change := st.UndeleteRecids[len(st.UndeleteRecids)-1]
					func() {
						ownsShardWrite := tx.writeHeld[shard] > 0
						if !ownsShardWrite {
							shard.mu.Lock()
							defer shard.mu.Unlock()
						}
						// Both the restored own version and discarded new version
						// stay globally hidden until the ACID decision.
						shard.deletions.Set(uint(change.recid), true)
						shard.rollbackProtected.Set(uint(change.recid), change.previous)
						setOwnedVisibilityBit(&st.UndeleteMask, uint(change.recid), change.previous)
						remaining[change.recid]--
						if remaining[change.recid] == 0 {
							setOwnedVisibilityBit(st.stagedHistory.Load(), uint(change.recid), false)
						}
						tx.forwardVisibilityLocked(shard, change.recid)
						shard.syncNextVisibilityLocked(change.recid, trackedShards, tx, true, tx.writeHeld)
						st.UndeleteRecids = st.UndeleteRecids[:len(st.UndeleteRecids)-1]
					}()
				}
			}
		}()
	}
}

// ---------------------------------------------------------------------------
// Commit
// ---------------------------------------------------------------------------

// Commit finalizes the transaction.
func (tx *TxContext) Commit() error {
	return tx.withMutationDecision("COMMIT", func(decision *TxContext, finalization *nativeFinalization) error {
		return decision.commit(finalization)
	})
}

// The decision executor retains ownership across row completion, catalog
// publication and resource cleanup. Recovery enters through the same owner;
// decisionMu remains free while obtaining schema/shard coherence rights.
func (tx *TxContext) commit(finalization *nativeFinalization) (err error) {
	finalization.require(tx.transactionState)
	if err = tx.requireCommittable(); err != nil {
		return err
	}
	var dropped []*table
	tx.beginResourceDecision()
	defer func() {
		if cleanup := tx.finishResourceCommit(dropped); cleanup != nil {
			if err == nil {
				err = cleanup
			} else {
				err = fmt.Errorf("%w; %v", err, cleanup)
			}
		}
	}()
	if tx.State == TxCommitted {
		return nil
	}
	release, err := tx.lockDecision(context.Background(), true, tx.beforeDecision("commit"))
	if err != nil {
		return err
	}
	defer release()
	return tx.commitLocked(finalization, &dropped)
}
func (tx *TxContext) commitLocked(finalization *nativeFinalization, dropped *[]*table) (err error) {
	finalization.require(tx.transactionState)
	if tx.State == TxCommitted {
		return nil
	}
	var acceptedDescriptions *nativeFinalization
	defer func() {
		if tx.State == TxCommitted {
			defer tx.releaseSchemaAuthority()
			for _, db := range tx.schemaWriters(true) {
				db.schemaExportPending.Store(true)
				if commitOutcomeUnknown(err) {
					db.schemaRecoveryRequired.Store(true)
				}
			}
			tx.retireSchemaDrops()
			if acceptedDescriptions != nil {
				tx.acceptSchemaDescriptions(acceptedDescriptions)
			}
			if err == nil {
				err = tx.exportCommittedSchemas()
				if err == nil {
					*dropped = tx.exportedSchemaDrops()
					tx.finishSchemaEngineChanges()
				}
			}
		}
	}()
	func() {
		prepared := false
		defer func() {
			if !prepared && tx.State == TxActive && !tx.decisionStarted {
				tx.rollbackLocked()
			}
		}()
		if !tx.decisionStarted {
			tx.refreshSchemaAuthorities()
			tx.prepareSchemaCommit(finalization)
		}
		prepared = true
	}()
	tables := tx.contributionMutationTables()
	for _, table := range tables {
		defer table.endContributionMutation()
	}
	// An observer can rebuild an old committed cache while ACID rows are
	// staged. Re-publish dependency invalidation after visibility changes and
	// before returning COMMIT, once per touched table, never inside row loops.
	defer func() {
		if tx.Mode == TxACID && tx.State == TxCommitted {
			for _, table := range tables {
				invalidateDependentCaches(table, false)
			}
		}
	}()
	if tx.Mode == TxACID && len(tx.remoteParticipantOwners()) != 0 {
		if tx.coordinator == nil {
			if err := tx.commitDistributedACID(); err != nil {
				return err
			}
			acceptedDescriptions = finalization
			return nil
		}
	}
	if tx.Mode != TxCursorStability {
		if err := tx.finishRemoteParticipants("commit"); err != nil {
			return err
		}
	}
	switch tx.Mode {
	case TxCursorStability:
		tx.mu.Lock()
		trackedShards := tx.trackedShardSetLocked()
		var propagationErr error
		for shard, st := range tx.shardTransactions() {
			// Forwarded UPDATE/DELETE invokes the successor directly, without a
			// mapper whose Close registers its WAL. Commit owns the complete native
			// overlay directory, including those successor generations.
			tx.RegisterTouchedShard(shard)
			st.mu.Lock()
			shard.mu.Lock()
			propagationErr = persistenceCall(func() {
				for _, recid := range st.DeletedRecids {
					shard.rollbackProtected.Set(uint(recid), false)
					shard.syncNextVisibilityLocked(recid, trackedShards, tx, true, tx.writeHeld)
				}
			})
			shard.mu.Unlock()
			st.mu.Unlock()
			if propagationErr != nil {
				break
			}
		}
		tx.mu.Unlock()
		if propagationErr != nil {
			tx.rollbackCursorStability(false)
			return propagationErr
		}
		if err := tx.SyncTouchedShards(); err != nil {
			if commitOutcomeUnknown(err) {
				tx.finishCursorStabilityCommit()
			} else {
				tx.rollbackCursorStability(false)
			}
			return err
		}
		tx.finishCursorStabilityCommit()
		acceptedDescriptions = finalization
	case TxACID:
		if err := tx.commitACID(); err != nil {
			return err
		}
		acceptedDescriptions = finalization
	}
	return nil
}

// commitACID locks touched shards in deterministic order, validates,
// and applies overlay masks to global state.
func (tx *TxContext) commitACID() error {
	if err := tx.prepareSerializable(); err != nil {
		tx.rollbackACID()
		return err
	}
	tx.mu.Lock()
	directory := tx.shardTransactions()
	shards := make([]*storageShard, 0, len(directory))
	trackedShards := make(map[*storageShard]struct{}, len(directory))
	for s := range directory {
		shards = append(shards, s)
		trackedShards[s] = struct{}{}
	}
	tx.mu.Unlock()

	// Deterministic lock ordering prevents deadlocks.
	hybridsort.Slice(shards, func(i, j int) bool {
		return shards[i].uuid.String() < shards[j].uuid.String()
	})
	heldByCaller := make(map[*storageShard]uint32, len(shards))
	for _, s := range shards {
		s.mu.Lock()
		heldByCaller[s] = 1
	}

	// Local and distributed preparation share the same OCC validator.
	if tx.prepared == nil {
		if err := validateACID(shards, directory, nil); err != nil {
			for _, shard := range shards {
				shard.mu.Unlock()
			}
			tx.rollbackACID()
			return err
		}
	}

	applyErr := persistenceCall(func() {
		if tx.prepared == nil {
			tx.writeACIDIntents(shards, directory)
		}
		// Native mutation callbacks (including INSERT's duplicate-key UPDATE)
		// need not construct a ShardMapReducer. Its Close is therefore not a
		// commit dependency: every ACID overlay participating in this commit
		// must join the WAL barrier, including update-only predecessor shards.
		// Register once per commit/shard, never in the mutation's row loop.
		for _, shard := range shards {
			tx.RegisterTouchedShard(shard)
		}
		// Apply DeleteMask → set global deletions + write log.
		for _, shard := range shards {
			st := directory[shard]
			// Direct native collision callbacks can stage UPDATEs without a
			// scan reducer's Close or a physical INSERT batch. The commit owner
			// already has their complete shard directory; register WAL durability
			// once per changed shard before publishing visibility records.
			if len(st.DeleteRecids) != 0 || len(st.UndeleteRecids) != 0 {
				tx.RegisterTouchedShard(shard)
			}
			for _, recid := range st.DeleteRecids {
				if !st.DeleteMask.Get(uint(recid)) {
					continue
				}
				shard.deletions.Set(uint(recid), true)
				shard.syncNextVisibilityLocked(recid, trackedShards, tx, true, heldByCaller)
			}
		}
		// Apply UndeleteMask → clear global deletions (make staged rows visible).
		for _, shard := range shards {
			st := directory[shard]
			for _, change := range st.UndeleteRecids {
				recid := change.recid
				shard.rollbackProtected.Set(uint(recid), false)
				if !st.UndeleteMask.Get(uint(recid)) {
					shard.syncNextVisibilityLocked(recid, trackedShards, tx, true, heldByCaller)
					continue // un-staged (row overwritten/deleted in same tx)
				}
				shard.deletions.Set(uint(recid), false)
				shard.syncNextVisibilityLocked(recid, trackedShards, tx, true, heldByCaller)
			}
		}
	})
	if applyErr != nil {
		if tx.commitDecided {
			for _, shard := range shards {
				shard.mu.Unlock()
			}
			return markCommitOutcomeUnknown(applyErr)
		}
		tx.abortACIDCommit(shards, trackedShards, heldByCaller)
		return applyErr
	}

	// Keep every touched shard locked until the commit authority is durable.
	// Readers can therefore observe neither a pre-sync transaction nor a state
	// that crash recovery would still discard.
	if err := tx.SyncTouchedShards(); err != nil {
		if commitOutcomeUnknown(err) || tx.commitDecided {
			atomic.AddUint64(&GlobalCommitEpoch, 1)
			for _, shard := range shards {
				shard.mu.Unlock()
			}
			tx.finishRepartitionActions(true)
			tx.mu.Lock()
			tx.releaseActiveTransactionsLocked()
			tx.State = TxCommitted
			tx.shards.Store(nil)
			tx.mu.Unlock()
			tx.releasePreparation()
			return markCommitOutcomeUnknown(err)
		}
		tx.abortACIDCommit(shards, trackedShards, heldByCaller)
		return err
	}
	atomic.AddUint64(&GlobalCommitEpoch, 1)

	for _, s := range shards {
		s.mu.Unlock()
	}

	tx.finishRepartitionActions(true)
	tx.mu.Lock()
	tx.releaseActiveTransactionsLocked()
	tx.State = TxCommitted
	tx.shards.Store(nil)
	tx.mu.Unlock()

	tx.releasePreparation()
	return nil
}

// abortACIDCommit restores visibility after a definite pre-authority failure.
// Every shard in shards must be write-locked by the caller.
func (tx *TxContext) abortACIDCommit(shards []*storageShard, trackedShards map[*storageShard]struct{}, heldByCaller map[*storageShard]uint32) {
	directory := tx.shardTransactions()
	for _, shard := range shards {
		st := directory[shard]
		for _, recid := range st.DeleteRecids {
			if st.DeleteMask.Get(uint(recid)) {
				shard.deletions.Set(uint(recid), false)
				shard.syncNextVisibilityLocked(recid, trackedShards, tx, false, heldByCaller)
			}
		}
		for _, change := range st.UndeleteRecids {
			recid := change.recid
			shard.rollbackProtected.Set(uint(recid), false)
			if st.UndeleteMask.Get(uint(recid)) {
				shard.deletions.Set(uint(recid), true)
			}
			shard.syncNextVisibilityLocked(recid, trackedShards, tx, false, heldByCaller)
		}
	}
	for _, shard := range shards {
		shard.mu.Unlock()
	}
	tx.finishRepartitionActions(false)
	tx.mu.Lock()
	tx.releaseActiveTransactionsLocked()
	tx.State = TxAborted
	tx.shards.Store(nil)
	tx.mu.Unlock()
	tx.releaseTouchedShards()

	// The row decision is definitely aborted and no shard mutex remains held.
	// Complete the same original schema/preparation ownership as rollback;
	// uncertain or accepted decisions never reach this branch. Keep schema
	// release after successful undo so a failed restore retains its journal.
	tx.releasePreparation()
	tx.restoreSchemas(0)
	tx.releaseSchemas()
}

func (tx *TxContext) finishCursorStabilityCommit() {
	tx.finishRepartitionActions(true)
	tx.mu.Lock()
	tx.releaseActiveTransactionsLocked()
	tx.State = TxCommitted
	tx.shards.Store(nil)
	tx.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Rollback
// ---------------------------------------------------------------------------

// Rollback undoes the transaction.
func (tx *TxContext) Rollback() {
	if err := tx.withMutationDecision("ROLLBACK", func(decision *TxContext, finalization *nativeFinalization) error {
		decision.rollback()
		return nil
	}); err != nil {
		panic(err)
	}
}

func (tx *TxContext) rollback() {
	tx.beginResourceDecision()
	defer func() {
		if cleanup := tx.finishResourceCommit(nil); cleanup != nil {
			panic(cleanup)
		}
	}()
	release, err := tx.lockDecision(context.Background(), true, tx.beforeDecision("rollback"))
	if err != nil {
		panic(err)
	}
	defer func() {
		release()
		if tx.State == TxAborted {
			tx.retireCatalogSavepoint(0, 0)
		}
	}()
	tx.rollbackLocked()
}
func (tx *TxContext) rollbackLocked() {
	if tx.decisionStarted {
		panic("transaction commit outcome is unknown; retry COMMIT")
	}
	defer tx.releasePreparation()
	tx.releasePreparation()
	if tx.Mode != TxCursorStability {
		if err := tx.finishRemoteParticipants("rollback"); err != nil {
			panic(err)
		}
	}
	tables := tx.contributionMutationTables()
	for _, table := range tables {
		defer table.endContributionMutation()
	}
	// A cache read inside the transaction may retain its uncommitted view.
	// Both native visibility modes must discard it after restoring source rows.
	defer func() {
		for _, table := range tables {
			invalidateDependentCaches(table, true)
		}
	}()
	switch tx.Mode {
	case TxCursorStability:
		tx.rollbackCursorStability(true)
	case TxACID:
		tx.rollbackACID()
	}
}

// restoreCursorStabilityShard requires the transaction decision/undo owner.
// Each phase touches only one shard at a time, retaining normal forwarding.
// The caller orders the phases across the complete native journal directory.
func (tx *TxContext) restoreCursorStabilityShard(shard *storageShard, st *storageShardTransaction, lens shardSavepoint, tracked map[*storageShard]struct{}, persist, inserts bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if lens.InsertLen < 0 || lens.InsertLen > len(st.InsertRecids) || lens.DeletedLen < 0 || lens.DeletedLen > len(st.DeletedRecids) {
		panic("invalid native cursor-stability savepoint boundary")
	}
	if !inserts {
		for i := len(st.DeletedRecids) - 1; i >= lens.DeletedLen; i-- {
			recid := st.DeletedRecids[i]
			func() {
				shard.mu.Lock()
				defer shard.mu.Unlock()
				shard.deletions.Set(uint(recid), false)
				if persist {
					shard.logVisibilityChangeLocked(recid, false, tx.durableID())
				}
				shard.rollbackProtected.Set(uint(recid), false)
				setOwnedVisibilityBit(&st.DeletedMask, uint(recid), false)
				tx.forwardVisibilityLocked(shard, recid)
				shard.syncNextVisibilityLocked(recid, tracked, tx, persist, tx.writeHeld)
			}()
		}
		return
	}
	for i := len(st.InsertRecids) - 1; i >= lens.InsertLen; i-- {
		recid := st.InsertRecids[i]
		func() {
			shard.mu.Lock()
			defer shard.mu.Unlock()
			shard.deletions.Set(uint(recid), true)
			if persist && shard.logfile != nil {
				shard.writeRecoveryEntry(LogEntryDelete{idx: recid, txID: tx.durableID()})
			}
			shard.syncNextVisibilityLocked(recid, tracked, tx, persist, tx.writeHeld)
			setOwnedVisibilityBit(&st.InsertMask, uint(recid), false)
		}()
	}
}

// Restore deleted rows BEFORE hiding inserted versions across all generations.
// A source INSERT may enter a checkpoint as a copied row and later acquire only
// a successor DELETE journal entry. Per-shard undo in map order could otherwise
// restore that intermediate version after the source's insert undo hid it.
// Keep every journal suffix until both phases and every required WAL barrier
// succeed, so a failed append/flush retains the complete retry boundary.
// Caller owns tx.mu and the native transaction decision/undo owner.
func (tx *TxContext) restoreCursorStability(saved map[uuid.UUID]shardSavepoint, tracked map[*storageShard]struct{}, persist bool) {
	directory := tx.shardTransactions()
	for _, inserts := range []bool{false, true} {
		for shard, st := range directory {
			tx.restoreCursorStabilityShard(shard, st, saved[shard.uuid], tracked, persist, inserts)
		}
	}
	if persist {
		for shard := range directory {
			if shard.t.PersistencyMode == Safe && shard.logfile != nil {
				shard.logfile.Flush(true)
			}
		}
	}
	for shard, st := range directory {
		st.mu.Lock()
		lens := saved[shard.uuid]
		st.DeletedRecids = st.DeletedRecids[:lens.DeletedLen]
		st.InsertRecids = st.InsertRecids[:lens.InsertLen]
		st.mu.Unlock()
	}
}

func (tx *TxContext) rollbackCursorStability(persist bool) {
	defer tx.releaseSchemas()
	defer tx.restoreSchemas(0)
	tx.mu.Lock()
	defer tx.mu.Unlock()
	trackedShards := tx.trackedShardSetLocked()
	tx.restoreCursorStability(nil, trackedShards, persist)
	tx.repartitionDeletes = nil
	tx.releaseActiveTransactionsLocked()
	tx.State = TxAborted
	tx.shards.Store(nil)
	tx.releaseTouchedShards()
}

// rollbackACID discards overlay masks. Staged rows that were globally hidden
// remain as garbage (collected by the next GC/compaction pass).
func (tx *TxContext) rollbackACID() {
	defer tx.releaseSchemas()
	defer tx.restoreSchemas(0)
	tx.mu.Lock()
	trackedShards := tx.trackedShardSetLocked()
	for shard, st := range tx.shardTransactions() {
		st.mu.Lock()
		shard.mu.Lock()
		for _, change := range st.UndeleteRecids {
			recid := change.recid
			shard.rollbackProtected.Set(uint(recid), false)
			shard.syncNextVisibilityLocked(recid, trackedShards, tx, false, tx.writeHeld)
		}
		shard.mu.Unlock()
		st.mu.Unlock()
	}
	tx.repartitionDeletes = nil
	tx.releaseActiveTransactionsLocked()
	tx.State = TxAborted
	tx.shards.Store(nil)
	tx.mu.Unlock()
	tx.releaseTouchedShards()
}

// SessionStateFromTx returns the SessionState from the given tx, falling back
// to nil when no explicit transaction belongs to the operation.
func SessionStateFromTx(tx *TxContext) *scm.SessionState {
	if tx == nil {
		return nil
	}
	return tx.SessionState
}

// querySeqFromTx returns the active request identity used by cancellation
// and lock waiters. Statement-local cache scopes use statementGeneration.
func querySeqFromTx(tx *TxContext) uint64 {
	if tx == nil {
		return 0
	}
	return tx.querySeq.Load()
}

// WithAutocommit executes fn inside an implicit TxCursorStability transaction
// if no explicit transaction is already active in session, and commits it
// afterwards. If an explicit transaction is active (session["transaction"] != nil),
// fn is executed as-is without any wrapping.
//
// On panic inside fn the auto-commit transaction is rolled back and the panic
// is re-raised so the caller's error handler still fires. This guarantees that
// every SQL statement executed via the HTTP or MySQL frontend runs inside a
// transaction, enabling a single fsync per statement instead of one per write.
func transactionForSession(session scm.Scmer) *TxContext {
	sessionFn := session.Func()
	if value := sessionFn(scm.NewString("__memcp_tx")); !value.IsNil() {
		if tx, ok := value.Any().(*TxContext); ok {
			return tx
		}
	}
	tx := NewTxContext(TxCursorStability)
	tx.Session = session
	tx.State = TxCommitted
	tx.closeResources()
	sessionFn(scm.NewString("__memcp_tx"), scm.NewAny(tx))
	return tx
}

// WithAutocommit runs a SQL statement with the session's reusable TxContext.
// Query identity and cancellation belong to the transaction only while fn is
// running; an explicit transaction remains parked after the statement ends.
func WithAutocommit(session scm.Scmer, ss *scm.SessionState, querySeq uint64, query string, fn scm.Scmer, policy scm.Scmer) scm.Scmer {
	tx := transactionForSession(session)
	tx.queryMu.Lock()
	defer tx.queryMu.Unlock()
	tx.beginQuery(ss, querySeq, query)
	defer tx.endQuery(querySeq)
	// Preserve the preexisting single-statement compatibility exception.
	// New request executors supply a parsed, generic recovery capability.
	return runAutocommitStatement(tx, session, strings.EqualFold(strings.TrimSpace(query), "ROLLBACK"), TxCursorStability, fn, policy)
}
func runAutocommitStatement(tx *TxContext, session scm.Scmer, recovery bool, implicitMode TxMode, fn scm.Scmer, policies ...scm.Scmer) scm.Scmer {
	var policy scm.Scmer
	if len(policies) != 0 {
		policy = policies[0]
	}
	defer func() {
		tx.finalizationMu.Lock()
		defer tx.finalizationMu.Unlock()
		tx.finishResourceDecision()
	}()
	if !recovery || !tx.replicationActive {
		replicationEnter(tx, session)
	}
	defer func() {
		if tx.replicationActive && (tx.State != TxActive || session.Func()(scm.NewString("transaction")).IsNil()) {
			replicationLeave(tx)
		}
	}()
	sessionFn := session.Func()
	txValue := scm.NewAny(tx)
	explicit := !sessionFn(scm.NewString("transaction")).IsNil()
	if explicit && tx.State != TxActive && !recovery {
		panic("transaction is aborted; ROLLBACK required")
	}

	if !explicit {
		tx.reset(implicitMode)
		tx.autoCommit = true
		tx.Session = session
	}

	trackedState := tx.transactionState
	if !policy.IsNil() {
		trackedState.statementMutationEntered.Store(false)
		trackedState.failureTracking.Store(true)
		defer trackedState.failureTracking.Store(false)
	}
	statementTransactionID := tx.ID
	statementGeneration := tx.statementGeneration.Load()
	var result scm.Scmer
	var panicVal any
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicVal = r
				// the stack is lost once we re-panic panicVal below (it gets
				// re-wrapped by the Scheme error layer), so log it here while
				// we still have the original panic's stack trace.
				scm.PrintError(r)
			}
		}()
		result = scm.Apply(fn, txValue)
	}()

	if panicVal != nil {
		drainFailed := false
		if !policy.IsNil() {
			// Drain query work as well as the checked native producer before a
			// language policy observes its completion. Deferred retirement is idempotent.
			func() {
				defer func() {
					if failure := recover(); failure != nil {
						drainFailed = true
						panicVal = failure
					}
				}()
				tx.endStatement()
			}()
		}
		var admission *rollbackOnlyViolation
		if failure, ok := panicVal.(error); ok && explicit && !drainFailed && tx.rollbackOnly.Load() && errors.As(failure, &admission) && !nativeFailurePolicyExcluded(panicVal) {
			panic(panicVal)
		}
		clearMarker := false
		if explicit && !policy.IsNil() && !drainFailed {
			var preserve bool
			var policyFailure any
			func() {
				defer func() { policyFailure = recover() }()
				preserve, clearMarker = tx.chooseFailureDisposition(policy, statementTransactionID, statementGeneration, panicVal)
			}()
			if policyFailure != nil {
				panicVal = policyFailure
			}
			if preserve {
				panic(panicVal)
			}
		}
		if tx.State == TxActive && !tx.decisionStarted {
			tx.mu.Lock()
			checkedUndo := tx.checkedMutation != nil
			tx.mu.Unlock()
			if _, persistenceFailure := panicVal.(*PersistenceFailure); persistenceFailure && !checkedUndo {
				if tx.Mode == TxCursorStability {
					tx.rollbackCursorStability(false)
				} else {
					tx.rollbackACID()
				}
			} else {
				tx.Rollback()
			}
		}
		if clearMarker && tx.State == TxAborted && !tx.decisionPending() {
			sessionFn(scm.NewString("transaction"), scm.NewNil())
		}
		panic(panicVal)
	}

	// BEGIN installs the explicit marker while fn is running. Re-read it here
	// so the BEGIN statement itself does not immediately autocommit the newly
	// created transaction.
	if !sessionFn(scm.NewString("transaction")).IsNil() {
		return result
	}
	// An explicit control statement may already have completed the native
	// decision. Its request wrapper must not commit an already rolled-back owner.
	if tx.State != TxActive && !tx.decisionPending() {
		return result
	}

	if err := tx.Commit(); err != nil {
		func() {
			tx.finalizationMu.Lock()
			defer tx.finalizationMu.Unlock()
			if tx.decisionPending() {
				sessionFn(scm.NewString("transaction"), scm.NewBool(true))
			}
		}()
		panic(fmt.Errorf("autocommit failed: %w", err))
	}
	return result
}

// Native strategy names carry a frontend decision, never SQL syntax. The same
// decoder serves the request default and an explicit per-statement override.
func implicitStatementMode(strategy string) TxMode {
	switch strategy {
	case "cursor-stability":
		return TxCursorStability
	case "acid":
		return TxACID
	default:
		panic("unsupported implicit transaction strategy")
	}
}

// WithQueryRequest owns cancellation/process-list state for a complete request.
// fn receives a sequential executor (text, recovery, body[, failure policy,
// implicit strategy]). An absent override retains the request default. Recovery
// is a trusted frontend capability derived from its parsed control statement,
// never a SQL keyword interpreted here. implicitMode selects only the reset of
// implicit statements; an explicit transaction retains its existing owner and
// mode. Native transaction records are reused.
func WithQueryRequest(session scm.Scmer, ss *scm.SessionState, querySeq uint64, query string, implicitMode TxMode, fn scm.Scmer) scm.Scmer {
	if implicitMode != TxCursorStability && implicitMode != TxACID {
		panic("unsupported implicit transaction strategy")
	}
	tx := transactionForSession(session)
	tx.queryMu.Lock()
	defer tx.queryMu.Unlock()
	func() {
		tx.bindingMu.Lock()
		defer tx.bindingMu.Unlock()
		if tx.bindingAttempt != nil {
			panic(newNativeMutationBusyError(tx.bindingAttempt.state, "request entry"))
		}
		tx.SessionState = ss
		tx.querySeq.Store(querySeq)
		info := &query
		tx.queryInfo.Store(info)
		if ss != nil {
			ss.SetQueryInfoPointer(querySeq, info)
		}
	}()
	var live, executing atomic.Bool
	live.Store(true)
	defer live.Store(false)
	defer tx.endQuery(querySeq)
	statement := scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		if !live.Load() || !executing.CompareAndSwap(false, true) {
			panic("statement executor is outside its request or already executing")
		}
		defer executing.Store(false)
		if ss != nil {
			if ss.IsKilledSeq(querySeq) {
				panic(context.Canceled)
			}
			if ctx := ss.QueryContext(querySeq); ctx != nil && ctx.Err() != nil {
				panic(ctx.Err())
			}
		}
		tx.beginQuery(ss, querySeq, a[0].String())
		defer tx.endStatement()
		if len(a) < 3 || len(a) > 5 {
			panic("statement executor requires text, recovery, body, optional failure policy and implicit strategy")
		}
		var policy scm.Scmer
		if len(a) >= 4 {
			policy = a[3]
		}
		mode := implicitMode
		if len(a) == 5 && !a[4].IsNil() {
			if !a[4].IsString() {
				panic("unsupported implicit transaction strategy")
			}
			mode = implicitStatementMode(a[4].String())
		}
		return runAutocommitStatement(tx, session, a[1].Bool(), mode, a[2], policy)
	})
	return scm.Apply(fn, statement)
}

// checkQueryCancellation is the existing tx_check request boundary. Call it
// before an operator starts work, never inside a row loop.
func (tx *TxContext) checkQueryCancellation() {
	if tx == nil {
		return
	}
	ss, seq := tx.QuerySessionState()
	if ss == nil || seq == 0 {
		return
	}
	if ss.IsKilledSeq(seq) {
		panic(context.Canceled)
	}
	if ctx := ss.QueryContext(seq); ctx != nil && ctx.Err() != nil {
		panic(ctx.Err())
	}
}

func txRequiresQueryLocalCache(tx *TxContext) bool {
	// Terminal owners have already closed their native resources. Recovery
	// controls can compile independently; admission still rejects ordinary work
	// while an explicit failed owner remains parked in the session.
	return tx != nil && tx.State == TxActive && (!tx.autoCommit || tx.Mode == TxACID || tx.SessionState.HasLocks() || tx.ownsSchemaDefinitions())
}

func initTransaction(en scm.Env) {
	initMutationBuiltins(&en)
	scm.Declare(&en, &scm.Declaration{Name: "row_lock", Fn: func(a ...scm.Scmer) scm.Scmer {
		tx := scmerToTxContext(a[0])
		tx.lockRow(recordRefFromScmer(a[1]), a[2].Bool())
		return scm.NewBool(true)
	}, Type: &scm.TypeDescriptor{Kind: "func", Description: "Exclusively reserve a local scan row until its implicit or explicit transaction completes", HasSideEffects: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "any", Label: "record_ref"}, {Kind: "bool", Label: "nowait"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	scm.Declare(&en, &scm.Declaration{Name: "tx_savepoint", Fn: func(a ...scm.Scmer) scm.Scmer {
		tx := scmerToTxContext(a[0])
		if tx == nil || tx.State != TxActive {
			panic("savepoint requires an active native transaction")
		}
		return scm.NewAny(tx.CreateSavepoint())
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}}, Return: &scm.TypeDescriptor{Kind: "any"}}})
	scm.Declare(&en, &scm.Declaration{Name: "tx_rollback_to_savepoint", Fn: func(a ...scm.Scmer) scm.Scmer {
		tx := scmerToTxContext(a[0])
		sp, ok := a[1].Any().(Savepoint)
		if tx == nil || tx.State != TxActive || !ok {
			panic("rollback requires native transaction and savepoint capabilities")
		}
		tx.RollbackToSavepoint(sp)
		return scm.NewBool(true)
	}, Type: &scm.TypeDescriptor{Kind: "func", HasSideEffects: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "transaction"}, {Kind: "any", Label: "savepoint"}}, Return: &scm.TypeDescriptor{Kind: "bool"}}})
	initTransactionResources(&en)
	initTransactionState(&en)
	initSerializableValidation(&en)
	scm.DeclareTitle("Transactions")
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_savepoint",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			if tx == nil || tx.State != TxActive {
				panic("savepoint requires an active transaction")
			}
			return scm.NewAny(tx.CreateSavepoint())
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "captures an opaque savepoint of the actual native transaction", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_rollback_to_savepoint",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			sp, ok := a[1].Any().(Savepoint)
			if !ok || tx == nil || tx.State != TxActive || sp.owner != tx.transactionState {
				panic("savepoint does not belong to the active transaction")
			}
			tx.RollbackToSavepoint(sp)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "restores a savepoint owned by this exact native transaction", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "any", Label: "savepoint"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_serial_scans",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scmerToTxContext(a[0]).withSerialScans(a[1])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "runs a callback without additional local shard workers on this execution owner", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}, {Kind: "func", Label: "body"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_query",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			if tx == nil {
				return scm.NewInt(0)
			}
			return scm.NewInt(int64(tx.statementGeneration.Load()))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the current statement-local cache generation of an active transaction",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "int"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_requires_query_local_cache",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			return scm.NewBool(txRequiresQueryLocalCache(scmerToTxContext(a[0])))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "reports whether physical planning must avoid persistent shared caches for the current transaction",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_check",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := scmerToTxContext(a[0])
			tx.checkQueryCancellation()
			if err := tx.validateSerializableReads(); err != nil {
				// Recovery admission is owned by the parsed statement boundary.
				// A completed native decision retains its failure for data reads,
				// but must not prevent that boundary's diagnostics/full rollback.
				tx.mu.Lock()
				terminal := (tx.State == TxAborted || tx.State == TxCommitted) && !tx.decisionPending()
				tx.mu.Unlock()
				if !terminal {
					panic(err)
				}
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "aborts when the transaction's current query was cancelled",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "bool"}},
	})
	scm.Declare(&en, &scm.Declaration{
		Name: "tx_connection_id",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			ss := SessionStateFromTx(scmerToTxContext(a[0]))
			if ss == nil {
				return scm.NewInt(0)
			}
			return scm.NewInt(int64(ss.ID))
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "returns the connection ID owning a transaction",
			Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "int"}},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "tx_begin",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := transactionForSession(a[0])
			if len(a) > 1 && !a[1].IsNil() {
				if current := scmerToTxContext(a[1]); current != nil {
					tx = current
				}
			}
			tx.beginSessionTransaction(a[0], TxCursorStability)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Begins a new cursor-stability transaction. Takes the session function as argument. Stores the transaction context in the session.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "func", Label: "session", Description: "the session function to store tx state in", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "key", Optional: true}, {Kind: "any", Label: "value", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}}, {Kind: "any", Label: "tx", Optional: true}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "tx_begin_acid",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			tx := transactionForSession(a[0])
			if len(a) > 1 && !a[1].IsNil() {
				if current := scmerToTxContext(a[1]); current != nil {
					tx = current
				}
			}
			tx.beginSessionTransaction(a[0], TxACID)
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Begins a new ACID private-overlay transaction with current committed reads and write-conflict validation. Takes the session function as argument.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "func", Label: "session", Description: "the session function to store tx state in", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "key", Optional: true}, {Kind: "any", Label: "value", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}}, {Kind: "any", Label: "tx", Optional: true}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "tx_commit",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			existingTx := scm.Apply(a[0], scm.NewString("__memcp_tx"))
			if tx, ok := existingTx.Any().(*TxContext); ok && tx != nil {
				tx.commitSessionTransaction(a[0])
			} else {
				scm.Apply(a[0], scm.NewString("transaction"), scm.NewNil())
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Commits the current transaction.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "func", Label: "session", Description: "the session function that holds tx state", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "key", Optional: true}, {Kind: "any", Label: "value", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "tx_rollback",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			existingTx := scm.Apply(a[0], scm.NewString("__memcp_tx"))
			if tx, ok := existingTx.Any().(*TxContext); ok && tx != nil {
				tx.rollbackSessionTransaction(a[0])
			} else {
				scm.Apply(a[0], scm.NewString("transaction"), scm.NewNil())
			}
			return scm.NewBool(true)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Rolls back the current transaction.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{{Kind: "func", Label: "session", Description: "the session function that holds tx state", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "key", Optional: true}, {Kind: "any", Label: "value", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}}},
			Return: &scm.TypeDescriptor{Kind: "bool"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "with_query_request",
		Fn: func(a ...scm.Scmer) scm.Scmer {
			if len(a) != 6 || !a[4].IsString() {
				panic("with_query_request requires session, state, sequence, query, implicit strategy and callback")
			}
			implicitMode := implicitStatementMode(a[4].String())
			var ss *scm.SessionState
			if !a[1].IsNil() {
				ss, _ = a[1].Any().(*scm.SessionState)
			}
			return WithQueryRequest(a[0], ss, uint64(a[2].Int()), a[3].String(), implicitMode, a[5])
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "owns one request while executing sequential statements with independent autocommit and cache lifetimes", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "func", Label: "session"}, {Kind: "any", Label: "session_state"},
				{Kind: "int", Label: "query_seq"}, {Kind: "string", Label: "query"},
				{Kind: "string", Label: "implicit_strategy", Description: "native strategy for implicit statements: acid or cursor-stability; explicit transactions retain their existing mode"},
				{Kind: "func", Label: "fn", Params: []*scm.TypeDescriptor{{Kind: "func", Label: "statement", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "text"}, {Kind: "bool", Label: "recovery"}, {Kind: "func", Label: "body", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "any"}}, {Kind: "func", Label: "failure_policy", Optional: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "failure"}, {Kind: "string", Label: "completion"}}, Return: &scm.TypeDescriptor{Kind: "string"}}, {Kind: "string", Label: "implicit_strategy", Optional: true, Description: "optional native implicit strategy for this statement; nil retains request default; explicit transactions retain their existing original"}}, Return: &scm.TypeDescriptor{Kind: "any"}}}, Return: &scm.TypeDescriptor{Kind: "any"}},
			}, Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})

	scm.Declare(&en, &scm.Declaration{
		Name: "with_autocommit",

		Fn: func(a ...scm.Scmer) scm.Scmer {
			var ss *scm.SessionState
			if !a[1].IsNil() {
				ss, _ = a[1].Any().(*scm.SessionState)
			}
			var policy scm.Scmer
			if len(a) > 5 {
				policy = a[5]
			}
			return WithAutocommit(a[0], ss, uint64(a[2].Int()), a[3].String(), a[4], policy)
		},
		Type: &scm.TypeDescriptor{Kind: "func", Description: "Executes fn inside an implicit TxCursorStability transaction if no explicit " +
			"transaction is active in session. Commits on success, rolls back on error, " +
			"and re-raises any panic so the caller's error handler still fires. " +
			"If an explicit transaction is active (session[\"transaction\"] != nil), " +
			"its original mode is retained. A nil failure policy aborts on failure and retains the explicit marker; " +
			"an optional frontend policy may select a disposition over actual native completion.", HasSideEffects: true,
			Params: []*scm.TypeDescriptor{
				{Kind: "func", Label: "session", Description: "the session function holding tx state", Params: []*scm.TypeDescriptor{{Kind: "string", Label: "key", Optional: true}, {Kind: "any", Label: "value", Optional: true}}, Return: &scm.TypeDescriptor{Kind: "any"}},
				{Kind: "any", Label: "session_state", Description: "owning process-list session"},
				{Kind: "int", Label: "query_seq", Description: "current query generation"},
				{Kind: "string", Label: "query", Description: "current SQL text"},
				{Kind: "func", Label: "fn", Description: "function called with the active transaction", Params: []*scm.TypeDescriptor{{Kind: "any", Label: "tx"}}, Return: &scm.TypeDescriptor{Kind: "any"}},
				{Kind: "func", Label: "failure_policy", Description: "optional explicit failure/completion disposition; omitted means native abort-with-marker", Optional: true, Params: []*scm.TypeDescriptor{{Kind: "any", Label: "failure"}, {Kind: "string", Label: "completion"}}, Return: &scm.TypeDescriptor{Kind: "string"}},
			},
			Return: &scm.TypeDescriptor{Kind: "any"},
		},
	})
}

// Visibility publication/undo is another mutation, independent of when DML
// staged its rows. Collect tables once per transaction boundary.
func (tx *TxContext) contributionMutationTables() []*table {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	seen := make(map[*table]bool)
	var tables []*table
	for shard := range tx.shardTransactions() {
		if !seen[shard.t] {
			seen[shard.t] = true
			shard.t.beginContributionMutation()
			tables = append(tables, shard.t)
		}
	}
	return tables
}
