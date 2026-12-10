// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018-2026 Canonical Ltd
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
package features_test

import (
	"os"
	"path/filepath"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/features"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/state"
)

func Test(t *testing.T) { TestingT(t) }

type featureSuite struct{}

var _ = Suite(&featureSuite{})

func (*featureSuite) TestName(c *C) {
	var tested int
	check := func(f features.SnapdFeature, name string) {
		c.Check(f.String(), Equals, name)
		tested++
	}

	check(features.ParallelInstances, "parallel-instances")
	check(features.Hotplug, "hotplug")
	check(features.UserDaemons, "user-daemons")
	check(features.HiddenSnapDataHomeDir, "hidden-snap-folder")
	check(features.MoveSnapHomeDir, "move-snap-home-dir")
	check(features.CheckDiskSpaceInstall, "check-disk-space-install")
	check(features.CheckDiskSpaceRefresh, "check-disk-space-refresh")
	check(features.CheckDiskSpaceRemove, "check-disk-space-remove")
	check(features.Confdb, "confdb")
	check(features.AppArmorPrompting, "apparmor-prompting")
	check(features.ContentCompatLabel, "content-compatibility-label")
	check(features.Clustering, "clustering")
	check(features.RemoteDeviceManagement, "remote-device-management")
	check(features.SnapDeltaFormat, "snap-delta-format")

	c.Check(tested, Equals, features.NumberOfFeatures())
	c.Check(func() { _ = features.SnapdFeature(1000).String() }, PanicMatches, "unknown feature flag code 1000")
}

func (*featureSuite) TestKnownFeatures(c *C) {
	// Check that known features have names.
	known := features.KnownFeatures()
	for _, f := range known {
		c.Check(f.String(), Not(Equals), "", Commentf("feature code: %d", int(f)))
	}
	c.Check(known, HasLen, features.NumberOfFeatures())
}

func (*featureSuite) TestIsExported(c *C) {
	var tested int
	check := func(f features.SnapdFeature, exported bool) {
		c.Check(f.IsExported(), Equals, exported)
		tested++
	}

	check(features.Hotplug, false)
	check(features.ParallelInstances, true)
	check(features.UserDaemons, false)
	check(features.HiddenSnapDataHomeDir, true)
	check(features.MoveSnapHomeDir, true)
	check(features.CheckDiskSpaceInstall, false)
	check(features.CheckDiskSpaceRefresh, false)
	check(features.CheckDiskSpaceRemove, false)
	check(features.Confdb, true)
	check(features.AppArmorPrompting, true)
	check(features.ContentCompatLabel, false)
	check(features.Clustering, false)
	check(features.RemoteDeviceManagement, false)
	check(features.SnapDeltaFormat, false)

	c.Check(tested, Equals, features.NumberOfFeatures())
}

func (*featureSuite) TestIsGraduated(c *C) {
	graduated := features.Graduated()
	c.Assert(graduated, Not(HasLen), 0)

	for _, feature := range graduated {
		c.Check(features.IsGraduated(feature), Equals, true)
	}
	c.Check(features.IsGraduated("quota-groups"), Equals, true)
	c.Check(features.IsGraduated("refresh-app-awareness-ux"), Equals, true)
	c.Check(features.IsGraduated("other-feature"), Equals, false)
}

func (*featureSuite) TestUserDaemonsSupportedCallback(c *C) {
	callback, exists := features.FeaturesSupportedCallbacks[features.UserDaemons]
	c.Assert(exists, Equals, true)

	restore1 := features.MockReleaseSystemctlSupportsUserUnits(func() bool { return false })
	defer restore1()
	supported, reason := callback()
	c.Check(supported, Equals, false)
	c.Check(reason, Matches, "user session daemons are not supported.*")

	restore2 := features.MockReleaseSystemctlSupportsUserUnits(func() bool { return true })
	defer restore2()
	supported, reason = callback()
	c.Check(supported, Equals, true)
	c.Check(reason, Equals, "")
}

func (*featureSuite) TestIsSupported(c *C) {
	fakeFeature := features.SnapdFeature(len(features.KnownFeatures()))

	// Check that feature without callback always returns true
	is, why := fakeFeature.IsSupported()
	c.Check(is, Equals, true)
	c.Check(why, Equals, "")

	var fakeSupported bool
	var fakeReason string
	restore := features.MockFeaturesSupportedCallbacks(map[features.SnapdFeature]func() (bool, string){
		fakeFeature: func() (bool, string) { return fakeSupported, fakeReason },
	})
	defer restore()

	fakeSupported = true
	fakeReason = ""
	is, why = fakeFeature.IsSupported()
	c.Check(is, Equals, true)
	c.Check(why, Equals, "")

	// Check that a non-empty reason is ignored
	fakeSupported = true
	fakeReason = "foo"
	is, why = fakeFeature.IsSupported()
	c.Check(is, Equals, true)
	c.Check(why, Equals, "")

	fakeSupported = false
	fakeReason = "foo"
	is, why = fakeFeature.IsSupported()
	c.Check(is, Equals, false)
	c.Check(why, Equals, "foo")

	// Check that unsupported value does not require reason
	fakeSupported = false
	fakeReason = ""
	is, why = fakeFeature.IsSupported()
	c.Check(is, Equals, false)
	c.Check(why, Equals, "")
}

func (*featureSuite) TestIsEnabled(c *C) {
	dirs.SetRootDir(c.MkDir())
	defer dirs.SetRootDir("")

	// If the feature file is absent then the feature is disabled.
	f := features.ParallelInstances
	c.Check(f.IsEnabled(), Equals, false)

	// If the feature file is a regular file then the feature is enabled.
	err := os.MkdirAll(dirs.FeaturesDir, 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(filepath.Join(dirs.FeaturesDir, f.String()), nil, 0644)
	c.Assert(err, IsNil)
	c.Check(f.IsEnabled(), Equals, true)

	// Features that are not exported cannot be queried.
	c.Check(features.Hotplug.IsEnabled, PanicMatches, `cannot check if feature "hotplug" is enabled because that feature is not exported`)
}

func (*featureSuite) TestIsEnabledWhenUnset(c *C) {
	var tested int
	check := func(f features.SnapdFeature, enabledUnset bool) {
		c.Check(f.IsEnabledWhenUnset(), Equals, enabledUnset)
		tested++
	}

	check(features.ParallelInstances, true)
	check(features.Hotplug, false)
	check(features.UserDaemons, false)
	check(features.HiddenSnapDataHomeDir, false)
	check(features.MoveSnapHomeDir, false)
	check(features.CheckDiskSpaceInstall, false)
	check(features.CheckDiskSpaceRefresh, false)
	check(features.CheckDiskSpaceRemove, false)
	check(features.Confdb, false)
	check(features.AppArmorPrompting, false)
	check(features.ContentCompatLabel, false)
	check(features.Clustering, false)
	check(features.RemoteDeviceManagement, false)
	check(features.SnapDeltaFormat, false)

	c.Check(tested, Equals, features.NumberOfFeatures())
}

func (*featureSuite) TestControlFile(c *C) {
	c.Check(features.ParallelInstances.ControlFile(), Equals, "/var/lib/snapd/features/parallel-instances")
	c.Check(features.HiddenSnapDataHomeDir.ControlFile(), Equals, "/var/lib/snapd/features/hidden-snap-folder")
	c.Check(features.MoveSnapHomeDir.ControlFile(), Equals, "/var/lib/snapd/features/move-snap-home-dir")
	c.Check(features.Confdb.ControlFile(), Equals, "/var/lib/snapd/features/confdb")
	c.Check(features.AppArmorPrompting.ControlFile(), Equals, "/var/lib/snapd/features/apparmor-prompting")
	// Features that are not exported don't have a control file.
	c.Check(features.Hotplug.ControlFile, PanicMatches, `cannot compute the control file of feature "hotplug" because that feature is not exported`)
}

func (*featureSuite) TestConfigOption(c *C) {
	snapName, configName := features.Hotplug.ConfigOption()
	c.Check(snapName, Equals, "core")
	c.Check(configName, Equals, "experimental.hotplug")
}

func (s *featureSuite) TestFlag(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	tr := config.NewTransaction(st)

	// Feature flags have a value even if unset.
	flag, err := features.Flag(tr, features.Hotplug)
	c.Assert(err, IsNil)
	c.Check(flag, Equals, false)

	// Feature flags can be disabled.
	c.Assert(tr.Set("core", "experimental.hotplug", "false"), IsNil)
	flag, err = features.Flag(tr, features.Hotplug)
	c.Assert(err, IsNil)
	c.Check(flag, Equals, false)

	// Feature flags can be enabled.
	c.Assert(tr.Set("core", "experimental.hotplug", "true"), IsNil)
	flag, err = features.Flag(tr, features.Hotplug)
	c.Assert(err, IsNil)
	c.Check(flag, Equals, true)

	// Feature flags must have a well-known value.
	c.Assert(tr.Set("core", "experimental.hotplug", "banana"), IsNil)
	_, err = features.Flag(tr, features.Hotplug)
	c.Assert(err, ErrorMatches, `hotplug can only be set to 'true' or 'false', got "banana"`)
}

func (*featureSuite) TestPermanentlyDisabledFeatures(c *C) {
	f := features.GateAutoRefreshHook
	c.Check(f.IsPermanentlyDisabled(), Equals, true)
	for _, known := range features.KnownFeatures() {
		c.Check(known, Not(Equals), f)
	}

	// disabled flags should not consult configuration
	flag, err := features.Flag(nil, f)
	c.Assert(err, IsNil)
	c.Check(flag, Equals, false)
}

func (*featureSuite) TestWIPFeatures(c *C) {
	for _, tc := range []struct {
		feature features.SnapdFeature
		name    string
	}{
		{features.SeedRefresh, "seed-refresh"},
		{features.Workloads, "workloads"},
	} {
		f := tc.feature
		comment := Commentf("feature %q", tc.name)
		c.Check(f.IsWIP(), Equals, true, comment)
		c.Check(f.String(), Equals, tc.name)
		c.Check(f.IsExported(), Equals, false, comment)
		c.Check(f.IsEnabledWhenUnset(), Equals, false, comment)
		for _, known := range features.KnownFeatures() {
			c.Check(known, Not(Equals), f, comment)
		}
	}
}

func (s *featureSuite) TestFlagWIP(c *C) {
	fake := features.SnapdFeature(1000)
	fakeOther := features.SnapdFeature(1001)
	defer features.MockFeatureNames(map[features.SnapdFeature]string{
		fake:      "fake-wip",
		fakeOther: "fake-wip-other",
	})()
	defer features.MockFeaturesWIP(map[features.SnapdFeature]bool{
		fake:      true,
		fakeOther: true,
	})()

	// restore the original value of SNAPD_WIP after the test cases below
	// change it
	defer features.MockFeaturesWIPEnvironment()()

	// work-in-progress features do not consult configuration
	os.Unsetenv("SNAPD_WIP")
	for _, f := range []features.SnapdFeature{fake, fakeOther} {
		flag, err := features.Flag(nil, f)
		c.Assert(err, IsNil)
		c.Check(flag, Equals, false, Commentf("SNAPD_WIP unset, feature=%s", f))
	}

	for _, tc := range []struct {
		env     string
		enabled []features.SnapdFeature
	}{
		{env: ""},
		{env: ","},
		{env: "fake-wip-other", enabled: []features.SnapdFeature{fakeOther}},
		{env: "fake-wip,fake-wip-other", enabled: []features.SnapdFeature{fake, fakeOther}},
		{env: " other , fake-wip ,", enabled: []features.SnapdFeature{fake}},
	} {
		os.Setenv("SNAPD_WIP", tc.env)

		enabled := make(map[features.SnapdFeature]bool, len(tc.enabled))
		for _, f := range tc.enabled {
			enabled[f] = true
		}

		for _, f := range []features.SnapdFeature{fake, fakeOther} {
			flag, err := features.Flag(nil, f)
			c.Assert(err, IsNil)
			c.Check(flag, Equals, enabled[f], Commentf("SNAPD_WIP=%q, feature=%s", tc.env, f))
		}
	}
}

func (s *featureSuite) TestAll(c *C) {
	// the synthetic feature ids below may overlap permanently disabled and
	// work-in-progress ids
	defer features.MockFeaturesPermanentlyDisabled(nil)()
	defer features.MockFeaturesWIP(nil)()
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	tr := config.NewTransaction(st)

	fakeFeature := features.SnapdFeature(features.NumberOfFeatures())
	fakeFeatureUnsupported := features.SnapdFeature(features.NumberOfFeatures() + 1)
	fakeFeatureUnsetNoCallback := features.SnapdFeature(features.NumberOfFeatures() + 2)
	fakeFeatureDisabled := features.SnapdFeature(features.NumberOfFeatures() + 3)
	fakeFeatureBadFlag := features.SnapdFeature(features.NumberOfFeatures() + 4)
	fakeFeatureUnsupportedUnset := features.SnapdFeature(features.NumberOfFeatures() + 5)

	restore1 := features.MockKnownFeaturesImpl(func() []features.SnapdFeature {
		return []features.SnapdFeature{fakeFeature, fakeFeatureUnsupported, fakeFeatureUnsetNoCallback, fakeFeatureDisabled, fakeFeatureBadFlag, fakeFeatureUnsupportedUnset}
	})
	defer restore1()

	restore2 := features.MockFeatureNames(map[features.SnapdFeature]string{
		fakeFeature:                 "fake-feature",
		fakeFeatureUnsupported:      "fake-feature-unsupported",
		fakeFeatureUnsetNoCallback:  "fake-feature-disabled",
		fakeFeatureDisabled:         "fake-feature-set-disabled",
		fakeFeatureBadFlag:          "fake-feature-bad-flag",
		fakeFeatureUnsupportedUnset: "fake-feature-unsupported-unset",
	})
	defer restore2()

	unsupportedReason := "foo"
	restore3 := features.MockFeaturesSupportedCallbacks(map[features.SnapdFeature]func() (bool, string){
		fakeFeature:                 func() (bool, string) { return true, unsupportedReason },
		fakeFeatureUnsupported:      func() (bool, string) { return false, unsupportedReason },
		fakeFeatureDisabled:         func() (bool, string) { return true, unsupportedReason },
		fakeFeatureBadFlag:          func() (bool, string) { return true, unsupportedReason },
		fakeFeatureUnsupportedUnset: func() (bool, string) { return false, unsupportedReason },
	})
	defer restore3()

	// Enable the two enabled fake features
	c.Assert(tr.Set("core", "experimental."+fakeFeature.String(), "true"), IsNil)
	c.Assert(tr.Set("core", "experimental."+fakeFeatureUnsupported.String(), "true"), IsNil)
	c.Assert(tr.Set("core", "experimental."+fakeFeatureDisabled.String(), "false"), IsNil)
	c.Assert(tr.Set("core", "experimental."+fakeFeatureBadFlag.String(), "banana"), IsNil)

	allFeaturesInfo := features.All(tr)

	c.Assert(len(allFeaturesInfo), Equals, 5)

	// Feature flags are included even if value unset
	fakeFeatureInfo, exists := allFeaturesInfo[fakeFeatureUnsetNoCallback.String()]
	c.Assert(exists, Equals, true)
	// Feature flags are supported even if no callback defined.
	c.Check(fakeFeatureInfo.Supported, Equals, true)
	// Feature flags have a value even if unset.
	c.Check(fakeFeatureInfo.Enabled, Equals, false)

	// A feature can be both unset and unsupported
	fakeFeatureInfo, exists = allFeaturesInfo[fakeFeatureUnsupportedUnset.String()]
	c.Assert(exists, Equals, true)
	c.Check(fakeFeatureInfo.Supported, Equals, false)
	c.Check(fakeFeatureInfo.Enabled, Equals, false)

	// Feature flags with defined supported callbacks work correctly.

	// Feature flags can be enabled but unsupported.
	fakeFeatureInfo, exists = allFeaturesInfo[fakeFeatureUnsupported.String()]
	c.Assert(exists, Equals, true)
	// Callbacks which return false result in Supported: false
	c.Check(fakeFeatureInfo.Supported, Equals, false)
	c.Check(fakeFeatureInfo.UnsupportedReason, Matches, unsupportedReason)
	c.Check(fakeFeatureInfo.Enabled, Equals, true)

	// Callbacks which return true result in Supported: true
	fakeFeatureInfo, exists = allFeaturesInfo[fakeFeature.String()]
	c.Assert(exists, Equals, true)
	c.Check(fakeFeatureInfo.Supported, Equals, true)
	c.Check(fakeFeatureInfo.UnsupportedReason, Equals, "")
	c.Check(fakeFeatureInfo.Enabled, Equals, true)

	// Feature flags can be disabled but supported.
	fakeFeatureInfo, exists = allFeaturesInfo[fakeFeatureDisabled.String()]
	c.Assert(exists, Equals, true)
	c.Check(fakeFeatureInfo.Supported, Equals, true)
	c.Check(fakeFeatureInfo.UnsupportedReason, Equals, "")
	c.Check(fakeFeatureInfo.Enabled, Equals, false)

	// Feature flags with bad values are omitted, even if supported.
	fakeFeatureInfo, exists = allFeaturesInfo[fakeFeatureBadFlag.String()]
	c.Assert(exists, Equals, false)
}
