/*
Copyright (C) 2024-2026  Carl-Philip Hänsch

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

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"github.com/google/uuid"
)

// v1 could omit bang-prefixed legacy references and could be overwritten by
// an unchanged, partially loaded shard. It is not a deletion proof. Discover
// references from committed columns once and publish a v2 manifest instead.
const blobManifestColumn = ".blobrefs-v2"

const blobManifestHeader = "memcp-blob-references-v2\n"

// CleanDatabase removes only disk objects proven unowned by the complete active
// generation. It serializes against rebuild/repartition publication, but does
// not stop ordinary queries or DML. complete reports whether the ownership scan
// could prove every active generation's references (false means this pass
// deleted nothing and should simply be retried later).
func CleanDatabase(db *database) (blobsDeleted, shardsDeleted int, complete bool) {
	if sharedClusterDatabase(db.Name) {
		return 0, 0, false
	} // no cluster-wide delete proof in S

	// Startup cleanup runs immediately after the lazy database catalog is
	// discovered. An unloaded schema is not an empty schema: load its committed
	// topology before proving that any disk object is unowned.
	// Replication starts after the frontend discovers schemas. Until its
	// durable ownership/backup directory is loaded, startup cannot prove that
	// an apparently old UUID is unowned.
	if replicationStarting.Load() && replication.Load() == nil && validReplicaDatabase(db.Name) {
		return 0, 0, false
	}
	db.ensureLoaded()
	db.definitionMu.RLock()
	defer db.definitionMu.RUnlock()
	if db.schemaExportPending.Load() {
		return 0, 0, false
	}
	db.persistenceLifecycle.Lock()
	defer db.persistenceLifecycle.Unlock()
	storageIdentity := db.persistence.StorageIdentity()
	if r := replication.Load(); r != nil && (validReplicaDatabase(db.Name) || db.Name == "system") {
		publication := r.resourceCell(mosiResource{Database: db.Name})
		publication.importPublication.Lock()
		defer publication.importPublication.Unlock()
		pending := false
		r.imports.Range(func(_, value any) bool {
			transfer := value.(*replicaImport)
			pending = transfer.home == db || transfer.home == nil && transfer.header.Resource.Database == db.Name
			return !pending
		})
		if pending {
			return 0, 0, false
		}
	}
	if replication.Load() != nil && GetDatabase(db.Name) != db {
		return 0, 0, false
	}
	if replicationRetainsCatalogs(db.Name) {
		return 0, 0, false
	}
	blobsDeleted, complete = cleanBlobs(db, storageIdentity)
	shardsDeleted = cleanShards(db, storageIdentity)
	return
}

// cleanBlobs deletes a blob only when every active persistent shard generation
// has supplied a valid ownership manifest. The refcount table is operational
// metadata and can lag after a crash, so it is never proof that deletion is
// safe. Missing legacy manifests are reconstructed from committed column files;
// corrupt manifests and all ambiguous I/O failures remain a fail-closed no-op.
func cleanBlobs(db *database, storageIdentity string) (deleted int, complete bool) {
	if db.schemaExportPending.Load() {
		return 0, false
	}
	references, complete := activeBlobReferences(db, true, storageIdentity)
	if !complete {
		fmt.Printf("blob cleanup %s: ownership check incomplete; retaining all blobs\n", db.Name)
		return 0, false
	}

	db.persistence.WalkBlobs(func(hash string) {
		defer db.lockBlobRef(hash)()
		if _, live := references[hash]; !live {
			db.persistence.DeleteBlob(hash)
			deleted++
		}
	})
	return deleted, true
}

// BlobInventory describes listed objects, not payload readability or integrity.
// Missing hashes are sorted for deterministic diagnostics. An incomplete scan
// raises an error instead of returning a potentially misleading partial report.
type BlobInventory struct {
	Referenced   int
	Listed       int
	Unreferenced int
	Missing      []string
}

// AuditBlobInventory is an explicit maintenance operation. It reads generation
// metadata and lists object names, never fetching blob payloads or deleting data.
// The exclusive lifecycle capability keeps publication and cleanup out of the
// snapshot. Ordinary row reads/writes do not participate in this lock.
func AuditBlobInventory(db *database) BlobInventory {
	db.ensureLoaded()
	db.persistenceLifecycle.Lock()
	defer db.persistenceLifecycle.Unlock()
	storageIdentity := db.persistence.StorageIdentity()
	references, complete := activeBlobReferences(db, false, storageIdentity)
	if !complete {
		panic("blob inventory: incomplete generation references for database " + db.Name)
	}
	result := BlobInventory{Referenced: len(references)}
	// Keep the reference set intact: repeated backend listings must not turn a
	// live object into an apparent orphan. The bool only records whether seen.
	seen := make(map[string]bool, len(references))
	for hash := range references {
		seen[hash] = false
	}
	db.persistence.WalkBlobs(func(hash string) {
		result.Listed++
		if _, live := seen[hash]; live {
			seen[hash] = true
		} else {
			result.Unreferenced++
		}
	})
	for hash, present := range seen {
		if !present {
			result.Missing = append(result.Missing, hash)
		}
	}
	sort.Strings(result.Missing)
	return result
}

func activeBlobReferences(db *database, persistManifests bool, storageIdentity string) (map[string]struct{}, bool) {
	backups, err := replicationBackupRecords(db, storageIdentity)
	if err != nil {
		return nil, false
	}
	db.schemalock.RLock()
	defer db.schemalock.RUnlock()
	references := make(map[string]struct{})
	for _, table := range db.tables.GetAll() {
		if table.Name == ".blobs" || table.PersistencyMode == Memory || table.PersistencyMode == Cache {
			continue
		}
		for _, shard := range table.ActiveShards() {
			if shard == nil {
				continue
			}
			reader := db.persistence.ReadColumn(shard.uuid.String(), blobManifestColumn)
			if missing, known := reader.(interface{ Missing() bool }); known && missing.Missing() {
				reader.Close()
				legacyReferences, ok := backfillBlobManifest(shard, persistManifests)
				if !ok {
					return nil, false
				}
				for hash := range legacyReferences {
					references[hash] = struct{}{}
				}
				continue
			}
			manifestReferences, ok := readBlobManifest(reader)
			if !ok {
				return nil, false
			}
			for hash := range manifestReferences {
				references[hash] = struct{}{}
			}
		}
	}
	for _, record := range backups {
		if record.Resource.Table == ".blobs" {
			continue
		}
		manifest, valid := readBlobManifest(db.persistence.ReadColumn(record.Content, blobManifestColumn))
		if !valid {
			return nil, false
		}
		for hash := range manifest {
			references[hash] = struct{}{}
		}
	}
	for _, shard := range registeredClusterShards(db.Name) {
		if shard.t.Name == ".blobs" || shard.t.PersistencyMode == Memory || shard.t.PersistencyMode == Cache {
			continue
		}
		manifest, valid := readBlobManifest(db.persistence.ReadColumn(shard.uuid.String(), blobManifestColumn))
		if !valid {
			return nil, false
		}
		for hash := range manifest {
			references[hash] = struct{}{}
		}
	}
	return references, true
}

func readBlobManifest(reader io.ReadCloser) (map[string]struct{}, bool) {
	defer reader.Close()
	references := make(map[string]struct{})
	scanner := bufio.NewScanner(reader)
	if !scanner.Scan() || scanner.Text()+"\n" != blobManifestHeader || !scanner.Scan() {
		return nil, false
	}
	expectedChecksum, err := hex.DecodeString(scanner.Text())
	if err != nil || len(expectedChecksum) != sha256.Size {
		return nil, false
	}
	hasher := sha256.New()
	for scanner.Scan() {
		hash := strings.TrimSpace(scanner.Text())
		if decoded, err := hex.DecodeString(hash); err != nil || len(decoded) != sha256.Size {
			return nil, false
		}
		hasher.Write([]byte(hash + "\n"))
		references[hash] = struct{}{}
	}
	if scanner.Err() != nil || !bytes.Equal(hasher.Sum(nil), expectedChecksum) {
		return nil, false
	}
	return references, true
}

// backfillBlobManifest upgrades one legacy active generation without loading
// blob payloads or forcing a rebuild. It inspects only committed column files,
// deserializes reference-bearing OverlayBlob/compute-proxy columns, and then
// optionally publishes the same checksummed manifest used by new generations.
// Explicit inventory audits only inspect metadata and do not publish a backfill.
func backfillBlobManifest(shard *storageShard, persistManifest bool) (references map[string]struct{}, ok bool) {
	if shard == nil || shard.t == nil || shard.t.schema == nil {
		return nil, false
	}
	references = make(map[string]struct{})
	for _, column := range shard.t.Columns {
		if column.IsTemp {
			continue
		}
		reader := shard.home().persistence.ReadColumn(shard.uuid.String(), column.Name)
		if missing, known := reader.(interface{ Missing() bool }); known && missing.Missing() {
			reader.Close()
			// Backends may wrap the reader for metering or transport. Their
			// native missing-object contract still represents sparse NULLs;
			// a concrete reader type must not change manifest ownership.
			continue
		}
		var magic uint8
		if err := binary.Read(reader, binary.LittleEndian, &magic); err != nil {
			reader.Close()
			return nil, false
		}
		if magic != 31 && magic != 50 {
			reader.Close()
			continue
		}
		storageType, known := storages[magic]
		if !known {
			reader.Close()
			return nil, false
		}
		storage := reflect.New(storageType).Interface().(ColumnStorage)
		count, decoded := deserializeReferenceStorage(storage, reader)
		reader.Close()
		if !decoded {
			return nil, false
		}
		appendColumnBlobReferences(storage, references, count)
	}
	if persistManifest && !tryWriteBlobManifestReferences(shard, references) {
		return nil, false
	}
	return references, true
}

func deserializeReferenceStorage(storage ColumnStorage, reader io.Reader) (count uint32, ok bool) {
	defer func() {
		if recover() != nil {
			count, ok = 0, false
		}
	}()
	decoded := storage.Deserialize(reader)
	if uint(uint32(decoded)) != decoded {
		return 0, false
	}
	return uint32(decoded), true
}

func tryWriteBlobManifestReferences(shard *storageShard, references map[string]struct{}) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	writeBlobManifestReferences(shard, references)
	return true
}

func writeBlobManifest(shard *storageShard) {
	if shard == nil || shard.t == nil || shard.t.schema == nil || shard.uuid == uuid.Nil {
		return
	}
	if shard.t.PersistencyMode == Memory || shard.t.PersistencyMode == Cache || shard.t.Name == ".blobs" {
		return
	}
	references := make(map[string]struct{})
	for _, column := range shard.columns {
		appendColumnBlobReferences(column, references, shard.main_count)
	}
	writeBlobManifestReferences(shard, references)
}

// appendColumnBlobReferences follows persisted storage wrappers. This keeps
// manifests complete when a computed column compresses to OverlayBlob rather
// than exposing that overlay as the shard's top-level storage.
func appendColumnBlobReferences(storage ColumnStorage, references map[string]struct{}, count uint32) {
	switch typed := storage.(type) {
	case *OverlayBlob:
		typed.appendBlobReferences(references, count)
	case *StorageComputeProxy:
		typed.mu.RLock()
		if typed.main != nil {
			appendColumnBlobReferences(typed.main, references, count)
		}
		typed.mu.RUnlock()
	}
}

func writeBlobManifestReferences(shard *storageShard, references map[string]struct{}) {
	hashes := make([]string, 0, len(references))
	for hash := range references {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	body := ""
	if len(hashes) > 0 {
		body = strings.Join(hashes, "\n") + "\n"
	}
	checksum := sha256.Sum256([]byte(body))
	writer := shard.home().persistence.WriteColumn(shard.uuid.String(), blobManifestColumn)
	manifest := blobManifestHeader + hex.EncodeToString(checksum[:]) + "\n" + body
	if _, err := writer.Write([]byte(manifest)); err != nil {
		_ = writer.Close()
		panic(err)
	}
	finishColumnWrite(writer, shard.durableColumns())
}

// cleanShards deletes shard column/log files whose UUID is not in any active shard.
// Reads the active UUID set from in-memory table structures (always current),
// under schemalock.RLock to prevent concurrent DDL from modifying the table map.
func cleanShards(db *database, storageIdentity string) int {
	if db.schemaExportPending.Load() {
		return 0
	}
	epoch := catalogPublicationEpoch.Load()
	if catalogPublications.Load() != 0 {
		return 0
	}
	// Enumerate before proving ownership. Any publication beginning after the
	// proof creates fresh UUIDs, which cannot be among these candidates.
	var candidates []string
	db.persistence.WalkShardFiles(func(name string) {
		if extractShardUUID(name) != "" {
			candidates = append(candidates, name)
		}
	})
	backups, err := replicationBackupRecords(db, storageIdentity)
	if err != nil {
		return 0 // ambiguous completed placement is never a deletion proof
	}
	db.schemalock.RLock()
	// Collect active UUIDs from in-memory shards under read-lock.
	activeUUIDs := map[string]bool{}
	for _, t := range db.tables.GetAll() {
		for _, s := range t.ActiveShards() {
			if s != nil {
				activeUUIDs[s.uuid.String()] = true
			}
		}
	}
	for _, record := range backups {
		activeUUIDs[record.Content] = true
	}
	for _, shard := range registeredClusterShards(db.Name) {
		activeUUIDs[shard.uuid.String()] = true
	}
	db.schemalock.RUnlock()
	// Reading durable anchors can involve remote backends. No schema or
	// publication lock is retained while collecting these roots.
	for _, id := range db.catalogShardIDs() {
		activeUUIDs[id] = true
	}
	if catalogPublications.Load() != 0 || catalogPublicationEpoch.Load() != epoch {
		return 0
	}

	deleted := 0
	for _, name := range candidates {
		uuid := extractShardUUID(name)
		if !activeUUIDs[uuid] {
			db.persistence.DeleteShardFile(name)
			deleted++
		}
	}
	return deleted
}

// extractShardUUID returns the UUID prefix from a shard filename.
// Column files: "<uuid>-<colhash>" — the 37th character is '-'.
// Log files:    "<uuid>.log*"      — the 37th character is '.'.
// UUID is always exactly 36 chars (8-4-4-4-12 with hyphens).
// Returns "" if the name doesn't look like a shard file.
func extractShardUUID(name string) string {
	if len(name) <= 36 {
		return ""
	}
	switch name[36] {
	case '-', '.':
		return name[:36]
	}
	return ""
}

// Clean runs CleanDatabase on all loaded databases and returns a summary string.
func Clean() string {
	totalBlobs, totalShards := 0, 0
	incomplete := 0
	for _, db := range databases.GetAll() {
		// Background cleanup must not load an unused database just to reclaim
		// disk space. A published namespace is only an admission hint:
		// CleanDatabase still joins the load barrier and proves ownership.
		if db.legacyCatalog.Load() == nil {
			continue
		}
		b, s, complete := CleanDatabase(db)
		totalBlobs += b
		totalShards += s
		if !complete {
			incomplete++
		}
	}
	if incomplete > 0 {
		return fmt.Sprintf("cleaned %d orphaned blobs, %d orphaned shard files (%d database(s) skipped: ownership check incomplete, retry later)", totalBlobs, totalShards, incomplete)
	}
	return fmt.Sprintf("cleaned %d orphaned blobs, %d orphaned shard files", totalBlobs, totalShards)
}
