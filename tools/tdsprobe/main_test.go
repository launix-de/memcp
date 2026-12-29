/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/golang-sql/civil"
)

func TestNumericExpectationsPreserveLargeIntegers(t *testing.T) {
	if !equalValue(int64(9007199254740993), json.Number("9007199254740993")) {
		t.Fatal("exact integer result was rejected")
	}
	if equalValue(float64(9007199254740993), json.Number("9007199254740993")) {
		t.Fatal("rounded floating result passed an exact integer expectation")
	}
	if equalValue("2", json.Number("2")) {
		t.Fatal("text result passed a numeric expectation")
	}
	if !equalValue(2.5, json.Number("2.50")) {
		t.Fatal("equivalent decimal result was rejected")
	}
}

func TestBinaryExpectationsRequireBytes(t *testing.T) {
	want := map[string]any{"binary_hex": "0080ff"}
	if !equalValue([]byte{0, 128, 255}, want) || equalValue("\x00\x80\xff", want) || equalValue([]byte{0, 128}, want) {
		t.Fatal("binary expectation did not preserve byte identity")
	}
	if !equalValue([]byte{}, map[string]any{"binary_hex": ""}) || equalValue(nil, map[string]any{"binary_hex": ""}) {
		t.Fatal("empty bytes were confused with NULL")
	}
}

func TestTemporalParameterUsesExplicitDriverContracts(t *testing.T) {
	for _, test := range []struct{ kind, text, want string }{
		{"date", "0001-01-01", "civil.Date"},
		{"time", "23:59:59.1234567", "civil.Time"},
		{"datetime2", "9999-12-31T23:59:59Z", "civil.DateTime"},
	} {
		value, err := temporalParameter(map[string]any{"temporal_type": test.kind, "value": test.text})
		if err != nil || reflect.TypeOf(value).String() != test.want {
			t.Fatalf("%s: %T %v", test.kind, value, err)
		}
	}
	value, err := temporalParameter(map[string]any{"temporal_type": "time", "value": "23:59:59.1234567"})
	if err != nil || value.(civil.Time).Nanosecond != 123456700 {
		t.Fatal("probe lost fractional time before transport", value, err)
	}
	for _, encoded := range []map[string]any{
		{"temporal_type": "date", "value": "2026-02-30"},
		{"temporal_type": "datetime2", "value": "not a clock"},
		{"temporal_type": "unsupported", "value": "2026-03-15"},
		{"temporal_type": "date", "value": "2026-03-15", "extra": true},
	} {
		if _, err := temporalParameter(encoded); err == nil {
			t.Fatal("invalid probe contract accepted", encoded)
		}
	}
}

func TestTemporalExpectationsRequireTypedCalendarValues(t *testing.T) {
	for _, test := range []struct{ kind, text string }{
		{"date", "0001-01-01"},
		{"date", "1969-12-31"},
		{"time", "23:59:59"},
		{"datetime", "1753-01-01T00:00:00Z"},
		{"datetime2", "9999-12-31T23:59:59Z"},
		{"smalldatetime", "1900-01-01T00:00:00Z"},
	} {
		layout := time.RFC3339Nano
		if test.kind == "date" {
			layout = "2006-01-02"
		} else if test.kind == "time" {
			layout = "15:04:05.999999999"
		}
		value, err := time.Parse(layout, test.text)
		want := map[string]any{"temporal_type": test.kind, "value": test.text}
		if err != nil || !equalValue(value, want) || equalValue(test.text, want) || equalValue(nil, want) || equalValue(value.Add(time.Second), want) {
			t.Fatalf("typed temporal expectation %v accepted a wrong carrier/value", want)
		}
	}
	if equalValue(time.Time{}, map[string]any{"temporal_type": "unknown", "value": "0001-01-01"}) || equalValue(time.Time{}, map[string]any{"temporal_type": "date", "value": "invalid"}) {
		t.Fatal("invalid temporal expectation accepted")
	}
}

func TestOrdinalResultsRequireEveryValueInOrder(t *testing.T) {
	actual := [][]any{{int64(1), nil, int64(2)}}
	one, two := json.Number("1"), json.Number("2")
	if err := checkResultRowValues(actual, [][]any{{one, nil, two}}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][][]any{
		"omitted first column": {{nil, two}},
		"swapped":              {{two, nil, one}},
		"null replaced":        {{one, one, two}},
		"missing row":          {},
		"extra row":            {{one, nil, two}, {one, nil, two}},
	} {
		if checkResultRowValues(actual, want) == nil {
			t.Errorf("accepted %s", name)
		}
	}
}

func TestEarlyErrorCannotSatisfyUnobservedTokens(t *testing.T) {
	failure := errors.New("conversion failed")
	want := expectation{Error: true, Contains: []string{"conversion failed"}}
	if err := checkEarlyError(want, failure); err != nil {
		t.Fatal(err)
	}
	for _, partial := range []expectation{
		{Messages: []map[string]any{}},
		{ResultSets: []resultSetExpectation{}},
		{RowValues: [][]any{}},
	} {
		partial.Error = true
		partial.Contains = want.Contains
		if err := checkEarlyError(partial, failure); !errors.Is(err, failure) {
			t.Errorf("missing early driver failure for %+v: %v", partial, err)
		}
	}
}

func TestDecimalResultUsesWireTypeAndExactDigits(t *testing.T) {
	const text = "9007199254740993.1250"
	exact := json.Number("9007199254740993.125")
	if !equalValue(decimalWireValue(text), exact) || !equalValue(decimalWireValue(text), text) {
		t.Fatal("lost numeric value or original scale")
	}
	if equalValue(decimalWireValue(text), json.Number("9007199254740993.1251")) {
		t.Fatal("accepted a different fractional part")
	}
	if equalValue([]byte(text), exact) || equalValue(text, exact) {
		t.Fatal("accepted a numeric assertion without numeric metadata")
	}
}
