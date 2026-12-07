/*
Copyright (C) 2026 MemCP Contributors
SPDX-License-Identifier: GPL-3.0-or-later
*/
package scm

import (
	"strings"
	"testing"
)

func TestLambdaEnvironmentMetadataExcludesParameterDeclarations(t *testing.T) {
	cases := []struct {
		name   string
		source string
		want   bool
	}{
		{"eval parameter", `(lambda (eval) (+ eval 1))`, false},
		{"parser parameter", `(lambda (parser) (+ parser 1))`, false},
		{"outer parameter", `(lambda (outer) (+ outer 1))`, false},
		{"several parameters", `(lambda (eval parser value) (+ eval parser value))`, false},
		{"nested declarations", `(lambda (eval) (lambda (parser) (+ eval parser)))`, false},
		{"nested captured value", `(lambda (value) (lambda (eval) (+ value eval)))`, false},
		{"quoted body", `(lambda (eval) (quote (eval value)))`, false},
		{"ordinary parameter read", `(lambda (value) (+ value 1))`, false},
		{"actual eval body", `(lambda (value) (eval (quote value)))`, true},
		{"shadowed eval call remains conservative", `(lambda (eval) (eval (quote value)))`, true},
		{"actual parser body", `(lambda (eval) (parser (atom "x") eval))`, true},
		{"nested actual eval", `(lambda (eval) (lambda (parser) (eval (quote parser))))`, true},
		{"actual delayed sibling", `(list (lambda (eval) (+ eval 1)) (eval (quote value)))`, true},
		{"quoted complete lambda", `(quote (lambda (eval) (eval value)))`, false},
		{"missing body eval remains conservative", `(lambda (eval))`, true},
		{"missing body parser remains conservative", `(lambda (parser))`, true},
		{"missing body ordinary remains unchanged", `(lambda (value))`, false},
		{"missing parameters remains unchanged", `(lambda)`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			expression := Read(t.Name(), c.source, false)
			if got := jitExpressionConsumesRuntimeEnv(expression); got != c.want {
				t.Fatalf("environment dependency = %v, want %v", got, c.want)
			}
		})
	}
}

func TestLambdaEnvironmentMetadataHandlesResolvedAndLocatedSyntax(t *testing.T) {
	for _, c := range []struct {
		source string
		want   bool
	}{
		{`(lambda (eval) (+ eval 1))`, false},
		{`(lambda (eval) (eval (quote value)))`, true},
	} {
		expression := Read(t.Name(), c.source, false)
		items := append([]Scmer(nil), expression.Slice()...)
		items[0] = Globalenv.Vars[Symbol("lambda")]
		resolved := NewSlice(items)
		located := NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 1, value: resolved})
		if got := jitExpressionConsumesRuntimeEnv(located); got != c.want {
			t.Fatalf("resolved/located environment dependency = %v, want %v", got, c.want)
		}
	}
}

func TestLambdaEnvironmentMetadataPreservesIndependentNestedCaptureValues(t *testing.T) {
	expression := Read(t.Name(), `(lambda (base) (lambda (eval) (lambda (parser) (+ base eval parser))))`, false)
	factory := Eval(Optimize(expression, &Globalenv, nil), &Globalenv)
	if jitEnabled {
		compiled, _, selected := jitCompileImportProc(Symbol("lambda_environment_capture_factory"), factory)
		if !selected {
			t.Fatal("nested capture factory did not compile")
		}
		factory = compiled
	}
	first := Apply(Apply(factory, NewInt(10)), NewInt(20))
	second := Apply(Apply(factory, NewInt(100)), NewInt(200))
	for _, c := range []struct {
		callback Scmer
		input    int64
		want     int64
	}{
		{first, 3, 33},
		{second, 7, 307},
		{first, 5, 35},
	} {
		if got := Apply(c.callback, NewInt(c.input)); got.Int() != c.want {
			t.Fatalf("nested capture result = %v, want %d", got, c.want)
		}
	}
}

func TestLambdaEnvironmentMetadataRecognizesOptionalOperandsAndRejectsSurplusArity(t *testing.T) {
	ordinary := Read(t.Name(), `(lambda (eval) (+ eval 1) 1)`, false)
	if jitExpressionConsumesRuntimeEnv(ordinary) {
		t.Fatal("optional native local-slot count became body syntax")
	}
	proof := NewSlice(prepareLambdaBindings(ordinary.Slice()))
	if len(proof.Slice()) != 5 || len(lambdaSyntaxOperands(proof.Slice())) != 4 {
		t.Fatal("actual optimizer did not produce the recognized binding metadata")
	}
	if jitExpressionConsumesRuntimeEnv(proof) {
		t.Fatal("recognized private compiler metadata became executable syntax")
	}
	actualBody := Read(t.Name(), `(lambda (value) (eval (quote value)) 1)`, false)
	if !jitExpressionConsumesRuntimeEnv(NewSlice(prepareLambdaBindings(actualBody.Slice()))) {
		t.Fatal("binding metadata hid an actual delayed body")
	}
	for _, source := range []string{
		`(lambda (value) (+ value 1) 1 (eval (quote hidden)))`,
		`(lambda (value) (+ value 1) 1 nil (eval (quote hidden)))`,
	} {
		t.Run(source, func(t *testing.T) {
			expression := Read(t.Name(), source, false)
			if !jitExpressionConsumesRuntimeEnv(expression) {
				t.Fatal("unrecognized surplus arity lost the existing conservative scan")
			}
			defer func() {
				message, ok := recover().(string)
				if !ok || !strings.HasSuffix(message, "function lambda expects at most 3 parameters") {
					t.Fatalf("expected the original lambda arity refusal, got %q", message)
				}
			}()
			Validate(expression, "any")
			t.Fatal("surplus lambda operands passed native validation")
		})
	}
}
