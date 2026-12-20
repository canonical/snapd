// -*- Mode: Go; indent-tabs-mode: t -*-
//go:build !nomanagers

/*
 * Copyright (C) 2016 Canonical Ltd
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

package configstate_test

import (
	"fmt"
	"strings"
	"time"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/features"
	"github.com/snapcore/snapd/gadget"
	"github.com/snapcore/snapd/overlord"
	"github.com/snapcore/snapd/overlord/configstate"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/configstate/configcore"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/overlord/swfeats/swfeatstest"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/sysconfig"
	"github.com/snapcore/snapd/testutil"
)

type tasksetsSuite struct {
	state *state.State
}

var (
	_ = Suite(&tasksetsSuite{})
	_ = Suite(&configcoreHijackSuite{})
	_ = Suite(&miscSuite{})
	_ = Suite(&earlyConfigSuite{})
)

func (s *tasksetsSuite) SetUpTest(c *C) {
	s.state = state.New(nil)
}

var configureTests = []struct {
	patch       map[string]any
	optional    bool
	ignoreError bool
	useDefaults bool
}{{
	patch:       nil,
	optional:    true,
	ignoreError: false,
}, {
	patch:       map[string]any{},
	optional:    true,
	ignoreError: false,
}, {
	patch:       map[string]any{"foo": "bar"},
	optional:    false,
	ignoreError: false,
}, {
	patch:       nil,
	optional:    true,
	ignoreError: true,
}, {
	patch:       nil,
	optional:    true,
	ignoreError: true,
	useDefaults: true,
}}

func (s *tasksetsSuite) TestConfigureInstalled(c *C) {
	s.state.Lock()
	snapstate.Set(s.state, "test-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "test-snap", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: "app",
	})
	s.state.Unlock()

	for _, test := range configureTests {
		var flags int
		if test.ignoreError {
			flags |= snapstate.IgnoreHookError
		}
		if test.useDefaults {
			flags |= snapstate.UseConfigDefaults
		}

		s.state.Lock()
		taskset := configstate.Configure(s.state, "test-snap", test.patch, flags)
		s.state.Unlock()

		tasks := taskset.Tasks()
		c.Assert(tasks, HasLen, 1)
		task := tasks[0]

		c.Assert(task.Kind(), Equals, "run-hook")

		summary := `Run configure hook of "test-snap" snap`
		if test.optional {
			summary += " if present"
		}
		c.Assert(task.Summary(), Equals, summary)

		var hooksup hookstate.HookSetup
		s.state.Lock()
		err := task.Get("hook-setup", &hooksup)
		s.state.Unlock()
		c.Check(err, IsNil)

		c.Assert(hooksup.Snap, Equals, "test-snap")
		c.Assert(hooksup.Hook, Equals, "configure")
		c.Assert(hooksup.Optional, Equals, test.optional)
		c.Assert(hooksup.IgnoreError, Equals, test.ignoreError)
		c.Assert(hooksup.Timeout, Equals, 5*time.Minute)

		context, err := hookstate.NewContext(task, task.State(), &hooksup, nil, "")
		c.Check(err, IsNil)
		c.Check(context.InstanceName().String(), Equals, "test-snap")
		c.Check(context.SnapRevision(), Equals, snap.Revision{})
		c.Check(context.HookName(), Equals, "configure")

		var patch map[string]any
		var useDefaults bool
		context.Lock()
		context.Get("use-defaults", &useDefaults)
		err = context.Get("patch", &patch)
		context.Unlock()
		if len(test.patch) > 0 {
			c.Check(err, IsNil)
			c.Check(patch, DeepEquals, test.patch)
		} else {
			c.Check(err, testutil.ErrorIs, state.ErrNoState)
			c.Check(patch, IsNil)
		}
		c.Check(useDefaults, Equals, test.useDefaults)
	}
}

func (s *tasksetsSuite) TestConfigureInstalledConflict(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.Set(s.state, "test-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "test-snap", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: "app",
	})

	ts, err := snapstate.Disable(s.state, "test-snap")
	c.Assert(err, IsNil)
	chg := s.state.NewChange("other-change", "...")
	chg.AddAll(ts)

	patch := map[string]any{"foo": "bar"}
	_, err = configstate.ConfigureInstalled(s.state, "test-snap", patch, 0)
	c.Check(err, ErrorMatches, `snap "test-snap" has "other-change" change in progress`)
}

func (s *tasksetsSuite) TestConfigureNotInstalled(c *C) {
	patch := map[string]any{"foo": "bar"}
	s.state.Lock()
	defer s.state.Unlock()

	_, err := configstate.ConfigureInstalled(s.state, "test-snap", patch, 0)
	c.Check(err, ErrorMatches, `snap "test-snap" is not installed`)

	// core can be configure before being installed
	_, err = configstate.ConfigureInstalled(s.state, "core", patch, 0)
	c.Check(err, IsNil)
}

func (s *tasksetsSuite) TestConfigureInstalledDenyBases(c *C) {
	patch := map[string]any{"foo": "bar"}
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.Set(s.state, "test-base", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "test-base", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: "base",
	})

	_, err := configstate.ConfigureInstalled(s.state, "test-base", patch, 0)
	c.Check(err, ErrorMatches, `cannot configure snap "test-base" because it is of type 'base'`)
}

func (s *tasksetsSuite) TestConfigureInstalledDenySnapd(c *C) {
	patch := map[string]any{"foo": "bar"}
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: "snapd",
	})

	_, err := configstate.ConfigureInstalled(s.state, "snapd", patch, 0)
	c.Check(err, ErrorMatches, `cannot configure the "snapd" snap, please use "system" instead`)
}

func (s *tasksetsSuite) TestDefaultConfigure(c *C) {
	s.state.Lock()
	snapstate.Set(s.state, "test-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "test-snap", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: "app",
	})

	taskset := configstate.DefaultConfigure(s.state, "test-snap")
	s.state.Unlock()

	tasks := taskset.Tasks()
	c.Assert(tasks, HasLen, 1)
	task := tasks[0]
	c.Check(task.Kind(), Equals, "run-hook")
	c.Check(task.Summary(), Equals, `Run default-configure hook of "test-snap" snap if present`)

	var hooksup hookstate.HookSetup
	s.state.Lock()
	err := task.Get("hook-setup", &hooksup)
	s.state.Unlock()
	c.Assert(err, IsNil)
	expectedHookSetup := hookstate.HookSetup{
		Snap:        "test-snap",
		Revision:    snap.Revision{},
		Hook:        "default-configure",
		Timeout:     5 * time.Minute,
		Optional:    true,
		Always:      false,
		IgnoreError: false,
	}
	c.Assert(hooksup, DeepEquals, expectedHookSetup)

	context, err := hookstate.NewContext(task, task.State(), &hooksup, nil, "")
	c.Check(err, IsNil)
	c.Check(context.InstanceName().String(), Equals, "test-snap")
	c.Check(context.SnapRevision(), Equals, snap.Revision{})
	c.Check(context.HookName(), Equals, "default-configure")

	var patch map[string]any
	var useDefaults bool
	context.Lock()
	context.Get("use-defaults", &useDefaults)
	err = context.Get("patch", &patch)
	context.Unlock()
	// useDefaults is not set because it is implicit to the default-configure hook
	c.Check(useDefaults, Equals, false)
	c.Check(err, testutil.ErrorIs, state.ErrNoState)
	c.Check(patch, IsNil)
}

type configcoreHijackSuite struct {
	testutil.BaseTest

	o     *overlord.Overlord
	state *state.State
}

func (s *configcoreHijackSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	s.o = overlord.Mock()
	s.state = s.o.State()
	hookMgr, err := hookstate.Manager(s.state, s.o.TaskRunner())
	c.Assert(err, IsNil)
	s.o.AddManager(hookMgr)
	r := configstate.MockConfigcoreExportExperimentalFlags(func(_ configcore.ConfGetter) error {
		return nil
	})
	s.AddCleanup(r)

	err = configstate.Init(s.state, hookMgr)
	c.Assert(err, IsNil)
	s.o.AddManager(s.o.TaskRunner())

	r = snapstatetest.MockDeviceModel(makeModel(nil))
	s.AddCleanup(r)

}

func (s *configcoreHijackSuite) TestConfigMngrInitHomeDirs(c *C) {
	s.o = overlord.Mock()
	s.state = s.o.State()
	hookMgr, err := hookstate.Manager(s.state, s.o.TaskRunner())
	c.Assert(err, IsNil)
	s.state.Lock()
	t := config.NewTransaction(s.state)
	c.Assert(t.Set("core", "homedirs", "/home,/home/department,/users,/users/seniors"), IsNil)
	t.Commit()
	s.state.Unlock()
	err = configstate.Init(s.state, hookMgr)
	c.Assert(err, IsNil)
	snapHomeDirs := []string{"/home", "/home/department", "/users", "/users/seniors"}
	c.Check(dirs.SnapHomeDirs(), DeepEquals, snapHomeDirs)
}

func (s *configcoreHijackSuite) TestConfigMngrInitPreservesSnapDeltaFormatWithoutMigration(c *C) {
	for _, tc := range []struct {
		flag    any
		formats any
	}{
		{},
		{flag: true},
		{flag: false},
		{formats: "snap-1-1-xdelta3,xdelta3"},
		{flag: true, formats: "xdelta3"},
		{flag: false, formats: "snap-1-1-xdelta3"},
		{flag: true, formats: "future-format"},
		{flag: "invalid"},
	} {
		o := overlord.Mock()
		st := o.State()
		hookMgr, err := hookstate.Manager(st, o.TaskRunner())
		c.Assert(err, IsNil)
		st.Lock()
		tr := config.NewTransaction(st)
		if tc.flag != nil {
			c.Assert(tr.Set("core", "experimental.snap-delta-format", tc.flag), IsNil)
		}
		if tc.formats != nil {
			c.Assert(tr.Set("core", "refresh.delta-formats", tc.formats), IsNil)
		}
		tr.Commit()
		st.Unlock()
		c.Assert(configstate.Init(st, hookMgr), IsNil)

		st.Lock()
		var formats any
		err = config.NewTransaction(st).Get("core", "refresh.delta-formats", &formats)
		if tc.formats == nil {
			c.Check(config.IsNoOption(err), Equals, true)
			if tc.flag == nil {
				cfg, err := config.GetSnapConfig(st, "core")
				c.Check(err, IsNil)
				c.Check(cfg, IsNil)
			}
		} else {
			c.Check(err, IsNil)
			c.Check(formats, Equals, tc.formats)
		}
		var flag any
		c.Check(config.NewTransaction(st).GetMaybe("core", "experimental.snap-delta-format", &flag), IsNil)
		c.Check(flag, Equals, tc.flag)
		st.Unlock()
	}
}

func (s *configcoreHijackSuite) TestConfigMngrInitPrunesGraduatedExperimentalFeatures(c *C) {
	s.o = overlord.Mock()
	s.state = s.o.State()
	hookMgr, err := hookstate.Manager(s.state, s.o.TaskRunner())
	c.Assert(err, IsNil)

	s.state.Lock()
	t := config.NewTransaction(s.state)
	feature := features.Graduated()[0]
	c.Assert(t.Set("core", "experimental."+feature, true), IsNil)
	t.Commit()
	s.state.Unlock()

	c.Assert(configstate.Init(s.state, hookMgr), IsNil)

	s.state.Lock()
	defer s.state.Unlock()

	t = config.NewTransaction(s.state)
	var value any
	err = t.Get("core", "experimental."+feature, &value)
	c.Check(config.IsNoOption(err), Equals, true)
}

func (s *configcoreHijackSuite) TestConfigMngrInitMigratesDiskSpaceBeforePruningFlags(c *C) {
	for _, feature := range []string{"check-disk-space-install", "check-disk-space-refresh", "check-disk-space-remove"} {
		for _, tc := range []struct {
			flag        any
			reservation any
			migrated    bool
			want        string
		}{
			{flag: true, want: "5242880"},
			{flag: "true", want: "5242880"},
			{flag: false},
			{flag: "false"},
			{flag: ""},
			{},
			{flag: true, reservation: 0, want: "0"},
			{flag: true, reservation: "1G", want: "1G"},
			{flag: true, migrated: true},
		} {
			comment := Commentf("feature %s, case %+v", feature, tc)
			s.o = overlord.Mock()
			s.state = s.o.State()
			hookMgr, err := hookstate.Manager(s.state, s.o.TaskRunner())
			c.Assert(err, IsNil)

			s.state.Lock()
			t := config.NewTransaction(s.state)
			c.Assert(t.Set("core", "experimental."+feature, tc.flag), IsNil)
			c.Assert(t.Set("core", "disk-reservation.size", tc.reservation), IsNil)
			if tc.migrated {
				s.state.Set("disk-space-reservation-migrated", true)
			}
			t.Commit()
			s.state.Unlock()

			c.Assert(configstate.Init(s.state, hookMgr), IsNil, comment)

			s.state.Lock()
			t = config.NewTransaction(s.state)
			var enabled bool
			c.Check(config.IsNoOption(t.Get("core", "experimental."+feature, &enabled)), Equals, true, comment)
			var migrated bool
			err = s.state.Get("disk-space-reservation-migrated", &migrated)
			if tc.migrated || tc.want == "5242880" {
				c.Check(err, IsNil, comment)
				c.Check(migrated, Equals, true, comment)
			} else {
				c.Check(err, testutil.ErrorIs, state.ErrNoState, comment)
			}
			var value any
			err = t.Get("core", "disk-reservation.size", &value)
			s.state.Unlock()
			if tc.want == "" {
				c.Check(config.IsNoOption(err), Equals, true, comment)
			} else {
				c.Assert(err, IsNil, comment)
				c.Check(fmt.Sprint(value), Equals, tc.want, comment)
			}
		}
	}
}

func (s *configcoreHijackSuite) TestConfigMngrInitInvalidDiskSpaceFlag(c *C) {
	s.o = overlord.Mock()
	s.state = s.o.State()
	hookMgr, err := hookstate.Manager(s.state, s.o.TaskRunner())
	c.Assert(err, IsNil)

	s.state.Lock()
	t := config.NewTransaction(s.state)
	c.Assert(t.Set("core", "experimental.check-disk-space-install", "invalid"), IsNil)
	t.Commit()
	s.state.Unlock()

	c.Assert(configstate.Init(s.state, hookMgr), ErrorMatches, `check-disk-space-install can only be set to 'true' or 'false', got "invalid"`)

	s.state.Lock()
	defer s.state.Unlock()
	t = config.NewTransaction(s.state)
	var value string
	c.Assert(t.Get("core", "experimental.check-disk-space-install", &value), IsNil)
	c.Check(value, Equals, "invalid")
	c.Check(config.IsNoOption(t.Get("core", "disk-reservation.size", &value)), Equals, true)
	var migrated bool
	c.Check(s.state.Get("disk-space-reservation-migrated", &migrated), testutil.ErrorIs, state.ErrNoState)
}

type witnessManager struct {
	state     *state.State
	committed bool
}

func (wm *witnessManager) Ensure() error {
	wm.state.Lock()
	defer wm.state.Unlock()
	t := config.NewTransaction(wm.state)
	var witnessCfg bool
	t.GetMaybe("core", "witness", &witnessCfg)
	if witnessCfg {
		wm.committed = true
	}
	return nil
}

func (s *configcoreHijackSuite) TestHijack(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	ts := configstate.Configure(s.state, "core", map[string]any{
		"witness": true,
	}, 0)
	c.Assert(len(ts.Tasks()), Equals, 1)
	taskID := ts.Tasks()[0].ID()

	configcoreRan := false
	witnessCfg := false
	witnessConfigcoreRun := func(dev sysconfig.Device, conf configcore.RunTransaction) error {
		// called with no state lock!
		conf.State().Lock()
		defer conf.State().Unlock()
		err := conf.Get("core", "witness", &witnessCfg)
		c.Assert(err, IsNil)
		configcoreRan = true
		c.Assert(conf.Task().ID(), Equals, taskID)
		return nil
	}
	r := configstate.MockConfigcoreRun(witnessConfigcoreRun)
	defer r()

	witnessMgr := &witnessManager{
		state: s.state,
	}
	s.o.AddManager(witnessMgr)

	chg := s.state.NewChange("configure-core", "configure core")
	chg.AddAll(ts)

	// this will be run by settle helper once no more Ensure are
	// scheduled, the witnessMgr Ensure would not see the
	// committed config unless an additional Ensure Loop is
	// scheduled when committing the configuration
	observe := func() {
		c.Check(witnessCfg, Equals, true)
		c.Check(witnessMgr.committed, Equals, true)
	}

	s.state.Unlock()
	err := s.o.SettleObserveBeforeCleanups(5*time.Second, observe)
	s.state.Lock()
	c.Assert(err, IsNil)

	c.Check(chg.Err(), IsNil)
	c.Check(configcoreRan, Equals, true)
}

type miscSuite struct{}

func (s *miscSuite) TestRemappingFuncs(c *C) {
	// We don't change those.
	c.Assert(configstate.RemapSnapFromRequest("foo"), Equals, "foo")
	c.Assert(configstate.RemapSnapFromRequest("snapd"), Equals, "snapd")
	c.Assert(configstate.RemapSnapFromRequest("core"), Equals, "core")
	c.Assert(configstate.RemapSnapToResponse("foo"), Equals, "foo")
	c.Assert(configstate.RemapSnapToResponse("snapd"), Equals, "snapd")

	// This is the one we alter.
	c.Assert(configstate.RemapSnapFromRequest("system"), Equals, "core")
	c.Assert(configstate.RemapSnapToResponse("core"), Equals, "system")
}

type earlyConfigSuite struct {
	testutil.BaseTest

	state   *state.State
	rootdir string
}

func (s *earlyConfigSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)

	s.state = state.New(nil)

	s.rootdir = c.MkDir()

	dirs.SetRootDir(s.rootdir)
	s.AddCleanup(func() { dirs.SetRootDir("") })
}

func (s *earlyConfigSuite) sysConfig(c *C) {
	t := config.NewTransaction(s.state)
	err := t.Set("core", "experimental.parallel-instances", true)
	c.Assert(err, IsNil)
	err = t.Set("core", "experimental.user-daemons", true)
	c.Assert(err, IsNil)
	t.Commit()
}

func (s *earlyConfigSuite) TestEarlyConfigSeeded(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	s.sysConfig(c)
	s.state.Set("seeded", true)

	err := configstate.EarlyConfig(s.state, nil)
	c.Assert(err, IsNil)
	// parallel-instances was exported
	c.Check(features.ParallelInstances.IsEnabled(), Equals, true)
}

func (s *earlyConfigSuite) TestEarlyConfigSeededErr(c *C) {
	r := configstate.MockConfigcoreExportExperimentalFlags(func(conf configcore.ConfGetter) error {
		return fmt.Errorf("bad bad")
	})
	defer r()

	s.state.Lock()
	defer s.state.Unlock()
	s.state.Set("seeded", true)

	err := configstate.EarlyConfig(s.state, nil)
	c.Assert(err, ErrorMatches, "cannot export experimental config flags: bad bad")
}

func (s *earlyConfigSuite) TestEarlyConfigSysConfigured(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	s.sysConfig(c)

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		panic("unexpected")
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, IsNil)
	// parallel-instances was exported
	c.Check(features.ParallelInstances.IsEnabled(), Equals, true)
}

const preloadedGadgetYaml = `
defaults:
   system:
     experimental:
       parallel-instances: true
       user-daemons: true
     services:
       ssh.disable
`

func (s *earlyConfigSuite) TestEarlyConfigFromGadget(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		gi, err := gadget.InfoFromGadgetYaml([]byte(preloadedGadgetYaml), nil)
		if err != nil {
			return nil, nil, err
		}
		dev := &snapstatetest.TrivialDeviceContext{}
		return dev, gi, nil
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, IsNil)

	// parallel-instances was exported
	c.Check(features.ParallelInstances.IsEnabled(), Equals, true)
	tr := config.NewTransaction(s.state)
	ok, err := features.Flag(tr, features.ParallelInstances)
	c.Assert(err, IsNil)
	c.Check(ok, Equals, true)
	ok, err = features.Flag(tr, features.UserDaemons)
	c.Assert(err, IsNil)
	c.Check(ok, Equals, true)
	var serviceCfg map[string]any
	err = tr.Get("core", "services", &serviceCfg)
	// nothing of this was set
	c.Assert(config.IsNoOption(err), Equals, true)
}

func (s *earlyConfigSuite) TestEarlyConfigDefaultEnabledExperimentalFeature(c *C) {
	// Mock parallel-instances as enabled when unset so that setting it
	// triggers the default-enabled experimental warning path in
	// warnExperimentalChange, which locks the state.
	restore := features.MockFeaturesEnabledWhenUnset(map[features.SnapdFeature]bool{
		features.ParallelInstances: true,
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	const gadgetYaml = `
defaults:
   system:
     experimental:
       parallel-instances: true
`
	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		gi, err := gadget.InfoFromGadgetYaml([]byte(gadgetYaml), nil)
		if err != nil {
			return nil, nil, err
		}
		dev := &snapstatetest.TrivialDeviceContext{}
		return dev, gi, nil
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, IsNil)

	// The warning was recorded.
	msg := "feature parallel-instances is enabled by default and will be permanently enabled in a future release"
	warnings := s.state.AllWarnings()
	var warningStrings []string
	for _, w := range warnings {
		warningStrings = append(warningStrings, w.String())
	}
	c.Check(strings.Join(warningStrings, "\n"), testutil.Contains, msg)

	// The config was committed.
	tr := config.NewTransaction(s.state)
	ok, err := features.Flag(tr, features.ParallelInstances)
	c.Assert(err, IsNil)
	c.Check(ok, Equals, true)
}

func (s *earlyConfigSuite) TestEarlyConfigFromGadgetErr(c *C) {
	defer configstate.MockConfigcoreEarly(func(sysconfig.Device, configcore.RunTransaction, map[string]any) error {
		return fmt.Errorf("boom")
	})()

	s.state.Lock()
	defer s.state.Unlock()

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		return nil, &gadget.Info{}, nil
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, ErrorMatches, "boom")
}

func (s *earlyConfigSuite) TestEarlyConfigNoHookTask(c *C) {
	defer configstate.MockConfigcoreEarly(func(dev sysconfig.Device, cfg configcore.RunTransaction, vals map[string]any) error {
		c.Assert(cfg.Task(), IsNil)
		return nil
	})()

	s.state.Lock()
	defer s.state.Unlock()

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		return nil, &gadget.Info{}, nil
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, IsNil)
}

func (s *earlyConfigSuite) TestEarlyConfigPreloadGadgetErr(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		return nil, nil, fmt.Errorf("cannot load gadget")
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, ErrorMatches, "cannot load gadget")
}

func (s *earlyConfigSuite) TestEarlyConfigNoGadget(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	preloadGadget := func() (sysconfig.Device, *gadget.Info, error) {
		return nil, nil, state.ErrNoState
	}

	err := configstate.EarlyConfig(s.state, preloadGadget)
	c.Assert(err, IsNil)

	sysCfg, err := config.GetSnapConfig(s.state, "core")
	c.Assert(err, IsNil)
	c.Check(sysCfg, IsNil)
}

func (s *earlyConfigSuite) TestEnsureLoopLogging(c *C) {
	swfeatstest.CheckEnsureLoopLogging("configmgr.go", c, false)
}
