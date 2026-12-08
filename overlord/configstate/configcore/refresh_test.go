// -*- Mode: Go; indent-tabs-mode: t -*-
//go:build !nomanagers

/*
 * Copyright (C) 2017-2018 Canonical Ltd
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

package configcore_test

import (
	"time"

	. "gopkg.in/check.v1"
	"regexp"

	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/configstate/configcore"
)

type refreshSuite struct {
	configcoreSuite
}

var _ = Suite(&refreshSuite{})

func (s *refreshSuite) TestConfigureRefreshDeltaFormats(c *C) {
	const supportedSuffix = ", delta format must be one of: \"snap-1-1-xdelta3\", \"xdelta3\""

	for _, tc := range []struct {
		value any
		want  string
		err   string
	}{
		{"unknown", "", `unsupported format "unknown" in refresh.delta-formats` + supportedSuffix},
		{"xdelta3,xdelta3", "", `duplicate delta format "xdelta3" in refresh.delta-formats`},
		{",xdelta3", "", `unsupported format "" in refresh.delta-formats` + supportedSuffix},
		{"xdelta3,", "", `unsupported format "" in refresh.delta-formats` + supportedSuffix},
		{"xdelta3,,snap-1-1-xdelta3", "", `unsupported format "" in refresh.delta-formats` + supportedSuffix},
		{"xdelta3, snap-1-1-xdelta3", "", `unsupported format " snap-1-1-xdelta3" in refresh.delta-formats` + supportedSuffix},
		{`"xdelta3"`, "", `unsupported format "\"xdelta3\"" in refresh.delta-formats` + supportedSuffix},
		{[]string{"xdelta3"}, "", `unsupported format "[xdelta3]" in refresh.delta-formats` + supportedSuffix},
		{[]string{}, "", `unsupported format "[]" in refresh.delta-formats` + supportedSuffix},
		{false, "", `unsupported format "false" in refresh.delta-formats` + supportedSuffix},
	} {
		s.state.Lock()
		tr := config.NewTransaction(s.state)
		c.Assert(tr.Set("core", "refresh.delta-formats", tc.value), IsNil)
		s.state.Unlock()
		err := configcore.Run(classicDev, configcore.NewRunTransaction(tr, nil))
		if tc.err != "" {
			c.Check(err, ErrorMatches, regexp.QuoteMeta(tc.err))
		} else {
			c.Assert(err, IsNil)
			s.state.Lock()
			tr.Commit()
			var formats string
			err := config.NewTransaction(s.state).Get("core", "refresh.delta-formats", &formats)
			s.state.Unlock()
			if tc.value == nil {
				c.Check(config.IsNoOption(err), Equals, true)
			} else {
				c.Assert(err, IsNil)
			}
			c.Check(formats, DeepEquals, tc.want)
		}
	}
}

func (s *refreshSuite) TestExperimentalSnapDeltaFormatDoesNotMigrate(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	for _, tc := range []struct {
		flag     bool
		explicit any
	}{
		{true, nil},
		{false, nil},
		{true, "xdelta3"},
		{false, "snap-1-1-xdelta3,xdelta3"},
	} {
		tr := configcore.NewRunTransaction(config.NewTransaction(s.state), nil)
		c.Assert(tr.Set("core", "experimental.snap-delta-format", tc.flag), IsNil)
		c.Assert(tr.Set("core", "refresh.delta-formats", tc.explicit), IsNil)
		s.state.Unlock()
		err := configcore.Run(classicDev, tr)
		s.state.Lock()
		c.Assert(err, IsNil)
		var formats, flag any
		c.Assert(tr.GetMaybe("core", "refresh.delta-formats", &formats), IsNil)
		c.Check(formats, Equals, tc.explicit)
		c.Assert(tr.Get("core", "experimental.snap-delta-format", &flag), IsNil)
		c.Check(flag, Equals, tc.flag)
	}
}

func (s *refreshSuite) TestConfigureRefreshDeltaFormatsUnset(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	setupTr := config.NewTransaction(s.state)
	c.Assert(setupTr.Set("core", "refresh.delta-formats", "xdelta3"), IsNil)
	setupTr.Commit()
	tr := configcore.NewRunTransaction(config.NewTransaction(s.state), nil)
	c.Assert(tr.Set("core", "refresh.delta-formats", nil), IsNil)
	s.state.Unlock()
	err := configcore.Run(classicDev, tr)
	s.state.Lock()
	c.Assert(err, IsNil)
	tr.Commit()

	var formats any
	readTr := config.NewTransaction(s.state)
	c.Check(config.IsNoOption(readTr.Get("core", "refresh.delta-formats", &formats)), Equals, true)
}

func (s *refreshSuite) TestConfigureRefreshDeltaFormatsIgnoresStoredInvalidValue(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	for _, value := range []any{"future-format", []string{"xdelta3"}} {
		tr := config.NewTransaction(s.state)
		c.Assert(tr.Set("core", "refresh.delta-formats", value), IsNil)
		tr.Commit()
		runTr := configcore.NewRunTransaction(config.NewTransaction(s.state), nil)
		c.Assert(runTr.Set("core", "refresh.rate-limit", "1MB"), IsNil)
		s.state.Unlock()
		err := configcore.Run(classicDev, runTr)
		s.state.Lock()
		c.Assert(err, IsNil)
	}
}

func (s *refreshSuite) TestConfigureRefreshTimerHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.timer": "8:00~12:00/2",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureRefreshTimerRejected(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.timer": "invalid",
		},
	})
	c.Assert(err, ErrorMatches, `cannot parse "invalid": "invalid" is not a valid weekday`)
}

func (s *refreshSuite) TestConfigureRefreshTimerManagedIgnored(c *C) {
	for _, opt := range []string{"refresh.timer", "refresh.schedule"} {
		cfg := &mockConf{
			state: s.state,
			// invalid value present in the state
			conf: map[string]any{
				opt: "managed",
			},
		}
		s.state.Lock()
		s.state.OkayWarnings(time.Now())
		s.state.Unlock()
		err := configcore.Run(classicDev, cfg)
		c.Assert(err, IsNil)

		s.state.Lock()
		c.Check(cfg.conf[opt], Equals, "managed")
		s.state.Unlock()
	}
}

func (s *refreshSuite) TestConfigureRefreshTimerManagedChangeError(c *C) {
	for _, opt := range []string{"refresh.timer", "refresh.schedule"} {
		cfg := &mockConf{
			state: s.state,
			conf: map[string]any{
				// valid value in the state, should remain intact
				opt: "fri",
			},
			changes: map[string]any{
				opt: "managed",
			},
		}
		err := configcore.Run(classicDev, cfg)
		c.Assert(err, ErrorMatches, `cannot set schedule to managed`)
		// old value still present
		c.Check(cfg.conf[opt], Equals, "fri")
	}
}

func (s *refreshSuite) TestConfigureLegacyRefreshScheduleHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.schedule": "8:00-12:00",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureLegacyRefreshScheduleRejected(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.schedule": "invalid",
		},
	})
	c.Assert(err, ErrorMatches, `cannot parse "invalid": not a valid interval`)

	// check that refresh.schedule is verified against legacy parser
	err = configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.schedule": "8:00~12:00/2",
		},
	})
	c.Assert(err, ErrorMatches, `cannot parse "8:00~12:00": not a valid interval`)
}

func (s *refreshSuite) TestConfigureRefreshHoldHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.hold": "2018-08-18T15:00:00Z",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureRefreshHoldForeverHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.hold": "forever",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureRefreshHoldInvalid(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.hold": "invalid",
		},
	})
	c.Assert(err, ErrorMatches, `refresh\.hold cannot be parsed:.*`)
}

func (s *refreshSuite) TestConfigureRefreshHoldOnMeteredInvalid(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.metered": "invalid",
		},
	})
	c.Assert(err, ErrorMatches, `refresh\.metered value "invalid" is invalid`)
}

func (s *refreshSuite) TestConfigureRefreshHoldOnMeteredHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.metered": "hold",
		},
	})
	c.Assert(err, IsNil)

	err = configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.metered": "",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureRefreshRetainHappy(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.retain": "4",
		},
	})
	c.Assert(err, IsNil)
}

func (s *refreshSuite) TestConfigureRefreshRetainUnderRange(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.retain": "1",
		},
	})
	c.Assert(err, ErrorMatches, `retain must be a number between 2 and 20, not "1"`)
}

func (s *refreshSuite) TestConfigureRefreshRetainOverRange(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.retain": "100",
		},
	})
	c.Assert(err, ErrorMatches, `retain must be a number between 2 and 20, not "100"`)
}

func (s *refreshSuite) TestConfigureRefreshRetainInvalid(c *C) {
	err := configcore.Run(classicDev, &mockConf{
		state: s.state,
		conf: map[string]any{
			"refresh.retain": "invalid",
		},
	})
	c.Assert(err, ErrorMatches, `retain must be a number between 2 and 20, not "invalid"`)
}

func (s *refreshSuite) TestConfigureRefreshMaxInhibitionDays(c *C) {
	data := []struct {
		val any
		err string
	}{
		{val: "zzz", err: `max-inhibition-days must be a number between 1 and 21, not "zzz"`},
		{val: "-1", err: `max-inhibition-days must be a number between 1 and 21, not "-1"`},
		{val: -1, err: `max-inhibition-days must be a number between 1 and 21, not "-1"`},
		{val: "23", err: `max-inhibition-days must be a number between 1 and 21, not "23"`},
		{val: 0, err: `max-inhibition-days must be a number between 1 and 21, not "0"`},
		// happy cases
		{val: nil}, // default value (14 days)
		{val: ""},  // default value (14 days)
		{val: 1},
		{val: "1"},
		{val: 14},
	}
	for _, tc := range data {
		err := configcore.Run(classicDev, &mockConf{
			state: s.state,
			conf: map[string]any{
				"refresh.max-inhibition-days": tc.val,
			},
		})
		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err)
		} else {
			c.Check(err, IsNil)
		}
	}
}
