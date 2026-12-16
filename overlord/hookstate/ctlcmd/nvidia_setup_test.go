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

package ctlcmd_test

import (
	"os"
	"path/filepath"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/ifacetest"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/hookstate/ctlcmd"
	"github.com/snapcore/snapd/overlord/hookstate/hooktest"
	"github.com/snapcore/snapd/overlord/ifacestate/ifacerepo"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/testutil"
)

type nvidiaSetupSuite struct {
	testutil.BaseTest
	state       *state.State
	mockHandler *hooktest.MockHandler
}

var _ = Suite(&nvidiaSetupSuite{})

func (s *nvidiaSetupSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	dirs.SetRootDir(c.MkDir())
	s.state = state.New(nil)
	s.mockHandler = hooktest.NewMockHandler()
}

func (s *nvidiaSetupSuite) setupTest(c *C, instanceName string) (*hookstate.Context, *interfaces.Repository, *testutil.MockCmd) {
	return s.setupTestForType(c, instanceName, snap.TypeKernel)
}

func (s *nvidiaSetupSuite) setupTestForType(c *C, instanceName string, snapType snap.Type) (*hookstate.Context, *interfaces.Repository, *testutil.MockCmd) {
	const iface = "nvidia-drivers-support"
	repo := interfaces.NewRepository()
	c.Assert(repo.AddInterface(&ifacetest.TestInterface{InterfaceName: iface}), IsNil)
	s.state.Lock()
	ifacerepo.Replace(s.state, repo)
	s.state.Unlock()

	snapName, instanceKey := snap.SplitInstanceName(instanceName)
	info := snaptest.MockInfo(c, `name: `+snapName+`
version: 1
type: `+string(snapType)+`
apps:
  setup:
    daemon: oneshot
    plugs: [nvidia-drivers-support]
  ordinary:
    plugs: [nvidia-drivers-support]
  sibling:
    daemon: oneshot
hooks:
  configure:
    plugs: [nvidia-drivers-support]
`, nil)
	info.InstanceKey = instanceKey
	core := snaptest.MockInfo(c, `name: core
version: 1
type: os
slots: {nvidia-drivers-support: {}}
`, nil)
	for _, info := range []*snap.Info{info, core} {
		appSet, err := interfaces.NewSnapAppSet(info, nil)
		c.Assert(err, IsNil)
		c.Assert(repo.AddAppSet(appSet), IsNil)
	}
	ref, err := interfaces.ParseConnRef(instanceName + ":" + iface + " core:" + iface)
	c.Assert(err, IsNil)
	_, err = repo.Connect(ref, nil, nil, nil, nil, nil)
	c.Assert(err, IsNil)

	ctx, err := hookstate.NewContext(nil, s.state, &hookstate.HookSetup{Snap: instanceName}, s.mockHandler, "")
	c.Assert(err, IsNil)
	helper := testutil.MockCommand(c, filepath.Join(dirs.DistroLibExecDir, "snap-device-helper"), "")
	s.AddCleanup(helper.Restore)
	return ctx, repo, helper
}

func runNvidiaSetup(c *C, ctx *hookstate.Context, uid uint32, tag string, extraArgs ...string) error {
	var peer naming.SecurityTag
	if tag != "" {
		var err error
		peer, err = naming.ParseSecurityTag(tag)
		c.Assert(err, IsNil)
	}
	args := append([]string{"nvidia-setup"}, extraArgs...)
	_, _, _, err := ctlcmd.RunWithSecurityTag(ctx, args, uid, nil, peer)
	return err
}

func (s *nvidiaSetupSuite) TestNvidiaSetupAuthorizedCaller(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	c.Assert(runNvidiaSetup(c, ctx, 0, "snap.snap1.setup"), IsNil)
	c.Check(helper.Calls(), DeepEquals, [][]string{
		{"snap-device-helper", "--allow-nvidia-devices", "snap.snap1.setup", "snap1"},
	})
}

func (s *nvidiaSetupSuite) TestNvidiaSetupRejectsNonOneshot(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.ordinary")
	c.Assert(err, FitsTypeOf, &ctlcmd.ForbiddenCommandError{})
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.ordinary: required nvidia-drivers-support connection for a kernel-snap oneshot not found`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupRejectsNonKernelSnap(c *C) {
	ctx, _, helper := s.setupTestForType(c, "snap1", snap.TypeApp)
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.setup")
	c.Assert(err, FitsTypeOf, &ctlcmd.ForbiddenCommandError{})
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.setup: required nvidia-drivers-support connection for a kernel-snap oneshot not found`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupParallelInstanceTag(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1_hook")
	c.Assert(runNvidiaSetup(c, ctx, 0, "snap.snap1_hook.setup"), IsNil)
	c.Check(helper.Calls(), DeepEquals, [][]string{
		{"snap-device-helper", "--allow-nvidia-devices", "snap.snap1_hook.setup", "snap1_hook"},
	})
}

func (s *nvidiaSetupSuite) TestNvidiaSetupMissingPeer(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "")
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap1: calling security tag is unavailable`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupCrossSnapPeer(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "snap.other.setup")
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.other.setup: calling snap does not match snapctl context`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupAppWithoutPlug(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.sibling")
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.sibling: required nvidia-drivers-support connection for a kernel-snap oneshot not found`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupRejectsHook(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.hook.configure")
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.hook.configure: calling security tag is not an application`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupDisconnected(c *C) {
	ctx, repo, helper := s.setupTest(c, "snap1")
	const iface = "nvidia-drivers-support"
	c.Assert(repo.Disconnect("snap1", iface, "core", iface), IsNil)
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.setup")
	c.Assert(err, FitsTypeOf, &ctlcmd.ForbiddenCommandError{})
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.setup: required nvidia-drivers-support connection for a kernel-snap oneshot not found`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupNonRoot(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 1000, "snap.snap1.setup")
	c.Check(err, ErrorMatches, `cannot use "nvidia-setup" with uid 1000, try with sudo`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupMissingContext(c *C) {
	peer, err := naming.ParseSecurityTag("snap.snap1.setup")
	c.Assert(err, IsNil)
	_, _, _, err = ctlcmd.RunWithSecurityTag(nil, []string{"nvidia-setup"}, 0, nil, peer)
	c.Check(err, ErrorMatches, `cannot invoke snapctl operation commands \(here "nvidia-setup"\) from outside of a snap`)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupRejectsArguments(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.setup", "unexpected")
	c.Check(err, ErrorMatches, `invalid number of arguments: expected 0, got 1`)
	c.Check(helper.Calls(), HasLen, 0)
}

func (s *nvidiaSetupSuite) TestNvidiaSetupHelperFailure(c *C) {
	ctx, _, helper := s.setupTest(c, "snap1")
	c.Assert(os.Remove(helper.Exe()), IsNil)
	err := runNvidiaSetup(c, ctx, 0, "snap.snap1.setup")
	c.Check(err, ErrorMatches, `cannot allow NVIDIA devices for snap.snap1.setup: .*`)
}
