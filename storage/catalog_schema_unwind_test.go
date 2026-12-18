/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"

func TestCatalogPreparationPanicReleasesSchemaBeforeScopedCleanup(t *testing.T) {
	tx, changes, constructor, target, _ := cancelledCatalogInputFixture(t)
	db := changes.db
	// The finite fixture is cold and therefore does not checkpoint storage.
	// Lose a registered endpoint's descriptive header during validation: the
	// actual validator panics after preparation acquired the schema writer.
	changes.baselines = map[*table]publicForeignBaseline{target: {}}
	target.showColumnsSnapshot.Store(nil)
	tx.catalogCommit = &catalogCommit{database: db}
	publication := tx.catalogCommit
	var failure any
	func() {
		defer func() { failure = recover() }()
		_ = tx.prepareCatalogDecision()
	}()
	if failure == nil {
		t.Fatal("fixture did not reach the actual preparation panic")
	}
	if !db.schemalock.TryLock() {
		t.Fatal("preparation leaked schema writer into original-T resource cleanup")
	}
	db.schemalock.Unlock()
	if tx.catalogCommit != publication || publication.prepared || publication.record != nil ||
		tx.decisionStarted || tx.State != TxActive || db.catalogVersion != 0 || db.tables.Get(constructor.Name) != constructor {
		t.Fatal("unwinding fabricated a decision, publication or constructor retirement")
	}
}

func TestCatalogPublicationPanicReleasesSchemaAndRetainsAcceptedDecision(t *testing.T) {
	tx, changes, _, _, _ := cancelledCatalogInputFixture(t)
	db := changes.db
	record := &catalogDecisionRecord{Version: 1}
	// Failure in the actual publication callback must preserve accepted
	// authority for its existing retry owner, never turn it into rollback.
	tx.State = TxCommitted
	tx.catalogCommit = &catalogCommit{database: db, record: record, prepared: true,
		publicPublication: &publicForeignPublication{endpoints: []*publicForeignEndpoint{nil}}}
	publication := tx.catalogCommit
	var failure any
	func() {
		defer func() { failure = recover() }()
		_ = tx.publishCatalogDecision()
	}()
	if failure == nil {
		t.Fatal("fixture did not reach the actual publication panic")
	}
	if !db.schemalock.TryLock() {
		t.Fatal("publication retained schema writer after unwinding")
	}
	db.schemalock.Unlock()
	if tx.State != TxCommitted || tx.catalogCommit != publication || publication.record != record ||
		!publication.prepared || !tx.decisionPending() || db.catalogVersion != 0 {
		t.Fatal("publication failure changed or abandoned the accepted native decision")
	}
}
