/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import (
	"strings"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestCStringLikeExplicitSpaceSuffix(t *testing.T) {
	like := scm.Globalenv.Vars[scm.Symbol("strlike")]
	for _, format := range []StringFormat{1, 9, 13, 16} {
		for off := 0; off < 2; off++ {
			letter := "1"
			// Assert representation validity BEFORE invoking the matcher.
			for _, char := range letter + "   " {
				if !strings.ContainsRune(scm.CStringAlphabet(uint8(format)), char) {
					t.Fatalf("fixture character is absent from format %v", format)
				}
			}
			value := comparisonCString(letter+"   ", format, off)
			if value.String() != letter+"   " {
				t.Fatal("space-capable compressed fixture failed roundtrip")
			}
			for _, mode := range []bool{false, true, false, true} {
				got := scm.Apply(like, value, scm.NewString(letter+" "), scm.NewString("bin"), scm.NewString("\\"), scm.NewBool(mode))
				if !scm.Equal(got, scm.NewBool(mode)) {
					t.Fatalf("format=%v off=%d mode=%v got=%v", format, off, mode, got)
				}
			}
			short := comparisonCString(letter, format, off)
			if got := scm.Apply(like, short, scm.NewString(letter+" "), scm.NewString("bin"), scm.NewString("\\"), scm.NewBool(true)); !scm.Equal(got, scm.NewBool(false)) {
				t.Fatalf("format=%v off=%d virtual padding: %v", format, off, got)
			}
		}
	}
}

func TestCStringHexLikeSuffixRequiresActualInput(t *testing.T) {
	like := scm.Globalenv.Vars[scm.Symbol("strlike")]
	for _, format := range []StringFormat{2, 3, 11, 12} {
		for off := 0; off < 2; off++ {
			value := comparisonCString("10", format, off)
			if value.String() != "10" {
				t.Fatal("hex fixture failed roundtrip")
			}
			for _, mode := range []bool{false, true, false, true} {
				if got := scm.Apply(like, value, scm.NewString("1_"), scm.NewString("bin"), scm.NewString("\\"), scm.NewBool(mode)); !scm.Equal(got, scm.NewBool(true)) {
					t.Fatalf("representable hex wildcard failed: format=%v mode=%v", format, mode)
				}
				if got := scm.Apply(like, value, scm.NewString("10 "), scm.NewString("bin"), scm.NewString("\\"), scm.NewBool(mode)); !scm.Equal(got, scm.NewBool(false)) {
					t.Fatalf("hex mode=%v supplied virtual SPACE", mode)
				}
			}
		}
	}
}
