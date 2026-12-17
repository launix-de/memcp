/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
	"github.com/launix-de/memcp/storage/mosi"
)

// Real declaration ownership, persistence prefix, handover and prepare owner.
// This helper does not synthesize a descriptor or assign a codec/home/version.
func liveCatalogPreparedTestCapture(t *testing.T, source *storageShard) (*replicaCell, *liveShardTransfer, error) {
	t.Helper()
	cluster := globalTestCluster(t, source.catalogOwner)
	cell := cluster.manager.declareShard(source, cluster.self.ID, true)
	err := liveCatalogTestPrepare(cluster.manager, cell)
	capture := cell.liveTransfer.Load()
	if capture != nil {
		t.Cleanup(func() { cell.liveTransfer.CompareAndSwap(capture, nil); capture.release() })
	}
	return cell, capture, err
}

func liveCatalogTestPrepare(manager *replicationManager, cell *replicaCell) error {
	resource := *cell.resource.Load()
	cell.sendMu.Lock()
	defer cell.sendMu.Unlock()
	release, err := replicaPersistenceRead(resource)
	if err != nil {
		return err
	}
	defer release()
	cell.acquire.Lock()
	defer cell.acquire.Unlock()
	handover, err := cell.ownstate.BeginHandover(context.Background(), cell.drainWrites, false)
	if err != nil {
		return err
	}
	defer handover.Release()
	_, err = manager.prepareResource(resource)
	return err
}

func liveCatalogTestWrite(t *testing.T, capture *liveShardTransfer) ([]byte, int) {
	t.Helper()
	var output bytes.Buffer
	if err := capture.write(&output); err != nil {
		t.Fatal(err)
	}
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(bufio.NewReader(bytes.NewReader(output.Bytes())), &stream); err != nil {
		t.Fatal(err)
	}
	if stream.Version != 4 || stream.Generations != len(capture.shards) {
		t.Fatal("actual catalog writer did not emit complete V4 generation count")
	}
	return output.Bytes(), stream.Generations
}

func liveCatalogTestRowsEqual(t *testing.T, source, received *storageShard) {
	t.Helper()
	relation, native := catalogResourceRelation(source.replicationResource())
	if !native {
		t.Fatal("row witness requires an actual native relation")
	}
	columns := catalogRelationColumns(relation)
	ids, want := catalogShardRecords(nil, source, columns, nil)
	gotIDs, got := catalogShardRecords(nil, received, columns, nil)
	if len(got) != len(want) || len(gotIDs) != len(ids) {
		t.Fatalf("complete native row cardinality changed: %d != %d", len(got), len(want))
	}
	for i := range want {
		if err := validateCatalogRowCells(source.catalogOwner, relation, got[i], -1); err != nil {
			t.Fatal(err)
		}
		if ids[i] != gotIDs[i] || catalogRowKey(catalogRelations[relation].columns(), got[i]) != catalogRowKey(catalogRelations[relation].columns(), want[i]) {
			t.Fatalf("complete native typed row/RecID changed at row %d", i)
		}
	}
}

// Install a genuinely different local System home using the same isolation
// contract as the static first-copy fixture. Restore exact native slots before
// t.TempDir deletion; neither receiver admission nor cleanup grants authority.
func liveCatalogTestReceiverHome(t *testing.T, tenant string) *database {
	t.Helper()
	original := databases.Get("system")
	systemSlots, tenantSlots := nativeCatalogTestPartitions("system"), nativeCatalogTestPartitions(tenant)
	home := newDatabase()
	home.Name = "system"
	home.persistence = (&FileFactory{Basepath: t.TempDir()}).CreateDatabase(home.Name)
	if original == nil || original.persistence.StorageIdentity() == home.persistence.StorageIdentity() {
		t.Fatal("receiver did not select a different actual physical backend")
	}
	t.Cleanup(func() {
		databases.Set("system", original)
		publishCatalogShards("system", nil)
		publishCatalogShards("system", &systemSlots)
		publishCatalogShards(tenant, nil)
		publishCatalogShards(tenant, &tenantSlots)
		if nativeCatalogTestPartitions("system") != systemSlots || nativeCatalogTestPartitions(tenant) != tenantSlots {
			t.Error("live fixture did not restore actual prior native topology")
		}
	})
	databases.Set("system", home)
	if catalogBackendDatabase() != home {
		t.Fatal("receiver home was not independently selected by production owner")
	}
	return home
}

func TestClusterLiveCatalogCurrentReceiptRoundtripsAndColdReloads(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-current", 2)
	source := buildDiskShard(target.schema, catalogTables, catalogRowsFromTable(target)[catalogTables], true)
	next := source.rebuild(true) // genuine raw generation producer, never a stamped codec
	if next == source || source.loadNext() != next {
		t.Fatal("actual raw rebuild did not create its Next generation")
	}
	if source == nil || source.catalogVersion != catalogFormatVersion {
		t.Fatal("actual constructor did not produce the current catalog format")
	}
	cell, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil || capture == nil {
		t.Fatal("actual LIVE preparation:", err)
	}
	if len(capture.accesses) != len(capture.shards) || len(capture.catalogInputs) != len(capture.shards) {
		t.Fatal("actual generation receipt/access coverage is incomplete")
	}
	for i, generation := range capture.shards {
		if capture.accesses[i].shard != generation || capture.catalogInputs[i].Content != generation.uuid.String() || capture.catalogInputs[i].Codec != generation.catalogVersion {
			t.Fatal("generation receipt did not come from its exact retained source")
		}
	}
	data, count := liveCatalogTestWrite(t, capture)
	if count != 2 {
		t.Fatal("actual current/Next source coverage is incomplete")
	}
	home := liveCatalogTestReceiverHome(t, target.schema.Name)
	reader := bufio.NewReader(bytes.NewReader(data))
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(reader, &stream); err != nil {
		t.Fatal(err)
	}
	packet := mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}
	for i := 0; i < count; i++ {
		incoming, header, err := decodeLiveGeneration(reader, source.t, packet, stream.Version, home)
		if err != nil {
			t.Fatal("actual private generation decoder:", err)
		}
		if incoming.catalogVersion != capture.shards[i].catalogVersion || incoming.catalogHome != home || !incoming.catalogPrivate.Load() || header.Overlays != 0 {
			t.Fatal("private receipt decode lost native format/home or unexpected overlay fixture")
		}
		incoming.setState(WRITE) // same payload-readiness step as the real installer
		liveCatalogTestRowsEqual(t, capture.shards[i], incoming)
		if incoming.main_count == 0 {
			t.Fatal("current/Next fixture must exercise actual persisted MAIN rows")
		}
		{
			// Real persisted column reader after a fresh private COLD constructor;
			// source/receiver delta remains in its exact live input, not a WAL claim.
			cold := loadDiskShard(target.schema, home, catalogTables, incoming.uuid, incoming.catalogVersion, true)
			ids := make([]uint32, incoming.main_count)
			for j := range ids {
				ids[j] = uint32(j)
			}
			access := cold.getRead(nil, shardReadOptions{snapshot: true})
			columns := catalogRelationColumns(catalogTables)
			got := catalogShardRecordValues(nil, cold, cold, columns, ids, cold.t.bindColumnInput(nil))
			want := catalogShardRecordValues(nil, incoming, incoming, columns, ids, incoming.t.bindColumnInput(nil))
			access.Release()
			if len(got) != len(want) {
				t.Fatal("cold MAIN reader changed complete row count")
			}
			for j := range got {
				if catalogRowKey(catalogRelations[catalogTables].columns(), got[j]) != catalogRowKey(catalogRelations[catalogTables].columns(), want[j]) {
					t.Fatal("cold MAIN reader lost typed format/Name binding")
				}
			}
			GlobalCache.Remove(cold)
		}
		GlobalCache.Remove(incoming)
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatal("actual decoded body left trailing bytes:", err)
	}
	if cell.current.Load() != source || cell.ownstate.Phase() != mosi.M {
		t.Fatal("private DATA decoding changed source publication/authority")
	}
}

func TestClusterLiveCatalogAuthenticTenantV1Receipt(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-tenant-v1", 1)
	root := catalogTenantBackendPredecessorFixture(t, target.schema)
	id, err := uuid.Parse(root.Shards[catalogRelations[catalogTables].name])
	if err != nil {
		t.Fatal(err)
	}
	source := loadDiskShard(target.schema, target.schema, catalogTables, id, root.Version, true)
	if source.catalogVersion != 1 || source.catalogHome != target.schema {
		t.Fatal("authentic historical producer lost its tenant format/home")
	}
	cell, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil || capture == nil {
		t.Fatal(err)
	}
	if len(capture.catalogHomes) != 1 || capture.catalogHomes[0] != target.schema || capture.catalogInputs[0].Codec != root.Version {
		t.Fatal("v1 receipt guessed System/current codec instead of actual old source")
	}
	data, count := liveCatalogTestWrite(t, capture)
	if count != 1 {
		t.Fatal("historical fixture unexpectedly includes other generations")
	}
	home := liveCatalogTestReceiverHome(t, target.schema.Name)
	reader := bufio.NewReader(bytes.NewReader(data))
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(reader, &stream); err != nil {
		t.Fatal(err)
	}
	incoming, _, err := decodeLiveGeneration(reader, source.t, mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}, stream.Version, home)
	if err != nil {
		t.Fatal(err)
	}
	incoming.setState(WRITE)
	if incoming.catalogVersion != root.Version || incoming.catalogHome != home {
		t.Fatal("old codec was not independently rebound to actual receiver placement")
	}
	liveCatalogTestRowsEqual(t, source, incoming)
	// The permanent V3 reader still consumes the original bare header/body
	// and preserves unknown0. Actual historical1 cells make this a genuine
	// legacy encoding control, not current6 bytes stamped as an old format.
	legacyReader := bufio.NewReader(bytes.NewReader(data))
	if err := readLiveRecord(legacyReader, &stream); err != nil {
		t.Fatal(err)
	}
	legacyHeader, _, err := readLiveGenerationHeader(legacyReader, stream.Version)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(legacyReader)
	if err != nil {
		t.Fatal(err)
	}
	var legacyBytes bytes.Buffer
	if err := (liveRecordWriter{&legacyBytes}).Encode(legacyHeader); err != nil {
		t.Fatal(err)
	}
	legacyBytes.Write(body)
	legacy, _, err := decodeLiveGeneration(bufio.NewReader(&legacyBytes), source.t, mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}, 3, nil)
	if err != nil || legacy.catalogVersion != 0 || legacy.catalogPrivate.Load() {
		t.Fatal("permanent V3 legacy construction was relabeled:", err)
	}
	legacy.setState(WRITE)
	ids := make([]uint32, legacy.main_count)
	for i := range ids {
		ids[i] = uint32(i)
	}
	columns := catalogRelationColumns(catalogTables)
	actual := catalogShardRecordValues(nil, legacy, legacy, columns, ids, legacy.t.bindColumnInput(nil))
	expected := catalogShardRecordValues(nil, source, source, columns, ids, source.t.bindColumnInput(nil))
	if len(actual) != len(expected) || len(actual) == 0 {
		t.Fatal("authentic V3 legacy full MAIN row coverage is incomplete")
	}
	for i := range actual {
		if catalogRowKey(catalogRelations[catalogTables].columns(), actual[i]) != catalogRowKey(catalogRelations[catalogTables].columns(), expected[i]) {
			t.Fatal("permanent V3 legacy cell decoder changed complete historical rows")
		}
	}
	GlobalCache.Remove(legacy)
	GlobalCache.Remove(incoming)
}

func TestClusterLiveCatalogBusyLaterHomeUnwindsPreparation(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-busy-home", 1)
	root := catalogTenantBackendPredecessorFixture(t, target.schema)
	oldID, err := uuid.Parse(root.Shards[catalogRelations[catalogTables].name])
	if err != nil {
		t.Fatal(err)
	}
	retired := loadDiskShard(target.schema, target.schema, catalogTables, oldID, root.Version, true)
	source := buildDiskShard(target.schema, catalogTables, catalogRowsFromTable(target)[catalogTables], true)
	cluster := globalTestCluster(t, target.schema.Name)
	cell := cluster.manager.declareShard(source, cluster.self.ID, true)
	// Use a genuine transaction's native participant retention, not a forged
	// activity count, to include an authentic old retired generation.
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.mu.Lock()
	tx.getOrCreateShardTxLocked(retired)
	tx.mu.Unlock()
	cell.retainShard(retired)
	if retired.activeTransactions.Load() == 0 || source.home() == retired.home() {
		t.Fatal("fixture did not retain two actual physical homes")
	}
	beforeReads := source.cacheReaders.Load()
	retired.home().persistenceLifecycle.Lock()
	err = liveCatalogTestPrepare(cluster.manager, cell)
	retired.home().persistenceLifecycle.Unlock()
	if err == nil || !strings.Contains(err.Error(), "live catalog physical home is busy") || err == errClusterReadBusy {
		t.Fatal("busy actual tenant home did not return plain preparation refusal:", err)
	}
	if cell.liveTransfer.Load() != nil || source.cacheReaders.Load() != beforeReads || cell.ownstate.ClosingWrites() || cell.ownstate.Phase() != mosi.M {
		t.Fatal("failed preparation leaked payload access/capture/handover or changed authority")
	}
	if !source.t.maintenanceMu.TryLock() {
		t.Fatal("failed preparation retained table maintenance")
	}
	source.t.maintenanceMu.Unlock()
	if !source.home().persistenceLifecycle.TryLock() {
		t.Fatal("later-home refusal leaked the earlier actual System home pin")
	}
	source.home().persistenceLifecycle.Unlock()
	tx.decisionMu.Lock()
	migrations := tx.migrations
	tx.decisionMu.Unlock()
	if migrations != 0 {
		t.Fatal("failed preparation retained transaction migration")
	}
	// With the real blocking home released, the SAME original owner captures
	// current6 and active-retired1 independently; no descriptor is copied across.
	if err := liveCatalogTestPrepare(cluster.manager, cell); err != nil {
		t.Fatal("fresh actual preparation after the maintenance operation:", err)
	}
	capture := cell.liveTransfer.Load()
	if capture == nil {
		t.Fatal("successful preparation omitted its native capture")
	}
	defer func() { cell.liveTransfer.CompareAndSwap(capture, nil); capture.release() }()
	if len(capture.shards) != 2 || len(capture.catalogHomes) != 2 || capture.shards[0] != source || capture.shards[1] != retired ||
		capture.accesses[0].shard != source || capture.accesses[1].shard != retired ||
		capture.catalogInputs[0].Codec != source.catalogVersion || capture.catalogInputs[1].Codec != root.Version ||
		capture.catalogInputs[0].Content != source.uuid.String() || capture.catalogInputs[1].Content != retired.uuid.String() {
		t.Fatal("current/active-retired generations lost actual per-generation source receipts")
	}
}

func TestClusterLiveCatalogCancellationReleasesExactHomeAndAccess(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-cancel", 1)
	source := buildDiskShard(target.schema, catalogTables, catalogRowsFromTable(target)[catalogTables], true)
	beforeReads := source.cacheReaders.Load()
	_, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil || capture == nil {
		t.Fatal(err)
	}
	if len(capture.overlays) != 0 {
		t.Fatal("cancelled-writer fixture unexpectedly contains participant exports")
	}
	if source.home().persistenceLifecycle.TryLock() {
		source.home().persistenceLifecycle.Unlock()
		t.Fatal("successful live capture did not retain its actual physical home")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, streamErr := capture.executeClusterRequest(ctx, scm.ClusterRequest{Method: "next"})
	if streamErr != nil && !errors.Is(streamErr, context.Canceled) && !errors.Is(streamErr, io.ErrClosedPipe) {
		t.Fatal("unrelated writer/serialization failure is not cancellation:", streamErr)
	}
	capture.release() // joins its real stream writer; repeated cleanup is exact-once
	capture.release()
	if source.cacheReaders.Load() != beforeReads || !source.home().persistenceLifecycle.TryLock() {
		t.Fatal("cancelled transfer retained an input/home pin")
	}
	source.home().persistenceLifecycle.Unlock()
	if !source.t.maintenanceMu.TryLock() {
		t.Fatal("cancelled transfer retained maintenance")
	}
	source.t.maintenanceMu.Unlock()
}

func TestClusterLiveCatalogDescriptorRefusalsPrecedeBodyAndPublication(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-refusals", 1)
	source := target.schema.catalog.live[catalogTables]
	cell, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil || capture == nil {
		t.Fatal(err)
	}
	descriptor := *capture.catalogInputs[0]
	packet := mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}
	header := liveGrainHeader{ID: source.uuid.String(), Columns: catalogRelationColumns(catalogTables)}
	for _, name := range []string{"missing", "codec0", "future", "content", "owner", "relation", "envelope-version"} {
		t.Run(name, func(t *testing.T) {
			bad := descriptor
			var input *replicaCatalogDescriptor = &bad
			switch name {
			case "missing":
				input = nil
			case "codec0":
				bad.Codec = 0
			case "future":
				bad.Codec = catalogFormatVersion + 1
			case "content":
				bad.Content = uuid.NewString()
			case "owner":
				bad.Database = "foreign-actual-domain"
			case "relation":
				bad.Relation = catalogColumns
			case "envelope-version":
				bad.Version++
			}
			var encoded bytes.Buffer
			if err := (liveRecordWriter{&encoded}).Encode(liveCatalogGeneration{header, input}); err != nil {
				t.Fatal(err)
			}
			// No body follows. A malformed descriptor MUST fail before EOF and
			// before the real installer can attach/publish a generation.
			incoming, _, err := decodeLiveGeneration(bufio.NewReader(&encoded), source.t, packet, 4, source.home())
			if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || incoming != nil || cell.current.Load() != source || cell.liveTransfer.Load() != capture {
				t.Fatal("malformed generation escaped private descriptor admission:", err)
			}
		})
	}
	for _, shape := range []map[string]any{
		{"Generation": header, "CatalogInput": &descriptor, "extra": true},
		{"Generation": header},
		{"Generation": header, "CatalogInput": map[string]any{"version": 1, "database": descriptor.Database, "relation": descriptor.Relation, "content": descriptor.Content, "codec": descriptor.Codec, "extra": true}},
	} {
		var encoded bytes.Buffer
		if err := (liveRecordWriter{&encoded}).Encode(shape); err != nil {
			t.Fatal(err)
		}
		if _, _, err := readLiveGenerationHeader(bufio.NewReader(&encoded), 4); err == nil {
			t.Fatal("strict V4 envelope accepted unknown/missing descriptor fields")
		}
	}
}

func TestClusterLiveV3OrdinaryReaderAndV4CatalogDomainRemainSeparate(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-v3-data", 1)
	// Genuine existing ordinary live writer keeps V3, not an altered V4 header.
	shard := target.ActiveShards()[0]
	var output bytes.Buffer
	if err := (&liveShardTransfer{shards: []*storageShard{shard}}).write(&output); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(bytes.NewReader(output.Bytes()))
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(reader, &stream); err != nil || stream.Version != 3 || stream.Generations != 1 {
		t.Fatal("ordinary writer changed permanent V3 domain:", err)
	}
	incoming, _, err := decodeLiveGeneration(reader, target, mosiPacket{Resource: shard.replicationResource(), Content: shard.uuid.String()}, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	incoming.setState(WRITE)
	if !columnLifecycleRowsEqual(ordinaryNativeResultRows(target, nil, []string{"id", "payload"}), ordinaryNativeResultRowsFromLiveTest(t, incoming)) {
		t.Fatal("permanent ordinary V3 reader lost full values")
	}
	// A separate ordinary V4 envelope with absent descriptor may read the
	// same genuine V3 body; the actual ordinary writer above remains V3.
	v3reader := bufio.NewReader(bytes.NewReader(output.Bytes()))
	if err := readLiveRecord(v3reader, &stream); err != nil {
		t.Fatal(err)
	}
	var ordinaryHeader liveGrainHeader
	if err := readLiveRecord(v3reader, &ordinaryHeader); err != nil {
		t.Fatal(err)
	}
	ordinaryBody, err := io.ReadAll(v3reader)
	if err != nil {
		t.Fatal(err)
	}
	var v4 bytes.Buffer
	if err := (liveRecordWriter{&v4}).Encode(liveCatalogGeneration{ordinaryHeader, nil}); err != nil {
		t.Fatal(err)
	}
	v4.Write(ordinaryBody)
	ordinary, _, err := decodeLiveGeneration(bufio.NewReader(&v4), target, mosiPacket{Resource: shard.replicationResource(), Content: shard.uuid.String()}, 4, nil)
	if err != nil {
		t.Fatal("ordinary V4 absent-descriptor profile refused:", err)
	}
	ordinary.setState(WRITE)
	if !columnLifecycleRowsEqual(ordinaryNativeResultRowsFromLiveTest(t, incoming), ordinaryNativeResultRowsFromLiveTest(t, ordinary)) {
		t.Fatal("ordinary V4 absent-descriptor reader changed full values")
	}
	// An actual catalog descriptor on an ordinary V4 grain is a refusal.
	source := target.schema.catalog.live[catalogTables]
	_, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if err := (liveRecordWriter{&output}).Encode(liveCatalogGeneration{liveGrainHeader{ID: shard.uuid.String()}, capture.catalogInputs[0]}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := decodeLiveGeneration(bufio.NewReader(&output), target, mosiPacket{Resource: shard.replicationResource()}, 4, nil); err == nil || got != nil {
		t.Fatal("ordinary V4 accepted native catalog authority/codec input")
	}
	// Legacy header decoder still parses only the original V3 grain shape.
	output.Reset()
	header := liveGrainHeader{ID: shard.uuid.String(), Main: 0}
	if err := (liveRecordWriter{&output}).Encode(header); err != nil {
		t.Fatal(err)
	}
	if got, descriptor, err := readLiveGenerationHeader(bufio.NewReader(&output), 3); err != nil || got.ID != header.ID || descriptor != nil {
		t.Fatal("legacy V3 grain reader changed:", err)
	}
}

func ordinaryNativeResultRowsFromLiveTest(t *testing.T, shard *storageShard) [][]scm.Scmer {
	t.Helper()
	access := shard.getRead(nil, shardReadOptions{snapshot: true})
	defer access.Release()
	rows := make([][]scm.Scmer, shard.main_count+uint32(len(shard.deltaRows())))
	for i := range rows {
		rows[i] = make([]scm.Scmer, 2)
	}
	input := shard.t.bindColumnInput(nil)
	for j, name := range []string{"id", "payload"} {
		storage := shard.getColumnStorageInput(name, false, shard.initializedColumnInput(input), nil)
		reader := newCachedColumnReaderTx(storage, nil, false, ReadCompressed, shard.t, input)
		ids := make([]uint32, shard.main_count)
		for i := range ids {
			ids[i] = uint32(i)
		}
		values := make([]scm.Scmer, len(ids))
		reader.GetValueMulti(ids, values, 1)
		ReleaseColumnReader(reader)
		for i := range values {
			rows[i][j] = values[i]
		}
		if position, present := shard.deltaColumns[name]; present {
			for i, row := range shard.deltaRows() {
				rows[int(shard.main_count)+i][j] = row.Slice()[position]
			}
		}
	}
	return rows
}

// Exact frame helper used to test a truncated strict envelope, no server/data.
func TestClusterLiveV4EnvelopeRejectsTruncation(t *testing.T) {
	for _, data := range [][]byte{nil, binary.AppendUvarint(nil, maxNodeRecordBytes+1), append(binary.AppendUvarint(nil, 5), 1)} {
		if _, _, err := readLiveGenerationHeader(bufio.NewReader(bytes.NewReader(data)), 4); err == nil {
			t.Fatal("truncated/oversized live envelope accepted")
		}
	}
}

func TestClusterLiveCatalogPhysicalVersionsKeepRecIDsAndMasks(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-physical-versions", 1)
	rows := catalogRowsFromTable(target)[catalogTables]
	if len(rows) != 1 {
		t.Fatal("physical-version fixture requires one actual table declaration")
	}
	rows = append(rows, append([]scm.Scmer(nil), rows[0]...))
	source := buildDiskShard(target.schema, catalogTables, rows, true)
	source.deletions.Set(0, true)
	source.rollbackProtected.Set(0, true)
	cell, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil {
		t.Fatal(err)
	}
	data, count := liveCatalogTestWrite(t, capture)
	if count != 1 {
		t.Fatal("physical-version fixture has unexpected additional generations")
	}
	home := liveCatalogTestReceiverHome(t, target.schema.Name)
	reader := bufio.NewReader(bytes.NewReader(data))
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(reader, &stream); err != nil {
		t.Fatal(err)
	}
	incoming, _, err := decodeLiveGeneration(reader, source.t, mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}, stream.Version, home)
	if err != nil {
		t.Fatal("valid physical duplicate/deleted versions were treated as a committed unique relation:", err)
	}
	incoming.setState(WRITE)
	if incoming.main_count != 2 || !incoming.deletions.Get(0) || incoming.deletions.Get(1) || !incoming.rollbackProtected.Get(0) || incoming.rollbackProtected.Get(1) {
		t.Fatal("physical catalog RecIDs/masks were pruned or remapped")
	}
	liveCatalogTestRowsEqual(t, source, incoming)
	GlobalCache.Remove(incoming)
}

func TestClusterLiveCatalogFullDataRejectsWrongPhysicalNameBinding(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-binding-refusal", 1)
	rows := catalogRowsFromTable(target)[catalogTables]
	for i, column := range catalogRelationColumns(catalogTables) {
		if column == "name" {
			rows[0][i] = scm.NewString(string(marshalCatalogValue(tableNameBinding{Version: 3, Storage: "different-physical-name", Visible: "different-visible-name"})))
		}
	}
	// The actual constructor supplies current encoding over malformed DATA;
	// this is not a guessed codec, forged receipt, or unsafe import grant.
	source := buildDiskShard(target.schema, catalogTables, rows, true)
	cell, capture, err := liveCatalogPreparedTestCapture(t, source)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := liveCatalogTestWrite(t, capture)
	reader := bufio.NewReader(bytes.NewReader(data))
	var stream struct{ Version, Generations int }
	if err := readLiveRecord(reader, &stream); err != nil {
		t.Fatal(err)
	}
	incoming, _, err := decodeLiveGeneration(reader, source.t, mosiPacket{Resource: *cell.resource.Load(), Content: source.uuid.String()}, stream.Version, source.home())
	if err == nil || incoming != nil || !strings.Contains(err.Error(), "live catalog table identity mismatch") || cell.current.Load() != source {
		t.Fatal("malformed actual catalog bytes escaped complete private DATA validation:", err)
	}
}

func TestClusterLiveCatalogActualUnreceiptedSuccessorCannotMintV4(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-unknown-source", 0)
	db := target.schema
	manager := replicaRecoveryFixture()
	manager.schemaShards(db, manager.id, true)
	resource := db.catalog.live[catalogColumns].replicationResource()
	incoming := buildDiskShard(db, catalogColumns, db.catalogRowsLocked(nil)[catalogColumns], true)
	home := incoming.home()
	func() {
		home.persistenceLifecycle.RLock()
		defer home.persistenceLifecycle.RUnlock()
		publication := manager.resourceCell(mosiResource{Database: home.Name})
		publication.importPublication.Lock()
		defer publication.importPublication.Unlock()
		transfer := &replicaImport{header: mosiPacket{Resource: resource, Content: incoming.uuid.String()}, engine: home.persistence, home: home}
		if err := manager.finishImport(manager.id, transfer); err != nil {
			t.Fatal(err)
		}
	}()
	unknown := manager.lookupCell(resource).current.Load()
	if unknown == nil || unknown.catalogVersion != 0 {
		t.Fatal("genuine legacy unreceipted import lost its existing unknown0 discriminator")
	}
	_, capture, err := liveCatalogPreparedTestCapture(t, unknown)
	if err == nil || capture != nil || unknown.catalogVersion != 0 {
		t.Fatal("unknown actual source minted a current-format V4 receipt:", err)
	}
	if !unknown.t.maintenanceMu.TryLock() {
		t.Fatal("unknown-source refusal retained table maintenance")
	}
	unknown.t.maintenanceMu.Unlock()
}

// Real authenticated object transport and the complete production LIVE
// installer, including EOF/links/visibility/publication. No M/S grant is made
// by this test: admitted payload must enforce the selected manager even in IO.
func TestClusterLiveCatalogInstalledCurrentNextAndRetiredUseActualMOSI(t *testing.T) {
	target, _ := nativeCatalogDurabilityFixture(t, "catalog-live-installed-domain", 1)
	root := catalogTenantBackendPredecessorFixture(t, target.schema)
	oldID, err := uuid.Parse(root.Shards[catalogRelations[catalogTables].name])
	if err != nil {
		t.Fatal(err)
	}
	retired := loadDiskShard(target.schema, target.schema, catalogTables, oldID, root.Version, true)
	source := buildDiskShard(target.schema, catalogTables, catalogRowsFromTable(target)[catalogTables], true)
	next := source.rebuild(true)
	if next == source || source.loadNext() != next {
		t.Fatal("actual current/Next fixture was not produced")
	}
	peer, client, _ := setupRemoteScanConnection(t)
	owner := nodeScans.Load()
	sender := globalTestCluster(t, target.schema.Name)
	// Keep the ACTUAL authenticated scan-object identity stable. The helper
	// connection is established before adding its existing native cluster role.
	sender.self.ID, sender.self.Boot, sender.manager.id = owner.id, owner.id, owner.id
	sender.ctx, sender.cancel = context.WithCancel(context.Background())
	sender.service = owner
	owner.cluster = sender
	// setupRemoteScanConnection owns both services and joins their peer
	// workers during cleanup. Keep the identities readable until then,
	// including for a final object release still in flight.
	t.Cleanup(sender.cancel)
	oldMounts := sharedClusterMounts.Swap(nil)
	t.Cleanup(func() { sharedClusterMounts.Store(oldMounts) })
	if err := prepareSharedClusterMounts(target.schema.Name); err != nil {
		t.Fatal("actual shared namespace admission:", err)
	}
	cell := sender.manager.declareShard(source, sender.self.ID, true)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.ensureClusterIdentity()
	tx.mu.Lock()
	tx.getOrCreateShardTxLocked(retired)
	tx.mu.Unlock()
	cell.retainShard(retired)
	if err := liveCatalogTestPrepare(sender.manager, cell); err != nil {
		t.Fatal(err)
	}
	capture := cell.liveTransfer.Load()
	if capture == nil || len(capture.shards) != 3 || len(capture.overlays) != 1 {
		t.Fatal("real capture did not retain current/Next/active-retired participant")
	}
	defer func() { cell.liveTransfer.CompareAndSwap(capture, nil); capture.release() }()
	ref, err := capture.export(objectOwnerPeer(t, owner, client))
	if err != nil {
		t.Fatal(err)
	}
	// Independent real receiver placement; source home pins remain on their
	// original objects and are not retargeted by the directory overlay.
	home := liveCatalogTestReceiverHome(t, target.schema.Name)
	receiver := globalTestCluster(t, target.schema.Name)
	receiver.self.ID, receiver.self.Boot, receiver.manager.id = client.id, client.id, client.id
	receiver.ctx, receiver.cancel = context.WithCancel(context.Background())
	receiver.service = client
	client.cluster = receiver
	t.Cleanup(receiver.cancel)
	remote := peer.objectPeer.ID
	receiver.view.Store(&clusterView{links: []*clusterLink{{member: clusterMember{ID: remote, Boot: peer.objectPeer.Boot}, peer: peer}}})
	oldService := nodeScans.Swap(client)
	t.Cleanup(func() { nodeScans.Store(oldService) })
	resource := *cell.resource.Load()
	incomingCell := receiver.manager.resourceCell(resource)
	packet := mosiPacket{Resource: resource, Content: source.uuid.String(), State: "S", Capture: &ref}
	if err := receiver.installLiveShard(incomingCell, packet); err != nil {
		t.Fatal("complete actual LIVE installer:", err)
	}
	// The actual receiver now owns snapshot retention only; original install-
	// reference/grant admission remains the sole owner of M/S permission.
	if incomingCell.ownstate.Phase() != mosi.IO || incomingCell.clusterstate.Phase() != mosi.IO || len(receiver.manager.directory.Records) != 0 {
		t.Fatal("format/completion transition manufactured native authority")
	}
	var admitted []*storageShard
	seen := make(map[*storageShard]bool)
	add := func(shard *storageShard) {
		if shard != nil && !seen[shard] {
			seen[shard] = true
			admitted = append(admitted, shard)
		}
	}
	for shard := incomingCell.current.Load(); shard != nil; shard = shard.loadNext() {
		add(shard)
	}
	if retained := incomingCell.retiredShards.Load(); retained != nil {
		for _, entry := range *retained {
			add(entry.Value())
		}
	}
	t.Cleanup(func() {
		if copy := incomingCell.liveCopy.Swap(nil); copy != nil {
			copy.release()
		}
		for _, shard := range admitted {
			GlobalCache.Remove(shard)
		}
	})
	if len(admitted) != 3 {
		t.Fatal("installed native current/Next/active-retired coverage is incomplete")
	}
	byID := make(map[uuid.UUID]*storageShard)
	for _, shard := range capture.shards {
		byID[shard.uuid] = shard
	}
	for _, shard := range admitted {
		actual := byID[shard.uuid]
		if actual == nil || shard.catalogPrivate.Load() || shard.catalogVersion != actual.catalogVersion || shard.catalogHome != home ||
			shard.coherence.Load() != incomingCell || shard.replicationManager() != receiver.manager {
			t.Fatal("an installed native generation bypasses its actual shared MOSI owner")
		}
		if shard.coherence.Load().ownstate.Phase().Readable() || shard.coherence.Load().ownstate.Phase().Requested() {
			t.Fatal("ungranted staged generation claims readable/requested native rights")
		}
		// Use the SAME already-owned snapshot DATA reader as the decoder;
		// reading retained bytes is not a public S/M permission assertion.
		access := shard.getRead(nil, shardReadOptions{snapshot: true})
		ids := make([]uint32, shard.main_count+uint32(len(shard.deltaRows())))
		for i := range ids {
			ids[i] = uint32(i)
		}
		columns := catalogRelationColumns(catalogTables)
		got := catalogShardRecordValues(nil, shard, shard, columns, ids, shard.t.bindColumnInput(nil))
		want := catalogShardRecordValues(nil, actual, actual, columns, ids, actual.t.bindColumnInput(nil))
		access.Release()
		if len(got) != len(want) {
			t.Fatal("actual installed generation lost complete physical rows")
		}
		for i := range got {
			if catalogRowKey(catalogRelations[catalogTables].columns(), got[i]) != catalogRowKey(catalogRelations[catalogTables].columns(), want[i]) {
				t.Fatal("actual installed generation changed full typed DATA")
			}
		}
	}
	if incomingCell.current.Load().uuid != source.uuid || incomingCell.current.Load().loadNext() == nil || incomingCell.current.Load().loadNext().uuid != next.uuid {
		t.Fatal("actual completed install lost its original current/Next topology")
	}
}
