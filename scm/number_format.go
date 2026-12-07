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
	"math/big"
	"strconv"
	"strings"
)

// numericFormatArguments accepts native numeric values, not coercible text,
// booleans or missing values. Callers select conversion and precision before
// calling; the formatter has no knowledge of a frontend's datatype rules.
func numericFormatArguments(name string, args []Scmer) (Scmer, int) {
	if len(args) != 2 {
		panic(name + " expects exactly two arguments")
	}
	value := args[0].WithoutSourceInfo()
	precision := args[1].WithoutSourceInfo()
	if !value.IsInt() && !value.IsFloat() {
		panic(name + " value must be a native number")
	}
	if !precision.IsInt() {
		panic(name + " precision must be a native integer")
	}
	p := precision.Int()
	if int64(int(p)) != p {
		panic(name + " precision is outside the native integer range")
	}
	return value, int(p)
}

func numericFormatFixed(args ...Scmer) Scmer {
	value, precision := numericFormatArguments("format_fixed", args)
	if precision < 0 {
		panic("format_fixed precision must be nonnegative")
	}
	if value.IsInt() {
		text := strconv.FormatInt(value.Int(), 10)
		if precision != 0 {
			text += "." + strings.Repeat("0", precision)
		}
		return NewString(text)
	}
	return NewString(strconv.FormatFloat(value.Float(), 'f', precision, 64))
}

func numericFormatGeneral(args ...Scmer) Scmer {
	value, precision := numericFormatArguments("format_general", args)
	if precision < 1 && precision != -1 {
		panic("format_general precision must be positive or -1")
	}
	if value.IsInt() {
		// The exact decimal integer is already a lossless representation. Explicit
		// significant precision uses the standard multiprecision formatter without
		// an intermediate binary64 conversion. SetInt64 on a zero Float has 64-bit
		// precision, enough for every native signed integer.
		if precision == -1 {
			return NewString(strconv.FormatInt(value.Int(), 10))
		}
		return NewString(new(big.Float).SetInt64(value.Int()).Text('g', precision))
	}
	return NewString(strconv.FormatFloat(value.Float(), 'g', precision, 64))
}

func initNumericFormatting() {
	Declare(&Globalenv, &Declaration{
		Name: "format_fixed",
		Fn:   numericFormatFixed,
		Type: &TypeDescriptor{Kind: "func", Description: "formats a native number in fixed notation; native integers remain exact and precision counts fractional decimal digits",
			Params: []*TypeDescriptor{{Kind: "number", Label: "value"}, {Kind: "int", Label: "precision", Description: "nonnegative fractional digit count"}},
			Return: &TypeDescriptor{Kind: "string"}, Const: true,
			JITEmit: func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
				ctx.Coverage.NativeCalls++
				return jitEmitGeneratedCallBoundary(ctx, declarations["format_fixed"], sourceArgs, args, result)
			},
			JITVirtualArgs: true, JITInlineCost: 65535,
		},
	})
	Declare(&Globalenv, &Declaration{
		Name: "format_general",
		Fn:   numericFormatGeneral,
		Type: &TypeDescriptor{Kind: "func", Description: "formats a native number with significant decimal digits; precision -1 returns exact integer text or shortest binary64 round-trip text",
			Params: []*TypeDescriptor{{Kind: "number", Label: "value"}, {Kind: "int", Label: "precision", Description: "positive significant digit count or -1"}},
			Return: &TypeDescriptor{Kind: "string"}, Const: true,
			JITEmit: func(ctx *JITContext, sourceArgs []Scmer, args []JITValueDesc, result JITValueDesc) JITValueDesc {
				ctx.Coverage.NativeCalls++
				return jitEmitGeneratedCallBoundary(ctx, declarations["format_general"], sourceArgs, args, result)
			},
			JITVirtualArgs: true, JITInlineCost: 65535,
		},
	})
}
