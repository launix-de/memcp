/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "testing"

func TestLikeSuffixValidUTF8Domain(t *testing.T) {
	like := Globalenv.Vars[Symbol("strlike")]
	for _, text := range []string{"\x80 ", "\x81 ", "A\xff ", "\xf0\x9f "} {
		pool, offsets := BuildStringConcatBuffer([]string{text})
		for _, input := range []Scmer{NewString(text), NewBufferString(pool, offsets[0])} {
			t.Run("invalid-input", func(t *testing.T) {
				defer func() {
					if r := recover(); r != "LIKE suffix mode requires valid UTF-8 text" {
						t.Fatalf("invalid input did not fail with fixed contract: %v", r)
					}
				}()
				Apply(like, input, NewString("%"), NewString("bin"), NewString("\\"), NewBool(true))
			})
		}
	}
	for _, fields := range [][2]string{{"\x80", "\\"}, {"A", "\x81"}} {
		t.Run("invalid-pattern-or-escape", func(t *testing.T) {
			defer func() {
				if r := recover(); r != "LIKE suffix mode requires valid UTF-8 text" {
					t.Fatalf("invalid pattern/escape did not fail with fixed contract: %v", r)
				}
			}()
			Apply(like, NewString("A"), NewString(fields[0]), NewString("bin"), NewString(fields[1]), NewBool(true))
		})
	}
	// Both omitted and explicit false preserve the original exact-byte path.
	for _, args := range [][]Scmer{
		{NewString("\x80 "), NewString("\x81"), NewString("bin"), NewString("\\")},
		{NewString("\x80 "), NewString("\x81"), NewString("bin"), NewString("\\"), NewBool(false)},
	} {
		if got := Apply(like, args...); !Equal(got, NewBool(false)) {
			t.Fatalf("old invalid-byte exact comparison changed: %v", got)
		}
	}
	for _, text := range []string{"\ufffd", "日本語", "\U0001f600"} {
		pool, offsets := BuildStringConcatBuffer([]string{text + "  "})
		for _, input := range []Scmer{NewString(text + "  "), NewBufferString(pool, offsets[0])} {
			if got := Apply(like, input, NewString(text), NewString("bin"), NewString("\\"), NewBool(true)); !Equal(got, NewBool(true)) {
				t.Fatalf("valid UTF-8 text was rejected: %v", got)
			}
		}
	}
	if got := Apply(like, NewNil(), NewString("\x80"), NewString("bin"), NewString("\\"), NewBool(true)); !got.IsNil() {
		t.Fatalf("NULL contract was evaluated after text validation: %v", got)
	}
}
