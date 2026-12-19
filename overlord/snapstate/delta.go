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

package snapstate

import (
	"strings"

	"github.com/snapcore/snapd/arch"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/snap/squashfs"
	"github.com/snapcore/snapd/strutil"
)

type deltaFormatConfig interface {
	Get(snapName, key string, result any) error
}

// RefreshDeltaFormats returns the ordered, non-empty list of formats from the
// comma-separated refresh.delta-formats option.
// Invalid stored entries are logged and skipped, falling back to xdelta3 if none
// remain or the option cannot be read. When absent or empty, the default is
// xdelta3, preceded by snap-1-1-xdelta3 on amd64, ppc64el and suitable arm64 CPUs.
// ARM suitability is checked using each processor's implementer and part IDs:
// on big.LITTLE-style systems a single big out-of-order core is enough, only
// systems where all cores are little in-order CPUs are limited to xdelta3.
// The caller must hold the state lock when using a config transaction.
func RefreshDeltaFormats(tr deltaFormatConfig) []string {
	var fallbackDeltaFormats = squashfs.SupportedDeltaFormats(squashfs.DeltaFormatOpts{WithSnapDeltaFormat: false})

	var value any
	err := tr.Get("core", "refresh.delta-formats", &value)
	if err != nil && !config.IsNoOption(err) {
		logger.Noticef("cannot read refresh.delta-formats, using xdelta3: %v", err)
		return fallbackDeltaFormats
	}
	if value == nil {
		return platformDefaultDeltaFormats()
	}

	option, ok := value.(string)
	if !ok {
		logger.Noticef("invalid refresh.delta-formats value %v: must be a comma-separated list of delta formats, using xdelta3", value)
		return fallbackDeltaFormats
	}
	if option == "" {
		return platformDefaultDeltaFormats()
	}
	supported := squashfs.SupportedDeltaFormats(squashfs.DeltaFormatOpts{WithSnapDeltaFormat: true})
	var formats []string
	for _, format := range strings.Split(option, ",") {
		if !strutil.ListContains(supported, format) {
			logger.Noticef("skipping unsupported delta format %v in refresh.delta-formats", format)
			continue
		}
		if strutil.ListContains(formats, format) {
			logger.Noticef("skipping duplicate delta format %q in refresh.delta-formats", format)
			continue
		}
		formats = append(formats, format)
	}
	if len(formats) == 0 {
		logger.Noticef("refresh.delta-formats contains no supported delta formats, using xdelta3")
		return fallbackDeltaFormats
	}
	return formats
}

func platformDefaultDeltaFormats() []string {
	enabled := false
	switch arch.DpkgArchitecture() {
	case "amd64", "ppc64el":
		enabled = true
	case "arm64":
		var err error
		enabled, err = armCPUAllowsSnapDelta()
		if err != nil {
			logger.Noticef("cannot determine ARM CPU suitability for snap deltas, using xdelta3: %v", err)
		}
	}
	return squashfs.SupportedDeltaFormats(squashfs.DeltaFormatOpts{WithSnapDeltaFormat: enabled})
}

func armCPUAllowsSnapDelta() (bool, error) {
	cpus, err := arch.ARMCPUs()
	if err != nil {
		return false, err
	}
	// On big.LITTLE-style systems one big out-of-order core is enough; only
	// restrict to xdelta3 when every core is a little in-order CPU.
	for _, cpu := range cpus {
		if !cpu.IsARMLittleInOrder() {
			return true, nil
		}
	}
	return false, nil
}
