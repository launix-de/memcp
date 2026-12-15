// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import "testing"

func TestJITNamedProducerAndCollectorUseArgumentBindings(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (produce collect marker)
		(begin (eval 'true) (list (produce) (collect) marker)))`)
	produced, collected := 0, 0
	produce := NewFunc(func(args ...Scmer) Scmer {
		produced++
		if len(args) != 0 {
			t.Fatal("producer received invented arguments")
		}
		return NewString("fresh-input")
	})
	collect := NewFunc(func(args ...Scmer) Scmer {
		collected++
		if len(args) != 0 {
			t.Fatal("collector received invented arguments")
		}
		return NewBool(true)
	})
	marker := NewString("kept")
	want := NewSlice([]Scmer{NewString("fresh-input"), NewBool(true), marker})
	if got := Apply(compiled, produce, collect, marker); !Equal(got, want) || produced != 1 || collected != 1 {
		t.Fatalf("named callable/result changed: %s, calls=%d/%d", String(got), produced, collected)
	}
}

func TestJITNamedNativeSpellingDoesNotFoldOrSpecializeGlobal(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (+)
		(begin (eval 'true) (+ 1 2)))`)
	calls := 0
	callback := NewFunc(func(args ...Scmer) Scmer {
		calls++
		return NewString("local-plus")
	})
	if got := Apply(compiled, callback); got.String() != "local-plus" || calls != 1 {
		t.Fatalf("global builtin replaced the named parameter: %s, calls=%d", String(got), calls)
	}
}

func TestJITConditionUsesItsLexicalCallable(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (+)
		(begin (eval 'true) (if (+ 1 2) 17 19)))`)
	calls := 0
	callback := NewFunc(func(args ...Scmer) Scmer { calls++; return NewBool(false) })
	if got := Apply(compiled, callback); !Equal(got, NewInt(19)) || calls != 1 {
		t.Fatalf("global condition replaced the local callable: %s, calls=%d", String(got), calls)
	}
}

func TestJITClosedAndDefinedAliasesKeepLexicalCallHeads(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	calls := 0
	callback := NewFunc(func(args ...Scmer) Scmer { calls++; return NewString("closed-value") })
	environment := &Env{Vars: Vars{Symbol("produce"): callback}, Outer: &Globalenv}
	value := Eval(Optimize(Read(t.Name(), `(lambda () (produce))`, true), environment, nil), environment)
	compiled := jitCompile(value)
	if compiled.GetTag() != tagProc || compiled.Proc().Compiled == nil {
		t.Fatal("closed callable did not compile")
	}
	if got := Apply(compiled); got.String() != "closed-value" || calls != 1 {
		t.Fatalf("closed callable changed: %s, calls=%d", String(got), calls)
	}
	alias := compileJITExpressionTestProc(t, `(lambda (callback)
		(begin (eval 'true) (define produce callback) (produce)))`)
	if got := Apply(alias, callback); got.String() != "closed-value" || calls != 2 {
		t.Fatalf("defined local alias changed: %s, calls=%d", String(got), calls)
	}
}

func TestJITKnownNativeAliasKeepsItsActualDeclaration(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	for _, test := range []struct {
		name string
		want Scmer
	}{
		{"+", NewInt(5)}, {"<", NewBool(true)},
	} {
		t.Run(test.name, func(t *testing.T) {
			// This captured alias has a different native spelling. Initial
			// native value identity does not make its Env binding immutable.
			environment := &Env{Vars: Vars{Symbol("produce"): Globalenv.Vars[Symbol(test.name)]}, Outer: &Globalenv}
			value := Eval(Optimize(Read(t.Name(), `(lambda (a b) (produce a b))`, true), environment, nil), environment)
			compiled := jitCompile(value)
			if compiled.GetTag() != tagProc || compiled.Proc().Compiled == nil {
				t.Fatal("native alias did not compile")
			}
			if got := Apply(compiled, NewInt(2), NewInt(3)); !Equal(got, test.want) {
				t.Fatalf("native alias identity changed: %s", String(got))
			}
			// Proc.En Vars is mutable; its current native value is not an
			// immutable compiler descriptor. Preserve a later actual rebinding.
			calls := 0
			environment.Vars[Symbol("produce")] = NewFunc(func(args ...Scmer) Scmer { calls++; return NewString("rebound") })
			if got := Apply(compiled, NewInt(2), NewInt(3)); got.String() != "rebound" || calls != 1 {
				t.Fatalf("captured native alias ignored rebinding: %s, calls=%d", String(got), calls)
			}
		})
	}
}

func TestJITUnshadowedAndLiteralNativeCallHeadsRemainAvailable(t *testing.T) {
	scalar := compileJITExpressionTestProc(t, `(lambda (value) (+ value 2))`)
	if got := Apply(scalar, NewInt(7)); !Equal(got, NewInt(9)) {
		t.Fatalf("native scalar changed: %s", String(got))
	}
	scalarCoverage := scalar.Proc().Compiled.Coverage
	if scalarCoverage.NativeCalls+scalarCoverage.InlinedCalls == 0 {
		t.Fatal("unshadowed scalar lost native lowering")
	}
	compiled := compileJITExpressionTestProc(t, `(lambda (limit)
		(produce 0 (lambda (item) (< item limit)) (lambda (item) (+ item 1))))`)
	want := NewSlice([]Scmer{NewInt(0), NewInt(1), NewInt(2)})
	if got := Apply(compiled, NewInt(3)); !Equal(got, want) {
		t.Fatalf("unshadowed native producer changed: %s", String(got))
	}
	coverage := compiled.Proc().Compiled.Coverage
	if coverage.NativeCalls+coverage.InlinedCalls == 0 {
		t.Fatal("unshadowed builtin lost native lowering")
	}
	// An actual native function value is already resolved. A same-spelled
	// local binding cannot change the identity of this literal call head.
	literal := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("+")}),
		Body: NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], NewInt(1), NewInt(2)}), En: &Globalenv})
	literal = jitCompile(literal)
	if literal.GetTag() != tagProc || literal.Proc().Compiled == nil {
		t.Fatal("literal native head did not compile")
	}
	calls := 0
	callback := NewFunc(func(...Scmer) Scmer { calls++; return NewInt(99) })
	if got := Apply(literal, callback); !Equal(got, NewInt(3)) || calls != 0 {
		t.Fatalf("literal native identity changed: %s, calls=%d", String(got), calls)
	}
}

func TestJITLiteralSpecialFormKeepsResolvedIdentity(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	literal := Globalenv.Vars[Symbol("quote")]
	for _, name := range []string{"parameter-shadow", "recursive-name"} {
		t.Run(name, func(t *testing.T) {
			environment := &Env{Vars: make(Vars), Outer: &Globalenv}
			params := NewSlice([]Scmer{NewSymbol("quote")})
			if name == "recursive-name" {
				params = NewSlice(nil)
			}
			value := NewProcStruct(Proc{Params: params,
				Body: NewSlice([]Scmer{literal, NewInt(37)}), En: environment})
			if name == "recursive-name" {
				environment.Vars[Symbol("quote")] = value
			}
			compiled := jitCompile(value)
			if compiled.GetTag() != tagProc || compiled.Proc().Compiled == nil {
				t.Fatal("literal special-form call did not retain its native emitter")
			}
			calls := 0
			callback := NewFunc(func(args ...Scmer) Scmer { calls++; return NewInt(99) })
			var got Scmer
			if name == "parameter-shadow" {
				got = Apply(compiled, callback)
			} else {
				got = Apply(compiled)
			}
			if !Equal(got, NewInt(37)) || calls != 0 {
				t.Fatalf("literal special form used a source binding: got=%s calls=%d", String(got), calls)
			}
		})
	}
}

func TestJITImmutableNativeAliasKeepsItsActualDeclaration(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	for _, test := range []struct {
		name string
		want Scmer
	}{{"+", NewInt(5)}, {"<", NewBool(true)}} {
		t.Run(test.name, func(t *testing.T) {
			native := Globalenv.Vars[Symbol(test.name)]
			// A literal local definition is owned by this syntax. Existing
			// relocation proof can resolve it without freezing Proc.En Vars.
			code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("a"), NewSymbol("b")}),
				NewSlice([]Scmer{NewSymbol("begin"), NewSlice([]Scmer{NewSymbol("define"), NewSymbol("produce"), native}),
					NewSlice([]Scmer{NewSymbol("produce"), NewSymbol("a"), NewSymbol("b")})})})
			compiled := jitCompile(Eval(Optimize(code, &Globalenv, nil), &Globalenv))
			if compiled.GetTag() != tagProc || compiled.Proc().Compiled == nil {
				t.Fatal("immutable literal native alias did not compile")
			}
			if got := Apply(compiled, NewInt(2), NewInt(3)); !Equal(got, test.want) {
				t.Fatalf("literal alias identity changed: %s", String(got))
			}
			coverage := compiled.Proc().Compiled.Coverage
			if coverage.DynamicCalls != 0 || coverage.NativeCalls+coverage.InlinedCalls == 0 {
				t.Fatalf("immutable native alias lost its native path: %+v", coverage)
			}
		})
	}
}

func TestJITCaptureSyntaxPreservesOuterAndQuoteBindings(t *testing.T) {
	compiled := compileJITExpressionTestProc(t, `(lambda (outer quote value) (lambda (item) (list outer quote value item)))`)
	captured := Apply(compiled, NewBool(false), NewBool(false), NewInt(73))
	if captured.GetTag() != tagProc {
		t.Fatalf("nested capture did not return a procedure: %s", String(captured))
	}
	want := NewSlice([]Scmer{NewBool(false), NewBool(false), NewInt(73), NewInt(5)})
	if got := Apply(captured, NewInt(5)); !Equal(got, want) {
		t.Fatalf("native capture changed user namesake values: %s", String(got))
	}
}

func TestLambdaTransferRecognizesNearerCallable(t *testing.T) {
	body := NewSlice([]Scmer{NewSymbol("+"), NewInt(1), NewInt(2)})
	template := &JITLambdaTemplate{Proc: &Proc{Params: NewSlice(nil), Body: body}}
	en := &Env{Vars: Vars{}, Outer: &Globalenv}
	ctx := &JITContext{RuntimeEnv: NewAny(en)}
	if jitLambdaTemplateCapturesFrame(ctx, template) {
		t.Fatal("global-only call captured a frame")
	}
	en.Vars["+"] = Globalenv.Vars["+"]
	if !jitLambdaTemplateCapturesFrame(ctx, template) {
		t.Fatal("nearer mutable alias mistaken for global")
	}
}

func TestJITReturnedLambdaKeepsNearestLiveCallable(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	for _, key := range []Symbol{"+", "private_operation"} {
		t.Run(string(key), func(t *testing.T) {
			calls := 0
			owner := &Env{Vars: Vars{key: NewFunc(func(args ...Scmer) Scmer { calls++; return NewInt(37) })}, Outer: &Globalenv}
			parent := &Env{Vars: Vars{}, Outer: owner}
			call := NewSlice([]Scmer{NewSymbol(string(key)), NewInt(1), NewInt(2)})
			child := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), call, NewInt(0)})
			factory := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: child, En: parent}), true)
			if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
				t.Fatal("factory did not compile")
			}
			retained := Apply(factory)
			if got := Apply(retained); !Equal(got, NewInt(37)) || calls != 1 {
				t.Fatalf("first callback returned %s, calls %d", String(got), calls)
			}
			owner.Vars[key] = NewFunc(func(args ...Scmer) Scmer { calls++; return NewInt(43) })
			for i, f := range []Scmer{retained, Apply(factory)} {
				if got := Apply(f); !Equal(got, NewInt(43)) || calls != 2+i {
					t.Fatalf("after rebinding returned %s, calls %d", String(got), calls)
				}
			}
		})
	}
}
