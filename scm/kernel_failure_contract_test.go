/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import (
	"errors"
	"testing"
)

type kernelFailureEnvelope struct {
	cause any
	stack string
}

func (failure kernelFailureEnvelope) Error() string         { return "native envelope" }
func (failure kernelFailureEnvelope) OriginalFailure() any  { return failure.cause }
func (failure kernelFailureEnvelope) OriginalStack() string { return failure.stack }
func (failure kernelFailureEnvelope) Unwrap() error         { cause, _ := failure.cause.(error); return cause }

func kernelCaught(action func()) (failure any) {
	defer func() { failure = recover() }()
	action()
	return nil
}

func TestKernelCardinalityCauseSurvivesDiagnosticProjectionAndAnnotations(t *testing.T) {
	cause := NewCardinalityFailure("more than one result")
	other := NewCardinalityFailure("more than one result")
	if cause == other {
		t.Fatal("independent producers share failure identity")
	}
	original := kernelFailureEnvelope{cause, "native-origin-stack"}
	annotation := &annotatedFailure{cause: FromAny(cause), key: "language-kind", value: NewString("scalar")}
	retained := RetainFailureAnnotations(original, annotation)
	if failureAnnotation(FromAny(retained), "language-kind").String() != "scalar" || explicitFailureStack(FromAny(retained)) != "native-origin-stack" {
		t.Fatal("actual cardinality producer lost its language annotation or native stack")
	}
	var native *CardinalityFailure
	if !errors.As(retained.(error), &native) || native != cause {
		t.Fatal("annotation replaced the original native cause")
	}
	want := NewSlice([]Scmer{NewString("cardinality-error"), NewString("more than one result")})
	if !astStructuralEqual(failureOriginalValue(FromAny(retained)), want) {
		t.Fatal("diagnostic projection changed")
	}
	unrelated := &annotatedFailure{cause: FromAny(other), key: "language-kind", value: NewString("wrong")}
	if RetainFailureAnnotations(original, unrelated) != original {
		t.Fatal("same-kind/text failure inherited foreign metadata")
	}
	second := &annotatedFailure{cause: FromAny(cause), key: "second", value: NewInt(7)}
	retained = RetainFailureAnnotations(retained, second)
	if failureAnnotation(FromAny(retained), "second").Int() != 7 || failureAnnotation(FromAny(retained), "language-kind").String() != "scalar" {
		t.Fatal("later unwind lost earlier annotations on the same native cause")
	}
}

func TestKernelCardinalitySerializationMakesFreshOpaqueCauseWithSameDiagnostic(t *testing.T) {
	original := NewAny(NewCardinalityFailure("cardinality diagnostic"))
	encoded := SerializeToString(original, &Globalenv)
	restored := Eval(Read(t.Name(), encoded, true), &Globalenv)
	cause, ok := restored.Any().(*CardinalityFailure)
	if !ok || cause == original.Any().(*CardinalityFailure) || cause.Error() != "cardinality diagnostic" ||
		!astStructuralEqual(failureOriginalValue(restored), failureOriginalValue(original)) {
		t.Fatal("restoration changed diagnostics or borrowed an unrelated native cause", encoded)
	}
	failure := kernelCaught(func() { Apply(Globalenv.Vars[Symbol("error")], restored) })
	if failure != cause {
		t.Fatal("ERROR flattened the restored native cause")
	}
}

func TestKernelFailureTransportKeepsPlainValuesAndSourceCause(t *testing.T) {
	for _, value := range []Scmer{NewString("plain"), NewInt(7), NewNil(), NewSlice([]Scmer{NewString("user"), NewInt(2)})} {
		thunk := NewFunc(func(...Scmer) Scmer { return Apply(Globalenv.Vars[Symbol("error")], value) })
		caught := Apply(Globalenv.Vars[Symbol("try")], thunk, NewFunc(func(a ...Scmer) Scmer { return a[0] }))
		if caught != value {
			t.Fatal("TRY/ERROR changed a plain language datum")
		}
	}
	cause := errors.New("native cause")
	source := &sourceFailure{cause: cause, source: "fixture", line: 2, col: 3}
	annotation := &annotatedFailure{cause: FromAny(source), key: "origin", value: NewInt(11)}
	original := kernelFailureEnvelope{cause, "actual-stack"}
	retained := RetainFailureAnnotations(original, annotation)
	if failureAnnotation(FromAny(retained), "origin").Int() != 11 || failureOriginalValue(FromAny(retained)).Any() != cause {
		t.Fatal("source decoration severed the actual causal chain")
	}
	for _, value := range []Scmer{NewString("native cause"), NewSlice([]Scmer{NewString("native cause")})} {
		unrelated := &annotatedFailure{cause: value, key: "origin", value: NewInt(99)}
		if RetainFailureAnnotations(original, unrelated) != original {
			t.Fatal("equal-looking data became native causal proof")
		}
	}
	if failure := kernelCaught(func() { Apply(Globalenv.Vars[Symbol("error")], FromAny(retained)) }); failure != retained {
		t.Fatal("rethrow replaced the retained completion envelope")
	}
}

func TestKernelPromiseDuplicateFulfillmentKeepsNativeCauseAndPlainString(t *testing.T) {
	promise := NewPromise()
	ApplyPromise(promise, []Scmer{NewString("once"), NewInt(1)})
	cause := NewCardinalityFailure("duplicate result")
	if failure := kernelCaught(func() { ApplyPromise(promise, []Scmer{NewString("once"), NewInt(2), NewAny(cause)}) }); failure != cause {
		t.Fatal("promise duplicate flattened the supplied native failure")
	}
	if failure := kernelCaught(func() { ApplyPromise(promise, []Scmer{NewString("once"), NewInt(2), NewString("duplicate")}) }); failure != "duplicate" {
		t.Fatal("promise duplicate changed the historical string failure")
	}
}

func TestKernelSourceDecorationRetainsActualCauseAndOriginalLanguageValue(t *testing.T) {
	before := SettingsHaveGoodBacktraces
	SettingsHaveGoodBacktraces = true
	defer func() { SettingsHaveGoodBacktraces = before }()
	cause := errors.New("native origin")
	env := &Env{Vars: Vars{Symbol("raise_native"): NewFunc(func(...Scmer) Scmer { panic(cause) })}, Outer: &Globalenv}
	failure := kernelCaught(func() { Eval(Read(t.Name(), `(raise_native)`, true), env) })
	decorated, ok := failure.(*sourceFailure)
	if !ok || failureOriginalValue(FromAny(decorated)).Any() != cause || !errors.Is(decorated, cause) {
		t.Fatal("actual source evaluator flattened the native cause")
	}
	failure = kernelCaught(func() { Eval(Read(t.Name(), `(error (quote (user 1)))`, true), &Globalenv) })
	want := NewSlice([]Scmer{NewSymbol("user"), NewInt(1)})
	if !astStructuralEqual(failureOriginalValue(FromAny(failure)), want) {
		t.Fatal("source decoration changed the original plain language datum")
	}
}

func TestKernelCompiledCardinalityConstructorKeepsIndependentOrigins(t *testing.T) {
	factory := Eval(Optimize(Read(t.Name(), `(lambda () (cardinality_failure "same diagnostic"))`, true), &Globalenv, nil), &Globalenv)
	first, second := Apply(factory).Any().(*CardinalityFailure), Apply(factory).Any().(*CardinalityFailure)
	if first == second || first.Error() != second.Error() {
		t.Fatal("compilation shared independent cardinality causes or changed their diagnostic")
	}
	annotation := &annotatedFailure{cause: FromAny(second), key: "test", value: NewInt(1)}
	if RetainFailureAnnotations(first, annotation) != first {
		t.Fatal("independent compiled causes inherited annotations")
	}
}

func TestKernelOptimizedIndependentConstructorsAndAliasRethrow(t *testing.T) {
	factory := Eval(Optimize(Read(t.Name(), `(lambda () (begin
		(define first (cardinality_failure "same"))
		(define second (cardinality_failure "same"))
		(list first second)))`, true), &Globalenv, nil), &Globalenv)
	pair := Apply(factory).Slice()
	first, second := pair[0].Any().(*CardinalityFailure), pair[1].Any().(*CardinalityFailure)
	if first == second || first.Error() != second.Error() {
		t.Fatal("optimizer shared two independently executed constructors")
	}
	rethrow := Eval(Optimize(Read(t.Name(), `(lambda (cause)
		(try (lambda () (error cause)) (lambda (alias) (error alias))))`, true), &Globalenv, nil), &Globalenv)
	if failure := kernelCaught(func() { Apply(rethrow, NewAny(first)) }); failure != first {
		t.Fatal("same-alias catch/rethrow did not preserve the actual cause")
	}
}

func TestKernelAnnotationsAroundScalarsAreNeverCausalIdentity(t *testing.T) {
	annotate := Globalenv.Vars[Symbol("failure_annotate")]
	first := Apply(annotate, NewString("same text"), NewString("base"), NewInt(1))
	other := Apply(annotate, NewString("same text"), NewString("base"), NewInt(1))
	for _, incoming := range []Scmer{first, other} {
		extra := Apply(annotate, incoming, NewString("foreign"), NewInt(2))
		retained := RetainFailureAnnotations(first.Any(), extra)
		if retained != first.Any() || !failureAnnotation(FromAny(retained), "foreign").IsNil() || failureAnnotation(FromAny(retained), "base").Int() != 1 {
			t.Fatal("scalar decoration pointer supplied a new causal identity")
		}
	}
	factory := Eval(Optimize(Read(t.Name(), `(lambda () (failure_annotate "same text" "base" 1))`, true), &Globalenv, nil), &Globalenv)
	left, right := Apply(factory), Apply(factory)
	extra := Apply(annotate, right, NewString("foreign"), NewInt(3))
	retained := RetainFailureAnnotations(left.Any(), extra)
	if retained != left.Any() || !failureAnnotation(FromAny(retained), "foreign").IsNil() {
		t.Fatal("a repeated/folded scalar annotation became a native cause")
	}
}

func TestAnnotationRemovalStopsAtNativeEnvelope(t *testing.T) {
	original := errors.New("same message")
	envelope := &kernelFailureEnvelope{original, "native stack"}
	first := &annotatedFailure{cause: FromAny(envelope), key: "kind", value: NewString("key")}
	second := &annotatedStackFailure{annotatedFailure: &annotatedFailure{cause: FromAny(first), key: "location", value: NewInt(3)}, stack: "native stack"}
	if WithoutFailureAnnotations(second) != envelope || WithoutFailureAnnotations(envelope) != envelope {
		t.Fatal("annotation removal crossed a native envelope")
	}
	if failureAnnotation(FromAny(second), "kind").String() != "key" {
		t.Fatal("identity comparison discarded the original diagnostic")
	}
}
