/*
	Copyright (C) 2026 MemCP Contributors

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These controls own new generation-private files from the actual native
// catalog writer. They test cleanup completion, not a source/read permission.
// The existing pinned-topology regression supplies the public reader lifecycle.
type catalogCompletionPersistence struct {
	PersistenceEngine
	target    string
	fail      atomic.Bool
	checkRoot bool
	rootLost  atomic.Bool
	columns   atomic.Int64
	logs      atomic.Int64
	done      chan struct{}
	once      sync.Once
}

func (p *catalogCompletionPersistence) RemoveColumn(shard, column string) {
	if shard == p.target {
		if p.checkRoot {
			if _, kept := retiringCatalogGenerations.Load(shard); !kept {
				p.rootLost.Store(true)
			}
		}
		if p.fail.Load() {
			panic(errors.New("controlled catalog removal failure"))
		}
		p.columns.Add(1)
	}
	p.PersistenceEngine.RemoveColumn(shard, column)
}

func (p *catalogCompletionPersistence) RemoveLog(shard string) {
	p.PersistenceEngine.RemoveLog(shard)
	if shard == p.target {
		p.logs.Add(1)
		p.once.Do(func() { close(p.done) })
	}
}

func catalogCompletionFixture(t *testing.T, name string) (*storageShard, *catalogCompletionPersistence) {
	t.Helper()
	owner, _ := createDurabilityTestTable(t, name, 0)
	shard := buildDiskShard(owner.schema, catalogColumns, nil, true)
	backend := shard.home()
	probe := &catalogCompletionPersistence{PersistenceEngine: backend.persistence, target: shard.uuid.String(), done: make(chan struct{})}
	// Exact same physical backend, independently owned private generation only;
	// no global persistence pointer or public catalog topology is replaced.
	home := newDatabase()
	home.Name, home.persistence = backend.Name, probe
	shard.catalogHome = home
	t.Cleanup(func() {
		probe.fail.Store(false)
		retiringCatalogGenerations.Delete(shard.uuid.String())
		GlobalCache.Remove(shard)
		discardUnpublishedShard(shard)
	})
	return shard, probe
}

func catalogCompletionFilePresent(shard *storageShard) bool {
	reader := shard.home().persistence.ReadColumn(shard.uuid.String(), "schema_name")
	defer reader.Close()
	if missing, known := reader.(interface{ Missing() bool }); known {
		return !missing.Missing()
	}
	// Actual FileStorage fixture: a non-ErrorReader is a successful file open.
	return true
}

func TestCatalogRetirementRootCoversPhysicalRemovalAndThenReleases(t *testing.T) {
	shard, probe := catalogCompletionFixture(t, "catalog-completion-success")
	probe.checkRoot = true
	if !catalogCompletionFilePresent(shard) {
		t.Fatal("native catalog writer did not create its actual column file")
	}
	retireCatalogGenerations([]replacedShardGeneration{{shard: shard, drained: closedCatalogGeneration}})
	if probe.rootLost.Load() || probe.columns.Load() != int64(len(shard.t.columnDeclarations())+1) || probe.logs.Load() != 1 {
		t.Fatal("catalog GC root disappeared before complete physical removal")
	}
	if _, kept := retiringCatalogGenerations.Load(shard.uuid.String()); kept || catalogCompletionFilePresent(shard) {
		t.Fatal("completed native removal retained its GC root or column file")
	}
	if err := cleanupReplacedShardGeneration(replacedShardGeneration{shard: shard, drained: closedCatalogGeneration}, "completed fixture"); err != nil || probe.logs.Load() != 1 {
		t.Fatal("completed physical removal was not idempotent")
	}
}

func TestGenericRetirementBatchRetainsItsAsynchronousDrainContract(t *testing.T) {
	shard, probe := catalogCompletionFixture(t, "catalog-completion-batch")
	drain := make(chan struct{})
	release := sync.OnceFunc(func() { close(drain) })
	defer func() {
		release()
		select {
		case <-probe.done:
		case <-time.After(2 * time.Second):
			t.Error("queued cleanup did not drain before fixture teardown")
		}
	}()
	// The generic API acknowledges queuing without claiming physical completion.
	if failures := cleanupReplacedShardGenerations([]replacedShardGeneration{{shard: shard, drained: drain}}, "queued fixture"); len(failures) != 0 {
		t.Fatal("generic batch changed its accepted asynchronous contract")
	}
	if probe.columns.Load() != 0 || !catalogCompletionFilePresent(shard) {
		t.Fatal("queued cleanup removed a generation before its drain")
	}
	release()
	select {
	case <-probe.done:
	case <-time.After(2 * time.Second):
		t.Fatal("released generic generation did not reach actual file removal")
	}
	if catalogCompletionFilePresent(shard) || probe.columns.Load() != int64(len(shard.t.columnDeclarations())+1) {
		t.Fatal("generic queued cleanup did not finish its complete actual generation")
	}
}

func TestCatalogRemovalFailureRetainsItsGCAnchor(t *testing.T) {
	shard, probe := catalogCompletionFixture(t, "catalog-completion-failure")
	probe.checkRoot = true
	probe.fail.Store(true)
	retireCatalogGenerations([]replacedShardGeneration{{shard: shard, drained: closedCatalogGeneration}})
	if probe.rootLost.Load() {
		t.Fatal("removal error lost its GC anchor before refusal")
	}
	if kept, present := retiringCatalogGenerations.Load(shard.uuid.String()); !present || kept != shard || !catalogCompletionFilePresent(shard) || probe.logs.Load() != 0 {
		t.Fatal("failed physical removal was acknowledged as complete")
	}
	// No retry is fabricated here. Existing RemoveFromDisk cleanupOnce consumes
	// a failed attempt; production has no retry sweep for this map. The fixture
	// owns explicit unpublished discard, which is not an administrative API.
}
