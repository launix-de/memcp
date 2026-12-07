/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import "github.com/launix-de/memcp/scm"

// This is an inert reader for one native producer grammar. It neither invokes
// retained code nor admits its old table operand through the native constructor.
func nativeGeneratedHead(actual scm.Scmer, name string, env *scm.Env) bool {
	actual = actual.WithoutSourceInfo()
	if actual.IsSymbol() {
		if env == nil {
			env = &scm.Globalenv
		}
		bound, found := env.Lookup(actual.Symbol())
		global, native := scm.Globalenv.Lookup(scm.Symbol(name))
		if !found || !native || bound != global {
			return false
		}
		actual = bound
	}
	if !actual.IsSymbol() && actual.SymbolEquals(name) {
		return true
	}
	if declaration := scm.DeclarationForValue(actual); declaration != nil {
		global, found := scm.Globalenv.Lookup(scm.Symbol(name))
		return declaration.Name == name && found && actual == global
	}
	return !actual.IsSymbol() && actual.SymbolEquals(name)
}

func nativeGeneratedFrame(value scm.Scmer) (*scm.Proc, bool) {
	value = value.WithoutSourceInfo()
	if !value.IsProc() {
		return nil, false
	}
	proc := value.Proc()
	params := proc.Params.WithoutSourceInfo()
	if !params.IsSlice() || len(params.Slice()) != 4 || proc.NumVars != 0 && proc.NumVars != 4 || proc.NumVars == 0 && proc.NumberedOnly {
		return nil, false
	}
	for i, name := range []string{"OLD", "NEW", "session", "tx"} {
		if param := params.Slice()[i].WithoutSourceInfo(); !param.IsSymbol() || !param.SymbolEquals(name) {
			return nil, false
		}
	}
	// A generated closure may close native callees, never hidden data/handles.
	seen := make(map[*scm.Env]bool)
	for env := proc.En; env != nil && env != &scm.Globalenv; env = env.Outer {
		if seen[env] || len(env.VarsNumbered) != 0 {
			return nil, false
		}
		seen[env] = true
		for _, value := range env.Vars {
			if value.IsSymbol() {
				return nil, false
			}
			declaration := scm.DeclarationForValue(value)
			if declaration == nil || !nativeGeneratedHead(value, declaration.Name, &scm.Globalenv) {
				return nil, false
			}
		}
	}
	return proc, true
}

func nativeGeneratedParam(value scm.Scmer, name string, proc *scm.Proc) bool {
	value = value.WithoutSourceInfo()
	if value.IsSymbol() && value.SymbolEquals(name) {
		return !proc.NumberedOnly
	}
	if proc.NumVars != 4 || !value.IsNthLocalVar() {
		return false
	}
	for i, param := range []string{"OLD", "NEW", "session", "tx"} {
		if name == param {
			return int(value.NthLocalVar()) == i
		}
	}
	return false
}

func (t *table) readNativeGeneratedSelfTarget(value scm.Scmer, proc *scm.Proc) bool {
	value = value.WithoutSourceInfo()
	if !value.IsSlice() {
		return false
	}
	parts := value.Slice()
	if len(parts) < 3 || !nativeGeneratedHead(parts[0], "table", proc.En) || !parts[1].IsString() || parts[1].String() != t.schema.Name {
		return false
	}
	var target scm.Scmer
	switch len(parts) {
	case 3: // attested old two-argument constructor
		target = parts[2]
	case 5, 6: // attested old four-argument / current original-T constructor
		if !parts[2].IsBool() || parts[2].Bool() || !parts[4].IsBool() || parts[4].Bool() {
			return false
		}
		if len(parts) == 6 && !nativeGeneratedParam(parts[5], "tx", proc) {
			return false
		}
		target = parts[3]
	default:
		return false
	}
	target = target.WithoutSourceInfo()
	if target.IsString() {
		return target.String() == t.Name
	}
	if !target.IsSlice() || len(target.Slice()) != 2 || !nativeGeneratedHead(target.Slice()[0], "quote", proc.En) {
		return false
	}
	address := target.Slice()[1]
	if !address.IsSlice() || len(address.Slice()) != 4 {
		return false
	}
	fields := address.Slice()
	for _, field := range fields {
		if !field.IsString() {
			return false
		}
	}
	// Empty historical coordinates are READ AS DATA under this exact native
	// self/column recipe, not reinterpreted or accepted by address resolution.
	if !nativeTableAddressVersionSupported(fields[0].String()) {
		return false
	}
	if fields[0].String() == nativeTableAddressVersion {
		return fields[1].String() == t.schema.incarnationID() && fields[2].String() == t.RuntimeIdentity && fields[3].String() == t.Name
	}
	if fields[1].String() != "" && fields[2].String() != "" {
		// A complete v1 recipe identifies self by incarnation and UUID, even
		// when its historical hint predates a physical rename. This recognizes
		// native recipe data only; the selected event still binds its target.
		return fields[1].String() == t.schema.incarnationID() && fields[2].String() == t.RuntimeIdentity
	}
	return fields[3].String() == t.Name &&
		(fields[1].String() == "" || fields[1].String() == t.schema.incarnationID()) &&
		(fields[2].String() == "" || fields[2].String() == t.RuntimeIdentity)
}

func (t *table) matchNativeGeneratedSelf(actual, expected, marker scm.Scmer, proc *scm.Proc) bool {
	actual, expected = actual.WithoutSourceInfo(), expected.WithoutSourceInfo()
	if expected == marker {
		return t.readNativeGeneratedSelfTarget(actual, proc)
	}
	if expected.IsSymbol() {
		for _, name := range []string{"OLD", "NEW", "session", "tx"} {
			if expected.SymbolEquals(name) {
				return nativeGeneratedParam(actual, name, proc)
			}
		}
		return actual.IsSymbol() && actual.Symbol() == expected.Symbol()
	}
	if expected.IsString() {
		return actual.IsString() && actual.String() == expected.String()
	}
	if !expected.IsSlice() {
		return actual == expected
	}
	if !actual.IsSlice() {
		return false
	}
	a, e := actual.Slice(), expected.Slice()
	if len(e) == 0 {
		return len(a) == 0
	}
	if len(a) == 0 || !e[0].IsSymbol() || !nativeGeneratedHead(a[0], e[0].String(), proc.En) {
		return false
	}
	// Historical self full-invalidation omitted only its actual Tx argument.
	legacyColumn := e[0].SymbolEquals("invalidatecolumn") && len(e) == 4 && len(a) == 3 && e[3].SymbolEquals("tx")
	if len(a) != len(e) && !legacyColumn {
		return false
	}
	for i := 1; i < len(a); i++ {
		if !t.matchNativeGeneratedSelf(a[i], e[i], marker, proc) {
			return false
		}
	}
	return true
}

// Return false only for a header outside this owned family. A matching native
// slot with an unknown retained ABI is refused, not silently replaced.
func (t *table) decodeNativeORCSelfRecipe(trigger *TriggerDescription) bool {
	if !trigger.IsSystem || trigger.Source != "" || trigger.Language != "" {
		return false
	}
	if trigger.Timing != AfterInsert && trigger.Timing != AfterUpdate && trigger.Timing != AfterDelete {
		return false
	}
	for _, col := range t.Columns {
		if col.OrcMapReduceFn.IsNil() || trigger.Name != ".orc:"+t.Name+":"+col.Name+"|"+trigger.Timing.String() {
			continue
		}
		if trigger.Async || trigger.Hidden || trigger.Disabled || trigger.SchemaOnly || len(trigger.StatementEvents) != 0 || trigger.Priority != 100 || trigger.Acquire != nil || trigger.Release != nil || trigger.cacheTarget != nil || !trigger.FuncPlan.IsNil() {
			panic("unsupported persisted native ORC self program")
		}
		proc, valid := nativeGeneratedFrame(trigger.Func)
		marker := scm.NewAny(new(nativeGeneratedTargetMarker))
		expected := t.orcInvalidationTriggerBodyForTarget(col.Name, col, trigger.Timing, marker)
		if !valid {
			panic("unsupported persisted native ORC self program")
		}
		matched := t.matchNativeGeneratedSelf(proc.Body, expected, marker, proc)
		if !matched && trigger.Timing == AfterUpdate {
			cols := mergeUniqueStrings(col.OrcSortCols, col.OrcFilterCols, col.OrcMapCols)
			if len(cols) != 0 {
				// Exact 7291 native guard ABI, never an arbitrary rewrite of
				// retained code. Its entire effect body still matches above.
				legacyExpected := nativeORCSelf7291UpdateBody(cols, expected.Slice()[2])
				matched = t.matchNativeGeneratedSelf(proc.Body, legacyExpected, marker, proc)
			}
		}
		if !matched {
			panic("unsupported persisted native ORC self program")
		}
		name, timing := col.Name, trigger.Timing
		trigger.nativeRecipe = newNativeGeneratedTriggerRecipe(nativeGeneratedORCSelf, t, col, trigger.Name, timing,
			func(target scm.Scmer) scm.Scmer {
				return t.orcInvalidationTriggerBodyForTarget(name, col, timing, target)
			})
		trigger.FuncPlan, trigger.VectorFunc = scm.NewNil(), scm.NewNil()
		return true
	}
	return false
}

// Literal native producer grammar from 7291cafe259ade45e0b8052043940e4ca895298e.
// Build a fresh expected program; retained code and quoted data are not edited.
func nativeORCSelf7291UpdateBody(cols []string, body scm.Scmer) scm.Scmer {
	checks := make([]scm.Scmer, len(cols))
	for i, col := range cols {
		checks[i] = scm.NewSlice([]scm.Scmer{scm.NewSymbol("not"), scm.NewSlice([]scm.Scmer{scm.NewSymbol("equal?"), fkGetAssocExpr("OLD", col), fkGetAssocExpr("NEW", col)})})
	}
	condition := checks[0]
	if len(checks) != 1 {
		condition = scm.NewSlice(append([]scm.Scmer{scm.NewSymbol("or")}, checks...))
	}
	return scm.NewSlice([]scm.Scmer{scm.NewSymbol("if"), condition, body, scm.NewBool(true)})
}
