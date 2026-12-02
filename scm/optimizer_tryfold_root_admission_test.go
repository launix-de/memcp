/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import "testing"

func registerTryFoldRootTestDeclaration(t *testing.T, env *Env, declaration *Declaration) {
	t.Helper()
	if _, present := declarations[declaration.Name]; present {
		t.Fatal("test declaration already registered: " + declaration.Name)
	}
	titles := len(declaration_titles)
	Declare(env, declaration)
	t.Cleanup(func() {
		delete(declarations, declaration.Name)
		delete(declarationsByFunction, FunctionIdentity(declaration.Fn))
		declaration_titles = declaration_titles[:titles]
	})
}

func tryFoldRootTestFailure(fn func()) (failure any) {
	defer func() { failure = recover() }()
	fn()
	return nil
}

// The constant operand is an observable compiler-work witness: merely retaining
// a nonconstant outer call while recursively optimizing its operands calls it.
func TestTryFoldRootRefusalDoesNotOptimizeOperands(t *testing.T) {
	env := Env{Vars: make(Vars), Outer: &Globalenv}
	operandCalls, rootCalls := 0, 0
	operand := func(...Scmer) Scmer { operandCalls++; return NewInt(7) }
	root := func(...Scmer) Scmer { rootCalls++; return NewInt(99) }
	registerTryFoldRootTestDeclaration(t, &env, &Declaration{
		Name: "test_tryfold_root_operand", Fn: operand,
		Type: &TypeDescriptor{Kind: "func", Const: true, Return: &TypeDescriptor{Kind: "int"}},
	})
	registerTryFoldRootTestDeclaration(t, &env, &Declaration{
		Name: "test_tryfold_root_nonconstant", Fn: root,
		Type: &TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{{Kind: "any"}}, Return: &TypeDescriptor{Kind: "int"}},
	})
	env.Vars["test_tryfold_root_self"] = NewSymbol("test_tryfold_root_self")
	env.Vars["test_tryfold_root_nil"] = NewNil()
	unregistered := func(...Scmer) Scmer { rootCalls++; return NewInt(123) }
	pool, offsets := BuildStringConcatBuffer([]string{"toUpper"})
	for _, tc := range []struct {
		name string
		head Scmer
	}{
		{"declared native", NewFunc(root)},
		{"declared symbol", NewSymbol("test_tryfold_root_nonconstant")},
		{"unregistered native", NewFunc(unregistered)},
		{"unknown string", NewString("test_tryfold_root_unknown")},
		{"unknown symbol", NewSymbol("test_tryfold_root_unknown")},
		{"self symbol", NewSymbol("test_tryfold_root_self")},
		{"bound nil", NewSymbol("test_tryfold_root_nil")},
		{"nil", NewNil()},
		{"bool", NewBool(true)},
		{"int", NewInt(7)},
		{"float", NewFloat(7.5)},
		{"date", NewDate(100)},
		{"empty CString", NewCString(nil, 0, 0, 0)},
		{"empty BString", NewBString(nil, 0, false, false)},
		{"concat string", NewBufferString(pool, offsets[0])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := NewSlice([]Scmer{tc.head, NewSlice([]Scmer{NewFunc(operand)})})
			before := CloneOptimizerExpression(code)
			if failure := tryFoldRootTestFailure(func() { TryFold(code, &env) }); failure != "tryfold: expression is not constant" {
				t.Fatalf("unexpected failure: %v", failure)
			}
			if operandCalls != 0 || rootCalls != 0 {
				t.Fatalf("refused root performed compiler/runtime work: operand=%d root=%d", operandCalls, rootCalls)
			}
			if !astStructuralEqual(code, before) {
				t.Fatal("refusal changed caller-owned AST")
			}
		})
	}
	if got := TryFold(NewSlice([]Scmer{NewFunc(operand)}), &env); !got.IsInt() || got.Int() != 7 || operandCalls != 1 {
		t.Fatal("the witness must actually execute through ordinary declared constant folding")
	}
}

func TestTryFoldRootKeepsSyntaxComputedCallsAndData(t *testing.T) {
	for _, tc := range []struct{ code, want string }{
		{`(if true 7 (error "discarded"))`, "7"},
		{`(and false (error "discarded"))`, "false"},
		{`(or true (error "discarded"))`, "true"},
		{`(begin (+ 1 2) (if true 7 (error "discarded")))`, "7"},
		{`((if true + -) 9 2)`, "11"},
		{`(list (+ 1 2) (list 4 5))`, "(3 (4 5))"},
		{`(quote (not_a_callable unresolved_binding))`, "(not_a_callable unresolved_binding)"},
		{`(quote unresolved_binding)`, "unresolved_binding"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			code := Read(t.Name(), tc.code, true)
			if got := String(TryFold(code, &Globalenv)); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
	for _, value := range []Scmer{NewNil(), NewBool(false), NewInt(3), NewString("data")} {
		if got := TryFold(value, &Globalenv); !astStructuralEqual(got, value) {
			t.Fatal("a scalar value was mistaken for a call")
		}
	}
}

func TestTryFoldRootKeepsActualProcAndBindingShadowing(t *testing.T) {
	proc := Eval(Read(t.Name(), `(close_procedure (lambda (value) (+ value value)))`, true), &Globalenv)
	if !proc.IsProc() {
		t.Fatal("fixture did not construct an actual closed procedure")
	}
	for _, name := range []Symbol{"toUpper", "error", "test_tryfold_root_proc_alias"} {
		env := Env{Vars: Vars{name: proc}, Outer: &Globalenv}
		for _, head := range []Scmer{proc, NewSymbol(string(name))} {
			if got := TryFold(NewSlice([]Scmer{head, NewInt(7)}), &env); !got.IsInt() || got.Int() != 14 {
				t.Fatalf("actual Proc shadow %s did not fold to 14", name)
			}
		}
	}
	// The raw-string legacy optimizer path uses declaration lookup, not Eval's
	// symbol environment. A new negative proof must not reinterpret it.
	env := Env{Vars: Vars{"toUpper": NewInt(99)}, Outer: &Globalenv}
	if got := TryFold(NewSlice([]Scmer{NewString("toUpper"), NewString("x")}), &env); String(got) != "X" {
		t.Fatal("existing declared string-head folding changed")
	}
	if !tryFoldRootCannotFold(NewSlice([]Scmer{NewSymbol("toUpper"), NewString("x")}), &env) {
		t.Fatal("actual scalar binding must shadow the native spelling")
	}
	// Do not turn the existing decoder's raw list slot into a callable proof.
	shadow := Env{Vars: Vars{"list": NewInt(99)}, Outer: &Globalenv}
	if tryFoldRootCannotFold(NewSlice([]Scmer{NewSymbol("list"), NewInt(1)}), &shadow) {
		t.Fatal("existing list constant encoding was prematurely refused")
	}
}

func TestTryFoldRootKeepsNonConstRewriteHooks(t *testing.T) {
	env := Env{Vars: make(Vars), Outer: &Globalenv}
	nativeCalls, hookCalls := 0, 0
	fn := func(...Scmer) Scmer { nativeCalls++; return NewInt(-1) }
	declaration := &Declaration{
		Name: "test_tryfold_root_rewrite", Fn: fn,
		Type: &TypeDescriptor{Kind: "func", Return: &TypeDescriptor{Kind: "int"}},
		Optimize: func(v []Scmer, oc *OptimizerContext, useResult bool) (Scmer, *TypeDescriptor) {
			hookCalls++
			result, td, ok := oc.OptimizeRewrite(NewSlice(v), NewSlice([]Scmer{
				NewSymbol("+"), NewInt(20), NewInt(22),
			}), useResult, OptimizerRewriteContract{Name: "test_tryfold_root_rewrite", PreconditionsMet: true, MaxGrowthNodes: 4})
			if !ok {
				t.Fatal("actual existing rewrite owner refused its admitted fixture")
			}
			return result, td
		},
	}
	registerTryFoldRootTestDeclaration(t, &env, declaration)
	for _, head := range []Scmer{NewFunc(fn), NewSymbol(declaration.Name)} {
		if got := TryFold(NewSlice([]Scmer{head}), &env); !got.IsInt() || got.Int() != 42 {
			t.Fatal("non-Const declaration's actual optimizer hook lost its constant result")
		}
	}
	if nativeCalls != 0 || hookCalls != 2 {
		t.Fatalf("wrong owner executed: native=%d hook=%d", nativeCalls, hookCalls)
	}
}

func TestTryFoldRootLeavesOpaqueAndSourceAdaptersToProof(t *testing.T) {
	for _, head := range []Scmer{
		NewSourceInfo(SourceInfo{value: NewSymbol("unresolved")}),
		NewAny(struct{ Label string }{"opaque"}),
		NewSlice([]Scmer{NewSymbol("if"), NewBool(true), NewSymbol("+"), NewSymbol("-")}),
	} {
		if tryFoldRootCannotFold(NewSlice([]Scmer{head, NewInt(1)}), &Globalenv) {
			t.Fatal("unproved head adapter was made a negative certificate")
		}
	}
	expr := NewSourceInfo(SourceInfo{value: NewSlice([]Scmer{NewString("unknown_root"), NewInt(1)})})
	if failure := tryFoldRootTestFailure(func() { TryFold(expr, &Globalenv) }); failure != "tryfold: expression is not constant" {
		t.Fatalf("unexpected source-wrapper refusal: %v", failure)
	}
}
