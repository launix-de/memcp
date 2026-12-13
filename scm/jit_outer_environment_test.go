/*
Copyright (C) 2026 MemCP Contributors
SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import (
	"runtime"
	"testing"
)

func TestJITOuterEnvironmentUseDistinguishesExecutableFramesAndDynamicSyntax(t *testing.T) {
	atomic := NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(1)})
	if got := jitExpressionRuntimeEnvUse(atomic); got != 0 {
		t.Fatalf("actual atomic numbered capture lost its direct path: %v", got)
	}
	for _, c := range []struct {
		source string
		want   jitRuntimeEnvUse
	}{
		{`(outer 1 captured)`, 0},
		{`(outer 0 (+ 1 2))`, 0},
		{`(outer 1 (lambda () (outer 1 (var 1))))`, jitRuntimeEnvLexicalFrame},
		{`(outer 2 (+ (var 1) 1))`, jitRuntimeEnvLexicalFrame},
		{`(outer 1 7)`, jitRuntimeEnvLexicalFrame},
		{`(quote (outer 1 (lambda () (eval captured))))`, 0},
		{`(lambda (outer eval parser) (+ outer eval parser))`, 0},
		{`(eval (quote captured))`, jitRuntimeEnvDynamicSyntax},
		{`(outer 1 (eval (quote captured)))`, jitRuntimeEnvLexicalFrame | jitRuntimeEnvDynamicSyntax},
	} {
		t.Run(c.source, func(t *testing.T) {
			if got := jitExpressionRuntimeEnvUse(Read(t.Name(), c.source, false)); got != c.want {
				t.Fatalf("environment use = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRuntimeLambdaFrameBuilderPreservesNamedSelfAndNumberedValues(t *testing.T) {
	body := NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(1)})
	for _, captured := range []int64{8, 13, 8} {
		value := jitBuildLambdaClosureWithRuntimeEnv(
			NewBool(false), NewSymbol("runtime_frame_factory"), NewSlice(nil), body, NewInt(0),
			NewAny(&Globalenv), NewAny(jitRuntimeEnvFrameMarker), NewNil(), NewNthLocalVar(1), NewInt(captured),
		)
		if value.Proc().En.Vars[Symbol("runtime_frame_factory")].Proc() != value.Proc() {
			t.Fatal("runtime frame builder lost its owned self identity")
		}
		if got := Apply(value); !Equal(got, NewInt(captured)) {
			t.Fatalf("named frame returned %s, want %d", String(got), captured)
		}
	}
}

func TestJITSpecializedTypedFactoryExecutesCompoundOuterInItsOriginalFrame(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	env := newOptimizerTestEnv()
	cacheType := &TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{
		{Kind: "any"}, {Kind: "any"},
		{Kind: "func", CallsOnce: true, Params: []*TypeDescriptor{}, Return: &TypeDescriptor{Kind: "any"}},
	}, Return: &TypeDescriptor{Kind: "any"}}
	env.Vars[Symbol("outer_frame_typed_cache")] = NewTypedFunc(func(args ...Scmer) Scmer {
		return Apply(args[2])
	}, RegisterCallableType(cacheType))
	definition := Optimize(Read(t.Name(), `(define outer_frame_consumer (lambda (cache captured)
		(begin
			(define helper (lambda () (list captured (+ captured 1))))
			(cache "key" nil (lambda () (helper))))))`, true), env, nil)
	Eval(definition, env)
	call := Optimize(Read(t.Name(), `(outer_frame_consumer outer_frame_typed_cache 8)`, true), env, nil).WithoutSourceInfo()
	if !call.IsSlice() || len(call.Slice()) == 0 || !call.Slice()[0].IsProc() {
		t.Fatal("typed callable no longer publishes a specialized procedure")
	}
	compiled := CompileJIT(call.Slice()[0], true)
	if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
		t.Fatal("specialized consumer did not compile to native code")
	}
	for _, captured := range []int64{8, 13, 8} {
		want := NewSlice([]Scmer{NewInt(captured), NewInt(captured + 1)})
		if got := Apply(compiled, env.Vars[Symbol("outer_frame_typed_cache")], NewInt(captured)); !Equal(got, want) {
			t.Fatalf("specialized JIT factory returned %s, want %s", String(got), String(want))
		}
	}
}

func TestJITCompoundOuterFactoriesRetainCompleteIndependentFrames(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, payload Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), payload})
	}
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	captured := outer(1, NewNthLocalVar(1))
	helper := lambda(NewSlice([]Scmer{NewFunc(List), captured,
		NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], captured, NewInt(1)})}))
	for _, c := range []struct {
		name       string
		body       Scmer
		depth      int
		returnsFn  bool
		wantScalar bool
	}{
		{"zero-argument factory", lambda(NewSlice([]Scmer{outer(1, helper)})), 1, false, false},
		{"returned closure", lambda(outer(1, helper)), 1, true, false},
		{"nested factory", lambda(lambda(NewSlice([]Scmer{outer(2, helper)}))), 2, false, false},
		{"compound arithmetic", lambda(outer(1, NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], NewNthLocalVar(1), NewInt(1)}))), 1, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("unused"), NewSymbol("captured")}), Body: c.body, En: &Globalenv, NumVars: 2})
			compiled := CompileJIT(root, true)
			if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
				t.Fatal("outer factory did not compile to native code")
			}
			values := []int64{8, 13, 8}
			factories := make([]Scmer, len(values))
			for i, value := range values {
				factory := Apply(compiled, NewNil(), NewInt(value))
				for level := 1; level < c.depth; level++ {
					factory = Apply(factory)
				}
				if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
					t.Fatal("zero-argument factory fell back from native execution")
				}
				if c.returnsFn {
					factory = Apply(factory)
					if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
						t.Fatal("returned closure fell back from native execution")
					}
				}
				factories[i] = factory
			}
			runtime.GC()
			for i, factory := range factories {
				want := NewSlice([]Scmer{NewInt(values[i]), NewInt(values[i] + 1)})
				if c.wantScalar {
					want = NewInt(values[i] + 1)
				}
				if got := Apply(factory); !Equal(got, want) {
					t.Fatalf("retained frame returned %s, want %s", String(got), String(want))
				}
			}
		})
	}
}

func TestJITRuntimeCaptureExportStopsAtActualCapturedEnvironment(t *testing.T) {
	grand := &Env{Vars: Vars{"grand_name": NewString("grand")}, VarsNumbered: []Scmer{NewInt(202)}, Outer: &Globalenv}
	parent := &Env{Vars: Vars{"parent_name": NewString("parent")}, VarsNumbered: []Scmer{NewInt(101)}, Outer: grand}
	copied := &Env{Vars: Vars{"copied_name": NewString("copied")}, VarsNumbered: []Scmer{NewInt(33)}, Outer: parent}
	current := &Env{Vars: Vars{"current_name": NewString("current")}, VarsNumbered: []Scmer{NewInt(44)}, Outer: copied}
	captured := jitCapturedEnv(parent)
	if captured.RuntimeEnv != parent || captured.Outer.RuntimeEnv != grand || captured.Outer.Outer.RuntimeEnv != &Globalenv {
		t.Fatal("captured descriptors lost the exact runtime environment origin")
	}
	ctx := &JITContext{RuntimeEnv: NewAny(parent), Env: &JITEnv{
		Vars:     map[Symbol]JITValueDesc{"current_name": {Loc: LocImm, Imm: NewString("current")}},
		Numbered: []JITValueDesc{{Loc: LocImm, Imm: NewInt(44)}},
		Outer: &JITEnv{
			Vars:     map[Symbol]JITValueDesc{"copied_name": {Loc: LocImm, Imm: NewString("copied")}},
			Numbered: []JITValueDesc{{Loc: LocImm, Imm: NewInt(33)}}, Outer: captured,
		},
	}}
	// Stabilization is the existing explicit JITEnv clone owner. Immediate
	// descriptors need no native emitter while their origin must survive it.
	ctx.Env = ctx.StabilizeJITEnv(ctx.Env, true)
	expressions := jitRuntimeCaptureArgExprs(ctx)
	values := make([]Scmer, len(expressions))
	for i, expression := range expressions {
		values[i] = Eval(expression, current)
	}
	rebuilt := jitRuntimeEnvFromCaptures(values, false)
	if rebuilt.Outer.Outer != parent || rebuilt.Outer.Outer.Outer != grand {
		t.Fatal("captured parent/grandparent was duplicated or replaced")
	}
	for depth, want := range []int64{44, 33, 101, 202} {
		frame := rebuilt
		for i := 0; i < depth; i++ {
			frame = frame.Outer
		}
		if !Equal(frame.VarsNumbered[0], NewInt(want)) {
			t.Fatalf("frame %d returned %s, want %d", depth, String(frame.VarsNumbered[0]), want)
		}
	}
}

func TestJITRuntimeCapturePreservesEmptyAndSelectedOwnedFrames(t *testing.T) {
	grand := &Env{Vars: Vars{"grand_name": NewString("grand")}, VarsNumbered: []Scmer{NewInt(202)}, Outer: &Globalenv}
	parent := &Env{Vars: Vars{"parent_name": NewString("parent")}, VarsNumbered: []Scmer{NewInt(101)}, Outer: grand, Nodefine: true}
	empty := &Env{Outer: parent}
	captured := jitCapturedEnv(empty)
	if captured == nil || captured.RuntimeEnv != empty || captured.Outer.RuntimeEnv != parent {
		t.Fatal("empty or named captured frame disappeared")
	}
	ctx := &JITContext{RuntimeEnv: NewAny(empty), Env: captured.Outer}
	args := jitRuntimeCaptureArgExprs(ctx)
	if len(args) != 1 || args[0].Any() != parent {
		t.Fatal("selected captured frame was exported as an additional native frame")
	}
	if current := jitRuntimeEnvFromCaptures(args, false); current != parent {
		t.Fatal("anonymous/current-scope capture copied the actual binding owner")
	}
	owned := jitRuntimeEnvFromCaptures(args, true)
	if owned == parent || owned.Outer != grand || owned.Nodefine != parent.Nodefine || !Equal(owned.VarsNumbered[0], NewInt(101)) || !Equal(owned.Vars["parent_name"], NewString("parent")) {
		t.Fatal("selected current frame was not cloned at the same lexical depth")
	}
	body := NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(0)})
	named := jitBuildLambdaClosureWithRuntimeEnv(NewBool(false), NewSymbol("selected_self"), NewSlice(nil), body, NewInt(0), args[0])
	if named.Proc().En == parent || named.Proc().En.Outer != grand || named.Proc().En.Vars["selected_self"].Proc() != named.Proc() {
		t.Fatal("named zero-export builder did not own exactly its selected frame")
	}
	if _, exists := parent.Vars["selected_self"]; exists {
		t.Fatal("named self binding mutated the original captured frame")
	}
	if got := Apply(named); !Equal(got, NewInt(101)) {
		t.Fatalf("named zero-export closure returned %s, want 101", String(got))
	}
	owned.Vars["parent_name"] = NewString("private")
	owned.VarsNumbered[0] = NewInt(999)
	if !Equal(parent.Vars["parent_name"], NewString("parent")) || !Equal(parent.VarsNumbered[0], NewInt(101)) {
		t.Fatal("owned frame mutation escaped into the captured parent")
	}
}

func TestJITCompoundOuterRetainsDistinctParentsGrandparentsAndNamedValues(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, payload Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), payload})
	}
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	helper := lambda(NewSlice([]Scmer{NewFunc(List), outer(1, NewNthLocalVar(1)),
		outer(2, NewNthLocalVar(0)), outer(3, NewNthLocalVar(0)), NewSymbol("parent_name"), NewSymbol("grand_name")}))
	body := lambda(NewSlice([]Scmer{outer(1, helper)}))
	var callbacks, expected []Scmer
	for _, scope := range []struct {
		parent, grand         int64
		parentName, grandName string
	}{{101, 202, "first parent", "first grand"}, {303, 404, "second parent", "second grand"}} {
		grand := &Env{Vars: Vars{"grand_name": NewString(scope.grandName)}, VarsNumbered: []Scmer{NewInt(scope.grand)}, Outer: &Globalenv}
		parent := &Env{Vars: Vars{"parent_name": NewString(scope.parentName)}, VarsNumbered: []Scmer{NewInt(scope.parent)}, Outer: grand}
		root := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("unused"), NewSymbol("captured")}), Body: body, En: parent, NumVars: 2})
		compiled := CompileJIT(root, true)
		if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
			t.Fatal("parent-bearing root did not compile to native code")
		}
		for _, value := range []int64{8, 13, 8} {
			callback := Apply(compiled, NewNil(), NewInt(value))
			if callback.Proc() == nil || callback.Proc().nativeCode() == 0 {
				t.Fatal("parent-bearing zero-argument factory lost native execution")
			}
			callbacks = append(callbacks, callback)
			expected = append(expected, NewSlice([]Scmer{NewInt(value), NewInt(scope.parent), NewInt(scope.grand), NewString(scope.parentName), NewString(scope.grandName)}))
		}
	}
	runtime.GC()
	for i, callback := range callbacks {
		if got := Apply(callback); !Equal(got, expected[i]) {
			t.Fatalf("retained frame chain returned %s, want %s", String(got), String(expected[i]))
		}
	}
}

func TestJITCompoundOuterRetainsAnEmptyCapturedFrame(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	body := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
		NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewInt(7)}), NewInt(0)})
	root := NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: &Globalenv})
	compiled := CompileJIT(root, true)
	if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
		t.Fatal("empty outer root did not compile to native code")
	}
	callback := Apply(compiled)
	if callback.Proc() == nil || callback.Proc().nativeCode() == 0 {
		t.Fatal("empty-frame closure did not compile to native code")
	}
	runtime.GC()
	if got := Apply(callback); !Equal(got, NewInt(7)) {
		t.Fatalf("empty-frame OUTER returned %s, want 7", String(got))
	}
}
