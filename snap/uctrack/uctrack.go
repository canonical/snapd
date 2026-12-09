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

// Errors from track resolution. Exported errors are reported by [Resolve]
// and are wrapped, so callers must test them with [errors.Is] rather than
// by comparison.
var (
	// ErrNotApplicable indicates that track policy does not apply to the
	// model. [Resolve] returns it for classic and hybrid classic models, for
	// a boot base snap that is not coreXX, and for Ubuntu Core 16.
	ErrNotApplicable = errors.New("cannot use Ubuntu Core tracks")
	// ErrBootBaseVersionNotCovered indicates that the model's boot base
	// version has no entry in the map yet. Callers pass the channel through
	// unchanged: no restriction applies until the boot base version is onboarded.
	ErrBootBaseVersionNotCovered = errors.New("cannot find Ubuntu Core track map for boot base version")
	// ErrNoTrack indicates that the boot base version is covered but the input
	// track is neither a key nor a target of its map. Callers pass the
	// channel through unchanged.
	ErrNoTrack = errors.New("cannot find Ubuntu Core track")
	// errEmptyMap means the map has no pairs. [Resolve] returns the original
	// channel instead of this error.
	errEmptyMap = errors.New("cannot resolve an empty Ubuntu Core track map")
)

// Resolve remaps the planned store channel for model, keeping its risk and
// dropping any branch. A classic model returns [ErrNotApplicable]. A channel
// without a track means latest, as in the store. tracks is normally
// [snap.Info.UbuntuCoreTracks] of the snapd snap being planned. An empty or
// nil map is valid and does not transition: the channel is returned unchanged.
//
// It fails with [ErrNotApplicable], [ErrBootBaseVersionNotCovered] or [ErrNoTrack]
// when policy cannot be applied. [ErrBootBaseVersionNotCovered] is only for a
// non-empty map that has no entry for the model's boot base version.
func Resolve(model *asserts.Model, channel string, tracks snap.UbuntuCoreTracks) (string, error) {
	if model == nil {
		return "", errors.New("internal error: cannot use nil model")
	}

	parsed, err := snapchannel.ParseVerbatim(channel, "-")
	if err != nil {
		return "", fmt.Errorf("cannot parse input channel: %v", err)
	}
	inputTrack := parsed.Track
	if inputTrack == "" {
		inputTrack = "latest"
	}

	bootBaseVersion, err := systemBootBaseVersion(model)
	if err != nil {
		return "", err
	}

	ucTrack, err := resolveUCTrack(tracks, bootBaseVersion, inputTrack)
	// An empty or omitted map has no pairs, so the channel does not transition.
	if errors.Is(err, errEmptyMap) {
		return channel, nil
	}
	if err != nil {
		return "", err
	}

	parsed.Track = ucTrack
	parsed.Branch = ""
	return parsed.Clean().String(), nil
}

// resolveUCTrack looks up the target track for bootBaseVersion and inputTrack
// in tracks. bootBaseVersion is taken from the model, matched against the
// plain number keys of [snap.UbuntuCoreTracks] ("18", "20", ...).
// An empty or omitted map has no pairs and returns [errEmptyMap].
// A non-empty map with no entry for the boot base version returns [ErrBootBaseVersionNotCovered].
func resolveUCTrack(tracks snap.UbuntuCoreTracks, bootBaseVersion int, inputTrack string) (string, error) {
	if len(tracks) == 0 {
		return "", errEmptyMap
	}
	baseTrackMap, ok := tracks[strconv.Itoa(bootBaseVersion)]
	if !ok {
		return "", fmt.Errorf("%w %d", ErrBootBaseVersionNotCovered, bootBaseVersion)
	}
	ucTrack, found := lookupUCTrack(baseTrackMap, inputTrack)
	if !found {
		return "", fmt.Errorf("%w %s for boot base version %d", ErrNoTrack, inputTrack, bootBaseVersion)
	}
	return ucTrack, nil
}

// lookupUCTrack applies one boot base version's pairs to inputTrack.
// A map key is the track that moves, so latest moves to 18. A name that is
// already a target stays, so a later refresh does not move again.
func lookupUCTrack(baseTrackMap map[string]string, inputTrack string) (string, bool) {
	if ucTrack, ok := baseTrackMap[inputTrack]; ok && ucTrack != "" {
		return ucTrack, true
	}
	for _, target := range baseTrackMap {
		if target != "" && target == inputTrack {
			return inputTrack, true
		}
	}
	return "", false
}

// systemBootBaseVersion returns the boot base version to consult for
// track policy, as reported by [asserts.Model.BaseCoreVersion]. It fails with
// [ErrNotApplicable] when the model's system type or boot base snap puts it
// out of scope.
func systemBootBaseVersion(model *asserts.Model) (int, error) {
	if model.Classic() {
		if model.HybridClassic() {
			return 0, fmt.Errorf("%w on a hybrid classic system", ErrNotApplicable)
		}
		return 0, fmt.Errorf("%w on a classic system", ErrNotApplicable)
	}

	bootBaseVersion, err := model.BaseCoreVersion()
	// An error means the model base could not be read as a coreXX snap.
	if err != nil {
		return 0, fmt.Errorf("%w: %q is not a core boot base", ErrNotApplicable, model.Base())
	}
	// UC16 uses the core snap as both base and snapd, so there is no
	// separate snapd snap to apply track policy to.
	if bootBaseVersion == 16 {
		return 0, fmt.Errorf("%w: unsupported Ubuntu Core 16 model", ErrNotApplicable)
	}
	return bootBaseVersion, nil
}
