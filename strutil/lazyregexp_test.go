// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018 Canonical Ltd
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
	"regexp"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/strutil"
)

type lazyRegexpSuite struct{}

var _ = Suite(&lazyRegexpSuite{})

func (*lazyRegexpSuite) TestLazyRegexp(c *C) {
	re := strutil.LazyRegexp(`^[a-z]+$`)

	first := re()
	c.Assert(first, NotNil)
	c.Check(first.MatchString("abc"), Equals, true)
	c.Check(first.MatchString("ABC"), Equals, false)

	// it's compiled only once, so the pointer should be the same
	c.Check(re(), Equals, first)
}

func (*lazyRegexpSuite) TestLazyRegexpInvalidPanicsOnUse(c *C) {
	restore := strutil.MockIsTestBinary(func() bool { return false })
	defer restore()

	var re func() *regexp.Regexp
	// should not panic when created with an invalid pattern, only when used
	c.Assert(func() { re = strutil.LazyRegexp(`(`) }, Not(PanicMatches), ".*")
	c.Check(func() { re() }, PanicMatches, `regexp: Compile\(.*`)
}

func (*lazyRegexpSuite) TestLazyRegexpEagerInTests(c *C) {
	restore := strutil.MockIsTestBinary(func() bool { return true })
	defer restore()

	c.Check(func() { strutil.LazyRegexp(`(`) }, PanicMatches, `regexp: Compile\(.*`)
}

func (*lazyRegexpSuite) TestIsTestBinary(c *C) {
	c.Check(strutil.IsTestBinary(), Equals, true)
}
