/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

// Project the explicit original diagnostic datum without changing the native
// completion/authority envelope carried by catch and rethrow.
func failureOriginalValue(value Scmer) Scmer {
	for value.GetTag() == tagAny {
		carrier, ok := value.Any().(interface{ OriginalFailure() any })
		if !ok {
			break
		}
		value = FromAny(carrier.OriginalFailure())
	}
	return value
}

func initFailureValue() {
	Declare(&Globalenv, &Declaration{Name: "failure_value", Fn: func(a ...Scmer) Scmer {
		return failureOriginalValue(a[0])
	}, Type: &TypeDescriptor{Kind: "func", Const: true,
		Description: "projects a native failure's original language value for diagnostics; catch and rethrow retain the original failure owner",
		Params:      []*TypeDescriptor{{Kind: "any", Label: "failure"}}, Return: &TypeDescriptor{Kind: "any"},
		JITEmit: jitEmitExpressionMetadataCall("failure_value"),
	}})
}
