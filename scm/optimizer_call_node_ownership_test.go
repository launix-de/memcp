// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later

package scm

import "testing"

func TestOptimizerSharedCallNodeKeepsEachLexicalOccurrence(t *testing.T) {
	for _, name := range []string{"callable-head", "native-argument"} {
		t.Run(name, func(t *testing.T) {
			var shared Scmer
			parameter := NewSymbol("callback")
			argument := NewFunc(func(args ...Scmer) Scmer { return NewString("outer-value") })
			want := NewString("outer-value")
			if name == "callable-head" {
				shared = NewSlice([]Scmer{parameter, NewInt(7)})
			} else {
				parameter, argument, want = NewSymbol("value"), NewInt(7), NewInt(8)
				shared = NewSlice([]Scmer{Globalenv.Vars[Symbol("+")], parameter, NewInt(1)})
			}
			inner := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("unrelated")}), shared})
			code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{parameter}),
				NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], shared, inner})})
			// The exact same shared call is deliberately visited first in the
			// outer frame, then inside a different lambda. Do not clone the fixture.
			result := Apply(Eval(Optimize(code, &Globalenv, nil), &Globalenv), argument)
			if !result.IsSlice() || len(result.Slice()) != 2 || !Equal(result.Slice()[0], want) {
				t.Fatalf("outer occurrence changed: %s", String(result))
			}
			if got := Apply(result.Slice()[1], NewBool(false)); !Equal(got, want) {
				t.Fatalf("nested occurrence lost its actual outer binding: got=%s want=%s", String(got), String(want))
			}
		})
	}
}

func TestOptimizerSharedSourceWrapperKeepsLexicalOccurrenceAndCoverage(t *testing.T) {
	previous := SettingsTrackSourceCoverage
	SettingsTrackSourceCoverage = true
	defer func() { SettingsTrackSourceCoverage = previous }()
	source := t.Name()
	shared := NewSourceInfo(SourceInfo{source: source, line: 1, col: 1,
		value: NewSlice([]Scmer{NewSymbol("callback"), NewInt(7)})})
	inner := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("unrelated")}), shared})
	code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("callback")}),
		NewSlice([]Scmer{Globalenv.Vars[Symbol("list")], shared, inner})})
	optimized := Optimize(code, &Globalenv, nil)
	if covered, total := sourceCoverageCounts(source); covered != 0 || total != 1 {
		t.Fatalf("optimization changed source execution coverage: %d/%d", covered, total)
	}
	want := NewString("outer-value")
	callback := NewFunc(func(args ...Scmer) Scmer { return want })
	result := Apply(Eval(optimized, &Globalenv), callback)
	if !result.IsSlice() || len(result.Slice()) != 2 || !Equal(result.Slice()[0], want) {
		t.Fatalf("source-wrapped outer occurrence changed: %s", String(result))
	}
	if got := Apply(result.Slice()[1], NewBool(false)); !Equal(got, want) {
		t.Fatalf("source wrapper lost the nested outer binding: %s", String(got))
	}
	if covered, total := sourceCoverageCounts(source); covered != 1 || total != 1 {
		t.Fatalf("actual execution lost source-position coverage: %d/%d", covered, total)
	}
}

func TestOptimizerSharedCSEDescendantsKeepOccurrenceAndInput(t *testing.T) {
	for _, located := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "source"}[located], func(t *testing.T) {
			call := func() Scmer {
				return NewSlice([]Scmer{NewSymbol("+"), NewSymbol("x"), NewInt(1)})
			}
			shared := NewSlice([]Scmer{NewSymbol("list"), call(), call()})
			if located {
				shared = NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 1, value: shared})
			}
			makeProc := func() Scmer {
				return NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("x")}),
					NewSlice([]Scmer{NewSymbol("begin"), shared})})
			}
			code := NewSlice([]Scmer{NewSymbol("list"),
				NewSlice([]Scmer{makeProc(), NewInt(4)}),
				NewSlice([]Scmer{makeProc(), NewInt(9)})})
			before := hashASTReadonly(code)
			want := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(5), NewInt(5)}), NewSlice([]Scmer{NewInt(10), NewInt(10)})})
			// Reuse the exact input again: copying it in the fixture would hide
			// mutation of a sibling's descendant or source wrapper.
			for i := 0; i < 2; i++ {
				env := newOptimizerTestEnv()
				got := Eval(Optimize(code, env, nil), env)
				if !Equal(got, want) {
					t.Fatalf("shared CSE result %d = %s, want %s", i, String(got), String(want))
				}
				if after := hashASTReadonly(code); after != before {
					t.Fatalf("CSE changed reusable input syntax: %x -> %x", before, after)
				}
			}
		})
	}
}

func TestOptimizerSharedConditionalSinkKeepsOccurrenceAndInput(t *testing.T) {
	for _, located := range []bool{false, true} {
		t.Run(map[bool]string{false: "raw", true: "source"}[located], func(t *testing.T) {
			shared := NewSlice([]Scmer{NewSymbol("if"), NewBool(true),
				NewSlice([]Scmer{NewSymbol("list"), NewSlice([]Scmer{NewSymbol("h")}), NewSlice([]Scmer{NewSymbol("h")})}), NewNil()})
			if located {
				shared = NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 1, value: shared})
			}
			makeProc := func(increment int64) Scmer {
				helper := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil),
					NewSlice([]Scmer{NewSymbol("+"), NewSymbol("x"), NewInt(increment)})})
				return NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("x")}),
					NewSlice([]Scmer{NewSymbol("begin"), NewSlice([]Scmer{NewSymbol("define"), NewSymbol("h"), helper}), shared})})
			}
			code := NewSlice([]Scmer{NewSymbol("list"),
				NewSlice([]Scmer{makeProc(1), NewInt(4)}),
				NewSlice([]Scmer{makeProc(2), NewInt(9)})})
			before := hashASTReadonly(code)
			want := NewSlice([]Scmer{NewSlice([]Scmer{NewInt(5), NewInt(5)}), NewSlice([]Scmer{NewInt(11), NewInt(11)})})
			for i := 0; i < 2; i++ {
				env := newOptimizerTestEnv()
				got := Eval(Optimize(code, env, nil), env)
				if !Equal(got, want) {
					t.Fatalf("shared sink result %d = %s, want %s", i, String(got), String(want))
				}
				if after := hashASTReadonly(code); after != before {
					t.Fatalf("conditional sinking changed reusable input syntax: %x -> %x", before, after)
				}
			}
		})
	}
}

func TestOptimizerCSENestedDefinitionsUseTheirOwnedDependencies(t *testing.T) {
	plus := Globalenv.Vars[Symbol("+")]
	leaf := NewSlice([]Scmer{plus, NewSymbol("x"), NewInt(1)})
	parent := NewSlice([]Scmer{plus, leaf, NewInt(2)})
	body := []Scmer{NewSymbol("begin"), NewSlice([]Scmer{NewSymbol("list"), parent, parent})}
	before := hashASTReadonly(NewSlice(body))
	meta := newOptimizerMetainfo()
	rewritten, definitions := optimizeBeginFoldableCSE(body, 1, &meta)
	if definitions != 2 {
		t.Fatalf("nested scalar CSE lost its two actual sharing opportunities: %d", definitions)
	}
	if hashASTReadonly(NewSlice(body)) != before {
		t.Fatal("nested CSE changed its input while discovering dependencies")
	}
	env := newOptimizerTestEnv()
	env.Vars[Symbol("x")] = NewInt(4)
	want := NewSlice([]Scmer{NewInt(7), NewInt(7)})
	if got := Eval(NewSlice(rewritten), env); !Equal(got, want) {
		t.Fatalf("nested CSE dependency result = %s, want %s", String(got), String(want))
	}
}

func TestOptimizerOccurrenceRewriteCopiesOnlyChangedPaths(t *testing.T) {
	inert := NewSlice([]Scmer{NewSymbol("quote"), NewSlice([]Scmer{NewSymbol("unchanged")})})
	shared := NewSlice([]Scmer{NewInt(1), inert})
	for _, legacy := range []bool{false, true} {
		source := SourceInfo{source: t.Name(), line: 2, col: 3, value: shared}
		located := NewSourceInfo(source)
		if legacy {
			located = NewAny(source)
		}
		input := NewSlice([]Scmer{located, located})
		var rewrite optimizerSyntaxRewrite
		target := rewrite.record([]int{0, -1, 0})
		target.replacement, target.replace = NewInt(9), true
		result := rewrite.apply(input)
		left, ok := optimizerSyntaxSource(result.Slice()[0])
		if !ok || left.value.Slice()[0].Int() != 9 || left.source != source.source || left.line != source.line || left.col != source.col {
			t.Fatalf("changed source occurrence lost its value/location: %s", String(result))
		}
		if result.Slice()[1] != located || left.value.Slice()[1] != inert || shared.Slice()[0].Int() != 1 {
			t.Fatal("copy-on-change touched an unchanged sibling, inert data or original")
		}
	}
}

func TestOptimizerSinkKeepsConditionalHelperDependenciesAndLaziness(t *testing.T) {
	env := newOptimizerTestEnv()
	code := Read(t.Name(), `(lambda (x enabled)
  (begin
    (define h (lambda () (+ x 1)))
    (define g (lambda () (+ (h) 1)))
    (if enabled (list (h) (g) (h) (g)) "disabled")))`, true)
	before := hashASTReadonly(code)
	callable := Eval(Optimize(code, env, nil), env)
	for _, input := range []struct {
		x       int64
		enabled bool
		want    Scmer
	}{
		{4, true, NewSlice([]Scmer{NewInt(5), NewInt(6), NewInt(5), NewInt(6)})},
		{9, false, NewString("disabled")},
		{9, true, NewSlice([]Scmer{NewInt(10), NewInt(11), NewInt(10), NewInt(11)})},
	} {
		if got := Apply(callable, NewInt(input.x), NewBool(input.enabled)); !Equal(got, input.want) {
			t.Fatalf("conditional helper dependencies changed: %s, want %s", String(got), String(input.want))
		}
	}
	if hashASTReadonly(code) != before {
		t.Fatal("conditional dependency optimization changed its original input")
	}
}

func TestOptimizerNumberedSinkOwnsReadInsideMovedNamedRegion(t *testing.T) {
	for _, combined := range []bool{false, true} {
		t.Run(map[bool]string{false: "numbered-read", true: "named-region-and-numbered-read"}[combined], func(t *testing.T) {
			env := newOptimizerTestEnv()
			callbackType := RegisterCallableType(&TypeDescriptor{Kind: "func", Params: []*TypeDescriptor{
				{Kind: "func", CallsOnce: true, Params: []*TypeDescriptor{}, Return: &TypeDescriptor{Kind: "any"}},
			}, Return: &TypeDescriptor{Kind: "any"}})
			calls := 0
			env.Vars[Symbol("shared_numbered_once")] = NewTypedFunc(func(args ...Scmer) Scmer {
				calls++
				return Apply(args[0])
			}, callbackType)
			// The same callback/read is reused by both independently optimized
			// bodies. Its outer coordinate is intentional, not a fixture clone.
			callback := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
				NewSlice([]Scmer{NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(1)})}), NewInt(0)})
			branch := NewSlice([]Scmer{NewSymbol("shared_numbered_once"), callback})
			if combined {
				branch = NewSlice([]Scmer{compilerSpecialForm("if"), NewBool(true),
					NewSlice([]Scmer{NewSymbol("list"), NewSlice([]Scmer{NewSymbol("g")}), NewSlice([]Scmer{NewSymbol("g")}), branch}), NewNil()})
			}
			original := hashASTReadonly(branch)
			makeProc := func(increment int64) Scmer {
				helper := NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
					NewSlice([]Scmer{NewSymbol("+"), NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(0)}), NewInt(increment)}), NewInt(0)})
				body := []Scmer{compilerSpecialForm("begin"), NewSlice([]Scmer{compilerSpecialForm("setN"), NewNthLocalVar(1), helper})}
				if combined {
					body = append(body, NewSlice([]Scmer{compilerSpecialForm("define"), NewSymbol("g"),
						NewSlice([]Scmer{compilerSpecialForm("lambda"), NewSlice(nil),
							NewSlice([]Scmer{NewSymbol("+"), NewSlice([]Scmer{compilerSpecialForm("outer"), NewInt(1), NewNthLocalVar(0)}), NewInt(increment * 10)}), NewInt(0)})}))
				}
				body = append(body, branch)
				meta := newOptimizerMetainfo()
				meta.ownedNumberedLocals = map[NthLocalVar]bool{1: true}
				used := false
				meta.specializationUsed = &used
				optimized, _ := OptimizeEx(NewSlice(body), env, &meta, true)
				if !used {
					t.Fatal("actual numbered once-leaf optimization stopped being admitted")
				}
				if hashASTReadonly(branch) != original {
					t.Fatal("numbered sinking changed a sibling's shared callback/branch")
				}
				return NewProcStruct(Proc{Params: NewSlice([]Scmer{NewSymbol("captured")}), Body: optimized, En: env, NumVars: 2})
			}
			first, second := makeProc(1), makeProc(2)
			for _, input := range []struct {
				procedure    Scmer
				x, increment int64
			}{
				{first, 4, 1}, {second, 9, 2}, {first, 4, 1},
			} {
				want := NewInt(input.x + input.increment)
				if combined {
					other := NewInt(input.x + input.increment*10)
					want = NewSlice([]Scmer{other, other, want})
				}
				if got := Apply(input.procedure, NewInt(input.x)); !Equal(got, want) {
					t.Fatalf("numbered/named moved body lost its own frame: got=%s want=%s", String(got), String(want))
				}
			}
			if calls != 3 {
				t.Fatalf("once callback ran %d times, want3", calls)
			}
		})
	}
}

func TestOptimizerWritableOccurrenceRemainsOwnedAfterBranchMove(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		payload := NewSlice([]Scmer{NewInt(1), NewInt(2)})
		source := SourceInfo{source: t.Name(), line: 3, col: 7, value: payload}
		shared := NewSourceInfo(source)
		if legacy {
			shared = NewAny(source)
		}
		input := NewSlice([]Scmer{shared, shared})
		var ownership optimizerSyntaxRewrite
		region := ownership.recordWritable([]int{0})
		read := ownership.recordWritable([]int{0, -1, 0})
		owned := ownership.apply(input)
		moved := *region.location
		*region.location = NewSlice([]Scmer{NewSymbol("begin"), moved})
		*read.location = NewInt(9)
		actual, ok := optimizerSyntaxSource(owned.Slice()[0].Slice()[1])
		if !ok || actual.value.Slice()[0].Int() != 9 || actual.source != source.source || actual.line != source.line || actual.col != source.col {
			t.Fatalf("branch move detached its owned descendant/location: %s", String(owned))
		}
		if owned.Slice()[1] != shared || payload.Slice()[0].Int() != 1 {
			t.Fatal("owned writes escaped into a shared input sibling")
		}
	}
	defer func() {
		if recover() == nil {
			t.Fatal("boxed SourceInfo.value was accepted as an addressable writable occurrence")
		}
	}()
	var invalid optimizerSyntaxRewrite
	invalid.recordWritable([]int{0, -1})
}
