/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

func TestSchemaUndoMemorySharesPayloadAndReleasesAtRewind(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-memory-shared", 0)
	payload := strings.Repeat("retained-default/", 16384)
	tbl.AlterColumn(nil, "payload", "default", scm.NewString(payload))
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	point := tx.CreateSavepoint()
	// These distinct immutable headers deliberately share one large value graph.
	for i := 0; i < 24; i++ {
		tbl.AlterColumn(tx, "payload", "comment", scm.NewString(fmt.Sprintf("revision-%d", i)))
	}
	tbl.AlterColumn(tx, "payload", "default", scm.NewString("small"))
	retained := tbl.schema.metadataMemoryBytes.Load() - baseline
	if retained < uint64(len(payload)) {
		t.Fatalf("retained default was not charged: %d", retained)
	}
	// An independent bound: one actual payload plus a generous header/container
	// budget. Charging that payload again for every undo header exceeds it.
	if retained > uint64(len(payload)+(512<<10)) {
		t.Fatalf("shared default graph was charged repeatedly: %d", retained)
	}
	tx.RollbackToSavepoint(point)
	if got := tbl.schema.metadataMemoryBytes.Load() - baseline; got >= uint64(len(payload)) {
		t.Fatalf("rewind retained a detached payload charge: %d", got)
	}
	tx.schemas.mu.Lock()
	tail := tx.schemas.undo[:cap(tx.schemas.undo)]
	for i := len(tx.schemas.undo); i < len(tail); i++ {
		if tail[i].table != nil || tail[i].procedure != nil || tail[i].columns != nil {
			tx.schemas.mu.Unlock()
			t.Fatal("rewound schema backing array still owns a predecessor")
		}
	}
	tx.schemas.mu.Unlock()
	tx.Rollback()
	if actual := tbl.schema.metadataMemoryBytes.Load(); actual != baseline {
		t.Fatalf("terminal schema undo charge: %d, baseline %d", actual, baseline)
	}
}

func TestSchemaUndoMemoryKeepsDistinctEqualAllocations(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-memory-distinct", 0)
	first := strings.Repeat("separate-owners/", 16384)
	second := strings.Clone(first)
	if unsafe.StringData(first) == unsafe.StringData(second) {
		t.Fatal("fixture did not allocate separate value owners")
	}
	tbl.AlterColumn(nil, "payload", "default", scm.NewString(first))
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tbl.AlterColumn(tx, "payload", "default", scm.NewString(second))
	tbl.AlterColumn(tx, "payload", "default", scm.NewString("small"))
	if retained := tbl.schema.metadataMemoryBytes.Load() - baseline; retained < uint64(len(first)+len(second)) {
		t.Fatalf("value equality hid distinct retained allocations: %d", retained)
	}
	tx.Rollback()
	if got := tbl.schema.metadataMemoryBytes.Load(); got != baseline {
		t.Fatalf("rollback leaked schema graph charge: %d", got-baseline)
	}
}

func TestSchemaUndoSourceMemoryKeepsOneActualDefinitionOwner(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-source-memory", 0)
	db := tbl.schema
	definition := &ProcedureDescription{Name: "owned_source", Language: "scm", Source: strings.Repeat("source/", 32768), Parameters: scm.NewNil()}
	if err := definition.initializeSourceMemory(); err != nil {
		t.Fatal(err)
	}
	definition.retainSourceMemory(db)
	db.procedures.Set(definition.Name, definition)
	baseline := db.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.recordProcedure(db, definition.Name)
	if extra := db.metadataMemoryBytes.Load() - baseline; extra > 64<<10 {
		t.Fatalf("undo duplicated an already owned source graph: %d", extra)
	}
	db.procedures.Remove(definition.Name)
	definition.releaseSourceMemory(db)
	if db.metadataMemoryBytes.Load() < baseline {
		t.Fatal("removing the active header lost the undo source owner")
	}
	tx.Rollback()
	if db.procedures.Get(definition.Name) != definition || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("source ownership did not transfer back on rollback")
	}
	db.procedures.Remove(definition.Name)
	definition.releaseSourceMemory(db)
	if db.metadataMemoryBytes.Load() != 0 {
		t.Fatal("source and schema undo owners did not drain")
	}
}

func TestSchemaUndoPreservesCurrentRuntimeCacheLifecycle(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-runtime-cache", 1)
	options := scm.NewSlice([]scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)})
	if !tbl.CreateColumn(nil, ".old_cache", "INT", nil, options.Slice()) {
		t.Fatal("old cache was not created")
	}
	old := tbl.Columns[len(tbl.Columns)-1]
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	point := tx.CreateSavepoint()
	tbl.AlterColumn(tx, "payload", "comment", scm.NewString("private comment"))
	if !tbl.CreateColumn(tx, "added_logical", "INT", nil, nil) {
		t.Fatal("logical declaration was not added")
	}
	compute := scm.Eval(scm.Read("runtime cache undo", `(lambda (id) (+ id 1))`, true), &scm.Globalenv)
	nativeCreateColumn(NewTableScmer(tbl), scm.NewString(".live_cache"), scm.NewString("INT"), scm.NewSlice(nil), options, scm.NewSlice([]scm.Scmer{scm.NewString("id")}), compute, scm.NewNil())
	var live *column
	for _, c := range tbl.Columns {
		if c.displayName() == ".live_cache" {
			live = c
		}
	}
	if live == nil {
		t.Fatal("new runtime cache was not published")
	}
	shard := tbl.ActiveShards()[0]
	shard.mu.RLock()
	liveStorage := shard.columns[live.Name]
	shard.mu.RUnlock()
	if result := old.evict(evictFull, 0, nil); !result.success || !result.fullyEvicted {
		t.Fatalf("old cache was not evicted: %+v", result)
	}
	tx.RollbackToSavepoint(point)
	foundLive := false
	for _, c := range tbl.Columns {
		if c == old || c.displayName() == "added_logical" {
			t.Fatal("undo resurrected evicted cache or retained logical ADD")
		}
		if c == live {
			foundLive = true
		}
	}
	if !foundLive {
		t.Fatal("undo retired a current independently owned cache")
	}
	shard.mu.RLock()
	restoredStorage, oldStorage := shard.columns[live.Name], shard.columns[old.Name]
	shard.mu.RUnlock()
	if restoredStorage != liveStorage || oldStorage != nil {
		t.Fatal("schema undo replaced runtime cache payload ownership")
	}
	got := tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{live.Name},
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(values[0].Int() + values[1].Int()) }), scm.NewInt(0),
		scm.NewFunc(func(values ...scm.Scmer) scm.Scmer { return scm.NewInt(values[0].Int() + values[1].Int()) }), false)
	if got.Int() != 2 {
		t.Fatalf("valid retained cache dependency returned %v", got)
	}
	tx.Rollback()
	GlobalCache.Remove(old)
}

func TestSchemaUndoMemoryRetainsRetiredPlannerMetadata(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "schema-undo-planner-metadata", 0)
	var prior *column
	for _, c := range tbl.Columns {
		if c.Name == "payload" {
			prior = c
		}
	}
	stats := &columnPlannerStatistics{Source: strings.Repeat("retained-advisory/", 16384), KeyFrequency: &keyFrequencyStatistics{top: []keyFrequencyEntry{{key: 1, count: 2}}}}
	prior.PlannerStats.Store(stats)
	tbl.schema.schemalock.Lock()
	tbl.publishShowColumnsSnapshot(true)
	tbl.schema.schemalock.Unlock()
	baseline := tbl.schema.metadataMemoryBytes.Load()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	before := storedColumnTypeOf(prior)
	shape := func(collation string) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewString(before.Type), scm.NewSlice(nil), scm.NewBool(before.Nullable), scm.NewString(collation)})
	}
	input := scm.NewSlice([]scm.Scmer{prior.Default, scm.NewString(prior.DefaultExpression), scm.NewString(prior.DefaultName), scm.NewBool(prior.DefaultDeferred)})
	tx.alterPublicStoredColumn(tbl, prior.Name, "comparison_declaration", scm.NewSlice([]scm.Scmer{shape("utf8mb4_bin"), shape(before.Collation), scm.NewNil(), input}))
	if retained := tbl.schema.metadataMemoryBytes.Load() - baseline; retained < uint64(len(stats.Source)) {
		t.Fatalf("retired column statistics lost their actual undo owner: %d", retained)
	}
	tx.Rollback()
	if got := tbl.schema.metadataMemoryBytes.Load(); got != baseline {
		t.Fatalf("retired planner metadata charge survived rollback: %d", got-baseline)
	}
}
