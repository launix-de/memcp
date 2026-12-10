/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "testing"

func TestKernelReferencedBindingsPreserveLexicalScopeOrderAndDuplicates(t *testing.T) {
	candidates := NewSlice([]Scmer{NewSymbol("x"), NewSymbol("y"), NewSymbol("x"), NewSymbol("unused")})
	for _, c := range []struct {
		source string
		want   []Scmer
	}{
		{`(+ x y)`, []Scmer{NewSymbol("x"), NewSymbol("y"), NewSymbol("x")}},
		{`(lambda (x) (+ x y))`, []Scmer{NewSymbol("y")}},
		{`(quote (x y))`, nil},
		{`(begin (define x 7) (+ x y))`, []Scmer{NewSymbol("y")}},
		{`(begin (define local (lambda () (+ x 1))) (local))`, []Scmer{NewSymbol("x"), NewSymbol("x")}},
		{`(match y (list x) x y)`, []Scmer{NewSymbol("y")}},
	} {
		got := ExpressionReferencedBindings(Read(t.Name(), c.source, true), candidates)
		if !astStructuralEqual(got, NewSlice(c.want)) {
			t.Fatalf("%s: refs=%v want=%v", c.source, got, NewSlice(c.want))
		}
	}
}

func TestKernelReferencedBindingMetadataHasSameCallableAndCompilerAdapter(t *testing.T) {
	candidates := NewSlice([]Scmer{NewSymbol("x"), NewSymbol("y")})
	expression := Read(t.Name(), `(lambda (x) (+ x y))`, true)
	want := NewSlice([]Scmer{NewSymbol("y")})
	direct := Apply(Globalenv.Vars[Symbol("expression_referenced_bindings")], expression, candidates)
	formula := Read(t.Name(), `(lambda (expression candidates) (expression_referenced_bindings expression candidates))`, true)
	compiled := Eval(Optimize(formula, &Globalenv, nil), &Globalenv)
	if !astStructuralEqual(direct, want) || !astStructuralEqual(Apply(compiled, expression, candidates), want) {
		t.Fatal("compiled metadata adapter changed lexical projection")
	}
}
