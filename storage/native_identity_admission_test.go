/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"runtime"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

type nativeIdentityProbeResult struct {
	value   scm.Scmer
	failure any
}

// Release the real fixture writer BEFORE joining a failing implementation.
// Cleanup still joins if an intervening assertion/panic prevents the await.
func nativeIdentityProbe(t *testing.T, action func() scm.Scmer, release func()) (func() nativeIdentityProbeResult, func()) {
	t.Helper()
	done := make(chan nativeIdentityProbeResult, 1)
	go func() {
		result := nativeIdentityProbeResult{}
		defer func() { result.failure = recover(); done <- result }()
		result.value = action()
	}()
	joined, finished := false, false
	finish := func() {
		if finished {
			return
		}
		finished = true
		release()
		if !joined {
			select {
			case <-done:
				joined = true
			case <-time.After(2 * time.Second):
				t.Error("native identity probe did not drain after its real writer released")
			}
		}
	}
	t.Cleanup(finish)
	await := func() nativeIdentityProbeResult {
		t.Helper()
		select {
		case result := <-done:
			joined = true
			return result
		case <-time.After(2 * time.Second):
			finish()
			t.Fatal("native identity waited before refusing an invalid handle")
			return nativeIdentityProbeResult{}
		}
	}
	return await, finish
}

func TestNativeIdentityRefusesForeignPrivateBeforeDefinitionWait(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(map[bool]string{false: "rollback", true: "commit"}[commit], func(t *testing.T) {
			anchor, _ := createDurabilityTestTable(t, "identity-private-admission", 1)
			owner := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(owner)
			foreign := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(foreign)
			private, created := CreateTable(owner, anchor.schema.Name, "private_identity", Safe, false)
			if !created || !owner.hasSchemaWriter(anchor.schema) {
				t.Fatal("actual private constructor did not retain its writer")
			}
			identity := private.NativeIdentity(owner, schemaReadDefinitions, nil)
			if identity.IsNil() {
				t.Fatal("original private owner lost its constructor identity")
			}
			wal := foreign.walTxID.Load()
			await, finish := nativeIdentityProbe(t, func() scm.Scmer { return private.NativeIdentity(foreign, schemaReadDefinitions, nil) }, func() { rollbackStatementAdmissionTransaction(owner) })
			defer finish()
			if result := await(); result.failure != "native relation identity is not visible in the current transaction" {
				t.Fatal("foreign private identity did not refuse before the creating writer finished")
			}
			if foreign.schemaLease(anchor.schema) != nil || foreign.catalogIdentity.Load() != nil || foreign.rowAccessed.Load() || foreign.walTxID.Load() != wal || owner.State != TxActive {
				t.Fatal("early refusal joined a definition/data owner or changed the creating decision")
			}
			if commit {
				if err := owner.Commit(); err != nil {
					t.Fatal(err)
				}
				if got := private.NativeIdentity(foreign, schemaReadDefinitions, nil); !scm.Equal(got, identity) {
					t.Fatal("accepted original commit changed its native identity")
				}
			} else {
				owner.Rollback()
				if anchor.schema.tables.Get(private.Name) == private || private.RuntimeIdentity != identity.String() {
					t.Fatal("rollback retained the private endpoint or rewrote its identity")
				}
			}
		})
	}
}

func TestNativeIdentityStaleHandleRefusesBeforeUnrelatedWriter(t *testing.T) {
	old, _ := createDurabilityTestTable(t, "identity-stale-admission", 1)
	db, name := old.schema, old.Name
	DropTable(nil, db.Name, name, false)
	replacement, created := CreateTable(nil, db.Name, name, Safe, false)
	if !created || replacement == old {
		t.Fatal("actual DROP and replacement did not make distinct generations")
	}
	identity := replacement.NativeIdentity(nil, schemaReadDefinitions, nil)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	owner.writeSchema(db)
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	await, finish := nativeIdentityProbe(t, func() scm.Scmer { return old.NativeIdentity(reader, schemaReadDefinitions, nil) }, func() { rollbackStatementAdmissionTransaction(owner) })
	defer finish()
	if result := await(); result.failure != "native relation identity does not belong to the current definition" {
		t.Fatal("stale native generation did not refuse before a definition wait")
	}
	if reader.schemaLease(db) != nil || db.tables.Get(replacement.Name) != replacement || !scm.Equal(replacement.NativeIdentity(owner, schemaReadDefinitions, nil), identity) {
		t.Fatal("stale refusal acquired a definition or changed the replacement")
	}
}

func TestNativeIdentityReattestsAfterActualDefinitionRead(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "identity-after-read", 1)
	db := target.schema
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	owner.writeSchema(db)
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	await, finish := nativeIdentityProbe(t, func() scm.Scmer { return target.NativeIdentity(reader, schemaReadDefinitions, nil) }, func() { rollbackStatementAdmissionTransaction(owner) })
	defer finish()
	deadline := time.Now().Add(2 * time.Second)
	waiting := false
	for time.Now().Before(deadline) {
		db.definitionMu.mu.Lock()
		waiting = db.definitionMu.changed != nil
		db.definitionMu.mu.Unlock()
		if waiting {
			break
		}
		runtime.Gosched()
	}
	if !waiting {
		rollbackStatementAdmissionTransaction(owner)
		await()
		t.Fatal("valid current identity did not enter the existing definition-read owner")
	}
	// This is the real ready writer and original native DROP/COMMIT, not a
	// test-only retirement bit. The waiting reader must revalidate afterward.
	DropTable(owner, db.Name, target.Name, false)
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	if result := await(); result.failure != "native relation identity does not belong to the current definition" {
		t.Fatal("a pre-admission identity check replaced post-read generation validation")
	}
	if db.tables.Get(target.Name) == target {
		t.Fatal("actual committed DROP retained its old endpoint")
	}
}

func TestNativeIdentityLegacyAbsenceDoesNotMintIncarnations(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "identity-legacy-projection", 1)
	original := target.RuntimeIdentity
	target.RuntimeIdentity = "" // getter projection contract; genuine V2 codec controls remain separate.
	defer func() { target.RuntimeIdentity = original }()
	dbIdentity := target.schema.incarnationID()
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	wal := tx.walTxID.Load()
	if !target.NativeIdentity(nil, schemaReadDefinitions, nil).IsNil() || !target.NativeIdentity(tx, schemaReadDefinitions, nil).IsNil() || target.RuntimeIdentity != "" || target.schema.incarnationID() != dbIdentity || tx.walTxID.Load() != wal || tx.rowAccessed.Load() {
		t.Fatal("an identity getter minted an incarnation or entered native rows")
	}
}

func TestNativeIdentityCanonicalCacheKeepsItsActualReadOwner(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "identity-cache-admission", 1)
	db := public.schema
	cache, made := CreateTable(nil, db.Name, ".identity-actual-cache", Cache, true)
	if !made || db.sharedRuntimeCache(scm.NewString(cache.Name), nil) != cache {
		t.Fatal("actual native cache constructor did not provide its independent owner")
	}
	identity := cache.NativeIdentity(nil, schemaReadDefinitions, nil)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	public.AlterColumn(owner, "payload", "comment", scm.NewString("held unrelated declaration"))
	reader := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(reader)
	beforeID, beforeEpoch := reader.ID, reader.SnapshotEpoch
	await, finish := nativeIdentityProbe(t, func() scm.Scmer {
		reader.beginQuery(nil, 1, "actual native cache identity")
		defer reader.endQuery(1)
		return cache.NativeIdentity(reader, schemaReadDefinitions, nil)
	}, func() { rollbackStatementAdmissionTransaction(owner) })
	defer finish()
	result := await()
	if result.failure != nil || !scm.Equal(result.value, identity) || reader.ID != beforeID || reader.SnapshotEpoch != beforeEpoch || reader.schemaLease(db) != nil || reader.rowAccessed.Load() || owner.State != TxActive {
		t.Fatal("canonical cache identity joined unrelated user definition ownership")
	}
}

func TestTriggerBorrowDelegatesPrivateVisibilityToNativeIdentity(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "identity-trigger-borrow", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	private, created := CreateTable(owner, anchor.schema.Name, "private_trigger_identity", Safe, false)
	if !created {
		t.Fatal("actual private endpoint was not created")
	}
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	await, finish := nativeIdentityProbe(t, func() scm.Scmer { return private.retainTriggerDeclarations(foreign) }, func() { rollbackStatementAdmissionTransaction(owner) })
	defer finish()
	if result := await(); result.failure != "native relation identity is not visible in the current transaction" {
		t.Fatal("trigger borrower waited before the common identity visibility refusal")
	}
	private.mu.Lock()
	readers := private.triggerDeclarationReaders
	private.mu.Unlock()
	if readers != 0 || foreign.schemaLease(anchor.schema) != nil {
		t.Fatal("foreign private borrower leaked setup or schema admission")
	}
	rows := private.retainTriggerDeclarations(owner)
	if !rows.IsSlice() || len(rows.Slice()) != 0 {
		t.Fatal("actual creating transaction lost its complete empty declaration snapshot")
	}
	owner.Rollback()
	private.mu.Lock()
	readers = private.triggerDeclarationReaders
	private.mu.Unlock()
	if readers != 0 || anchor.schema.tables.Get(private.Name) == private {
		t.Fatal("actual original rollback left a private declaration or reader")
	}
}

func TestNativeIdentityScopedVisibilityDoesNotAllocateForeignWAL(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "identity-scoped-admission", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	scope := newRelationScope(relationScopeOwnerFor(owner.Session), nil, relationCallerData, true)
	t.Cleanup(scope.close)
	columns := scm.NewSlice([]scm.Scmer{scm.NewSlice([]scm.Scmer{
		scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil),
	})})
	options := scm.NewSlice([]scm.Scmer{
		scm.NewString("engine"), scm.NewString("memory"), scm.NewString("ephemeral"), scm.NewBool(true),
		scm.NewString("scope"), scm.NewAny(scope), scm.NewString("scope_key"), scm.NewString("identity_slot"),
	})
	if !nativeCreateTable(scm.NewString(anchor.schema.Name), scm.NewString(".identity-scoped"), columns, options, scm.NewBool(false), txContextScmer(owner)).Bool() {
		t.Fatal("actual scoped constructor failed")
	}
	target := scope.schemaTable("identity_slot", owner)
	if target == nil || owner.walTxID.Load() == nil || target.CreatorTxID != *owner.walTxID.Load() {
		t.Fatal("scoped constructor did not publish its existing original WAL identity")
	}
	identity := target.NativeIdentity(owner, schemaReadDefinitions, nil)
	foreign := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(foreign)
	if foreign.walTxID.Load() != nil || target.visibleIn(foreign, anchor.schema.catalogView().version) || foreign.walTxID.Load() != nil {
		t.Fatal("foreign scoped visibility minted or borrowed a transaction identity")
	}
	var failure any
	func() {
		defer func() { failure = recover() }()
		target.NativeIdentity(foreign, schemaReadDefinitions, nil)
	}()
	if failure != "native relation identity is not visible in the current transaction" || foreign.walTxID.Load() != nil || foreign.schemaLease(anchor.schema) != nil {
		t.Fatal("foreign scoped getter allocated WAL or joined the definition owner")
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	if !scm.Equal(target.NativeIdentity(foreign, schemaReadDefinitions, nil), identity) || foreign.walTxID.Load() != nil {
		t.Fatal("actual committed scoped decision lost its identity or minted a reader WAL")
	}
}

func TestPendingIdentityOwnershipReadsOnlyPublishedWAL(t *testing.T) {
	owner, _, _, pending, _ := privateCatalogParticipantFixture(t)
	wal := owner.walTxID.Load()
	if wal == nil || !owner.ownsPendingTable(pending) {
		t.Fatal("historical original catalog owner did not match its published WAL")
	}
	owner.walTxID.Store(nil)
	if owner.ownsPendingTable(pending) || owner.walTxID.Load() != nil {
		t.Fatal("ownership comparison allocated a missing WAL identity")
	}
	owner.walTxID.Store(wal)
	if !owner.ownsPendingTable(pending) {
		t.Fatal("published historical owner no longer matched")
	}
	original := pending.CreatorNamespace
	pending.CreatorNamespace = "other-namespace"
	if owner.ownsPendingTable(pending) || owner.walTxID.Load() != wal {
		t.Fatal("same WAL granted a different original namespace or changed its identity")
	}
	pending.CreatorNamespace = original
}
