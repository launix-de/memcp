/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "errors"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestKernelNativeScanCardinalityRetainsItsActualCauseAndStack(t *testing.T) {
	cause := scm.NewCardinalityFailure(scalarSubselectOverflow)
	original := scanError{r: cause, stack: "actual native scan stack"}
	annotation := scm.Apply(scm.Globalenv.Vars[scm.Symbol("failure_annotate")], scm.FromAny(cause), scm.NewString("origin"), scm.NewString("native"))
	retained := scm.RetainFailureAnnotations(original, annotation)
	value := scm.Apply(scm.Globalenv.Vars[scm.Symbol("failure_annotation")], scm.FromAny(retained), scm.NewString("origin"))
	var actual *scm.CardinalityFailure
	if value.String() != "native" || !errors.As(retained.(error), &actual) || actual != cause || retained.(interface{ OriginalStack() string }).OriginalStack() != original.stack {
		t.Fatal("native scan envelope lost its actual cardinality cause or stack")
	}
	other := scm.NewCardinalityFailure(scalarSubselectOverflow)
	foreign := scm.Apply(scm.Globalenv.Vars[scm.Symbol("failure_annotate")], scm.FromAny(other), scm.NewString("origin"), scm.NewString("foreign"))
	if scm.RetainFailureAnnotations(original, foreign) != original {
		t.Fatal("another scan's same-message failure supplied provenance")
	}
	if original.Error() != scalarSubselectOverflow {
		t.Fatal("opaque cardinality cause changed the historical client diagnostic")
	}
}

func TestKernelQuotedNativeTransactionStillRequiresRealExportAuthority(t *testing.T) {
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	quoted := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewAny(tx)})
	callback := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: quoted, En: &scm.Globalenv})
	if _, err := scm.MarshalProcedure(callback); err == nil {
		t.Fatal("quoted constructor support granted native transaction export without an owner")
	}
	if tx.State != TxActive || tx.decisionStarted || tx.schemas.leases.Load() != nil || tx.schemas.nativeInputs.Load() != nil || len(tx.schemas.undo) != 0 || tx.shards.Load() != nil {
		t.Fatal("refused serialization changed the actual original or entered native inputs")
	}
}
