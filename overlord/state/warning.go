// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018-2024 Canonical Ltd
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
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/strutil"
)

var (
	defaultWarningShowAgainAfter = time.Hour * 24
	defaultWarningExpireAfter    = time.Hour * 24 * 28
)

// jsonWarning is not used to marshal warnings to state. It is only used for marshalling
// warnings out over the API, and for the backwards-compatible warnings migration to notices.
type jsonWarning struct {
	Message     string     `json:"message"`
	FirstAdded  time.Time  `json:"first-added"`
	LastAdded   time.Time  `json:"last-added"`
	LastShown   *time.Time `json:"last-shown,omitempty"`
	ExpireAfter string     `json:"expire-after,omitempty"`
	RepeatAfter string     `json:"repeat-after,omitempty"`
}

// sortLegacyWarnings sorts the given slice of jsonWarning according to
// the LastAdded timestamp then FirstAdded if tied.
func sortLegacyWarnings(warnings []*jsonWarning) {
	sort.SliceStable(warnings, func(i, j int) bool {
		if !warnings[i].LastAdded.Equal(warnings[j].LastAdded) {
			return warnings[i].LastAdded.Before(warnings[j].LastAdded)
		}
		return warnings[i].FirstAdded.Before(warnings[j].FirstAdded)
	})
}

// migrateWarnings converts legacy warnings found when unmarshalling state
// into WarningNotices. The notice's first-occurred and last-occurred
// timestamps are preserved from the legacy warning, while last-repeated
// is assigned a new value using NextNoticeTimestamp.
//
// The conversion is performed after the state's last notice timestamp has been
// restored, so that the new last-repeated values are after all loaded state
// notices. Warnings are converted in last-added order, so newly created
// notices’ IDs and new last-repeated values follow the legacy order.
//
// If snapd was killed without saving state after a non-state notice backend
// added a new notice, and then the system clock went backwards, a migrated
// warning notice might get a time earlier than or equal to the timestamp of
// an existing notice from a non-state notice backend. Since the notices
// API's after= filter is exclusive, a client with an after= cursor at or
// after the migrated warning's timestamp (for example, resuming from the
// timestamp of the backend notice it already consumed) will miss the warning.
// Currently no client reads warning notices through /v2/notices, so there
// is no known user-visible impact.
func (s *State) migrateWarnings(oldWarnings []*jsonWarning) {
	s.noticesMu.Lock()
	defer s.noticesMu.Unlock()

	sortLegacyWarnings(oldWarnings)
	now := timeNow()
	refreshInhibitWarningPrefix := "cannot refresh ("
	refreshInhibitWarningSuffix := ") due running apps; close running apps to continue refresh."
	for _, w := range oldWarnings {
		if w.FirstAdded.IsZero() {
			logger.Noticef("warning skipped in migration: empty first-added")
			continue
		}
		if w.LastAdded.IsZero() {
			logger.Noticef("warning skipped in migration: empty last-added")
			continue
		}
		expireAfter, err := time.ParseDuration(w.ExpireAfter)
		if err != nil {
			expireAfter = defaultWarningExpireAfter
		}
		if w.LastAdded.Add(expireAfter).Before(now) {
			continue
		}

		addNoticeOptions := &AddNoticeOptions{
			Data:        map[string]string{},
			ExpireAfter: expireAfter,
		}
		showAgainAfter, err := time.ParseDuration(w.RepeatAfter)
		if err != nil {
			showAgainAfter = defaultWarningShowAgainAfter
		}
		if showAgainAfter != 0 {
			addNoticeOptions.Data["show-again-after"] = showAgainAfter.String()
		}
		// Migrated refresh-inhibition warnings used the message as the key and
		// embedded the snap list in it. Convert them to the stable key and
		// details format used by the current fallback. The legacy
		// refresh-inhibition warnings are formatted as follows:
		// "cannot refresh (snap-a, snapb) due running apps; close running apps to continue refresh."
		if strings.HasPrefix(w.Message, refreshInhibitWarningPrefix) &&
			strings.HasSuffix(w.Message, refreshInhibitWarningSuffix) {
			snapsStr := strings.TrimPrefix(w.Message, refreshInhibitWarningPrefix)
			snapsStr = strings.TrimSuffix(snapsStr, refreshInhibitWarningSuffix)
			snaps := strutil.CommaSeparatedList(snapsStr)
			sort.Strings(snaps)
			addNoticeOptions.Data["details"] = fmt.Sprintf("(%s); close running apps to continue refresh.", strutil.Quoted(snaps))
			// Store w.FirstAdded instead of the new notice timestamp here because
			// w.FirstAdded correctly represents when these details were established.
			addNoticeOptions.Data["details-last-changed"] = w.FirstAdded.UTC().Format(time.RFC3339Nano)
			w.Message = "cannot refresh snaps due to running apps"
		}
		// Preserve existing timestamp and last-shown only if the details
		// match; otherwise the migrated warning may contain unseen changes.
		details := addNoticeOptions.Data["details"]
		sameDetails := func(oldData map[string]string) bool {
			return oldData["details"] == details
		}
		preserve := map[string]func(oldData map[string]string) bool{}
		if details != "" {
			preserve["details-last-changed"] = sameDetails
		}
		if w.LastShown != nil {
			addNoticeOptions.Data["last-shown"] = w.LastShown.Format(time.RFC3339Nano)
		} else {
			preserve["last-shown"] = sameDetails
		}
		if len(preserve) > 0 {
			addNoticeOptions.PreserveDataKeysIf = preserve
		}

		if len(addNoticeOptions.Data) == 0 {
			addNoticeOptions.Data = nil
		}
		notice, err := s.doAddNotice(nil, WarningNotice, w.Message, addNoticeOptions)
		if err != nil {
			logger.Noticef("warning skipped in migration: %v", err)
			continue
		}
		notice.firstOccurred = w.FirstAdded
		notice.lastOccurred = w.LastAdded
	}
}

type Warning struct {
	// The notice which backs this warning. Warning-specific fields will be
	// extracted and parsed as needed from the lastData map.
	notice *Notice
}

func (w *Warning) String() string {
	if details := w.notice.lastData["details"]; details != "" {
		return w.notice.key + ": " + details
	}
	return w.notice.key
}

func (w *Warning) MarshalJSON() ([]byte, error) {
	jw := jsonWarning{
		Message:     w.String(),
		FirstAdded:  w.firstAdded(),
		LastAdded:   w.lastAdded(),
		ExpireAfter: w.expireAfter().String(),
	}
	// Safe to use lastShown and showAgainAfter since warning notices
	// are validated on creation and state load.
	if lastShown, _ := w.lastShown(); !lastShown.IsZero() {
		jw.LastShown = &lastShown
	}
	// The "omitempty" directive in the jsonWarning was and remains always
	// unused. RepeatAfter is always set with an absent show-again-after rendered
	// as "0s".
	showAgainAfter, _ := w.showAgainAfter()
	jw.RepeatAfter = showAgainAfter.String()

	return json.Marshal(jw)
}

func (w *Warning) firstAdded() time.Time {
	return w.notice.firstOccurred
}

func (w *Warning) lastAdded() time.Time {
	// Warning notices always use RepeatAfter 0, so reoccurrences update
	// lastOccurred and lastRepeated together. Migrated legacy warnings keep
	// their historical last-added value in lastOccurred, while they are
	// assigned a new unique lastRepeated during migration.
	return w.notice.lastOccurred
}

func (w *Warning) lastShown() (time.Time, error) {
	var t time.Time
	lastShownStr, ok := w.notice.lastData["last-shown"]
	if !ok || lastShownStr == "" {
		// no "last-shown"
		return t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, lastShownStr)
	if err != nil {
		return t, fmt.Errorf("cannot parse last-shown timestamp from string: %w", err)
	}
	return t, nil
}

// detailsLastChanged returns the time the current details were established.
func (w *Warning) detailsLastChanged() (time.Time, error) {
	var t time.Time
	lastChangedStr, ok := w.notice.lastData["details-last-changed"]
	if !ok || lastChangedStr == "" {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, lastChangedStr)
	if err != nil {
		return t, fmt.Errorf("cannot parse details-last-changed timestamp from string: %w", err)
	}
	return t, nil
}

func (w *Warning) expireAfter() time.Duration {
	return w.notice.expireAfter
}

func (w *Warning) Expired(now time.Time) bool {
	return w.notice.Expired(now)
}

func (w *Warning) ShowAgainAfter(t time.Time) bool {
	lastShown, err := w.lastShown()
	if err != nil || lastShown.IsZero() {
		// The warning has never been shown, or its last-shown value was
		// cleared because its details changed. Use the time the current
		// details were established so that an acknowledgement predating
		// a details change does not cover the new details.
		changed, err := w.detailsLastChanged()
		if err == nil && !changed.IsZero() {
			return !changed.After(t)
		}
		// No details change has been recorded (or the recorded timestamp is
		// malformed); fall back to when the warning was first added.
		return !w.firstAdded().After(t)
	}
	// Treat invalid "show-again-after" as the same as showAgainAfter of 0
	showAgainAfter, _ := w.showAgainAfter()
	return lastShown.Add(showAgainAfter).Before(t)
}

func (w *Warning) showAgainAfter() (time.Duration, error) {
	// use "show-again-after" instead of "repeat-after" to make it clear that this is
	// about "show" in the warnings sense, unrelated to notices repeatAfter.
	showAgainAfterStr, ok := w.notice.lastData["show-again-after"]
	if !ok || showAgainAfterStr == "" {
		// no "show-again-after"
		return 0, nil
	}
	showAgainAfter, err := time.ParseDuration(showAgainAfterStr)
	if err != nil {
		return 0, fmt.Errorf("cannot parse show-again-after duration from string: %w", err)
	}
	return showAgainAfter, nil
}

// Warnf records a warning notice using the default warning show-again-after
// duration.
func (s *State) Warnf(template string, args ...any) {
	var message string
	if len(args) > 0 {
		message = fmt.Sprintf(template, args...)
	} else {
		message = template
	}
	s.AddWarning(message, &AddWarningOptions{
		ShowAgainAfter: defaultWarningShowAgainAfter,
	})
}

// AddWarningOptions holds optional parameters for an AddWarning call.
type AddWarningOptions struct {
	// ShowAgainAfter defines how long after this warning was last shown we
	// should allow it to be re-shown. Zero means always re-show.
	ShowAgainAfter time.Duration

	// Details gives a more detailed message which will be shown suffixed after
	// the more generic warning message which can be common across warnings of a
	// given type.
	//
	// Callers are expected to replace Details with another non-empty value when
	// updating it. Clearing Details after it has been set is not supported.
	Details string
}

// AddWarning records a warning backed by a WarningNotice for the specified
// message and options. The message identifies the warning. It is the only
// path for creating warning notices. It always repeats the notice on
// reoccurrences, and omits a zero "show-again-after" from the notice data.
// Repeated warnings with the same message update the existing backing
// WarningNotice while it is unexpired.
//
// If options.Details matches the previous occurrence's details, the
// "last-shown" and "details-last-changed" data are preserved. A details
// change clears both (making the warning pending again) and records a new
// "details-last-changed" when details are non-empty.
//
// AddWarning panics if the message is empty or has leading/trailing
// whitespace.
func (s *State) AddWarning(message string, options *AddWarningOptions) {
	if options == nil {
		options = &AddWarningOptions{}
	}

	s.writing()
	s.noticesMu.Lock()
	defer s.noticesMu.Unlock()

	sameDetails := func(oldData map[string]string) bool {
		return oldData["details"] == options.Details
	}

	addNoticeOptions := &AddNoticeOptions{
		Data: map[string]string{},
		// Preserve last-shown and details-last-changed if the
		// detail field has not changed.
		PreserveDataKeysIf: map[string]func(map[string]string) bool{
			"last-shown":           sameDetails,
			"details-last-changed": sameDetails,
		},
		// Always repeat warning notices. The ShowAgainAfter field in the warning
		// options is really about when a warning should be re-shown to a user,
		// and is unrelated to notice RepeatAfter. We always want to repeat the
		// notice so that the warning data is up to date.
		RepeatAfter: 0,
		ExpireAfter: defaultWarningExpireAfter,
	}
	if options.Details != "" {
		addNoticeOptions.Data["details"] = options.Details
		// Record when the current details were established. This
		// timestamp is preserved on identical repeats and used to
		// reject acknowledgements that predate the details change.
		addNoticeOptions.TimestampDataKeys = []string{"details-last-changed"}
	}

	if options.ShowAgainAfter != 0 {
		addNoticeOptions.Data["show-again-after"] = options.ShowAgainAfter.String()
	}

	if len(addNoticeOptions.Data) == 0 {
		addNoticeOptions.Data = nil
	}

	_, err := s.doAddNotice(nil, WarningNotice, message, addNoticeOptions)
	if err != nil {
		// warning notice failed validation.
		logger.Panicf("internal error: %v", err)
	}
}

// RemoveWarning removes a warning given its message.
//
// Returns state.ErrNoState if no warning exists with given message.
func (s *State) RemoveWarning(message string) error {
	s.writing()
	s.noticesMu.Lock()
	defer s.noticesMu.Unlock()

	uniqueKey := warningNoticeKey(message)
	_, ok := s.notices[uniqueKey]
	if !ok {
		return ErrNoState
	}

	delete(s.notices, uniqueKey)
	return nil
}

// warningNoticeKey is a helper function that returns the noticeKey for a
// warning with the given message.
func warningNoticeKey(message string) noticeKey {
	const (
		warningNoticeHasUserID = false
		warningNoticeUserID    = uint32(0)
	)
	return noticeKey{warningNoticeHasUserID, warningNoticeUserID, WarningNotice, message}
}

// AllWarnings returns all the warnings in the system, whether they're
// due to be shown or not. They'll be sorted by lastAdded.
//
// State lock does not need to be held, as the notices mutex ensures
// warnings can be safely read.
func (s *State) AllWarnings() []*Warning {
	s.noticesMu.RLock()
	defer s.noticesMu.RUnlock()
	all, _ := s.allWarningsNow()
	return all
}

// sortWarningNotices sorts the given slice of WarningNotices according to
// the lastOccurred timestamp.
func sortWarningNotices(warningNotices []*Notice) {
	sort.Slice(warningNotices, func(i, j int) bool {
		return warningNotices[i].lastOccurred.Before(warningNotices[j].lastOccurred)
	})
}

// allWarningsNow is a helper function to retrieve all warning notices at the
// current time, whether they're due to be shown or not, convert those notices
// to warnings, and return them along with that time.
//
// The caller must ensure that the notices mutex is locked for reading.
func (s *State) allWarningsNow() ([]*Warning, time.Time) {
	// Get the current time after acquiring noticesMu, so that we're certain to
	// retrieve all notices with a lastRepeated timestamp before the timestamp
	// we return, and it's impossible to add a new notice to the state with a
	// timestamp before now.
	now := timeNow().UTC()
	if last := s.getLastNoticeTimestamp(); last.After(now) {
		now = last
	}
	noticeFilter := &NoticeFilter{Types: []NoticeType{WarningNotice}}
	// Sort by lastOccurred instead of relying on notices sorting
	// to guarantee correct ordering for migrated existing warning notices.
	allWarningNotices := s.filterNotices(noticeFilter)
	sortWarningNotices(allWarningNotices)

	// "Convert" each warning notice to a Warning
	all := make([]*Warning, len(allWarningNotices))
	for i, n := range allWarningNotices {
		all[i] = &Warning{notice: n}
	}

	return all, now
}

// OkayWarnings marks warnings that were showable at the given time as shown.
func (s *State) OkayWarnings(t time.Time) int {
	t = t.UTC()

	s.writing()
	s.noticesMu.Lock()
	defer s.noticesMu.Unlock()

	warnings, _ := s.allWarningsNow()

	n := 0
	for _, w := range warnings {
		if w.ShowAgainAfter(t) {
			// Update the "last-shown" value, but notices cannot be mutated,
			// so replace the existing one via replaceWarningNoticeData.
			newData := make(map[string]string, len(w.notice.lastData))
			for k, v := range w.notice.lastData {
				newData[k] = v
			}
			newData["last-shown"] = t.Format(time.RFC3339Nano)
			s.replaceWarningNoticeData(w, newData)
			n++
		}
	}

	return n
}

// replaceWarningNoticeData creates a deep copy of the given warning, replaces
// its lastData with the given data, and replaces the original notice with the
// new one in the snapd state. The caller must hold both noticesMu and state
// lock.
func (s *State) replaceWarningNoticeData(w *Warning, newData map[string]string) {
	newNotice := w.notice.DeepCopy()
	newNotice.lastData = newData
	uniqueKey := warningNoticeKey(w.notice.key)
	s.notices[uniqueKey] = newNotice
}

// PendingWarnings returns the list of warnings to show the user, sorted by
// lastAdded, and a timestamp that can be used to refer to these warnings.
//
// Warnings to show to the user are those that have not been shown before,
// or that have been shown earlier than repeatAfter ago.
//
// State lock does not need to be held, as the notices mutex ensures
// warnings can be safely read.
func (s *State) PendingWarnings() ([]*Warning, time.Time) {
	s.noticesMu.RLock()
	defer s.noticesMu.RUnlock()
	all, now := s.allWarningsNow()

	var toShow []*Warning
	for _, w := range all {
		if !w.ShowAgainAfter(now) {
			continue
		}
		toShow = append(toShow, w)
	}
	return toShow, now
}

// WarningsSummary returns the number of warnings that are ready to be
// shown to the user, and the timestamp of the most recently added
// warning (useful for silencing the warning alerts, and OKing the
// returned warnings).
//
// State lock does not need to be held, as the notices mutex ensures
// warnings can be safely read.
func (s *State) WarningsSummary() (int, time.Time) {
	s.noticesMu.RLock()
	defer s.noticesMu.RUnlock()

	now := timeNow().UTC()
	if timestamp := s.getLastNoticeTimestamp(); timestamp.After(now) {
		now = timestamp
	}

	noticeFilter := &NoticeFilter{Types: []NoticeType{WarningNotice}}
	allWarningNotices := s.filterNotices(noticeFilter)

	var last time.Time
	var n int
	for _, notice := range allWarningNotices {
		w := Warning{notice: notice}
		if w.ShowAgainAfter(now) {
			n++
			if w.lastAdded().After(last) {
				last = w.lastAdded()
			}
		}
	}

	return n, last
}

// UnshowAllWarnings clears the lastShown timestamp from all the
// warnings. For use in debugging.
func (s *State) UnshowAllWarnings() {
	s.writing()
	s.noticesMu.Lock()
	defer s.noticesMu.Unlock()
	all, _ := s.allWarningsNow()
	for _, w := range all {
		// Remove "last-shown" value, but notices cannot be mutated,
		// so replace the existing one via replaceWarningNoticeData.
		newData := make(map[string]string, len(w.notice.lastData))
		for k, v := range w.notice.lastData {
			newData[k] = v
		}
		delete(newData, "last-shown")
		s.replaceWarningNoticeData(w, newData)
	}
}
