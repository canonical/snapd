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

package features

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/release"
	"github.com/snapcore/snapd/sandbox/apparmor"
)

// SnapdFeature is a named feature that may be on or off.
type SnapdFeature int

const (
	// ParallelInstances controls availability installing a snap multiple times.
	ParallelInstances SnapdFeature = iota
	// Hotplug controls availability of dynamically creating slots based on system hardware.
	Hotplug
	// UserDaemons controls availability of user mode service support.
	UserDaemons
	// HiddenSnapDataHomeDir controls if the snaps' data dir is ~/.snap/data instead of ~/snap
	HiddenSnapDataHomeDir
	// MoveSnapHomeDir controls whether snap user data under ~/snap (or ~/.snap/data) can be moved to ~/Snap.
	MoveSnapHomeDir
	// CheckDiskSpaceRemove controls free disk space check on remove whenever automatic snapshot needs to be created.
	CheckDiskSpaceRemove
	// CheckDiskSpaceInstall controls free disk space check on snap install.
	CheckDiskSpaceInstall
	// CheckDiskSpaceRefresh controls free disk space check on snap refresh.
	CheckDiskSpaceRefresh
	// Confdb enables experimental configuration based on confdb and views.
	Confdb
	// AppArmorPrompting enables AppArmor to prompt the user for permission when apps perform certain operations.
	AppArmorPrompting
	// ContentCompatLabel enables compatibility labels for the content interface.
	ContentCompatLabel
	// Clustering enables experimental clustering support.
	Clustering
	// RemoteDeviceManagement enables experimental remote management of the device
	// through the Store, including remote management of confdb.
	RemoteDeviceManagement
	// SnapDeltaFormat enables deltas that use the "snap delta" format
	SnapDeltaFormat
	// lastFeature marks the end of the features available for configuration.
	lastFeature

	// Permanently disabled features retain their identities and implementation,
	// but are not enumerated by KnownFeatures.

	// GateAutoRefreshHook enabled refresh control from snaps via
	// gate-auto-refresh hook.
	//
	// TODO:GATEREFRESH: this feature is permanently disabled and code for it
	// will be removed in a future release.
	GateAutoRefreshHook

	// Work-in-progress features are not enumerated by KnownFeatures. They are
	// not controlled through the state, they are enabled only through the
	// SNAPD_WIP environment variable.

	// SeedRefresh enables work-in-progress seed creation during model snap
	// refresh.
	SeedRefresh
	// Workloads enables work-in-progress snap workload support.
	Workloads
)

var knownFeaturesImpl = func() []SnapdFeature {
	features := make([]SnapdFeature, int(lastFeature))
	for i := range features {
		features[i] = SnapdFeature(i)
	}
	return features
}

// KnownFeatures returns the list of all known features.
func KnownFeatures() []SnapdFeature {
	return knownFeaturesImpl()
}

// featureNames maps feature constant to stable string representation.
// The constants here must be synchronized with cmd/libsnap-confine-private/feature.c
var featureNames = map[SnapdFeature]string{
	ParallelInstances: "parallel-instances",
	Hotplug:           "hotplug",

	UserDaemons: "user-daemons",

	HiddenSnapDataHomeDir: "hidden-snap-folder",
	MoveSnapHomeDir:       "move-snap-home-dir",

	CheckDiskSpaceInstall: "check-disk-space-install",
	CheckDiskSpaceRefresh: "check-disk-space-refresh",
	CheckDiskSpaceRemove:  "check-disk-space-remove",

	Confdb: "confdb",

	AppArmorPrompting:  "apparmor-prompting",
	ContentCompatLabel: "content-compatibility-label",
	Clustering:         "clustering",

	RemoteDeviceManagement: "remote-device-management",

	SnapDeltaFormat: "snap-delta-format",

	// permanently disabled features
	GateAutoRefreshHook: "gate-auto-refresh-hook",

	// work-in-progress features
	SeedRefresh: "seed-refresh",
	Workloads:   "workloads",
}

// featuresEnabledWhenUnset contains a set of features that are enabled when not explicitly configured.
var featuresEnabledWhenUnset = map[SnapdFeature]bool{
	ParallelInstances: true,
}

// featuresExported contains a set of features that are exported outside of snapd.
var featuresExported = map[SnapdFeature]bool{
	ParallelInstances: true,

	HiddenSnapDataHomeDir: true,
	MoveSnapHomeDir:       true,

	Confdb:            true,
	AppArmorPrompting: true,
}

// featuresGraduated contains features that used to be guarded by an
// experimental flag but are now always enabled.
var featuresGraduated = map[string]bool{
	"layouts":                           true,
	"robust-mount-namespace-updates":    true,
	"classic-preserves-xdg-runtime-dir": true,
	"refresh-app-awareness":             true,
	"refresh-app-awareness-ux":          true,
	"dbus-activation":                   true,
	"quota-groups":                      true,
}

// featuresPermanentlyDisabled contains features whose implementation is
// retained but which cannot be enabled through configuration.
var featuresPermanentlyDisabled = map[SnapdFeature]bool{
	GateAutoRefreshHook: true,
}

// featuresWIP contains work-in-progress features. These features are enabled
// only through the SNAPD_WIP environment variable, which holds a
// comma-separated list of feature names.
var featuresWIP = map[SnapdFeature]bool{
	SeedRefresh: true,
	Workloads:   true,
}

var (
	releaseSystemctlSupportsUserUnits = release.SystemctlSupportsUserUnits
)

// featuresSupportedCallbacks maps features to a callback function which may be
// run to determine if the feature is supported and, if not, return false along
// with a reason why the feature is unsupported. If a function has no callback
// defined, it should be assumed to be supported.
var featuresSupportedCallbacks = map[SnapdFeature]func() (bool, string){
	// UserDaemons requires user units
	UserDaemons: func() (bool, string) {
		if !releaseSystemctlSupportsUserUnits() {
			return false, "user session daemons are not supported on this system's distribution version"
		}
		return true, ""
	},
	// AppArmorPrompting requires that AppArmor supports prompting.
	AppArmorPrompting: apparmor.PromptingSupported,
}

// String returns the name of a snapd feature.
// The function panics for bogus feature values.
func (f SnapdFeature) String() string {
	if name, ok := featureNames[f]; ok {
		return name
	}
	panic(fmt.Sprintf("unknown feature flag code %d", f))
}

// IsPermanentlyDisabled reports whether a feature cannot be enabled in this build.
func (f SnapdFeature) IsPermanentlyDisabled() bool {
	return featuresPermanentlyDisabled[f]
}

// MockFeaturesPermanentlyDisabled replaces the permanently disabled features for tests.
func MockFeaturesPermanentlyDisabled(disabled map[SnapdFeature]bool) (restore func()) {
	osutil.MustBeTestBinary("MockFeaturesPermanentlyDisabled can only be used in tests")
	old := featuresPermanentlyDisabled
	featuresPermanentlyDisabled = disabled
	return func() {
		featuresPermanentlyDisabled = old
	}
}

// IsWIP reports whether a feature is a work-in-progress feature.
//
// Work-in-progress features are not controlled through the state. They are
// enabled only through the SNAPD_WIP environment variable.
func (f SnapdFeature) IsWIP() bool {
	return featuresWIP[f]
}

// isWIPEnabled reports whether the work-in-progress feature is listed in the
// SNAPD_WIP environment variable.
func (f SnapdFeature) isWIPEnabled() bool {
	name := f.String()
	for _, n := range strings.Split(os.Getenv("SNAPD_WIP"), ",") {
		if strings.TrimSpace(n) == name {
			return true
		}
	}
	return false
}

// MockFeaturesWIPEnvironment sets the SNAPD_WIP environment variable so that
// only the given work-in-progress features are enabled. It is for tests only.
func MockFeaturesWIPEnvironment(enabled ...SnapdFeature) (restore func()) {
	osutil.MustBeTestBinary("MockFeaturesWIPEnvironment can only be used in tests")
	names := make([]string, 0, len(enabled))
	for _, f := range enabled {
		if !f.IsWIP() {
			panic(fmt.Sprintf("cannot mock feature %q as enabled because that feature is not work in progress", f))
		}
		names = append(names, f.String())
	}

	old, wasSet := os.LookupEnv("SNAPD_WIP")
	os.Setenv("SNAPD_WIP", strings.Join(names, ","))
	return func() {
		if wasSet {
			os.Setenv("SNAPD_WIP", old)
		} else {
			os.Unsetenv("SNAPD_WIP")
		}
	}
}

// IsEnabledWhenUnset returns true if a feature is enabled when not set.
//
// A feature may be enabled or disabled with explicit state in snapd. If
// explicit state is absent the effective value is the implicit default
// computed by this function.
func (f SnapdFeature) IsEnabledWhenUnset() bool {
	return featuresEnabledWhenUnset[f]
}

// MockFeaturesEnabledWhenUnset replaces the default-enabled features for tests.
func MockFeaturesEnabledWhenUnset(enabled map[SnapdFeature]bool) (restore func()) {
	osutil.MustBeTestBinary("MockFeaturesEnabledWhenUnset can only be used in tests")
	old := featuresEnabledWhenUnset
	featuresEnabledWhenUnset = enabled
	return func() {
		featuresEnabledWhenUnset = old
	}
}

// IsExported returns true if a feature is copied from snapd state to a feature file.
//
// Certain features are available outside of snapd internal state and visible as control
// files in a dedicated directory. Such features can be queried for, via IsEnabled, outside
// of snapd.
func (f SnapdFeature) IsExported() bool {
	return featuresExported[f]
}

// IsGraduated returns true if feature was previously experimental and is now
// always enabled.
func IsGraduated(feature string) bool {
	return featuresGraduated[feature]
}

// Graduated returns the list of features that used to be experimental and are
// now always enabled.
func Graduated() []string {
	graduated := make([]string, 0, len(featuresGraduated))
	// TODO:GOVERSION use maps.Keys()
	for feature := range featuresGraduated {
		graduated = append(graduated, feature)
	}
	sort.Strings(graduated)
	return graduated
}

// ControlFile returns the path of the file controlling the exported feature.
//
// Snapd considers the feature enabled if the file is present.
// The contents of the file are not important.
//
// The function panics for features that are not exported.
func (f SnapdFeature) ControlFile() string {
	if !f.IsExported() {
		panic(fmt.Sprintf("cannot compute the control file of feature %q because that feature is not exported", f))
	}
	return filepath.Join(dirs.FeaturesDir, f.String())
}

// ConfigOption returns the snap name and configuration option associated with this feature.
func (f SnapdFeature) ConfigOption() (snapName, confName string) {
	return "core", "experimental." + f.String()
}

// IsSupported returns true if the feature's supported callback returns true, or
// if it has no supportedCallback. If the feature is unsupported, the returned
// string details as to why.
func (f SnapdFeature) IsSupported() (supported bool, whyNot string) {
	if callback, exists := featuresSupportedCallbacks[f]; exists {
		supported, whyNot = callback()
		if !supported {
			return false, whyNot
		}
	}
	return true, ""
}

// IsEnabled checks if a given exported snapd feature is enabled.
//
// The function panics for features that are not exported.
func (f SnapdFeature) IsEnabled() bool {
	if !f.IsExported() {
		panic(fmt.Sprintf("cannot check if feature %q is enabled because that feature is not exported", f))
	}

	if f.IsPermanentlyDisabled() {
		return false
	}

	// TODO: this returns false on errors != ErrNotExist.
	// Consider using os.Stat and handling other errors
	return osutil.FileExists(f.ControlFile())
}

type confGetter interface {
	GetMaybe(snapName, key string, result any) error
}

// Flag returns whether the given feature flag is enabled.
//
// For work-in-progress features the state is not used. Such a feature is
// enabled only if it is listed in the SNAPD_WIP environment variable.
func Flag(tr confGetter, feature SnapdFeature) (bool, error) {
	if feature.IsPermanentlyDisabled() {
		return false, nil
	}

	if feature.IsWIP() {
		return feature.isWIPEnabled(), nil
	}

	var isEnabled any
	snapName, confName := feature.ConfigOption()
	if err := tr.GetMaybe(snapName, confName, &isEnabled); err != nil {
		return false, err
	}
	switch isEnabled {
	case true, "true":
		return true, nil
	case false, "false":
		return false, nil
	case nil, "":
		return feature.IsEnabledWhenUnset(), nil
	}
	return false, fmt.Errorf("%s can only be set to 'true' or 'false', got %q", feature, isEnabled)
}

// FeatureInfo records whether a particular feature is supported and/or enabled.
//
// If the feature is not supported, it should also contain a reason describing
// why the feature is not supported. A feature is enabled if its feature flag is
// set to true, regardless of whether or not it is supported.
type FeatureInfo struct {
	Supported         bool   `json:"supported"`
	UnsupportedReason string `json:"unsupported-reason,omitempty"`
	Enabled           bool   `json:"enabled"`
}

// All returns a map from feature flags to information about that feature.
//
// In particular, the information contains whether the feature is supported
// and/or enabled. If the feature is not supported, it should also contain a
// reason describing why the feature is not supported. If a feature's value is
// not set to true or false, it is excluded from the list, since it is not in
// this case considered to be a feature flag.
func All(tr confGetter) map[string]FeatureInfo {
	knownFeatures := KnownFeatures()
	allFeaturesInfo := make(map[string]FeatureInfo, len(knownFeatures))
	for _, feature := range knownFeatures {
		enabled, err := Flag(tr, feature)
		if err != nil {
			// Skip features with values other than true or false
			continue
		}
		// Features implicitly supported if no callback exists
		supported := true
		var unsupportedReason string
		if callback, exists := featuresSupportedCallbacks[feature]; exists {
			supported, unsupportedReason = callback()
		}
		name := feature.String()
		info := FeatureInfo{
			Supported: supported,
			Enabled:   enabled,
		}
		if !supported {
			info.UnsupportedReason = unsupportedReason
		}
		allFeaturesInfo[name] = info
	}
	return allFeaturesInfo
}
