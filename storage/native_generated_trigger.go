/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"strconv"
	"sync/atomic"
	"unsafe"

	"github.com/launix-de/memcp/scm"
)

type nativeGeneratedTriggerKind uint8

const (
	nativeGeneratedORCSelf nativeGeneratedTriggerKind = iota
	nativeGeneratedCache
)

// Only native producers and the finite persisted ORC self decoder attach this
// private recipe. It contains no invocation, target handle or saved transaction.
type nativeGeneratedTriggerRecipe struct {
	updateGuard    []string
	rowIndependent bool // producer emits only invalidatecolumn(target, column, tx)
	kind           nativeGeneratedTriggerKind
	source         *table
	column         *column
	name           string
	timing         TriggerTiming
	body           scm.Scmer
	sites          [][]int
	marker         scm.Scmer
	bytes          uint
	template       scm.Scmer
	vectorTemplate scm.Scmer
	templateBuilds uint
}

type nativeGeneratedTargetMarker struct{ reserved byte }

// Paths refer only to executable operands in freshly emitted native code.
// Quoted data and existing child procedures are never traversed or rewritten.
func newNativeGeneratedTriggerRecipe(kind nativeGeneratedTriggerKind, source *table, column *column, name string, timing TriggerTiming, build func(scm.Scmer) scm.Scmer) *nativeGeneratedTriggerRecipe {
	if source == nil || column == nil || build == nil || name == "" {
		panic("native generated trigger requires its actual producer")
	}
	marker := scm.NewAny(new(nativeGeneratedTargetMarker))
	recipe := &nativeGeneratedTriggerRecipe{kind: kind, source: source, column: column, name: name, timing: timing, marker: marker}
	recipe.body = build(marker)
	var visit func(scm.Scmer, []int)
	visit = func(value scm.Scmer, path []int) {
		if value == marker {
			recipe.sites = append(recipe.sites, append([]int(nil), path...))
			return
		}
		if !value.IsSlice() {
			return
		}
		items := value.Slice()
		if len(items) != 0 && callHeadIs(items[0], "quote") {
			return
		}
		start := 0
		if len(items) == 3 && callHeadIs(items[0], "lambda") {
			start = 2
		}
		for i := start; i < len(items); i++ {
			visit(items[i], append(append([]int(nil), path...), i))
		}
	}
	visit(recipe.body, nil)
	if len(recipe.sites) == 0 {
		panic("native generated trigger has no executable target operand")
	}
	recipe.compileTemplate()
	recipe.bytes = uint(unsafe.Sizeof(*recipe)) + scm.ComputeSize(recipe.body) + scm.ComputeSize(recipe.template) + scm.ComputeSize(recipe.vectorTemplate) + uint(cap(recipe.sites))*uint(unsafe.Sizeof([]int{}))
	for _, path := range recipe.sites {
		recipe.bytes += uint(cap(path)) * uint(unsafe.Sizeof(int(0)))
	}
	return recipe
}

func (recipe *nativeGeneratedTriggerRecipe) bindBody(target scm.Scmer) scm.Scmer {
	body := recipe.body
	var replace func(scm.Scmer, []int) scm.Scmer
	replace = func(value scm.Scmer, path []int) scm.Scmer {
		if len(path) == 0 {
			if value != recipe.marker {
				panic("native generated trigger lost its owned operand")
			}
			return target
		}
		items := append([]scm.Scmer(nil), value.Slice()...)
		items[path[0]] = replace(items[path[0]], path[1:])
		return scm.NewSlice(items)
	}
	for _, path := range recipe.sites {
		body = replace(body, path)
	}
	return body
}

func nativeGeneratedColumn(t *table, name string) *column {
	if t == nil {
		return nil
	}
	columns := t.columnNamesSnapshot.Load()
	if columns == nil {
		return nil
	}
	entry, found := columns.exact[name]
	if !found || entry.ordinal < 0 || entry.ordinal >= len(columns.declarations) {
		return nil
	}
	return columns.declarations[entry.ordinal]
}

func nativeGeneratedCacheRecipe(source, target *table, name string, timing TriggerTiming, columnName string, build func(scm.Scmer) scm.Scmer) *nativeGeneratedTriggerRecipe {
	return newNativeGeneratedTriggerRecipe(nativeGeneratedCache, source, nativeGeneratedColumn(target, columnName), name, timing, build)
}

// The same read set feeds wrapUpdateBodyWithRelevantChangeGuard. Keep names,
// not ordinals: execution may use a different physical declaration snapshot.
func (recipe *nativeGeneratedTriggerRecipe) setCacheRowInputs(wholeColumn bool, relevant []string) {
	if recipe.timing == AfterUpdate && len(relevant) > 0 {
		recipe.updateGuard = relevant
		recipe.bytes += uint(cap(relevant)) * uint(unsafe.Sizeof(""))
		return
	}
	recipe.rowIndependent = wholeColumn
}

// Prove only the no-op branch of the generated update guard. Any missing,
// ambiguous or changed input takes the complete compiled OLD/NEW path.
func (tr *TriggerDescription) unchangedCacheInputs(t *table, input *nativeMutationInput, oldRow, newRow dataset) bool {
	binding := tr.nativeGeneratedBinding
	if binding == nil || len(binding.recipe.updateGuard) == 0 {
		return false
	}
	var columns []*column
	if input != nil {
		columns = input.columns
	} else {
		columns = t.Columns
	}
	for _, name := range binding.recipe.updateGuard {
		pos := -1
		for i, col := range columns {
			if col.Name == name {
				if pos >= 0 {
					return false
				}
				pos = i
			}
		}
		if pos < 0 || pos >= len(oldRow) || pos >= len(newRow) {
			return false
		}
		a, b := oldRow[pos], newRow[pos]
		// Avoid coercion or inspecting arbitrary values outside the callback.
		if a != b || !(a.IsNil() || a.IsInt() || a.IsBool() || a.IsString()) {
			return false
		}
	}
	return true
}

// This binding exists only on an actual operator/event copy, never a header.
type nativeGeneratedTriggerBinding struct {
	recipe *nativeGeneratedTriggerRecipe
	target *table
	closed atomic.Bool
}

func (binding *nativeGeneratedTriggerBinding) validateAfterAcquire(trigger TriggerDescription, tx *TxContext) {
	recipe, target := binding.recipe, binding.target
	if recipe == nil || recipe.source == nil || target == nil || trigger.nativeRecipe != recipe ||
		trigger.Name != recipe.name || trigger.Timing != recipe.timing || !trigger.IsSystem || trigger.Async ||
		trigger.Source != "" || trigger.Language != "" {
		panic("native generated trigger lost its actual event owner")
	}
	if trigger.nativeGeneratedOwner != nil && (tx == nil || tx.transactionState != trigger.nativeGeneratedOwner) {
		panic("native generated trigger input belongs to another transaction")
	}
	// The actual native input/dispatch owns the source, and the original
	// Acquire owns the target generation. Re-resolving namespace spellings
	// here would reject retained/private endpoints without adding authority.
	if recipe.kind == nativeGeneratedCache {
		if trigger.cacheTarget != target || trigger.Acquire == nil || trigger.Release == nil {
			panic("native generated trigger lost its acquired column target")
		}
	} else if recipe.kind != nativeGeneratedORCSelf || target != recipe.source {
		panic("native generated trigger has an unsupported target role")
	}
}

// Select only metadata for an actual immutable input. No code compilation or
// target handle construction occurs here or on ordinary per-row GetTriggers.
func (t *table) selectGeneratedTriggerForInput(trigger TriggerDescription, input *nativeMutationInput) TriggerDescription {
	recipe := trigger.nativeRecipe
	if recipe == nil {
		return trigger
	}
	if recipe.source != t || trigger.Name != recipe.name || trigger.Timing != recipe.timing || !trigger.IsSystem || trigger.Async || trigger.Source != "" || trigger.Language != "" {
		panic("native generated trigger requires its native declaration")
	}
	if recipe.kind == nativeGeneratedORCSelf {
		columns := t.columnDeclarations()
		if input != nil {
			columns = input.columns
		}
		found := false
		for _, column := range columns {
			found = found || column == recipe.column
		}
		if !found {
			panic("native generated trigger is outside its actual column input")
		}
	} else if recipe.kind != nativeGeneratedCache || trigger.cacheTarget == nil {
		panic("native generated trigger requires its bound native target")
	}
	if input != nil {
		trigger.nativeGeneratedOwner = input.owner
	}
	return trigger
}

// This is called ONLY on the event-owned copy, after its successful original
// Acquire. The actual four-argument callback ABI and child Tx are unchanged.
func (trigger *TriggerDescription) bindGeneratedTriggerAfterAcquire(tx *TxContext) {
	recipe := trigger.nativeRecipe
	if recipe == nil {
		return
	}
	defer func() {
		if failure := recover(); failure != nil {
			trigger.releaseTarget()
			panic(failure)
		}
	}()
	target := trigger.cacheTarget
	if recipe.kind == nativeGeneratedORCSelf {
		target = recipe.source
	}
	binding := &nativeGeneratedTriggerBinding{recipe: recipe, target: target}
	binding.validateAfterAcquire(*trigger, tx)
	trigger.nativeGeneratedBinding = binding
	trigger.nativeGeneratedOwner = nil // wrapper captures no transaction; ABI arg4 supplies it
	bind := func(program scm.Scmer) scm.Scmer {
		if program.IsNil() {
			return scm.NewNil()
		}
		return scm.NewFunc(func(args ...scm.Scmer) scm.Scmer {
			if binding.closed.Load() {
				panic("native generated trigger event has finished")
			}
			if len(args) != 4 {
				panic("native generated trigger requires its original four argument frame")
			}
			return scm.Apply(program, args[0], args[1], args[2], args[3], NewTableScmer(binding.target))
		})
	}
	trigger.Func, trigger.VectorFunc = bind(recipe.template), bind(recipe.vectorTemplate)
	trigger.FuncPlan = scm.NewNil()
}

// The internal template appends its target AFTER the original four slots.
// Existing optimized child references to OLD/NEW/session/tx retain indices0..3
// and lexical depth. Only the freshly produced target operands are substituted.
func (recipe *nativeGeneratedTriggerRecipe) compileTemplate() {
	used := make(map[scm.Symbol]bool)
	seen := make(map[*scm.Proc]bool)
	var names func(scm.Scmer)
	names = func(value scm.Scmer) {
		value = value.WithoutSourceInfo()
		if value.IsSymbol() {
			used[value.Symbol()] = true
			return
		}
		if value.IsProc() {
			p := value.Proc()
			if !seen[p] {
				seen[p] = true
				names(p.Params)
				names(p.Body)
			}
			return
		}
		if value.IsSlice() {
			for _, child := range value.Slice() {
				names(child)
			}
		}
	}
	names(recipe.body)
	name := "$native_generated_target"
	for i := 0; used[scm.Symbol(name)]; i++ {
		name = "$native_generated_target_" + strconv.Itoa(i)
	}
	body := recipe.bindBody(scm.NewSymbol(name))
	procedure := buildFKProc(body).Proc()
	params := append([]scm.Scmer(nil), procedure.Params.Slice()...)
	params = append(params, scm.NewSymbol(name))
	procedure.Params = scm.NewSlice(params)
	procedure.NumVars = 5
	template := TriggerDescription{IsSystem: true, Func: scm.NewProc(procedure)}
	finalizeTriggerCompilation(&template)
	recipe.template, recipe.vectorTemplate = template.Func, template.VectorFunc
	recipe.templateBuilds++
}

func (recipe *nativeGeneratedTriggerRecipe) runtimeOnly() bool {
	return recipe != nil && recipe.kind == nativeGeneratedORCSelf && recipe.column.RuntimeOnly
}
