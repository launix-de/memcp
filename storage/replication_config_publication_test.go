// Copyright (C) 2026 Carl-Philip Haensch
// SPDX-License-Identifier: GPL-3.0-or-later
package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/launix-de/memcp/scm"
)

// These tests deliberately exercise native lock and callback failures. Keep
// their workers in the existing test binary's child process: the parent owns
// TMPDIR, waits for exit (or kill), then removes the fixture. No compiler or
// engine server is started by this helper.
func configPublicationTestChild(t *testing.T) bool {
	t.Helper()
	const childEnv = "MEMCP_CONFIG_PUBLICATION_TEST_CHILD"
	if os.Getenv(childEnv) == t.Name() {
		return false
	}
	limit := 90 * time.Second
	if deadline, ok := t.Deadline(); ok && time.Until(deadline)-5*time.Second < limit {
		limit = time.Until(deadline) - 5*time.Second
	}
	if limit <= time.Second {
		t.Fatal("insufficient parent test deadline for native child")
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	command := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.timeout="+(limit-time.Second).String())
	fixture := t.TempDir()
	command.Env = append(os.Environ(), childEnv+"="+t.Name(), "MEMCP_CONFIG_PUBLICATION_TEST_BASE="+fixture, "TMPDIR="+fixture)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("native config child: %v\n%s", err, output)
	}
	return true
}

func configPublicationTestTable(t *testing.T, name string) (*table, *database) {
	t.Helper()
	// Parent owns deletion after the entire child has exited. The usual
	// durability helper removes its directory in child cleanup, which could
	// race a stuck worker after a fatal assertion.
	Basepath = os.Getenv("MEMCP_CONFIG_PUBLICATION_TEST_BASE")
	if Basepath == "" {
		t.Fatal("native config fixture requires its parent-owned directory")
	}
	Init(scm.Globalenv)
	LoadDatabases()
	CreateDatabase(name, false)
	config, _ := CreateTable(nil, name, "config", Safe, false)
	for _, column := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, column, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	reopened := newDatabase()
	reopened.Name, reopened.persistence, reopened.srState = name, config.schema.persistence, COLD
	t.Cleanup(reopened.closeTransactionLog)
	return config, reopened
}

// loadConfig intentionally coalesces forwarded resource aliases. Assert the
// complete underlying native rows too, so that coalescing cannot hide an old
// non-tombstoned copy or a leaked row from a rolled-back replacement.
func assertConfigPublicationRawRows(t *testing.T, config *table, node string, want map[string]replicaConfigEntry) {
	t.Helper()
	type rawRow struct{ node, key, value string }
	var rows []rawRow
	var rowsMu sync.Mutex
	filter := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewBool(args[0].String() == node) })
	collect := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		rowsMu.Lock()
		rows = append(rows, rawRow{args[1].String(), args[2].String(), args[3].String()})
		rowsMu.Unlock()
		return scm.NewInt(args[0].Int() + 1)
	})
	combine := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewInt(args[0].Int() + args[1].Int()) })
	config.scan(nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, []string{"node"}, filter,
		[]string{"node", "key", "value"}, collect, scm.NewInt(0), combine, false)
	rowsMu.Lock()
	defer rowsMu.Unlock()
	if len(rows) != len(want) {
		t.Errorf("raw config has %d node/key rows, want %d: %+v", len(rows), len(want), rows)
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.node != node || seen[row.key] {
			t.Errorf("raw config wrong node or duplicate key: %+v", row)
		}
		seen[row.key] = true
		entry, ok := want[row.key]
		if !ok {
			t.Errorf("unexpected raw config row: %+v", row)
			continue
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		if row.value != string(encoded) {
			t.Errorf("raw config (%q,%q) value %s, want %s", row.node, row.key, row.value, encoded)
		}
	}
	for key := range want {
		if !seen[key] {
			t.Errorf("missing raw config (%q,%q)", node, key)
		}
	}
}

// Multi-row ACID replacement holds invisible native UNIQUE reservations until
// commit. A same-node one-row upsert must be ordered with that decision, rather
// than turning an ordinary metadata publication into a replication disconnect.
func TestReplicationConfigConcurrentNativeBatchesAndSingleUpserts(t *testing.T) {
	if configPublicationTestChild(t) {
		return
	}
	config, reopened := configPublicationTestTable(t, "treplica_config_publications")
	first, second := replicaRecoveryFixture(), replicaRecoveryFixture()
	first.config, second.config = config, config
	var workers sync.WaitGroup
	errors := make(chan error, 16)
	start := make(chan struct{})
	for _, manager := range []*replicationManager{first, second} {
		for worker := 0; worker < 4; worker++ {
			workers.Add(1)
			go func(r *replicationManager, worker int) {
				defer workers.Done()
				<-start
				for iteration := 0; iteration < 16; iteration++ {
					value := (worker+iteration)%2 == 0
					left := replicaConfigEntry{Kind: "retired", Name: "left", Value: value}
					right := replicaConfigEntry{Kind: "retired", Name: "right", Value: !value}
					var err error
					if iteration%2 == 0 {
						err = r.writeConfig(left, right)
					} else {
						err = r.writeConfig(left)
					}
					if err != nil {
						errors <- fmt.Errorf("node %s worker %d iteration %d: %w", r.id, worker, iteration, err)
						return
					}
				}
			}(manager, worker)
		}
	}
	close(start)
	workers.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	// Set an exact terminal state after all overlapping publications, then
	// reload the real native WAL. Each node owns an independent config domain.
	for i, manager := range []*replicationManager{first, second} {
		if err := manager.writeConfig(replicaConfigEntry{Kind: "retired", Name: "left", Value: i == 0}, replicaConfigEntry{Kind: "retired", Name: "right", Value: i != 0}); err != nil {
			t.Fatal(err)
		}
	}
	reopened.ensureLoaded()
	persisted := reopened.tables.Get("config")
	for i, manager := range []*replicationManager{first, second} {
		loaded := replicaRecoveryFixture()
		loaded.id = manager.id
		if err := loaded.loadConfig(persisted); err != nil {
			t.Fatal(err)
		}
		if len(loaded.directory.Retired) != 2 || loaded.directory.Retired["left"] != (i == 0) || loaded.directory.Retired["right"] != (i != 0) {
			t.Fatalf("node %s reloaded wrong complete values: %+v", manager.id, loaded.directory.Retired)
		}
		if len(loaded.directory.Records) != 0 {
			t.Fatal("config reload fabricated MOSI rights")
		}
	}
	if persisted.CountExact() != 4 {
		t.Fatalf("native UNIQUE domain has %d rows, want four node/key pairs", persisted.CountExact())
	}
}

func TestReplicationConfigPublishesRAMAfterNativeWriteWithoutDirectoryLock(t *testing.T) {
	if configPublicationTestChild(t) {
		return
	}
	config, _ := configPublicationTestTable(t, "treplica_config_publish_order")
	r := replicaRecoveryFixture()
	r.config = config
	if err := r.storeConfig(replicaConfigEntry{Kind: "retired", Name: "peer", Value: false}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	callback := scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		// Native callbacks/IO may need the normal directory owner. Keeping
		// that mutex through config persistence would invert existing owners.
		if !r.mu.TryLock() {
			panic("config native callback inherited directory mutex")
		}
		r.mu.Unlock()
		close(entered)
		<-release
		return scm.NewNil()
	})
	config.AddTrigger(TriggerDescription{Name: "pause_config_write", Timing: BeforeUpdate, Func: callback})
	done := make(chan error, 1)
	joined := false
	defer func() {
		releaseOnce.Do(func() { close(release) })
		if !joined {
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Error("publication worker did not retire")
			}
		}
	}()
	go func() { done <- r.storeConfig(replicaConfigEntry{Kind: "retired", Name: "peer", Value: true}) }()
	select {
	case <-entered:
	case err := <-done:
		joined = true
		t.Fatalf("publication ended before native callback: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("publication did not reach native callback")
	}
	r.mu.Lock()
	pending := r.directory.Retired["peer"]
	r.mu.Unlock()
	if pending {
		t.Error("RAM publication overtook its native write")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-done:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("publication did not drain")
	}
	r.mu.Lock()
	complete := r.directory.Retired["peer"]
	r.mu.Unlock()
	if !complete {
		t.Fatal("native write completed without matching RAM publication")
	}
	loaded := replicaRecoveryFixture()
	loaded.id = r.id
	if err := loaded.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if !loaded.directory.Retired["peer"] {
		t.Fatal("native row disagrees with completed RAM publication")
	}
}

func TestReplicationConfigFailedReplacementReleasesPublicationOwner(t *testing.T) {
	if configPublicationTestChild(t) {
		return
	}
	config, _ := configPublicationTestTable(t, "treplica_config_publish_failure")
	r := replicaRecoveryFixture()
	r.config = config
	original := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	if err := r.saveBackup(original, original.Shard, nil); err != nil {
		t.Fatal(err)
	}
	oldKey := "backup/" + original.key()
	oldEntry := replicaConfigEntry{Kind: "backup", Name: original.key(), Backup: &replicaBackup{Resource: original, Content: original.Shard}}
	assertConfigPublicationRawRows(t, config, r.id, map[string]replicaConfigEntry{oldKey: oldEntry})
	// Hold a genuine native ACID reservation for the second batch entry's
	// replacement value. An additional fixture UNIQUE key makes that update
	// exercise the native reservation owner even though its old PRIMARY row
	// remains visible. BEFORE INSERT errors are not an error injector here:
	// the current upsert API classifies every collision callback as IGNORE.
	if !createTableKey(config, uniqueKey{Id: "fixture_value", Cols: []string{"value"}}, nil) {
		t.Fatal("native failure fixture did not create its value UNIQUE key")
	}
	tombstone, err := json.Marshal(replicaConfigEntry{Kind: "backup", Name: original.key()})
	if err != nil {
		t.Fatal(err)
	}
	blocker := NewTxContext(TxACID)
	defer blocker.Rollback()
	if got := config.Insert([]string{"node", "key", "value"}, [][]scm.Scmer{{
		scm.NewString(r.id + "/blocker"), scm.NewString("fixture/reserved-tombstone"), scm.NewString(string(tombstone)),
	}}, nil, scm.NewNil(), false, nil, blocker); got != 1 {
		t.Fatalf("native blocker inserted %d rows, want one", got)
	}
	assertConfigPublicationRawRows(t, config, r.id, map[string]replicaConfigEntry{oldKey: oldEntry})
	next := uuid.NewString()
	failedDone, done := make(chan error, 1), make(chan error, 1)
	failedJoined, freshJoined := false, true
	defer func() {
		// Release native contention before joining either bounded worker.
		blocker.Rollback()
		for _, worker := range []struct {
			done   <-chan error
			joined bool
		}{{failedDone, failedJoined}, {done, freshJoined}} {
			if !worker.joined {
				select {
				case <-worker.done:
				case <-time.After(15 * time.Second):
					t.Error("config replacement worker did not retire")
				}
			}
		}
	}()
	go func() { failedDone <- r.saveBackup(original, next, nil) }()
	select {
	case err := <-failedDone:
		failedJoined = true
		if err == nil || !strings.Contains(err.Error(), "Concurrent UNIQUE reservation") {
			t.Fatalf("replacement did not report its native reservation conflict: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("conflicting native replacement did not finish")
	}
	r.mu.Lock()
	retained := r.backups[r.resourceKey(original)]
	r.mu.Unlock()
	if retained.Content != original.Shard {
		t.Fatalf("failed native replacement published new RAM copy: %+v", retained)
	}
	// Exact old row remains; absence of the new key is mandatory. Counting
	// loadConfig's coalesced map alone cannot establish either property.
	assertConfigPublicationRawRows(t, config, r.id, map[string]replicaConfigEntry{oldKey: oldEntry})
	loaded := replicaRecoveryFixture()
	loaded.id = r.id
	if err := loaded.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(loaded.backups) != 1 {
		t.Fatalf("failed batch left %d completed copies", len(loaded.backups))
	}
	for _, backup := range loaded.backups {
		if backup.Content != original.Shard {
			t.Fatalf("failed batch retained new native copy: %+v", backup)
		}
	}
	blocker.Rollback()
	if got := config.CountExact(); got != 1 {
		t.Fatalf("released native blocker left %d visible rows, want the original only", got)
	}
	// The failed decision must release the publication owner, including after
	// native rollback; a fresh complete replacement can then use it normally.
	freshJoined = false
	go func() { done <- r.saveBackup(original, next, nil) }()
	select {
	case err := <-done:
		freshJoined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("failed publication retained its owner")
	}
	r.mu.Lock()
	completed := r.backups[r.resourceKey(original)]
	r.mu.Unlock()
	if completed.Content != next {
		t.Fatalf("fresh RAM copy is %+v, want %s", completed, next)
	}
	actual := original
	actual.Shard = next
	newEntry := replicaConfigEntry{Kind: "backup", Name: actual.key(), Backup: &replicaBackup{Resource: actual, Content: next, Forwards: []shardForward{{From: original, To: actual}}}}
	assertConfigPublicationRawRows(t, config, r.id, map[string]replicaConfigEntry{
		oldKey:                   {Kind: "backup", Name: original.key()},
		"backup/" + actual.key(): newEntry,
	})
	loaded = replicaRecoveryFixture()
	loaded.id = r.id
	if err := loaded.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(loaded.backups) != 1 {
		t.Fatalf("fresh replacement left %d completed copies", len(loaded.backups))
	}
	for _, backup := range loaded.backups {
		if backup.Content != next {
			t.Fatalf("fresh native copy is %+v", backup)
		}
	}
}

// Pin an actual native ACID reservation before admitting the competing caller.
// This complements the multi-worker test: the conflicting native decision is
// known to be outstanding, rather than depending on random overlap of writes.
func TestReplicationConfigWaitsForOutstandingNativeDecision(t *testing.T) {
	if configPublicationTestChild(t) {
		return
	}
	config, _ := configPublicationTestTable(t, "treplica_config_decision_overlap")
	r := replicaRecoveryFixture()
	r.config = config
	held, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	config.AddTrigger(TriggerDescription{Name: "hold_second_config_entry", Timing: BeforeInsert, Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		key, ok := args[1].FastDict().Get(scm.NewString("key"))
		if !ok {
			panic("missing config key")
		}
		if key.String() == "retired/second" {
			close(held)
			<-release
		}
		return scm.NewNil()
	})})
	batchDone, singleDone := make(chan error, 1), make(chan error, 1)
	batchJoined, singleJoined := false, true
	defer func() {
		releaseOnce.Do(func() { close(release) })
		if !batchJoined {
			select {
			case <-batchDone:
			case <-time.After(15 * time.Second):
				t.Error("batch worker did not retire")
			}
		}
		if !singleJoined {
			select {
			case <-singleDone:
			case <-time.After(15 * time.Second):
				t.Error("single worker did not retire")
			}
		}
	}()
	go func() {
		batchDone <- r.writeConfig(replicaConfigEntry{Kind: "retired", Name: "first", Value: false}, replicaConfigEntry{Kind: "retired", Name: "second", Value: false})
	}()
	select {
	case <-held:
	case err := <-batchDone:
		batchJoined = true
		t.Fatalf("batch ended before second entry: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("batch did not expose its outstanding native decision")
	}
	started := make(chan struct{})
	singleJoined = false
	go func() {
		close(started)
		singleDone <- r.writeConfig(replicaConfigEntry{Kind: "retired", Name: "first", Value: true})
	}()
	<-started
	select {
	case err := <-singleDone:
		singleJoined = true
		t.Errorf("single publication overtook the outstanding native decision: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-batchDone:
		batchJoined = true
		if err != nil {
			t.Error(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("batch decision did not drain")
	}
	if !singleJoined {
		select {
		case err := <-singleDone:
			singleJoined = true
			if err != nil {
				t.Error(err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("single publication did not resume after native commit")
		}
	}
	loaded := replicaRecoveryFixture()
	loaded.id = r.id
	if err := loaded.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(loaded.directory.Retired) != 2 || !loaded.directory.Retired["first"] || loaded.directory.Retired["second"] {
		t.Fatalf("decision order produced %+v", loaded.directory.Retired)
	}
}
