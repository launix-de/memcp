/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestSchemaDescriptionIdentityOriginalPrivateAndAcceptedWidth(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-identity-width", 1)
	target.CreateColumn(nil, "label", "VARCHAR", []int{27}, nil)
	db := target.schema
	for _, mode := range []TxMode{TxCursorStability, TxACID} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			baseline, pins := db.metadataMemoryBytes.Load(), db.localCatalogPins.Load()
			owner, observer := NewTxContext(mode), NewTxContext(mode)
			defer owner.Rollback()
			defer observer.Rollback()
			created, ok := CreateTable(owner, db.Name, fmt.Sprintf("private_%d", mode), Safe, false)
			if !ok {
				t.Fatal("actual original CREATE failed")
			}
			created.CreateColumn(owner, "id", "INT", nil, nil)
			created.Insert([]string{"id"}, [][]scm.Scmer{{scm.NewInt(11)}}, nil, scm.NewNil(), false, nil, owner)
			point := owner.CreateSavepoint()
			original := target.ShowColumn("label", false, owner)
			column := target.Columns[len(target.Columns)-1]
			if !target.AlterColumnDeclaration(owner, "label", compatibleHeaderDeclaration(column, 70, true), columnDeclarationTestTuple(original)) {
				t.Fatal("real original widening failed")
			}
			own := DescribeTable(owner, db.Name, scm.NewString("items"), false)
			accepted := DescribeTable(observer, db.Name, scm.NewString("ITEMS"), true)
			if DescribeIdentity(own).String() != target.RuntimeIdentity || DescribeIdentity(accepted).String() != target.RuntimeIdentity || schemaDescriptionWidth(t, owner, target, "label") != 70 || schemaDescriptionWidth(t, observer, target, "label") != 27 {
				t.Fatal("identity and width did not share original/accepted generation ownership")
			}
			if DescribeIdentity(DescribeTable(owner, db.Name, scm.NewString(created.Name), false)).String() != created.RuntimeIdentity || DescribeTable(observer, db.Name, scm.NewString(created.Name), false) != nil {
				t.Fatal("another original transaction observed private CREATE")
			}
			lease := observer.schemaLease(db)
			if lease == nil || lease.write || lease.readLocked.Load() || lease.description.Load() == nil || observer.ownsSchemaNativeInput(target) {
				t.Fatal("descriptive identity manufactured execution/definition authority")
			}
			failure := schemaDescriptionFailure(func() { target.NativeIdentity(observer, schemaReadDefinitions, nil) })
			if failure == nil || !strings.Contains(fmt.Sprint(failure), "schema access conflicts") || lease.readLocked.Load() {
				t.Fatalf("passive identity bypassed the real native input upgrade: %v", failure)
			}
			owner.RollbackToSavepoint(point)
			if schemaDescriptionWidth(t, owner, target, "label") != 27 || schemaDescriptionWidth(t, observer, target, "label") != 27 || !DescribeIdentity(accepted).IsString() {
				t.Fatal("savepoint replaced the original/accepted descriptions")
			}
			acidAbortCompletionRows(t, created, owner, []string{"id"}, [][]scm.Scmer{{scm.NewInt(11)}})
			owner.Rollback()
			if DescribeTable(observer, db.Name, scm.NewString(created.Name), false) != nil || DescribeIdentity(DescribeTable(observer, db.Name, scm.NewString("items"), false)).String() != target.RuntimeIdentity {
				t.Fatal("rollback exposed the unaccepted generation")
			}
			observer.Rollback()
			if db.localCatalogPins.Load() != pins || db.metadataMemoryBytes.Load() != baseline {
				t.Fatal("terminal cleanup leaked original descriptive owners")
			}
			acidAbortCompletionRows(t, target, nil, []string{"id", "payload", "label"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001"), scm.NewNil()}})
		})
	}
}

func TestSchemaDescriptionIdentityPendingNamespaceAndRecreation(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-identity-namespace", 1)
	db := target.schema
	original := target.RuntimeIdentity
	for _, action := range []string{"rename", "drop"} {
		t.Run(action, func(t *testing.T) {
			owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
			defer owner.Rollback()
			defer observer.Rollback()
			if action == "rename" {
				if !RenameTable(target, "renamed", false, original, owner) {
					t.Fatal("real rename failed")
				}
				if DescribeTable(owner, db.Name, scm.NewString("items"), false) != nil || DescribeIdentity(DescribeTable(owner, db.Name, scm.NewString("renamed"), false)).String() != original || DescribeTable(observer, db.Name, scm.NewString("renamed"), false) != nil {
					t.Fatal("pending rename crossed original/accepted names")
				}
			} else {
				DropTable(owner, db.Name, "items", false)
				if DescribeTable(owner, db.Name, scm.NewString("items"), false) != nil {
					t.Fatal("owner retained its dropped generation")
				}
			}
			if DescribeIdentity(DescribeTable(observer, db.Name, scm.NewString("items"), false)).String() != original {
				t.Fatal("pending namespace edit lost accepted incarnation data")
			}
			owner.Rollback()
			observer.Rollback()
		})
	}
	observer := NewTxContext(TxACID)
	captured := DescribeTable(observer, db.Name, scm.NewString("items"), false)
	observer.Rollback()
	DropTable(nil, db.Name, "items", false)
	replacement, ok := CreateTable(nil, db.Name, "items", Safe, false)
	if !ok || replacement.RuntimeIdentity == original {
		t.Fatal("real replacement reused original incarnation")
	}
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	current := NewTxContext(TxACID)
	defer current.Rollback()
	if DescribeIdentity(captured).String() != original || DescribeIdentity(DescribeTable(current, db.Name, scm.NewString("items"), false)).String() != replacement.RuntimeIdentity {
		t.Fatal("captured data was rebound to a replacement")
	}
	current.Rollback()
	acidAbortCompletionRows(t, replacement, nil, []string{"id"}, nil)
}

func TestSchemaDescriptionIdentityPureGetterAndStrictABI(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-identity-pure", 1)
	owner := NewTxContext(TxACID)
	captured := DescribeTable(owner, target.schema.Name, scm.NewString("items"), false)
	original := target.RuntimeIdentity
	getter := scm.Globalenv.Vars["describe_identity"]
	if !scm.Apply(getter, scm.NewNil()).IsNil() || scm.Apply(getter, scm.NewAny(captured)).String() != original {
		t.Fatal("native scalar getter ABI changed")
	}
	calls := 0
	callback := scm.NewFunc(func(...scm.Scmer) scm.Scmer { calls++; return scm.NewNil() })
	for _, foreign := range []scm.Scmer{scm.NewBool(true), scm.NewString(original), scm.NewSlice(nil), NewTableScmer(target), scm.NewAny(owner), scm.NewAny(&struct{}{}), callback} {
		failure := schemaDescriptionFailure(func() { scm.Apply(getter, foreign) })
		if failure == nil || !strings.Contains(fmt.Sprint(failure), "actual descriptive data input") || calls != 0 {
			t.Fatalf("getter accepted/interpreted foreign data: %v", failure)
		}
	}
	if failure := schemaDescriptionFailure(func() { scm.Apply(getter) }); failure == nil || !strings.Contains(fmt.Sprint(failure), "requires captured descriptive data") {
		t.Fatal("getter omitted its required operand")
	}
	if _, err := captured.MarshalJSON(); err == nil {
		t.Fatal("scalar metadata became a persisted input recipe")
	}
	owner.Rollback()
	DropTable(nil, target.schema.Name, "items", false)
	DropDatabase(target.schema.Name, false)
	if scm.Apply(getter, scm.NewAny(captured)).String() != original {
		t.Fatal("pure scalar getter consulted a retired live namespace")
	}
}

func TestSchemaDescriptionIdentityValueValidationAndStrongPurpose(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-identity-values", 1)
	owner := NewTxContext(TxACID)
	defer owner.Rollback()
	owner.readSchema(target.schema, schemaReadDefinitions, nil, nil)
	captured := DescribeTable(owner, target.schema.Name, NewTableScmer(target), false)
	if DescribeIdentity(captured).String() != target.NativeIdentity(owner, schemaReadDefinitions, nil).String() || !owner.schemaLease(target.schema).readLocked.Load() {
		t.Fatal("descriptive read weakened an existing full native input")
	}
	legacy := *captured
	legacy.identity = ""
	if !DescribeIdentity(&legacy).IsNil() {
		t.Fatal("legacy missing identity was minted")
	}
	for _, invalid := range []string{"not-an-identity", "00000000-0000-0000-0000-000000000000"} {
		malformed := *captured
		malformed.identity = invalid
		failure := schemaDescriptionFailure(func() { DescribeIdentity(&malformed) })
		if text, ok := failure.(string); !ok || text != "native relation identity is invalid" {
			t.Fatalf("malformed incarnation changed the native exact error: %v", failure)
		}
	}
	if failure := schemaDescriptionFailure(func() { target.NativeIdentity(owner, schemaReadDescriptions, nil) }); failure == nil || fmt.Sprint(failure) != "unsupported native schema read purpose" {
		t.Fatal("descriptive data became a NativeIdentity execution receipt")
	}
	owner.Rollback()
	acidAbortCompletionRows(t, target, nil, []string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewString("row-00000001")}})
}
