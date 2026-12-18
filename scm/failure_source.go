/* Copyright (C) 2026 Carl-Philip Hänsch
SPDX-License-Identifier: GPL-3.0-or-later */

package scm

import "fmt"

// Source decoration retains the original diagnostic datum as well as the
// native error chain. Formatting alone must not turn a typed failure into text.
type sourceFailure struct {
	cause  any
	source string
	line   int
	col    int
}

func (failure *sourceFailure) Error() string {
	return fmt.Sprintf("%s\nin %s:%d:%d", fmt.Sprint(failure.cause), failure.source, failure.line, failure.col)
}

func (failure *sourceFailure) OriginalFailure() any { return failure.cause }
func (failure *sourceFailure) Unwrap() error {
	cause, _ := failure.cause.(error)
	return cause
}
