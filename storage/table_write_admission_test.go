/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

// Observing Done proves entry into the native admission select, without a
// scheduling delay, polling loop or production test hook.
type statementAdmissionContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (ctx *statementAdmissionContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func statementAdmissionTransaction(implicit bool) *TxContext {
	tx := NewTxContext(TxACID)
	tx.Session = scm.NewSession()
	scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
	tx.autoCommit = implicit
	return tx
}

func rollbackStatementAdmissionTransaction(tx *TxContext) {
	tx.mu.Lock()
	rollback := tx.State == TxActive && !tx.decisionStarted
	tx.mu.Unlock()
	if rollback {
		tx.Rollback()
	}
}

func statementAdmissionFixture(t *testing.T) (*table, *atomic.Int64) {
	t.Helper()
	cleanup := setupGCTest(t)
	t.Cleanup(cleanup)
	CreateDatabase("gcdb", false)
	tbl, _ := CreateTable(nil, "gcdb", "statement_admission", Memory, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "value", "INT", nil, nil)
	tbl.Insert([]string{"id", "value"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)}, {scm.NewInt(2), scm.NewInt(20)},
	}, nil, scm.NewNil(), false, nil)
	observed := new(atomic.Int64)
	language := "statement-admission-test"
	env := &scm.Env{Outer: &scm.Globalenv, Vars: scm.Vars{
		scm.Symbol("observed"): scm.NewFunc(func(...scm.Scmer) scm.Scmer {
			observed.Add(1)
			return scm.NewNil()
		}),
	}}
	registerTriggerLanguage(language, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
		return scm.Eval(scm.Read(t.Name(), "(lambda (old new session tx) (observed))", false), env)
	}), false, false, true)
	t.Cleanup(func() {
		triggerLanguageCompilers.Lock()
		delete(triggerLanguageCompilers.byName, language)
		triggerLanguageCompilers.Unlock()
	})
	declaration := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(declaration)
	createStatementTrigger(tbl, "statement_admission_update", AfterStatement, language,
		"observe completed update", []string{"update"}, false, false, declaration)
	if err := declaration.Commit(); err != nil {
		t.Fatal(err)
	}
	return tbl, observed
}

func statementAdmissionUpdate(tbl *table, tx *TxContext, id, value int64) scm.Scmer {
	return withTableMutation([]*table{tbl}, nativeMutationDescriptor{
		event: nativeMutationUpdate, columns: []string{"value"},
	}, tx, tx.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		binding := scmerToTxContext(args[0])
		return tbl.scan(binding, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil,
			[]string{"id"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				return scm.NewBool(args[0].Int() == id)
			}), []string{"$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				scm.Apply(args[1], scm.NewSlice([]scm.Scmer{scm.NewString("value"), scm.NewInt(value)}))
				return scm.NewInt(args[0].Int() + 1)
			}), scm.NewInt(0), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				return scm.NewInt(args[0].Int() + args[1].Int())
			}), false)
	}))
}

func assertStatementAdmissionRows(t *testing.T, tbl *table, tx *TxContext, first, second int64) {
	t.Helper()
	var mu sync.Mutex
	rows := make(map[int64]int64)
	tbl.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }),
		[]string{"id", "value"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			defer mu.Unlock()
			if _, exists := rows[args[1].Int()]; exists {
				t.Error("duplicate visible row")
			}
			rows[args[1].Int()] = args[2].Int()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	if len(rows) != 2 || rows[1] != first || rows[2] != second {
		t.Fatalf("full visible rows = %v; want {1:%d, 2:%d}", rows, first, second)
	}
}

func TestImplicitStatementWaitsBeforeItsWriterLease(t *testing.T) {
	for _, cancelWait := range []bool{false, true} {
		name := "release"
		if cancelWait {
			name = "cancel"
		}
		t.Run(name, func(t *testing.T) {
			tbl, observed := statementAdmissionFixture(t)
			writer := statementAdmissionTransaction(false)
			if count := statementAdmissionUpdate(tbl, writer, 2, 21).Int(); count != 1 {
				t.Fatalf("original update affected %d rows", count)
			}
			owner := &tbl.writeAdmission
			owner.mu.Lock()
			retained := owner.statement == nil && owner.writers[writer.transactionState].leases > 0
			owner.mu.Unlock()
			if !retained || writer.State != TxActive || observed.Load() != 1 {
				writer.Rollback()
				t.Fatal("original producer did not drain while retaining its original writer")
			}
			assertStatementAdmissionRows(t, tbl, writer, 10, 21)
			waiter := statementAdmissionTransaction(true)
			ctx, cancel := context.WithCancel(context.Background())
			probe := &statementAdmissionContext{Context: ctx, waiting: make(chan struct{})}
			waiter.invocationContext = probe
			result, done := make(chan any, 1), make(chan struct{})
			go func() {
				defer close(done)
				var failure any
				func() {
					defer func() { failure = recover() }()
					if count := statementAdmissionUpdate(tbl, waiter, 1, 11).Int(); count != 1 {
						panic("implicit update did not affect exactly one row")
					}
					if err := waiter.Commit(); err != nil {
						panic(err)
					}
				}()
				result <- failure
			}()
			defer func() {
				cancel()
				rollbackStatementAdmissionTransaction(writer)
				select {
				case <-done:
					rollbackStatementAdmissionTransaction(waiter)
				case <-time.After(5 * time.Second):
					t.Error("native waiter did not drain after cancellation")
				}
			}()
			select {
			case failure := <-result:
				t.Fatalf("implicit statement returned before original writer release: %v", failure)
			case <-probe.waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("implicit statement never entered native admission wait")
			}
			owner.mu.Lock()
			cleanWait := owner.changed != nil && owner.statement == nil &&
				owner.writers[waiter.transactionState].leases == 0 && len(owner.writers) == 1
			owner.mu.Unlock()
			if !cleanWait || observed.Load() != 1 {
				t.Fatal("waiting statement retained a raw writer or produced trigger effects")
			}
			if cancelWait {
				cancel()
			} else {
				writer.Rollback()
			}
			select {
			case failure := <-result:
				if cancelWait {
					err, ok := failure.(error)
					if !ok || !errors.Is(err, context.Canceled) {
						t.Fatalf("cancelled admission returned %v", failure)
					}
					owner.mu.Lock()
					absent := owner.writers[waiter.transactionState].leases == 0 && owner.statement == nil
					owner.mu.Unlock()
					if !absent || observed.Load() != 1 {
						t.Fatal("cancelled admission left a writer or trigger effects")
					}
					assertStatementAdmissionRows(t, tbl, writer, 10, 21)
					writer.Rollback()
					assertStatementAdmissionRows(t, tbl, nil, 10, 20)
				} else {
					if failure != nil {
						t.Fatalf("released admission failed: %v", failure)
					}
					if observed.Load() != 2 {
						t.Fatalf("completed statement triggers = %d; want 2", observed.Load())
					}
					assertStatementAdmissionRows(t, tbl, nil, 11, 20)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("native admission did not finish after release/cancellation")
			}
		})
	}
}

func TestOriginalStatementWriterUpgradeStillFailsWithoutWaiting(t *testing.T) {
	tbl, observed := statementAdmissionFixture(t)
	writer := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(writer)
	statementAdmissionUpdate(tbl, writer, 2, 21)
	original := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(original)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	probe := &statementAdmissionContext{Context: ctx, waiting: make(chan struct{})}
	original.invocationContext = probe
	var failure any
	func() {
		defer func() { failure = recover() }()
		statementAdmissionUpdate(tbl, original, 1, 11)
	}()
	if !strings.Contains(fmt.Sprint(failure), "native statement conflicts with an active table writer") {
		t.Fatalf("foreign original writer returned %v; want the existing exclusive-upgrade rejection", failure)
	}
	select {
	case <-probe.waiting:
		t.Fatal("original transaction waited while retaining its own writer")
	default:
	}
	if observed.Load() != 1 {
		t.Fatal("failed original upgrade ran its statement trigger")
	}
	assertStatementAdmissionRows(t, tbl, original, 10, 20)
	assertStatementAdmissionRows(t, tbl, writer, 10, 21)
}

func TestOrdinaryImplicitCursorStabilityWritersRemainParallel(t *testing.T) {
	cleanup := setupGCTest(t)
	defer cleanup()
	CreateDatabase("gcdb", false)
	tbl, _ := CreateTable(nil, "gcdb", "ordinary_admission", Memory, false)
	first, second := NewTxContext(TxCursorStability), NewTxContext(TxCursorStability)
	for _, tx := range []*TxContext{first, second} {
		tx.Session = scm.NewSession()
		tx.autoCommit = true
		defer rollbackStatementAdmissionTransaction(tx)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		probe := &statementAdmissionContext{Context: ctx, waiting: make(chan struct{})}
		tx.invocationContext = probe
		if tx.canWaitForImplicitStatement(tbl) {
			t.Fatal("ordinary CS writer selected the exclusive implicit profile")
		}
		withTableMutation([]*table{tbl}, nativeMutationDescriptor{event: nativeMutationUpdate},
			tx, tx.Session, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }))
		select {
		case <-probe.waiting:
			t.Fatal("ordinary CS writer waited on another ordinary writer")
		default:
		}
	}
	owner := &tbl.writeAdmission
	owner.mu.Lock()
	parallel := len(owner.writers) == 2 && owner.statement == nil &&
		!owner.writers[first.transactionState].implicitStatement && !owner.writers[second.transactionState].implicitStatement
	owner.mu.Unlock()
	if !parallel {
		t.Fatal("ordinary CS writers lost their shared admission")
	}
}

func TestRetainedMutationProfilesRejectForeignStatementUpgrade(t *testing.T) {
	for _, profile := range []string{"dirty-implicit", "retained-callbacks", "multiple-targets", "child"} {
		t.Run(profile, func(t *testing.T) {
			tbl, observed := statementAdmissionFixture(t)
			other, _ := CreateTable(nil, "gcdb", "statement_admission_other", Memory, false)
			other.CreateColumn(nil, "id", "INT", nil, nil)
			other.CreateColumn(nil, "value", "INT", nil, nil)
			other.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(10)},
				{scm.NewInt(2), scm.NewInt(20)}}, nil, scm.NewNil(), false, nil)
			writer := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(writer)
			statementAdmissionUpdate(tbl, writer, 2, 21)
			original := statementAdmissionTransaction(true)
			ctx, cancel := context.WithCancel(context.Background())
			original.invocationContext = ctx
			defer cancel()
			switch profile {
			case "dirty-implicit":
				statementAdmissionUpdate(other, original, 1, 12)
			case "retained-callbacks":
				release := tbl.admitNativeMutationCallbacks(original)
				defer release()
			}
			result, done := make(chan any, 1), make(chan struct{})
			go func() {
				defer close(done)
				var failure any
				func() {
					defer func() { failure = recover() }()
					switch profile {
					case "multiple-targets":
						withTableMutation([]*table{tbl, other}, nativeMutationDescriptor{event: nativeMutationUpdate},
							original, original.Session, scm.NewFunc(func(...scm.Scmer) scm.Scmer {
								panic("conflicting multi-target producer unexpectedly ran")
							}))
					case "child":
						withTableMutation([]*table{other}, nativeMutationDescriptor{event: nativeMutationUpdate},
							original, original.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
								return statementAdmissionUpdate(tbl, scmerToTxContext(args[0]), 1, 11)
							}))
					default:
						statementAdmissionUpdate(tbl, original, 1, 11)
					}
				}()
				result <- failure
			}()
			defer func() {
				cancel()
				select {
				case <-done:
					rollbackStatementAdmissionTransaction(original)
				case <-time.After(5 * time.Second):
					t.Error("rejected producer did not drain after cancellation")
				}
			}()
			select {
			case failure := <-result:
				if !strings.Contains(fmt.Sprint(failure), "native statement conflicts with an active table writer") {
					t.Fatalf("%s returned %v; want the existing foreign-writer rejection", profile, failure)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("retained/multi-target/child profile waited for a foreign original writer")
			}
			if observed.Load() != 1 {
				t.Fatal("rejected producer ran a statement trigger")
			}
			assertStatementAdmissionRows(t, tbl, original, 10, 20)
			assertStatementAdmissionRows(t, tbl, writer, 10, 21)
			if profile == "dirty-implicit" {
				assertStatementAdmissionRows(t, other, original, 12, 20)
			}
			original.Rollback()
			assertStatementAdmissionRows(t, other, nil, 10, 20)
		})
	}
}

func TestImplicitStatementClaimExcludesNewForeignRawWriter(t *testing.T) {
	owner := new(tableWriteAdmission)
	first, second := statementAdmissionTransaction(true), statementAdmissionTransaction(true)
	defer rollbackStatementAdmissionTransaction(first)
	defer rollbackStatementAdmissionTransaction(second)
	claim, err := owner.admit(context.Background(), first.transactionState, tableImplicitStatementWriteAdmission, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := &statementAdmissionContext{Context: ctx, waiting: make(chan struct{})}
	type outcome struct {
		lease *tableWriteLease
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		lease, err := owner.admit(probe, second.transactionState, tableRowWriteAdmission, true, nil)
		result <- outcome{lease, err}
	}()
	defer func() {
		cancel()
		_ = claim.Close()
		select {
		case value := <-result:
			if value.lease != nil {
				_ = value.lease.Close()
			}
		case <-time.After(5 * time.Second):
			t.Error("foreign raw admission did not drain")
		}
	}()
	select {
	case value := <-result:
		result <- value
		t.Fatalf("raw writer overtook the implicit statement claim: %v", value.err)
	case <-probe.waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("raw writer did not enter the native wait")
	}
	owner.mu.Lock()
	exclusive := len(owner.writers) == 1 && owner.writers[first.transactionState].implicitStatement
	owner.mu.Unlock()
	if !exclusive {
		t.Fatal("implicit statement claim did not exclude the new raw writer")
	}
	_ = claim.Close()
	select {
	case value := <-result:
		if value.err != nil || value.lease == nil {
			result <- value
			t.Fatalf("released raw writer returned %v", value.err)
		}
		result <- value // The single cleanup owner closes the acquired lease.
	case <-time.After(5 * time.Second):
		t.Fatal("raw writer did not resume after the claim was released")
	}
}

// The schema writer proof is specific to the native table's database and its
// exact admission object. A writer in another database cannot authorize a
// declaration over retained row work.
func TestValidatedDeclarationBorrowsOnlyItsTargetSchemaWriter(t *testing.T) {
	for _, profile := range []string{"matching", "other-database", "other-admission", "missing-target", "retained-callback"} {
		t.Run(profile, func(t *testing.T) {
			db, otherDB := new(database), new(database)
			target := &table{schema: db}
			other := &table{schema: db}
			state := new(transactionState)
			leaseDB := db
			if profile == "other-database" {
				leaseDB = otherDB
			}
			leases := map[*database]*schemaLease{leaseDB: {db: leaseDB, write: true}}
			state.schemas.leases.Store(&leases)
			owner := &target.writeAdmission
			row, err := owner.admit(context.Background(), state, tableRowWriteAdmission, false, target)
			if err != nil {
				t.Fatal(err)
			}
			defer row.Close()
			if profile == "retained-callback" {
				owner.mu.Lock()
				capability := owner.writers[state]
				capability.unframedCallbacks = true
				owner.writers[state] = capability
				owner.mu.Unlock()
			}
			input := target
			if profile == "other-admission" {
				input = other
			} else if profile == "missing-target" {
				input = nil
			}
			declaration, err := owner.admit(context.Background(), state, tableValidatedDeclarationAdmission, false, input)
			if profile == "matching" {
				if err != nil {
					t.Fatal(err)
				}
				defer declaration.Close()
				if owner.declaration != state || !owner.declarationGuardedInput {
					t.Fatal("same-target declaration lost the original guarded owner")
				}
			} else {
				if declaration != nil {
					declaration.Close()
					t.Fatal("foreign or retained-callback proof admitted a declaration")
				}
				if err == nil || owner.declaration != nil || owner.writers[state].leases != 1 {
					t.Fatal("rejection changed the original writer or published declaration authority")
				}
			}
		})
	}
}

func callerStatementScopeRows(t *testing.T, target *table, tx *TxContext, want map[int64]string) {
	t.Helper()
	var mu sync.Mutex
	rows := make(map[int64]string)
	target.scan(tx, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil,
		scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "payload"},
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			mu.Lock()
			defer mu.Unlock()
			id := args[1].Int()
			if _, duplicate := rows[id]; duplicate {
				t.Errorf("duplicate native source row %d", id)
			}
			rows[id] = args[2].String()
			return scm.NewNil()
		}), scm.NewNil(), scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() }), false)
	if len(rows) != len(want) {
		t.Fatalf("native caller rows = %v, want %v", rows, want)
	}
	for id, value := range want {
		if rows[id] != value {
			t.Fatalf("native caller row %d = %q, want %q", id, rows[id], value)
		}
	}
}

func callerStatementInsert(target *table, tx *TxContext, id int64, value string) scm.Scmer {
	return withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}},
		tx, tx.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			binding := scmerToTxContext(args[0])
			return scm.NewInt(int64(target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(id), scm.NewString(value)}}, nil, scm.NewNil(), false, nil, binding)))
		}))
}

func TestOriginalTransactionOwnsVirtualCallerScratchAndDecisionCleanup(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			createDurabilityTestTable(t, "native_virtual_caller_scope", 0)
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			scope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
			tx.getOrComputeResource("test-native-caller-scope", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(scope) }))
			target := scopedCheckpointCreate(t, systemSchema(), ".original_caller_scratch", scope, false)
			if got := callerStatementInsert(target, tx, 17, "owned-seventeen"); got.Int() != 1 {
				t.Fatal("native producer did not insert its complete row")
			}
			callerStatementScopeRows(t, target, tx, map[int64]string{17: "owned-seventeen"})
			callerStatementScopeRows(t, target, nil, map[int64]string{})
			if target.schema.localCatalogPins.Load() != 0 {
				t.Fatal("virtual native scope borrowed an ordinary public database pin")
			}
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			} else {
				tx.Rollback()
			}
			if target.schema.tables.Get(target.Name) != nil || scope.owns(target) {
				t.Fatal("actual original decision did not retire its owned scratch generation")
			}
		})
	}
}

func TestDeclaredMixedTargetsKeepModeLeaseAndSameStatementUndo(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "native_scratch_then_public", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	scope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
	tx.getOrComputeResource("test-mixed-caller-scope", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(scope) }))
	scratch := scopedCheckpointCreate(t, public.schema, ".initial_caller_scratch", scope, false)
	mutate := func(id int64, fail bool) {
		withTableMutation([]*table{scratch, public}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}},
			tx, tx.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				binding := scmerToTxContext(args[0])
				if public.schema.localCatalogPins.Load() == 0 {
					panic("declared mixed target lacks its native database mode pin")
				}
				scratch.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(id), scm.NewString("scratch")}}, nil, scm.NewNil(), false, nil, binding)
				callerStatementInsert(public, binding, id, "public")
				if public.schema.localCatalogPins.Load() == 0 {
					panic("later actual public target lacks its native database mode pin")
				}
				if fail {
					panic("native-mixed-scratch-controlled-failure")
				}
				return scm.NewBool(true)
			}))
	}
	mutate(1, false)
	callerStatementScopeRows(t, public, tx, map[int64]string{1: "public"})
	callerStatementScopeRows(t, scratch, tx, map[int64]string{1: "scratch"})
	callerStatementScopeRows(t, public, nil, map[int64]string{})
	var failure any
	func() { defer func() { failure = recover() }(); mutate(2, true) }()
	if nativeFailureOriginalValue(failure) != "native-mixed-scratch-controlled-failure" || tx.State != TxActive {
		t.Fatalf("mixed failure lost original active transaction/restored cause: %v", failure)
	}
	callerStatementScopeRows(t, public, tx, map[int64]string{1: "public"})
	callerStatementScopeRows(t, scratch, tx, map[int64]string{1: "scratch"})
	callerStatementScopeRows(t, public, nil, map[int64]string{})
	tx.Rollback()
	callerStatementScopeRows(t, public, nil, map[int64]string{})
	if public.schema.localCatalogPins.Load() != 0 || public.schema.tables.Get(scratch.Name) != nil {
		t.Fatal("original rollback retained public pin or native scratch")
	}
}

func TestForeignExecutionSessionCannotMintCallerScratchInput(t *testing.T) {
	source, _ := createDurabilityTestTable(t, "native_foreign_caller_scope", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	scope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
	tx.getOrComputeResource("test-foreign-caller-scope", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(scope) }))
	target := scopedCheckpointCreate(t, source.schema, ".owned_caller_scratch", scope, false)
	invoked := false
	var failure any
	func() {
		defer func() { failure = recover() }()
		withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert}, tx, scm.NewSession(),
			scm.NewFunc(func(...scm.Scmer) scm.Scmer { invoked = true; return scm.NewNil() }))
	}()
	if nativeFailureOriginalValue(failure) != "native statement scratch belongs to another scope owner" || invoked || tx.State != TxActive {
		t.Fatalf("foreign controller was admitted or changed original state: failure=%v invoked=%t state=%v", failure, invoked, tx.State)
	}
	callerStatementScopeRows(t, target, tx, map[int64]string{})
	if source.schema.localCatalogPins.Load() != 0 {
		t.Fatal("foreign owner rejection acquired a public database mode pin")
	}
	tx.Rollback()
}

// Real concurrent producers must overlap before either row effect, without
// granting either one the exclusive public-statement savepoint or the other's
// immutable target directory. The original transaction still owns both rows.
func TestParallelPureCallerProducersKeepNativeDrainAndOriginalJournal(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "native_parallel_pure_caller", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	scope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
	tx.getOrComputeResource("test-parallel-pure-scope", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(scope) }))
	targets := []*table{scopedCheckpointCreate(t, public.schema, ".pure_parallel_left", scope, false),
		scopedCheckpointCreate(t, public.schema, ".pure_parallel_right", scope, false)}
	entered := make(chan int, 2)
	proceed := make(chan struct{})
	done := make(chan any, 2)
	for index, target := range targets {
		go func(index int, target *table) {
			var failure any
			defer func() {
				if cause := recover(); cause != nil {
					failure = cause
				}
				done <- failure
			}()
			withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}},
				tx, tx.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					binding := scmerToTxContext(args[0])
					if binding == tx || binding.mutationOperation == nil || binding.hasStatementUndo() || !target.callerInputBorrowed(binding) {
						panic("pure caller producer lost its independent native frame lifetime")
					}
					entered <- index
					<-proceed
					target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(int64(index + 1)), scm.NewString("parallel")}}, nil, scm.NewNil(), false, nil, binding)
					return scm.NewBool(true)
				}))
		}(index, target)
	}
	overlap := true
	for range targets {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			overlap = false
		}
		if !overlap {
			break
		}
	}
	tx.mu.Lock()
	correctOwner := tx.checkedMutation == nil && tx.mutationOperations == 2
	tx.mu.Unlock()
	close(proceed)
	for range targets {
		select {
		case failure := <-done:
			if failure != nil {
				t.Errorf("actual pure caller producer failed: %v", failure)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pure caller producer did not drain")
		}
	}
	if !overlap || !correctOwner {
		t.Fatal("pure producers did not overlap under their original nonexclusive journal")
	}
	tx.mu.Lock()
	drained := tx.checkedMutation == nil && tx.mutationOperations == 0
	tx.mu.Unlock()
	if !drained || public.schema.localCatalogPins.Load() != 0 {
		t.Fatal("pure producer retained a statement or unrelated database mode owner")
	}
	for index, target := range targets {
		callerStatementScopeRows(t, target, tx, map[int64]string{int64(index + 1): "parallel"})
	}
	tx.Rollback()
	for _, target := range targets {
		if public.schema.tables.Get(target.Name) != nil {
			t.Fatal("original rollback did not retire its pure caller generation")
		}
	}
}

func TestNestedPureCallerProducerOwnsItsActualInputAndTargetDirectory(t *testing.T) {
	public, _ := createDurabilityTestTable(t, "native_nested_pure_caller", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	leftScope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
	rightScope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
	tx.getOrComputeResource("test-pure-left", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(leftScope) }))
	tx.getOrComputeResource("test-pure-right", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(rightScope) }))
	left := scopedCheckpointCreate(t, public.schema, ".pure_nested_left", leftScope, false)
	right := scopedCheckpointCreate(t, public.schema, ".pure_nested_right", rightScope, false)
	withTableMutation([]*table{left}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}}, tx, tx.Session,
		scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			outer := scmerToTxContext(args[0])
			left.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(11), scm.NewString("outer")}}, nil, scm.NewNil(), false, nil, outer)
			return withTableMutation([]*table{right}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}}, outer, tx.Session,
				scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					inner := scmerToTxContext(args[0])
					if inner.mutationOperation == outer.mutationOperation || inner.mutationOperation.undoOwner != nil || inner.hasStatementUndo() ||
						!right.callerInputBorrowed(inner) || left.callerInputBorrowed(inner) {
						panic("nested pure producer inherited sibling scope or invented public Undo")
					}
					var failure any
					func() {
						defer func() { failure = recover() }()
						left.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("forbidden")}}, nil, scm.NewNil(), false, nil, inner)
					}()
					if nativeFailureOriginalValue(failure) != "native statement target is outside its admitted database" {
						panic("nested pure producer admitted its parent's undeclared row target")
					}
					right.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(13), scm.NewString("inner")}}, nil, scm.NewNil(), false, nil, inner)
					return scm.NewBool(true)
				}))
		}))
	callerStatementScopeRows(t, left, tx, map[int64]string{11: "outer"})
	callerStatementScopeRows(t, right, tx, map[int64]string{13: "inner"})
	tx.mu.Lock()
	drained := tx.checkedMutation == nil && tx.mutationOperations == 0
	tx.mu.Unlock()
	if !drained {
		t.Fatal("nested pure producer did not join its child")
	}
	tx.Rollback()
	if public.schema.tables.Get(left.Name) != nil || public.schema.tables.Get(right.Name) != nil {
		t.Fatal("original transaction lost nested caller retirement")
	}
}

// Hosted-only: preserve runtime_generated_source's existing nil-Tx producer.
// Retained caller input owns its coarse close barrier, not a fabricated public
// statement Undo or a database-mode pin for a synthetic namespace.
func TestNilCallerSourceKeepsExistingProducerAndScopeOwner(t *testing.T) {
	for _, virtual := range []bool{false, true} {
		t.Run(fmt.Sprint(virtual), func(t *testing.T) {
			public, _ := createDurabilityTestTable(t, "native_nil_caller_source", 0)
			db := public.schema
			if virtual {
				db = systemSchema()
			}
			session := scm.NewSession()
			scope := newRelationScope(relationScopeOwnerFor(session), nil, relationCallerData, false)
			defer scope.close()
			target := scopedCheckpointCreate(t, db, ".nil_original_caller_source", scope, false)
			calls := 0
			value := withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert, columns: []string{"id", "payload"}},
				nil, session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
					if len(args) != 1 || scmerToTxContext(args[0]) != nil {
						panic("nil caller source minted a replacement transaction")
					}
					scope.mu.Lock()
					borrowed := scope.active != 0 && !scope.closing
					scope.mu.Unlock()
					if !borrowed || db.localCatalogPins.Load() != 0 {
						panic("nil caller producer lost its input barrier or acquired public mode authority")
					}
					calls++
					target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(17), scm.NewString("nil-owned-seventeen")}}, nil, scm.NewNil(), false, nil, nil)
					return scm.NewBool(true)
				}))
			if !value.Bool() || calls != 1 {
				t.Fatal("original nil caller producer did not execute once")
			}
			callerStatementScopeRows(t, target, nil, map[int64]string{17: "nil-owned-seventeen"})
			scope.close()
			if db.tables.Get(target.Name) != nil || scope.owns(target) {
				t.Fatal("closed caller scope retained its native row generation")
			}
			requirePanic(t, func() {
				withTableMutation([]*table{target}, nativeMutationDescriptor{event: nativeMutationInsert}, nil, session,
					scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewNil() }))
			})
			if calls != 1 {
				t.Fatal("closed-scope refusal ran the nil producer")
			}
		})
	}
}

// Plain targets have no user enforcement program requiring table-wide
// statement exclusion. The original transaction still owns every row lease.
func plainPrivateStatementTable(t *testing.T) *table {
	t.Helper()
	cleanup := setupGCTest(t)
	t.Cleanup(cleanup)
	CreateDatabase("gcdb", false)
	tbl, _ := CreateTable(nil, "gcdb", "plain_private_statement", Memory, false)
	tbl.CreateColumn(nil, "id", "INT", nil, nil)
	tbl.CreateColumn(nil, "value", "INT", nil, nil)
	tbl.Insert([]string{"id", "value"}, [][]scm.Scmer{
		{scm.NewInt(1), scm.NewInt(10)}, {scm.NewInt(2), scm.NewInt(20)},
	}, nil, scm.NewNil(), false, nil)
	return tbl
}

func TestPlainPrivateStatementsKeepIndependentOverlaysAndCommitConflict(t *testing.T) {
	tbl := plainPrivateStatementTable(t)
	first, second := statementAdmissionTransaction(false), statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(first)
	defer rollbackStatementAdmissionTransaction(second)
	if statementAdmissionUpdate(tbl, first, 1, 11).Int() != 1 ||
		statementAdmissionUpdate(tbl, second, 1, 12).Int() != 1 {
		t.Fatal("each original private producer must update exactly its own visible row")
	}
	assertStatementAdmissionRows(t, tbl, first, 11, 20)
	assertStatementAdmissionRows(t, tbl, second, 12, 20)
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := second.Commit(); err == nil {
		t.Fatal("second private write committed over the first transaction's accepted row")
	}
	assertStatementAdmissionRows(t, tbl, nil, 11, 20)
}

func TestFailedPlainPrivateStatementRestoresOnlyItsOriginalOverlay(t *testing.T) {
	tbl := plainPrivateStatementTable(t)
	first, second := statementAdmissionTransaction(false), statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(first)
	defer rollbackStatementAdmissionTransaction(second)
	statementAdmissionUpdate(tbl, first, 2, 21)
	statementAdmissionUpdate(tbl, second, 1, 12)
	var failure any
	func() {
		defer func() { failure = recover() }()
		withTableMutation([]*table{tbl}, nativeMutationDescriptor{
			event: nativeMutationUpdate, columns: []string{"value"},
		}, first, first.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			binding := scmerToTxContext(args[0])
			statementAdmissionUpdate(tbl, binding, 1, 11)
			panic("plain-private-consumer-failed")
		}))
	}()
	if !strings.Contains(fmt.Sprint(failure), "plain-private-consumer-failed") {
		t.Fatalf("failed consumer returned %v", failure)
	}
	assertStatementAdmissionRows(t, tbl, first, 10, 21)
	assertStatementAdmissionRows(t, tbl, second, 12, 20)
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
	first.Rollback()
	second.Rollback()
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
}

func TestRetainedRawWriterCannotBorrowPlainPrivateStatementAdmission(t *testing.T) {
	tbl := plainPrivateStatementTable(t)
	raw, original := statementAdmissionTransaction(false), statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(raw)
	defer rollbackStatementAdmissionTransaction(original)
	release := tbl.admitNativeMutationCallbacks(raw)
	defer release()
	var failure any
	func() {
		defer func() { failure = recover() }()
		statementAdmissionUpdate(tbl, original, 1, 11)
	}()
	if !strings.Contains(fmt.Sprint(failure), "native statement conflicts with an active table writer") {
		t.Fatalf("retained raw writer admitted a private statement: %v", failure)
	}
	assertStatementAdmissionRows(t, tbl, raw, 10, 20)
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
}

// A CREATE-first original keeps its checked endpoint lease across later data
// statements and dropping its last private source; plain row compatibility
// must not lend that declaration-derived producer a weaker statement lease.
func TestPrivateCreateSourceKeepsItsCheckedStatementTargetLease(t *testing.T) {
	tbl := plainPrivateStatementTable(t)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	created, ok := CreateTable(tx, tbl.schema.Name, "private_statement_source", Safe, false)
	if !ok || !created.CreateColumn(tx, "id", "INT", nil, nil) {
		t.Fatal("original CREATE did not publish its actual private declaration")
	}
	if statementAdmissionUpdate(tbl, tx, 1, 11).Int() != 1 ||
		statementAdmissionUpdate(tbl, tx, 2, 21).Int() != 1 {
		t.Fatal("CREATE-first checked continuation lost its actual endpoint lease")
	}
	assertStatementAdmissionRows(t, tbl, tx, 11, 21)
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
	DropTable(tx, tbl.schema.Name, created.Name, false)
	if statementAdmissionUpdate(tbl, tx, 1, 12).Int() != 1 {
		t.Fatal("dropping the last private source lost the checked continuation")
	}
	assertStatementAdmissionRows(t, tbl, tx, 12, 21)
	tx.Rollback()
	assertStatementAdmissionRows(t, tbl, nil, 10, 20)
}

// Retiring completed lexical MEMORY rows must borrow the original schema
// publication, without deciding its unrelated public rows or releasing its lease.
func TestCompletedScopeCloseBorrowsOriginalSchemaPublication(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprint(commit), func(t *testing.T) {
			anchor, _ := createDurabilityTestTable(t, "scope_schema_publication_"+fmt.Sprint(commit), 1)
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			scope := newRelationScope(relationScopeOwnerFor(tx.Session), nil, relationCallerData, false)
			t.Cleanup(scope.close)
			scratch := scopedCheckpointCreate(t, anchor.schema, ".completed_schema_scratch", scope, false)
			scratch.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(9), scm.NewString("scratch-nine")}}, nil, scm.NewNil(), false, nil)
			if callerStatementInsert(anchor, tx, 13, "private-thirteen").Int() != 1 {
				t.Fatal("original public input did not retain its row")
			}
			tx.writeSchema(anchor.schema)
			original := tx.transactionState
			lease := tx.schemaLease(anchor.schema)
			if lease == nil || !lease.write || lease.access.Load() == nil {
				t.Fatal("fixture did not retain its native schema publication")
			}
			access := lease.access.Load()
			done := make(chan any, 1)
			go func() { done <- schemaSourceCaught(func() { scope.closeWithCaller(tx) }) }()
			select {
			case failure := <-done:
				if failure != nil {
					t.Fatalf("actual caller could not retire its completed scope: %v", failure)
				}
			case <-time.After(2 * time.Second):
				tx.Rollback()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Fatal("retirement did not drain after original rollback")
				}
				t.Fatal("scope retirement waited on its own original schema publication")
			}
			if tx.transactionState != original || tx.State != TxActive || tx.schemaLease(anchor.schema) != lease || lease.access.Load() != access {
				t.Fatal("scope cleanup replaced or released original schema authority")
			}
			if anchor.schema.tables.Get(scratch.Name) != nil || scope.owns(scratch) {
				t.Fatal("completed scratch identity remains published")
			}
			callerStatementScopeRows(t, anchor, tx, map[int64]string{1: "row-00000001", 13: "private-thirteen"})
			callerStatementScopeRows(t, anchor, nil, map[int64]string{1: "row-00000001"})
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				callerStatementScopeRows(t, anchor, nil, map[int64]string{1: "row-00000001", 13: "private-thirteen"})
			} else {
				tx.Rollback()
				callerStatementScopeRows(t, anchor, nil, map[int64]string{1: "row-00000001"})
			}
		})
	}
}

func TestNativeWriteResourceKeyConcurrentIdentity(t *testing.T) {
	first, second := new(table), new(table)
	var wg sync.WaitGroup
	for _, target := range []*table{first, second} {
		want := fmt.Sprintf("native-table-write/%p", target)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(target *table, want string) {
				defer wg.Done()
				if got := target.nativeWriteResourceKey(); got != want {
					t.Errorf("writer key %q, want %q", got, want)
				}
			}(target, want)
		}
	}
	wg.Wait()
	if first.nativeWriteResourceKey() == second.nativeWriteResourceKey() {
		t.Fatal("distinct tables share a writer resource")
	}
}
