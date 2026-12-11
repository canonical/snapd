// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2017 Canonical Ltd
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

package main_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	. "gopkg.in/check.v1"

	update "github.com/snapcore/snapd/cmd/snap-update-ns"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/osutil/sys"
	"github.com/snapcore/snapd/testutil"
)

type updateSuite struct {
	testutil.BaseTest
	log *bytes.Buffer
}

var _ = Suite(&updateSuite{})

func (s *updateSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	buf, restore := logger.MockLogger()
	s.BaseTest.AddCleanup(restore)
	s.log = buf
}

func (s *updateSuite) TestSmoke(c *C) {
	upCtx := &testProfileUpdateContext{}
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
}

func (s *updateSuite) TestUpdateFlow(c *C) {
	// The flow of update is as follows:
	// - the current profile and the desired profiles are loaded
	// - the needed changes are computed
	// - the needed changes are performed (one by one)
	// - the updated current profile is saved
	var funcsCalled []string
	expectedChanges := []*update.Change{
		{Action: update.Keep},
		{Action: update.Unmount},
		{Action: update.Mount}}
	findChangeIdx := func(change *update.Change) int {
		for i := range expectedChanges {
			if change == expectedChanges[i] {
				return i
			}
		}
		return -1
	}
	upCtx := &testProfileUpdateContext{
		loadCurrentProfile: func() (*osutil.MountProfile, error) {
			funcsCalled = append(funcsCalled, "loaded-current")
			return &osutil.MountProfile{}, nil
		},
		loadDesiredProfile: func() (*osutil.MountProfile, error) {
			funcsCalled = append(funcsCalled, "loaded-desired")
			return &osutil.MountProfile{}, nil
		},
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			funcsCalled = append(funcsCalled, "changes-computed")
			return expectedChanges
		},
		prepareToPerformChange: func(change *update.Change, as *update.Assumptions) ([]*update.Change, error) {
			funcsCalled = append(funcsCalled, fmt.Sprintf("change-%d-%s-prepared", findChangeIdx(change), change.Action))
			return nil, nil
		},
		doPerformChange: func(change *update.Change, as *update.Assumptions) error {
			funcsCalled = append(funcsCalled, fmt.Sprintf("change-%d-%s-performed", findChangeIdx(change), change.Action))
			return nil
		},
		saveCurrentProfile: func(*osutil.MountProfile) error {
			funcsCalled = append(funcsCalled, "saved-current")
			return nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Assert(funcsCalled, DeepEquals, []string{
		"loaded-desired",
		"loaded-current",
		"changes-computed",
		"change-0-keep-performed",
		"change-1-unmount-performed",
		"change-2-mount-prepared",
		"change-2-mount-performed",
		"saved-current",
	})
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
}

func (s *updateSuite) TestUpdateFreezing(c *C) {
	for _, tc := range []struct {
		actions    []update.Action
		freezeErr  error
		performErr error
		saveErr    error
		expected   []string
	}{
		{expected: []string{"lock", "desired", "current", "compare-profiles", "save", "unlock"}},
		{
			actions:  []update.Action{update.Keep, update.Keep},
			expected: []string{"lock", "desired", "current", "compare-profiles", "save", "unlock"},
		},
		{
			actions: []update.Action{update.Keep}, saveErr: errTesting,
			expected: []string{"lock", "desired", "current", "compare-profiles", "save", "unlock"},
		},
		{
			actions:  []update.Action{update.Keep, update.Mount},
			expected: []string{"lock", "desired", "current", "compare-profiles", "freeze", "order-mounts", "keep", "prepare", "mount", "save", "thaw", "unlock"},
		},
		{
			actions:  []update.Action{update.Unmount},
			expected: []string{"lock", "desired", "current", "compare-profiles", "freeze", "order-mounts", "unmount", "save", "thaw", "unlock"},
		},
		{
			actions: []update.Action{update.Mount}, freezeErr: errTesting,
			expected: []string{"lock", "desired", "current", "compare-profiles", "freeze", "unlock"},
		},
		{
			actions: []update.Action{update.Mount}, performErr: errTesting,
			expected: []string{"lock", "desired", "current", "compare-profiles", "freeze", "order-mounts", "prepare", "mount", "thaw", "unlock"},
		},
		{
			actions: []update.Action{update.Mount}, saveErr: errTesting,
			expected: []string{"lock", "desired", "current", "compare-profiles", "freeze", "order-mounts", "prepare", "mount", "save", "thaw", "unlock"},
		},
	} {
		var calls []string
		upCtx := &testProfileUpdateContext{
			lock: func() (func(), error) {
				calls = append(calls, "lock")
				return func() { calls = append(calls, "unlock") }, nil
			},
			freeze: func() (func(), error) {
				calls = append(calls, "freeze")
				if tc.freezeErr != nil {
					return nil, tc.freezeErr
				}
				return func() { calls = append(calls, "thaw") }, nil
			},
			loadDesiredProfile: func() (*osutil.MountProfile, error) {
				calls = append(calls, "desired")
				return &osutil.MountProfile{}, nil
			},
			loadCurrentProfile: func() (*osutil.MountProfile, error) {
				calls = append(calls, "current")
				return &osutil.MountProfile{}, nil
			},
			mountProfileChanges: func(_, _ *osutil.MountProfile) []*update.Change {
				calls = append(calls, "compare-profiles")
				var changes []*update.Change
				for _, action := range tc.actions {
					changes = append(changes, &update.Change{
						Action: action,
						Entry:  osutil.MountEntry{Options: []string{"x-snapd.origin=layout"}},
					})
				}
				return changes
			},
			orderMountChanges: func(changes []*update.Change) []*update.Change {
				calls = append(calls, "order-mounts")
				return changes
			},
			prepareToPerformChange: func(*update.Change, *update.Assumptions) ([]*update.Change, error) {
				calls = append(calls, "prepare")
				return nil, nil
			},
			doPerformChange: func(change *update.Change, _ *update.Assumptions) error {
				calls = append(calls, string(change.Action))
				return tc.performErr
			},
			saveCurrentProfile: func(*osutil.MountProfile) error {
				calls = append(calls, "save")
				return tc.saveErr
			},
		}
		restore := upCtx.MockRelatedFunctions()
		err := update.ExecuteMountProfileUpdate(upCtx)
		restore()
		if tc.freezeErr != nil || tc.performErr != nil || tc.saveErr != nil {
			c.Check(err, Equals, errTesting)
		} else {
			c.Check(err, IsNil)
		}
		c.Check(calls, DeepEquals, tc.expected, Commentf("actions: %v", tc.actions))
	}
}

func (s *updateSuite) TestUpdateOrdersMountsAfterFreezing(c *C) {
	var frozen bool
	var performed []string
	dir := c.MkDir()
	first := filepath.Join(dir, "a")
	last := filepath.Join(dir, "z")
	c.Assert(os.Mkdir(first, 0755), IsNil)
	var filesystemChecks int
	restore := update.MockIsDirectory(func(path string) bool {
		// Profile comparison must not inspect mount targets. Their state can
		// change until freezing, and must only be used for final ordering.
		c.Check(frozen, Equals, true)
		filesystemChecks++
		return osutil.IsDirectory(path)
	})
	defer restore()
	upCtx := &testProfileUpdateContext{
		freeze: func() (func(), error) {
			// Swap which target exists. The independent mount (z) must now
			// precede the mount which potentially needs a writable mimic (a).
			c.Assert(os.Remove(first), IsNil)
			c.Assert(os.Mkdir(last, 0755), IsNil)
			frozen = true
			return func() { frozen = false }, nil
		},
		loadDesiredProfile: func() (*osutil.MountProfile, error) {
			return &osutil.MountProfile{Entries: []osutil.MountEntry{
				{Name: "tmpfs", Dir: first, Type: "tmpfs"},
				{Name: "tmpfs", Dir: last, Type: "tmpfs"},
			}}, nil
		},
	}
	restore = update.MockChangePerform(func(*update.Change, *update.Assumptions) ([]*update.Change, error) {
		c.Check(frozen, Equals, true)
		return nil, nil
	}, func(change *update.Change, _ *update.Assumptions) error {
		c.Check(frozen, Equals, true)
		performed = append(performed, change.Entry.Dir)
		return nil
	})
	defer restore()
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(performed, DeepEquals, []string{last, first})
	// Each target is checked once, plus the parent of the missing target.
	c.Check(filesystemChecks, Equals, 3)
	c.Check(frozen, Equals, false)
}

func (s *updateSuite) TestUpdateKeepOnlyPreservesProfile(c *C) {
	profile := &osutil.MountProfile{Entries: []osutil.MountEntry{
		{Name: "tmpfs", Dir: "/parent", Type: "tmpfs"},
		{Name: "tmpfs", Dir: "/parent/child", Type: "tmpfs"},
	}}
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		loadCurrentProfile: func() (*osutil.MountProfile, error) { return profile, nil },
		loadDesiredProfile: func() (*osutil.MountProfile, error) { return profile, nil },
		assumptions: func() *update.Assumptions {
			c.Fatal("unexpected assumptions for keep-only update")
			return nil
		},
		freeze: func() (func(), error) {
			c.Fatal("unexpected freeze for keep-only update")
			return nil, nil
		},
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
	}
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(saved, DeepEquals, profile)
}

func (s *updateSuite) TestResultingProfile(c *C) {
	// When the mount namespace is changed by performing actions the updated
	// current profile is comprised of the past changes that were reused (kept
	// unchanged) as well as newly mounted entries. Unmounted entries simple
	// cease to be.
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			return []*update.Change{
				{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/keep"}},
				{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/unmount"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/mount"}},
			}
		},
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(saved, DeepEquals, &osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/keep"},
		{Dir: "/mount"},
	}})
}

func (s *updateSuite) TestSynthesizedPastChanges(c *C) {
	// When an mount update is performed it runs under the assumption
	// that past changes (i.e. the current profile) did occur. This is used
	// by the trespassing detector.
	text := `tmpfs /usr tmpfs 0 0`
	entry, err := osutil.ParseMountEntry(text)
	c.Assert(err, IsNil)
	as := &update.Assumptions{}
	upCtx := &testProfileUpdateContext{
		loadCurrentProfile: func() (*osutil.MountProfile, error) { return osutil.LoadMountProfileText(text) },
		loadDesiredProfile: func() (*osutil.MountProfile, error) { return osutil.LoadMountProfileText(text) },
		assumptions:        func() *update.Assumptions { return as },
		mountProfileChanges: func(_, _ *osutil.MountProfile) []*update.Change {
			return []*update.Change{{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/new"}}}
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()

	// Perform the update, this will modify assumptions.
	c.Check(as.PastChanges(), HasLen, 0)
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(as.PastChanges(), HasLen, 1)
	c.Check(as.PastChanges(), DeepEquals, []*update.Change{{
		Action: update.Mount,
		Entry:  entry,
	}})
}

func (s *updateSuite) TestSyntheticChanges(c *C) {
	// When a mount change is performed it may cause additional mount changes
	// to be performed, that were needed internally. Such changes are recorded
	// and saved into the current profile.
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		loadDesiredProfile: func() (*osutil.MountProfile, error) {
			return &osutil.MountProfile{Entries: []osutil.MountEntry{
				{Dir: "/subdir/mount"},
			}}, nil
		},
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			return []*update.Change{
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/subdir/mount"}},
			}
		},
		prepareToPerformChange: func(change *update.Change, as *update.Assumptions) ([]*update.Change, error) {
			// If we are trying to mount /subdir/mount then synthesize a change
			// for making a tmpfs on /subdir.
			if change.Action == update.Mount && change.Entry.Dir == "/subdir/mount" {
				return []*update.Change{
					{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/subdir", Type: "tmpfs"}},
				}, nil
			}
			return nil, nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(saved, DeepEquals, &osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/subdir", Type: "tmpfs"},
		{Dir: "/subdir/mount"},
	}})
}

func (s *updateSuite) TestCannotPerformContentInterfaceChange(c *C) {
	// When performing a mount change for a content interface fails, we simply
	// ignore the error carry on. Such changes are not stored in the updated
	// current profile.
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			return []*update.Change{
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-1"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-2"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-3"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-4"}},
			}
		},
		doPerformChange: func(change *update.Change, as *update.Assumptions) error {
			// The change to /dir-2 cannot be made.
			if change.Action == update.Mount && change.Entry.Dir == "/dir-2" {
				return errTesting
			}
			// The change to /dir-4 cannot be made either but with a special reason.
			if change.Action == update.Mount && change.Entry.Dir == "/dir-4" {
				return update.ErrIgnoredMissingMount
			}
			return nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Check(saved, DeepEquals, &osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/dir-1"},
		{Dir: "/dir-3"},
	}})
	// A message is logged though, unless specifically silenced with a crafted error.
	c.Check(s.log.String(), testutil.Contains, "cannot change mount namespace according to change mount (none /dir-2 none defaults 0 0): testing")
	c.Check(s.log.String(), Not(testutil.Contains), "cannot change mount namespace according to change mount (none /dir-4 none defaults 0 0): ")
}

func (s *updateSuite) TestCannotPerformLayoutChange(c *C) {
	// When performing a mount change for a layout, errors are immediately fatal.
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			return []*update.Change{
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-1"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-2", Options: []string{"x-snapd.origin=layout"}}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-3"}},
			}
		},
		prepareToPerformChange: func(change *update.Change, as *update.Assumptions) ([]*update.Change, error) {
			// The change to /dir-2 cannot be made.
			if change.Action == update.Mount && change.Entry.Dir == "/dir-2" {
				return nil, errTesting
			}
			return nil, nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	err := update.ExecuteMountProfileUpdate(upCtx)
	c.Check(err, Equals, errTesting)
	c.Check(saved, IsNil)
}

func (s *updateSuite) TestCannotPerformOvermountChange(c *C) {
	// When performing a mount change for an "overname", errors are immediately fatal.
	var saved *osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved = profile
			return nil
		},
		mountProfileChanges: func(old, new *osutil.MountProfile) []*update.Change {
			return []*update.Change{
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-1"}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-2", Options: []string{"rbind", "x-snapd.origin=overname"}}},
				{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-3"}},
			}
		},
		prepareToPerformChange: func(change *update.Change, as *update.Assumptions) ([]*update.Change, error) {
			// The change to /dir-2 cannot be made.
			if change.Action == update.Mount && change.Entry.Dir == "/dir-2" {
				return nil, errTesting
			}
			return nil, nil
		},
	}
	restore := upCtx.MockRelatedFunctions()
	defer restore()
	err := update.ExecuteMountProfileUpdate(upCtx)
	c.Check(err, Equals, errTesting)
	c.Check(saved, IsNil)
}

func (s *updateSuite) TestKeepSyntheticMountsLP2043993(c *C) {
	baseSourceDir := c.MkDir()
	sourceFile := filepath.Join(baseSourceDir, "rofs/dir/source")

	baseTargetDir := c.MkDir()
	targetFile := filepath.Join(baseTargetDir, "target")

	as := update.Assumptions{}
	restore := as.MockUnrestrictedPaths("/")
	defer restore()

	// mock for permission errors
	restore = update.MockSysFchown(func(fd int, uid sys.UserID, gid sys.GroupID) error {
		return nil
	})
	defer restore()

	// mock for permission errors
	restore = update.MockSysMount(func(source, target, fstype string, flags uintptr, data string) (err error) {
		return nil
	})
	defer restore()

	// mock for permission errors
	restore = update.MockSysUnmount(func(target string, flags int) (err error) {
		return nil
	})
	defer restore()

	var mkdiratFailed bool
	restore = update.MockSysMkdirat(func(dirfd int, path string, mode uint32) (err error) {
		if path == "dir" && !mkdiratFailed {
			mkdiratFailed = true
			return syscall.EROFS
		}
		return syscall.Mkdirat(dirfd, path, mode)
	})
	defer restore()

	desiredMountEntry := osutil.MountEntry{
		Name:    sourceFile,
		Dir:     targetFile,
		Options: []string{"rbind", "rw", "x-snapd.id=test-id", osutil.XSnapdKindFile(), osutil.XSnapdOriginLayout()},
	}

	var saved osutil.MountProfile
	upCtx := &testProfileUpdateContext{
		assumptions: func() *update.Assumptions {
			return &as
		},
		loadDesiredProfile: func() (*osutil.MountProfile, error) {
			return &osutil.MountProfile{Entries: []osutil.MountEntry{desiredMountEntry}}, nil
		},
		loadCurrentProfile: func() (*osutil.MountProfile, error) {
			return &saved, nil
		},
		saveCurrentProfile: func(profile *osutil.MountProfile) error {
			saved.Entries = profile.Entries
			return nil
		},
	}

	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Assert(saved.Entries, HasLen, 2)
	// synth mount created due to read-only fs
	c.Check(saved.Entries[0].Type, Equals, "tmpfs")
	c.Check(saved.Entries[0].Name, Equals, "tmpfs")
	c.Check(saved.Entries[0].Dir, Equals, filepath.Join(baseSourceDir, "rofs"))
	c.Check(saved.Entries[0].XSnapdSynthetic(), Equals, true)
	c.Check(saved.Entries[0].XSnapdNeededBy(), Equals, "test-id")
	// desired mount exists
	c.Check(saved.Entries[1], DeepEquals, desiredMountEntry)

	c.Assert(update.ExecuteMountProfileUpdate(upCtx), IsNil)
	c.Assert(saved.Entries, HasLen, 2)
	c.Check(saved.Entries[0].Type, Equals, "tmpfs")
	c.Check(saved.Entries[0].Name, Equals, "tmpfs")
	c.Check(saved.Entries[0].Dir, Equals, filepath.Join(baseSourceDir, "rofs"))
	c.Check(saved.Entries[0].XSnapdSynthetic(), Equals, true)
	c.Check(saved.Entries[0].XSnapdNeededBy(), Equals, "test-id")
	c.Check(saved.Entries[1], DeepEquals, desiredMountEntry)
}

func (s *updateSuite) TestCurrentProfileFromChangesMade(c *C) {
	// Changes are computed back-to-front, starting from the last entry in
	// the mount profile.
	changes := []*update.Change{
		{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-1"}},
		{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-2"}},
		{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/dir-3"}},
	}
	profile := update.CurrentProfileFromChangesMade(changes)
	c.Check(profile, DeepEquals, osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/dir-1"},
		{Dir: "/dir-2"},
		{Dir: "/dir-3"},
	}})

	// When we keep a number of entries we are not still processing them
	// back-to-front but the order of actual changes is front-to-back.
	changes = []*update.Change{
		{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/dir-3"}},
		{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/dir-2"}},
		{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/dir-1"}},
	}
	profile = update.CurrentProfileFromChangesMade(changes)
	c.Check(profile, DeepEquals, osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/dir-1"},
		{Dir: "/dir-2"},
		{Dir: "/dir-3"},
	}})

	// When we unmount things they just don't appear in the resulting profile.
	changes = []*update.Change{
		{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/dir-1"}},
		{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/dir-2"}},
		{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/dir-3"}},
	}
	profile = update.CurrentProfileFromChangesMade(changes)
	c.Check(profile, DeepEquals, osutil.MountProfile{})

	// When we have a mixture of changes unmount entries are removed, keep
	// entries are retained first, back to front and then mount entries are
	// retained in the order in which they were executed.
	changes = []*update.Change{
		{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/old-2"}},
		{Action: update.Unmount, Entry: osutil.MountEntry{Dir: "/old-1"}},
		{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/same-2"}},
		{Action: update.Keep, Entry: osutil.MountEntry{Dir: "/same-1"}},
		{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/new-1"}},
		{Action: update.Mount, Entry: osutil.MountEntry{Dir: "/new-2"}},
	}
	profile = update.CurrentProfileFromChangesMade(changes)
	c.Check(profile, DeepEquals, osutil.MountProfile{Entries: []osutil.MountEntry{
		{Dir: "/same-1"},
		{Dir: "/same-2"},
		{Dir: "/new-1"},
		{Dir: "/new-2"},
	}})
}

// testProfileUpdateContext implements MountProfileUpdateContext and is suitable for testing.
type testProfileUpdateContext struct {
	lock               func() (func(), error)
	freeze             func() (func(), error)
	loadCurrentProfile func() (*osutil.MountProfile, error)
	loadDesiredProfile func() (*osutil.MountProfile, error)
	saveCurrentProfile func(*osutil.MountProfile) error
	assumptions        func() *update.Assumptions

	// The remaining functions are defined for consistency but are installed by
	// calling their mock helpers. They are not a part of the interface.
	mountProfileChanges    func(*osutil.MountProfile, *osutil.MountProfile) []*update.Change
	orderMountChanges      func([]*update.Change) []*update.Change
	prepareToPerformChange func(*update.Change, *update.Assumptions) ([]*update.Change, error)
	doPerformChange        func(*update.Change, *update.Assumptions) error
}

// MockRelatedFunctions mocks mount profile planning and Change.Perform for testing.
func (upCtx *testProfileUpdateContext) MockRelatedFunctions() (restore func()) {
	mountProfileChanges := func(*osutil.MountProfile, *osutil.MountProfile) []*update.Change { return nil }
	if upCtx.mountProfileChanges != nil {
		mountProfileChanges = upCtx.mountProfileChanges
	}
	orderMountChanges := func(changes []*update.Change) []*update.Change { return changes }
	if upCtx.orderMountChanges != nil {
		orderMountChanges = upCtx.orderMountChanges
	}
	restoreComparison := update.MockMountProfileChanges(mountProfileChanges)
	restoreOrdering := update.MockOrderMountChanges(orderMountChanges)

	prepareToPerformChange := func(*update.Change, *update.Assumptions) ([]*update.Change, error) { return nil, nil }
	if upCtx.prepareToPerformChange != nil {
		prepareToPerformChange = upCtx.prepareToPerformChange
	}
	doPerformChange := func(*update.Change, *update.Assumptions) error { return nil }
	if upCtx.doPerformChange != nil {
		doPerformChange = upCtx.doPerformChange
	}
	restorePerform := update.MockChangePerform(prepareToPerformChange, doPerformChange)

	return func() {
		restorePerform()
		restoreOrdering()
		restoreComparison()
	}
}

func (upCtx *testProfileUpdateContext) Lock() (unlock func(), err error) {
	if upCtx.lock != nil {
		return upCtx.lock()
	}
	return func() {}, nil
}

func (upCtx *testProfileUpdateContext) Freeze() (thaw func(), err error) {
	if upCtx.freeze != nil {
		return upCtx.freeze()
	}
	return func() {}, nil
}

func (upCtx *testProfileUpdateContext) Assumptions() *update.Assumptions {
	if upCtx.assumptions != nil {
		return upCtx.assumptions()
	}
	return &update.Assumptions{}
}

func (upCtx *testProfileUpdateContext) LoadCurrentProfile() (*osutil.MountProfile, error) {
	if upCtx.loadCurrentProfile != nil {
		return upCtx.loadCurrentProfile()
	}
	return &osutil.MountProfile{}, nil
}

func (upCtx *testProfileUpdateContext) LoadDesiredProfile() (*osutil.MountProfile, error) {
	if upCtx.loadDesiredProfile != nil {
		return upCtx.loadDesiredProfile()
	}
	return &osutil.MountProfile{}, nil
}

func (upCtx *testProfileUpdateContext) SaveCurrentProfile(profile *osutil.MountProfile) error {
	if upCtx.saveCurrentProfile != nil {
		return upCtx.saveCurrentProfile(profile)
	}
	return nil
}
