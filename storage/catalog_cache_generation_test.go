/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func TestVirtualCatalogCacheRebuildRetainsLargeValuesAndCanonicalHandle(t *testing.T) {
	createDurabilityTestTable(t, "virtual_catalog_cache_backing", 0)
	db := systemSchema()
	if db.persistence != nil {
		t.Fatal("fixture must exercise the actual backend-less virtual namespace")
	}
	cache, _ := CreateTable(nil, db.Name, ".grp:large_catalog_backing", Cache, false)
	cache.RuntimeOnly = true
	t.Cleanup(func() {
		GlobalCache.Remove(cache)
		db.tables.Remove(cache.Name)
	})
	cache.CreateColumn(nil, "id", "INT", nil, nil)
	cache.CreateColumn(nil, "payload", "TEXT", nil, nil)
	rows := make([][]scm.Scmer, 256)
	for i := range rows {
		rows[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewString(fmt.Sprintf("%04d:%s", i, strings.Repeat("large-catalog-value/", 256)))}
	}
	if got := cache.Insert([]string{"id", "payload"}, rows, nil, scm.NewNil(), false, nil); got != len(rows) {
		t.Fatalf("inserted %d of %d cache rows", got, len(rows))
	}
	for pass := 0; pass < 2; pass++ {
		previous := cache.ActiveShards()[0]
		if result := RebuildTable(cache, true, false, nil); result.err != nil || !result.complete {
			t.Fatalf("cache rebuild %d: %+v", pass, result)
		}
		if db.GetTable(cache.Name) != cache || cache.ActiveShards()[0] == previous {
			t.Fatal("rebuild replaced the canonical table or failed to replace its physical generation")
		}
		seen := make(map[int64]string)
		for _, shard := range cache.ActiveShards() {
			input := shard.initializedColumnInput(cache.bindColumnInput(nil))
			ids := shard.getColumnStorageInput("id", false, input, nil)
			values := shard.getColumnStorageInput("payload", false, input, nil)
			for row := uint32(0); row < shard.main_count; row++ {
				seen[ids.GetValue(row).Int()] = values.GetValue(row).String()
			}
		}
		if len(seen) != len(rows) {
			t.Fatalf("rebuild retained %d of %d rows", len(seen), len(rows))
		}
		for _, row := range rows {
			if seen[row[0].Int()] != row[1].String() {
				t.Fatalf("cache rebuild lost long value %d", row[0].Int())
			}
		}
		// Physical retirement remains idempotent after normal rebuild cleanup.
		previous.RemoveFromDisk()
	}
}

type catalogBackingRetirementProbe struct {
	PersistenceEngine
	columns []string
	logs    []string
}

func (p *catalogBackingRetirementProbe) RemoveColumn(shard, column string) {
	p.columns = append(p.columns, shard+"/"+column)
	p.PersistenceEngine.RemoveColumn(shard, column)
}

func (p *catalogBackingRetirementProbe) RemoveLog(shard string) {
	p.logs = append(p.logs, shard)
	p.PersistenceEngine.RemoveLog(shard)
}

func TestNativeCatalogGenerationRetiresItsExplicitBackendExactlyOnce(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "catalog_explicit_backing_retirement", 0)
	probe := &catalogBackingRetirementProbe{PersistenceEngine: source.schema.persistence}
	home := newDatabase()
	home.Name, home.persistence = source.schema.Name, probe
	shard := NewShard(systemSchemaTables[catalogColumns])
	shard.catalogHome, shard.catalogOwner = home, source.schema.Name
	columns := shard.t.columnDeclarations()
	for _, name := range append(catalogRelationColumns(catalogColumns), blobManifestColumn) {
		file := probe.WriteColumn(shard.uuid.String(), name)
		if _, err := file.Write([]byte("owned generation")); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	shard.RemoveFromDisk()
	shard.RemoveFromDisk()
	if len(probe.columns) != len(columns)+1 || len(probe.logs) != 1 || probe.logs[0] != shard.uuid.String() {
		t.Fatalf("explicit backend retirement was skipped or repeated: columns=%v logs=%v", probe.columns, probe.logs)
	}
	for i, column := range columns {
		if probe.columns[i] != shard.uuid.String()+"/"+column.Name {
			t.Fatal("catalog retirement changed its exact physical column coordinates")
		}
	}
}

// Ordinary native scopes can own group/source MEMORY under the backend-less
// virtual namespace; they are not canonical CACHE tables.
func TestVirtualScopedMemoryRebuildAndPinnedCloseKeepCompleteLongRows(t *testing.T) {
	createDurabilityTestTable(t, "virtual_scoped_memory_backing", 0)
	db := systemSchema()
	scope := scopedCheckpointScope(t)
	target := scopedCheckpointCreate(t, db, ".owned_long_values", scope, false)
	if target.PersistencyMode != Memory || target.relationLifetime != scope || target.isEphemeralQueryTable() {
		t.Fatal("fixture did not create a real non-CACHE native scoped MEMORY relation")
	}
	rows := make([][]scm.Scmer, 256)
	expected := make([]scopedCheckpointRow, len(rows))
	for i := range rows {
		value := fmt.Sprintf("%04d:%s", i, strings.Repeat("scoped-long-value/", 256))
		rows[i] = []scm.Scmer{scm.NewInt(int64(i)), scm.NewString(value)}
		expected[i] = scopedCheckpointRow{int64(i), value}
	}
	target.Insert([]string{"id", "payload"}, rows, nil, scm.NewNil(), false, nil)
	for pass := 0; pass < 2; pass++ {
		previous := target.ActiveShards()[0]
		if result := RebuildTable(target, true, false, nil); result.err != nil || !result.complete {
			t.Fatalf("scoped MEMORY rebuild %d: %+v", pass, result)
		}
		assertScopedCheckpointRows(t, target, expected)
		previous.RemoveFromDisk()
	}
	// Hold an ACTUAL admitted input while close seals the native scope. Closing
	// must wait for that input, rather than dropping the old physical generation.
	_, input, release := target.readDataContext(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1))
	held := true
	defer func() {
		if held {
			release.release()
		}
	}()
	old := target.ActiveShards()[0]
	done := make(chan any, 1)
	go func() { defer func() { done <- recover() }(); scope.close() }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		scope.mu.Lock()
		closing := scope.closing
		scope.mu.Unlock()
		if closing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scope close did not seal admission")
		}
		runtime.Gosched()
	}
	select {
	case cause := <-done:
		t.Fatalf("close returned before its admitted input drained: %v", cause)
	default:
	}
	storage := old.getColumnStorageInput("payload", false, old.initializedColumnInput(input), nil)
	if storage.GetValue(0).String() != expected[0].Payload {
		t.Fatal("scope close changed the actually pinned old input")
	}
	release.release()
	held = false
	select {
	case cause := <-done:
		if cause != nil {
			t.Fatalf("scoped MEMORY cleanup failed: %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("scope close failed to finish after real input release")
	}
	if db.tables.Get(target.Name) != nil || scope.owns(target) {
		t.Fatal("scope cleanup retained its generation")
	}
	if !old.volatilePhysicalGeneration() {
		t.Fatal("detaching the scope changed old physical-generation ownership")
	}
	old.RemoveFromDisk() // late/idempotent retirement after the live registry detached
}

func TestNativeTransitionCompressionKeepsLongPayloadOutOfVirtualBackend(t *testing.T) {
	createDurabilityTestTable(t, "virtual_transition_backing", 0)
	scope := scopedCheckpointScope(t)
	source := scopedCheckpointCreate(t, systemSchema(), ".transition_source_long_values", scope, false)
	transition := newNativeTransitionRelation(source, source.columnDeclarations())
	writer := transition.newWriter()
	expected := make([]string, 256)
	for i := range expected {
		expected[i] = fmt.Sprintf("%04d:%s", i, strings.Repeat("transition-long-value/", 256))
		writer.flush(writer.capture(dataset{scm.NewInt(int64(i)), scm.NewString(expected[i])}), nil)
	}
	transition.prepare() // drains and compresses the real transition writer
	seen := make(map[int64]string)
	for _, shard := range transition.table.Shards {
		input := shard.initializedColumnInput(transition.table.bindColumnInput(nil))
		ids := shard.getColumnStorageInput("id", false, input, nil)
		payload := shard.getColumnStorageInput("payload", false, input, nil)
		for row := uint32(0); row < shard.main_count; row++ {
			seen[ids.GetValue(row).Int()] = payload.GetValue(row).String()
		}
	}
	if len(seen) != len(expected) {
		t.Fatalf("transition retained %d of %d rows", len(seen), len(expected))
	}
	for i, value := range expected {
		if seen[int64(i)] != value {
			t.Fatalf("transition lost long row %d", i)
		}
	}
	transition.clearPayload()
	for _, shard := range transition.table.Shards {
		if !shard.volatilePhysicalGeneration() {
			t.Fatal("retired transition lost its physical owner")
		}
		shard.RemoveFromDisk()
	}
}

func TestOrdinaryPublicMemoryStillRetiresItsBackendCoordinates(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "ordinary_memory_physical_retirement", 0)
	target := scopedCheckpointCreate(t, anchor.schema, "ordinary_memory_files", nil, false)
	probe := &catalogBackingRetirementProbe{PersistenceEngine: anchor.schema.persistence}
	original := anchor.schema.persistence
	anchor.schema.persistence = probe
	defer func() { anchor.schema.persistence = original }()
	shard := target.ActiveShards()[0]
	if shard.volatilePhysicalGeneration() {
		t.Fatal("ordinary public MEMORY was granted native-workspace physical ownership")
	}
	for _, name := range append([]string{"id", "payload"}, blobManifestColumn) {
		file := probe.WriteColumn(shard.uuid.String(), name)
		if _, err := file.Write([]byte("predecessor physical coordinate")); err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	shard.RemoveFromDisk()
	shard.RemoveFromDisk()
	if len(probe.columns) != 3 || len(probe.logs) != 1 {
		t.Fatalf("ordinary MEMORY cleanup changed: columns=%v logs=%v", probe.columns, probe.logs)
	}
}
