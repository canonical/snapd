// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2026 Canonical Ltd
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

package strutil_test

import (
	"errors"
	"fmt"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/strutil"
)

type multiErrorSuite struct{}

var _ = Suite(&multiErrorSuite{})

func (s *multiErrorSuite) TestMultiError(c *C) {
	empty := strutil.NewMultiError("header", nil)
	c.Check(empty, ErrorMatches, "header:\n")
	c.Check(strutil.NewMultiError("header", []error{}), ErrorMatches, "header:\n")

	oneNil := strutil.NewMultiError("header", []error{nil})
	c.Check(oneNil, ErrorMatches, "header:\n- <nil>")

	one := strutil.NewMultiError("header", []error{errors.New("the error")})
	c.Check(one, ErrorMatches, "header:\n- the error")

	me2 := strutil.NewMultiError("deeper nested wrongness", []error{
		errors.New("some error in level 2"),
	})
	me1 := strutil.NewMultiError("nested wrongness", []error{
		errors.New("some error in level 1"),
		me2,
		errors.New("other error in level 1"),
	})
	me := strutil.NewMultiError("many things went wrong", []error{
		errors.New("some normal error"),
		me1,
	})
	const rendered = `many things went wrong:
- some normal error
- nested wrongness:
 - some error in level 1
 - deeper nested wrongness:
  - some error in level 2
 - other error in level 1`
	c.Check(me, ErrorMatches, rendered)
	c.Check(me, ErrorMatches, rendered)
}

type typedError struct {
	msg string
}

func (e *typedError) Error() string { return e.msg }

func (s *multiErrorSuite) TestMultiErrorIsAndAs(c *C) {
	sentinel := errors.New("sentinel")
	typed := &typedError{msg: "typed"}
	inner := strutil.NewMultiError("inner", []error{
		errors.New("other"),
		sentinel,
		typed,
	})
	outer := strutil.NewMultiError("outer", []error{
		errors.New("plain"),
		inner,
	})

	c.Check(errors.Is(inner, sentinel), Equals, true)
	c.Check(errors.Is(outer, sentinel), Equals, true)
	c.Check(errors.Is(outer, errors.New("missing")), Equals, false)
	// As matches the first *MultiError, which is outer. Is still finds
	// the nested MultiError by pointer.
	var found *strutil.MultiError
	c.Assert(errors.As(outer, &found), Equals, true)
	c.Check(found, Equals, outer.(*strutil.MultiError))
	c.Check(errors.Is(outer, inner), Equals, true)

	var got *typedError
	c.Check(errors.As(inner, &got), Equals, true)
	c.Check(got, Equals, typed)
	got = nil
	c.Check(errors.As(outer, &got), Equals, true)
	c.Check(got, Equals, typed)

	wrapped := strutil.NewMultiError("header", []error{
		fmt.Errorf("wrapped: %w", sentinel),
	})
	c.Check(errors.Is(wrapped, sentinel), Equals, true)
	c.Check(errors.Unwrap(outer), IsNil)
}

func (s *multiErrorSuite) TestMultiErrorCycle(c *C) {
	errs := []error{nil, fmt.Errorf("e5")}
	me5 := strutil.NewMultiError("he5", errs)
	errs[0] = me5
	me4 := strutil.NewMultiError("he4", []error{me5})
	me3 := strutil.NewMultiError("he3", []error{me4})
	me2 := strutil.NewMultiError("he3", []error{me3})
	me1 := strutil.NewMultiError("he1", []error{me2})
	me := strutil.NewMultiError("he", []error{me1})

	c.Check(me, ErrorMatches, `he:
- he1:
 - he3:
  - he3:
   - he4:
    - he5:
     - he5:
      - he5:
       - he5:
        - circular or too deep error nesting \(max 8\)\?!
        - e5
       - e5
      - e5
     - e5`)
}
