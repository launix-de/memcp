/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestNativeGeneratedVectorBatchAssociationContract(t *testing.T) {
	both := [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(10)}, {scm.NewInt(2), scm.NewInt(20)}}
	second := [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(20)}}
	keyList := func(values ...scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewSlice(values)})
	}
	fast := scm.NewFastDictValue(1)
	fast.Set(scm.NewString("id"), scm.NewSlice([]scm.Scmer{scm.NewInt(1)}), nil)
	for _, test := range []struct {
		name   string
		batch  scm.Scmer
		want   [][]scm.Scmer
		commit bool
	}{
		{name: "pair_list_batch", batch: keyList(scm.NewInt(1), scm.NewInt(2)), want: nil},
		{name: "fast_dict_batch", batch: scm.NewFastDict(fast), want: second},
		{name: "scalar_column", batch: scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewInt(1)}), want: second},
		{name: "nil_batch", batch: scm.NewNil(), want: both},
		{name: "absent_column", batch: scm.NewSlice([]scm.Scmer{scm.NewString("other"), scm.NewSlice([]scm.Scmer{scm.NewInt(1)})}), want: both},
		// Callable assoc dictionaries return an odd trailing default. Native
		// get_assoc instead keeps its documented missing-key nil result.
		{name: "missing_key_ignores_callable_assoc_default", batch: scm.NewSlice([]scm.Scmer{scm.NewString("other"), scm.NewSlice([]scm.Scmer{scm.NewInt(1)}), scm.NewSlice([]scm.Scmer{scm.NewInt(1)})}), want: both},
		{name: "empty_column", batch: keyList(), want: both},
		{name: "null_column", batch: scm.NewSlice([]scm.Scmer{scm.NewString("id"), scm.NewNil()}), want: both},
		{name: "null_and_duplicate_keys", batch: keyList(scm.NewNil(), scm.NewInt(1), scm.NewInt(1)), want: second},
		{name: "commit_exact_original_decision", batch: keyList(scm.NewInt(1)), want: second, commit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, target := cacheMutationFixture(t, false)
			recipe := nativeGeneratedCacheRecipe(source, target, "vector_assoc_target", AfterDelete, "value", func(target scm.Scmer) scm.Scmer {
				return scm.NewSlice([]scm.Scmer{
					scm.NewSymbol("scan"), scm.NewSymbol("tx"), target,
					scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), newScanAccessSchema(scanAccessConsumerScan, nil, -1)}), listAst(), listAst(scm.NewString("id")),
					lambdaAst([]string{"key"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), scm.NewSymbol("key"), fkGetAssocExpr("OLD", "id")})),
					listAst(scm.NewString("$update")), lambdaAst([]string{"acc", "$update"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("$update")}), scm.NewSymbol("acc")})), scm.NewNil(), scm.NewNil(), scm.NewBool(false),
				})
			})
			if recipe.vectorTemplate.IsNil() {
				t.Fatal("actual generated template did not retain vector execution")
			}
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			operation, err := newNativeMutationBinding(tx, tx.Session)
			if err != nil {
				t.Fatal(err)
			}
			operation.runProducer(func(binding *TxContext) scm.Scmer {
				operation.beginStatement(source.schema)
				operation.admitStatementTable(source)
				operation.prepareStatement()
				header := source.selectGeneratedTriggerForInput(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}, nil)
				events, release := nativeRowTriggerInvocations(binding, []TriggerDescription{header}, true)
				defer release()
				event := events[0]
				scm.Apply(event.VectorFunc, test.batch, scm.NewNil(), txSessionScmer(event.invocation), txContextScmer(event.invocation))
				return scm.NewNil()
			})
			if tx.State != TxActive {
				t.Fatal("vector callback ended the original transaction")
			}
			assertSchemaCompositionRows(t, target, tx, []string{"id", "value"}, test.want)
			assertSchemaCompositionRows(t, source, tx, []string{"id", "value"}, both)
			assertSchemaCompositionRows(t, target, nil, []string{"id", "value"}, both)
			if test.commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				assertSchemaCompositionRows(t, target, nil, []string{"id", "value"}, test.want)
			} else {
				tx.Rollback()
				assertSchemaCompositionRows(t, target, nil, []string{"id", "value"}, both)
			}
			assertSchemaCompositionRows(t, source, nil, []string{"id", "value"}, both)
			if recipe.templateBuilds != 1 {
				t.Fatal("batch association lookup recompiled target-free template")
			}
		})
	}
}
