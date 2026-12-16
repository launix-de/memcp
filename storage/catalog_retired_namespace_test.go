/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"testing"
)

// Exercise the complete inert native interpreter using the same accepted
// generation scope as cold recovery, rather than directly bypassing name checks.
func retiredNamespaceFixture(t *testing.T) (*database, *table, *table, *catalogDecisionRecord, uniqueKey) {
	t.Helper()
	db := newDatabase()
	db.Name = "retired_namespace_" + t.Name()
	incarnation := "33333333-3333-4333-8333-333333333333"
	db.incarnation.Store(&incarnation)
	key := uniqueKey{Id: "PRIMARY", ConstraintName: "rebuilt_pk", Cols: []string{"id"}}
	old := &table{schema: db, Name: "original_table", RuntimeIdentity: "11111111-1111-4111-8111-111111111111",
		Columns: []*column{{Name: "id", Typ: "INT"}}, Unique: []uniqueKey{key}}
	fresh := &table{schema: db, Name: "recovery_table", RuntimeIdentity: "22222222-2222-4222-8222-222222222222",
		Columns: []*column{{Name: "id", Typ: "INT"}}}
	record := &catalogDecisionRecord{Format: 26, Database: db.Name, Incarnation: incarnation,
		Transaction: "44444444-4444-4444-8444-444444444444/1", Decision: "55555555-5555-4555-8555-555555555555", Version: 1,
		Tables: []*table{fresh}, TableDrops: []catalogTableDropDeclaration{{Name: old.Name, Identity: old.RuntimeIdentity}}}
	fresh.CreatorTxID, fresh.CreatorIncarnation = record.Transaction, record.Incarnation
	fresh.CatalogDecisionID, fresh.CreatorNamespace = record.Decision, record.Namespace
	fresh.CatalogVersion.Store(record.Version)
	db.tables.Set(old.Name, old)
	db.tables.Set(fresh.Name, fresh)
	return db, old, fresh, record, key
}

func retiredNamespaceRequirePanic(t *testing.T, want string, body func()) {
	t.Helper()
	var failure any
	func() { defer func() { failure = recover() }(); body() }()
	if failure == nil || want != "" && fmt.Sprint(failure) != want {
		t.Fatalf("wanted %q refusal, got %v", want, failure)
	}
}

func TestRetiredNamespaceCompactedKeyCutProjectsAndRecoversReplacement(t *testing.T) {
	db, old, fresh, record, key := retiredNamespaceFixture(t)
	tx := &TxContext{transactionState: &transactionState{}}
	remove := catalogDeclarationAmendment{publicKey: &catalogPublicKeyAmendment{table: old, operation: "drop", declaration: catalogKeyDeclaration{old.Name, old.RuntimeIdentity, key}}}
	cut := catalogDeclarationAmendment{tableDrop: &catalogTableDropAmendment{table: old, declaration: record.TableDrops[0]}}
	rename := &catalogTableRename{Storage: fresh.Name, Identity: fresh.RuntimeIdentity, Before: fresh.Name, After: old.Name}
	add := catalogDeclarationAmendment{publicKey: &catalogPublicKeyAmendment{table: fresh, operation: "add", declaration: catalogKeyDeclaration{fresh.Name, fresh.RuntimeIdentity, key}}}
	history := []catalogDeclarationAmendment{remove, cut, {tableRename: &catalogTableRenameAmendment{table: fresh, declaration: rename}}, add}
	record.NativeDeclarations = tx.publicNativeDeclarations(history)
	if len(record.NativeDeclarations) != 2 || record.NativeDeclarations[0].Operation != "table_rename" || record.NativeDeclarations[1].Operation != "key_add" {
		t.Fatal("original retirement compaction or surviving declaration order changed")
	}
	scope := recoveredForeignEndpointScope(db, record)
	projection := db.projectNativeDeclarations(record.NativeDeclarations, nil, catalogNativeCurrent, scope)
	if len(projection.keys[fresh]) != 1 || !sameUniqueKey(projection.keys[fresh][0], key) || projection.tableNames[fresh] != old.Name {
		t.Fatal("replacement lost its original key or final visible namespace")
	}
	if len(old.Unique) != 1 || len(fresh.Unique) != 0 || fresh.rawVisibleName() != fresh.Name {
		t.Fatal("inert projection mutated a public header before publication")
	}
	db.recoverNativeDeclarations(record.NativeDeclarations, catalogNativeCurrent, scope)
	if len(fresh.Unique) != 1 || !sameUniqueKey(fresh.Unique[0], key) || fresh.rawVisibleName() != old.Name || fresh.RuntimeIdentity == old.RuntimeIdentity {
		t.Fatal("accepted recovery lost the replacement generation, key or visible name")
	}
	if db.tables.Get(old.Name) != old || len(old.Unique) != 1 {
		t.Fatal("native projection stole the old physical retirement owner")
	}
}

func TestRetiredNamespaceScopeCannotBorrowAnotherOwnerOrGeneration(t *testing.T) {
	db, old, fresh, record, key := retiredNamespaceFixture(t)
	if !nativeKeyNameConflict(db, fresh, key, nil, nil, catalogForeignEndpointScope{}) {
		t.Fatal("unretired/legacy source lost its real global constraint collision")
	}
	owner := &transactionState{}
	changes := &publicCatalogChanges{owner: owner, db: db}
	changes.views.Store(&publicCatalogViews{dropped: map[*table]struct{}{old: {}}})
	owner.publicCatalog.Store(changes)
	if nativeKeyNameConflict(db, fresh, key, nil, nil, catalogForeignEndpointScope{owner: owner}) {
		t.Fatal("actual original-T retired predecessor still occupied final declaration namespace")
	}
	if !nativeKeyNameConflict(db, fresh, key, nil, nil, catalogForeignEndpointScope{owner: &transactionState{}}) {
		t.Fatal("unrelated transaction borrowed another owner's retirement")
	}
	copyOfOld := &table{schema: db, Name: old.Name, RuntimeIdentity: old.RuntimeIdentity, Unique: old.Unique}
	changes.views.Store(&publicCatalogViews{dropped: map[*table]struct{}{copyOfOld: {}}})
	if !nativeKeyNameConflict(db, fresh, key, nil, nil, catalogForeignEndpointScope{owner: owner}) {
		t.Fatal("same-spelled copied identity borrowed the actual old table's cut")
	}
	changes.views.Store(&publicCatalogViews{dropped: map[*table]struct{}{}})
	if !nativeKeyNameConflict(db, fresh, key, nil, nil, catalogForeignEndpointScope{owner: owner}) {
		t.Fatal("rewound retirement still exempted the original constraint")
	}
	bad := *record
	bad.TableDrops = []catalogTableDropDeclaration{{Name: old.Name, Identity: fresh.RuntimeIdentity}}
	retiredNamespaceRequirePanic(t, "retired namespace recovery lost its accepted predecessor", func() {
		recoveredForeignEndpointScope(db, &bad)
	})
}

func TestRetiredNamespaceKeepsTargetLocalAndOrderedRetiredProgram(t *testing.T) {
	db, old, _, record, key := retiredNamespaceFixture(t)
	scope := recoveredForeignEndpointScope(db, record)
	if !nativeKeyNameConflict(db, old, key, nil, nil, scope) {
		t.Fatal("retirement erased the target's own unremoved key")
	}
	actions := []catalogNativeDeclaration{
		{Operation: "key_drop", Key: &catalogKeyDeclaration{old.Name, old.RuntimeIdentity, key}},
		{Operation: "key_add", Key: &catalogKeyDeclaration{old.Name, old.RuntimeIdentity, key}},
	}
	projection := db.projectNativeDeclarations(actions, nil, catalogNativeCurrent, scope)
	if len(projection.keys[old]) != 1 || !sameUniqueKey(projection.keys[old][0], key) {
		t.Fatal("already-supported ordered DROP/ADD on the retired endpoint changed")
	}
	old.Checks = []*checkDeclaration{{Id: "local_check", Language: "tsql", Source: "CHECK(id > 0)", Columns: []string{"id"}}}
	if !nativeDeclarationNameConflict(db, "local_check", old, nil, nil, false, scope) {
		t.Fatal("target-local check conflict disappeared at retirement")
	}
}

func TestRetiredNamespaceKeepsSurvivingCaseFoldedAndForeignCollisions(t *testing.T) {
	for _, kind := range []string{"key", "check", "default", "foreign"} {
		t.Run(kind, func(t *testing.T) {
			db, _, fresh, record, key := retiredNamespaceFixture(t)
			scope := recoveredForeignEndpointScope(db, record)
			live := &table{schema: db, Name: "unretired_table", RuntimeIdentity: "66666666-6666-4666-8666-666666666666", Columns: []*column{{Name: "id", Typ: "INT"}}}
			db.tables.Set(live.Name, live)
			foreign := nativeForeignDirectory(nil)
			switch kind {
			case "key":
				live.Unique = []uniqueKey{{Id: "other_id", ConstraintName: "REBUILT_PK", Cols: []string{"id"}}}
			case "check":
				live.Checks = []*checkDeclaration{{Id: "REBUILT_PK", Language: "tsql", Source: "CHECK(id > 0)", Columns: []string{"id"}}}
			case "default":
				live.Columns[0].DefaultName = "REBUILT_PK"
			case "foreign":
				foreign = nativeForeignDirectory([]catalogForeignDeclaration{{Foreign: foreignKey{Id: "REBUILT_PK", Tbl1: live.Name, Tbl2: fresh.Name, Cols1: []string{"id"}, Cols2: []string{"id"}}}})
			}
			if !nativeKeyNameConflict(db, fresh, key, nil, foreign, scope) {
				t.Fatal("surviving declaration name lost case-insensitive namespace enforcement")
			}
		})
	}
}

func TestRetiredNamespaceDoesNotEraseForeignEdgesOrStandaloneIndexOwner(t *testing.T) {
	db, old, fresh, record, key := retiredNamespaceFixture(t)
	scope := recoveredForeignEndpointScope(db, record)
	foreign := nativeForeignDirectory([]catalogForeignDeclaration{{Foreign: foreignKey{Id: key.ConstraintName, Tbl1: old.Name, Tbl2: fresh.Name, Cols1: []string{"id"}, Cols2: []string{"id"}}}})
	if !nativeKeyNameConflict(db, fresh, key, nil, foreign, scope) {
		t.Fatal("table liveness silently retired an explicitly surviving foreign declaration")
	}
	fresh.LogicalIndexes = []logicalIndexDeclaration{{Name: "existing_index", Columns: []string{"id"}}}
	conflicting := uniqueKey{Id: "existing_index", Cols: []string{"id"}}
	retiredNamespaceRequirePanic(t, "key name belongs to a standalone index", func() {
		db.projectNativeDeclarations([]catalogNativeDeclaration{{Operation: "key_add", Key: &catalogKeyDeclaration{fresh.Name, fresh.RuntimeIdentity, conflicting}}}, nil, catalogNativeCurrent, scope)
	})
}

func TestRetiredNamespaceStillRejectsReplacementKeyWithOldGeneration(t *testing.T) {
	db, old, fresh, record, key := retiredNamespaceFixture(t)
	scope := recoveredForeignEndpointScope(db, record)
	retiredNamespaceRequirePanic(t, "unique declaration endpoint generation was replaced", func() {
		db.projectNativeDeclarations([]catalogNativeDeclaration{{Operation: "key_add", Key: &catalogKeyDeclaration{fresh.Name, old.RuntimeIdentity, key}}}, nil, catalogNativeCurrent, scope)
	})
	if len(old.Unique) != 1 || len(fresh.Unique) != 0 {
		t.Fatal("rejected generation modified native declarations")
	}
}
