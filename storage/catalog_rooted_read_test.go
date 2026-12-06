/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

type rootedReadBackend struct {
	PersistenceEngine
	columns, schemas atomic.Int64
	failSchema       int64
	schemaHook       func(int64)
	columnHook       func()
}

func (backend *rootedReadBackend) ReadColumn(shard, name string) io.ReadCloser {
	backend.columns.Add(1)
	if backend.columnHook != nil {
		backend.columnHook()
	}
	return backend.PersistenceEngine.ReadColumn(shard, name)
}

func (backend *rootedReadBackend) ReadSchema() []byte {
	count := backend.schemas.Add(1)
	if backend.schemaHook != nil {
		backend.schemaHook(count)
	}
	if backend.failSchema != 0 && count == backend.failSchema {
		panic("rooted read final anchor failure")
	}
	return backend.PersistenceEngine.ReadSchema()
}

func rootedReadProjection(source *database) *database {
	view := newDatabase()
	view.Name, view.persistence, view.srState = source.Name, source.persistence, COLD
	return view
}

func rootedReadTopologies() [catalogRelationCount]*tableShardTopology {
	var result [catalogRelationCount]*tableShardTopology
	for i, t := range systemSchemaTables {
		result[i] = t.activeTopology()
	}
	return result
}

func assertRootedReadTopologies(t *testing.T, before [catalogRelationCount]*tableShardTopology) {
	t.Helper()
	for i, target := range systemSchemaTables {
		if target.activeTopology() != before[i] {
			t.Fatal("private rooted projection published a global catalog topology")
		}
	}
}

func TestRootedCleanReadRetainsPrivateCodecAndWrappedNativeHome(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_clean_private", 0)
	source := target.schema
	home := catalogBackendDatabase()
	backend := &rootedReadBackend{PersistenceEngine: home.persistence}
	home.persistence = backend
	defer func() { home.persistence = backend.PersistenceEngine }()
	columns := catalogRelationColumns(catalogColumns)
	_, expected := catalogShardRecords(nil, source.catalog.live[catalogColumns], columns, nil)
	want := catalogFingerprint(catalogColumns, expected)
	anchor := append([]byte(nil), source.persistence.ReadSchema()...)
	global := rootedReadTopologies()
	pins := source.localCatalogPins.Load()
	owner := source.catalog.committed[catalogColumns]
	readers := owner.cacheReaders.Load()
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	for attempt := 0; attempt < 2; attempt++ {
		read := view.bootstrapCatalog(nil, nil)
		if read == nil {
			t.Fatal("fresh no-schema-envelope root did not enter the clean path")
		}
		func() {
			defer read.Close()
			if source.localCatalogPins.Load() != pins+1 || owner.cacheReaders.Load() <= readers ||
				view.catalog.live[catalogColumns] == owner || view.catalog.live[catalogColumns].coherence.Load() != nil ||
				view.srState != COLD || len(view.tables.GetAll()) != 0 || GetDatabase(source.Name) != source {
				t.Fatal("private codec source/lifetime/profile was replaced with a runtime or global owner")
			}
			if attempt == 0 && view.catalog.live[catalogColumns].state() != COLD {
				t.Fatal("private codec fixture did not retain a fresh disk decoder")
			}
			_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], columns, nil)
			if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != want || backend.columns.Load() == 0 {
				t.Fatal("wrapped native-home codec lost complete typed column records")
			}
			assertRootedReadTopologies(t, global)
			if !bytes.Equal(anchor, source.persistence.ReadSchema()) {
				t.Fatal("catalog read changed its accepted source anchor")
			}
		}()
		read.Close() // receipt owns exactly one terminal release
		if read.install(false) {
			t.Fatal("closed receipt retained an installation capability")
		}
		if source.localCatalogPins.Load() != pins || owner.cacheReaders.Load() != readers {
			t.Fatal("private rooted receipt leaked native namespace/generation retention")
		}
	}
	if view.srState != COLD || len(view.tables.GetAll()) != 0 {
		t.Fatal("a repeated rooted catalog read materialized runtime definitions")
	}
}

// These are real native WAL producer operations, not map/flag fixtures.
func writeRootedReadRecoveryRecord(t *testing.T, db *database, kind string) (string, string) {
	t.Helper()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	access := db.GetWrite(tx)
	defer access.Release()
	transaction, decision := tx.durableID(), uuid.NewString()
	if kind == "schema_prepare" {
		record := &catalogDecisionRecord{Format: 3, Kind: "prepare", Database: db.Name, Incarnation: db.incarnationID(),
			Transaction: transaction, Decision: decision, Installation: uuid.NewString(), Boot: walBootID, Version: db.catalogView().version + 1,
			Distributed: true, Sources: []catalogSourceDeclaration{{Name: "pending_rooted_routine", Definition: &ProcedureDescription{
				Name: "pending_rooted_routine", Language: "scheme", Source: "(lambda () 7)", Parameters: scm.NewSlice(nil)}}}}
		encoded := encodeCatalogDecision(record)
		if decoded, err := decodeCatalogDecision(encoded); err != nil || decoded == nil {
			t.Fatalf("invalid actual schema-recovery WAL fixture: %v", err)
		}
		db.initializeTransactionLog()
		db.transactionMu.Lock()
		defer db.transactionMu.Unlock()
		entry := LogEntryCommit{txID: encoded}
		db.transactionLog.Write(entry)
		db.transactionLog.Flush(true)
		if err := db.acceptDatabaseWALFrame(entry, db.committedTx, db.transactionGen); err != nil {
			t.Fatal(err)
		}
	} else {
		identity := catalogParticipantIdentity{Database: db.Name, Incarnation: db.incarnationID()}
		record := &catalogParticipantRecord{Version: 10, State: "prepare", Transaction: transaction, Authority: identity,
			Storage: db.persistence.StorageIdentity(), Decision: decision, Installation: uuid.NewString(), Boot: walBootID, Participant: identity}
		if _, err := decodeCatalogParticipant(record.encoded()); err != nil {
			t.Fatal(err)
		}
		if err := db.writeCatalogParticipant(record); err != nil {
			t.Fatal(err)
		}
		if kind != "prepare" {
			terminal := *record // accepted predecessor remains immutable
			terminal.State = kind
			if err := db.writeCatalogParticipant(&terminal); err != nil {
				t.Fatal(err)
			}
		}
	}
	return transaction, decision
}

func TestRootedCleanReadRefusesActualRecoveryWALAndRevalidatesLatePrepare(t *testing.T) {
	for _, profile := range []string{"prepare", "commit", "abort", "schema_prepare", "late_prepare"} {
		t.Run(profile, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_wal_"+profile, 0)
			source := target.schema
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			anchor := append([]byte(nil), source.persistence.ReadSchema()...)
			global := rootedReadTopologies()
			_, acceptedRows := catalogShardRecords(nil, source.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
			acceptedColumns := catalogFingerprint(catalogColumns, acceptedRows)
			kind := profile
			if kind == "late_prepare" {
				kind = "prepare"
			}
			var transaction, decision string
			if profile != "late_prepare" {
				transaction, decision = writeRootedReadRecoveryRecord(t, source, kind)
			}
			read, ready := view.prepareRootedCatalogRead(nil, nil)
			if ready != (profile == "late_prepare") {
				t.Fatal("actual native recovery inventory did not select the expected admission boundary")
			}
			defer read.Close()
			if profile == "late_prepare" {
				transaction, decision = writeRootedReadRecoveryRecord(t, source, kind)
			}
			installed := false
			if ready {
				installed = read.install(true)
			}
			read.Close()
			if installed || view.catalog.live[catalogColumns] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 {
				t.Fatal("nonempty actual recovery inventory was published as a clean checkpoint")
			}
			assertRootedReadTopologies(t, global)
			if !bytes.Equal(anchor, source.persistence.ReadSchema()) {
				t.Fatal("the observer changed the recovery source anchor")
			}
			source.transactionMu.RLock()
			if profile == "schema_prepare" {
				record := source.catalogDecisions[decision]
				if record == nil || record.Kind != "prepare" || record.Transaction != transaction {
					source.transactionMu.RUnlock()
					t.Fatal("reader lost or settled the actual schema decision")
				}
			} else if record := source.catalogParticipants[transaction]; record == nil || record.State != kind {
				source.transactionMu.RUnlock()
				t.Fatal("reader rewrote an actual participant decision")
			}
			source.transactionMu.RUnlock()
			// The known general recovery owner retains its unconsumed Once.
			// No D was accepted for the schema prepare; this must not adopt it.
			fallback := view.bootstrapCatalog(nil, nil)
			defer fallback.Close()
			if fallback != nil || view.srState == COLD || len(view.tables.GetAll()) != 1 || view.procedures.Get("pending_rooted_routine") != nil {
				t.Fatal("profile miss did not retain the actual existing runtime/recovery owner")
			}
			_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
			if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != acceptedColumns {
				t.Fatal("known recovery fallback changed complete accepted column rows")
			}
		})
	}
}

func TestRootedCleanReadUsesActualNativeSuccessorWithoutPrivateCellPublication(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_native_current", 0)
	source := target.schema
	r := replicaRecoveryFixture()
	r.schemaShards(source, r.id, true)
	old := replication.Swap(r)
	defer replication.Store(old)
	historical := append([]byte(nil), source.persistence.ReadSchema()...)
	target.CreateColumn(nil, "added", "INT", nil, nil)
	source.save(nil, nil)
	current := source.catalog.live[catalogColumns]
	global := rootedReadTopologies()
	r.mu.Lock()
	cells := len(r.cells)
	r.mu.Unlock()
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	read := view.bootstrapCatalog(nil, historical)
	if read == nil {
		t.Fatal("actual admitted current native root did not enter clean acquisition")
	}
	defer read.Close()
	if view.catalog.live[catalogColumns] != current || view.catalog.live[catalogColumns].home() != current.home() ||
		view.srState != COLD || len(view.tables.GetAll()) != 0 {
		t.Fatal("historical root did not retain actual native successor/home")
	}
	_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	if len(rows) != 3 {
		t.Fatal("native successor lost current full column population")
	}
	assertRootedReadTopologies(t, global)
	r.mu.Lock()
	unchanged := len(r.cells) == cells
	r.mu.Unlock()
	if !unchanged {
		t.Fatal("private projection installed a native cell")
	}
}

func TestRootedCleanReadMissingNativeRightsDoesNotCreateCells(t *testing.T) {
	for _, schemaReady := range []bool{false, true} {
		t.Run(fmt.Sprint(schemaReady), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_native_missing", 0)
			source := target.schema
			r := replicaRecoveryFixture()
			if schemaReady {
				r.obtain(mosiResource{Database: source.Name}, mosi.M, "", nil)
			}
			old := replication.Swap(r)
			defer replication.Store(old)
			r.mu.Lock()
			before := len(r.cells)
			r.mu.Unlock()
			global := rootedReadTopologies()
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			read, ready := view.prepareRootedCatalogRead(nil, nil)
			defer read.Close()
			if ready || view.catalog.live[0] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 {
				t.Fatal("missing native source grant was inferred from a root")
			}
			r.mu.Lock()
			after := len(r.cells)
			r.mu.Unlock()
			if after != before {
				t.Fatal("a private rooted read minted a native source cell")
			}
			assertRootedReadTopologies(t, global)
		})
	}
}

func TestRootedCleanReadPanicClosesEveryAcquiredSourcePrefix(t *testing.T) {
	for _, profile := range []string{"anchor_io", "consumer"} {
		t.Run(profile, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_panic_"+profile, 0)
			source := target.schema
			backend := &rootedReadBackend{PersistenceEngine: source.persistence}
			if profile == "anchor_io" {
				backend.failSchema = 1
			}
			source.persistence = backend
			defer func() { source.persistence = backend.PersistenceEngine }()
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			pins := source.localCatalogPins.Load()
			owner := source.catalog.committed[catalogColumns]
			readers := owner.cacheReaders.Load()
			global := rootedReadTopologies()
			var failure any
			func() {
				defer func() { failure = recover() }()
				read := view.bootstrapCatalog(nil, nil)
				defer read.Close()
				if read == nil {
					t.Fatal("clean fixture did not return its actual receipt")
				}
				panic("rooted read consumer failure")
			}()
			want := "rooted read consumer failure"
			if profile == "anchor_io" {
				want = "rooted read final anchor failure"
			}
			if failure != want || (view.catalog.live[0] != nil) != (profile == "consumer") ||
				source.localCatalogPins.Load() != pins || owner.cacheReaders.Load() != readers ||
				view.srState != COLD || len(view.tables.GetAll()) != 0 {
				t.Fatal("failed root/consumer did not unwind its actual retained input")
			}
			assertRootedReadTopologies(t, global)
			definition := source.definitionMu.TryLock()
			if definition {
				source.definitionMu.Unlock()
			}
			lifecycle := source.persistenceLifecycle.TryLock()
			if lifecycle {
				source.persistenceLifecycle.Unlock()
			}
			home := catalogBackendDatabase()
			physical := home.persistenceLifecycle.TryLock()
			if physical {
				home.persistenceLifecycle.Unlock()
			}
			publication := source.catalogPublicationMu.TryLock()
			if publication {
				source.catalogPublicationMu.Unlock()
			}
			schema := source.schemalock.TryLock()
			if schema {
				source.schemalock.Unlock()
			}
			catalog := source.catalogMu.TryLock()
			if catalog {
				source.catalogMu.Unlock()
			}
			private := view.catalogMu.TryLock()
			if private {
				view.catalogMu.Unlock()
			}
			if !definition || !lifecycle || !physical || !publication || !schema || !catalog || !private {
				t.Fatal("panic leaked actual source/publication/backend ownership")
			}
		})
	}
}

func TestRootedCleanReadRefusesStaleRootWithoutActualNativeSuccessor(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprint(registered), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_stale_document", 0)
			source := target.schema
			stale := append([]byte(nil), source.persistence.ReadSchema()...)
			target.CreateColumn(nil, "added", "INT", nil, nil)
			if bytes.Equal(stale, source.persistence.ReadSchema()) {
				t.Fatal("actual declaration did not change its accepted root document")
			}
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			if registered {
				databases.Set(source.Name, view)
				defer databases.Set(source.Name, source)
			}
			global := rootedReadTopologies()
			read, ready := view.prepareRootedCatalogRead(nil, stale)
			defer read.Close()
			if ready || view.catalog.live[0] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 {
				t.Fatal("stale UUID/revision document became a current rooted cut")
			}
			assertRootedReadTopologies(t, global)
		})
	}
}

func TestRootedCleanReadRevalidatesActualRootPublicationOwner(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_publication_changed", 0)
	source := target.schema
	// Construction can leave accepted COLUMN/TABLE WAL in the rooted base.
	// Settle through the real checkpoint before testing a same-byte save.
	source.save(nil, nil)
	columns := catalogRelationColumns(catalogColumns)
	_, expected := catalogShardRecords(nil, source.catalog.live[catalogColumns], columns, nil)
	want := catalogFingerprint(catalogColumns, expected)
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	read, ready := view.prepareRootedCatalogRead(nil, nil)
	if !ready {
		t.Fatal("initial actual clean source was not acquired")
	}
	defer read.Close()
	before := append([]byte(nil), source.persistence.ReadSchema()...)
	source.save(nil, nil) // SAME real checkpoint queue/generation, no injected epoch
	if source.catalog.generation <= read.generation || !bytes.Equal(before, source.persistence.ReadSchema()) {
		t.Fatal("no-op checkpoint fixture did not advance its real owner with identical bytes")
	}
	global := rootedReadTopologies() // retain legitimate independent publication
	installed := false
	installed = read.install(true)
	if installed || view.catalog.live[0] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 {
		t.Fatal("an obsolete actual root/queue receipt crossed final admission")
	}
	assertRootedReadTopologies(t, global)
	// The new real owner remains readable: refusal is tied to the obsolete
	// receipt, not an unconditional failure of finite acquisition.
	fresh, freshReady := view.prepareRootedCatalogRead(nil, nil)
	defer fresh.Close()
	if !freshReady || !fresh.install(true) {
		t.Fatal("current same-byte checkpoint owner was not reacquired")
	}
	_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], columns, nil)
	if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != want || view.srState != COLD || len(view.tables.GetAll()) != 0 {
		t.Fatal("current checkpoint changed full accepted columns or loaded runtime definitions")
	}
	assertRootedReadTopologies(t, global)
}

// A durable participant flush can fail before the existing producer updates its
// in-memory receipt. A cached transactionOnce is not an empty-WAL proof.
type rootedReadFlushFailure struct {
	PersistenceLogfile
	fired bool
}

func (log *rootedReadFlushFailure) Flush(durable bool) {
	log.PersistenceLogfile.Flush(durable)
	if !log.fired {
		log.fired = true
		panic(&PersistenceFailure{Backend: "test", Operation: "rooted.participant.flush", Err: fmt.Errorf("accepted participant flush failure")})
	}
}

func TestRootedCleanReadObservesActualWALBeforeCachedReceiptPublication(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_durable_prepare", 0)
	source := target.schema
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	identity := catalogParticipantIdentity{Database: source.Name, Incarnation: source.incarnationID()}
	record := &catalogParticipantRecord{Version: 10, State: "prepare", Transaction: tx.durableID(), Authority: identity,
		Storage: source.persistence.StorageIdentity(), Decision: uuid.NewString(), Installation: uuid.NewString(), Boot: walBootID, Participant: identity}
	if _, err := decodeCatalogParticipant(record.encoded()); err != nil {
		t.Fatal(err)
	}
	source.initializeTransactionLog()
	base := source.transactionLog
	fault := &rootedReadFlushFailure{PersistenceLogfile: base}
	var failure error
	func() {
		access := source.GetWrite(tx)
		defer access.Release()
		source.transactionLog = fault
		defer func() { source.transactionLog = base }()
		// The actual persistence boundary returns its recovered typed failure.
		// Do not discard that error and wait for a second panic outside it.
		failure = source.writeCatalogParticipant(record)
	}()
	source.transactionMu.RLock()
	cached := source.catalogParticipants[record.Transaction]
	source.transactionMu.RUnlock()
	problem, failed := failure.(*PersistenceFailure)
	if !failed || problem.Operation != "rooted.participant.flush" || !fault.fired || cached != nil {
		t.Fatal("actual WAL fault did not precede in-memory participant publication")
	}
	global := rootedReadTopologies()
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	read, ready := view.prepareRootedCatalogRead(nil, nil)
	defer read.Close()
	if ready || view.catalog.live[0] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 {
		t.Fatal("durable but uncached native prepare was inferred to be absent")
	}
	source.transactionMu.RLock()
	observed := source.catalogParticipants[record.Transaction]
	unchanged := observed != nil && observed.State == "prepare" && observed.Decision == record.Decision
	source.transactionMu.RUnlock()
	if !unchanged {
		t.Fatal("native WAL observation lost/settled its real pending receipt")
	}
	assertRootedReadTopologies(t, global)
}

func TestRootedCleanReadCancellationRetainsNoInputOrDecision(t *testing.T) {
	for _, afterPrepare := range []bool{false, true} {
		t.Run(fmt.Sprint(afterPrepare), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_cancelled", 0)
			source := target.schema
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			tx := NewTxContext(TxACID)
			defer tx.Rollback()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tx.invocationContext = ctx
			pins := source.localCatalogPins.Load()
			owner := source.catalog.committed[catalogColumns]
			readers := owner.cacheReaders.Load()
			global := rootedReadTopologies()
			if !afterPrepare {
				cancel()
			}
			var failure any
			func() {
				defer func() { failure = recover() }()
				if afterPrepare {
					read, ready := view.prepareRootedCatalogRead(tx, nil)
					if !ready {
						t.Fatal("actual input was not acquired before cancellation")
					}
					defer read.Close()
					cancel()
					_ = read.install(true)
				} else {
					read := view.bootstrapCatalog(tx, nil)
					defer read.Close()
				}
			}()
			if failure != context.Canceled || view.catalog.live[0] != nil || view.srState != COLD || len(view.tables.GetAll()) != 0 ||
				source.localCatalogPins.Load() != pins || owner.cacheReaders.Load() != readers || tx.State != TxActive || tx.decisionPending() {
				t.Fatal("cancelled input retained native rights or invented a transaction decision")
			}
			assertRootedReadTopologies(t, global)
		})
	}
}

// An actual final TryLock miss must leave the general callback available.
// Observe its real rooted topology attachment at the first native column read,
// before the ordinary loader can publish the completed runtime projection.
func TestRootedCleanReadFailedFinalLockPreservesGeneralBootstrap(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_failed_final_owner", 0)
	original := target.schema
	view := rootedReadProjection(original)
	defer view.closeTransactionLog()
	backend := &rootedReadBackend{PersistenceEngine: original.persistence}
	view.persistence = backend
	databases.Set(original.Name, view)
	defer databases.Set(original.Name, original)
	publishCatalogShards(original.Name, nil)
	publishCatalogDatabaseName(original.Name)
	defer publishCatalogShards(original.Name, &original.catalog.live)
	locked := false
	defer func() {
		if locked {
			view.catalogPublicationMu.Unlock()
		}
	}()
	backend.schemaHook = func(count int64) {
		if count == 1 {
			view.catalogPublicationMu.Lock() // after real clean capture/anchor I/O
			locked = true
		} else if locked {
			view.catalogPublicationMu.Unlock() // before actual fallback I/O completes
			locked = false
		}
	}
	home := catalogBackendDatabase()
	physical := &rootedReadBackend{PersistenceEngine: home.persistence}
	home.persistence = physical
	defer func() { home.persistence = physical.PersistenceEngine }()
	seen, attached := false, false
	physical.columnHook = func() {
		if seen {
			return
		}
		seen = true
		for _, shard := range systemSchemaTables[catalogColumns].activeTopology().shards {
			if shard != nil && shard.catalogOwner == original.Name {
				attached = true
			}
		}
	}
	read := view.bootstrapCatalog(nil, nil)
	defer read.Close()
	if read != nil || locked || backend.schemas.Load() < 2 || !seen || !attached ||
		view.srState != SHARED || len(view.tables.GetAll()) != 1 || !view.catalog.rootReady.Load() {
		t.Fatal("failed finite installation consumed the real general root-publication owner")
	}
	_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	_, expected := catalogShardRecords(nil, original.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != catalogFingerprint(catalogColumns, expected) {
		t.Fatal("general fallback lost full typed accepted declarations after a final lock miss")
	}
}

func TestRootedCleanReadAndActualGeneralInitializerSerialize(t *testing.T) {
	for _, finiteFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(finiteFirst), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "rooted_general_race", 0)
			source := target.schema
			view := rootedReadProjection(source)
			defer view.closeTransactionLog()
			backend := &rootedReadBackend{PersistenceEngine: source.persistence}
			view.persistence = backend // constructor-private, before retaining its lifetime
			read, ready := view.prepareRootedCatalogRead(nil, nil)
			if !ready {
				t.Fatal("actual clean input was not available before the competing owner")
			}
			defer read.Close()
			global := rootedReadTopologies()
			if finiteFirst && !read.install(true) {
				t.Fatal("finite publication could not precede the actual general owner")
			}
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan any, 1)
			var unblock sync.Once
			unblockWorker := func() { unblock.Do(func() { close(release) }) }
			backend.schemaHook = func(count int64) {
				if count == 1 {
					close(entered)
					<-release
				}
			}
			go func() {
				defer func() { done <- recover() }()
				view.ensureLoaded() // actual loadOnce/init/codec/recovery owner
			}()
			joined := false
			defer func() {
				unblockWorker() // release before joining or fixture cleanup
				if !joined {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("actual general initializer did not retire after release")
					}
				}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("actual general initializer did not reach its bounded I/O barrier")
			}
			late, lateReady := view.prepareRootedCatalogRead(nil, nil)
			late.Close()
			if lateReady || !view.schemaInitializing.Load() || read.install(true) {
				t.Fatal("finite publication crossed an actual in-flight initializer")
			}
			unblockWorker()
			select {
			case failure := <-done:
				joined = true
				if failure != nil {
					t.Fatalf("actual general initializer failed: %v", failure)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("finite receipt and general owner formed a publication wait cycle")
			}
			if view.srState != SHARED || view.schemaInitializing.Load() || len(view.tables.GetAll()) != 1 ||
				!view.catalog.rootReady.Load() || GetDatabase(source.Name) != source {
				t.Fatal("general owner lost its completed private/runtime publication")
			}
			_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
			_, expected := catalogShardRecords(nil, source.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
			if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != catalogFingerprint(catalogColumns, expected) {
				t.Fatal("simultaneous finite/general owners changed the full accepted row projection")
			}
			finished, finishedReady := view.prepareRootedCatalogRead(nil, nil)
			finished.Close()
			if finishedReady {
				t.Fatal("completed runtime load reentered the cold finite profile")
			}
			assertRootedReadTopologies(t, global)
		})
	}
}

// This uses the current real native import/forward producer. It deliberately
// does not assume that a current-layout anchor attests its successor's codec.
func TestRootedCleanReadDelegatesActualImportedUnknownCodec(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_import_unknown_codec", 0)
	source := target.schema
	_, rows := catalogShardRecords(nil, source.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	manager := replicaRecoveryFixture()
	manager.schemaShards(source, manager.id, true)
	func() {
		previous := replication.Swap(manager)
		defer replication.Store(previous)
		// schemaShards admits native shard cells, not the separate schema
		// resource. Obtain and release its real normal writer before reading.
		source.GetWrite(nil).Release()
		control := rootedReadProjection(source)
		defer control.closeTransactionLog()
		clean, ready := control.prepareRootedCatalogRead(nil, nil)
		defer clean.Close()
		if !ready || clean.shards[catalogColumns].catalogVersion != catalogFormatVersion {
			t.Fatal("actual native current-codec control was not admitted before import")
		}
		_, admitted := catalogShardRecords(nil, clean.shards[catalogColumns], catalogRelationColumns(catalogColumns), nil)
		if len(admitted) != 2 || catalogFingerprint(catalogColumns, admitted) != catalogFingerprint(catalogColumns, rows) {
			t.Fatal("actual current-codec input changed its full typed native column rows")
		}
	}()
	resource := source.catalog.live[catalogColumns].replicationResource()
	incoming := buildDiskShard(source, catalogColumns, rows, true)
	transfer := &replicaImport{header: mosiPacket{Resource: resource, Content: incoming.uuid.String()},
		engine: incoming.home().persistence, home: incoming.home()}
	if err := manager.finishImport(manager.id, transfer); err != nil {
		t.Fatal(err)
	}
	cell := manager.lookupCell(resource)
	if cell == nil || !cell.ownstate.Phase().Readable() {
		t.Fatal("real imported successor lost its original readable native route")
	}
	current := cell.publishedShard()
	if current == nil || current.uuid != incoming.uuid || current.catalogVersion != 0 ||
		current.catalogPrivate.Load() || readCatalogRoot(source.persistence.ReadSchema()).Version != catalogFormatVersion {
		t.Fatal("real import did not establish the current-root/unknown-successor-codec discriminator")
	}
	old := replication.Swap(manager)
	defer replication.Store(old)
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	read, ready := view.prepareRootedCatalogRead(nil, nil)
	read.Close()
	if ready || view.catalog.live[0] != nil || view.catalog.rootReady.Load() {
		t.Fatal("a readable native payload was promoted to a codec witness from anchor version alone")
	}
	// Stop at the actual general initializer's anchor read. This proves
	// delegation, not that the still-open legacy import decoder can recover.
	expected := fmt.Errorf("rooted unknown-codec general-owner boundary")
	backend := &rootedReadBackend{PersistenceEngine: source.persistence}
	backend.schemaHook = func(_ int64) { panic(expected) }
	view.persistence = backend
	var failure any
	func() {
		defer func() { failure = recover() }()
		fallback := view.bootstrapCatalog(nil, nil)
		defer fallback.Close()
	}()
	if failure != expected || backend.schemas.Load() != 1 || view.schemaInitializing.Load() ||
		view.catalog.live[0] != nil || view.catalog.rootReady.Load() || current.catalogVersion != 0 {
		t.Fatal("unsupported actual codec bypassed or changed the existing general load owner")
	}
}

func TestRootedCleanReadCurrentSourceInitializerReadiness(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_current_init_readiness", 0)
	original := target.schema
	_, expected := catalogShardRecords(nil, original.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	want := catalogFingerprint(catalogColumns, expected)
	view := rootedReadProjection(original)
	defer view.closeTransactionLog()
	backend := &rootedReadBackend{PersistenceEngine: original.persistence}
	view.persistence = backend // constructor-private, before namespace publication
	databases.Set(original.Name, view)
	defer func() {
		databases.Set(original.Name, original)
		publishCatalogShards(original.Name, &original.catalog.live)
	}()
	publishCatalogShards(original.Name, nil)
	publishCatalogDatabaseName(original.Name)
	read, ready := view.prepareRootedCatalogRead(nil, nil)
	if !ready || read.source != view {
		t.Fatal("actual registered cold source did not enter its explicit finite owner")
	}
	defer read.Close()
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan any, 1)
	var unblock sync.Once
	unblockWorker := func() { unblock.Do(func() { close(release) }) }
	backend.schemaHook = func(count int64) {
		if count == 2 { // first anchor read belonged to the already prepared receipt
			close(entered)
			<-release
		}
	}
	go func() {
		defer func() { done <- recover() }()
		view.ensureLoaded()
	}()
	joined := false
	defer func() {
		unblockWorker()
		if !joined {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("registered general initializer did not retire after its barrier release")
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("actual current initializer did not reach its ReadSchema boundary")
	}
	late, lateReady := view.prepareRootedCatalogRead(nil, nil)
	late.Close()
	if lateReady || read.install(true) || !view.schemaInitializing.Load() || view.Name != original.Name {
		t.Fatal("current-source finite readiness crossed actual initialization")
	}
	unblockWorker()
	select {
	case failure := <-done:
		joined = true
		if failure != nil {
			t.Fatalf("actual current initializer failed: %v", failure)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("actual current initializer and retained source formed a wait cycle")
	}
	finished, finishedReady := view.prepareRootedCatalogRead(nil, nil)
	finished.Close()
	if finishedReady || read.install(true) || view.srState != SHARED || view.schemaInitializing.Load() ||
		view.Name != original.Name || len(view.tables.GetAll()) != 1 {
		t.Fatal("completed actual current runtime load was mistaken for an unloaded clean source")
	}
	_, rows := catalogShardRecords(nil, view.catalog.live[catalogColumns], catalogRelationColumns(catalogColumns), nil)
	if len(rows) != 2 || catalogFingerprint(catalogColumns, rows) != want {
		t.Fatal("current initializer readiness changed full typed accepted metadata")
	}
}

func TestDatabaseDecodeRetainsAdmittedNamespaceIdentity(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_decode_identity", 0)
	document, err := target.schema.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprint(named), func(t *testing.T) {
			receiver := newDatabase()
			if named {
				receiver.Name = target.schema.Name // private constructor identity
			}
			if err := json.Unmarshal(document, receiver); err != nil {
				t.Fatal(err)
			}
			if receiver.Name != target.schema.Name || receiver.incarnationID() != target.schema.incarnationID() ||
				len(receiver.tables.GetAll()) != 1 || len(receiver.tables.Get(target.Name).Columns) != 2 {
				t.Fatal("matching/unnamed decoder lost the full source declaration contract")
			}
			before, err := json.Marshal(receiver)
			if err != nil {
				t.Fatal(err)
			}
			oldTables, oldProcedures := receiver.tables, receiver.procedures
			oldIdentity := receiver.incarnation.Load()
			var foreign map[string]any
			if err := json.Unmarshal(document, &foreign); err != nil {
				t.Fatal(err)
			}
			foreign["name"], foreign["incarnation"], foreign["catalog_version"] = "another_admitted_namespace", uuid.NewString(), float64(987)
			foreign["tables"] = map[string]any{}
			incoming, err := json.Marshal(foreign)
			if err != nil {
				t.Fatal(err)
			}
			err = json.Unmarshal(incoming, receiver)
			after, encodeErr := json.Marshal(receiver)
			if err == nil || err.Error() != "catalog document belongs to another database" || encodeErr != nil ||
				!bytes.Equal(before, after) || receiver.tables != oldTables || receiver.procedures != oldProcedures ||
				receiver.incarnation.Load() != oldIdentity || receiver.Name != target.schema.Name {
				t.Fatal("mismatched decoder mutated an already admitted namespace before refusal")
			}
		})
	}
}

func TestRootedCleanReadRejectsForeignNamedActualAnchor(t *testing.T) {
	target, engine := createDurabilityTestTable(t, "rooted_anchor_name", 0)
	source := target.schema
	name := source.Name
	original := append([]byte(nil), engine.ReadSchema()...)
	var document map[string]json.RawMessage
	if err := json.Unmarshal(original, &document); err != nil {
		t.Fatal(err)
	}
	document["name"] = json.RawMessage(`"foreign_rooted_anchor"`)
	foreign, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	engine.WriteSchema(foreign) // malformed persisted-owner fixture, not a DDL grant
	defer engine.WriteSchema(original)
	global := rootedReadTopologies()
	pins := source.localCatalogPins.Load()
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	var failure any
	func() {
		defer func() { failure = recover() }()
		read, _ := view.prepareRootedCatalogRead(nil, nil)
		defer read.Close()
	}()
	problem, refused := failure.(error)
	if !refused || problem.Error() != "catalog document belongs to another database" ||
		view.catalog.live[0] != nil || view.catalog.rootReady.Load() || source.Name != name ||
		GetDatabase(name) != source || source.localCatalogPins.Load() != pins || !bytes.Equal(engine.ReadSchema(), foreign) {
		t.Fatal("foreign document identity was relabelled or mutated by rooted metadata acquisition")
	}
	assertRootedReadTopologies(t, global)
}

func TestDatabaseDecodePreservesActualEmptyNamespaceOwner(t *testing.T) {
	receiver := newDatabase()
	empty := []byte(`{"name":"","tables":{}}`)
	if err := json.Unmarshal(empty, receiver); err != nil || receiver.Name != "" {
		t.Fatal("generic unnamed decoder lost its existing empty-document contract")
	}
	previous := databases.Set("", receiver) // genuine low-level namespace receipt
	defer func() {
		if previous == nil {
			databases.Remove("")
		} else {
			databases.Set("", previous)
		}
	}()
	if previous != nil {
		t.Fatal("empty-slot native fixture would replace another actual owner")
	}
	before, err := json.Marshal(receiver)
	if err != nil {
		t.Fatal(err)
	}
	oldTables, oldProcedures := receiver.tables, receiver.procedures
	err = json.Unmarshal([]byte(`{"name":"foreign_empty_owner","tables":{},"catalog_version":77}`), receiver)
	after, encodeErr := json.Marshal(receiver)
	if err == nil || err.Error() != "catalog document belongs to another database" || encodeErr != nil ||
		!bytes.Equal(before, after) || receiver.Name != "" || databases.ReadMap.Get("") != receiver ||
		receiver.tables != oldTables || receiver.procedures != oldProcedures {
		t.Fatal("empty actual namespace owner was mistaken for an unpublished constructor")
	}
	if err := json.Unmarshal(empty, receiver); err != nil || receiver.Name != "" {
		t.Fatal("matching empty name was not retained")
	}
}

type rootedReadLifecycleBackend struct {
	PersistenceEngine
	owner  *database
	calls  atomic.Int64
	unsafe atomic.Bool
}

func (backend *rootedReadLifecycleBackend) StorageIdentity() string {
	backend.calls.Add(1)
	if backend.owner.persistenceLifecycle.TryLock() {
		backend.unsafe.Store(true)
		backend.owner.persistenceLifecycle.Unlock()
	}
	return backend.PersistenceEngine.StorageIdentity()
}

func TestRootedCleanReadRetainsBackendsBeforeIdentityInspection(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "rooted_backend_lifetime", 0)
	source := target.schema
	backend := &rootedReadLifecycleBackend{PersistenceEngine: source.persistence, owner: source}
	source.persistenceLifecycle.Lock()
	source.persistence = backend
	source.persistenceLifecycle.Unlock()
	defer func() {
		source.persistenceLifecycle.Lock()
		source.persistence = backend.PersistenceEngine
		source.persistenceLifecycle.Unlock()
	}()
	view := rootedReadProjection(source)
	defer view.closeTransactionLog()
	projection := &rootedReadLifecycleBackend{PersistenceEngine: backend, owner: view}
	view.persistence = projection // unpublished constructor input
	blockedReady := false
	func() {
		source.persistenceLifecycle.Lock() // existing actual maintenance exclusion
		defer source.persistenceLifecycle.Unlock()
		blocked, ready := view.prepareRootedCatalogRead(nil, nil)
		defer blocked.Close()
		blockedReady = ready
	}()
	if blockedReady || backend.calls.Load() != 0 || projection.calls.Load() != 0 {
		t.Fatal("a rejected source inspected backend identity before retaining its lifetime")
	}
	home := catalogBackendDatabase()
	physical := &rootedReadLifecycleBackend{PersistenceEngine: home.persistence, owner: home}
	home.persistenceLifecycle.Lock()
	home.persistence = physical
	home.persistenceLifecycle.Unlock()
	defer func() {
		home.persistenceLifecycle.Lock()
		home.persistence = physical.PersistenceEngine
		home.persistenceLifecycle.Unlock()
	}()
	read, ready := view.prepareRootedCatalogRead(nil, nil)
	if !ready {
		t.Fatal("real source/view/physical-home retention did not admit the unchanged codec input")
	}
	defer read.Close()
	if !read.install(true) || !read.viewLifetime || backend.calls.Load() == 0 || projection.calls.Load() == 0 || physical.calls.Load() == 0 ||
		backend.unsafe.Load() || projection.unsafe.Load() || physical.unsafe.Load() {
		t.Fatal("backend identity inspection escaped an actual retained source/view/home lifetime")
	}
	read.Close()
	if read.viewLifetime {
		t.Fatal("closed receipt retained its private-view backend lifetime")
	}
	if !source.persistenceLifecycle.TryLock() {
		t.Fatal("source backend lifetime did not drain")
	}
	source.persistenceLifecycle.Unlock()
	if !view.persistenceLifecycle.TryLock() {
		t.Fatal("private view backend lifetime did not drain")
	}
	view.persistenceLifecycle.Unlock()
}
