/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"github.com/launix-de/memcp/scm"
	"testing"
)

func TestReplicaCatalogKnownInputUsesActualHeldHomeAndPreservesSource(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-known-native-input", 1)
	db := target.schema
	manager := replicaRecoveryFixture()
	manager.schemaShards(db, manager.id, true)
	source := db.catalog.live[catalogTables]
	resource := source.replicationResource()
	home := source.home()
	home.persistenceLifecycle.RLock()
	defer home.persistenceLifecycle.RUnlock()
	publication := manager.resourceCell(mosiResource{Database: home.Name})
	publication.importPublication.Lock()
	defer publication.importPublication.Unlock()
	beforeVersion, beforeHome := source.catalogVersion, source.catalogHome
	// The protocol fallback local variable is the actual already-held home;
	// transfer.home may be absent. No default/System choice comes from the fact.
	transfer := &replicaImport{header: mosiPacket{Resource: resource, Content: source.uuid.String()}, engine: home.persistence}
	if err := manager.captureKnownCatalogImportInput(transfer, home); err != nil {
		t.Fatal(err)
	}
	if transfer.catalogInput == nil || transfer.home != home || transfer.catalogInput.version != beforeVersion {
		t.Fatal("actual retained current source was not captured at the held completion cut")
	}
	if err := manager.finishImport(manager.id, transfer); err != nil {
		t.Fatal(err)
	}
	current := manager.lookupCell(resource).current.Load()
	if current == nil || current.catalogVersion != beforeVersion || current.catalogHome != home || source.catalogVersion != beforeVersion || source.catalogHome != beforeHome {
		t.Fatal("private decoder changed the published source or lost its exact format/home")
	}
	if !columnLifecycleRowsEqual(ordinaryNativeResultRows(target, nil, []string{"id", "payload"}), [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}}) {
		t.Fatal("typed duplicate import changed complete permanent rows")
	}
}

func TestReplicaCatalogInputRejectsActualGenerationRelationOwnerAndHomeMismatch(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-native-context-mismatch", 0)
	db := target.schema
	rows := db.catalogRowsLocked(nil)
	first := buildDiskShard(db, catalogTables, rows[catalogTables], true)
	second := buildDiskShard(db, catalogTables, rows[catalogTables], true)
	home := first.home()
	home.persistenceLifecycle.RLock()
	defer home.persistenceLifecycle.RUnlock()
	header := mosiPacket{Resource: db.catalog.live[catalogTables].replicationResource(), Content: first.uuid.String()}
	if _, err := captureReplicaCatalogInput(header, home.persistence, home, first); err != nil {
		t.Fatal(err)
	}
	differentContent := header
	differentContent.Content = second.uuid.String()
	differentRelation := header
	differentRelation.Resource.Table = catalogResourcePrefix + catalogRelations[catalogColumns].name
	differentOwner := header
	differentOwner.Resource.Database = "another-actual-context"
	for name, testHeader := range map[string]mosiPacket{"generation": differentContent, "relation": differentRelation, "owner": differentOwner} {
		if _, err := captureReplicaCatalogInput(testHeader, home.persistence, home, first); err == nil {
			t.Fatalf("%s mismatch reused the old source fact", name)
		}
	}
	// An actual tenant engine is distinct from this generation's actual home.
	if _, err := captureReplicaCatalogInput(header, db.persistence, home, first); err == nil {
		t.Fatal("foreign physical engine was admitted")
	}
	if _, err := captureReplicaCatalogInput(header, db.persistence, db, first); err == nil {
		t.Fatal("foreign home was admitted")
	}
	input, err := captureReplicaCatalogInput(header, home.persistence, home, first)
	if err != nil {
		t.Fatal(err)
	}
	stale := &replicaImport{header: differentContent, engine: home.persistence, home: home, catalogInput: input}
	manager := replicaRecoveryFixture()
	manager.schemaShards(db, manager.id, true)
	if err := manager.finishImport(manager.id, stale); err == nil {
		t.Fatal("second-generation decoder consumed a first-generation context")
	}
	if _, err := captureReplicaCatalogInput(differentContent, home.persistence, home, second); err != nil {
		t.Fatal("fresh second-generation capture failed:", err)
	}
}

func TestReplicaCatalogUnknownImportedSuccessorStaysUnknownAtKnownInputBoundary(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "catalog-unknown-context-retained", 0)
	db := target.schema
	manager := replicaRecoveryFixture()
	manager.schemaShards(db, manager.id, true)
	resource := db.catalog.live[catalogColumns].replicationResource()
	rows := db.catalogRowsLocked(nil)
	incoming := buildDiskShard(db, catalogColumns, rows[catalogColumns], true)
	home := incoming.home()
	home.persistenceLifecycle.RLock()
	defer home.persistenceLifecycle.RUnlock()
	publication := manager.resourceCell(mosiResource{Database: home.Name})
	publication.importPublication.Lock()
	defer publication.importPublication.Unlock()
	original := &replicaImport{header: mosiPacket{Resource: resource, Content: incoming.uuid.String()}, engine: home.persistence, home: home}
	if err := manager.finishImport(manager.id, original); err != nil {
		t.Fatal(err)
	}
	unknown := manager.lookupCell(resource).current.Load()
	if unknown == nil || unknown.catalogVersion != 0 {
		t.Fatal("actual unreceipted columns import no longer creates the original unknown0 discriminator")
	}
	retry := &replicaImport{header: original.header, engine: home.persistence, home: home}
	if err := manager.captureKnownCatalogImportInput(retry, home); err != nil {
		t.Fatal(err)
	}
	if retry.catalogInput != nil || unknown.catalogVersion != 0 {
		t.Fatal("unknown generation was relabelled from builder/root version")
	}
	// Do not decode/recover that unknown content under an invented format.
}
