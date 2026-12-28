/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func metadataViewStatementLanguage(t *testing.T) string {
	t.Helper()
	language := "accepted-metadata-" + t.Name()
	registerTriggerLanguage(language, scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		return scm.Eval(scm.Read(t.Name(), "(lambda (old new session tx) "+a[0].String()+")", false), &scm.Globalenv)
	}), false, false, true)
	t.Cleanup(func() {
		triggerLanguageCompilers.Lock()
		delete(triggerLanguageCompilers.byName, language)
		triggerLanguageCompilers.Unlock()
	})
	return language
}

func metadataViewStatementSource(t *testing.T, target *table, tx *TxContext, want string) {
	t.Helper()
	rows := target.statementTriggerDeclarations(tx).Slice()
	if want == "" {
		if len(rows) != 0 {
			t.Fatalf("unexpected public statement rows: %v", rows)
		}
		return
	}
	if len(rows) != 1 || scm.Apply(rows[0], scm.NewString("source")).String() != want {
		t.Fatalf("statement metadata source: %v, want %s", rows, want)
	}
}

func metadataViewProgramValue(t *testing.T, target *table, tx *TxContext, want int64) {
	t.Helper()
	programs := target.statementTriggerProgramsFor(nativeMutationUpdate, tx, false)
	if len(programs) != 1 {
		t.Fatalf("actual statement programs: %d", len(programs))
	}
	if got := scm.Apply(programs[0].program, scm.NewNil(), scm.NewNil(), tx.Session, txContextScmer(tx)).Int(); got != want {
		t.Fatalf("actual native program: %d want %d", got, want)
	}
}

// Initial-empty is an actual accepted image, not absence/fall-through. Runtime
// and the durable writer still consume the working declaration while SHOW hides it.
func TestSchemaMetadataPendingEmptyStatementKeepsWorkingRuntimeAndSerialization(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "metadata_statement_empty", 1)
	language := metadataViewStatementLanguage(t)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "11", []string{"update"}, false, false, owner)
	definition := target.Triggers[0].statementDefinition
	metadataViewStatementSource(t, target, owner, "11")
	metadataViewStatementSource(t, target, nil, "")
	metadataViewProgramValue(t, target, owner, 11)
	persisted := target.persistedDeclaration()
	if len(persisted.Triggers) != 1 || persisted.Triggers[0].Source != "11" {
		t.Fatal("public metadata selection changed current durable writer")
	}
	owner.Rollback()
	metadataViewStatementSource(t, target, nil, "")
	if definition.memory.references != 0 || definition.memory.owner != nil || target.schemaDescription.Load() != nil {
		t.Fatal("aborted empty accepted image retained source/publication")
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaMetadataStatementFirstPreimageAcrossSavepointsAndNativeLifecycle(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "metadata_statement_rewind", 1)
			language := metadataViewStatementLanguage(t)
			createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "11", []string{"update"}, false, false, nil)
			original := target.Triggers[0].statementDefinition
			baseline := target.schema.metadataMemoryBytes.Load()
			beforeTableMetadata := target.metadataMemory()
			owner := NewTxContext(mode)
			owner.Session = scm.NewSession()
			scm.Apply(owner.Session, scm.NewString("username"), scm.NewString("root"))
			defer owner.Rollback()
			zero := owner.CreateSavepoint()
			createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "12", []string{"update"}, true, true, owner)
			replacement := target.Triggers[0].statementDefinition
			metadataViewStatementSource(t, target, nil, "11")
			metadataViewStatementSource(t, target, owner, "12")
			metadataViewProgramValue(t, target, owner, 12)
			if headers := target.persistedDeclaration().Triggers; len(headers) != 1 || headers[0].Source != "12" {
				t.Fatal("pending public view replaced current serializer")
			}
			middle := owner.CreateSavepoint()
			target.AddTrigger(lifecycleUndoHeader(".metadata-independent", 37))
			var slot *schemaTriggerSlot
			for _, header := range target.Triggers {
				if header.Name == ".metadata-independent" {
					slot = header.undoSlot
				}
			}
			dropStatementTrigger(target.schema, "metadata_recipe", false, owner)
			metadataViewStatementSource(t, target, nil, "11")
			metadataViewStatementSource(t, target, owner, "")
			owner.RollbackToSavepoint(middle)
			metadataViewStatementSource(t, target, nil, "11")
			metadataViewStatementSource(t, target, owner, "12")
			owner.RollbackToSavepoint(zero)
			metadataViewStatementSource(t, target, nil, "11")
			metadataViewStatementSource(t, target, owner, "11")
			owner.Rollback()
			if replacement.memory.references != 0 || original.memory.references != 1 || target.schemaDescription.Load() != nil {
				t.Fatal("savepoint/native image source ownership did not retire exactly")
			}
			found := false
			for _, header := range target.Triggers {
				if header.undoSlot == slot {
					found = scm.Apply(header.Func).Int() == 37
				}
			}
			if !found {
				t.Fatal("accepted lifecycle slot/body lost during original rewind")
			}
			if target.schema.metadataMemoryBytes.Load() != baseline {
				t.Fatal("source/journal memory did not return to native baseline")
			}
			if target.metadataMemory() <= beforeTableMetadata {
				t.Fatal("surviving generic lifecycle header/slot was not charged by its table owner")
			}
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
		})
	}
}

// Actual key and FK mutation share the SAME selected cut across native SHOW,
// full metadata and complete declarations; the actual writer remains working.
func TestSchemaMetadataForeignAndKeyAcceptedViewUsesCompleteSnapshot(t *testing.T) {
	parent, child, survivor, pending := nativeDeclarationIntentFixture(t, "metadata_full_constraints")
	before := pending.Constraints()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	stageSemanticRollbackForeign(t, owner, pending, parent, "FK_metadata_pending")
	if !owner.createCatalogKey(pending, uniqueKey{Id: "UX_metadata_payload", Cols: []string{"payload"}}) {
		t.Fatal("actual pending unique failed")
	}
	public := pending.Constraints()
	own := pending.descriptiveMetadataForTx(owner).metadata.constraints
	if !scm.Equal(public, before) || len(scm.Apply(own, scm.NewString("ForeignKeys")).Slice()) != 1 {
		t.Fatal("working/public full constraint cuts mixed")
	}
	meta := showBuildMeta(pending.schema, pending)
	if len(scm.Apply(meta, scm.NewString("ForeignKeys")).Slice()) != 0 {
		t.Fatal("full SHOW leaked pending FK")
	}
	if len(scm.Apply(meta, scm.NewString("Unique")).Slice()) != len(scm.Apply(before, scm.NewString("Unique")).Slice()) {
		t.Fatal("full SHOW leaked pending unique")
	}
	if pending.declarationMetadataForTx(owner, nil).metadata.declarations == pending.Declarations(nil) {
		t.Fatal("metadata selector replaced actual native working input")
	}
	if len(pending.persistedDeclaration().Foreign) != 1 {
		t.Fatal("metadata selector changed working FK serialization")
	}
	owner.Rollback()
	if !scm.Equal(pending.Constraints(), before) {
		t.Fatal("rollback lost complete actual accepted constraints")
	}
	assertSemanticRollbackRows(t, parent, child, survivor, pending)
}

func TestSchemaMetadataRuntimeStatisticsAndCapturedColumnDataStayIndependent(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "metadata_runtime_statistics", 1)
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	if !target.AlterColumn(owner, "payload", "comment", scm.NewString("private-comment")).Bool() {
		t.Fatal("actual comment mutation failed")
	}
	captured := DescribeTable(owner, target.schema.Name, scm.NewString(target.rawVisibleName()), false)
	calls := 0
	opaque := scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return NewTableScmer(target) })
	if !target.CreateColumn(nil, ".metadata_runtime", "SCMER", nil, []scm.Scmer{scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true), scm.NewString("default"), opaque}) {
		t.Fatal("actual independent runtime field failed")
	}
	var runtime *column
	for _, column := range target.Columns {
		if column.Name == ".metadata_runtime" {
			runtime = column
		}
	}
	if runtime == nil {
		t.Fatal("native runtime declaration absent")
	}
	t.Cleanup(func() { GlobalCache.Remove(runtime) })
	if scm.Apply(target.ShowColumn("payload", false, nil), scm.NewString("Comment")).String() == "private-comment" {
		t.Fatal("public column SHOW accepted pending comment")
	}
	if scm.Apply(target.ShowColumn(runtime.Name, false, nil), scm.NewString("Default")) != opaque || calls != 0 {
		t.Fatal("strong native runtime SHOW changed or executed opaque default")
	}
	target.collectStatistics()
	statistics := target.showColumnsSnapshot.Load().metadata.statistics
	owner.Rollback()
	if target.showColumnsSnapshot.Load().metadata.statistics != statistics || target.ShowColumn(runtime.Name, false, nil).IsNil() || calls != 0 {
		t.Fatal("rollback lost independent runtime/statistics or executed callback")
	}
	value := DescribeColumn(captured, "payload", false)
	if value.IsNil() || !schemaDescriptionDataOnly(value) || scm.Apply(value.Slice()[1], scm.NewString("Comment")).String() != "private-comment" {
		t.Fatal("captured pure data re-resolved rollback or retained native authority")
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

// The actual WAL fault retains an accepted source while a new definition and
// COLUMN retirement remain unresolved; metadata may not infer publication.
func TestSchemaMetadataUncertainDecisionRetainsAcceptedSourceMemory(t *testing.T) {
	target, engine := createDurabilityTestTable(t, "metadata_unknown_source", 1)
	language := metadataViewStatementLanguage(t)
	createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "11", []string{"update"}, false, false, nil)
	original := target.Triggers[0].statementDefinition
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	probe := &compatibleHeaderWALProbe{mode: "unknown", hook: func() {}}
	restore := compatibleHeaderInstallWALProbe(t, target.schema, probe)
	defer restore()
	createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "12", []string{"update"}, true, true, owner)
	if !target.DropColumn(owner, "payload", scm.NewNil(), nil) {
		t.Fatal("actual pending column retirement failed")
	}
	err := owner.Commit()
	target.schema.persistence = engine
	restore()
	if err == nil || !commitOutcomeUnknown(err) || !target.schema.schemaRecoveryRequired.Load() {
		t.Fatalf("actual unknown decision was not retained: %v", err)
	}
	publication := target.schemaDescription.Load()
	if publication == nil || publication.accepted.Load() == nil || original.memory.references == 0 || original.memory.owner != target.schema {
		t.Fatal("uncertain source memory/publication was released before recovery")
	}
	image := publication.accepted.Load()
	if len(image.triggers) != 1 || image.triggers[0].Source != "11" {
		t.Fatal("uncertain publication lost the first accepted recipe")
	}
}

// A private native image has its OWN retention even after the working header
// and original undo owner have retired. This is not a fabricated SQL authority.
func TestSchemaMetadataOwnerlessImageOwnsSourceAndContainerUntilDetach(t *testing.T) {
	db := newDatabase()
	db.Name = "metadata_ownerless_image"
	target := &table{schema: db, Name: "image_target"}
	definition := newStatementTriggerDefinition(TriggerDescription{Name: "image_recipe", Timing: AfterStatement, Language: "unused-native-image", Source: "11", StatementEvents: []string{"update"}})
	target.mu.Lock()
	target.replaceSchemaTriggersLocked([]TriggerDescription{definition.triggerHeader()})
	target.mu.Unlock()
	baseline := target.metadataMemory()
	before := schemaProjection{table: target, triggers: schemaLogicalTriggers(target.Triggers)}
	publication := &schemaDescriptionPublication{table: target}
	publication.accepted.Store(newSchemaAcceptedMetadata(&before))
	target.schemaDescription.Store(publication)
	target.mu.Lock()
	target.replaceSchemaTriggersLocked(nil)
	target.mu.Unlock()
	if definition.memory.references != 1 || definition.memory.owner != db || db.metadataMemoryBytes.Load() != uint64(definition.memory.bytes) {
		t.Fatal("ownerless accepted source lost its independent once-only charge")
	}
	metadataViewStatementSource(t, target, nil, "11")
	if target.metadataMemory() <= baseline {
		t.Fatal("ownerless publication/image containers were uncharged")
	}
	target.releaseStatementTriggerMemory(db)
	if definition.memory.references != 0 || definition.memory.owner != nil || db.metadataMemoryBytes.Load() != 0 || target.schemaDescription.Load() != nil {
		t.Fatal("native detach failed to release accepted source exactly once")
	}
}

func TestSchemaMetadataAcceptedStatementCommitTransfersSourceWithoutDoubleCharge(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "metadata_statement_commit", 1)
	language := metadataViewStatementLanguage(t)
	createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "11", []string{"update"}, false, false, nil)
	previous := target.Triggers[0].statementDefinition
	baseline := target.schema.metadataMemoryBytes.Load()
	owner := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(owner)
	createStatementTrigger(target, "metadata_recipe", AfterStatement, language, "120", []string{"update"}, true, true, owner)
	next := target.Triggers[0].statementDefinition
	metadataViewStatementSource(t, target, nil, "11")
	metadataViewProgramValue(t, target, owner, 120)
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	metadataViewStatementSource(t, target, nil, "120")
	if previous.memory.references != 0 || previous.memory.owner != nil || next.memory.references != 1 || target.schemaDescription.Load() != nil {
		t.Fatal("known commit left a publication/old source or lost its current root")
	}
	expected := int64(baseline) + int64(next.memory.bytes) - int64(previous.memory.bytes)
	if int64(target.schema.metadataMemoryBytes.Load()) != expected {
		t.Fatal("source/journal lifetime double-counted or lost known committed source")
	}
	if headers := target.persistedDeclaration().Triggers; len(headers) != 1 || headers[0].Source != "120" {
		t.Fatal("known commit serialization retained public predecessor")
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaMetadataMissingCapturedShowRefusesWithoutWorkingFallback(t *testing.T) {
	db := newDatabase()
	db.Name = "metadata_missing_capture"
	target := &table{schema: db, Name: "missing_capture"}
	publication := &schemaDescriptionPublication{table: target}
	publication.accepted.Store(&schemaAcceptedMetadata{})
	target.schemaDescription.Store(publication)
	defer target.releaseStatementTriggerMemory(db)
	failure := schemaDescriptionFailure(func() { target.acceptedSchemaMetadata(nil, func() *tableShowColumnsSnapshot { return nil }) })
	if fmt.Sprint(failure) != "schema metadata lost its captured declaration publication" {
		t.Fatalf("missing accepted cut did not explicitly refuse: %v", failure)
	}
}

// Display/domain-normalized distinct estimates are deliberately NOT the old
// full-SHOW marginal estimator. Compare against its untouched actual owner.
func TestSchemaMetadataMarginalEstimatorPreservesRawUnknownConfidenceAndClamp(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "metadata_marginal_estimator", 1)
	column := target.Columns[0]
	for _, sample := range []struct {
		raw   uint64
		stats *columnPlannerStatistics
	}{
		{0, &columnPlannerStatistics{Confidence: .37, Source: "native-test"}},
		{2, &columnPlannerStatistics{Confidence: .37, Source: "native-test"}},
		{1000000, &columnPlannerStatistics{Confidence: 0, Source: "native-test"}},
		{3, nil},
	} {
		atomic.StoreUint64(&column.DistinctEstimate, sample.raw)
		column.PlannerStats.Store(sample.stats)
		target.refreshShowColumnsStatistics()
		view := target.descriptiveMetadataForTx(nil)
		a, b, c := plannerDistinctForColumns(target, []string{column.Name})
		x, y, z := plannerDistinctForMetadata(view, []string{column.Name}, target.CountEstimate())
		if a != x || b != y || c != z {
			t.Fatalf("actual marginal estimates differ: %v/%v/%v vs %v/%v/%v", a, b, c, x, y, z)
		}
	}
	x, y, z := plannerDistinctForMetadata(target.descriptiveMetadataForTx(nil), []string{"absent"}, target.CountEstimate())
	if x != 0 || y != 0 || z != "unknown" {
		t.Fatal("missing frozen column manufactured an estimate")
	}
}

func TestSchemaMetadataFullShowOwnsNestedKeyAndForeignArrays(t *testing.T) {
	target := showColumnsTestTable(2)
	target.Name = "child"
	target.Foreign = []foreignKey{{Id: "fk", Tbl1: "child", Cols1: []string{"column_1"}, Tbl2: "parent", Cols2: []string{"id"}}}
	target.publishShowColumnsSnapshot(true)
	db := newDatabase()
	db.Name = "metadata-header-array-view"
	captured := target.showColumnsSnapshot.Load().metadata.header
	first := showBuildMeta(db, target)
	target.Unique[0].Cols[0] = "column_1"
	target.Foreign[0].Cols1[0] = "column_0"
	target.Foreign[0].Cols2[0] = "other_id"
	still := showBuildMeta(db, target)
	check := func(value scm.Scmer, key, local, remote string) {
		t.Helper()
		keys := showColumnProperty(value, "Unique").Slice()
		fk := showColumnProperty(value, "ForeignKeys").Slice()
		if len(keys) != 1 || showColumnProperty(keys[0], "Cols").Slice()[0].String() != key || len(fk) != 1 ||
			showColumnProperty(fk[0], "LocalColumns").Slice()[0].String() != local || showColumnProperty(fk[0], "OtherColumns").Slice()[0].String() != remote {
			t.Fatalf("full SHOW header vectors changed: %v", value)
		}
	}
	check(first, "column_0", "column_1", "id")
	check(still, "column_0", "column_1", "id")
	if captured.unique[0].Cols[0] != "column_0" || captured.foreign[0].Cols1[0] != "column_1" || captured.foreign[0].Cols2[0] != "id" {
		t.Fatal("captured header shared native mutable nested arrays")
	}
	target.publishShowColumnsSnapshot(true)
	check(showBuildMeta(db, target), "column_1", "column_0", "other_id")
	check(first, "column_0", "column_1", "id")
}

func TestSchemaMetadataSparseOverlayConstructorsCarryHeaderWithoutPlannerGraph(t *testing.T) {
	target := showColumnsTestTable(2)
	target.Name = "child"
	target.Foreign = []foreignKey{{Id: "fk", Tbl1: "child", Cols1: []string{"column_1"}, Tbl2: "parent", Cols2: []string{"id"}}}
	target.Checks = []*checkDeclaration{ownCheckDeclaration("CK_meta", "unused-metadata-language", "true", []string{"column_0"})}
	target.publishShowColumnsSnapshot(true)
	base := target.showColumnsSnapshot.Load()
	states, _ := replaceConstraintStateMetadata(base, map[string]*catalogConstraintState{"fk": {enabled: false, trusted: false}})
	added, _ := appendConstraintMetadata(target, base, nil, nil, 0)
	dropped, _ := removeForeignDropMetadata(target, base, target.Foreign[0], false)
	check, _ := removeCheckMetadata(base, "CK_meta", false)
	keys, _ := replaceUniqueMetadata(base, target.Unique, false)
	for _, view := range []*tableShowColumnsSnapshot{states, added, dropped, check, keys} {
		if view.metadata.header != base.metadata.header || !view.plannerValue.IsNil() || view.metadata.columns != nil || view.metadata.description != nil {
			t.Fatal("sparse declaration view lost frozen header or retained unrelated planner/description graphs")
		}
	}
}

func TestCatalogUnchangedKeyStorageAcrossSavepoint(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "metadata_key_reuse", 1)
	first := uniqueKey{Id: "id_unique", Cols: []string{"id"}}
	if !(*TxContext)(nil).createCatalogKey(target, first) {
		t.Fatal("could not create fixture key")
	}
	column := &target.Unique[0].Cols[0]
	check := func() {
		t.Helper()
		if len(target.Unique) != 1 || !sameUniqueKey(target.Unique[0], first) {
			t.Fatal("unrelated column edit changed the declared key")
		}
		if &target.Unique[0].Cols[0] != column {
			t.Fatal("unchanged key columns were copied during catalog projection")
		}
	}
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	sp := tx.CreateSavepoint()
	for i := 0; i < 2; i++ {
		if !target.CreateColumn(tx, "label", "INT", nil, nil) {
			t.Fatal("could not publish unrelated column")
		}
		check()
		tx.RollbackToSavepoint(sp)
		check()
	}
	second := uniqueKey{Id: "payload_unique", Cols: []string{"payload"}}
	if !tx.createCatalogKey(target, second) || len(target.Unique) != 2 || !sameUniqueKey(target.Unique[1], second) {
		t.Fatal("catalog projection missed an actual key addition")
	}
	tx.RollbackToSavepoint(sp)
	check()
}
