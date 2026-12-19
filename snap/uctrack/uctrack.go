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

// Result is the report from a successful track lookup.
//
// Redirect describes a move from the tracking channel to the channel to
// use. It is empty when those cleaned channels are the same. 18 and
// 18/stable are the same channel.
//
// Warning is set when a request was not fully applied as named. An applied
// request whose cleaned form differs from the channel to use was changed.
// A request whose track is neither an input nor a target was ignored.
// Warning is empty when there was no request or the request was used as
// named.
type Result struct {
	Redirect string
	Warning  string
}

// Errors reported by [Resolve]. They are wrapped, so callers must test them
// with [errors.Is] rather than by comparison.
var (
	// ErrNotApplicable indicates that track policy does not apply.
	// [Resolve] returns it, and no channel, for classic and hybrid classic
	// models, for a boot base that is not a coreXX snap, for Ubuntu Core 16,
	// for an empty tracking channel, for a boot base with no track map, and
	// for a tracking track that is neither an input nor a target. A refresh
	// then selects its channel the same way it would if the map did not exist.
	// A requested track outside the map is not this error.
	ErrNotApplicable = errors.New("cannot use Ubuntu Core tracks")
)

// SystemBootBaseApplicable returns the boot base version to consult for
// track policy, as reported by [asserts.Model.BaseCoreVersion]. It returns
// [ErrNotApplicable] for classic, hybrid classic, a boot base that is not a
// coreXX snap, and Ubuntu Core 16. It does not consult a track map. A nil
// model is an internal error.
func SystemBootBaseApplicable(model *asserts.Model) (int, error) {
	if model == nil {
		return 0, errors.New("internal error: cannot use nil model")
	}
	if model.Classic() {
		if model.HybridClassic() {
			return 0, fmt.Errorf("%w on a hybrid classic system", ErrNotApplicable)
		}
		return 0, fmt.Errorf("%w on a classic system", ErrNotApplicable)
	}

	bootBase, err := model.BaseCoreVersion()
	// An error means the model base could not be read as a coreXX snap.
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not a core boot base", ErrNotApplicable, model.Base())
	}
	// UC16 uses the core snap as both base and snapd, so there is no
	// separate snapd snap to apply track policy to.
	if bootBase == 16 {
		return 0, fmt.Errorf("%w: unsupported Ubuntu Core 16 model", ErrNotApplicable)
	}
	return bootBase, nil
}

// Resolve remaps a snapd store channel for model.
// trackingChannel is the channel snapd is tracking. requestedChannel is the
// channel the caller asked for, or empty when there is no request.
//
// The request is considered only after the tracking channel satisfies the
// map. A tracking track that is an input moves to that input's target, keeping
// the tracking risk and dropping the branch. A tracking track that is only a
// target stays, including its risk and branch. Input membership is tested
// before target membership. That lookup uses the input's map value and does
// not look the value up again.
//
// A requested track that is an input is a separate lookup of that input's
// target, and does not use the channel carried in from the tracking decision.
// The request supplies the risk and the branch is dropped. A requested track
// that is only a target is used with its risk and branch. A requested track
// that is neither is ignored.
//
// [Result.Redirect] reports a move from the tracking channel to the
// returned channel. [Result.Warning] reports a request that was changed
// or ignored.
//
// An empty tracking channel, a boot base the map does not cover, and a
// tracking track that is neither an input nor a target return [ErrNotApplicable]
// and no channel. A refresh then selects its channel the same way it
// would if the map did not exist. An unparseable channel is an internal error.
//
// The requested channel must already name a track. Risk-only resolution is
// existing channel policy and is applied by the caller before this lookup. A
// stored tracking channel may omit latest, because stable is the stored form
// of latest/stable. The returned channel is cleaned, so a latest track is
// omitted. tracks is normally [snap.Info.UbuntuCoreTracks].
func Resolve(model *asserts.Model, trackingChannel, requestedChannel string, tracks snap.UbuntuCoreTracks) (string, Result, error) {
	bootBase, err := SystemBootBaseApplicable(model)
	if err != nil {
		return "", Result{}, err
	}

	if trackingChannel == "" {
		return "", Result{}, fmt.Errorf("%w: empty tracking channel", ErrNotApplicable)
	}
	normTrackingChannel, err := normalizeTrackingChannel(trackingChannel)
	if err != nil {
		return "", Result{}, err
	}

	pairs, ok := tracks[strconv.Itoa(bootBase)]
	if !ok {
		return "", Result{}, fmt.Errorf("%w: no track map for boot base %d", ErrNotApplicable, bootBase)
	}

	// The request is considered only after the tracking channel satisfies the
	// map. Input membership is tested before target membership.
	trackingTarget, trackingRole := classifyTrack(pairs, normTrackingChannel.Track)
	if trackingRole == trackNeither {
		return "", Result{}, fmt.Errorf("%w: no track %q for boot base %d", ErrNotApplicable, normTrackingChannel.Track, bootBase)
	}
	carried := normTrackingChannel
	if trackingRole == trackInput {
		carried.Track = trackingTarget
		carried.Branch = ""
	}
	carriedChannel := carried.Clean().String()

	toChannel := carriedChannel
	warning := ""
	if requestedChannel != "" {
		normRequestedChannel, err := normalizeRequestedChannel(requestedChannel)
		if err != nil {
			return "", Result{}, err
		}

		// A requested input is a separate lookup of that input's target, and does
		// not use the channel carried in from tracking.
		requestedTarget, requestedRole := classifyTrack(pairs, normRequestedChannel.Track)
		switch requestedRole {
		case trackInput:
			normRequestedChannel.Track = requestedTarget
			normRequestedChannel.Branch = ""
			toChannel = normRequestedChannel.Clean().String()
			warning = changedRequestWarning(requestedChannel, toChannel)
		case trackTargetOnly:
			toChannel = normRequestedChannel.Clean().String()
		default:
			warning = ignoredRequestWarning(requestedChannel)
		}
	}

	return toChannel, Result{
		Redirect: redirectMessage(trackingChannel, toChannel),
		Warning:  warning,
	}, nil
}

// redirectMessage describes a move from the tracking channel to toChannel.
// It is empty when the cleaned tracking channel is already toChannel.
// 18 and 18/stable are the same channel.
func redirectMessage(trackingChannel, toChannel string) string {
	cleaned, err := cleanedChannel(trackingChannel)
	if err != nil || cleaned == toChannel {
		return ""
	}
	return fmt.Sprintf("Redirected from %s to %s.", trackingChannel, toChannel)
}

// changedRequestWarning reports an applied request whose cleaned form differs
// from the channel to use. 18 and 18/stable are the same channel.
func changedRequestWarning(requestedChannel, toChannel string) string {
	cleaned, err := cleanedChannel(requestedChannel)
	if err != nil || cleaned == toChannel {
		return ""
	}
	return fmt.Sprintf("Requested channel %s was changed to %s.", requestedChannel, toChannel)
}

func ignoredRequestWarning(requestedChannel string) string {
	return fmt.Sprintf("Requested channel %s was ignored because its track is neither an input nor a target.", requestedChannel)
}

// cleanedChannel is the channel string [snapchannel.Channel.Clean] produces.
func cleanedChannel(channel string) (string, error) {
	parsed, err := snapchannel.ParseVerbatim(channel, "-")
	if err != nil {
		return "", err
	}
	if parsed.Track == "" {
		parsed.Track = "latest"
	}
	return parsed.Clean().String(), nil
}

// normalizeTrackingChannel parses a stored tracking channel. An omitted track
// is latest, because stable is the stored form of latest/stable. The branch
// is kept.
func normalizeTrackingChannel(channel string) (snapchannel.Channel, error) {
	parsed, err := snapchannel.ParseVerbatim(channel, "-")
	if err != nil {
		return snapchannel.Channel{}, fmt.Errorf("internal error: cannot parse tracking channel: %v", err)
	}
	if parsed.Track == "" {
		parsed.Track = "latest"
	}
	return parsed, nil
}

// normalizeRequestedChannel parses a requested channel that existing channel
// policy has already resolved. A channel that still has no track is an
// internal error: the caller skipped that resolution. The branch is kept.
func normalizeRequestedChannel(channel string) (snapchannel.Channel, error) {
	parsed, err := snapchannel.ParseVerbatim(channel, "-")
	if err != nil {
		return snapchannel.Channel{}, fmt.Errorf("internal error: cannot parse requested channel: %v", err)
	}
	if parsed.Track == "" {
		return snapchannel.Channel{}, fmt.Errorf("internal error: requested channel %q has no track", channel)
	}
	return parsed, nil
}

// trackRole is how a track sits in one boot base's pairs.
type trackRole int

const (
	trackNeither trackRole = iota
	trackInput
	trackTargetOnly
)

// classifyTrack reports whether track is an input, only a target, or neither
// for one boot base. Input membership is tested before target membership.
// The returned target is the input's map value, which is not looked up again.
// An empty map value is not an input or a target.
func classifyTrack(pairs map[string]string, track string) (target string, role trackRole) {
	if mapped, ok := pairs[track]; ok && mapped != "" {
		return mapped, trackInput
	}
	for _, mapped := range pairs {
		if mapped != "" && mapped == track {
			return track, trackTargetOnly
		}
	}
	return "", trackNeither
}
