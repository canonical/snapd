// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018-2026 Canonical Ltd
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License version 3 as
 * published by the Free Software Foundation.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 *
 */

package strutil

import (
	"bytes"
	"fmt"
	"strings"
)

const maxMultiErrorLevels = 8

func depthLimitSentence() string {
	return fmt.Sprintf("cannot display errors beyond %d levels", maxMultiErrorLevels)
}

// isNilError reports whether err is an interface nil or a nil *MultiError.
// Other typed nils are kept, as in errors.Join.
func isNilError(err error) bool {
	if err == nil {
		return true
	}
	me, ok := err.(*MultiError)
	return ok && me == nil
}

// MultiError collects multiple errors that affected an operation.
// A nested MultiError renders under its parent. The text is for
// display. The children are unwrapped for errors.Is and errors.As.
type MultiError struct {
	// header is the text of this parent error. The child errors are in errs.
	header string
	errs   []error
}

// NewMultiError returns a MultiError whose header is the text of this
// parent error. A child may itself be a MultiError and is rendered one
// level under this parent error.
// Nil entries are discarded. NewMultiError returns nil if every entry is nil.
func NewMultiError(header string, errs []error) error {
	var kept []error
	for _, err := range errs {
		if !isNilError(err) {
			kept = append(kept, err)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return &MultiError{header: header, errs: kept}
}

// Error formats the error string.
func (me *MultiError) Error() string {
	if me == nil {
		return ""
	}
	return me.nestedError(1)
}

// Unwrap returns the child errors so they can be inspected with
// [errors.Is] and [errors.As].
func (me *MultiError) Unwrap() []error {
	if me == nil {
		return nil
	}
	return me.errs
}

// nestedError formats me and any nested MultiError values.
func (me *MultiError) nestedError(level int) string {
	if me == nil {
		return ""
	}
	// Error starts at level 1 and does not descend past max. This branch
	// is the backstop so a deeper call cannot walk errs without a limit.
	if level > maxMultiErrorLevels {
		return depthLimitSentence()
	}
	indent := strings.Repeat(" ", level-1)
	buf := bytes.NewBufferString(fmt.Sprintf("%s:\n", me.header))
	if level == maxMultiErrorLevels {
		fmt.Fprintf(buf, "%s- %s", indent, depthLimitSentence())
		return buf.String()
	}

	first := true
	for _, err := range me.errs {
		if isNilError(err) {
			continue
		}
		if !first {
			buf.WriteByte('\n')
		}
		first = false
		switch v := err.(type) {
		case *MultiError:
			// Only a *MultiError is nested and counted as a level.
			fmt.Fprintf(buf, "%s- %s", indent, v.nestedError(level+1))
		default:
			// A %w wrap or any other error is one %v bullet.
			fmt.Fprintf(buf, "%s- %v", indent, err)
		}
	}
	return buf.String()
}
