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

// MultiError collects multiple errors that affected an operation.
// A nested MultiError renders under its parent. The text is for
// display. The entries are not unwrapped.
type MultiError struct {
	header string
	errs   []error
}

// NewMultiError returns a MultiError initialized with the header that
// explains what operation potentially went wrong. A MultiError can be
// nested and will render correctly in these cases.
func NewMultiError(header string, errs []error) error {
	return &MultiError{header: header, errs: errs}
}

// Error formats the error string.
func (me *MultiError) Error() string {
	return me.nestedError(0)
}

// nestedError formats me and any nested MultiError values.
func (me *MultiError) nestedError(level int) string {
	indent := strings.Repeat(" ", level)
	buf := bytes.NewBufferString(fmt.Sprintf("%s:\n", me.header))
	if level > 8 {
		return "circular or too deep error nesting (max 8)?!"
	}
	for i, err := range me.errs {
		switch v := err.(type) {
		case *MultiError:
			fmt.Fprintf(buf, "%s- %v", indent, v.nestedError(level+1))
		default:
			fmt.Fprintf(buf, "%s- %v", indent, err)
		}
		if i < len(me.errs)-1 {
			fmt.Fprintf(buf, "\n")
		}
	}
	return buf.String()
}
