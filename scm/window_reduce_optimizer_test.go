// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import (
	"strings"
	"testing"
)

// Inspect the optimized declaration identity before rendering: SerializeCall
// intentionally prints private window implementations as functional source.
// All programs below go through the normal Read -> Optimize -> Eval pipeline.
func compileWindowReducerOwnershipTest(t *testing.T, source string) Scmer {
	t.Helper()
	env := newOptimizerTestEnv()
	value := Eval(Optimize(Read(t.Name(), source, true), env, nil), env)
	if !value.IsProc() {
		t.Fatalf("optimized window program is not a procedure: %s", String(value))
	}
	return value
}

func TestOptimizeOwnedWindowReducersSelectPrivateImplementations(t *testing.T) {
	for _, tc := range []struct {
		name, source, private string
		want                  Scmer
	}{
		{
			name: "step",
			source: `(lambda (value)
				(window_reduce (list 0 0 1 value) (lambda (current) current)
					(list (+ value 1)) + 10))`,
			private: "window_mut_reduce",
			want: NewSlice([]Scmer{
				NewSlice([]Scmer{NewInt(0), NewInt(1), NewInt(1), NewInt(8)}), NewInt(18),
			}),
		},
		{
			name: "flush",
			source: `(lambda (value)
				(window_flush_reduce (list 0 0 1 value)
					(lambda (current) (coalesceNil current 0)) 2 + 10))`,
			private: "window_flush_mut_reduce",
			want: NewSlice([]Scmer{
				NewSlice([]Scmer{NewInt(0), NewInt(2), NewInt(1), NewNil()}), NewInt(10),
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := compileWindowReducerOwnershipTest(t, tc.source)
			if calls := countOptimizerCalls(proc.Proc().Body, tc.private); calls != 1 {
				t.Fatalf("owned window selected %d %s calls, want 1; code: %s", calls, tc.private, SerializeToString(proc.Proc().Body, &Globalenv))
			}
			if got := serialTestCallable(proc)(NewInt(7)); !Equal(got, tc.want) {
				t.Fatalf("owned window returned %s, want %s", String(got), String(tc.want))
			}
		})
	}
}

func TestOptimizeBorrowedWindowReducersPreserveAliasedState(t *testing.T) {
	for _, tc := range []struct {
		name, call, private string
		window, result      Scmer
	}{
		{
			name:    "step",
			call:    `(window_reduce window (lambda (current) current) (list (+ value 1)) + 10)`,
			private: "window_mut_reduce",
			window:  NewSlice([]Scmer{NewInt(0), NewInt(0), NewInt(1), NewInt(7)}),
			result: NewSlice([]Scmer{
				NewSlice([]Scmer{NewInt(0), NewInt(1), NewInt(1), NewInt(8)}), NewInt(18),
			}),
		},
		{
			name:    "flush",
			call:    `(window_flush_reduce window (lambda (current) (coalesceNil current 0)) 2 + 10)`,
			private: "window_flush_mut_reduce",
			window:  NewSlice([]Scmer{NewInt(0), NewInt(0), NewInt(1), NewInt(7)}),
			result: NewSlice([]Scmer{
				NewSlice([]Scmer{NewInt(0), NewInt(2), NewInt(1), NewNil()}), NewInt(10),
			}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := `(lambda (value) (begin
				(define window (list 0 0 1 value))
				(define alias window)
				(define result ` + tc.call + `)
				(list alias window result)))`
			proc := compileWindowReducerOwnershipTest(t, source)
			if calls := countOptimizerCalls(proc.Proc().Body, tc.private); calls != 0 {
				t.Fatalf("borrowed window selected %d private %s calls", calls, tc.private)
			}
			want := NewSlice([]Scmer{tc.window, tc.window, tc.result})
			if got := serialTestCallable(proc)(NewInt(7)); !Equal(got, want) {
				t.Fatalf("borrowed/aliased window changed: %s, want %s", String(got), String(want))
			}
		})
	}
}

func TestOptimizedWindowReducerSerializationKeepsFunctionalSourceAndFreshValues(t *testing.T) {
	proc := compileWindowReducerOwnershipTest(t, `(lambda (value)
		(window_reduce (list 0 0 1 value) (lambda (current) current)
			(list (+ value 1)) + 10))`)
	if countOptimizerCalls(proc.Proc().Body, "window_mut_reduce") != 1 {
		t.Fatal("serializer control did not first select the private optimized implementation")
	}
	// This is why EXPLAIN cannot prove the private mutation choice by a name
	// substring: its printer uses the same public-source serialization owner.
	text := PrettyPrint(proc, &Globalenv, 80)
	if strings.Contains(text, "window_mut_reduce") || !strings.Contains(text, "window_reduce") {
		t.Fatalf("optimized diagnostic text lost its functional source contract: %s", text)
	}
	wire, err := MarshalProcedure(proc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "window_mut_reduce") || !strings.Contains(string(wire), "window_reduce") {
		t.Fatalf("procedure wire exposed private implementation or lost public operator: %s", wire)
	}
	restored, err := UnmarshalProcedure(wire)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []int64{7, 13, 7} {
		want := NewSlice([]Scmer{
			NewSlice([]Scmer{NewInt(0), NewInt(1), NewInt(1), NewInt(value + 1)}), NewInt(value + 11),
		})
		for _, callable := range []Scmer{proc, restored} {
			if got := serialTestCallable(callable)(NewInt(value)); !Equal(got, want) {
				t.Fatalf("round trip reused stale state for %d: %s, want %s", value, String(got), String(want))
			}
		}
	}
}

func TestOptimizedWindowReducerErrorsPreserveBorrowedStateAndFirstFailure(t *testing.T) {
	for _, tc := range []struct {
		name, call, failure string
	}{
		{
			name:    "emitter",
			call:    `(window_reduce window (lambda args (error "window emitter original")) (list 9) + 11)`,
			failure: "window emitter original",
		},
		{
			name: "reducer",
			call: `(window_flush_reduce window (lambda (left right) (coalesceNil left 0)) 2
				(lambda (_acc _value) (error "window reducer original")) 11)`,
			failure: "window reducer original",
		},
		{
			name: "emitter-before-reducer",
			call: `(window_flush_reduce window (lambda (left right) (error "window emitter original")) 2
				(lambda (_acc _value) (error "incorrect later reducer")) 11)`,
			failure: "window emitter original",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := compileWindowReducerOwnershipTest(t, `(lambda (value) (begin
				(define window (list 0 4 1 value (+ value 1)))
				(define alias window)
				(define caught (try (lambda () `+tc.call+`) (lambda (cause) (failure_value cause))))
				(list caught alias window)))`)
			window := NewSlice([]Scmer{NewInt(0), NewInt(4), NewInt(1), NewInt(7), NewInt(8)})
			want := NewSlice([]Scmer{NewString(tc.failure), window, window})
			if got := serialTestCallable(proc)(NewInt(7)); !Equal(got, want) {
				t.Fatalf("error changed identity or borrowed state: %s, want %s", String(got), String(want))
			}
		})
	}
}

func TestOptimizedWindowReducerRetainsEscapingVariadicFrames(t *testing.T) {
	proc := compileWindowReducerOwnershipTest(t, `(lambda (value) (begin
		(define first (window_reduce (list 0 0 1 value nil) (lambda args args)
			(list value) (lambda (_old packet) packet) nil))
		(define first_packet (cadr first))
		(define second (window_reduce (car first) (lambda args args)
			(list (+ value 1)) (lambda (_old packet) packet) first_packet))
		(list first_packet (cadr second))))`)
	want := NewSlice([]Scmer{
		NewSlice([]Scmer{NewNil(), NewInt(7)}),
		NewSlice([]Scmer{NewInt(7), NewInt(8)}),
	})
	if got := serialTestCallable(proc)(NewInt(7)); !Equal(got, want) {
		t.Fatalf("later window shift changed an escaping callback frame: %s, want %s", String(got), String(want))
	}
}
