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

package refresh_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/snap/integrity"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/tests/lib/fakestore/refresh"
)

func Test(t *testing.T) { TestingT(t) }

type revisionSuite struct{}

var _ = Suite(&revisionSuite{})

func (s *revisionSuite) TestNewSnapRevisionDmVerity(c *C) {
	if _, err := exec.LookPath("veritysetup"); err != nil {
		c.Skip("veritysetup not available")
	}
	dir := c.MkDir()
	path := filepath.Join(dir, "repacked.snap")
	file := snaptest.MakeTestSnapWithFiles(c, "name: example\nversion: 1\n", nil)
	c.Assert(os.Rename(file, path), IsNil)
	for _, enabled := range []bool{false, true} {
		p, err := refresh.NewSnapRevision(dir, path, map[string]any{"snap-revision": "7"}, enabled)
		c.Assert(err, IsNil)
		data, err := os.ReadFile(p)
		c.Assert(err, IsNil)
		a, err := asserts.Decode(data)
		c.Assert(err, IsNil)
		rev := a.(*asserts.SnapRevision)
		if !enabled {
			c.Check(rev.SnapIntegrityData(), HasLen, 0)
			_, err := os.Stat(filepath.Join(dir, "dm-verity"))
			c.Check(os.IsNotExist(err), Equals, true)
			continue
		}
		params, err := integrity.NewIntegrityDataParamsFromRevision(rev)
		c.Assert(err, IsNil)
		tree, err := integrity.LookupDataAndCrossCheck(filepath.Join(dir, "dm-verity", "example_7.snap"), params)
		c.Assert(err, IsNil)
		out, err := exec.Command("veritysetup", "verify", path, tree, params.Digest).CombinedOutput()
		c.Assert(err, IsNil, Commentf("%s", out))
	}
}
