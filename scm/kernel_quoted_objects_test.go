/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "testing"

func TestKernelQuotedRuntimeObjectsRestoreOwnedValues(t *testing.T) {
	cause := NewAny(NewCardinalityFailure("quoted cause"))
	callable := Eval(Read(t.Name(), `(lambda (x) (+ x captured))`, false), &Env{Vars: Vars{Symbol("captured"): NewInt(7)}, Outer: &Globalenv})
	binary, err := NewBSONFromJSON(`{"value":7,"missing":null}`)
	if err != nil {
		t.Fatal(err)
	}
	date := NewDateNanoWithZone(-123, 123456789, 7)
	value := NewSlice([]Scmer{cause, callable, binary, date, NewDate(0)})
	quoted := NewSlice([]Scmer{NewSymbol("quote"), value})
	encoded := SerializeToString(quoted, &Globalenv)
	restored := Eval(Read(t.Name(), encoded, true), &Globalenv).Slice()
	actual, ok := restored[0].Any().(*CardinalityFailure)
	if len(restored) != 5 || !ok || actual == cause.Any().(*CardinalityFailure) || actual.Error() != "quoted cause" || Apply(restored[1], NewInt(4)).Int() != 11 ||
		!restored[2].IsBSON() || !bsonBytesEqual(restored[2], binary) || !restored[3].IsDate() || nativeDateSeconds(restored[3]) != -123 ||
		restored[3].DateNanosecond() != date.DateNanosecond() || restored[3].DateZone() != date.DateZone() || !restored[4].IsDate() || nativeDateSeconds(restored[4]) != 0 {
		t.Fatal("quoted runtime data restored constructor syntax or changed a value", encoded)
	}
}

func TestKernelPureQuotedSourceKeepsBytesAndDoesNotResolveCapabilities(t *testing.T) {
	for _, source := range []string{
		`(quote (literal cluster_object "uri" "owner" "inc" "token" "type" "view"))`,
		`(quote ("native-table-v1" "inc" "uuid" "before"))`,
		`(quote ("native-table-v2" "inc" "uuid" "physical"))`,
		`(quote (nil true false 7 3.5 "text" symbol (nested 2)))`,
	} {
		expression := Read(t.Name(), source, false)
		encoded := SerializeToString(expression, &Globalenv)
		if encoded != source || !astStructuralEqual(Eval(Read(t.Name(), encoded, false), &Globalenv), expression.Slice()[1]) {
			t.Fatal("pure quoted syntax changed bytes or executed a literal capability constructor", source, encoded)
		}
	}
}

func TestKernelQuotedUnknownRuntimePayloadStillHasNoSerializationAuthority(t *testing.T) {
	opaque := NewAny(make(chan int))
	literal := NewSlice([]Scmer{NewSymbol("quote"), opaque})
	callback := NewProcStruct(Proc{Params: NewSlice(nil), Body: literal, En: &Globalenv})
	if _, err := MarshalProcedure(callback); err == nil {
		t.Fatal("quote constructor support granted serialization to an unknown runtime resource")
	}
}
