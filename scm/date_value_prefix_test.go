// Copyright (C) 2026 Carl-Philip Haensch
// SPDX-License-Identifier: GPL-3.0-or-later
package scm

import "time"
import "testing"
import "strings"

// Keep the pre-admission parser as a differential oracle. In particular this
// catches a future allowed layout which no longer starts with a numeric year.
func dateValueBeforePrefixAdmission(text string) (Scmer, bool) {
	if isMySQLZeroDate(text) {
		return NewDate(mysqlZeroDateUnix), true
	}
	if clock := strings.LastIndexByte(text, ':'); clock >= 0 {
		if dot := strings.IndexByte(text[clock:], '.'); dot >= 0 && len(text[clock+dot+1:]) > 9 {
			return NewNil(), false
		}
	}
	for _, layout := range allowedDateFormats {
		if value, err := time.Parse(layout, text); err == nil {
			return NewDateNanoWithZone(value.Unix(), value.Nanosecond(), 0), true
		}
	}
	return NewNil(), false
}

func assertDateValueBeforeAdmission(t *testing.T, text string) {
	t.Helper()
	actual, ok := ParseDateValue(text)
	want, accepted := dateValueBeforePrefixAdmission(text)
	if ok != accepted || ok && (actual.Int() != want.Int() || actual.DateNanosecond() != want.DateNanosecond() || actual.DateZone() != want.DateZone()) {
		t.Fatalf("native date domain changed for %q: accepted %t, want %t; actual %v, want %v", text, ok, accepted, actual, want)
	}
}

func TestNativeDateValuePrefixKeepsEveryAllowedLayout(t *testing.T) {
	for _, year := range []int{1969, 2000, 2024, 2068} {
		value := time.Date(year, time.February, 29, 12, 34, 56, 123456000, time.UTC)
		for _, layout := range allowedDateFormats {
			text := value.Format(layout)
			want, err := time.Parse(layout, text)
			if err != nil {
				t.Fatalf("actual allowed layout cannot read its own value: %q: %v", layout, err)
			}
			actual, ok := ParseDateValue(text)
			if !ok || actual.Int() != want.Unix() || actual.DateNanosecond() != want.Nanosecond() {
				t.Fatalf("allowed layout %q rejected or changed %q", layout, text)
			}
			assertDateValueBeforeAdmission(t, text)
		}
	}
}

func TestNativeDateValuePrefixKeepsSignedShortYears(t *testing.T) {
	for text, year := range map[string]int{
		"+0-01-02": 2000, "-0-01-02": 2000,
		"+1-01-02": 2001, "-1-01-02": 1999,
		"+9-01-02": 2009, "-9-01-02": 1991,
	} {
		actual, ok := ParseDateValue(text)
		want := time.Date(year, time.January, 2, 0, 0, 0, 0, time.UTC).Unix()
		if !ok || actual.Int() != want || actual.DateNanosecond() != 0 {
			t.Fatalf("historical signed year %q changed: %v, accepted %t", text, actual, ok)
		}
		assertDateValueBeforeAdmission(t, text)
	}
}

func TestNativeDateValuePrefixKeepsZerosFractionsAndRejections(t *testing.T) {
	for _, text := range []string{
		"0000-00-00", "0000-00-00 00:00:00", "0000-00-00 00:00:00.000000000000",
		"2024-02-29 12:34:56.123456789", "2024-02-29 12:34:56.1234567890",
		"", "false", "table_name", "get_column", "(lambda (x) x)",
		" 2024-02-29", "\t2024-02-29", "\n2024-02-29", "\u00a02024-02-29",
		"２０２４-02-29", "Jan 2 2024", "+2024-02-29", "2024-02-29 ", "2023-02-29",
	} {
		assertDateValueBeforeAdmission(t, text)
	}
	for b := 0; b < 256; b++ {
		assertDateValueBeforeAdmission(t, string([]byte{byte(b)})+"1-01-02")
	}
}

func TestStructuralCatalogKeepsDateTextAndSignedYearEquality(t *testing.T) {
	for _, text := range []string{"2024-02-29 12:34:56", "+1-01-02", "-1-01-02", "0000-00-00"} {
		date, ok := ParseDateValue(text)
		if !ok {
			t.Fatalf("positive native date fixture rejected: %q", text)
		}
		for _, collisions := range []bool{false, true} {
			catalog := &structuralCatalog{forceCollision: collisions}
			for i := int64(0); i < 8; i++ {
				catalog.set(NewSlice([]Scmer{NewSymbol("other"), NewInt(i)}), NewInt(i))
			}
			key := NewSlice([]Scmer{NewSymbol("date-key"), date})
			catalog.set(key, NewInt(91))
			lookup := frozenStructuralLookup(catalog.snapshot(), collisions, false).Func()
			if got := lookup(NewSlice([]Scmer{NewSymbol("date-key"), NewString(text)})); got.Int() != 91 {
				t.Fatalf("native date text binding %q lost through hashed catalog, collision=%t: %v", text, collisions, got)
			}
			if got := lookup(NewSlice([]Scmer{NewSymbol("date-key"), NewString("table_name")})); !got.IsNil() {
				t.Fatalf("non-date identifier matched date binding: %v", got)
			}
		}
	}
}
