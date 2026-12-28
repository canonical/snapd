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

// Package uctrack implements snapd track policy for Ubuntu Core models.
//
// A track-aware snapd consults this package when resolving snapd store
// channels. Track awareness does not imply that snapd carries a track map;
// maps are added incrementally as LTS branches are onboarded.
package uctrack

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/snap"
	snapchannel "github.com/snapcore/snapd/snap/channel"
)

// ErrNotApplicable indicates that track policy does not apply.
// [BootBaseVersion] and [Resolve] report it wrapped, so callers must
// test it with [errors.Is] rather than by comparison.
var ErrNotApplicable = errors.New("cannot use Ubuntu Core tracks")

// BootBaseVersion returns the boot base version used for track policy.
// It returns [ErrNotApplicable] for classic, hybrid classic, a non-core
// boot base, and Ubuntu Core 16.
func BootBaseVersion(model *asserts.Model) (int, error) {
	if model == nil {
		return 0, errors.New("internal error: cannot use nil model")
	}
	if model.Classic() {
		if model.HybridClassic() {
			return 0, fmt.Errorf("%w on a hybrid classic system", ErrNotApplicable)
		}
		return 0, fmt.Errorf("%w on a classic system", ErrNotApplicable)
	}

	// A base that is not coreXX is outside this policy.
	bootBaseVersion, err := model.BaseCoreVersion()
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not a core boot base", ErrNotApplicable, model.Base())
	}
	// UC16 has no separate snapd snap for this policy.
	if bootBaseVersion == 16 {
		return 0, fmt.Errorf("%w: unsupported Ubuntu Core 16 model", ErrNotApplicable)
	}
	return bootBaseVersion, nil
}

// Resolve returns the channel a refresh of snapd uses for model, given the
// channel being tracked and an optional requestedChannel. trackingChannel and
// requestedChannel must name a track.
//
// If the track of requestedChannel is in the map, requestedChannel is
// redirected, whether or not the track of trackingChannel is in the map.
// Otherwise trackingChannel is redirected and requestedChannel is ignored,
// so an unmapped request does not leave a track that is in the map.
//
// An input track is redirected to its target, keeping the risk and dropping
// the branch. A target track is kept as is, including its risk and branch.
//
// On success, Resolve returns the cleaned channel. On error, Resolve
// returns an empty string. Resolve returns [ErrNotApplicable] when the
// map does not apply, including a model rejected by [BootBaseVersion],
// an empty trackingChannel, a boot base version with no map, and when
// neither the tracking track nor a requested track is in the map.
func Resolve(model *asserts.Model, trackingChannel, requestedChannel string, tracks snap.UbuntuCoreTracks) (string, error) {
	if trackingChannel == "" {
		return "", fmt.Errorf("%w: empty tracking channel", ErrNotApplicable)
	}
	parsedTrackingChannel, err := parseChannel(trackingChannel, "tracking")
	if err != nil {
		return "", err
	}
	var parsedRequestedChannel snapchannel.Channel
	if requestedChannel != "" {
		parsedRequestedChannel, err = parseChannel(requestedChannel, "requested")
		if err != nil {
			return "", err
		}
	}

	bootBaseVersion, err := BootBaseVersion(model)
	if err != nil {
		return "", err
	}

	redirects, ok := tracks[strconv.Itoa(bootBaseVersion)]
	if !ok {
		return "", fmt.Errorf("%w: no track map for boot base version %d", ErrNotApplicable, bootBaseVersion)
	}

	// A request in the map is redirected whatever the tracking track is.
	// Otherwise a refresh from an unmapped track to latest could install a
	// revision newer than the target track supports. An omitted request has
	// no track, so it is never in the map.
	resolved, ok := redirectChannel(redirects, parsedRequestedChannel)
	if !ok {
		// An unmapped request does not move snapd off a track in the map.
		resolved, ok = redirectChannel(redirects, parsedTrackingChannel)
	}
	if !ok {
		return "", fmt.Errorf("%w: track %q is not in the track map for boot base version %d", ErrNotApplicable, parsedTrackingChannel.Track, bootBaseVersion)
	}
	return resolved.Clean().String(), nil
}

// parseChannel parses a tracking or requested channel. The channel must
// name a track.
func parseChannel(channel, which string) (snapchannel.Channel, error) {
	parsed, err := snapchannel.ParseVerbatim(channel, "-")
	if err != nil {
		return snapchannel.Channel{}, fmt.Errorf("internal error: cannot parse %s channel: %v", which, err)
	}
	if parsed.Track == "" {
		return snapchannel.Channel{}, fmt.Errorf("internal error: %s channel %q has no track", which, channel)
	}
	return parsed, nil
}

// redirectChannel moves channel to the target of an input track, keeping the
// risk and dropping the branch. A target track is kept as is. It returns
// false if the track is not in the map.
func redirectChannel(redirects map[string]string, channel snapchannel.Channel) (snapchannel.Channel, bool) {
	if target, ok := redirects[channel.Track]; ok {
		channel.Track = target
		channel.Branch = ""
		return channel, true
	}
	for _, target := range redirects {
		if target == channel.Track {
			return channel, true
		}
	}
	return channel, false
}
