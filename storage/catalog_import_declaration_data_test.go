/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"github.com/launix-de/memcp/scm"
	"strings"
	"testing"
)

func importDeclarationFailure(body func()) (failure any) {
	defer func() { failure = recover() }()
	body()
	return nil
}

// Four declaration families are produced through their existing native owners.
func importDeclarationFixture(t *testing.T, name string) (parent, child *table, language string) {
	t.Helper()
	parent, _ = nativeCatalogDurabilityFixture(t, name, 1)
	if !createTableKey(parent, uniqueKey{Id: "parent_primary", Cols: []string{"id"}}, nil) {
		t.Fatal("actual parent key was not created")
	}
	parent.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(-1), scm.NewString("negative-parent")}}, nil, scm.NewNil(), false, nil)
	var created bool
	child, created = CreateTable(nil, parent.schema.Name, "child", Safe, false)
	if !created {
		t.Fatal("actual child table was not created")
	}
	child.CreateColumn(nil, "id", "INT", nil, nil)
	child.CreateColumn(nil, "payload", "TEXT", nil, nil)
	child.CreateColumn(nil, "flag", "INT", nil, []scm.Scmer{scm.NewString("default"), scm.NewInt(7)})
	language = "import-declaration-" + name
	registerTriggerLanguage(language, scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		return scm.Eval(scm.Read(t.Name(), a[0].String(), false), &scm.Globalenv)
	}), false, true)
	t.Cleanup(func() {
		triggerLanguageCompilers.Lock()
		delete(triggerLanguageCompilers.byName, language)
		triggerLanguageCompilers.Unlock()
	})
	owner := NewTxContext(TxACID)
	owner.Session = scm.NewSession()
	scm.Apply(owner.Session, scm.NewString("username"), scm.NewString("root"))
	defer rollbackStatementAdmissionTransaction(owner)
	fk := foreignKey{Id: "FK_import", Tbl1: child.Name, Cols1: []string{"id"}, Tbl2: parent.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	if !owner.stageCatalogForeign(child, parent, fk, nil, true, foreignUniqueReference) {
		t.Fatal("actual FK constructor failed")
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	owner = NewTxContext(TxACID)
	owner.Session = scm.NewSession()
	defer rollbackStatementAdmissionTransaction(owner)
	if !owner.stageCatalogCheck(child, ownCheckDeclaration("CK_import", language,
		`(lambda (OLD NEW session tx) (>= (NEW "id") 0))`, []string{"id"})) {
		t.Fatal("actual CHECK constructor failed")
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	importDeclarationTrigger(t, child, language, `(lambda (OLD NEW session tx) NEW)`)
	importDeclarationInsert(child, 1, "child")
	parent.schema.save(nil, nil)
	if parent.schema.incarnationID() == "" || parent.schema.catalog.revision.Load() == nil || parent.schema.legacyCatalog.Load() == nil {
		t.Fatal("fixture did not publish its canonical native cut")
	}
	return
}

// The actual outer native producer supplies statement undo and the bound
// invocation required by CHECK callbacks; a raw Insert is not that contract.
func importDeclarationInsert(target *table, id int64, payload string) {
	owner := NewTxContext(TxACID)
	owner.Session = scm.NewSession()
	defer rollbackStatementAdmissionTransaction(owner)
	value := callerStatementInsert(target, owner, id, payload)
	if !value.IsInt() || value.Int() != 1 {
		panic("actual native insert did not return one row")
	}
	if err := owner.Commit(); err != nil {
		panic(err)
	}
}

// Use the registered persistent native constructor, not the low-level runtime
// AddTrigger slot publisher (which does not propose a catalog declaration).
func importDeclarationTrigger(t *testing.T, child *table, language, source string) {
	t.Helper()
	body := scm.Eval(scm.Read(t.Name(), source, false), &scm.Globalenv)
	result := scm.Apply(scm.Globalenv.Vars["createtrigger"], NewTableScmer(child),
		scm.NewString("TR_import"), scm.NewString("after_update"), scm.NewString(source),
		scm.NewString(language), body, scm.NewBool(true), scm.NewNil())
	if !result.IsBool() || !result.Bool() {
		t.Fatal("actual persistent native trigger constructor failed")
	}
}

// Load an actual earlier accepted root before its producer advances. No header,
// generation, declaration token, incarnation or authority is fabricated.
func importDeclarationReceiver(t *testing.T, source *database, document []byte) (*database, func()) {
	t.Helper()
	receiver := newDatabase()
	installed := false
	var original *database
	var topology [catalogRelationCount]*storageShard
	t.Cleanup(func() {
		if installed {
			databases.Set(source.Name, original)
			publishCatalogShards(source.Name, nil)
			publishCatalogShards(source.Name, &topology)
			if databases.Get(source.Name) != original || nativeCatalogTestPartitions(source.Name) != topology {
				t.Error("receiver did not restore exact source topology")
			}
		}
		receiver.closeTransactionLog()
	})
	receiver.Name, receiver.persistence, receiver.srState = source.Name, clusterSchemaView{source.persistence, document}, COLD
	receiver.loadOnce.Do(func() { receiver.initializeSchemaSnapshot(document, true, catalogNamespacePrivate) })
	receiver.persistence = source.persistence
	return receiver, func() {
		if installed || databases.Get(source.Name) != source {
			t.Fatal("actual import receiver overlay was reused or source replaced")
		}
		original, topology = source, nativeCatalogTestPartitions(source.Name)
		databases.Set(source.Name, receiver)
		publishCatalogShards(source.Name, nil)
		publishCatalogShards(source.Name, &receiver.catalog.live)
		installed = true
	}
}

func assertImportDeclarationFlags(t *testing.T, child *table, want map[int64]int64) {
	t.Helper()
	seen := make(map[int64]bool)
	for _, shard := range child.ActiveShards() {
		func() {
			release := shard.GetRead(nil, false)
			defer release.Release()
			input := child.bindColumnInput(nil)
			idName, idExists := child.ResolveColumnName("id", false)
			flagName, flagExists := child.ResolveColumnName("flag", false)
			if !idExists || !flagExists {
				t.Fatal("actual native reader columns are missing")
			}
			ids := shard.ColumnReaderTx(nil, idName, false, ReadAuto, input).GetValue
			flags := shard.ColumnReaderTx(nil, flagName, false, ReadAuto, input).GetValue
			shard.mu.RLock()
			defer shard.mu.RUnlock()
			for i := uint32(0); i < shard.main_count+uint32(len(shard.deltaRows())); i++ {
				if shard.deletions.Get(uint(i)) {
					continue
				}
				id, flag := ids(i), flags(i)
				if !id.IsInt() || !flag.IsInt() {
					t.Fatal("imported physical reader changed native INT tags")
				}
				expected, exists := want[id.Int()]
				if !exists || seen[id.Int()] || flag.Int() != expected {
					t.Fatalf("complete imported flag row differs: id=%v flag=%v", id, flag)
				}
				seen[id.Int()] = true
			}
		}()
	}
	if len(seen) != len(want) {
		t.Fatal("imported physical readers lost complete rows")
	}
}

func assertImportDeclarationRows(t *testing.T, parent, child *table) {
	t.Helper()
	retirementAssertRows(t, parent, nil, map[int64]string{-1: "negative-parent", 1: "row-00000001"})
	retirementAssertRows(t, child, nil, map[int64]string{1: "child"})
	assertImportDeclarationFlags(t, child, map[int64]int64{1: 7})
	if len(child.Foreign) != 1 || child.Foreign[0].Id != "FK_import" || len(child.Checks) != 1 || child.Checks[0].Id != "CK_import" {
		t.Fatal("complete imported FK/CHECK set changed")
	}
	found := false
	for _, header := range child.Triggers {
		if header.Name == "TR_import" && header.Language != "" && header.Source != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("actual imported user trigger source disappeared")
	}
	failure := importDeclarationFailure(func() {
		importDeclarationInsert(child, -1, "bad-check")
	})
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "check constraint CK_import failed") {
		t.Fatalf("imported CHECK predicate was not enforced: %v", failure)
	}
	failure = importDeclarationFailure(func() {
		importDeclarationInsert(child, 99, "bad-parent")
	})
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "foreign key constraint FK_import failed") {
		t.Fatalf("imported FK parent was not enforced: %v", failure)
	}
	retirementAssertRows(t, child, nil, map[int64]string{1: "child"})
	assertImportDeclarationFlags(t, child, map[int64]int64{1: 7})
}

func appendImportDefaultRow(t *testing.T, parent, child *table, expected int64) {
	t.Helper()
	importDeclarationInsert(parent, 2, "second-parent")
	importDeclarationInsert(child, 2, "second-child")
	retirementAssertRows(t, parent, nil, map[int64]string{-1: "negative-parent", 1: "row-00000001", 2: "second-parent"})
	retirementAssertRows(t, child, nil, map[int64]string{1: "child", 2: "second-child"})
	assertImportDeclarationFlags(t, child, map[int64]int64{1: 7, 2: expected})
}

func TestCatalogSameCutImportRetainsOnlyDeclarationData(t *testing.T) {
	parent, child, _ := importDeclarationFixture(t, "catalog-import-same-cut-data")
	db := parent.schema
	before := child.catalogVisibleMetadata()
	intent := newNativeDeclarationIntent(db, child, before)
	cut, revision, incarnation := db.legacyCatalog.Load(), *db.catalog.revision.Load(), db.incarnationID()
	oldData := before.metadata.declarations
	oldPhysical := child.ActiveShards()[0]
	manager := replicaRecoveryFixture()
	if err := manager.installSchema(manager.id, db.Name, db.persistence, db.persistence.ReadSchema(), false); err != nil {
		t.Fatal(err)
	}
	after := child.catalogVisibleMetadata()
	if db.tables.Get(child.Name) != child || child.schema != db || *db.catalog.revision.Load() != revision || db.incarnationID() != incarnation || db.legacyCatalog.Load() == cut {
		t.Fatal("same-cut import lost its logical/runtime owner or did not publish its namespace")
	}
	if after == nil || after == before || after.metadata == before.metadata || after.metadata.declarations != oldData {
		t.Fatal("same-cut import reused physical wrappers or replaced its pure declaration DATA")
	}
	if child.ActiveShards()[0].t != child || oldPhysical.t != child {
		t.Fatal("physical readers lost their actual table owner")
	}
	if failure := importDeclarationFailure(func() { intent.requireCurrent(nil, child) }); failure != nil {
		t.Fatalf("unchanged accepted DATA invalidated its original intent: %v", failure)
	}
	assertImportDeclarationRows(t, parent, child)
	appendImportDefaultRow(t, parent, child, 7)
}

func TestCatalogChangedCutImportReplacesDataAndKeepsStrictIntent(t *testing.T) {
	for _, family := range []string{"default", "check", "foreign", "trigger"} {
		t.Run(family, func(t *testing.T) {
			parent, child, language := importDeclarationFixture(t, "catalog-import-changed-"+family)
			source := parent.schema
			receiver, install := importDeclarationReceiver(t, source, source.persistence.ReadSchema())
			oldRevision := *receiver.catalog.revision.Load()
			expectedDefault := int64(7)
			switch family {
			case "default":
				child.AlterColumn(nil, "flag", "default", scm.NewInt(9))
				expectedDefault = 9
			case "check":
				schemaAutocommit(func(owner *TxContext) {
					if !owner.dropCatalogCheck(child, "CK_import") {
						t.Fatal("actual CHECK retirement failed")
					}
				})
				owner := NewTxContext(TxACID)
				owner.Session = scm.NewSession()
				scm.Apply(owner.Session, scm.NewString("username"), scm.NewString("root"))
				defer rollbackStatementAdmissionTransaction(owner)
				if !owner.stageCatalogCheck(child, ownCheckDeclaration("CK_import", language, `(lambda (OLD NEW session tx) (>= (NEW "id") 1))`, []string{"id"})) {
					t.Fatal("actual replacement CHECK failed")
				}
				if err := owner.Commit(); err != nil {
					t.Fatal(err)
				}
			case "foreign":
				schemaAutocommit(func(owner *TxContext) {
					if !owner.dropCatalogForeign(child, "FK_import") {
						t.Fatal("actual FK retirement failed")
					}
				})
				schemaAutocommit(func(owner *TxContext) {
					fk := foreignKey{Id: "FK_import", Tbl1: child.Name, Cols1: []string{"id"}, Tbl2: parent.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: CASCADE}
					if !owner.stageCatalogForeign(child, parent, fk, nil, true, foreignUniqueReference) {
						t.Fatal("actual replacement FK failed")
					}
				})
			case "trigger":
				if !child.schema.dropTrigger(nil, "TR_import") {
					t.Fatal("actual trigger retirement failed")
				}
				importDeclarationTrigger(t, child, language, `(lambda (OLD NEW session tx) (begin NEW))`)
			}
			source.save(nil, nil)
			incoming := source.persistence.ReadSchema()
			if *source.catalog.revision.Load() == oldRevision {
				t.Fatal("actual source did not advance its canonical declaration cut")
			}
			install()
			oldChild, oldParent := receiver.tables.Get(child.Name), receiver.tables.Get(parent.Name)
			before := oldChild.catalogVisibleMetadata()
			intent := newNativeDeclarationIntent(receiver, oldChild, before)
			manager := replicaRecoveryFixture()
			if err := manager.installSchema(manager.id, receiver.Name, receiver.persistence, incoming, false); err != nil {
				t.Fatal(err)
			}
			after := oldChild.catalogVisibleMetadata()
			if receiver.tables.Get(child.Name) != oldChild || after == nil || after.metadata.declarations == before.metadata.declarations || *receiver.catalog.revision.Load() == oldRevision {
				t.Fatal("changed native cut reused dependency DATA or lost runtime identity")
			}
			if failure := importDeclarationFailure(func() { intent.requireCurrent(nil, oldChild) }); failure != "table DROP dependency declaration changed during admission" {
				t.Fatalf("changed cut weakened exact intent refusal: %v", failure)
			}
			switch family {
			case "check":
				if len(oldChild.Checks) != 1 || oldChild.Checks[0].Source != `(lambda (OLD NEW session tx) (>= (NEW "id") 1))` {
					t.Fatal("changed-cut import retained the old CHECK source")
				}
			case "foreign":
				if len(oldChild.Foreign) != 1 || oldChild.Foreign[0].Deletemode != CASCADE || oldChild.Foreign[0].Updatemode != RESTRICT {
					t.Fatal("changed-cut import retained the old FK mode")
				}
			case "trigger":
				found := false
				for _, header := range oldChild.Triggers {
					if header.Name == "TR_import" && header.Source == `(lambda (OLD NEW session tx) (begin NEW))` {
						found = true
					}
				}
				if !found {
					t.Fatal("changed-cut import retained the old trigger source")
				}
			}
			assertImportDeclarationRows(t, oldParent, oldChild)
			appendImportDefaultRow(t, oldParent, oldChild, expectedDefault)
		})
	}
}

func TestCatalogSameCutImportCannotAdoptPendingOriginalData(t *testing.T) {
	parent, child, _ := importDeclarationFixture(t, "catalog-import-pending-data")
	db := parent.schema
	document := db.persistence.ReadSchema()
	accepted := child.catalogVisibleMetadata().metadata.declarations
	owner := NewTxContext(TxACID)
	defer rollbackStatementAdmissionTransaction(owner)
	child.AlterColumn(owner, "payload", "comment", scm.NewString("private comment"))
	working := child.showColumnsSnapshot.Load().metadata.declarations
	if working == accepted {
		t.Fatal("actual original did not publish its distinct working declaration")
	}
	manager := replicaRecoveryFixture()
	if err := manager.installSchema(manager.id, db.Name, db.persistence, document, false); err == nil || !strings.Contains(err.Error(), "schema installation conflicts with native catalog publication") {
		t.Fatalf("same-cut import admitted a pending original's working DATA: %v", err)
	}
	if child.showColumnsSnapshot.Load().metadata.declarations != working || owner.State != TxActive {
		t.Fatal("refused import altered the actual original working lineage")
	}
	owner.Rollback()
	if child.catalogVisibleMetadata().metadata.declarations != accepted {
		t.Fatal("original rollback did not retain its exact accepted predecessor DATA")
	}
	assertImportDeclarationRows(t, parent, child)
}
