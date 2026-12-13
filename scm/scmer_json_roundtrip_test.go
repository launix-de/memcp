/*
Copyright (C) 2025  Carl-Philip Hänsch

	This program is free software: you can redistribute it and/or modify
	it under the terms of the GNU General Public License as published by
	the Free Software Foundation, either version 3 of the License, or
	(at your option) any later version.

	This program is distributed in the hope that it will be useful,
	but WITHOUT ANY WARRANTY; without even the implied warranty of
	MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
	GNU General Public License for more details.

	You should have received a copy of the GNU General Public License
	along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/
package scm

import (
	"encoding/json"
	"fmt"
	"testing"
)

// roundTripJSON marshals to JSON and back.
func roundTripJSON(v Scmer) (Scmer, []byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return NewNil(), nil, fmt.Errorf("marshal: %w", err)
	}
	var out Scmer
	if err := json.Unmarshal(b, &out); err != nil {
		return NewNil(), b, fmt.Errorf("unmarshal: %w", err)
	}
	return out, b, nil
}

func TestScmerJSON_RoundTripMany(t *testing.T) {
	cases := make([]Scmer, 0, 140)
	// nil and booleans
	cases = append(cases, NewNil(), NewBool(false), NewBool(true))
	// integers: -50..49 (100 examples)
	for i := -50; i < 50; i++ {
		cases = append(cases, NewInt(int64(i)))
	}
	// floats
	floats := []float64{0, -0, 0.5, -0.5, 1.0, -1.0, 2.5, 3.1415926535, 2.7182818284, 1e6, -1e6, 1e-6, -1e-6}
	for _, f := range floats {
		cases = append(cases, NewFloat(f))
	}
	// strings
	for i := 0; i < 15; i++ {
		cases = append(cases, NewString(fmt.Sprintf("s%d", i)))
	}
	// symbols
	for i := 0; i < 15; i++ {
		cases = append(cases, NewSymbol(fmt.Sprintf("sym%d", i)))
	}
	// short lists
	for i := 0; i < 15; i++ {
		lst := []Scmer{NewSymbol("a"), NewInt(int64(i)), NewString("x")}
		cases = append(cases, NewSlice(lst))
	}
	// nested lists
	for i := 0; i < 10; i++ {
		inner := NewSlice([]Scmer{NewInt(int64(i)), NewSymbol("z")})
		cases = append(cases, NewSlice([]Scmer{NewSymbol("pair"), inner}))
	}
	// lambdas (10 examples): (lambda (a b) (+ a b)) with variations in body
	for i := 0; i < 10; i++ {
		params := NewSlice([]Scmer{NewSymbol("a"), NewSymbol("b")})
		body := NewSlice([]Scmer{NewSymbol("+"), NewSymbol("a"), NewInt(int64(i))})
		p := Proc{Params: params, Body: body, En: &Globalenv}
		cases = append(cases, NewProcStruct(p))
	}
	// native funcs: ensure some are present
	cases = append(cases, Globalenv.Vars[Symbol("list")])
	// maybe more if available in globals
	if v, ok := Globalenv.Vars[Symbol("append")]; ok {
		cases = append(cases, v)
	}

	// Execute round-trips and validate
	for idx, in := range cases {
		got, b, err := roundTripJSON(in)
		if err != nil {
			t.Fatalf("case %d failed: %v (json %s)", idx, err, string(b))
		}
		// Special shape checks
		switch in.GetTag() {
		case tagSymbol:
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("case %d symbol decode: %v", idx, err)
			}
			if m["symbol"] != in.String() {
				t.Fatalf("case %d symbol wrong encoding: %v", idx, m)
			}
		case tagFunc:
			var m map[string]any
			if err := json.Unmarshal(b, &m); err != nil {
				t.Fatalf("case %d func decode: %v", idx, err)
			}
			if _, ok := m["symbol"]; !ok {
				t.Fatalf("case %d func should encode to {symbol:name}", idx)
			}
		case tagProc:
			var arr []any
			if err := json.Unmarshal(b, &arr); err != nil {
				t.Fatalf("case %d proc decode: %v", idx, err)
			}
			if len(arr) < 3 {
				t.Fatalf("case %d proc encoding too short: %v", idx, arr)
			}
			head, ok := arr[0].(map[string]any)
			if !ok || head["symbol"] != "lambda" {
				t.Fatalf("case %d proc head not lambda: %v", idx, arr[0])
			}
		}
		// Prefer semantic equality (tolerates int<->float where values match)
		if !Equal(in, got) {
			// Fallback to structural/string comparison for procs and complex values
			strIn := SerializeToString(in, &Globalenv)
			strGot := SerializeToString(got, &Globalenv)
			if strIn != strGot {
				t.Fatalf("case %d roundtrip mismatch:\n in:  %s\n got: %s\n json: %s", idx, strIn, strGot, string(b))
			}
		}
	}
}

func TestHistoricalPersistentRuntimeValues(t *testing.T) {
	for _, encoded := range []string{
		`{"scmer_custom":8,"value":[1,"*"]}`,
		`{"scmer_date_v1":[1700000000,0,0]}`,
		`{"scmer_date_v1":[1700000000,1,0]}`,
		`{"scmer_bson_v1":[16,"KgAAAA=="]}`,
	} {
		var private, public Scmer
		if err := UnmarshalPersistentJSON([]byte(encoded), &private); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(encoded), &public); err != nil {
			t.Fatal(err)
		}
		if private.GetTag() == public.GetTag() {
			t.Fatal("private envelope changed public JSON semantics")
		}
		serialized, err := MarshalPersistentJSON(private)
		if err != nil {
			t.Fatal(err)
		}
		var restored Scmer
		if err := UnmarshalPersistentJSON(serialized, &restored); err != nil {
			t.Fatal(err)
		}
		encodedAgain, err := MarshalPersistentJSON(restored)
		if err != nil || string(encodedAgain) != string(serialized) {
			t.Fatalf("private value lost its native encoding: %s / %s (%v)", serialized, encodedAgain, err)
		}
		if private.IsNativeFunc() && !Equal(Apply(restored, NewInt(6), NewInt(7)), NewInt(42)) {
			t.Fatal("restored callable changed its behavior")
		}
	}
	for _, encoded := range []string{
		`{"scmer_custom":8,"value":[2,"*"]}`,
		`{"scmer_custom":8,"value":[1,"not-an-existing-declaration"]}`,
		`{"scmer_custom":10,"value":[1,[]]}`,
		`{"scmer_date_v1":[1700000000,1000000000,0]}`,
		`{"scmer_date_v1":[1700000000,-1,0]}`,
		`{"scmer_date_v1":[1700000000,0,2048]}`,
		`{"scmer_date_v1":[17592186044416,0,0]}`,
	} {
		t.Run(encoded, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("unsupported native value silently accepted")
				}
			}()
			var value Scmer
			if err := UnmarshalPersistentJSON([]byte(encoded), &value); err != nil {
				panic(err)
			}
		})
	}
}

func TestPersistentNativeSyntaxReaderUsesRegisteredIdentity(t *testing.T) {
	for _, name := range []string{"quote", "outer", "lambda", "if"} {
		t.Run(name, func(t *testing.T) {
			definition := declarations[name]
			if definition == nil || !definition.IsSpecialForm {
				t.Fatal("missing existing syntax declaration", name)
			}
			encoded := []byte(`{"scmer_custom":8,"value":[1,"` + name + `"]}`)
			var restored Scmer
			if err := UnmarshalPersistentJSON(encoded, &restored); err != nil {
				t.Fatal(err)
			}
			if restored.GetTag() != tagSpecialForm || restored != definition.specialFormValue || DeclarationForValue(restored) != definition {
				t.Fatal("persistent syntax lost its registered dispatch identity", name)
			}
			var public Scmer
			if err := json.Unmarshal(encoded, &public); err != nil {
				t.Fatal(err)
			}
			if public.GetTag() == tagSpecialForm {
				t.Fatal("public JSON interpreted a persistent callable envelope")
			}
		})
	}
}

func TestPersistentNativeSyntaxReaderPreservesProcedureScopes(t *testing.T) {
	// These are future-writer payload bytes, not output from a new encoder.
	// The fixed quote value must ignore the caller's false namesake binding.
	quote := []byte(`{"scmer_custom":10,"value":[1,[{"symbol":"lambda"},[{"symbol":"quote"}],[{"scmer_custom":8,"value":[1,"quote"]},[{"symbol":"error"},"inert data"]]]]}`)
	var restored Scmer
	if err := UnmarshalPersistentJSON(quote, &restored); err != nil {
		t.Fatal(err)
	}
	want := NewSlice([]Scmer{NewSymbol("error"), NewString("inert data")})
	if got := Apply(restored, NewBool(false)); !Equal(got, want) {
		t.Fatal("restored quote called its formal or evaluated inert data", got)
	}
	// Native outer addresses the parent's slot0; the inner slot0 is item.
	outer := []byte(`{"scmer_custom":10,"value":[1,[{"symbol":"lambda"},[{"symbol":"outer"}],[{"scmer_custom":8,"value":[1,"lambda"]},[{"symbol":"item"}],[{"scmer_custom":8,"value":[1,"list"]},[{"scmer_custom":8,"value":[1,"outer"]},1,{"var":0}],{"var":0}],1],1]]}`)
	if err := UnmarshalPersistentJSON(outer, &restored); err != nil {
		t.Fatal(err)
	}
	captured := Apply(restored, NewBool(false))
	if got := Apply(captured, NewInt(5)); !Equal(got, NewSlice([]Scmer{NewBool(false), NewInt(5)})) {
		t.Fatal("restored outer lost its native identity or captured frame", got)
	}
}

func TestPersistentNativeSyntaxReaderKeepsHistoricalFunctionPayload(t *testing.T) {
	encoded := []byte(`{"scmer_custom":8,"value":[1,"*"]}`)
	var restored Scmer
	if err := UnmarshalPersistentJSON(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	if got := Apply(restored, NewInt(6), NewInt(7)); !Equal(got, NewInt(42)) {
		t.Fatal("existing ordinary native callable changed behavior", got)
	}
	again, err := MarshalPersistentJSON(restored)
	if err != nil || string(again) != string(encoded) {
		t.Fatal("existing ordinary native payload bytes changed", string(again), err)
	}
}

func TestPersistentNativeSyntaxReaderRejectsUnknownEnvelopes(t *testing.T) {
	for _, encoded := range []string{
		`{"scmer_custom":8,"value":[2,"quote"]}`,
		`{"scmer_custom":8,"value":["1","quote"]}`,
		`{"scmer_custom":8,"value":[1,"not-a-registered-native-syntax"]}`,
		`{"scmer_custom":8,"value":[1,17]}`,
		`{"scmer_custom":8,"value":[1]}`,
	} {
		t.Run(encoded, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("unsupported persistent native envelope was accepted")
				}
			}()
			var value Scmer
			if err := UnmarshalPersistentJSON([]byte(encoded), &value); err != nil {
				panic(err)
			}
		})
	}
}
