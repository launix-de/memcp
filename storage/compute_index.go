/*
Copyright (C) 2026  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package storage

import "github.com/launix-de/memcp/scm"

// sessionReadKey recognizes the planner's runtime representation of a
// read-only query binding. Mutating session calls have a third argument and
// are deliberately not query-invariant values.
func sessionReadKey(expr scm.Scmer) (string, bool) {
	if !expr.IsSlice() {
		return "", false
	}
	items := expr.Slice()
	if len(items) != 2 || !items[0].IsSymbol() || items[0].String() != "session" || !items[1].IsString() {
		return "", false
	}
	return items[1].String(), true
}

func hasSessionRead(expr scm.Scmer) bool {
	if _, ok := sessionReadKey(expr); ok {
		return true
	}
	if expr.IsProc() {
		return hasSessionRead(expr.Proc().Body)
	}
	if expr.IsSlice() {
		for _, item := range expr.Slice() {
			if hasSessionRead(item) {
				return true
			}
		}
	}
	return false
}

// hasImplicitComputeContext reports whether a persistent computed-column
// callback reads request-local execution state. Computed values are shared by
// every reader and therefore cannot close over either binding. Query-specific
// values must be materialized as ordinary input columns and passed as callback
// parameters instead.
func hasImplicitComputeContext(expr scm.Scmer) bool {
	return hasImplicitComputeContextUsing(expr, 0)
}

func hasImplicitComputeContextUsing(expr scm.Scmer, bound computeContextBindings) bool {
	if expr.IsSourceInfo() {
		return hasImplicitComputeContextUsing(expr.WithoutSourceInfo(), bound)
	}
	if expr.IsProc() {
		proc := expr.Proc()
		return hasImplicitComputeContextUsing(proc.Body, bindComputeParams(bound, proc.Params))
	}
	if expr.IsSymbol() {
		return computeContextBinding(expr.String())&^bound != 0
	}
	if !expr.IsSlice() {
		return false
	}
	items := expr.Slice()
	if len(items) == 0 || items[0].SymbolEquals("quote") {
		return false
	}
	if items[0].SymbolEquals("lambda") && len(items) >= 3 {
		return hasImplicitComputeContextUsing(items[2], bindComputeParams(bound, items[1]))
	}
	for _, item := range items {
		if hasImplicitComputeContextUsing(item, bound) {
			return true
		}
	}
	return false
}

// Only these three names can be implicit execution inputs. Passing their
// binding set by value isolates sibling lambdas without cloning a parameter
// map at every nested callback during computed column preparation.
type computeContextBindings uint8

func computeContextBinding(name string) computeContextBindings {
	switch name {
	case "session":
		return 1
	case "tx":
		return 2
	case "__memcp_tx":
		return 4
	}
	return 0
}

func bindComputeParams(bound computeContextBindings, params scm.Scmer) computeContextBindings {
	if params.IsSymbol() {
		return bound | computeContextBinding(params.String())
	}
	if params.IsSlice() {
		for _, param := range params.Slice() {
			if param.IsSymbol() {
				bound |= computeContextBinding(param.String())
			}
		}
	}
	return bound
}

// containsNthLocalVar reports whether expr contains at least one optimizer-local
// variable reference (var i). This is used to decide whether Proc.NumVars must
// be set for serial execution.
func containsNthLocalVar(expr scm.Scmer) bool {
	if expr.IsNthLocalVar() {
		return true
	}
	if expr.IsSlice() {
		for _, it := range expr.Slice() {
			if containsNthLocalVar(it) {
				return true
			}
		}
	}
	return false
}

// isRawDataset reports whether expr uses only:
//   - param symbols (or NthLocalVar within param range)
//   - constants (int, float, string, bool, nil, immutable compiled regex)
//   - pure function calls (function is not a param reference, all args are rawDataset)
//
// Returns false for outer refs, scan calls, standalone lambdas, and unknown symbols.
func isRawDataset(params []scm.Scmer, expr scm.Scmer) bool {
	// constants
	if expr.IsInt() || expr.IsFloat() || expr.IsString() || expr.IsBool() || expr.IsNil() || expr.IsRegex() {
		return true
	}
	// param symbol reference
	if expr.IsSymbol() {
		for _, p := range params {
			if p.IsSymbol() && p.String() == expr.String() {
				return true
			}
		}
		return false // unknown symbol (not a param)
	}
	// NthLocalVar param reference
	if expr.IsNthLocalVar() {
		return int(expr.NthLocalVar()) >= 0 && int(expr.NthLocalVar()) < len(params)
	}
	// Request-local bindings cannot define a shared computed index. The planner
	// must project them into explicit row parameters before index analysis.
	if _, ok := sessionReadKey(expr); ok {
		return false
	}
	// function call: look up declaration and require Foldable.
	// DeclarationForValue handles both unoptimized (symbol) and
	// optimizer-resolved (tagFunc/tagFuncEnv) forms via the same path.
	if expr.IsSlice() {
		items := expr.Slice()
		if len(items) == 0 {
			return true
		}
		// Quoted values are inert data, including literal-array bindings.
		if len(items) == 2 && items[0].SymbolEquals("quote") {
			return true
		}
		// calling a param as function is not safe
		if items[0].IsNthLocalVar() {
			return false
		}
		// !list special form: pure alloc-free optimization of (list expr...).
		// Valid when count == number of value exprs. Check only the value exprs for rawDataset.
		if items[0].SymbolEquals("!list") && len(items) >= 3 {
			count := int(scm.ToInt(items[2]))
			if count == len(items)-3 {
				for _, item := range items[3:] {
					if !isRawDataset(params, item) {
						return false
					}
				}
				return true
			}
		}
		// the function must have a foldable declaration
		decl := scm.DeclarationForValue(items[0])
		if decl == nil || !decl.IsFoldable() {
			return false
		}
		// all arguments must be rawDataset
		for _, item := range items[1:] {
			if !isRawDataset(params, item) {
				return false
			}
		}
		return true
	}
	return false
}

// isIndependent reports whether expr does NOT reference any param symbol or NthLocalVar.
// Constants, outer refs, and pure function calls on independent args are OK.
func isIndependent(params []scm.Scmer, expr scm.Scmer) bool {
	// constants
	if expr.IsInt() || expr.IsFloat() || expr.IsString() || expr.IsBool() || expr.IsNil() {
		return true
	}
	// param symbol reference — NOT independent
	if expr.IsSymbol() {
		for _, p := range params {
			if p.IsSymbol() && p.String() == expr.String() {
				return false
			}
		}
		return true // not a param → outer var or global function
	}
	// NthLocalVar in param range — NOT independent
	if expr.IsNthLocalVar() {
		idx := int(expr.NthLocalVar())
		return idx < 0 || idx >= len(params)
	}
	// function call or list
	if expr.IsSlice() {
		items := expr.Slice()
		if len(items) == 0 {
			return true
		}
		// (outer ...) is independent
		if items[0].SymbolEquals("outer") {
			return true
		}
		for _, item := range items {
			if !isIndependent(params, item) {
				return false
			}
		}
		return true
	}
	// Proc: might capture outer state; conservatively not independent
	if expr.IsProc() {
		return false
	}
	return true
}

// hasExplicitOuterReference reports whether expr contains an optimizer-lowered
// capture. The expression is part of a procedure body, so evaluating such a
// capture must start in a synthetic call frame rather than directly in the
// procedure's creation environment.
func hasExplicitOuterReference(expr scm.Scmer) bool {
	if expr.IsProc() {
		return false
	}
	if !expr.IsSlice() {
		return false
	}
	if _, _, ok := scanOuterReference(expr); ok {
		return true
	}
	for _, item := range expr.Slice() {
		if hasExplicitOuterReference(item) {
			return true
		}
	}
	return false
}

// evalIndependentScmer evaluates an expression that doesn't depend on row params.
// Returns (value, true) when evaluation succeeds with a scalar or literal-list result.
func evalIndependentScmer(expr scm.Scmer, env *scm.Env) (result scm.Scmer, ok bool) {
	// fast path: literal
	if expr.IsInt() || expr.IsFloat() || expr.IsString() {
		return expr, true
	}
	// nil literal
	if expr.IsNil() {
		return expr, true
	}
	// bool literal
	if expr.IsBool() {
		return expr, true
	}
	// symbol: look up in env chain
	if expr.IsSymbol() {
		e := env.FindRead(scm.Symbol(expr.String()))
		if e != nil {
			if val, exists := e.Vars[scm.Symbol(expr.String())]; exists {
				if val.IsInt() || val.IsFloat() || val.IsString() || val.IsBool() || val.IsSlice() {
					return val, true
				}
			}
		}
		return scm.NewNil(), false
	}
	// (outer depth sym): look up sym in the selected environment
	if expr.IsSlice() {
		if depth, value, valid := scanOuterReference(expr); valid && depth > 0 {
			value = value.WithoutSourceInfo()
			if !value.IsSymbol() {
				return scm.NewNil(), false
			}
			for level := 1; level < depth && env != nil; level++ {
				env = env.Outer
			}
			if env == nil {
				return scm.NewNil(), false
			}
			sym := scm.Symbol(value.String())
			e := env.FindRead(sym)
			if e != nil {
				if val, exists := e.Vars[sym]; exists {
					if val.IsInt() || val.IsFloat() || val.IsString() || val.IsBool() || val.IsSlice() {
						return val, true
					}
				}
			}
			return scm.NewNil(), false
		}
	}
	// !list special form: (!list NthLocalVar(start) count expr...)
	// Evaluate items[3:] directly without needing VarsNumbered context.
	if expr.IsSlice() {
		items2 := expr.Slice()
		if len(items2) >= 3 && items2[0].SymbolEquals("!list") {
			count := int(scm.ToInt(scm.Scmer(items2[2])))
			vals := make([]scm.Scmer, 0, count)
			for i := 0; i < count && i+3 < len(items2); i++ {
				v, ok2 := evalIndependentScmer(items2[i+3], env)
				if !ok2 {
					return scm.NewNil(), false
				}
				vals = append(vals, v)
			}
			return scm.NewSlice(vals), true
		}
	}
	// general case: try Eval (for pure function calls like YEAR(NOW()))
	defer func() {
		if r := recover(); r != nil {
			result = scm.NewNil()
			ok = false
		}
	}()
	res := scm.Eval(expr, env)
	if res.IsInt() || res.IsFloat() || res.IsString() || res.IsBool() || res.IsNil() || res.IsSlice() {
		return res, true
	}
	return scm.NewNil(), false
}

// evalIndependentProcBodyScmer evaluates an independent fragment extracted
// from proc.Body. An explicit (outer 1 ...) is relative to the procedure call
// frame which normally exists while the body runs, not directly to proc.En.
// Build that otherwise-empty frame only for expressions which need it; common
// literal and session-read boundaries retain the allocation-free path.
func evalIndependentProcBodyScmer(expr scm.Scmer, proc *scm.Proc) (scm.Scmer, bool) {
	captureBase, captures := proc.JITCapturedLocals()
	if len(captures) == 0 && !hasExplicitOuterReference(expr) {
		return evalIndependentScmer(expr, proc.En)
	}
	bodyEnv := scm.Env{Outer: proc.En}
	if len(captures) != 0 {
		bodyEnv.VarsNumbered = make([]scm.Scmer, captureBase+len(captures))
		copy(bodyEnv.VarsNumbered[captureBase:], captures)
	}
	return evalIndependentScmer(expr, &bodyEnv)
}

// canonicalColName builds a stable canonical name for a computed index column.
// The name starts with "." to distinguish it from real column names.
func canonicalColName(expr scm.Scmer, params []scm.Scmer, conditionCols []string) string {
	return "." + scm.ExpressionName(expr, conditionCols, params)
}

// projectComputedScanBindings narrows one already-admitted computed formula to
// its actual row inputs. The compiler's lexical binding owner selects names;
// current-frame numbered parameters first regain their original names. No new
// lambda frame is introduced, and external outer references stay untouched.
func projectComputedScanBindings(expr scm.Scmer, params []scm.Scmer, columns []string) (scm.Scmer, []scm.Scmer, []string, bool) {
	if len(params) != len(columns) {
		return scm.NewNil(), nil, nil, false
	}
	names := make(map[scm.Symbol]bool, len(params))
	for _, param := range params {
		param = param.WithoutSourceInfo()
		if !param.IsSymbol() || names[param.Symbol()] {
			return scm.NewNil(), nil, nil, false
		}
		names[param.Symbol()] = true
	}
	var named func(scm.Scmer) (scm.Scmer, bool)
	named = func(node scm.Scmer) (scm.Scmer, bool) {
		node = node.WithoutSourceInfo()
		if node.IsNthLocalVar() {
			slot := int(node.NthLocalVar())
			if slot < 0 || slot >= len(params) {
				return scm.NewNil(), false
			}
			return params[slot].WithoutSourceInfo(), true
		}
		items, ok := scmerSlice(node)
		if !ok || len(items) == 0 {
			return node, true
		}
		// A parameter named like a global operator still owns its call site.
		// It cannot become a persistent native computed-index callee.
		head := items[0].WithoutSourceInfo()
		if head.IsSymbol() && names[head.Symbol()] || head.IsNthLocalVar() {
			return scm.NewNil(), false
		}
		if scanSymbolIs(head, "quote") {
			return node, true
		}
		if scanSymbolIs(items[0], "lambda") {
			return scm.NewNil(), false
		}
		if len(items) == 3 && scanSymbolIs(items[0], "outer") {
			depth := items[1].WithoutSourceInfo()
			if !depth.IsInt() || depth.Int() < 0 {
				return scm.NewNil(), false
			}
			if depth.Int() > 0 {
				return node, true
			}
		}
		var rewritten []scm.Scmer
		for i, item := range items {
			value, valid := named(item)
			if !valid {
				return scm.NewNil(), false
			}
			if rewritten == nil && value != item {
				rewritten = append([]scm.Scmer(nil), items...)
			}
			if rewritten != nil {
				rewritten[i] = value
			}
		}
		if rewritten == nil {
			return node, true
		}
		return scm.NewSlice(rewritten), true
	}
	// Optimizer-owned !list bookkeeping is not an input-slot reference.
	body, ok := named(scm.DeoptimizeExpr(expr))
	if !ok {
		return scm.NewNil(), nil, nil, false
	}
	referenced := scm.ExpressionReferencedBindings(body, scm.NewSlice(params)).Slice()
	used := make(map[scm.Symbol]bool, len(referenced))
	for _, param := range referenced {
		used[param.Symbol()] = true
	}
	keptParams := make([]scm.Scmer, 0, len(params))
	keptCols := make([]string, 0, len(columns))
	for i, param := range params {
		param = param.WithoutSourceInfo()
		if !used[param.Symbol()] {
			continue
		}
		// These inputs have a native per-row callback owner, never physical storage.
		if isScanPseudoColName(columns[i]) {
			return scm.NewNil(), nil, nil, false
		}
		keptParams = append(keptParams, param)
		keptCols = append(keptCols, columns[i])
	}
	if len(keptCols) == 0 {
		return scm.NewNil(), nil, nil, false
	}
	return body, keptParams, keptCols, true
}

// buildComputedFn builds a compute function for a rawDataset formula expression.
// It returns the list of input column names (mapCols) and a callable mapFn.
// mapFn is called with values for mapCols in order and returns the computed value.
// Returns (nil, nil-Scmer) if the formula cannot be compiled.
func buildComputedFn(formulaExpr scm.Scmer, origParams scm.Scmer, env *scm.Env, conditionCols []string) (mapCols []string, mapFn scm.Scmer) {
	if !origParams.IsSlice() {
		return nil, scm.NewNil()
	}
	params := origParams.Slice()
	// Ordinary existing physical-only callers keep their full callback ABI.
	// A callback-bearing input list needs the same projection as the static
	// boundary builders before it can publish a physical mapper contract.
	for _, col := range conditionCols {
		if isScanPseudoColName(col) {
			var valid bool
			formulaExpr, params, conditionCols, valid = projectComputedScanBindings(formulaExpr, params, conditionCols)
			if !valid {
				return nil, scm.NewNil()
			}
			origParams = scm.NewSlice(params)
			break
		}
	}
	for i, col := range conditionCols {
		if isScanPseudoColName(col) && computedExprUsesParameter(formulaExpr, params, i) {
			// Pseudo columns are bound per scan run and cannot become persistent
			// computed index inputs. Their own analyzer remains available as a
			// row matcher boundary.
			return nil, scm.NewNil()
		}
	}
	// De-optimize any !list special forms back to plain (list ...) so the lambda
	// does not depend on VarsNumbered slots beyond its params.
	formulaExpr = scm.DeoptimizeExpr(formulaExpr)
	// Build (lambda origParams formulaExpr) in the proc's environment so
	// outer variable references are preserved.
	lambdaForm := scm.NewSlice([]scm.Scmer{
		scm.NewSymbol("lambda"),
		origParams,
		formulaExpr,
	})
	// Preserve an already numbered input before optimizing the new lambda.
	// The language optimizer owns any additional local slots it introduces.
	if containsNthLocalVar(formulaExpr) {
		lambdaForm = scm.NewSlice(append(lambdaForm.Slice(), scm.NewInt(int64(len(conditionCols)))))
	}
	var result scm.Scmer
	func() {
		defer func() { recover() }()
		// The formula and parameters can belong to a retained scan predicate.
		// Transfer private syntax to the normal compiler, including constant-
		// pattern preparation, before the mapper reaches index row loops.
		ownedLambda := scm.CloneOptimizerExpression(lambdaForm)
		result = scm.Eval(scm.Optimize(ownedLambda, env, nil), env)
	}()
	if result.IsNil() {
		return nil, scm.NewNil()
	}
	// mapCols = all conditionCols (lambda takes all params in order)
	return conditionCols, result
}

func computedExprUsesParameter(expr scm.Scmer, params []scm.Scmer, index int) bool {
	expr = expr.WithoutSourceInfo()
	if expr.IsNthLocalVar() {
		return int(expr.NthLocalVar()) == index
	}
	if expr.IsSymbol() && index < len(params) {
		param := params[index].WithoutSourceInfo()
		return param.IsSymbol() && expr.String() == param.String()
	}
	items, ok := scmerSlice(expr)
	if !ok || len(items) == 0 || scanSymbolIs(items[0], "quote") {
		return false
	}
	for _, item := range items {
		if computedExprUsesParameter(item, params, index) {
			return true
		}
	}
	return false
}
