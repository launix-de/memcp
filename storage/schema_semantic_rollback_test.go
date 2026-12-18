/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"github.com/launix-de/memcp/scm"
	"testing"
)

func stageSemanticRollbackForeign(t *testing.T, owner *TxContext, child, parent *table, name string) {
	t.Helper()
	fk := foreignKey{Id: name, Tbl1: child.Name, Cols1: []string{"id"}, Tbl2: parent.Name, Cols2: []string{"id"}, Updatemode: RESTRICT, Deletemode: RESTRICT}
	if !owner.stageCatalogForeign(child, parent, fk, nil, true, foreignUniqueReference) {
		t.Fatal("actual pending foreign producer failed")
	}
}

func assertSemanticRollbackRows(t *testing.T, parent, child, survivor, pending *table) {
	t.Helper()
	retirementAssertRows(t, parent, nil, map[int64]string{1: "row-00000001"})
	retirementAssertRows(t, child, nil, map[int64]string{1: "child"})
	retirementAssertRows(t, survivor, nil, map[int64]string{1: "survivor"})
	retirementAssertRows(t, pending, nil, map[int64]string{})
}

// The actual existing denied-DROP test remains unchanged. This independently
// distinguishes the real original-owner amendment from no-op refusal rollback.
func TestSchemaSemanticRollbackRestoresActualForeignPredecessor(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_predecessor")
	before, names := parent.showColumnsSnapshot.Load(), parent.columnNamesSnapshot.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_pending")
	working := parent.Declarations(owner)
	if working == before.metadata.declarations || len(parent.Foreign) != 3 || parent.showColumnsSnapshot.Load().metadata.declarations != working {
		t.Fatal("actual owner did not select its changed foreign declaration")
	}
	owner.Rollback()
	after := parent.showColumnsSnapshot.Load()
	if after.metadata.declarations != before.metadata.declarations || after.metadata.constraints != before.metadata.constraints || parent.columnNamesSnapshot.Load() != names || len(parent.Foreign) != 2 {
		t.Fatal("original rollback lost the exact captured semantic predecessor")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackKeepsActualCurrentStatistics(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_statistics")
	before := parent.showColumnsSnapshot.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_stats_pending")
	parent.collectStatistics()
	maintained := parent.showColumnsSnapshot.Load()
	token := parent.plannerStatsToken.Load()
	if maintained == before || maintained.metadata.statistics == nil {
		t.Fatal("actual statistics owner did not publish its wrapper")
	}
	owner.Rollback()
	after := parent.showColumnsSnapshot.Load()
	if after == before || after.metadata.statistics != maintained.metadata.statistics || after.rowEstimate != maintained.rowEstimate || parent.plannerStatsToken.Load() < token || after.metadata.declarations != before.metadata.declarations {
		t.Fatal("semantic rollback rewound actual statistics or replaced its semantic preimage")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackKeepsAcceptedIndependentLifecycleProgram(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_native_program")
	before := parent.showColumnsSnapshot.Load()
	originalCount := len(parent.Triggers)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_program_pending")
	// Use the EXISTING independently published AfterDropColumn producer family.
	// IsSystem alone does not grant this lifetime (ordinary AfterInsert is not it).
	header := lifecycleUndoHeader(".semantic-independent", 37)
	parent.AddTrigger(header)
	var accepted TriggerDescription
	for _, current := range parent.Triggers {
		if current.Name == header.Name {
			accepted = current
		}
	}
	if accepted.undoSlot == nil {
		t.Fatal("actual accepted native publication has no retained slot")
	}
	owner.Rollback()
	if parent.showColumnsSnapshot.Load().metadata.declarations != before.metadata.declarations || len(parent.Triggers) != originalCount+1 {
		t.Fatal("native-only program publication changed semantic identity or trigger membership")
	}
	found := false
	for _, current := range parent.Triggers {
		if current.Name == header.Name {
			found = current.IsSystem && current.Timing == AfterDropColumn && current.Func == accepted.Func && current.undoSlot == accepted.undoSlot
		}
	}
	if !found || scm.Apply(accepted.Func).Int() != 37 {
		t.Fatal("rollback lost actual independent native program/slot")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackComposesIndependentRuntimeColumn(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_runtime_column")
	before := parent.showColumnsSnapshot.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_column_pending")
	name := ".cache:semantic-survivor"
	if !parent.CreateColumn(nil, name, "INT", nil, []scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)}) {
		t.Fatal("actual runtime column publisher failed")
	}
	var runtime *column
	for _, c := range parent.columnDeclarations() {
		if c.Name == name {
			runtime = c
		}
	}
	if runtime == nil || !runtime.RuntimeOnly {
		t.Fatal("actual runtime column profile was not published")
	}
	owner.Rollback()
	after := parent.showColumnsSnapshot.Load()
	if after.metadata.declarations == before.metadata.declarations || after.metadata.constraints != before.metadata.constraints || len(parent.Foreign) != 2 || len(parent.columnDeclarations()) != 3 {
		t.Fatal("rollback reused a stale semantic packet instead of composing the runtime field")
	}
	if c := parent.columnDeclarations()[2]; c != runtime {
		t.Fatal("runtime field lost its actual column owner")
	}
	names := parent.columnNamesSnapshot.Load()
	if after.metadata.columnNames != names || names.exact[name].ordinal != 2 || len(showColumnProperty(after.metadata.declarations, "columns").Slice()) != 3 {
		t.Fatal("composed declaration/name directory mismatch")
	}
	rows := ordinaryNativeResultRows(parent, nil, []string{"id", "payload", name})
	if len(rows) != 1 || len(rows[0]) != 3 || !rows[0][0].IsInt() || rows[0][0].Int() != 1 || !rows[0][1].IsString() || rows[0][1].String() != "row-00000001" || !rows[0][2].IsNil() {
		t.Fatal("composed runtime field changed complete typed row")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

// A preexisting TEMP descriptor can be mutated in place: identical pointers
// do not prove that its semantic SHOW fields still equal the captured packet.
func TestSchemaSemanticRollbackKeepsPreexistingMutableRuntimeDescription(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_mutable_runtime")
	name := ".cache:semantic-existing"
	if !parent.CreateColumn(nil, name, "INT", nil, []scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true)}) {
		t.Fatal("actual preexisting runtime publisher failed")
	}
	before := parent.showColumnsSnapshot.Load()
	runtime := parent.columnDeclarations()[2]
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_mutable_pending")
	parent.AlterColumn(owner, name, "comment", scm.NewString("retained runtime description"))
	if runtime.Comment != "retained runtime description" {
		t.Fatal("actual native alteration did not update the runtime descriptor")
	}
	owner.Rollback()
	after := parent.showColumnsSnapshot.Load()
	if after.metadata.declarations == before.metadata.declarations || parent.columnDeclarations()[2] != runtime || after.metadata.constraints != before.metadata.constraints {
		t.Fatal("mutable runtime descriptor reused its stale original description")
	}
	rows := showColumnProperty(after.metadata.declarations, "columns").Slice()
	if len(rows) != 3 || showColumnProperty(rows[2], "Comment").String() != "retained runtime description" {
		t.Fatal("composed runtime semantic description is stale")
	}
	values := ordinaryNativeResultRows(parent, nil, []string{"id", "payload", name})
	if len(values) != 1 || len(values[0]) != 3 || !values[0][0].IsInt() || values[0][0].Int() != 1 || !values[0][1].IsString() || values[0][1].String() != "row-00000001" || !values[0][2].IsNil() {
		t.Fatal("mutable runtime description changed the complete row")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackSelectsActualSavepointAndRefusedAmendment(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_savepoint")
	baseline := parent.showColumnsSnapshot.Load().metadata.declarations
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_first")
	first := parent.showColumnsSnapshot.Load().metadata.declarations
	sp := owner.CreateSavepoint()
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_second")
	if parent.showColumnsSnapshot.Load().metadata.declarations == first || len(parent.Foreign) != 4 {
		t.Fatal("second actual amendment did not publish")
	}
	owner.RollbackToSavepoint(sp)
	if parent.showColumnsSnapshot.Load().metadata.declarations != first || len(parent.Foreign) != 3 {
		t.Fatal("savepoint did not select the actual first semantic publication")
	}
	failure := schemaSourceCaught(func() { stageSemanticRollbackForeign(t, owner, pending, parent, "fk_child") })
	if failure != "declaration name already exists: fk_child" || owner.State != TxActive || parent.showColumnsSnapshot.Load().metadata.declarations != first {
		t.Fatal("failed real admission replaced the prior semantic publication")
	}
	owner.Rollback()
	if parent.showColumnsSnapshot.Load().metadata.declarations != baseline || len(parent.Foreign) != 2 {
		t.Fatal("full rewind lost the baseline after multiple amendments")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackDoesNotRewindAcceptedForeignCommit(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "semantic_foreign_commit")
	before := parent.showColumnsSnapshot.Load().metadata.declarations
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "semantic_accepted")
	accepted := parent.showColumnsSnapshot.Load().metadata.declarations
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	if accepted == before || parent.showColumnsSnapshot.Load().metadata.declarations == before || len(parent.Foreign) != 3 {
		t.Fatal("successful decision selected the aborted predecessor")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaSemanticRollbackRejectsForeignJournalAndEqualColumnClone(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "semantic_foreign_journal", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	before := target.showColumnsSnapshot.Load()
	if got := schemaSourceCaught(func() { owner.publishRestoredSchemaMetadata(target, 0) }); got != "schema metadata restoration lost its original journal entry" {
		t.Fatal("unowned snapshot was accepted as an original preimage")
	}
	clone := *target.Columns[0]
	columns := append([]*column(nil), target.Columns...)
	columns[0] = &clone
	if restoredColumnSourcesMatch(columns, before.metadata.columnNames) || !restoredColumnSourcesMatch(target.Columns, before.metadata.columnNames) {
		t.Fatal("equal values granted column publication provenance")
	}
	if target.showColumnsSnapshot.Load() != before {
		t.Fatal("rejected restoration changed the public packet")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}
