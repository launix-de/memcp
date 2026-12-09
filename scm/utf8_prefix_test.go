/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "strings"
import "testing"

func TestUTF8PrefixScalarBoundaries(t *testing.T) {
	expected := []string{"", "A", "A", "Aä", "Aä", "Aä", "Aä", "Aä🙂", "Aä🙂Z", "Aä🙂Z"}
	for budget, want := range expected {
		if got := utf8Prefix("Aä🙂Z", budget); got != want {
			t.Fatalf("budget %d: got %q, want %q", budget, got, want)
		}
	}
	if got := utf8Prefix(strings.Repeat("α", 40), 63); got != strings.Repeat("α", 31) {
		t.Fatalf("byte budget split or exceeded: %q", got)
	}
}

func TestUTF8PrefixPreservesBytes(t *testing.T) {
	for _, item := range []struct {
		text   string
		budget int
		want   string
	}{
		{"A\x00B", 2, "A\x00"},
		{"e\u0301", 1, "e"},
		{"e\u0301", 2, "e"},
		{"e\u0301", 3, "e\u0301"},
		{"", 0, ""},
		{"", 100, ""},
	} {
		if got := utf8Prefix(item.text, item.budget); got != item.want {
			t.Fatalf("%q budget %d: got %q, want %q", item.text, item.budget, got, item.want)
		}
	}
}

func TestUTF8PrefixRejectsInvalidInput(t *testing.T) {
	for _, item := range []struct {
		text   string
		budget int
	}{
		{"valid", -1}, {"\xff", 0}, {"\xe2\x82", 10}, {"a\xed\xa0\x80", 1},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("accepted malformed prefix input %q budget %d", item.text, item.budget)
				}
			}()
			utf8Prefix(item.text, item.budget)
		}()
	}
}
