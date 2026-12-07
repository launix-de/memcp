/*
	Copyright (C) 2026 Carl-Philip Hänsch

SPDX-License-Identifier: GPL-3.0-or-later
*/
package storage

import (
	"math"
	"testing"

	"github.com/launix-de/memcp/scm"
)

func TestScaleZeroColumnPreservesAlreadyIntegralValues(t *testing.T) {
	for _, typ := range []string{"DECIMAL", "NUMERIC"} {
		c := &column{Name: "value", Typ: typ, Typdimensions: []int{19, 0}, AllowNull: true}
		c.UpdateSanitizer()
		for _, value := range []int64{math.MinInt64, -9007199254740995, -9007199254740993, -1, 0, 1, 9007199254740993, 9007199254740995, math.MaxInt64} {
			input := scm.NewInt(value)
			got := c.sanitizer(input)
			if !got.IsInt() || got.Int() != value {
				t.Fatalf("%s normalized integer %d to %v", typ, value, got)
			}
			if input.Int() != value {
				t.Fatal("normalization changed its input")
			}
		}
		if !c.sanitizer(scm.NewNil()).IsNil() {
			t.Fatalf("%s lost its nullable contract", typ)
		}
	}
}

func TestScaleZeroColumnRetainsOtherNormalizationContracts(t *testing.T) {
	for _, typ := range []string{"DECIMAL", "NUMERIC"} {
		c := &column{Name: "value", Typ: typ, Typdimensions: []int{19, 0}, AllowNull: true}
		c.UpdateSanitizer()
		for _, sample := range []struct {
			input scm.Scmer
			want  int64
		}{
			{scm.NewFloat(2.5), 3}, {scm.NewFloat(-2.5), -3},
			{scm.NewString("2.5"), 3}, {scm.NewString("-2.5"), -3},
		} {
			got := c.sanitizer(sample.input)
			if !got.IsInt() || got.Int() != sample.want {
				t.Fatalf("%s changed existing normalization of %v: %v", typ, sample.input, got)
			}
		}
		c.Typdimensions = []int{19, 2}
		c.UpdateSanitizer()
		if got := c.sanitizer(scm.NewFloat(1.235)); !got.IsFloat() || got.Float() != 1.24 {
			t.Fatalf("%s changed positive-scale normalization: %v", typ, got)
		}
		c.Typdimensions = nil
		c.UpdateSanitizer()
		if got := c.sanitizer(scm.NewInt(3)); !got.IsFloat() || got.Float() != 3 {
			t.Fatalf("%s inferred scale zero from an integer value: %v", typ, got)
		}
	}
}
