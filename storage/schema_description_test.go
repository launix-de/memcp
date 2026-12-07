/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func schemaDescriptionFailure(body func()) (failure any) {
	defer func() { failure = recover() }()
	body()
	return nil
}

func schemaDescriptionColumn(t *testing.T, tx *TxContext, target *table, name string) scm.Scmer {
	t.Helper()
	value := DescribeColumn(DescribeTable(tx, target.schema.Name, scm.NewString(target.rawVisibleName()), false), name, true)
	if value.IsNil() {
		return scm.NewNil()
	}
	if !value.IsSlice() || len(value.Slice()) != 2 || !value.Slice()[0].IsString() {
		t.Fatalf("description has an invalid native data shape: %v", value)
	}
	return value.Slice()[1]
}

func schemaDescriptionWidth(t *testing.T, tx *TxContext, target *table, name string) int64 {
	t.Helper()
	value := schemaDescriptionColumn(t, tx, target, name)
	if value.IsNil() {
		return -1
	}
	dimensions := scm.Apply(value, scm.NewString("Dimensions"))
	if !dimensions.IsSlice() || len(dimensions.Slice()) != 1 || !dimensions.Slice()[0].IsInt() {
		t.Fatalf("native dimensions = %v", dimensions)
	}
	return dimensions.Slice()[0].Int()
}

func TestSchemaDescriptionOriginalWidthSavepointAndCommit(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, fmt.Sprintf("description-width-%d", mode), 1)
			target.CreateColumn(nil, "label", "VARCHAR", []int{27}, nil)
			baseline, pins := target.schema.metadataMemoryBytes.Load(), target.schema.localCatalogPins.Load()
			owner, observer := NewTxContext(mode), NewTxContext(mode)
			defer owner.Rollback()
			defer observer.Rollback()
			point := owner.CreateSavepoint()
			before := target.ShowColumn("label", false, owner)
			column := target.Columns[len(target.Columns)-1]
			if !target.AlterColumnDeclaration(owner, "label", compatibleHeaderDeclaration(column, 70, true), columnDeclarationTestTuple(before)) {
				t.Fatal("original widening did not publish")
			}
			if schemaDescriptionWidth(t, owner, target, "label") != 70 || schemaDescriptionWidth(t, observer, target, "label") != 27 {
				t.Fatal("working owner / accepted observer width diverged")
			}
			lease := observer.schemaLease(target.schema)
			if lease == nil || lease.readLocked.Load() || lease.write || lease.description.Load() == nil || nativeHeaderReaderCount(target) != 0 || observer.ownsSchemaNativeInput(target) {
				t.Fatal("description manufactured stronger/header/native-input rights")
			}
			failure := schemaDescriptionFailure(func() { observer.readSchema(target.schema, schemaReadDefinitions, nil, nil) })
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "schema access conflicts") || lease.readLocked.Load() {
				t.Fatalf("ordinary upgrade bypassed the real original writer: %v", failure)
			}
			owner.RollbackToSavepoint(point)
			if schemaDescriptionWidth(t, owner, target, "label") != 27 || schemaDescriptionWidth(t, observer, target, "label") != 27 {
				t.Fatal("savepoint lost the accepted/working predecessor")
			}
			column = target.Columns[len(target.Columns)-1]
			if !target.AlterColumnDeclaration(owner, "label", compatibleHeaderDeclaration(column, 70, true), columnDeclarationTestTuple(target.ShowColumn("label", false, owner))) {
				t.Fatal("second actual amendment failed")
			}
			if err := owner.Commit(); err != nil {
				t.Fatal(err)
			}
			if schemaDescriptionWidth(t, observer, target, "label") != 70 {
				t.Fatal("known successful native decision did not accept its description")
			}
			observer.Rollback()
			if target.schema.localCatalogPins.Load() != pins || target.schema.metadataMemoryBytes.Load() != baseline {
				t.Fatal("terminal original observer/schema owner did not restore its memory/pin baseline")
			}
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewNil()}})
		})
	}
}

func TestSchemaDescriptionRenameDropCreateUseAcceptedNamespace(t *testing.T) {
	for _, action := range []string{"rename", "drop", "create"} {
		t.Run(action, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "description-namespace-"+action, 1)
			db := target.schema
			owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
			defer owner.Rollback()
			defer observer.Rollback()
			switch action {
			case "rename":
				if !RenameTable(target, "renamed", false, target.RuntimeIdentity, owner) {
					t.Fatal("real rename failed")
				}
				if DescribeColumn(DescribeTable(owner, db.Name, scm.NewString("items"), false), "id", false).IsNil() == false ||
					DescribeColumn(DescribeTable(owner, db.Name, scm.NewString("renamed"), false), "id", false).IsNil() ||
					DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), "id", false).IsNil() ||
					!DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("renamed"), false), "id", false).IsNil() {
					t.Fatal("pending rename crossed the actual accepted name cut")
				}
			case "drop":
				DropTable(owner, db.Name, "items", false)
				if !DescribeColumn(DescribeTable(owner, db.Name, scm.NewString("items"), false), "id", false).IsNil() || DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), "id", false).IsNil() {
					t.Fatal("detached pending DROP lost its accepted predecessor")
				}
			case "create":
				created, ok := CreateTable(owner, db.Name, "private_created", Safe, false)
				if !ok {
					t.Fatal("actual original CREATE failed")
				}
				created.CreateColumn(owner, "id", "INT", nil, nil)
				if DescribeColumn(DescribeTable(owner, db.Name, scm.NewString("private_created"), false), "id", false).IsNil() || !DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("private_created"), false), "id", false).IsNil() {
					t.Fatal("actual creator became a public descriptor before acceptance")
				}
			}
			owner.Rollback()
			if DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), "id", false).IsNil() || !DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("private_created"), false), "id", false).IsNil() || !DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("renamed"), false), "id", false).IsNil() {
				t.Fatal("rollback failed to restore the complete original namespace")
			}
			observer.Rollback()
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
		})
	}
}

func TestSchemaDescriptionStrongSerializableCancellationAndPurpose(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-rights", 1)
	db := target.schema
	for _, serializable := range []bool{false, true} {
		owner := NewTxContext(TxACID)
		if serializable {
			if !scm.Apply(scm.Globalenv.Vars["tx_serializable"], scm.NewAny(owner)).Bool() {
				t.Fatal("real serializable activation failed")
			}
		} else {
			owner.readSchema(db, schemaReadDefinitions, nil, nil)
		}
		if schemaDescriptionColumn(t, owner, target, "id").IsNil() || !owner.schemaLease(db).readLocked.Load() {
			t.Fatal("description weakened existing full/serializable admission")
		}
		owner.Rollback()
	}
	baseline, pins := db.metadataMemoryBytes.Load(), db.localCatalogPins.Load()
	canceled := NewTxContext(TxACID)
	ctx, cancel := context.WithCancel(context.Background())
	canceled.invocationContext = ctx
	cancel()
	if schemaDescriptionFailure(func() { DescribeColumn(DescribeTable(canceled, db.Name, scm.NewString("items"), false), "id", false) }) == nil || canceled.schemaLease(db) != nil || db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("canceled actual setup retained its weak reader/pin/memory")
	}
	canceled.Rollback()
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	if schemaDescriptionColumn(t, owner, target, "id").IsNil() {
		t.Fatal("actual weak description missing")
	}
	receipt := owner.schemaLease(db).description.Load()
	foreign := NewTxContext(TxACID)
	defer foreign.Rollback()
	for _, bad := range []func(){
		func() { foreign.readSchema(db, schemaReadDescriptions, nil, receipt) },
		func() { owner.readSchema(db, schemaReadDescriptions, nil, nil) },
		func() { owner.readSchema(db, schemaReadDefinitions, nil, receipt) },
		func() { target.NativeIdentity(owner, schemaReadDescriptions, nil) },
	} {
		if schemaDescriptionFailure(bad) == nil {
			t.Fatal("an enum/foreign receipt granted native authority")
		}
	}
	if nativeHeaderReaderCount(target) != 0 || owner.ownsSchemaNativeInput(target) || foreign.schemaLease(db) != nil {
		t.Fatal("bad input created another native owner")
	}
	if err := receipt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := receipt.Close(); err != nil {
		t.Fatal(err)
	}
	if schemaDescriptionFailure(func() { owner.readSchema(db, schemaReadDescriptions, nil, receipt) }) == nil {
		t.Fatal("closed receipt was accepted")
	}
	owner.Rollback()
	if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != baseline {
		t.Fatal("real resource close did not restore the baseline")
	}
}

func TestSchemaDescriptionRealImportExclusionIncludesCreatorOnly(t *testing.T) {
	target, engine := createDurabilityTestTable(t, "description-import-creator", 1)
	db := target.schema
	document := append([]byte(nil), engine.ReadSchema()...)
	r := replicaRecoveryFixture()
	if err := r.installSchema(r.id, db.Name, engine, document, false); err != nil {
		t.Fatal(err)
	}
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	created, ok := CreateTable(owner, db.Name, "creator_without_preimage", Safe, false)
	if !ok || created.creator.Load() != owner.transactionState || created.schemaDescription.Load() != nil {
		t.Fatal("fixture did not use the actual creator-only CREATE owner")
	}
	cut := db.catalogView()
	err := r.installSchema(r.id, db.Name, engine, document, false)
	if err == nil || !strings.Contains(err.Error(), "conflicts with native catalog publication") || db.catalogView() != cut || db.tables.Get(created.Name) != created || created.retired.Load() {
		t.Fatalf("same-revision install passed or mutated original CREATE: %v", err)
	}
	owner.Rollback()
	if db.tables.Get(created.Name) != nil {
		t.Fatal("actual original rollback retained private CREATE")
	}
	if err := r.installSchema(r.id, db.Name, engine, document, false); err != nil {
		t.Fatal(err)
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionActualAbortUnknownAndAcceptedExport(t *testing.T) {
	for _, mode := range []string{"abort", "unknown", "export"} {
		t.Run(mode, func(t *testing.T) {
			target, engine := createDurabilityTestTable(t, "description-decision-"+mode, 1)
			db := target.schema
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			owner := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(owner)
			observer := NewTxContext(TxACID)
			defer observer.Rollback()
			probe := &compatibleHeaderWALProbe{mode: mode, hook: func() {}}
			restore := compatibleHeaderInstallWALProbe(t, db, probe)
			defer restore()
			if !target.DropColumn(owner, "payload", scm.NewNil(), nil) {
				t.Fatal("real declaration failed")
			}
			if schemaDescriptionColumn(t, observer, target, "payload").IsNil() {
				t.Fatal("pending descriptor leaked DROP")
			}
			if mode == "export" {
				db.persistence = &compatibleHeaderCheckpointFailure{PersistenceEngine: engine, probe: probe}
			}
			err := owner.Commit()
			db.persistence = engine
			restore()
			if err == nil || !probe.columnSeen || !probe.faultSeen {
				t.Fatalf("real COLUMN/decision fault was not reached: %v", err)
			}
			switch mode {
			case "abort":
				if commitOutcomeUnknown(err) || owner.State != TxAborted || db.schemaRecoveryRequired.Load() || schemaDescriptionColumn(t, observer, target, "payload").IsNil() {
					t.Fatal("definite abort lost its accepted predecessor")
				}
				acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
			case "unknown":
				if !commitOutcomeUnknown(err) || !probe.commitSeen || !db.schemaRecoveryRequired.Load() {
					t.Fatal("actual uncertain authority was not retained")
				}
				failure := schemaDescriptionFailure(func() { schemaDescriptionColumn(t, observer, target, "payload") })
				if failure == nil || !strings.Contains(fmt.Sprint(failure), "requires recovery") {
					t.Fatalf("unknown decision acquired a current descriptor: %v", failure)
				}
			case "export":
				if !probe.commitSeen || owner.State != TxCommitted || db.schemaRecoveryRequired.Load() || !schemaDescriptionColumn(t, observer, target, "payload").IsNil() {
					t.Fatal("postaccepted export failure rewound known metadata")
				}
				acidAbortCompletionRows(t, target, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(1)}})
			}
			observer.Rollback()
		})
	}
}

func schemaDescriptionDataOnly(value scm.Scmer) bool {
	if value.IsNil() || value.IsBool() || value.IsInt() || value.IsFloat() || value.IsString() {
		return true
	}
	if value.IsSlice() {
		for _, child := range value.Slice() {
			if !schemaDescriptionDataOnly(child) {
				return false
			}
		}
		return true
	}
	return false
}

func TestSchemaDescriptionRuntimeAndStatisticsNeverExportOpaqueDefault(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-runtime-values", 1)
	owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer owner.Rollback()
	defer observer.Rollback()
	if !target.AlterColumn(owner, "payload", "comment", scm.NewString("pending-comment")).Bool() {
		t.Fatal("actual original comment failed")
	}
	calls := 0
	opaque := scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return NewTableScmer(target) })
	if !target.CreateColumn(nil, ".runtime_description", "SCMER", nil, []scm.Scmer{
		scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true), scm.NewString("default"), opaque,
	}) {
		t.Fatal("actual independent runtime declaration failed")
	}
	var runtime *column
	for _, c := range target.Columns {
		if c.Name == ".runtime_description" {
			runtime = c
		}
	}
	if runtime == nil {
		t.Fatal("actual runtime column not found")
	}
	t.Cleanup(func() { GlobalCache.Remove(runtime) })
	if scm.Apply(target.ShowColumn(runtime.Name, false, owner), scm.NewString("Default")) != opaque {
		t.Fatal("fixture did not retain the real opaque native Default")
	}
	value := schemaDescriptionColumn(t, observer, target, runtime.Name)
	if value.IsNil() || !schemaDescriptionDataOnly(value) || !scm.Apply(value, scm.NewString("Default")).IsNil() || calls != 0 {
		t.Fatal("weak metadata exported or executed an opaque default/capability")
	}
	if scm.Apply(schemaDescriptionColumn(t, observer, target, "payload"), scm.NewString("Comment")).String() == "pending-comment" {
		t.Fatal("independent runtime publisher accepted logical DDL")
	}
	target.collectStatistics()
	statistics := target.showColumnsSnapshot.Load().metadata.statistics
	owner.Rollback()
	if target.showColumnsSnapshot.Load().metadata.statistics != statistics || schemaDescriptionColumn(t, observer, target, runtime.Name).IsNil() || calls != 0 {
		t.Fatal("rollback lost independent runtime/statistics or executed Default")
	}
	if scm.Apply(schemaDescriptionColumn(t, observer, target, "payload"), scm.NewString("Comment")).String() == "pending-comment" {
		t.Fatal("rollback retained its abandoned logical field")
	}
	observer.Rollback()
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionActualPrivateInputNeverBecomesPublicNameAuthority(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "description-private-input", 1)
	scope := scopedCheckpointScope(t)
	target := scopedCheckpointCreate(t, anchor.schema, ".description_private", scope, false)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	if !DescribeColumn(DescribeTable(owner, anchor.schema.Name, scm.NewString(target.Name), false), "id", false).IsNil() {
		t.Fatal("private runtime spelling entered the public description namespace")
	}
	captured := DescribeTable(owner, anchor.schema.Name, NewTableScmer(target), false)
	value := DescribeColumn(captured, "id", false)
	if value.IsNil() || !schemaDescriptionDataOnly(value) || !owner.schemaLease(anchor.schema).readLocked.Load() {
		t.Fatal("actual private table input lost its unchanged strong scope admission")
	}
	owner.Rollback()
	scope.close()
	if old := DescribeColumn(captured, "id", false); old.IsNil() || !schemaDescriptionDataOnly(old) {
		t.Fatal("scope retirement invalidated already captured pure descriptive data")
	}
	stale := NewTxContext(TxACID)
	defer stale.Rollback()
	if schemaDescriptionFailure(func() {
		DescribeColumn(DescribeTable(stale, anchor.schema.Name, NewTableScmer(target), false), "id", false)
	}) == nil {
		t.Fatal("closed private input obtained description authority over its former generation")
	}
	acidAbortCompletionRows(t, anchor, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionActualNamespacePinAndStrongerUpgrade(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-namespace-pin", 1)
	db := target.schema
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	if schemaDescriptionColumn(t, owner, target, "payload").IsNil() {
		t.Fatal("actual description not found")
	}
	before := db.catalogView()
	failure := schemaDescriptionFailure(func() { DropDatabase(db.Name, false) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "pending declarations") || databases.Get(db.Name) != db || db.catalogView() != before {
		t.Fatalf("real DB removal ignored the namespace lifetime: %v", failure)
	}
	finish, err := beginReplicationStart()
	if finish != nil {
		finish()
	}
	if err == nil || !strings.Contains(err.Error(), "pending declarations") {
		t.Fatalf("real mode publication ignored the namespace pin: %v", err)
	}
	owner.readSchema(db, schemaReadDefinitions, nil, nil)
	if !owner.schemaLease(db).readLocked.Load() || !schemaIdentity(owner, db.Name).IsString() {
		t.Fatal("actual stronger upgrade did not acquire definition authority")
	}
	owner.Rollback()
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionAcceptedCheckpointColdRestartUsesExistingLoader(t *testing.T) {
	target, engine := createDurabilityTestTable(t, "description-cold-restart", 1)
	target.CreateColumn(nil, "label", "VARCHAR", []int{27}, nil)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	column := target.Columns[len(target.Columns)-1]
	if !target.AlterColumnDeclaration(owner, "label", compatibleHeaderDeclaration(column, 70, true), columnDeclarationTestTuple(target.ShowColumn("label", false, owner))) {
		t.Fatal("actual width amendment failed")
	}
	if err := owner.Commit(); err != nil {
		t.Fatal(err)
	}
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = target.schema.Name, engine, COLD
	previous := databases.Set(cold.Name, cold)
	t.Cleanup(func() {
		cold.closeTransactionLog()
		databases.Set(cold.Name, previous)
		publishCatalogShards(previous.Name, &previous.catalog.live)
	})
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	value := DescribeColumn(DescribeTable(reader, cold.Name, scm.NewString("items"), false), "label", false)
	if value.IsNil() || scm.Apply(value.Slice()[1], scm.NewString("Dimensions")).Slice()[0].Int() != 70 || !reader.schemaLease(cold).readLocked.Load() {
		t.Fatal("cold native description failed to retain the actual full loader/definition owner")
	}
	current := cold.tables.Get("items")
	if current == nil {
		t.Fatal("actual native recovery did not publish its table")
	}
	acidAbortCompletionRows(t, current, reader, []string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewNil()}})
}

func TestSchemaDescriptionCannotSatisfyExistingGettersRowsOrEdits(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-cross-interface", 1)
	db := target.schema
	sourceReceiptLanguage("schema-description-source-language")
	if !CreateProcedure(db.Name, "description_source", "schema-description-source-language", "original-description", scm.NewNil(), false) {
		t.Fatal("actual native source fixture failed")
	}
	writer := NewTxContext(TxACID)
	defer writer.Rollback()
	if !target.AlterColumn(writer, "payload", "comment", scm.NewString("pending-source-guard")).Bool() {
		t.Fatal("real original writer failed")
	}
	for _, action := range []string{"identity", "source", "row", "edit", "table"} {
		reader := NewTxContext(TxACID)
		if schemaDescriptionColumn(t, reader, target, "id").IsNil() {
			t.Fatal("actual description absent")
		}
		failure := schemaDescriptionFailure(func() {
			switch action {
			case "identity":
				schemaIdentity(reader, db.Name)
			case "source":
				SourceDefinition(reader, db.Name, "description_source")
			case "row":
				ordinaryNativeResultRows(target, reader, []string{"id", "payload"})
			case "edit":
				target.AlterColumn(reader, "payload", "comment", scm.NewString("must-not-edit"))
			case "table":
				scm.Apply(scm.Globalenv.Vars["table"], scm.NewString(db.Name), scm.NewBool(false), scm.NewString("items"), scm.NewBool(false), scm.NewAny(reader))
			}
		})
		if failure == nil {
			t.Fatalf("description granted %s authority", action)
		}
		if action == "identity" && !strings.Contains(fmt.Sprint(failure), "requires the original definition reader or writer") {
			t.Fatalf("wrong pure identity refusal: %v", failure)
		}
		if action == "source" && !strings.Contains(fmt.Sprint(failure), "already owned full definition lease") {
			t.Fatalf("wrong paired source refusal: %v", failure)
		}
		if lease := reader.schemaLease(db); lease != nil && (lease.write || lease.readLocked.Load()) {
			t.Fatalf("failed %s left stronger authority", action)
		}
		if target.schemaDescription.Load().owner.Load() != writer.transactionState || scm.Apply(target.ShowColumn("payload", false, writer), scm.NewString("Comment")).String() != "pending-source-guard" {
			t.Fatalf("failed %s changed the original declaration owner", action)
		}
		reader.Rollback()
	}
	writer.Rollback()
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	if schemaDescriptionColumn(t, reader, target, "id").IsNil() {
		t.Fatal("actual description after rollback missing")
	}
	if schemaDescriptionFailure(func() { schemaIdentity(reader, db.Name) }) == nil {
		t.Fatal("pure getter secretly upgraded an uncontended description")
	}
	reader.readSchema(db, schemaReadDefinitions, nil, nil)
	if schemaIdentity(reader, db.Name).IsNil() {
		t.Fatal("genuine full admission did not expose the existing durable identity")
	}
	paired := SourceDefinition(reader, db.Name, "description_source")
	if !paired.IsSlice() || len(paired.Slice()) != 2 || paired.Slice()[0].IsNil() || scm.Apply(paired.Slice()[1], scm.NewString("source")).String() != "original-description" {
		t.Fatal("genuine full admission lost its exact source/predecessor pair")
	}
	acidAbortCompletionRows(t, target, reader, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
	if !target.AlterColumn(reader, "payload", "comment", scm.NewString("real-writer")).Bool() {
		t.Fatal("genuine full writer upgrade failed")
	}
	reader.Rollback()
	if scm.Apply(target.ShowColumn("payload", false, nil), scm.NewString("Comment")).String() == "real-writer" {
		t.Fatal("real stronger rollback retained its abandoned edit")
	}
}

// This backend is an actual initializer failure, not a manufactured ready flag
// or a rewritten persisted declaration. Its original engine remains unchanged.
type schemaDescriptionReadFailure struct{ PersistenceEngine }

func (*schemaDescriptionReadFailure) ReadSchema() []byte {
	panic("schema description actual initializer read failure")
}

func TestSchemaDescriptionFailedInitializerDirectoryIsNotAdmission(t *testing.T) {
	target, engine := createDurabilityTestTable(t, "description-failed-initializer", 1)
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = target.schema.Name, &schemaDescriptionReadFailure{engine}, COLD
	previous := databases.Set(cold.Name, cold)
	t.Cleanup(func() {
		cold.closeTransactionLog()
		databases.Set(cold.Name, previous)
		publishCatalogShards(previous.Name, &previous.catalog.live)
	})
	failure := schemaDescriptionFailure(cold.ensureLoaded)
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual initializer read failure") || cold.schemaInitializing.Load() {
		t.Fatalf("fixture missed the real failed initializer: %v", failure)
	}
	if cut := cold.legacyCatalog.Load(); cut == nil || cut.descriptions.Load() == nil {
		t.Fatal("fixture did not reach the existing deferred directory publication")
	}
	baseline, pins := cold.metadataMemoryBytes.Load(), cold.localCatalogPins.Load()
	reader := NewTxContext(TxACID)
	defer reader.Rollback()
	// Existing loadOnce failure behavior is not repaired here. Its old full
	// path may return no table, but it must never become weak metadata rights.
	value := DescribeColumn(DescribeTable(reader, cold.Name, scm.NewString("items"), false), "id", false)
	lease := reader.schemaLease(cold)
	if !value.IsNil() || lease == nil || !lease.readLocked.Load() || lease.description.Load() != nil || cold.localCatalogPins.Load() != pins || cold.metadataMemoryBytes.Load() != baseline {
		t.Fatal("a failed initializer's directory became description admission")
	}
	reader.Rollback()
	if cold.localCatalogPins.Load() != pins || cold.metadataMemoryBytes.Load() != baseline {
		t.Fatal("failed-initialization fallback leaked its temporary pin/resource")
	}
}

func TestSchemaDescriptionDoesNotRetargetNativePreflightOrReplaceItsCut(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-native-namespace-cut", 1)
	db := target.schema
	owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer owner.Rollback()
	defer observer.Rollback()
	if !RenameTable(target, "renamed", false, target.RuntimeIdentity, owner) {
		t.Fatal("real original rename failed")
	}
	cut := db.catalogView()
	if cut.exact["items"] != nil || cut.exact["renamed"] != target || cut.names[target] != "renamed" || cut.folded[scm.CaseFoldKey("renamed")] != target.Name || target.visibleNameAt(nil, cut) != "renamed" {
		t.Fatal("description directory changed an existing native namespace reader")
	}
	if db.refusePendingDropDeclaration(owner, "items") != nil {
		t.Fatal("pure accepted spelling retargeted the actual native DROP preflight")
	}
	if intent := db.refusePendingDropDeclaration(owner, "renamed"); intent == nil || intent.target != target {
		t.Fatal("native DROP preflight lost its actual working spelling")
	}
	old := DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), "id", false)
	if old.IsNil() || old.Slice()[0].String() != "items" || !DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("renamed"), false), "id", false).IsNil() {
		t.Fatal("dedicated description child lost the original accepted spelling")
	}
	if !target.CreateColumn(nil, ".description_cut_runtime", "INT", nil, []scm.Scmer{
		scm.NewString("temp"), scm.NewBool(true), scm.NewString("runtime_only"), scm.NewBool(true),
	}) {
		t.Fatal("existing independent runtime-column producer was rejected")
	}
	var runtime *column
	for _, current := range target.Columns {
		if current.Name == ".description_cut_runtime" {
			runtime = current
		}
	}
	if runtime == nil {
		t.Fatal("actual runtime producer did not publish its column")
	}
	t.Cleanup(func() { GlobalCache.Remove(runtime) })
	if db.catalogView() != cut || DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), runtime.Name, false).IsNil() {
		t.Fatal("header-only publication replaced the native cut or lost the independent field")
	}
	child := cut.descriptions.Load()
	target.collectStatistics()
	if db.catalogView() != cut || cut.descriptions.Load() != child {
		t.Fatal("statistics replaced a native or descriptive semantic cut")
	}
	owner.Rollback()
	if db.catalogView().exact["items"] != target || db.catalogView().exact["renamed"] != nil || DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("items"), false), runtime.Name, false).IsNil() {
		t.Fatal("real rollback lost the original namespace or independent runtime field")
	}
	observer.Rollback()
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionDirectoryBelongsToColdDatabaseMemoryOwner(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-directory-memory-owner", 1)
	db := target.schema
	transient := db.metadataMemoryBytes.Load()
	directoryBytes := db.schemaDescriptionDirectoryMemory()
	if directoryBytes == 0 {
		t.Fatal("actual database publication did not own its permanent description directory")
	}
	if !strings.Contains(db.PrintMemUsage(), fmt.Sprintf("Database metadata bytes = %d\n", transient+uint64(directoryBytes))) {
		t.Fatal("native database diagnostic omitted its actual directory owner")
	}
	owner := NewTxContext(TxACID)
	for range 8 {
		if schemaDescriptionColumn(t, owner, target, "id").IsNil() {
			t.Fatal("actual metadata reader lost its input")
		}
	}
	owner.Rollback()
	if db.metadataMemoryBytes.Load() != transient || db.schemaDescriptionDirectoryMemory() != directoryBytes {
		t.Fatal("getter/resource lifetime charged or retired the database-owned directory")
	}
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

// Actual accepted export can interleave with a legitimate canonical cache
// namespace publication before terminal cleanup clears the original creator.
type schemaDescriptionNamespaceDuringExport struct {
	PersistenceEngine
	database *database
	original *TxContext
	created  *table
	cache    *table
	observed bool
}

func (p *schemaDescriptionNamespaceDuringExport) WriteSchema(document []byte) {
	if p.original.State != TxCommitted || p.created.creator.Load() != p.original.transactionState {
		panic("description export fixture missed its actual accepted creator interval")
	}
	cache, created := CreateTable(nil, p.database.Name, ".grp:description-export-publication", Cache, false)
	p.cache = cache
	if !created || cache == nil || !cache.RuntimeOnly || cache.runtimeCacheDatabase != p.database || p.database.tables.Get(cache.Name) != cache {
		panic("description export fixture missed the real canonical cache constructor")
	}
	observer := NewTxContext(TxACID)
	defer observer.Rollback()
	value := DescribeColumn(DescribeTable(observer, p.database.Name, scm.NewString(p.created.rawVisibleName()), false), "id", false)
	if value.IsNil() || value.Slice()[1].IsNil() {
		panic("a real cache namespace publication hid already accepted CREATE")
	}
	p.observed = true
	panic(&PersistenceFailure{Backend: "test", Operation: "schema.write", Err: fmt.Errorf("description actual accepted export failure after cache publication")})
}

func TestSchemaDescriptionAcceptedCreatorSurvivesActualCachePublicationDuringExport(t *testing.T) {
	anchor, engine := createDurabilityTestTable(t, "description-creator-export-publication", 1)
	db := anchor.schema
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	created, ok := CreateTable(owner, db.Name, "accepted_created", Safe, false)
	if !ok || !created.CreateColumn(owner, "id", "INT", nil, nil) {
		t.Fatal("actual original CREATE failed")
	}
	if got := created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(9)}}, nil, scm.NewNil(), false, nil, owner); got != 1 {
		t.Fatal("actual original row was not staged")
	}
	probe := &schemaDescriptionNamespaceDuringExport{PersistenceEngine: engine, database: db, original: owner, created: created}
	t.Cleanup(func() {
		db.persistence = engine
		if cache := probe.cache; cache != nil {
			GlobalCache.retireTable(cache)
			deadline := time.Now().Add(2 * time.Second)
			for {
				GlobalCache.Remove(cache) // same actor acknowledgment follows cleanup
				if atomic.LoadInt64(&cache.cacheUsers) < 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Error("actual cache retirement did not drain before fixture cleanup")
					break
				}
			}
		}
	})
	db.persistence = probe
	err := owner.Commit()
	db.persistence = engine
	if err == nil || !strings.Contains(err.Error(), "actual accepted export failure") || !probe.observed || owner.State != TxCommitted || db.schemaRecoveryRequired.Load() {
		t.Fatalf("fixture missed actual known acceptance/export/cache publication: %v", err)
	}
	observer := NewTxContext(TxACID)
	defer observer.Rollback()
	if DescribeColumn(DescribeTable(observer, db.Name, scm.NewString("accepted_created"), false), "id", false).IsNil() {
		t.Fatal("known accepted CREATE disappeared after original terminal drain")
	}
	observer.Rollback()
	acidAbortCompletionRows(t, created, nil, []string{"id"}, [][]scm.Scmer{{scm.NewInt(9)}})
	acidAbortCompletionRows(t, anchor, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}

func TestSchemaDescriptionCapturedDataSurvivesAbortAndDropWithoutLiveAuthority(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-pure-captured-data", 1)
	db := target.schema
	target.CreateColumn(nil, "label", "VARCHAR", []int{27}, nil)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	column := target.Columns[len(target.Columns)-1]
	if !target.AlterColumnDeclaration(owner, "label", compatibleHeaderDeclaration(column, 70, true), columnDeclarationTestTuple(target.ShowColumn("label", false, owner))) {
		t.Fatal("real original header amendment failed")
	}
	captured := DescribeTable(owner, db.Name, scm.NewString("items"), false)
	owner.Rollback()
	if value := DescribeColumn(captured, "label", false); value.IsNil() || scm.Apply(value.Slice()[1], scm.NewString("Dimensions")).Slice()[0].Int() != 70 || !schemaDescriptionDataOnly(value) {
		t.Fatal("pure getter re-resolved an aborted capture as current metadata")
	}
	fresh := NewTxContext(TxACID)
	if schemaDescriptionWidth(t, fresh, target, "label") != 27 {
		t.Fatal("fresh effectful construction lost the actual restored header")
	}
	fresh.Rollback()
	const otherName = "description-foreign-native-input"
	CreateDatabase(otherName, false)
	foreign := NewTxContext(TxACID)
	failure := schemaDescriptionFailure(func() { DescribeTable(foreign, otherName, NewTableScmer(target), false) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "belongs to another database") || foreign.schemaLease(db) != nil || foreign.schemaLease(GetDatabase(otherName)) != nil {
		t.Fatalf("foreign native table input borrowed a namespace authority: %v", failure)
	}
	foreign.Rollback()
	DropDatabase(otherName, false)
	getter := scm.Globalenv.Vars["describe_column"]
	calls := 0
	callback := scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewNil() })
	for _, foreign := range []scm.Scmer{scm.NewBool(true), scm.NewString("not descriptive data"), NewTableScmer(target), scm.NewAny(owner), scm.NewAny(&struct{}{}), scm.NewSlice(nil), callback} {
		failure := schemaDescriptionFailure(func() { scm.Apply(getter, foreign, scm.NewString("label"), scm.NewBool(false)) })
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual descriptive data input") || calls != 0 {
			t.Fatalf("pure getter evaluated or accepted a foreign/malformed input: %v", failure)
		}
	}
	if _, err := captured.MarshalJSON(); err == nil {
		t.Fatal("captured lexical data became a persistent input recipe")
	}
	DropTable(nil, db.Name, "items", false)
	DropDatabase(db.Name, false)
	if databases.Get(db.Name) != nil {
		t.Fatal("actual database retirement failed")
	}
	// There is now NO installed namespace/backend input to consult. The
	// captured data contains neither a DB/Tx/table/lease nor an executable.
	for range 8 {
		value := scm.Apply(getter, scm.NewAny(captured), scm.NewString("label"), scm.NewBool(false))
		if value.IsNil() || value.Slice()[0].String() != "items" || scm.Apply(value.Slice()[1], scm.NewString("Dimensions")).Slice()[0].Int() != 70 || !schemaDescriptionDataOnly(value) {
			t.Fatal("pure captured getter depended on a live namespace/backend")
		}
	}
	current := NewTxContext(TxACID)
	defer current.Rollback()
	if DescribeTable(current, db.Name, scm.NewString("items"), false) != nil {
		t.Fatal("fresh constructor granted the former generation after DROP")
	}
	if failure := schemaDescriptionFailure(func() { DescribeTable(current, db.Name, scm.NewAny(captured), false) }); failure == nil {
		t.Fatal("pure captured data became an actual native table input")
	}
}
