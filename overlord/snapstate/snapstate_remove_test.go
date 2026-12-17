// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2016-2020 Canonical Ltd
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

package snapstate_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"time"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/features"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/overlord/assertstate"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/backend"
	"github.com/snapcore/snapd/overlord/snapstate/sequence"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/testutil"
)

func (s *snapmgrTestSuite) TestRemoveTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	ts, err := snapstate.Remove(s.state, "foo", snap.R(0), nil)
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	verifyRemoveTasks(c, ts)
	t := findKindInTaskSet(ts, "auto-disconnect")
	c.Assert(t.Has("full-remove"), Equals, true)
}

func (s *snapmgrTestSuite) TestRemoveTasksAutoSnapshotDisabled(c *C) {
	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		return nil, snapstate.ErrNothingToDo
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	ts, err := snapstate.Remove(s.state, "foo", snap.R(0), nil)
	c.Assert(err, IsNil)

	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"stop-snap-services",
		"run-hook[remove]",
		"auto-disconnect",
		"remove-aliases",
		"unlink-snap",
		"remove-profiles",
		"clear-snap",
		"discard-snap",
	})
}

func (s *snapmgrTestSuite) TestRemoveTasksAutoSnapshotDisabledByPurgeFlag(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	ts, err := snapstate.Remove(s.state, "foo", snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)

	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"stop-snap-services",
		"run-hook[remove]",
		"auto-disconnect",
		"remove-aliases",
		"unlink-snap",
		"remove-profiles",
		"clear-snap",
		"discard-snap",
	})
}

func (s *snapmgrTestSuite) TestRemoveHookNotExecutedIfNotLastRevison(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
			{RealName: "foo", Revision: snap.R(12)},
		}),
		Current: snap.R(12),
	})

	ts, err := snapstate.Remove(s.state, "foo", snap.R(11), nil)
	c.Assert(err, IsNil)

	runHooks := tasksWithKind(ts, "run-hook")
	// no 'remove' hook task
	c.Assert(runHooks, HasLen, 0)
}

func (s *snapmgrTestSuite) TestRemoveConflict(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "some-snap", Revision: snap.R(11)}}),
		Current:  snap.R(11),
	})

	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	// need a change to make the tasks visible
	s.state.NewChange("remove", "...").AddAll(ts)

	_, err = snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, ErrorMatches, `snap "some-snap" has "remove" change in progress`)
}

func (s *snapmgrTestSuite) testRemoveDiskSpaceCheck(c *C, checkEnabled, automaticSnapshot bool) error {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	var automaticSnapshotCalled bool
	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		automaticSnapshotCalled = true
		if automaticSnapshot {
			t := s.state.NewTask("foo", "")
			ts = state.NewTaskSet(t)
			return ts, nil
		}
		// ErrNothingToDo is returned if automatic snapshots are disabled
		return nil, snapstate.ErrNothingToDo
	}

	tr := config.NewTransaction(s.state)
	if checkEnabled {
		tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation)
	}
	tr.Commit()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "some-snap", Revision: snap.R(11)}}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(automaticSnapshotCalled, Equals, true)
	return err
}

func (s *snapmgrTestSuite) TestRemoveDiskSpaceCheckDoesNothingWhenNoSnapshot(c *C) {
	checkEnabled := true
	snapshot := false
	err := s.testRemoveDiskSpaceCheck(c, checkEnabled, snapshot)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveDiskSpaceCheckDisabledWithoutReservation(c *C) {
	checkEnabled := false
	snapshot := true
	err := s.testRemoveDiskSpaceCheck(c, checkEnabled, snapshot)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveDiskSpaceForSnapshotError(c *C) {
	checkEnabled := true
	snapshot := true
	err := s.testRemoveDiskSpaceCheck(c, checkEnabled, snapshot)
	c.Assert(err, NotNil)

	diskSpaceErr := err.(*snapstate.InsufficientSpaceError)
	c.Assert(diskSpaceErr, ErrorMatches, `cannot create automatic snapshot when removing last revision of the snap: insufficient space.*`)
	c.Check(diskSpaceErr.Path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
	c.Check(diskSpaceErr.Snaps, DeepEquals, []naming.InstanceName{naming.NewInstanceName(naming.SnapName("some-snap"), "")})
	c.Check(diskSpaceErr.ChangeKind, Equals, "remove")
}

func (s *snapmgrTestSuite) TestRemoveDiskSpaceCheckSkippedIfReservationUnset(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	var snapshotSizeCalls int
	snapstate.EstimateSnapshotSize = func(st *state.State, instanceName string, users []string) (uint64, error) {
		snapshotSizeCalls++
		return 1, nil
	}

	var checkFreeSpaceCalls int
	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		checkFreeSpaceCalls++
		return nil
	})
	defer restore()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
	})

	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	c.Assert(ts, NotNil)
	c.Check(snapshotSizeCalls, Equals, 0)
	c.Check(checkFreeSpaceCalls, Equals, 0)
}

func (s *snapmgrTestSuite) TestRemoveRunThrough(c *C) {
	aux := backend.AuxStoreInfo{}    // doesn't matter for this test
	linkCtx := backend.LinkContext{} // doesn't matter for this test
	_, err := backend.InstallStoreMetadata("some-snap-id", aux, linkCtx)
	c.Check(err, IsNil)
	c.Check(backend.AuxStoreInfoFilename("some-snap-id"), testutil.FilePresent)
	si := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapDataDir, "some-snap"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/7"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap",
		},
		{
			op:   "discard-namespace",
			name: "some-snap",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap",
		},
		{
			op:   "remove-snap-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	for _, t := range tasks {
		if t.Kind() == "run-hook" {
			continue
		}
		if t.Kind() == "save-snapshot" {
			continue
		}
		snapsup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)

		var expSnapSetup *snapstate.SnapSetup
		switch t.Kind() {
		case "discard-conns":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
				},
			}
		case "clear-snap", "discard-snap":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					SnapID:   "some-snap-id",
					Revision: snap.R(7),
				},
				Type: snap.TypeApp,
			}
		default:
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					SnapID:   "some-snap-id",
					Revision: snap.R(7),
				},
				Type:      snap.TypeApp,
				PlugsOnly: true,
			}

		}

		c.Check(snapsup, DeepEquals, expSnapSetup, Commentf(t.Kind()))
	}

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
	c.Check(backend.AuxStoreInfoFilename("some-snap-id"), testutil.FileAbsent)

}

func (s *snapmgrTestSuite) TestParallelInstanceRemoveRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	// pretend we have both a regular snap and a parallel instance
	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:     si.Revision,
		SnapType:    "app",
		InstanceKey: "instance",
	})
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap_instance", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap_instance",
		},
		{
			op:             "unlink-snap",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			otherInstances: true,
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap_instance",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap_instance"),
		},
		{
			op:             "remove-snap-data-dir",
			name:           "some-snap_instance",
			path:           filepath.Join(dirs.SnapDataDir, "some-snap_instance"),
			otherInstances: true,
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap_instance",
		},
		{
			op:   "discard-namespace",
			name: "some-snap_instance",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap_instance",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap_instance",
		},
		{
			op:             "remove-snap-dir",
			name:           "some-snap_instance",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance"),
			otherInstances: true,
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	for _, t := range tasks {
		if t.Kind() == "run-hook" {
			continue
		}
		if t.Kind() == "save-snapshot" {
			continue
		}
		snapsup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)

		var expSnapSetup *snapstate.SnapSetup
		switch t.Kind() {
		case "discard-conns":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
				},
				InstanceKey: "instance",
			}
		case "clear-snap", "discard-snap":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					Revision: snap.R(7),
				},
				InstanceKey: "instance",
				Type:        snap.TypeApp,
			}
		default:
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					Revision: snap.R(7),
				},
				Type:        snap.TypeApp,
				PlugsOnly:   true,
				InstanceKey: "instance",
			}

		}

		c.Check(snapsup, DeepEquals, expSnapSetup, Commentf(t.Kind()))
	}

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	// the non-instance snap is still there
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestParallelInstanceRemoveRunThroughOtherInstances(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	// pretend we have both a regular snap and a parallel instance
	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:     si.Revision,
		SnapType:    "app",
		InstanceKey: "instance",
	})
	snapstate.Set(s.state, "some-snap_other", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:     si.Revision,
		SnapType:    "app",
		InstanceKey: "other",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap_instance", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap_instance",
		},
		{
			op:             "unlink-snap",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			otherInstances: true,
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap_instance",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap_instance"),
		},
		{
			op:             "remove-snap-data-dir",
			name:           "some-snap_instance",
			path:           filepath.Join(dirs.SnapDataDir, "some-snap_instance"),
			otherInstances: true,
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap_instance",
		},
		{
			op:   "discard-namespace",
			name: "some-snap_instance",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap_instance",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap_instance",
		},
		{
			op:             "remove-snap-dir",
			name:           "some-snap_instance",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance"),
			otherInstances: true,
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	// the other instance is still there
	err = snapstate.Get(s.state, "some-snap_other", &snapst)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveWithManyRevisionsRunThrough(c *C) {
	si3 := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(3),
	}

	si5 := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(5),
	}

	si7 := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si5, &si3, &si7}),
		Current:  si7.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "some-snap",
			revno: snap.R(3),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("some-snap", snap.R(3))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/3"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/3"),
			stype: "app",
		},
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "some-snap",
			revno: snap.R(5),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("some-snap", snap.R(5))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/5"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/5"),
			stype: "app",
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapDataDir, "some-snap"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/7"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap",
		},
		{
			op:   "discard-namespace",
			name: "some-snap",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap",
		},
		{
			op:   "remove-snap-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	revnos := []snap.Revision{{N: 3}, {N: 5}, {N: 7}}
	whichRevno := 0
	for _, t := range tasks {
		if t.Kind() == "run-hook" {
			continue
		}
		if t.Kind() == "save-snapshot" {
			continue
		}
		snapsup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)

		var expSnapSetup *snapstate.SnapSetup
		switch t.Kind() {
		case "discard-conns":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					SnapID:   "some-snap-id",
					RealName: "some-snap",
				},
			}
		case "clear-snap", "discard-snap":
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					SnapID:   "some-snap-id",
					RealName: "some-snap",
					Revision: revnos[whichRevno],
				},
				Type: snap.TypeApp,
			}
		default:
			expSnapSetup = &snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					SnapID:   "some-snap-id",
					RealName: "some-snap",
					Revision: snap.R(7),
				},
				Type:      snap.TypeApp,
				PlugsOnly: true,
			}

		}

		c.Check(snapsup, DeepEquals, expSnapSetup, Commentf(t.Kind()))

		if t.Kind() == "discard-snap" {
			whichRevno++
		}
	}

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
}

func (s *snapmgrTestSuite) TestRemoveOneRevisionRunThrough(c *C) {
	si3 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(3),
	}

	si5 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(5),
	}

	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si5, &si3, &si7}),
		Current:  si7.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(3), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "some-snap",
			revno: snap.R(3),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("some-snap", snap.R(3))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/3"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/3"),
			stype: "app",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	for _, t := range tasks {
		if t.Kind() == "save-snapshot" {
			continue
		}
		snapsup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)

		expSnapSetup := &snapstate.SnapSetup{
			SideInfo: &snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(3),
			},
			Type: snap.TypeApp,
		}

		c.Check(snapsup, DeepEquals, expSnapSetup, Commentf(t.Kind()))
	}

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Sequence.Revisions, HasLen, 2)
}

func (s *snapmgrTestSuite) TestRemoveOneRevisionDropsRevertStatus(c *C) {
	si3 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(3),
	}

	si5 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(5),
	}

	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si5, &si3, &si7}),
		Current:  si7.Revision,
		RevertStatus: map[int]snapstate.RevertStatus{
			3: snapstate.NotBlocked,
			5: snapstate.NotBlocked,
		},
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(3), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Sequence.Revisions, HasLen, 2)
	// revert status of revision 3 got dropped
	c.Check(snapst.RevertStatus, DeepEquals, map[int]snapstate.RevertStatus{
		5: snapstate.NotBlocked,
	})
}

func (s *snapmgrTestSuite) TestRemoveLastRevisionRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   false,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(2), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	t := findKindInTaskSet(ts, "auto-disconnect")
	c.Assert(t.Has("full-remove"), Equals, true)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapDataDir, "some-snap"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap",
		},
		{
			op:   "discard-namespace",
			name: "some-snap",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap",
		},
		{
			op:   "remove-snap-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	for _, t := range tasks {
		if t.Kind() == "run-hook" {
			continue
		}
		if t.Kind() == "save-snapshot" {
			continue
		}
		snapsup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)

		expSnapSetup := &snapstate.SnapSetup{
			SideInfo: &snap.SideInfo{
				RealName: "some-snap",
			},
		}
		if t.Kind() != "discard-conns" {
			expSnapSetup.SideInfo.Revision = snap.R(2)
			expSnapSetup.Type = snap.TypeApp
		}
		if t.Kind() == "auto-disconnect" {
			expSnapSetup.PlugsOnly = true
			expSnapSetup.Type = snap.TypeApp
		}

		c.Check(snapsup, DeepEquals, expSnapSetup, Commentf(t.Kind()))
	}

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
}

func (s *snapmgrTestSuite) TestRemoveLastActiveRevisionRunThrough(c *C) {
	// run through a removal of a last active revision of a snap where revision
	// is expliciltly provided in options, making it effectively the same as
	// regular removal of all revisions of the snap
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	// remove last active revision, is essentially like snap remove
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(2), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapDataDir, "some-snap"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "some-snap",
		},
		{
			op:   "discard-namespace",
			name: "some-snap",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "some-snap",
		},
		{
			op:   "remove-inhibit-lock",
			name: "some-snap",
		},
		{
			op:   "remove-snap-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(s.fakeBackend.ops), Equals, len(expected))
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify snapSetup info
	tasks := ts.Tasks()
	for _, t := range tasks {
		c.Logf("task kind: %v", t.Kind())
		if t.Kind() == "save-snapshot" || t.Kind() == "run-hook" {
			continue
		}

		_, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)
	}

	// verify that the snap was removed and no more snaps remain in the system
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
}

func (s *snapmgrTestSuite) TestRemoveCurrentRevisionOfSeveralRefused(c *C) {
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}
	si1 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si2, &si1}),
		Current:  si2.Revision,
		SnapType: "app",
	})

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(2), nil)
	c.Assert(err, NotNil)
	c.Check(err.Error(), Equals, `cannot remove active revision 2 of snap "some-snap" (revert first?)`)
}

func (s *snapmgrTestSuite) TestRemoveMissingRevisionRefused(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(1), nil)

	c.Check(err, ErrorMatches, `revision 1 of snap "some-snap" is not installed`)
}

func (s *snapmgrTestSuite) TestRemoveRefused(c *C) {
	si := snap.SideInfo{
		RealName: "brand-gadget",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "gadget",
	})

	_, err := snapstate.Remove(s.state, "brand-gadget", snap.R(0), nil)

	c.Check(err, ErrorMatches, `snap "brand-gadget" is not removable: snap is used by the model`)
}

func (s *snapmgrTestSuite) TestRemoveRefusedLastRevision(c *C) {
	si := snap.SideInfo{
		RealName: "brand-gadget",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Active:   false,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "gadget",
	})

	_, err := snapstate.Remove(s.state, "brand-gadget", snap.R(7), nil)

	c.Check(err, ErrorMatches, `snap "brand-gadget" is not removable: snap is used by the model`)
}

func (s *snapmgrTestSuite) TestRemoveConsultsSeedRefreshRemoveHookOnlyWhenEnabled(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	called := false
	restore := snapstate.MockCheckSeedRefreshRemove(func(*state.State, snapstate.SeedRefreshCandidate, snapstate.DeviceContext) error {
		called = true
		return errors.New("blocked by test hook")
	})
	defer restore()

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	c.Check(called, Equals, false)

	s.AddCleanup(features.MockFeaturesWIPEnvironment(features.SeedRefresh))

	_, err = snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, ErrorMatches, `snap "some-snap" is not removable: blocked by test hook`)
	c.Check(called, Equals, true)
}

func (s *snapmgrTestSuite) TestRemoveSpecificRevisionDoesNotConsultSeedRefreshRemoveHook(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}
	si1 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si2, &si1}),
		Current:  si2.Revision,
		SnapType: "app",
	})

	s.AddCleanup(features.MockFeaturesWIPEnvironment(features.SeedRefresh))

	called := false
	restore := snapstate.MockCheckSeedRefreshRemove(func(*state.State, snapstate.SeedRefreshCandidate, snapstate.DeviceContext) error {
		called = true
		return errors.New("blocked by test hook")
	})
	defer restore()

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(1), nil)
	c.Assert(err, IsNil)
	c.Check(called, Equals, false)
}

func (s *snapmgrTestSuite) TestRemoveDeletesConfigOnLastRevision(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	snapstate.Set(s.state, "another-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	tr := config.NewTransaction(s.state)
	tr.Set("some-snap", "foo", "bar")
	tr.Commit()

	// a config for some other snap to verify its not accidentally destroyed
	tr = config.NewTransaction(s.state)
	tr.Set("another-snap", "bar", "baz")
	tr.Commit()

	var res string
	tr = config.NewTransaction(s.state)
	c.Assert(tr.Get("some-snap", "foo", &res), IsNil)
	c.Assert(tr.Get("another-snap", "bar", &res), IsNil)

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	tr = config.NewTransaction(s.state)
	err = tr.Get("some-snap", "foo", &res)
	c.Assert(err, NotNil)
	c.Assert(err, ErrorMatches, `snap "some-snap" has no "foo" configuration option`)

	// and another snap has its config intact
	c.Assert(tr.Get("another-snap", "bar", &res), IsNil)
	c.Assert(res, Equals, "baz")
}

func (s *snapmgrTestSuite) TestRemoveDoesntDeleteConfigIfNotLastRevision(c *C) {
	si1 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(8),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2}),
		Current:  si2.Revision,
		SnapType: "app",
	})

	tr := config.NewTransaction(s.state)
	tr.Set("some-snap", "foo", "bar")
	tr.Commit()

	var res string
	tr = config.NewTransaction(s.state)
	c.Assert(tr.Get("some-snap", "foo", &res), IsNil)

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", si1.Revision, nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	tr = config.NewTransaction(s.state)
	c.Assert(tr.Get("some-snap", "foo", &res), IsNil)
	c.Assert(res, Equals, "bar")
}

func (s *snapmgrTestSuite) TestRemoveMany(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "one", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "one", SnapID: "one-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: string(snap.TypeApp),
	})
	snapstate.Set(s.state, "two", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "two", SnapID: "two-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: string(snap.TypeApp),
	})

	removed, tts, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"one", "two"}, nil)
	c.Assert(err, IsNil)
	c.Assert(tts, HasLen, 2)
	c.Check(removed, DeepEquals, []naming.InstanceName{"one", "two"})

	// snaps of app type will also have snapshots taken if the purge is not set
	c.Assert(s.state.TaskCount(), Equals, 9*2)
	for i, ts := range tts {
		c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
			"stop-snap-services",
			"run-hook[remove]",
			"auto-disconnect",
			"save-snapshot",
			"remove-aliases",
			"unlink-snap",
			"remove-profiles",
			"clear-snap",
			"discard-snap",
		})
		verifyStopReason(c, ts, "remove")
		// check that tasksets are in separate lanes
		for _, t := range ts.Tasks() {
			c.Assert(t.Lanes(), DeepEquals, []int{i + 1})
		}

	}
}

func (s *snapmgrTestSuite) testRemoveManyDiskSpaceCheck(c *C, checkEnabled, automaticSnapshot, freeSpaceCheckFail bool) error {
	s.state.Lock()
	defer s.state.Unlock()

	var checkFreeSpaceCall, snapshotSizeCall int

	// restored by TearDownTest
	snapstate.EstimateSnapshotSize = func(st *state.State, instanceName string, users []string) (uint64, error) {
		snapshotSizeCall++
		// expect two snapshot size estimations
		switch instanceName {
		case "one":
			return 10, nil
		case "two":
			return 20, nil
		default:
			c.Fatalf("unexpected snap: %s", instanceName)
		}
		return 1, nil
	}

	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, required uint64) error {
		checkFreeSpaceCall++
		// required size is the sum of snapshot sizes of test snaps
		c.Check(required, Equals, uint64(30)+snapstate.FallbackDiskSpaceReservation)
		if freeSpaceCheckFail {
			return &osutil.NotEnoughDiskSpaceError{}
		}
		return nil
	})
	defer restore()

	var automaticSnapshotCalled bool
	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		automaticSnapshotCalled = true
		if automaticSnapshot {
			t := s.state.NewTask("foo", "")
			ts = state.NewTaskSet(t)
			return ts, nil
		}
		// ErrNothingToDo is returned if automatic snapshots are disabled
		return nil, snapstate.ErrNothingToDo
	}

	tr := config.NewTransaction(s.state)
	if checkEnabled {
		tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation)
	}
	tr.Commit()

	snapstate.Set(s.state, "one", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "one", SnapID: "one-id", Revision: snap.R(1)},
		}),
		Current: snap.R(1),
	})
	snapstate.Set(s.state, "two", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "two", SnapID: "two-id", Revision: snap.R(1)},
		}),
		Current: snap.R(1),
	})

	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"one", "two"}, nil)
	if checkEnabled && automaticSnapshot {
		c.Check(snapshotSizeCall, Equals, 2)
		c.Check(checkFreeSpaceCall, Equals, 1)
	} else {
		c.Check(checkFreeSpaceCall, Equals, 0)
		c.Check(snapshotSizeCall, Equals, 0)
	}
	c.Check(automaticSnapshotCalled, Equals, true)

	return err
}

func (s *snapmgrTestSuite) TestRemoveManyDiskSpaceError(c *C) {
	checkEnabled := true
	automaticSnapshot := true
	freeSpaceCheckFail := true
	err := s.testRemoveManyDiskSpaceCheck(c, checkEnabled, automaticSnapshot, freeSpaceCheckFail)

	diskSpaceErr := err.(*snapstate.InsufficientSpaceError)
	c.Check(diskSpaceErr.Path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
	c.Check(diskSpaceErr.Snaps, DeepEquals, []naming.InstanceName{naming.NewInstanceName(naming.SnapName("one"), ""), naming.NewInstanceName(naming.SnapName("two"), "")})
	c.Check(diskSpaceErr.ChangeKind, Equals, "remove")
}

func (s *snapmgrTestSuite) TestRemoveConfigureDiskSpaceReservation(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	const freeDiskSpace = uint64(1500)
	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, required uint64) error {
		c.Check(path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
		requiredSizes = append(requiredSizes, required)
		if required > freeDiskSpace {
			return &osutil.NotEnoughDiskSpaceError{}
		}
		return nil
	})
	defer restore()

	snapstate.EstimateSnapshotSize = func(st *state.State, instanceName string, users []string) (uint64, error) {
		return 123, nil
	}

	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		t := s.state.NewTask("foo", "")
		return state.NewTaskSet(t), nil
	}

	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", "2000")
	tr.Commit()

	snapstate.Set(s.state, "one", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "one", SnapID: "one-id", Revision: snap.R(1)},
		}),
		Current: snap.R(1),
	})

	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"one"}, nil)
	c.Assert(err, FitsTypeOf, &snapstate.InsufficientSpaceError{})

	tr = config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", "1000")
	tr.Commit()

	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"one"}, nil)
	c.Assert(err, IsNil)
	c.Check(requiredSizes, DeepEquals, []uint64{2123, 1123})
}

func (s *snapmgrTestSuite) TestRemoveManyDiskSpaceCheckDisabledWithoutReservation(c *C) {
	checkEnabled := false
	automaticSnapshot := true
	freeSpaceCheckFail := true
	err := s.testRemoveManyDiskSpaceCheck(c, checkEnabled, automaticSnapshot, freeSpaceCheckFail)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveManyDiskSpaceSnapshotDisabled(c *C) {
	checkEnabled := true
	automaticSnapshot := false
	freeSpaceCheckFail := true
	err := s.testRemoveManyDiskSpaceCheck(c, checkEnabled, automaticSnapshot, freeSpaceCheckFail)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveManyDiskSpaceCheckPasses(c *C) {
	checkEnabled := true
	automaticSnapshot := true
	freeSpaceCheckFail := false
	err := s.testRemoveManyDiskSpaceCheck(c, checkEnabled, automaticSnapshot, freeSpaceCheckFail)
	c.Check(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveManyDiskSpaceReservationZeroChecksSnapshotSize(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	var snapshotSizeCall int
	snapstate.EstimateSnapshotSize = func(st *state.State, instanceName string, users []string) (uint64, error) {
		snapshotSizeCall++
		c.Check(instanceName, Equals, "one")
		return 123, nil
	}

	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, required uint64) error {
		c.Check(path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
		requiredSizes = append(requiredSizes, required)
		return nil
	})
	defer restore()

	var automaticSnapshotCalled bool
	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		automaticSnapshotCalled = true
		t := s.state.NewTask("foo", "")
		return state.NewTaskSet(t), nil
	}

	tr := config.NewTransaction(s.state)
	// snap set stores plain numbers in their parsed form, so a zero
	// reservation comes through as a number rather than a string
	tr.Set("core", "disk-reservation.size", 0)
	tr.Commit()

	snapstate.Set(s.state, "one", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "one", SnapID: "one-id", Revision: snap.R(1)},
		}),
		Current: snap.R(1),
	})

	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"one"}, nil)
	c.Assert(err, IsNil)
	c.Check(automaticSnapshotCalled, Equals, true)
	// 0B reservation means checks run with just the snapshot size, no buffer
	c.Check(snapshotSizeCall, Equals, 1)
	c.Check(requiredSizes, DeepEquals, []uint64{123})
}

type snapdBackend struct {
	fakeSnappyBackend
}

func (f *snapdBackend) RemoveSnapData(info *snap.Info, opts *dirs.SnapDirOptions) error {
	dir := snap.DataDir(info.SnapName().String(), info.Revision)
	if err := os.Remove(dir); err != nil {
		return fmt.Errorf("unexpected error: %v", err)
	}
	return f.fakeSnappyBackend.RemoveSnapData(info, nil)
}

func (f *snapdBackend) RemoveSnapCommonData(info *snap.Info, opts *dirs.SnapDirOptions) error {
	dir := snap.CommonDataDir(info.SnapName().String())
	if err := os.Remove(dir); err != nil {
		return fmt.Errorf("unexpected error: %v", err)
	}
	return f.fakeSnappyBackend.RemoveSnapCommonData(info, nil)
}

func (f *snapdBackend) RemoveSnapSaveData(info *snap.Info, dev snap.Device) error {
	dir := snap.CommonDataSaveDir(info.InstanceName().String())
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("unexpected error: %v", err)
	}
	return f.fakeSnappyBackend.RemoveSnapSaveData(info, dev)
}

func isUndone(c *C, tasks []*state.Task, kind string, numExpected int) {
	var count int
	for _, t := range tasks {
		if t.Kind() == kind {
			c.Assert(t.Status(), Equals, state.UndoneStatus)
			count++
		}
	}
	c.Assert(count, Equals, numExpected)
}

func injectError(c *C, chg *state.Change, beforeTaskKind string, snapRev snap.Revision) {
	var found bool
	for _, t := range chg.Tasks() {
		if t.Kind() != beforeTaskKind {
			continue
		}
		sup, err := snapstate.TaskSnapSetup(t)
		c.Assert(err, IsNil)
		if sup.Revision() != snapRev {
			continue
		}
		prev := t.WaitTasks()[0]
		terr := chg.State().NewTask("error-trigger", "provoking undo")
		t.WaitFor(terr)
		terr.WaitFor(prev)
		chg.AddTask(terr)
		found = true
		break
	}
	c.Assert(found, Equals, true)
}

func makeTestSnaps(c *C, st *state.State) {
	si1 := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(1),
	}

	si2 := snap.SideInfo{
		SnapID:   "some-snap-id",
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapstate.Set(st, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2}),
		Current:  si1.Revision,
		SnapType: "app",
	})

	c.Assert(os.MkdirAll(snap.DataDir("some-snap", si1.Revision), 0755), IsNil)
	c.Assert(os.MkdirAll(snap.DataDir("some-snap", si2.Revision), 0755), IsNil)
	c.Assert(os.MkdirAll(snap.CommonDataDir("some-snap"), 0755), IsNil)
	c.Assert(os.MkdirAll(snap.CommonDataSaveDir("some-snap"), 0755), IsNil)
}

func (s *snapmgrTestSuite) TestRemoveManyUndoRestoresCurrent(c *C) {
	b := &snapdBackend{}
	snapstate.SetSnapManagerBackend(s.snapmgr, b)
	AddForeignTaskHandlers(s.o.TaskRunner(), b)

	s.state.Lock()
	defer s.state.Unlock()
	makeTestSnaps(c, s.state)

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	// inject an error before clear-snap of revision 1 (current), after
	// discard-snap for revision 2, that means data and snap rev 1
	// are still present.
	injectError(c, chg, "clear-snap", snap.Revision{N: 1})

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	isUndone(c, chg.Tasks(), "unlink-snap", 1)

	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, "some-snap", &snapst), IsNil)
	c.Check(snapst.Active, Equals, true)
	c.Check(snapst.Current, Equals, snap.Revision{N: 1})
	c.Assert(snapst.Sequence.Revisions, HasLen, 1)
	c.Check(snapst.Sequence.Revisions[0].Snap.Revision, Equals, snap.Revision{N: 1})

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("some-snap", snap.R(2))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			stype: "app",
		},
		{
			op:    "remove-profiles:Undoing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:     "maybe-set-next-boot",
			isUndo: true,
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Check(len(b.ops), Equals, len(expected))
	c.Assert(b.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(b.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestRemoveManyUndoLeavesInactiveSnapAfterDataIsLost(c *C) {
	b := &snapdBackend{}
	snapstate.SetSnapManagerBackend(s.snapmgr, b)
	AddForeignTaskHandlers(s.o.TaskRunner(), b)

	s.state.Lock()
	defer s.state.Unlock()
	makeTestSnaps(c, s.state)

	chg := s.state.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	// inject an error after removing data of both revisions (which includes
	// current rev 1), before discarding the snap completely.
	injectError(c, chg, "discard-snap", snap.Revision{N: 1})

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	isUndone(c, chg.Tasks(), "unlink-snap", 1)

	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, "some-snap", &snapst), IsNil)

	// revision 1 is still present but not active, since the error happened
	// after its data was removed.
	c.Check(snapst.Active, Equals, false)
	c.Check(snapst.Current, Equals, snap.Revision{N: 1})
	c.Assert(snapst.Sequence.Revisions, HasLen, 1)
	c.Check(snapst.Sequence.Revisions[0].Snap.Revision, Equals, snap.Revision{N: 1})

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("some-snap", snap.R(2))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			stype: "app",
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "some-snap",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "some-snap"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "some-snap",
			path: filepath.Join(dirs.SnapDataDir, "some-snap"),
		},
		{
			op:    "remove-profiles:Undoing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op: "update-aliases",
		},
	}

	// start with an easier-to-read error if this fails:
	c.Check(len(b.ops), Equals, len(expected))
	c.Assert(b.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(b.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestRemovePrunesRefreshGatingDataOnLastRevision(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	s.AddCleanup(mockGateAutoRefreshFeature(c, st))

	for _, sn := range []naming.InstanceName{"some-snap", "another-snap", "foo-snap"} {
		si := snap.SideInfo{
			RealName: sn.SnapName().String(),
			Revision: snap.R(7),
		}

		t := time.Now()
		snapstate.Set(s.state, sn, &snapstate.SnapState{
			Active:          true,
			Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
			Current:         si.Revision,
			SnapType:        "app",
			LastRefreshTime: &t,
		})
	}

	rc := map[string]*snapstate.RefreshCandidate{
		"some-snap": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					Revision: snap.R(7),
				},
			},
		},
		"foo-snap": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "foo-snap",
					Revision: snap.R(7),
				},
			},
		},
	}
	st.Set("refresh-candidates", rc)

	_, err := snapstate.HoldRefresh(st, snapstate.HoldAutoRefresh, "some-snap", 0, "foo-snap")
	c.Assert(err, IsNil)
	_, err = snapstate.HoldRefresh(st, snapstate.HoldAutoRefresh, "another-snap", 0, "some-snap")
	c.Assert(err, IsNil)

	held, err := snapstate.HeldSnaps(st, snapstate.HoldAutoRefresh)
	c.Assert(err, IsNil)
	c.Check(held, DeepEquals, map[string][]string{
		"foo-snap":  {"some-snap"},
		"some-snap": {"another-snap"},
	})

	chg := st.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(st, "some-snap", snap.R(0), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(st, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	// held snaps were updated
	held, err = snapstate.HeldSnaps(st, snapstate.HoldAutoRefresh)
	c.Assert(err, IsNil)
	c.Check(held, HasLen, 0)

	// refresh-candidates were updated
	var candidates map[string]*snapstate.RefreshCandidate
	c.Assert(st.Get("refresh-candidates", &candidates), IsNil)
	c.Assert(candidates, HasLen, 1)
	c.Check(candidates["foo-snap"], NotNil)
}

func (s *snapmgrTestSuite) TestRemoveKeepsGatingDataIfNotLastRevision(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()
	s.AddCleanup(mockGateAutoRefreshFeature(c, st))

	t := time.Now()
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
			{RealName: "some-snap", Revision: snap.R(12)},
		}),
		Current:         snap.R(11),
		SnapType:        "app",
		LastRefreshTime: &t,
	})

	rc := map[string]*snapstate.RefreshCandidate{
		"some-snap": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					Revision: snap.R(11),
				},
			}}}
	st.Set("refresh-candidates", rc)

	_, err := snapstate.HoldRefresh(st, snapstate.HoldAutoRefresh, "some-snap", 0, "some-snap")
	c.Assert(err, IsNil)

	held, err := snapstate.HeldSnaps(st, snapstate.HoldAutoRefresh)
	c.Assert(err, IsNil)
	c.Check(held, DeepEquals, map[string][]string{"some-snap": {"some-snap"}})

	chg := st.NewChange("remove", "remove a snap")
	ts, err := snapstate.Remove(st, "some-snap", snap.R(12), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify snap in the system state
	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(st, "some-snap", &snapst), IsNil)

	// held snaps are intact
	held, err = snapstate.HeldSnaps(st, snapstate.HoldAutoRefresh)
	c.Assert(err, IsNil)
	c.Check(held, DeepEquals, map[string][]string{"some-snap": {"some-snap"}})

	// refresh-candidates are intact
	var candidates map[string]*snapstate.RefreshCandidate
	c.Assert(st.Get("refresh-candidates", &candidates), IsNil)
	c.Assert(candidates, HasLen, 1)
	c.Check(candidates["some-snap"], NotNil)
}

func (s *validationSetsSuite) removeSnapReferencedByValidationSet(c *C, presence string) error {
	restore := snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		vs := snapasserts.NewValidationSets()
		someSnap := map[string]any{
			"id":       "yOqKhntON3vR7kwEbVPsILm7bUViPDzx",
			"name":     "some-snap",
			"presence": presence,
		}
		vsa1 := s.mockValidationSetAssert(c, "bar", "1", someSnap)
		vs.Add(vsa1.(*asserts.ValidationSet))
		return vs, nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	tr := assertstate.ValidationSetTracking{
		AccountID: "foo",
		Name:      "bar",
		Mode:      assertstate.Enforce,
		Current:   1,
	}
	assertstate.UpdateValidationSet(s.state, &tr)

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	return err
}

func (s *validationSetsSuite) TestRemoveSnapRequiredByValidationSetRefused(c *C) {
	err := s.removeSnapReferencedByValidationSet(c, "required")
	c.Check(err, ErrorMatches, `snap "some-snap" is not removable: snap "some-snap" is required by validation sets: 16/foo/bar/1`)
}

func (s *validationSetsSuite) TestRemoveOptionalSnapOK(c *C) {
	err := s.removeSnapReferencedByValidationSet(c, "optional")
	c.Assert(err, IsNil)
}

func (s *validationSetsSuite) TestRemoveInvalidSnapOK(c *C) {
	// this case is artificial, since we should never be in a situation where
	// a snap is installed while its presence is invalid.
	err := s.removeSnapReferencedByValidationSet(c, "invalid")
	c.Assert(err, IsNil)
}

func (s *validationSetsSuite) TestRemoveSnapRequiredByValidationSetAtSpecificRevisionRefused(c *C) {
	restore := snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		vs := snapasserts.NewValidationSets()
		someSnap := map[string]any{
			"id":       "yOqKhntON3vR7kwEbVPsILm7bUViPDzx",
			"name":     "some-snap",
			"presence": "required",
			"revision": "2",
		}
		vsa1 := s.mockValidationSetAssert(c, "bar", "1", someSnap)
		vs.Add(vsa1.(*asserts.ValidationSet))
		return vs, nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	si1 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}
	si3 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(3),
	}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2, &si3}),
		Current:  si1.Revision,
		SnapType: "app",
	})

	tr := assertstate.ValidationSetTracking{
		AccountID: "foo",
		Name:      "bar",
		Mode:      assertstate.Enforce,
		Current:   1,
	}
	assertstate.UpdateValidationSet(s.state, &tr)

	_, err := snapstate.Remove(s.state, "some-snap", snap.R(0), nil)
	c.Assert(err, ErrorMatches, `snap "some-snap" is not removable: snap "some-snap" at revision 2 is required by validation sets: 16/foo/bar/1`)

	// it's ok to remove an unused revision
	_, err = snapstate.Remove(s.state, "some-snap", snap.R(3), nil)
	c.Assert(err, IsNil)
}

func (s *validationSetsSuite) TestRemoveSnapRequiredByValidationSetAtSpecificRevisionNotActive(c *C) {
	restore := snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		vs := snapasserts.NewValidationSets()
		someSnap := map[string]any{
			"id":       "yOqKhntON3vR7kwEbVPsILm7bUViPDzx",
			"name":     "some-snap",
			"presence": "required",
			"revision": "2",
		}
		vsa1 := s.mockValidationSetAssert(c, "bar", "1", someSnap)
		vs.Add(vsa1.(*asserts.ValidationSet))
		return vs, nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	si1 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	// rev 1 is active
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2}),
		Current:  si1.Revision,
		SnapType: "app",
	})

	tr := assertstate.ValidationSetTracking{
		AccountID: "foo",
		Name:      "bar",
		Mode:      assertstate.Enforce,
		Current:   1,
	}
	assertstate.UpdateValidationSet(s.state, &tr)

	// remove inactive revision 2 fails as it is required
	// XXX: is this a viable scenario? the required revision isn't the active one?
	_, err := snapstate.Remove(s.state, "some-snap", snap.R(2), nil)
	c.Assert(err, ErrorMatches, `snap "some-snap" is not removable: snap "some-snap" at revision 2 is required by validation sets: 16/foo/bar/1`)
}

func (s *snapmgrTestSuite) TestRemoveFailsWithInvalidSnapName(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	removed, ts, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "rev=", "123"}, nil)
	c.Check(removed, HasLen, 0)
	c.Check(ts, HasLen, 0)
	c.Check(err.Error(), Equals, "cannot remove invalid snap names: rev=, 123")
}

func (s *snapmgrTestSuite) TestRemoveSucceedsWithInstanceName(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	removed, ts, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "ab_c"}, nil)
	c.Check(removed, NotNil)
	c.Check(ts, NotNil)
	c.Check(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemoveDeduplicatesSnapNames(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: "some-snap",
			SnapID:   "some-snap-id",
			Revision: snap.R(1),
		}}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: string(snap.TypeApp),
	})

	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: "some-other-snap",
			SnapID:   "some-other-snap-id",
			Revision: snap.R(1),
		}}),
		Current:  snap.R(1),
		Active:   true,
		SnapType: string(snap.TypeApp),
	})

	removed, ts, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "some-other-snap", "some-snap", "some-other-snap"}, nil)
	c.Assert(err, IsNil)
	c.Check(removed, testutil.DeepUnsortedMatches, []naming.InstanceName{"some-snap", "some-other-snap"})
	c.Check(ts, HasLen, 2)
}

func (s *snapmgrTestSuite) TestRemoveAppGadgetAndBase(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(1)}
	snaptest.MockSnap(c, "name: some-snap\nversion: 1.0\ntype: app\nbase: some-base", si)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: string(snap.TypeApp),
		Base:     "some-base",
	})

	si2 := &snap.SideInfo{RealName: "some-gadget", Revision: snap.R(1)}
	snaptest.MockSnap(c, "name: some-gadget\nversion: 1.0\ntype: gadget\nbase: some-base", si2)
	snapstate.Set(s.state, "some-gadget", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si2}),
		Current:  si2.Revision,
		SnapType: string(snap.TypeGadget),
		Base:     "some-base",
	})

	si3 := &snap.SideInfo{RealName: "some-base", Revision: snap.R(1)}
	snaptest.MockSnapCurrent(c, "name: some-base\nversion: 1.0\ntype: base\n", si3)
	snapstate.Set(s.state, "some-base", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si3}),
		Current:  si3.Revision,
		SnapType: string(snap.TypeBase),
	})

	// removing the base should only succeed when both some-snap and some-gadget
	// are also removed
	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base"}, nil)
	c.Check(err, ErrorMatches, "snap \"some-base\" is not removable: snap is being used by snaps some-gadget and some-snap.")

	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base", "some-snap"}, nil)
	c.Check(err, ErrorMatches, "snap \"some-base\" is not removable: snap is being used by snap some-gadget.")

	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base", "some-gadget"}, nil)
	c.Check(err, ErrorMatches, "snap \"some-base\" is not removable: snap is being used by snap some-snap.")

	removed, tss, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base", "some-snap", "some-gadget"}, nil)
	c.Check(err, IsNil)

	c.Check(removed, testutil.DeepUnsortedMatches, []naming.InstanceName{"some-snap", "some-base", "some-gadget"})
	c.Check(tss, HasLen, 3)

	// check that the tasks for the bases depend on the tasks for the app and gadget
	baseFirstTask := tss[0].Tasks()[0]
	gadgetLastTask := tss[1].Tasks()[len(tss[1].Tasks())-1]
	appLastTask := tss[2].Tasks()[len(tss[2].Tasks())-1]
	c.Check(baseFirstTask.WaitTasks(), testutil.Contains, appLastTask)
	c.Check(baseFirstTask.WaitTasks(), testutil.Contains, gadgetLastTask)
}

func (s *snapmgrTestSuite) TestRemoveAppAndCore16(c *C) {
	s.AddCleanup(snapstatetest.MockDeviceModel(ModelWithBase("core20")))
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(1)}
	snaptest.MockSnap(c, "name: some-snap\nversion: 1.0\ntype: app\nbase: core16", si)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: string(snap.TypeApp),
		Base:     "core16",
	})

	si2 := &snap.SideInfo{RealName: "core", Revision: snap.R(1)}
	snaptest.MockSnapCurrent(c, "name: core\nversion: 1.0\ntype: base\n", si2)
	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si2}),
		Current:  si2.Revision,
		SnapType: string(snap.TypeOS),
	})

	// some-app should fall back to using core as base
	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"core"}, nil)
	c.Check(err, ErrorMatches, "snap \"core\" is not removable: snap is being used by snap some-snap.")

	// removing core should succeed when removing some-app as well
	removed, tss, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"core", "some-snap"}, nil)
	c.Check(err, IsNil)
	c.Check(removed, testutil.DeepUnsortedMatches, []naming.InstanceName{"some-snap", "core"})
	// check that the tasks for the bases depend on the tasks for the app
	baseFirstTask := tss[0].Tasks()[0]
	appLastTask := tss[1].Tasks()[len(tss[1].Tasks())-1]
	c.Check(baseFirstTask.WaitTasks(), testutil.Contains, appLastTask)

	si3 := &snap.SideInfo{RealName: "core16", Revision: snap.R(1)}
	snaptest.MockSnapCurrent(c, "name: core16\nversion: 1.0\ntype: base\n", si3)
	snapstate.Set(s.state, "core16", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si3}),
		Current:  si3.Revision,
		SnapType: string(snap.TypeBase),
	})

	// some-app should not fall back to using core as base since core16 is installed
	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"core16"}, nil)
	c.Check(err, ErrorMatches, "snap \"core16\" is not removable: snap is being used by snap some-snap.")

	// removing core16 should succeed when removing some-app as well
	removed, tss, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"core16", "some-snap"}, nil)
	c.Check(err, IsNil)
	c.Check(removed, testutil.DeepUnsortedMatches, []naming.InstanceName{"some-snap", "core16"})
	// check that the tasks for the bases depend on the tasks for the app
	baseFirstTask = tss[0].Tasks()[0]
	appLastTask = tss[1].Tasks()[len(tss[1].Tasks())-1]
	c.Check(baseFirstTask.WaitTasks(), testutil.Contains, appLastTask)
}

func (s *snapmgrTestSuite) TestRemoveManyAppRevisionsWithDifferentBases(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// set up different revisions of some-snap to have different bases
	siRev1 := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(1)}
	snaptest.MockSnap(c, "name: some-snap\nversion: 1.0\ntype: app\nbase: some-base", siRev1)
	siRev2 := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(2)}
	snaptest.MockSnap(c, "name: some-snap\nversion: 1.0\ntype: app\nbase: core16", siRev2)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{siRev1, siRev2}),
		Current:  siRev1.Revision,
		SnapType: string(snap.TypeApp),
		Base:     "some-base",
	})

	si2 := &snap.SideInfo{RealName: "core16", Revision: snap.R(1)}
	snaptest.MockSnapCurrent(c, "name: core16\nversion: 1.0\ntype: base\n", si2)
	snapstate.Set(s.state, "core16", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si2}),
		Current:  si2.Revision,
		SnapType: string(snap.TypeBase),
	})

	si3 := &snap.SideInfo{RealName: "some-base", Revision: snap.R(1)}
	snaptest.MockSnapCurrent(c, "name: some-base\nversion: 1.0\ntype: base\n", si3)
	snapstate.Set(s.state, "some-base", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si3}),
		Current:  si3.Revision,
		SnapType: string(snap.TypeBase),
	})

	// removing both core16 and some-base should fail since they are used
	// by some-snap
	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"core16"}, nil)
	c.Check(err, ErrorMatches, "snap \"core16\" is not removable: snap is being used by snap some-snap.")

	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base"}, nil)
	c.Check(err, ErrorMatches, "snap \"some-base\" is not removable: snap is being used by snap some-snap.")

	removed, tss, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-base", "core16", "some-snap"}, nil)
	c.Check(err, IsNil)
	c.Check(removed, testutil.DeepUnsortedMatches, []naming.InstanceName{"some-base", "core16", "some-snap"})
	c.Check(tss, HasLen, 3)

	base1FirstTask := tss[0].Tasks()[0]
	base2FirstTask := tss[1].Tasks()[0]
	appLastTask := tss[2].Tasks()[len(tss[2].Tasks())-1]
	c.Check(base1FirstTask.WaitTasks(), testutil.Contains, appLastTask)
	c.Check(base2FirstTask.WaitTasks(), testutil.Contains, appLastTask)
}

func (s *snapmgrTestSuite) TestRemoveManyWithPurge(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
		Active:   true,
	})

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", SnapID: "foo-id", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
		Active:   true,
	})

	removed, tss, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "foo"}, &snapstate.RemoveFlags{Purge: true})
	c.Check(removed, DeepEquals, []naming.InstanceName{"some-snap", "foo"})
	c.Check(tss, NotNil)
	c.Check(err, IsNil)

	// tasks to take snapshot aren't generated
	for _, ts := range tss {
		c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
			"stop-snap-services",
			"run-hook[remove]",
			"auto-disconnect",
			"remove-aliases",
			"unlink-snap",
			"remove-profiles",
			"clear-snap",
			"discard-snap",
		})
	}
}

func (s *snapmgrTestSuite) TestRemoveWithCompsTasks(c *C) {
	const snapName = "snap1"
	const comp1name = "comp1"
	const comp2name = "comp2"

	cref1 := naming.NewComponentRef(snapName, comp1name)
	cref2 := naming.NewComponentRef(snapName, comp2name)

	s.AddCleanup(snapstate.MockReadComponentInfo(func(compMntDir string,
		snapInfo *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		switch csi.Component.ComponentName {
		case comp1name:
			return &snap.ComponentInfo{
				Component:         cref1,
				Type:              snap.StandardComponent,
				ComponentSideInfo: *csi,
			}, nil
		case comp2name:
			return &snap.ComponentInfo{
				Component:         cref2,
				Type:              snap.StandardComponent,
				ComponentSideInfo: *csi,
			}, nil
		}
		return nil, errors.New("unexpected component")
	}))

	s.AddCleanup(snapstate.MockSnapReadInfo(func(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		info := &snap.Info{
			SuggestedName: name.SnapName().String(),
			SideInfo:      *si,
			SnapType:      snap.TypeApp,
			Components: map[string]*snap.Component{
				comp1name: {Name: comp1name, Type: snap.StandardComponent},
				comp2name: {Name: comp2name, Type: snap.StandardComponent},
			},
		}
		info.Apps = map[string]*snap.AppInfo{
			"app": {Snap: info, Name: "app"},
		}
		return info, nil
	}))

	s.state.Lock()
	defer s.state.Unlock()

	siRev1 := &snap.SideInfo{RealName: snapName, Revision: snap.R(1)}
	siRev2 := &snap.SideInfo{RealName: snapName, Revision: snap.R(2)}
	comp1si := snap.NewComponentSideInfo(cref1, snap.R(11))
	comp11si := snap.NewComponentSideInfo(cref1, snap.R(111))
	comp2si := snap.NewComponentSideInfo(cref2, snap.R(22))
	comp22si := snap.NewComponentSideInfo(cref2, snap.R(222))
	seq := snapstatetest.NewSequenceFromRevisionSideInfos(
		[]*sequence.RevisionSideState{
			sequence.NewRevisionSideState(siRev1,
				[]*sequence.ComponentState{
					sequence.NewComponentState(
						comp1si, snap.StandardComponent),
					sequence.NewComponentState(
						comp2si, snap.StandardComponent),
				}),
			sequence.NewRevisionSideState(siRev2,
				[]*sequence.ComponentState{
					sequence.NewComponentState(
						comp11si, snap.StandardComponent),
					sequence.NewComponentState(
						comp22si, snap.StandardComponent),
				}),
		})
	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active:   true,
		Sequence: seq,
		Current:  snap.R(1),
		SnapType: "app",
	})

	ts, err := snapstate.Remove(s.state, snapName, snap.R(0), nil)
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"stop-snap-services",
		"run-hook[remove]", // component remove hook
		"run-hook[remove]", // component remove hook
		"run-hook[remove]", // snap remove hook
		"auto-disconnect",
		"save-snapshot",
		"remove-aliases",
		"unlink-snap",
		"remove-profiles",
		"clear-snap",
		"unlink-component",
		"discard-component",
		"unlink-component",
		"discard-component",
		"discard-snap",
		"clear-snap",
		"unlink-component",
		"discard-component",
		"unlink-component",
		"discard-component",
		"discard-snap",
	})
	verifyStopReason(c, ts, "remove")

	// Run the created tasks
	chg := s.state.NewChange("remove", "remove a snap")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "auto-disconnect:Doing",
			name:  "snap1",
			revno: snap.R(1),
		},
		{
			op:   "remove-snap-aliases",
			name: "snap1",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "snap1/1"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "snap1",
			revno: snap.R(1),
		},
		{
			op:    "list-non-snapctl-mounts-rev",
			name:  "snap1",
			revno: snap.R(2),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "snap1",
			origin: "mount-control",
			dirs:   []string{snap.DataDir("snap1", snap.R(2))},
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "snap1/2"),
		},
		{
			op:   "unlink-component",
			path: filepath.Join(dirs.SnapMountDir, "snap1/components/mnt/comp1/111"),
		},
		{
			op:                "undo-setup-component",
			containerName:     "snap1+comp1",
			containerFileName: "snap1+comp1_111.comp",
		},
		{
			op:                "remove-component-dir",
			containerName:     "snap1+comp1",
			containerFileName: "snap1+comp1_111.comp",
		},
		{
			op:   "unlink-component",
			path: filepath.Join(dirs.SnapMountDir, "snap1/components/mnt/comp2/222"),
		},
		{
			op:                "undo-setup-component",
			containerName:     "snap1+comp2",
			containerFileName: "snap1+comp2_222.comp",
		},
		{
			op:                "remove-component-dir",
			containerName:     "snap1+comp2",
			containerFileName: "snap1+comp2_222.comp",
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "snap1/2"),
			stype: "app",
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "snap1",
			revno: snap.R(1),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "snap1",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "snap1/1"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "snap1/1"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "snap1"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "snap1",
			path: filepath.Join(dirs.SnapDataDir, "snap1"),
		},
		{
			op:   "unlink-component",
			path: filepath.Join(dirs.SnapMountDir, "snap1/components/mnt/comp1/11"),
		},
		{
			op:                "undo-setup-component",
			containerName:     "snap1+comp1",
			containerFileName: "snap1+comp1_11.comp",
		},
		{
			containerName:     "snap1+comp1",
			containerFileName: "snap1+comp1_11.comp",
			op:                "remove-component-dir",
		},
		{
			op:   "unlink-component",
			path: filepath.Join(dirs.SnapMountDir, "snap1/components/mnt/comp2/22"),
		},
		{
			op:                "undo-setup-component",
			containerName:     "snap1+comp2",
			containerFileName: "snap1+comp2_22.comp",
		},
		{
			op:                "remove-component-dir",
			containerName:     "snap1+comp2",
			containerFileName: "snap1+comp2_22.comp",
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "snap1/1"),
			stype: "app",
		},
		{
			op:   "remove-snap-mount-units",
			name: "snap1",
		},
		{
			op:   "discard-namespace",
			name: "snap1",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "snap1",
		},
		{
			op:   "remove-inhibit-lock",
			name: "snap1",
		},
		{
			op:   "remove-snap-dir",
			name: "snap1",
			path: filepath.Join(dirs.SnapMountDir, "snap1"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(len(s.fakeBackend.ops), Equals, len(expected))
	c.Check(s.fakeBackend.ops[0:7], DeepEquals, expected[0:7])
	c.Check(s.fakeBackend.ops[13:20], DeepEquals, expected[13:20])
	c.Check(s.fakeBackend.ops[26:], DeepEquals, expected[26:])
	// Check component tasks, that can run in parallel so the order is not
	// deterministic, but still needs to follow an order per component.
	checkComps := func(ops, exp1, exp2 fakeOps) {
		var op1idx, op2idx int
		for _, op := range ops {
			switch {
			case op1idx < 3 && reflect.DeepEqual(exp1[op1idx], op):
				op1idx++
			case op2idx < 3 && reflect.DeepEqual(exp2[op2idx], op):
				op2idx++
			default:
				c.Error("expected op not found", op)
			}
		}
	}
	checkComps(s.fakeBackend.ops[7:13], expected[7:10], expected[10:13])
	checkComps(s.fakeBackend.ops[20:26], expected[20:23], expected[23:26])
}

// TestRemoveWithCompsMissingComponentData checks that removing a snap whose
// component data has already been discarded does not fail: the component is
// recorded in the state, but its mount directory and component.yaml are gone.
// This is the state an interrupted "snap remove" of a snap with a component
// leaves behind (LP: #2191707).
func (s *snapmgrTestSuite) TestRemoveWithCompsMissingComponentData(c *C) {
	const snapName = "snap1"
	const comp1name = "comp1"

	cref1 := naming.NewComponentRef(snapName, comp1name)

	s.AddCleanup(snapstate.MockReadComponentInfo(func(compMntDir string,
		snapInfo *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		return nil, &fs.PathError{
			Op:   "open",
			Path: filepath.Join(compMntDir, "meta", "component.yaml"),
			Err:  fs.ErrNotExist,
		}
	}))

	s.AddCleanup(snapstate.MockSnapReadInfo(func(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		info := &snap.Info{
			SuggestedName: name.SnapName().String(),
			SideInfo:      *si,
			SnapType:      snap.TypeApp,
			Components: map[string]*snap.Component{
				comp1name: {Name: comp1name, Type: snap.StandardComponent},
			},
		}
		info.Apps = map[string]*snap.AppInfo{
			"app": {Snap: info, Name: "app"},
		}
		return info, nil
	}))

	s.state.Lock()
	defer s.state.Unlock()

	siRev1 := &snap.SideInfo{RealName: snapName, Revision: snap.R(1)}
	comp1si := snap.NewComponentSideInfo(cref1, snap.R(11))
	seq := snapstatetest.NewSequenceFromRevisionSideInfos(
		[]*sequence.RevisionSideState{
			sequence.NewRevisionSideState(siRev1,
				[]*sequence.ComponentState{
					sequence.NewComponentState(comp1si, snap.StandardComponent),
				}),
		})
	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active:   false,
		Sequence: seq,
		Current:  snap.R(1),
		SnapType: "app",
	})

	// No error at task creation, and no component tasks: there is nothing
	// left to unlink or discard for a component whose data is gone.
	ts, err := snapstate.Remove(s.state, snapName, snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"run-hook[remove]", // component remove hook
		"run-hook[remove]", // snap remove hook
		"auto-disconnect",
		"clear-snap",
		"discard-snap",
	})

	chg := s.state.NewChange("remove", "remove a snap")
	chg.AddAll(ts)

	s.settle(c)

	// Nothing of the removed revision is left in the state to inherit.
	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, snapName, &snapst), Equals, state.ErrNoState)

	seqFile := filepath.Join(dirs.SnapSeqDir, snapName+".json")
	c.Assert(seqFile, testutil.FileAbsent)
}

func (s *snapmgrTestSuite) TestRemoveParallelInstanceWithComps(c *C) {
	instanceName := naming.NewInstanceName("snap1", "key")
	snapName := instanceName.SnapName()
	const compName = "comp1"

	cref := naming.NewComponentRef(snapName, compName)

	s.AddCleanup(snapstate.MockReadComponentInfo(func(compMntDir string,
		snapInfo *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		return &snap.ComponentInfo{
			Component:         cref,
			Type:              snap.StandardComponent,
			ComponentSideInfo: *csi,
		}, nil
	}))

	s.AddCleanup(snapstate.MockSnapReadInfo(func(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		info := &snap.Info{
			SuggestedName: name.SnapName().String(),
			InstanceKey:   name.InstanceKey(),
			SideInfo:      *si,
			SnapType:      snap.TypeApp,
			Components: map[string]*snap.Component{
				compName: {Name: compName, Type: snap.StandardComponent},
			},
		}
		info.Apps = map[string]*snap.AppInfo{
			"app": {Snap: info, Name: "app"},
		}
		return info, nil
	}))

	s.state.Lock()
	defer s.state.Unlock()

	newSeq := func() sequence.SnapSequence {
		si := &snap.SideInfo{RealName: snapName.String(), Revision: snap.R(1)}
		csi := snap.NewComponentSideInfo(cref, snap.R(11))
		return snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(si, []*sequence.ComponentState{
					sequence.NewComponentState(csi, snap.StandardComponent),
				}),
			})
	}
	snapstate.Set(s.state, snapName.AsInstanceName(), &snapstate.SnapState{
		Active:   true,
		Sequence: newSeq(),
		Current:  snap.R(1),
		SnapType: "app",
	})
	snapstate.Set(s.state, instanceName, &snapstate.SnapState{
		Active:      true,
		Sequence:    newSeq(),
		Current:     snap.R(1),
		SnapType:    "app",
		InstanceKey: "key",
	})

	ts, err := snapstate.Remove(s.state, naming.InstanceName(instanceName.String()), snap.R(0), nil)
	c.Assert(err, IsNil)

	chg := s.state.NewChange("remove", "remove a snap")
	chg.AddAll(ts)

	s.settle(c)
	c.Assert(chg.Err(), IsNil)

	c.Check(s.fakeBackend.ops, testutil.DeepContains, fakeOp{
		op:   "unlink-component",
		path: filepath.Join(dirs.SnapMountDir, "snap1_key/components/mnt/comp1/11"),
	})
	c.Check(s.fakeBackend.ops, testutil.DeepContains, fakeOp{
		op:                "undo-setup-component",
		containerName:     "snap1_key+comp1",
		containerFileName: "snap1_key+comp1_11.comp",
	})
	c.Check(s.fakeBackend.ops, testutil.DeepContains, fakeOp{
		op:                "remove-component-dir",
		containerName:     "snap1_key+comp1",
		containerFileName: "snap1_key+comp1_11.comp",
	})
	for _, op := range s.fakeBackend.ops {
		c.Check(op.containerName, Not(Equals), "snap1+comp1")
		c.Check(op.path, Not(Equals), filepath.Join(dirs.SnapMountDir, "snap1/components/mnt/comp1/11"))
	}

	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, instanceName, &snapst), testutil.ErrorIs, state.ErrNoState)
	c.Assert(snapstate.Get(s.state, snapName.AsInstanceName(), &snapst), IsNil)
	c.Check(snapst.IsComponentInCurrentSeq(cref), Equals, true)
}

func (s *snapmgrTestSuite) TestRemoveWithTerminate(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	ts, err := snapstate.Remove(s.state, "foo", snap.R(0), &snapstate.RemoveFlags{Terminate: true})
	c.Assert(err, IsNil)

	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"stop-snap-services",
		"run-hook[remove]",
		"auto-disconnect",
		"kill-snap-apps",
		"save-snapshot",
		"remove-aliases",
		"unlink-snap",
		"remove-profiles",
		"clear-snap",
		"discard-snap",
	})
}

func (s *snapmgrTestSuite) TestRemoveWithTerminateAndRevisionSet(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(11)},
			{RealName: "foo", Revision: snap.R(10)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
	})

	_, err := snapstate.Remove(s.state, "foo", snap.R(10), &snapstate.RemoveFlags{Terminate: true})
	c.Assert(err, ErrorMatches, "cannot terminate running apps unless all revisions are removed")
}

func (s *snapmgrTestSuite) TestRemoveManyWithTerminate(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
		Active:   true,
	})

	snapstate.Set(s.state, "foo", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", SnapID: "foo-id", Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "app",
		Active:   true,
	})

	removed, tss, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "foo"}, &snapstate.RemoveFlags{Terminate: true})
	c.Check(removed, DeepEquals, []naming.InstanceName{"some-snap", "foo"})
	c.Check(tss, NotNil)
	c.Check(err, IsNil)

	// tasks to take snapshot aren't generated
	for _, ts := range tss {
		c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
			"stop-snap-services",
			"run-hook[remove]",
			"auto-disconnect",
			"kill-snap-apps",
			"save-snapshot",
			"remove-aliases",
			"unlink-snap",
			"remove-profiles",
			"clear-snap",
			"discard-snap",
		})
	}
}

func (s *snapmgrTestSuite) TestRemoveWithNFSSnapDirMustPurge(c *C) {
	restore := osutil.MockSnapDirsUnderNFSMounts(func() (bool, error) {
		return true, nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	for _, sn := range []naming.InstanceName{"some-snap", "foo"} {
		snapstate.Set(s.state, sn, &snapstate.SnapState{
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
				{RealName: sn.SnapName().String(), SnapID: sn.String() + "-id", Revision: snap.R(1)},
			}),
			Current:  snap.R(1),
			SnapType: "app",
			Active:   true,
		})
	}

	_, _, err := snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "foo"}, nil)
	c.Assert(err, ErrorMatches, "cannot snapshot user data directories in NFS mounts: use --purge to skip taking a snapshot")

	_, err = snapstate.Remove(s.state, "some-snap", snap.Revision{}, nil)
	c.Assert(err, ErrorMatches, "cannot snapshot user data directories in NFS mounts: use --purge to skip taking a snapshot")

	flags := &snapstate.RemoveFlags{Purge: true}
	_, err = snapstate.Remove(s.state, "some-snap", snap.Revision{}, flags)
	c.Assert(err, IsNil)

	_, _, err = snapstate.RemoveMany(s.state, []naming.InstanceName{"some-snap", "foo"}, flags)
	c.Assert(err, IsNil)

	warns, _ := s.state.PendingWarnings()
	c.Assert(warns, HasLen, 1)
	c.Assert(warns[0].String(), Equals, "May not be able to remove user data under NFS mounted snap directory")
}

func (s *snapmgrTestSuite) TestClearSnapDataRemovesMountControlMountsLastRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Last revision; removing it removes all mount-control mounts for the snap.
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)},
		}),
		Current:  snap.R(7),
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// doClearSnapData and doDiscardSnap both call RemoveContainerMountUnits when
	// removing the last revision.
	mountOps := s.fakeBackend.ops.Filter("remove-snap-mount-units")
	c.Assert(mountOps, HasLen, 2)
	// doClearSnapData: last revision → no path filter (nil dirs), origin="mount-control".
	c.Check(mountOps[0], DeepEquals, fakeOp{
		op:     "remove-snap-mount-units",
		name:   "some-snap",
		origin: "mount-control",
	})
	// doDiscardSnap: snap fully removed → no origin filter, no path filter.
	c.Check(mountOps[1], DeepEquals, fakeOp{
		op:   "remove-snap-mount-units",
		name: "some-snap",
	})
}

func (s *snapmgrTestSuite) TestClearSnapDataRemovesMountControlMountsSingleRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Two revisions present; removing only rev3 removes its revision-specific mounts.
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)},
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)},
		}),
		Current:  snap.R(7),
		SnapType: "app",
	})

	chg := s.state.NewChange("remove", "remove snap revision")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(3), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// doClearSnapData calls RemoveContainerMountUnits once for the removed revision;
	// doDiscardSnap skips it because other revisions remain.
	mountOps := s.fakeBackend.ops.Filter("remove-snap-mount-units")
	c.Assert(mountOps, HasLen, 1)
	// doClearSnapData: non-last revision → path filter to revision-specific data dir only.
	c.Check(mountOps[0], DeepEquals, fakeOp{
		op:     "remove-snap-mount-units",
		name:   "some-snap",
		origin: "mount-control",
		dirs:   []string{snap.DataDir("some-snap", snap.R(3))},
	})
}

func (s *snapmgrTestSuite) TestClearSnapDataAbortsWhenRemoveMountUnitsErrors(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)},
		}),
		Current:  snap.R(7),
		SnapType: "app",
	})

	s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
		if op.op == "remove-snap-mount-units" {
			return errors.New("mock remove-snap-mount-units error")
		}
		return nil
	}

	chg := s.state.NewChange("remove", "remove snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// The change must have failed because clear-snap propagated the error.
	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(chg.Err(), ErrorMatches, "(?s).*mock remove-snap-mount-units error.*")
}

func (s *snapmgrTestSuite) TestClearSnapDataAbortsWhenNonSnapctlMountsInNonLastRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)},
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)},
		}),
		Current:  snap.R(7),
		SnapType: "app",
	})

	s.fakeBackend.nonSnapctlMounts = []string{"/var/snap/some-snap/3/user-mount", "/var/snap/some-snap/3/sub/user-mount"}

	chg := s.state.NewChange("remove", "remove snap revision")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(3), nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(chg.Err(), ErrorMatches,
		"(?s).*cannot clear snap data due to unknown active mounts at:\\n"+
			"- /var/snap/some-snap/3/user-mount\\n"+
			"- /var/snap/some-snap/3/sub/user-mount\\n"+
			"unmount them and try again.*")
	// mount-control mount units must not have been removed.
	c.Check(s.fakeBackend.ops.Filter("remove-snap-mount-units"), HasLen, 0)
}

func (s *snapmgrTestSuite) TestClearSnapDataAbortsWhenNonSnapctlMountsInLastRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)},
		}),
		Current:  snap.R(3),
		SnapType: "app",
	})

	s.fakeBackend.nonSnapctlMounts = []string{"/var/snap/some-snap/3/user-mount", "/var/snap/some-snap/common/sub/user-mount"}

	chg := s.state.NewChange("remove", "remove snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(chg.Err(), ErrorMatches,
		"(?s).*cannot clear snap data due to unknown active mounts at:\\n"+
			"- /var/snap/some-snap/3/user-mount\\n"+
			"- /var/snap/some-snap/common/sub/user-mount\\n"+
			"unmount them and try again.*")
	// mount-control mount units must not have been removed.
	c.Check(s.fakeBackend.ops.Filter("remove-snap-mount-units"), HasLen, 0)
}

func (s *snapmgrTestSuite) TestClearSnapDataLogsWhenListNonSnapctlMountsErrors(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)},
		}),
		Current:  snap.R(7),
		SnapType: "app",
	})

	logbuf, restoreLogger := logger.MockLogger()
	defer restoreLogger()

	s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
		if op.op == "list-non-snapctl-mounts-all" {
			return errors.New("mock error")
		}
		return nil
	}

	chg := s.state.NewChange("remove", "remove snap")
	ts, err := snapstate.Remove(s.state, "some-snap", snap.R(0), &snapstate.RemoveFlags{Purge: true})
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// The listing error must not abort the task; removal proceeds normally.
	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Check(logbuf.String(), testutil.Contains,
		"cannot list mounts other than snapctl mounts: mock error")
}
