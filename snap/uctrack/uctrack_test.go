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

package uctrack_test

import (
	"errors"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/uctrack"
)

func Test(t *testing.T) { TestingT(t) }

type ucSuite struct {
	brands *assertstest.SigningAccounts
}

var _ = Suite(&ucSuite{})

func (s *ucSuite) SetUpTest(c *C) {
	brandKey, _ := assertstest.GenerateKey(752)
	store := assertstest.NewStoreStack("store", nil)
	s.brands = assertstest.NewSigningAccounts(store)
	s.brands.Register("my-brand", brandKey, nil)
}

// tracks18 onboards boot base version 18, as a full onboard would.
var tracks18 = snap.UbuntuCoreTracks{
	"18": {"latest": "18", "fips-updates": "18-fips"},
}

// tracks18Latest onboards boot base version 18 for the latest track only.
var tracks18Latest = snap.UbuntuCoreTracks{
	"18": {"latest": "18"},
}

func (s *ucSuite) TestTrackFixturesAreValid(c *C) {
	for _, tracks := range []snap.UbuntuCoreTracks{tracks18, tracks18Latest} {
		info := &snap.Info{
			SuggestedName:    "snapd",
			Version:          "1.0",
			SnapType:         snap.TypeSnapd,
			UbuntuCoreTracks: tracks,
		}
		c.Check(snap.Validate(info), IsNil)
	}
}

func (s *ucSuite) coreModel(base, gadget, kernel string) *asserts.Model {
	headers := map[string]any{
		"architecture": "amd64",
		"gadget":       gadget,
		"kernel":       kernel,
	}
	if base != "" {
		headers["base"] = base
	}
	return s.brands.Model("my-brand", "my-model", headers)
}

func (s *ucSuite) classicModel() *asserts.Model {
	return s.brands.Model("my-brand", "my-model", map[string]any{
		"architecture": "amd64",
		"classic":      "true",
	})
}

func (s *ucSuite) hybridClassicModel(base string) *asserts.Model {
	return assertstest.FakeAssertion(map[string]any{
		"type":         "model",
		"authority-id": "my-brand",
		"brand-id":     "my-brand",
		"model":        "my-model",
		"series":       "16",
		"architecture": "amd64",
		"classic":      "true",
		"distribution": "ubuntu",
		"base":         base,
		"timestamp":    "2018-01-01T08:00:00+00:00",
		"snaps": []any{
			map[string]any{
				"name": "pc-kernel",
				"id":   "pclinuxdidididididididididididid",
				"type": "kernel",
			},
			map[string]any{
				"name": "pc",
				"id":   "pcididididididididididididididid",
				"type": "gadget",
			},
		},
	}).(*asserts.Model)
}

type modelCase struct {
	id    string
	model *asserts.Model
	err   string
}

func (s *ucSuite) outOfScopeModels() []modelCase {
	return []modelCase{
		{"classic", s.classicModel(), "cannot use Ubuntu Core tracks on a classic system"},
		{"hybrid classic", s.hybridClassicModel("core22"), "cannot use Ubuntu Core tracks on a hybrid classic system"},
		{"bare base", s.coreModel("bare", "pc", "pc-kernel"), `cannot use Ubuntu Core tracks: "bare" is not a core boot base`},
		{"non-core base", s.coreModel("alt-base", "pc", "pc-kernel"), `cannot use Ubuntu Core tracks: "alt-base" is not a core boot base`},
		// UC16 has no separate snapd snap for this policy.
		{"uc16 with no base", s.coreModel("", "pc", "pc-kernel"), "cannot use Ubuntu Core tracks: unsupported Ubuntu Core 16 model"},
		{"uc16 core snap", s.coreModel("core", "pc", "pc-kernel"), "cannot use Ubuntu Core tracks: unsupported Ubuntu Core 16 model"},
		{"uc16", s.coreModel("core16", "pc", "pc-kernel"), "cannot use Ubuntu Core tracks: unsupported Ubuntu Core 16 model"},
	}
}

func (s *ucSuite) TestBootBaseVersionReturnsVersion(c *C) {
	bootBaseVersion, err := uctrack.BootBaseVersion(s.coreModel("core18", "pc=18", "pc-kernel=18"))
	c.Assert(err, IsNil)
	c.Check(bootBaseVersion, Equals, 18)
}

func (s *ucSuite) TestBootBaseVersionNilModel(c *C) {
	_, err := uctrack.BootBaseVersion(nil)
	c.Check(err, ErrorMatches, "internal error: cannot use nil model")
}

func (s *ucSuite) TestBootBaseVersionNotApplicable(c *C) {
	for _, t := range s.outOfScopeModels() {
		_, err := uctrack.BootBaseVersion(t.model)
		c.Check(err, ErrorMatches, t.err, Commentf("%s", t.id))
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("%s", t.id))
	}
}

func (s *ucSuite) TestResolveModelNotApplicable(c *C) {
	for _, t := range s.outOfScopeModels() {
		for _, requested := range []string{"", "18/edge"} {
			channel, err := uctrack.Resolve(t.model, "latest/stable", requested, tracks18Latest)
			c.Check(err, ErrorMatches, t.err, Commentf("%s requested %q", t.id, requested))
			c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("%s requested %q", t.id, requested))
			c.Check(channel, Equals, "", Commentf("%s requested %q", t.id, requested))
		}
	}
}

func (s *ucSuite) TestResolveEmptyTrackingChannelNotApplicable(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	// An empty tracking channel fails before the request is checked.
	for _, requested := range []string{"", "stable", "latest/stable", "fips-updates/stable", "20/stable", "other/stable", "foo/bar/baz/quux"} {
		channel, err := uctrack.Resolve(model, "", requested, tracks18)
		c.Assert(err, ErrorMatches, "cannot use Ubuntu Core tracks: empty tracking channel", Commentf("requested %q", requested))
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("requested %q", requested))
		c.Check(channel, Equals, "", Commentf("requested %q", requested))
	}
}

func (s *ucSuite) TestResolveBootBaseVersionWithoutTrackMapNotApplicable(c *C) {
	model := s.coreModel("core22", "pc=22", "pc-kernel=22")

	for _, tracking := range []string{"latest/stable", "22/stable", "latest/candidate"} {
		for _, requested := range []string{"", "18/edge"} {
			channel, err := uctrack.Resolve(model, tracking, requested, tracks18Latest)
			c.Assert(err, ErrorMatches, `cannot use Ubuntu Core tracks: no track map for boot base version 22`, Commentf("tracking %q requested %q", tracking, requested))
			c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("tracking %q requested %q", tracking, requested))
			c.Check(channel, Equals, "", Commentf("tracking %q requested %q", tracking, requested))
		}
	}
}

func (s *ucSuite) TestResolveEmptyOrNilTrackMapNotApplicable(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, tracks := range []snap.UbuntuCoreTracks{{}, nil} {
		channel, err := uctrack.Resolve(model, "latest/stable", "18/stable", tracks)
		c.Assert(err, ErrorMatches, `cannot use Ubuntu Core tracks: no track map for boot base version 18`)
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true)
		c.Check(channel, Equals, "")
	}
}

func (s *ucSuite) TestResolveUnknownTracksNotApplicable(c *C) {
	// Neither the tracking track nor the requested track is in the map.
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, t := range []struct {
		tracking  string
		requested string
		track     string
	}{
		{"preview/stable", "", "preview"},
		{"preview/stable", "preview/edge", "preview"},
		{"preview/stable", "other/edge", "preview"},
		{"20/stable", "", "20"},
		{"20/stable", "24/edge", "20"},
	} {
		channel, err := uctrack.Resolve(model, t.tracking, t.requested, tracks18)
		c.Assert(err, ErrorMatches, `cannot use Ubuntu Core tracks: track "`+t.track+`" is not in the track map for boot base version 18`, Commentf("tracking %q requested %q", t.tracking, t.requested))
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("tracking %q requested %q", t.tracking, t.requested))
		c.Check(channel, Equals, "", Commentf("tracking %q requested %q", t.tracking, t.requested))
	}
}

func (s *ucSuite) TestResolveUnknownTrackingTrackRedirectsRequested(c *C) {
	// A request in the map is redirected from any tracking track, so the
	// refresh does not go through the input track first.
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, t := range []struct {
		tracking  string
		requested string
		want      string
	}{
		{"preview/stable", "latest/stable", "18/stable"},
		{"preview/stable", "latest", "18/stable"},
		{"preview/beta", "latest/edge", "18/edge"},
		{"preview/stable", "latest/beta/hotfix", "18/beta"},
		{"preview/stable", "fips-updates/stable", "18-fips/stable"},
		{"preview/stable", "18/edge", "18/edge"},
		{"preview/stable", "18/edge/hotfix", "18/edge/hotfix"},
		{"preview/stable/hotfix", "18-fips/stable", "18-fips/stable"},
		{"24/edge", "latest/edge", "18/edge"},
	} {
		channel, err := uctrack.Resolve(model, t.tracking, t.requested, tracks18)
		comment := Commentf("tracking %q requested %q", t.tracking, t.requested)
		c.Assert(err, IsNil, comment)
		c.Check(channel, Equals, t.want, comment)
	}
}

func (s *ucSuite) TestResolveRemodelRedirectsRequested(c *C) {
	// Remodeling to a new boot base leaves snapd tracking a target of the
	// old boot base version, which is not in the map of the new one.
	tracks := snap.UbuntuCoreTracks{
		"20": {"latest": "20"},
		"22": {"latest": "22"},
	}
	model := s.coreModel("core22", "pc=22", "pc-kernel=22")

	channel, err := uctrack.Resolve(model, "20/stable", "latest/stable", tracks)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "22/stable")
}

func (s *ucSuite) TestResolveBootBaseVersionKeyWithNoPairsNotApplicable(c *C) {
	// Validation rejects an empty map for a boot base version. Resolve
	// still treats that invalid map as having no matching track.
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")
	tracks := snap.UbuntuCoreTracks{"18": {}}

	channel, err := uctrack.Resolve(model, "latest/stable", "", tracks)
	c.Assert(err, ErrorMatches, `cannot use Ubuntu Core tracks: track "latest" is not in the track map for boot base version 18`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveEmptyRequestedChannelRemapsTracking(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, t := range []struct {
		tracking string
		want     string
	}{
		{"latest/stable", "18/stable"},
		{"latest/candidate", "18/candidate"},
		{"latest/beta", "18/beta"},
		{"latest", "18/stable"},
		{"latest/edge", "18/edge"},
		// Moving to the mapped track drops the branch.
		{"latest/stable/mybranch", "18/stable"},
		{"latest/beta/hotfix", "18/beta"},
		{"fips-updates/stable", "18-fips/stable"},
		{"fips-updates/candidate", "18-fips/candidate"},
	} {
		channel, err := uctrack.Resolve(model, t.tracking, "", tracks18)
		c.Assert(err, IsNil, Commentf("tracking %q", t.tracking))
		c.Check(channel, Equals, t.want, Commentf("tracking %q", t.tracking))
	}
}

func (s *ucSuite) TestResolveNilModel(c *C) {
	channel, err := uctrack.Resolve(nil, "latest/stable", "", tracks18Latest)
	c.Check(err, ErrorMatches, "internal error: cannot use nil model")
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveInvalidTrackingChannel(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	channel, err := uctrack.Resolve(model, "foo/bar/baz/quux", "", tracks18Latest)
	c.Check(err, ErrorMatches, `internal error: cannot parse tracking channel: channel name has too many components: foo/bar/baz/quux`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")

	channel, err = uctrack.Resolve(s.classicModel(), "foo/bar/baz/quux", "", tracks18Latest)
	c.Check(err, ErrorMatches, `internal error: cannot parse tracking channel: channel name has too many components: foo/bar/baz/quux`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveRiskOnlyTrackingChannelHasNoTrack(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, tracking := range []string{"stable", "edge", "stable/hotfix"} {
		channel, err := uctrack.Resolve(model, tracking, "", tracks18)
		c.Check(err, ErrorMatches, `internal error: tracking channel "`+tracking+`" has no track`, Commentf("tracking %q", tracking))
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false, Commentf("tracking %q", tracking))
		c.Check(channel, Equals, "", Commentf("tracking %q", tracking))
	}

	channel, err := uctrack.Resolve(s.classicModel(), "stable", "", tracks18)
	c.Check(err, ErrorMatches, `internal error: tracking channel "stable" has no track`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveRiskOnlyRequestHasNoTrack(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	channel, err := uctrack.Resolve(model, "18-fips/stable", "edge", tracks18)
	c.Check(err, ErrorMatches, `internal error: requested channel "edge" has no track`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")

	channel, err = uctrack.Resolve(s.classicModel(), "latest/stable", "edge", tracks18)
	c.Check(err, ErrorMatches, `internal error: requested channel "edge" has no track`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveInvalidRequestedChannel(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	channel, err := uctrack.Resolve(model, "latest/stable", "foo/bar/baz/quux", tracks18Latest)
	c.Check(err, ErrorMatches, `internal error: cannot parse requested channel: channel name has too many components: foo/bar/baz/quux`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")

	channel, err = uctrack.Resolve(s.classicModel(), "latest/stable", "foo/bar/baz/quux", tracks18Latest)
	c.Check(err, ErrorMatches, `internal error: cannot parse requested channel: channel name has too many components: foo/bar/baz/quux`)
	c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, false)
	c.Check(channel, Equals, "")
}

func (s *ucSuite) TestResolveTrackingAndRequested(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	for _, t := range []struct {
		tracking  string
		requested string
		want      string
	}{
		{"latest/stable", "", "18/stable"},
		{"latest/stable", "latest", "18/stable"},
		{"latest/stable", "latest/stable", "18/stable"},
		{"latest/beta/hotfix", "", "18/beta"},
		{"latest/stable", "latest/edge", "18/edge"},
		{"latest/stable", "fips-updates/beta", "18-fips/beta"},
		{"latest/beta", "fips-updates/stable", "18-fips/stable"},
		{"latest/stable", "latest/beta/hotfix", "18/beta"},
		{"latest/stable", "fips-updates/beta/hotfix", "18-fips/beta"},
		{"latest/stable", "18/edge", "18/edge"},
		{"latest/stable", "18/edge/hotfix", "18/edge/hotfix"},
		{"latest/beta", "18/stable", "18/stable"},
		{"latest/stable", "18", "18/stable"},
		{"latest/stable", "18-fips/stable", "18-fips/stable"},
		{"latest/beta", "preview/edge", "18/beta"},
		{"latest/beta/hotfix", "preview/edge", "18/beta"},
		{"latest/stable", "24/stable", "18/stable"},
		{"fips-updates/candidate", "", "18-fips/candidate"},
		{"fips-updates/candidate", "latest/edge", "18/edge"},
		{"18/stable", "", "18/stable"},
		{"18/edge/hotfix", "", "18/edge/hotfix"},
		{"18/stable", "18/edge", "18/edge"},
		{"18/stable", "18/beta/hotfix", "18/beta/hotfix"},
		{"18/edge/hotfix", "18/stable", "18/stable"},
		{"18/stable", "18-fips/beta", "18-fips/beta"},
		{"18/stable", "latest/edge", "18/edge"},
		{"18/stable", "latest/beta/hotfix", "18/beta"},
		{"18/edge/hotfix", "latest/stable", "18/stable"},
		{"18/stable", "fips-updates/beta", "18-fips/beta"},
		{"18/stable", "preview/edge", "18/stable"},
		{"18/edge/hotfix", "preview/stable", "18/edge/hotfix"},
		{"18/stable", "24/stable", "18/stable"},
		{"18-fips/stable", "", "18-fips/stable"},
		{"18/stable", "latest/stable", "18/stable"},
		{"18-fips/beta", "18/edge", "18/edge"},
		{"18-fips/stable", "18-fips/edge", "18-fips/edge"},
		{"fips-updates/beta/hotfix", "preview/edge", "18-fips/beta"},
		{"18-fips/stable", "18/edge/hotfix", "18/edge/hotfix"},
		// An explicit request for latest leaves the FIPS track.
		{"18-fips/stable", "latest/edge", "18/edge"},
		{"18-fips/stable", "fips-updates/edge", "18-fips/edge"},
		// A request outside the map does not leave the FIPS track.
		{"18-fips/stable", "preview/edge", "18-fips/stable"},
	} {
		channel, err := uctrack.Resolve(model, t.tracking, t.requested, tracks18)
		comment := Commentf("tracking %q requested %q", t.tracking, t.requested)
		c.Assert(err, IsNil, comment)
		c.Check(channel, Equals, t.want, comment)
	}
}

func (s *ucSuite) TestResolveSelectsModelBootBaseVersion(c *C) {
	// Only the model's boot base version is consulted.
	tracks := snap.UbuntuCoreTracks{
		"18": {"latest": "18"},
		"22": {"latest": "22"},
	}
	model := s.coreModel("core22", "pc=22", "pc-kernel=22")

	channel, err := uctrack.Resolve(model, "latest/stable", "", tracks)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "22/stable")
}

func (s *ucSuite) TestResolvePartialMap(c *C) {
	model := s.coreModel("core18", "pc=18", "pc-kernel=18")

	channel, err := uctrack.Resolve(model, "latest/stable", "fips-updates/stable", tracks18Latest)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "18/stable")

	channel, err = uctrack.Resolve(model, "latest/stable", "18-fips/stable", tracks18Latest)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "18/stable")

	channel, err = uctrack.Resolve(model, "18/stable", "", tracks18Latest)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "18/stable")

	// A request in the map is redirected from a track that is not onboarded.
	channel, err = uctrack.Resolve(model, "18-fips/stable", "latest/stable", tracks18Latest)
	c.Assert(err, IsNil)
	c.Check(channel, Equals, "18/stable")

	for _, t := range []struct {
		tracking string
		track    string
	}{
		{"fips-updates/stable", "fips-updates"},
		{"18-fips/stable", "18-fips"},
	} {
		channel, err = uctrack.Resolve(model, t.tracking, "", tracks18Latest)
		c.Assert(err, ErrorMatches, `cannot use Ubuntu Core tracks: track "`+t.track+`" is not in the track map for boot base version 18`, Commentf("tracking %q", t.tracking))
		c.Check(errors.Is(err, uctrack.ErrNotApplicable), Equals, true, Commentf("tracking %q", t.tracking))
		c.Check(channel, Equals, "", Commentf("tracking %q", t.tracking))
	}
}
