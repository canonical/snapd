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

func nestOne(n int, inner error) error {
	err := inner
	for i := 0; i < n; i++ {
		err = strutil.NewMultiError("wrap", []error{err})
	}
	return err
}

func unwrapErrs(err error) []error {
	u, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil
	}
	return u.Unwrap()
}

type typedError struct {
	msg string
}

func (e *typedError) Error() string { return e.msg }

type joinLike struct {
	msg  string
	errs []error
}

func (j joinLike) Error() string   { return j.msg }
func (j joinLike) Unwrap() []error { return j.errs }

var hookTarget = errors.New("hook-target")

type isHook struct{}

func (isHook) Error() string        { return "is-hook" }
func (isHook) Is(target error) bool { return target == hookTarget }

type asHook struct {
	err *typedError
}

func (asHook) Error() string { return "as-hook" }
func (a asHook) As(target any) bool {
	p, ok := target.(**typedError)
	if !ok || a.err == nil {
		return false
	}
	*p = a.err
	return true
}

type falseThenUnwrap struct {
	err error
}

func (falseThenUnwrap) Error() string   { return "false-hook" }
func (falseThenUnwrap) Is(error) bool   { return false }
func (f falseThenUnwrap) Unwrap() error { return f.err }

func (s *multiErrorSuite) TestMultiErrorNilConstruct(c *C) {
	c.Check(strutil.NewMultiError("header", nil), IsNil)
	c.Check(strutil.NewMultiError("header", []error{}), IsNil)
	c.Check(strutil.NewMultiError("header", []error{nil}), IsNil)
	c.Check(strutil.NewMultiError("header", []error{(*strutil.MultiError)(nil)}), IsNil)
	c.Check(strutil.NewMultiError("header", []error{nil, (*strutil.MultiError)(nil)}), IsNil)
}

func (s *multiErrorSuite) TestMultiErrorDropsNilsBesideChild(c *C) {
	first := errors.New("first")
	second := errors.New("second")
	input := []error{nil, first, (*strutil.MultiError)(nil), second}
	err := strutil.NewMultiError("header", input)
	c.Check(err, ErrorMatches, "header:\n- first\n- second")
	kept := unwrapErrs(err)
	c.Assert(kept, HasLen, 2)
	c.Check(kept[0], Equals, first)
	c.Check(kept[1], Equals, second)

	// The constructor copies the slice. Later changes to the caller's
	// slice are not part of the MultiError.
	input[1] = errors.New("replaced")
	c.Check(err, ErrorMatches, "header:\n- first\n- second")
}

func (s *multiErrorSuite) TestMultiError(c *C) {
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

func (s *multiErrorSuite) TestMultiErrorEmptyHeader(c *C) {
	err := strutil.NewMultiError("", []error{errors.New("the error")})
	c.Check(err, ErrorMatches, ":\n- the error")
}

func (s *multiErrorSuite) TestMultiErrorWrapIsOneBullet(c *C) {
	inner := strutil.NewMultiError("inner", []error{errors.New("child")})
	direct := strutil.NewMultiError("direct", []error{errors.New("plain")})
	outer := strutil.NewMultiError("outer", []error{
		fmt.Errorf("wrap: %w", inner),
		direct,
	})
	c.Check(outer, ErrorMatches, `outer:
- wrap: inner:
- child
- direct:
 - plain`)
}

func (s *multiErrorSuite) TestMultiErrorJoinErrorsIsOneBullet(c *C) {
	inner := strutil.NewMultiError("inner", []error{errors.New("child")})
	direct := strutil.NewMultiError("direct", []error{errors.New("plain")})
	outer := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(inner, errors.New("other")),
		direct,
	})
	// JoinErrors is one bullet. The inner MultiError text keeps the
	// indent it had when JoinErrors called Error, so "child" is not
	// indented under header. The sibling *MultiError still nests.
	c.Check(outer, ErrorMatches, `header:
- inner:
- child
other
- direct:
 - plain`)
}

func (s *multiErrorSuite) TestMultiErrorJoinLikeIsOneBullet(c *C) {
	inner := strutil.NewMultiError("inner", []error{errors.New("child")})
	joined := joinLike{
		msg:  inner.Error() + "\nother",
		errs: []error{inner, errors.New("other")},
	}
	outer := strutil.NewMultiError("header", []error{joined})
	c.Check(outer, ErrorMatches, `header:
- inner:
- child
other`)
}

func (s *multiErrorSuite) TestMultiErrorDepthChain(c *C) {
	c.Assert(strutil.MaxMultiErrorLevels, Equals, 8)

	// Seven MultiError headings still print the plain child. The plain
	// error is not itself a level.
	inside := nestOne(strutil.MaxMultiErrorLevels-1, errors.New("near"))
	c.Check(inside, ErrorMatches, `wrap:
- wrap:
 - wrap:
  - wrap:
   - wrap:
    - wrap:
     - wrap:
      - near`)

	// The eighth heading is kept. Its children are not walked.
	atMax := nestOne(strutil.MaxMultiErrorLevels, errors.New("far"))
	const atMaxText = `wrap:
- wrap:
 - wrap:
  - wrap:
   - wrap:
    - wrap:
     - wrap:
      - wrap:
       - cannot display errors beyond 8 levels`
	c.Check(atMax, ErrorMatches, atMaxText)

	// One more wrapper is still eight headings: the extra node is inside
	// the node that is not walked.
	pastMax := nestOne(strutil.MaxMultiErrorLevels+1, errors.New("far"))
	c.Check(pastMax, ErrorMatches, atMaxText)
}

func (s *multiErrorSuite) TestMultiErrorListAtMax(c *C) {
	c.Assert(strutil.MaxMultiErrorLevels, Equals, 8)
	left := strutil.NewMultiError("left", []error{errors.New("a"), errors.New("e5")})
	right := strutil.NewMultiError("right", []error{errors.New("b"), errors.New("e6")})
	// Six wraps plus this parent are seven headings. left and right are
	// each an eighth MultiError, so each stops and neither walks its children.
	err := nestOne(strutil.MaxMultiErrorLevels-2, strutil.NewMultiError("wrap", []error{left, right}))
	c.Check(err, ErrorMatches, `wrap:
- wrap:
 - wrap:
  - wrap:
   - wrap:
    - wrap:
     - wrap:
      - left:
       - cannot display errors beyond 8 levels
      - right:
       - cannot display errors beyond 8 levels`)
}

func (s *multiErrorSuite) TestMultiErrorSharedPointerPrintedTwice(c *C) {
	inner := strutil.NewMultiError("inner", []error{errors.New("x")})
	parent := strutil.NewMultiError("parent", []error{inner, inner})
	c.Check(parent, ErrorMatches, `parent:
- inner:
 - x
- inner:
 - x`)
}

func (s *multiErrorSuite) TestMultiErrorDeepBesideShallow(c *C) {
	c.Assert(strutil.MaxMultiErrorLevels, Equals, 8)
	shallow := strutil.NewMultiError("shallow", []error{errors.New("near")})
	deep := nestOne(strutil.MaxMultiErrorLevels, errors.New("far"))
	// header is level 1, so the deep chain is one level lower than when
	// printed alone. The cut is the seventh wrap. shallow still prints.
	header := strutil.NewMultiError("header", []error{deep, shallow})
	const rendered = `header:
- wrap:
 - wrap:
  - wrap:
   - wrap:
    - wrap:
     - wrap:
      - wrap:
       - cannot display errors beyond 8 levels
- shallow:
 - near`
	c.Check(header, ErrorMatches, rendered)
	c.Check(header, ErrorMatches, rendered)
}

func (s *multiErrorSuite) TestMultiErrorPrintSkipsNilAfterConstruct(c *C) {
	sentinel := errors.New("keep")
	err := strutil.NewMultiError("header", []error{sentinel, errors.New("drop")})
	unwrapErrs(err)[1] = nil
	c.Check(err, ErrorMatches, "header:\n- keep")

	unwrapErrs(err)[0] = (*strutil.MultiError)(nil)
	c.Check(err, ErrorMatches, "header:\n")
	c.Check(errors.Is(err, sentinel), Equals, false)
}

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
	wrappedTyped := strutil.NewMultiError("header", []error{
		fmt.Errorf("wrapped: %w", typed),
	})
	got = nil
	c.Check(errors.As(wrappedTyped, &got), Equals, true)
	c.Check(got, Equals, typed)

	joined := strutil.NewMultiError("header", []error{
		joinLike{msg: "joined", errs: []error{sentinel, typed}},
	})
	c.Check(errors.Is(joined, sentinel), Equals, true)
	got = nil
	c.Check(errors.As(joined, &got), Equals, true)
	c.Check(got, Equals, typed)

	joinFirst := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(sentinel, errors.New("later")),
	})
	c.Check(errors.Is(joinFirst, sentinel), Equals, true)
	joinTyped := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(typed, errors.New("later")),
	})
	got = nil
	c.Check(errors.As(joinTyped, &got), Equals, true)
	c.Check(got, Equals, typed)
	joinLater := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(errors.New("first"), sentinel),
	})
	c.Check(errors.Is(joinLater, sentinel), Equals, false)

	// The first JoinErrors operand unwraps, so a sentinel inside that
	// MultiError is visible. A sentinel only in a later operand is not.
	nestedFirst := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(inner, errors.New("later")),
	})
	c.Check(errors.Is(nestedFirst, sentinel), Equals, true)
	nestedLater := strutil.NewMultiError("header", []error{
		strutil.JoinErrors(errors.New("first"), inner),
	})
	c.Check(errors.Is(nestedLater, sentinel), Equals, false)

	c.Check(errors.Unwrap(outer), IsNil)

	// A child Is hook matches before its own unwrap. A false hook does
	// not hide the unwrapped error. A child As hook sets the target.
	c.Check(errors.Is(strutil.NewMultiError("header", []error{isHook{}}), hookTarget), Equals, true)
	c.Check(errors.Is(strutil.NewMultiError("header", []error{falseThenUnwrap{err: sentinel}}), sentinel), Equals, true)
	hooked := &typedError{msg: "hooked"}
	got = nil
	c.Check(errors.As(strutil.NewMultiError("header", []error{asHook{err: hooked}}), &got), Equals, true)
	c.Check(got, Equals, hooked)

	// The first matching child wins.
	var first *typedError
	c.Check(errors.As(strutil.NewMultiError("header", []error{
		&typedError{msg: "first"},
		&typedError{msg: "second"},
	}), &first), Equals, true)
	c.Check(first.msg, Equals, "first")

	// A %w wrap around a child that only has Unwrap() []error is still
	// searched. errors.Is follows the wrap, then that child's slice.
	wrappedJoin := strutil.NewMultiError("header", []error{
		fmt.Errorf("wrap: %w", joinLike{msg: "joined", errs: []error{sentinel}}),
	})
	c.Check(errors.Is(wrappedJoin, sentinel), Equals, true)
}

func (s *multiErrorSuite) TestMultiErrorNilReceiver(c *C) {
	var me *strutil.MultiError
	c.Check(me.Error(), Equals, "")
	c.Check(me.Unwrap(), IsNil)
}

func (s *multiErrorSuite) TestMultiErrorCycle(c *C) {
	me5 := strutil.NewMultiError("he5", []error{errors.New("tmp"), fmt.Errorf("e5")})
	unwrapErrs(me5)[0] = me5
	me4 := strutil.NewMultiError("he4", []error{me5})
	me3 := strutil.NewMultiError("he3", []error{me4})
	me2 := strutil.NewMultiError("he3", []error{me3})
	me1 := strutil.NewMultiError("he1", []error{me2})
	me := strutil.NewMultiError("he", []error{me1})

	const rendered = `he:
- he1:
 - he3:
  - he3:
   - he4:
    - he5:
     - he5:
      - he5:
       - cannot display errors beyond 8 levels
      - e5
     - e5`
	c.Check(me, ErrorMatches, rendered)
	c.Check(me, ErrorMatches, rendered)
}
