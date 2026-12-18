/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"github.com/launix-de/memcp/scm"
	"testing"
)

func generatedBulkValues(source *table, tx *TxContext, columns []string, assign func(int64) scm.Scmer) scm.Scmer {
	return withTableMutation([]*table{source}, nativeMutationDescriptor{event: nativeMutationUpdate, columns: columns}, tx, tx.Session, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		binding := scmerToTxContext(args[0])
		return source.scan(binding, newScanAccessSchema(scanAccessConsumerScan, nil, -1), nil, nil, scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewBool(true) }), []string{"id", "$update"}, scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			scm.Apply(args[2], scm.NewSlice([]scm.Scmer{scm.NewString("value"), assign(args[1].Int())}))
			return scm.NewInt(args[0].Int() + 1)
		}), scm.NewInt(0), scm.NewFunc(func(args ...scm.Scmer) scm.Scmer { return scm.NewInt(args[0].Int() + args[1].Int()) }), false)
	}))
}

func TestNativeGeneratedBulkCompilesOneTemplateAndKeepsNullRollback(t *testing.T) {
	source, _ := cacheMutationFixture(t, false)
	source.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(3), scm.NewNil()}, {scm.NewInt(4), scm.NewNil()}}, nil, scm.NewNil(), false, nil)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	calls, builds := 0, 0
	record := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if TableFromScmer(args[0]) != source || scmerToTxContext(args[3]).transactionState != tx.transactionState {
			panic("bulk event changed actual target/original T")
		}
		calls++
		return scm.NewNil()
	})
	recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, source, nativeGeneratedColumn(source, "value"), "bulk_template", AfterUpdate, func(target scm.Scmer) scm.Scmer {
		builds++
		return scm.NewSlice([]scm.Scmer{record, target, scm.NewSymbol("OLD"), scm.NewSymbol("NEW"), scm.NewSymbol("tx")})
	})
	template := recipe.template
	source.AddTrigger(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe})
	if n := generatedBulkValues(source, tx, []string{"value"}, func(id int64) scm.Scmer {
		if id%2 == 0 {
			return scm.NewNil()
		}
		return scm.NewInt(id * 5)
	}).Int(); n != 4 {
		t.Fatal("bulk source did not apply all four native rows")
	}
	want := [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(5)}, {scm.NewInt(2), scm.NewNil()}, {scm.NewInt(3), scm.NewInt(15)}, {scm.NewInt(4), scm.NewNil()}}
	assertSchemaCompositionRows(t, source, tx, []string{"id", "value"}, want)
	point := tx.CreateSavepoint()
	if n := generatedBulkValues(source, tx, []string{"value"}, func(int64) scm.Scmer { return scm.NewInt(99) }).Int(); n != 4 {
		t.Fatal("second bulk native rowcount changed")
	}
	tx.RollbackToSavepoint(point)
	assertSchemaCompositionRows(t, source, tx, []string{"id", "value"}, want)
	if calls != 8 || builds != 1 || recipe.templateBuilds != 1 || recipe.template != template || source.Triggers[0].nativeGeneratedBinding != nil {
		t.Fatal("per-row selection compiled/rebuilt template or leaked event code")
	}
	tx.Rollback()
	assertSchemaCompositionRows(t, source, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(10)}, {scm.NewInt(2), scm.NewInt(20)}, {scm.NewInt(3), scm.NewNil()}, {scm.NewInt(4), scm.NewNil()}})
}

func TestNativeGeneratedLateHeaderRegistrationStaysLiveDuringBulk(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	first, later, lateBuilds := 0, 0, 0
	var lateRecipe *nativeGeneratedTriggerRecipe
	recordLate := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if TableFromScmer(args[0]) != target || scmerToTxContext(args[2]).transactionState != tx.transactionState {
			panic("late actual target/original T lost")
		}
		later++
		return scm.NewNil()
	})
	recordFirst := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		first++
		if first == 1 {
			lateRecipe = nativeGeneratedCacheRecipe(source, target, "late_generated_template", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer {
				lateBuilds++
				return scm.NewSlice([]scm.Scmer{recordLate, target, scm.NewSymbol("NEW"), scm.NewSymbol("tx")})
			})
			source.installComputeDependencyTrigger(TriggerDescription{Name: lateRecipe.name, Timing: lateRecipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(lateRecipe.body), nativeRecipe: lateRecipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse})
		}
		return scm.NewNil()
	})
	recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, source, nativeGeneratedColumn(source, "value"), "first_generated_template", AfterUpdate, func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), target, scm.NewSlice([]scm.Scmer{recordFirst})})
	})
	source.AddTrigger(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe})
	if n := generatedBulkValues(source, tx, []string{"value"}, func(id int64) scm.Scmer { return scm.NewInt(id * 5) }).Int(); n != 2 {
		t.Fatal("late-registration source rowcount changed")
	}
	if first != 2 || later != 1 || lateBuilds != 1 || lateRecipe.templateBuilds != 1 || recipe.templateBuilds != 1 {
		t.Fatalf("live header/template construction counts=%d/%d/%d", first, later, lateBuilds)
	}
	assertStatementAdmissionRows(t, source, tx, 5, 10)
	tx.Rollback()
	assertStatementAdmissionRows(t, source, nil, 10, 20)
}

func TestNativeGeneratedTemplateKeepsFourOuterNumberedSlotsAndSealsEvent(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	child := []scm.Scmer{scm.NewSymbol("list")}
	for i := 0; i < 4; i++ {
		child = append(child, scm.NewSlice([]scm.Scmer{scm.NewSymbol("outer"), scm.NewInt(1), scm.NewNthLocalVar(scm.NthLocalVar(i))}))
	}
	recipe := nativeGeneratedCacheRecipe(source, target, "numbered_original_frame", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer {
		nested := scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice(nil), scm.NewSlice(child)})
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), target, scm.NewSlice([]scm.Scmer{nested}), scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSymbol("$native_generated_target")})})
	})
	if recipe.template.Proc().NumVars < 5 || len(recipe.template.Proc().Params.Slice()) != 5 || recipe.template.Proc().Params.Slice()[4].SymbolEquals("$native_generated_target") {
		t.Fatal("template changed original frame or captured existing symbol")
	}
	header := source.selectGeneratedTriggerForInput(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}, nil)
	events, release := nativeRowTriggerInvocations(nil, []TriggerDescription{header}, true)
	args := []scm.Scmer{scm.NewInt(11), scm.NewInt(12), scm.NewInt(13), scm.NewInt(14)}
	value := scm.Apply(events[0].Func, args...).Slice()
	if TableFromScmer(value[0]) != target || !scm.Equal(value[1], scm.NewSlice(args)) || !value[2].SymbolEquals("$native_generated_target") {
		t.Fatal("fifth target slot shifted original child scope or quoted data")
	}
	release()
	generatedExpectRefusal(t, "event has finished", func() { scm.Apply(events[0].Func, args...) })
}

func TestNativeGeneratedVectorTemplateBindsActualFifthTargetAndOriginalTx(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	recipe := nativeGeneratedCacheRecipe(source, target, "vector_target_template", AfterDelete, "value", func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{
			scm.NewSymbol("scan"), scm.NewSymbol("tx"), target,
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), newScanAccessSchema(scanAccessConsumerScan, nil, -1)}), listAst(), listAst(scm.NewString("id")),
			lambdaAst([]string{"key"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), scm.NewSymbol("key"), fkGetAssocExpr("OLD", "id")})),
			listAst(scm.NewString("$update")), lambdaAst([]string{"acc", "$update"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("$update")}), scm.NewSymbol("acc")})), scm.NewNil(), scm.NewNil(), scm.NewBool(false),
		})
	})
	if recipe.vectorTemplate.IsNil() {
		t.Fatal("common vectorizer disabled private template instead of binding its frame")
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
		old := source.rowsToColumnar([]dataset{{scm.NewInt(1), scm.NewInt(10)}})
		scm.Apply(event.VectorFunc, old, scm.NewNil(), txSessionScmer(event.invocation), txContextScmer(event.invocation))
		return scm.NewNil()
	})
	assertSchemaCompositionRows(t, target, tx, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(20)}})
	assertStatementAdmissionRows(t, target, nil, 10, 20)
	tx.Rollback()
	assertStatementAdmissionRows(t, target, nil, 10, 20)
	if recipe.templateBuilds != 1 {
		t.Fatal("vector execution recompiled private template")
	}
}
