// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2016-2018 Canonical Ltd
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

package udev_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/cmd/snaplock"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/ifacetest"
	"github.com/snapcore/snapd/interfaces/udev"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/sandbox/cgroup"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/testutil"
	"github.com/snapcore/snapd/timings"
)

type backendSuite struct {
	ifacetest.BackendSuite

	udevadmCmd *testutil.MockCmd
	meas       *timings.Span
}

var _ = Suite(&backendSuite{})

var testedConfinementOpts = []interfaces.ConfinementOptions{
	{},
	{DevMode: true},
	{JailMode: true},
	{Classic: true},
}

func createSnippetForApps(apps map[string]*snap.AppInfo) string {
	var buffer bytes.Buffer
	for appName := range apps {
		buffer.WriteString(appName)
	}
	return buffer.String()
}

func (s *backendSuite) SetUpTest(c *C) {
	s.Backend = &udev.Backend{}

	s.BackendSuite.SetUpTest(c)
	c.Assert(s.Repo.AddBackend(s.Backend), IsNil)

	// Mock away any real udev interaction
	s.udevadmCmd = testutil.MockCommand(c, "udevadm", "")
	// Prepare a directory for udev rules
	// NOTE: Normally this is a part of the OS snap.
	err := os.MkdirAll(dirs.SnapUdevRulesDir, 0700)
	c.Assert(err, IsNil)

	// Do not touch the real device cgroup artifacts under /sys by
	// replacing it with a no-op for the duration of each test.
	s.AddCleanup(udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error { return nil }))

	perf := timings.New(nil)
	s.meas = perf.StartSpan("", "")
}

func (s *backendSuite) TearDownTest(c *C) {
	s.udevadmCmd.Restore()

	s.BackendSuite.TearDownTest(c)
}

// Tests for Setup() and Remove()
func (s *backendSuite) TestName(c *C) {
	c.Check(s.Backend.Name(), Equals, interfaces.SecurityUDev)
}

func (s *backendSuite) TestInstallingSnapWritesAndLoadsRules(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		s.udevadmCmd.ForgetCalls()
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
		// file called "70-snap.sambda.rules" was created
		c.Check(fname, testutil.FilePresent)
		// and the device file
		c.Check(cgroupFname, testutil.FilePresent)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestInstallingSnapWithHookWritesAndLoadsRules(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	s.Iface.UDevPermanentPlugCallback = func(spec *udev.Specification, slot *snap.PlugInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		s.udevadmCmd.ForgetCalls()
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.HookYaml, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.foo.rules")

		// Verify that "70-snap.foo.rules" was created.
		_, err := os.Stat(fname)
		c.Check(err, IsNil)

		// Verify that udevadm was used to reload rules and re-run triggers.
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestSecurityIsStable(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		appSet, err := interfaces.NewSnapAppSet(snapInfo, nil)
		c.Assert(err, IsNil)
		s.udevadmCmd.ForgetCalls()
		err = s.Backend.Setup(appSet, opts, interfaces.SetupContext{Reason: interfaces.SnapSetupReasonOther}, s.Repo, s.meas)
		c.Assert(err, IsNil)
		// rules are not re-loaded when nothing changes
		c.Check(s.udevadmCmd.Calls(), HasLen, 0)
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestRemovingSnapRemovesAndReloadsRules(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		// both files present
		c.Check(fname, testutil.FilePresent)
		c.Check(cgroupFname, testutil.FilePresent)
		s.udevadmCmd.ForgetCalls()
		s.RemoveSnap(c, snapInfo)
		// file called "70-snap.sambda.rules" was removed
		c.Check(fname, testutil.FileAbsent)
		// and so was the device file
		c.Check(cgroupFname, testutil.FileAbsent)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
	}
}

func (s *backendSuite) TestUpdatingSnapToOneWithMoreApps(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet(createSnippetForApps(slot.Apps))
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		s.udevadmCmd.ForgetCalls()
		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlV1WithNmbd, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" was created
		_, err := os.Stat(fname)
		c.Check(err, IsNil)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestUpdatingSnapToOneWithMoreHooks(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet(createSnippetForApps(slot.Apps))
		return nil
	}
	s.Iface.UDevPermanentPlugCallback = func(spec *udev.Specification, slot *snap.PlugInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		s.udevadmCmd.ForgetCalls()
		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlWithHook, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")

		// Verify that "70-snap.samba.rules" was created
		_, err := os.Stat(fname)
		c.Check(err, IsNil)

		// Verify that udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestUpdatingSnapToOneWithFewerApps(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet(createSnippetForApps(slot.Apps))
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1WithNmbd, 0)
		s.udevadmCmd.ForgetCalls()
		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" still exists
		_, err := os.Stat(fname)
		c.Check(err, IsNil)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestUpdatingSnapToOneWithFewerHooks(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet(createSnippetForApps(slot.Apps))
		return nil
	}
	s.Iface.UDevPermanentPlugCallback = func(spec *udev.Specification, slot *snap.PlugInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlWithHook, 0)
		s.udevadmCmd.ForgetCalls()
		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" still exists
		_, err := os.Stat(fname)
		c.Check(err, IsNil)
		// Verify that udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestCombineSnippetsWithActualSnippets(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		if opts.DevMode || opts.Classic {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# udev tagging/device cgroups disabled with non-strict mode snaps\n#sample\n")
		} else {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample\n")
		}
		stat, err := os.Stat(fname)
		c.Assert(err, IsNil)
		c.Check(stat.Mode(), Equals, os.FileMode(0644))

		cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
		if !opts.DevMode && !opts.Classic {
			c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n")
		} else {
			c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n"+
				"# snap uses non-strict confinement.\n"+
				"non-strict=true\n",
			)
		}

		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestControlsDeviceCgroup(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		spec.SetControlsDeviceCgroup()
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		c.Check(fname, testutil.FileAbsent)
		cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
		if !opts.DevMode && !opts.Classic {
			c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n"+
				"# snap is allowed to manage own device cgroup.\n"+
				"self-managed=true\n",
			)
		} else {
			c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n"+
				"# snap is allowed to manage own device cgroup.\n"+
				"self-managed=true\n"+
				"# snap uses non-strict confinement.\n"+
				"non-strict=true\n",
			)
		}
		c.Check(s.udevadmCmd.Calls(), HasLen, 0)
		s.RemoveSnap(c, snapInfo)
		c.Check(cgroupFname, testutil.FileAbsent)
		c.Check(s.udevadmCmd.Calls(), HasLen, 0)
	}
}

func (s *backendSuite) TestControlsDeviceCgroupCleansUpRules(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		spec.SetControlsDeviceCgroup()
		return nil
	}
	fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	c.Assert(os.MkdirAll(dirs.SnapUdevRulesDir, 0755), IsNil)
	c.Assert(os.WriteFile(fname, nil, 0644), IsNil)
	c.Check(fname, testutil.FilePresent)
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	// rules file got removed
	c.Check(fname, testutil.FileAbsent)
	// since rules were removed, udev was triggered
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
		{"udevadm", "settle", "--timeout=10"},
	})
	// and we have the cgroup flag
	cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
	c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n"+
		"# snap is allowed to manage own device cgroup.\n"+
		"self-managed=true\n",
	)
	s.udevadmCmd.ForgetCalls()
	// remove
	s.RemoveSnap(c, snapInfo)
	c.Check(cgroupFname, testutil.FileAbsent)
	// no calls to udev this time
	c.Check(s.udevadmCmd.Calls(), HasLen, 0)
}

func (s *backendSuite) TestDeviceCgroupAlwaysPresent(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
	c.Assert(os.MkdirAll(dirs.SnapCgroupPolicyDir, 0755), IsNil)
	c.Assert(os.WriteFile(cgroupFname, nil, 0644), IsNil)
	c.Check(cgroupFname, testutil.FilePresent)
	fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	// device cgroup self manage flag is gone now
	c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n")
	// and we have the rules file
	c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample\n")
	// and udev was called
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
		{"udevadm", "settle", "--timeout=10"},
	})

	s.RemoveSnap(c, snapInfo)
}

func (s *backendSuite) TestCombineSnippetsWithActualSnippetsWithNewline(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample1\nsample2")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		if opts.DevMode || opts.Classic {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# udev tagging/device cgroups disabled with non-strict mode snaps\n#sample1\n#sample2\n")
		} else {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample1\nsample2\n")
		}
		stat, err := os.Stat(fname)
		c.Assert(err, IsNil)
		c.Check(stat.Mode(), Equals, os.FileMode(0644))
		s.RemoveSnap(c, snapInfo)
	}
}
func (s *backendSuite) TestCombineSnippetsWithActualSnippetsWhenPlugNoApps(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentPlugCallback = func(spec *udev.Specification, slot *snap.PlugInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.PlugNoAppsYaml, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.foo.rules")
		if opts.DevMode || opts.Classic {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# udev tagging/device cgroups disabled with non-strict mode snaps\n#sample\n")
		} else {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample\n")
		}
		stat, err := os.Stat(fname)
		c.Assert(err, IsNil)
		c.Check(stat.Mode(), Equals, os.FileMode(0644))
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestCombineSnippetsWithActualSnippetsWhenSlotNoApps(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SlotNoAppsYaml, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.foo.rules")
		if opts.DevMode || opts.Classic {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# udev tagging/device cgroups disabled with non-strict mode snaps\n#sample\n")
		} else {
			c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample\n")
		}
		stat, err := os.Stat(fname)
		c.Assert(err, IsNil)
		c.Check(stat.Mode(), Equals, os.FileMode(0644))
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestCombineSnippetsWithoutAnySnippets(c *C) {
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		_, err := os.Stat(fname)
		// Without any snippets, there the .rules file is not created.
		c.Check(os.IsNotExist(err), Equals, true)
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestUpdatingSnapToOneWithoutSlots(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		s.udevadmCmd.ForgetCalls()
		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlV1NoSlot, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" was removed
		_, err := os.Stat(fname)
		c.Check(os.IsNotExist(err), Equals, true)
		// Verify that udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			// FIXME: temporary until spec.TriggerSubsystem() can
			// be called during disconnect
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestUpdatingSnapWithoutSlotsToOneWithoutSlots(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1NoSlot, 0)
		// file called "70-snap.sambda.rules" does not exist
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		_, err := os.Stat(fname)
		c.Check(os.IsNotExist(err), Equals, true)
		s.udevadmCmd.ForgetCalls()

		snapInfo = s.UpdateSnap(c, snapInfo, opts, ifacetest.SambaYamlV1WithNmbdNoSlot, 0)
		// file called "70-snap.sambda.rules" still does not exist
		_, err = os.Stat(fname)
		c.Check(os.IsNotExist(err), Equals, true)
		// Verify that udevadm was used to reload rules and re-run triggers
		c.Check(len(s.udevadmCmd.Calls()), Equals, 0)
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestInstallingSnapWritesAndLoadsRulesWithInputSubsystem(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input")
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		s.udevadmCmd.ForgetCalls()
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" was created
		_, err := os.Stat(fname)
		c.Check(err, IsNil)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			{"udevadm", "trigger", "--subsystem-match=input"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestInstallingSnapWritesAndLoadsRulesWithInputJoystickSubsystem(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input/joystick")
		spec.AddSnippet("sample")
		return nil
	}
	for _, opts := range testedConfinementOpts {
		s.udevadmCmd.ForgetCalls()
		snapInfo := s.InstallSnap(c, opts, "", ifacetest.SambaYamlV1, 0)
		fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
		// file called "70-snap.sambda.rules" was created
		_, err := os.Stat(fname)
		c.Check(err, IsNil)
		// udevadm was used to reload rules and re-run triggers
		c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
			{"udevadm", "control", "--reload"},
			{"udevadm", "trigger", "--subsystem-nomatch=input"},
			{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
			{"udevadm", "settle", "--timeout=10"},
		})
		s.RemoveSnap(c, snapInfo)
	}
}

func (s *backendSuite) TestSandboxFeatures(c *C) {
	restore := cgroup.MockVersion(cgroup.V1, nil)
	defer restore()

	c.Assert(s.Backend.SandboxFeatures(), DeepEquals, []string{
		"tagging",
		"device-filtering",
		"device-cgroup-v1",
	})

	restore = cgroup.MockVersion(cgroup.V2, nil)
	defer restore()
	c.Assert(s.Backend.SandboxFeatures(), DeepEquals, []string{
		"tagging",
		"device-filtering",
		"device-cgroup-v2",
	})
}

func (s *backendSuite) TestPreseed(c *C) {
	err := s.Backend.Initialize(&interfaces.SecurityBackendOptions{
		Preseed: true,
	})
	c.Assert(err, IsNil)

	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	cgroupFname := filepath.Join(dirs.SnapCgroupPolicyDir, "snap.samba.device")
	c.Assert(os.MkdirAll(dirs.SnapCgroupPolicyDir, 0755), IsNil)
	c.Assert(os.WriteFile(cgroupFname, nil, 0644), IsNil)
	c.Check(cgroupFname, testutil.FilePresent)
	fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	// device cgroup self manage flag is gone now
	c.Check(cgroupFname, testutil.FileEquals, "# This file is automatically generated.\n")
	// and we have the rules file
	c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\nsample\n")

	c.Check(s.udevadmCmd.Calls(), HasLen, 0)
}

func (s *backendSuite) TestRemoveSkipsDeviceCgroupsWhenPreseeding(c *C) {
	c.Assert(s.Backend.Initialize(&interfaces.SecurityBackendOptions{Preseed: true}), IsNil)

	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	rulesPath := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	policyPath := cgroup.SnapDeviceFile("snap.samba")
	c.Assert(rulesPath, testutil.FilePresent)
	c.Assert(policyPath, testutil.FilePresent)

	restore := udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error {
		c.Error("live device cgroups must not be removed during preseeding")
		return nil
	})
	defer restore()

	c.Assert(s.Backend.Remove(snapInfo.InstanceName()), IsNil)
	c.Check(rulesPath, testutil.FileAbsent)
	c.Check(policyPath, testutil.FileAbsent)
	c.Check(s.udevadmCmd.Calls(), HasLen, 0)
}

func (s *backendSuite) TestRemoveSkipsDeviceCgroupsInContainer(c *C) {
	detectCmd := testutil.MockCommand(c, "systemd-detect-virt", "exit 0")
	defer detectCmd.Restore()
	c.Assert(s.Backend.Initialize(nil), IsNil)

	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	rulesPath := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	policyPath := cgroup.SnapDeviceFile("snap.samba")
	c.Assert(rulesPath, testutil.FilePresent)
	c.Assert(policyPath, testutil.FilePresent)

	restore := udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error {
		c.Error("live device cgroups must not be removed in containers")
		return nil
	})
	defer restore()

	c.Assert(s.Backend.Remove(snapInfo.InstanceName()), IsNil)
	c.Check(rulesPath, testutil.FileAbsent)
	c.Check(policyPath, testutil.FileAbsent)
	c.Check(s.udevadmCmd.Calls(), HasLen, 0)
}

func (s *backendSuite) TestRemovingSnapWithInputSubsystemTriggersInputReload(c *C) {
	// NOTE: Hand out a permanent snippet and input subsystem trigger so that
	// the trigger is recorded in the rules file on install.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input")
		spec.AddSnippet("sample")
		return nil
	}
	// Install in strict mode — the trigger comment is only written when rules
	// are active (not devmode/classic without jailmode).
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	s.udevadmCmd.ForgetCalls()
	s.RemoveSnap(c, snapInfo)
	// Removal must trigger the input subsystem so that input devices have
	// the snap's tag removed from their udev database entries.
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		{"udevadm", "trigger", "--subsystem-match=input"},
		{"udevadm", "settle", "--timeout=10"},
	})
}

func (s *backendSuite) TestRemovingSnapWithInputKeySubsystemTriggersInputKeyReload(c *C) {
	// NOTE: Hand out a permanent snippet and input/key subsystem trigger.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input/key")
		spec.AddSnippet("sample")
		return nil
	}
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	s.udevadmCmd.ForgetCalls()
	s.RemoveSnap(c, snapInfo)
	// Removal must trigger the input/key subsystem so that key devices have
	// the snap's tag removed from their udev database entries.
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		{"udevadm", "trigger", "--property-match=ID_INPUT_KEY=1", "--property-match=ID_INPUT_KEYBOARD!=1"},
		{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
		{"udevadm", "settle", "--timeout=10"},
	})
}

func (s *backendSuite) TestRemovingSnapWithInputJoystickSubsystemTriggersJoystickReload(c *C) {
	// NOTE: Hand out a permanent snippet and input/joystick subsystem trigger.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input/joystick")
		spec.AddSnippet("sample")
		return nil
	}
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	s.udevadmCmd.ForgetCalls()
	s.RemoveSnap(c, snapInfo)
	// Removal must trigger the joystick property so that joystick devices have
	// the snap's tag removed from their udev database entries.
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
		{"udevadm", "settle", "--timeout=10"},
	})
}

func (s *backendSuite) TestSetupWritesSubsystemTriggersInRulesFileForStrictSnap(c *C) {
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input")
		spec.AddSnippet("sample")
		return nil
	}
	s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)
	fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# subsystem-triggers: [\"input\"]\nsample\n")
}

func (s *backendSuite) TestSetupDoesNotWriteSubsystemTriggersInRulesFileForNonStrictSnap(c *C) {
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.TriggerSubsystem("input")
		spec.AddSnippet("sample")
		return nil
	}
	s.InstallSnap(c, interfaces.ConfinementOptions{DevMode: true}, "", ifacetest.SambaYamlV1, 0)
	fname := filepath.Join(dirs.SnapUdevRulesDir, "70-snap.samba.rules")
	c.Check(fname, testutil.FileEquals, "# This file is automatically generated.\n# udev tagging/device cgroups disabled with non-strict mode snaps\n#sample\n")
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWhenFileAbsent(c *C) {
	triggers := udev.ReadRulesSubsystemTriggers(filepath.Join(c.MkDir(), "nonexistent.rules"))
	c.Check(triggers, IsNil)
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithOpenError(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("the test cannot be run by the root user")
	}
	logbuf, restore := logger.MockLogger()
	defer restore()
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n"), 0000), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
	c.Check(logbuf.String(), testutil.Contains, "cannot open udev rules file")
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithScannerError(c *C) {
	logbuf, restore := logger.MockLogger()
	defer restore()
	path := filepath.Join(c.MkDir(), "test.rules")
	// A comment line longer than bufio.MaxScanTokenSize (64KiB) causes scanner.Err() != nil.
	longLine := append([]byte{'#'}, bytes.Repeat([]byte{'x'}, 64*1024+1)...)
	longLine = append(longLine, '\n')
	c.Assert(os.WriteFile(path, longLine, 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
	c.Check(logbuf.String(), testutil.Contains, "cannot read udev rules file")
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithSingleTrigger(c *C) {
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# subsystem-triggers: [\"input\"]\nsample\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), DeepEquals, []string{"input"})
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithMultipleTriggers(c *C) {
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# subsystem-triggers: [\"input\",\"input/key\"]\nsample\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), DeepEquals, []string{"input", "input/key"})
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithEmptyTriggerLine(c *C) {
	logbuf, restore := logger.MockLogger()
	defer restore()
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# subsystem-triggers: \nsample\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
	c.Check(logbuf.String(), testutil.Contains, "cannot unmarshal subsystem triggers")
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithUnknownTrigger(c *C) {
	logbuf, restore := logger.MockLogger()
	defer restore()
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# subsystem-triggers: [\"unknown\"]\nsample\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
	c.Check(logbuf.String(), testutil.Contains, `unknown subsystem trigger "unknown"`)
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithInvalidJSON(c *C) {
	logbuf, restore := logger.MockLogger()
	defer restore()
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# subsystem-triggers: not-json\nsample\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
	c.Check(logbuf.String(), testutil.Contains, "cannot unmarshal subsystem triggers")
}

func (s *backendSuite) TestReadRulesSubsystemTriggersStopsAtNonCommentLine(c *C) {
	// non-comment line before the trigger comment: function does not scan past it
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\nsome-rule\n# subsystem-triggers: [\"input\"]\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
}

func (s *backendSuite) TestReadRulesSubsystemTriggersWithNoTriggerLine(c *C) {
	// comment-only file (e.g. devmode snap) has no trigger line
	path := filepath.Join(c.MkDir(), "test.rules")
	c.Assert(os.WriteFile(path, []byte("# This file is automatically generated.\n# udev tagging/device cgroups disabled\n"), 0644), IsNil)
	c.Check(udev.ReadRulesSubsystemTriggers(path), IsNil)
}

func (s *backendSuite) TestRemoveCallsRemoveDeviceCgroup(c *C) {
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)

	lock, err := snaplock.OpenLock("samba")
	c.Assert(err, IsNil)
	defer lock.Close()

	var got naming.InstanceName
	restore := udev.MockRemoveDeviceCgroup(func(instanceName naming.InstanceName) error {
		got = instanceName
		c.Check(lock.TryLock(), Equals, osutil.ErrAlreadyLocked)
		c.Check(cgroup.SnapDeviceFile("snap.samba"), testutil.FileAbsent)
		return nil
	})
	defer restore()

	c.Assert(s.Backend.Remove(snapInfo.InstanceName()), IsNil)
	c.Check(got, Equals, naming.InstanceName("samba"))
	c.Check(lock.TryLock(), IsNil)
}

func (s *backendSuite) TestRemoveIgnoresBusyDeviceCgroup(c *C) {
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)

	var called bool
	restore := udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error {
		called = true
		return fmt.Errorf("cannot remove snap.samba: %w", cgroup.ErrDeviceCgroupV1Busy)
	})
	defer restore()

	c.Assert(s.Backend.Remove(snapInfo.InstanceName()), IsNil)
	c.Check(called, Equals, true)
}

func (s *backendSuite) TestRemovePropagatesDeviceCgroupError(c *C) {
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)

	lock, err := snaplock.OpenLock("samba")
	c.Assert(err, IsNil)
	defer lock.Close()

	mockErr := errors.New("cannot enumerate device maps for snap")
	restore := udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error {
		c.Check(lock.TryLock(), Equals, osutil.ErrAlreadyLocked)
		return mockErr
	})
	defer restore()

	err = s.Backend.Remove(snapInfo.InstanceName())
	c.Assert(err, NotNil)
	c.Check(errors.Is(err, mockErr), Equals, true)
	c.Check(lock.TryLock(), IsNil)
}

func (s *backendSuite) TestRemoveReloadsRulesWhenDeviceCgroupCleanupFails(c *C) {
	// NOTE: Hand out a permanent snippet so that .rules file is generated.
	s.Iface.UDevPermanentSlotCallback = func(spec *udev.Specification, slot *snap.SlotInfo) error {
		spec.AddSnippet("sample")
		return nil
	}
	snapInfo := s.InstallSnap(c, interfaces.ConfinementOptions{}, "", ifacetest.SambaYamlV1, 0)

	mockErr := errors.New("cannot enumerate device maps for snap")
	restore := udev.MockRemoveDeviceCgroup(func(naming.InstanceName) error {
		return mockErr
	})
	defer restore()

	s.udevadmCmd.ForgetCalls()
	err := s.Backend.Remove(snapInfo.InstanceName())
	c.Assert(err, NotNil)
	c.Check(errors.Is(err, mockErr), Equals, true)
	// the rules were still reloaded despite the cleanup error
	c.Check(s.udevadmCmd.Calls(), DeepEquals, [][]string{
		{"udevadm", "control", "--reload"},
		{"udevadm", "trigger", "--subsystem-nomatch=input"},
		// FIXME: temporary until spec.TriggerSubsystem() can
		// be called during disconnect
		{"udevadm", "trigger", "--property-match=ID_INPUT_JOYSTICK=1"},
		{"udevadm", "settle", "--timeout=10"},
	})
}
