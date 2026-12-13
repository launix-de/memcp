/*
Copyright (C) 2026 MemCP Contributors
SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import "testing"

func TestOptimizerSynthesizedOuterUsesItsFixedSyntaxValue(t *testing.T) {
	parent := &Env{VarsNumbered: []Scmer{NewInt(42)}, Outer: &Globalenv}
	called := 0
	env := &Env{Vars: Vars{"outer": NewFunc(func(args ...Scmer) Scmer { called++; return NewInt(7) })}, VarsNumbered: []Scmer{NewInt(9)}, Outer: parent}
	trusted := materializeOptimizerReplacement(optimizerReplacement{outerDepth: 1, value: NewNthLocalVar(0)})
	if got := Eval(trusted, env); !Equal(got, NewInt(42)) || called != 0 {
		t.Fatalf("trusted outer returned %s / callback count %d, want 42 / 0", String(got), called)
	}
	// The same source spelling remains a lexical callback, with evaluated
	// operands in its actual current frame. No source normalizer is introduced.
	source := NewSlice([]Scmer{NewSymbol("outer"), NewInt(1), NewNthLocalVar(0)})
	if got := Eval(source, env); !Equal(got, NewInt(7)) || called != 1 {
		t.Fatalf("source namesake returned %s / callback count %d, want 7 / 1", String(got), called)
	}
}

func TestOptimizerSynthesizedQuoteKeepsDataUnderSourceNamesake(t *testing.T) {
	called := 0
	env := &Env{Vars: Vars{"quote": NewFunc(func(args ...Scmer) Scmer { called++; return NewInt(99) }), "unresolved_payload": NewInt(5)}, Outer: &Globalenv}
	data := NewSymbol("unresolved_payload")
	trusted := wrapConstListForCode(data, nil, false)
	if got := Eval(trusted, env); !Equal(got, data) || called != 0 {
		t.Fatalf("trusted quote returned %s / callback count %d, want inert symbol / 0", String(got), called)
	}
	large := make([]Scmer, constListQuoteThreshold)
	for i := range large {
		large[i] = NewInt(int64(i))
	}
	value := NewSlice(large)
	metadata := &TypeDescriptor{Kind: "list", Const: true, Transfer: true}
	if got := Eval(wrapConstListForCode(value, metadata, false), env); !Equal(got, value) || called != 0 || metadata.Transfer {
		t.Fatal("trusted large constant quote changed data, callback count or borrowed ownership")
	}
	source := NewSlice([]Scmer{NewSymbol("quote"), data})
	if got := Eval(source, env); !Equal(got, NewInt(99)) || called != 1 {
		t.Fatalf("source namesake returned %s / callback count %d, want 99 / 1", String(got), called)
	}
}
