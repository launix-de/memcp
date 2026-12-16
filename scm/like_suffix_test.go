/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "testing"
import "encoding/base64"

func TestLikeExplicitSpaceSuffixContract(t *testing.T) {
	cases := []struct {
		value, pattern, escape string
		exact, suffix          bool
	}{
		{"A   ", "A", "\\", false, true},
		{"A   ", "A ", "\\", false, true},
		{"A", "A ", "\\", false, false},
		{"A ", "A  ", "\\", false, false},
		{"A \t", "A", "\\", false, false},
		{"A\u00a0", "A", "\\", false, false},
		{"A\x00", "A", "\\", false, false},
		{"   ", "", "\\", false, true},
		{"", " ", "\\", false, false},
		{"A   ", "A_", "\\", false, true},
		{"A", "A_", "\\", false, false},
		{"A B  ", "%A%B", "\\", false, true},
		{"A x A  ", "%A", "\\", false, true},
		{"A x B  ", "%A", "\\", false, false},
		{"A_   ", "A!_ ", "!", false, true},
		{"A_", "A!_ ", "!", false, false},
		{"A%   ", "A!%", "!", false, true},
		{"A   ", "A%", "\\", true, true},
		{"日本語  ", "_本語", "\\", false, true},
	}
	like := Globalenv.Vars[Symbol("strlike")]
	for _, tc := range cases {
		pool, offsets := BuildStringConcatBuffer([]string{tc.value, "prefix" + tc.value})
		for _, value := range []Scmer{NewString(tc.value), NewBufferString(pool, offsets[0])} {
			// Alternate the same pattern and representation through BOTH modes.
			for _, mode := range []bool{false, true, false, true} {
				want := tc.exact
				if mode {
					want = tc.suffix
				}
				got := Apply(like, value, NewString(tc.pattern), NewString("bin"), NewString(tc.escape), NewBool(mode))
				if !Equal(got, NewBool(want)) {
					t.Fatalf("LIKE %q / %q mode=%v got=%v want=%v", tc.value, tc.pattern, mode, got, want)
				}
			}
			old := Apply(like, value, NewString(tc.pattern), NewString("bin"), NewString(tc.escape))
			if !Equal(old, NewBool(tc.exact)) {
				t.Fatalf("default mode changed: %q / %q = %v", tc.value, tc.pattern, old)
			}
		}
	}
	for _, args := range [][]Scmer{
		{NewNil(), NewString("%"), NewString("bin"), NewString("\\"), NewBool(true)},
		{NewString("A"), NewNil(), NewString("bin"), NewString("\\"), NewBool(true)},
		{NewString("A"), NewString("%"), NewString("bin"), NewNil(), NewBool(true)},
		{NewString("A"), NewString("%"), NewString("bin"), NewString("\\"), NewNil()},
	} {
		if got := Apply(like, args...); !got.IsNil() {
			t.Fatalf("NULL contract changed: %v", got)
		}
	}
}

func TestJITExpressionLikeSuffixModeDoesNotChangeOldABI(t *testing.T) {
	compiled := compileJITExpressionTestProc(t,
		`(lambda (value pattern mode) (strlike value pattern "utf8mb4_general_ci" "\\" mode))`)
	for _, mode := range []bool{false, true, false, true} {
		if got := Apply(compiled, NewString("Alpha   "), NewString("alpha "), NewBool(mode)); !Equal(got, NewBool(mode)) {
			t.Fatalf("JIT mode=%v returned %v", mode, got)
		}
	}
	if got := Apply(compiled, NewString("Alpha"), NewString("alpha "), NewBool(true)); !Equal(got, NewBool(false)) {
		t.Fatalf("JIT supplied virtual pattern padding: %v", got)
	}
	if got := Apply(compiled, NewNil(), NewString("%"), NewBool(true)); !got.IsNil() {
		t.Fatalf("JIT NULL value: %v", got)
	}
}

func TestBase64LikeSuffixDoesNotInventSpaces(t *testing.T) {
	data := []byte{65}
	like := Globalenv.Vars[Symbol("strlike")]
	for _, url := range []bool{false, true} {
		for _, unpadded := range []bool{false, true} {
			encoding := base64.StdEncoding
			if url {
				encoding = base64.URLEncoding
			}
			if unpadded {
				encoding = encoding.WithPadding(base64.NoPadding)
			}
			text := encoding.EncodeToString(data)
			value := NewBString(&data[0], len(data), url, unpadded)
			if value.String() != text {
				t.Fatal("base64 fixture failed roundtrip")
			}
			for _, pattern := range []string{text, text + " ", "Q%", "%"} {
				want := StrLikeCollation(text, pattern, "bin", "\\")
				for _, mode := range []bool{false, true, false, true} {
					got := Apply(like, value, NewString(pattern), NewString("bin"), NewString("\\"), NewBool(mode))
					if !Equal(got, NewBool(want)) {
						t.Fatalf("base64 suffix mode=%v changed a nonpadded representable input", mode)
					}
				}
			}
		}
	}
}
