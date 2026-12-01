// -*- Mode: Go; indent-tabs-mode: t -*-
//go:build !nomanagers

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

	"github.com/snapcore/snapd/gadget/quantity"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/state"
)

func init() {
	supportedConfigurations["core.disk-reservation.size"] = true
}

// MigrateDiskSpaceReservation preserves legacy disk space checks at startup.
// It must run with the state locked, before graduated feature flags are pruned.
func MigrateDiskSpaceReservation(tr RunTransaction) error {
	var migrated bool
	if err := tr.State().Get("disk-space-reservation-migrated", &migrated); err != nil && !errors.Is(err, state.ErrNoState) {
		return err
	}
	if migrated {
		return nil
	}

	// These flags are graduated, so read their persisted configuration directly.
	for _, feature := range []string{
		"check-disk-space-install",
		"check-disk-space-refresh",
		"check-disk-space-remove",
	} {
		var enabled any
		if err := tr.GetMaybe("core", "experimental."+feature, &enabled); err != nil {
			return err
		}
		switch enabled {
		case true, "true":
		case nil, "", false, "false":
			continue
		default:
			return fmt.Errorf("%s can only be set to 'true' or 'false', got %q", feature, enabled)
		}

		var reservation any
		err := tr.Get("core", "disk-reservation.size", &reservation)
		if config.IsNoOption(err) {
			return tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation)
		}
		return err
	}
	return nil
}

func validateDiskSpaceReservation(tr RunTransaction) error {
	reservation, err := coreCfg(tr, "disk-reservation.size")
	if err != nil {
		return err
	}
	if reservation == "" {
		return nil
	}
	_, err = quantity.ParseSize(reservation)
	return err
}
