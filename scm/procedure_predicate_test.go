// Copyright (C) 2026 Carl-Philip Haensch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import "testing"

func TestProcedurePredicateChecksResolvedKindWithoutInvocation(t *testing.T) {
	predicate, exists := Globalenv.Vars["procedure?"]
	if !exists {
		t.Fatal("procedure? declaration is absent")
	}
	calls := 0
	native := NewFunc(func(...Scmer) Scmer { calls++; return NewInt(7) })
	nativeEnv := NewFuncEnv(func(*Env, ...Scmer) Scmer { calls++; return NewInt(7) })
	closureBody := func(_ uint32, _ ...Scmer) Scmer { calls++; return NewInt(7) }
	closure := NewClosure(&closureBody, 1)
	procedure := NewProcStruct(Proc{Params: NewSlice(nil), Body: NewInt(7), En: &Globalenv})
	compiled := CompileJIT(procedure, true)
	cases := []struct {
		name  string
		value Scmer
		want  bool
	}{
		{"native", native, true},
		{"native-env", nativeEnv, true},
		{"closure", closure, true},
		{"procedure", procedure, true},
		{"actual-compiler-result", compiled, true},
		{"global-symbol", NewSymbol("+"), false},
		{"native-name-text", NewString("+"), false},
		{"quoted-lambda-data", NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), NewInt(7)}), false},
		{"keyed-callable-data", NewSlice([]Scmer{NewString("key"), NewInt(7)}), false},
		{"promise", NewPromise(), false},
		{"nil", NewNil(), false},
		{"boolean", NewBool(true), false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result := Apply(predicate, test.value)
			if !result.IsBool() || result.Bool() != test.want {
				t.Fatalf("procedure kind = %v, want %v", result, test.want)
			}
		})
	}
	if calls != 0 {
		t.Fatalf("kind predicate invoked %d callbacks", calls)
	}
	declaration := DeclarationForValue(predicate)
	if declaration == nil || !declaration.Type.Const || declaration.Type.HasSideEffects || len(declaration.Type.Params) != 1 {
		t.Fatal("procedure? lost its pure unary metadata declaration")
	}
}
