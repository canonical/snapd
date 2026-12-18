// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018 Canonical Ltd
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

package state_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"gopkg.in/check.v1"

	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/testutil"
)

func (stateSuite) testMarshalWarning(shown bool, c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	st.Warnf("hello")
	now := time.Now()

	expectedNumKeys := 5
	if shown {
		expectedNumKeys++ // last-shown
		st.OkayWarnings(now)
	}

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, "hello")
	buf, err := json.Marshal(ws)
	c.Assert(err, check.IsNil)

	var v []map[string]string
	c.Assert(json.Unmarshal(buf, &v), check.IsNil)
	c.Assert(v, check.HasLen, 1)
	c.Check(v[0], check.HasLen, expectedNumKeys)
	c.Check(v[0]["message"], check.DeepEquals, "hello")
	c.Check(v[0]["expire-after"], check.Equals, state.DefaultWarningExpireAfter.String())
	c.Check(v[0]["repeat-after"], check.Equals, state.DefaultWarningShowAgainAfter.String())
	c.Check(v[0]["first-added"], check.Equals, v[0]["last-added"])
	t, err := time.Parse(time.RFC3339, v[0]["first-added"])
	c.Assert(err, check.IsNil)
	dt := t.Sub(now)
	// 'now' was just *after* creating the warning
	c.Check(dt <= 0, check.Equals, true)
	c.Check(-time.Minute < dt, check.Equals, true)
	if shown {
		t, err := time.Parse(time.RFC3339, v[0]["last-shown"])
		c.Assert(err, check.IsNil)
		dt := t.Sub(now)
		// 'now' was just *before* marking the warning as shown
		c.Check(0 <= dt, check.Equals, true)
		c.Check(dt < time.Minute, check.Equals, true)
	}
}

func (s stateSuite) TestMarshalWarning(c *check.C) {
	s.testMarshalWarning(false, c)
}

func (s stateSuite) TestMarshalShownWarning(c *check.C) {
	s.testMarshalWarning(true, c)
}

func (stateSuite) TestMarshalWarningWithDetail(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const detail = "this warning contains details"
	const showAfter = 2 * time.Hour

	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: showAfter})

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": "+detail)

	// The API/marshalled message is the details, but the backing notice
	// remains keyed by the generic warning message.
	buf, err := json.Marshal(ws)
	c.Assert(err, check.IsNil)
	var v []map[string]string
	c.Assert(json.Unmarshal(buf, &v), check.IsNil)
	c.Assert(v, check.HasLen, 1)
	c.Check(v[0]["message"], check.Equals, key+": "+detail)
	c.Check(ws[0].BackingNotice().Key(), check.Equals, key)
}

func (s stateSuite) TestAddWarningWithBadMessages(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	c.Check(func() { st.Warnf("") }, check.PanicMatches,
		`internal error: cannot add warning notice with invalid key ""`,
	)

	c.Check(func() { st.Warnf(" ") }, check.PanicMatches,
		`internal error: cannot add warning notice with invalid key " "`,
	)
}

func (s stateSuite) TestAddWarningWithDetail(c *check.C) {
	key := "warning-with-detail"
	detail := "this warning contains details"

	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	opts := &state.AddWarningOptions{Details: detail}
	st.AddWarning(key, opts)
	restore()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["key"], check.Equals, key)
	c.Check(n["last-data"], check.DeepEquals, map[string]any{
		"details":              detail,
		"details-last-changed": t0.Format(time.RFC3339Nano),
	})

	ws := st.AllWarnings()
	c.Check(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": "+detail)
}

func (stateSuite) TestAddWarningDetailChangeResetsLastShown(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: "first detail", ShowAgainAfter: showAfter})
	restore()

	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)

	t1 := t0.Add(time.Hour)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: "second detail", ShowAgainAfter: showAfter})
	restore()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": second detail")
	c.Check(ws[0].BackingNotice().Key(), check.Equals, key)
	c.Check(ws[0].BackingNotice().NoticeFirstOccurred().Equal(t0), check.Equals, true)
	c.Check(ws[0].LastAdded().Equal(t1), check.Equals, true)

	// The details changed, so the warning is treated as new content and the
	// last-shown marker is cleared.
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)

	// Consequently it is pending again immediately.
	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": second detail")

	// Still a single notice, keyed by the generic message.
	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].Key(), check.Equals, key)
	c.Check(notices[0].LastData()["details"], check.Equals, "second detail")
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))
	_, hasLastShown := notices[0].LastData()["last-shown"]
	c.Check(hasLastShown, check.Equals, false)
}

func (stateSuite) TestAddWarningSameDetailPreservesLastShown(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const detail = "the same detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: showAfter})
	restore()

	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)

	t1 := t0.Add(time.Minute)
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: showAfter})
	restore()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": "+detail)
	c.Check(ws[0].LastAdded().Equal(t1), check.Equals, true)

	// Repeating the same details must keep the last-shown value and details
	// change timestamp.
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(t.UTC()), check.Equals, true)
	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t0.Format(time.RFC3339Nano))

	pending, _ := st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
}

func (stateSuite) TestAddWarningPreservesDetailsLastChanged(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: "first detail", ShowAgainAfter: showAfter})
	restore()

	// Change the details and record when the change happened.
	t1 := t0.Add(time.Minute)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: "second detail", ShowAgainAfter: showAfter})
	restore()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))

	// An identical re-add must keep the recorded details change time.
	t2 := t1.Add(time.Minute)
	defer state.MockTime(t2)()
	restore = state.MockNextNoticeTimestamp(t2)
	st.AddWarning(key, &state.AddWarningOptions{Details: "second detail", ShowAgainAfter: showAfter})
	restore()

	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))
}

func (stateSuite) TestAddWarningAddingDetailResetsLastShown(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{ShowAgainAfter: showAfter})
	restore()

	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)

	t1 := t0.Add(time.Minute)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: "new detail", ShowAgainAfter: showAfter})
	restore()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": new detail")
	c.Check(ws[0].BackingNotice().Key(), check.Equals, key)

	// Going from no details to details is a content change.
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)
	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))

	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": new detail")
}

func (stateSuite) TestOkayWarningsRejectsStaleAckAfterDetailChange(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: "first detail", ShowAgainAfter: showAfter})
	restore()

	// The client reads the warning with the first details.
	ws, readTime := st.PendingWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": first detail")

	// The details change before the client acknowledges them.
	t1 := readTime.Add(time.Hour)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: "second detail", ShowAgainAfter: showAfter})
	restore()

	// The acknowledgement refers to content the client never saw, so it must
	// not mark the warning as shown.
	c.Check(st.OkayWarnings(readTime), check.Equals, 0)

	ws = st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key+": second detail")
	// last-shown must stay empty.
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)

	// The new details must still be pending.
	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": second detail")
}

func (stateSuite) TestOkayWarningsNotLostAfterDetailChange(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: "first detail", ShowAgainAfter: showAfter})
	restore()

	_, readTime := st.PendingWarnings()

	// The details change after the first read.
	t1 := readTime.Add(time.Hour)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: "second detail", ShowAgainAfter: showAfter})
	restore()

	// A client that reads the changed warning can still acknowledge it: the
	// acknowledgement must not be lost just because the details changed.
	pending, ackTime := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": second detail")
	c.Assert(st.OkayWarnings(ackTime), check.Equals, 1)

	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(ackTime.UTC()), check.Equals, true)
}

func (stateSuite) TestOkayWarningsDetailsChangedAfterCutoff(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "cannot refresh due to running apps"
	opts := func(details string) *state.AddWarningOptions {
		return &state.AddWarningOptions{Details: details, ShowAgainAfter: 24 * time.Hour}
	}

	t0 := time.Date(2026, time.December, 14, 10, 0, 0, 0, time.UTC)
	defer state.MockTime(t0)()

	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, opts("(a)"))
	restore()

	// "snap warnings" shows "(a)" and saves this cutoff
	cutoff := t0.Add(time.Second)

	// the details change after the user looked
	t1 := t0.Add(time.Minute)
	defer state.MockTime(t1)()
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, opts("(a, b)"))
	restore()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))

	// "snap okay" with the saved cutoff must not ack the unseen "(a, b)"
	c.Check(st.OkayWarnings(cutoff), check.Equals, 0)
	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": (a, b)")

	// but an identical re-add after the user looked must not block the ack
	_, cutoff = st.PendingWarnings()

	t2 := t1.Add(time.Minute)
	defer state.MockTime(t2)()
	restore = state.MockNextNoticeTimestamp(t2)
	st.AddWarning(key, opts("(a, b)"))
	restore()

	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))

	c.Check(st.OkayWarnings(cutoff), check.Equals, 1)
}

func (stateSuite) TestOkayWarningsRejectsCutoffBeforeDetailsWarningCreated(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const showAfter = 2 * time.Hour

	t0 := time.Now().UTC().Add(-time.Hour)
	restore := state.MockNextNoticeTimestamp(t0.Add(time.Minute))
	st.AddWarning(key, &state.AddWarningOptions{Details: "detail", ShowAgainAfter: showAfter})
	restore()

	// The cutoff predates the warning. The warning was created with its
	// details, so no details-last-changed timestamp is recorded and the
	// firstAdded fallback must reject the acknowledgement.
	c.Check(st.OkayWarnings(t0), check.Equals, 0)

	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": detail")

	lastShown, err := st.AllWarnings()[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)
}

func (stateSuite) TestWarningEmptyDetailFallsBackToKey(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-without-detail"

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: ""})
	restore()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, key)

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	_, hasDetails := notices[0].LastData()["details"]
	c.Check(hasDetails, check.Equals, false)
	_, hasDetailsLastChanged := notices[0].LastData()["details-last-changed"]
	c.Check(hasDetailsLastChanged, check.Equals, false)

	// Show the warning and repeat it with no details. The last-shown value must
	// be preserved and no details-last-changed field should appear.
	c.Assert(st.OkayWarnings(t0), check.Equals, 1)

	t1 := t0.Add(time.Minute)
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(key, &state.AddWarningOptions{Details: ""})
	restore()

	ws = st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(t0), check.Equals, true)

	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	_, hasDetails = notices[0].LastData()["details"]
	c.Check(hasDetails, check.Equals, false)
	_, hasDetailsLastChanged = notices[0].LastData()["details-last-changed"]
	c.Check(hasDetailsLastChanged, check.Equals, false)
}

func (stateSuite) TestEmptyStateWarnings(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	ws := st.AllWarnings()
	c.Check(ws, check.HasLen, 0)
}

func (stateSuite) TestDeleteExpired(c *check.C) {
	const dt = 20 * time.Millisecond
	oldTime := time.Now().Add(dt - state.DefaultWarningExpireAfter)
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	st.Warnf("hello again") // adding this twice to trigger the swap in sort
	restore := state.MockNextNoticeTimestamp(oldTime)
	st.Warnf("hello")
	restore()
	st.Warnf("hello again")

	allWs := st.AllWarnings()
	c.Assert(allWs, check.HasLen, 2)

	time.Sleep(2 * dt)
	now := time.Now()

	c.Assert(allWs, check.HasLen, 2)
	c.Check(fmt.Sprintf("%q", allWs), check.Equals, `["hello" "hello again"]`)
	c.Check(allWs[0].Expired(now), check.Equals, true)
	c.Check(allWs[0].ShowAgainAfter(now), check.Equals, true)
	c.Check(allWs[1].Expired(now), check.Equals, false)
	c.Check(allWs[1].ShowAgainAfter(now), check.Equals, true)

	allWs = st.AllWarnings()
	c.Check(allWs, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", allWs), check.Equals, `["hello again"]`)
}

func (stateSuite) TestExpiredWarningLastShownNotPreserved(c *check.C) {
	restore := state.MockDefaultWarningExpireAfter(10 * time.Millisecond)
	defer restore()

	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	st.Warnf("hello")
	now := time.Now()
	st.OkayWarnings(now)

	allWs := st.AllWarnings()
	c.Assert(allWs, check.HasLen, 1)
	w := allWs[0]
	c.Check(w.Expired(now), check.Equals, false)

	lastShown1, err := w.LastShown()
	c.Check(err, check.IsNil)
	c.Check(lastShown1, check.Equals, now.UTC())
	time.Sleep(testutil.HostScaledTimeout(30 * time.Millisecond))
	now = time.Now()
	c.Check(w.Expired(now), check.Equals, true)

	st.Warnf("hello")
	allWs = st.AllWarnings()
	c.Assert(allWs, check.HasLen, 1)
	w = allWs[0]
	now = time.Now()
	c.Check(w.Expired(now), check.Equals, false)
	lastShown2, err := w.LastShown()
	c.Check(err, check.IsNil)
	c.Check(lastShown2, check.Not(check.Equals), lastShown1)
	var t time.Time
	c.Check(lastShown2, check.Equals, t)
}

func (stateSuite) TestExpiredWarningWithDetailRecreated(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	const detail = "the same detail"
	const showAfter = 24 * time.Hour

	t0 := time.Now().UTC()
	restore := state.MockTime(t0)
	defer restore()

	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: showAfter})

	// Show the warning so the expired notice has a last-shown value that must
	// not be preserved when it is recreated.
	tOldShown := t0.Add(time.Minute)
	c.Assert(st.OkayWarnings(tOldShown), check.Equals, 1)

	oldWarnings := st.AllWarnings()
	c.Assert(oldWarnings, check.HasLen, 1)
	oldNotice := oldWarnings[0].BackingNotice()
	oldID := oldNotice.ID()
	c.Check(oldNotice.LastData()["details"], check.Equals, detail)
	c.Check(oldNotice.LastData()["details-last-changed"], check.Equals, t0.Format(time.RFC3339Nano))
	c.Check(oldNotice.LastData()["last-shown"], check.Equals, tOldShown.Format(time.RFC3339Nano))

	// Advance past the warning's expiration and recreate it with the same
	// details. Because the old notice expired, it is treated as a new notice
	// rather than a repeat.
	tNew := t0.Add(state.DefaultWarningExpireAfter + time.Hour)
	restoreNewTime := state.MockTime(tNew)
	defer restoreNewTime()

	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: showAfter})

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	newNotice := notices[0]
	c.Check(newNotice.ID(), check.Not(check.Equals), oldID)
	c.Check(newNotice.LastData()["details"], check.Equals, detail)
	c.Check(newNotice.LastData()["details-last-changed"], check.Equals, tNew.Format(time.RFC3339Nano))
	c.Check(newNotice.LastData()["details-last-changed"], check.Not(check.Equals), t0.Format(time.RFC3339Nano))
	_, hasLastShown := newNotice.LastData()["last-shown"]
	c.Check(hasLastShown, check.Equals, false)

	// ShowAgainAfter must use the new details timestamp: a cutoff predating the
	// recreation cannot acknowledge it.
	staleCutoff := tNew.Add(-time.Nanosecond)
	c.Check(st.OkayWarnings(staleCutoff), check.Equals, 0)
	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, key+": "+detail)

	// A cutoff at the new occurrence time can acknowledge it.
	c.Check(st.OkayWarnings(tNew), check.Equals, 1)
	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(tNew), check.Equals, true)

	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
}

func (stateSuite) TestOldRepeatedWarning(c *check.C) {
	now := time.Now()
	oldTime := now.UTC().Add(-2 * state.DefaultWarningExpireAfter)
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	restore := state.MockNextNoticeTimestamp(oldTime)
	st.Warnf("hello")
	restore()
	st.Warnf("hello")

	allWs := st.AllWarnings()
	c.Assert(allWs, check.HasLen, 1)
	w := allWs[0]
	c.Check(w.Expired(now), check.Equals, false)
	// firstAdded for the latest warning is not oldTime since
	// expired notices are not repeated.
	c.Check(w.ShowAgainAfter(now), check.Equals, false)
	c.Check(w.BackingNotice().NoticeFirstOccurred().After(oldTime), check.Equals, true)
}

func (stateSuite) TestCheckpoint(c *check.C) {
	b := &fakeStateBackend{}
	st := state.New(b)
	st.Lock()
	st.Warnf("hello")
	st.Unlock()
	c.Assert(b.checkpoints, check.HasLen, 1)

	st2, err := state.ReadState(nil, bytes.NewReader(b.checkpoints[0]))
	c.Assert(err, check.IsNil)
	st2.Lock()
	defer st2.Unlock()
	ws := st2.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", ws), check.Equals, `["hello"]`)
}

func (stateSuite) TestWarningWithDetailCheckpointData(c *check.C) {
	b := &fakeStateBackend{}
	st := state.New(b)
	st.Lock()

	const key = "warning-with-detail"
	const detail = "this warning contains details"
	const unshownKey = "warning-with-detail-unshown"
	const unshownDetail = "this warning was never shown"

	t0 := time.Now().UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.AddWarning(key, &state.AddWarningOptions{Details: detail, ShowAgainAfter: 2 * time.Hour})
	restore()
	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)

	t1 := t0.Add(time.Hour)
	restore = state.MockNextNoticeTimestamp(t1)
	st.AddWarning(unshownKey, &state.AddWarningOptions{Details: unshownDetail, ShowAgainAfter: 2 * time.Hour})
	restore()
	st.Unlock()

	st2, err := state.ReadState(nil, bytes.NewReader(b.checkpoints[0]))
	c.Assert(err, check.IsNil)
	st2.Lock()
	defer st2.Unlock()

	notices := st2.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 2)
	c.Check(notices[0].Key(), check.Equals, key)
	c.Check(notices[0].LastData()["details"], check.Equals, detail)
	c.Check(notices[0].LastData()["details-last-changed"], check.Equals, t0.Format(time.RFC3339Nano))
	c.Check(notices[1].Key(), check.Equals, unshownKey)
	c.Check(notices[1].LastData()["details"], check.Equals, unshownDetail)
	c.Check(notices[1].LastData()["details-last-changed"], check.Equals, t1.Format(time.RFC3339Nano))
	_, hasLastShown := notices[1].LastData()["last-shown"]
	c.Check(hasLastShown, check.Equals, false)

	ws := st2.AllWarnings()
	c.Assert(ws, check.HasLen, 2)
	c.Check(ws[0].String(), check.Equals, key+": "+detail)
	c.Check(ws[1].String(), check.Equals, unshownKey+": "+unshownDetail)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(t.UTC()), check.Equals, true)

	// The persisted details-last-changed timestamp must still reject a cutoff
	// predating the details and accept one at the details timestamp or later.
	staleCutoff := t1.Add(-time.Nanosecond)
	c.Check(ws[1].ShowAgainAfter(staleCutoff), check.Equals, false)
	c.Check(ws[1].ShowAgainAfter(t1), check.Equals, true)
	c.Check(st2.OkayWarnings(staleCutoff), check.Equals, 0)
	c.Check(st2.OkayWarnings(t1), check.Equals, 1)

	ws = st2.AllWarnings()
	c.Assert(ws, check.HasLen, 2)
	lastShown, err = ws[1].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(t1), check.Equals, true)
}

func (stateSuite) TestWarningsSummaryReturnsLastLastAdded(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	t0 := time.Now().Add(-100 * time.Hour)
	restore := state.MockNextNoticeTimestamp(t0)
	st.Warnf("hello")
	restore()
	n, t := st.WarningsSummary()
	c.Check(n, check.Equals, 1)
	c.Check(t.Equal(t0), check.Equals, true)
}

func (stateSuite) TestShowAndOkay(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	st.Warnf("number one")
	n, _ := st.WarningsSummary()
	c.Check(n, check.Equals, 1)
	ws1, t1 := st.PendingWarnings()
	c.Assert(ws1, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", ws1), check.Equals, `["number one"]`)

	st.Warnf("number two")
	ws2, t2 := st.PendingWarnings()
	c.Assert(ws2, check.HasLen, 2)
	c.Check(fmt.Sprintf("%q", ws2), check.Equals, `["number one" "number two"]`)
	c.Assert(t2.After(t1), check.Equals, true)

	n = st.OkayWarnings(t1)
	c.Check(n, check.Equals, 1)

	ws, _ := st.PendingWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", ws), check.Equals, `["number two"]`)

	n = st.OkayWarnings(t2)
	c.Check(n, check.Equals, 1)

	ws, _ = st.PendingWarnings()
	c.Check(ws, check.HasLen, 0)

	st.UnshowAllWarnings()
	ws, _ = st.PendingWarnings()
	c.Check(ws, check.HasLen, 2)
}

func (stateSuite) TestShowAndOkayWithRepeats(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	const myShowAgainAfter = 2 * time.Second
	st.Warnf("hello")
	ws, t1 := st.PendingWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", ws), check.Equals, `["hello"]`)

	n := st.OkayWarnings(t1)
	c.Check(n, check.Equals, 1)

	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: myShowAgainAfter})

	ws, _ = st.PendingWarnings()
	c.Check(ws, check.HasLen, 0) // not enough time has passed

	time.Sleep(myShowAgainAfter)

	ws, _ = st.PendingWarnings()
	c.Check(ws, check.HasLen, 1)
	c.Check(fmt.Sprintf("%q", ws), check.Equals, `["hello"]`)
}

func (stateSuite) TestRemoveWarning(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	// cannot replace a non existing warning
	err := st.RemoveWarning("this warning does not exist")
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
	ws := st.AllWarnings()
	c.Check(ws, check.HasLen, 0)

	st.Warnf("this warning exists")
	ws = st.AllWarnings()
	c.Check(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, "this warning exists")

	// check warning is removed
	err = st.RemoveWarning("this warning exists")
	c.Assert(err, check.IsNil)
	ws = st.AllWarnings()
	c.Check(ws, check.HasLen, 0)
}

func (stateSuite) TestRemoveWarningWithDetail(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const key = "warning-with-detail"
	st.AddWarning(key, &state.AddWarningOptions{Details: "this warning contains details"})

	// Removal uses the generic key, not the details shown to the user.
	c.Assert(st.RemoveWarning(key), check.IsNil)
	c.Check(st.AllWarnings(), check.HasLen, 0)
	c.Check(st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}}), check.HasLen, 0)
	c.Assert(st.RemoveWarning(key), testutil.ErrorIs, state.ErrNoState)
}

func (stateSuite) TestWarningsReadWithoutStateLock(c *check.C) {
	st := state.New(nil)

	ws := st.AllWarnings()
	c.Check(ws, check.HasLen, 0)
	ws, ts := st.PendingWarnings()
	c.Check(ws, check.HasLen, 0)
	c.Check(ts.IsZero(), check.Equals, false)
	count, ts := st.WarningsSummary()
	c.Check(count, check.Equals, 0)
	c.Check(ts.IsZero(), check.Equals, true)

	st.Lock()
	st.Warnf("this warning exists")
	st.Unlock()

	ws = st.AllWarnings()
	c.Check(ws, check.HasLen, 1)
	ws, ts = st.PendingWarnings()
	c.Check(ws, check.HasLen, 1)
	c.Check(ts.IsZero(), check.Equals, false)
	count, ts = st.WarningsSummary()
	c.Check(count, check.Equals, 1)
	c.Check(ts.IsZero(), check.Equals, false)
}

func (stateSuite) TestAddWarningBackingNotice(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const showAgainAfter = 2 * time.Hour
	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: showAgainAfter})

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	n := notices[0]
	c.Check(n.Type(), check.Equals, state.WarningNotice)
	c.Check(n.Key(), check.Equals, "hello")
	c.Check(n.LastData()["show-again-after"], check.Equals, showAgainAfter.String())
	_, ok := n.LastData()["last-shown"]
	c.Check(ok, check.Equals, false)
	m := noticeToMap(c, n)
	c.Check(m["expire-after"], check.Equals, state.DefaultWarningExpireAfter.String())
	c.Check(m["occurrences"], check.Equals, 1.0)

	id := n.ID()
	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: showAgainAfter})
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	n = notices[0]
	c.Check(n.ID(), check.Equals, id)
	c.Check(n.LastData()["show-again-after"], check.Equals, showAgainAfter.String())
	_, ok = n.LastData()["last-shown"]
	c.Check(ok, check.Equals, false)
	c.Check(noticeToMap(c, n)["occurrences"], check.Equals, 2.0)

	st.AddWarning("no-show-again-after", nil)
	notices = st.Notices(&state.NoticeFilter{
		Types: []state.NoticeType{state.WarningNotice},
		Keys:  []string{"no-show-again-after"},
	})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].LastData(), check.IsNil)
}

func (stateSuite) TestWarningsAPIsIgnoreNonWarningNotices(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	addNotice(c, st, nil, state.ChangeUpdateNotice, "change", nil)
	addNotice(c, st, nil, state.RefreshInhibitNotice, "-", nil)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "prompt", nil)
	st.Warnf("warning")

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, "warning")

	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, "warning")

	n, _ := st.WarningsSummary()
	c.Check(n, check.Equals, 1)
}

func (stateSuite) TestWarningFilterCutoffTime(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	fixedTime := time.Now()
	restore := state.MockTime(fixedTime)
	defer restore()
	st.Warnf("one")
	st.Warnf("two")
	n, _ := st.WarningsSummary()
	// this is 1 when using only the wall clock without
	// accounting for possible lastNoticeTimestamps later than
	// the wall clock
	c.Check(n, check.Equals, 2)
}

func (stateSuite) TestOkayWarningsUpdatesBackingNoticeData(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const showAgainAfter = 2 * time.Hour
	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: showAgainAfter})
	oldWs := st.AllWarnings()
	c.Assert(oldWs, check.HasLen, 1)
	oldW := oldWs[0]
	oldLastShown, err := oldW.LastShown()
	c.Check(err, check.IsNil)
	c.Check(oldLastShown.IsZero(), check.Equals, true)

	addNotice(c, st, nil, state.ChangeUpdateNotice, "change", &state.AddNoticeOptions{
		Data: map[string]string{"k": "v"},
	})

	_, t := st.PendingWarnings()
	c.Check(st.OkayWarnings(t), check.Equals, 1)

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Check(err, check.IsNil)
	c.Check(lastShown, check.Equals, t.UTC())
	c.Check(ws[0].BackingNotice().LastData()["show-again-after"], check.Equals, showAgainAfter.String())

	// OkayWarnings replaces the backing notice rather than mutating the old one.
	oldLastShown, err = oldW.LastShown()
	c.Check(err, check.IsNil)
	c.Check(oldLastShown.IsZero(), check.Equals, true)

	changes := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(changes, check.HasLen, 1)
	c.Check(changes[0].LastData(), check.DeepEquals, map[string]string{"k": "v"})
}

func (stateSuite) TestUnshowAllWarningsPreservesOtherData(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	const showAgainAfter = 2 * time.Hour
	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: showAgainAfter})
	addNotice(c, st, nil, state.ChangeUpdateNotice, "change", &state.AddNoticeOptions{
		Data: map[string]string{"k": "v"},
	})

	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)
	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	_, err := ws[0].LastShown()
	c.Check(err, check.IsNil)

	st.UnshowAllWarnings()

	ws = st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Check(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)
	c.Check(ws[0].BackingNotice().LastData()["show-again-after"], check.Equals, showAgainAfter.String())
	_, ok := ws[0].BackingNotice().LastData()["last-shown"]
	c.Check(ok, check.Equals, false)

	changes := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(changes, check.HasLen, 1)
	c.Check(changes[0].LastData(), check.DeepEquals, map[string]string{"k": "v"})
}

func (stateSuite) TestRemoveWarningIsTypeSpecific(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	st.Warnf("same-key")
	addNotice(c, st, nil, state.ChangeUpdateNotice, "same-key", nil)

	c.Assert(st.RemoveWarning("same-key"), check.IsNil)
	c.Check(st.AllWarnings(), check.HasLen, 0)

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].Key(), check.Equals, "same-key")

	c.Assert(st.RemoveWarning("same-key"), testutil.ErrorIs, state.ErrNoState)
}

func (stateSuite) TestLongWarningMessageAllowed(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	message := strings.Repeat("a", 300)
	st.Warnf(message)

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].Key(), check.Equals, message)

	_, err := st.AddNotice(nil, state.ChangeUpdateNotice, message, nil)
	c.Assert(err, check.ErrorMatches, `internal error: cannot add change-update notice with invalid key: key must be 256 bytes or less`)
}

func (stateSuite) TestPendingWarningsAndSummaryIgnoreExpired(c *check.C) {
	restoreExpire := state.MockDefaultWarningExpireAfter(10 * time.Millisecond)
	defer restoreExpire()

	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	t0 := time.Now().UTC()
	restoreTime := state.MockTime(t0)
	st.Warnf("expired")
	restoreTime()

	t1 := t0.Add(20 * time.Millisecond)
	restoreTime = state.MockTime(t1)
	defer restoreTime()

	c.Check(st.AllWarnings(), check.HasLen, 0)
	pending, _ := st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
	n, _ := st.WarningsSummary()
	c.Check(n, check.Equals, 0)
}

func (stateSuite) TestWarningNoticeCheckpointData(c *check.C) {
	b := &fakeStateBackend{}
	st := state.New(b)
	st.Lock()
	const showAgainAfter = 2 * time.Hour
	st.AddWarning("hello", &state.AddWarningOptions{ShowAgainAfter: showAgainAfter})
	_, t := st.PendingWarnings()
	c.Assert(st.OkayWarnings(t), check.Equals, 1)
	st.Unlock()
	c.Assert(b.checkpoints, check.HasLen, 1)

	st2, err := state.ReadState(nil, bytes.NewReader(b.checkpoints[0]))
	c.Assert(err, check.IsNil)
	st2.Lock()
	defer st2.Unlock()

	notices := st2.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	n := notices[0]
	c.Check(n.Type(), check.Equals, state.WarningNotice)
	c.Check(n.Key(), check.Equals, "hello")
	c.Check(n.LastData()["show-again-after"], check.Equals, showAgainAfter.String())
	lastShown, err := time.Parse(time.RFC3339Nano, n.LastData()["last-shown"])
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(t.UTC()), check.Equals, true)
	c.Check(noticeToMap(c, n)["expire-after"], check.Equals, state.DefaultWarningExpireAfter.String())
}

func (stateSuite) TestWarningsSummaryMultipleShowable(c *check.C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	t0 := time.Now().Add(-time.Hour).UTC()
	restore := state.MockNextNoticeTimestamp(t0)
	st.Warnf("old")
	restore()

	t1 := time.Now().UTC()
	restore = state.MockNextNoticeTimestamp(t1)
	st.Warnf("new")
	restore()

	n, last := st.WarningsSummary()
	c.Check(n, check.Equals, 2)
	c.Check(last.Equal(t1), check.Equals, true)
}

type oldWarningJSON struct {
	Message     string     `json:"message"`
	FirstAdded  time.Time  `json:"first-added"`
	LastAdded   time.Time  `json:"last-added"`
	LastShown   *time.Time `json:"last-shown,omitempty"`
	ExpireAfter string     `json:"expire-after,omitempty"`
	RepeatAfter string     `json:"repeat-after,omitempty"`
}

func migrateWarningsState(c *check.C, warnings []oldWarningJSON, notices []any, lastNoticeID int, lastNoticeTimestamp time.Time) []byte {
	stateJSON, err := json.Marshal(map[string]any{
		"data":                  map[string]any{},
		"changes":               map[string]any{},
		"tasks":                 map[string]any{},
		"warnings":              warnings,
		"notices":               notices,
		"last-change-id":        0,
		"last-task-id":          0,
		"last-lane-id":          0,
		"last-notice-id":        lastNoticeID,
		"last-notice-timestamp": lastNoticeTimestamp,
	})
	c.Assert(err, check.IsNil)
	return stateJSON
}

type migrateWarningCase struct {
	message     string
	firstAdded  time.Time
	lastAdded   time.Time
	lastShown   *time.Time
	expireAfter string
	repeatAfter string

	skipped bool
	skipLog string

	wantExpireAfter    string
	wantShowAgainAfter string
}

func warningsFromMigrateCases(cases []migrateWarningCase) []oldWarningJSON {
	warnings := make([]oldWarningJSON, len(cases))
	for i, tc := range cases {
		warnings[i] = oldWarningJSON{
			Message:     tc.message,
			FirstAdded:  tc.firstAdded,
			LastAdded:   tc.lastAdded,
			LastShown:   tc.lastShown,
			ExpireAfter: tc.expireAfter,
			RepeatAfter: tc.repeatAfter,
		}
	}
	return warnings
}

func (stateSuite) TestMigrateWarnings(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	logBuf, restoreLog := logger.MockLogger()
	defer restoreLog()

	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-5 * time.Minute)
	lastShown := now.Add(-2 * time.Minute)
	customExpireAfter := 48 * time.Hour
	customShowAgainAfter := 2 * time.Hour
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()
	defaultShowAgainAfter := state.DefaultWarningShowAgainAfter.String()

	cases := []migrateWarningCase{
		{
			message:            "first test warning",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded,
			lastShown:          &lastShown,
			expireAfter:        defaultExpireAfter,
			repeatAfter:        defaultShowAgainAfter,
			wantExpireAfter:    defaultExpireAfter,
			wantShowAgainAfter: defaultShowAgainAfter,
		},
		{
			message:            "custom expiry warning",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded.Add(time.Second),
			lastShown:          &lastShown,
			expireAfter:        customExpireAfter.String(),
			repeatAfter:        customShowAgainAfter.String(),
			wantExpireAfter:    customExpireAfter.String(),
			wantShowAgainAfter: customShowAgainAfter.String(),
		},
		{
			message:            "missing repeat-after",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded.Add(2 * time.Second),
			expireAfter:        defaultExpireAfter,
			wantExpireAfter:    defaultExpireAfter,
			wantShowAgainAfter: defaultShowAgainAfter,
		},
		{
			message:            "missing expire-after",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded.Add(3 * time.Second),
			lastShown:          &lastShown,
			repeatAfter:        defaultShowAgainAfter,
			wantExpireAfter:    defaultExpireAfter,
			wantShowAgainAfter: defaultShowAgainAfter,
		},
		{
			message:            "invalid expire-after",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded.Add(4 * time.Second),
			expireAfter:        "24d",
			repeatAfter:        defaultShowAgainAfter,
			wantExpireAfter:    defaultExpireAfter,
			wantShowAgainAfter: defaultShowAgainAfter,
		},
		{
			message:            "invalid repeat-after",
			firstAdded:         firstAdded,
			lastAdded:          lastAdded.Add(5 * time.Second),
			expireAfter:        defaultExpireAfter,
			repeatAfter:        "24d",
			wantExpireAfter:    defaultExpireAfter,
			wantShowAgainAfter: defaultShowAgainAfter,
		},
		{
			message:         "zero repeat-after",
			firstAdded:      firstAdded,
			lastAdded:       lastAdded.Add(6 * time.Second),
			expireAfter:     defaultExpireAfter,
			repeatAfter:     "0s",
			wantExpireAfter: defaultExpireAfter,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warningsFromMigrateCases(cases), []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	logs := logBuf.String()
	c.Check(strings.Count(logs, "warning skipped in migration:"), check.Equals, 0)

	expected := make(map[string]migrateWarningCase)
	expectedIDs := make(map[string]string)
	nextID := 1
	for _, tc := range cases {
		expected[tc.message] = tc
		expectedIDs[tc.message] = fmt.Sprintf("%d", nextID)
		nextID++
	}

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, len(expected))
	c.Check(st.NumNotices(), check.Equals, len(expected))

	// check that lastRepeated values are unique
	seenLastRepeated := make(map[time.Time]string)
	for _, notice := range notices {
		exp, ok := expected[notice.Key()]
		c.Assert(ok, check.Equals, true, check.Commentf("unexpected warning %q", notice.Key()))
		c.Check(notice.ID(), check.Equals, expectedIDs[notice.Key()])
		c.Check(notice.Type(), check.Equals, state.WarningNotice)
		c.Check(notice.NoticeFirstOccurred().Equal(exp.firstAdded), check.Equals, true)
		c.Check(notice.NoticeLastOccurred().Equal(exp.lastAdded), check.Equals, true)
		c.Check(notice.LastRepeated().Before(now), check.Equals, false)
		c.Check(notice.LastRepeated().After(exp.lastAdded), check.Equals, true)
		if previous, ok := seenLastRepeated[notice.LastRepeated()]; ok {
			c.Errorf("warnings %q and %q have the same last-repeated time %s", previous, notice.Key(), notice.LastRepeated())
		}
		seenLastRepeated[notice.LastRepeated()] = notice.Key()
		c.Check(noticeToMap(c, notice)["expire-after"], check.Equals, exp.wantExpireAfter)

		if exp.wantShowAgainAfter == "" {
			_, ok := notice.LastData()["show-again-after"]
			c.Check(ok, check.Equals, false)
		} else {
			c.Check(notice.LastData()["show-again-after"], check.Equals, exp.wantShowAgainAfter)
		}

		if exp.lastShown == nil {
			_, ok := notice.LastData()["last-shown"]
			c.Check(ok, check.Equals, false)
		} else {
			c.Check(notice.LastData()["last-shown"], check.Equals, exp.lastShown.Format(time.RFC3339Nano))
		}
	}

	c.Check(st.LastNoticeTimestamp().Equal(notices[len(notices)-1].LastRepeated()), check.Equals, true)
}

func (stateSuite) TestMigrateRefreshInhibitWarning(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	const legacyMessage = "cannot refresh (z-snap, a-snap) due running apps; close running apps to continue refresh."
	const wantKey = "cannot refresh snaps due to running apps"
	const wantDetails = `("a-snap", "z-snap"); close running apps to continue refresh.`
	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-5 * time.Minute)
	warnings := []oldWarningJSON{{
		Message:     legacyMessage,
		FirstAdded:  firstAdded,
		LastAdded:   lastAdded,
		ExpireAfter: state.DefaultWarningExpireAfter.String(),
		RepeatAfter: state.DefaultWarningShowAgainAfter.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	n := notices[0]
	// Legacy messages separated snap names with ", "; the migrated details
	// must trim and sort them to match the current details format.
	c.Check(n.Key(), check.Equals, wantKey)
	c.Check(n.NoticeFirstOccurred().Equal(firstAdded), check.Equals, true)
	c.Check(n.LastData()["show-again-after"], check.Equals, state.DefaultWarningShowAgainAfter.String())
	c.Check(n.LastData()["details"], check.Equals, wantDetails)
	c.Check(n.LastData()["details-last-changed"], check.Equals, firstAdded.Format(time.RFC3339Nano))

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].String(), check.Equals, wantKey+": "+wantDetails)

	pending, _ := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)

	// A cutoff predating the migrated warning must not acknowledge it.
	c.Check(st.OkayWarnings(firstAdded.Add(-time.Second)), check.Equals, 0)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)

	// A cutoff at or after its first occurrence can acknowledge it.
	c.Check(st.OkayWarnings(now), check.Equals, 1)
	ws = st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err = ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.Equal(now), check.Equals, true)

	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
}

func (stateSuite) TestMigrateWarningsSkips(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	logBuf, restoreLog := logger.MockLogger()
	defer restoreLog()

	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-5 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()
	defaultShowAgainAfter := state.DefaultWarningShowAgainAfter.String()

	cases := []migrateWarningCase{
		{
			message:     " ",
			firstAdded:  firstAdded,
			lastAdded:   lastAdded,
			expireAfter: defaultExpireAfter,
			repeatAfter: defaultShowAgainAfter,
			skipped:     true,
			skipLog:     `warning skipped in migration: cannot add warning notice with invalid key " "`,
		},
		{
			message:     "",
			firstAdded:  firstAdded,
			lastAdded:   lastAdded,
			expireAfter: defaultExpireAfter,
			repeatAfter: defaultShowAgainAfter,
			skipped:     true,
			skipLog:     `warning skipped in migration: cannot add warning notice with invalid key ""`,
		},
		{
			message:     "no first-added",
			lastAdded:   lastAdded,
			expireAfter: defaultExpireAfter,
			repeatAfter: defaultShowAgainAfter,
			skipped:     true,
			skipLog:     "warning skipped in migration: empty first-added",
		},
		{
			message:     "no last-added",
			firstAdded:  firstAdded,
			expireAfter: defaultExpireAfter,
			repeatAfter: defaultShowAgainAfter,
			skipped:     true,
			skipLog:     "warning skipped in migration: empty last-added",
		},
		{
			message:     "expired warning",
			firstAdded:  firstAdded,
			lastAdded:   now.Add(-2 * time.Hour),
			expireAfter: time.Hour.String(),
			repeatAfter: defaultShowAgainAfter,
			skipped:     true,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warningsFromMigrateCases(cases), []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	logs := logBuf.String()
	skipLogCount := 0
	for _, tc := range cases {
		if tc.skipLog != "" {
			skipLogCount++
			c.Check(strings.Contains(logs, tc.skipLog), check.Equals, true, check.Commentf("missing log %q", tc.skipLog))
		}
	}
	c.Check(strings.Count(logs, "warning skipped in migration:"), check.Equals, skipLogCount)

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Check(notices, check.HasLen, 0)
	c.Check(st.NumNotices(), check.Equals, 0)
	c.Check(st.LastNoticeTimestamp().IsZero(), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsLastRepeatedIsFresh(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-3 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	warnings := []oldWarningJSON{
		{
			Message:     "warning one",
			FirstAdded:  firstAdded,
			LastAdded:   lastAdded,
			ExpireAfter: defaultExpireAfter,
		},
		{
			Message:     "warning two",
			FirstAdded:  firstAdded.Add(time.Minute),
			LastAdded:   lastAdded,
			ExpireAfter: defaultExpireAfter,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 2)

	wantFirstAdded := map[string]time.Time{
		"warning one": firstAdded,
		"warning two": firstAdded.Add(time.Minute),
	}
	seen := make(map[time.Time]string)
	for _, notice := range notices {
		c.Check(notice.NoticeFirstOccurred().Equal(wantFirstAdded[notice.Key()]), check.Equals, true)
		c.Check(notice.NoticeLastOccurred().Equal(lastAdded), check.Equals, true)
		c.Check(notice.LastRepeated().Before(now), check.Equals, false)
		c.Check(notice.LastRepeated().After(lastAdded), check.Equals, true)
		if previous, ok := seen[notice.LastRepeated()]; ok {
			c.Errorf("warnings %q and %q have the same last-repeated time %s", previous, notice.Key(), notice.LastRepeated())
		}
		seen[notice.LastRepeated()] = notice.Key()
	}

	c.Check(st.LastNoticeTimestamp().Equal(notices[len(notices)-1].LastRepeated()), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsExistingWarningNotice(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	noticeFirst := now.Add(-30 * time.Minute)
	noticeLast := now.Add(-20 * time.Minute)
	noticeShown := now.Add(-15 * time.Minute)
	warningFirst := now.Add(-10 * time.Minute)
	warningLast := now.Add(-5 * time.Minute)
	warningShown := now.Add(-1 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	existingNotice := map[string]any{
		"id":             "1",
		"type":           string(state.WarningNotice),
		"key":            "same warning",
		"first-occurred": noticeFirst,
		"last-occurred":  noticeLast,
		"last-repeated":  noticeLast,
		"occurrences":    1,
		"expire-after":   defaultExpireAfter,
		"last-data": map[string]string{
			"show-again-after": "1h0m0s",
			"last-shown":       noticeShown.Format(time.RFC3339Nano),
		},
	}
	warnings := []oldWarningJSON{{
		Message:     "same warning",
		FirstAdded:  warningFirst,
		LastAdded:   warningLast,
		ExpireAfter: defaultExpireAfter,
		RepeatAfter: "2h0m0s",
		LastShown:   &warningShown,
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{existingNotice}, 1, noticeLast)))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	notice := notices[0]
	// the existing notice is repeated with the migrated warning's fields
	c.Check(notice.ID(), check.Equals, "1")
	c.Check(notice.Key(), check.Equals, "same warning")
	c.Check(notice.NoticeFirstOccurred().Equal(warningFirst), check.Equals, true)
	c.Check(notice.NoticeLastOccurred().Equal(warningLast), check.Equals, true)
	c.Check(notice.LastRepeated().Equal(now), check.Equals, true)
	c.Check(notice.LastRepeated().After(noticeLast), check.Equals, true)
	c.Check(noticeToMap(c, notice)["occurrences"], check.Equals, 2.0)
	c.Check(notice.LastData()["show-again-after"], check.Equals, "2h0m0s")
	c.Check(notice.LastData()["last-shown"], check.Equals, warningShown.Format(time.RFC3339Nano))
	c.Check(st.Notice("1"), check.Equals, notice)
}

func (stateSuite) TestMigrateWarningsExistingWarningNoticePreservesLastShown(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	noticeFirst := now.Add(-30 * time.Minute)
	noticeLast := now.Add(-20 * time.Minute)
	noticeShown := now.Add(-15 * time.Minute)
	warningFirst := now.Add(-10 * time.Minute)
	warningLast := now.Add(-5 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	existingNotice := map[string]any{
		"id":             "1",
		"type":           string(state.WarningNotice),
		"key":            "same warning",
		"first-occurred": noticeFirst,
		"last-occurred":  noticeLast,
		"last-repeated":  noticeLast,
		"occurrences":    1,
		"expire-after":   defaultExpireAfter,
		"last-data": map[string]string{
			"show-again-after": "1h0m0s",
			"last-shown":       noticeShown.Format(time.RFC3339Nano),
		},
	}
	warnings := []oldWarningJSON{{
		Message:     "same warning",
		FirstAdded:  warningFirst,
		LastAdded:   warningLast,
		ExpireAfter: defaultExpireAfter,
		RepeatAfter: "2h0m0s",
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{existingNotice}, 1, noticeLast)))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	notice := notices[0]
	c.Check(notice.ID(), check.Equals, "1")
	c.Check(notice.Key(), check.Equals, "same warning")
	c.Check(notice.NoticeFirstOccurred().Equal(warningFirst), check.Equals, true)
	c.Check(notice.NoticeLastOccurred().Equal(warningLast), check.Equals, true)
	c.Check(notice.LastRepeated().Equal(now), check.Equals, true)
	c.Check(noticeToMap(c, notice)["occurrences"], check.Equals, 2.0)
	c.Check(notice.LastData()["show-again-after"], check.Equals, "2h0m0s")
	c.Check(notice.LastData()["last-shown"], check.Equals, noticeShown.Format(time.RFC3339Nano))
}

func (stateSuite) TestMigrateRefreshInhibitWarningDoesNotPreserveMismatchedLastShown(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	const legacyMessage = "cannot refresh (a-snap, b-snap) due running apps; close running apps to continue refresh."
	const wantKey = "cannot refresh snaps due to running apps"
	const wantDetails = `("a-snap", "b-snap"); close running apps to continue refresh.`
	noticeFirst := now.Add(-30 * time.Minute)
	noticeLast := now.Add(-20 * time.Minute)
	noticeShown := now.Add(-15 * time.Minute)
	warningFirst := now.Add(-10 * time.Minute)
	warningLast := now.Add(-5 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	// An existing notice has acknowledged details for only a-snap.
	existingNotice := map[string]any{
		"id":             "1",
		"type":           string(state.WarningNotice),
		"key":            wantKey,
		"first-occurred": noticeFirst,
		"last-occurred":  noticeLast,
		"last-repeated":  noticeLast,
		"occurrences":    1,
		"expire-after":   defaultExpireAfter,
		"last-data": map[string]string{
			"show-again-after": "24h0m0s",
			"details":          `("a-snap"); close running apps to continue refresh.`,
			"last-shown":       noticeShown.Format(time.RFC3339Nano),
		},
	}
	warnings := []oldWarningJSON{{
		Message:     legacyMessage,
		FirstAdded:  warningFirst,
		LastAdded:   warningLast,
		ExpireAfter: defaultExpireAfter,
		RepeatAfter: state.DefaultWarningShowAgainAfter.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{existingNotice}, 1, noticeLast)))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	notice := notices[0]
	c.Check(notice.Key(), check.Equals, wantKey)
	c.Check(notice.LastData()["details"], check.Equals, wantDetails)
	c.Check(notice.LastData()["details-last-changed"], check.Equals, warningFirst.Format(time.RFC3339Nano))
	_, hasLastShown := notice.LastData()["last-shown"]
	c.Check(hasLastShown, check.Equals, false)

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	lastShown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(lastShown.IsZero(), check.Equals, true)
}

func (stateSuite) TestMigrateRefreshInhibitWarningPreservesMatchingDetailsLastChanged(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	const legacyMessage = "cannot refresh (a-snap, b-snap) due running apps; close running apps to continue refresh."
	const wantKey = "cannot refresh snaps due to running apps"
	const wantDetails = `("a-snap", "b-snap"); close running apps to continue refresh.`
	noticeFirst := now.Add(-30 * time.Minute)
	noticeLast := now.Add(-20 * time.Minute)
	noticeDetailsChanged := now.Add(-12 * time.Minute)
	noticeShown := now.Add(-15 * time.Minute)
	warningFirst := now.Add(-10 * time.Minute)
	warningLast := now.Add(-5 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	existingNotice := map[string]any{
		"id":             "1",
		"type":           string(state.WarningNotice),
		"key":            wantKey,
		"first-occurred": noticeFirst,
		"last-occurred":  noticeLast,
		"last-repeated":  noticeLast,
		"occurrences":    1,
		"expire-after":   defaultExpireAfter,
		"last-data": map[string]string{
			"show-again-after":     "24h0m0s",
			"details":              wantDetails,
			"details-last-changed": noticeDetailsChanged.Format(time.RFC3339Nano),
			"last-shown":           noticeShown.Format(time.RFC3339Nano),
		},
	}
	warnings := []oldWarningJSON{{
		Message:     legacyMessage,
		FirstAdded:  warningFirst,
		LastAdded:   warningLast,
		ExpireAfter: defaultExpireAfter,
		RepeatAfter: state.DefaultWarningShowAgainAfter.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{existingNotice}, 1, noticeLast)))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	notice := notices[0]
	c.Check(notice.Key(), check.Equals, wantKey)
	c.Check(notice.LastData()["details"], check.Equals, wantDetails)
	c.Check(notice.LastData()["details-last-changed"], check.Equals, noticeDetailsChanged.Format(time.RFC3339Nano))
	c.Check(notice.LastData()["details-last-changed"], check.Not(check.Equals), warningFirst.Format(time.RFC3339Nano))
	c.Check(notice.LastData()["last-shown"], check.Equals, noticeShown.Format(time.RFC3339Nano))
}

func (stateSuite) TestMigrateWarningsSortsByLastAdded(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	olderLastAdded := now.Add(-10 * time.Minute)
	newerLastAdded := now.Add(-5 * time.Minute)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	warnings := []oldWarningJSON{
		{
			Message:     "newer warning",
			FirstAdded:  olderLastAdded,
			LastAdded:   newerLastAdded,
			ExpireAfter: defaultExpireAfter,
		},
		{
			Message:     "older warning",
			FirstAdded:  olderLastAdded.Add(-time.Minute),
			LastAdded:   olderLastAdded,
			ExpireAfter: defaultExpireAfter,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 2)
	c.Check(notices[0].Key(), check.Equals, "older warning")
	c.Check(notices[1].Key(), check.Equals, "newer warning")
	c.Check(notices[0].ID(), check.Equals, "1")
	c.Check(notices[1].ID(), check.Equals, "2")
}

func (stateSuite) TestMigrateWarningsCheckpoint(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-5 * time.Minute)
	warnings := []oldWarningJSON{{
		Message:     "hello",
		FirstAdded:  firstAdded,
		LastAdded:   lastAdded,
		ExpireAfter: state.DefaultWarningExpireAfter.String(),
		RepeatAfter: state.DefaultWarningShowAgainAfter.String(),
	}}

	backend := &fakeStateBackend{}
	st := state.New(backend)
	st.Lock()
	err := json.Unmarshal(migrateWarningsState(c, warnings, []any{}, 0, time.Time{}), st)
	c.Assert(err, check.IsNil)
	st.Unlock()
	c.Assert(backend.checkpoints, check.HasLen, 1)
	c.Check(bytes.Contains(backend.checkpoints[0], []byte(`"warnings"`)), check.Equals, false)

	st2, err := state.ReadState(nil, bytes.NewReader(backend.checkpoints[0]))
	c.Assert(err, check.IsNil)
	st2.Lock()
	defer st2.Unlock()
	notices := st2.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, check.HasLen, 1)
	c.Check(notices[0].Key(), check.Equals, "hello")
	c.Check(notices[0].NoticeFirstOccurred().Equal(firstAdded), check.Equals, true)
	c.Check(notices[0].NoticeLastOccurred().Equal(lastAdded), check.Equals, true)
	c.Check(notices[0].LastRepeated().Equal(now), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsStateReadableByOldVersion(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	firstAdded := now.Add(-10 * time.Minute)
	lastAdded := now.Add(-5 * time.Minute)
	warnings := []oldWarningJSON{{
		Message:     "hello",
		FirstAdded:  firstAdded,
		LastAdded:   lastAdded,
		ExpireAfter: state.DefaultWarningExpireAfter.String(),
		RepeatAfter: state.DefaultWarningShowAgainAfter.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)

	st.Lock()
	newState, err := json.Marshal(st)
	st.Unlock()
	c.Assert(err, check.IsNil)
	c.Check(bytes.Contains(newState, []byte(`"warnings"`)), check.Equals, false)

	// Simulate the previous state format, which understood both the legacy
	// warnings field and notices. The new state must still be readable, with
	// the warning available as a notice rather than in the warnings field.
	var oldState struct {
		Warnings []json.RawMessage `json:"warnings"`
		Notices  []*state.Notice   `json:"notices"`
	}
	c.Assert(json.Unmarshal(newState, &oldState), check.IsNil)
	c.Check(oldState.Warnings, check.HasLen, 0)
	c.Assert(oldState.Notices, check.HasLen, 1)
	c.Check(oldState.Notices[0].Type(), check.Equals, state.WarningNotice)
	c.Check(oldState.Notices[0].Key(), check.Equals, "hello")
	c.Check(oldState.Notices[0].NoticeFirstOccurred().Equal(firstAdded), check.Equals, true)
	c.Check(oldState.Notices[0].NoticeLastOccurred().Equal(lastAdded), check.Equals, true)
	c.Check(oldState.Notices[0].LastRepeated().Equal(now), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsPreservesWarningAPI(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	// Simulate a revert to a version with legacy warnings. The warning
	// notice predates the legacy warnings which were recorded after the revert.
	noticeLastAdded := now.Add(-3 * time.Hour)
	olderLastAdded := now.Add(-2 * time.Hour)
	newerLastAdded := now.Add(-time.Hour)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()

	runtimeNotice := map[string]any{
		"id":             "1",
		"type":           string(state.WarningNotice),
		"key":            "warning notice",
		"first-occurred": noticeLastAdded.Add(-time.Hour),
		"last-occurred":  noticeLastAdded,
		"last-repeated":  noticeLastAdded,
		"occurrences":    1,
		"expire-after":   defaultExpireAfter,
	}
	warnings := []oldWarningJSON{
		{
			Message:     "older warning",
			FirstAdded:  olderLastAdded,
			LastAdded:   olderLastAdded,
			ExpireAfter: defaultExpireAfter,
		},
		{
			Message:     "newer warning",
			FirstAdded:  newerLastAdded,
			LastAdded:   newerLastAdded,
			ExpireAfter: defaultExpireAfter,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{runtimeNotice}, 1, noticeLastAdded)))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 3)
	c.Check(ws[0].String(), check.Equals, "warning notice")
	c.Check(ws[1].String(), check.Equals, "older warning")
	c.Check(ws[2].String(), check.Equals, "newer warning")
	c.Check(ws[0].LastAdded().Equal(noticeLastAdded), check.Equals, true)
	c.Check(ws[1].LastAdded().Equal(olderLastAdded), check.Equals, true)
	c.Check(ws[2].LastAdded().Equal(newerLastAdded), check.Equals, true)

	n, ts := st.WarningsSummary()
	c.Check(n, check.Equals, 3)
	c.Check(ts.Equal(newerLastAdded), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsExpiryUsesHistoricalLastAdded(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	lastAdded := now.Add(-59 * time.Minute)
	warnings := []oldWarningJSON{{
		Message:     "expiring",
		FirstAdded:  lastAdded.Add(-time.Minute),
		LastAdded:   lastAdded,
		ExpireAfter: time.Hour.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	c.Check(ws[0].Expired(now.Add(time.Minute)), check.Equals, false)
	c.Check(ws[0].Expired(now.Add(2*time.Minute)), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsPendingAndOkay(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	recentShown := now.Add(-10 * time.Minute)
	oldShown := now.Add(-2 * time.Hour)
	defaultExpireAfter := state.DefaultWarningExpireAfter.String()
	showAgainAfter := time.Hour.String()

	warnings := []oldWarningJSON{
		{
			Message:     "never shown",
			FirstAdded:  now.Add(-2 * time.Hour),
			LastAdded:   now.Add(-90 * time.Minute),
			ExpireAfter: defaultExpireAfter,
			RepeatAfter: showAgainAfter,
		},
		{
			Message:     "shown recently",
			FirstAdded:  now.Add(-2 * time.Hour),
			LastAdded:   now.Add(-50 * time.Minute),
			LastShown:   &recentShown,
			ExpireAfter: defaultExpireAfter,
			RepeatAfter: showAgainAfter,
		},
		{
			Message:     "shown long ago",
			FirstAdded:  now.Add(-3 * time.Hour),
			LastAdded:   now.Add(-40 * time.Minute),
			LastShown:   &oldShown,
			ExpireAfter: defaultExpireAfter,
			RepeatAfter: showAgainAfter,
		},
	}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	all := st.AllWarnings()
	c.Assert(all, check.HasLen, 3)
	for _, w := range all {
		c.Check(w.BackingNotice().LastData()["show-again-after"], check.Equals, showAgainAfter)
	}

	// "shown recently" is still within its show-again-after interval.
	pending, ts := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 2)
	c.Check(pending[0].String(), check.Equals, "never shown")
	c.Check(pending[1].String(), check.Equals, "shown long ago")

	// The timestamp returned by PendingWarnings can be used as a cursor.
	for _, w := range all {
		c.Check(ts.Before(w.BackingNotice().LastRepeated()), check.Equals, false)
	}

	count, last := st.WarningsSummary()
	c.Check(count, check.Equals, 2)
	c.Check(last.Equal(now.Add(-40*time.Minute)), check.Equals, true)

	c.Check(st.OkayWarnings(ts), check.Equals, 2)
	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)

	// OkayWarnings updated last-shown for the warnings it showed, leaving
	// the already recently-shown warning and show-again-after data untouched.
	all = st.AllWarnings()
	c.Assert(all, check.HasLen, 3)
	shown, err := all[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(shown.Equal(ts), check.Equals, true)
	shown, err = all[1].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(shown.Equal(recentShown), check.Equals, true)
	shown, err = all[2].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(shown.Equal(ts), check.Equals, true)
}

func (stateSuite) TestMigrateWarningsPendingAfterShowAgainAfter(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	lastShown := now.Add(-30 * time.Minute)
	showAgainAfter := time.Hour
	warnings := []oldWarningJSON{{
		Message:     "warning",
		FirstAdded:  now.Add(-2 * time.Hour),
		LastAdded:   now.Add(-time.Hour),
		LastShown:   &lastShown,
		ExpireAfter: state.DefaultWarningExpireAfter.String(),
		RepeatAfter: showAgainAfter.String(),
	}}

	st, err := state.ReadState(nil, bytes.NewReader(migrateWarningsState(c, warnings, []any{}, 0, time.Time{})))
	c.Assert(err, check.IsNil)
	st.Lock()
	defer st.Unlock()

	// The warning was shown less than show-again-after ago, so it is not pending.
	pending, _ := st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
	n, _ := st.WarningsSummary()
	c.Check(n, check.Equals, 0)

	// Advance the clock past last-shown + show-again-after.
	restoreLater := state.MockTime(lastShown.Add(showAgainAfter + time.Second))
	defer restoreLater()

	pending, ts := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(pending[0].String(), check.Equals, "warning")
	c.Check(ts.After(lastShown.Add(showAgainAfter)), check.Equals, true)

	c.Check(st.OkayWarnings(ts), check.Equals, 1)
	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)

	// The warning was marked as shown and show-again-after was preserved.
	ws := st.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	shown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(shown.Equal(ts), check.Equals, true)
	c.Check(ws[0].BackingNotice().LastData()["show-again-after"], check.Equals, showAgainAfter.String())
}

func (stateSuite) TestMigrateWarningsOkayCheckpoint(c *check.C) {
	now := time.Now().UTC().Truncate(time.Second)
	restore := state.MockTime(now)
	defer restore()

	warnings := []oldWarningJSON{{
		Message:     "warning",
		FirstAdded:  now.Add(-2 * time.Hour),
		LastAdded:   now.Add(-time.Hour),
		ExpireAfter: state.DefaultWarningExpireAfter.String(),
		RepeatAfter: time.Hour.String(),
	}}

	backend := &fakeStateBackend{}
	st := state.New(backend)
	st.Lock()
	err := json.Unmarshal(migrateWarningsState(c, warnings, []any{}, 0, time.Time{}), st)
	c.Assert(err, check.IsNil)

	pending, ts := st.PendingWarnings()
	c.Assert(pending, check.HasLen, 1)
	c.Check(st.OkayWarnings(ts), check.Equals, 1)
	pending, _ = st.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
	st.Unlock()

	c.Assert(backend.checkpoints, check.HasLen, 1)
	st2, err := state.ReadState(nil, bytes.NewReader(backend.checkpoints[0]))
	c.Assert(err, check.IsNil)
	st2.Lock()
	defer st2.Unlock()

	pending, _ = st2.PendingWarnings()
	c.Check(pending, check.HasLen, 0)
	ws := st2.AllWarnings()
	c.Assert(ws, check.HasLen, 1)
	shown, err := ws[0].LastShown()
	c.Assert(err, check.IsNil)
	c.Check(shown.Equal(ts), check.Equals, true)
}
