// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2014-2015 Canonical Ltd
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

package grubenv_test

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/bootloader/grubenv"
	"github.com/snapcore/snapd/testutil"
)

// Hook up check.v1 into the "go test" runner
func Test(t *testing.T) { TestingT(t) }

type grubenvTestSuite struct {
	envPath string
}

var _ = Suite(&grubenvTestSuite{})

func (g *grubenvTestSuite) SetUpTest(c *C) {
	g.envPath = filepath.Join(c.MkDir(), "grubenv")
}

func (g *grubenvTestSuite) TestSet(c *C) {
	env := grubenv.NewEnv(g.envPath)
	c.Check(env, NotNil)

	err := env.Set("key", "value")
	c.Assert(err, IsNil)
	c.Check(env.Get("key"), Equals, "value")
}

func (g *grubenvTestSuite) TestSave(c *C) {
	env := grubenv.NewEnv(g.envPath)
	c.Check(env, NotNil)

	c.Assert(env.Set("key1", "value1"), IsNil)
	c.Assert(env.Set("key2", "value2"), IsNil)
	c.Assert(env.Set("key3", "value3"), IsNil)
	c.Assert(env.Set("key4", "value4"), IsNil)
	c.Assert(env.Set("key5", "value5"), IsNil)
	c.Assert(env.Set("key6", "value6"), IsNil)
	c.Assert(env.Set("key7", "value7"), IsNil)
	// set "key1" again, ordering (position) does not change
	c.Assert(env.Set("key1", "value1"), IsNil)

	err := env.Save()
	c.Assert(err, IsNil)

	c.Assert(g.envPath, testutil.FileEquals, `# GRUB Environment Block
key1=value1
key2=value2
key3=value3
key4=value4
key5=value5
key6=value6
key7=value7
###################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################################`)
}

func (g *grubenvTestSuite) TestSaveOverflow(c *C) {
	env := grubenv.NewEnv(g.envPath)
	c.Check(env, NotNil)

	for i := 0; i < 101; i++ {
		c.Assert(env.Set(fmt.Sprintf("key%d", i), "foo"), IsNil)
	}

	err := env.Save()
	c.Assert(err, ErrorMatches, `cannot write grubenv .*: bigger than 1024 bytes \(1026\)`)
}

func (g *grubenvTestSuite) TestSetRejectsControlCharsInKey(c *C) {
	// Any control character or unicode line separator is rejected.
	for _, k := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x07b", "a\u2028b", "a\u2029b"} {
		env := grubenv.NewEnv(g.envPath)
		err := env.Set(k, "value")
		qv := regexp.QuoteMeta(strconv.Quote(k))
		c.Assert(err, ErrorMatches, fmt.Sprintf(`cannot set grubenv .*: variable %s value must not contain control characters or unicode line separators`, qv))
		c.Check(g.envPath, testutil.FileAbsent)
	}
}

func (g *grubenvTestSuite) TestSetRejectsControlCharsInValue(c *C) {
	// Any control character or unicode line separator is rejected.
	for _, v := range []string{"a\nb", "a\rb", "a\tb", "a\x00b", "a\x07b", "a\u2028b", "a\u2029b"} {
		env := grubenv.NewEnv(g.envPath)
		err := env.Set("key", v)
		c.Assert(err, ErrorMatches, `cannot set grubenv .*: variable "key" value must not contain control characters or unicode line separators`)
		c.Check(g.envPath, testutil.FileAbsent)
	}
}
