/*
Copyright (C) 2026 Carl-Philip Hänsch

This program is free software: you can redistribute it and/or modify it under
the terms of the GNU General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
This program is distributed WITHOUT ANY WARRANTY; without even the implied
warranty of MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See
<https://www.gnu.org/licenses/> for a copy of the GNU General Public License.
*/

package storage

import "io"
import "os"
import "fmt"
import "sync"
import "time"
import "bytes"
import "testing"
import "context"
import "encoding/json"
import "path/filepath"
import "encoding/base64"
import "github.com/google/uuid"
import "github.com/launix-de/memcp/scm"
import "github.com/launix-de/memcp/storage/mosi"

func replicaRecoveryFixture() *replicationManager {
	return &replicationManager{
		master: true, id: uuid.NewString(), boot: uuid.NewString(), cells: make(map[string]*replicaCell),
		directory: replicaDirectory{Records: make(map[string]replicaRecord), Users: make(map[string]replicaAuth), Retired: make(map[string]bool), Initialized: make(map[string]bool)},
		backups:   make(map[string]replicaBackup), restoring: make(map[string]bool), confirmed: make(map[string]string), peersBoot: make(map[string]string),
	}
}

func TestReplicationRightsNeverWritePersistence(t *testing.T) {
	old := Basepath
	Basepath = filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(Basepath, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Basepath = old })
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	cell := r.obtain(resource, mosi.M, "", nil)
	if cell.ownstate.Phase() != mosi.M {
		t.Fatal("local permission was not published")
	}
	r.localRecord(resource, mosi.IO, "")
	cell.ownstate.Initialize(mosi.IO)
	pending, _ := cell.ownstate.Request(mosi.M)
	if err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: resource, State: "M", Owner: r.id, Epoch: 2}); err != nil {
		t.Fatal(err)
	}
	<-pending.Flight().Done()
	if cell.ownstate.Phase() != mosi.M {
		t.Fatal("RAM grant did not complete")
	}
	data, err := os.ReadFile(Basepath)
	if err != nil || string(data) != "unchanged" {
		t.Fatal("rights acquisition touched persistent storage", err)
	}
}

func TestReplicationRecoveryNeedsLiveAuthority(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource}
	if r.resourceKnown(resource) {
		t.Fatal("backup established local authority")
	}
	peer := uuid.NewString()
	request := replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{{Resource: resource, State: "M", Owner: peer, Epoch: 8, InitialClaimed: true}}}
	if _, err := r.recoverPeer(context.Background(), peer, request, replicaAuth{Databases: map[string]bool{}}); err == nil {
		t.Fatal("unauthorized database report was accepted")
	}
	if r.resourceKnown(resource) {
		t.Fatal("denied report established authority")
	}
	reply, err := r.recoverPeer(context.Background(), peer, request, replicaAuth{Databases: map[string]bool{"tenant": true}})
	if err != nil || len(reply.Resources) != 1 || reply.Resources[0].State != "M" {
		t.Fatal("live authority did not reconstruct directory", err)
	}
	record := r.directory.Records[r.resourceKey(resource)]
	if r.resourceCell(resource).clusterstate.Phase() != mosi.M {
		t.Fatal("live delegated owner did not establish outward domain M")
	}
	if record.Owner != peer || record.State != "IO" || r.resourceCell(resource).ownstate.Phase() != mosi.IO {
		t.Fatal("master used a remote owner's backup")
	}
	if !r.resourceKnown(resource) {
		t.Fatal("reported modifier cannot be routed")
	}
	// Losing the modifier never makes the master's backend authoritative.
	failure := func() (failure any) {
		defer func() { failure = recover() }()
		r.obtain(resource, mosi.S, "", nil)
		return nil
	}()
	if failure != mosi.NetworkError {
		t.Fatalf("unreachable modifier did not fail: %v", failure)
	}
	if r.directory.Records[r.resourceKey(resource)].Owner != peer || r.resourceCell(resource).ownstate.Phase() != mosi.IO {
		t.Fatal("offline modifier was reclaimed")
	}
}

func TestReplicationRestartRecoversRightsAndRequestDomain(t *testing.T) {
	r := replicaRecoveryFixture()
	peer := uuid.NewString()
	resource := mosiResource{Database: "tenant"}
	oldBoot := uuid.NewString()
	r.peersBoot[peer] = oldBoot
	r.initialClaims = map[string]map[string]bool{peer: {resource.key(): true}}
	for _, item := range []mosiResource{resource, {Database: "another_tenant"}} {
		r.directory.Records[r.resourceKey(item)] = replicaRecord{Resource: item, Owner: peer, Epoch: 7, State: "IO", InitialClaimed: true, Requests: map[string]replicaRequestMark{peer: {Sequence: 900, Write: true}}}
	}
	reply, err := r.recoverPeer(context.Background(), peer, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{{Resource: resource, Content: "local-wal-content"}}}, replicaAuth{Databases: map[string]bool{"tenant": true}})
	if err != nil || len(reply.Resources) != 1 {
		t.Fatal("slave restart handshake failed", err)
	}
	recovered := reply.Resources[0]
	if recovered.Owner != peer || recovered.State != "M" || recovered.Epoch != 7 || recovered.Content != "local-wal-content" || !recovered.InitialClaimed {
		t.Fatalf("bad restart rights: %+v", recovered)
	}
	for _, record := range r.directory.Records {
		if _, present := record.Requests[peer]; present {
			t.Fatal("new process retained old request sequence marks")
		}
	}
}

func TestReplicationRecoveryRetainsKnownReaders(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	owner, reader := uuid.NewString(), uuid.NewString()
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource}
	report := replicaRecord{Resource: resource, Owner: owner, State: "O", Epoch: 9, Readers: map[string]bool{reader: true}}
	reply, err := r.recoverPeer(context.Background(), owner, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{report}}, replicaAuth{Admin: true})
	if err != nil || reply.Resources[0].State != "O" || !r.directory.Records[r.resourceKey(resource)].Readers[reader] {
		t.Fatal("recovery silently removed a reader", err)
	}
}

func TestReplicationGrantedReadsIgnoreDirectoryLocks(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	cell := r.resourceCell(resource)
	cell.ownstate.Initialize(mosi.S)
	// The complete manager/control plane can be busy without a RAM write or lock
	// in the already authorized schema path.
	r.mu.Lock()
	var workers sync.WaitGroup
	done := make(chan struct{})
	workers.Add(1)
	go func() {
		defer workers.Done()
		for i := 0; i < 10000; i++ {
			r.obtain(resource, mosi.S, "", nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		r.mu.Unlock()
		workers.Wait()
		t.Fatal("authorized reads waited for control-plane ownership")
	}
	r.mu.Unlock()
	workers.Wait()
}

func TestReplicationConfigUsesNativePersistenceWithoutRights(t *testing.T) {
	source, engine := createDurabilityTestTable(t, "treplication_native_config", 0)
	config, _ := CreateTable(nil, source.schema.Name, "config", Safe, false)
	config.CreateColumn(nil, "node", "text", nil, nil)
	config.CreateColumn(nil, "key", "text", nil, nil)
	config.CreateColumn(nil, "value", "text", nil, nil)
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	r := replicaRecoveryFixture()
	r.config = config
	auth := replicaAuth{Hash: "cached-proof", Databases: map[string]bool{"tenant": true}}
	if err := r.storeConfig(replicaConfigEntry{Kind: "users", Name: "alice", Auth: &auth}); err != nil {
		t.Fatal(err)
	}
	if err := r.storeConfig(replicaConfigEntry{Kind: "retired", Name: "retired-peer", Value: true}); err != nil {
		t.Fatal(err)
	}
	resource := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	content := uuid.NewString()
	if err := r.saveBackup(resource, content, nil); err != nil {
		t.Fatal(err)
	}
	r.localRecord(resource, mosi.M, content)
	// Another node may share system's backend, but must not share our cache or
	// the last complete physical content of its independent safety copy.
	other := replicaRecoveryFixture()
	other.config = config
	otherAuth := replicaAuth{Hash: "other-node-proof", Admin: true}
	if err := other.storeConfig(replicaConfigEntry{Kind: "users", Name: "alice", Auth: &otherAuth}); err != nil {
		t.Fatal(err)
	}
	if err := other.saveBackup(resource, uuid.NewString(), nil); err != nil {
		t.Fatal(err)
	}
	// Reopen through the ordinary schema/WAL loader, without a replication file.
	db := newDatabase()
	db.Name, db.persistence, db.srState = source.schema.Name, engine, COLD
	db.ensureLoaded()
	defer db.closeTransactionLog()
	restarted := replicaRecoveryFixture()
	restarted.id = r.id
	if err := restarted.loadConfig(db.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	if restarted.directory.Users["alice"].Hash != "cached-proof" || !restarted.directory.Retired["retired-peer"] {
		t.Fatal("native config did not survive restart")
	}
	if restarted.backups[restarted.resourceKey(resource)].Content != content {
		t.Fatal("completed backup placement did not survive restart")
	}
	if len(restarted.directory.Records) != 0 || restarted.resourceKnown(resource) {
		t.Fatal("persistent data reconstructed MOSI rights")
	}
	if files, err := filepath.Glob(filepath.Join(Basepath, ".replication-state*")); err != nil || len(files) != 0 {
		t.Fatal("native persistence created a private replication journal", files, err)
	}
}

// Native config updates use INSERT ... ON DUPLICATE UPDATE without a scan
// mapper. Update-only tombstones must survive an actual native WAL reload.
func TestReplicationConfigPromotionSurvivesRestart(t *testing.T) {
	source, engine := createDurabilityTestTable(t, "treplication_placement_restart", 0)
	config, _ := CreateTable(nil, source.schema.Name, "config", Safe, false)
	for _, col := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, col, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	r := replicaRecoveryFixture()
	r.config = config
	first := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	second := mosiResource{Database: "tenant", Table: "other", Shard: uuid.NewString()}
	for _, resource := range []mosiResource{first, second} {
		if err := r.saveBackup(resource, resource.Shard, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.writeConfig(replicaConfigEntry{Kind: "backup", Name: first.key()}, replicaConfigEntry{Kind: "backup", Name: second.key()}); err != nil {
		t.Fatal(err)
	}
	reopened := newDatabase()
	reopened.Name, reopened.persistence, reopened.srState = source.schema.Name, engine, COLD
	reopened.ensureLoaded()
	defer reopened.closeTransactionLog()
	restarted := replicaRecoveryFixture()
	restarted.id = r.id
	if err := restarted.loadConfig(reopened.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	if len(restarted.backups) != 0 {
		t.Fatalf("removed placements returned after native WAL replay: %+v", restarted.backups)
	}
}

func TestReplicationRecoveryInterruptedHandover(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(map[bool]string{false: "incomplete-data", true: "complete-data"}[complete], func(t *testing.T) {
			r := replicaRecoveryFixture()
			source := uuid.NewString()
			resource := mosiResource{Database: "tenant"}
			r.restoring[resource.Database] = true
			content := "prepared-schema-content-hash"
			backupGeneration := "old-schema-content-hash"
			if complete {
				backupGeneration = content
			}
			r.backups[resource.key()] = replicaBackup{Resource: resource, Content: backupGeneration}
			proof := replicaRecord{Resource: resource, Owner: source, State: "IO", Handoff: r.id, Epoch: 7, Content: content}
			_, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{proof}}, replicaAuth{Admin: true})
			if err != nil {
				t.Fatal(err)
			}
			record := r.directory.Records[r.resourceKey(resource)]
			wantOwner := source
			if complete {
				wantOwner = r.id
			}
			if record.Owner != wantOwner || !r.resourceKnown(resource) {
				t.Fatal("interrupted handover has no safe data custodian", record)
			}
			if !complete && r.resourceCell(resource).ownstate.Phase() != mosi.IO {
				t.Fatal("partial master data gained authority")
			}
			// Cached users can report the same surrendered resource on one
			// connection. IO plus Handoff is transfer evidence, not an owner claim.
			if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: r.peersBoot[source], Resources: []replicaRecord{proof}}, replicaAuth{Databases: map[string]bool{resource.Database: true}}); err != nil {
				t.Fatal("second authenticated scope contradicted the same handover", err)
			}
			if current := r.directory.Records[r.resourceKey(resource)]; current.Owner != wantOwner || current.Epoch != record.Epoch || current.Content != record.Content {
				t.Fatal("repeated surrender changed recovered authority or content", current)
			}
			if complete {
				claim := proof
				claim.State, claim.Handoff = "M", ""
				if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: r.peersBoot[source], Resources: []replicaRecord{claim}}, replicaAuth{Admin: true}); err == nil {
					t.Fatal("contradictory modifier claim was accepted")
				}
			}
		})
	}
}

func TestReplicationRecoveryWaitsForHandoverRecipient(t *testing.T) {
	r := replicaRecoveryFixture()
	source, target := uuid.NewString(), uuid.NewString()
	resource := mosiResource{Database: "tenant"}
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource}
	proof := replicaRecord{Resource: resource, Owner: source, State: "IO", Handoff: target, Epoch: 7, Content: "prepared-content"}
	if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{proof}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if r.resourceKnown(resource) {
		t.Fatal("unreported recipient's possible M was reclaimed")
	}
	if r.resourceCell(resource).clusterstate.Phase() != mosi.IO {
		t.Fatal("unconfirmed handover established outward authority")
	}

	// The still-running recipient confirms that no M grant was installed.
	recipient := replicaRecord{Resource: resource, Owner: source, State: "IO", Epoch: 7}
	if _, err := r.recoverPeer(context.Background(), target, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{recipient}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if !r.resourceKnown(resource) || r.directory.Records[r.resourceKey(resource)].Owner != source {
		t.Fatal("confirmed ungranted transfer lost its original data custodian")
	}
}

func TestReplicationStartupRejectsUserDataBeforeManagerPublication(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplication_startup_gate", 1)
	old, starting := replication.Swap(nil), replicationStarting.Swap(true)
	defer func() { replication.Store(old); replicationStarting.Store(starting) }()
	if replicationHTTPAuthentication("root", "admin") || replicationAuthentication(replicaRequest{User: "root"}) {
		t.Fatal("startup accepted local authentication before replication")
	}
	calls := []func(){
		func() { table.schema.GetRead(nil).Release() },
		func() { table.schema.GetWrite(nil).Release() },
		func() { table.ActiveShards()[0].GetRead(nil, false).Release() },
		func() { table.ActiveShards()[0].GetWrite(nil).Release() },
	}
	for _, call := range calls {
		failure := func() (failure any) { defer func() { failure = recover() }(); call(); return nil }()
		if failure != mosi.NetworkError {
			t.Fatalf("startup exposed data before coherence initialization: %v", failure)
		}
	}
}

func TestReplicationRecoveredSharedBindsCompletedGeneration(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplication_recovered_generation", 3)
	table.schema.rebuild(true, false, false, table)
	completed := table.ActiveShards()[0]
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: completed.uuid.String()}
	r := replicaRecoveryFixture()
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource, Content: completed.uuid.String()}
	// A schema packet reached storage, but its new physical data UUID did not.
	placeholder := new(storageShard)
	encoded := []byte(`{"uuid":"` + uuid.NewString() + `","mosi":"` + resource.Shard + `"}`)
	if err := json.Unmarshal(encoded, placeholder); err != nil {
		t.Fatal(err)
	}
	placeholder.t = table
	r.forwardResource(resource, mosiResource{Database: resource.Database, Table: resource.Table, Shard: placeholder.uuid.String()})
	table.mu.Lock()
	table.Shards = []*storageShard{placeholder}
	table.publishTopologyLocked()
	table.mu.Unlock()
	table.schema.save(nil, nil)
	owner := uuid.NewString()
	report := replicaRecord{Resource: resource, Owner: owner, State: "O", Epoch: 7, Content: placeholder.uuid.String(), Readers: map[string]bool{r.id: true}}
	if _, err := r.recoverPeer(context.Background(), owner, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{report}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	cell := r.resourceCell(resource)
	if cell.ownstate.Phase() != mosi.S || cell.current.Load() == nil || cell.current.Load().uuid != completed.uuid {
		t.Fatal("recovery published S for an incomplete advertised content")
	}
	old := replication.Swap(r)
	defer replication.Store(old)
	access := placeholder.GetRead(nil, false)
	defer access.Release()
	if access.shard.main_count != 3 {
		t.Fatalf("recovered backup lost rows: %d", access.shard.main_count)
	}
}

func TestReplicationRecoveredDataDoesNotAcquireColdCatalogPermissions(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "cold_shared_recovery", 3)
	tbl.schema.rebuild(true, false, false, tbl)
	completed := tbl.ActiveShards()[0]
	resource := completed.replicationResource()
	r := replicaRecoveryFixture()
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource, Content: resource.Shard}
	var native []*replicaCell
	for _, shard := range tbl.schema.replicationShards() {
		if shard.catalogOwner != "" {
			native = append(native, r.resourceCell(shard.replicationResource()))
		}
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = tbl.schema.Name, engine, COLD
	databases.Set(cold.Name, cold)
	defer databases.Set(cold.Name, tbl.schema)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	owner := uuid.NewString()
	report := replicaRecord{Resource: resource, Owner: owner, State: "O", Epoch: 7, Content: resource.Shard, Readers: map[string]bool{r.id: true}}
	if _, err := r.recoverPeer(context.Background(), owner, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{report}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	cell := r.resourceCell(resource)
	if cell.ownstate.Phase() != mosi.S || cell.current.Load() == nil || cell.current.Load().uuid != completed.uuid {
		t.Fatal("data recovery did not bind the completed shared generation")
	}
	for _, cell := range native {
		if cell.ownstate.Initialized() || cell.ownstate.Phase().Readable() {
			t.Fatal("recovering data acquired catalog authority before its independent report")
		}
	}
}

func TestReplicationPreparedSuccessorKeepsLaterWALAcrossRestart(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "prepared_successor_wal", 3)
	config, _ := CreateTable(nil, tbl.schema.Name, "config", Safe, false)
	for _, name := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, name, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	tbl.schema.rebuild(true, false, false, tbl)
	original := tbl.ActiveShards()[0]
	anchor := append([]byte(nil), engine.ReadSchema()...)
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(4), scm.NewString("before-handover")}}, nil, scm.NewNil(), false, nil)
	r := replicaRecoveryFixture()
	r.master, r.config = false, config
	resource := original.replicationResource()
	content, err := r.prepareResource(resource)
	if err != nil {
		t.Fatal(err)
	}
	if content == resource.Shard {
		t.Fatal("fixture did not prepare a successor")
	}
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("acknowledged-after-handover")}}, nil, scm.NewNil(), false, nil)
	if string(engine.ReadSchema()) != string(anchor) {
		t.Fatal("data preparation checkpointed the independent catalog")
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = tbl.schema.Name, engine, COLD
	cold.ensureLoaded()
	defer cold.closeTransactionLog()
	restarted := replicaRecoveryFixture()
	restarted.id, restarted.master = r.id, false
	if err := restarted.loadConfig(cold.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	backup, exists := restarted.backups[restarted.resourceKey(resource)]
	if !exists || backup.Content != content {
		t.Fatal("prepared successor disappeared from durable local placement")
	}
	if len(restarted.directory.Records) != 0 {
		t.Fatal("placement restored MOSI permissions without live peer proof")
	}
	databases.Set(cold.Name, cold)
	defer databases.Set(cold.Name, tbl.schema)
	found := false
	for _, record := range restarted.recoveryInventory(replicaAuth{Databases: map[string]bool{cold.Name: true}}) {
		if record.Resource == backup.Resource {
			found = true
			if record.Content != content || record.State != "" || len(record.Forwards) == 0 {
				t.Fatal("cold inventory lost the completed successor or manufactured rights", record)
			}
		}
	}
	if !found || len(restarted.directory.Records) != 0 {
		t.Fatal("cold inventory omitted placement or restored permissions")
	}
	access := cold.tables.Get(tbl.Name).ActiveShards()[0].GetRead(nil, false)
	defer access.Release()
	if access.shard.uuid.String() != content || access.shard.Count() != 5 {
		t.Fatal("restart lost writes acknowledged on the prepared successor", access.shard.Count())
	}
}

func TestReplicationPreparedNamespaceFailureKeepsLaterWALRecoverable(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "prepared_namespace_failure", 3)
	tbl.schema.rebuild(true, false, false, tbl)
	resource := tbl.ActiveShards()[0].replicationResource()
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(4), scm.NewString("before-failure")}}, nil, scm.NewNil(), false, nil)
	barrier := &catalogNamespaceBarrier{PersistenceEngine: engine, before: func() { panic("injected source namespace failure") }}
	tbl.schema.persistence = barrier
	defer func() { tbl.schema.persistence = engine }()
	r := replicaRecoveryFixture()
	if _, err := r.prepareResource(resource); err == nil {
		t.Fatal("source namespace failure was ignored")
	}
	if barrier.calls != 1 || len(r.backups) != 0 {
		t.Fatal("incomplete source placement was published")
	}
	tbl.schema.persistence = engine
	tbl.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("acknowledged-after-failure")}}, nil, scm.NewNil(), false, nil)
	reopened := reloadTableFromPersistence(t, tbl.schema.Name, engine)
	if count := reopened.ActiveShards()[0].Count(); count != 5 {
		t.Fatal("failed preparation lost a subsequently acknowledged write", count)
	}
}

func TestReplicationIdentityUsesLocalSettingsCheckpoint(t *testing.T) {
	oldBase := Basepath
	settingsMu.Lock()
	oldID := Settings.ReplicationUUID
	Settings.ReplicationUUID = uuid.NewString()
	identity := Settings.ReplicationUUID
	settingsMu.Unlock()
	Basepath = t.TempDir()
	defer func() { Basepath = oldBase; settingsMu.Lock(); Settings.ReplicationUUID = oldID; settingsMu.Unlock() }()
	if err := saveSettings(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(Basepath, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct{ ReplicationUUID string }
	if err := json.Unmarshal(data, &stored); err != nil || stored.ReplicationUUID != identity {
		t.Fatal("node identity was not durably saved in local settings", err)
	}
	if files, err := filepath.Glob(filepath.Join(Basepath, ".settings-tmp-*")); err != nil || len(files) != 0 {
		t.Fatal("settings checkpoint left a live temporary file", files, err)
	}
}

func TestReplicationRuntimeSchemaCreatorConfirmsNewShard(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplication_runtime_creator", 1)
	r := replicaRecoveryFixture()
	creator := uuid.NewString()
	shard := table.ActiveShards()[0]
	cell := r.declareShard(shard, creator, false)
	resource := *cell.resource.Load()
	if err := r.saveBackup(resource, shard.uuid.String(), nil); err != nil {
		t.Fatal(err)
	}
	if !r.resourceKnown(resource) || r.directory.Records[r.resourceKey(resource)].Owner != creator || cell.ownstate.Phase() != mosi.IO {
		t.Fatal("a running master's authenticated schema creator was mistaken for unknown restart authority")
	}
}

func TestReplicationRecoveryKeepsMasterWALAfterSurrender(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplication_master_wal", 3)
	table.schema.rebuild(true, false, false, table)
	original := table.ActiveShards()[0]
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("committed-by-master")}}, nil, scm.NewNil(), false, nil)
	r := replicaRecoveryFixture()
	source := uuid.NewString()
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: original.uuid.String()}
	r.restoring[resource.Database] = true
	report := replicaRecord{Resource: resource, State: "IO", Owner: source, Handoff: r.id, Epoch: 7, Content: original.uuid.String()}
	if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{report}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if r.directory.Records[r.resourceKey(resource)].Owner != r.id {
		t.Fatal("old slave I copy replaced the master's newer committed data")
	}
	if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: r.peersBoot[source], Resources: []replicaRecord{report}}, replicaAuth{Databases: map[string]bool{resource.Database: true}}); err != nil {
		t.Fatal("second user could not recover the master's committed generation", err)
	}
	old := replication.Swap(r)
	defer replication.Store(old)
	access := table.ActiveShards()[0].GetRead(nil, false)
	defer access.Release()
	if access.shard.Count() != 4 {
		t.Fatalf("master WAL was lost during recovery: rows=%d", access.shard.Count())
	}
}

func TestReplicationRecoveryKeepsMasterWALWithOlderPlacementCopy(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "treplication_master_wal_old_copy", 3)
	table.schema.rebuild(true, false, false, table)
	predecessor := table.ActiveShards()[0]
	current := predecessor.rebuild(true)
	table.mu.Lock()
	table.Shards = []*storageShard{current}
	table.publishTopologyLocked()
	table.mu.Unlock()
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("committed-by-master")}}, nil, scm.NewNil(), false, nil)
	// A restart opens the historical root, while the handed-over successor's
	// complete files and committed WAL already exist in the local backend.
	table.mu.Lock()
	table.Shards = []*storageShard{predecessor}
	table.publishTopologyLocked()
	table.mu.Unlock()
	r := replicaRecoveryFixture()
	resource := current.replicationResource()
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource, Content: uuid.NewString()}
	source := uuid.NewString()
	proof := replicaRecord{Resource: resource, State: "IO", Owner: source, Handoff: r.id, Epoch: 7, Content: current.uuid.String(), Forwards: []shardForward{{predecessor.replicationResource(), resource}}}
	if _, err := r.recoverPeer(context.Background(), source, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{proof}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if got := r.directory.Records[r.resourceKey(resource)]; got.Owner != r.id || got.Content != current.uuid.String() {
		t.Fatal("older placement hid the master's completed generation and WAL", got)
	}
	previous := replication.Swap(r)
	defer replication.Store(previous)
	access := table.ActiveShards()[0].GetRead(nil, false)
	defer access.Release()
	if access.shard.Count() != 4 {
		t.Fatal("recovery lost the newer generation's committed WAL")
	}
}

func TestReplicationColdCompletedGenerationCheckUsesPrivateCatalog(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplication_cold_completed_check", 3)
	table.schema.rebuild(true, false, false, table)
	r := replicaRecoveryFixture()
	r.master = false
	r.schemaShards(table.schema, r.id, true)
	var native []*replicaCell
	for _, shard := range table.schema.replicationShards() {
		if shard.catalogOwner != "" {
			cell := r.shardCell(shard)
			cell.ownstate.Publish(mosi.IO)
			native = append(native, cell)
		}
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = table.schema.Name, engine, COLD
	databases.Set(cold.Name, cold)
	defer databases.Set(table.schema.Name, table.schema)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	resource := table.ActiveShards()[0].replicationResource()
	content, err := r.completeLocalShard(resource)
	if err != nil || content != resource.Shard {
		t.Fatal("cold completed-copy check needed unrecovered query rights", content, err)
	}
	for _, cell := range native {
		if cell.ownstate.Phase() != mosi.IO {
			t.Fatal("completed-copy verification acquired native catalog rights")
		}
	}
}

func TestReplicationSchemaTransferPreservesLocalPhysicalGeneration(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplication_local_physical", 3)
	r := replicaRecoveryFixture()
	old := replication.Swap(r)
	defer replication.Store(old)
	r.resourceCell(mosiResource{Database: table.schema.Name}).ownstate.Initialize(mosi.M)
	r.schemaShards(table.schema, r.id, true)
	table.schema.rebuild(true, false, false, table)
	table.schema.save(nil, nil)
	remoteSchema := append([]byte(nil), engine.ReadSchema()...)
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("newer-master-main")}}, nil, scm.NewNil(), false, nil)
	table.schema.rebuild(true, false, false, table)
	local := table.ActiveShards()[0]
	if err := r.installSchema(uuid.NewString(), table.schema.Name, engine, remoteSchema, false); err != nil {
		t.Fatal(err)
	}
	loaded := newDatabase()
	if err := json.Unmarshal(engine.ReadSchema(), loaded); err != nil {
		t.Fatal(err)
	}
	saved := loaded.tables.Get(table.Name).ActiveShards()[0]
	if saved.uuid != local.uuid {
		t.Fatal("remote schema redirected storage away from the local current content/WAL")
	}
	remoteGeneration, err := r.schemaDigest(remoteSchema)
	if err != nil {
		t.Fatal(err)
	}
	localGeneration, err := r.schemaDigest(engine.ReadSchema())
	if err != nil || localGeneration != remoteGeneration {
		t.Fatalf("local physical UUID mapping changed semantic schema identity: %v\nremote %s\nlocal %s", err, remoteSchema, engine.ReadSchema())
	}
}

func TestReplicationDelayedInvalidationPreservesNewGrant(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.M)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, State: "M", Owner: r.id, Epoch: 9}
	if err := r.invalidateResource(context.Background(), "", mosiPacket{Kind: "invalidate", ID: "old-revocation", Resource: resource, Epoch: 8}); err != nil {
		t.Fatal(err)
	}
	if c.ownstate.Phase() != mosi.M || r.directory.Records[r.resourceKey(resource)].State != "M" {
		t.Fatal("old invalidation revoked newer M")
	}
}

func TestReplicationDuplicateWriteDoesNotReacquireOwnership(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.IO)
	pending, _ := c.ownstate.Request(mosi.M)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, State: "IO", Owner: r.id, Epoch: 5}
	packet := mosiPacket{Kind: "write", ID: pending.Flight().ID(), Resource: resource, Sequence: 1}
	if err := r.coordinate(context.Background(), r.id, packet); err != nil {
		t.Fatal(err)
	}
	epoch := r.directory.Records[r.resourceKey(resource)].Epoch
	if err := r.coordinate(context.Background(), r.id, packet); err != nil {
		t.Fatal(err)
	}
	if r.directory.Records[r.resourceKey(resource)].Epoch != epoch {
		t.Fatal("duplicate write executed a second ownership transition")
	}
	// Even after a later delegation, replaying the completed request must not
	// recall that owner's data or regain rights on behalf of the old requester.
	r.updateRecord(resource, func(record *replicaRecord) bool { record.Owner = "another-node"; record.Epoch++; return true })
	if err := r.coordinate(context.Background(), r.id, packet); err != nil {
		t.Fatal("completed replay attempted a new recall", err)
	}
}

func TestReplicationAcknowledgementMatchesHandover(t *testing.T) {
	resource := mosiResource{Database: "tenant"}
	for _, kind := range []string{"ack", "failure", "begin"} {
		for _, mismatch := range []string{"peer", "resource", "epoch", "content"} {
			t.Run(kind+"/"+mismatch, func(t *testing.T) {
				r := replicaRecoveryFixture()
				source := "slave"
				peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
				r.peers = map[string]*mosiPeer{source: peer, "other": peer}
				step := &replicaStep{peer: source, resource: resource, epoch: 9, content: "current", done: make(chan struct{})}
				r.steps.Store("handover", step)
				packet := mosiPacket{Kind: kind, ID: "handover", Resource: resource, Epoch: 9, Content: "current"}
				switch mismatch {
				case "peer":
					source = "other"
				case "resource":
					packet.Resource.Database = "other"
				case "epoch":
					packet.Epoch--
				case "content":
					packet.Content = "old"
				}
				if err := r.receivePacket(source, &packet); err == nil {
					t.Fatal("mismatched operation accepted")
				}
				select {
				case <-step.done:
					t.Fatal("mismatched packet completed handover")
				default:
				}
				if kind != "begin" {
					packet = mosiPacket{Kind: kind, ID: "handover", Resource: resource, Epoch: 9, Content: "current"}
					if err := r.receivePacket("slave", &packet); err != nil {
						t.Fatal(err)
					}
					select {
					case <-step.done:
					default:
						t.Fatal("matching reply did not finish handover")
					}
				}
			})
		}
	}
}

func TestReplicationRecallTransferRequiresUserProof(t *testing.T) {
	// Knowing a recalled replica's identity must not replace authentication.
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	r.peers = map[string]*mosiPeer{"slave": peer}
	step := &replicaStep{peer: "slave", resource: resource, epoch: 9, content: "current", done: make(chan struct{})}
	r.steps.Store("handover", step)
	packet := mosiPacket{Kind: "begin", ID: "handover", Resource: resource, Epoch: 9, Content: "current"}
	if err := r.receivePacket("slave", &packet); err == nil {
		t.Fatal("unauthenticated recall transfer accepted")
	}
	if _, exists := r.imports.Load("slave/handover"); exists {
		t.Fatal("unauthenticated recall transfer started an import")
	}
}

func TestReplicationStaleGrantFailsPendingFlight(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.IO)
	pending, _ := c.ownstate.Request(mosi.M)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: "other", Epoch: 9, State: "IO"}
	err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: resource, Epoch: 8, State: "M", Owner: r.id})
	if err == nil || c.ownstate.Phase() != mosi.IO || r.directory.Records[r.resourceKey(resource)].Epoch != 9 {
		t.Fatal("stale grant published authority", err)
	}
	select {
	case <-pending.Flight().Done():
		if pending.Flight().Err() == nil {
			t.Fatal("stale grant succeeded")
		}
	default:
		t.Fatal("stale grant stranded waiters")
	}
}

func TestReplicationCompletedReadStillAllowsWriteUpgrade(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.IO)
	read, _ := c.ownstate.Request(mosi.S)
	c.ownstate.Request(mosi.M) // upgrade wins before the read grant arrives
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: r.id, Epoch: 5, State: "IO"}
	packet := mosiPacket{Kind: "read", ID: read.Flight().ID(), Resource: resource, Sequence: 1}
	if err := r.coordinate(context.Background(), r.id, packet); err != nil {
		t.Fatal(err)
	}
	if c.ownstate.Phase() != mosi.MR {
		t.Fatal("read reply bypassed pending write upgrade")
	}
	packet.Kind = "write"
	var workers sync.WaitGroup
	for range 32 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if err := r.coordinate(context.Background(), r.id, packet); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	if c.ownstate.Phase() != mosi.M || r.directory.Records[r.resourceKey(resource)].Epoch != 6 {
		t.Fatal("write upgrade lost or executed repeatedly")
	}
}

func TestReplicationStaleTransferDoesNotOpenBackend(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	resource := mosiResource{Database: "tenant"}
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Epoch: 9}
	if err := r.receivePacket("", &mosiPacket{Kind: "begin", ID: "old", Resource: resource, Epoch: 8}); err == nil {
		t.Fatal("stale transfer opened backend")
	}
	if _, exists := r.imports.Load("/old"); exists {
		t.Fatal("stale transfer registered an import")
	}
	// A transfer which began before a newer grant must also be rejected at end,
	// before even attempting to publish this deliberately invalid schema payload.
	transfer := &replicaImport{header: mosiPacket{ID: "old", Resource: resource, Epoch: 8}}
	r.imports.Store("/old", transfer)
	err := r.receivePacket("", &mosiPacket{Kind: "end", ID: "old", Resource: resource, Epoch: 8})
	if err == nil || err.Error() != "stale transfer epoch" {
		t.Fatal("staged transfer published after newer epoch", err)
	}
	if _, exists := r.imports.Load("/old"); exists {
		t.Fatal("rejected transfer retained GC registration")
	}
}

func TestReplicationObsoleteBackgroundBackupDoesNotPublish(t *testing.T) {
	for _, discarded := range []bool{false, true} {
		t.Run(fmt.Sprint(discarded), func(t *testing.T) {
			r := replicaRecoveryFixture()
			source := "former-owner"
			r.peers = map[string]*mosiPeer{source: {outgoing: newMosiMailbox(), done: make(chan struct{})}}
			resource := mosiResource{Database: "tenant"}
			r.resourceCell(resource).ownstate.Initialize(mosi.M)
			current := replicaRecord{Resource: resource, Owner: r.id, Epoch: 9, State: "M", Content: "current"}
			r.directory.Records[resource.key()] = current
			header := mosiPacket{ID: "old-backup", Resource: resource, Epoch: 8, Content: "obsolete"}
			transfer := &replicaImport{header: header, discard: discarded}
			transfer.schema.WriteString("invalid schema must never be decoded")
			r.imports.Store(source+"/"+header.ID, transfer)
			if discarded {
				chunk := header
				chunk.Kind = "chunk"
				if err := r.receivePacket(source, &chunk); err != nil {
					t.Fatal(err)
				}
			}
			header.Kind = "end"
			if err := r.receivePacket(source, &header); err != nil {
				t.Fatal("obsolete backup broke the current owner's connection", err)
			}
			if _, exists := r.imports.Load(source + "/" + header.ID); exists || len(r.backups) != 0 {
				t.Fatal("obsolete backup retained import state or published bytes")
			}
			if got := r.directory.Records[resource.key()]; got.Owner != current.Owner || got.Epoch != current.Epoch || got.Content != current.Content || r.resourceCell(resource).ownstate.Phase() != mosi.M {
				t.Fatal("obsolete backup changed current authority")
			}
		})
	}
}

func TestReplicationReadFailureDoesNotCancelWriteUpgrade(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.IO)
	pending, _ := c.ownstate.Request(mosi.S)
	c.ownstate.Request(mosi.M)
	packet := mosiPacket{Kind: "failure", ID: pending.Flight().ID(), Resource: resource, State: "S", Error: "read failed"}
	if err := r.receivePacket("", &packet); err != nil {
		t.Fatal(err)
	}
	if c.ownstate.Phase() != mosi.MR {
		t.Fatal("read failure cancelled stronger request")
	}
	select {
	case <-pending.Flight().Done():
		t.Fatal("read failure woke write waiters")
	default:
	}
	packet.State = "M"
	if err := r.receivePacket("", &packet); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pending.Flight().Done():
		if pending.Flight().Err() == nil {
			t.Fatal("write failure succeeded")
		}
	default:
		t.Fatal("write failure did not wake waiters")
	}
}

func TestReplicationCurrentInvalidationAndFutureEpoch(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.S)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, State: "S", Epoch: 9}
	packet := mosiPacket{Kind: "invalidate", ID: "invalidate", Resource: resource, Epoch: 10}
	if err := r.invalidateResource(context.Background(), "", packet); err == nil || c.ownstate.Phase() != mosi.S {
		t.Fatal("future invalidation changed current authority")
	}
	packet.Epoch = 9
	for range 2 {
		if err := r.invalidateResource(context.Background(), "", packet); err != nil {
			t.Fatal(err)
		}
		if c.ownstate.Phase() != mosi.IO {
			t.Fatal("current invalidation retained read rights")
		}
		reply := takeMosi(r.upstream.outgoing)
		if reply.Packet.Kind != "ack" || reply.Packet.Epoch != 9 || reply.Packet.ID != packet.ID {
			t.Fatal("invalidation lost operation identity")
		}
	}
}

func TestReplicationInvalidationRacingNewGrant(t *testing.T) {
	for range 100 {
		r := replicaRecoveryFixture()
		r.master = false
		r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
		resource := mosiResource{Database: "tenant"}
		c := r.resourceCell(resource)
		c.ownstate.Initialize(mosi.S)
		pending, _ := c.ownstate.Request(mosi.M)
		r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, State: "S", Epoch: 9}
		start := make(chan struct{})
		var workers sync.WaitGroup
		workers.Add(2)
		go func() {
			defer workers.Done()
			<-start
			if err := r.invalidateResource(context.Background(), "", mosiPacket{Kind: "invalidate", ID: "old", Resource: resource, Epoch: 9}); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer workers.Done()
			<-start
			if err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: resource, State: "M", Epoch: 10, Owner: r.id}); err != nil {
				t.Error(err)
			}
		}()
		close(start)
		workers.Wait()
		if c.ownstate.Phase() != mosi.M || r.directory.Records[r.resourceKey(resource)].Epoch != 10 {
			t.Fatal("old invalidation raced newer grant publication")
		}
	}
}

func TestReplicationReconnectPreservesCompletedRequestDomain(t *testing.T) {
	r := replicaRecoveryFixture()
	peer, boot := uuid.NewString(), uuid.NewString()
	resource := mosiResource{Database: "tenant"}
	mark := replicaRequestMark{Sequence: 900, Write: true, ID: "completed-flight", Completed: true}
	r.peersBoot[peer] = boot
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: peer, Epoch: 7, State: "IO", Requests: map[string]replicaRequestMark{peer: mark}}
	request := replicaRequest{Boot: boot, Resources: []replicaRecord{{Resource: resource, Content: "current"}}}
	reply, err := r.recoverPeer(context.Background(), peer, request, replicaAuth{Databases: map[string]bool{"tenant": true}})
	if err != nil || len(reply.Resources) != 1 {
		t.Fatal("same-incarnation recovery failed", err)
	}
	if r.directory.Records[r.resourceKey(resource)].Requests[peer] != mark {
		t.Fatal("reconnect reset completed request suppression")
	}
	if len(reply.Resources[0].Requests) != 0 {
		t.Fatal("recovery leaked another node's request marks")
	}
	request.Boot = uuid.NewString()
	if _, err := r.recoverPeer(context.Background(), peer, request, replicaAuth{Databases: map[string]bool{"tenant": true}}); err != nil {
		t.Fatal(err)
	}
	if _, present := r.directory.Records[r.resourceKey(resource)].Requests[peer]; present {
		t.Fatal("new process retained old flight identity")
	}
}

func TestReplicationRequestCompletionKeepsPublishedMapImmutable(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	r.peers = map[string]*mosiPeer{"reader": peer}
	c := r.resourceCell(resource)
	c.ownstate.Initialize(mosi.O)
	pending, _ := c.ownstate.Request(mosi.M)
	r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: r.id, Epoch: 5, State: "O", Readers: map[string]bool{"reader": true}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.coordinate(ctx, r.id, mosiPacket{Kind: "write", ID: pending.Flight().ID(), Resource: resource, Sequence: 1})
	}()
	var packet *mosiPacket
	select {
	case <-peer.outgoing.ready:
		message := takeMosi(peer.outgoing)
		packet = message.Packet
	case <-ctx.Done():
		t.Fatal("no invalidation sent")
	}
	r.mu.Lock()
	snapshot := r.directory.Records[r.resourceKey(resource)]
	before := snapshot.Requests[r.id]
	r.mu.Unlock()
	if before.Completed || before.ID != pending.Flight().ID() {
		t.Fatal("missing pending request publication")
	}
	if err := r.receivePacket("reader", &mosiPacket{Kind: "ack", ID: packet.ID, Resource: resource, Epoch: packet.Epoch}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("handover did not complete")
	}
	if snapshot.Requests[r.id] != before {
		t.Fatal("completion mutated an already published request map")
	}
	if !r.directory.Records[r.resourceKey(resource)].Requests[r.id].Completed {
		t.Fatal("successor did not publish request completion")
	}
}

func TestReplicationTransferAckBindsCapturedGeneration(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_replica_ack_generation", 3)
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: table.schema.Name, Table: table.Name, Shard: table.ActiveShards()[0].uuid.String()}
	if _, err := r.prepareResource(resource); err != nil {
		t.Fatal(err)
	}
	peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	r.peers = map[string]*mosiPeer{"slave": peer}
	defer close(peer.done)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.transmitResource(ctx, "slave", mosiPacket{ID: "snapshot", Resource: resource, Epoch: 9})
	}()
	for {
		select {
		case <-peer.outgoing.ready:
			message := takeMosi(peer.outgoing)
			packet := message.Packet
			if packet.Kind == "begin" {
				value, exists := r.steps.Load(packet.ID)
				if !exists || packet.Content == "" || value.(*replicaStep).content != packet.Content {
					t.Fatal("ACK identity did not bind captured content")
				}
			}
			if packet.Kind == "end" {
				ack := *packet
				ack.Kind = "ack"
				if err := r.receivePacket("slave", &ack); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("matching content ACK did not complete transfer")
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("transfer did not finish")
		}
	}
}

func TestReplicationOuterAuthorityCannotAdmitDelegatedQueries(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_two_authority_delegation", 3)
	r := replicaRecoveryFixture()
	peer := uuid.NewString()
	shard := table.ActiveShards()[0]
	cell := r.declareShard(shard, peer, false)
	resource := *cell.resource.Load()
	schema := mosiResource{Database: table.schema.Name}
	r.directory.Records[r.resourceKey(schema)] = replicaRecord{Resource: schema, Owner: peer, State: "IO", Epoch: 1}
	schemaCell := r.resourceCell(schema)
	r.establishAuthority(schemaCell, r.directory.Records[r.resourceKey(schema)])
	previous := replication.Swap(r)
	defer replication.Store(previous)
	for _, access := range []func(){
		func() { shard.GetRead(nil, false).Release() }, func() { shard.GetWrite(nil).Release() },
		func() { table.schema.GetRead(nil).Release() }, func() { table.schema.GetWrite(nil).Release() },
	} {
		failure := func() (failure any) { defer func() { failure = recover() }(); access(); return nil }()
		if failure != mosi.NetworkError {
			t.Fatal("outer M authorized a delegated local access", failure)
		}
	}
	for _, c := range []*replicaCell{cell, schemaCell} {
		if c.clusterstate.Phase() != mosi.M || c.ownstate.Phase() != mosi.IO {
			t.Fatal("failed access changed domain ownership")
		}
	}
	if r.directory.Records[r.resourceKey(resource)].Owner != peer {
		t.Fatal("unreachable slave was silently promoted")
	}
}

func TestReplicationOwnReadsIgnoreOutwardHandover(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	c.clusterstate.Initialize(mosi.M)
	c.ownstate.Initialize(mosi.S)
	handover := c.clusterstate.TryHandover(func() bool { return true }, true)
	if handover == nil {
		t.Fatal("missing outward handover")
	}
	defer handover.Release()
	outer, own := c.clusterstate.Snapshot(), c.ownstate.Snapshot()
	// Busy control-plane locks and a closing outer slot add no synchronization
	// to an already authorized local reader. Test immutable publication identity
	// as well as completion, rather than merely checking the resulting phase.
	r.mu.Lock()
	c.acquire.Lock()
	releaseCoordination := c.coordinate(context.Background())
	done := make(chan struct{})
	go func() {
		for range 10000 {
			r.obtain(resource, mosi.S, "", nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("local readers waited for outward/control ownership")
	}
	releaseCoordination()
	c.acquire.Unlock()
	r.mu.Unlock()
	<-done
	if c.clusterstate.Snapshot() != outer || c.ownstate.Snapshot() != own {
		t.Fatal("granted reads wrote an authority slot")
	}
}

func TestReplicationLeafGrantAndRevocationUpdateBothStates(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.upstream = &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{})}
	resource := mosiResource{Database: "tenant"}
	c := r.resourceCell(resource)
	pending, _ := c.ownstate.Request(mosi.M)
	if err := r.acceptGrant(mosiPacket{ID: pending.Flight().ID(), Resource: resource, Epoch: 9, Owner: r.id, State: "M"}); err != nil {
		t.Fatal(err)
	}
	if c.clusterstate.Phase() != mosi.M || c.ownstate.Phase() != mosi.M {
		t.Fatal("leaf grant missed an authority slot")
	}
	c.ownstate.BackendOnly()
	if c.ownstate.Phase() != mosi.IS || c.clusterstate.Phase() != mosi.M {
		t.Fatal("RAM eviction changed outward authority")
	}
	if err := r.invalidateResource(context.Background(), "", mosiPacket{ID: "revoke", Resource: resource, Epoch: 9}); err != nil {
		t.Fatal(err)
	}
	if c.ownstate.Phase() != mosi.IO || c.clusterstate.Phase() != mosi.IO {
		t.Fatal("outward revocation retained local permission")
	}
}

func TestReplicationRecoveryInventoryReportsOutwardAuthority(t *testing.T) {
	table, _ := createDurabilityTestTable(t, "t_two_authority_inventory", 3)
	r := replicaRecoveryFixture()
	r.master = false
	r.schemaShards(table.schema, r.id, true)
	c := r.shardCell(table.ActiveShards()[0])
	// Simulate the boundary of a future child group. The existing leaf adapter's
	// upstream-domain record remains ours; child-owner metadata belongs elsewhere.
	c.ownstate.Publish(mosi.IO)
	records := r.recoveryInventory(replicaAuth{Databases: map[string]bool{table.schema.Name: true}})
	found := false
	for _, record := range records {
		if record.Resource == *c.resource.Load() {
			found = true
			if record.State != "M" || record.Owner != r.id {
				t.Fatal("local IO hid delegated outward authority")
			}
		}
	}
	if !found {
		t.Fatal("missing inventory resource")
	}
}

func TestReplicationRecoveryInventoryRetainsAuthorityAcrossRebuild(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	from := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	cell := r.declareShardResource(from, r.id, true)
	r.updateRecord(from, func(record *replicaRecord) bool {
		record.Epoch = 7
		return true
	})
	// The native inventory was collected before a rebuild publishes its UUID.
	// Its authority snapshot is taken afterwards, just as during reconnect.
	native := map[string]replicaRecord{from.key(): {Resource: from, Content: from.Shard}}
	successor := &storageShard{uuid: uuid.New()}
	to := from
	to.Shard = successor.uuid.String()
	r.forwardResource(from, to)
	cell.current.Store(successor)
	cell.ownstate.Publish(mosi.IO) // outgoing authority is independent of local RAM
	records := r.recoveryInventorySnapshot(native, func(name string) bool { return name == "tenant" })
	if len(records) != 1 {
		t.Fatalf("rebuild inventory has %d resources", len(records))
	}
	record := records[0]
	if record.Resource != to || record.Content != to.Shard || record.Owner != r.id || record.State != "M" || record.Epoch != 7 {
		t.Fatalf("rebuild omitted live authority or current content: %+v", record)
	}
	if len(record.Forwards) != 1 || record.Forwards[0] != (shardForward{From: from, To: to}) {
		t.Fatalf("rebuild inventory lost the predecessor route: %+v", record.Forwards)
	}
	if cell.ownstate.Phase() != mosi.IO {
		t.Fatal("inventory acquired local query rights")
	}
	master := replicaRecoveryFixture()
	master.restoring[from.Database] = true
	master.backups[from.key()] = replicaBackup{Resource: from, Content: from.Shard}
	if _, err := master.recoverPeer(context.Background(), r.id,
		replicaRequest{Boot: r.boot, Resources: records}, replicaAuth{Databases: map[string]bool{"tenant": true}}); err != nil {
		t.Fatal(err)
	}
	if !master.resourceKnown(from) || !master.resourceKnown(to) || master.canonicalResource(from) != to {
		t.Fatal("receiver could not recover the live successor's authority")
	}
	owner := master.transferOwnerRecord(r.id, mosiPacket{Resource: from, Epoch: 7, Forwards: record.Forwards})
	if owner.Owner != r.id || owner.Epoch != 7 || master.resourceCell(to).ownstate.Phase() != mosi.IO {
		t.Fatal("receiver lost the live owner or promoted its own backup", owner)
	}
}

func TestReplicationRecoveryInventoryIncludesTenantCatalogAuthority(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "catalog_recovery_inventory", 0)
	db := tbl.schema
	r := replicaRecoveryFixture()
	r.master = false
	r.schemaShards(db, r.id, true)
	want := make(map[string]mosiResource)
	for _, shard := range db.replicationShards() {
		if shard.catalogOwner == "" {
			continue
		}
		resource := shard.replicationResource()
		want[resource.key()] = resource
		r.updateRecord(resource, func(record *replicaRecord) bool {
			record.Epoch = 7
			return true
		})
	}
	if len(want) != int(catalogRelationCount) {
		t.Fatalf("fixture has %d catalog partitions", len(want))
	}
	for _, record := range r.recoveryInventory(replicaAuth{Databases: map[string]bool{db.Name: true}}) {
		if resource, exists := want[record.Resource.key()]; exists {
			if record.Resource != resource || record.Owner != r.id || record.State != "M" || record.Epoch != 7 {
				t.Fatalf("lost tenant catalog authority: %+v", record)
			}
			delete(want, resource.key())
		}
	}
	if len(want) != 0 {
		t.Fatalf("reconnect omitted tenant catalog partitions: %v", want)
	}
	for _, record := range r.recoveryInventory(replicaAuth{Databases: map[string]bool{"other_tenant": true}}) {
		if record.Resource.Database == db.Name {
			t.Fatal("catalog inventory escaped its tenant authorization")
		}
	}
}

func TestReplicationColdNativeInventoryDoesNotAcquirePermissions(t *testing.T) {
	tbl, engine := createDurabilityTestTable(t, "catalog_cold_inventory", 0)
	r := replicaRecoveryFixture()
	r.master = false
	r.schemaShards(tbl.schema, r.id, true)
	var cells []*replicaCell
	for _, shard := range tbl.schema.replicationShards() {
		if shard.catalogOwner != "" {
			cell := r.shardCell(shard)
			cell.ownstate.Publish(mosi.IO)
			cells = append(cells, cell)
		}
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = tbl.schema.Name, engine, COLD
	databases.Set(cold.Name, cold)
	defer databases.Set(tbl.schema.Name, tbl.schema)
	previous := replication.Swap(r)
	defer replication.Store(previous)
	// No upstream is connected: inventory must precede the authority handshake.
	count := 0
	for _, record := range r.recoveryInventory(replicaAuth{Databases: map[string]bool{cold.Name: true}}) {
		if isCatalogResource(record.Resource) {
			count++
		}
	}
	if count != int(catalogRelationCount) {
		t.Fatalf("cold inventory has %d native resources", count)
	}
	for _, cell := range cells {
		if cell.ownstate.Phase() != mosi.IO {
			t.Fatal("inventory acquired native query permission")
		}
	}
}

func TestReplicationUnconfirmedReaderCannotRaiseOwnAuthority(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant"}
	r.restoring[resource.Database] = true
	r.backups[resource.key()] = replicaBackup{Resource: resource}
	reader, owner := uuid.NewString(), uuid.NewString()
	report := replicaRecord{Resource: resource, Owner: owner, State: "S", Epoch: 9, Readers: map[string]bool{r.id: true}}
	if _, err := r.recoverPeer(context.Background(), reader, replicaRequest{Boot: uuid.NewString(), Resources: []replicaRecord{report}}, replicaAuth{Admin: true}); err != nil {
		t.Fatal(err)
	}
	c := r.resourceCell(resource)
	if c.clusterstate.Phase() != mosi.IO || c.ownstate.Phase() != mosi.IO {
		t.Fatal("unconfirmed owner proof established stronger local than outward rights")
	}
}

func TestReplicationRestartRestoresUUIDEdgesWithoutRights(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "t_restart_uuid_routes", 3)
	r := replicaRecoveryFixture()
	oldManager := replication.Swap(r)
	defer replication.Store(oldManager)
	original := tbl.ActiveShards()[0]
	r.declareShard(original, r.id, true)
	from := r.shardResource(original)
	RebuildTable(tbl, true, false, nil)
	middle := r.shardResource(tbl.ActiveShards()[0])
	RebuildTable(tbl, true, false, nil)
	current := r.shardResource(tbl.ActiveShards()[0])
	data, err := json.Marshal(tbl)
	if err != nil {
		t.Fatal(err)
	}
	loaded := new(table)
	if err := json.Unmarshal(data, loaded); err != nil {
		t.Fatal(err)
	}
	loaded.schema = tbl.schema
	for _, shard := range loaded.Shards {
		shard.t = loaded
	}
	replication.Store(nil)
	loaded.publishTopologyLocked()
	restarted := replicaRecoveryFixture()
	restarted.restoreTableRoutes(loaded)
	// An old peer may report a predecessor after the owner crashed following
	// another durable rebuild. Its stale hint cannot reverse the native edge.
	restarted.forwardResource(from, middle)
	if restarted.canonicalResource(from) != current || restarted.canonicalResource(middle) != current {
		t.Fatal("restart lost UUID forwarding or a stale peer reversed it")
	}
	cell := restarted.resourceCell(current)
	if cell.ownstate.Phase() != mosi.IO || cell.ownstate.Initialized() || len(restarted.directory.Records) != 0 {
		t.Fatal("persistent topology restored MOSI permission")
	}
}

func TestReplicationRetirementCheckpointsPromotedDataBeforeClearingPlacement(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplication_retirement_checkpoint", 3)
	original := table.ActiveShards()[0]
	// Prepare an independently received four-row generation. The durable root
	// continues naming the original three-row generation until promotion.
	private := NewShard(table)
	table.mu.Lock()
	table.Shards = []*storageShard{private}
	table.publishTopologyLocked()
	table.mu.Unlock()
	var values [][]scm.Scmer
	for i := int64(1); i <= 4; i++ {
		values = append(values, []scm.Scmer{scm.NewInt(i), scm.NewString("promoted")})
	}
	table.Insert([]string{"id", "payload"}, values, nil, scm.NewNil(), false, nil)
	promoted := private.rebuild(true)
	table.mu.Lock()
	table.Shards = []*storageShard{original}
	table.publishTopologyLocked()
	table.mu.Unlock()
	r := replicaRecoveryFixture()
	source := uuid.NewString()
	r.declareShard(original, source, false)
	resource := original.replicationResource()
	if err := r.saveBackup(resource, promoted.uuid.String(), nil); err != nil {
		t.Fatal(err)
	}
	r.localRecord(resource, mosi.IO, promoted.uuid.String())
	if err := r.retire(source); err != nil {
		t.Fatal(err)
	}
	if len(r.backups) != 0 {
		t.Fatal("exclusive promotion retained its completed-copy marker")
	}
	reopened := reloadTableFromPersistence(t, table.schema.Name, engine)
	access := reopened.ActiveShards()[0].GetRead(nil, false)
	defer access.Release()
	if access.shard.Count() != 4 {
		t.Fatal("restart reopened the pre-promotion generation after placement was cleared")
	}
}

func TestReplicationRetirementClearsAlreadyExclusiveSchemaBackup(t *testing.T) {
	source, engine := createDurabilityTestTable(t, "treplicationretiredschemabackup", 0)
	config, _ := CreateTable(nil, source.schema.Name, "config", Safe, false)
	for _, name := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, name, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	r := replicaRecoveryFixture()
	r.config = config
	local := mosiResource{Database: "tenant"}
	foreign := mosiResource{Database: "foreign"}
	shared := mosiResource{Database: "shared"}
	unknown := mosiResource{Database: "unknown"}
	for _, resource := range []mosiResource{local, foreign, shared, unknown} {
		if err := r.saveBackup(resource, "completed-schema", nil); err != nil {
			t.Fatal(err)
		}
	}
	record := r.updateRecord(local, func(record *replicaRecord) bool {
		record.Owner, record.State = r.id, "M"
		return true
	})
	r.establishAuthority(r.resourceCell(local), record)
	r.updateRecord(foreign, func(record *replicaRecord) bool {
		record.Owner, record.State = "live-peer", "IO"
		return true
	})
	r.updateRecord(shared, func(record *replicaRecord) bool {
		record.Owner, record.State = r.id, "O"
		record.Readers = map[string]bool{"live-peer": true}
		return true
	})
	// An import completed after local schema reclamation. The old peer is no
	// longer in the schema's reader set, so retirement must also clear this
	// already-exclusive placement before the next restart.
	if err := r.retire("retired-peer"); err != nil {
		t.Fatal(err)
	}
	if _, exists := r.backups[local.key()]; exists {
		t.Fatal("exclusive schema retained a completed-copy recovery marker")
	}
	if r.resourceCell(local).ownstate.Phase() != mosi.M {
		t.Fatal("placement cleanup changed local authority")
	}
	db := newDatabase()
	db.Name, db.persistence, db.srState = source.schema.Name, engine, COLD
	db.ensureLoaded()
	defer db.closeTransactionLog()
	restarted := replicaRecoveryFixture()
	restarted.id = r.id
	if err := restarted.loadConfig(db.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	if len(restarted.backups) != 3 || restarted.backups[foreign.key()].Content == "" || restarted.backups[shared.key()].Content == "" || restarted.backups[unknown.key()].Content == "" {
		t.Fatalf("retirement retained exclusive placement or removed foreign/shared/unknown copies: %+v", restarted.backups)
	}
}

func TestReplicationPromotionClearsAllNativePlacementAliases(t *testing.T) {
	source, engine := createDurabilityTestTable(t, "treplicationclearplacementaliases", 0)
	config, _ := CreateTable(nil, source.schema.Name, "config", Safe, false)
	for _, name := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, name, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	r := replicaRecoveryFixture()
	r.config = config
	old := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	current := old
	current.Shard = uuid.NewString()
	unrelated := old
	unrelated.Shard = uuid.NewString()
	for _, resource := range []mosiResource{old, current, unrelated} {
		if err := r.saveBackup(resource, resource.Shard, nil); err != nil {
			t.Fatal(err)
		}
	}
	other := replicaRecoveryFixture()
	other.config = config
	if err := other.saveBackup(old, old.Shard, nil); err != nil {
		t.Fatal(err)
	}
	// Independently completed placements predate learning their native UUID edge.
	// Coherence merges their runtime entry, while both native rows still exist.
	r.forwardResource(old, current)
	if err := r.clearBackup(current); err != nil {
		t.Fatal(err)
	}
	live := replicaRecoveryFixture()
	live.id = r.id
	if err := live.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(live.backups) != 1 {
		t.Fatalf("runtime promotion cleanup failed: %+v", live.backups)
	}
	db := newDatabase()
	db.Name, db.persistence, db.srState = source.schema.Name, engine, COLD
	db.ensureLoaded()
	defer db.closeTransactionLog()
	restarted := replicaRecoveryFixture()
	restarted.id = r.id
	if err := restarted.loadConfig(db.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	if len(restarted.backups) != 1 || restarted.backups[unrelated.key()].Content != unrelated.Shard {
		t.Fatalf("promotion left old recovery placement or removed another resource: %+v", restarted.backups)
	}
	foreign := replicaRecoveryFixture()
	foreign.id = other.id
	if err := foreign.loadConfig(db.tables.Get("config")); err != nil {
		t.Fatal(err)
	}
	if len(foreign.backups) != 1 || foreign.backups[old.key()].Content != old.Shard {
		t.Fatal("promotion removed another node's completed copy")
	}
}

func TestReplicationRetirementJoinsLateSchemaPlacement(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "t_retire_late_schema", 0)
	config, _ := CreateTable(nil, source.schema.Name, "config", Safe, false)
	for _, name := range []string{"node", "key", "value"} {
		config.CreateColumn(nil, name, "text", nil, nil)
	}
	createTableKey(config, uniqueKey{Id: "PRIMARY", Cols: []string{"node", "key"}}, nil)
	r := replicaRecoveryFixture()
	r.config = config
	resource := mosiResource{Database: source.schema.Name}
	content, err := r.schemaDigest(source.schema.persistence.ReadSchema())
	if err != nil {
		t.Fatal(err)
	}
	peerID := uuid.NewString()
	r.updateRecord(resource, func(record *replicaRecord) bool {
		record.Owner, record.Epoch, record.Content = peerID, 7, content
		return true
	})
	cell := r.resourceCell(resource)
	cell.ownstate.Initialize(mosi.IO)
	peer := &mosiPeer{done: make(chan struct{}), readDone: make(chan struct{}), channels: &sync.Map{}}
	peer.once.Do(func() { close(peer.done) })
	close(peer.readDone)
	// The administrator may itself run in this RPC worker. Joining all workers
	// would deadlock; only the outstanding packet publication must be joined.
	peer.packets.Add(1) // active predecessor remains after a cancelled queue tail
	peer.workers.Add(1)
	defer peer.workers.Done()
	r.peers = map[string]*mosiPeer{peerID: peer}
	finished := make(chan error, 1)
	go func() { finished <- r.retire(peerID) }()
	select {
	case err := <-finished:
		peer.packets.Done()
		t.Fatal("retirement overtook pending schema publication", err)
	case <-time.After(20 * time.Millisecond):
	}
	// An already executing schema-end packet records its completed copy after
	// the network reader stopped. Retirement must clear this placement too.
	err = r.saveBackup(resource, content, nil)
	peer.packets.Done()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retirement waited on its own RPC worker")
	}
	if cell.ownstate.Phase() != mosi.M || len(r.backups) != 0 {
		t.Fatal("late placement survived fenced promotion", r.backups)
	}
	restarted := replicaRecoveryFixture()
	restarted.id = r.id
	if err := restarted.loadConfig(config); err != nil {
		t.Fatal(err)
	}
	if len(restarted.backups) != 0 {
		t.Fatal("retirement left schema recovery metadata after restart", restarted.backups)
	}
}

func TestReplicationRecallWaitsForConnectionRecovery(t *testing.T) {
	for _, outcome := range []string{"recovered", "cancelled", "disconnected", "nonblocking"} {
		t.Run(outcome, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "t_recovery_before_recall", 0)
			r := replicaRecoveryFixture()
			resource := mosiResource{Database: tbl.schema.Name}
			peerID := uuid.NewString()
			peer := &mosiPeer{recoveryDone: make(chan struct{}), done: make(chan struct{}), outgoing: newMosiMailbox()}
			r.peers = map[string]*mosiPeer{peerID: peer}
			r.restoring[resource.Database] = true
			r.updateRecord(resource, func(record *replicaRecord) bool {
				record.Owner, record.Epoch = peerID, 3
				return true
			})
			cell := r.resourceCell(resource)
			cell.ownstate.Initialize(mosi.IO)
			request, _ := cell.ownstate.Request(mosi.S)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if outcome == "nonblocking" {
				err := r.coordinate(ctx, r.id, mosiPacket{Kind: "read", Resource: resource, ID: request.Flight().ID(), Sequence: 1, TryRead: true})
				if err != errClusterReadBusy || peer.outgoing.len() != 0 {
					t.Fatal("nonblocking access waited for connection recovery", err)
				}
				return
			}
			finished := make(chan error, 1)
			go func() {
				finished <- r.coordinate(ctx, r.id, mosiPacket{Kind: "read", Resource: resource, ID: request.Flight().ID(), Sequence: 1})
			}()
			select {
			case <-peer.outgoing.ready:
				message := takeMosi(peer.outgoing)
				cancel()
				<-finished
				t.Fatal("recall preceded installation of recovery reply", message.Packet)
			case err := <-finished:
				t.Fatal("coordinator did not wait for recovery", err)
			case <-time.After(20 * time.Millisecond):
			}
			if outcome != "recovered" {
				if outcome == "cancelled" {
					cancel()
				} else {
					close(peer.done)
				}
				select {
				case err := <-finished:
					if err == nil || outcome == "cancelled" && err != context.Canceled {
						t.Fatal("wrong abandoned recovery result", err)
					}
				case <-time.After(time.Second):
					t.Fatal("abandoned recovery did not finish")
				}
				if peer.outgoing.len() != 0 {
					t.Fatal("abandoned recovery sent a recall")
				}
				return
			}
			// Native recovery needs the same directory lock. It must complete while
			// the coordinator waits, and its newer epoch must reach the recall.
			recovery := make(chan error, 1)
			go func() {
				_, exists, err := r.recoverResource(ctx, peerID, replicaRecord{Resource: resource, Owner: peerID, State: "M", Epoch: 9})
				if err == nil && !exists {
					err = fmt.Errorf("missing recovered owner")
				}
				recovery <- err
			}()
			select {
			case err := <-recovery:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("coordinator blocked native recovery")
			}
			close(peer.recoveryDone)
			select {
			case <-peer.outgoing.ready:
				message := takeMosi(peer.outgoing)
				if message.Packet == nil || message.Packet.Kind != "recall" || message.Packet.Epoch != 9 {
					t.Fatal("recall captured an obsolete epoch", message.Packet)
				}
				step, exists := r.steps.Load(message.Packet.ID)
				if !exists {
					t.Fatal("recall has no native operation")
				}
				step.(*replicaStep).finish(context.Canceled)
			case <-ctx.Done():
				t.Fatal("recovered owner was not recalled")
			}
			if err := <-finished; err != context.Canceled {
				t.Fatal("wrong recall result", err)
			}
		})
	}
}

func TestReplicationRecoveryReadyBelongsToConnection(t *testing.T) {
	r := replicaRecoveryFixture()
	r.done = make(chan struct{})
	r.password = scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewString("test-password") })
	policy := scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) })
	r.policy = scm.NewFunc(func(...scm.Scmer) scm.Scmer { return policy })
	id, boot := uuid.NewString(), uuid.NewString()
	old := &mosiPeer{recoveryDone: make(chan struct{})}
	current := &mosiPeer{recoveryDone: make(chan struct{}), outgoing: newMosiMailbox()}
	r.peers, r.peersBoot = map[string]*mosiPeer{id: current}, map[string]string{id: boot}
	if err := r.step(context.Background(), id, mosiPacket{Kind: "recall", ID: uuid.NewString()}); err == nil || current.outgoing.len() != 0 {
		t.Fatal("operation reached an unrecovered replacement connection", err)
	}
	request := replicaRequest{Boot: boot, User: "root", Hash: base64.StdEncoding.EncodeToString([]byte("test-password"))}
	encoded, err := encodeCommandParameters("hello_done", request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.handleMaster(context.Background(), id, old, "hello_done", encoded); err == nil {
		t.Fatal("old connection completed the new connection's recovery")
	}
	if current.recovered() {
		t.Fatal("stale hello published readiness")
	}
	if status := r.statuses(); len(status) != 1 || status[0].Boot != boot || status[0].Ready {
		t.Fatal("status did not identify the unrecovered replacement incarnation", status)
	}
	for i := 0; i < 2; i++ {
		if _, err := r.handleMaster(context.Background(), id, current, "hello_done", encoded); err != nil {
			t.Fatal(err)
		}
	}
	if !current.recovered() || len(r.directory.Records) != 0 {
		t.Fatal("readiness missing or manufactured resource rights")
	}
	if status := r.statuses(); len(status) != 1 || status[0].Boot != boot || !status[0].Ready {
		t.Fatal("status lost the recovered connection incarnation", status)
	}
}

func TestReplicationConnectionReadyAfterAllCachedBindings(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	r.directory.Users = map[string]replicaAuth{"a": {}, "b": {}}
	masterBoot := uuid.NewString()
	for incarnation := 0; incarnation < 2; incarnation++ {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		peer := &mosiPeer{ctx: ctx, done: make(chan struct{}), outgoing: newMosiMailbox(), channels: &sync.Map{}}
		finished := make(chan error, 1)
		reply := func(method, user string) {
			t.Helper()
			select {
			case <-peer.outgoing.ready:
				message := takeMosi(peer.outgoing)
				var request replicaRequest
				if len(message.Payload) < 1 || int(message.Payload[0])+1 > len(message.Payload) {
					t.Fatal("invalid recovery payload")
				}
				returnChannel := string(message.Payload[1 : 1+int(message.Payload[0])])
				if err := decodeReplicaParameters(method, message.Payload[1+int(message.Payload[0]):], &request); err != nil {
					t.Fatal(err)
				}
				if message.Channel != method || request.User != user {
					t.Fatal("unexpected recovery order", message.Channel, request.User)
				}
				data, err := marshalNode(replicaRecovery{Boot: masterBoot})
				if method == "hello_done" {
					data, err = marshalNode(true)
				}
				if err != nil {
					t.Fatal(err)
				}
				if !peer.dispatchMessage(mosiMessage{Channel: returnChannel, Payload: append([]byte{0}, data...)}, len(data), time.Time{}) {
					t.Fatal("return admission failed")
				}
			case <-ctx.Done():
				t.Fatal("recovery message missing", method)
			}
		}
		go func() { finished <- r.recoverConnection(peer, "a", replicaAuth{}) }()
		reply("hello", "a")
		select {
		case err := <-finished:
			if err != nil {
				t.Fatal(err)
			}
		case <-peer.outgoing.ready:
			message := takeMosi(peer.outgoing)
			t.Fatal("connection became ready before binding b", message.Channel)
		case <-ctx.Done():
			t.Fatal("first binding did not complete")
		}
		go func() { finished <- r.recoverConnection(peer, "b", replicaAuth{}) }()
		reply("hello", "b")
		reply("hello_done", "b")
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		if err := r.recoverConnection(peer, "a", replicaAuth{}); err != nil {
			t.Fatal(err)
		}
		if peer.outgoing.len() != 0 {
			t.Fatal("completed binding was sent again")
		}
	}
}

func TestReplicationHelloReplacesOlderEpochWithoutRevertingNewerGrant(t *testing.T) {
	for _, initialEpoch := range []uint64{1, 9} {
		t.Run(fmt.Sprint(initialEpoch), func(t *testing.T) {
			r := replicaRecoveryFixture()
			r.master = false
			resource := mosiResource{Database: "tenant"}
			r.directory.Records[resource.key()] = replicaRecord{Resource: resource, Owner: "placeholder", Epoch: initialEpoch}
			cell := r.resourceCell(resource)
			if initialEpoch == 9 {
				cell.ownstate.Initialize(mosi.M)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			peer := &mosiPeer{ctx: ctx, done: make(chan struct{}), outgoing: newMosiMailbox(), channels: &sync.Map{}}
			finished := make(chan error, 1)
			go func() { finished <- r.recoverConnection(peer, "user", replicaAuth{}) }()
			for _, method := range []string{"hello", "hello_done"} {
				select {
				case <-peer.outgoing.ready:
				case <-ctx.Done():
					t.Fatal("missing recovery request", method)
				}
				message := takeMosi(peer.outgoing)
				if message.Channel != method {
					t.Fatalf("recovery channel %s, want %s", message.Channel, method)
				}
				channel := string(message.Payload[1 : 1+int(message.Payload[0])])
				var response any = replicaRecovery{Boot: uuid.NewString(), Resources: []replicaRecord{{Resource: resource, Owner: "master", State: "S", Epoch: 7}}}
				if method == "hello_done" {
					response = true
				}
				data, err := marshalNode(response)
				if err != nil {
					t.Fatal(err)
				}
				if !peer.dispatchMessage(mosiMessage{Channel: channel, Payload: append([]byte{0}, data...)}, len(data), time.Time{}) {
					t.Fatal("recovery reply rejected")
				}
			}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			if got := r.directory.Records[resource.key()].Epoch; got != max(initialEpoch, 7) {
				t.Fatalf("recovered epoch %d, want %d", got, max(initialEpoch, 7))
			}
			if initialEpoch == 9 && cell.ownstate.Phase() != mosi.M {
				t.Fatal("late hello reverted the newer wire grant")
			}
		})
	}
}

func TestReplicationSchemaDigestPreservesJSONDefaultValues(t *testing.T) {
	r := replicaRecoveryFixture()
	absent := []byte(`{"name":"tenant","tables":{"items":{"Columns":[{"Name":"value"}]}}}`)
	explicitNull := []byte(`{"name":"tenant","tables":{"items":{"PShards":null,"Columns":[{"Name":"value","Default":null}]}}}`)
	first, err := r.schemaDigest(absent)
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.schemaDigest(explicitNull)
	if err != nil || first != second {
		t.Fatal("equivalent legacy and native declarations have different identities", err)
	}
	objectNull := []byte(`{"name":"tenant","tables":{"items":{"Columns":[{"Name":"value","Default":{"member":null}}]}}}`)
	emptyObject := []byte(`{"name":"tenant","tables":{"items":{"Columns":[{"Name":"value","Default":{}}]}}}`)
	first, err = r.schemaDigest(objectNull)
	if err != nil {
		t.Fatal(err)
	}
	second, err = r.schemaDigest(emptyObject)
	if err != nil || first == second {
		t.Fatal("different JSON defaults lost their schema identity", err)
	}
}

func TestReplicationCoordinationWaitsForRecoveringParticipant(t *testing.T) {
	for _, outcome := range []string{"recovered", "cancelled", "disconnected"} {
		t.Run(outcome, func(t *testing.T) {
			r := replicaRecoveryFixture()
			resource := mosiResource{Database: "tenant"}
			peer := &mosiPeer{outgoing: newMosiMailbox(), done: make(chan struct{}), recoveryDone: make(chan struct{})}
			r.peers = map[string]*mosiPeer{"reader": peer}
			cell := r.resourceCell(resource)
			cell.ownstate.Initialize(mosi.O)
			pending, _ := cell.ownstate.Request(mosi.M)
			r.directory.Records[r.resourceKey(resource)] = replicaRecord{Resource: resource, Owner: r.id, Epoch: 5, State: "O", Readers: map[string]bool{"reader": true}}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				finished <- r.coordinate(ctx, r.id, mosiPacket{Kind: "write", ID: pending.Flight().ID(), Resource: resource, Sequence: 1})
			}()
			select {
			case <-peer.outgoing.ready:
				t.Fatal("invalidation preceded participant recovery")
			case err := <-finished:
				t.Fatal("connected participant recovery was treated as an outage", err)
			case <-time.After(20 * time.Millisecond):
			}
			if outcome != "recovered" {
				if outcome == "cancelled" {
					cancel()
				} else {
					close(peer.done)
				}
				select {
				case err := <-finished:
					if err == nil || outcome == "cancelled" && err != context.Canceled {
						t.Fatal("wrong abandoned recovery result", err)
					}
				case <-time.After(time.Second):
					t.Fatal("abandoned participant recovery did not finish")
				}
				return
			}
			// Recovery needs this same native coordination boundary. It may
			// publish a newer epoch before completing the connection handshake.
			coordination, err := cell.clusterstate.Coordinate(ctx)
			if err != nil {
				t.Fatal("coordinator blocked participant recovery", err)
			}
			r.updateRecord(resource, func(record *replicaRecord) bool { record.Epoch = 9; return true })
			coordination.Release()
			close(peer.recoveryDone)
			select {
			case <-peer.outgoing.ready:
				packet := takeMosi(peer.outgoing).Packet
				if packet == nil || packet.Kind != "invalidate" || packet.Epoch != 9 {
					t.Fatal("operation retained its pre-recovery epoch", packet)
				}
				if err := r.receivePacket("reader", &mosiPacket{Kind: "ack", ID: packet.ID, Resource: resource, Epoch: packet.Epoch}); err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("recovered participant was not invalidated")
			}
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			mark := r.directory.Records[r.resourceKey(resource)].Requests[r.id]
			r.mu.Unlock()
			if !mark.Completed || mark.ID != pending.Flight().ID() || mark.Sequence != 1 {
				t.Fatal("recovery replaced the original native acquisition flight", mark)
			}
		})
	}
}

// A split can publish an additional UUID after the native topology was
// collected. Its own live rights must still cross the reconnect handshake.
func TestReplicationRecoveryInventoryIncludesNewPartitionAuthority(t *testing.T) {
	r := replicaRecoveryFixture()
	r.master = false
	resource := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	cell := r.declareShardResource(resource, r.id, true)
	cell.current.Store(&storageShard{uuid: uuid.MustParse(resource.Shard)})
	cell.ownstate.Publish(mosi.IO) // delegated local executor; outward M survives
	records := r.recoveryInventorySnapshot(map[string]replicaRecord{}, func(name string) bool { return name == "tenant" })
	if len(records) != 1 || records[0].Resource != resource || records[0].Owner != r.id || records[0].State != "M" || records[0].Content != resource.Shard {
		t.Fatalf("new native partition lost its independent authority: %+v", records)
	}
	if cell.ownstate.Phase() != mosi.IO {
		t.Fatal("inventory acquired local read rights")
	}
}

func TestReplicationRecoveryInventoryDoesNotPromoteUnlistedPlacements(t *testing.T) {
	r := replicaRecoveryFixture()
	resource := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	cell := r.resourceCell(resource)
	cell.current.Store(&storageShard{uuid: uuid.MustParse(resource.Shard)})
	r.backups[resource.key()] = replicaBackup{Resource: resource, Content: resource.Shard}
	r.directory.Records[resource.key()] = replicaRecord{Resource: resource, Owner: r.id, Epoch: 7, Content: resource.Shard}
	records := r.recoveryInventorySnapshot(map[string]replicaRecord{}, func(name string) bool { return name == "tenant" })
	if len(records) != 0 {
		t.Fatalf("placement became an authority report: %+v", records)
	}
	cell.clusterstate.Initialize(mosi.M)
	records = r.recoveryInventorySnapshot(map[string]replicaRecord{}, func(string) bool { return false })
	if len(records) != 0 {
		t.Fatalf("inventory bypassed database authentication: %+v", records)
	}
}

func TestReplicationSlaveCleanupRetainsCompletedLocalGeneration(t *testing.T) {
	table, engine := createDurabilityTestTable(t, "treplication_slave_gc", 3)
	table.schema.rebuild(true, false, false, table)
	original := table.ActiveShards()[0]
	private := NewShard(table)
	table.mu.Lock()
	table.Shards = []*storageShard{private}
	table.publishTopologyLocked()
	table.mu.Unlock()
	table.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(703), scm.NewString("acknowledged")}}, nil, scm.NewNil(), false, nil)
	completed := private.rebuild(true)
	table.mu.Lock()
	table.Shards = []*storageShard{original}
	table.publishTopologyLocked()
	table.mu.Unlock()
	r := replicaRecoveryFixture()
	r.master = false
	resource := completed.replicationResource()
	if err := r.saveBackup(resource, completed.uuid.String(), nil); err != nil {
		t.Fatal(err)
	}
	read := func() []byte {
		reader := engine.ReadColumn(completed.uuid.String(), "id")
		defer reader.Close()
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal("completed local generation is unreadable", err)
		}
		return data
	}
	before := read()
	previous := replication.Swap(r)
	defer replication.Store(previous)
	cleanShards(table.schema, table.schema.persistence.StorageIdentity())
	if after := read(); !bytes.Equal(before, after) || len(after) == 0 {
		t.Fatal("slave cleanup removed independently completed data before catalog checkpoint")
	}
	if r.resourceCell(resource).ownstate.Initialized() {
		t.Fatal("placement retention manufactured MOSI authority")
	}
}

func TestReplicationCreatedResourceAnnouncementUsesLiveRights(t *testing.T) {
	leaf := replicaRecoveryFixture()
	leaf.master = false
	data := mosiResource{Database: "tenant", Table: "items", Shard: uuid.NewString()}
	leaf.declareShardResource(data, leaf.id, true)
	master := replicaRecoveryFixture()
	master.restoring[data.Database] = true
	master.directory.Records[data.key()] = replicaRecord{Resource: data, State: "IO", Epoch: 1}
	placement := replicaRecord{Resource: data, Content: data.Shard}
	auth := replicaAuth{Databases: map[string]bool{data.Database: true}}
	if _, err := master.recoverPeer(context.Background(), leaf.id, replicaRequest{Boot: leaf.boot, Resources: []replicaRecord{placement}}, auth); err != nil {
		t.Fatal(err)
	}
	if master.resourceKnown(data) {
		t.Fatal("placement report established authority")
	}
	reports := leaf.createdResourceInventory(data.Database)
	if len(reports) != 1 || reports[0].Resource != data || reports[0].State != "M" || !reports[0].InitialClaimed {
		t.Fatalf("missing live creation proof: %+v", reports)
	}
	reply, err := master.recoverPeer(context.Background(), leaf.id, replicaRequest{Boot: leaf.boot, Resources: reports}, auth)
	if err != nil || len(reply.Resources) != 1 || reply.Resources[0].Owner != leaf.id || !reply.Resources[0].InitialClaimed {
		t.Fatal("creation report was not accepted", reply, err)
	}
	if !master.resourceKnown(data) || master.resourceCell(data).ownstate.Phase() != mosi.IO {
		t.Fatal("owner was omitted or its backup was promoted")
	}
	if len(leaf.createdResourceInventory("another_tenant")) != 0 {
		t.Fatal("creation report crossed database scope")
	}
	leaf.updateRecord(data, func(record *replicaRecord) bool { record.InitialClaimed = true; return true })
	if len(leaf.createdResourceInventory(data.Database)) != 0 {
		t.Fatal("acknowledged creation was repeatedly announced")
	}
	leaf.updateRecord(data, func(record *replicaRecord) bool { record.InitialClaimed = false; return true })
	leaf.resourceCell(data).clusterstate.Publish(mosi.IO)
	if len(leaf.createdResourceInventory(data.Database)) != 0 {
		t.Fatal("invalid placement became a creation proof")
	}
}
