/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func retainedOwnedStatementSlot(t *testing.T, changes *publicCatalogChanges, target *table, name string) *catalogStatementTriggerSlot {
	t.Helper()
	reservation := newStatementTriggerDefinition(TriggerDescription{Name: name, Timing: AfterStatement})
	reservation.pendingDecision, reservation.reservation = changes.owner.pendingCatalogKey(), true
	target.reserveDeclarationTrigger(changes.owner, name, true)
	target.mu.Lock()
	target.setStatementTriggerLocked(reservation)
	target.mu.Unlock()
	reservation.memory.retain(changes.db)
	slot := &catalogStatementTriggerSlot{table: target, tableName: target.Name, identity: target.RuntimeIdentity, reservation: reservation}
	if changes.statementTriggers == nil {
		changes.statementTriggers = make(map[string]*catalogStatementTriggerSlot)
	}
	changes.statementTriggers[name] = slot
	t.Cleanup(func() {
		if changes.statementTriggers[name] == slot {
			target.releaseDeclarationTrigger(changes.owner, name)
			changes.closeStatementTriggerSlotLocked(slot, false)
			delete(changes.statementTriggers, name)
		}
	})
	return slot
}

func TestCancelledOwnedStatementSlotReleasesExactNameAndSourceBeforeGeneration(t *testing.T) {
	tx, changes, cancelled, surviving, dropped := cancelledCatalogInputFixture(t)
	removed := retainedOwnedStatementSlot(t, changes, cancelled, "cancelled_statement")
	kept := retainedOwnedStatementSlot(t, changes, surviving, "surviving_statement")
	lease, keptLease, dropLease := changes.leases[cancelled], changes.leases[surviving], changes.leases[dropped]
	validateCancelledCatalogIntents(tx, changes.db, []*table{cancelled}, tx.publicForeignAmendments())
	changes.retireCancelledCatalogInputs(tx, []*table{cancelled})
	if changes.statementTriggers[removed.reservation.header.Name] != nil || len(cancelled.Triggers) != 0 ||
		removed.reservation.memory.references != 0 || removed.reservation.memory.owner != nil ||
		lease.owner != nil || cancelled.writeAdmission.triggerNames != nil {
		t.Fatal("canceled original generation retained its trigger header, reservation, memory or lease")
	}
	if changes.statementTriggers[kept.reservation.header.Name] != kept || kept.reservation.memory.references != 1 ||
		changes.leases[surviving] != keptLease || changes.leases[dropped] != dropLease || changes.db.tables.Get(cancelled.Name) != cancelled {
		t.Fatal("private slot retirement changed a surviving endpoint or removed storage prematurely")
	}
	changes.db.tables.Remove(cancelled.Name)
	changes.publishViews(tx.publicForeignAmendments(), changes.views.Load().tables)
	if _, ok := changes.statementInputTables()[surviving]; !ok {
		t.Fatal("surviving headless statement input lost its original owner")
	}
}

func TestCancelledOwnedStatementSlotRefusesLiveHeadOrWrongReservationBeforeEffects(t *testing.T) {
	tx, changes, cancelled, _, _ := cancelledCatalogInputFixture(t)
	slot := retainedOwnedStatementSlot(t, changes, cancelled, "pending_statement")
	before, lease := changes.views.Load(), changes.leases[cancelled]
	assertUnchanged := func() {
		t.Helper()
		if changes.statementTriggers[slot.reservation.header.Name] != slot || changes.leases[cancelled] != lease ||
			lease.owner == nil || changes.views.Load() != before || slot.reservation.memory.references != 1 ||
			len(cancelled.Triggers) != 1 {
			t.Fatal("refused slot retirement changed native declaration state")
		}
	}
	slot.head = newStatementTriggerDefinition(TriggerDescription{Name: slot.reservation.header.Name, Timing: AfterStatement})
	requirePanic(t, func() { changes.retireCancelledCatalogInputs(tx, []*table{cancelled}) })
	slot.head = nil
	assertUnchanged()
	identity := slot.identity
	slot.identity = "another-native-generation"
	requirePanic(t, func() { changes.retireCancelledCatalogInputs(tx, []*table{cancelled}) })
	slot.identity = identity
	assertUnchanged()
	decision := slot.reservation.pendingDecision
	slot.reservation.pendingDecision = "another-original-decision"
	requirePanic(t, func() { changes.retireCancelledCatalogInputs(tx, []*table{cancelled}) })
	slot.reservation.pendingDecision = decision
	assertUnchanged()
}

func TestOwnedStatementTriggerUsesExistingJournalDomainAndSingleRecipe(t *testing.T) {
	const authority = "11111111-1111-4111-8111-111111111111"
	const identity = "22222222-2222-4222-8222-222222222222"
	db := newDatabase()
	db.Name = "owned_statement_journal"
	target := &table{schema: db, Name: "owned_statement_target", RuntimeIdentity: identity,
		CreatorTxID: authority + "/1", CatalogDecisionID: authority, CreatorIncarnation: authority,
		PersistencyMode: Safe}
	target.CatalogVersion.Store(1)
	target.schemaTopology.Store(&tableSchemaTopology{})
	target.initializeNewAllocator(1)
	header := TriggerDescription{Name: "owned_statement_recipe", Timing: AfterStatement,
		Language: "native-owned-source-test", Source: "retained source", StatementEvents: []string{"update"}}
	pending := newStatementTriggerDefinition(header)
	pending.pendingDecision = authority
	target.Triggers = []TriggerDescription{pending.triggerHeader()}
	record := &catalogDecisionRecord{Format: 22, Kind: "prepare", Database: db.Name, Incarnation: authority,
		Transaction: authority + "/1", Decision: authority, Installation: authority, Boot: authority, Version: 1, Distributed: true,
		Tables: []*table{target}, StatementTriggers: []catalogStatementTriggerDeclaration{{Table: target.Name, Identity: identity, Name: header.Name, Header: &header}}}
	encoded := encodeCatalogDecision(record)
	decoded, err := decodeCatalogDecision(encoded)
	if err != nil || decoded == nil || !strings.HasPrefix(encoded, catalogOwnedDeclarationJournalPrefix) ||
		len(decoded.Tables) != 1 || len(decoded.Tables[0].Triggers) != 0 || len(decoded.StatementTriggers) != 1 {
		t.Fatalf("existing owned domain duplicated/lost the private recipe: %v", err)
	}
	// Replay's existing owner installs all accepted constructors before source
	// deltas. This applies the exact decoded UUID recipe, not the creator's Proc.
	recovered := decoded.Tables[0]
	recovered.schema = db
	db.tables.Set(recovered.Name, recovered)
	db.recoverStatementTriggerDeclarations(decoded.StatementTriggers)
	if len(recovered.Triggers) != 1 || recovered.Triggers[0].Source != header.Source ||
		recovered.Triggers[0].statementDefinition.memory.references != 1 {
		t.Fatal("existing replay failed to install the single accepted source header")
	}
	defer recovered.releaseStatementTriggerMemory(db)
	db.catalogVersion = 1
	checkpoint, err := json.Marshal(recovered)
	if err != nil {
		t.Fatal(err)
	}
	var restored table
	if err := json.Unmarshal(checkpoint, &restored); err != nil || len(restored.Triggers) != 1 || restored.Triggers[0].Source != header.Source {
		t.Fatalf("existing checkpoint header lost accepted constructor trigger: %v", err)
	}
	for _, version := range []int{5, 7} {
		record.Format = version
		if _, err := decodeCatalogDecision(encodeCatalogDecision(record)); err == nil {
			t.Fatalf("historical public trigger format %d acquired private constructor authority", version)
		}
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, catalogOwnedDeclarationJournalPrefix))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	fields["unknown_owned_trigger_authority"] = json.RawMessage("true")
	payload, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeCatalogDecision(catalogOwnedDeclarationJournalPrefix + base64.RawURLEncoding.EncodeToString(payload)); err == nil {
		t.Fatal("existing strict owned domain accepted an unknown authority field")
	}
}

func TestOwnedStatementInputFreezesThePrivateConstructorHeader(t *testing.T) {
	tx, changes, constructor, _, _ := cancelledCatalogInputFixture(t)
	slot := retainedOwnedStatementSlot(t, changes, constructor, "frozen_statement")
	history := []catalogDeclarationAmendment{{statementTrigger: &catalogStatementTriggerAmendment{slot: slot}}}
	tx.catalogAmendments.Store(&history)
	before := constructor.showColumnsSnapshot.Load()
	called := false
	var failure any
	func() {
		defer func() { failure = recover() }()
		tx.amendCatalogDeclaration(constructor, func(*table) bool { called = true; return true })
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "private declaration is already bound") || called ||
		constructor.showColumnsSnapshot.Load() != before || tx.catalogAmendments.Load() != &history {
		t.Fatalf("compiled original constructor input did not freeze the existing amendment boundary: %v", failure)
	}
}

func TestOwnedStatementInputDoesNotBroadenTableRetirementInEitherOrder(t *testing.T) {
	tx, changes, constructor, public, dropped := cancelledCatalogInputFixture(t)
	tx.failureTracking.Store(true)
	defer tx.failureTracking.Store(false)
	refused := func(body func()) {
		t.Helper()
		var failure any
		func() { defer func() { failure = recover() }(); body() }()
		conflict, semantic := failure.(*catalogDeclarationProfileConflict)
		if !semantic || conflict.diagnostic.Slice()[1].String() != "table-drop-statement-trigger" ||
			tx.failureCompletion(tx.ID, tx.statementGeneration.Load(), failure) != "untouched" {
			t.Fatalf("unsupported enforcing/retirement composition lost its untouched semantic refusal: %v", failure)
		}
	}
	history := []catalogDeclarationAmendment{{statementTrigger: &catalogStatementTriggerAmendment{
		slot: &catalogStatementTriggerSlot{table: constructor}}}}
	tx.catalogAmendments.Store(&history)
	before := changes.views.Load()
	refused(func() { changes.stageTableDrop(tx, public, nil) })
	if tx.catalogAmendments.Load() != &history || changes.views.Load() != before {
		t.Fatal("reverse retirement refusal changed the admitted original program")
	}
	changes.views.Store(&publicCatalogViews{tables: before.tables, dropped: map[*table]struct{}{dropped: {}}})
	refused(func() { tx.beginCatalogDeclaration(changes.db, catalogStatementTriggerKind, nil) })
}

// Exercise the actual resource retirement owner, not a synthetic false/true
// flag pair: the same original T keeps a real native row writer while its
// headless source slot and constructor generation retire before a new CREATE.
func TestRetiredOwnedStatementPhaseAllowsOriginalPrivateCreateAgain(t *testing.T) {
	tx, changes, constructor, _, _ := cancelledCatalogInputFixture(t)
	tx.Mode = TxACID
	identity := *tx.catalogIdentity.Load()
	identity.lateCreates = true
	tx.catalogIdentity.Store(&identity)
	tx.publicCatalogEntered.Store(true)
	tx.rowAccessed.Store(true)
	retainedOwnedStatementSlot(t, changes, constructor, "rewound_owned_statement")
	selected := []catalogDeclarationAmendment{}
	tx.catalogAmendments.Store(&selected)
	changes.publishViews(selected, changes.views.Load().tables)

	// The surviving writer is a different public endpoint, admitted by the
	// actual native writer owner and retained in the SAME resource directory.
	prior := &table{Name: "original_prior_rows", RuntimeIdentity: "33333333-3333-4333-8333-333333333333", schema: changes.db}
	prior.CatalogVersion.Store(1)
	changes.db.catalogVersion = 1
	changes.db.tables.Set(prior.Name, prior)
	rowLease, err := prior.writeAdmission.admit(context.Background(), tx.transactionState, tableRowWriteAdmission, false, prior)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rowLease.Close() })
	tx.getOrComputeResource("original-prior-row-input", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(rowLease) }))
	tx.getOrComputeResource(publicDeclarationResourceKey, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(changes) }))
	modePin := changes.db.admitLocalCatalog(false)
	t.Cleanup(func() { _ = modePin.Close() })
	tx.getOrComputeResource(lateCreateResourceKey, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(modePin) }))
	originalResource := tx.resourceScope().entries["original-prior-row-input"]

	// This is the same exact headless-input retirement used by the savepoint
	// discard owner before removing the canceled generation's storage.
	validateCancelledCatalogIntents(tx, changes.db, []*table{constructor}, selected)
	changes.retireCancelledCatalogInputs(tx, []*table{constructor})
	changes.db.tables.Remove(constructor.Name)
	tx.catalogIntents.Store(nil)
	db := changes.db
	tx.beginResourceDecision()
	func() {
		defer tx.finishResourceDecision()
		tx.retireEmptyPublicCatalogPhase()
		tx.retireEmptyLateCreatePhase()
	}()
	if !tx.publicCatalogEntered.Load() || tx.publicCatalogChanges() != nil || tx.catalogIdentity.Load() != nil ||
		tx.catalogIntents.Load() != nil || db.tables.Get(constructor.Name) != nil || len(constructor.Triggers) != 0 ||
		rowLease.owner != &prior.writeAdmission || prior.writeAdmission.writers[tx.transactionState].leases != 1 ||
		tx.resourceScope().entries["original-prior-row-input"] != originalResource || db.localCatalogPins.Load() != 0 {
		t.Fatal("source retirement lost the original native writer or retained an actual declaration generation")
	}
	validate := func() error {
		tx.mu.Lock()
		defer tx.mu.Unlock()
		return tx.validateLateCreateOwnerLocked(db, true)
	}
	if err := validate(); err != nil {
		t.Fatalf("retired public source history blocked the same original private owner: %v", err)
	}
	scope := tx.resourceScope()
	scope.mu.Lock()
	tx.mu.Lock()
	readOnly := tx.catalogReadOnlyLocked(false)
	tx.mu.Unlock()
	scope.mu.Unlock()
	if readOnly {
		t.Fatal("retained native writer was mistaken for a read-only catalog admission")
	}
	refused := func() {
		t.Helper()
		if err := validate(); err == nil {
			t.Fatal("retired flag widened an unsupported private declaration owner")
		}
		if !tx.publicCatalogEntered.Load() || rowLease.owner != &prior.writeAdmission ||
			tx.resourceScope().entries["original-prior-row-input"] != originalResource {
			t.Fatal("refused owner changed prior original work or the monotone boundary")
		}
	}
	tx.Mode = TxCursorStability
	refused()
	tx.Mode = TxACID
	tx.decisionStarted = true
	refused()
	tx.decisionStarted = false
	tx.remoteActive = 1
	refused()
	tx.remoteActive = 0
	tx.checkedMutation = &nativeMutationOperation{}
	refused()
	tx.checkedMutation = nil
	// The private participant proof is still narrower than the public phase:
	// a different durable data/recovery database cannot join this new CREATE.
	foreignDB := newDatabase()
	foreignDB.Name = "another_private_input_database"
	foreignShard := &storageShard{t: &table{schema: foreignDB}}
	journal := &sync.Map{}
	journal.Store(foreignShard, &storageShardTransaction{transaction: tx.transactionState, clusterShard: foreignShard})
	tx.shards.Store(journal)
	refused()
	journal.Delete(foreignShard)
	tx.recoveryDecisionDatabases.Store(foreignDB, true)
	refused()
	tx.recoveryDecisionDatabases.Delete(foreignDB)
	if err := validate(); err != nil {
		t.Fatalf("valid original owner did not survive the negative controls: %v", err)
	}
}

func TestSchemaKeyAfterRowsKeepsOriginalDataSavepointAndDecision(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprintf("mode-%d", mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, fmt.Sprintf("schema_key_after_rows_%d", mode), 1)
			assertRows := func(tx *TxContext, want map[int64]string) {
				t.Helper()
				rows := make(map[int64]string)
				var mu sync.Mutex
				target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
					scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "payload"},
					scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
						mu.Lock()
						defer mu.Unlock()
						if _, exists := rows[args[1].Int()]; exists {
							t.Error("duplicate visible row")
						}
						rows[args[1].Int()] = args[2].String()
						return scm.NewNil()
					}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
				if len(rows) != len(want) {
					t.Fatalf("complete rows = %v, want %v", rows, want)
				}
				for id, payload := range want {
					if got, exists := rows[id]; !exists || got != payload {
						t.Fatalf("complete rows = %v, want %v", rows, want)
					}
				}
			}
			assertKey := func(tx *TxContext, present bool) {
				t.Helper()
				found := false
				for _, row := range target.declarationMetadataForTx(tx, nil).nativeConstraints().Slice()[1].Slice() {
					if foreignMetadataValue(row, "Id").String() == "UQ_after_rows" {
						columns := foreignMetadataValue(row, "Cols").Slice()
						if len(columns) != 1 || columns[0].String() != "id" {
							t.Fatal("changed exact unique key columns")
						}
						found = true
					}
				}
				if found != present {
					t.Fatalf("native key visibility = %v, want %v", found, present)
				}
			}
			key := uniqueKey{Id: "UQ_after_rows", Cols: []string{"id"}}
			tx := NewTxContext(mode)
			defer func() {
				if tx.State == TxActive {
					tx.Rollback()
				}
			}()
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("original-private")}}, nil, scm.NewNil(), false, nil, tx)
			assertRows(tx, map[int64]string{1: "row-00000001", 2: "original-private"})
			sp := tx.CreateSavepoint()
			owner := tx.transactionState
			if !tx.createCatalogKey(target, key) {
				t.Fatal("validated unique declaration after original rows was refused")
			}
			if tx.transactionState != owner {
				t.Fatal("schema mutation replaced the original row transaction")
			}
			assertKey(tx, true)
			assertRows(tx, map[int64]string{1: "row-00000001", 2: "original-private"})
			tx.RollbackToSavepoint(sp)
			assertKey(tx, false)
			assertRows(tx, map[int64]string{1: "row-00000001", 2: "original-private"})
			tx.Rollback()
			assertRows(nil, map[int64]string{1: "row-00000001"})
			assertKey(nil, false)
			committing := NewTxContext(mode)
			defer func() {
				if committing.State == TxActive {
					committing.Rollback()
				}
			}()
			target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewString("committed-original")}}, nil, scm.NewNil(), false, nil, committing)
			if !committing.createCatalogKey(target, key) {
				t.Fatal("original commit owner did not accept its validated key")
			}
			if err := committing.Commit(); err != nil {
				t.Fatal(err)
			}
			assertKey(nil, true)
			assertRows(nil, map[int64]string{1: "row-00000001", 3: "committed-original"})
			requirePanic(t, func() {
				target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewString("must-not-replace")}}, nil, scm.NewNil(), false, nil)
			})
			assertRows(nil, map[int64]string{1: "row-00000001", 3: "committed-original"})
		})
	}
}

// The accepted declaration has no persistent disabled/untrusted CHECK state.
// Exercise the actual commit veto, including exact recipe identity and a DROP,
// rather than a second private publicCatalogChanges directory.
func TestSchemaCheckCommitRequiresActualEnabledValidatedRecipe(t *testing.T) {
	db := newDatabase()
	db.Name = "schema_check_commit"
	definition := ownCheckDeclaration("CK_pending", "test", "id > 0", []string{"id"})
	target := &table{schema: db, Name: "items", Checks: []*checkDeclaration{definition}}
	db.tables.Set(target.Name, target)
	tx := &TxContext{transactionState: &transactionState{State: TxActive}}
	for _, state := range []schemaCheckState{
		{definition: definition, enabled: false, trusted: false},
		{definition: definition, enabled: true, trusted: false},
	} {
		tx.setSchemaCheckStates(target, map[*checkDeclaration]schemaCheckState{definition: state})
		requirePanic(t, tx.requireSchemaChecksReady)
	}
	tx.setSchemaCheckStates(target, map[*checkDeclaration]schemaCheckState{
		definition: {definition: definition, enabled: true, trusted: true},
	})
	tx.requireSchemaChecksReady()
	// An escaped caller copy cannot forge acceptance of a disabled recipe.
	copy := tx.schemaCheckStates(target)
	copy[definition] = schemaCheckState{definition: definition}
	tx.requireSchemaChecksReady()
	tx.setSchemaCheckStates(target, copy)
	requirePanic(t, tx.requireSchemaChecksReady)
	// DROP of that exact declaration removes the pending commit obligation.
	target.Checks = nil
	tx.requireSchemaChecksReady()
}

func schemaStatementTestDefinition(target *table, name string, disabled bool) *statementTriggerDefinition {
	definition := newStatementTriggerDefinition(TriggerDescription{Name: name, Timing: AfterStatement,
		Language: "native-owned-source-test", Source: "immutable declaration", StatementEvents: []string{"update"}, Disabled: disabled})
	definition.compiledTableName, definition.compiledIdentity = target.rawVisibleName(), target.RuntimeIdentity
	return definition
}

func TestSchemaStatementCohortRefusalAndSavepointKeepExactDefinitions(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_statement_cohort", 0)
	tx := NewTxContext(TxACID)
	defer func() {
		if tx.State == TxActive {
			tx.Rollback()
		}
	}()
	first := schemaStatementTestDefinition(target, "TR_first", false)
	second := schemaStatementTestDefinition(target, "TR_second", false)
	tx.stageStatementTrigger(target, first, first.header.Name, false, false, false, nil)
	tx.stageStatementTrigger(target, second, second.header.Name, false, false, false, nil)
	sp := tx.CreateSavepoint()
	disabled := schemaStatementTestDefinition(target, first.header.Name, true)
	stale := schemaStatementTestDefinition(target, second.header.Name, true)
	requirePanic(t, func() {
		tx.stageSchemaStatementTriggers(target, []schemaStatementTriggerChange{
			{definition: disabled, name: first.header.Name, replace: true, mustExist: true, expected: first},
			{definition: stale, name: second.header.Name, replace: true, mustExist: true, expected: stale},
		})
	})
	if len(target.Triggers) != 2 || target.Triggers[0].statementDefinition != first || target.Triggers[1].statementDefinition != second ||
		target.Triggers[0].Disabled || target.Triggers[1].Disabled || disabled.memory.references != 0 || stale.memory.references != 0 {
		t.Fatal("refused cohort partially changed a header or retained an unaccepted source")
	}
	if !setStatementTriggersEnabled(target, nil, false, tx) || !target.Triggers[0].Disabled || !target.Triggers[1].Disabled {
		t.Fatal("whole accepted cohort did not disable both actual declarations")
	}
	accepted := target.Triggers[0].statementDefinition
	tx.RollbackToSavepoint(sp)
	if len(target.Triggers) != 2 || target.Triggers[0].statementDefinition != first || target.Triggers[1].statementDefinition != second ||
		target.Triggers[0].Disabled || target.Triggers[1].Disabled || accepted.memory.references != 0 {
		t.Fatal("schema savepoint lost the exact original source graph or retained its discarded successor")
	}
	if tx.publicCatalogChanges() != nil || len(tx.publicForeignAmendments()) != 0 {
		t.Fatal("new schema mutation constructed a parallel public catalog program")
	}
}

func TestSchemaStatementNilAdministrationCommitsAndRefusalRestoresHeaders(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_statement_admin", 0)
	definition := schemaStatementTestDefinition(target, "TR_admin", false)
	var admin *TxContext
	schemaMutation(nil, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
		admin = current
		return current.stageStatementTrigger(target, definition, definition.header.Name, false, false, false, nil)
	})
	if admin.State != TxCommitted || len(target.Triggers) != 1 || target.Triggers[0].statementDefinition != definition {
		t.Fatal("nil administration failed to commit through the original schema owner")
	}
	replacement := schemaStatementTestDefinition(target, definition.header.Name, true)
	var refused *TxContext
	requirePanic(t, func() {
		schemaMutation(nil, []*table{target}, schemaMutationDefinitions, func(current *TxContext) bool {
			refused = current
			current.stageStatementTrigger(target, replacement, replacement.header.Name, true, true, false, definition)
			panic("administrative declaration body failed")
		})
	})
	if refused.State != TxAborted || len(target.Triggers) != 1 || target.Triggers[0].statementDefinition != definition ||
		target.Triggers[0].Disabled || replacement.memory.references != 0 {
		t.Fatal("failed nil administration leaked its replacement or changed the accepted original source")
	}
}

func TestSchemaPendingCheckSavepointRestoresFlagsAndNativeEnforcement(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_check_savepoint", 0)
	language := "schema-check-savepoint-test"
	registerTriggerLanguage(language, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.Eval(scm.Read(t.Name(), "(lambda (old new session tx) true)", false), &scm.Globalenv)
	}), false, true)
	t.Cleanup(func() {
		triggerLanguageCompilers.Lock()
		delete(triggerLanguageCompilers.byName, language)
		triggerLanguageCompilers.Unlock()
	})
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	defer func() {
		if tx.State == TxActive {
			tx.Rollback()
		}
	}()
	tx.stageCatalogCheck(target, ownCheckDeclaration("CK_original", language, "true", []string{"id"}))
	if len(target.Checks) != 1 || len(target.Triggers) != 2 {
		t.Fatal("CHECK addition did not publish its actual recipe and both native timing headers")
	}
	definition := target.Checks[0]
	originalInsert, originalUpdate := target.Triggers[0], target.Triggers[1]
	sp := tx.CreateSavepoint()
	tx.stageConstraintState(target, []string{definition.Id}, false, false, false)
	if state := tx.schemaCheckStates(target)[definition]; state.enabled || state.trusted || len(target.Triggers) != 0 {
		t.Fatal("pending disable left native enforcement active or accepted state trusted")
	}
	requirePanic(t, tx.requireSchemaChecksReady)
	tx.RollbackToSavepoint(sp)
	state := tx.schemaCheckStates(target)[definition]
	if !state.enabled || !state.trusted || len(target.Checks) != 1 || target.Checks[0] != definition || len(target.Triggers) != 2 ||
		target.Triggers[0].checkDefinition != originalInsert.checkDefinition || target.Triggers[1].checkDefinition != originalUpdate.checkDefinition ||
		target.Triggers[0].Func != originalInsert.Func || target.Triggers[1].Func != originalUpdate.Func {
		t.Fatal("savepoint failed to restore the same original CHECK recipe, flags and executable headers")
	}
	tx.requireSchemaChecksReady()
	before := target.showColumnsSnapshot.Load()
	requirePanic(t, func() {
		tx.stageConstraintState(target, []string{definition.Id, "missing_constraint"}, false, false, false)
	})
	if tx.schemaCheckStates(target)[definition] != state || target.showColumnsSnapshot.Load() != before || len(target.Triggers) != 2 {
		t.Fatal("invalid named cohort partially disabled its earlier valid CHECK")
	}
	// A disabled pending declaration can be removed in the same original T;
	// its private state does not impose an obligation on an absent recipe.
	tx.stageConstraintState(target, []string{definition.Id}, false, false, false)
	if !tx.dropCatalogCheck(target, definition.Id) || len(target.Checks) != 0 || len(target.Triggers) != 0 {
		t.Fatal("DROP did not retire the exact disabled pending CHECK")
	}
	tx.requireSchemaChecksReady()
	if tx.publicCatalogChanges() != nil || len(tx.publicForeignAmendments()) != 0 {
		t.Fatal("CHECK mutation created the retired public shadow program")
	}
}
