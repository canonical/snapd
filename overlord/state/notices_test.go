// Copyright (c) 2023 Canonical Ltd
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License version 3 as
// published by the Free Software Foundation.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package state_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord/state"
)

type noticesSuite struct{}

var _ = Suite(&noticesSuite{})

func (s *noticesSuite) TestNewNotice(c *C) {
	id := "foo"
	userID := uint32(123)
	nType := state.NoticeType("bar")
	key := "baz"
	timestamp := time.Now()
	data := map[string]string{"fizz": "buzz"}
	repeatAfter := 10 * time.Second
	expireAfter := 30 * time.Second

	notice := state.NewNotice(id, &userID, nType, key, timestamp, data, repeatAfter, expireAfter)

	// Check the fields which are exported via methods for correctness
	c.Check(notice.ID(), Equals, id)
	c.Check(notice.String(), Equals, "Notice foo (123:bar:baz)")
	uid, isSet := notice.UserID()
	c.Check(uid, Equals, userID)
	c.Check(isSet, Equals, true)
	c.Check(notice.Type(), Equals, nType)
	c.Check(notice.Key(), Equals, key)
	c.Check(notice.LastRepeated(), Equals, timestamp)
	c.Check(notice.LastData(), DeepEquals, data)
	// TODO: expand method checks when more public methods are added
	n := noticeToMap(c, notice)
	c.Check(n["id"], Equals, id)
	c.Check(n["type"], Equals, string(nType))
	c.Check(n["key"], Equals, key)
	c.Check(n["first-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 1.0)
	c.Check(n["last-data"], HasLen, 1)
	c.Check(n["last-data"].(map[string]any)["fizz"], Equals, "buzz")
	c.Check(n["repeat-after"], Equals, repeatAfter.String())
	c.Check(n["expire-after"], Equals, expireAfter.String())
}

func (s *noticesSuite) TestReoccur(c *C) {
	id := "foo"
	userID := uint32(123)
	nType := state.NoticeType("bar")
	key := "baz"
	timestamp := time.Now()
	data := map[string]string{"fizz": "buzz"}
	repeatAfter := 10 * time.Second
	expireAfter := 30 * time.Second

	notice := state.NewNotice(id, &userID, nType, key, timestamp, data, repeatAfter, expireAfter)

	prevTimestamp := timestamp
	timestamp = timestamp.Add(5 * time.Second)
	notice, repeated := notice.Reoccur(timestamp, data, nil, repeatAfter)
	c.Check(repeated, Equals, false)
	n := noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, prevTimestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 2.0)
	c.Check(n["repeat-after"], Equals, repeatAfter.String())

	// If total time since last repeated is greater than repeatAfter, should
	// be repeated, even if time since last occurred is shorter.
	timestamp = timestamp.Add(6 * time.Second)
	notice, repeated = notice.Reoccur(timestamp, data, nil, repeatAfter)
	c.Check(repeated, Equals, true)
	n = noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 3.0)
	c.Check(n["repeat-after"], Equals, repeatAfter.String())

	// The repeatAfter value passed into Reoccur is used, rather than the value
	// saved in the notice, so check that the former has precedence.
	repeatAfter = time.Second
	timestamp = timestamp.Add(2 * time.Second)
	notice, repeated = notice.Reoccur(timestamp, data, nil, repeatAfter)
	c.Check(repeated, Equals, true)
	n = noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 4.0)
	c.Check(n["repeat-after"], Equals, repeatAfter.String())

	// The saved repeatAfter is shorter, but the argument has precedence
	prevTimestamp = timestamp
	repeatAfter = 10 * time.Second
	timestamp = timestamp.Add(2 * time.Second)
	notice, repeated = notice.Reoccur(timestamp, data, nil, repeatAfter)
	c.Check(repeated, Equals, false)
	n = noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, prevTimestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 5.0)
	c.Check(n["repeat-after"], Equals, repeatAfter.String())

	// If the repeatAfter argument is 0, then always repeat
	repeatAfter = 0
	timestamp = timestamp.Add(time.Second)
	notice, repeated = notice.Reoccur(timestamp, data, nil, repeatAfter)
	c.Check(repeated, Equals, true)
	n = noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 6.0)
	c.Check(n["repeat-after"], IsNil)

	// Reoccur does not mutate the existing notice, instead creates a deep copy
	newTimestamp := timestamp.Add(time.Second)
	newData := map[string]string{"something": "changed"}
	newNotice, repeated := notice.Reoccur(newTimestamp, newData, nil, repeatAfter)
	c.Check(repeated, Equals, true)
	newN := noticeToMap(c, newNotice)
	c.Check(newN["last-occurred"], Equals, newTimestamp.Format(time.RFC3339Nano))
	c.Check(newN["last-repeated"], Equals, newTimestamp.Format(time.RFC3339Nano))
	c.Check(newN["occurrences"], Equals, 7.0)
	c.Check(newN["repeat-after"], IsNil)
	c.Check(newN["last-data"], DeepEquals, map[string]any{"something": "changed"})
	// Existing notice is unchanged
	n = noticeToMap(c, notice)
	c.Check(n["last-occurred"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["last-repeated"], Equals, timestamp.Format(time.RFC3339Nano))
	c.Check(n["occurrences"], Equals, 6.0)
	c.Check(n["repeat-after"], IsNil)
	c.Check(n["last-data"], DeepEquals, map[string]any{"fizz": "buzz"})

	// Reoccur preserves data keys when their condition is satisfied
	preserveSomethingIf := map[string]func(map[string]string) bool{
		"something": func(oldData map[string]string) bool {
			return oldData["something"] == "changed"
		},
	}
	newerNotice, repeated := newNotice.Reoccur(newTimestamp, data, preserveSomethingIf, repeatAfter)
	c.Check(repeated, Equals, true)
	newN = noticeToMap(c, newerNotice)
	c.Check(newN["occurrences"], Equals, 8.0)
	c.Check(newN["repeat-after"], IsNil)
	c.Check(newN["last-data"], DeepEquals, map[string]any{"something": "changed", "fizz": "buzz"})

	// Preserved data has precedence over new data
	data = map[string]string{"something": "new"}
	newerNotice, repeated = newerNotice.Reoccur(newTimestamp, data, preserveSomethingIf, repeatAfter)
	c.Check(repeated, Equals, true)
	newN = noticeToMap(c, newerNotice)
	c.Check(newN["occurrences"], Equals, 9.0)
	c.Check(newN["repeat-after"], IsNil)
	c.Check(newN["last-data"], DeepEquals, map[string]any{"something": "changed"})

	// A false predicate does not preserve the previous data
	data = map[string]string{"something": "latest", "fizz": "buzz"}
	newerNotice, repeated = newerNotice.Reoccur(newTimestamp, data, map[string]func(map[string]string) bool{
		"something": func(oldData map[string]string) bool {
			return oldData["something"] == "different"
		},
	}, repeatAfter)
	c.Check(repeated, Equals, true)
	newN = noticeToMap(c, newerNotice)
	c.Check(newN["occurrences"], Equals, 10.0)
	c.Check(newN["repeat-after"], IsNil)
	c.Check(newN["last-data"], DeepEquals, map[string]any{"something": "latest", "fizz": "buzz"})
}

func (s *noticesSuite) TestDeepCopy(c *C) {
	id := "foo"
	userID := uint32(123)
	nType := state.NoticeType("bar")
	key := "baz"
	timestamp := time.Now()
	data := map[string]string{"fizz": "buzz"}
	repeatAfter := 10 * time.Second
	expireAfter := 30 * time.Second

	notice := state.NewNotice(id, &userID, nType, key, timestamp, data, repeatAfter, expireAfter)

	duplicate := notice.DeepCopy()

	c.Check(duplicate, DeepEquals, notice)
	c.Check(duplicate, Not(Equals), notice)

	origJSON, err := notice.MarshalJSON()
	c.Assert(err, IsNil)

	copyJSON, err := duplicate.MarshalJSON()
	c.Assert(err, IsNil)

	c.Check(string(origJSON), Equals, string(copyJSON))

	// If we mutate the last-data map in the orig, check that they now differ
	delete(notice.LastData(), "fizz")
	c.Check(duplicate, Not(DeepEquals), notice)
	// and "fizz" still exists in the duplicate map
	c.Check(duplicate.LastData()["fizz"], Equals, "buzz")

	// Check that we can copy a notice with nil fields
	var nilUserID *uint32
	var nilData map[string]string
	notice = state.NewNotice(id, nilUserID, nType, key, timestamp, nilData, repeatAfter, expireAfter)

	duplicate = notice.DeepCopy()

	c.Check(duplicate, DeepEquals, notice)
	c.Check(duplicate, Not(Equals), notice)
}

func (s *noticesSuite) TestMarshal(c *C) {
	st := state.New(nil)

	st.Lock()
	start := time.Now()
	uid := uint32(1000)
	addNotice(c, st, &uid, state.ChangeUpdateNotice, "123", nil)
	time.Sleep(time.Microsecond) // ensure there's time between the occurrences
	addNotice(c, st, &uid, state.ChangeUpdateNotice, "123", &state.AddNoticeOptions{
		Data: map[string]string{"k": "v"},
	})
	st.Unlock()

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)

	// Convert it to a map so we're not testing the JSON string directly
	// (order of fields doesn't matter).
	n := noticeToMap(c, notices[0])

	firstOccurred, err := time.Parse(time.RFC3339, n["first-occurred"].(string))
	c.Assert(err, IsNil)
	c.Assert(!firstOccurred.Before(start), Equals, true) // firstOccurred >= start
	lastOccurred, err := time.Parse(time.RFC3339, n["last-occurred"].(string))
	c.Assert(err, IsNil)
	c.Assert(lastOccurred.After(firstOccurred), Equals, true) // lastOccurred > firstOccurred
	lastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
	c.Assert(err, IsNil)
	c.Assert(lastRepeated.After(firstOccurred), Equals, true) // lastRepeated > firstOccurred

	delete(n, "first-occurred")
	delete(n, "last-occurred")
	delete(n, "last-repeated")
	c.Assert(n, DeepEquals, map[string]any{
		"id":           "1",
		"user-id":      1000.0,
		"type":         "change-update",
		"key":          "123",
		"occurrences":  2.0,
		"last-data":    map[string]any{"k": "v"},
		"expire-after": "168h0m0s",
	})
}

func (s *noticesSuite) TestUnmarshal(c *C) {
	noticeJSON := []byte(`{
		"id": "1",
		"user-id": 1000,
		"type": "change-update",
		"key": "123",
		"first-occurred": "2023-09-01T05:23:01Z",
		"last-occurred": "2023-09-01T07:23:02Z",
		"last-repeated": "2023-09-01T06:23:03.123456789Z",
		"occurrences": 2,
		"last-data": {"k": "v"},
		"repeat-after": "60m",
		"expire-after": "168h0m0s"
	}`)
	var notice *state.Notice
	err := json.Unmarshal(noticeJSON, &notice)
	c.Assert(err, IsNil)

	// The Notice fields aren't exported, so we need to marshal it into JSON
	// and then unmarshal it into a map to test.
	n := noticeToMap(c, notice)
	c.Assert(n, DeepEquals, map[string]any{
		"id":             "1",
		"user-id":        1000.0,
		"type":           "change-update",
		"key":            "123",
		"first-occurred": "2023-09-01T05:23:01Z",
		"last-occurred":  "2023-09-01T07:23:02Z",
		"last-repeated":  "2023-09-01T06:23:03.123456789Z",
		"occurrences":    2.0,
		"last-data":      map[string]any{"k": "v"},
		"repeat-after":   "1h0m0s",
		"expire-after":   "168h0m0s",
	})
}

func (s *noticesSuite) TestUnmarshalErrors(c *C) {
	var n *state.Notice
	c.Check(json.Unmarshal([]byte(`42`), &n), ErrorMatches, ".* cannot unmarshal .*")

	type T struct{ b, e string }
	// validity check
	b := `{"key": "x", "type":"warning", "first-occurred": "2006-01-02T15:04:05Z", "last-occurred": "2006-01-02T15:10:05Z", "last-repeated": "2006-01-02T15:10:05Z", "expire-after": "1h", "repeat-after": "1h"}`
	c.Check(json.Unmarshal([]byte(b), &n), IsNil)
	for _, t := range []T{
		// some bogus values
		{`{"key": "x", "type":"warning", "first-occurred": "2006",                 "last-occurred": "2006-01-02T15:10:05Z", "last-repeated": "2006-01-02T15:10:05Z", "expire-after": "1h", "repeat-after": "1h"}`, "parsing time .* cannot parse .*"},
		{`{"key": "x", "type":"warning", "first-occurred": "2006-01-02T15:04:05Z", "last-occurred": "2006-01-02T15:10:05Z", "last-repeated": "2006-01-02T15:10:05Z", "expire-after": "1d", "repeat-after": "1h"}`, ".* unknown unit \"?d\"? .*"},
		{`{"key": "x", "type":"warning", "first-occurred": "2006-01-02T15:04:05Z", "last-occurred": "2006-01-02T15:10:05Z", "last-repeated": "2006-01-02T15:10:05Z", "expire-after": "1h", "repeat-after": "1d"}`, ".* unknown unit \"?d\"? .*"},
		{`{"key": "x", "type":"warning", "first-occurred": "2006-01-02T15:04:05Z", "last-occurred": "2006"                , "last-repeated": "2006-01-02T15:10:05Z", "expire-after": "1h", "repeat-after": "1d"}`, "parsing time .* cannot parse .*"},
		{`{"key": "x", "type":"warning", "first-occurred": "2006-01-02T15:04:05Z", "last-occurred": "2006-01-02T15:10:05Z", "last-repeated": "2006"                , "expire-after": "1h", "repeat-after": "1d"}`, "parsing time .* cannot parse .*"},
	} {
		var n *state.Notice
		c.Check(json.Unmarshal([]byte(t.b), &n), ErrorMatches, t.e)
	}
}

func (s *noticesSuite) TestUnflattenNoticesSkips(c *C) {
	now := time.Now()
	restore := state.MockTime(now)
	defer restore()

	logBuf, restoreLog := logger.MockLogger()
	defer restoreLog()

	ts := now.Add(-10 * time.Hour).UTC().Format(time.RFC3339)

	// One valid notice, notices missing each of the three timestamps,
	// warning notices with invalid data and expire-after, and an expired notice.
	stateJSON := fmt.Sprintf(`{
		"data": {}, "changes": {}, "tasks": {},
		"notices": [
			{"id": "1", "type": "change-update", "key": "valid",
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "last-repeated": %[1]q, "expire-after": "672h0m0s"},
			{"id": "2", "type": "change-update", "key": "no-first-occurred",
			 "last-occurred": %[1]q, "last-repeated": %[1]q, "expire-after": "672h0m0s"},
			{"id": "3", "type": "change-update", "key": "no-last-occurred",
			 "first-occurred": %[1]q, "last-repeated": %[1]q, "expire-after": "672h0m0s"},
			{"id": "4", "type": "change-update", "key": "no-last-repeated",
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "expire-after": "672h0m0s"},
			{"id": "5", "type": "warning", "key": "bad-last-shown", "last-repeated": %[1]q,
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "expire-after": "672h0m0s",
			 "last-data": {"last-shown": "0"}},
			{"id": "6", "type": "warning", "key": "bad-show-again-after", "last-repeated": %[1]q,
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "expire-after": "672h0m0s",
			 "last-data": {"show-again-after": "16d"}},
			{"id": "7", "type": "warning", "key": "no-expire-after", "last-repeated": %[1]q,
			 "first-occurred": %[1]q, "last-occurred": %[1]q,
			 "last-data": {"show-again-after": "16h", "last-shown": %[1]q}},
			{"id": "8", "type": "warning", "key": "expired-notice", "last-repeated": %[1]q,
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "expire-after": "9h0m0s",
			 "last-data": {"show-again-after": "16h", "last-shown": %[1]q}},
			{"id": "9", "type": "warning", "key": "bad-details-last-changed", "last-repeated": %[1]q,
			 "first-occurred": %[1]q, "last-occurred": %[1]q, "expire-after": "672h0m0s",
			 "last-data": {"details": "detail", "details-last-changed": "0"}}
		],
		"last-change-id": 0, "last-task-id": 0, "last-lane-id": 0, "last-notice-id": 0
	}`, ts)

	st := state.New(nil)
	st.Lock()
	err := json.Unmarshal([]byte(stateJSON), st)
	c.Assert(err, IsNil)
	st.Unlock()

	// Only the valid notice is kept.
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	c.Check(notices[0].Key(), Equals, "valid")

	// Each zero timestamp and invalid warning notice options are logged.
	logs := logBuf.String()

	c.Check(logs, Matches, `(?s).*Notice 2 \(public:change-update:no-first-occurred\) skipped due to invalid first-occurred time.*`)
	c.Check(logs, Matches, `(?s).*Notice 3 \(public:change-update:no-last-occurred\) skipped due to invalid last-occurred time.*`)
	c.Check(logs, Matches, `(?s).*Notice 4 \(public:change-update:no-last-repeated\) skipped due to invalid last-repeated time.*`)
	c.Check(logs, Matches, `(?s).*Notice 5 \(public:warning:bad-last-shown\) skipped due to invalid option: invalid last-shown time.*`)
	c.Check(logs, Matches, `(?s).*Notice 6 \(public:warning:bad-show-again-after\) skipped due to invalid option: invalid show-again-after duration.*`)
	c.Check(logs, Matches, `(?s).*Notice 7 \(public:warning:no-expire-after\) skipped due to invalid option: empty expire-after duration.*`)
	c.Check(logs, Matches, `(?s).*Notice 9 \(public:warning:bad-details-last-changed\) skipped due to invalid option: invalid details-last-changed time.*`)
}

func (s *noticesSuite) TestString(c *C) {
	noticeJSON := []byte(`{
		"id": "1",
		"user-id": 1000,
		"type": "change-update",
		"key": "123",
		"first-occurred": "2023-09-01T05:23:01Z",
		"last-occurred": "2023-09-01T07:23:02Z",
		"last-repeated": "2023-09-01T06:23:03.123456789Z",
		"occurrences": 2
	}`)
	var notice *state.Notice
	err := json.Unmarshal(noticeJSON, &notice)
	c.Assert(err, IsNil)

	c.Assert(notice.String(), Equals, "Notice 1 (1000:change-update:123)")

	noticeJSON = []byte(`{
		"id": "2",
		"user-id": null,
		"type": "warning",
		"key": "scary",
		"first-occurred": "2023-09-01T05:23:01Z",
		"last-occurred": "2023-09-01T07:23:02Z",
		"last-repeated": "2023-09-01T06:23:03.123456789Z",
		"occurrences": 2,
		"expire-after": "168h0m0s"
	}`)
	err = json.Unmarshal(noticeJSON, &notice)
	c.Assert(err, IsNil)

	c.Assert(notice.String(), Equals, "Notice 2 (public:warning:scary)")
}

func (s *noticesSuite) TestType(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.ChangeUpdateNotice, "123", nil)
	addNotice(c, st, nil, state.RefreshInhibitNotice, "-", nil)
	st.Warnf("danger!")
	st.Unlock()

	notices := st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(notices, HasLen, 1)
	c.Check(notices[0].Type(), Equals, state.ChangeUpdateNotice)

	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.RefreshInhibitNotice}})
	c.Assert(notices, HasLen, 1)
	c.Check(notices[0].Type(), Equals, state.RefreshInhibitNotice)

	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, HasLen, 1)
	c.Check(notices[0].Type(), Equals, state.WarningNotice)
}

func (s *noticesSuite) TestAddNoticeForWarningError(c *C) {
	st := state.New(nil)
	id, err := st.AddNotice(nil, state.WarningNotice, "warning", nil)
	c.Assert(err, ErrorMatches, "cannot create warning notices with AddNotice")
	c.Assert(id, Equals, "")
}

func (s *noticesSuite) TestOccurrences(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.ChangeUpdateNotice, "foo.com/bar", nil)
	addNotice(c, st, nil, state.ChangeUpdateNotice, "foo.com/bar", nil)
	addNotice(c, st, nil, state.ChangeUpdateNotice, "foo.com/bar", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.ChangeUpdateNotice, "123", nil)
	st.Unlock()

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 2)
	n := noticeToMap(c, notices[0])
	c.Check(n["id"], Equals, "1")
	c.Check(n["occurrences"], Equals, 3.0)
	n = noticeToMap(c, notices[1])
	c.Check(n["id"], Equals, "2")
	c.Check(n["occurrences"], Equals, 1.0)
}

func (s *noticesSuite) TestRepeatWithPreservedDataKeysIf(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	predicateCalls := 0

	// Predicates are not called for a notice's first occurrence.
	id1, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data: map[string]string{"key": "val", "other": "old"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"key": func(oldData map[string]string) bool {
				predicateCalls++
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	c.Check(predicateCalls, Equals, 0)
	notice1 := st.Notice(id1)
	c.Assert(notice1, NotNil)
	n1 := noticeToMap(c, notice1)
	c.Check(n1["last-data"], DeepEquals, map[string]any{"key": "val", "other": "old"})

	// A true predicate preserves the previous value, taking precedence over
	// value provided by the new occurrence. The predicate receives previous
	// occurrence's last-data.
	id2, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data: map[string]string{"key": "new val", "other": "new"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"key": func(oldData map[string]string) bool {
				predicateCalls++
				c.Check(oldData["key"], Equals, "val")
				c.Check(oldData["other"], Equals, "old")
				return oldData["key"] == "val"
			},
		},
	})
	c.Assert(err, IsNil)
	c.Check(predicateCalls, Equals, 1)
	notice2 := st.Notice(id2)
	c.Assert(notice2, NotNil)
	n2 := noticeToMap(c, notice2)
	c.Check(n2["last-data"], DeepEquals, map[string]any{"key": "val", "other": "new"})

	// A false predicate does not preserve the previous value.
	id3, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data: map[string]string{"key": "newer val", "other": "newer"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"key": func(oldData map[string]string) bool {
				predicateCalls++
				c.Check(oldData["key"], Equals, "val")
				return false
			},
		},
	})
	c.Assert(err, IsNil)
	c.Check(predicateCalls, Equals, 2)
	notice3 := st.Notice(id3)
	c.Assert(notice3, NotNil)
	n3 := noticeToMap(c, notice3)
	c.Check(n3["last-data"], DeepEquals, map[string]any{"key": "newer val", "other": "newer"})

	// Keys that are absent from the previous data do not suppress the value
	// provided by the new data, even if the predicate returns true.
	id4, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data: map[string]string{"missing": "new value"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"missing": func(oldData map[string]string) bool {
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	notice4 := st.Notice(id4)
	c.Assert(notice4, NotNil)
	n4 := noticeToMap(c, notice4)
	c.Check(n4["last-data"], DeepEquals, map[string]any{"missing": "new value"})

	// Preserved keys are retained even when the new occurrence has no data.
	id5, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"missing": func(oldData map[string]string) bool {
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	notice5 := st.Notice(id5)
	c.Assert(notice5, NotNil)
	n5 := noticeToMap(c, notice5)
	c.Check(n5["last-data"], DeepEquals, map[string]any{"missing": "new value"})

	// Preserving missing keys with true predicates and no new data leaves
	// lastData empty.
	id6, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"nonexistent": func(oldData map[string]string) bool {
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	notice6 := st.Notice(id6)
	c.Assert(notice6, NotNil)
	n6 := noticeToMap(c, notice6)
	c.Check(n6["last-data"], IsNil)
}

func (s *noticesSuite) TestPreserveDataKeysIfNotCalledForExpiredNotice(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	predicateCalls := 0
	id1, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data:        map[string]string{"key": "old"},
		ExpireAfter: time.Millisecond,
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"key": func(oldData map[string]string) bool {
				predicateCalls++
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	c.Check(predicateCalls, Equals, 0)

	time.Sleep(5 * time.Millisecond)

	id2, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data: map[string]string{"other": "new"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"key": func(oldData map[string]string) bool {
				predicateCalls++
				return true
			},
		},
	})
	c.Assert(err, IsNil)
	c.Check(predicateCalls, Equals, 0)
	c.Check(id1, Not(Equals), id2)
	notice2 := st.Notice(id2)
	c.Assert(notice2, NotNil)
	n2 := noticeToMap(c, notice2)
	c.Check(n2["last-data"], DeepEquals, map[string]any{"other": "new"})
}

func (s *noticesSuite) TestAddNoticeWithTimestampDataKeys(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	timestamp := time.Now()
	restore := state.MockNextNoticeTimestamp(timestamp)
	defer restore()

	id, err := st.AddNotice(nil, state.ChangeUpdateNotice, "foo", &state.AddNoticeOptions{
		Data:              map[string]string{"other": "value"},
		TimestampDataKeys: []string{"first-ts", "last-ts"},
	})
	c.Assert(err, IsNil)
	notice := st.Notice(id)
	c.Assert(notice, NotNil)
	n := noticeToMap(c, notice)
	c.Check(n["last-data"], DeepEquals, map[string]any{
		"other":    "value",
		"first-ts": timestamp.UTC().Format(time.RFC3339Nano),
		"last-ts":  timestamp.UTC().Format(time.RFC3339Nano),
	})

	// TimestampDataKeys works when no Data map is provided
	id2, err := st.AddNotice(nil, state.ChangeUpdateNotice, "bar", &state.AddNoticeOptions{
		TimestampDataKeys: []string{"ts"},
	})
	c.Assert(err, IsNil)
	notice2 := st.Notice(id2)
	c.Assert(notice2, NotNil)
	n2 := noticeToMap(c, notice2)
	c.Check(n2["last-data"], DeepEquals, map[string]any{
		"ts": timestamp.UTC().Format(time.RFC3339Nano),
	})

	// When a key is both preserved and in TimestampDataKeys, the preserved
	// value from the previous occurrence takes precedence over the new
	// notice timestamp.
	newTimestamp := timestamp.Add(time.Hour)
	restore = state.MockNextNoticeTimestamp(newTimestamp)
	id3, err := st.AddNotice(nil, state.ChangeUpdateNotice, "bar", &state.AddNoticeOptions{
		TimestampDataKeys: []string{"ts"},
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"ts": func(oldData map[string]string) bool {
				return true
			},
		},
	})
	restore()
	c.Assert(err, IsNil)
	// Notice reoccurred.
	c.Assert(id2, Equals, id3)
	notice3 := st.Notice(id3)
	c.Assert(notice3, NotNil)
	n3 := noticeToMap(c, notice3)
	c.Check(n3["last-occurred"], Equals, newTimestamp.UTC().Format(time.RFC3339Nano))
	c.Check(n3["last-data"], DeepEquals, map[string]any{
		"ts": timestamp.UTC().Format(time.RFC3339Nano),
	})
	c.Check(n3["last-data"], DeepEquals, n2["last-data"])
}

func (s *noticesSuite) TestRepeatAfterFirst(c *C) {
	s.testRepeatAfter(c, 10*time.Second, 0, 10*time.Second)
}

func (s *noticesSuite) TestRepeatAfterSecond(c *C) {
	s.testRepeatAfter(c, 0, 10*time.Second, 10*time.Second)
}

func (s *noticesSuite) TestRepeatAfterBoth(c *C) {
	s.testRepeatAfter(c, 10*time.Second, 10*time.Second, 10*time.Second)
}

func (s *noticesSuite) testRepeatAfter(c *C, first, second, delay time.Duration) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/bar", &state.AddNoticeOptions{
		RepeatAfter: first,
	})
	time.Sleep(time.Microsecond)

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	firstOccurred, err := time.Parse(time.RFC3339, n["first-occurred"].(string))
	c.Assert(err, IsNil)
	lastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
	c.Assert(err, IsNil)

	// LastRepeated won't yet be updated as we only waited 1us (repeat-after is long)
	c.Assert(lastRepeated.Equal(firstOccurred), Equals, true)

	// Add a notice (with faked time) after a long time and ensure it has repeated
	future := time.Now().Add(delay)
	restore := state.MockNextNoticeTimestamp(future)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/bar", &state.AddNoticeOptions{
		RepeatAfter: second,
	})
	restore()
	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n = noticeToMap(c, notices[0])
	newLastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
	c.Assert(err, IsNil)
	c.Assert(newLastRepeated.After(lastRepeated), Equals, true)
}

func (s *noticesSuite) TestAddNoticeForExistingExpiredNotice(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	userID := uint32(123)
	key := "baz"
	restore := state.MockNextNoticeTimestamp(time.Now())
	id1, err := st.AddNotice(&userID, state.ChangeUpdateNotice, key,
		&state.AddNoticeOptions{ExpireAfter: time.Microsecond})
	restore()
	c.Assert(err, IsNil)
	notice1 := st.Notice(id1)
	c.Assert(notice1, NotNil)

	time.Sleep(3 * time.Microsecond)
	timestamp := time.Now()
	c.Assert(notice1.Expired(timestamp), Equals, true)

	id2, err := st.AddNotice(&userID, state.ChangeUpdateNotice, key, nil)
	c.Assert(err, IsNil)
	notice2 := st.Notice(id2)
	c.Assert(notice2, NotNil)

	c.Assert(id1, Not(Equals), id2)
	c.Assert(st.Notice(id1), IsNil)
}

func (s *noticesSuite) TestNoticesFilterUserID(c *C) {
	st := state.New(nil)

	st.Lock()
	uid1 := uint32(1000)
	uid2 := uint32(0)
	addNotice(c, st, &uid1, state.ChangeUpdateNotice, "443", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, &uid2, state.ChangeUpdateNotice, "123", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, &uid2, state.InterfacesRequestsPromptNotice, "prompt1", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "prompt2", nil)
	st.Unlock()

	// No filter
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 4)

	// User ID unset
	notices = st.Notices(&state.NoticeFilter{})
	c.Assert(notices, HasLen, 4)

	// User ID set
	notices = st.Notices(&state.NoticeFilter{UserID: &uid2})
	c.Assert(notices, HasLen, 3)
	n := noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, float64(uid2))
	c.Check(n["type"], Equals, "change-update")
	c.Check(n["key"], Equals, "123")
	n = noticeToMap(c, notices[1])
	c.Check(n["user-id"], Equals, float64(uid2))
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "prompt1")
	n = noticeToMap(c, notices[2])
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "prompt2")
}

func (s *noticesSuite) TestNoticesFilterType(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.RefreshInhibitNotice, "-", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "443", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.ChangeUpdateNotice, "123", nil)
	time.Sleep(time.Microsecond)
	st.Warnf("Warning 1!")
	time.Sleep(time.Microsecond)
	st.Warnf("Warning 2!")
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.SnapRunInhibitNotice, "snap-name", nil)
	st.Unlock()

	// No filter
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 6)

	// No types
	notices = st.Notices(&state.NoticeFilter{})
	c.Assert(notices, HasLen, 6)

	// One type
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, HasLen, 2)
	n := noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "warning")
	c.Check(n["key"], Equals, "Warning 1!")
	n = noticeToMap(c, notices[1])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "warning")
	c.Check(n["key"], Equals, "Warning 2!")

	// Another type
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.RefreshInhibitNotice}})
	c.Assert(notices, HasLen, 1)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "refresh-inhibit")
	c.Check(n["key"], Equals, "-")

	// Another type
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.SnapRunInhibitNotice}})
	c.Assert(notices, HasLen, 1)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "snap-run-inhibit")
	c.Check(n["key"], Equals, "snap-name")

	// Multiple types
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{
		state.ChangeUpdateNotice,
		state.InterfacesRequestsPromptNotice,
	}})
	c.Assert(notices, HasLen, 2)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "443")
	n = noticeToMap(c, notices[1])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "change-update")
	c.Check(n["key"], Equals, "123")
}

func (s *noticesSuite) TestNoticesFilterKey(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/bar", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "example.com/x", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/baz", nil)
	st.Unlock()

	// No filter
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 3)

	// No keys
	notices = st.Notices(&state.NoticeFilter{})
	c.Assert(notices, HasLen, 3)

	// One key
	notices = st.Notices(&state.NoticeFilter{Keys: []string{"example.com/x"}})
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "example.com/x")

	// Multiple keys
	notices = st.Notices(&state.NoticeFilter{Keys: []string{
		"foo.com/bar",
		"foo.com/baz",
	}})
	c.Assert(notices, HasLen, 2)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/bar")
	n = noticeToMap(c, notices[1])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/baz")
}

func (s *noticesSuite) TestNoticesFilterAfter(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/x", nil)
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	lastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
	c.Assert(err, IsNil)

	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/y", nil)
	st.Unlock()

	// After unset
	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 2)

	// After set
	notices = st.Notices(&state.NoticeFilter{After: lastRepeated})
	c.Assert(notices, HasLen, 1)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/y")
}

func (s *noticesSuite) TestNoticesFilterBeforeOrAt(c *C) {
	st := state.New(nil)

	st.Lock()

	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/x", nil)
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)

	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/y", nil)

	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/z", nil)

	st.Unlock()

	// After unset
	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 3)

	n := noticeToMap(c, notices[1])
	lastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
	c.Assert(err, IsNil)

	// After set to second notice last repeated timestamp
	notices = st.Notices(&state.NoticeFilter{BeforeOrAt: lastRepeated})
	c.Assert(notices, HasLen, 2)
	n = noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/x")
	n = noticeToMap(c, notices[1])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/y")
}

func (s *noticesSuite) TestDrainNotices(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	addNotice(c, st, nil, state.ChangeUpdateNotice, "123", nil)
	addNotice(c, st, nil, state.RefreshInhibitNotice, "-", nil)
	st.Warnf("danger!")
	st.Warnf("something else")

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 4)

	// Get ChangeUpdateNotices
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(notices, HasLen, 1)
	// Drain ChangeUpdateNotices
	drained := st.DrainNotices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(drained, HasLen, 1)
	c.Assert(drained, DeepEquals, notices)
	// Check that there are no longer ChangeUpdateNotices present
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.ChangeUpdateNotice}})
	c.Assert(notices, HasLen, 0)

	// Check that there are now only 3 notices
	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 3)

	// Get WarningNotices
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, HasLen, 2)
	// Drain WarningNotices
	drained = st.DrainNotices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(drained, HasLen, 2)
	c.Assert(drained, DeepEquals, notices)
	// Check that there are no longer WarningNotices present
	notices = st.Notices(&state.NoticeFilter{Types: []state.NoticeType{state.WarningNotice}})
	c.Assert(notices, HasLen, 0)

	// Check that there is now only 1 notice
	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 1)
}

func (s *noticesSuite) TestNotice(c *C) {
	st := state.New(nil)

	st.Lock()
	uid1 := uint32(0)
	uid2 := uint32(123)
	uid3 := uint32(1000)
	addNotice(c, st, &uid1, state.InterfacesRequestsPromptNotice, "foo.com/x", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, &uid2, state.InterfacesRequestsPromptNotice, "foo.com/y", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, &uid3, state.InterfacesRequestsPromptNotice, "foo.com/z", nil)
	st.Unlock()

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 3)
	n := noticeToMap(c, notices[1])
	noticeId, ok := n["id"].(string)
	c.Assert(ok, Equals, true)

	notice := st.Notice(noticeId)
	c.Assert(notice, NotNil)
	n = noticeToMap(c, notice)
	c.Check(n["user-id"], Equals, 123.0)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/y")
}

func (s *noticesSuite) TestEmptyState(c *C) {
	st := state.New(nil)

	notices := st.Notices(nil)
	c.Check(notices, HasLen, 0)
}

func (s *noticesSuite) TestCheckpoint(c *C) {
	backend := &fakeStateBackend{}
	st := state.New(backend)
	st.Lock()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/bar", nil)
	st.Unlock()
	c.Assert(backend.checkpoints, HasLen, 1)

	st2, err := state.ReadState(nil, bytes.NewReader(backend.checkpoints[0]))
	c.Assert(err, IsNil)
	st2.Lock()
	defer st2.Unlock()

	notices := st2.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "foo.com/bar")
}

func (s *noticesSuite) TestPruneNoticesCheckpoint(c *C) {
	backend := &fakeStateBackend{}
	st := state.New(backend)
	st.Lock()
	old := time.Now().Add(-8 * 24 * time.Hour)

	restore := state.MockNextNoticeTimestamp(old)
	addNotice(c, st, nil, state.ChangeUpdateNotice, "123", nil)
	restore()
	addNotice(c, st, nil, state.ChangeUpdateNotice, "456", nil)
	st.Unlock()
	c.Assert(backend.checkpoints, HasLen, 1)

	st.Lock()
	st.Prune(time.Now(), 0, 0, 0)
	st.Unlock()
	// Pruning the expired notice must mark the state modified so that the
	// removal is checkpointed on unlock.
	c.Assert(backend.checkpoints, HasLen, 2)

	st, err := state.ReadState(nil, bytes.NewReader(backend.checkpoints[1]))
	c.Assert(err, IsNil)
	st.Lock()
	defer st.Unlock()
	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["key"], Equals, "456")
}

func (s *noticesSuite) TestDeleteExpired(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	old := time.Now().Add(-8 * 24 * time.Hour)
	restore := state.MockNextNoticeTimestamp(old)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/w", nil)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/x", nil)
	restore()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/y", nil)
	time.Sleep(time.Microsecond)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/z", nil)

	c.Assert(st.NumNotices(), Equals, 4)
	st.Prune(time.Now(), 0, 0, 0)
	c.Assert(st.NumNotices(), Equals, 2)

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 2)
	n := noticeToMap(c, notices[0])
	c.Assert(n["key"], Equals, "foo.com/y")
	n = noticeToMap(c, notices[1])
	c.Assert(n["key"], Equals, "foo.com/z")
}

func (s *noticesSuite) TestWaitNoticesExisting(c *C) {
	st := state.New(nil)

	st.Lock()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/bar", nil)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "example.com/x", nil)
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo.com/baz", nil)
	st.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	notices, err := st.WaitNotices(ctx, &state.NoticeFilter{Keys: []string{"example.com/x"}})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["user-id"], Equals, nil)
	c.Check(n["type"], Equals, "interfaces-requests-prompt")
	c.Check(n["key"], Equals, "example.com/x")
}

func (s *noticesSuite) TestWaitNoticesNew(c *C) {
	st := state.New(nil)

	go func() {
		time.Sleep(10 * time.Millisecond)
		st.Lock()
		defer st.Unlock()
		addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "example.com/x", nil)
		addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "example.com/y", nil)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	notices, err := st.WaitNotices(ctx, &state.NoticeFilter{Keys: []string{"example.com/y"}})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Assert(n["key"], Equals, "example.com/y")
}

func (s *noticesSuite) TestWaitNoticesTimeout(c *C) {
	doTestWaitNoticesTimeout(c, time.Millisecond)
}

func doTestWaitNoticesTimeout(c *C, timeout time.Duration) {
	st := state.New(nil)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	notices, err := st.WaitNotices(ctx, nil)
	c.Assert(err, ErrorMatches, "context deadline exceeded")
	c.Assert(notices, HasLen, 0)
}

func (s *noticesSuite) TestWaitNoticesTimeoutDeadlock(c *C) {
	// If the context AfterFunc goroutine calls Broadcast before the call to
	// Wait, then there is a deadlock. This depends on the scheduler, so try
	// 10000 times with a context timeout of 1ns to try to get it to occur.
	// Repeating 10000 times should reliably cause deadlock if there's a bug.
	for i := 0; i < 10000; i++ {
		doTestWaitNoticesTimeout(c, time.Nanosecond)
	}
}

func (s *noticesSuite) TestReadStateWaitNotices(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	marshalled, err := st.MarshalJSON()
	c.Assert(err, IsNil)

	st2, err := state.ReadState(nil, bytes.NewBuffer(marshalled))
	c.Assert(err, IsNil)
	st2.Lock()
	defer st2.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	notices, err := st2.WaitNotices(ctx, nil)
	c.Assert(errors.Is(err, context.DeadlineExceeded), Equals, true)
	c.Assert(notices, HasLen, 0)
}

func (s *noticesSuite) TestWaitNoticesLongPoll(c *C) {
	st := state.New(nil)

	go func() {
		for i := 0; i < 10; i++ {
			st.Lock()
			addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, fmt.Sprintf("a.b/%d", i), nil)
			st.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var after time.Time
	for total := 0; total < 10; {
		notices, err := st.WaitNotices(ctx, &state.NoticeFilter{After: after})
		c.Assert(err, IsNil)
		c.Assert(len(notices) > 0, Equals, true)
		total += len(notices)
		n := noticeToMap(c, notices[len(notices)-1])
		lastRepeated, err := time.Parse(time.RFC3339, n["last-repeated"].(string))
		c.Assert(err, IsNil)
		after = lastRepeated
	}
}

func (s *noticesSuite) TestWaitNoticesBeforeOrAtFilter(c *C) {
	st := state.New(nil)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// If we ask for notices before now and there are no current notices
	// matching the filter, return immediately
	notices, err := st.WaitNotices(ctx, &state.NoticeFilter{BeforeOrAt: time.Now()})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 0)

	// If we ask for notices before now and there are notices matching the
	// filter, return them immediately
	st.Lock()
	addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "existing", nil)
	st.Unlock()
	notices, err = st.WaitNotices(ctx, &state.NoticeFilter{BeforeOrAt: time.Now()})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Assert(n["key"], Equals, "existing")

	// If we ask for notices before a time in the past and there are no notices
	// matching the filter, return immediately
	notices, err = st.WaitNotices(ctx, &state.NoticeFilter{BeforeOrAt: time.Now().Add(-time.Second)})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 0)

	// If we ask for notices before a time in the future, then a matching
	// notice occurs, it will be returned
	go func() {
		st.Lock()
		defer st.Unlock()
		time.Sleep(10 * time.Millisecond)
		addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "hay", nil)
		time.Sleep(10 * time.Millisecond)
		addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "needle", nil)
	}()
	notices, err = st.WaitNotices(ctx, &state.NoticeFilter{
		BeforeOrAt: time.Now().Add(time.Second),
		Keys:       []string{"needle"},
	})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 1)
	n = noticeToMap(c, notices[0])
	c.Assert(n["key"], Equals, "needle")

	// If we ask for notices before a time in the future and that time in the
	// future passes, with some non-matching notice waking the waiter, then
	// return immediately

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
				// create another notice
			}
			st.Lock()
			addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, "foo", nil)
			st.Unlock()
			time.Sleep(time.Millisecond)
		}
	}()

	notices, err = st.WaitNotices(ctx, &state.NoticeFilter{
		BeforeOrAt: time.Now().Add(10 * time.Millisecond),
		Keys:       []string{"bar"},
	})
	c.Assert(err, IsNil)
	c.Assert(notices, HasLen, 0)
}

func (s *noticesSuite) TestWaitNoticesConcurrent(c *C) {
	const numWaiters = 100

	st := state.New(nil)

	var wg sync.WaitGroup
	for i := 0; i < numWaiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			key := fmt.Sprintf("a.b/%d", i)
			notices, err := st.WaitNotices(ctx, &state.NoticeFilter{Keys: []string{key}})
			c.Assert(err, IsNil)
			c.Assert(notices, HasLen, 1)
			n := noticeToMap(c, notices[0])
			c.Assert(n["key"], Equals, key)
		}(i)
	}

	st.Lock()
	defer st.Unlock()
	for i := 0; i < numWaiters; i++ {
		addNotice(c, st, nil, state.InterfacesRequestsPromptNotice, fmt.Sprintf("a.b/%d", i), nil)
		time.Sleep(time.Microsecond)
	}

	// Wait for WaitNotice goroutines to finish
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-time.After(time.Second):
		c.Fatalf("timed out waiting for WaitNotice goroutines to finish")
	case <-done:
	}
}

func (s *noticesSuite) TestValidateNotice(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	// Invalid type
	id, err := st.AddNotice(nil, "bad-type", "123", nil)
	c.Check(err, ErrorMatches, `internal error: cannot add notice with invalid type "bad-type"`)
	c.Check(id, Equals, "")

	// Empty key
	id, err = st.AddNotice(nil, state.ChangeUpdateNotice, "", nil)
	c.Check(err, ErrorMatches, `internal error: cannot add change-update notice with invalid key ""`)
	c.Check(id, Equals, "")

	// Large key
	id, err = st.AddNotice(nil, state.ChangeUpdateNotice, strings.Repeat("x", 257), nil)
	c.Check(err, ErrorMatches, `internal error: cannot add change-update notice with invalid key: key must be 256 bytes or less`)
	c.Check(id, Equals, "")

	// Unxpected key for refresh-inhibit notice
	id, err = st.AddNotice(nil, state.RefreshInhibitNotice, "123", nil)
	c.Check(err, ErrorMatches, `internal error: cannot add refresh-inhibit notice with invalid key "123": only "-" key is supported`)
	c.Check(id, Equals, "")

	// Warning with no options
	err = state.ValidateNotice(state.WarningNotice, "danger", nil)
	c.Check(err, ErrorMatches, "cannot add warning notice with no options")

	err = state.ValidateNotice(state.WarningNotice, "danger", &state.AddNoticeOptions{
		Data: map[string]string{"show-again-after": "16d"},
	})
	c.Check(err, ErrorMatches, "cannot add warning notice with invalid show-again-after duration: .*")

	err = state.ValidateNotice(state.WarningNotice, "danger", &state.AddNoticeOptions{
		Data: map[string]string{"last-shown": "2000"},
	})
	c.Check(err, ErrorMatches, "cannot add warning notice with invalid last-shown time: .* cannot parse .*")

	err = state.ValidateNotice(state.WarningNotice, "danger", &state.AddNoticeOptions{
		Data: map[string]string{"details-last-changed": "2000"},
	})
	c.Check(err, ErrorMatches, "cannot add warning notice with invalid details-last-changed time: .* cannot parse .*")

	err = state.ValidateNotice(state.WarningNotice, "danger", &state.AddNoticeOptions{
		ExpireAfter: 0,
	})
	c.Check(err, ErrorMatches, "cannot add warning notice with empty expire-after duration")

	err = state.ValidateNotice(state.WarningNotice, "danger", &state.AddNoticeOptions{
		Data: map[string]string{
			"last-shown":           "2000-01-01T15:00:00Z",
			"show-again-after":     "1h",
			"details-last-changed": "2000-01-01T15:00:00Z",
		},
		ExpireAfter: time.Hour,
	})
	c.Check(err, IsNil)
}

func (s *noticesSuite) TestNextNoticeTimestamp(c *C) {
	st := state.New(nil)

	testDate := time.Date(2024, time.April, 11, 11, 24, 5, 21, time.UTC)
	restore := state.MockTime(testDate)
	defer restore()

	c.Check(st.LastNoticeTimestamp().IsZero(), Equals, true)

	ts1 := st.NextNoticeTimestamp()
	c.Check(ts1, Equals, testDate)

	c.Check(st.LastNoticeTimestamp(), Equals, ts1)

	ts2 := st.NextNoticeTimestamp()
	c.Check(ts2.After(ts1), Equals, true)

	c.Check(st.LastNoticeTimestamp(), Equals, ts2)

	ts3 := st.NextNoticeTimestamp()
	c.Check(ts3.After(ts1), Equals, true)
	c.Check(ts3.After(ts2), Equals, true)

	c.Check(st.LastNoticeTimestamp(), Equals, ts3)

	// Set time.Now() earlier
	testDate2 := testDate.Add(-5 * time.Second)
	restore2 := state.MockTime(testDate2)
	defer restore2()

	ts4 := st.NextNoticeTimestamp()
	c.Check(ts4.After(ts1), Equals, true)
	c.Check(ts4.After(ts2), Equals, true)
	c.Check(ts4.After(ts3), Equals, true)

	c.Check(st.LastNoticeTimestamp(), Equals, ts4)
}

func (s *noticesSuite) TestHandleReportedLastNoticeTimestamp(c *C) {
	st := state.New(nil)

	c.Check(st.LastNoticeTimestamp().IsZero(), Equals, true)

	testDate := time.Date(2024, time.April, 11, 11, 24, 5, 21, time.UTC)
	st.HandleReportedLastNoticeTimestamp(testDate)
	c.Check(st.LastNoticeTimestamp(), Equals, testDate)

	// Earlier timestamp should *not* update last notice timestamp
	earlier := testDate.Add(-5 * time.Second)
	st.HandleReportedLastNoticeTimestamp(earlier)
	c.Check(st.LastNoticeTimestamp(), Equals, testDate)

	// Later timestamp should update it
	later := testDate.Add(time.Second)
	st.HandleReportedLastNoticeTimestamp(later)
	c.Check(st.LastNoticeTimestamp(), Equals, later)
}

func (s *noticesSuite) TestAvoidTwoNoticesWithSameDateTime(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	testDate := time.Date(2024, time.April, 11, 11, 24, 5, 21, time.UTC)
	restore := state.MockTime(testDate)
	defer restore()

	id1, err := st.AddNotice(nil, state.ChangeUpdateNotice, "123", nil)
	c.Assert(err, IsNil)
	notice1 := noticeToMap(c, st.Notice(id1))
	c.Assert(notice1, NotNil)

	id2, err := st.AddNotice(nil, state.ChangeUpdateNotice, "456", nil)
	c.Assert(err, IsNil)
	notice2 := noticeToMap(c, st.Notice(id2))
	c.Assert(notice2, NotNil)

	id3, err := st.AddNotice(nil, state.ChangeUpdateNotice, "789", nil)
	c.Assert(err, IsNil)
	notice3 := noticeToMap(c, st.Notice(id3))
	c.Assert(notice3, NotNil)

	testDate2 := time.Date(2024, time.April, 11, 11, 24, 5, 40, time.UTC)
	restore2 := state.MockTime(testDate2)
	defer restore2()

	id4, err := st.AddNotice(nil, state.ChangeUpdateNotice, "ABC", nil)
	c.Assert(err, IsNil)
	notice4 := noticeToMap(c, st.Notice(id4))
	c.Assert(notice4, NotNil)

	// ensure that the notices are ordered in time
	lastOccurred1, err := time.Parse(time.RFC3339, notice1["last-occurred"].(string))
	c.Assert(err, IsNil)
	lastOccurred2, err := time.Parse(time.RFC3339, notice2["last-occurred"].(string))
	c.Assert(err, IsNil)
	lastOccurred3, err := time.Parse(time.RFC3339, notice3["last-occurred"].(string))
	c.Assert(err, IsNil)
	lastOccurred4, err := time.Parse(time.RFC3339, notice4["last-occurred"].(string))
	c.Assert(err, IsNil)

	c.Assert(lastOccurred1.Equal(testDate), Equals, true)
	c.Assert(lastOccurred2.Equal(testDate), Equals, false)
	c.Assert(lastOccurred3.Equal(testDate), Equals, false)
	c.Assert(lastOccurred1.Before(lastOccurred2), Equals, true)
	c.Assert(lastOccurred1.Before(lastOccurred3), Equals, true)
	c.Assert(lastOccurred2.Before(lastOccurred3), Equals, true)
	c.Assert(lastOccurred4.Equal(testDate2), Equals, true)
	c.Assert(lastOccurred4.After(lastOccurred3), Equals, true)
}

func (s *noticesSuite) TestAddNoticeCopiesInput(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	uid := uint32(1000)
	data := map[string]string{"key": "value"}
	_, err := st.AddNotice(&uid, state.ChangeUpdateNotice, "123", &state.AddNoticeOptions{Data: data})
	c.Assert(err, IsNil)

	uid = 2000
	data["key"] = "changed"
	data["new-key"] = "new-value"

	notices := st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	userID, isSet := notices[0].UserID()
	c.Assert(isSet, Equals, true)
	c.Assert(userID, Equals, uint32(1000))
	n := noticeToMap(c, notices[0])
	c.Assert(n["last-data"], DeepEquals, map[string]any{"key": "value"})

	// Re-recording existing notice also copies inputs
	uid = 1000
	_, err = st.AddNotice(&uid, state.ChangeUpdateNotice, "123", &state.AddNoticeOptions{Data: data})
	c.Assert(err, IsNil)

	uid = 3000
	data["key"] = "different"
	data["other-key"] = "other-value"

	notices = st.Notices(nil)
	c.Assert(notices, HasLen, 1)
	userID, isSet = notices[0].UserID()
	c.Assert(isSet, Equals, true)
	c.Assert(userID, Equals, uint32(1000))
	n = noticeToMap(c, notices[0])
	c.Assert(n["last-data"], DeepEquals, map[string]any{"key": "changed", "new-key": "new-value"})
}

// noticeToMap converts a Notice to a map using a JSON marshal-unmarshal round trip.
func noticeToMap(c *C, notice *state.Notice) map[string]any {
	buf, err := json.Marshal(notice)
	c.Assert(err, IsNil)
	var n map[string]any
	err = json.Unmarshal(buf, &n)
	c.Assert(err, IsNil)
	return n
}

func addNotice(c *C, st *state.State, userID *uint32, noticeType state.NoticeType, key string, options *state.AddNoticeOptions) {
	_, err := st.AddNotice(userID, noticeType, key, options)
	c.Assert(err, IsNil)
}
