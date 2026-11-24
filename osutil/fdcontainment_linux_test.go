// -*- Mode: Go; indent-tabs-mode: t -*-
//go:build linux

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

package osutil_test

import (
	"io"
	"os"
	"path/filepath"
	"syscall"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/osutil"
)

type openContainedSuite struct{}

var _ = Suite(&openContainedSuite{})

func (s *openContainedSuite) TestRegularFile(c *C) {
	root := c.MkDir()
	sub := filepath.Join(root, "meta", "gui")
	c.Assert(os.MkdirAll(sub, 0o755), IsNil)
	icon := filepath.Join(sub, "icon.svg")
	c.Assert(os.WriteFile(icon, []byte("data"), 0o644), IsNil)

	f, err := osutil.OpenContained(root, icon)
	c.Assert(err, IsNil)
	defer f.Close()
	content, err := io.ReadAll(f)
	c.Assert(err, IsNil)
	c.Check(string(content), Equals, "data")
}

func (s *openContainedSuite) TestIntermediateSymlinkInsideRoot(c *C) {
	root := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(root, "data"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(root, "data", "icon.svg"), []byte("data"), 0o644), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(root, "meta"), 0o755), IsNil)
	// meta/gui -> ../data, both inside root
	c.Assert(os.Symlink("../data", filepath.Join(root, "meta", "gui")), IsNil)

	f, err := osutil.OpenContained(root, filepath.Join(root, "meta", "gui", "icon.svg"))
	c.Assert(err, IsNil)
	defer f.Close()
	content, err := io.ReadAll(f)
	c.Assert(err, IsNil)
	c.Check(string(content), Equals, "data")
}

func (s *openContainedSuite) TestFinalComponentSymlinkRejected(c *C) {
	root := c.MkDir()
	outside := filepath.Join(c.MkDir(), "secret")
	c.Assert(os.WriteFile(outside, []byte("x"), 0o644), IsNil)
	icon := filepath.Join(root, "icon.svg")
	c.Assert(os.Symlink(outside, icon), IsNil)

	_, err := osutil.OpenContained(root, icon)
	c.Check(err, NotNil)
}

func (s *openContainedSuite) TestIntermediateSymlinkEscapeRejected(c *C) {
	root := c.MkDir()
	outside := filepath.Join(c.MkDir(), "secret")
	c.Assert(os.WriteFile(outside, []byte("x"), 0o644), IsNil)
	// meta/gui -> outside dir, so meta/gui/icon.svg resolves outside root
	c.Assert(os.MkdirAll(filepath.Join(root, "meta"), 0o755), IsNil)
	c.Assert(os.Symlink(filepath.Dir(outside), filepath.Join(root, "meta", "gui")), IsNil)

	_, err := osutil.OpenContained(root, filepath.Join(root, "meta", "gui", "secret"))
	c.Check(err, NotNil)
}

func (s *openContainedSuite) TestLiteralDeletedSuffixInNameServed(c *C) {
	root := c.MkDir()
	icon := filepath.Join(root, "icon (deleted)")
	c.Assert(os.WriteFile(icon, []byte("data"), 0o644), IsNil)

	f, err := osutil.OpenContained(root, icon)
	c.Assert(err, IsNil)
	defer f.Close()
	content, err := io.ReadAll(f)
	c.Assert(err, IsNil)
	c.Check(string(content), Equals, "data")
}

func (s *openContainedSuite) TestFifoRejected(c *C) {
	root := c.MkDir()
	fifo := filepath.Join(root, "icon.svg")
	c.Assert(syscall.Mkfifo(fifo, 0o644), IsNil)

	_, err := osutil.OpenContained(root, fifo)
	c.Check(err, ErrorMatches, `cannot open ".*": not a regular file`)
}

func (s *openContainedSuite) TestFilesystemRoot(c *C) {
	icon := filepath.Join(c.MkDir(), "icon.svg")
	c.Assert(os.WriteFile(icon, []byte("data"), 0o644), IsNil)

	f, err := osutil.OpenContained("/", icon)
	c.Assert(err, IsNil)
	defer f.Close()
	content, err := io.ReadAll(f)
	c.Assert(err, IsNil)
	c.Check(string(content), Equals, "data")
}

func (s *openContainedSuite) TestSiblingPrefixRejected(c *C) {
	parent := c.MkDir()
	root := filepath.Join(parent, "10")
	c.Assert(os.Mkdir(root, 0o755), IsNil)
	sibling := filepath.Join(parent, "10-evil")
	c.Assert(os.WriteFile(sibling, []byte("no"), 0o644), IsNil)

	_, err := osutil.OpenContained(root, sibling)
	c.Check(err, ErrorMatches, `path ".*" resolves outside its container root ".*"`)
}

func (s *openContainedSuite) TestSiblingDeletedSuffixRejected(c *C) {
	parent := c.MkDir()
	root := filepath.Join(parent, "10")
	c.Assert(os.Mkdir(root, 0o755), IsNil)
	sibling := filepath.Join(parent, "10 (deleted)")
	c.Assert(os.WriteFile(sibling, []byte("no"), 0o644), IsNil)

	_, err := osutil.OpenContained(root, sibling)
	c.Check(err, ErrorMatches, `path ".*" resolves outside its container root ".*"`)
}

func (s *openContainedSuite) TestRelativeRootRejected(c *C) {
	_, err := osutil.OpenContained(".", "icon.svg")
	c.Check(err, ErrorMatches, `cannot use relative container root "\."`)
}
