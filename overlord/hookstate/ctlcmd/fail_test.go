// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2024 Canonical Ltd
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

package ctlcmd_test

import (
	"errors"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/i18n"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/hookstate/ctlcmd"
	"github.com/snapcore/snapd/snap"
)

func (s *confdbSuite) TestFailAbortsTransaction(c *C) {
	s.state.Lock()
	task := s.state.NewTask("run-hook", "my test task")
	s.state.Unlock()
	setup := &hookstate.HookSetup{Snap: "test-snap", Revision: snap.R(1), Hook: "change-view-plug"}
	ctx, err := hookstate.NewContext(task, s.state, setup, s.mockHandler, "")
	c.Assert(err, IsNil)

	calls := 0
	restore := ctlcmd.MockConfdbstateAbortTransactionFromSnap(func(gotCtx *hookstate.Context, reason string) error {
		calls++
		c.Check(gotCtx, Equals, ctx)
		c.Check(reason, Equals, "don't like changes")
		return nil
	})
	defer restore()

	stdout, stderr, _, err := ctlcmd.Run(ctx, []string{"fail", "don't like changes"}, 0, nil)
	c.Assert(err, IsNil)
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)
	c.Check(calls, Equals, 1)
}

func (s *confdbSuite) TestFailErrors(c *C) {
	s.state.Lock()
	s.setConfdbFlag(false, c)
	s.state.Unlock()

	stdout, stderr, _, err := ctlcmd.Run(s.mockContext, []string{"fail", "reason"}, 0, nil)
	c.Assert(err, ErrorMatches, i18n.G(`"confdb" feature flag is disabled: set 'experimental.confdb' to true`))
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)

	s.state.Lock()
	s.setConfdbFlag(true, c)
	s.state.Unlock()

	stdout, stderr, _, err = ctlcmd.Run(s.mockContext, []string{"fail"}, 0, nil)
	c.Assert(err, ErrorMatches, i18n.G("the required argument `:<rejection-reason>` was not provided"))
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)

	// ephemeral context - no hook
	setup := &hookstate.HookSetup{Snap: "test-snap", Revision: snap.R(1)}
	s.mockContext, err = hookstate.NewContext(nil, s.state, setup, s.mockHandler, "")
	c.Assert(err, IsNil)

	stdout, stderr, _, err = ctlcmd.Run(s.mockContext, []string{"fail", "reason"}, 0, nil)
	c.Assert(err, ErrorMatches, i18n.G(`cannot use "snapctl fail" outside of a "change-view" hook`))
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)

	// unexpected hook
	s.state.Lock()
	task := s.state.NewTask("run-hook", "my test task")
	setup = &hookstate.HookSetup{Snap: "test-snap", Revision: snap.R(1), Hook: "other-hook"}
	s.state.Unlock()

	s.mockContext, err = hookstate.NewContext(task, s.state, setup, s.mockHandler, "")
	c.Assert(err, IsNil)

	stdout, stderr, _, err = ctlcmd.Run(s.mockContext, []string{"fail", "reason"}, 0, nil)
	c.Assert(err, ErrorMatches, i18n.G(`cannot use "snapctl fail" outside of a "change-view" hook`))
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)

	setup = &hookstate.HookSetup{Snap: "test-snap", Revision: snap.R(1), Hook: "change-view-plug"}
	s.mockContext, err = hookstate.NewContext(task, s.state, setup, s.mockHandler, "")
	c.Assert(err, IsNil)

	restore := ctlcmd.MockConfdbstateAbortTransactionFromSnap(func(ctx *hookstate.Context, reason string) error {
		c.Check(ctx, Equals, s.mockContext)
		c.Check(reason, Equals, "reason")
		return errors.New("abort error")
	})
	defer restore()

	stdout, stderr, _, err = ctlcmd.Run(s.mockContext, []string{"fail", "reason"}, 0, nil)
	c.Assert(err, ErrorMatches, i18n.G("internal error: cannot get confdb transaction to fail: abort error"))
	c.Check(stdout, IsNil)
	c.Check(stderr, IsNil)
}
