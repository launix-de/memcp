/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func compatibleHeaderDeclaration(c *column, width int64, nullable bool) scm.Scmer {
	return scm.NewSlice([]scm.Scmer{scm.NewString(c.Typ), scm.NewSlice([]scm.Scmer{scm.NewInt(width)}), scm.NewBool(nullable), scm.NewString(c.Collation)})
}

func TestRawCompatibleColumnHeaderRetainsOldWriterAndImmutableDeclaration(t *testing.T) {
	tbl, persistence := createDurabilityTestTable(t, "trawcompatibleheader", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{1}, nil)
	old := tbl.columnDeclarations()[2]
	lease, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if got := tbl.AlterColumn(nil, "label", "comment", scm.NewString("retained")); !got.IsBool() || !got.Bool() {
		t.Fatalf("COMMENT result = %v", got)
	}
	before := tbl.ShowColumn("label", false, nil)
	if !tbl.AlterColumnDeclaration(nil, "label", compatibleHeaderDeclaration(old, 20, true), columnDeclarationTestTuple(before)) {
		t.Fatal("compatible declaration refused the admitted raw writer")
	}
	if old.Typdimensions[0] != 1 || old.Comment != "" || old.sanitizer(scm.NewString("long")).String() != "l" {
		t.Fatal("ALTER mutated the earlier writer's immutable declaration")
	}
	if owner := &tbl.writeAdmission; owner.declaration != nil || owner.writers[nil].leases != 1 {
		t.Fatal("header publication retired or replaced the admitted native writer")
	}
	tbl.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("after"), scm.NewString("long")}}, nil, scm.NewNil(), false, nil)
	retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001", 2: "after"})
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	assertPublished := func(current *table) {
		column := current.ShowColumn("label", false, nil)
		if showColumnProperty(column, "Dimensions").Slice()[0].Int() != 20 || showColumnProperty(column, "Comment").String() != "retained" {
			t.Fatal("compatible header declaration was not persisted completely")
		}
		retirementAssertRows(t, current, nil, map[int64]string{1: "row-00000001", 2: "after"})
	}
	assertPublished(tbl)
	assertPublished(compatibleHeaderReload(t, tbl.schema, persistence))
}

func TestCompatibleHeaderCannotAuthorizeStrongInputOrExplicitTransaction(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trawcompatibleguard", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
	lease, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	schemaMutation(nil, []*table{tbl}, schemaMutationCompatibleHeader, func(tx *TxContext) bool {
		if tx.ownsSchemaNativeInput(tbl) || tx.publicColumnMutationAllowed(tbl) {
			t.Fatal("compatible header acquired checked row authority")
		}
		var failure any
		func() { defer func() { failure = recover() }(); tx.claimSchemaNativeInput(tbl) }()
		if failure == nil || tx.ownsSchemaNativeInput(tbl) {
			t.Fatal("strong input borrowed the compatible-header lease")
		}
		return true
	})
	for _, operation := range []string{"explicit", "default", "not-null", "validated"} {
		t.Run(operation, func(t *testing.T) {
			before := tbl.showColumnsSnapshot.Load()
			var failure any
			func() {
				defer func() { failure = recover() }()
				switch operation {
				case "explicit":
					tx := NewTxContext(TxACID)
					defer tx.Rollback()
					decl := tbl.columnDeclarations()[2]
					tbl.AlterColumnDeclaration(tx, "label", compatibleHeaderDeclaration(decl, 10, true), columnDeclarationTestTuple(tbl.ShowColumn("label", false, nil)))
				case "default":
					tbl.AlterColumn(nil, "label", "default", scm.NewString("new"))
				case "not-null":
					decl := tbl.columnDeclarations()[2]
					tbl.AlterColumnDeclaration(nil, "label", compatibleHeaderDeclaration(decl, 3, false), columnDeclarationTestTuple(tbl.ShowColumn("label", false, nil)))
				case "validated":
					decl := tbl.columnDeclarations()[2]
					(*TxContext)(nil).alterPublicStoredColumn(tbl, "label", "validated_declaration", scm.NewSlice([]scm.Scmer{compatibleHeaderDeclaration(decl, 2, true), columnDeclarationTestTuple(tbl.ShowColumn("label", false, nil))}))
				}
			}()
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "active table writer") {
				t.Fatalf("strong profile bypassed the retained raw writer: %v", failure)
			}
			if tbl.showColumnsSnapshot.Load() != before {
				t.Fatal("refused strong input changed the immutable declaration packet")
			}
			retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestCompatibleHeaderRollbackDoesNotRewindAdmittedRawPackedCoordinates(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trawcompatibleundo", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
	old := tbl.columnNamesSnapshot.Load()
	lease, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	var failure any
	func() {
		defer func() { failure = recover() }()
		schemaMutation(nil, []*table{tbl}, schemaMutationCompatibleHeader, func(tx *TxContext) bool {
			if !tx.schemas.undo[len(tx.schemas.undo)-1].table.visibleIn(tx, tbl.schema.catalogView().version) {
				t.Fatal("header journal lost its real original endpoint")
			}
			// This is the actual already-admitted native shard writer. It does
			// not acquire a new table writer after the header declaration began.
			tbl.ActiveShards()[0].Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("raw"), scm.NewString("new")}}, false, old, nil, false, nil, nil)
			panic("injected metadata publication failure")
		})
	}()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "injected metadata publication failure") {
		t.Fatalf("metadata failure was not preserved: %v", failure)
	}
	retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001", 2: "raw"})
	values := ordinaryNativeResultRows(tbl, nil, []string{"id", "label"})
	found := false
	for _, row := range values {
		if row[0].Int() == 2 {
			found = row[1].IsString() && row[1].String() == "new"
		}
	}
	if !found || showColumnProperty(tbl.ShowColumn("label", false, nil), "Dimensions").Slice()[0].Int() != 3 {
		t.Fatal("metadata rollback rewound the raw row's new packed field or changed its declaration")
	}
}

func TestRawCompatibleHeaderClassifierDoesNotAdmitOtherAlterEffects(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "trawcompatibleprofiles", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
	current := tbl.columnDeclarations()[2]
	before := compatibleHeaderDeclaration(current, 3, true)
	widen := scm.NewSlice([]scm.Scmer{compatibleHeaderDeclaration(current, 20, true), before})
	if !rawCompatibleColumnHeader(tbl, "label", "comment", scm.NewString("only metadata")) || !rawCompatibleColumnHeader(tbl, "label", "declaration", widen) {
		t.Fatal("proved implicit header effects were not recognized")
	}
	for _, operation := range []string{"dimensions", "type", "null", "collation", "default", "default_expression", "default_declaration", "drop_default", "properties", "drop_property", "claim_property", "auto_increment", "temp", "update", "validated_declaration", "comparison_declaration"} {
		if rawCompatibleColumnHeader(tbl, "label", operation, widen) {
			t.Fatalf("unproved %s effect acquired header-only admission", operation)
		}
	}
	for _, after := range []scm.Scmer{compatibleHeaderDeclaration(current, 2, true), compatibleHeaderDeclaration(current, 3, false)} {
		if rawCompatibleColumnHeader(tbl, "label", "declaration", scm.NewSlice([]scm.Scmer{after, before})) {
			t.Fatal("narrowing or historical NULL validation acquired header-only admission")
		}
	}
	if showColumnProperty(tbl.ShowColumn("label", false, nil), "Dimensions").Slice()[0].Int() != 3 {
		t.Fatal("pure profile selection mutated the declaration")
	}
	retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001"})
}

// The cold load uses the actual registered checkpoint owner. A private clone is
// intentionally not an authority to initialize the canonical tenant catalog.
func compatibleHeaderReload(t *testing.T, original *database, persistence PersistenceEngine) *table {
	t.Helper()
	cold := newDatabase()
	cold.Name, cold.persistence, cold.srState = original.Name, persistence, COLD
	previous := databases.Set(original.Name, cold)
	t.Cleanup(func() {
		cold.closeTransactionLog()
		databases.Set(original.Name, previous)
		publishCatalogShards(original.Name, &original.catalog.live)
	})
	cold.ensureLoaded()
	result := cold.GetTable("items")
	if result == nil {
		t.Fatal("accepted checkpoint lost the original table")
	}
	return result
}

func compatibleHeaderFailure(action func()) (failure any) {
	defer func() { failure = recover() }()
	action()
	return nil
}

// The hook executes at the actual COLUMN row's first WAL mutation, after the
// new header is published but BEFORE its mutation frame/decision is accepted.
// Commit faults follow the real shard-local or database decision log, whichever
// SyncTouchedShards selects. No runtime flag is fabricated by these controls.
type compatibleHeaderWALProbe struct {
	hook       func()
	mode       string
	columnSeen bool
	commitSeen bool
	faultSeen  bool
}
type compatibleHeaderWAL struct {
	PersistenceLogfile
	probe  *compatibleHeaderWALProbe
	column bool
}

func (log *compatibleHeaderWAL) Write(entry any) {
	_, commit := entry.(LogEntryCommit)
	if log.column && !commit && !log.probe.columnSeen {
		log.probe.columnSeen = true
		log.probe.hook()
		if log.probe.mode == "abort" {
			log.probe.faultSeen = true
			panic(&PersistenceFailure{Backend: "test", Operation: "column.wal.write", Err: fmt.Errorf("injected COLUMN row write failure")})
		}
	}
	log.PersistenceLogfile.Write(entry)
	if commit {
		log.probe.commitSeen = true
	}
}
func (log *compatibleHeaderWAL) Flush(durable bool) {
	if log.probe.mode == "unknown" && log.probe.commitSeen && !log.probe.faultSeen {
		log.probe.faultSeen = true
		panic(&PersistenceFailure{Backend: "test", Operation: "decision.flush", Err: fmt.Errorf("injected accepted decision flush failure")})
	}
	log.PersistenceLogfile.Flush(durable)
}

// Export failure is AFTER the actual native row decision. It must not be
// confused with the uncertain authority flush or cause accepted header undo.
type compatibleHeaderCheckpointFailure struct {
	PersistenceEngine
	probe *compatibleHeaderWALProbe
}

func (p *compatibleHeaderCheckpointFailure) WriteSchema(schema []byte) {
	p.probe.faultSeen = true
	panic(&PersistenceFailure{Backend: "test", Operation: "schema.write", Err: fmt.Errorf("injected accepted checkpoint export failure")})
}

func compatibleHeaderInstallWALProbe(t *testing.T, db *database, probe *compatibleHeaderWALProbe) func() {
	t.Helper()
	type originalLog struct {
		shard *storageShard
		log   PersistenceLogfile
	}
	var originals []originalLog
	for relation, shard := range db.catalog.live {
		if shard == nil {
			continue
		}
		shard.ensureMutationLog()
		if shard.logfile == nil {
			t.Fatal("actual catalog shard has no mutation WAL")
		}
		originals = append(originals, originalLog{shard, shard.logfile})
		shard.logfile = &compatibleHeaderWAL{shard.logfile, probe, catalogRelationID(relation) == catalogColumns}
	}
	db.initializeTransactionLog()
	oldDecision := db.transactionLog
	db.transactionLog = &compatibleHeaderWAL{oldDecision, probe, false}
	return func() {
		db.transactionLog = oldDecision
		for _, original := range originals {
			original.shard.logfile = original.log
		}
	}
}

func TestCompatibleHeaderPendingWidenUsesAcceptedRawValidationAcrossRealWALDecisions(t *testing.T) {
	for _, mode := range []string{"abort", "unknown", "accepted", "checkpoint"} {
		t.Run(mode, func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "tcompatible-wal-"+mode, 0)
			tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, []scm.Scmer{scm.NewString("null"), scm.NewBool(false)})
			tbl.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewString("old")}}, nil, scm.NewNil(), false, nil)
			accepted := tbl.columnNamesSnapshot.Load()
			raw, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			probe := &compatibleHeaderWALProbe{mode: mode}
			var pending *tableWriteLease
			probe.hook = func() {
				tbl.writeAdmission.mu.Lock()
				pending = tbl.writeAdmission.compatibleInput
				tbl.writeAdmission.mu.Unlock()
				if pending == nil || pending.headerInput != accepted {
					t.Fatal("pending declaration lost the actual borrowed input receipt")
				}
				if tbl.columnNamesSnapshot.Load() == accepted || tbl.columnDeclarations()[2].Typdimensions[0] != 20 || !tbl.columnDeclarations()[2].AllowNull {
					t.Fatal("fault did not observe the genuinely published widening and NULL loosening")
				}
				if tbl.rawInsertColumnNames() != accepted {
					t.Fatal("already admitted raw setup did not borrow the accepted predecessor")
				}
				// The unprepared shard API must still run sanitization and BEFORE/final
				// preparation. Supplying validatedSchema would hide precisely this gate.
				shard := tbl.ActiveShards()[0]
				shard.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("raw"), scm.NewString("abcdef")}}, false, nil, nil, false, nil, nil)
				for _, values := range []struct {
					cols []string
					row  []scm.Scmer
				}{
					{[]string{"id", "payload", "label"}, []scm.Scmer{scm.NewInt(3), scm.NewString("null"), scm.NewNil()}},
					{[]string{"id", "payload"}, []scm.Scmer{scm.NewInt(4), scm.NewString("missing")}},
				} {
					if failure := compatibleHeaderFailure(func() { shard.Insert(values.cols, [][]scm.Scmer{values.row}, false, nil, nil, false, nil, nil) }); failure == nil || !strings.Contains(fmt.Sprint(failure), "cannot be NULL") {
						t.Fatalf("pending NULL loosening bypassed accepted required input: %v", failure)
					}
				}
			}
			restore := compatibleHeaderInstallWALProbe(t, tbl.schema, probe)
			defer restore()
			originalPersistence := tbl.schema.persistence
			defer func() { tbl.schema.persistence = originalPersistence }()
			if mode == "checkpoint" {
				tbl.schema.persistence = &compatibleHeaderCheckpointFailure{originalPersistence, probe}
			}
			failure := compatibleHeaderFailure(func() {
				old := tbl.columnDeclarations()[2]
				if !tbl.AlterColumnDeclaration(nil, "label", compatibleHeaderDeclaration(old, 20, true), columnDeclarationTestTuple(tbl.ShowColumn("label", false, nil))) {
					t.Fatal("widening was not applied")
				}
			})
			tbl.schema.persistence = originalPersistence
			restore()
			if !probe.columnSeen || ((mode == "abort" || mode == "unknown" || mode == "checkpoint") && (!probe.faultSeen || failure == nil)) || mode == "accepted" && failure != nil {
				t.Fatalf("actual WAL owner was not exercised: column=%t commit=%t fault=%t failure=%v", probe.columnSeen, probe.commitSeen, probe.faultSeen, failure)
			}
			if mode == "abort" && probe.commitSeen {
				t.Fatal("definite-abort injection followed an accepted decision")
			}
			if mode != "abort" && !probe.commitSeen {
				t.Fatal("accepted/unknown control did not reach the actual commit marker")
			}
			if tbl.writeAdmission.compatibleInput != nil || tbl.writeAdmission.declaration != nil {
				t.Fatal("terminal declaration retained its borrowed input")
			}
			if pending == nil || pending.headerInput != nil || pending.owner != nil {
				t.Fatal("closed declaration retained its borrowed header receipt")
			}
			if accepted.declarations[2].Typdimensions[0] != 3 || accepted.declarations[2].AllowNull {
				t.Fatal("terminal detachment mutated an already borrowed immutable input")
			}
			retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001", 2: "raw"})
			rows := ordinaryNativeResultRows(tbl, nil, []string{"id", "payload", "label"})
			if len(rows) != 2 {
				t.Fatalf("raw append/failed NULL input changed cardinality: %v", rows)
			}
			for _, row := range rows {
				switch row[0].Int() {
				case 1:
					if row[1].String() != "row-00000001" || row[2].String() != "old" {
						t.Fatalf("original row changed: %v", row)
					}
				case 2:
					if row[1].String() != "raw" || row[2].String() != "abc" {
						t.Fatalf("raw row bypassed predecessor sanitizer: %v", row)
					}
				default:
					t.Fatalf("refused NULL/missing row was published: %v", row)
				}
			}
			current := tbl.columnDeclarations()[2]
			if mode == "abort" {
				if current.Typdimensions[0] != 3 || current.AllowNull || tbl.schema.schemaRecoveryRequired.Load() {
					t.Fatal("definite abort did not restore the accepted schema")
				}
				tbl.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("after"), scm.NewString("abcdef")}}, nil, scm.NewNil(), false, nil)
			} else if mode == "accepted" || mode == "checkpoint" {
				if current.Typdimensions[0] != 20 || !current.AllowNull || tbl.schema.schemaRecoveryRequired.Load() {
					t.Fatal("accepted declaration was rolled back or fenced")
				}
				tbl.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("after"), scm.NewString("abcdef")}}, nil, scm.NewNil(), false, nil)
			} else {
				if current.Typdimensions[0] != 20 || !current.AllowNull || !tbl.schema.schemaRecoveryRequired.Load() || !commitOutcomeUnknown(failure.(error)) {
					t.Fatal("uncertain decision lost its actual committed/recovery state")
				}
				for _, action := range []func(){
					func() {
						tbl.Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(5), scm.NewString("after"), scm.NewString("abcdef")}}, nil, scm.NewNil(), false, nil)
					},
					func() {
						tbl.ActiveShards()[0].Insert([]string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(6), scm.NewString("low"), scm.NewString("abcdef")}}, false, nil, nil, false, nil, nil)
					},
					func() { tbl.AlterColumn(nil, "label", "comment", scm.NewString("must refuse second declaration")) },
				} {
					if failed := compatibleHeaderFailure(action); failed == nil || !strings.Contains(fmt.Sprint(failed), "schema checkpoint requires recovery") {
						t.Fatalf("uncertain original schema admitted a new raw input/declaration: %v", failed)
					}
				}
				if tbl.writeAdmission.compatibleInput != nil || len(ordinaryNativeResultRows(tbl, nil, []string{"id", "payload", "label"})) != 2 {
					t.Fatal("refused retry published a new borrowed input or row")
				}
			}
			if mode != "unknown" {
				retirementAssertRows(t, tbl, nil, map[int64]string{1: "row-00000001", 2: "raw", 5: "after"})
				rows = ordinaryNativeResultRows(tbl, nil, []string{"id", "label"})
				if len(rows) != 3 {
					t.Fatal("post-decision raw row missing")
				}
				found := false
				for _, row := range rows {
					if row[0].Int() == 5 {
						found = true
						expected := "abcdef"
						if mode == "abort" {
							expected = "abc"
						}
						if row[1].String() != expected {
							t.Fatal("post-decision raw input used the wrong declaration")
						}
					}
				}
				if !found {
					t.Fatal("post-decision original row identity missing")
				}
			}
		})
	}
}

func TestCompatibleHeaderNilMutatingCallbackAdmissionIsAtomicAndDrains(t *testing.T) {
	for _, cols := range [][]string{{"$update"}, {"$increment:value"}, {"$set:value"}} {
		t.Run(cols[0], func(t *testing.T) {
			tbl, _ := createDurabilityTestTable(t, "tcompatiblecallbacks", 1)
			tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
			if !collisionMutates(cols) {
				t.Fatal("actual collision mutator did not select callback admission")
			}
			plain, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
			if err != nil {
				t.Fatal(err)
			}
			defer plain.Close()
			release := tbl.admitNativeMutationCallbacks(nil)
			var failure any
			func() {
				defer release()
				failure = compatibleHeaderFailure(func() { tbl.AlterColumn(nil, "label", "comment", scm.NewString("blocked")) })
			}()
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "active table writer") {
				t.Fatalf("live nil mutator borrowed a compatible declaration: %v", failure)
			}
			if capability := tbl.writeAdmission.writers[nil]; capability.leases != 1 || !capability.unframedCallbacks {
				t.Fatal("callback exclusion did not remain monotone in its actual shared nil writer entry")
			}
			if failure := compatibleHeaderFailure(func() { tbl.AlterColumn(nil, "label", "comment", scm.NewString("still blocked")) }); failure == nil || !strings.Contains(fmt.Sprint(failure), "active table writer") {
				t.Fatalf("callback entry lost exclusion before the original nil group drained: %v", failure)
			}
			plain.Close()
			if len(tbl.writeAdmission.writers) != 0 {
				t.Fatal("actual nil writer group did not drain")
			}
			if !tbl.AlterColumn(nil, "label", "comment", scm.NewString("after")).Bool() {
				t.Fatal("drained nil callback retained exclusion")
			}
			if _, err := tbl.writeAdmission.admit(context.Background(), nil, tableUnframedCallbackAdmission, false, tbl); err == nil {
				t.Fatal("new synchronous nil profile weakened original unframed callback authority")
			}
			explicit := NewTxContext(TxACID)
			defer explicit.Rollback()
			if lease, err := tbl.writeAdmission.admit(context.Background(), explicit.transactionState, tableNilMutationCallbackAdmission, false, tbl); err == nil {
				lease.Close()
				t.Fatal("nil-only callback role admitted explicit T")
			}
		})
	}
	if collisionMutates([]string{"value"}) {
		t.Fatal("ordinary collision reads minted mutation capability")
	}
}

// Session completion runs after the definition writer is released, before
// ordinary resource cleanup. Exercise the successor in that precise interval.
func TestCompatibleHeaderSuccessorBeforeResourceCleanup(t *testing.T) {
	tbl, _ := createDurabilityTestTable(t, "tcompatiblehandoff", 1)
	tbl.CreateColumn(nil, "label", "VARCHAR", []int{3}, nil)
	raw, err := tbl.writeAdmission.admit(context.Background(), nil, tableRowWriteAdmission, false, tbl)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()

	completed := false
	schemaAutocommit(func(tx *TxContext) {
		schemaMutation(tx, []*table{tbl}, schemaMutationCompatibleHeader, func(binding *TxContext) bool {
			if tbl.writeAdmission.declaration != binding.transactionState || tbl.writeAdmission.compatibleInput == nil {
				t.Fatal("first writer did not retain the compatible input")
			}
			return true
		})
		tx.Session = scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if len(args) == 2 && args[0].String() == "transaction" && args[1].IsNil() {
				completed = true
				tbl.AlterColumn(nil, "label", "comment", scm.NewString("successor"))
			}
			return scm.NewNil()
		})
	})
	if !completed || showColumnProperty(tbl.ShowColumn("label", false, nil), "Comment").String() != "successor" {
		t.Fatal("successor did not publish at session completion")
	}
	if tbl.writeAdmission.declaration != nil || tbl.writeAdmission.compatibleInput != nil || tbl.writeAdmission.writers[nil].leases != 1 {
		t.Fatal("header handoff lost the raw writer or retained declaration ownership")
	}
}
