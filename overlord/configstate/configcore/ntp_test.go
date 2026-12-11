// -*- Mode: Go; indent-tabs-mode: t -*-

package configcore_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/gadget"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/configstate/configcore"
	"github.com/snapcore/snapd/release"
	"github.com/snapcore/snapd/systemd"
	"github.com/snapcore/snapd/testutil"
)

type ntpSuite struct {
	configcoreSuite
	timesyncdConfigFile string
}

var (
	_                   = Suite(&ntpSuite{})
	startingFileContent = []string{
		"[Time]",
		"RootDistanceMaxSec=5s",
		"NTP=ntp.ubuntu.com",
	}
	validConfigurationExample = map[string]any{
		"system.ntp.servers": []any{
			"192.168.15.1",
			"ntp.ubuntu.com",
		},
	}
	configurationExampleFileContent = []string{
		"[Time]",
		"NTP=192.168.15.1 ntp.ubuntu.com",
	}
	// A hostname of maximum length (253 chars) and one exceeding it (254
	// chars). All labels are 63 chars or shorter, so only the total length
	// distinguishes the two.
	hostnameMaxLength = strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 61)
	hostnameTooLong   = strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 63) + "." + strings.Repeat("a", 62)
)

func (s *ntpSuite) SetUpTest(c *C) {
	s.configcoreSuite.SetUpTest(c)

	// Mock systemd-analyze to avoid using the host's version.
	// UC18 doesn't carry systemd-analyze so tests might fail unexpectedly
	sysdAnalyzeCmd := testutil.MockCommand(c, "systemd-analyze", `
[ "$1" = timespan ] || exit 1
case "$2" in
    5s) us=5000000 ;;
    10s) us=10000000 ;;
    1.5h) us=5400000000 ;;
    40min) us=2400000000 ;;
    *) exit 1 ;;
esac
printf 'us: %s\n' "$us"
`)
	s.AddCleanup(sysdAnalyzeCmd.Restore)

	// Create the config file and write a predictable configuration
	timesyncdCfgDir := filepath.Join(dirs.GlobalRootDir, "etc/systemd/timesyncd.conf.d")
	err := os.MkdirAll(timesyncdCfgDir, 0755)
	c.Assert(err, IsNil)
	s.timesyncdConfigFile = filepath.Join(timesyncdCfgDir, "10-snapd.conf")
	err = os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	c.Assert(err, IsNil)

	// We are on Core
	restore := release.MockOnClassic(false)
	s.AddCleanup(restore)
}

func (s *ntpSuite) writeExampleConfigFile(c *C) {
	err := os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	c.Assert(err, IsNil)
}

// verifyConfigfileContent verifies the content of the configuration file at
// the given path. The path can be outside of the root directory of the running
// system, e.g. when applying defaults to an image.
func (s *ntpSuite) verifyConfigfileContent(c *C, path string, expectedContent []string, comment string) {
	// The serialization order of the individual options is not predictable. Read the file, sort
	// the lines and compare them against the (already sorted) expected content.
	content, err := os.ReadFile(path)
	c.Assert(err, IsNil)
	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	// Sort in reverse order so the output looks "normal" with the "[Time]" line at the top
	sort.Sort(sort.Reverse(sort.StringSlice(lines)))

	c.Check([]string(lines), DeepEquals, expectedContent, Commentf("%v", comment))
}

// Test setting various configurations, with multiple valid and invalid configurations
func (s *ntpSuite) TestNTPSetValidateValues(c *C) {
	var getConfigurationTests = []struct {
		newConfig            map[string]any
		expectedFileDeleted  bool
		expectedFileContent  []string
		expectServiceRestart bool
		expectedError        string
	}{
		// 0: Valid configuration with all keys and different Go duration units.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"192.168.15.1",
					"ntp.ubuntu.com",
					"2610:20:6f15:15::25", // time-f-g.nist.gov
				},
				"system.ntp.fallback-servers": []any{
					"192.168.1.100",
					"pool.ntp.org",
				},
				"system.ntp.max-root-time-distance":    "5s",
				"system.ntp.min-poll-interval":         "30s",
				"system.ntp.max-poll-interval":         "40m",
				"system.ntp.connection-retry-interval": "5s",
				"system.ntp.save-interval":             "20s",
			},
			// Keep sorted in reverse order.
			// unit.Serialize does not serialize options in a predictable order, so
			// the test reads the file and sorts its lines. The reverse order makes
			// this look like a normal unit file
			expectedFileContent: []string{
				"[Time]",
				"SaveIntervalSec=20s",
				"RootDistanceMaxSec=5s",
				"PollIntervalMinSec=30s",
				"PollIntervalMaxSec=40m0s",
				"NTP=192.168.15.1 ntp.ubuntu.com 2610:20:6f15:15::25",
				"FallbackNTP=192.168.1.100 pool.ntp.org",
				"ConnectionRetrySec=5s",
			},
			expectServiceRestart: true,
			expectedError:        "",
		},
		// 1: Valid empty configuration
		{
			newConfig:            map[string]any{},
			expectedFileDeleted:  true,
			expectServiceRestart: true,
			expectedError:        "",
		},
		// 2: Valid configuration identical to current one
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"ntp.ubuntu.com",
				},
				"system.ntp.max-root-time-distance": "5s",
			},
			expectServiceRestart: false,
			expectedFileContent:  startingFileContent,
		},
		// 3: Invalid format for server list
		{
			newConfig: map[string]any{
				"system.ntp.servers": "192.168.15.1",
			},
			expectedError: "invalid NTP configuration: servers is not a list of server names",
		},
		// 4: Empty server list
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{},
			},
			expectServiceRestart: true,
			expectedFileContent: []string{
				"[Time]",
				"NTP=",
			},
		},
		// 5: Wrong value type in server list
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					42,
				},
			},
			expectedError: "invalid NTP configuration: server 42 is not a valid string",
		},
		// 6: Malformed IP address in server list
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"192.168.1....",
				},
			},
			expectedError: "invalid NTP configuration: \"192.168.1....\" is not a valid server name",
		},
		// 7: Malformed domain name in server list
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"canonical......com",
				},
			},
			expectedError: "invalid NTP configuration: \"canonical......com\" is not a valid server name",
		},
		// 8: Invalid configuration with wrong systemd timespans
		{
			newConfig: map[string]any{
				"system.ntp.max-root-time-distance": "not-a-timespan",
			},
			expectedError: "invalid NTP configuration: max-root-time-distance: time: invalid duration \"not-a-timespan\"",
		},
		// 9: min-poll-interval greater than max-poll-interval
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": "30m",
				"system.ntp.max-poll-interval": "1m",
			},
			expectedError: "invalid NTP configuration: min-poll-interval \\(\"30m\"\\) cannot be greater than or equal to max-poll-interval \\(\"1m\"\\)",
		},
		// 10: min-poll-interval lower than minimum 16s
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": "5s",
			},
			expectedError: "invalid NTP configuration: min-poll-interval: cannot be smaller than 16s",
		},
		// 11: connection-retry-interval lower than minimum 1s
		{
			newConfig: map[string]any{
				"system.ntp.connection-retry-interval": "100ms",
			},
			expectedError: "invalid NTP configuration: connection-retry-interval: cannot be smaller than 1s",
		},
		// 12: unsupported configuration option
		{
			newConfig: map[string]any{
				"system.ntp.new-option": "new-value",
			},
			expectedError: "invalid NTP configuration: unsupported configuration option \"new-option\"",
		},
		// 13: invalid option type for a timespan option
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": 2.0,
			},
			expectedError: "invalid NTP configuration: min-poll-interval is not a string",
		},
		// 14: missing time unit for a timespan option
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": "2",
			},
			expectedError: "invalid NTP configuration: min-poll-interval: time: missing unit in duration \"2\"",
		},
		// 15: sub-microsecond duration (below systemd's resolution)
		{
			newConfig: map[string]any{
				"system.ntp.max-root-time-distance": "500ns",
			},
			expectedError: `invalid NTP configuration: max-root-time-distance: duration "500ns" is below systemd's minimum resolution of 1µs`,
		},
		// 15a: a whole-microsecond value expressed with the "ns" unit is valid,
		// but must be re-serialized in a unit that systemd can parse. "1000ns"
		// is exactly 1µs, while timesyncd rejects the "ns" unit itself.
		{
			newConfig: map[string]any{
				"system.ntp.max-root-time-distance": "1000ns",
			},
			expectServiceRestart: true,
			expectedFileContent: []string{
				"[Time]",
				"RootDistanceMaxSec=1us",
			},
		},
		// 15b: sub-microsecond precision is rejected even for values above 1µs,
		// because systemd would silently truncate the fractional part.
		{
			newConfig: map[string]any{
				"system.ntp.max-root-time-distance": "1500ns",
			},
			expectedError: `invalid NTP configuration: max-root-time-distance: duration "1500ns" has precision below systemd's minimum resolution of 1µs`,
		},
		// 16: string contains leading or trailing whitespace
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": " 30s ",
			},
			expectedError: "invalid NTP configuration: min-poll-interval: contains leading or trailing whitespace",
		},
		// 17: negative duration value
		{
			newConfig: map[string]any{
				"system.ntp.max-root-time-distance": "-5s",
			},
			expectedError: `invalid NTP configuration: max-root-time-distance: duration "-5s" cannot be negative`,
		},
		// 18: negative duration takes precedence over the min-poll-interval 16s lower bound
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": "-1h",
			},
			expectedError: `invalid NTP configuration: min-poll-interval: duration "-1h" cannot be negative`,
		},
		// 19: min-poll-interval equal to max-poll-interval (equality is rejected,
		// min must be strictly smaller than max). The two intervals use different
		// but equivalent duration strings to ensure the comparison happens on the
		// parsed durations and not on the raw strings.
		{
			newConfig: map[string]any{
				"system.ntp.min-poll-interval": "60s",
				"system.ntp.max-poll-interval": "1m",
			},
			expectedError: "invalid NTP configuration: min-poll-interval \\(\"60s\"\\) cannot be greater than or equal to max-poll-interval \\(\"1m\"\\)",
		},
		// 20: server hostname longer than the maximum 253 characters. Every
		// label is valid (63 chars or less), so only the total length guard
		// can reject it.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					hostnameTooLong,
				},
			},
			expectedError: fmt.Sprintf("invalid NTP configuration: %q is not a valid server name", hostnameTooLong),
		},
		// 21: server hostname of exactly the maximum length 253 characters
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					hostnameMaxLength,
				},
			},
			expectServiceRestart: true,
			expectedFileContent: []string{
				"[Time]",
				"NTP=" + hostnameMaxLength,
			},
		},
		// 21a: an absolute (fully-qualified) name with a trailing dot is
		// valid and is written verbatim, preserving the dot.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"ntp.ubuntu.com.",
				},
			},
			expectServiceRestart: true,
			expectedFileContent: []string{
				"[Time]",
				"NTP=ntp.ubuntu.com.",
			},
		},
		// 21b: a name of exactly 253 characters plus the trailing root dot is
		// valid, as the dot is not part of the length limit.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					hostnameMaxLength + ".",
				},
			},
			expectServiceRestart: true,
			expectedFileContent: []string{
				"[Time]",
				"NTP=" + hostnameMaxLength + ".",
			},
		},
		// 21c: the 253-character limit applies to the name without the
		// trailing root dot, so a too-long name with a dot is still rejected.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					hostnameTooLong + ".",
				},
			},
			expectedError: fmt.Sprintf("invalid NTP configuration: %q is not a valid server name", hostnameTooLong+"."),
		},
		// 21d: more than one trailing dot is not a valid absolute name.
		{
			newConfig: map[string]any{
				"system.ntp.servers": []any{
					"example.com..",
				},
			},
			expectedError: `invalid NTP configuration: "example.com.." is not a valid server name`,
		},
	}

	for i, test := range getConfigurationTests {
		// Apply the config
		conf := configcore.PlainCoreConfig(test.newConfig)
		err := configcore.FilesystemOnlyRun(core24Dev, conf)

		// Verify correct error is returned
		if test.expectedError == "" {
			c.Check(err, IsNil, Commentf("config validation: %v", i))
		} else {
			c.Check(err, ErrorMatches, test.expectedError, Commentf("config validation: %v", i))
		}

		// The configuration file content is either the new configuration if it was valid, or
		// the original configuration if the new one was invalid
		// If the configuration is empty, the file should be deleted
		if test.expectedFileDeleted {
			_, err = os.Lstat(s.timesyncdConfigFile)
			c.Check(os.IsNotExist(err), Equals, true, Commentf("config validation: %v", i))
		} else {
			expectedFileContent := test.expectedFileContent
			if len(expectedFileContent) == 0 {
				// The configuration is expected to be unchanged
				expectedFileContent = startingFileContent
			}
			s.verifyConfigfileContent(c, s.timesyncdConfigFile, expectedFileContent, fmt.Sprintf("config validation: %v", i))
		}
		s.writeExampleConfigFile(c)

		// Check that the timesyncd service was restarted only if necessary, i.e. the new
		// configuration was valid and different from the original one
		if test.expectServiceRestart {
			c.Check(s.systemctlArgs, DeepEquals, [][]string{
				{"reload-or-restart", "systemd-timesyncd.service"},
			}, Commentf("config validation: %v", i))
		} else {
			c.Check(s.systemctlArgs, IsNil, Commentf("config validation: %v", i))
		}
		s.systemctlArgs = nil
	}
}

// Test that setting a valid configuration fails when the systemd folder cannot be accessed due to
// missing write permissions
func (s *ntpSuite) TestNTPSetCannotCreateSystemdFolder(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot run test as root")
	}
	etcFolder := filepath.Join(dirs.GlobalRootDir, "etc")
	systemdConfigFolder := filepath.Join(etcFolder, "systemd")
	systemdConfigFolderAlternateName := filepath.Join(etcFolder, "systemd.bak")
	// Instead of removing it, we rename it to avoid issues for other files
	c.Assert(os.Rename(systemdConfigFolder, systemdConfigFolderAlternateName), IsNil)
	// Remove write permission for /etc so that /etc/systemd cannot be recreated
	c.Assert(os.Chmod(etcFolder, 0111), IsNil)
	defer func() { c.Assert(os.Rename(systemdConfigFolderAlternateName, systemdConfigFolder), IsNil) }()
	defer os.Chmod(etcFolder, 0755)

	conf := configcore.PlainCoreConfig(validConfigurationExample)

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, ErrorMatches, "mkdir .*/etc/systemd: permission denied")
}

// Test that setting a valid configuration fails when the drop-in folder cannot be accessed due to
// missing write permissions
func (s *ntpSuite) TestNTPSetValidConfigurationMissingFolderPermissions(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot run test as root")
	}
	timesyncdCfgDir := filepath.Join(dirs.GlobalRootDir, "etc/systemd/timesyncd.conf.d")
	c.Assert(os.Chmod(timesyncdCfgDir, 0111), IsNil)
	defer os.Chmod(timesyncdCfgDir, 0755)

	conf := configcore.PlainCoreConfig(validConfigurationExample)

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, ErrorMatches, "cannot update NTP configuration: open .*/etc/systemd/timesyncd.conf.d/10-snapd.conf.*: permission denied")
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
}

func (s *ntpSuite) TestNTPSetErrorRemoveFileEmptyConfiguration(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot run test as root")
	}
	// Change the drop-in folder permissions to inhibit file deletion when the configuration is empty
	timesyncdCfgDir := filepath.Join(dirs.GlobalRootDir, "etc/systemd/timesyncd.conf.d")
	c.Assert(os.Chmod(timesyncdCfgDir, 0111), IsNil)
	defer os.Chmod(timesyncdCfgDir, 0755)

	conf := configcore.PlainCoreConfig(map[string]any{})

	// The config file not being removable triggers an error and the configuration
	// is not updated
	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, ErrorMatches, "cannot update NTP configuration: remove .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: permission denied")
}

// Test that resetting the configuration to an empty document removes the
// configuration file even when it contains no supported options (e.g. only
// comments), and restarts the timesyncd service
func (s *ntpSuite) TestNTPSetEmptyConfigurationNoSupportedOptionsFile(c *C) {
	// Write a configuration file containing only comments and an unsupported
	// option, which parses to no recognized configuration
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\n#NTP=commented.out.example\nUnsupportedOption=1\n"), 0644), IsNil)

	conf := configcore.PlainCoreConfig(map[string]any{})

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)

	// The file is removed to restore the default (unset) behavior
	_, err = os.Lstat(s.timesyncdConfigFile)
	c.Check(os.IsNotExist(err), Equals, true)

	// And the service is restarted to pick up the defaults
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

// Test that resetting the configuration to an empty document is a no-op when
// the configuration file does not exist: no error is returned and the
// timesyncd service is not restarted
func (s *ntpSuite) TestNTPSetEmptyConfigurationMissingFileIsNoOp(c *C) {
	// Remove config file
	c.Assert(os.Remove(s.timesyncdConfigFile), IsNil)

	conf := configcore.PlainCoreConfig(map[string]any{})

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)

	// The file is still absent
	_, err = os.Lstat(s.timesyncdConfigFile)
	c.Check(os.IsNotExist(err), Equals, true)

	// And the service was not restarted
	c.Check(s.systemctlArgs, IsNil)
}

// Test that no system.ntp option, as after "snap unset system system.ntp",
// removes the snapd-managed configuration file and restarts timesyncd.
func (s *ntpSuite) TestNTPUnsetRemovesConfiguration(c *C) {
	conf := configcore.PlainCoreConfig(map[string]any{})

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)

	_, err = os.Lstat(s.timesyncdConfigFile)
	c.Check(os.IsNotExist(err), Equals, true)
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

func (s *ntpSuite) TestNTPSetErrorReadingDiskConfiguration(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot run test as root")
	}
	// Change file permissions to inhibit reading it
	os.Chmod(s.timesyncdConfigFile, 0000)
	defer os.Chmod(s.timesyncdConfigFile, 0644)

	conf := configcore.PlainCoreConfig(validConfigurationExample)

	// The config file not being readable triggers an error and the configuration
	// is not updated
	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, ErrorMatches, "cannot read NTP configuration file .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: open .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: permission denied")
}

func (s *ntpSuite) TestNTPSetMissingConfigFile(c *C) {
	// Remove config file
	os.Remove(s.timesyncdConfigFile)

	conf := configcore.PlainCoreConfig(validConfigurationExample)

	// The config file not being present is not an error and the configuration is
	// set successfully
	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, configurationExampleFileContent, "")
}

func (s *ntpSuite) TestNTPSetRestartDaemonError(c *C) {
	r := systemd.MockSystemctl(func(cmd ...string) ([]byte, error) {
		s.systemctlArgs = append(s.systemctlArgs, cmd)
		return nil, fmt.Errorf("boom")
	})
	defer r()

	conf := configcore.PlainCoreConfig(validConfigurationExample)

	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Check(err, ErrorMatches, "cannot restart timesyncd daemon after configuration change: boom")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{{"reload-or-restart", "systemd-timesyncd.service"}})
}

// Test that on UC20, the oldest supported system, the NTP configuration can
// be read and set without errors
func (s *ntpSuite) TestNTPGetSetOnCore20(c *C) {
	// Getting the configuration returns the on-disk configuration
	s.state.Lock()
	tr := config.NewTransaction(s.state)
	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	s.state.Unlock()
	c.Assert(err, IsNil)
	c.Check(ntpConfig, DeepEquals, map[string]any{
		"servers":                []any{"ntp.ubuntu.com"},
		"max-root-time-distance": "5s",
	})

	// Setting the configuration succeeds
	conf := configcore.PlainCoreConfig(validConfigurationExample)
	err = configcore.FilesystemOnlyRun(core20Dev, conf)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, configurationExampleFileContent, "")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

// Test that on systems older than UC20, getting the NTP configuration fails
// transparently by reporting no configuration option, while setting it fails
// explicitly with an error
func (s *ntpSuite) TestNTPGetSetUnsupportedBeforeCore20(c *C) {
	// The snapd-managed drop-in file cannot exist on pre-UC20 systems
	c.Assert(os.Remove(s.timesyncdConfigFile), IsNil)

	// Getting the configuration reports no option instead of failing
	s.state.Lock()
	tr := config.NewTransaction(s.state)
	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	s.state.Unlock()
	c.Assert(err, ErrorMatches, `snap "core" has no "system.ntp" configuration option`)
	c.Check(ntpConfig, DeepEquals, map[string]any(nil))

	// Setting the configuration fails with an explicit error
	conf := configcore.PlainCoreConfig(validConfigurationExample)
	err = configcore.FilesystemOnlyRun(core18Dev, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: unsupported on this system, requires UC20\\+")

	// The configuration file was not created and timesyncd was not restarted
	_, err = os.Lstat(s.timesyncdConfigFile)
	c.Check(os.IsNotExist(err), Equals, true)
	c.Check(s.systemctlArgs, IsNil)

	// Running the configuration handlers without NTP changes is a no-op
	// that does not fail on pre-UC20 systems
	err = configcore.FilesystemOnlyRun(core18Dev, configcore.PlainCoreConfig(map[string]any{}))
	c.Assert(err, IsNil)
	c.Check(s.systemctlArgs, IsNil)
}

// Test that options requiring a UC version newer than the UC20 minimum of the
// NTP configuration itself are rejected on older systems, while accepted on
// systems recent enough
func (s *ntpSuite) TestNTPSetOptionsRequireNewerCoreVersion(c *C) {
	// connection-retry-interval requires UC22, so it cannot be set on UC20
	conf := configcore.PlainCoreConfig(map[string]any{
		"system.ntp.connection-retry-interval": "5s",
	})
	err := configcore.FilesystemOnlyRun(core20Dev, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: option connection-retry-interval is not supported on this system, requires UC22\\+")

	// save-interval requires UC24, so it cannot be set on UC20
	conf = configcore.PlainCoreConfig(map[string]any{
		"system.ntp.save-interval": "20s",
	})
	err = configcore.FilesystemOnlyRun(core20Dev, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: option save-interval is not supported on this system, requires UC24\\+")

	// When both unsupported options are set, the reported error is
	// deterministic and names the alphabetically first one
	conf = configcore.PlainCoreConfig(map[string]any{
		"system.ntp.save-interval":             "20s",
		"system.ntp.connection-retry-interval": "5s",
	})
	err = configcore.FilesystemOnlyRun(core20Dev, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: option connection-retry-interval is not supported on this system, requires UC22\\+")

	// The rejected configurations did not modify the configuration file and
	// timesyncd was not restarted
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)

	// connection-retry-interval is supported starting with UC22, while
	// save-interval is still rejected there
	conf = configcore.PlainCoreConfig(map[string]any{
		"system.ntp.connection-retry-interval": "5s",
	})
	err = configcore.FilesystemOnlyRun(core22Dev, conf)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, []string{
		"[Time]",
		"ConnectionRetrySec=5s",
	}, "")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
	s.systemctlArgs = nil

	conf = configcore.PlainCoreConfig(map[string]any{
		"system.ntp.save-interval": "20s",
	})
	err = configcore.FilesystemOnlyRun(core22Dev, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: option save-interval is not supported on this system, requires UC24\\+")
	c.Check(s.systemctlArgs, IsNil)

	// Both options are accepted on UC24
	conf = configcore.PlainCoreConfig(map[string]any{
		"system.ntp.connection-retry-interval": "5s",
		"system.ntp.save-interval":             "20s",
	})
	err = configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, []string{
		"[Time]",
		"SaveIntervalSec=20s",
		"ConnectionRetrySec=5s",
	}, "")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

// Test that setting the NTP configuration fails with a clear error when the
// base of the system is not a core snap, as the required UC version cannot be
// determined
func (s *ntpSuite) TestNTPSetNotACoreBase(c *C) {
	conf := configcore.PlainCoreConfig(validConfigurationExample)

	err := configcore.FilesystemOnlyRun(mockDev{classic: false, base: "ubuntu"}, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: not a core base")

	// The configuration file was not modified and timesyncd was not restarted
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)
}

// Test that applying the NTP configuration to a filesystem root (e.g. during
// image building) fails explicitly on pre-UC20 systems, while applying
// defaults that do not touch the NTP configuration is a no-op
func (s *ntpSuite) TestNTPFilesystemOnlyApplyUnsupportedBeforeCore20(c *C) {
	tmpDir := c.MkDir()

	conf := configcore.PlainCoreConfig(validConfigurationExample)
	err := configcore.FilesystemOnlyApply(core18Dev, tmpDir, conf)
	c.Assert(err, ErrorMatches, "cannot set NTP configuration: unsupported on this system, requires UC20\\+")

	err = configcore.FilesystemOnlyApply(core18Dev, tmpDir, configcore.PlainCoreConfig(map[string]any{}))
	c.Assert(err, IsNil)
}

func (s *ntpSuite) TestNTPGetMissingConfigFile(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Remove config file
	os.Remove(s.timesyncdConfigFile)

	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "snap \"core\" has no \"system.ntp\" configuration option")
	c.Check(ntpConfig, DeepEquals, map[string]any(nil))
}

func (s *ntpSuite) TestNTPGetErrorOpeningFile(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot run test as root")
	}
	s.state.Lock()
	defer s.state.Unlock()

	// Change file permissions to inhibit reading it
	os.Chmod(s.timesyncdConfigFile, 0000)
	defer os.Chmod(s.timesyncdConfigFile, 0644)

	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot read NTP configuration file .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: open .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: permission denied")
}

func (s *ntpSuite) TestNTPGetInvalidSystemdUnit(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Write corrupted unit
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[invalid-unit"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot parse systemd unit in configuration file .*/etc/systemd/timesyncd.conf.d/10-snapd.conf: unable to find end of section")
}

func (s *ntpSuite) TestNTPGetEmptySystemdUnit(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Write unit with no options
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "snap \"core\" has no \"system.ntp\" configuration option")
}

func (s *ntpSuite) TestNTPGetUnsupportedOption(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// The unsupported option is skipped and does not cause an error, but the rest of the configuration is still read correctly
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nUnsupportedOption=1\nSaveIntervalSec=10s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, IsNil)
	c.Assert(ntpConfig, DeepEquals, map[string]any{
		"save-interval": "10s",
	})
}

// Test that options in sections other than [Time] are ignored: timesyncd only
// reads the [Time] section, so options elsewhere must not be reported
func (s *ntpSuite) TestNTPGetOptionsOutsideTimeSectionIgnored(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// The recognised options in the [NotTime] section are ignored, while the
	// one in [Time] is read correctly
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[NotTime]\nNTP=ignored.example.com\nRootDistanceMaxSec=1h\n[Time]\nSaveIntervalSec=10s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, IsNil)
	c.Assert(ntpConfig, DeepEquals, map[string]any{
		"save-interval": "10s",
	})
}

func (s *ntpSuite) TestNTPGetSystemdDurationsAsGoDurations(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nRootDistanceMaxSec=1.5h\nSaveIntervalSec=40min"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, IsNil)
	c.Assert(ntpConfig, DeepEquals, map[string]any{
		"max-root-time-distance": "1h30m0s",
		"save-interval":          "40m0s",
	})
}

func (s *ntpSuite) TestNTPGetInvalidSystemdDuration(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nRootDistanceMaxSec=not-a-timespan"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot parse NTP option: max-root-time-distance: \"not-a-timespan\" is not a valid systemd.time timespan")
}

func (s *ntpSuite) TestNTPGetSystemdAnalyzeNoTimespanLine(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// systemd-analyze exits successfully but its output does not contain a
	// "µs:"/"us:" line, so no timespan can be extracted.
	sysdAnalyzeCmd := testutil.MockCommand(c, "systemd-analyze", "echo 'no timespan here'")
	defer sysdAnalyzeCmd.Restore()

	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nRootDistanceMaxSec=5s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot parse NTP option: max-root-time-distance: \"5s\" is not a valid systemd.time timespan")
}

func (s *ntpSuite) TestNTPGetSystemdAnalyzeTimespanOverflowsInt64(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// The captured µs value does not fit into an int64 (math.MaxInt64 + 1),
	// so strconv.ParseInt fails.
	sysdAnalyzeCmd := testutil.MockCommand(c, "systemd-analyze", "echo 'μs: 9223372036854775808'")
	defer sysdAnalyzeCmd.Restore()

	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nRootDistanceMaxSec=5s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot parse NTP option: max-root-time-distance: \"5s\" is not a valid systemd.time timespan")
}

func (s *ntpSuite) TestNTPGetSystemdAnalyzeTimespanTooLargeForGoDuration(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// The captured µs value fits into an int64 but exceeds the maximum number of
	// microseconds representable by a time.Duration (math.MaxInt64 microseconds).
	sysdAnalyzeCmd := testutil.MockCommand(c, "systemd-analyze", "echo 'μs: 9223372036854775807'")
	defer sysdAnalyzeCmd.Restore()

	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nRootDistanceMaxSec=5s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, ErrorMatches, "cannot parse NTP option: max-root-time-distance: \"5s\" is too large for a Go duration")
}

func (s *ntpSuite) TestNTPGetEmptyServerList(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// The empty server list is read as an empty list and not an as an error
	c.Assert(os.WriteFile(s.timesyncdConfigFile, []byte("[Time]\nNTP=         \nSaveIntervalSec=10s"), 0644), IsNil)
	defer os.WriteFile(s.timesyncdConfigFile, []byte(strings.Join(startingFileContent, "\n")), 0644)
	tr := config.NewTransaction(s.state)

	var ntpConfig map[string]any
	err := tr.Get("core", "system.ntp", &ntpConfig)
	c.Assert(err, IsNil)
	c.Assert(ntpConfig, DeepEquals, map[string]any{
		"save-interval": "10s",
		"servers":       []any{},
	})
}

func (s *ntpSuite) TestNTPConfigurationDeepEqual(c *C) {
	// Test identical configurations are equal
	config1 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "5s",
	}
	config2 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "5s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config2), Equals, true)

	// Test different server lists are not equal
	config3 := map[string]any{
		"servers": []any{
			"192.168.1.2",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "5s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config3), Equals, false)

	// Test different timespan values are not equal
	config4 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "10s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config4), Equals, false)

	// Test empty configurations are equal
	config5 := map[string]any{}
	c.Check(configcore.NTPConfigurationDeepEqual(config5, config5), Equals, true)

	// Test configuration with additional fields
	config6 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "5s",
		"min-poll-interval":      "16s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config6), Equals, false)

	// Test server list as []string result of parsing 10-snapd.conf (oldConfig), instead of
	// []any coming from tr.Get call (newConfig). The slices should be considered equal even
	// if their type is different, as long as their content is the same.
	config7 := map[string]any{
		"servers": []string{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "5s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config7), Equals, true)

	// Test identical "nil" configurations are equal
	var config8 map[string]any
	c.Check(configcore.NTPConfigurationDeepEqual(config8, config8), Equals, true)

	// Test "nil" configuration is "equal" to empty configuration
	c.Check(configcore.NTPConfigurationDeepEqual(config8, config5), Equals, true)

	// Test "nil" and empty configurations are different from any configuration
	c.Check(configcore.NTPConfigurationDeepEqual(config8, config1), Equals, false)
	c.Check(configcore.NTPConfigurationDeepEqual(config5, config1), Equals, false)

	// Test configuration with differently named field (max to min)
	config9 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"root-distance-min": "5s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config9), Equals, false)

	// Test configuration with wrong types for values
	// Check both as first and second argument to hit both branches of the function
	config10 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
			12.5,
		},
		"max-root-time-distance": "5s",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config10), Equals, false)
	c.Check(configcore.NTPConfigurationDeepEqual(config10, config1), Equals, false)

	// Test that equivalent duration representations are considered equal.
	// The read path normalises disk values (e.g. "40min" → "40m0s"), while the
	// user may provide the same duration as "40m". Both should be equal to avoid
	// an unnecessary timesyncd restart.
	config11 := map[string]any{
		"max-root-time-distance": "40m0s", // normalised form, as read from disk
	}
	config12 := map[string]any{
		"max-root-time-distance": "40m", // user-supplied shorthand
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config11, config12), Equals, true)
	c.Check(configcore.NTPConfigurationDeepEqual(config12, config11), Equals, true)

	// Test that unparseable duration values are never equal, even when
	// identical on both sides. The first two checks hit each error operand
	// of the duration comparison (newErr != nil and oldErr != nil)
	// independently. The third check pins the behaviour if the parse errors
	// were ignored: two unparseable values would both yield a zero
	// time.Duration and compare equal, silently skipping a configuration
	// update.
	config13 := map[string]any{
		"servers": []any{
			"192.168.1.1",
			"ntp.ubuntu.com",
		},
		"max-root-time-distance": "not-a-duration",
	}
	c.Check(configcore.NTPConfigurationDeepEqual(config1, config13), Equals, false)
	c.Check(configcore.NTPConfigurationDeepEqual(config13, config1), Equals, false)
	c.Check(configcore.NTPConfigurationDeepEqual(config13, config13), Equals, false)
}

// Test that flattened defaults, as supplied by gadget.SystemDefaults, are
// applied to the target root directory through FilesystemOnlyApply, which is
// the entry point used for image builds and seeding. In this context the
// configuration is written under the given root directory, the host's
// configuration is left untouched and timesyncd is not restarted.
func (s *ntpSuite) TestNTPFilesystemOnlyApplyFlattenedDefaults(c *C) {
	defaults := gadget.SystemDefaults(map[string]map[string]any{
		"system": {
			"system.ntp": map[string]any{
				"servers":           []any{"ntp.example.com", "ntp.example.org."},
				"fallback-servers":  []any{"pool.ntp.org"},
				"min-poll-interval": "1m",
				"max-poll-interval": "40m",
			},
		},
	})
	// Sanity check that the defaults are flattened.
	c.Assert(defaults, DeepEquals, map[string]any{
		"system.ntp.servers":           []any{"ntp.example.com", "ntp.example.org."},
		"system.ntp.fallback-servers":  []any{"pool.ntp.org"},
		"system.ntp.min-poll-interval": "1m",
		"system.ntp.max-poll-interval": "40m",
	})

	targetRoot := c.MkDir()
	err := configcore.FilesystemOnlyApply(core24Dev, targetRoot, defaults)
	c.Assert(err, IsNil)

	targetFile := filepath.Join(targetRoot, "etc/systemd/timesyncd.conf.d/10-snapd.conf")
	s.verifyConfigfileContent(c, targetFile, []string{
		"[Time]",
		"PollIntervalMinSec=1m0s",
		"PollIntervalMaxSec=40m0s",
		"NTP=ntp.example.com ntp.example.org.",
		"FallbackNTP=pool.ntp.org",
	}, "")

	// The configuration of the host was not touched, and as the target is
	// not the running system, timesyncd was not restarted.
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)
}

// Test that flattened defaults are validated when applied to a root
// directory, and that nothing is written to it when they are invalid.
func (s *ntpSuite) TestNTPFilesystemOnlyApplyFlattenedDefaultsInvalid(c *C) {
	tests := []struct {
		defaults map[string]any
		err      string
	}{{
		defaults: map[string]any{"system.ntp.min-poll-interval": "5s"},
		err:      "invalid NTP configuration: min-poll-interval: cannot be smaller than 16s",
	}, {
		defaults: map[string]any{"system.ntp.servers": "ntp.example.com"},
		err:      "invalid NTP configuration: servers is not a list of server names",
	}, {
		defaults: map[string]any{"system.ntp.max-root-time-distance": "1500ns"},
		err:      `invalid NTP configuration: max-root-time-distance: duration "1500ns" has precision below systemd's minimum resolution of 1µs`,
	}, {
		// unsupported options are kept when flattening so they get rejected
		defaults: map[string]any{"system.ntp.new-option": "new-value"},
		err:      `invalid NTP configuration: unsupported configuration option "new-option"`,
	}, {
		defaults: map[string]any{
			"system.ntp.min-poll-interval": "60s",
			"system.ntp.max-poll-interval": "1m",
		},
		err: `invalid NTP configuration: min-poll-interval \("60s"\) cannot be greater than or equal to max-poll-interval \("1m"\)`,
	}}

	for i, t := range tests {
		targetRoot := c.MkDir()
		err := configcore.FilesystemOnlyApply(core24Dev, targetRoot, t.defaults)
		c.Check(err, ErrorMatches, t.err, Commentf("test %d", i))

		_, err = os.Lstat(filepath.Join(targetRoot, "etc/systemd/timesyncd.conf.d"))
		c.Check(os.IsNotExist(err), Equals, true, Commentf("test %d", i))
		s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, fmt.Sprintf("test %d", i))
		c.Check(s.systemctlArgs, IsNil, Commentf("test %d", i))
	}
}

// Test that defaults that do not contain any NTP option are a no-op when
// applied to a root directory: unlike an unset option on a running system,
// which resets the configuration, nothing is created or removed.
func (s *ntpSuite) TestNTPFilesystemOnlyApplyNoNTPDefaultsIsNoOp(c *C) {
	for i, defaults := range []map[string]any{
		nil,
		{},
		// Not NTP options, only sharing a prefix with them.
		{"system.ntpx": "foo", "system.ntp": "foo"},
		// SystemDefaults() returns nil when there are no defaults for system
		gadget.SystemDefaults(nil),
	} {
		targetRoot := c.MkDir()
		err := configcore.FilesystemOnlyApply(core24Dev, targetRoot, defaults)
		c.Check(err, IsNil, Commentf("test %d", i))

		_, err = os.Lstat(filepath.Join(targetRoot, "etc/systemd/timesyncd.conf.d"))
		c.Check(os.IsNotExist(err), Equals, true, Commentf("test %d", i))

		// The host's configuration is not reset either
		s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, fmt.Sprintf("test %d", i))
		c.Check(s.systemctlArgs, IsNil, Commentf("test %d", i))
	}
}

// Test that a configuration source other than the flattened filesystem-only
// one, which supplies the options as a nested "system.ntp" map, is validated
// and applied.
func (s *ntpSuite) TestNTPNestedConfigApply(c *C) {
	conf := &mockConf{
		state: s.state,
		conf: map[string]any{
			"system.ntp": map[string]any{
				"servers":                []any{"192.168.15.1", "ntp.ubuntu.com."},
				"max-poll-interval":      "40m",
				"max-root-time-distance": "1000ns",
			},
		},
	}
	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)

	s.verifyConfigfileContent(c, s.timesyncdConfigFile, []string{
		"[Time]",
		"RootDistanceMaxSec=1us",
		"PollIntervalMaxSec=40m0s",
		"NTP=192.168.15.1 ntp.ubuntu.com.",
	}, "")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

// Test that a nested configuration is validated, and that the flattened
// representation of the same options is not what is looked at.
func (s *ntpSuite) TestNTPNestedConfigValidation(c *C) {
	tests := []struct {
		ntp map[string]any
		err string
	}{{
		ntp: map[string]any{"min-poll-interval": "5s"},
		err: "invalid NTP configuration: min-poll-interval: cannot be smaller than 16s",
	}, {
		ntp: map[string]any{"servers": "ntp.example.com"},
		err: "invalid NTP configuration: servers is not a list of server names",
	}, {
		ntp: map[string]any{"servers": []any{"example.com.."}},
		err: `invalid NTP configuration: "example.com.." is not a valid server name`,
	}, {
		ntp: map[string]any{"max-root-time-distance": "1500ns"},
		err: `invalid NTP configuration: max-root-time-distance: duration "1500ns" has precision below systemd's minimum resolution of 1µs`,
	}, {
		ntp: map[string]any{"new-option": "new-value"},
		err: `invalid NTP configuration: unsupported configuration option "new-option"`,
	}, {
		ntp: map[string]any{
			"min-poll-interval": "60s",
			"max-poll-interval": "1m",
		},
		err: `invalid NTP configuration: min-poll-interval \("60s"\) cannot be greater than or equal to max-poll-interval \("1m"\)`,
	}}

	for i, t := range tests {
		conf := &mockConf{
			state: s.state,
			conf:  map[string]any{"system.ntp": t.ntp},
		}
		err := configcore.FilesystemOnlyRun(core24Dev, conf)
		c.Check(err, ErrorMatches, t.err, Commentf("test %d", i))

		s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, fmt.Sprintf("test %d", i))
		c.Check(s.systemctlArgs, IsNil, Commentf("test %d", i))
	}
}

// Test that a nested configuration identical to the one on disk is a no-op,
// and that no "system.ntp" option, as after "snap unset system system.ntp",
// resets the configuration.
func (s *ntpSuite) TestNTPNestedConfigUnchangedAndUnset(c *C) {
	// Same content as the configuration on disk
	conf := &mockConf{
		state: s.state,
		conf: map[string]any{
			"system.ntp": map[string]any{
				"servers":                []any{"ntp.ubuntu.com"},
				"max-root-time-distance": "5s",
			},
		},
	}
	err := configcore.FilesystemOnlyRun(core24Dev, conf)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)

	// No "system.ntp" at all
	err = configcore.FilesystemOnlyRun(core24Dev, &mockConf{state: s.state})
	c.Assert(err, IsNil)
	_, err = os.Lstat(s.timesyncdConfigFile)
	c.Check(os.IsNotExist(err), Equals, true)
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}

// Test the configuration transaction, which is what is used when a
// configuration change is applied on a running system.
func (s *ntpSuite) TestNTPTransactionConfig(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// With no changes, the transaction resolves "system.ntp" from the
	// external configuration, i.e. what is on disk, so nothing changes
	tr := config.NewTransaction(s.state)
	err := configcore.FilesystemOnlyRun(core24Dev, tr)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)

	// Invalid changes are rejected
	tr = config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "system.ntp.min-poll-interval", "5s"), IsNil)
	err = configcore.FilesystemOnlyRun(core24Dev, tr)
	c.Check(err, ErrorMatches, "invalid NTP configuration: min-poll-interval: cannot be smaller than 16s")

	tr = config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "system.ntp.new-option", "new-value"), IsNil)
	err = configcore.FilesystemOnlyRun(core24Dev, tr)
	c.Check(err, ErrorMatches, `invalid NTP configuration: unsupported configuration option "new-option"`)

	s.verifyConfigfileContent(c, s.timesyncdConfigFile, startingFileContent, "")
	c.Check(s.systemctlArgs, IsNil)

	// A valid change is applied
	tr = config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "system.ntp.save-interval", "20s"), IsNil)
	err = configcore.FilesystemOnlyRun(core24Dev, tr)
	c.Assert(err, IsNil)
	s.verifyConfigfileContent(c, s.timesyncdConfigFile, []string{
		"[Time]",
		"SaveIntervalSec=20s",
		"RootDistanceMaxSec=5s",
		"NTP=ntp.ubuntu.com",
	}, "")
	c.Check(s.systemctlArgs, DeepEquals, [][]string{
		{"reload-or-restart", "systemd-timesyncd.service"},
	})
}
