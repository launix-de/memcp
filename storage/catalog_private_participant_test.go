/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func privateParticipantRecord() catalogDecisionRecord {
	const id = "11111111-1111-4111-8111-111111111111"
	const other = "22222222-2222-4222-8222-222222222222"
	created := &table{Name: "new_private", RuntimeIdentity: other, CreatorTxID: id + "/1", CreatorIncarnation: id, CatalogDecisionID: id}
	created.CatalogVersion.Store(1)
	return catalogDecisionRecord{Format: 35, Kind: "prepare", Database: "private_authority", Incarnation: id, Transaction: id + "/1", Decision: id, Installation: id, Boot: id, Version: 1, Distributed: true, Tables: []*table{created}, AuthorityStorage: "local-authority", Participants: []catalogParticipantIdentity{{"private_authority", id}, {"private_rows", other}}}
}

func TestPrivateCatalogParticipantRequiredDomainAndLegacyFences(t *testing.T) {
	record := privateParticipantRecord()
	encoded := encodeCatalogDecision(&record)
	decoded, err := decodeCatalogDecision(encoded)
	if err != nil || decoded == nil || !strings.HasPrefix(encoded, catalogPrivateParticipantJournalPrefix) || !decoded.hasRowParticipants() || len(decoded.Tables) != 1 {
		t.Fatalf("V35 original private decision failed: %v", err)
	}
	for version := 1; version <= 34; version++ {
		old := record
		old.Format = version
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&old)); err == nil {
			t.Fatalf("V%d acquired pure private participant authority", version)
		}
	}
	wrong := strings.Replace(encoded, catalogPrivateParticipantJournalPrefix, catalogParticipantJournalPrefix, 1)
	if _, err := decodeCatalogDecision(wrong); err == nil {
		t.Fatal("new private profile accepted under old participant prefix")
	}
	// A real historical single-database private frame remains V1.
	single := record
	single.Format = 1
	single.Participants = nil
	single.AuthorityStorage = ""
	if _, err := decodeCatalogDecision(encodeCatalogDecision(&single)); err != nil {
		t.Fatalf("historical private CREATE changed: %v", err)
	}
}

func TestPrivateCatalogParticipantRejectsInvalidAuthorityAndSidecars(t *testing.T) {
	base := privateParticipantRecord()
	raw, _ := json.Marshal(base)
	for _, change := range []func(*catalogDecisionRecord){
		func(r *catalogDecisionRecord) { r.Tables = nil },
		func(r *catalogDecisionRecord) { r.Participants = r.Participants[:1] },
		func(r *catalogDecisionRecord) { r.Participants = nil },
		func(r *catalogDecisionRecord) { r.AuthorityStorage = "" },
		func(r *catalogDecisionRecord) { r.Namespace = r.Decision },
		func(r *catalogDecisionRecord) { r.Distributed = false },
		func(r *catalogDecisionRecord) { r.Transaction = "cluster/1" },
		func(r *catalogDecisionRecord) { r.Participants[1] = r.Participants[0] },
		func(r *catalogDecisionRecord) { r.Participants[0].Incarnation = r.Participants[1].Incarnation },
		func(r *catalogDecisionRecord) { r.Tables[0].CreatorTxID = r.Boot + "/2" },
		func(r *catalogDecisionRecord) { r.Tables[0].Foreign = []foreignKey{{Id: "private_fk"}} },
		func(r *catalogDecisionRecord) { r.Tables = append(r.Tables, r.Tables[0]) },
	} {
		var trial catalogDecisionRecord
		if err := json.Unmarshal(raw, &trial); err != nil {
			t.Fatal(err)
		}
		change(&trial)
		if _, err := decodeCatalogDecision(encodeCatalogDecision(&trial)); err == nil {
			t.Fatal("invalid private/participant identity accepted")
		}
	}
	for _, field := range []string{"sources", "foreign_keys", "native_declarations", "table_drops", "allocator_resets", "column_defaults", "unknown_authority"} {
		payload := append([]byte(`{"`+field+`":null,`), raw[1:]...)
		if _, err := decodeCatalogDecision(catalogPrivateParticipantJournalPrefix + base64.RawURLEncoding.EncodeToString(payload)); err == nil {
			t.Fatalf("explicit unowned field %s was accepted", field)
		}
	}
}

func privateCatalogParticipantFixture(t *testing.T) (*TxContext, *database, *database, *table, *table) {
	t.Helper()
	makeDB := func(name, id string) *database {
		db := newDatabase()
		db.Name = name
		db.incarnation.Store(&id)
		db.catalogVersion = 1
		db.loadOnce.Do(func() {})
		databases.Set(name, db)
		t.Cleanup(func() { databases.Remove(name) })
		return db
	}
	authority := makeDB("private_owner_"+t.Name(), "11111111-1111-4111-8111-111111111111")
	rows := makeDB("private_rows_"+t.Name(), "22222222-2222-4222-8222-222222222222")
	tx := &TxContext{transactionState: &transactionState{Mode: TxACID, State: TxActive}}
	wal := authority.incarnationID() + "/1"
	tx.walTxID.Store(&wal)
	tx.catalogIdentity.Store(&catalogIdentity{database: authority, lateCreates: true, Database: authority.Name, Incarnation: authority.incarnationID(), Decision: authority.incarnationID()})
	pending := &table{Name: "created", RuntimeIdentity: "33333333-3333-4333-8333-333333333333", schema: authority, CreatorTxID: wal, CreatorIncarnation: authority.incarnationID(), CatalogDecisionID: authority.incarnationID()}
	pending.creator.Store(tx.transactionState)
	pending.CatalogVersion.Store(2)
	authority.tables.Set(pending.Name, pending)
	intents := []*table{pending}
	tx.catalogIntents.Store(&intents)
	row := &table{Name: "rows", RuntimeIdentity: "44444444-4444-4444-8444-444444444444", schema: rows}
	row.CatalogVersion.Store(1)
	rows.tables.Set(row.Name, row)
	return tx, authority, rows, pending, row
}

func TestPrivateCatalogRowParticipantGenerationAndOwner(t *testing.T) {
	tx, authority, rows, pending, row := privateCatalogParticipantFixture(t)
	if !tx.ownsPrivateCatalogRowDecision() || !tx.lateCreateRowAllowed(pending) || !tx.lateCreateRowAllowed(row) {
		t.Fatal("same original private/local row owner rejected")
	}
	replacement := &table{Name: pending.Name, RuntimeIdentity: pending.RuntimeIdentity, schema: authority}
	authority.tables.Set(pending.Name, replacement)
	if tx.ownsPrivateCatalogRowDecision() || tx.lateCreateRowAllowed(pending) {
		t.Fatal("replaced private generation was borrowed")
	}
	authority.tables.Set(pending.Name, pending)
	original := pending.creator.Load()
	pending.creator.Store(nil)
	if tx.ownsPrivateCatalogRowDecision() {
		t.Fatal("constructor without actual original creator accepted")
	}
	pending.creator.Store(original)
	databases.Remove(rows.Name)
	if tx.lateCreateRowAllowed(row) {
		t.Fatal("removed row database accepted")
	}
	databases.Set(rows.Name, rows)
	rows.tables.Set(row.Name, &table{Name: row.Name, schema: rows})
	if tx.lateCreateRowAllowed(row) {
		t.Fatal("stale committed row generation accepted")
	}
	rows.tables.Set(row.Name, row)
	identity := *tx.catalogIdentity.Load()
	identity.Incarnation = rows.incarnationID()
	tx.catalogIdentity.Store(&identity)
	if tx.ownsPrivateCatalogRowDecision() || tx.lateCreateRowAllowed(row) {
		t.Fatal("changed authority incarnation accepted")
	}
}

func TestPrivateCatalogParticipantAdmissionChecksEveryLocalDataDatabase(t *testing.T) {
	tx, authority, rows, _, row := privateCatalogParticipantFixture(t)
	shard := &storageShard{t: row}
	directory := new(sync.Map)
	directory.Store(shard, &storageShardTransaction{})
	tx.shards.Store(directory)
	tx.recoveryDecisionDatabases.Store(rows, true)
	validate := func() error {
		tx.mu.Lock()
		defer tx.mu.Unlock()
		return tx.validateLateCreateOwnerLocked(authority, true)
	}
	if err := validate(); err != nil {
		t.Fatalf("original local row/recovery database rejected: %v", err)
	}
	databases.Remove(rows.Name)
	if err := validate(); err == nil {
		t.Fatal("removed data/recovery identity admitted")
	}
	databases.Set(rows.Name, rows)
	tx.shards.Store(nil)
	tx.recoveryDecisionDatabases.Delete(rows)
	// The declaration database is NOT widened: existing begin admission owns it.
	identity := tx.catalogIdentity.Load()
	var failure any
	func() {
		defer func() { failure = recover() }()
		tx.beginCatalogDeclaration(rows, catalogCreateKind, nil)
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "limited to its original database") || tx.catalogIdentity.Load() != identity || tx.hasCatalogIntents() == false {
		t.Fatal("foreign declaration changed the original owner")
	}
}

func TestPrivateCatalogParticipantRejectsPreparedAndSharedProfiles(t *testing.T) {
	tx, authority, rows, _, row := privateCatalogParticipantFixture(t)
	validate := func() error {
		tx.mu.Lock()
		defer tx.mu.Unlock()
		return tx.validateLateCreateOwnerLocked(authority, true)
	}
	tx.prepared = &acidPreparation{}
	if err := validate(); err == nil {
		t.Fatal("already prepared declaration owner accepted")
	}
	tx.prepared = nil
	tx.decisionStarted = true
	if err := validate(); err == nil {
		t.Fatal("already deciding declaration owner accepted")
	}
	tx.decisionStarted = false
	tx.remoteActive = 1
	if err := validate(); err == nil {
		t.Fatal("active remote owner accepted")
	}
	tx.remoteActive = 0
	tx.remoteInvocation = true
	if validate() == nil || tx.ownsPrivateCatalogRowDecision() || tx.lateCreateRowAllowed(row) {
		t.Fatal("remote invocation adopted local private authority")
	}
	tx.remoteInvocation = false
	tx.clusterNumber.Store(1)
	if tx.lateCreateRowAllowed(row) || tx.ownsPrivateCatalogRowDecision() || validate() == nil {
		t.Fatal("distributed owner accepted")
	}
	tx.clusterNumber.Store(0)
	old := sharedClusterMounts.Load()
	mounted := map[string]bool{rows.Name: true}
	sharedClusterMounts.Store(&mounted)
	defer sharedClusterMounts.Store(old)
	if tx.lateCreateRowAllowed(row) {
		t.Fatal("shared row participant accepted")
	}
	tx.recoveryDecisionDatabases.Store(rows, true)
	if validate() == nil {
		t.Fatal("shared recovery database accepted")
	}
}

func TestPrivateCatalogParticipantPinsAndInventoryUseExistingOwner(t *testing.T) {
	tx, authority, rows, _, row := privateCatalogParticipantFixture(t)
	shard := &storageShard{t: row}
	row.PersistencyMode = Safe
	prep := &acidPreparation{done: make(chan struct{})}
	if err := tx.pinCatalogParticipantDatabases(prep, map[*storageShard]*storageShardTransaction{shard: {}}); err != nil {
		t.Fatal(err)
	}
	defer prep.release()
	if len(prep.catalogDatabases) != 2 || !prep.catalogDatabases[authority] || !prep.catalogDatabases[rows] || authority.localCatalogPins.Load() != 1 || rows.localCatalogPins.Load() != 1 || tx.publicCatalogChanges() != nil || tx.publicCatalogEntered.Load() {
		t.Fatal("participant pin invented public owner or missed actual databases")
	}
	tx.prepared = prep
	list, err := tx.catalogRowParticipantInventory()
	if err != nil || len(list) != 2 {
		t.Fatalf("private participant inventory failed: %v", err)
	}
	tx.catalogIntents.Store(nil)
	if _, err := tx.catalogRowParticipantInventory(); err == nil {
		t.Fatal("inventory accepted a retired private decision")
	}
	if tx.publicCatalogChanges() != nil {
		t.Fatal("inventory fabricated public amendment")
	}
}

// A prepare envelope and its child enrollment must agree on the complete
// authority UUID domain. Direct profile checks isolate this V35 guard from
// unrelated creator/participant mismatch rejection later in the decoder.
func TestPrivateCatalogParticipantRejectsNilAndMalformedAuthority(t *testing.T) {
	const nilIdentity = "00000000-0000-0000-0000-000000000000"
	for _, field := range []string{"decision", "installation", "boot", "incarnation"} {
		for _, invalid := range []struct{ name, value string }{
			{"nil", nilIdentity},
			{"malformed", "not-a-native-uuid"},
			{"absent", ""},
		} {
			t.Run(field+"/"+invalid.name, func(t *testing.T) {
				record := privateParticipantRecord()
				switch field {
				case "decision":
					record.Decision = invalid.value
					record.Tables[0].CatalogDecisionID = invalid.value
				case "installation":
					record.Installation = invalid.value
				case "boot":
					record.Boot = invalid.value
					record.Transaction = invalid.value + "/1"
					record.Tables[0].CreatorTxID = record.Transaction
				case "incarnation":
					record.Incarnation = invalid.value
					record.Participants[0].Incarnation = invalid.value
					record.Tables[0].CreatorIncarnation = invalid.value
				}
				if record.validPrivateCatalogParticipantProfile() {
					t.Fatal("V35 profile accepted an invalid authority UUID")
				}
				if _, err := decodeCatalogDecision(encodeCatalogDecision(&record)); err == nil {
					t.Fatal("V35 decoder accepted an invalid authority UUID")
				}
			})
		}
	}
	valid := privateParticipantRecord()
	if !valid.validPrivateCatalogParticipantProfile() {
		t.Fatal("complete existing private authority was rejected")
	}
}
