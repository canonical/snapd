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
 */

package boot_test

import (
	"os"
	"path/filepath"
	"time"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/boot"
	"github.com/snapcore/snapd/bootloader"
	"github.com/snapcore/snapd/bootloader/bootloadertest"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil/kcmdline"
	"github.com/snapcore/snapd/testutil"
)

type runSystemSuite struct {
	testutil.BaseTest
	bl      *bootloadertest.MockBootloader
	cmdline string
}

var _ = Suite(&runSystemSuite{})

func (s *runSystemSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	dirs.SetRootDir(c.MkDir())
	s.AddCleanup(func() { dirs.SetRootDir("") })

	s.bl = bootloadertest.Mock("mock", c.MkDir())
	bootloader.Force(s.bl)
	s.AddCleanup(func() { bootloader.Force(nil) })

	s.cmdline = filepath.Join(c.MkDir(), "cmdline")
	s.AddCleanup(kcmdline.MockProcCmdline(s.cmdline))
}

func (s *runSystemSuite) mockCmdline(c *C, content string) {
	c.Assert(os.WriteFile(s.cmdline, []byte(content), 0644), IsNil)
}

func (s *runSystemSuite) TestTryRejectsDifferentPendingSystem(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"try_run_system": "poc-b"}), IsNil)
	err := boot.SetTryRunSystem("poc-c")
	c.Assert(err, ErrorMatches, `cannot try run system "poc-c" while "poc-b" is pending`)
}

func (s *runSystemSuite) TestClearTryWithoutLabelClearsPending(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a", "try_run_system": "poc-b"}), IsNil)

	c.Assert(boot.ClearTryRunSystem(""), IsNil)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a"})
}

func (s *runSystemSuite) TestClearTryMatchingPendingSystem(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a", "try_run_system": "poc-b"}), IsNil)

	c.Assert(boot.ClearTryRunSystem("poc-b"), IsNil)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a"})
}

func (s *runSystemSuite) TestClearTryRejectsDifferentPendingSystem(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a", "try_run_system": "poc-b"}), IsNil)
	s.bl.SetBootVarsCalls = 0

	err := boot.ClearTryRunSystem("poc-c")
	c.Assert(err, ErrorMatches, `cannot clear run system "poc-c" while "poc-b" is pending`)
	c.Check(s.bl.SetBootVarsCalls, Equals, 0)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a", Try: "poc-b"})
}

func (s *runSystemSuite) TestClearTryRejectsInvalidLabel(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"try_run_system": "poc-b"}), IsNil)
	s.bl.SetBootVarsCalls = 0

	err := boot.ClearTryRunSystem("Poc-B")
	c.Assert(err, ErrorMatches, `invalid seed system label: "Poc-B"`)
	c.Check(s.bl.SetBootVarsCalls, Equals, 0)
}

// pausingBootloader pauses the first GetBootVars call after it has read the
// variables, until resume is closed.
type pausingBootloader struct {
	*bootloadertest.MockBootloader
	paused bool
	read   chan struct{}
	resume chan struct{}
}

func (b *pausingBootloader) GetBootVars(keys ...string) (map[string]string, error) {
	vars, err := b.MockBootloader.GetBootVars(keys...)
	if !b.paused {
		b.paused = true
		close(b.read)
		<-b.resume
	}
	return vars, err
}

// runOverlapping starts second while first is paused between reading and
// writing the boot variables, and returns the errors of both calls.
func (s *runSystemSuite) runOverlapping(c *C, first, second func() error) (firstErr, secondErr error) {
	bl := &pausingBootloader{
		MockBootloader: s.bl,
		read:           make(chan struct{}),
		resume:         make(chan struct{}),
	}
	bootloader.Force(bl)

	firstRes := make(chan error, 1)
	go func() { firstRes <- first() }()
	<-bl.read

	secondRes := make(chan error, 1)
	go func() { secondRes <- second() }()
	select {
	case err := <-secondRes:
		close(bl.resume)
		<-firstRes
		c.Fatalf("second call completed while the first one was in progress (err: %v)", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(bl.resume)

	return <-firstRes, <-secondRes
}

func (s *runSystemSuite) TestTrySerializesConcurrentCandidates(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a"}), IsNil)

	firstErr, secondErr := s.runOverlapping(c,
		func() error { return boot.SetTryRunSystem("poc-b") },
		func() error { return boot.SetTryRunSystem("poc-c") })
	c.Check(firstErr, IsNil)
	c.Check(secondErr, ErrorMatches, `cannot try run system "poc-c" while "poc-b" is pending`)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a", Try: "poc-b"})
}

func (s *runSystemSuite) TestClearTrySerializesWithConcurrentTry(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a"}), IsNil)

	firstErr, secondErr := s.runOverlapping(c,
		func() error { return boot.ClearTryRunSystem("poc-b") },
		func() error { return boot.SetTryRunSystem("poc-c") })
	c.Check(firstErr, IsNil)
	c.Check(secondErr, IsNil)

	// the clear did not remove the candidate set after it checked the label
	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a", Try: "poc-c"})
}

func (s *runSystemSuite) TestPromoteTriedRunSystem(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a"}), IsNil)
	c.Assert(boot.SetTryRunSystem("poc-b"), IsNil)

	// the bootloader clears try_run_system before booting the candidate
	c.Assert(s.bl.SetBootVars(map[string]string{"try_run_system": ""}), IsNil)
	s.mockCmdline(c, "snapd_recovery_mode=run snapd_run_system=poc-b snapd_run_system_status=trying")

	c.Assert(boot.PromoteTriedRunSystem("poc-b"), IsNil)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-b"})
}

func (s *runSystemSuite) TestPromoteKeepsNewerCandidate(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a", "try_run_system": "poc-c"}), IsNil)
	s.mockCmdline(c, "snapd_recovery_mode=run snapd_run_system=poc-b snapd_run_system_status=trying")

	c.Assert(boot.PromoteTriedRunSystem("poc-b"), IsNil)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-b", Try: "poc-c"})
}

func (s *runSystemSuite) TestPromoteRejectsUntriedRunSystem(c *C) {
	for _, tc := range []struct {
		cmdline string
		err     string
	}{{
		// the candidate is pending but has not been booted yet
		cmdline: "snapd_recovery_mode=run snapd_run_system=poc-a",
		err:     `cannot promote run system "poc-b" while booted into "poc-a"`,
	}, {
		cmdline: "snapd_recovery_mode=run snapd_run_system=poc-c snapd_run_system_status=trying",
		err:     `cannot promote run system "poc-b" while booted into "poc-c"`,
	}, {
		cmdline: "snapd_recovery_mode=run snapd_run_system=poc-b",
		err:     `cannot promote run system "poc-b": it is not being tried`,
	}, {
		cmdline: "snapd_recovery_mode=run",
		err:     `cannot promote run system "poc-b": not booted into a run system`,
	}, {
		cmdline: "snapd_recovery_mode=run snapd_run_system=",
		err:     `cannot identify booted run system: cannot specify an empty run system`,
	}} {
		c.Logf("tc: %q", tc.cmdline)
		c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a", "try_run_system": "poc-b"}), IsNil)
		s.bl.SetBootVarsCalls = 0
		s.mockCmdline(c, tc.cmdline)

		err := boot.PromoteTriedRunSystem("poc-b")
		c.Check(err, ErrorMatches, tc.err)
		c.Check(s.bl.SetBootVarsCalls, Equals, 0)

		state, err := boot.CurrentRunSystem()
		c.Assert(err, IsNil)
		c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-a", Try: "poc-b"})
	}
}

func (s *runSystemSuite) TestPromoteRejectsInvalidLabel(c *C) {
	s.mockCmdline(c, "snapd_recovery_mode=run snapd_run_system=Poc-B snapd_run_system_status=trying")

	err := boot.PromoteTriedRunSystem("Poc-B")
	c.Assert(err, ErrorMatches, `invalid seed system label: "Poc-B"`)
	c.Check(s.bl.SetBootVarsCalls, Equals, 0)
}

func (s *runSystemSuite) TestPromoteSerializesWithConcurrentTry(c *C) {
	c.Assert(s.bl.SetBootVars(map[string]string{"run_system": "poc-a"}), IsNil)
	s.mockCmdline(c, "snapd_recovery_mode=run snapd_run_system=poc-b snapd_run_system_status=trying")

	firstErr, secondErr := s.runOverlapping(c,
		func() error { return boot.SetTryRunSystem("poc-c") },
		func() error { return boot.PromoteTriedRunSystem("poc-b") })
	c.Check(firstErr, IsNil)
	c.Check(secondErr, IsNil)

	state, err := boot.CurrentRunSystem()
	c.Assert(err, IsNil)
	c.Check(state, DeepEquals, &boot.RunSystemState{Current: "poc-b", Try: "poc-c"})
}
