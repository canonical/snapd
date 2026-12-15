// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2017-2024 Canonical Ltd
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

package apparmor_test

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/sandbox/apparmor"
	"github.com/snapcore/snapd/snapdtool"
	"github.com/snapcore/snapd/testutil"
)

func TestApparmor(t *testing.T) {
	TestingT(t)
}

type apparmorSuite struct {
	testutil.BaseTest
	fakeroot string
}

var _ = Suite(&apparmorSuite{})

func (s *apparmorSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)

	s.fakeroot = c.MkDir()
	dirs.SetRootDir(s.fakeroot)
	s.AddCleanup(func() { dirs.SetRootDir("") })

	s.AddCleanup(func() {
		configFile := filepath.Join(dirs.GlobalRootDir, "/etc/apparmor.d/tunables/home.d/snapd")
		if err := os.RemoveAll(configFile); err != nil {
			panic(err)
		}
	})
}

func (*apparmorSuite) TestAppArmorParser(c *C) {
	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", "")
	defer mockParserCmd.Restore()
	restore := apparmor.MockParserSearchPath(mockParserCmd.BinDir())
	defer restore()
	restore = apparmor.MockSnapdAppArmorSupportsReexec(func() bool { return false })
	defer restore()
	cmd, internal, err := apparmor.AppArmorParser()
	c.Check(cmd.Path, Equals, mockParserCmd.Exe())
	c.Check(cmd.Args, DeepEquals, []string{mockParserCmd.Exe()})
	c.Check(internal, Equals, false)
	c.Check(err, Equals, nil)
}

func (s *apparmorSuite) TestAppArmorParserDistroAbiIgnored(c *C) {
	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", "")
	defer mockParserCmd.Restore()
	restore := apparmor.MockParserSearchPath(mockParserCmd.BinDir())
	defer restore()

	type abiCase struct {
		name     string
		abi30    string
		abi40    string
		abi50    string
		expected []string
		logMatch string
	}

	cases := []abiCase{
		{
			name:     "no abi files",
			expected: []string{mockParserCmd.Exe()},
		},
		{
			name:     "only abi 3.0",
			abi30:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/3.0"),
			expected: []string{mockParserCmd.Exe(), "--policy-features", filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/3.0")},
		},
		{
			name:     "only abi 5.0",
			abi50:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0"),
			expected: []string{mockParserCmd.Exe(), "--policy-features", filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0")},
		},
		{
			name:     "abi 4.0 and 5.0 - uses 5.0",
			abi40:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/4.0"),
			abi50:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0"),
			expected: []string{mockParserCmd.Exe(), "--policy-features", filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0")},
			logMatch: `(?ms).* DEBUG: apparmor 5.0 ABI detected`,
		},
		{
			name:     "all three abis - uses 5.0",
			abi30:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/3.0"),
			abi40:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/4.0"),
			abi50:    filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0"),
			expected: []string{mockParserCmd.Exe(), "--policy-features", filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0")},
			logMatch: `(?ms).* DEBUG: apparmor 5.0 ABI detected`,
		},
	}

	for _, tc := range cases {
		c.Logf("case: %s", tc.name)

		if tc.abi30 != "" {
			c.Assert(os.MkdirAll(filepath.Dir(tc.abi30), 0755), IsNil)
			c.Assert(os.WriteFile(tc.abi30, nil, 0644), IsNil)
		}
		if tc.abi40 != "" {
			c.Assert(os.MkdirAll(filepath.Dir(tc.abi40), 0755), IsNil)
			c.Assert(os.WriteFile(tc.abi40, nil, 0644), IsNil)
		}
		if tc.abi50 != "" {
			c.Assert(os.MkdirAll(filepath.Dir(tc.abi50), 0755), IsNil)
			c.Assert(os.WriteFile(tc.abi50, nil, 0644), IsNil)
		}

		restore30 := apparmor.MockHostAbi30File(tc.abi30)
		restore40 := apparmor.MockHostAbi40File(tc.abi40)
		restore50 := apparmor.MockHostAbi50File(tc.abi50)
		log, restoreLogger := logger.MockLogger()

		os.Setenv("SNAPD_DEBUG", "1")
		cmd, internal, err := apparmor.AppArmorParser()
		c.Assert(err, IsNil)
		c.Check(cmd.Path, Equals, mockParserCmd.Exe())
		c.Check(cmd.Args, DeepEquals, tc.expected)
		c.Check(internal, Equals, false)
		if tc.logMatch != "" {
			c.Check(log.String(), Matches, tc.logMatch)
		} else if tc.name == "no abi files" || tc.name == "only abi 3.0" || tc.name == "only abi 5.0" {
			// No ABI-4/ABI-5 ignore messages expected; the generic
			// "checking distro apparmor_parser" message is still present.
			c.Check(log.String(), Matches, `(?ms).* DEBUG: checking distro apparmor_parser .*\n`)
		}

		restoreLogger()
		os.Unsetenv("SNAPD_DEBUG")
		restore30()
		restore40()
		restore50()
	}
}

func setupInternalAppArmorParserEnv(c *C, abiVersions ...string) (parser, libSnapdDir string, restore func()) {
	fakeroot := c.MkDir()
	dirs.SetRootDir(fakeroot)

	libSnapdDir = filepath.Join(dirs.SnapMountDir, "/snapd/42/usr/lib/snapd")
	parser = filepath.Join(libSnapdDir, "apparmor_parser")
	c.Assert(os.MkdirAll(libSnapdDir, 0755), IsNil)
	c.Assert(os.WriteFile(parser, nil, 0755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(libSnapdDir, "apparmor.d/abi"), 0755), IsNil)
	for _, abiVersion := range abiVersions {
		c.Assert(os.WriteFile(filepath.Join(libSnapdDir, "apparmor.d/abi", abiVersion), nil, 0644), IsNil)
	}

	restoreReadlink := snapdtool.MockOsReadlink(func(path string) (string, error) {
		c.Assert(path, Equals, "/proc/self/exe")
		return filepath.Join(libSnapdDir, "snapd"), nil
	})
	restoreSupportsReexec := apparmor.MockSnapdAppArmorSupportsReexec(func() bool { return true })

	return parser, libSnapdDir, func() {
		restoreSupportsReexec()
		restoreReadlink()
	}
}

func assertInternalAppArmorParser(c *C, parser, libSnapdDir, expectedAbiVersion string) {
	cmd, internal, err := apparmor.AppArmorParser()
	c.Check(err, IsNil)
	c.Check(cmd.Path, Equals, parser)
	c.Check(cmd.Args, DeepEquals, []string{
		parser,
		"--config-file", filepath.Join(libSnapdDir, "/apparmor/parser.conf"),
		"--base", filepath.Join(libSnapdDir, "/apparmor.d"),
		"--policy-features", filepath.Join(libSnapdDir, "/apparmor.d/abi", expectedAbiVersion),
	})
	c.Check(internal, Equals, true)
}

func (*apparmorSuite) TestAppArmorInternalAppArmorParserAbi3(c *C) {
	parser, libSnapdDir, restore := setupInternalAppArmorParserEnv(c, "3.0")
	defer restore()

	assertInternalAppArmorParser(c, parser, libSnapdDir, "3.0")
}

func (*apparmorSuite) TestAppArmorInternalAppArmorParserAbi4(c *C) {
	parser, libSnapdDir, restore := setupInternalAppArmorParserEnv(c, "3.0", "4.0")
	defer restore()

	assertInternalAppArmorParser(c, parser, libSnapdDir, "4.0")
}

func (*apparmorSuite) TestAppArmorInternalAppArmorParserAbi5(c *C) {
	parser, libSnapdDir, restore := setupInternalAppArmorParserEnv(c, "3.0", "4.0", "5.0")
	defer restore()

	assertInternalAppArmorParser(c, parser, libSnapdDir, "5.0")
}

func (*apparmorSuite) TestAppArmorInternalAppArmorParserPreseedKernelFeatures(c *C) {
	parser, libSnapdDir, restore := setupInternalAppArmorParserEnv(c, "3.0", "4.0", "5.0")
	defer restore()
	defer apparmor.MockPreseedAppArmorFeaturesDir("/aa-features")()

	cmd, internal, err := apparmor.AppArmorParser()
	c.Assert(err, IsNil)
	c.Check(internal, Equals, true)
	// --kernel-features keeps the --policy-features pin in place
	c.Check(cmd.Args, DeepEquals, []string{
		parser,
		"--config-file", filepath.Join(libSnapdDir, "/apparmor/parser.conf"),
		"--base", filepath.Join(libSnapdDir, "/apparmor.d"),
		"--policy-features", filepath.Join(libSnapdDir, "/apparmor.d/abi/5.0"),
		"--kernel-features", "/aa-features",
	})
}

func (s *apparmorSuite) TestAppArmorParserDistroPreseedKernelFeatures(c *C) {
	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", "")
	defer mockParserCmd.Restore()
	defer apparmor.MockParserSearchPath(mockParserCmd.BinDir())()
	defer apparmor.MockSnapdAppArmorSupportsReexec(func() bool { return false })()
	defer apparmor.MockPreseedAppArmorFeaturesDir("/aa-features")()

	abi30 := filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/3.0")
	abi50 := filepath.Join(s.fakeroot, "/etc/apparmor.d/abi/5.0")
	defer apparmor.MockHostAbi30File(abi30)()
	defer apparmor.MockHostAbi50File(abi50)()

	// no ABI pin: possibly a parser older than 2.13, use --features-file
	cmd, internal, err := apparmor.AppArmorParser()
	c.Assert(err, IsNil)
	c.Check(internal, Equals, false)
	c.Check(cmd.Args, DeepEquals, []string{mockParserCmd.Exe(), "--features-file", "/aa-features"})

	// ABI 3.0 pin
	c.Assert(os.MkdirAll(filepath.Dir(abi30), 0755), IsNil)
	c.Assert(os.WriteFile(abi30, nil, 0644), IsNil)
	cmd, _, err = apparmor.AppArmorParser()
	c.Assert(err, IsNil)
	c.Check(cmd.Args, DeepEquals, []string{mockParserCmd.Exe(), "--policy-features", abi30, "--kernel-features", "/aa-features"})

	// ABI 5.0 pin
	c.Assert(os.WriteFile(abi50, nil, 0644), IsNil)
	cmd, _, err = apparmor.AppArmorParser()
	c.Assert(err, IsNil)
	c.Check(cmd.Args, DeepEquals, []string{mockParserCmd.Exe(), "--policy-features", abi50, "--kernel-features", "/aa-features"})
}

func (*apparmorSuite) TestAppArmorLevelTypeStringer(c *C) {
	c.Check(apparmor.Unknown.String(), Equals, "unknown")
	c.Check(apparmor.Unsupported.String(), Equals, "none")
	c.Check(apparmor.Unusable.String(), Equals, "unusable")
	c.Check(apparmor.Partial.String(), Equals, "partial")
	c.Check(apparmor.Full.String(), Equals, "full")
	c.Check(apparmor.LevelType(42).String(), Equals, "AppArmorLevelType:42")
}

func (*apparmorSuite) TestAppArmorSystemCacheFallsback(c *C) {
	// if we create the system cache dir under a new rootdir, then the
	// SystemCacheDir should take that value
	dir1 := c.MkDir()
	systemCacheDir := filepath.Join(dir1, "/etc/apparmor.d/cache")
	err := os.MkdirAll(systemCacheDir, 0755)
	c.Assert(err, IsNil)
	dirs.SetRootDir(dir1)
	c.Assert(apparmor.SystemCacheDir, Equals, systemCacheDir)

	// but if we set a new root dir without the system cache dir, now the var is
	// set to the CacheDir
	dir2 := c.MkDir()
	dirs.SetRootDir(dir2)
	c.Assert(apparmor.SystemCacheDir, Equals, apparmor.CacheDir)

	// finally test that it's insufficient to just have the conf dir, we need
	// specifically the cache dir
	dir3 := c.MkDir()
	err = os.MkdirAll(filepath.Join(dir3, "/etc/apparmor.d"), 0755)
	c.Assert(err, IsNil)
	dirs.SetRootDir(dir3)
	c.Assert(apparmor.SystemCacheDir, Equals, apparmor.CacheDir)
}

func (*apparmorSuite) TestMockAppArmorLevel(c *C) {
	for _, lvl := range []apparmor.LevelType{apparmor.Unsupported, apparmor.Unusable, apparmor.Partial, apparmor.Full} {
		restore := apparmor.MockLevel(lvl)
		c.Check(apparmor.ProbedLevel(), Equals, lvl)
		c.Check(apparmor.Summary(), testutil.Contains, "mocked apparmor level: ")
		features, err := apparmor.KernelFeatures()
		c.Check(err, IsNil)
		c.Check(features, DeepEquals, []string{"mocked-kernel-feature"})
		features, err = apparmor.ParserFeatures()
		c.Check(err, IsNil)
		c.Check(features, DeepEquals, []string{"mocked-parser-feature"})
		restore()
	}
}

// Using MockAppArmorFeatures yields in apparmor assessment
func (*apparmorSuite) TestMockAppArmorFeatures(c *C) {
	// No apparmor in the kernel, apparmor is disabled.
	restore := apparmor.MockFeatures([]string{}, os.ErrNotExist, []string{}, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unsupported)
	c.Check(apparmor.Summary(), Equals, "apparmor not enabled")
	features, err := apparmor.KernelFeatures()
	c.Assert(err, Equals, os.ErrNotExist)
	c.Check(features, DeepEquals, []string{})
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{})
	restore()

	// No apparmor_parser, apparmor is disabled.
	restore = apparmor.MockFeatures([]string{}, nil, []string{}, os.ErrNotExist)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unsupported)
	c.Check(apparmor.Summary(), Equals, "apparmor_parser not found")
	features, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{})
	features, err = apparmor.ParserFeatures()
	c.Assert(err, Equals, os.ErrNotExist)
	c.Check(features, DeepEquals, []string{})
	restore()

	// Complete kernel features but apparmor is unusable because of missing required parser features.
	restore = apparmor.MockFeatures(apparmor.RequiredKernelFeatures, nil, []string{}, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unusable)
	c.Check(apparmor.Summary(), Equals, "apparmor_parser is available but required parser features are missing: unsafe")
	features, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.RequiredKernelFeatures)
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{})
	restore()

	// Complete parser features but apparmor is unusable because of missing required kernel features.
	// The test feature is there to pretend that apparmor in the kernel is not entirely disabled.
	restore = apparmor.MockFeatures([]string{"test-feature"}, nil, apparmor.RequiredParserFeatures, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unusable)
	c.Check(apparmor.Summary(), Equals, "apparmor is enabled but required kernel features are missing: file")
	features, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"test-feature"})
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.RequiredParserFeatures)
	restore()

	// Required kernel and parser features available, some optional features are missing though.
	restore = apparmor.MockFeatures(apparmor.RequiredKernelFeatures, nil, apparmor.RequiredParserFeatures, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Partial)
	c.Check(apparmor.Summary(), Equals, "apparmor is enabled but some kernel features are missing: caps, dbus, domain, mount, namespaces, network, ptrace, signal")
	features, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.RequiredKernelFeatures)
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.RequiredParserFeatures)
	restore()

	// Preferred kernel and parser features available.
	restore = apparmor.MockFeatures(apparmor.PreferredKernelFeatures, nil, apparmor.PreferredParserFeatures, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Full)
	c.Check(apparmor.Summary(), Equals, "apparmor is enabled and all features are available")
	features, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.PreferredKernelFeatures)
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, apparmor.PreferredParserFeatures)
	restore()
}

const featuresSysPath = "sys/kernel/security/apparmor/features"

func (s *apparmorSuite) TestProbeAppArmorKernelFeatures(c *C) {
	// Pretend that apparmor kernel features directory doesn't exist.
	features, err := apparmor.ProbeKernelFeatures()
	c.Assert(os.IsNotExist(err), Equals, true)
	c.Check(features, DeepEquals, []string{})

	// Pretend that apparmor kernel features directory exists but is empty.
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath), 0755), IsNil)
	features, err = apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{})

	// Pretend that apparmor kernel features directory contains some entries.
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "foo"), 0755), IsNil)
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "bar"), 0755), IsNil)
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "xyz"), 0755), IsNil)
	features, err = apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"bar", "foo", "xyz"})

	// Also test sub-features features
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "foo", "baz"), 0755), IsNil)
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "foo", "qux"), 0755), IsNil)
	features, err = apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"bar", "foo", "foo:baz", "foo:qux", "xyz"})

	// But boolean file features are not included
	c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "bar", "feat1"), nil, 0o644), IsNil)
	features, err = apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"bar", "foo", "foo:baz", "foo:qux", "xyz"})

	// Also test that prompt feature is read from permstable32 if it exists
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "policy"), 0755), IsNil)
	for _, testCase := range []struct {
		permstableContent string
		expectedSuffixes  []string
	}{
		{
			"allow deny prompt fizz buzz",
			[]string{"prompt"},
		},
		{
			"allow  deny prompt fizz   buzz ",
			[]string{"prompt"},
		},
		{
			"allow  deny\nprompt fizz \n  buzz",
			[]string{"prompt"},
		},
		{
			"allow  deny\nfizz \n  buzz\n ",
			[]string{},
		},
		{
			"fizz",
			[]string{},
		},
		{
			"\n\n\nprompt\n\nbuzz",
			[]string{"prompt"},
		},
		{
			"fizz\tbuzz",
			[]string{},
		},
		{
			"fizz prompt\r\n",
			[]string{"prompt"},
		},
	} {
		c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32"), []byte(testCase.permstableContent), 0644), IsNil)
		features, err = apparmor.ProbeKernelFeatures()
		c.Assert(err, IsNil)
		expected := []string{"bar", "foo", "foo:baz", "foo:qux", "policy"}
		for _, suffix := range testCase.expectedSuffixes {
			expected = append(expected, fmt.Sprintf("policy:permstable32:%s", suffix))
		}
		expected = append(expected, "xyz")
		c.Check(features, DeepEquals, expected, Commentf("test case: %+v", testCase))
	}

	// Set permstable32 to good value
	c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32"), []byte("allow deny prompt"), 0644), IsNil)
	// Create notify directory
	c.Assert(os.Mkdir(filepath.Join(s.fakeroot, featuresSysPath, "policy", "notify"), 0755), IsNil)
	features, err = apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	expected := []string{"bar", "foo", "foo:baz", "foo:qux", "policy", "policy:notify", "policy:permstable32:prompt", "xyz"}
	c.Check(features, DeepEquals, expected)

	// Also test that prompt feature is read from notify/user if it exists
	for _, testCase := range []struct {
		userContent      string
		expectedSuffixes []string
	}{
		{
			"file",
			[]string{"file"},
		},
		{
			"network file",
			[]string{"file", "network"},
		},
		{
			"file\ndbus \n  network",
			[]string{"dbus", "file", "network"},
		},
	} {
		c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "notify", "user"), []byte(testCase.userContent), 0644), IsNil)
		features, err = apparmor.ProbeKernelFeatures()
		c.Assert(err, IsNil)
		expected = []string{"bar", "foo", "foo:baz", "foo:qux", "policy", "policy:notify"}
		for _, suffix := range testCase.expectedSuffixes {
			expected = append(expected, fmt.Sprintf("policy:notify:user:%s", suffix))
		}
		expected = append(expected, "policy:permstable32:prompt", "xyz")
		c.Check(features, DeepEquals, expected, Commentf("test case: %+v", testCase))
	}
}

func (s *apparmorSuite) TestFeaturesSysDirPreseedOverride(c *C) {
	c.Check(apparmor.FeaturesSysDir(), Equals, filepath.Join(s.fakeroot, featuresSysPath))

	defer apparmor.MockPreseedAppArmorFeaturesDir("/aa-features")()
	c.Check(apparmor.FeaturesSysDir(), Equals, "/aa-features")
}

func (s *apparmorSuite) TestProbeAppArmorKernelFeaturesPreseedOverride(c *C) {
	// the running kernel
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "host-only"), 0755), IsNil)
	// the target kernel
	targetDir := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(targetDir, "target-only"), 0755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(targetDir, "policy", "notify"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(targetDir, "policy", "permstable32"), []byte("allow deny prompt"), 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(targetDir, "policy", "permstable32_version"), []byte("0x3"), 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(targetDir, "policy", "notify", "user"), []byte("file"), 0644), IsNil)

	defer apparmor.MockPreseedAppArmorFeaturesDir(targetDir)()

	features, err := apparmor.ProbeKernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"policy", "policy:notify", "policy:notify:user:file", "policy:permstable32:prompt", "target-only"})

	version, err := apparmor.ProbeKernelFeaturesPermstable32Version()
	c.Assert(err, IsNil)
	c.Check(version, Equals, int64(3))
}

func (s *apparmorSuite) TestProbeAppArmorKernelFeaturesPreseedOverrideMissingDir(c *C) {
	// a non-empty preseed AppArmor features directory that does not exist
	missingDir := filepath.Join(c.MkDir(), "does-not-exist")
	defer apparmor.MockPreseedAppArmorFeaturesDir(missingDir)()

	_, err := apparmor.ProbeKernelFeatures()
	c.Assert(err, NotNil)
	c.Check(os.IsNotExist(err), Equals, true)

	_, err = apparmor.ProbeKernelFeaturesPermstable32Version()
	c.Assert(err, NotNil)
	c.Check(os.IsNotExist(err), Equals, true)
}

func (s *apparmorSuite) TestProbeAppArmorKernelFeaturesPreseedOverrideNotADirectory(c *C) {
	// a non-empty preseed AppArmor features directory that is not a directory
	notADir := filepath.Join(c.MkDir(), "not-a-directory")
	c.Assert(os.WriteFile(notADir, nil, 0644), IsNil)
	defer apparmor.MockPreseedAppArmorFeaturesDir(notADir)()

	_, err := apparmor.ProbeKernelFeatures()
	c.Assert(err, NotNil)
	c.Check(os.IsNotExist(err), Equals, false)
}

func (s *apparmorSuite) TestProbeAppArmorKernelFeaturesPreseedOverrideNoFeatures(c *C) {
	// a preseed AppArmor features directory with nothing usable in it
	for _, dir := range []string{
		// empty
		c.MkDir(),
		// only files, no directories
		filepath.Join(c.MkDir(), "only-files"),
	} {
		c.Assert(os.MkdirAll(dir, 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(dir, "file"), nil, 0644), IsNil)

		testDir := apparmor.MockPreseedAppArmorFeaturesDir(dir)
		_, err := apparmor.ProbeKernelFeatures()
		testDir()

		c.Assert(err, NotNil, Commentf("test dir: %s", dir))
		c.Check(err, ErrorMatches, `no AppArmor kernel features found in ".*"`, Commentf("test dir: %s", dir))
	}
}

func (*apparmorSuite) TestAppArmorLevelPreseedKernelFeaturesError(c *C) {
	// While preseeding, the error from probing the AppArmor kernel features
	// of the target kernel is reported in the assessment summary, instead of
	// being read as absence of AppArmor support in the target kernel.
	defer apparmor.MockPreseedAppArmorFeaturesDir("/aa-features")()

	// the directory does not exist
	restore := apparmor.MockFeatures([]string{}, os.ErrNotExist, []string{}, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unusable)
	c.Check(apparmor.Summary(), Equals, "cannot read AppArmor kernel features of the target kernel: file does not exist")
	restore()

	// the directory has no features in it
	errNoFeatures := fmt.Errorf("no AppArmor kernel features found in %q", "/aa-features")
	restore = apparmor.MockFeatures([]string{}, errNoFeatures, []string{}, nil)
	c.Check(apparmor.ProbedLevel(), Equals, apparmor.Unusable)
	c.Check(apparmor.Summary(), Equals, fmt.Sprintf("cannot read AppArmor kernel features of the target kernel: %v", errNoFeatures))
	restore()
}

func (s *apparmorSuite) TestProbeAppArmorKernelFeaturesPermstable32Version(c *C) {
	// Pretend that apparmor kernel features directory doesn't exist.
	version, err := apparmor.ProbeKernelFeaturesPermstable32Version()
	c.Assert(os.IsNotExist(err), Equals, true)
	c.Check(version, Equals, int64(0))

	// Pretend that the permstable32_version file exists but is malformed.
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "policy"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32_version"), nil, 0o644), IsNil)
	version, err = apparmor.ProbeKernelFeaturesPermstable32Version()
	c.Assert(errors.Is(err, strconv.ErrSyntax), Equals, true)
	c.Check(version, Equals, int64(0))

	// Pretend that the permstable32_version file exists and is well-formed.
	for _, testCase := range []struct {
		str string
		ver int64
	}{
		{
			"0x000001\n",
			1,
		},
		{
			"0x2",
			2,
		},
		{
			"0x0000000000000003\n",
			3,
		},
		{
			"0x1234567890abcdef",
			0x1234567890abcdef,
		},
	} {
		c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32_version"), []byte(testCase.str), 0o644), IsNil)
		version, err = apparmor.ProbeKernelFeaturesPermstable32Version()
		c.Check(err, IsNil)
		c.Check(version, Equals, testCase.ver)
	}
}

func probeOneParserFeature(c *C, known *[]string, parserPath, featureName, profileText string) {
	probeOneVersionDependentParserFeature(c, known, parserPath, "0.0.0", featureName, profileText)
}

// fakeParserScript returns a shell script mimicking apparmor_parser.
//
// The returned script is prepared such, that additional logic may be safely
// appended to it.
func fakeParserScript(parserVersion string) string {
	const script = `#!/bin/sh
set -e
if [ "${1:-}" = "--version" ]; then
  cat <<__VERSION__
AppArmor parser version %s
Copyright (C) 1999-2008 Novell Inc.
Copyright 2009-2018 Canonical Ltd.
__VERSION__
  exit 0
fi
`
	return fmt.Sprintf(script, parserVersion)
}

func fakeParserAnticipatingProfileScript(parserVersion, profileText string) string {
	textCompareLogic := fmt.Sprintf(`test "$(cat | tr -d '\n')" = '%s'`, profileText)

	return fakeParserScript(parserVersion) + textCompareLogic
}

func probeOneVersionDependentParserFeature(c *C, known *[]string, parserPath, parserVersion, featureName, profileText string) {
	err := os.WriteFile(parserPath, []byte(fakeParserAnticipatingProfileScript(parserVersion, profileText)), 0o700)
	c.Assert(err, IsNil)

	cmd, _, _ := apparmor.AppArmorParser()
	c.Assert(cmd.Path, Equals, parserPath, Commentf("Unexpectedly using apparmor parser from %s", cmd.Path))

	features, err := apparmor.ProbeParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{featureName},
		Commentf("Unexpected features detected for profile text: %s", profileText))

	*known = append(*known, featureName)
}

type parserFeatureTestSuite struct {
	testutil.BaseTest
	fakeroot string
	binDir   string
}

var _ = Suite(&parserFeatureTestSuite{})

func (s *parserFeatureTestSuite) SetUpTest(c *C) {
	s.fakeroot = c.MkDir()
	// This is used to find related parser files and isolates us from the host.
	dirs.SetRootDir(s.fakeroot)
	s.AddCleanup(func() { dirs.SetRootDir("") })

	s.binDir = filepath.Join(s.fakeroot, "bin")
	err := os.Mkdir(s.binDir, 0o755)
	c.Assert(err, IsNil)

	restore := apparmor.MockParserSearchPath(s.binDir)
	s.AddCleanup(restore)
}

func (s *parserFeatureTestSuite) TestProbeMqueueWith4Beta(c *C) {
	const parserVersion = "4.0.0~beta3"
	const profileText = `profile snap-test { mqueue,}`

	parserPath := filepath.Join(s.binDir, "apparmor_parser")

	err := os.WriteFile(parserPath, []byte(fakeParserAnticipatingProfileScript(parserVersion, profileText)), 0o700)
	c.Assert(err, IsNil)

	cmd, _, _ := apparmor.AppArmorParser()
	c.Assert(cmd.Path, Equals, parserPath, Commentf("Unexpectedly using apparmor parser from %s", cmd.Path))

	features, err := apparmor.ProbeParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, HasLen, 0, Commentf("Mqueue feature unexpectedly enabled by fake 4.0.0~beta3 parser"))
}

func (s *parserFeatureTestSuite) TestProbeAllowAllWith4_0_1(c *C) {
	const parserVersion = "4.0.1"
	const profileText = `profile snap-test { allow all,}`

	parserPath := filepath.Join(s.binDir, "apparmor_parser")

	err := os.WriteFile(parserPath, []byte(fakeParserAnticipatingProfileScript(parserVersion, profileText)), 0o700)
	c.Assert(err, IsNil)

	cmd, _, _ := apparmor.AppArmorParser()
	c.Assert(cmd.Path, Equals, parserPath, Commentf("Unexpectedly using apparmor parser from %s", cmd.Path))

	features, err := apparmor.ProbeParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, HasLen, 0, Commentf("Allow all unexpectedly enabled by fake 4.0.1 parser"))
}

func (s *parserFeatureTestSuite) TestProbeFeature(c *C) {
	// Pretend we can only support one feature at a time.
	var knownProbes []string

	parserPath := filepath.Join(s.binDir, "apparmor_parser")

	probeOneVersionDependentParserFeature(c, &knownProbes, parserPath, "4.0.2", "allow-all", `profile snap-test { allow all,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "cap-audit-read", `profile snap-test { capability audit_read,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "cap-bpf", `profile snap-test { capability bpf,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "include-if-exists", `profile snap-test { #include if exists "/foo"}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "io-uring", `profile snap-test { allow io_uring,}`)
	probeOneVersionDependentParserFeature(c, &knownProbes, parserPath, "4.0.1", "mqueue", `profile snap-test { mqueue,}`)
	probeOneVersionDependentParserFeature(c, &knownProbes, parserPath, "4.0.1", "mqueue-posix", `profile snap-test { mqueue type=posix,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "prompt", `profile snap-test { prompt /foo r,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "qipcrtr-socket", `profile snap-test { network qipcrtr dgram,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "tags", `profile snap-test { /bar r tags=(foo),}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "unconfined", `profile snap-test flags=(unconfined) { # test unconfined}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "unsafe", `profile snap-test { change_profile unsafe /**,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "userns", `profile snap-test { userns,}`)
	probeOneParserFeature(c, &knownProbes, parserPath, "xdp", `profile snap-test { network xdp,}`)

	// Pretend we have all the features.
	err := os.WriteFile(parserPath, []byte(fakeParserScript("6.0.0~alpha1")), 0o755)
	c.Assert(err, IsNil)

	// Did any feature probes got added to non-test code?
	features, err := apparmor.ProbeParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, knownProbes, Commentf("Additional probes added not reflected in test code"))
}

func (s *parserFeatureTestSuite) TestNoParser(c *C) {
	// Pretend we don't have any apparmor_parser at all.
	features, err := apparmor.ProbeParserFeatures()
	if !errors.Is(err, os.ErrNotExist) {
		c.Fatal("Unexpected error", err)
	}
	// Did we get any features?
	c.Check(features, HasLen, 0, Commentf("Unexpected features without any parser"))
}

func (s *parserFeatureTestSuite) TestInternalParser(c *C) {
	_, _, restore := setupInternalAppArmorParserEnv(c, "4.0")
	s.AddCleanup(restore)

	// Did we recognize the internal parser?
	features, err := apparmor.ProbeParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"snapd-internal"})
}

func (s *apparmorSuite) TestInterfaceSystemKey(c *C) {
	apparmor.FreshAppArmorAssessment()
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "policy"), 0755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "network"), 0755), IsNil)

	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", fakeParserScript("4.0.1"))
	defer mockParserCmd.Restore()
	restore := apparmor.MockParserSearchPath(mockParserCmd.BinDir())
	defer restore()

	apparmor.ProbedLevel()

	features, err := apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"network", "policy"})
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"cap-audit-read", "cap-bpf", "include-if-exists", "io-uring", "mqueue", "mqueue-posix", "prompt", "qipcrtr-socket", "tags", "unconfined", "unsafe", "userns", "xdp"})
}

func (s *apparmorSuite) TestAppArmorParserMtime(c *C) {
	// Pretend that we have apparmor_parser.
	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", "")
	defer mockParserCmd.Restore()
	restore := apparmor.MockParserSearchPath(mockParserCmd.BinDir())
	defer restore()
	mtime := apparmor.ParserMtime()
	fi, err := os.Stat(filepath.Join(mockParserCmd.BinDir(), "apparmor_parser"))
	c.Assert(err, IsNil)
	c.Check(mtime, Equals, fi.ModTime().Unix())

	// Pretend that we don't have apparmor_parser.
	restore = apparmor.MockParserSearchPath(c.MkDir())
	defer restore()
	mtime = apparmor.ParserMtime()
	c.Check(mtime, Equals, int64(0))
}

func (s *apparmorSuite) TestFeaturesProbedOnce(c *C) {
	apparmor.FreshAppArmorAssessment()

	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "policy"), 0755), IsNil)
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "network"), 0755), IsNil)

	mockParserCmd := testutil.MockCommand(c, "apparmor_parser", fakeParserScript("4.0.1"))
	defer mockParserCmd.Restore()
	restore := apparmor.MockParserSearchPath(mockParserCmd.BinDir())
	defer restore()

	features, err := apparmor.KernelFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"network", "policy"})
	features, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
	c.Check(features, DeepEquals, []string{"cap-audit-read", "cap-bpf", "include-if-exists", "io-uring", "mqueue", "mqueue-posix", "prompt", "qipcrtr-socket", "tags", "unconfined", "unsafe", "userns", "xdp"})

	// this makes probing fails but is not done again
	err = os.RemoveAll(s.fakeroot)
	c.Assert(err, IsNil)

	_, err = apparmor.KernelFeatures()
	c.Assert(err, IsNil)

	// this makes probing fails but is not done again
	err = os.RemoveAll(mockParserCmd.BinDir())
	c.Assert(err, IsNil)

	_, err = apparmor.ParserFeatures()
	c.Assert(err, IsNil)
}

func (s *apparmorSuite) TestPromptingSupported(c *C) {
	goodKernelFeatures := []string{"policy:permstable32:prompt"}
	goodKernelFeaturesWithNotify := []string{"policy:permstable32:prompt", "policy:notify", "policy:notify:user:file"}
	goodParserFeatures := []string{"prompt"}

	for _, testCase := range []struct {
		kernelFeatures []string
		kernelError    error
		parserFeatures []string
		parserError    error
		expectedReason string
	}{
		{
			kernelFeatures: []string{},
			kernelError:    fmt.Errorf("foo"),
			parserFeatures: []string{},
			parserError:    fmt.Errorf("bar"),
			expectedReason: "cannot check apparmor kernel features: foo",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt"},
			kernelError:    nil,
			parserFeatures: []string{},
			parserError:    fmt.Errorf("bar"),
			expectedReason: "cannot check apparmor parser features: bar",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny"},
			kernelError:    nil,
			parserFeatures: []string{},
			parserError:    nil,
			expectedReason: "apparmor kernel features do not support prompting",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt"},
			kernelError:    nil,
			parserFeatures: []string{"mqueue"},
			parserError:    nil,
			expectedReason: "apparmor parser does not support the prompt qualifier",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt", "policy:notify"},
			kernelError:    nil,
			parserFeatures: []string{"mqueue", "prompt"},
			parserError:    nil,
			expectedReason: "apparmor kernel features do not support prompting for file access",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt", "policy:notify", "policy:notify:user:foo"},
			kernelError:    nil,
			parserFeatures: []string{"mqueue", "prompt"},
			parserError:    nil,
			expectedReason: "apparmor kernel features do not support prompting for file access",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt", "policy:notify", "policy:notify:user:file"},
			kernelError:    nil,
			parserFeatures: []string{"mqueue", "prompt"},
			parserError:    nil,
			expectedReason: "apparmor kernel notification socket required by prompting listener is not present",
		},
		{
			kernelFeatures: []string{"policy:permstable32:allow", "policy:permstable32:deny", "policy:permstable32:prompt"},
			kernelError:    nil,
			parserFeatures: []string{"mqueue", "prompt"},
			parserError:    nil,
			expectedReason: "apparmor kernel notification socket required by prompting listener is not present",
		},
	} {
		restore := apparmor.MockFeatures(testCase.kernelFeatures, testCase.kernelError, testCase.parserFeatures, testCase.parserError)
		supported, reason := apparmor.PromptingSupported()
		c.Check(supported, Equals, false)
		c.Check(reason, Equals, testCase.expectedReason)
		restore()
	}

	// Create a file at the notify path, doesn't matter what kind of file.
	// The actual file is a socket, but a directory will do here for convenience.
	c.Assert(os.MkdirAll(apparmor.NotifySocketPath, 0o755), IsNil)
	restore := apparmor.MockFeatures(goodKernelFeatures, nil, goodParserFeatures, nil)
	defer restore()

	supported, reason := apparmor.PromptingSupported()
	c.Check(supported, Equals, false)
	c.Check(reason, Equals, "apparmor kernel permissions table version must be at least 2 for prompting to be supported, but version could not be read")

	// Create permstable32_version file with a version too early
	c.Assert(os.MkdirAll(filepath.Join(s.fakeroot, featuresSysPath, "policy"), 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32_version"), []byte("0x000001"), 0o644), IsNil)

	supported, reason = apparmor.PromptingSupported()
	c.Check(supported, Equals, false)
	c.Check(reason, Equals, "apparmor kernel permissions table version must be at least 2 for prompting to be supported, but version is 1")

	// Create permstable32_version file with a sufficient version
	c.Assert(os.WriteFile(filepath.Join(s.fakeroot, featuresSysPath, "policy", "permstable32_version"), []byte("0x000002"), 0o644), IsNil)

	for _, kernelFeatures := range [][]string{goodKernelFeatures, goodKernelFeaturesWithNotify} {
		restore := apparmor.MockFeatures(kernelFeatures, nil, goodParserFeatures, nil)
		defer restore()

		supported, reason = apparmor.PromptingSupported()
		c.Check(supported, Equals, true)
		c.Check(reason, Equals, "")
	}
}

func (s *apparmorSuite) TestMetadataTagsSupported(c *C) {
	for _, testCase := range []struct {
		kernelFeatures  []string
		parserFeatures  []string
		expectedSupport bool
	}{
		{
			kernelFeatures:  []string{"policy:notify:user:file"},
			parserFeatures:  []string{"prompt"},
			expectedSupport: false,
		},
		{
			kernelFeatures:  []string{"policy:notify:user:tags"},
			parserFeatures:  []string{"prompt"},
			expectedSupport: false,
		},
		{
			kernelFeatures:  []string{"policy:notify:user:file"},
			parserFeatures:  []string{"tags"},
			expectedSupport: false,
		},
		{
			kernelFeatures:  []string{"policy:notify:user:tags"},
			parserFeatures:  []string{"tags"},
			expectedSupport: true,
		},
	} {
		restore := apparmor.MockFeatures(testCase.kernelFeatures, nil, testCase.parserFeatures, nil)

		result := apparmor.MetadataTagsSupported()
		c.Check(result, Equals, testCase.expectedSupport)

		restore()
	}

	// If any error occurs, metadata tagging is not supported
	kernelFeatures := []string{"policy:notify:user:tags"}
	parserFeatures := []string{"tags"}

	restore := apparmor.MockFeatures(kernelFeatures, fmt.Errorf("kernel error"), parserFeatures, nil)
	result := apparmor.MetadataTagsSupported()
	c.Check(result, Equals, false)
	restore()

	restore = apparmor.MockFeatures(kernelFeatures, nil, parserFeatures, fmt.Errorf("parser error"))
	result = apparmor.MetadataTagsSupported()
	c.Check(result, Equals, false)
	restore()
}

func (s *apparmorSuite) TestMetadataTagsSupportedByKernel(c *C) {
	for _, testCase := range []struct {
		kernelFeatures  []string
		expectedSupport bool
	}{
		{
			kernelFeatures:  []string{"policy:notify:user:file"},
			expectedSupport: false,
		},
		{
			kernelFeatures:  []string{"policy:notify:user:tags"},
			expectedSupport: true,
		},
		{
			kernelFeatures:  []string{"policy:notify:user:file", "policy:notify:user:tags"},
			expectedSupport: true,
		},
	} {
		restore := apparmor.MockFeatures(testCase.kernelFeatures, nil, nil, nil)

		result := apparmor.MetadataTagsSupportedByKernel()
		c.Check(result, Equals, testCase.expectedSupport)

		restore()
	}

	// If any error occurs, metadata tagging is not supported
	kernelFeatures := []string{"policy:notify:user:tags"}

	restore := apparmor.MockFeatures(kernelFeatures, fmt.Errorf("kernel error"), nil, nil)
	result := apparmor.MetadataTagsSupportedByKernel()
	c.Check(result, Equals, false)
	restore()
}

func (s *apparmorSuite) TestMetadataTagsSupportedByParser(c *C) {
	for _, testCase := range []struct {
		parserFeatures  []string
		expectedSupport bool
	}{
		{
			parserFeatures:  []string{"prompt"},
			expectedSupport: false,
		},
		{
			parserFeatures:  []string{"tags"},
			expectedSupport: true,
		},
		{
			parserFeatures:  []string{"prompt", "tags"},
			expectedSupport: true,
		},
	} {
		restore := apparmor.MockFeatures(nil, nil, testCase.parserFeatures, nil)

		result := apparmor.MetadataTagsSupportedByParser()
		c.Check(result, Equals, testCase.expectedSupport)

		restore()
	}

	// If any error occurs, metadata tagging is not supported
	parserFeatures := []string{"tags"}

	restore := apparmor.MockFeatures(nil, nil, parserFeatures, fmt.Errorf("parser error"))
	result := apparmor.MetadataTagsSupportedByParser()
	c.Check(result, Equals, false)
	restore()
}

func (s *apparmorSuite) TestValidateFreeFromAAREUnhappy(c *C) {
	var testCases = []string{"a?", "*b", "c[c", "dd]", "e{", "f}", "g^", `h"`, "f\000", "g\x00"}

	for _, s := range testCases {
		c.Check(apparmor.ValidateNoAppArmorRegexp(s), ErrorMatches, ".* contains a reserved apparmor char from .*", Commentf("%q is not raising an error", s))
	}
}

func (s *apparmorSuite) TestValidateFreeFromAAREhappy(c *C) {
	var testCases = []string{"foo", "BaR", "b-z", "foo+bar", "b00m!", "be/ep", "a%b", "a&b", "a(b", "a)b", "a=b", "a#b", "a~b", "a'b", "a_b", "a,b", "a;b", "a>b", "a<b", "a|b"}

	for _, s := range testCases {
		c.Check(apparmor.ValidateNoAppArmorRegexp(s), IsNil, Commentf("%q raised an error but shouldn't", s))
	}
}

func (s *apparmorSuite) TestUpdateHomedirsTunableMkdirFail(c *C) {
	restore := apparmor.MockMkdirAll(func(string, os.FileMode) error {
		return errors.New("mkdir failure")
	})
	defer restore()

	err := apparmor.UpdateHomedirsTunable([]string{"does", "not", "matter"})
	c.Check(err, ErrorMatches, `cannot create AppArmor tunable directory: mkdir failure`)
}

func (s *apparmorSuite) TestUpdateHomedirsTunableWriteFail(c *C) {
	restore := apparmor.MockMkdirAll(func(string, os.FileMode) error {
		return nil
	})
	defer restore()

	restore = apparmor.MockAtomicWrite(func(string, io.Reader, os.FileMode, osutil.AtomicWriteFlags) error {
		return errors.New("write failure")
	})
	defer restore()

	err := apparmor.UpdateHomedirsTunable([]string{"does", "not", "matter"})
	c.Check(err, ErrorMatches, `write failure`)
}

func (s *apparmorSuite) TestUpdateHomedirsTunableHappy(c *C) {
	err := apparmor.UpdateHomedirsTunable([]string{"/home/a", "/dir2"})
	c.Assert(err, IsNil)
	configFile := filepath.Join(dirs.GlobalRootDir, "/etc/apparmor.d/tunables/home.d/snapd")
	fileContents, err := os.ReadFile(configFile)
	c.Assert(err, IsNil)
	c.Check(string(fileContents), Equals,
		`# Generated by snapd -- DO NOT EDIT!`+"\n"+`@{HOMEDIRS}+="/home/a" "/dir2"`+"\n")
}

func (s *apparmorSuite) TestUpdateHomedirsTunableHappyNoDirs(c *C) {
	err := apparmor.UpdateHomedirsTunable([]string{})
	c.Check(err, IsNil)
	configFile := filepath.Join(dirs.GlobalRootDir, "/etc/apparmor.d/tunables/home.d/snapd")
	c.Check(osutil.FileExists(configFile), Equals, false)
}

func (s *apparmorSuite) TestSnapdAppArmorSupportsReexecImpl(c *C) {
	// with no info file should indicate it does not support reexec
	c.Check(apparmor.SnapdAppArmorSupportsRexecImpl(), Equals, false)

	d := dirs.DistroLibExecDir
	c.Assert(os.MkdirAll(d, 0755), IsNil)
	infoFile := filepath.Join(d, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=foo"), 0644), IsNil)
	c.Check(apparmor.SnapdAppArmorSupportsRexecImpl(), Equals, false)
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=foo\nSNAPD_APPARMOR_REEXEC=0"), 0644), IsNil)
	c.Check(apparmor.SnapdAppArmorSupportsRexecImpl(), Equals, false)
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=foo\nSNAPD_APPARMOR_REEXEC=foo"), 0644), IsNil)
	c.Check(apparmor.SnapdAppArmorSupportsRexecImpl(), Equals, false)
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=foo\nSNAPD_APPARMOR_REEXEC=1"), 0644), IsNil)
	c.Check(apparmor.SnapdAppArmorSupportsRexecImpl(), Equals, true)
}

func (s *apparmorSuite) TestSetupConfCacheDirs(c *C) {
	apparmor.SetupConfCacheDirs("/newdir")
	c.Check(apparmor.SnapConfineAppArmorDir, Equals, "/newdir/var/lib/snapd/apparmor/snap-confine")
}

func (s *apparmorSuite) TestSetupConfCacheDirsWithInternalApparmor(c *C) {
	_, _, restore := setupInternalAppArmorParserEnv(c, "4.0")
	defer restore()

	apparmor.SetupConfCacheDirs("/newdir")
	c.Check(apparmor.SnapConfineAppArmorDir, Equals, "/newdir/var/lib/snapd/apparmor/snap-confine.internal")
}

func (s *apparmorSuite) TestSetupNotifySocketPath(c *C) {
	apparmor.SetupNotifySocketPath("/newdir")
	c.Check(apparmor.NotifySocketPath, Equals, "/newdir/sys/kernel/security/apparmor/.notify")

	newRoot := c.MkDir()
	dirs.SetRootDir(newRoot)
	c.Check(apparmor.NotifySocketPath, Equals, filepath.Join(newRoot, "/sys/kernel/security/apparmor/.notify"))
}

func (s *apparmorSuite) TestSystemAppArmorLoadsSnapPolicyErr(c *C) {
	fakeApparmorFunctionsPath := filepath.Join(s.fakeroot, "/lib/apparmor/functions")
	err := os.MkdirAll(filepath.Dir(fakeApparmorFunctionsPath), 0750)
	c.Assert(err, IsNil)

	os.Setenv("SNAPD_DEBUG", "1")
	defer os.Unsetenv("SNAPD_DEBUG")

	log, restore := logger.MockLogger()
	defer restore()

	// no log output on missing file
	c.Check(apparmor.SystemAppArmorLoadsSnapPolicy(), Equals, false)
	c.Check(log.String(), Equals, "")

	// permissions are ignored as root
	if os.Getuid() == 0 {
		return
	}
	// log generated for errors
	err = os.WriteFile(fakeApparmorFunctionsPath, nil, 0100)
	c.Assert(err, IsNil)
	c.Check(apparmor.SystemAppArmorLoadsSnapPolicy(), Equals, false)
	c.Check(log.String(), Matches, `(?ms).* DEBUG: cannot open apparmor functions file: open .*/lib/apparmor/functions: permission denied`)
}

func (s *apparmorSuite) TestSystemAppArmorLoadsSnapPolicy(c *C) {
	// systemAppArmorLoadsSnapPolicy() will look at this path so it
	// needs to be the real path, not a faked one
	dirs.SnapAppArmorDir = dirs.SnapAppArmorDir[len(s.fakeroot):]

	fakeApparmorFunctionsPath := filepath.Join(s.fakeroot, "/lib/apparmor/functions")
	err := os.MkdirAll(filepath.Dir(fakeApparmorFunctionsPath), 0755)
	c.Assert(err, IsNil)

	for _, tc := range []struct {
		apparmorFunctionsContent string
		expectedResult           bool
	}{
		{"", false},
		{"unrelated content", false},
		// 16.04
		{`PROFILES_SNAPPY="/var/lib/snapd/apparmor/profiles"`, true},
		// 18.04
		{`PROFILES_VAR="/var/lib/snapd/apparmor/profiles"`, true},
	} {
		err := os.WriteFile(fakeApparmorFunctionsPath, []byte(tc.apparmorFunctionsContent), 0644)
		c.Assert(err, IsNil)

		loadsPolicy := apparmor.SystemAppArmorLoadsSnapPolicy()
		c.Check(loadsPolicy, Equals, tc.expectedResult, Commentf("%v", tc))
	}
}

func (s *apparmorSuite) TestInsertAAREExclusionPatterns(c *C) {
	tt := []struct {
		comment         string
		aaRules         string
		excludePatterns []string
		prefix          string
		suffix          string
		err             string
		expRule         string
	}{
		// simple single pattern cases
		{
			comment: "happy",
			aaRules: `
# Start of exclusion pattern
###EXCL{change_profile <> -> suf,:/ab}###
# End of exclusion pattern
`[1:],
			excludePatterns: []string{"/ab"},
			prefix:          "change_profile ",
			suffix:          " -> suf,",
			expRule: `
# Start of exclusion pattern
change_profile /[^a]** -> suf,
change_profile /a[^b]** -> suf,
# End of exclusion pattern
`[1:],
		}, {
			comment: "missing pattern",
			aaRules: `
# Start of exclusion pattern
###EXCL{change_profile <> -> wrong_suf,:/ab}###
# End of exclusion pattern
`[1:],
			excludePatterns: []string{"/ab"},
			prefix:          "change_profile ",
			suffix:          " -> suf,",
			err:             "placeholder pattern \\\"###EXCL{change_profile <> -> suf,:/ab}###\\\" not found",
		},
	}

	for _, t := range tt {
		comment := Commentf(t.comment)
		opts := &apparmor.AAREExclusionPatternsOptions{
			Prefix: t.prefix,
			Suffix: t.suffix,
		}
		res, err := apparmor.InsertAAREExclusionPatterns(t.aaRules, t.excludePatterns, opts)
		if t.err != "" {
			c.Assert(err, ErrorMatches, t.err, comment)
			continue
		}
		c.Assert(err, IsNil)

		resHash, err1 := testutil.AppArmorParseAndHashHelper("profile test {" + res + "}")
		expectedHash, err2 := testutil.AppArmorParseAndHashHelper("profile test {" + t.expRule + "}")
		if (err1 != nil) || (err2 != nil) {
			comment = Commentf(t.comment + "\n\nNote that an error occurred in AppArmorParseAndHashHelper " +
				"while compiling and hashing the apparmor policy and string comparison was used as fallback.")
			c.Assert(res, Equals, t.expRule, comment)
		} else {
			c.Assert(resHash, Equals, expectedHash, comment)
		}
	}
}

func (s *apparmorSuite) TestGenerateAAREExclusionPatterns(c *C) {
	tt := []struct {
		comment         string
		excludePatterns []string
		prefix          string
		suffix          string
		err             string
		expRule         string
	}{
		// simple single pattern cases
		{
			comment:         "single shortest",
			excludePatterns: []string{"/ab"},
			prefix:          "change_profile ",
			suffix:          " -> suf,",
			expRule: `
change_profile /[^a]** -> suf,
change_profile /a[^b]** -> suf,
`[1:],
		},
		{
			comment:         "single simple with wildcard",
			excludePatterns: []string{"/a/*/bc"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^/]** r,
/a/*/[^b]** r,
/a/*/b[^c]** r,
`[1:],
		},

		// multiple pattern cases
		{
			comment:         "same length no overlap shortest",
			excludePatterns: []string{"/a", "/d"},
			suffix:          " r,",
			expRule: `
/[^ad]** r,
`[1:],
		},
		{
			comment:         "diff length no overlap shortest",
			excludePatterns: []string{"/a", "/dc"},
			suffix:          " r,",
			expRule: `
/[^ad]** r,
/d[^c]** r,
`[1:],
		},
		{
			comment:         "diff length overlap",
			excludePatterns: []string{"/ad", "/adc"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^d]** r,
/ad[^c]** r,
`[1:],
		},
		{
			comment:         "same length no overlap",
			excludePatterns: []string{"/ab", "/de"},
			suffix:          " r,",
			expRule: `
/[^ad]** r,
/{a[^b],d[^e]}** r,
`[1:],
		},
		{
			comment:         "same length overlap",
			excludePatterns: []string{"/ab", "/ac"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^bc]** r,
`[1:],
		},
		{
			comment:         "same length overlap",
			excludePatterns: []string{"/AB", "/AC"},
			suffix:          " r,",
			expRule: `
/[^A]** r,
/A[^BC]** r,
`[1:],
		},
		{
			comment:         "same length overlap with wildcard",
			excludePatterns: []string{"/ab/*/c", "/ad/*/c"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^bd]** r,
/a{b[^/],d[^/]}** r,
/a{b/*/[^c],d/*/[^c]}** r,
`[1:],
		},
		{
			comment:         "different length same overlap with extra nonoverlapping",
			excludePatterns: []string{"/a/bc/d", "/a/bc/e", "/a/fg"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^/]** r,
/a/[^bf]** r,
/a/{b[^c],f[^g]}** r,
/a/bc[^/]** r,
/a/bc/[^de]** r,
`[1:],
		},
		{
			comment:         "diff length overlap with wildcard",
			excludePatterns: []string{"/abc/*/c", "/ad/*/c"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^bd]** r,
/a{b[^c],d[^/]}** r,
/abc[^/]** r,
/ad/*/[^c]** r,
/abc/*/[^c]** r,
`[1:],
		},
		{
			comment:         "more diff length overlap with wildcard",
			excludePatterns: []string{"/abc/*/c", "/ab/*/e", "/ad/*/c"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^bd]** r,
/a{b[^c/],d[^/]}** r,
/abc[^/]** r,
/a{b/*/[^e],d/*/[^c]}** r,
/abc/*/[^c]** r,
`[1:],
		},
		{
			comment:         "very diff length overlap with wildcard after diff length",
			excludePatterns: []string{"/abc/*/c/*/e", "/ad/*/c"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^bd]** r,
/a{b[^c],d[^/]}** r,
/abc[^/]** r,
/ad/*/[^c]** r,
/abc/*/[^c]** r,
/abc/*/c[^/]** r,
/abc/*/c/*/[^e]** r,
`[1:],
		},
		{
			comment:         "same length overlap with wildcard in overlap",
			excludePatterns: []string{"/a/*/b", "/a/*/c"},
			suffix:          " r,",
			expRule: `
/[^a]** r,
/a[^/]** r,
/a/*/[^bc]** r,
`[1:],
		},

		// unhappy cases
		{
			comment:         "duplicates",
			excludePatterns: []string{"/ab/*/c", "/ad/*/c", "/ad/*/c"},
			err:             "exclude patterns contain duplicates",
		},
		{
			comment:         "nothing",
			excludePatterns: []string{},
			err:             "no patterns provided",
		},
		{
			comment:         "relative path",
			excludePatterns: []string{"foo"},
			err:             "exclude patterns must be absolute filepaths",
		},
		{
			comment:         "pattern has suffix",
			excludePatterns: []string{"/foo/*-bar"},
			err:             "exclude patterns does not support suffixes for now",
		},
		{
			comment:         "wildcard after common pattern",
			excludePatterns: []string{"/foo/*/bar", "/foo/bar"},
			err:             "first character after a common subpattern cannot be a wildcard",
		},
		// specific cases used around codebase
		{
			comment: "any file inherit exec rules except snap-confine for devmode snap executing other snaps",
			excludePatterns: []string{
				"/snap/core/*/usr/lib/snapd/snap-confine",
				"/snap/snapd/*/usr/lib/snapd/snap-confine",
			},
			prefix: "",
			suffix: " rwlix,",
			expRule: `
/[^s]** rwlix,
/s[^n]** rwlix,
/sn[^a]** rwlix,
/sna[^p]** rwlix,
/snap[^/]** rwlix,
/snap/[^cs]** rwlix,
/snap/{c[^o],s[^n]}** rwlix,
/snap/{co[^r],sn[^a]}** rwlix,
/snap/{cor[^e],sna[^p]}** rwlix,
/snap/{core[^/],snap[^d]}** rwlix,
/snap/snapd[^/]** rwlix,
/snap/core/*/[^u]** rwlix,
/snap/{core/*/u[^s],snapd/*/[^u]}** rwlix,
/snap/{core/*/us[^r],snapd/*/u[^s]}** rwlix,
/snap/{core/*/usr[^/],snapd/*/us[^r]}** rwlix,
/snap/{core/*/usr/[^l],snapd/*/usr[^/]}** rwlix,
/snap/{core/*/usr/l[^i],snapd/*/usr/[^l]}** rwlix,
/snap/{core/*/usr/li[^b],snapd/*/usr/l[^i]}** rwlix,
/snap/{core/*/usr/lib[^/],snapd/*/usr/li[^b]}** rwlix,
/snap/{core/*/usr/lib/[^s],snapd/*/usr/lib[^/]}** rwlix,
/snap/{core/*/usr/lib/s[^n],snapd/*/usr/lib/[^s]}** rwlix,
/snap/{core/*/usr/lib/sn[^a],snapd/*/usr/lib/s[^n]}** rwlix,
/snap/{core/*/usr/lib/sna[^p],snapd/*/usr/lib/sn[^a]}** rwlix,
/snap/{core/*/usr/lib/snap[^d],snapd/*/usr/lib/sna[^p]}** rwlix,
/snap/{core/*/usr/lib/snapd[^/],snapd/*/usr/lib/snap[^d]}** rwlix,
/snap/{core/*/usr/lib/snapd/[^s],snapd/*/usr/lib/snapd[^/]}** rwlix,
/snap/{core/*/usr/lib/snapd/s[^n],snapd/*/usr/lib/snapd/[^s]}** rwlix,
/snap/{core/*/usr/lib/snapd/sn[^a],snapd/*/usr/lib/snapd/s[^n]}** rwlix,
/snap/{core/*/usr/lib/snapd/sna[^p],snapd/*/usr/lib/snapd/sn[^a]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap[^-],snapd/*/usr/lib/snapd/sna[^p]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-[^c],snapd/*/usr/lib/snapd/snap[^-]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-c[^o],snapd/*/usr/lib/snapd/snap-[^c]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-co[^n],snapd/*/usr/lib/snapd/snap-c[^o]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-con[^f],snapd/*/usr/lib/snapd/snap-co[^n]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-conf[^i],snapd/*/usr/lib/snapd/snap-con[^f]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-confi[^n],snapd/*/usr/lib/snapd/snap-conf[^i]}** rwlix,
/snap/{core/*/usr/lib/snapd/snap-confin[^e],snapd/*/usr/lib/snapd/snap-confi[^n]}** rwlix,
/snap/snapd/*/usr/lib/snapd/snap-confin[^e]** rwlix,
`[1:],
		},
		{
			comment:         "anything except /lib/{firmware,modules} for non-core base template",
			excludePatterns: []string{"/lib/firmware", "/lib/modules"},
			suffix:          " mrklix,",
			expRule: `
/[^l]** mrklix,
/l[^i]** mrklix,
/li[^b]** mrklix,
/lib[^/]** mrklix,
/lib/[^fm]** mrklix,
/lib/{f[^i],m[^o]}** mrklix,
/lib/{fi[^r],mo[^d]}** mrklix,
/lib/{fir[^m],mod[^u]}** mrklix,
/lib/{firm[^w],modu[^l]}** mrklix,
/lib/{firmw[^a],modul[^e]}** mrklix,
/lib/{firmwa[^r],module[^s]}** mrklix,
/lib/firmwar[^e]** mrklix,
`[1:],
		},
		{
			comment:         "anything except /usr/src, /usr/lib/{firmware,snapd,modules} for non-core base template",
			excludePatterns: []string{"/usr/lib/firmware", "/usr/lib/modules", "/usr/lib/snapd"},
			suffix:          " mrklix,",
			expRule: `
/[^u]** mrklix,
/u[^s]** mrklix,
/us[^r]** mrklix,
/usr[^/]** mrklix,
/usr/[^l]** mrklix,
/usr/l[^i]** mrklix,
/usr/li[^b]** mrklix,
/usr/lib[^/]** mrklix,
/usr/lib/[^fms]** mrklix,
/usr/lib/{f[^i],m[^o],s[^n]}** mrklix,
/usr/lib/{fi[^r],mo[^d],sn[^a]}** mrklix,
/usr/lib/{fir[^m],mod[^u],sna[^p]}** mrklix,
/usr/lib/{firm[^w],modu[^l],snap[^d]}** mrklix,
/usr/lib/{firmw[^a],modul[^e]}** mrklix,
/usr/lib/{firmwa[^r],module[^s]}** mrklix,
/usr/lib/firmwar[^e]** mrklix,
`[1:],
		},
		{
			comment: "anything except /var/lib/{dhcp,extrausers,jenkins,snapd} /var/log /var/snap and /var/tmp for non-core base template",
			excludePatterns: []string{
				"/var/lib/dhcp",
				"/var/lib/extrausers",
				"/var/lib/jenkins",
				"/var/lib/snapd",
				"/var/log",
				"/var/snap",
				"/var/tmp",
			},
			suffix: " mrklix,",
			expRule: `
/[^v]** mrklix,
/v[^a]** mrklix,
/va[^r]** mrklix,
/var[^/]** mrklix,
/var/[^lst]** mrklix,
/var/{l[^io],s[^n],t[^m]}** mrklix,
/var/{li[^b],lo[^g],sn[^a],tm[^p]}** mrklix,
/var/{lib[^/],sna[^p]}** mrklix,
/var/lib/[^dejs]** mrklix,
/var/{lib/d[^h],lib/e[^x],lib/j[^e],lib/s[^n]}** mrklix,
/var/{lib/dh[^c],lib/ex[^t],lib/je[^n],lib/sn[^a]}** mrklix,
/var/{lib/dhc[^p],lib/ext[^r],lib/jen[^k],lib/sna[^p]}** mrklix,
/var/{lib/extr[^a],lib/jenk[^i],lib/snap[^d]}** mrklix,
/var/{lib/extra[^u],lib/jenki[^n]}** mrklix,
/var/{lib/extrau[^s],lib/jenkin[^s]}** mrklix,
/var/lib/extraus[^e]** mrklix,
/var/lib/extrause[^r]** mrklix,
/var/lib/extrauser[^s]** mrklix,
`[1:],
		},
		{
			comment: "everything except {/var/lib/snapd/hostfs,}/{dev,proc,sys} for system-backup",
			excludePatterns: []string{
				"/dev/",
				"/proc/",
				"/sys/",
				"/var/lib/snapd/hostfs/dev/",
				"/var/lib/snapd/hostfs/proc/",
				"/var/lib/snapd/hostfs/sys/",
			},
			suffix: " r,",
			expRule: `
/[^dpsv]** r,
/{d[^e],p[^r],s[^y],v[^a]}** r,
/{de[^v],pr[^o],sy[^s],va[^r]}** r,
/{dev[^/],pro[^c],sys[^/],var[^/]}** r,
/{proc[^/],var/[^l]}** r,
/var/l[^i]** r,
/var/li[^b]** r,
/var/lib[^/]** r,
/var/lib/[^s]** r,
/var/lib/s[^n]** r,
/var/lib/sn[^a]** r,
/var/lib/sna[^p]** r,
/var/lib/snap[^d]** r,
/var/lib/snapd[^/]** r,
/var/lib/snapd/[^h]** r,
/var/lib/snapd/h[^o]** r,
/var/lib/snapd/ho[^s]** r,
/var/lib/snapd/hos[^t]** r,
/var/lib/snapd/host[^f]** r,
/var/lib/snapd/hostf[^s]** r,
/var/lib/snapd/hostfs[^/]** r,
/var/lib/snapd/hostfs/[^dps]** r,
/{var/lib/snapd/hostfs/d[^e],var/lib/snapd/hostfs/p[^r],var/lib/snapd/hostfs/s[^y]}** r,
/{var/lib/snapd/hostfs/de[^v],var/lib/snapd/hostfs/pr[^o],var/lib/snapd/hostfs/sy[^s]}** r,
/{var/lib/snapd/hostfs/dev[^/],var/lib/snapd/hostfs/pro[^c],var/lib/snapd/hostfs/sys[^/]}** r,
/var/lib/snapd/hostfs/proc[^/]** r,
`[1:],
		},
	}

	for _, t := range tt {
		comment := Commentf(t.comment)
		opts := &apparmor.AAREExclusionPatternsOptions{
			Prefix: t.prefix,
			Suffix: t.suffix,
		}
		res, err := apparmor.GenerateAAREExclusionPatterns(t.excludePatterns, opts)
		if t.err != "" {
			c.Assert(err, ErrorMatches, t.err, comment)
			continue
		}
		c.Assert(err, IsNil)

		resHash, err1 := testutil.AppArmorParseAndHashHelper("profile test {" + res + "}")
		expectedHash, err2 := testutil.AppArmorParseAndHashHelper("profile test {" + t.expRule + "}")
		if (err1 != nil) || (err2 != nil) {
			comment = Commentf(t.comment + "\n\nNote that an error occurred in AppArmorParseAndHashHelper " +
				"while compiling and hashing the apparmor policy and string comparison was used as fallback.")
			c.Assert(res, Equals, t.expRule, comment)
		} else {
			c.Assert(resHash, Equals, expectedHash, comment)
		}
	}
}
