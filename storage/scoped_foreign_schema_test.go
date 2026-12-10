/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func scopedForeignDefinitions() scm.Scmer {
	return scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("payload"), scm.NewString("TEXT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("foreign"), scm.NewString("FK_scoped_owner"), scm.NewSlice([]scm.Scmer{scm.NewString("id")}), scm.NewString("items"), scm.NewSlice([]scm.Scmer{scm.NewString("id")})}),
	})
}

func scopedForeignCreate(db *database, scope *relationScope, name string, tx *TxContext, oninit scm.Scmer) scm.Scmer {
	return nativeCreateTable(scm.NewString(db.Name), scm.NewString(name), scopedForeignDefinitions(),
		scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("memory"), scm.NewString("ephemeral"), scm.NewBool(true), scm.NewString("scope"), scm.NewAny(scope), scm.NewString("oninit"), oninit}), scm.NewBool(false), txContextScmer(tx))
}

func TestScopedForeignOriginalRollbackAndSavepointRestoreBothEndpoints(t *testing.T) {
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		for _, savepoint := range []bool{false, true} {
			t.Run(fmtScopedForeignProfile(mode, savepoint), func(t *testing.T) {
				anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_"+fmtScopedForeignProfile(mode, savepoint))
				scope := scopedCheckpointScope(t)
				tx := NewTxContext(mode)
				tx.Session = scm.NewSession()
				scm.Apply(tx.Session, scm.NewString("username"), scm.NewString("root"))
				defer rollbackStatementAdmissionTransaction(tx)
				before := observed.calls.Load()
				point := tx.CreateSavepoint()
				scopedForeignCreate(anchor.schema, scope, ".original", tx, scm.NewNil())
				child := anchor.schema.tables.Get(".original")
				if child == nil || !scope.owns(child) || len(child.Foreign) != 1 || len(anchor.Foreign) != 1 || !tx.ownsSchemaNativeInput(anchor) {
					t.Fatal("original statement did not own both FK endpoints and actual parent input")
				}
				if observed.calls.Load() != before {
					t.Fatal("uncommitted public parent escaped its original decision")
				}
				if savepoint {
					tx.RollbackToSavepoint(point)
				} else {
					tx.Rollback()
				}
				if anchor.schema.tables.Get(child.Name) != child || !scope.owns(child) || len(child.Foreign) != 0 || len(anchor.Foreign) != 0 || len(child.Triggers) != 0 || child.scopedForeignLifetime.Load() != nil {
					t.Fatal("FK undo changed independent child lifetime or retained a rolled-back FK/program")
				}
				child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(99), scm.NewString("independent-after-undo")}}, nil, scm.NewNil(), false, nil)
				assertScopedCheckpointRows(t, child, []scopedCheckpointRow{{99, "independent-after-undo"}})
				assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
				if savepoint {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				scope.close()
				if anchor.schema.tables.Get(child.Name) != nil || len(scopedCheckpointDeclarations(t, anchor.schema)[anchor.Name].Foreign) != 0 {
					t.Fatal("completed undo/close retained a public FK or scoped child")
				}
			})
		}
	}
}

func fmtScopedForeignProfile(mode TxMode, savepoint bool) string {
	name := "acid"
	if mode == TxCursorStability {
		name = "cs"
	}
	if savepoint {
		return name + "_savepoint"
	}
	return name + "_rollback"
}

func TestScopedForeignParentAdmissionAndFailedConstructorHaveNoEffects(t *testing.T) {
	for _, phase := range []string{"parent_admission", "initializer"} {
		t.Run(phase, func(t *testing.T) {
			anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_refused_"+phase)
			scope := scopedCheckpointScope(t)
			before := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
			calls := observed.calls.Load()
			callback := scm.NewNil()
			callbackRan := false
			release := func() {}
			if phase == "parent_admission" {
				release = anchor.admitNativeMaintenance()
			} else {
				callback = scm.NewFunc(func(...scm.Scmer) scm.Scmer { callbackRan = true; panic("scoped initializer refusal") })
			}
			defer func() { release() }()
			failure := schemaSourceCaught(func() { scopedForeignCreate(anchor.schema, scope, ".refused", nil, callback) })
			release()
			release = func() {}
			if failure == nil || anchor.schema.tables.Get(".refused") != nil || len(scope.tables) != 0 || len(anchor.Foreign) != 0 || observed.calls.Load() != calls || !bytes.Equal(before, anchor.schema.persistence.ReadSchema()) {
				t.Fatalf("failed %s left a child, public endpoint or checkpoint effect: %v", phase, failure)
			}
			cause := nativeFailureOriginalValue(failure)
			if phase == "parent_admission" {
				refusal, ok := cause.(error)
				if !ok || refusal.Error() != "native declaration conflict: active table writer; retry transaction" {
					t.Fatalf("control did not reach the actual parent admission error: %T %v", cause, cause)
				}
			} else if !callbackRan || cause != "scoped initializer refusal" {
				t.Fatalf("control did not retain the actual initializer failure: %T %v", cause, cause)
			}
			assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
		})
	}
}

func TestScopedForeignCloseRefusalKeepsOriginalEndpointsForRetry(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_close_retry")
	scope := scopedCheckpointScope(t)
	scopedForeignCreate(anchor.schema, scope, ".close_retry", nil, scm.NewNil())
	child := anchor.schema.tables.Get(".close_retry")
	before := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	calls := observed.calls.Load()
	release := anchor.admitNativeMaintenance()
	failure := schemaSourceCaught(scope.close)
	release()
	if failure == nil || anchor.schema.tables.Get(child.Name) != child || len(child.Foreign) != 1 || len(anchor.Foreign) != 1 || observed.calls.Load() != calls || !bytes.Equal(before, anchor.schema.persistence.ReadSchema()) {
		t.Fatal("refused close lost the exact child or either public FK preimage")
	}
	scope.close()
	if anchor.schema.tables.Get(child.Name) != nil || len(anchor.Foreign) != 0 || len(scopedCheckpointDeclarations(t, anchor.schema)[anchor.Name].Foreign) != 0 {
		t.Fatal("scope retry did not complete the public checkpoint before retirement")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

func TestScopedForeignAcceptedCloseRecoversOnlyPermanentParent(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_closed_recovery")
	scope := scopedCheckpointScope(t)
	calls := observed.calls.Load()
	beforeCreateSchema := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	scopedForeignCreate(anchor.schema, scope, ".closed_recovery", nil, scm.NewNil())
	if observed.calls.Load() != calls || !bytes.Equal(beforeCreateSchema, anchor.schema.persistence.ReadSchema()) || len(scopedCheckpointDeclarations(t, anchor.schema)[anchor.Name].Foreign) != 0 {
		t.Fatal("pure scoped CREATE changed its unchanged actual durable parent")
	}
	child := anchor.schema.tables.Get(".closed_recovery")
	child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("valid-parent")}}, nil, scm.NewNil(), false, nil)
	failure := schemaSourceCaught(func() {
		child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("missing-parent")}}, nil, scm.NewNil(), false, nil)
	})
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "foreign key constraint FK_scoped_owner failed") {
		t.Fatal("real FK did not reject its actual missing parent")
	}
	assertScopedCheckpointRows(t, child, []scopedCheckpointRow{{1, "valid-parent"}})
	beforeCloseSchema := append([]byte(nil), anchor.schema.persistence.ReadSchema()...)
	beforeCloseCalls := observed.calls.Load()
	scope.close()
	if observed.calls.Load() != beforeCloseCalls || !bytes.Equal(beforeCloseSchema, anchor.schema.persistence.ReadSchema()) {
		t.Fatal("zero-dirty runtime close changed durable bytes or checkpoint count")
	}
	recovered := reloadTableFromPersistence(t, anchor.schema.Name, anchor.schema.persistence)
	if recovered.schema.GetTable(child.Name) != nil || len(recovered.Foreign) != 0 {
		t.Fatal("accepted close/reload retained the scoped child or its completed FK")
	}
	assertScopedCheckpointRows(t, recovered, []scopedCheckpointRow{{1, "row-00000001"}})
}

// This test-only finalizer checks the same terminal input barrier used by the
// real scoped retirement; it neither manufactures nor closes a table lease.
type scopedForeignOriginalInputDrainProbe struct {
	target *table
	tx     *TxContext
	calls  int
}

func (probe *scopedForeignOriginalInputDrainProbe) closeAfterNativeInputs() error {
	probe.calls++
	owner := &probe.target.writeAdmission
	owner.mu.Lock()
	rowInputs := owner.writers[probe.tx.transactionState].leases
	declaration := owner.declaration == probe.tx.transactionState
	owner.mu.Unlock()
	if rowInputs != 0 || declaration || probe.tx.State != TxCommitted || probe.tx.hasSchemaWriter(probe.target.schema) {
		return fmt.Errorf("terminal scoped retirement overtook its actual original row/definition inputs")
	}
	return nil
}

func TestScopedForeignCloseBeforeOriginalCommitUsesExistingDecisionDrain(t *testing.T) {
	anchor, _ := scopedCheckpointFixture(t, "tscopedforeign_pending_close")
	scope := scopedCheckpointScope(t)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	// Admit the real ordinary input before the strong declaration exists.
	// Admission itself notes rowAccessed; this is not a fabricated clean phase.
	leave := anchor.admitNativeWrite(tx, tableRowWriteAdmission)
	defer leave()
	anchor.writeAdmission.mu.Lock()
	beforeLeases := anchor.writeAdmission.writers[tx.transactionState].leases
	beforeDeclaration := anchor.writeAdmission.declaration
	anchor.writeAdmission.mu.Unlock()
	rowKey := fmt.Sprintf("native-table-write/%p", anchor)
	tx.resources.mu.Lock()
	rowEntry := tx.resources.entries[rowKey]
	tx.resources.mu.Unlock()
	if beforeLeases == 0 || beforeDeclaration != nil || rowEntry == nil {
		t.Fatal("pre-declaration admission did not retain its actual original row input")
	}
	rowLease, ok := rowEntry.value.Any().(*tableWriteLease)
	if !ok || rowLease == nil || rowLease.target != anchor || rowLease.owner != &anchor.writeAdmission || rowLease.transaction != tx.transactionState || rowLease.declaration {
		t.Fatal("pre-declaration row resource belongs to another actual native input")
	}
	scopedForeignCreate(anchor.schema, scope, ".pending_close", tx, scm.NewNil())
	child := anchor.schema.tables.Get(".pending_close")
	anchor.writeAdmission.mu.Lock()
	afterLeases := anchor.writeAdmission.writers[tx.transactionState].leases
	ownDeclaration := anchor.writeAdmission.declaration == tx.transactionState
	anchor.writeAdmission.mu.Unlock()
	tx.resources.mu.Lock()
	sameRowEntry := tx.resources.entries[rowKey] == rowEntry
	tx.resources.mu.Unlock()
	if afterLeases != beforeLeases || !ownDeclaration || !sameRowEntry || !tx.ownsSchemaNativeInput(anchor) {
		t.Fatal("scoped declaration did not preserve its SAME retained original row input")
	}
	anchor.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("same-original-row")}}, nil, scm.NewNil(), false, nil, tx)
	anchor.writeAdmission.mu.Lock()
	retainedRowInput := anchor.writeAdmission.writers[tx.transactionState].leases == beforeLeases
	anchor.writeAdmission.mu.Unlock()
	if !retainedRowInput {
		t.Fatal("mixed profile did not retain its actual original parent row input")
	}
	probe := &scopedForeignOriginalInputDrainProbe{target: anchor, tx: tx}
	tx.getOrComputeResource("scoped-foreign-original-input-drain-probe", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(probe) }))
	scope.close()
	if anchor.schema.tables.Get(child.Name) != child || len(anchor.Foreign) != 1 || tx.State != TxActive || probe.calls != 0 {
		t.Fatal("pending close overtook the original native schema decision")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if anchor.schema.tables.Get(child.Name) != nil || len(anchor.Foreign) != 0 || scope.schemaDecisions != 0 || len(scope.tables) != 0 || probe.calls != 1 {
		t.Fatal("original decision/resource drain did not complete its already requested close")
	}
	anchor.writeAdmission.mu.Lock()
	terminalInputsGone := anchor.writeAdmission.writers[tx.transactionState].leases == 0 && anchor.writeAdmission.declaration != tx.transactionState
	anchor.writeAdmission.mu.Unlock()
	if !terminalInputsGone {
		t.Fatal("completed decision retained its old original input")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}, {2, "same-original-row"}})
}

func TestScopedForeignDefiniteCommitAbortRestoresBothEndpoints(t *testing.T) {
	anchor, _ := scopedCheckpointFixture(t, "tscopedforeign_definite_abort")
	scope := scopedCheckpointScope(t)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	scopedForeignCreate(anchor.schema, scope, ".definite_abort", tx, scm.NewNil())
	child := anchor.schema.tables.Get(".definite_abort")
	probe := &compatibleHeaderWALProbe{mode: "abort", hook: func() {}}
	restore := compatibleHeaderInstallWALProbe(t, anchor.schema, probe)
	defer restore()
	if !anchor.DropColumn(tx, "payload", scm.NewNil(), nil) || probe.faultSeen {
		t.Fatal("real column retirement did not stage before the COMMIT-only WAL fault")
	}
	err := tx.Commit()
	restore()
	if err == nil || commitOutcomeUnknown(err) || !probe.columnSeen || !probe.faultSeen || probe.commitSeen || tx.State != TxAborted {
		t.Fatalf("actual WAL fault did not take its definite original abort: %v", err)
	}
	if anchor.schema.tables.Get(child.Name) != child || len(child.Foreign) != 0 || len(child.Triggers) != 0 || len(anchor.Foreign) != 0 || scope.schemaDecisions != 0 {
		t.Fatal("definite abort lost independent child lifetime or retained an FK/program/pending decision")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
	scope.close()
}

func TestScopedForeignExplicitOriginalDropRollbackRestoresBothEndpoints(t *testing.T) {
	anchor, _ := scopedCheckpointFixture(t, "tscopedforeign_explicit_drop")
	scope := scopedCheckpointScope(t)
	scopedForeignCreate(anchor.schema, scope, ".explicit_drop", nil, scm.NewNil())
	child := anchor.schema.tables.Get(".explicit_drop")
	child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("retained-child")}}, nil, scm.NewNil(), false, nil)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	DropTable(tx, anchor.schema.Name, child.Name, false)
	if tx.State != TxActive || !tx.hasSchemaWriter(anchor.schema) || anchor.schema.tables.Get(child.Name) != nil || len(anchor.Foreign) != 0 {
		t.Fatal("explicit DROP did not stay inside its same original native schema writer")
	}
	tx.Rollback()
	if anchor.schema.tables.Get(child.Name) != child || len(child.Foreign) != 1 || len(anchor.Foreign) != 1 || child.Foreign[0].scopedLifetime != anchor.Foreign[0].scopedLifetime {
		t.Fatal("explicit original DROP rollback did not restore the exact scoped FK endpoints")
	}
	assertScopedCheckpointRows(t, child, []scopedCheckpointRow{{1, "retained-child"}})
	failure := schemaSourceCaught(func() {
		child.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewString("rejected-child")}}, nil, scm.NewNil(), false, nil)
	})
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "foreign key constraint FK_scoped_owner failed") {
		t.Fatal("restored original DROP lost actual child FK enforcement")
	}
	scope.close()
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

type scopedForeignFailingInput struct {
	attempts int
	closed   bool
}

func (input *scopedForeignFailingInput) Close() error {
	input.attempts++
	if input.attempts == 1 {
		return fmt.Errorf("actual native input closer refused its first completion")
	}
	input.closed = true
	return nil
}

type scopedForeignDrainProbe struct {
	input *scopedForeignFailingInput
	calls int
}

func (probe *scopedForeignDrainProbe) closeAfterNativeInputs() error {
	probe.calls++
	if !probe.input.closed {
		return fmt.Errorf("retirement overtook its real native input close")
	}
	return nil
}

func TestScopedForeignTerminalRetirementWaitsForFailedInputRetry(t *testing.T) {
	tx := statementAdmissionTransaction(false)
	input := &scopedForeignFailingInput{}
	retirement := &scopedForeignDrainProbe{input: input}
	tx.getOrComputeResource("actual-failing-input", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(input) }))
	tx.getOrComputeResource("actual-terminal-retirement", scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewAny(retirement) }))
	failure := schemaSourceCaught(tx.Rollback)
	if failure == nil || tx.State != TxAborted || input.attempts != 1 || input.closed || retirement.calls != 0 {
		t.Fatal("input failure did not retain its unexecuted retirement under the actual abort owner")
	}
	tx.resources.mu.Lock()
	retained := len(tx.resources.entries)
	tx.resources.mu.Unlock()
	if retained != 2 {
		t.Fatal("existing failed resource map lost the actual input or deferred retirement")
	}
	// Retry through the SAME existing terminal resource owner after a real
	// Rollback, with no reset, new transaction, phase flags or fabricated state.
	tx.finishResourceDecision()
	if input.attempts != 2 || !input.closed || retirement.calls != 1 {
		t.Fatal("original resource retry did not close the input before its exact retirement")
	}
	tx.resources.mu.Lock()
	drained := tx.resources.closed && len(tx.resources.entries) == 0
	tx.resources.mu.Unlock()
	if !drained {
		t.Fatal("successful terminal retry retained an old resource or retirement")
	}
}

func TestScopedForeignNilConstructorCommitAbortHasNoUnreturnedChild(t *testing.T) {
	anchor, observed := scopedCheckpointFixture(t, "tscopedforeign_nil_commit_abort")
	scope := scopedCheckpointScope(t)
	beforeCalls := observed.calls.Load()
	probe := &compatibleHeaderWALProbe{mode: "abort", hook: func() {}}
	restore := compatibleHeaderInstallWALProbe(t, anchor.schema, probe)
	defer restore()
	staged := false
	initializer := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		original := scmerToTxContext(args[0])
		staged = anchor.DropColumn(original, "payload", scm.NewNil(), nil)
		return scm.NewNil()
	})
	failure := schemaSourceCaught(func() { scopedForeignCreate(anchor.schema, scope, ".nil_commit_abort", nil, initializer) })
	restore()
	if failure == nil || !staged || !probe.columnSeen || !probe.faultSeen || probe.commitSeen {
		t.Fatalf("nil API did not reach actual COMMIT-only COLUMN abort after producer success: %v", failure)
	}
	if anchor.schema.tables.Get(".nil_commit_abort") != nil || len(scope.tables) != 0 || len(anchor.Foreign) != 0 || scope.schemaDecisions != 0 || observed.calls.Load() != beforeCalls {
		t.Fatal("definitely aborted nil API retained a child that its outer caller never received")
	}
	assertScopedCheckpointRows(t, anchor, []scopedCheckpointRow{{1, "row-00000001"}})
}

func TestScopedForeignLifetimeRetainsActualModeAndMaintenanceOwner(t *testing.T) {
	anchor, _ := scopedCheckpointFixture(t, "tscopedforeign_mode_lifetime")
	scope := scopedCheckpointScope(t)
	baseline := anchor.schema.localCatalogPins.Load()
	scopedForeignCreate(anchor.schema, scope, ".mode_lifetime", nil, scm.NewNil())
	child := anchor.schema.tables.Get(".mode_lifetime")
	lifetime := child.scopedForeignLifetime.Load()
	if lifetime == nil || lifetime.mode == nil || lifetime.mode.db != anchor.schema || anchor.schema.localCatalogPins.Load() != baseline+1 {
		t.Fatal("returned scoped obligation did not retain its actual database locality lease")
	}
	programs := 0
	for _, endpoint := range []*table{anchor, child} {
		for _, trigger := range endpoint.Triggers {
			if trigger.scopedForeignLifetime == lifetime {
				programs++
				if trigger.Func.IsNil() {
					t.Fatal("actual live scoped FK program is not callable")
				}
			}
		}
	}
	if programs != 4 {
		t.Fatalf("actual scoped endpoint program count = %d, want four", programs)
	}
	maintenanceFailure := schemaSourceCaught(func() { _ = anchor.schema.admitLocalCatalog(true) })
	if maintenanceFailure == nil {
		t.Fatal("actual maintenance owner admitted a live scoped FK lifetime")
	}
	databases.namespaceMu.Lock()
	release, failure := acquireModePublicationLocked(map[string]bool{anchor.schema.Name: true})
	if release != nil {
		release()
	}
	databases.namespaceMu.Unlock()
	if failure == nil {
		t.Fatal("actual mode owner admitted publication across a live scoped FK lifetime")
	}
	scope.close()
	if anchor.schema.localCatalogPins.Load() != baseline || child.scopedForeignLifetime.Load() != nil {
		t.Fatal("completed physical scope retirement leaked its actual mode pin")
	}
	for _, endpoint := range []*table{anchor, child} {
		for _, trigger := range endpoint.Triggers {
			if trigger.scopedForeignLifetime == lifetime {
				t.Fatal("completed scope retained an actual scoped endpoint program")
			}
		}
	}
	databases.namespaceMu.Lock()
	release, failure = acquireModePublicationLocked(map[string]bool{anchor.schema.Name: true})
	if release != nil {
		release()
	}
	databases.namespaceMu.Unlock()
	if failure != nil {
		t.Fatal(failure)
	}
}
