/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

func nativeCatalogTransferCapture(t *testing.T, target *table) (*replicationManager, *replicaTransfer, mosiPacket) {
	t.Helper()
	manager := replicaRecoveryFixture()
	manager.schemaShards(target.schema, manager.id, true)
	source := target.schema.catalog.live[catalogTables]
	home := source.home()
	home.persistenceLifecycle.RLock()
	capture, err := manager.captureResource(source.replicationResource(), source.uuid.String())
	home.persistenceLifecycle.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(capture.release)
	if capture.shard != source || capture.catalogInput == nil || capture.catalogInput.home != home || capture.catalogInput.version != source.catalogVersion {
		t.Fatal("actual production capture lost its source codec/home")
	}
	descriptor := capture.catalogInput.descriptor() // same actual constructor used by sendResource
	header := mosiPacket{Kind: "begin", ID: uuid.NewString(), Resource: source.replicationResource(), Content: capture.content, CatalogInput: &descriptor}
	wire, err := encodeMosiPacket(header)
	if err != nil {
		t.Fatal(err)
	}
	if wire[0] != 14 {
		t.Fatal("native catalog descriptor did not use its new typed action")
	}
	decoded, err := decodeMosiPacket(wire)
	if err != nil || decoded.CatalogInput == nil || *decoded.CatalogInput != descriptor || decoded.Kind != "begin" {
		t.Fatal("actual production wire descriptor changed", err)
	}
	return manager, capture, *decoded
}

func nativeCatalogPrivateRows(t *testing.T, transfer *replicaImport) [][]scm.Scmer {
	t.Helper()
	shard := new(storageShard)
	defer GlobalCache.Remove(shard) // this helper owns only the temporary decoder cache entry, never its files
	encoded, err := json.Marshal(transfer.header.Content)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, shard); err != nil {
		t.Fatal(err)
	}
	shard.t = systemSchemaTables[catalogTables]
	shard.catalogOwner = transfer.header.Resource.Database
	shard.catalogPrivate.Store(true)
	if err := transfer.catalogInput.bindPrivateDecoder(transfer, shard); err != nil {
		t.Fatal(err)
	}
	_, rows := catalogShardRecords(nil, shard, catalogRelationColumns(catalogTables), nil)
	return rows
}

func nativeCatalogFullRows(t *testing.T, schema string, rows [][]scm.Scmer) []byte {
	t.Helper()
	if err := validateReplicaCatalogRows(schema, catalogTables, rows); err != nil {
		t.Fatal("actual full native rows refused:", err)
	}
	var all catalogRows
	all[catalogTables] = rows
	encoded, err := json.Marshal(catalogRecordsFromRows(schema, &all))
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// Use the existing MOSI chunk framing, including its real decompression bound.
func nativeCatalogTestChunk(t *testing.T, data []byte) []byte {
	t.Helper()
	if len(data) > mosiPacketBytes {
		t.Fatal("fixture chunk exceeds the existing native packet bound")
	}
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return packed.Bytes()
}

func TestReplicaCatalogStaticFirstCopyCarriesActualSourceFormat(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-static-first-copy", 1)
	_, capture, header := nativeCatalogTransferCapture(t, target)
	_, originalRows := catalogShardRecords(nil, capture.shard, catalogRelationColumns(catalogTables), nil)
	original := nativeCatalogFullRows(t, target.schema.Name, originalRows)

	// The old unreceipted decoder is deliberately still unknown, not stamped6.
	legacy := replicaRecoveryFixture()
	oldHeader := header
	oldHeader.CatalogInput = nil
	oldImport, err := legacy.startImport(oldHeader)
	if err != nil {
		t.Fatal(err)
	}
	oldImport.untrusted = true
	if err := legacy.finishImport("client", oldImport); err == nil || !strings.Contains(err.Error(), "replicated table identity mismatch") {
		t.Fatal("unreceipted current bytes did not retain the exact original discriminator:", err)
	}
	if cell := legacy.lookupCell(header.Resource); cell != nil && cell.current.Load() != nil {
		t.Fatal("rejected unknown-format import published a native generation")
	}

	// The native receiver selects an actually installed, independent physical
	// System backend. Retain the source's original home and restore its catalog
	// projection before this fixture's private backend directory is cleaned.
	originalHome := capture.catalogInput.home
	receiverHome := newDatabase()
	receiverHome.Name = originalHome.Name
	receiverHome.persistence = (&FileFactory{Basepath: t.TempDir()}).CreateDatabase(receiverHome.Name)
	if receiverHome.persistence.StorageIdentity() == capture.engine.StorageIdentity() {
		t.Fatal("first-copy receiver reused its source's physical backend")
	}
	receiver := replicaRecoveryFixture()
	databases.Set(receiverHome.Name, receiverHome)
	t.Cleanup(func() {
		databases.Set(originalHome.Name, originalHome)
		publishCatalogShards(target.schema.Name, &target.schema.catalog.live)
		if cell := receiver.lookupCell(header.Resource); cell != nil {
			if shard := cell.current.Load(); shard != nil {
				GlobalCache.Remove(shard)
			}
		}
	})
	imported, err := receiver.startImport(header)
	if err != nil {
		t.Fatal(err)
	}
	if imported.catalogInput == nil || imported.catalogInput.version != capture.shard.catalogVersion || imported.catalogInput.home != imported.home {
		t.Fatal("first-copy native input did not bind its actual staging home and source format")
	}
	if cell := receiver.lookupCell(header.Resource); cell != nil && cell.current.Load() != nil {
		t.Fatal("first-copy decoder borrowed an existing receiver generation")
	}
	if len(receiver.directory.Records) != 0 {
		t.Fatal("passive format descriptor introduced native authority")
	}
	if imported.knownContent || imported.home != receiverHome || imported.engine != receiverHome.persistence {
		t.Fatal("first-copy receiver did not retain its actual empty staging home")
	}
	objects := make([]string, 0, len(capture.columns)+1)
	for _, column := range capture.columns {
		if column.Computor.IsNil() {
			objects = append(objects, column.Name)
		}
	}
	objects = append(objects, blobManifestColumn)
	for _, name := range objects {
		reader := imported.engine.ReadColumn(header.Content, name)
		missing, known := reader.(interface{ Missing() bool })
		absent := known && missing.Missing()
		reader.Close()
		if !absent {
			t.Fatal("first-copy receiver already had an incoming physical object")
		}
	}
	imported.untrusted = true
	t.Cleanup(imported.abort)
	// Exercise the real frame codec and object/chunk/end handlers. Network peer
	// authentication and automatic protocol-end saveBackup stay hosted gates.
	accept := func(packet mosiPacket) {
		wire, err := encodeMosiPacket(packet)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := decodeMosiPacket(wire)
		if err != nil {
			t.Fatal(err)
		}
		if err := imported.packet(*decoded); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range objects {
		reader := capture.engine.ReadColumn(header.Content, name)
		data, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || len(data) == 0 {
			t.Fatal("missing captured first-copy object", err)
		}
		packet := header
		packet.CatalogInput = nil
		packet.Kind, packet.ObjectKind, packet.Object = "object", "column", name
		accept(packet)
		packet.Kind, packet.Payload = "chunk", nativeCatalogTestChunk(t, data)
		accept(packet)
		packet.Kind, packet.Payload = "object_end", nil
		accept(packet)
		received := imported.engine.ReadColumn(header.Content, name)
		installed, err := io.ReadAll(received)
		received.Close()
		if err != nil || !bytes.Equal(installed, data) {
			t.Fatal("first-copy packet installation changed actual column bytes", err)
		}
	}
	after := nativeCatalogFullRows(t, target.schema.Name, nativeCatalogPrivateRows(t, imported))
	if !bytes.Equal(original, after) {
		t.Fatal("first-copy decoder changed complete native table declarations")
	}
	imported.untrusted = true
	if err := receiver.finishImport("client", imported); err != nil {
		t.Fatal("actual received native declarations:", err)
	}
	current := receiver.lookupCell(header.Resource).current.Load()
	if current == nil || current.catalogVersion != capture.shard.catalogVersion || current.catalogHome != imported.home {
		t.Fatal("accepted first-copy lost its exact source codec or actual receiving home")
	}
	conflicting := header
	descriptor := *header.CatalogInput
	descriptor.Codec = 5
	conflicting.CatalogInput = &descriptor
	if _, err := receiver.startImport(conflicting); err == nil {
		t.Fatal("completed same-UUID codec conflict reached payload admission")
	}
	if !columnLifecycleRowsEqual(ordinaryNativeResultRows(target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("metadata first-copy changed complete permanent data rows")
	}

	// Existing actual same-UUID input is a no-reopen witness, not a row grant.
	duplicate, err := receiver.startImport(header)
	if err != nil || !duplicate.knownContent {
		t.Fatal("actual completed local Content was not recognized:", err)
	}
	column := capture.columns[0].Name
	reader := capture.engine.ReadColumn(header.Content, column)
	beforeBytes, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || len(beforeBytes) == 0 {
		t.Fatal("missing actual completed column", err)
	}
	packet := mosiPacket{Kind: "object", Resource: header.Resource, Epoch: header.Epoch, Content: header.Content, ObjectKind: "column", Object: column}
	if err := duplicate.packet(packet); err != nil {
		t.Fatal(err)
	}
	if duplicate.writer != nil {
		t.Fatal("same completed UUID reopened its immutable column")
	}
	packet.Kind = "chunk"
	packet.Payload = nativeCatalogTestChunk(t, []byte("invalid replacement bytes"))
	if err := duplicate.packet(packet); err != nil {
		t.Fatal(err)
	}
	duplicate.abort()
	reader = capture.engine.ReadColumn(header.Content, column)
	afterBytes, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("duplicate native import changed completed bytes", err)
	}

	reader = imported.engine.ReadColumn(header.Content, column)
	receiverBytes, err := io.ReadAll(reader)
	reader.Close()
	if err != nil || !bytes.Equal(receiverBytes, beforeBytes) {
		t.Fatal("duplicate native import changed the independent receiver bytes", err)
	}

	// A format claim does not suppress the original declaration identity fence.
	tampered := make([][]scm.Scmer, len(originalRows))
	for i, row := range originalRows {
		tampered[i] = append([]scm.Scmer(nil), row...)
	}
	for i, field := range catalogRelations[catalogTables].columns() {
		if field.key == "Name" {
			tampered[0][i] = scm.NewString(string(marshalCatalogValue(tableNameBinding{Version: 3, Storage: "different-physical-name", Visible: "different-visible-name"})))
		}
	}
	if err := validateReplicaCatalogRows(target.schema.Name, catalogTables, tampered); err == nil || !strings.Contains(err.Error(), "replicated table identity mismatch") {
		t.Fatal("native codec receipt bypassed actual declaration identity:", err)
	}
}

func TestReplicaCatalogDescriptorRefusesConflictsAndDuplicateRegistration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-descriptor-refusals", 1)
	_, capture, header := nativeCatalogTransferCapture(t, target)
	for _, field := range []string{"version", "owner", "relation", "content", "codec"} {
		t.Run(field, func(t *testing.T) {
			descriptor := *header.CatalogInput
			switch field {
			case "version":
				descriptor.Version = 2
			case "owner":
				descriptor.Database = "other-database"
			case "relation":
				descriptor.Relation = catalogColumns
			case "content":
				descriptor.Content = uuid.NewString()
			case "codec":
				descriptor.Codec = catalogFormatVersion + 1
			}
			bad := header
			bad.CatalogInput = &descriptor
			if _, err := encodeMosiPacket(bad); err == nil {
				t.Fatal("conflicting typed header was encoded")
			}
			receiver := replicaRecoveryFixture()
			if _, err := receiver.startImport(bad); err == nil {
				t.Fatal("conflicting descriptor admitted before any payload")
			}
			if cell := receiver.lookupCell(header.Resource); cell != nil && cell.current.Load() != nil {
				t.Fatal("refusal published content")
			}
		})
	}
	wire, err := encodeMosiPacket(header)
	if err != nil {
		t.Fatal(err)
	}
	for _, malformed := range [][]byte{wire[:len(wire)-1], append(append([]byte(nil), wire...), 0)} {
		if _, err := decodeMosiPacket(malformed); err == nil {
			t.Fatal("malformed typed catalog action was accepted")
		}
	}
	oldLayout := append([]byte(nil), wire...)
	oldLayout[0] = 8
	if _, err := decodeMosiPacket(oldLayout); err == nil {
		t.Fatal("typed descriptor was silently accepted as the old begin layout")
	}
	receiver := replicaRecoveryFixture()
	first, err := receiver.startImport(header)
	if err != nil {
		t.Fatal(err)
	}
	firstKey := "peer/" + header.ID
	if err := receiver.registerPendingImport(firstKey, first); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.abort(); receiver.imports.Delete(firstKey) })
	secondHeader := header
	secondHeader.ID = header.ID // exact existing peer/request registration key
	second, err := receiver.startImport(secondHeader)
	if err != nil {
		t.Fatal(err)
	}
	if err := receiver.registerPendingImport("peer/"+secondHeader.ID, second); err == nil {
		t.Fatal("duplicate peer/request replaced the actual pending transfer")
	}
	if got, ok := receiver.imports.Load(firstKey); !ok || got != first {
		t.Fatal("pending original writer lost its registration")
	}
	// Retirement follows closing the original writers, as in end/disconnect.
	first.abort()
	receiver.imports.Delete(firstKey)
	if err := receiver.registerPendingImport("peer/"+secondHeader.ID, second); err != nil {
		t.Fatal("closed original writer prevented reconnect", err)
	}
	second.abort()
	receiver.imports.Delete("peer/" + secondHeader.ID)
	if capture.shard.catalogVersion != header.CatalogInput.Codec {
		t.Fatal("refusal modified actual source format")
	}
}

func TestReplicaCatalogCompletedCopyRetainsFormatAcrossConfigReload(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-completed-format", 1)
	receiver := replicaRecoveryFixture()
	if err := receiver.openConfig(); err != nil {
		t.Fatal(err)
	}
	config := receiver.config
	engine := config.schema.persistence
	sender, capture, header := nativeCatalogTransferCapture(t, target)
	// A genuine completed schema capture exercises the permanent old backup
	// kind beside the new native partition kind in the SAME persisted config.
	schemaResource := mosiResource{Database: target.schema.Name}
	target.schema.persistenceLifecycle.RLock()
	schemaCapture, err := sender.captureResource(schemaResource, "")
	target.schema.persistenceLifecycle.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(schemaCapture.release)
	if err := receiver.saveBackup(schemaResource, schemaCapture.content, nil); err != nil {
		t.Fatal(err)
	}
	imported, err := receiver.startImport(header)
	if err != nil {
		t.Fatal(err)
	}
	imported.untrusted = true
	if err := receiver.finishImport("client", imported); err != nil {
		t.Fatal(err)
	}
	if err := receiver.saveBackup(header.Resource, header.Content, imported.catalogInput); err != nil {
		t.Fatal(err)
	}
	backup := receiver.backups[receiver.resourceKey(header.Resource)]
	if backup.Native == nil || backup.Native.Descriptor != *header.CatalogInput || backup.Native.Home != imported.home.Name || backup.Native.Storage != imported.engine.StorageIdentity() {
		t.Fatal("completed copy discarded codec or actual physical placement")
	}
	// Reload the actual SAFE configuration through the existing native WAL/root
	// reader. This is the current reader, not an older binary or fabricated rows.
	reloadConfig := func() *table {
		db := newDatabase()
		db.Name, db.persistence, db.srState = config.schema.Name, engine, COLD
		db.ensureLoaded()
		t.Cleanup(db.closeTransactionLog)
		loaded := db.tables.Get(config.Name)
		if loaded == nil {
			t.Fatal("persisted native configuration missing")
		}
		return loaded
	}
	restarted := replicaRecoveryFixture()
	restarted.id = receiver.id
	if err := restarted.loadConfig(reloadConfig()); err != nil {
		t.Fatal(err)
	}
	restoredBackup := restarted.backups[restarted.resourceKey(header.Resource)]
	if restoredBackup.Native == nil || *restoredBackup.Native != *backup.Native {
		t.Fatal("versioned completed-copy metadata did not survive native reload")
	}
	legacyBackup := restarted.backups[restarted.resourceKey(schemaResource)]
	if legacyBackup.Native != nil || legacyBackup.Content != schemaCapture.content {
		t.Fatal("permanent old backup kind changed during native reload")
	}
	if err := restarted.restoreBackup(replicaRecord{Resource: header.Resource, Content: header.Content}); err != nil {
		t.Fatal("completed native format restart:", err)
	}
	current := restarted.lookupCell(header.Resource).current.Load()
	if current == nil || current.catalogVersion != capture.shard.catalogVersion || current.catalogHome != imported.home {
		t.Fatal("restart guessed another codec/home")
	}
	restoredInput, err := restoredBackup.Native.restore(header)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.lookupCell(header.Resource).ownstate.Phase().Readable() {
		t.Fatal("completed format receipt restored native read authority")
	}
	check := &replicaImport{header: header, engine: restoredInput.home.persistence, home: restoredInput.home, catalogInput: restoredInput}
	before := nativeCatalogFullRows(t, target.schema.Name, nativeCatalogPrivateRows(t, imported))
	after := nativeCatalogFullRows(t, target.schema.Name, nativeCatalogPrivateRows(t, check))
	if !bytes.Equal(before, after) {
		t.Fatal("completed-copy restart changed full native declaration values")
	}
	// Corrupt placement data does not become an alternative home search/grant.
	wrong := *restoredBackup.Native
	wrong.Storage += "-different"
	if _, err := wrong.restore(mosiPacket{Resource: header.Resource, Content: header.Content}); err == nil {
		t.Fatal("mismatched backup backend was accepted")
	}
	wrong = *restoredBackup.Native
	wrong.Descriptor.Content = uuid.NewString()
	if _, err := wrong.restore(mosiPacket{Resource: header.Resource, Content: header.Content}); err == nil {
		t.Fatal("mismatched backup Content was accepted")
	}
	if err := receiver.clearBackup(header.Resource); err != nil {
		t.Fatal(err)
	}
	cleared := replicaRecoveryFixture()
	cleared.id = receiver.id
	if err := cleared.loadConfig(reloadConfig()); err != nil {
		t.Fatal(err)
	}
	if len(cleared.backups) != 1 || cleared.backups[cleared.resourceKey(schemaResource)].Content != schemaCapture.content || cleared.backups[cleared.resourceKey(schemaResource)].Native != nil {
		t.Fatal("native placement cleanup retained itself or changed the independent old-kind schema backup")
	}
	if !columnLifecycleRowsEqual(ordinaryNativeResultRows(target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("backup reload/clear changed complete native rows")
	}
}

func TestReplicaCatalogDescriptorKeepsHistoricalAbsentReaderDispatch(t *testing.T) {
	resource := mosiResource{Database: "legacy", Table: catalogResourcePrefix + catalogRelations[catalogTables].name, Shard: uuid.NewString()}
	encoded, err := json.Marshal(replicaBackup{Resource: resource, Content: resource.Shard})
	if err != nil {
		t.Fatal(err)
	}
	var old replicaBackup
	if err := json.Unmarshal(encoded, &old); err != nil || old.Native != nil || old.Content != resource.Shard {
		t.Fatal("old completed-copy record was reinterpreted", err)
	}
	for version := 0; version < 6; version++ {
		value := canonicalCatalogStoredCell(version, "tables", "name", scm.NewString("legacy-table"))
		if !value.IsString() || value.String() != `"legacy-table"` {
			t.Fatal("historical Name conversion changed", version)
		}
	}
	current := scm.NewString(`{"version":3,"storage":"native-storage","visible":"native-visible"}`)
	if got := canonicalCatalogStoredCell(6, "tables", "name", current); !storageValueEqual(got, current) {
		t.Fatal("current native cells were re-encoded")
	}
	// All old begin bytes keep their existing action/layout. New action14 is not
	// silently appended to an old begin; old readers reject its unknown action.
	header := mosiPacket{Kind: "begin", Resource: resource, Content: resource.Shard}
	wire, err := encodeMosiPacket(header)
	if err != nil || wire[0] != 8 {
		t.Fatal("historical begin action changed", err)
	}
	decoded, err := decodeMosiPacket(wire)
	if err != nil || decoded.CatalogInput != nil {
		t.Fatal("old begin minted a catalog receipt", err)
	}
}

func TestReplicaCatalogCompletedCopyGCRetainsRecordedPlacement(t *testing.T) {
	target, tenantEngine := createDurabilityTestTable(t, "catalog-completed-placement", 1)
	_, capture, header := nativeCatalogTransferCapture(t, target)
	// Copy the actual captured bytes into an explicit installed physical home.
	// The same production descriptor binds this copy; no codec/home inference
	// from the logical resource or its name is involved.
	for _, column := range capture.columns {
		copyPersistenceObject(capture.engine.ReadColumn(header.Content, column.Name), tenantEngine.WriteColumn(header.Content, column.Name), tenantEngine, "test.catalog-copy")
	}
	copyPersistenceObject(capture.engine.ReadColumn(header.Content, blobManifestColumn), tenantEngine.WriteColumn(header.Content, blobManifestColumn), tenantEngine, "test.catalog-manifest")
	copied := loadDiskShard(target.schema, target.schema, catalogTables, capture.shard.uuid, capture.catalogInput.version, true)
	t.Cleanup(func() { GlobalCache.Remove(copied) })
	input, err := captureReplicaCatalogInput(header, tenantEngine, target.schema, copied)
	if err != nil {
		t.Fatal(err)
	}
	manager := replicaRecoveryFixture()
	if err := manager.openConfig(); err != nil {
		t.Fatal(err)
	}
	if err := manager.saveBackup(header.Resource, header.Content, input); err != nil {
		t.Fatal(err)
	}
	// Reconstitute placement from actual persisted SAFE config entries before
	// asking the actual GC owner to retain the otherwise private copy.
	reloadConfig := func() *table {
		db := newDatabase()
		db.Name, db.persistence, db.srState = manager.config.schema.Name, manager.config.schema.persistence, COLD
		db.ensureLoaded()
		t.Cleanup(db.closeTransactionLog)
		loaded := db.tables.Get(manager.config.Name)
		if loaded == nil {
			t.Fatal("persisted native configuration missing")
		}
		return loaded
	}
	restarted := replicaRecoveryFixture()
	restarted.id = manager.id
	if err := restarted.loadConfig(reloadConfig()); err != nil {
		t.Fatal(err)
	}
	key := restarted.resourceKey(header.Resource)
	backup := restarted.backups[key]
	if backup.Native == nil || backup.Native.Home != target.schema.Name || backup.Native.Storage != tenantEngine.StorageIdentity() {
		t.Fatal("persisted native copy lost its explicit tenant placement")
	}
	read := func(id, column string) []byte {
		reader := tenantEngine.ReadColumn(id, column)
		defer reader.Close()
		value, err := io.ReadAll(reader)
		if err != nil || len(value) == 0 {
			t.Fatal("completed physical copy missing", err)
		}
		return value
	}
	before := read(header.Content, capture.columns[0].Name)
	storageIdentity := tenantEngine.StorageIdentity()
	previous := replication.Swap(restarted)
	defer replication.Store(previous)
	roots, err := replicationBackupRecords(target.schema, storageIdentity)
	if err != nil || len(roots) != 1 || roots[0].Content != header.Content {
		t.Fatal("typed copy was not retained at its recorded physical home", err)
	}
	systemRoots, err := replicationBackupRecords(capture.catalogInput.home, capture.catalogInput.storage)
	if err != nil || len(systemRoots) != 0 {
		t.Fatal("tenant copy was incorrectly rooted in System", err)
	}
	cleanShards(target.schema, storageIdentity)
	if !bytes.Equal(before, read(header.Content, capture.columns[0].Name)) {
		t.Fatal("cleanup removed a completed copy before its catalog checkpoint")
	}
	if len(restarted.directory.Records) != 0 || restarted.lookupCell(header.Resource) != nil {
		t.Fatal("completed-copy retention manufactured MOSI authority")
	}
	if backup.Native.Descriptor != *header.CatalogInput {
		t.Fatal("cold config reload changed the actual incoming descriptor")
	}
	restoredInput, err := backup.Native.restore(header)
	if err != nil || restoredInput.home != target.schema || restoredInput.storage != storageIdentity || restoredInput.version != capture.catalogInput.version {
		t.Fatal("cold completed-copy receipt did not restore its exact codec/home/backend", err)
	}

	// A wrong backend is ambiguous ownership, not permission to delete this
	// copy or any other candidate while its placement cannot be established.
	orphan := uuid.NewString()
	writer := tenantEngine.WriteColumn(orphan, "orphan")
	if _, err := writer.Write([]byte("unowned-control")); err != nil {
		t.Fatal(err)
	}
	finishColumnWrite(writer, true)
	bad := backup
	receipt := *backup.Native
	receipt.Storage += "-different"
	bad.Native = &receipt
	restarted.mu.Lock()
	restarted.backups[key] = bad
	restarted.mu.Unlock()
	if _, err := replicationBackupRecords(target.schema, storageIdentity); err == nil {
		t.Fatal("mismatched cleanup backend did not refuse ownership proof")
	}
	if _, complete := activeBlobReferences(target.schema, false, storageIdentity); complete {
		t.Fatal("blob ownership accepted a mismatched native placement")
	}
	if removed := cleanShards(target.schema, storageIdentity); removed != 0 {
		t.Fatal("ambiguous placement permitted shard deletion")
	}
	read(orphan, "orphan")
	if !bytes.Equal(before, read(header.Content, capture.columns[0].Name)) {
		t.Fatal("ambiguous placement discarded a completed copy")
	}
	restarted.mu.Lock()
	restarted.backups[key] = backup
	restarted.mu.Unlock()
	if removed := cleanShards(target.schema, storageIdentity); removed == 0 {
		t.Fatal("valid placement prevented genuine orphan cleanup")
	}
	if !bytes.Equal(before, read(header.Content, capture.columns[0].Name)) {
		t.Fatal("valid cleanup changed completed-copy bytes")
	}
	// The old descriptor-absent branch remains rooted in System. It does not
	// receive a synthetic tenant placement from this new typed reader.
	legacyResource := header.Resource
	legacyResource.Shard = uuid.NewString()
	restarted.mu.Lock()
	restarted.backups[legacyResource.key()] = replicaBackup{Resource: legacyResource, Content: legacyResource.Shard}
	restarted.mu.Unlock()
	roots, err = replicationBackupRecords(target.schema, storageIdentity)
	if err != nil || len(roots) != 1 || roots[0].Content != header.Content {
		t.Fatal("legacy absent receipt was reinterpreted at the tenant", err)
	}
	systemRoots, err = replicationBackupRecords(capture.catalogInput.home, capture.catalogInput.storage)
	if err != nil || len(systemRoots) != 1 || systemRoots[0].Content != legacyResource.Shard {
		t.Fatal("permanent legacy System retention changed", err)
	}
	replication.Store(previous)
	if err := manager.clearBackup(header.Resource); err != nil {
		t.Fatal(err)
	}
	cleared := replicaRecoveryFixture()
	cleared.id = manager.id
	if err := cleared.loadConfig(reloadConfig()); err != nil {
		t.Fatal(err)
	}
	replication.Store(cleared)
	if removed := cleanShards(target.schema, storageIdentity); removed == 0 {
		t.Fatal("cleared completed copy remained an unowned physical root")
	}
	reader := tenantEngine.ReadColumn(header.Content, capture.columns[0].Name)
	missing, known := reader.(interface{ Missing() bool })
	if !known || !missing.Missing() {
		reader.Close()
		t.Fatal("cleared private copy was not reclaimed")
	}
	reader.Close()
}
