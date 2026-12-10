/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestSchemaDescriptionMetadataOriginalAndAcceptedKeys(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-key-cuts", 1)
	if !createTableKey(target, uniqueKey{Id: "original_id", Cols: []string{"id"}}, nil) {
		t.Fatal("committed key fixture failed")
	}
	owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer owner.Rollback()
	defer observer.Rollback()
	if !createTableKey(target, uniqueKey{Id: "pending_payload", Cols: []string{"payload"}}, owner) {
		t.Fatal("actual original key amendment failed")
	}
	own := DescribeTable(owner, target.schema.Name, scm.NewString(target.Name), false)
	accepted := DescribeTable(observer, target.schema.Name, scm.NewString(target.Name), false)
	if len(foreignMetadataValue(DescribeConstraints(own), "Unique").Slice()) != 2 ||
		len(foreignMetadataValue(DescribeConstraints(accepted), "Unique").Slice()) != 1 {
		t.Fatal("private keys escaped the original accepted publication")
	}
	if !schemaDescriptionDataOnly(DescribeConstraints(own)) || !schemaDescriptionDataOnly(DescribeColumns(accepted)) ||
		len(DescribeColumns(own).Slice()) != 2 || len(DescribeColumns(accepted).Slice()) != 2 {
		t.Fatal("description lost complete columns or exported native authority")
	}
	lease := observer.schemaLease(target.schema)
	if lease == nil || lease.write || lease.readLocked.Load() || lease.description.Load() == nil || observer.ownsSchemaNativeInput(target) {
		t.Fatal("enumeration manufactured execution or definition rights")
	}
	owner.Rollback()
	if len(foreignMetadataValue(DescribeConstraints(own), "Unique").Slice()) != 2 ||
		len(foreignMetadataValue(DescribeConstraints(accepted), "Unique").Slice()) != 1 ||
		len(foreignMetadataValue(DescribeConstraints(DescribeTable(observer, target.schema.Name, scm.NewString(target.Name), false)), "Unique").Slice()) != 1 {
		t.Fatal("rollback changed captured data or exposed abandoned keys")
	}
}

func TestSchemaDescriptionTableEnumerationRetainsAcceptedNamespace(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-name-enumeration", 1)
	db := target.schema
	owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer owner.Rollback()
	defer observer.Rollback()
	if _, ok := CreateTable(owner, db.Name, "private_description", Safe, false); !ok {
		t.Fatal("actual private CREATE failed")
	}
	contains := func(value scm.Scmer, name string) bool {
		for _, item := range value.Slice() {
			if item.String() == name {
				return true
			}
		}
		return false
	}
	if !contains(DescribeTables(owner, db.Name), "private_description") || contains(DescribeTables(observer, db.Name), "private_description") ||
		!contains(DescribeTables(observer, db.Name), "items") {
		t.Fatal("descriptive enumeration crossed the actual accepted namespace")
	}
	owner.Rollback()
	if contains(DescribeTables(observer, db.Name), "private_description") || !contains(DescribeTables(observer, db.Name), "items") {
		t.Fatal("rollback lost its existing committed directory")
	}
	if failure := schemaDescriptionFailure(func() { DescribeTables(owner, db.Name) }); failure == nil {
		t.Fatal("terminal original regained admission through enumeration")
	}
}

func TestSchemaDescriptionMetadataABIRejectsCapabilities(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-metadata-abi", 1)
	for _, name := range []string{"describe_columns", "describe_constraints"} {
		getter := scm.Globalenv.Vars[scm.Symbol(name)]
		for _, invalid := range []scm.Scmer{NewTableScmer(target), scm.NewBool(false), scm.NewSlice(nil), scm.NewString(target.Name)} {
			if failure := schemaDescriptionFailure(func() { scm.Apply(getter, invalid) }); failure == nil {
				t.Fatalf("%s accepted an executable or forged input", name)
			}
		}
		if failure := schemaDescriptionFailure(func() { scm.Apply(getter, scm.NewNil(), scm.NewNil()) }); failure == nil {
			t.Fatalf("%s accepted extra authority arguments", name)
		}
	}
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	captured := DescribeTable(tx, target.schema.Name, scm.NewString(target.Name), false)
	tx.Rollback()
	if !schemaDescriptionDataOnly(DescribeColumns(captured)) || !schemaDescriptionDataOnly(DescribeConstraints(captured)) {
		t.Fatal("captured projections retained active native objects")
	}
}

func TestSchemaDescriptionMissingProcedureDoesNotBorrowPrivateWriter(t *testing.T) {
	target, _ := createDurabilityTestTable(t, "description-absent-procedure", 1)
	sourceReceiptLanguage("description-absent-procedure-language")
	owner, observer := NewTxContext(TxACID), NewTxContext(TxACID)
	defer owner.Rollback()
	defer observer.Rollback()
	if !CreateProcedure(target.schema.Name, "private_source", "description-absent-procedure-language", "pending source", scm.NewNil(), false, sourceProcedureOptions{transaction: owner}) {
		t.Fatal("actual original source creation failed")
	}
	definition := target.schema.visibleProcedure("private_source", owner)
	if definition == nil {
		t.Fatal("actual original source is missing")
	}
	compiled := definition.compiled.Load()
	failure := schemaDescriptionFailure(func() { Procedure(target.schema.Name, "private_source", true, observer) })
	if failure == nil || !strings.Contains(fmt.Sprint(failure), "procedure does not exist") {
		t.Fatalf("an invisible source did not report native absence: %v", failure)
	}
	if lease := observer.schemaLease(target.schema); lease == nil || lease.write || lease.readLocked.Load() || lease.description.Load() == nil {
		t.Fatal("negative source lookup acquired definition authority")
	}
	if current := target.schema.visibleProcedure("private_source", owner); current != definition || current.compiled.Load() != compiled {
		t.Fatal("an absent observer compiled or consumed the original private source")
	}
	owner.Rollback()
	if target.schema.visibleProcedure("private_source", observer) != nil {
		t.Fatal("rollback published an abandoned source")
	}
}
