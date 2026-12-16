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
	captured := jitCapturedEnv(parent, 0, false)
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
	plan := jitPlanRuntimeCaptures(ctx, ctx.Env, true)
	expressions := append([]Scmer{NewAny(plan.tail)}, plan.args...)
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
	captured := jitCapturedEnv(empty, 0, false)
	if captured == nil || captured.RuntimeEnv != empty || captured.Outer.RuntimeEnv != parent {
		t.Fatal("empty or named captured frame disappeared")
	}
	ctx := &JITContext{RuntimeEnv: NewAny(empty), Env: captured.Outer}
	plan := jitPlanRuntimeCaptures(ctx, ctx.Env, true)
	args := append([]Scmer{NewAny(plan.tail)}, plan.args...)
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

func TestJITRuntimeCaptureOriginDistinguishesRootAndFixedSharedPointers(t *testing.T) {
	parent := &Env{Vars: Vars{"captured": NewInt(8)}, Outer: &Globalenv}
	ctx := &JITContext{RuntimeEnv: NewAny(parent), RuntimeEnvOwner: true}
	ctx.Env = jitCapturedEnv(parent, 1, false)
	root := jitPlanRuntimeCaptures(ctx, ctx.Env, true)
	if root.tail != parent || root.rootDepth != 1 || len(root.args) != 0 {
		t.Fatal("main Proc origin lost its actual invocation-relative authority")
	}
	ctx.Env = jitCapturedEnv(parent, 0, false)
	fixed := jitPlanRuntimeCaptures(ctx, ctx.Env, true)
	if fixed.tail != parent || fixed.rootDepth != 0 || len(fixed.args) != 0 {
		t.Fatal("separate captured Proc was rebound merely because Env pointers matched")
	}
}

func TestJITInvocationEnvironmentRootsAreDemandDriven(t *testing.T) {
	ctx := &JITContext{RuntimeEnvOwner: true}
	if ctx.UsesRuntimeEnv || ctx.MaxSpillOffset != 0 {
		t.Fatal("unused invocation environment allocated roots")
	}
	first := jitCurrentRuntimeEnv(ctx)
	used := ctx.MaxSpillOffset
	second := jitCurrentRuntimeEnv(ctx)
	if !ctx.UsesRuntimeEnv || used != 16 || ctx.MaxSpillOffset != used || first.StackOff != second.StackOff || first.StackOff >= 0 || ctx.RuntimeEnvProcOff >= 0 {
		t.Fatal("runtime environment roots were not allocated once on actual demand")
	}
}

func TestJITRetainedFactoryWithSessionUsesEachInvocationTailAfterGC(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, payload Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), payload})
	}
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	firstSession, secondSession, thirdSession := NewSession(), NewSession(), NewSession()
	for i, session := range []Scmer{firstSession, secondSession, thirdSession} {
		Apply(session, NewString("tag"), NewInt([]int64{8, 13, 8}[i]))
	}
	grand := &Env{VarsNumbered: []Scmer{NewInt(202)}, Outer: &Globalenv}
	parent := &Env{Vars: Vars{"session": firstSession}, VarsNumbered: []Scmer{NewInt(101)}, Outer: grand}
	values := NewSlice([]Scmer{NewFunc(List), NewSymbol("session"),
		NewSlice([]Scmer{NewSymbol("session"), NewString("tag")}), outer(1, NewNthLocalVar(0)), outer(2, NewNthLocalVar(0))})
	helper := lambda(outer(1, values))
	factory := lambda(outer(1, helper))
	root := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: factory, En: parent}), true)
	if root.Proc() == nil || root.Proc().nativeCode() == 0 {
		t.Fatal("factory root did not compile to native code")
	}
	retained := Apply(root)
	if retained.Proc() == nil || retained.Proc().nativeCode() == 0 {
		t.Fatal("retained factory did not compile to native code")
	}
	code := retained.Proc().nativeCode()
	callbacks := []Scmer{WithSession(secondSession, retained), WithSession(thirdSession, retained), Apply(retained)}
	if retained.Proc().nativeCode() != code {
		t.Fatal("WithSession replaced the original factory code")
	}
	for _, callback := range callbacks {
		if callback.Proc() == nil || callback.Proc().nativeCode() == 0 {
			t.Fatal("rebound factory disabled native execution")
		}
	}
	runtime.GC()
	for i, session := range []Scmer{secondSession, thirdSession, firstSession} {
		want := NewSlice([]Scmer{session, NewInt([]int64{13, 8, 8}[i]), NewInt(101), NewInt(202)})
		if got := Apply(callbacks[i]); !Equal(got, want) {
			t.Fatalf("rebound retained factory returned %s, want %s", String(got), String(want))
		}
	}
}

func TestJITLambdaRebindFactorySharesCodeAndUsesNewEnvironment(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	env := &Env{Vars: Vars{"captured": NewInt(99)}, Outer: &Globalenv}
	original := Eval(Read(t.Name(), `(lambda () (lambda () (outer 1 (+ captured 1))))`, false), env)
	var code uintptr
	var callbacks []Scmer
	for _, captured := range []int64{8, 13, 8} {
		rebound := LambdaRebind(original, NewInt(captured))
		if rebound.Proc() == nil || rebound.Proc().nativeCode() == 0 {
			t.Fatal("environment-backed template lost native execution")
		}
		if code == 0 {
			code = rebound.Proc().nativeCode()
		} else if rebound.Proc().nativeCode() != code {
			t.Fatal("LambdaRebind recompiled instead of preserving the shared code contract")
		}
		callback := Apply(rebound)
		if callback.Proc() == nil || callback.Proc().nativeCode() == 0 {
			t.Fatal("rebound returned factory lost native execution")
		}
		callbacks = append(callbacks, callback)
	}
	runtime.GC()
	for i, want := range []int64{9, 14, 9} {
		if got := Apply(callbacks[i]); !Equal(got, NewInt(want)) {
			t.Fatalf("shared-code rebound factory returned %s, want %d", String(got), want)
		}
	}
}

func TestJITInvocationEnvironmentRootsSurviveEarlierAllocatorSnapshots(t *testing.T) {
	ctx := &JITContext{RuntimeEnvOwner: true, SpillOffset: 8, MaxSpillOffset: 64}
	before := ctx.SnapshotAllocState()
	jitCurrentRuntimeEnv(ctx)
	if ctx.RuntimeEnvOff != -72 || ctx.RuntimeEnvProcOff != -80 {
		t.Fatal("invocation roots overlapped a previously emitted sibling spill")
	}
	ctx.RestoreAllocState(before)
	if got := ctx.AllocSpill(8); got != -88 {
		t.Fatalf("allocator rewind reused an invocation root: %d", got)
	}
	for _, offset := range []int32{ctx.RuntimeEnvOff, ctx.RuntimeEnvProcOff} {
		if _, exists := ctx.StackRoots[jitStackRoot{base: jitStackRootFrameBP, offset: offset}]; !exists {
			t.Fatal("allocator rewind discarded a live invocation root")
		}
	}
}

func TestJITInvocationEnvironmentRootsCoverEarlierBodySafepointsOnly(t *testing.T) {
	ctx := &JITContext{RuntimeEnvOwner: true, Safepoints: []jitSafepoint{{pcOffset: 1}, {pcOffset: 2, entry: true}}}
	jitCurrentRuntimeEnv(ctx)
	maps := ctx.finalizeStackMaps(128, 0)
	for _, offset := range []int32{ctx.RuntimeEnvOff, ctx.RuntimeEnvProcOff} {
		word := (128 + offset) / 8
		if maps[0].pointerMap[word/8]&(1<<uint(word%8)) == 0 {
			t.Fatal("a body safepoint emitted before Env demand did not trace its initialized roots")
		}
		if maps[1].pointerMap[word/8]&(1<<uint(word%8)) != 0 {
			t.Fatal("entry stack-growth metadata traced roots before entry initialization")
		}
	}
}

func TestJITWithSessionTimeThunkUsesActualInvocationEnvironment(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	first, second := NewSession(), NewSession()
	Apply(first, NewString("tag"), NewInt(8))
	Apply(second, NewString("tag"), NewInt(13))
	body := NewSlice([]Scmer{compilerSpecialForm("time"), NewSlice([]Scmer{NewSymbol("session"), NewString("tag")})})
	root := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: &Env{Vars: Vars{"session": first}, Outer: &Globalenv}}), true)
	if root.Proc() == nil || root.Proc().nativeCode() == 0 {
		t.Fatal("time wrapper did not compile to native code")
	}
	runtime.GC()
	if got := WithSession(second, root); !Equal(got, NewInt(13)) {
		t.Fatalf("rebound time thunk returned %s, want 13", String(got))
	}
	if got := WithSession(first, root); !Equal(got, NewInt(8)) {
		t.Fatalf("second time invocation returned %s, want 8", String(got))
	}
	if got := Apply(root); !Equal(got, NewInt(8)) {
		t.Fatalf("rebinding mutated the original time wrapper: %s", String(got))
	}
}

func TestJITWithSessionParallelThunksKeepPrivateContextsAcrossGC(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	first, second, third := NewSession(), NewSession(), NewSession()
	for i, session := range []Scmer{first, second, third} {
		Apply(session, NewString("tag"), NewInt([]int64{8, 13, 21}[i]))
	}
	checkpoint := NewFunc(func(...Scmer) Scmer { runtime.GC(); return NewNil() })
	branch := func(key string, increment int64) Scmer {
		value := NewSlice([]Scmer{Globalenv.Vars["+"], NewSlice([]Scmer{NewSymbol("session"), NewString("tag")}), NewInt(increment)})
		return NewSlice([]Scmer{compilerSpecialForm("begin"), NewSlice([]Scmer{checkpoint}), NewSlice([]Scmer{NewSymbol("session"), NewString(key), value})})
	}
	body := NewSlice([]Scmer{compilerSpecialForm("parallel"), branch("left", 0), branch("right", 1)})
	root := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: &Env{Vars: Vars{"session": first}, Outer: &Globalenv}}), true)
	if root.Proc() == nil || root.Proc().nativeCode() == 0 {
		t.Fatal("parallel wrapper did not compile to native code")
	}
	WithSession(second, root)
	WithSession(third, root)
	for i, session := range []Scmer{second, third} {
		want := []int64{13, 21}[i]
		if left, right := Apply(session, NewString("left")), Apply(session, NewString("right")); !Equal(left, NewInt(want)) || !Equal(right, NewInt(want+1)) {
			t.Fatalf("parallel context returned %s/%s, want %d/%d", String(left), String(right), want, want+1)
		}
	}
	if !Apply(first, NewString("left")).IsNil() || !Apply(first, NewString("right")).IsNil() {
		t.Fatal("parallel rebound thunks mutated the original session")
	}
}

func TestJITWithSessionMetadataThunkUsesActualInvocationEnvironment(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	first, second := NewSession(), NewSession()
	var observed []Scmer
	metadata := optimizerProcReturnTemplate{Return: tiZero, HasReturn: true}
	read := NewFunc(func(args ...Scmer) Scmer {
		observed = append(observed, args[0])
		runtime.GC()
		return NewAny(metadata)
	})
	value := NewProcStruct(Proc{Params: NewSlice(nil), Body: NewInt(7), En: &Globalenv})
	body := NewSlice([]Scmer{compilerSpecialForm("optimizer_proc_return"), value, NewSlice([]Scmer{read, NewSymbol("session")})})
	root := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: &Env{Vars: Vars{"session": first}, Outer: &Globalenv}}), true)
	if root.Proc() == nil || root.Proc().nativeCode() == 0 {
		t.Fatal("metadata wrapper did not compile to native code")
	}
	for _, session := range []Scmer{second, first} {
		result := WithSession(session, root)
		if result.Proc() == nil || result.Proc().nativeCode() == 0 || result.Proc().OptimizerMeta == nil || !result.Proc().OptimizerMeta.HasReturn {
			t.Fatal("metadata thunk lost its native procedure or result metadata")
		}
		if got := Apply(result); !Equal(got, NewInt(7)) {
			t.Fatalf("metadata thunk changed the complete result: %s", String(got))
		}
	}
	if !Equal(NewSlice(observed), NewSlice([]Scmer{second, first})) {
		t.Fatalf("metadata thunks observed the wrong contexts: %s", String(NewSlice(observed)))
	}
}

func TestJITNilInvocationEnvironmentUsesGlobalRuntimeSymbolOwner(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	for _, call := range []bool{false, true} {
		name := Symbol(t.Name() + map[bool]string{false: "_value", true: "_call"}[call])
		previous, existed := Globalenv.Vars[name]
		delete(Globalenv.Vars, name)
		func() {
			defer func() {
				if existed {
					Globalenv.Vars[name] = previous
				} else {
					delete(Globalenv.Vars, name)
				}
			}()
			body := NewSymbol(string(name))
			if call {
				body = NewSlice([]Scmer{body, NewInt(8)})
			}
			// Keep the raw unoptimized body and nil En. Install the name only
			// after compilation so the actual runtime-symbol owner is exercised.
			original := NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: nil})
			if original.Proc().En != nil {
				t.Fatal("fixture normalized En before compilation")
			}
			compiled := CompileJIT(original, true)
			if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
				t.Fatal("nil-En raw procedure did not compile to native code")
			}
			want := NewInt(42)
			if call {
				Globalenv.Vars[name] = NewFunc(func(args ...Scmer) Scmer { return NewInt(int64(ToInt(args[0]) + 1)) })
				want = NewInt(9)
			} else {
				Globalenv.Vars[name] = want
			}
			runtime.GC()
			if got := Apply(compiled); !Equal(got, want) {
				t.Fatalf("nil-En runtime binding returned %s, want %s", String(got), String(want))
			}
		}()
	}
}

func TestJITSelectedRuntimeAncestorUsesActualNamesAndNumberedCells(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), body})
	}
	makeEnv := func(parent, grand int64) *Env {
		return &Env{Vars: Vars{"selected_v": NewInt(parent), "+": NewFunc(func(...Scmer) Scmer { return NewInt(parent + 1) })}, VarsNumbered: []Scmer{NewInt(parent)},
			Outer: &Env{Vars: Vars{"selected_v": NewInt(grand), "+": NewFunc(func(...Scmer) Scmer { return NewInt(grand + 1) })},
				VarsNumbered: []Scmer{NewInt(grand)}, Outer: &Globalenv}}
	}
	body := outer(2, NewSlice([]Scmer{NewFunc(List), NewSymbol("selected_v"), NewNthLocalVar(0),
		NewSlice([]Scmer{NewSymbol("+")})}))
	first := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: makeEnv(101, 202)}), true)
	if first.Proc() == nil || first.Proc().nativeCode() == 0 {
		t.Fatal("selected ancestor did not compile")
	}
	for _, values := range [][2]int64{{101, 202}, {301, 402}, {101, 202}} {
		bound := jitRebindProcCapture(first.Proc(), makeEnv(values[0], values[1]), NewSymbol("unused"), NewNil(), false, NewNil())
		if bound == nil || bound.nativeCode() != first.Proc().nativeCode() {
			t.Fatal("selected lookup lost existing shared-code binding")
		}
		runtime.GC()
		want := NewSlice([]Scmer{NewInt(values[1]), NewInt(values[1]), NewInt(values[1] + 1)})
		if got := Apply(NewProcStruct(bound.Snapshot())); !Equal(got, want) {
			t.Fatalf("selected actual ancestor = %s, want %s", String(got), String(want))
		}
	}
}

func TestJITAnonymousRuntimeFrameTemplateReusesCodeAcrossValuesAndTypes(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), body})
	}
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	// The child evaluates a compound OUTER in its captured factory frame. Its
	// actual native list head remains immutable even when the value is a string,
	// a list or another callable; no first captured value supplies type facts.
	child := lambda(outer(1, NewSlice([]Scmer{NewFunc(List), NewNthLocalVar(0), NewNthLocalVar(0)})))
	factory := CompileJIT(NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("captured")}), Body: child, NumVars: 1, En: &Globalenv}), true)
	if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
		t.Fatal("factory did not compile")
	}
	values := []Scmer{NewInt(8), NewString("thirteen"), NewSlice([]Scmer{NewInt(8)}), NewFunc(func(...Scmer) Scmer { return NewInt(99) })}
	callbacks := make([]Scmer, len(values))
	var code uintptr
	for i, value := range values {
		callbacks[i] = Apply(factory, value)
		proc := callbacks[i].Proc()
		if !jitProcRuntimeFrameTemplate(proc) || proc.nativeCode() == 0 {
			t.Fatal("anonymous runtime frame did not use a native reusable template")
		}
		if code == 0 {
			code = proc.nativeCode()
		} else if proc.nativeCode() != code {
			t.Fatal("one parent construction site compiled each captured value again")
		}
	}
	runtime.GC()
	for i, value := range values {
		want := NewSlice([]Scmer{value, value})
		if got := Apply(callbacks[i]); !Equal(got, want) {
			t.Fatalf("shared child = %s, want %s", String(got), String(want))
		}
	}
}

func TestJITReusableRuntimeFrameRetainsSelectedNestedClosureAndSession(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(depth int64, body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(depth), body})
	}
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	grand := &Env{Vars: Vars{"v": NewInt(202)}, VarsNumbered: []Scmer{NewInt(202)}, Outer: &Globalenv}
	first, second := NewSession(), NewSession()
	parent := &Env{Vars: Vars{"session": first, "v": NewInt(101)}, VarsNumbered: []Scmer{NewInt(101)}, Outer: grand}
	value := NewSlice([]Scmer{NewFunc(List), NewSymbol("session"), outer(1, NewSymbol("v")), outer(1, NewNthLocalVar(0)), outer(2, NewSymbol("v")), outer(2, NewNthLocalVar(0))})
	// Both constructions take place in the selected actual parent frame. A
	// nested child must not duplicate it in front of the grandparent tail.
	root := CompileJIT(NewProcStruct(Proc{Params: NewSlice(nil), Body: lambda(outer(1, lambda(outer(1, value)))), En: parent}), true)
	if root.Proc() == nil || root.Proc().nativeCode() == 0 {
		t.Fatal("root did not compile")
	}
	retained := Apply(root)
	if !jitProcRuntimeFrameTemplate(retained.Proc()) || retained.Proc().nativeCode() == 0 {
		t.Fatal("retained frame template missing")
	}
	code := retained.Proc().nativeCode()
	callbacks := []Scmer{WithSession(second, retained), WithSession(first, retained), Apply(retained)}
	var childCode uintptr
	for _, callback := range callbacks {
		if !jitProcRuntimeFrameTemplate(callback.Proc()) || callback.Proc().nativeCode() == 0 {
			t.Fatal("nested native template missing")
		}
		if childCode == 0 {
			childCode = callback.Proc().nativeCode()
		} else if callback.Proc().nativeCode() != childCode {
			t.Fatal("session binding compiled the same child template again")
		}
	}
	if retained.Proc().nativeCode() != code {
		t.Fatal("session binding changed retained code")
	}
	runtime.GC()
	for i, session := range []Scmer{second, first, first} {
		want := NewSlice([]Scmer{session, NewInt(101), NewInt(101), NewInt(202), NewInt(202)})
		if got := Apply(callbacks[i]); !Equal(got, want) {
			t.Fatalf("nested selected frame = %s, want %s", String(got), String(want))
		}
	}
}

func TestJITReusableRuntimeFrameLambdaRebindKeepsCodeAndTypedValues(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := func(body Scmer) Scmer { return NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), body}) }
	lambda := func(body Scmer) Scmer {
		return NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), body, NewInt(0)})
	}
	env := &Env{Vars: Vars{"captured": NewInt(99)}, Outer: &Globalenv}
	original := Eval(lambda(lambda(outer(NewSlice([]Scmer{NewFunc(List), NewSymbol("captured")})))), env)
	var rootCode, childCode uintptr
	values := []Scmer{NewInt(8), NewString("thirteen"), NewBool(true)}
	var callbacks []Scmer
	for _, value := range values {
		bound := LambdaRebind(original, value)
		if bound.Proc() == nil || bound.Proc().nativeCode() == 0 {
			t.Fatal("lambda_rebind lost native factory")
		}
		if rootCode == 0 {
			rootCode = bound.Proc().nativeCode()
		} else if bound.Proc().nativeCode() != rootCode {
			t.Fatal("lambda_rebind replaced retained factory code")
		}
		child := Apply(bound)
		if !jitProcRuntimeFrameTemplate(child.Proc()) || child.Proc().nativeCode() == 0 {
			t.Fatal("rebound child did not use a reusable native frame template")
		}
		if childCode == 0 {
			childCode = child.Proc().nativeCode()
		} else if child.Proc().nativeCode() != childCode {
			t.Fatal("lambda_rebind compiled each child environment again")
		}
		callbacks = append(callbacks, child)
	}
	runtime.GC()
	for i, callback := range callbacks {
		want := NewSlice([]Scmer{values[i]})
		if got := Apply(callback); !Equal(got, want) {
			t.Fatalf("rebound native child = %s, want %s", String(got), String(want))
		}
	}
}

func TestJITRuntimeFrameReuseDoesNotFreezeAnExternalCallable(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	outer := NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewSlice([]Scmer{NewNthLocalVar(0), NewInt(7)})})
	child := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil), outer, NewInt(0)})
	factory := CompileJIT(NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("operation")}), Body: child, NumVars: 1, En: &Globalenv}), true)
	if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
		t.Fatal("native callable factory missing")
	}
	callbacks := make([]Scmer, 2)
	for i := range callbacks {
		offset := int64(i + 10)
		callbacks[i] = Apply(factory, NewFunc(func(args ...Scmer) Scmer { return NewInt(int64(ToInt(args[0])) + offset) }))
		proc := callbacks[i].Proc()
		if proc == nil || proc.nativeCode() == 0 {
			t.Fatal("unproved new reuse disabled the existing native bound path")
		}
		if jitProcRuntimeFrameTemplate(proc) {
			t.Fatal("external callable kind was incorrectly admitted from the first captured value")
		}
	}
	runtime.GC()
	for i, callback := range callbacks {
		if got := Apply(callback); !Equal(got, NewInt(int64(17+i))) {
			t.Fatalf("bound external callable = %s, want %d", String(got), 17+i)
		}
	}
}

func TestJITRuntimeTemplateMetadataKeepsLiteralNativeIdentity(t *testing.T) {
	unknown := &JITEnv{DynamicRuntime: true, RuntimeDepth: 1}
	ctx := &JITContext{Env: &JITEnv{Vars: map[Symbol]JITValueDesc{"list": {Loc: LocInputPair, Type: JITTypeUnknown}}, Outer: unknown}, RuntimeEnvOwner: true}
	if got := jitCallDeclaration(ctx, NewFunc(List), ctx.Env); got == nil || got.Name != "list" {
		t.Fatal("literal native list lost its declaration under a namesake formal")
	}
	if got := jitCallDeclaration(ctx, NewSymbol("list"), ctx.Env); got != nil {
		t.Fatal("namesake source formal borrowed global native list metadata")
	}
	if got := jitCallDeclaration(ctx, NewSymbol("+"), unknown); got != nil {
		t.Fatal("opaque external source name borrowed the first/global callable metadata")
	}
	if got := jitCallDeclaration(ctx, compilerSpecialForm("quote"), ctx.Env); got == nil || got.SyntaxKind != SyntaxQuote {
		t.Fatal("literal native quote lost its syntax identity")
	}
}

func TestJITRuntimeTemplateLiteralQuoteRemainsInertUnderNamesake(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	payload := NewSlice([]Scmer{NewSymbol("quote"), NewSymbol("eval"), NewSymbol("setN"), NewSymbol("not_a_binding")})
	quoted := NewSlice([]Scmer{compilerSpecialForm("quote"), payload})
	body := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
		NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), quoted}), NewInt(0)})
	factory := CompileJIT(NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("quote")}), Body: body, NumVars: 1, En: &Globalenv}), true)
	if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
		t.Fatal("literal quote factory did not compile")
	}
	var code uintptr
	var callbacks []Scmer
	for _, namesake := range []Scmer{NewBool(false), NewFunc(List), NewString("data")} {
		callback := Apply(factory, namesake)
		if !jitProcRuntimeFrameTemplate(callback.Proc()) || callback.Proc().nativeCode() == 0 {
			t.Fatal("literal quote lost native reusable admission")
		}
		if code == 0 {
			code = callback.Proc().nativeCode()
		} else if code != callback.Proc().nativeCode() {
			t.Fatal("literal quote compiled again for each namesake value")
		}
		callbacks = append(callbacks, callback)
	}
	runtime.GC()
	for _, callback := range callbacks {
		if got := Apply(callback); !Equal(got, payload) {
			t.Fatalf("inert quote payload = %s, want %s", String(got), String(payload))
		}
	}
}

func TestJITNestedExecutableSourceCarriersKeepNativeCodeAndLocations(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	for _, optimized := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "optimized-legacy"}[optimized], func(t *testing.T) {
			previousTrace, previousCoverage := SettingsHaveGoodBacktraces, SettingsTrackSourceCoverage
			SettingsHaveGoodBacktraces, SettingsTrackSourceCoverage = true, true
			defer func() { SettingsHaveGoodBacktraces, SettingsTrackSourceCoverage = previousTrace, previousCoverage }()
			sourceName := t.Name()
			body := NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], NewNthLocalVar(0), NewInt(1)})
			for index := 0; index < 4; index++ {
				source := SourceInfo{source: sourceName, line: index + 1, col: index + 2, value: body}
				if optimized && index%2 == 1 {
					body = NewAny(source)
				} else {
					body = NewSourceInfo(source)
				}
			}
			value := NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("value")}), Body: body, NumVars: 1, En: &Globalenv})
			if optimized {
				code := NewSlice([]Scmer{compilerSpecialForm("lambda"), value.Proc().Params, body, NewInt(1)})
				value = Eval(Optimize(code, &Globalenv, nil), &Globalenv)
			}
			depth := 0
			for expression := value.Proc().Body; expression.IsSourceInfo(); expression = expression.SourceInfo().value {
				depth++
			}
			if depth != 4 {
				t.Fatalf("fixture did not retain all executable source carriers: %d", depth)
			}
			compiled := CompileJIT(value, true)
			if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
				t.Fatal("nested executable source wrappers lost native compilation")
			}
			for _, input := range []int64{4, 8, 4} {
				if got := Apply(compiled, NewInt(input)); !Equal(got, NewInt(input+1)) {
					t.Fatalf("native nested source result: %s", String(got))
				}
			}
			seen := map[int32]bool{}
			for _, entry := range compiled.Proc().compiled().Arena.loadSourceEntries() {
				if entry.file == sourceName {
					seen[entry.line] = true
				}
			}
			for line := int32(1); line <= 4; line++ {
				if !seen[line] {
					t.Fatalf("native source map dropped executable carrier line%d", line)
				}
			}
			// Coverage is explicitly interpreter coverage. Native emission must
			// preserve the points without pretending to execute the interpreter.
			if covered, total := sourceCoverageCounts(sourceName); covered != 0 || total != 4 {
				t.Fatalf("source coverage identity changed: %d/%d", covered, total)
			}
		})
	}
}

func TestJITRawLegacySourceCarrierStaysLiteralAndQuotedData(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	sourceName := t.Name() + "_literal"
	literal := NewAny(SourceInfo{source: sourceName, line: 1, col: 1, value: NewSlice([]Scmer{NewSymbol("error"), NewString("must remain data")})})
	for _, body := range []Scmer{literal, NewSlice([]Scmer{compilerSpecialForm("quote"), literal})} {
		value := NewProcStruct(Proc{Params: NewSlice(nil), Body: body, En: &Globalenv})
		if got := Apply(value); got != literal {
			t.Fatal("raw interpreter legacy literal fixture changed")
		}
		compiled := CompileJIT(value, true)
		if compiled.Proc() == nil || compiled.Proc().nativeCode() == 0 {
			t.Fatal("legacy literal did not retain native compilation")
		}
		if got := Apply(compiled); got != literal {
			t.Fatal("legacy or quoted metadata-shaped DATA was interpreted as executable source")
		}
		for _, entry := range compiled.Proc().compiled().Arena.loadSourceEntries() {
			if entry.file == sourceName {
				t.Fatal("inert legacy payload created an executable source entry")
			}
		}
	}
}

func TestJITRuntimeTemplateTypedCallbackConsumerVariesBindingsAndTypes(t *testing.T) {
	if !jitEnabled {
		t.Skip("requires GOEXPERIMENT=jit")
	}
	// The registered native map owns the callback parameter contract. Reading
	// an opaque callback as its argument does not grant that callback source
	// syntax/declaration authority or embed its first function identity.
	consumer := Globalenv.Vars[Symbol("map")]
	declaration := resolvedNativeCallDeclaration(consumer)
	if declaration == nil || declaration.Type == nil {
		t.Fatal("fixture lacks actual registered native consumer")
	}
	parameter := declaration.Type.Parameter(1, 2)
	if parameter == nil || parameter.Kind != "func" {
		t.Fatal("fixture lacks actual registered callback contract")
	}
	body := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
		NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewSlice([]Scmer{consumer, NewNthLocalVar(1), NewNthLocalVar(0)})}), NewInt(0)})
	factory := CompileJIT(NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("callback"), NewSymbol("items")}), Body: body, NumVars: 2, En: &Globalenv}), true)
	if factory.Proc() == nil || factory.Proc().nativeCode() == 0 {
		t.Fatal("typed consumer factory did not compile")
	}
	numeric := NewFunc(func(args ...Scmer) Scmer { return NewInt(int64(ToInt(args[0])) + 10) })
	textual := NewFunc(func(args ...Scmer) Scmer { return NewString(String(args[0]) + "!") })
	inputs := []struct{ callback, items, want Scmer }{
		{numeric, NewSlice([]Scmer{NewInt(8), NewInt(13)}), NewSlice([]Scmer{NewInt(18), NewInt(23)})},
		{textual, NewSlice([]Scmer{NewString("a"), NewString("b")}), NewSlice([]Scmer{NewString("a!"), NewString("b!")})},
		{numeric, NewSlice([]Scmer{NewInt(8)}), NewSlice([]Scmer{NewInt(18)})},
	}
	var code uintptr
	callbacks := make([]Scmer, len(inputs))
	for i, input := range inputs {
		callbacks[i] = Apply(factory, input.callback, input.items)
		proc := callbacks[i].Proc()
		if !jitProcRuntimeFrameTemplate(proc) || proc.nativeCode() == 0 {
			t.Fatal("actual typed consumer lost reusable native admission")
		}
		if code == 0 {
			code = proc.nativeCode()
		} else if code != proc.nativeCode() {
			t.Fatal("typed callback value changed shared template code")
		}
	}
	runtime.GC()
	for i, callback := range callbacks {
		if got := Apply(callback); !Equal(got, inputs[i].want) {
			t.Fatalf("typed callback result = %s, want %s", String(got), String(inputs[i].want))
		}
	}
}

func TestJITNumberedCaptureFailureReportsOnlyBoundedFrameExtents(t *testing.T) {
	grand := &Env{VarsNumbered: []Scmer{NewInt(33), NewInt(44), NewInt(55)}}
	selected := &Env{Vars: Vars{"unreported_name": NewString("unreported_value")}, Outer: grand}
	origin := &Env{VarsNumbered: []Scmer{NewInt(11), NewInt(22)}, Outer: selected}
	if got := jitResolveRuntimeLocal(origin, 0, 1); !Equal(got, NewInt(22)) {
		t.Fatalf("valid origin slot changed: %s", String(got))
	}
	if got := jitResolveRuntimeLocal(origin, 2, 2); !Equal(got, NewInt(55)) {
		t.Fatalf("valid selected ancestor slot changed: %s", String(got))
	}
	reject := func(env *Env, depth, index int64) (got any) {
		defer func() { got = recover() }()
		jitResolveRuntimeLocal(env, depth, index)
		return nil
	}
	want := "jit: numbered capture is outside its runtime frame (index=0 depth=1 slots=0 origin_slots=2 frames=[2 0 3] more=0)"
	if got := reject(origin, 1, 0); got != want {
		t.Fatalf("empty selected frame diagnostic = %v, want %s", got, want)
	}
	want = "jit: numbered capture is outside its runtime frame (index=-1 depth=0 slots=2 origin_slots=2 frames=[2 0 3] more=0)"
	if got := reject(origin, 0, -1); got != want {
		t.Fatalf("negative slot guard changed: %v", got)
	}
	var long *Env
	for index := 0; index < 12; index++ {
		long = &Env{Vars: Vars{"unreported_name": NewString("unreported_value")}, Outer: long}
	}
	want = "jit: numbered capture is outside its runtime frame (index=0 depth=0 slots=0 origin_slots=0 frames=[0 0 0 0 0 0 0 0] more=1)"
	if got := reject(long, 0, 0); got != want {
		t.Fatalf("bounded ancestor diagnostic = %v, want %s", got, want)
	}
}

// The row mapper captures the transaction in a hidden slot. Its nested
// callbacks also name a transaction locally and can explicitly skip it.
func TestJITCaptureBindingReadsSelectedNameOnce(t *testing.T) {
	for _, tc := range []struct {
		body     string
		want     int64
		wantFree bool
	}{
		{"(lambda (lookup) (lambda (started) (outer 2 tx)))", 67, true},
		{"(lambda (tx) (lambda (started) (outer 2 tx)))", 67, true},
		{"(lambda (tx) (lambda (started) (outer 1 tx)))", 41, false},
		{"(lambda (lookup) (lambda (tx) (outer 1 tx)))", 67, true},
		{"(lambda (lookup) (lambda (tx) tx))", 23, false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			body := Read(t.Name(), tc.body, false)
			found := false
			for _, name := range jitLambdaFreeSymbols(NewSlice(nil), body) {
				if name == Symbol("tx") {
					found = true
				}
			}
			if found != tc.wantFree {
				t.Fatalf("tx free = %v, want %v", found, tc.wantFree)
			}
			bound := jitBindLambdaCaptures(body, map[Symbol]NthLocalVar{"tx": 6}, nil, nil)
			for _, n := range []int64{67, 89} {
				root := &Env{Vars: Vars{"tx": NewInt(-1)}, VarsNumbered: make([]Scmer, 9), Outer: &Globalenv}
				root.VarsNumbered[6] = NewInt(n)
				lookup := Eval(bound, root)
				started := Apply(lookup, NewInt(41))
				got := Apply(started, NewInt(23))
				want := tc.want
				if tc.wantFree {
					want = n
				}
				if !Equal(got, NewInt(want)) {
					t.Fatalf("got %s, want %d", String(got), want)
				}
			}
		})
	}
}

func TestJITSelectedFrameRejectsMutableNativeAlias(t *testing.T) {
	native := Globalenv.Vars[Symbol("+")]
	captured := &Env{Vars: Vars{Symbol("+"): native}, Outer: &Globalenv}
	owner := &JITEnv{RuntimeEnv: captured, RuntimeDepth: 1}
	ctx := &JITContext{Env: &JITEnv{Vars: map[Symbol]JITValueDesc{
		Symbol("+"): {Loc: LocImm, Imm: native},
	}, Outer: owner}}
	if got := jitCallDeclaration(ctx, NewSymbol("+"), ctx.Env); got == nil || got.Name != "+" {
		t.Fatal("immediate native binding lost its declaration")
	}
	if got := jitCallDeclaration(ctx, NewSymbol("+"), owner); got != nil {
		t.Fatal("mutable ancestor borrowed the nearer immediate binding")
	}
	captured.Vars[Symbol("+")] = NewFunc(func(...Scmer) Scmer { return NewInt(37) })
	if got := jitCallDeclaration(ctx, NewSymbol("+"), owner); got != nil {
		t.Fatal("rebound ancestor acquired native metadata")
	}
}

// A copy of the compiler's binding map does not allocate an execution frame.
// Only real scopes count when a named OUTER skips a local shadow.
func TestNamedOuterAcrossDeclarationScopes(t *testing.T) {
	for _, tc := range []struct {
		body string
		free bool
	}{
		{"(lambda (tx) (parser token (outer 1 tx)))", true},
		{"(lambda (tx) (parser token (outer 0 tx)))", false},
		{"(lambda (tx) (define recur (lambda () (outer 2 tx))))", true},
		{"(lambda (tx) (define recur (lambda () (outer 1 tx))))", false},
		{"(lambda (tx) (begin (outer 1 tx)))", false},
		{"(lambda (tx) (!begin (outer 1 tx)))", true},
		{"(lambda (tx) (begin_mut (outer 1 tx) tx))", true},
		{"(lambda (tx) (begin_mut 1 (outer 1 tx)))", false},
	} {
		t.Run(tc.body, func(t *testing.T) {
			body := Read(t.Name(), tc.body, false)
			found := false
			for _, name := range jitLambdaFreeSymbols(NewSlice(nil), body) {
				if name == Symbol("tx") {
					found = true
				}
			}
			if found != tc.free {
				t.Fatalf("tx free = %v, want %v", found, tc.free)
			}
		})
	}
}

func TestSequenceCapturesRespectDeclarationOrder(t *testing.T) {
	for _, tc := range []struct {
		body string
		free bool
		want int64
	}{
		{"(!begin (begin (define tx 12) tx) tx)", true, 67},
		{"(!begin (begin_mut 1 (set tx 12) tx) tx)", true, 67},
		{"(begin (define tx 12) (+ tx (outer 1 tx)))", true, 79},
		{"(begin (define tx (+ tx 1)) tx)", true, 68},
		{"(begin (set tx 12) tx)", false, 12},
		{"(!begin (define tx 12) tx)", false, 12},
		{"(begin (define tx 12) (begin (define tx 19) (outer 1 tx)))", false, 12},
	} {
		t.Run(tc.body, func(t *testing.T) {
			body := Read(t.Name(), tc.body, false)
			free := false
			for _, name := range jitLambdaFreeSymbols(NewSlice(nil), body) {
				if name == "tx" {
					free = true
				}
			}
			if free != tc.free {
				t.Fatalf("tx free = %v, want %v", free, tc.free)
			}
			// A second use can require the same outer capture even if this
			// expression only contains reads of a shadowing declaration.
			slots := map[Symbol]NthLocalVar{"tx": 0}
			bound := jitBindLambdaCaptures(body, slots, nil, nil)
			env := &Env{Vars: Vars{"tx": NewInt(-1)}, VarsNumbered: []Scmer{NewInt(67)}, Outer: &Globalenv}
			got := Eval(bound, env)
			if !got.IsInt() || got.Int() != tc.want {
				t.Fatalf("bound sequence returned %v, want %d", got, tc.want)
			}
			if _, ok := slots["tx"]; !ok {
				t.Fatal("local definition mutated caller's capture table")
			}
		})
	}
}
