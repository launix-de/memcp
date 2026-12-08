/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package storage

import "math"
import "unsafe"
import "testing"
import "github.com/launix-de/memcp/scm"

func TestUpdateScalarIdentityRetainsAssignedValues(t *testing.T) {
	cases := []struct {
		name          string
		before, after scm.Scmer
		same          bool
	}{
		{"integer-to-formatted-text", scm.NewInt(3), scm.NewString("03"), false},
		{"zero-to-empty-text", scm.NewInt(0), scm.NewString(""), false},
		{"Boolean-to-integer", scm.NewBool(true), scm.NewInt(1), false},
		{"NULL-to-zero", scm.NewNil(), scm.NewInt(0), false},
		{"NULL-to-false", scm.NewNil(), scm.NewBool(false), false},
		{"NULL-to-NULL", scm.NewNil(), scm.NewNil(), true},
		{"integer-retains-full-precision", scm.NewInt(9007199254740993), scm.NewFloat(9007199254740992), false},
		{"integer-to-floating", scm.NewInt(1), scm.NewFloat(1), false},
		{"same-integer", scm.NewInt(9007199254740993), scm.NewInt(9007199254740993), true},
		{"byte-distinct-text", scm.NewString("A"), scm.NewString("a"), false},
		{"same-text", scm.NewString("03"), scm.NewString("03"), true},
		{"signed-floating-zero", scm.NewFloat(0), scm.NewFloat(math.Copysign(0, -1)), false},
		{"same-floating-value", scm.NewFloat(12.5), scm.NewFloat(12.5), true},
		{"same-NaN-payload", scm.NewFloat(math.Float64frombits(0x7ff8000000000001)), scm.NewFloat(math.Float64frombits(0x7ff8000000000001)), true},
		{"different-NaN-payload", scm.NewFloat(math.Float64frombits(0x7ff8000000000001)), scm.NewFloat(math.Float64frombits(0x7ff8000000000002)), false},
		{"date-zone", scm.NewDateNanoWithZone(100, 123, 1), scm.NewDateNanoWithZone(100, 123, 2), false},
		{"date-fraction", scm.NewDateNanoWithZone(100, 123, 1), scm.NewDateNanoWithZone(100, 124, 1), false},
		{"same-date", scm.NewDateNanoWithZone(100, 123, 1), scm.NewDateNanoWithZone(100, 123, 1), true},
		{"compressed-and-plain-text", scm.NewCString(unsafe.StringData("03"), 0, 0, 2), scm.NewString("03"), true},
		{"compressed-and-plain-different-text", scm.NewCString(unsafe.StringData("03"), 0, 0, 2), scm.NewString("3"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sameUpdateValue(c.before, c.after); got != c.same {
				t.Fatalf("forward native identity=%v, want %v", got, c.same)
			}
			if got := sameUpdateValue(c.after, c.before); got != c.same {
				t.Fatalf("reverse native identity=%v, want %v", got, c.same)
			}
		})
	}
}
