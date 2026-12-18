/*
Copyright (C) 2026 MemCP Contributors
SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import "testing"

func TestExpressionConditionalOperandBindings(t *testing.T) {
	candidates := NewSlice([]Scmer{NewSymbol("session"), NewSymbol("tx")})
	cases := []struct {
		name   string
		source string
		refs   []string
	}{
		{"closed conjunction", `(and (equal?? 1 0) (equal_collate (regexp_replace "D" " +$" "") "L" "utf8mb4_general_ci"))`, nil},
		{"closed disjunction", `(or false (equal? 1 1))`, nil},
		{"closed coalesce", `(coalesce false 3)`, nil},
		{"closed nil coalesce", `(coalesceNil nil 3)`, nil},
		{"explicit read", `(and true session)`, []string{"session"}},
		{"bound row value", `(lambda (session) (or session false))`, nil},
		{"delayed read", `(and false (eval (quote (session "x"))))`, []string{"session", "tx"}},
		{"unknown operand callable", `(or true (unknown_predicate 1))`, []string{"session", "tx"}},
		{"lexical callable", `(lambda (predicate) (coalesceNil nil (predicate 1)))`, []string{"session", "tx"}},
		{"shadowed form", `(lambda (and) (and true))`, []string{"session", "tx"}},
		{"shadowed enclosing read", `(lambda (session) (and true (outer 1 session)))`, []string{"session", "tx"}},
		{"computed enclosing read", `(lambda (session) (or false (outer 1 (if true session false))))`, []string{"session", "tx"}},
		{"quoted enclosing syntax", `(quote (lambda (session) (and true (outer 1 session))))`, nil},
		{"conditional publication", `(begin (and true (define session 1)) session)`, []string{"session", "tx"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expression := Read(t.Name(), c.source, true)
			want := make([]Scmer, len(c.refs))
			for i, name := range c.refs {
				want[i] = NewSymbol(name)
			}
			got := ExpressionReferencedBindings(expression, candidates)
			if !astStructuralEqual(got, NewSlice(want)) {
				t.Fatalf("binding refs = %s, want %s", SerializeToString(got, &Globalenv), SerializeToString(NewSlice(want), &Globalenv))
			}
		})
	}
}
