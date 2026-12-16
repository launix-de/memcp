/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/launix-de/memcp/scm"
)

func sourceReceiptFailure(body func()) (failure any) {
	defer func() { failure = recover() }()
	body()
	return nil
}

func sourceReceiptRequireFailure(t *testing.T, contains string, body func()) {
	t.Helper()
	failure := sourceReceiptFailure(body)
	if failure == nil || !strings.Contains(fmt.Sprint(failure), contains) {
		t.Fatalf("source refusal = %v, want %q", failure, contains)
	}
}

func sourceReceiptLanguage(name string) {
	registerTriggerLanguage(name, scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
		source := a[0].String()
		return scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewString(source) })
	}))
}

func sourceReceiptPair(t *testing.T, tx *TxContext, db *database, name string) (*sourceDefinitionReceipt, scm.Scmer) {
	t.Helper()
	pair := SourceDefinition(tx, db.Name, name).Slice()
	if len(pair) != 2 {
		t.Fatalf("source observation length = %d", len(pair))
	}
	receipt, ok := pair[0].Any().(*sourceDefinitionReceipt)
	if !ok || receipt == nil {
		t.Fatal("source observation did not retain a native receipt")
	}
	return receipt, pair[1]
}

func sourceReceiptJSON(t *testing.T, value scm.Scmer) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestSourceDefinitionRequiresPreownedLocalDefinitionLease(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "source-receipt-authority", 1)
	db := target.schema
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	sourceReceiptRequireFailure(t, "already owned full definition lease", func() { SourceDefinition(tx, db.Name, "absent") })
	if tx.schemaLease(db) != nil {
		t.Fatal("receipt constructor minted a missing definition lease")
	}
	sourceReceiptRequireFailure(t, "installed database", func() { SourceDefinition(tx, "system_schema.source-receipt-absent", "absent") })
	if databases.Get("system_schema.source-receipt-absent") != nil {
		t.Fatal("invalid receipt request installed a virtual namespace")
	}

	headers := target.borrowTriggerDeclarations(tx)
	defer headers.Close()
	if lease := tx.schemaLease(db); lease == nil || lease.readLocked.Load() {
		t.Fatal("fixture did not retain the genuine weak header lease")
	}
	sourceReceiptRequireFailure(t, "already owned full definition lease", func() { SourceDefinition(tx, db.Name, "absent") })
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	receipt, declaration := sourceReceiptPair(t, tx, db, "absent")
	if !declaration.IsNil() || receipt.before != nil || receipt.visible != nil {
		t.Fatal("absent slot invented a declaration")
	}
	tx.remoteInvocation = true
	sourceReceiptRequireFailure(t, "active original transaction", func() { SourceDefinition(tx, db.Name, "absent") })
	sourceReceiptRequireFailure(t, "active original declaration", func() { receipt.requireInvocation(tx, db, "absent") })
	tx.remoteInvocation = false
	tx.remoteObject = &scm.ClusterHandle{}
	sourceReceiptRequireFailure(t, "active original transaction", func() { SourceDefinition(tx, db.Name, "absent") })
	tx.remoteObject = nil
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSourceDefinitionPairsImmutableMetadataAndClosesLocalReceipt(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "source-receipt-pair", 1)
	db := target.schema
	const language = "source-receipt-pair-language"
	sourceReceiptLanguage(language)
	parameters := scm.NewSlice([]scm.Scmer{scm.NewString("signature"), scm.NewInt(9007199254740993), scm.NewNil(), scm.NewBool(true)})
	CreateProcedure(db.Name, "p", language, "original", parameters, false)
	before := db.procedures.Get("p")
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	receipt, metadata := sourceReceiptPair(t, tx, db, "p")
	if receipt.before != before || receipt.visible != before || sourceReceiptJSON(t, metadata) != sourceReceiptJSON(t, procedureDeclaration(before)) {
		t.Fatal("metadata and predecessor did not consume the same native definition")
	}
	if _, err := json.Marshal(scm.NewAny(receipt)); err == nil {
		t.Fatal("local receipt acquired a serialized representation")
	}
	sourceReceiptRequireFailure(t, "portable declaration data", func() { freezeProcedureParameters(scm.NewAny(receipt)) })
	foreign := NewTxContext(TxACID)
	sourceReceiptRequireFailure(t, "active original declaration", func() { receipt.requireInvocation(foreign, db, "p") })
	foreign.Rollback()
	sourceReceiptRequireFailure(t, "active original declaration", func() { receipt.requireInvocation(tx, db, "other") })
	// The returned metadata owns its clone; mutation does not alter the retained source.
	metadata.Slice()[1] = scm.NewString("modified-copy")
	if before.Name != "p" || before.Source != "original" || sourceReceiptJSON(t, before.Parameters) != sourceReceiptJSON(t, freezeProcedureParameters(parameters)) {
		t.Fatal("portable metadata mutation changed native source or exact declaration data")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !receipt.closed || receipt.database != nil || receipt.transaction != nil || receipt.before != nil || receipt.visible != nil || receipt.chargedBytes != 0 {
		t.Fatal("actual transaction terminal did not close and detach the receipt")
	}
	if err := receipt.Close(); err != nil {
		t.Fatal(err)
	}
	sourceReceiptRequireFailure(t, "active original declaration", func() { receipt.requireInvocation(tx, db, "p") })
	if db.procedures.Get("p") != before || scm.Apply(before.callable(db.Name)).String() != "original" {
		t.Fatal("receipt closure altered the accepted definition")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSourceDefinitionSameTransactionABAAndSavepoint(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "source-receipt-savepoint", 1)
	db := target.schema
	const language = "source-receipt-savepoint-language"
	sourceReceiptLanguage(language)
	parameters := scm.NewSlice([]scm.Scmer{scm.NewString("same"), scm.NewInt(7)})
	CreateProcedure(db.Name, "p", language, "same-source", parameters, false)
	original := db.procedures.Get("p")
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	first, _ := sourceReceiptPair(t, tx, db, "p")
	savepoint := tx.CreateSavepoint()
	CreateProcedure(db.Name, "p", language, "same-source", parameters, true, sourceProcedureOptions{transaction: tx, expected: first})
	replacement := db.procedures.Get("p")
	if replacement == original || sourceReceiptJSON(t, procedureDeclaration(replacement)) != sourceReceiptJSON(t, procedureDeclaration(original)) {
		t.Fatal("fixture did not publish an identical-content fresh source slot")
	}
	current, _ := sourceReceiptPair(t, tx, db, "p")
	sourceReceiptRequireFailure(t, "predecessor changed", func() {
		CreateProcedure(db.Name, "p", language, "rejected", parameters, true, sourceProcedureOptions{transaction: tx, expected: first})
	})
	if db.procedures.Get("p") != replacement {
		t.Fatal("stale same-T receipt changed its successor")
	}
	tx.RollbackToSavepoint(savepoint)
	if db.procedures.Get("p") != original {
		t.Fatal("savepoint did not restore the genuine original pointer")
	}
	sourceReceiptRequireFailure(t, "predecessor changed", func() {
		CreateProcedure(db.Name, "p", language, "rejected-after-undo", parameters, true, sourceProcedureOptions{transaction: tx, expected: current})
	})
	if db.procedures.Get("p") != original {
		t.Fatal("stale replacement receipt changed restored source")
	}
	CreateProcedure(db.Name, "p", language, "accepted", parameters, true, sourceProcedureOptions{transaction: tx, expected: first})
	if scm.Apply(db.procedures.Get("p").callable(db.Name)).String() != "accepted" {
		t.Fatal("restored exact predecessor receipt could not publish")
	}
	tx.Rollback()
	if db.procedures.Get("p") != original {
		t.Fatal("rollback failed to restore accepted predecessor")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSourceDefinitionAbsentReceiptAndOldOptionalAPI(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "source-receipt-absent", 1)
	db := target.schema
	const language = "source-receipt-absent-language"
	sourceReceiptLanguage(language)
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.readSchema(db, schemaReadDefinitions, nil, nil)
	receipt, metadata := sourceReceiptPair(t, tx, db, "p")
	if !metadata.IsNil() {
		t.Fatal("absent source produced metadata")
	}
	CreateProcedure(db.Name, "p", language, "new", scm.NewNil(), false, sourceProcedureOptions{transaction: tx, expected: receipt})
	created := db.procedures.Get("p")
	sourceReceiptRequireFailure(t, "predecessor changed", func() {
		CreateProcedure(db.Name, "p", language, "wrong", scm.NewNil(), true, sourceProcedureOptions{transaction: tx, expected: receipt})
	})
	if db.procedures.Get("p") != created {
		t.Fatal("stale absent receipt replaced a newly created source")
	}
	// Omission retains the original native API: it carries no expected preimage.
	CreateProcedure(db.Name, "p", language, "legacy-option", scm.NewNil(), true, sourceProcedureOptions{transaction: tx})
	if scm.Apply(db.procedures.Get("p").callable(db.Name)).String() != "legacy-option" {
		t.Fatal("old native option semantics changed")
	}
	tx.Rollback()
	if db.procedures.Get("p") != nil {
		t.Fatal("rollback retained an aborted absent-source create")
	}
	retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
}

func TestSourceDefinitionCompilationRaceRejectsExactSlotABA(t *testing.T) {
	for _, mode := range []string{"replace-identical", "drop-recreate-identical", "absent-create"} {
		t.Run(mode, func(t *testing.T) {
			target, _ := createDurabilityTestTable(t, "source-receipt-race-"+mode, 1)
			db := target.schema
			language := "source-receipt-race-language-" + mode
			parameters := scm.NewSlice([]scm.Scmer{scm.NewString("same-signature"), scm.NewInt(11)})
			sourceReceiptLanguage(language)
			if mode != "absent-create" {
				CreateProcedure(db.Name, "p", language, "same-source", parameters, false)
			}
			original := db.procedures.Get("p")
			done := make(chan any, 1)
			launched, joined := false, false
			defer func() {
				if launched && !joined {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("competing source writer did not drain before fixture cleanup")
					}
				}
			}()
			registerTriggerLanguage(language, scm.NewFunc(func(a ...scm.Scmer) scm.Scmer {
				source := a[0].String()
				if source == "outer-candidate" {
					launched = true
					go func() {
						done <- sourceReceiptFailure(func() {
							schemaAutocommit(func(other *TxContext) {
								if mode == "drop-recreate-identical" {
									DropProcedure(db.Name, "p", false, other)
								}
								CreateProcedure(db.Name, "p", language, "same-source", parameters, mode == "replace-identical", sourceProcedureOptions{transaction: other})
							})
						})
					}()
					// The compiler still owns its full reader. This actual admission mutex
					// attests that the competing writer has queued before our upgrade.
					deadline := time.Now().Add(2 * time.Second)
					for {
						if !db.definitionAdmission.TryLock() {
							break
						}
						db.definitionAdmission.Unlock()
						if time.Now().After(deadline) {
							panic("competing source writer did not reach actual definition admission")
						}
						runtime.Gosched()
					}
				}
				return scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewString(source) })
			}))
			failure := sourceReceiptFailure(func() {
				schemaAutocommit(func(tx *TxContext) {
					tx.readSchema(db, schemaReadDefinitions, nil, nil)
					receipt, metadata := sourceReceiptPair(t, tx, db, "p")
					if receipt.before != original || (original == nil) != metadata.IsNil() {
						panic("source preimage changed before compiler race fixture")
					}
					CreateProcedure(db.Name, "p", language, "outer-candidate", parameters, original != nil, sourceProcedureOptions{transaction: tx, expected: receipt})
				})
			})
			if !launched {
				t.Fatalf("candidate compiler was not reached: %v", failure)
			}
			select {
			case competingFailure := <-done:
				joined = true
				if competingFailure != nil {
					t.Fatalf("competing intended source change failed: %v", competingFailure)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("competing writer did not finish after original reader unwound")
			}
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "predecessor changed") {
				t.Fatalf("candidate publication refusal = %v", failure)
			}
			actual := db.procedures.Get("p")
			if actual == nil || actual == original || actual.Source != "same-source" || actual.Language != language || sourceReceiptJSON(t, actual.Parameters) != sourceReceiptJSON(t, freezeProcedureParameters(parameters)) || scm.Apply(actual.callable(db.Name)).String() != "same-source" {
				t.Fatal("rejected outer candidate altered the intended competing definition")
			}
			retirementAssertRows(t, target, nil, map[int64]string{1: "row-00000001"})
		})
	}
}

func TestSourceDefinitionSCMOptionRequiresActualLocalReceipt(t *testing.T) {
	args := []scm.Scmer{scm.NewString("db"), scm.NewString("p"), scm.NewString("lang"), scm.NewString("source"), scm.NewNil(), scm.NewBool(false), scm.NewNil(), scm.NewBool(false)}
	if option := sourceSCMCreationOptions(args); option.expected != nil || option.transaction != nil || option.mustExist {
		t.Fatal("original eight-argument native options changed")
	}
	for _, invalid := range []scm.Scmer{scm.NewNil(), scm.NewString("receipt"), scm.NewInt(1), scm.NewAny(&struct{}{})} {
		sourceReceiptRequireFailure(t, "native predecessor receipt", func() { sourceSCMCreationOptions(append(args, invalid)) })
	}
	receipt := &sourceDefinitionReceipt{}
	if option := sourceSCMCreationOptions(append(args, scm.NewAny(receipt))); option.expected != receipt {
		t.Fatal("ninth native option did not retain the exact receipt")
	}
}
