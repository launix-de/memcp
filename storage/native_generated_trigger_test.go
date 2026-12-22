/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func generatedExpectRefusal(t *testing.T, contains string, action func()) {
	t.Helper()
	var failure any
	func() { defer func() { failure = recover() }(); action() }()
	if failure == nil || !strings.Contains(fmt.Sprint(failure), contains) {
		t.Fatalf("expected %q refusal, got %v", contains, failure)
	}
}

func generatedEventForTest(t *testing.T, source *table, header TriggerDescription, input *nativeMutationInput) TriggerDescription {
	t.Helper()
	header = source.selectGeneratedTriggerForInput(header, input)
	events, release := nativeRowTriggerInvocations(nil, []TriggerDescription{header}, true)
	t.Cleanup(release)
	if len(events) != 1 || events[0].Func.IsNil() {
		t.Fatal("actual native event did not acquire its target")
	}
	return events[0]
}

func TestNativeGeneratedRecipeCopiesOnlyOwnedExecutableTargets(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	col := nativeGeneratedColumn(target, "value")
	literal := scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), scm.NewSlice([]scm.Scmer{scm.NewString("native-table-v1"), scm.NewString(""), scm.NewString(""), scm.NewString("unchanged")})})
	child := scm.NewProcStruct(scm.Proc{Params: scm.NewSlice(nil), Body: literal, En: &scm.Globalenv})
	recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedCache, source, col, "owned-targets", AfterUpdate, func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), literal, child, target,
			scm.NewSlice([]scm.Scmer{scm.NewSymbol("lambda"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("x")}), target})})
	})
	before := recipe.body
	bound := recipe.bindBody(NewTableScmer(target))
	if len(recipe.sites) != 2 || recipe.body != before || bound == before || bound.Slice()[1] != literal || bound.Slice()[2] != child || TableFromScmer(bound.Slice()[3]) != target || TableFromScmer(bound.Slice()[4].Slice()[2]) != target {
		t.Fatal("recipe binding changed data/child identity or lost one target")
	}
	if recipe.body.Slice()[3] != recipe.marker || recipe.body.Slice()[4].Slice()[2] != recipe.marker {
		t.Fatal("binding escaped into shared recipe")
	}
	generatedExpectRefusal(t, "no executable target", func() {
		newNativeGeneratedTriggerRecipe(nativeGeneratedCache, source, col, "quoted", AfterUpdate, func(marker scm.Scmer) scm.Scmer { return scm.NewSlice([]scm.Scmer{scm.NewSymbol("quote"), marker}) })
	})
}

// Exercise actual native producer/child-Tx dispatch and the existing original-T
// decision barrier; the callback obtains its target only through the bound slot.
func TestNativeGeneratedEventTargetUsesOriginalDecisionAndDoesNotEscape(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		t.Run(fmt.Sprint(foreign), func(t *testing.T) {
			source, target := cacheMutationFixture(t, foreign)
			tx := statementAdmissionTransaction(false)
			defer rollbackStatementAdmissionTransaction(tx)
			calls := 0
			mirror := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
				actual := TableFromScmer(args[0])
				binding := scmerToTxContext(args[4])
				if actual != target || binding.transactionState != tx.transactionState {
					panic("wrong actual generated target/owner")
				}
				id, _ := args[2].FastDict().Get(scm.NewString("id"))
				value, _ := args[2].FastDict().Get(scm.NewString("value"))
				calls++
				return statementAdmissionUpdate(actual, binding, id.Int(), value.Int())
			})
			recipe := nativeGeneratedCacheRecipe(source, target, "generated_mirror", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer {
				return scm.NewSlice([]scm.Scmer{mirror, target, scm.NewSymbol("OLD"), scm.NewSymbol("NEW"), scm.NewSymbol("session"), scm.NewSymbol("tx")})
			})
			source.AddTrigger(TriggerDescription{Name: recipe.name, Timing: AfterUpdate, IsSystem: true, Priority: 100,
				Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse})
			header := source.Triggers[0].Func
			statementAdmissionUpdate(source, tx, 1, 17)
			assertStatementAdmissionRows(t, source, tx, 17, 20)
			assertStatementAdmissionRows(t, target, tx, 17, 20)
			assertStatementAdmissionRows(t, target, nil, 10, 20)
			sp := tx.CreateSavepoint()
			statementAdmissionUpdate(source, tx, 2, 29)
			assertStatementAdmissionRows(t, target, tx, 17, 29)
			tx.RollbackToSavepoint(sp)
			assertStatementAdmissionRows(t, target, tx, 17, 20)
			selected := source.GetTriggers(AfterUpdate, nil, nativeInternalTriggers, nil)
			selected, finishSelected := nativeRowTriggerInvocations(nil, selected, true)
			if len(selected) != 1 || selected[0].nativeGeneratedBinding == nil || selected[0].Func == header || source.Triggers[0].nativeGeneratedBinding != nil || source.Triggers[0].Func != header {
				t.Fatal("generated binding escaped event copy")
			}
			if _, err := json.Marshal(selected[0]); err == nil {
				t.Fatal("event-owned handle serialized")
			}
			finishSelected()
			GlobalCache.Stop()
			defer resumeOwnershipTestCache()
			if keytableCleanup(target, nil) {
				t.Fatal("original-T target pin did not survive producer drain")
			}
			tx.Rollback()
			assertStatementAdmissionRows(t, source, nil, 10, 20)
			assertStatementAdmissionRows(t, target, nil, 10, 20)
			if calls != 2 || !keytableCleanup(target, nil) {
				t.Fatal("callbacks/decision did not release actual target")
			}
		})
	}
}

func TestNativeGeneratedSnapshotIsFreshAndFourFrame(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	recipe := nativeGeneratedCacheRecipe(source, target, "fresh", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer {
		// Nested lexical closure must continue to see the ORIGINAL four outer slots.
		return scm.NewSlice([]scm.Scmer{scm.NewSymbol("list"), target, scm.NewSymbol("OLD"), scm.NewSymbol("NEW"), scm.NewSymbol("session"), scm.NewSymbol("tx")})
	})
	header := TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}
	one := generatedEventForTest(t, source, header, nil)
	two := generatedEventForTest(t, source, header, nil)
	a := []scm.Scmer{scm.NewInt(11), scm.NewInt(12), scm.NewInt(13), scm.NewInt(14)}
	result := scm.Apply(one.Func, a...).Slice()
	if one.Func == two.Func || len(result) != 5 || TableFromScmer(result[0]) != target {
		t.Fatal("event code/target is not fresh")
	}
	for i := range a {
		if result[i+1] != a[i] {
			t.Fatal("four-frame slot shifted")
		}
	}
	if header.nativeGeneratedBinding != nil || header.Func == one.Func || !header.VectorFunc.IsNil() {
		t.Fatal("event code retained on header")
	}
}

func TestNativeGeneratedAcquireFailureAndWrongOwnerReleaseExactly(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	recipe := nativeGeneratedCacheRecipe(source, target, "acquire", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer { return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), target}) })
	pins := 0
	header := TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: func(*TxContext) bool { pins++; return true }, Release: func() { pins-- }}
	selected := source.selectGeneratedTriggerForInput(header, nil)
	if !selected.acquireTarget(nil) || pins != 1 {
		t.Fatal("acquisition missing")
	}
	selected.bindGeneratedTriggerAfterAcquire(nil)
	selected.releaseTarget()
	wrong := source.selectGeneratedTriggerForInput(header, nil)
	other := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(other)
	wrong.nativeGeneratedOwner = other.transactionState
	if !wrong.acquireTarget(nil) {
		t.Fatal("failure fixture did not acquire original pin")
	}
	generatedExpectRefusal(t, "another transaction", func() { wrong.bindGeneratedTriggerAfterAcquire(nil) })
	if pins != 0 {
		t.Fatal("current failing acquisition leaked or released twice")
	}
	selected.Acquire = func(*TxContext) bool { return false }
	if selected.acquireTarget(nil) || pins != 0 {
		t.Fatal("failed acquire obtained authority")
	}

}

func TestNativeGeneratedRecipeCannotAuthorizeAnotherInputOrRemoteCache(t *testing.T) {
	source, target := cacheMutationFixture(t, true)
	recipe := nativeGeneratedCacheRecipe(source, target, "input_owner", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer { return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), target}) })
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	other := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(other)
	header := TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}
	input := &nativeMutationInput{owner: tx.transactionState}
	selected := source.selectGeneratedTriggerForInput(header, input)
	generatedExpectRefusal(t, "another transaction", func() { nativeRowTriggerInvocations(other, []TriggerDescription{selected}, true) })
	tx.remoteInvocation = true
	operation, err := newNativeMutationBinding(tx, tx.Session)
	if err != nil {
		t.Fatal(err)
	}
	defer operation.finishProducer()
	generatedExpectRefusal(t, "original local native producer", func() { target.retainCacheMutationTarget(operation.invocation) })
	if selected.nativeGeneratedOwner != tx.transactionState || recipe.templateBuilds != 1 {
		t.Fatal("input source or setup template ownership missing")
	}
}

func generatedSelfFixture(t *testing.T) (*table, *column) {
	t.Helper()
	source, _ := cacheMutationFixture(t, false)
	col := nativeGeneratedColumn(source, "value")
	col.OrcSortCols = []string{"id"}
	col.OrcMapCols = []string{"value"}
	col.OrcMapReduceFn = lambdaAst([]string{"acc", "set", "value"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), scm.NewSymbol("acc"), scm.NewSymbol("value")}))
	return source, col
}

func TestNativeGeneratedSelfCodecRestoresOnlyExactOwnerRecipe(t *testing.T) {
	source, col := generatedSelfFixture(t)
	for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
		for _, legacy := range []bool{false, true} {
			target := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(source.schema.Name), scm.NewBool(false), scm.NewString(source.Name), scm.NewBool(false)})
			if !legacy {
				target = scm.NewSlice(append(target.Slice(), scm.NewSymbol("tx")))
			}
			header := TriggerDescription{Name: ".orc:" + source.Name + ":" + col.Name + "|" + timing.String(), Timing: timing, IsSystem: true, Priority: 100, Func: buildFKProc(source.orcInvalidationTriggerBodyForTarget(col.Name, col, timing, target))}
			encoded, err := json.Marshal(header)
			if err != nil {
				t.Fatal(err)
			}
			var restored TriggerDescription
			if err := json.Unmarshal(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			original := restored.Func
			if !source.decodeNativeORCSelfRecipe(&restored) || restored.nativeRecipe == nil || restored.Func != original {
				t.Fatal("strict decoder changed retained codec or missed native recipe")
			}
			event := generatedEventForTest(t, source, restored, nil)
			if event.nativeGeneratedBinding.target != source || restored.nativeGeneratedBinding != nil {
				t.Fatal("reload retained event target")
			}
			encodedAgain, err := json.Marshal(restored)
			if err != nil || string(encodedAgain) != string(encoded) {
				t.Fatal("decoder modified durable codec")
			}
		}
	}
}

func TestNativeGeneratedSelfCodecRefusesForeignUnknownAndCapturedPrograms(t *testing.T) {
	source, col := generatedSelfFixture(t)
	timing := AfterUpdate
	base := TriggerDescription{Name: ".orc:" + source.Name + ":" + col.Name + "|" + timing.String(), Timing: timing, IsSystem: true, Priority: 100}
	canonical := source.orcInvalidationTriggerBody(col.Name, col, timing)
	for _, kind := range []string{"unknown", "extra-effect", "foreign-table", "captured-table", "wrong-frame", "async"} {
		t.Run(kind, func(t *testing.T) {
			header := base
			header.Func = buildFKProc(canonical)
			switch kind {
			case "unknown":
				header.Func = scm.NewSymbol("obsolete_unrecognized_program")
			case "extra-effect":
				header.Func = buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), canonical, scm.NewInt(1)}))
			case "foreign-table":
				header.Func = buildFKProc(source.orcInvalidationTriggerBodyForTarget(col.Name, col, timing, scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString("other"), scm.NewString(source.Name)})))
			case "captured-table":
				proc := *header.Func.Proc()
				proc.En = &scm.Env{Vars: scm.Vars{scm.Symbol("table"): scm.NewFunc(func(...scm.Scmer) scm.Scmer { return scm.NewNil() })}, Outer: &scm.Globalenv}
				header.Func = scm.NewProc(&proc)
			case "wrong-frame":
				proc := *header.Func.Proc()
				proc.NumVars = 5
				header.Func = scm.NewProc(&proc)
			case "async":
				header.Async = true
			}
			generatedExpectRefusal(t, "unsupported persisted native ORC", func() { source.decodeNativeORCSelfRecipe(&header) })
		})
	}
	user := base
	user.IsSystem = false
	user.Func = scm.NewSymbol("user_program")
	if source.decodeNativeORCSelfRecipe(&user) || user.nativeRecipe != nil {
		t.Fatal("native slot reader admitted user callback")
	}
}

func TestNativeGeneratedCacheRestoreStaysInertUntilActualProducer(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	registerInvalidationPropagationTrigger(".cache:", source, target, "value", target.acquireCacheUseForTrigger, target.releaseCacheUse)
	if len(source.Triggers) != 1 || source.Triggers[0].nativeRecipe == nil {
		t.Fatal("native producer omitted recipe")
	}
	header := source.Triggers[0]
	data, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var restored TriggerDescription
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.nativeRecipe != nil || restored.cacheTarget != nil || !restored.needsRegeneration || restored.Acquire == nil || restored.Acquire(nil) {
		t.Fatal("restored cache header obtained target authority")
	}
	source.Triggers[0] = restored
	registerInvalidationPropagationTrigger(".cache:", source, target, "value", target.acquireCacheUseForTrigger, target.releaseCacheUse)
	if source.Triggers[0].nativeRecipe == nil || source.Triggers[0].cacheTarget != target || source.Triggers[0].needsRegeneration {
		t.Fatal("actual producer did not replace inert cache header")
	}
}

func TestNativeGeneratedAllMaintenanceBuildersPublishExplicitTargetSlots(t *testing.T) {
	t.Run("cache-builders", func(t *testing.T) {
		source, target := cacheMutationFixture(t, false)
		cols := []string{"id"}
		mapCols := listAst(scm.NewString("value"))
		reduce := lambdaAst([]string{"acc", "value"}, scm.NewSlice([]scm.Scmer{scm.NewSymbol("+"), scm.NewSymbol("acc"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("if"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("nil?"), scm.NewSymbol("value")}), scm.NewInt(0), scm.NewInt(1)})}))
		for _, timing := range []TriggerTiming{AfterInsert, AfterUpdate, AfterDelete} {
			builders := []func(scm.Scmer) scm.Scmer{
				func(target scm.Scmer) scm.Scmer {
					return buildIncrementalBody(target, ".derived_input", "value", scanJoinInfo{srcCols: cols, inputCols: cols}, mapCols, reduce, timing)
				},
				func(target scm.Scmer) scm.Scmer {
					return buildSelectiveInvalidationBody(target, ".derived_input", "value", cols, cols, nil, timing)
				},
				func(target scm.Scmer) scm.Scmer {
					return buildSelectiveORCInvalidationBody(target, ".derived_input", "value", cols, cols, cols, nil, timing)
				},
			}
			for _, build := range builders {
				recipe := nativeGeneratedCacheRecipe(source, target, "explicit", timing, "value", build)
				if len(recipe.sites) == 0 {
					t.Fatal("producer emitted no target")
				}
				bound := recipe.bindBody(NewTableScmer(target))
				if bound == recipe.body {
					t.Fatal("producer reused shared target operand")
				}
			}
		}
	})
	t.Run("self-builder", func(t *testing.T) {
		self, col := generatedSelfFixture(t)
		self.registerORCSelfTriggers(col.Name)
		if len(self.Triggers) != 3 {
			t.Fatal("native ORC self owner lost a timing")
		}
		for _, header := range self.Triggers {
			if header.nativeRecipe == nil || header.nativeGeneratedBinding != nil {
				t.Fatal("native self header has wrong recipe lifetime")
			}
			event := generatedEventForTest(t, self, header, nil)
			if event.nativeGeneratedBinding.target != self {
				t.Fatal("self producer resolved a different target")
			}
		}
	})
}

func TestNativeGeneratedRuntimeOnlySelfFollowsItsDeclarationLifetime(t *testing.T) {
	source, col := generatedSelfFixture(t)
	col.RuntimeOnly = true
	source.registerORCSelfTriggers(col.Name)
	for _, header := range source.Triggers {
		if !schemaRuntimeTrigger(header) {
			t.Fatal("runtime-only ORC declaration leaked a durable self header")
		}
	}
	if len(schemaLogicalTriggers(source.Triggers)) != 0 {
		t.Fatal("logical catalog retained runtime-only generated self")
	}
	col.RuntimeOnly = false
	if len(schemaLogicalTriggers(source.Triggers)) != 3 {
		t.Fatal("durable ORC declaration lost its self headers")
	}
}

func TestNativeGeneratedDecodeDestinationCannotKeepEventGrant(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	recipe := nativeGeneratedCacheRecipe(source, target, "destination", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer { return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), target}) })
	bound := generatedEventForTest(t, source, TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}, nil)
	data := []byte(`{"name":"ordinary","timing":"after_update","func":null}`)
	if err := json.Unmarshal(data, &bound); err != nil {
		t.Fatal(err)
	}
	if bound.nativeRecipe != nil || bound.nativeGeneratedBinding != nil || bound.nativeGeneratedOwner != nil || bound.cacheTarget != nil || bound.Acquire != nil || bound.Release != nil || bound.invocation != nil {
		t.Fatal("reused decode destination retained runtime authority")
	}
}

func TestNativeGeneratedEventCannotEnterAnyHeaderPublisher(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	recipe := nativeGeneratedCacheRecipe(source, target, "no_publish", AfterUpdate, "value", func(target scm.Scmer) scm.Scmer { return scm.NewSlice([]scm.Scmer{scm.NewSymbol("begin"), target}) })
	header := TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe, cacheTarget: target, Acquire: target.acquireCacheUseForTrigger, Release: target.releaseCacheUse}
	selected := generatedEventForTest(t, source, header, nil)
	for _, publish := range []func(TriggerDescription){source.AddTrigger, source.installComputeDependencyTrigger, func(tr TriggerDescription) { source.replaceTrigger(tr) }} {
		generatedExpectRefusal(t, "cannot be published", func() { publish(selected) })
		if len(source.Triggers) != 0 {
			t.Fatal("event was published before refusal")
		}
	}
}

func TestNativeGeneratedUnenrolledSelfBindingDoesNotMintCoordinates(t *testing.T) {
	db := newDatabase()
	db.Name = "unenrolled_generated_source"
	col := &column{Name: "running", OrcSortCols: []string{"id"}, OrcMapReduceFn: lambdaAst([]string{"acc", "set", "value"}, scm.NewSymbol("acc"))}
	actual := &table{schema: db, Name: "items", Columns: []*column{col}}
	timing := AfterUpdate
	target := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(db.Name), scm.NewBool(false), actual.nativeAddressExpression(), scm.NewBool(false), scm.NewSymbol("tx")})
	header := TriggerDescription{Name: ".orc:items:running|" + timing.String(), Timing: timing, IsSystem: true, Priority: 100, Func: buildFKProc(actual.orcInvalidationTriggerBodyForTarget(col.Name, col, timing, target))}
	if !actual.decodeNativeORCSelfRecipe(&header) {
		t.Fatal("known unenrolled self recipe not recognized")
	}
	event := generatedEventForTest(t, actual, header, nil)
	if db.incarnationID() != "" || db.Incarnation != "" || actual.RuntimeIdentity != "" || event.nativeGeneratedBinding.target != actual {
		t.Fatal("read-time recipe binding minted or guessed identity")
	}
	// This compile-only check makes no native row-access claim. Ordinary
	// input/endpoint authority must still be supplied by the caller owner.
}

func TestNativeGeneratedGenuine7291UpdateSelfGuardDecodesWithoutExecuting(t *testing.T) {
	source, col := generatedSelfFixture(t)
	// Genuine producer's four-argument table ABI and pre-NULL-presence guard.
	target := scm.NewSlice([]scm.Scmer{scm.NewSymbol("table"), scm.NewString(source.schema.Name), scm.NewBool(false), scm.NewString(source.Name), scm.NewBool(false)})
	current := source.orcInvalidationTriggerBodyForTarget(col.Name, col, AfterUpdate, target)
	old := nativeORCSelf7291UpdateBody(mergeUniqueStrings(col.OrcSortCols, col.OrcFilterCols, col.OrcMapCols), current.Slice()[2])
	header := TriggerDescription{Name: ".orc:" + source.Name + ":" + col.Name + "|" + AfterUpdate.String(), Timing: AfterUpdate, IsSystem: true, Priority: 100, Func: buildFKProc(old)}
	bytes, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	var restored TriggerDescription
	if err := json.Unmarshal(bytes, &restored); err != nil {
		t.Fatal(err)
	}
	original := restored.Func
	if !source.decodeNativeORCSelfRecipe(&restored) || restored.Func != original || restored.nativeRecipe == nil {
		t.Fatal("attested 7291 guard did not decode inertly")
	}
	// Regenerated runtime template owns the current NULL-presence guard, while
	// the durable codec and arbitrary unknown variants retain distinct meanings.
	expected := source.orcInvalidationTriggerBodyForTarget(col.Name, col, AfterUpdate, restored.nativeRecipe.marker)
	if !scm.Equal(restored.nativeRecipe.body, expected) {
		t.Fatal("legacy decoder revived obsolete NULL guard")
	}
	bad := header
	bad.Func = buildFKProc(scm.NewSlice([]scm.Scmer{scm.NewSymbol("if"), scm.NewBool(true), current.Slice()[2], scm.NewBool(true)}))
	generatedExpectRefusal(t, "unsupported persisted native ORC", func() { source.decodeNativeORCSelfRecipe(&bad) })
}

// The original native declaration/input owns an unpublished constructor. A
// fresh public directory lookup is neither its source nor its authority.
func TestNativeGeneratedPrivateConstructorKeepsActualOriginalInput(t *testing.T) {
	anchor, _ := createDurabilityTestTable(t, "generated-private-input", 0)
	tx := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(tx)
	definitions := scm.NewSlice([]scm.Scmer{
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("id"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
		scm.NewSlice([]scm.Scmer{scm.NewString("column"), scm.NewString("value"), scm.NewString("INT"), scm.NewSlice(nil), scm.NewSlice(nil)}),
	})
	if !nativeCreateTable(scm.NewString(anchor.schema.Name), scm.NewString("pending_generated"), definitions, scm.NewSlice([]scm.Scmer{scm.NewString("engine"), scm.NewString("safe")}), scm.NewBool(false), txContextScmer(tx)).Bool() {
		t.Fatal("actual original constructor was not created")
	}
	constructor := anchor.schema.GetTableForTx("pending_generated", false, tx)
	col := nativeGeneratedColumn(constructor, "value")
	if col == nil {
		t.Fatal("actual private declaration missing")
	}
	calls := 0
	record := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if TableFromScmer(args[0]) != constructor || scmerToTxContext(args[2]).transactionState != tx.transactionState {
			panic("private callback changed actual source/transaction")
		}
		value, _ := args[1].FastDict().Get(scm.NewString("value"))
		if value.Int() != 17 {
			panic("private callback lost full NEW value")
		}
		calls++
		return scm.NewNil()
	})
	recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, constructor, col, "native-private-input", AfterInsert, func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{record, target, scm.NewSymbol("NEW"), scm.NewSymbol("tx")})
	})
	constructor.AddTrigger(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe})
	if anchor.schema.GetTableForTx("pending_generated", false, tx) != constructor || anchor.schema.GetTable("pending_generated") != nil {
		t.Fatal("fixture is not an actual original-only constructor")
	}
	constructor.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(17)}}, nil, scm.NewNil(), false, nil, tx)
	assertSchemaCompositionRows(t, constructor, tx, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(1), scm.NewInt(17)}})
	if calls != 1 || constructor.Triggers[0].nativeGeneratedBinding != nil {
		t.Fatal("private input lost callback or leaked event")
	}
	tx.Rollback()
	if anchor.schema.GetTable("pending_generated") != nil {
		t.Fatal("native source binding retained an unaccepted public declaration")
	}
}

func TestNativeGeneratedScopedCallerSourceKeepsExistingLifetime(t *testing.T) {
	anchor, _ := scopedCheckpointFixture(t, "generated-scoped-input")
	scope := scopedCheckpointScope(t)
	target := scopedCheckpointCreate(t, anchor.schema, ".generated-owned", scope, false)
	col := nativeGeneratedColumn(target, "payload")
	calls := 0
	record := scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
		if TableFromScmer(args[0]) != target || !scope.owns(target) {
			panic("scoped generated source lost original owner")
		}
		value, _ := args[1].FastDict().Get(scm.NewString("payload"))
		if value.String() != "owned-seven" {
			panic("scoped NEW payload lost")
		}
		calls++
		return scm.NewNil()
	})
	recipe := newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, target, col, "native-scoped-input", AfterInsert, func(target scm.Scmer) scm.Scmer {
		return scm.NewSlice([]scm.Scmer{record, target, scm.NewSymbol("NEW")})
	})
	target.AddTrigger(TriggerDescription{Name: recipe.name, Timing: recipe.timing, IsSystem: true, Priority: 100, Func: buildFKProc(recipe.body), nativeRecipe: recipe})
	target.Insert([]string{"id", "payload"}, [][]scm.Scmer{{scm.NewInt(7), scm.NewString("owned-seven")}}, nil, scm.NewNil(), false, nil)
	assertScopedCheckpointRows(t, target, []scopedCheckpointRow{{7, "owned-seven"}})
	if calls != 1 {
		t.Fatal("scoped input callback did not execute once")
	}
	scope.close()
	if scope.owns(target) || anchor.schema.GetTable(target.Name) != nil {
		t.Fatal("bound event extended lexical scope publication")
	}
}

// Actual accepted retirement can detach a cache while an existing lifetime pin
// retains its old generation. Acquire may retain it; no NEW mutation input may
// adopt it through a replacement's spelling. Those are different contracts.
func TestNativeGeneratedRetainedCacheUsesAcquireAndNewInputRefusesReplacement(t *testing.T) {
	source, cache, col, _ := catalogRuntimeDropFixture(t, "generated-target-binding")
	headers := source.GetTriggers(AfterUpdate, nil, nativeInternalTriggers, nil)
	var selected *TriggerDescription
	for i := range headers {
		if headers[i].nativeRecipe != nil && headers[i].cacheTarget == cache {
			selected = &headers[i]
			break
		}
	}
	if selected == nil {
		t.Fatal("actual native dependency factory missing")
	}
	if !cache.acquireColumnCacheUse(col) {
		t.Fatal("cannot retain actual old column generation")
	}
	held := true
	defer func() {
		if held {
			cache.releaseColumnCacheUse(col)
		}
	}()
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	DropTable(tx, source.schema.Name, source.Name, false)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	replacement, _ := CreateTable(nil, source.schema.Name, cache.Name, Cache, false)
	replacement.RuntimeOnly = true
	replacement.CreateColumn(nil, "id", "INT", nil, nil)
	replacement.CreateColumn(nil, "value", "INT", nil, nil)
	replacement.Insert([]string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}}, nil, scm.NewNil(), false, nil)
	defer func() { DropTable(nil, replacement.schema.Name, replacement.Name, true); GlobalCache.Stat() }()
	if !selected.acquireTarget(nil) {
		t.Fatal("existing native Acquire refused its held old generation")
	}
	selected.bindGeneratedTriggerAfterAcquire(nil)
	selected.releaseTarget()
	if selected.nativeGeneratedBinding.target != cache || replacement == cache {
		t.Fatal("event retargeted the replacement")
	}
	fresh := statementAdmissionTransaction(false)
	defer rollbackStatementAdmissionTransaction(fresh)
	operation, err := newNativeMutationBinding(fresh, fresh.Session)
	if err != nil {
		t.Fatal(err)
	}
	defer operation.finishProducer()
	generatedExpectRefusal(t, "current physical target", func() { cache.retainCacheMutationTarget(operation.invocation) })
	assertSchemaCompositionRows(t, replacement, nil, []string{"id", "value"}, [][]scm.Scmer{{scm.NewInt(2), scm.NewInt(9)}})
	cache.releaseColumnCacheUse(col)
	held = false
	GlobalCache.Stat()
}

func TestGeneratedInvalidationRetainsEveryBatchWaveAndUpdateGuard(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	shard := target.ActiveShards()[0]
	proxy, _ := newAdaptiveLookupProxyForTest(2)
	proxy.shard, proxy.colName = shard, "value"
	shard.columns["value"] = proxy
	waves := 0
	target.AddTrigger(TriggerDescription{Name: "observe_wave", Timing: AfterInvalidate, IsSystem: true,
		Func: scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			waves++
			return scm.NewBool(true)
		})})
	func() {
		source.schema.schemalock.Lock()
		defer source.schema.schemalock.Unlock()
		target.registerComputeTriggersWithRefs("value", scm.NewNil(), []scanJoinInfo{{
			schema: source.schema.Name, table: source.Name, mapCols: []string{"value"},
		}}, computeSources{})
	}()
	rows := []dataset{{scm.NewInt(1), scm.NewInt(0)}, {scm.NewInt(2), scm.NewInt(0)}}
	source.ExecuteTriggersBatch(AfterInsert, rows, false, nil, nil)
	if waves != 2 {
		t.Fatalf("two inserts generated %d invalidations", waves)
	}
	source.ExecuteTriggersBatch(AfterDelete, rows, true, nil, nil)
	if waves != 4 {
		t.Fatalf("two deletes left %d cumulative invalidations", waves)
	}
	source.ExecuteTriggers(AfterUpdate, rows[0], rows[1], nil, nil)
	if waves != 4 {
		t.Fatal("an unrelated column invalidated the cache")
	}
	source.ExecuteTriggers(AfterUpdate, rows[1], dataset{scm.NewInt(2), scm.NewNil()}, nil, nil)
	if waves != 5 {
		t.Fatalf("changing zero to NULL left %d cumulative invalidations", waves)
	}
}

func TestNestedSavepointsKeepIndependentShardJournals(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	a, b := source.ActiveShards()[0], target.ActiveShards()[0]
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.AddToDeleteMask(a, 0)
	first := tx.CreateSavepoint()
	tx.AddToDeleteMask(b, 0)
	second := tx.CreateSavepoint()
	tx.AddToDeleteMask(a, 1)
	tx.AddToDeleteMask(b, 1)
	tx.RollbackToSavepoint(second)
	for _, shard := range []*storageShard{a, b} {
		st := tx.getShardTx(shard)
		if st == nil || !st.DeleteMask.Get(0) || st.DeleteMask.Get(1) {
			t.Fatal("inner rollback lost prior work or retained later work")
		}
	}
	tx.RollbackToSavepoint(first)
	if st := tx.getShardTx(b); st != nil && (st.DeleteMask.Get(0) || st.DeleteMask.Get(1)) {
		t.Fatal("outer rollback retained changes on a later participant")
	}
	if st := tx.getShardTx(a); st == nil || !st.DeleteMask.Get(0) || st.DeleteMask.Get(1) {
		t.Fatal("outer rollback changed the original shard boundary")
	}
}

func TestSavepointIncludesRepartitionOnlyShards(t *testing.T) {
	source, target := cacheMutationFixture(t, false)
	a, b := source.ActiveShards()[0], target.ActiveShards()[0]
	tx := NewTxContext(TxACID)
	defer tx.Rollback()
	tx.AddToDeleteMask(a, 0)
	tx.repartitionDeletes = []repartitionDeleteAction{{source, a, 0}, {target, b, 0}, {target, b, 1}}
	before := tx.CreateSavepoint()
	tx.AddToDeleteMask(b, 1)
	tx.repartitionDeletes = append(tx.repartitionDeletes, repartitionDeleteAction{source, a, 1})
	after := tx.CreateSavepoint()

	// The distributed view must carry both the ordinary and repartition
	// journals, including the shard that initially had no ordinary writes.
	remote := Savepoint{remote: map[string]scm.Scmer{"participant": before.clusterView()}}
	for _, sp := range []Savepoint{before, remote} {
		saved := sp.physicalLens()
		if len(saved) != 2 || saved[a.uuid] != (shardSavepoint{DeleteLen: 1, RepartitionLen: 1}) ||
			saved[b.uuid] != (shardSavepoint{RepartitionLen: 2}) {
			t.Fatalf("wrong initial journal lengths: %v", saved)
		}
	}
	saved := after.physicalLens()
	if len(saved) != 2 || saved[a.uuid] != (shardSavepoint{DeleteLen: 1, RepartitionLen: 2}) ||
		saved[b.uuid] != (shardSavepoint{DeleteLen: 1, RepartitionLen: 2}) {
		t.Fatalf("wrong later journal lengths: %v", saved)
	}
	tx.RollbackToSavepoint(before)
	if len(tx.repartitionDeletes) != 3 || tx.repartitionDeletes[2].shard != b {
		t.Fatal("rollback failed to restore the prior repartition journal")
	}
}

func TestTriggerSnapshotSelectsRequestedTiming(t *testing.T) {
	source, _ := cacheMutationFixture(t, false)
	source.mu.Lock()
	source.Triggers = []TriggerDescription{
		{Name: "other", Timing: BeforeInsert},
		{Name: "first", Timing: AfterDelete, Hidden: true},
		{Name: "user", Timing: AfterDelete},
		{Name: "retired", Timing: AfterDelete, IsSystem: true},
		{Name: "last", Timing: AfterDelete, IsSystem: true},
	}
	source.mu.Unlock()
	if got := source.GetTriggers(BeforeDelete, nil, nativeAllTriggers, nil); len(got) != 0 {
		t.Fatal("selected an unrelated event")
	}
	retired := map[nativeTriggerSlot]struct{}{{"retired", AfterDelete}: {}}
	internal := source.GetTriggers(AfterDelete, retired, nativeInternalTriggers, nil)
	if len(internal) != 2 || internal[0].Name != "first" || internal[1].Name != "last" {
		t.Fatal("wrong internal snapshot or callback order")
	}
	internal[0].Name = "changed"
	all := source.GetTriggers(AfterDelete, nil, nativeAllTriggers, nil)
	if len(all) != 4 || all[0].Name != "first" || all[1].Name != "user" ||
		all[2].Name != "retired" || all[3].Name != "last" {
		t.Fatal("selection changed the published callbacks")
	}
}
