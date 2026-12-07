/*
Copyright (C) 2023-2026  Carl-Philip Hänsch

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
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestNativeNumericFormattingValues(t *testing.T) {
	tests := []struct {
		name      string
		fn        func(...Scmer) Scmer
		value     Scmer
		precision int64
		want      string
	}{
		{"integer-above-binary64-fixed", numericFormatFixed, NewInt(9007199254740993), 2, "9007199254740993.00"},
		{"maximum-integer-fixed", numericFormatFixed, NewInt(math.MaxInt64), 0, "9223372036854775807"},
		{"minimum-integer-fixed", numericFormatFixed, NewInt(math.MinInt64), 2, "-9223372036854775808.00"},
		{"large-integer-general", numericFormatGeneral, NewInt(9007199254740993), 17, "9007199254740993"},
		{"minimum-integer-general", numericFormatGeneral, NewInt(math.MinInt64), 19, "-9223372036854775808"},
		{"exact-integer-shortest", numericFormatGeneral, NewInt(1 << 60), -1, "1152921504606846976"},
		{"binary64-shortest", numericFormatGeneral, NewFloat(1 << 60), -1, "1.152921504606847e+18"},
		{"integer-significant-rounding", numericFormatGeneral, NewInt(20240101), 6, "2.02401e+07"},
		{"integer-half-even", numericFormatGeneral, NewInt(25), 1, "2e+01"},
		{"integer-half-even-up", numericFormatGeneral, NewInt(35), 1, "4e+01"},
		{"fractional-fixed", numericFormatFixed, NewFloat(0.57), 2, "0.57"},
		{"large-float-fixed", numericFormatFixed, NewFloat(1e20), 0, "100000000000000000000"},
		{"negative-zero-fixed", numericFormatFixed, NewFloat(math.Copysign(0, -1)), 2, "-0.00"},
		{"negative-zero-general", numericFormatGeneral, NewFloat(math.Copysign(0, -1)), -1, "-0"},
		{"nan-fixed", numericFormatFixed, NewFloat(math.Float64frombits(0x7ff8000000000035)), 2, "NaN"},
		{"nan-general", numericFormatGeneral, NewFloat(math.Float64frombits(0x7ff8000000000035)), -1, "NaN"},
		{"positive-infinity", numericFormatGeneral, NewFloat(math.Inf(1)), 6, "+Inf"},
		{"negative-infinity", numericFormatFixed, NewFloat(math.Inf(-1)), 3, "-Inf"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.value
			got := tt.fn(tt.value, NewInt(tt.precision))
			if !got.IsString() || String(got) != tt.want {
				t.Fatalf("got %q, want %q", String(got), tt.want)
			}
			if tt.value.IsFloat() && math.Float64bits(tt.value.Float()) != math.Float64bits(before.Float()) {
				t.Fatal("formatting changed the source floating-point bits")
			}
			if tt.value.IsInt() && tt.value.Int() != before.Int() {
				t.Fatal("formatting changed the source integer")
			}
		})
	}
}

func TestNativeNumericFormattingRejectsCoercion(t *testing.T) {
	tests := []struct {
		name string
		fn   func(...Scmer) Scmer
		args []Scmer
		want string
	}{
		{"missing-argument", numericFormatFixed, []Scmer{NewInt(1)}, "expects exactly two arguments"},
		{"extra-argument", numericFormatGeneral, []Scmer{NewInt(1), NewInt(2), NewInt(3)}, "expects exactly two arguments"},
		{"nil-is-not-zero", numericFormatFixed, []Scmer{NewNil(), NewInt(2)}, "value must be a native number"},
		{"boolean-is-not-one", numericFormatGeneral, []Scmer{NewBool(true), NewInt(2)}, "value must be a native number"},
		{"numeric-text-is-not-number", numericFormatFixed, []Scmer{NewString("12.5"), NewInt(2)}, "value must be a native number"},
		{"opaque-is-not-number", numericFormatFixed, []Scmer{NewAny(12), NewInt(2)}, "value must be a native number"},
		{"list-is-not-number", numericFormatGeneral, []Scmer{NewSlice([]Scmer{NewInt(1)}), NewInt(2)}, "value must be a native number"},
		{"fractional-precision", numericFormatFixed, []Scmer{NewInt(1), NewFloat(2.5)}, "precision must be a native integer"},
		{"integral-float-precision", numericFormatGeneral, []Scmer{NewInt(1), NewFloat(2)}, "precision must be a native integer"},
		{"text-precision", numericFormatFixed, []Scmer{NewInt(1), NewString("2")}, "precision must be a native integer"},
		{"nil-precision", numericFormatGeneral, []Scmer{NewInt(1), NewNil()}, "precision must be a native integer"},
		{"negative-fixed", numericFormatFixed, []Scmer{NewInt(1), NewInt(-1)}, "precision must be nonnegative"},
		{"zero-general", numericFormatGeneral, []Scmer{NewInt(1), NewInt(0)}, "precision must be positive or -1"},
		{"negative-general", numericFormatGeneral, []Scmer{NewInt(1), NewInt(-2)}, "precision must be positive or -1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				recovered := recover()
				if recovered == nil || !strings.Contains(fmt.Sprint(recovered), tt.want) {
					t.Fatalf("panic %v, want containing %q", recovered, tt.want)
				}
			}()
			tt.fn(tt.args...)
		})
	}
}

func TestNativeNumericFormattingDeclarationAndOptimizer(t *testing.T) {
	for _, name := range []string{"format_fixed", "format_general"} {
		declaration := declarations[name]
		if declaration == nil || declaration.Type == nil || len(declaration.Type.Params) != 2 || !declaration.Type.Const {
			t.Fatalf("missing two-operand constant declaration for %s", name)
		}
		expression := NewSlice([]Scmer{NewSymbol("lambda"), NewSlice([]Scmer{NewSymbol("value"), NewSymbol("precision")}),
			NewSlice([]Scmer{NewSymbol(name), NewSymbol("value"), NewSymbol("precision")})})
		optimized := Eval(Optimize(expression, &Globalenv, nil), &Globalenv)
		precision := int64(2)
		want := "9007199254740993.00"
		if name == "format_general" {
			precision = 17
			want = "9007199254740993"
		}
		for _, fn := range []Scmer{Globalenv.Vars[Symbol(name)], optimized} {
			got := Apply(fn, NewInt(9007199254740993), NewInt(precision))
			if !got.IsString() || String(got) != want {
				t.Fatalf("%s dispatch returned %q, want %q", name, String(got), want)
			}
		}
	}
}

func TestNativeNumericFormattingSourceLocationsAreTransparent(t *testing.T) {
	value := NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 1, value: NewInt(9007199254740993)})
	precision := NewSourceInfo(SourceInfo{source: t.Name(), line: 1, col: 2, value: NewInt(2)})
	if got := numericFormatFixed(value, precision); String(got) != "9007199254740993.00" {
		t.Fatalf("source-wrapped arguments produced %q", String(got))
	}
	if value.SourceInfo().wasInterpreted() || precision.SourceInfo().wasInterpreted() {
		t.Fatal("inspecting argument representation must not mark source execution")
	}
}
