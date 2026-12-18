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

package configcore

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-systemd/unit"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/release"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/sysconfig"
	"github.com/snapcore/snapd/systemd"
)

func init() {
	// add supported configuration of this module
	supportedConfigurations["core.system.ntp"] = true
	supportedConfigurations["core.system.ntp.servers"] = true
	supportedConfigurations["core.system.ntp.fallback-servers"] = true
	supportedConfigurations["core.system.ntp.max-root-time-distance"] = true
	supportedConfigurations["core.system.ntp.min-poll-interval"] = true
	supportedConfigurations["core.system.ntp.max-poll-interval"] = true
	supportedConfigurations["core.system.ntp.connection-retry-interval"] = true
	supportedConfigurations["core.system.ntp.save-interval"] = true
	// and register it as a external config
	config.RegisterExternalConfig("core", "system.ntp", getNTPFromSystemHelper)
}

// Too simplistic?
var validHostname = regexp.MustCompile(`^([a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]{0,61}[a-zA-Z0-9])(\.([a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]{0,61}[a-zA-Z0-9]))*$`).MatchString

// Match the line containing "μs:" or "us:" and capture the following digits
var timespanUsRegexp = regexp.MustCompile(`(?:μs|us):\s*(\d+)`)

var timesyncdToSnapKeyMapping = map[string]string{
	"NTP":                "servers",
	"FallbackNTP":        "fallback-servers",
	"RootDistanceMaxSec": "max-root-time-distance",
	"PollIntervalMinSec": "min-poll-interval",
	"PollIntervalMaxSec": "max-poll-interval",
	"ConnectionRetrySec": "connection-retry-interval",
	"SaveIntervalSec":    "save-interval",
}

var snapToTimesyncdKeyMapping = map[string]string{
	"servers":                   "NTP",
	"fallback-servers":          "FallbackNTP",
	"max-root-time-distance":    "RootDistanceMaxSec",
	"min-poll-interval":         "PollIntervalMinSec",
	"max-poll-interval":         "PollIntervalMaxSec",
	"connection-retry-interval": "ConnectionRetrySec",
	"save-interval":             "SaveIntervalSec",
}

const (
	// Directory and file name of the snapd-managed drop-in configuration
	// for systemd-timesyncd
	timesyncdCfgSubdir = "timesyncd.conf.d"
	timesyncdCfgFile   = "10-snapd.conf"
)

// getNTPConfig returns the NTP configuration as a map keyed by snapd option
// names. Filesystem-only configuration (image builds and target-system
// defaults) is flattened by gadget.SystemDefaults into keys such as
// "system.ntp.servers" instead of a nested "system.ntp" map, so it is read
// from the flattened keys. A configuration transaction resolves the
// "system.ntp" subtree, which also avoids merging the external configuration
// once per option.
func getNTPConfig(tr ConfGetter) (map[string]any, error) {
	if flat, ok := tr.(plainCoreConfig); ok {
		return ntpConfigFromFlattened(flat), nil
	}

	var cfg map[string]any
	err := tr.Get("core", "system.ntp", &cfg)
	if config.IsNoOption(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// ntpConfigFromFlattened extracts the NTP options from a flattened
// configuration, where they are stored as keys such as "system.ntp.servers".
// Options that are not supported are kept so that validation can reject them.
func ntpConfigFromFlattened(flat plainCoreConfig) map[string]any {
	const prefix = "system.ntp."

	cfg := map[string]any{}
	for key, value := range flat {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		cfg[strings.TrimPrefix(key, prefix)] = value
	}
	if len(cfg) == 0 {
		return nil
	}
	return cfg
}

func validateNTPSettings(tr ConfGetter) error {
	ntpCfg, err := getNTPConfig(tr)
	if err != nil {
		return fmt.Errorf("cannot get NTP config: %v", err)
	}

	for k, v := range ntpCfg {
		if err := validateSingleNTPSetting(k, v); err != nil {
			return fmt.Errorf("invalid NTP configuration: %v", err)
		}
	}

	// Validate that min-poll-interval < max-poll-interval.
	// Use the systemd-timesyncd defaults if they have not been overwritten by the user.
	// The "*String" variables are used for error messages to show the user the exact
	// input they provided in case of an error, instead of a serialized Duration, which might be different
	// (e.g. printing "1m0s" when the user input "1m").
	ntpCfgTimeWithDefault := func(cfgName, defString string) (time.Duration, string) {
		valString := defString
		if v, exists := ntpCfg[cfgName]; exists {
			valString = v.(string)
		}
		retVal, _ := time.ParseDuration(valString)
		return retVal, valString
	}

	pollIntervalMin, pollIntervalMinString := ntpCfgTimeWithDefault("min-poll-interval", "32s")
	pollIntervalMax, pollIntervalMaxString := ntpCfgTimeWithDefault("max-poll-interval", "2048s")

	if pollIntervalMin >= pollIntervalMax {
		return fmt.Errorf("invalid NTP configuration: min-poll-interval (%q) cannot be greater than or equal to max-poll-interval (%q)", pollIntervalMinString, pollIntervalMaxString)
	}
	return nil
}

func validateSingleNTPSetting(key string, value any) (err error) {
	switch key {
	case "servers", "fallback-servers":
		servers, ok := value.([]any)
		if !ok {
			return fmt.Errorf("%v is not a list of server names", key)
		}
		return validateNTPServers(servers)

	case "max-root-time-distance", "min-poll-interval", "max-poll-interval", "connection-retry-interval", "save-interval":
		valueStr, ok := value.(string)
		if !ok {
			return fmt.Errorf("%v is not a string", key)
		}
		if strings.TrimSpace(valueStr) != valueStr {
			return fmt.Errorf("%v: contains leading or trailing whitespace", key)
		}

		// The value that the user inputs should be parsed as a Go duration string for consistency
		// with other configuration options
		duration, err := time.ParseDuration(valueStr)
		if err != nil {
			return fmt.Errorf("%v: %v", key, err)
		}
		if duration < 0 {
			return fmt.Errorf("%v: duration %q cannot be negative", key, valueStr)
		}
		// systemd's minimum resolution is 1µs. Systemd ignores values below it and
		// silently truncates values above it that have sub-microsecond precision
		// (e.g. truncate 1500ns to 1us). Reject both cases.
		if duration != 0 && duration < time.Microsecond {
			return fmt.Errorf("%v: duration %q is below systemd's minimum resolution of 1µs", key, valueStr)
		}
		if duration%time.Microsecond != 0 {
			return fmt.Errorf("%v: duration %q has precision below systemd's minimum resolution of 1µs", key, valueStr)
		}
		if key == "min-poll-interval" && duration < 16*time.Second {
			return fmt.Errorf("min-poll-interval: cannot be smaller than 16s")
		}
		if key == "connection-retry-interval" && duration < 1*time.Second {
			return fmt.Errorf("connection-retry-interval: cannot be smaller than 1s")
		}
		return nil

	default:
		return fmt.Errorf("unsupported configuration option %q", key)
	}
}

func validateNTPServers(servers []any) error {
	for _, serverAny := range servers {
		server, ok := serverAny.(string)
		if !ok {
			return fmt.Errorf("server %v is not a valid string", serverAny)
		}
		if err := validateServerName(server); err != nil {
			return err
		}
	}
	return nil
}

func validateServerName(serverAddress string) error {
	// An absolute (fully-qualified) DNS name may end in a single dot. systemd
	// accepts it and does not count it toward the 253-character limit, so
	// validate the name without it while preserving the original for writing.
	// The regex only limits the length of each label, not the total length.
	hostname := strings.TrimSuffix(serverAddress, ".")
	if net.ParseIP(serverAddress) == nil && (len(hostname) > 253 || !validHostname(hostname)) {
		return fmt.Errorf("%q is not a valid server name", serverAddress)
	}
	return nil
}

func convertSystemdTimespanToUs(span string) (timeSpanUs int64, err error) {
	// The most reliable way to parse the timespans appears to be having
	// systemd-analyze do it
	cmd := exec.Command("systemd-analyze", "timespan", span)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid systemd.time timespan", span)
	}

	// Look for the line containing "μs:" or "us:" and capture the following digits
	matches := timespanUsRegexp.FindStringSubmatch(string(output))
	// We did not capture the two parts of the line ("us:" and the digits)
	if len(matches) < 2 {
		return 0, fmt.Errorf("%q is not a valid systemd.time timespan", span)
	}

	// Parse the captured string digits into an int64
	us, err := strconv.ParseInt(matches[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid systemd.time timespan", span)
	}
	return us, nil
}

func convertSystemdTimespanToGoDurationString(span string) (string, error) {
	us, err := convertSystemdTimespanToUs(span)
	if err != nil {
		return "", err
	}

	const maxDurationUs = int64(time.Duration(1<<63-1) / time.Microsecond)
	if us > maxDurationUs {
		return "", fmt.Errorf("%q is too large for a Go duration", span)
	}
	return (time.Duration(us) * time.Microsecond).String(), nil
}

// ntpConfigurationDeepEqual compares two NTP configurations and returns true if they are equal,
// false otherwise.
// The standard reflect.DeepEqual cannot be used to compare the configurations as the values
// of fields "servers" and "fallback-servers" parsed by unit.Deserialize (i.e. the oldConfig)
// are of type []string, while the ones coming from snapd are of type []any.
// reflect.DeepEqual considers them as different, but we want to consider them as equal as
// long as their content is the same.
func ntpConfigurationDeepEqual(oldConfig, newConfig map[string]any) bool {
	// Check if both maps have the same number of keys
	// Automatically handles empty and nil maps
	if len(oldConfig) != len(newConfig) {
		return false
	}

	for key, oldVal := range oldConfig {
		newVal, exists := newConfig[key]
		if !exists {
			return false
		}

		// Use the mapping function to convert all values to their string representation and
		// compare those
		// Takes case of converting and comparing []any (config read from snapd) and []string
		// (config read from the config file)
		oldValString, err := mapOptionValueSnapToTimesyncd(oldVal)
		if err != nil {
			return false
		}
		newValString, err := mapOptionValueSnapToTimesyncd(newVal)
		if err != nil {
			return false
		}

		if key == "servers" || key == "fallback-servers" {
			if oldValString != newValString {
				return false
			}
			continue
		}

		// For duration fields, compare as time.Duration values so that equivalent
		// representations like "40m" (user input) and "40m0s" (normalised from disk)
		// are treated as equal.
		oldDur, oldErr := time.ParseDuration(oldValString)
		newDur, newErr := time.ParseDuration(newValString)
		if oldErr != nil || newErr != nil || oldDur != newDur {
			return false
		}
	}
	return true
}

func isNTPConfigurationSupported(coreVersion int) bool {
	// Restrict this config to UC20+ systems
	return coreVersion >= 20
}

// minimumUCVersionForOption maps NTP options to the minimum UC version that
// supports them, as they map to systemd-timesyncd settings that only exist in
// newer systemd releases. Options not listed are supported on all systems
// where NTP configuration is supported (UC20+).
var minimumUCVersionForOption = map[string]int{
	"connection-retry-interval": 22,
	"save-interval":             24,
}

// checkNTPOptionsSupportedOnBase returns an error if any option in cfg
// requires a UC version newer than the one of the given base. Options are
// checked in sorted order so that the reported error is deterministic when
// multiple unsupported options are set.
func checkNTPOptionsSupportedOnBase(cfg map[string]any, coreVersion int) error {
	options := make([]string, 0, len(cfg))
	for option := range cfg {
		options = append(options, option)
	}
	sort.Strings(options)
	for _, option := range options {
		if minVersion, ok := minimumUCVersionForOption[option]; ok && coreVersion < minVersion {
			return fmt.Errorf("option %s is not supported on this system, requires UC%d+", option, minVersion)
		}
	}
	return nil
}

func handleNTPConfiguration(dev sysconfig.Device, tr ConfGetter, opts *fsOnlyContext) error {
	cfg, err := getNTPConfig(tr)
	if err != nil {
		return fmt.Errorf("cannot get NTP config: %v", err)
	}
	if cfg == nil {
		if opts != nil {
			// The option is not part of the configuration applied in the
			// filesystem-only context (e.g. image build), so there is
			// nothing to do
			return nil
		}
		// The option was removed (e.g. through "snap unset"), so reset the
		// snapd-managed configuration file to restore the system defaults.
		cfg = map[string]any{}
	}

	rootDir := dirs.GlobalRootDir
	if opts != nil {
		// filesystem-only context (e.g. image build)
		rootDir = opts.RootDir
	}

	// snapd manages its own drop-in configuration file,
	// /etc/systemd/timesyncd.conf.d/10-snapd.conf, leaving the main
	// configuration file and any other drop-ins installed on the system
	// untouched. Other drop-ins with higher prefix numbers can still override
	// the settings written by snapd. More explanation is found in the docstring
	// for getNTPFromSystem.
	timesyncdCfgDir := filepath.Join(dirs.SnapSystemdDirUnder(rootDir), timesyncdCfgSubdir)
	ntpConfigPath := filepath.Join(timesyncdCfgDir, timesyncdCfgFile)

	if opts == nil {
		oldConfig, err := getNTPFromSystem()
		if err != nil {
			return err
		}

		// If the configuration has not changed, there is nothing to do.
		if ntpConfigurationDeepEqual(oldConfig, cfg) {
			// Except: an empty configuration is a reset to the defaults, which
			// is achieved by removing the configuration file in the following
			// code blocks. This happens either when system.ntp is set to an
			// empty map '{}' or removed through "snap unset".
			// That reset is a no-op only if the file does not exist.
			// getNTPFromSystem returns nil both when the file is missing and
			// when it contains no supported options (e.g. only comments), so
			// the existence of the file must be checked explicitly.
			// We no-op the rest of the function when the config has not
			// changed only if it is either not empty, or the file does not
			// exist and cannot be deleted.
			_, err := os.Lstat(ntpConfigPath)
			if len(cfg) != 0 || os.IsNotExist(err) {
				return nil
			}
		}
	}

	// Check if NTP configuration is supported on this system
	// Note: It's important to check if the ntp option is actually being changed before checking
	// if it is supported because these handlers are called even if there is no change in the
	// configuration they are handling. This ensures that the unsupported error is only being
	// thrown when someone is trying to set it.
	coreVersion, err := naming.CoreVersion(dev.Base())
	if err != nil {
		return fmt.Errorf("cannot set NTP configuration: %v", err)
	}
	if !isNTPConfigurationSupported(coreVersion) {
		return errors.New("cannot set NTP configuration: unsupported on this system, requires UC20+")
	}
	// Check that the individual options are supported on this system: some
	// options require a UC version newer than the UC20 minimum of the NTP
	// configuration itself.
	if err := checkNTPOptionsSupportedOnBase(cfg, coreVersion); err != nil {
		return fmt.Errorf("cannot set NTP configuration: %v", err)
	}

	// Create the drop-in configuration folder, if not present
	if err := os.MkdirAll(timesyncdCfgDir, 0755); err != nil {
		return err
	}

	content := map[string]osutil.FileState{}
	if len(cfg) != 0 {
		content[timesyncdCfgFile] = &osutil.MemoryFileState{
			Content: serializeNTPConfiguration(cfg),
			Mode:    0644,
		}
	}
	changed, removed, err := osutil.EnsureDirState(timesyncdCfgDir, timesyncdCfgFile, content)
	if err != nil {
		return fmt.Errorf("cannot update NTP configuration: %v", err)
	}
	// Only restart systemd-timesyncd.service to pick up the updated configuration if content
	// was actually changed.
	if opts == nil && (len(changed) > 0 || len(removed) > 0) {
		sysd := systemd.New(systemd.SystemMode, &sysdLogger{})
		if err := sysd.ReloadOrRestart([]string{"systemd-timesyncd.service"}); err != nil {
			return fmt.Errorf("cannot restart timesyncd daemon after configuration change: %v", err)
		}
	}
	return nil
}

func serializeNTPConfiguration(config map[string]any) (result []byte) {
	unitOptions := []*unit.UnitOption{}
	for k, v := range config {
		unitOptionKey := mapOptionNameSnapToTimesyncd(k)
		unitOptionValue, _ := mapOptionValueSnapToTimesyncd(v)
		unitOption := *unit.NewUnitOption(
			"Time",
			unitOptionKey,
			unitOptionValue,
		)
		unitOptions = append(unitOptions, &unitOption)
	}

	// unit.Serialize should not meet I/O errors as it's reading from memory
	byteStream, _ := io.ReadAll(unit.Serialize(unitOptions))
	return byteStream
}

// getNTPFromSystemHelper is the callback registered for the "system.ntp" key.
// The key argument is ignored because getNTPFromSystem returns the full configuration
// map and the relevant subkeys are selected by other components before being shown
// to the user
func getNTPFromSystemHelper(key string) (result any, err error) {
	return getNTPFromSystem()
}

func mapOptionValueTimesyncdToSnap(option *unit.UnitOption) (result any, err error) {
	switch option.Name {
	case "NTP", "FallbackNTP":
		trimmedString := strings.TrimSpace(option.Value)
		if len(trimmedString) == 0 {
			return []string{}, nil
		}
		return strings.Fields(trimmedString), nil

	case "RootDistanceMaxSec", "PollIntervalMinSec", "PollIntervalMaxSec", "ConnectionRetrySec", "SaveIntervalSec":
		return convertSystemdTimespanToGoDurationString(strings.TrimSpace(option.Value))

	default:
		return "", nil
	}
}

func mapOptionValueSnapToTimesyncd(option any) (string, error) {
	switch option := option.(type) {
	case []string:
		// Matches fields "servers" and "fallback-servers" parsed from the current
		// configuration file
		return strings.Join(option, " "), nil

	case []any:
		// Snapd will return a []any for lists. We need to check
		// that each element is a string manually
		var builder []string
		for _, server := range option {
			s, ok := server.(string)
			if !ok {
				return "", fmt.Errorf("list contains non-string element: %T", server)
			}
			builder = append(builder, s)
		}
		return strings.Join(builder, " "), nil

	case string:
		// Matches timespan fields that are set as a Go duration string (e.g. "min-poll-interval": "32s").
		// Re-serialize the parsed duration instead of writing the user input
		// verbatim. Validation guarantees a non-negative whole number of
		// microseconds, so Duration.String() only emits units systemd
		// understands ("us", "ms", "s", "m", "h") and never "ns". The micro
		// sign is replaced with "u" for compatibility.
		d, err := time.ParseDuration(option)
		if err != nil {
			return "", err
		}
		return strings.ReplaceAll(d.String(), "µs", "us"), nil

	default:
		return "", fmt.Errorf("invalid option type: %T", option)
	}
}

func mapOptionNameTimesyncdToSnap(timesyncdOption string) string {
	if v, ok := timesyncdToSnapKeyMapping[timesyncdOption]; ok {
		return v
	}
	return ""
}

func mapOptionNameSnapToTimesyncd(snapOption string) string {
	if v, ok := snapToTimesyncdKeyMapping[snapOption]; ok {
		return v
	}
	return ""
}

// getNTPFromSystem reads the snapd-managed drop-in configuration file
// /etc/systemd/timesyncd.conf.d/10-snapd.conf and returns its contents as a map.
// Keys are translated from timesyncd names (e.g. "NTP", "RootDistanceMaxSec") to snapd-style
// names (e.g. "servers", "max-root-time-distance"). Space-separated server lists become string
// slices, and systemd.time duration values are converted to Go duration strings.
// Returns nil (no error) on classic systems, when the file is absent (no NTP
// configuration has been set through snapd), or when no recognised options are present.
// Only the snapd-managed drop-in is read: the main /etc/systemd/timesyncd.conf and
// other drop-ins installed on the system are neither read nor modified by snapd.
// This keeps `snap get` and `snap set` symmetric, as the returned configuration
// always reflects exactly what was configured through snapd.
// Note that the values returned by this function might not match the configuration
// actually used by systemd-timesyncd, which merges the main configuration file with
// all drop-ins in alphabetical order: scalar options are overwritten by later files,
// while the NTP/FallbackNTP server lists are appended together.
func getNTPFromSystem() (result map[string]any, err error) {
	if release.OnClassic {
		return nil, nil
	}

	configFilePath := filepath.Join(dirs.SnapSystemdDir, timesyncdCfgSubdir, timesyncdCfgFile)
	file, err := os.Open(configFilePath)
	if os.IsNotExist(err) {
		// A missing file is not an error, it just means that there is no custom configuration and
		//  the system is using the defaults
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read NTP configuration file %s: %v", configFilePath, err)
	}
	defer file.Close()

	unitOptions, err := unit.Deserialize(file)
	if err != nil {
		return nil, fmt.Errorf("cannot parse systemd unit in configuration file %s: %v", configFilePath, err)
	}

	val := map[string]any{}
	for _, option := range unitOptions {
		if option.Section != "Time" {
			continue
		}
		snapOptionName := mapOptionNameTimesyncdToSnap(option.Name)
		if snapOptionName == "" {
			// If the option name is empty, it means the option is not supported, so we skip it
			continue
		}
		snapOptionValue, err := mapOptionValueTimesyncdToSnap(option)
		if err != nil {
			return nil, fmt.Errorf("cannot parse NTP option: %s: %v", snapOptionName, err)
		}
		val[snapOptionName] = snapOptionValue
	}

	// Do not return an empty config "system.ntp {}" if there is no custom configuration in the file
	// We check here instead of checking the length of unitOptions, since we skip unsupported options
	if len(val) == 0 {
		return nil, nil
	}
	return val, nil
}
