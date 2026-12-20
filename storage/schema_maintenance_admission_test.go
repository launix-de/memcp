/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

// A regressed preflight may wait for the real owner. Release and JOIN that
// owner on failure, rather than leave an intentionally blocked native worker.
func localSchemaRefusal(t *testing.T, owner *TxContext, body func(), want string) {
	t.Helper()
	done := make(chan any, 1)
	go func() { done <- schemaSourceCaught(body) }()
	select {
	case failure := <-done:
		if failure == nil || !strings.Contains(fmt.Sprint(failure), want) {
			t.Fatalf("native refusal: %v, want %s", failure, want)
		}
	case <-time.After(5 * time.Second):
		rollbackStatementAdmissionTransaction(owner)
		<-done // actual owner retirement unblocks its own publication/definition
		t.Fatal("native refusal waited for the pending original owner")
	}
}

func TestLocalSchemaPendingCreateAndSavepointKeepDropAdmission(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-drop-create", false)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	zero := owner.CreateSavepoint()
	created, _ := CreateTable(owner, db.Name, "pending_new_table", Memory, false)
	retained := owner.schemaMutationMOSI(db)
	if created == nil || retained == nil || retained.local == nil || retained.local.db != db ||
		retained.adapter != nil || db.localCatalogPins.Load() == 0 {
		t.Fatal("actual absent-table CREATE did not retain its selected-local original resource")
	}
	localSchemaRefusal(t, owner, func() { DropDatabase(db.Name, false) }, "pending declarations")
	if databases.Get(db.Name) != db || db.tables.Get(target.Name) != target {
		t.Fatal("refused removal disturbed the actual namespace/table generation")
	}
	owner.RollbackToSavepoint(zero)
	if owner.schemaMutationMOSI(db) != retained || retained.closed.Load() || retained.local.db != db || db.localCatalogPins.Load() == 0 {
		t.Fatal("savepoint zero retired the still-live original declaration reservation")
	}
	localSchemaRefusal(t, owner, func() { DropDatabase(db.Name, false) }, "pending declarations")
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
	owner.Rollback()
	if !retained.closed.Load() || retained.local.db != nil || db.localCatalogPins.Load() != 0 {
		t.Fatal("terminal original rollback retained the selected-local observation")
	}
	if !DropDatabase(db.Name, false) || databases.Get(db.Name) != nil {
		t.Fatal("finished original resource did not permit real database removal")
	}
}

func TestLocalSchemaMaintenanceRejectsAbsentCreateAndUnwindsBatch(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-maintenance-create", false)
	db := target.schema
	operation := db.admitSelectedLocalSchema(true)
	defer operation.Close()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	failure := schemaSourceCaught(func() { CreateTable(owner, db.Name, "not_yet_created", Memory, false) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "conflicts with active maintenance") {
		t.Fatalf("maintenance did not reject a constructor without an existing target: %v", failure)
	}
	if db.tables.Get("not_yet_created") != nil || owner.schemaMutationMOSI(db) != nil ||
		owner.readySchemaLease(db) != nil || db.localCatalogPins.Load() != 0 || db.localCatalogMaintenance.Load() != 1 {
		t.Fatal("refused constructor published a partial table, resource or authority")
	}
	operation.Close()
	owner.Rollback()
	created, _ := CreateTable(nil, db.Name, "not_yet_created", Memory, false)
	if created == nil || db.tables.Get(created.Name) != created {
		t.Fatal("releasing maintenance did not permit the same actual constructor")
	}
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	input, err := target.writeAdmission.admit(context.Background(), foreign.transactionState, tableCatalogDeclarationAdmission, false, target)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	batch := db.admitSelectedLocalSchema(true)
	failure = schemaSourceCaught(func() { db.admitNativeMaintenance(batch) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "native declaration conflict") ||
		batch.db != nil || db.localCatalogMaintenance.Load() != 0 {
		t.Fatalf("failed table batch retained or bypassed its one reservation: %v", failure)
	}
	input.Close()
	release := db.admitNativeMaintenance(db.admitSelectedLocalSchema(true))
	if db.localCatalogMaintenance.Load() != 1 {
		t.Fatal("successful batch manufactured a second namespace reservation")
	}
	release()
	if db.localCatalogMaintenance.Load() != 0 {
		t.Fatal("successful batch retained its reservation")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestLocalSchemaPinWaitsForActualFailedInputRetry(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-input-retry", false)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer func() {
		rollbackStatementAdmissionTransaction(owner)
		owner.finishResourceDecision()
	}()
	owner.retainSchemaMutationMOSI(db)
	retained := owner.schemaMutationMOSI(db)
	input := &scopedForeignFailingInput{}
	owner.getOrComputeResource("local-schema-real-failing-input", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(input) }))
	failure := schemaSourceCaught(owner.Rollback)
	if failure == nil || input.closed || input.attempts != 1 || retained.closed.Load() ||
		retained.local.db != db || db.localCatalogPins.Load() != 1 {
		t.Fatal("failed input cleanup released the original namespace lifetime early")
	}
	if failure := schemaSourceCaught(func() { db.admitSelectedLocalSchema(true) }); failure == nil ||
		!strings.Contains(fmt.Sprint(failure), "pending declarations") {
		t.Fatal("maintenance passed a native resource retained for actual input-close retry")
	}
	owner.finishResourceDecision()
	if !input.closed || input.attempts != 2 || !retained.closed.Load() || retained.local.db != nil || db.localCatalogPins.Load() != 0 {
		t.Fatal("same terminal resource retry failed to retire input before native/local lifetime")
	}
	retained.Close()
	if db.localCatalogPins.Load() != 0 {
		t.Fatal("idempotent late resource Close decremented twice")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestLocalSchemaRoleExcludedModeUsesActualEffectiveAbsence(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "system_local_schema_role", false)
	manager := replicaRecoveryFixture()
	previous := replication.Swap(manager)
	defer replication.Store(previous)
	previousStarting := replicationStarting.Swap(true)
	defer replicationStarting.Store(previousStarting)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	if validReplicaDatabase(target.schema.Name) || effectiveSchemaReplication(target.schema) != nil {
		t.Fatal("fixture did not exercise a registered role-excluded native database")
	}
	owner.retainSchemaMutationMOSI(target.schema)
	retained := owner.schemaMutationMOSI(target.schema)
	if retained == nil || retained.local == nil || retained.adapter != nil || retained.cell != nil {
		t.Fatal("effective selected absence was rejected by an unrelated global replication role")
	}
	if failure := schemaSourceCaught(func() { target.schema.admitLocalCatalog(false) }); failure == nil ||
		!strings.Contains(fmt.Sprint(failure), "requires distributed table admission") {
		t.Fatal("native observation weakened the independent standalone-FK locality rule")
	}
	mode := retained.local
	if failure := schemaSourceCaught(func() { owner.admitStandaloneMutation(target.schema) }); failure == nil ||
		!strings.Contains(fmt.Sprint(failure), "requires distributed table admission") ||
		retained.local != mode || retained.standalone != nil || mode.db != target.schema || target.schema.localCatalogPins.Load() != 1 {
		t.Fatal("reverse adoption bypassed strict standalone locality using native selected absence")
	}
	owner.Rollback()
	if target.schema.localCatalogPins.Load() != 0 || target.schema.localCatalogMaintenance.Load() != 0 {
		t.Fatal("role-excluded native lifetime was not retired")
	}
}

func TestLocalSchemaPositiveNativeOwnerDoesNotPrepinIncomingInstallation(t *testing.T) {
	target, manager := schemaMOSIFixture(t, "local-schema-positive-import", true)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	owner.retainSchemaMutationMOSI(db)
	retained := owner.schemaMutationMOSI(db)
	if retained == nil || retained.adapter != manager || retained.local != nil || retained.cell == nil || !retained.cell.ownstate.Writing() {
		t.Fatal("positive original replaced real M with a selected-local observation")
	}
	if early := db.admitSelectedLocalSchema(true); early != nil || db.localCatalogPins.Load() != 0 || db.localCatalogMaintenance.Load() != 0 {
		t.Fatal("positive native removal manufactured pre-M local maintenance")
	}
	// This is the actual incoming schema-installation admission owner. Its
	// existing native M holder must not refuse its own required maintenance.
	release, err := schemaImportMaintenance(db)
	if err != nil || release == nil {
		t.Fatalf("positive native handover was blocked by a new producer pin: %v", err)
	}
	if db.localCatalogMaintenance.Load() != 1 || db.localCatalogPins.Load() != 0 || !retained.cell.ownstate.Writing() {
		t.Fatal("incoming installation changed the original native lifetime")
	}
	release()
	owner.Rollback()
	if db.localCatalogMaintenance.Load() != 0 || retained.cell.ownstate.Writing() {
		t.Fatal("native installation/original cleanup retained authority")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestLocalSchemaObservationRefusesReplacementSystemAndStartingRole(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-profile-refusal", false)
	db := target.schema
	clone := newDatabase()
	clone.Name = db.Name
	for _, selected := range []*database{clone, systemSchema()} {
		if failure := schemaSourceCaught(func() { selected.admitSelectedLocalSchema(false) }); failure == nil ||
			!strings.Contains(fmt.Sprint(failure), "owner was replaced") {
			t.Fatal("unregistered or equal-name owner acquired a namespace observation")
		}
	}
	previous := replicationStarting.Swap(true)
	failure := schemaSourceCaught(func() { db.admitSelectedLocalSchema(false) })
	replicationStarting.Store(previous)
	if failure == nil || db.localCatalogPins.Load() != 0 || db.localCatalogMaintenance.Load() != 0 {
		t.Fatal("starting valid-name role published a false selected-absence pin")
	}
	// The same partial-pair closer used by constructor unwind retires a pin
	// even before any native access was obtained, and remains idempotent.
	partial := &schemaMutationMOSILease{local: db.admitSelectedLocalSchema(false)}
	partial.Close()
	partial.Close()
	if db.localCatalogPins.Load() != 0 {
		t.Fatal("partial native resource pair leaked or double-released its pin")
	}
}

func TestTriggerConstructorRefusesExactPendingOwnerBeforeIdentity(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-trigger-conflict", false)
	language := metadataViewStatementLanguage(t)
	createStatementTrigger(target, "reserved_recipe", AfterStatement, language, "11", []string{"update"}, false, false, nil)
	first := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(first)
	second := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(second)
	createStatementTrigger(target, "reserved_recipe", AfterStatement, language, "14", []string{"update"}, true, true, first)
	localSchemaRefusal(t, first, func() {
		createStatementTrigger(target, "reserved_recipe", AfterStatement, language, "15", []string{"update"}, true, true, second)
	}, "native declaration conflict")
	metadataViewStatementSource(t, target, first, "14")
	metadataViewStatementSource(t, target, nil, "11")
	createStatementTrigger(target, "reserved_recipe", AfterStatement, language, "16", []string{"update"}, true, true, first)
	metadataViewStatementSource(t, target, first, "16")
	second.Rollback()
	first.Rollback()
	metadataViewStatementSource(t, target, nil, "11")
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestTriggerPreflightUsesExactExistingEndpointOwners(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-trigger-endpoint", false)
	other, _ := CreateTable(nil, target.schema.Name, "unrelated", Memory, false)
	first := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(first)
	second := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(second)
	finish := first.beginTriggerDeclarationPublication([]*table{target})
	defer finish()
	if failure := schemaSourceCaught(func() { target.refusePendingTriggerDeclaration(second) }); failure == nil ||
		!strings.Contains(fmt.Sprint(failure), "native declaration conflict") {
		t.Fatal("pre-definition trigger reservation was invisible to the exact endpoint preflight")
	}
	target.refusePendingTriggerDeclaration(first)
	other.refusePendingTriggerDeclaration(second)
	finish()
	first.Rollback()
	input, err := target.writeAdmission.admit(context.Background(), second.transactionState, tableCatalogDeclarationAdmission, false, target)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	target.refusePendingTriggerDeclaration(second)
	third := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(third)
	if failure := schemaSourceCaught(func() { target.refusePendingTriggerDeclaration(third) }); failure == nil ||
		!strings.Contains(fmt.Sprint(failure), "native declaration conflict") {
		t.Fatal("general exact endpoint declaration was invisible to trigger preflight")
	}
	stale := &table{Name: target.Name, schema: target.schema, RuntimeIdentity: target.RuntimeIdentity}
	if failure := schemaSourceCaught(func() { stale.refusePendingTriggerDeclaration(second) }); failure == nil {
		t.Fatal("equal-name stale endpoint passed existing identity precheck")
	}
	input.Close()
	second.Rollback()
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestLocalSchemaAndStandaloneReuseWholeOwnerInBothOrders(t *testing.T) {
	for _, standaloneFirst := range []bool{true, false} {
		name := "schema-first"
		if standaloneFirst {
			name = "standalone-first"
		}
		t.Run(name, func(t *testing.T) {
			target, _ := schemaMOSIFixture(t, "local-schema-reuse-"+name, false)
			db := target.schema
			pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
			owner := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(owner)
			var admission *standaloneMutationAdmission
			var mode *databaseLocalDeclarationLease
			if standaloneFirst {
				admission = owner.admitStandaloneMutation(db)
				mode = admission.mode
				owner.retainSchemaMutationMOSI(db)
			} else {
				owner.retainSchemaMutationMOSI(db)
				mode = owner.schemaMutationMOSI(db).local
				admission = owner.admitStandaloneMutation(db)
			}
			retained := owner.schemaMutationMOSI(db)
			if retained.standalone != admission || retained.local != nil || admission.retainer != retained ||
				admission.mode != mode || mode.db != db || owner.admitStandaloneMutation(db) != admission ||
				db.localCatalogPins.Load() != pins+1 || db.metadataMemoryBytes.Load() != memory+uint64(admission.bytes) {
				t.Fatal("original mode/schema handoff duplicated or replaced its actual charged standalone owner")
			}
			schemaSourcePayload(target, owner, nativeMutationUpdate, "changed")
			point := owner.CreateSavepoint()
			if !owner.appendInitializedColumns(target, initializedOwnerDefinitions("filled")) {
				t.Fatal("real initialized producer failed after mode/schema handoff")
			}
			assertDeclarationEventRows(t, target, owner, []string{"id", "payload", "filled"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("changed"), scm.NewInt(7)}})
			if db.localCatalogPins.Load() != pins+1 || owner.admitStandaloneMutation(db) != admission || admission.mode != mode {
				t.Fatal("initialized declaration/savepoint introduced a second original mode owner")
			}
			owner.RollbackToSavepoint(point)
			if _, present := target.ResolveColumnName("filled", false); present {
				t.Fatal("savepoint kept initialized declaration")
			}
			retirementAssertRows(t, target, owner, map[int64]string{1: "changed"})
			owner.Rollback()
			if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory ||
				!retained.closed.Load() || !admission.closed || mode.db != nil {
				t.Fatal("same terminal original did not retire complete mode/schema/source charge")
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestLocalSchemaRetainsStandaloneChargeThroughFailedInputRetry(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-standalone-retry", false)
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	owner := statementAdmissionTransaction(false)
	defer func() {
		rollbackStatementAdmissionTransaction(owner)
		owner.finishResourceDecision()
	}()
	admission := owner.admitStandaloneMutation(db)
	mode := admission.mode
	owner.retainSchemaMutationMOSI(db)
	retained := owner.schemaMutationMOSI(db)
	input := &scopedForeignFailingInput{}
	owner.getOrComputeResource("local-schema-standalone-failing-input", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(input) }))
	failure := schemaSourceCaught(owner.Rollback)
	if failure == nil || !admission.closeAsked || admission.closed || admission.retainer != retained ||
		retained.closed.Load() || input.closed || db.localCatalogPins.Load() != pins+1 || mode.db != db ||
		db.metadataMemoryBytes.Load() != memory+uint64(admission.bytes) {
		t.Fatal("ordinary first-pass Close freed the retained original pin or its charged admission before input retry")
	}
	owner.resources.mu.Lock()
	_, ordinaryStillPresent := owner.resources.entries["native-standalone-mutation/"+db.Name]
	_, lateStillPresent := owner.resources.entries[schemaMutationMOSIKey(db)]
	owner.resources.mu.Unlock()
	if ordinaryStillPresent || !lateStillPresent || retained.standalone != admission {
		t.Fatal("deferred actual owner did not remain reachable through its SAME late native resource")
	}
	owner.finishResourceDecision()
	if !input.closed || input.attempts != 2 || !admission.closed || admission.retainer != nil ||
		!retained.closed.Load() || mode.db != nil || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("native retry failed to release whole charged admission after its actual input")
	}
	retained.Close()
	admission.Close()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("repeated mixed-owner Close decremented a mode or memory charge twice")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestLocalSchemaUnpublishedPromotionRestoresStandaloneOwner(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-promotion-unwind", false)
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	admission := owner.admitStandaloneMutation(db)
	mode := admission.mode
	// Exercise the exact partial factory prefix and its existing deferred
	// closer before native access/value publication, with the REAL original
	// admission. No M/publication/data capability is fabricated by this link.
	partial := &schemaMutationMOSILease{transaction: owner.transactionState}
	owner.schemas.mu.Lock()
	partial.retainStandaloneMutation(db, admission)
	owner.schemas.mu.Unlock()
	partial.Close()
	if admission.retainer != nil || admission.closed || admission.mode != mode || mode.db != db ||
		owner.admitStandaloneMutation(db) != admission || db.localCatalogPins.Load() != pins+1 ||
		db.metadataMemoryBytes.Load() != memory+uint64(admission.bytes) {
		t.Fatal("unpublished schema factory cleanup retired or replaced its preceding standalone owner")
	}
	owner.retainSchemaMutationMOSI(db)
	if owner.schemaMutationMOSI(db).standalone != admission || admission.retainer != owner.schemaMutationMOSI(db) {
		t.Fatal("restored original owner could not join the real native resource constructor")
	}
	owner.Rollback()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("unpublished promotion retry leaked its original pin/charge")
	}
}

func TestLocalSchemaWaitsForPendingStandaloneOutsideSchemaMutex(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-pending-standalone", false)
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	owner := statementAdmissionTransaction(false)
	baseContext, cancel := context.WithCancel(context.Background())
	ctx := &statementAdmissionContext{Context: baseContext, waiting: make(chan struct{})}
	owner.invocationContext = ctx
	standaloneDone, schemaDone := make(chan any, 1), make(chan any, 1)
	standaloneStarted, schemaStarted, standaloneJoined, schemaJoined := false, false, false, false
	locked := false
	defer func() {
		cancel()
		if locked {
			databases.namespaceMu.Unlock()
		}
		if standaloneStarted && !standaloneJoined {
			awaitDeclarationResult(t, standaloneDone)
		}
		if schemaStarted && !schemaJoined {
			awaitDeclarationResult(t, schemaDone)
		}
		owner.invocationContext = nil
		rollbackStatementAdmissionTransaction(owner)
	}()
	databases.namespaceMu.Lock()
	locked = true
	standaloneStarted = true
	go func() { standaloneDone <- schemaSourceCaught(func() { owner.admitStandaloneMutation(db) }) }()
	if !awaitDeclarationSetup(func() bool {
		owner.resources.mu.Lock()
		entry := owner.resources.entries["native-standalone-mutation/"+db.Name]
		owner.resources.mu.Unlock()
		if entry == nil {
			return false
		}
		select {
		case <-entry.done:
			return false
		default:
			return true
		}
	}) {
		t.Fatal("fixture did not enter the actual original standalone constructor")
	}
	schemaStarted = true
	go func() { schemaDone <- schemaSourceCaught(func() { owner.retainSchemaMutationMOSI(db) }) }()
	select {
	case <-ctx.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("schema owner did not resolve its actual pending sibling")
	}
	if !owner.schemas.mu.TryLock() {
		t.Fatal("pending sibling wait retained schemas.mu needed by that SAME factory")
	}
	owner.schemas.mu.Unlock()
	databases.namespaceMu.Unlock()
	locked = false
	first := awaitDeclarationResult(t, standaloneDone)
	standaloneJoined = true
	second := awaitDeclarationResult(t, schemaDone)
	schemaJoined = true
	if first != nil || second != nil {
		t.Fatalf("resolvable original sibling was arbitrarily refused: standalone=%v schema=%v", first, second)
	}
	admission := owner.admitStandaloneMutation(db)
	retained := owner.schemaMutationMOSI(db)
	if retained.standalone != admission || admission.retainer != retained || db.localCatalogPins.Load() != pins+1 {
		t.Fatal("resolved sibling factories published distinct original mode owners")
	}
	owner.invocationContext = nil
	owner.Rollback()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("resolved pending original factories failed final mode/charge cleanup")
	}
}

func TestLocalSchemaCannotAdoptAnotherOriginalStandaloneOwner(t *testing.T) {
	target, _ := schemaMOSIFixture(t, "local-schema-foreign-mode-owner", false)
	db := target.schema
	pins, memory := db.localCatalogPins.Load(), db.metadataMemoryBytes.Load()
	first := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(first)
	second := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(second)
	first.retainSchemaMutationMOSI(db)
	retained := first.schemaMutationMOSI(db)
	originalMode := retained.local
	foreign := second.admitStandaloneMutation(db)
	foreignMode := foreign.mode
	failure := schemaSourceCaught(func() { retained.adoptStandaloneMutation(foreign) })
	if failure == nil || retained.local != originalMode || retained.standalone != nil ||
		foreign.mode != foreignMode || foreign.retainer != nil || originalMode.db != db || foreignMode.db != db ||
		db.localCatalogPins.Load() != pins+2 {
		t.Fatal("failed foreign-owner handoff changed or combined two real independent originals")
	}
	second.Rollback()
	if db.localCatalogPins.Load() != pins+1 || originalMode.db != db {
		t.Fatal("foreign original retirement released another original's schema observation")
	}
	first.Rollback()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != memory {
		t.Fatal("refused foreign adoption leaked a pin or whole-owner charge")
	}
}

// Separate admission from execution so that DROP deterministically falls
// before the first physical read, independent of the fanout worker count.
func TestSchemaDropDrainsAdmittedInputAndRejectsLateReaders(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema-drop-input-drain", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	read, input, release := target.readDataContext(nil, scanAccess{})
	done := make(chan any, 1)
	defer func() {
		release.release()
		select {
		case failure := <-done:
			if failure != nil {
				t.Errorf("DROP failed: %v", failure)
			}
		case <-time.After(5 * time.Second):
			t.Error("DROP did not finish after releasing its last reader")
		}
	}()
	go func() {
		done <- schemaSourceCaught(func() {
			DropTable(owner, target.schema.Name, target.Name, false)
			if err := owner.Commit(); err != nil {
				panic(err)
			}
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !target.retired.Load() {
		if time.Now().After(deadline) {
			t.Fatal("DROP never published retirement")
		}
		time.Sleep(time.Millisecond)
	}
	if failure := schemaSourceCaught(func() {
		_, _, late := target.readDataContext(nil, scanAccess{})
		late.release()
	}); failure == nil {
		t.Fatal("retained handle admitted a new reader after DROP")
	}
	result := target.scanWithBatchInput(read, nil, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, scanAccess{},
		nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"payload"},
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[1] }),
		scm.NewNil(), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return args[1] }), false, 0, nil, input)
	if !scm.Equal(result, scm.NewString("row-00000001")) {
		t.Fatalf("admitted reader returned %v", result)
	}
}
