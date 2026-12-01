/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "testing"

func TestSchemaIdentityRequiresTheActualDefinitionLease(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_identity_reader", 0)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	requirePanic(t, func() { schemaIdentity(nil, db.Name) })
	requirePanic(t, func() { schemaIdentity(owner, db.Name) })
	if owner.schemaLease(db) != nil || owner.catalogIdentity.Load() != nil || owner.rowAccessed.Load() {
		t.Fatal("an identity request acquired or fabricated a missing definition owner")
	}
	owner.readSchema(db, schemaReadDefinitions, nil, nil)
	lease, wal, mode := owner.schemaLease(db), owner.walTxID.Load(), owner.Mode
	backend := db.persistence
	observed := &rootedReadBackend{PersistenceEngine: backend}
	db.persistence = observed
	defer func() { db.persistence = backend }()
	got := schemaIdentity(owner, db.Name)
	if !got.IsString() || got.String() == "" || got.String() != db.incarnationID() {
		t.Fatal("definition identity is not the actual durable namespace")
	}
	if observed.schemas.Load() != 0 || observed.columns.Load() != 0 || owner.schemaLease(db) != lease ||
		owner.walTxID.Load() != wal || owner.Mode != mode || owner.catalogIdentity.Load() != nil || owner.rowAccessed.Load() {
		t.Fatal("identity observation changed ownership, read data, or opened a decision")
	}
	owner.Rollback()
	requirePanic(t, func() { schemaIdentity(owner, db.Name) })
}

func TestSchemaIdentityDoesNotAdoptAnUnavailableGeneration(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_identity_unavailable", 0)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	owner.readSchema(db, schemaReadDefinitions, nil, nil)
	identity := db.incarnation.Load()
	db.incarnation.Store(nil)
	defer db.incarnation.Store(identity)
	if !schemaIdentity(owner, db.Name).IsNil() || db.incarnation.Load() != nil {
		t.Fatal("an unavailable authoritative identity was invented by observation")
	}
}

func TestSchemaIdentityDoesNotSurviveDatabaseReplacement(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "schema_identity_replacement", 0)
	name := target.schema.Name
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	owner.readSchema(target.schema, schemaReadDefinitions, nil, nil)
	previous := schemaIdentity(owner, name)
	owner.Rollback()
	DropDatabase(name, false)
	CreateDatabase(name, false)
	replacement := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(replacement)
	replacement.readSchema(GetDatabase(name), schemaReadDefinitions, nil, nil)
	current := schemaIdentity(replacement, name)
	if !previous.IsString() || !current.IsString() || previous.String() == current.String() {
		t.Fatal("DROP and CREATE reused an old database authority identity")
	}
	requirePanic(t, func() { schemaIdentity(owner, name) })
}
