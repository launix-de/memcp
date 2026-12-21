// Copyright (C) 2026 Carl-Philip Hänsch
// SPDX-License-Identifier: GPL-3.0-or-later
// Historical document readers and explicit procedure JSON keep separate domains.
package scm

import (
	"encoding/json"
	"testing"
)

func TestLegacyDocumentProcedureBodyKeepsTypedCallableValues(t *testing.T) {
	wire := `[{"symbol":"lambda"},[],[{"symbol":"quote"},[{"scmer_custom":8,"value":[1,"+"]},{"scmer_custom":10,"value":[1,[{"symbol":"lambda"},[],7,0]]},[{"symbol":"lambda"},[],123],null,false]]]`
	var restored Scmer
	if err := json.Unmarshal([]byte(wire), &restored); err != nil {
		t.Fatal(err)
	}
	if !restored.IsProc() {
		t.Fatal("legacy lambda reader disappeared")
	}
	values := Apply(restored).Slice()
	if len(values) != 5 || !values[0].IsNativeFunc() || !values[1].IsProc() || !values[2].IsSlice() || !values[3].IsNil() || !values[4].IsBool() || values[4].Bool() {
		t.Fatal("legacy procedure body changed callable, syntax, NULL or false identity")
	}
	if Apply(values[0], NewInt(5), NewInt(7)).Int() != 12 || Apply(values[1]).Int() != 7 {
		t.Fatal("legacy callable behavior changed")
	}
	if !Equal(values[2], NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), NewInt(123)})) {
		t.Fatal("raw lambda data changed")
	}
}

func TestProcedureJSONPurposeKeepsExplicitRootAndDocumentBoundaries(t *testing.T) {
	native := []byte(`{"scmer_custom":8,"value":[1,"+"]}`)
	procedure := []byte(`{"scmer_custom":10,"value":[1,[{"symbol":"lambda"},[],7,0]]}`)
	for _, wire := range [][]byte{native, procedure} {
		var value Scmer
		if err := json.Unmarshal(wire, &value); err != nil {
			t.Fatal(err)
		}
		if value.IsProc() || value.IsNativeFunc() {
			t.Fatal("document map gained callable authority")
		}
	}
	var explicitNative, explicitProcedure Scmer
	if err := explicitNative.unmarshalJSON(native, jsonProcedure); err != nil {
		t.Fatal(err)
	}
	if !explicitNative.IsNativeFunc() || Apply(explicitNative, NewInt(10), NewInt(2)).Int() != 12 {
		t.Fatal("explicit historical native envelope is unreadable")
	}
	if err := explicitProcedure.unmarshalJSON(procedure, jsonProcedure); err != nil {
		t.Fatal(err)
	}
	if !explicitProcedure.IsProc() || Apply(explicitProcedure).Int() != 7 {
		t.Fatal("explicit historical procedure envelope is unreadable")
	}
}

func TestProcedureJSONPreservesQuotedOrderRelations(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		order := Collate(NewString("utf8mb4_general_ci"), NewBool(reverse))
		body := NewSlice([]Scmer{NewSymbol("quote"), NewSlice([]Scmer{order})})
		code := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice(nil), body})
		wire, err := code.marshalJSON(jsonProcedure)
		if err != nil {
			t.Fatal(err)
		}
		var restored Scmer
		if err := restored.unmarshalJSON(wire, jsonProcedure); err != nil {
			t.Fatal(err)
		}
		got := Apply(restored).Slice()[0]
		if !got.IsNativeFunc() {
			t.Fatal("quoted order relation lost its native implementation")
		}
		name, desc, ok := LookupCollate(got.Func())
		if !ok || name != "utf8mb4_general_ci" || desc != reverse {
			t.Fatalf("unexpected order relation %q %v", name, desc)
		}
		a, b := NewString("a"), NewString("B")
		if Apply(got, a, b).Bool() != !reverse || Apply(got, b, a).Bool() != reverse {
			t.Fatal("case-insensitive order or direction changed")
		}
	}
}

func TestDocumentJSONDoesNotCreateOrderRelations(t *testing.T) {
	var document Scmer
	if err := json.Unmarshal([]byte(`{"scmer_custom":8,"value":[2,"collate","bin",false]}`), &document); err != nil {
		t.Fatal(err)
	}
	if document.IsNativeFunc() || document.IsProc() {
		t.Fatal("document gained an executable order relation")
	}
}
