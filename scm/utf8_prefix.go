/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "unicode/utf8"

func utf8Prefix(text string, limit int) string {
	if limit < 0 || !utf8.ValidString(text) {
		panic("UTF-8 prefix requires valid text and a nonnegative byte limit")
	}
	if limit >= len(text) {
		return text
	}
	// The entire input is valid. Only the scalar crossing the cut can
	// be incomplete, so back up at most three continuation bytes.
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

func initUTF8Prefix() {
	Declare(&Globalenv, &Declaration{
		Name: "utf8_prefix",
		Fn: func(args ...Scmer) Scmer {
			if args[0].IsNil() || args[1].IsNil() {
				return NewNil()
			}
			return NewString(utf8Prefix(args[0].String(), ToInt(args[1])))
		},
		Type: &TypeDescriptor{Kind: "func", Description: "returns a whole-scalar UTF-8 prefix bounded by bytes",
			Params: []*TypeDescriptor{{Kind: "string", Label: "text"}, {Kind: "number", Label: "limit"}},
			Return: &TypeDescriptor{Kind: "string"}, Const: true,
			JITEmit: func(ctx *JITContext, source []Scmer, args []JITValueDesc, output JITValueDesc) JITValueDesc {
				ctx.Coverage.NativeCalls++
				return jitEmitGeneratedCallBoundary(ctx, declarations["utf8_prefix"], source, args, output)
			},
			JITVirtualArgs: true, JITInlineCost: 65535,
		},
	})
}
