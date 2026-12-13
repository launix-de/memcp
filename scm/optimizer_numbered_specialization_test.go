// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import "testing"

func numberedSpecializationVariant(t *testing.T, env *Env, name string, index int) Scmer {
	t.Helper()
	value := env.Vars[Symbol(name)]
	if !value.IsProc() {
		t.Fatal("fixture did not create an ordinary procedure")
	}
	params, ok := scmerSlice(value.Proc().Params)
	if !ok || index >= len(params) {
		t.Fatal("invalid fixture argument")
	}
	call := []Scmer{NewSymbol(name)}
	types := []TypeInfo{tiZero}
	for i := range params {
		call = append(call, NewSymbol("runtime-input"))
		td := &TypeDescriptor{Kind: "any", Length: UnknownLength}
		if i == index {
			td = &TypeDescriptor{Kind: "list", Transfer: true, Length: UnknownLength}
		}
		types = append(types, TypeInfoFromTD(td))
	}
	meta := newOptimizerMetainfo()
	variant, specialized := trySpecializeProcCall(call, types, env, &meta)
	if !specialized || !variant.IsProc() {
		t.Fatal("a consumed fresh list must still produce a complete specialization")
	}
	return variant
}

func numberedTestForm(name string, args ...Scmer) Scmer {
	return NewSlice(append([]Scmer{Globalenv.Vars[Symbol(name)]}, args...))
}

func TestProcSpecializationKeepsNestedSafeSeparateFromOuterKeys(t *testing.T) {
	env := newOptimizerTestEnv()
	keysCalls, cutsCalls, seenCalls := 0, 0, 0
	env.Vars[Symbol("slot_fixture_keys")] = NewFunc(func(args ...Scmer) Scmer {
		keysCalls++
		return NewSlice([]Scmer{NewString("id")})
	})
	env.Vars[Symbol("slot_fixture_cuts")] = NewFunc(func(args ...Scmer) Scmer {
		cutsCalls++
		return args[0]
	})
	env.Vars[Symbol("slot_fixture_seen")] = NewFunc(func(args ...Scmer) Scmer {
		seenCalls++
		if len(args) != 2 {
			t.Fatalf("wrong reducer arguments: %s", String(NewSlice(args)))
		}
		pair, ok := scmerSlice(args[1])
		if !ok || len(pair) != 2 || !Equal(pair[1], NewSlice([]Scmer{pair[0], NewString("id")})) {
			t.Fatalf("reducer received the wrong complete pair: %s", String(NewSlice(args)))
		}
		return NewBool(true)
	})
	EvalAll(t.Name(), `(define slot_fixture (lambda (dependencies driver bindings)
		(begin
			(define keys (slot_fixture_keys driver))
			(map bindings (lambda (axis) (begin
				(define selections (map dependencies (lambda (stage) (list stage (car keys)))))
				(define cuts (slot_fixture_cuts selections))
				(define safe (reduce (zip dependencies selections) (lambda (ok pair) (begin
					(slot_fixture_seen axis pair)
					(and ok (not (equal? axis "block"))))) true))
				(if (and safe (> (count cuts) 0)) axis nil)))))))`, env)
	original := env.Vars[Symbol("slot_fixture")]
	variant := numberedSpecializationVariant(t, env, "slot_fixture", 2)
	want := NewSlice([]Scmer{NewString("allow"), NewNil()})
	for _, dependencies := range [][]Scmer{{NewString("stage-1")}, {NewString("stage-1"), NewString("stage-2")}} {
		for _, procedure := range []Scmer{original, variant} {
			got := Apply(procedure, NewSlice(dependencies), NewString("driver"), NewSlice([]Scmer{NewString("allow"), NewString("block")}))
			if !Equal(got, want) {
				t.Fatalf("inner Boolean was replaced by the outer key list: got=%s want=%s", String(got), String(want))
			}
		}
	}
	if keysCalls != 4 || cutsCalls != 8 || seenCalls != 12 {
		t.Fatalf("fixture work was skipped or repeated: keys=%d cuts=%d seen=%d", keysCalls, cutsCalls, seenCalls)
	}
}

func TestProcSpecializationPreservesBeginMutCopyAndReserve(t *testing.T) {
	env := newOptimizerTestEnv()
	mapper := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("item")}),
		numberedTestForm("list", NewNthLocalVar(0), NewString("mapped")), NewInt(1))
	body := numberedTestForm("begin",
		numberedTestForm("setN", NewNthLocalVar(1), numberedTestForm("list", NewString("outer"))),
		numberedTestForm("list",
			numberedTestForm("begin_mut", NewInt(1),
				numberedTestForm("setN", NewNthLocalVar(1), NewBool(false)),
				numberedTestForm("setN", NewNthLocalVar(2), NewString("reserved")),
				numberedTestForm("list", NewNthLocalVar(1), NewNthLocalVar(2))),
			numberedTestForm("append", NewNthLocalVar(1), NewString("outer-suffix")), numberedTestForm("map", NewNthLocalVar(0), mapper)))
	env.Vars[Symbol("copied_slot_fixture")] = NewProc(&Proc{Params: NewSlice([]Scmer{NewSymbol("bindings")}), Body: body,
		En: env, NumVars: 2, OptimizerMeta: &ProcOptimizerMeta{}})
	variant := numberedSpecializationVariant(t, env, "copied_slot_fixture", 0)
	want := NewSlice([]Scmer{NewSlice([]Scmer{NewBool(false), NewString("reserved")}), NewSlice([]Scmer{NewString("outer"), NewString("outer-suffix")}),
		NewSlice([]Scmer{NewSlice([]Scmer{NewInt(1), NewString("mapped")}), NewSlice([]Scmer{NewInt(2), NewString("mapped")})})})
	for _, procedure := range []Scmer{env.Vars[Symbol("copied_slot_fixture")], variant} {
		for repeat := 0; repeat < 2; repeat++ {
			if got := Apply(procedure, NewSlice([]Scmer{NewInt(1), NewInt(2)})); !Equal(got, want) {
				t.Fatalf("copied/reserved numbered storage changed on call%d: got=%s want=%s", repeat, String(got), String(want))
			}
		}
	}
}

func TestProcSpecializationPreservesNestedOuterNumberedCapture(t *testing.T) {
	env := newOptimizerTestEnv()
	mapper := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("axis")}),
		numberedTestForm("begin", numberedTestForm("setN", NewNthLocalVar(1), NewBool(false)),
			numberedTestForm("list", NewNthLocalVar(0), NewNthLocalVar(1), numberedTestForm("outer", NewInt(2), NewNthLocalVar(1)))), NewInt(2))
	body := numberedTestForm("begin", numberedTestForm("setN", NewNthLocalVar(1), numberedTestForm("list", NewString("outer-key"))),
		numberedTestForm("map", NewNthLocalVar(0), mapper))
	env.Vars[Symbol("captured_slot_fixture")] = NewProc(&Proc{Params: NewSlice([]Scmer{NewSymbol("bindings")}), Body: body,
		En: env, NumVars: 2, OptimizerMeta: &ProcOptimizerMeta{}})
	variant := numberedSpecializationVariant(t, env, "captured_slot_fixture", 0)
	want := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(1), NewBool(false), NewSlice([]Scmer{NewString("outer-key")})}),
		NewSlice([]Scmer{NewInt(2), NewBool(false), NewSlice([]Scmer{NewString("outer-key")})})})
	for _, procedure := range []Scmer{env.Vars[Symbol("captured_slot_fixture")], variant} {
		if got := Apply(procedure, NewSlice([]Scmer{NewInt(1), NewInt(2)})); !Equal(got, want) {
			t.Fatalf("nested frame reused its parent's numbered binding: got=%s want=%s", String(got), String(want))
		}
	}
}

func TestProcSpecializationDeoptimizationKeepsQuotedNumberedData(t *testing.T) {
	payload := numberedTestForm("!list", NewNthLocalVar(3), NewInt(1), NewInt(99))
	quoted := numberedTestForm("quote", payload)
	actual := deoptimizeProcSpecializationExpr(quoted)
	if got := Eval(actual, &Globalenv); !Equal(got, payload) {
		t.Fatalf("quoted numbered syntax was rewritten as executable storage: %s", String(got))
	}
	if actual != quoted {
		t.Fatal("inert quote payload must retain its actual identity")
	}
	wrapped := NewSourceInfo(SourceInfo{source: t.Name(), value: quoted})
	if clean := deoptimizeProcSpecializationExpr(wrapped); !clean.IsSourceInfo() || clean.WithoutSourceInfo() != quoted {
		t.Fatal("source location or inert payload ownership was lost")
	}
	// The same executable storage node must become an owned native list,
	// independently of an ordinary captured list namesake.
	env := &Env{Vars: Vars{Symbol("list"): NewFunc(func(...Scmer) Scmer { return NewString("wrong constructor") })}, Outer: &Globalenv}
	if got := Eval(deoptimizeProcSpecializationExpr(payload), env); !Equal(got, NewSlice([]Scmer{NewInt(99)})) {
		t.Fatalf("executable borrowed storage did not become an owned native list: %s", String(got))
	}
	if got := Eval(deoptimizeProcSpecializationExpr(numberedTestForm("!!list", NewNthLocalVar(3), NewInt(4))), env); !Equal(got, NewSlice(nil)) {
		t.Fatalf("reserved borrowed storage did not become an owned empty list: %s", String(got))
	}
}

func TestProcSpecializationStillUsesOwnedNumberedLocalValues(t *testing.T) {
	env := newOptimizerTestEnv()
	mapper := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("item")}), numberedTestForm("list", NewNthLocalVar(0), NewString("mapped")), NewInt(1))
	body := numberedTestForm("begin", numberedTestForm("setN", NewNthLocalVar(2), numberedTestForm("list", NewNthLocalVar(1))),
		numberedTestForm("list", numberedTestForm("map", NewNthLocalVar(0), mapper), numberedTestForm("append", NewNthLocalVar(2), NewString("extra"))))
	env.Vars[Symbol("owned_slot_fixture")] = NewProc(&Proc{Params: NewSlice([]Scmer{NewSymbol("bindings"), NewSymbol("value")}), Body: body,
		En: env, NumVars: 3, OptimizerMeta: &ProcOptimizerMeta{}})
	variant := numberedSpecializationVariant(t, env, "owned_slot_fixture", 0)
	want := NewSlice([]Scmer{NewSlice([]Scmer{NewSlice([]Scmer{NewInt(1), NewString("mapped")})}), NewSlice([]Scmer{NewInt(7), NewString("extra")})})
	if got := Apply(variant, NewSlice([]Scmer{NewInt(1)}), NewInt(7)); !Equal(got, want) {
		t.Fatalf("owned numbered local lost its complete value: got=%s want=%s", String(got), String(want))
	}
}

func TestProcSpecializationPreservesMatchSharedNumberedStorage(t *testing.T) {
	env := newOptimizerTestEnv()
	mapper := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("item")}), numberedTestForm("list", NewNthLocalVar(0), NewString("mapped")), NewInt(1))
	body := numberedTestForm("begin", numberedTestForm("setN", NewNthLocalVar(1), NewString("outer")),
		numberedTestForm("list",
			numberedTestForm("match", NewInt(0), NewSymbol("_"),
				numberedTestForm("begin", numberedTestForm("setN", NewNthLocalVar(1), NewString("shared")), numberedTestForm("list", NewNthLocalVar(1)))),
			NewNthLocalVar(1), numberedTestForm("map", NewNthLocalVar(0), mapper)))
	env.Vars[Symbol("shared_slot_fixture")] = NewProc(&Proc{Params: NewSlice([]Scmer{NewSymbol("bindings")}), Body: body,
		En: env, NumVars: 2, OptimizerMeta: &ProcOptimizerMeta{}})
	variant := numberedSpecializationVariant(t, env, "shared_slot_fixture", 0)
	want := NewSlice([]Scmer{NewSlice([]Scmer{NewString("shared")}), NewString("shared"),
		NewSlice([]Scmer{NewSlice([]Scmer{NewInt(1), NewString("mapped")}), NewSlice([]Scmer{NewInt(2), NewString("mapped")})})})
	for _, procedure := range []Scmer{env.Vars[Symbol("shared_slot_fixture")], variant} {
		if got := Apply(procedure, NewSlice([]Scmer{NewInt(1), NewInt(2)})); !Equal(got, want) {
			t.Fatalf("match/begin stopped sharing numbered storage: got=%s want=%s", String(got), String(want))
		}
	}
}

func TestProcSpecializationDoesNotInventCrossScopeLinearOwnership(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		t.Run(map[bool]string{false: "shared-later-read", true: "conditional-write"}[conditional], func(t *testing.T) {
			env := newOptimizerTestEnv()
			mapper := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("item")}), numberedTestForm("list", NewNthLocalVar(0), NewString("mapped")), NewInt(1))
			var value Scmer
			if conditional {
				value = numberedTestForm("begin",
					numberedTestForm("setN", NewNthLocalVar(2), numberedTestForm("list", NewString("first"))),
					numberedTestForm("if", NewNthLocalVar(1), numberedTestForm("begin",
						numberedTestForm("setN", NewNthLocalVar(2), numberedTestForm("list", NewString("first"), NewString("second"))))),
					numberedTestForm("list", numberedTestForm("count", NewNthLocalVar(2)), numberedTestForm("map", NewNthLocalVar(0), mapper)))
			} else {
				value = numberedTestForm("begin",
					numberedTestForm("setN", NewNthLocalVar(2), numberedTestForm("list", NewString("initial"))),
					numberedTestForm("list", numberedTestForm("begin",
						numberedTestForm("setN", NewNthLocalVar(2), numberedTestForm("list", NewString("first"))),
						numberedTestForm("append", NewNthLocalVar(2), NewString("second"))),
						NewNthLocalVar(2), numberedTestForm("map", NewNthLocalVar(0), mapper)))
			}
			env.Vars[Symbol("nonlinear_slot_fixture")] = NewProc(&Proc{Params: NewSlice([]Scmer{NewSymbol("bindings"), NewSymbol("condition")}),
				Body: value, En: env, NumVars: 3, OptimizerMeta: &ProcOptimizerMeta{}})
			variant := numberedSpecializationVariant(t, env, "nonlinear_slot_fixture", 0)
			for _, condition := range []bool{false, true} {
				mapped := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(1), NewString("mapped")})})
				want := NewSlice([]Scmer{NewSlice([]Scmer{NewString("first"), NewString("second")}), NewSlice([]Scmer{NewString("first")}), mapped})
				if conditional {
					length := int64(1)
					if condition {
						length = 2
					}
					want = NewSlice([]Scmer{NewInt(length), mapped})
				}
				for _, procedure := range []Scmer{env.Vars[Symbol("nonlinear_slot_fixture")], variant} {
					got := Apply(procedure, NewSlice([]Scmer{NewInt(1)}), NewBool(condition))
					if !Equal(got, want) {
						t.Fatalf("shared or conditional storage gained a false linear/type proof: got=%s want=%s", String(got), String(want))
					}
				}
			}
		})
	}
}

func TestNumberedOnceLeafSinkingRetainsCapturedCoordinates(t *testing.T) {
	env := newOptimizerTestEnv()
	calls := 0
	kind := RegisterCallableType(&TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{
		{Kind: "any"}, {Kind: "func", CallsOnce: true, Params: []*TypeDescriptor{}, Return: &TypeDescriptor{Kind: "any"}},
	}, Return: &TypeDescriptor{Kind: "any"}})
	env.Vars[Symbol("numbered_once_cache")] = NewTypedFunc(func(args ...Scmer) Scmer { calls++; return Apply(args[1]) }, kind)
	EvalAll(t.Name(), `(define numbered_once_consumer (lambda (cache captured)
		(begin (define helper (lambda () (list captured (+ captured 1))))
			(cache "key" (lambda () (helper))))))`, env)
	for i, source := range []string{`(numbered_once_consumer numbered_once_cache 8)`, `(numbered_once_consumer numbered_once_cache 13)`} {
		code := Optimize(Read(t.Name(), source, true), env, nil)
		call, ok := scmerSlice(code)
		if !ok || len(call) == 0 || !call[0].IsProc() {
			t.Fatal("typed once callback lost its actual safe specialization")
		}
		want := NewSlice([]Scmer{NewInt(8), NewInt(9)})
		if i == 1 {
			want = NewSlice([]Scmer{NewInt(13), NewInt(14)})
		}
		if got := Eval(code, env); !Equal(got, want) {
			t.Fatalf("sunk numbered closure captured another frame: got=%s want=%s", String(got), String(want))
		}
	}
	if calls != 2 {
		t.Fatalf("callback executed during compilation or was skipped: %d", calls)
	}
}

func TestNumberedLeafSinkingKeepsRepeatedAndSharedIdentity(t *testing.T) {
	for _, repeated := range []bool{false, true} {
		t.Run(map[bool]string{false: "later-shared-read", true: "repeated-capture"}[repeated], func(t *testing.T) {
			env := newOptimizerTestEnv()
			calls := 0
			kind := RegisterCallableType(&TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{
				{Kind: "any"}, {Kind: "func", CallsOnce: !repeated, Params: []*TypeDescriptor{}, Return: &TypeDescriptor{Kind: "any"}},
			}, Return: &TypeDescriptor{Kind: "any"}})
			env.Vars[Symbol("numbered_identity_cache")] = NewTypedFunc(func(args ...Scmer) Scmer {
				calls++
				first := Apply(args[1])
				if repeated {
					return NewSlice([]Scmer{first, Apply(args[1])})
				}
				return first
			}, kind)
			body := `(list (cache "key" (lambda () helper)) helper)`
			if repeated {
				body = `(cache "key" (lambda () helper))`
			}
			EvalAll(t.Name(), `(define numbered_identity_consumer (lambda (cache captured)
				(begin (define helper (lambda () captured)) `+body+`)))`, env)
			var retained Scmer
			for i, source := range []string{`(numbered_identity_consumer numbered_identity_cache 8)`, `(numbered_identity_consumer numbered_identity_cache 13)`} {
				got := Eval(Optimize(Read(t.Name(), source, true), env, nil), env)
				pair, ok := scmerSlice(got)
				if !ok || len(pair) != 2 || !pair[0].IsProc() || pair[0] != pair[1] {
					t.Fatalf("shared or repeated callback recreated the captured closure: %s", String(got))
				}
				want := NewInt(8)
				if i == 1 {
					want = NewInt(13)
				}
				for _, procedure := range pair {
					if value := Apply(procedure); !Equal(value, want) {
						t.Fatalf("retained frame changed: %s", String(value))
					}
				}
				if i == 0 {
					retained = pair[0]
				} else if pair[0] == retained {
					t.Fatal("independent calls shared a closure instance")
				}
			}
			if calls != 2 || !Equal(Apply(retained), NewInt(8)) {
				t.Fatal("later invocation changed a retained closure or callback count")
			}
		})
	}
}

func TestRemovedBeginRebasesExecutableOuterOperand(t *testing.T) {
	inner := numberedTestForm("lambda", NewSlice(nil), numberedTestForm("outer", NewInt(2), NewNthLocalVar(0)))
	callback := numberedTestForm("lambda", NewSlice(nil), numberedTestForm("outer", NewInt(1), inner))
	original := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("captured")}), numberedTestForm("begin", callback), NewInt(1))
	rebased := numberedTestForm("lambda", NewSlice([]Scmer{NewSymbol("captured")}), rebaseOuterReferencesAfterScopeRemoval(callback, 0), NewInt(1))
	for _, code := range []Scmer{original, rebased} {
		producer := Eval(code, &Globalenv)
		first := Apply(Apply(producer, NewInt(8)))
		second := Apply(Apply(producer, NewInt(13)))
		if !Equal(Apply(first), NewInt(8)) || !Equal(Apply(second), NewInt(13)) || !Equal(Apply(first), NewInt(8)) {
			t.Fatal("an executable outer operand retained a removed lexical scope")
		}
	}
	quoted := numberedTestForm("quote", callback)
	if rebaseOuterReferencesAfterScopeRemoval(quoted, 0) != quoted {
		t.Fatal("quoted outer payload was rewritten as executable code")
	}
}

func TestCompilerNumberedAssignmentsUseRegisteredDispatch(t *testing.T) {
	env := newOptimizerTestEnv()
	aliasCalls := 0
	env.Vars[Symbol("setN")] = NewFunc(func(...Scmer) Scmer { aliasCalls++; return NewBool(false) })
	code := Optimize(Read(t.Name(), `(lambda (cache captured)
		(begin (define helper (lambda () (+ captured 1)))
			(cache "key" nil (lambda () (helper)))))`, true), env, nil)
	found := false
	var inspect func(Scmer)
	inspect = func(expression Scmer) {
		items, ok := scmerSlice(expression)
		if !ok || len(items) == 0 {
			return
		}
		head := items[0].WithoutSourceInfo()
		if head.GetTag() == tagSpecialForm && head.SpecialFormName() == "quote" {
			return
		}
		if head.IsSymbol() && head.Symbol() == Symbol("setN") {
			t.Fatal("compiler emitted a mutable source name for numbered assignment")
		}
		if head.GetTag() == tagSpecialForm && head.SpecialFormName() == "setN" {
			found = true
			if head != declarations["setN"].specialFormValue {
				t.Fatal("numbered assignment lost registered dispatch identity")
			}
		}
		for _, item := range items {
			inspect(item)
		}
	}
	inspect(code)
	if !found {
		t.Fatal("unknown callback fixture did not retain its numbered binding")
	}
	consumer := Eval(code, env)
	cache := NewFunc(func(args ...Scmer) Scmer { return Apply(args[2]) })
	if got := Apply(consumer, cache, NewInt(8)); !Equal(got, NewInt(9)) || aliasCalls != 0 {
		t.Fatalf("a local source namesake intercepted compiler assignment: got=%s calls=%d", String(got), aliasCalls)
	}
}

func TestRegisteredNumberedHeadKeepsExecutableEncoding(t *testing.T) {
	program := func(head Scmer) Scmer {
		return NewProcStruct(Proc{Params: NewSlice(nil), NumVars: 1, En: &Globalenv,
			Body: NewSlice([]Scmer{compilerSpecialForm("begin"),
				NewSlice([]Scmer{head, NewNthLocalVar(0), NewInt(9)}), NewNthLocalVar(0)})})
	}
	oldCode, nativeCode := program(NewSymbol("setN")), program(compilerSpecialForm("setN"))
	oldBytes, err := MarshalPersistentJSON(oldCode)
	if err != nil {
		t.Fatal(err)
	}
	newBytes, err := MarshalPersistentJSON(nativeCode)
	if err != nil {
		t.Fatal(err)
	}
	if string(oldBytes) != string(newBytes) {
		t.Fatal("executable native assignment changed the existing persistent source encoding")
	}
	if SerializeToString(oldCode, &Globalenv) != SerializeToString(nativeCode, &Globalenv) {
		t.Fatal("executable assignment changed canonical local text")
	}
	var restored Scmer
	if err := UnmarshalPersistentJSON(newBytes, &restored); err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored); !Equal(got, NewInt(9)) {
		t.Fatalf("existing executable encoding changed result: %s", String(got))
	}
	payload := NewSlice([]Scmer{NewSymbol("setN"), NewNthLocalVar(0), NewInt(9)})
	quoted := NewSlice([]Scmer{compilerSpecialForm("quote"), payload})
	got := Eval(Optimize(quoted, &Globalenv, nil), &Globalenv)
	if !Equal(got, payload) || !got.Slice()[0].IsSymbol() {
		t.Fatal("literal source data was rewritten as trusted assignment")
	}
}
