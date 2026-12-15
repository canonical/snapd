// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2016 Canonical Ltd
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

package state

import (
	"time"

	"github.com/snapcore/snapd/testutil"
)

// MockCheckpointRetryDelay changes unlockCheckpointRetryInterval and unlockCheckpointRetryMaxTime.
func MockCheckpointRetryDelay(retryInterval, retryMaxTime time.Duration) (restore func()) {
	oldInterval := unlockCheckpointRetryInterval
	oldMaxTime := unlockCheckpointRetryMaxTime
	unlockCheckpointRetryInterval = retryInterval
	unlockCheckpointRetryMaxTime = retryMaxTime
	return func() {
		unlockCheckpointRetryInterval = oldInterval
		unlockCheckpointRetryMaxTime = oldMaxTime
	}
}

func MockChangeTimes(chg *Change, spawnTime, readyTime time.Time) {
	chg.spawnTime = spawnTime
	chg.readyTime = readyTime
}

func MockTaskTimes(t *Task, spawnTime, readyTime time.Time) {
	t.spawnTime = spawnTime
	t.readyTime = readyTime
}

func MockNextNoticeTimestamp(t time.Time) (restore func()) {
	return testutil.Mock(&nextNoticeTimestamp, func(*State) time.Time { return t })
}

func (w Warning) LastAdded() time.Time {
	return w.lastAdded()
}

func (t *Task) AccumulateDoingTime(duration time.Duration) {
	t.accumulateDoingTime(duration)
}

func (t *Task) AccumulateUndoingTime(duration time.Duration) {
	t.accumulateUndoingTime(duration)
}

var (
	DefaultWarningExpireAfter    = defaultWarningExpireAfter
	DefaultWarningShowAgainAfter = defaultWarningShowAgainAfter
)

// MockDefaultWarningExpireAfter changes defaultWarningExpireAfter for testing.
func MockDefaultWarningExpireAfter(d time.Duration) (restore func()) {
	return testutil.Mock(&defaultWarningExpireAfter, d)
}

// NumNotices returns the total bumber of notices, including expired ones that
// haven't yet been pruned.
func (s *State) NumNotices() int {
	return len(s.notices)
}

func (s *State) LastNoticeTimestamp() time.Time {
	return s.getLastNoticeTimestamp()
}

func (n *Notice) NoticeFirstOccurred() time.Time {
	return n.firstOccurred
}

func (n *Notice) NoticeLastOccurred() time.Time {
	return n.lastOccurred
}

func (w Warning) BackingNotice() *Notice {
	return w.notice
}

func (w Warning) LastShown() (time.Time, error) {
	return w.lastShown()
}
