/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "reflect"

// RetainFailureAnnotations carries language metadata back to an already latched
// native cause. Only exact opaque identity proves that a later unwind describes
// that cause. Equal text or equal-looking language values convey no such proof.
// Completion, cleanup and other native envelopes are traversed, never replayed.
func RetainFailureAnnotations(original, incoming any) any {
	identities := failureIdentityOrigins(original)
	stack := explicitFailureStack(FromAny(original))
	var annotations []*annotatedFailure
	for {
		if carrier, ok := incoming.(interface{ OriginalStack() string }); ok && stack == "" {
			stack = carrier.OriginalStack()
		}
		if sameFailureOrigins(identities, incoming) {
			retained := original
			for i := len(annotations) - 1; i >= 0; i-- {
				annotation := annotations[i]
				copy := &annotatedFailure{cause: FromAny(retained), key: annotation.key, value: annotation.value}
				if stack != "" {
					retained = &annotatedStackFailure{annotatedFailure: copy, stack: stack}
				} else {
					retained = copy
				}
			}
			return retained
		}
		if value, ok := incoming.(Scmer); ok {
			if value.GetTag() != tagAny {
				return original
			}
			incoming = value.Any()
			continue
		}
		switch failure := incoming.(type) {
		case *annotatedFailure:
			annotations = append(annotations, failure)
		case *annotatedStackFailure:
			annotations = append(annotations, failure.annotatedFailure)
		}
		if carrier, ok := incoming.(interface{ OriginalFailure() any }); ok {
			incoming = carrier.OriginalFailure()
		} else if carrier, ok := incoming.(interface{ Unwrap() error }); ok {
			incoming = carrier.Unwrap()
		} else {
			return original
		}
	}
}

func sameFailureIdentity(original, incoming any) bool {
	// Annotation objects are reusable immutable decoration, not a new cause.
	// Do not unwrap them here: the caller must first collect every incoming
	// annotation in order before comparing its actual opaque root.
	switch original.(type) {
	case *annotatedFailure, *annotatedStackFailure:
		return false
	}
	switch incoming.(type) {
	case *annotatedFailure, *annotatedStackFailure:
		return false
	}
	// A source location is decoration, never a new causal identity. In
	// particular it cannot turn a textual failure into an opaque native datum.
	if decorated, ok := original.(*sourceFailure); ok {
		return sameFailureIdentity(decorated.cause, incoming)
	}
	if decorated, ok := incoming.(*sourceFailure); ok {
		return sameFailureIdentity(original, decorated.cause)
	}
	if value, ok := original.(Scmer); ok {
		if value.GetTag() == tagAny {
			return sameFailureIdentity(value.Any(), incoming)
		}
		other, ok := incoming.(Scmer)
		// A nonempty list is an existing opaque language container. Scalars,
		// including strings and the canonical empty list, have no cause identity.
		return ok && value.IsSlice() && len(value.Slice()) != 0 && value == other
	}
	if value, ok := incoming.(Scmer); ok && value.GetTag() == tagAny {
		return sameFailureIdentity(original, value.Any())
	}
	value := reflect.ValueOf(original)
	return value.IsValid() && value.Kind() == reflect.Pointer && !value.IsNil() &&
		reflect.TypeOf(incoming) == value.Type() && original == incoming
}

// Keep every actual opaque cause on the original envelope chain. A producer
// may expose a diagnostic value through OriginalFailure while still owning a
// stable pointer identity itself (for example CardinalityFailure). Diagnostic
// projection cannot erase that native identity or equate unrelated producers.
func failureIdentityOrigins(value any) []any {
	var origins []any
	for {
		origins = append(origins, value)
		if language, ok := value.(Scmer); ok && language.GetTag() == tagAny {
			value = language.Any()
		} else if carrier, ok := value.(interface{ OriginalFailure() any }); ok {
			value = carrier.OriginalFailure()
		} else if carrier, ok := value.(interface{ Unwrap() error }); ok {
			value = carrier.Unwrap()
		} else {
			return origins
		}
	}
}

func sameFailureOrigins(origins []any, incoming any) bool {
	for _, original := range origins {
		if sameFailureIdentity(original, incoming) {
			return true
		}
	}
	return false
}

// WithoutFailureAnnotations returns the cause under language annotations only.
// Native completion and cleanup envelopes must remain opaque to their caller.
func WithoutFailureAnnotations(value any) any {
	for {
		var cause Scmer
		switch annotation := value.(type) {
		case *annotatedFailure:
			cause = annotation.cause
		case *annotatedStackFailure:
			cause = annotation.cause
		default:
			return value
		}
		if cause.GetTag() != tagAny {
			return cause
		}
		value = cause.Any()
	}
}
