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
 */

package devicestate_test

import (
	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/overlord/devicestate"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/testutil"
)

type remodelTaskGraphSuite struct{}

var _ = Suite(&remodelTaskGraphSuite{})

// Model the graph returned by InstallComponents, including mounts before the
// shared profiles task and discards after shared kernel-module preparation.
func componentBatch(st *state.State, count int, kmods bool) ([]*state.TaskSet, []*state.Task, []*state.Task, *state.Task) {
	profiles := st.NewTask("setup-profiles", "shared profiles")
	profiles.Set("snap-setup", snapstate.SnapSetup{ComponentExclusiveOperation: true})
	shared := state.NewTaskSet(profiles)
	shared.MarkEdge(profiles, snapstate.SnapSetupEdge)
	var kmod *state.Task
	if kmods {
		kmod = st.NewTask("prepare-kernel-modules-components", "shared kernel modules")
		shared.AddTask(kmod)
	}
	var sets []*state.TaskSet
	var mounts, ends []*state.Task
	for i := 0; i < count; i++ {
		download := st.NewTask("download-component", "download")
		validate := st.NewTask("validate-component", "validate")
		validate.WaitFor(download)
		mount := st.NewTask("mount-component", "mount")
		mount.WaitFor(validate)
		profiles.WaitFor(mount)
		link := st.NewTask("link-component", "link")
		link.WaitFor(profiles)
		hook := st.NewTask("run-hook", "hook")
		hook.WaitFor(link)
		ts := state.NewTaskSet(download, validate, mount, link, hook)
		ts.MarkEdge(validate, snapstate.LastBeforeLocalModificationsEdge)
		end := hook
		if kmod != nil {
			kmod.WaitFor(hook)
			end = st.NewTask("discard-component", "discard")
			end.WaitFor(kmod)
			ts.AddTask(end)
		}
		sets = append(sets, ts)
		mounts = append(mounts, mount)
		ends = append(ends, end)
	}
	return append(sets, shared), mounts, ends, profiles
}

func (s *remodelTaskGraphSuite) TestRemodelComponentBatchOrdering(c *C) {
	for _, count := range []int{1, 2} {
		for _, kmods := range []bool{false, true} {
			st := state.New(nil)
			st.Lock()
			before, _, beforeEnd := snapRemodelTaskSet(st)
			batch, mounts, ends, profiles := componentBatch(st, count, kmods)
			after, afterInstall, _ := snapRemodelTaskSet(st)
			groups := []devicestate.RemodelTaskSetGroup{{before}, batch, {after}}
			lastDownload, firstInstall, err := devicestate.OrderRemodelDownloadsBeforeInstalls(groups)
			c.Assert(err, IsNil)
			c.Assert(firstInstall.Tasks(), HasLen, 1)
			c.Check(lastDownload, Equals, after.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge))
			// All component validations must be on the path to the final download,
			// even though their mounts can run in parallel.
			prevValidate := before.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
			for _, ts := range batch[:count] {
				c.Check(ts.Tasks()[0].WaitTasks(), testutil.DeepContains, prevValidate)
				prevValidate = ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
			}
			c.Check(after.Tasks()[0].WaitTasks(), testutil.DeepContains, prevValidate)
			c.Check(profiles.WaitTasks(), testutil.DeepContains, beforeEnd)
			for _, mount := range mounts {
				c.Check(mount.WaitTasks(), testutil.DeepContains, beforeEnd)
				c.Check(profiles.WaitTasks(), testutil.DeepContains, mount)
			}
			for _, end := range ends {
				c.Check(afterInstall.WaitTasks(), testutil.DeepContains, end)
			}
			shared := batch[len(batch)-1].Tasks()
			c.Check(afterInstall.WaitTasks(), testutil.DeepContains, shared[len(shared)-1])
			c.Check(firstInstall.Tasks()[0].WaitTasks(), testutil.DeepContains, lastDownload)
			// Insert recovery-system creation between preparation and installation.
			recovery := st.NewTask("create-recovery-system", "recovery")
			recovery.WaitFor(lastDownload)
			firstInstall.WaitFor(recovery)
			chg := st.NewChange("remodel", "remodel")
			chg.AddTask(recovery)
			for _, group := range groups {
				for _, ts := range group {
					chg.AddAll(ts)
				}
			}
			c.Check(chg.CheckTaskDependencies(), IsNil, Commentf("count=%d, kmods=%v", count, kmods))
			st.Unlock()
		}
	}
}

func snapRemodelTaskSet(st *state.State) (*state.TaskSet, *state.Task, *state.Task) {
	download := st.NewTask("download-snap", "download snap")
	validate := st.NewTask("validate-snap", "validate snap")
	validate.WaitFor(download)
	link := st.NewTask("link-snap", "link snap")
	link.WaitFor(validate)
	end := st.NewTask("start-snap-services", "start services")
	end.WaitFor(link)
	ts := state.NewTaskSet(download, validate, link, end)
	ts.MarkEdge(validate, snapstate.LastBeforeLocalModificationsEdge)
	return ts, link, end
}

func (s *remodelTaskGraphSuite) TestRemodelFirstComponentBatchWaitsForRecovery(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	batch, mounts, _, profiles := componentBatch(st, 2, true)
	lastDownload, firstInstall, err := devicestate.OrderRemodelDownloadsBeforeInstalls([]devicestate.RemodelTaskSetGroup{batch})
	c.Assert(err, IsNil)
	c.Check(firstInstall.Tasks(), DeepEquals, append(mounts, profiles))
	for _, task := range firstInstall.Tasks() {
		c.Check(task.WaitTasks(), testutil.DeepContains, lastDownload)
	}
	recovery := st.NewTask("create-recovery-system", "recovery")
	recovery.WaitFor(lastDownload)
	firstInstall.WaitFor(recovery)
	chg := st.NewChange("remodel", "remodel")
	chg.AddTask(recovery)
	for _, ts := range batch {
		chg.AddAll(ts)
	}
	for _, mount := range mounts {
		c.Check(mount.WaitTasks(), testutil.DeepContains, recovery)
	}
	c.Check(chg.CheckTaskDependencies(), IsNil)
}

func mountedComponentBranch(st *state.State, profiles *state.Task) *state.TaskSet {
	prepare := st.NewTask("prepare-component", "already mounted")
	profiles.WaitFor(prepare)
	link := st.NewTask("link-component", "link")
	link.WaitFor(profiles)
	ts := state.NewTaskSet(prepare, link)
	ts.MarkEdge(prepare, snapstate.LastBeforeLocalModificationsEdge)
	return ts
}

func (s *remodelTaskGraphSuite) TestRemodelMixedComponentBatchWaitsForRecovery(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	// The last preparation belongs to the already-mounted component. The
	// other component must not mount until that preparation and recovery finish.
	batch, mounts, _, profiles := componentBatch(st, 1, false)
	mounted := mountedComponentBranch(st, profiles)
	batch = []*state.TaskSet{batch[0], mounted, batch[1]}
	lastDownloadTask, firstInstallTasks, err := devicestate.OrderRemodelDownloadsBeforeInstalls([]devicestate.RemodelTaskSetGroup{batch})
	c.Assert(err, IsNil)
	prepare := mounted.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(lastDownloadTask, Equals, prepare)
	c.Check(prepare.WaitTasks(), testutil.DeepContains, batch[0].MaybeEdge(snapstate.LastBeforeLocalModificationsEdge))
	c.Check(mounts[0].WaitTasks(), testutil.DeepContains, prepare)
	c.Check(profiles.WaitTasks(), testutil.DeepContains, mounts[0])

	recovery := st.NewTask("create-recovery-system", "recovery")
	recovery.WaitFor(lastDownloadTask)
	firstInstallTasks.WaitFor(recovery)
	c.Check(mounts[0].WaitTasks(), testutil.DeepContains, recovery)
	c.Check(profiles.WaitTasks(), testutil.DeepContains, recovery)
	chg := st.NewChange("remodel", "remodel")
	chg.AddTask(recovery)
	for _, ts := range batch {
		chg.AddAll(ts)
	}
	c.Check(chg.CheckTaskDependencies(), IsNil)
}

func (s *remodelTaskGraphSuite) TestRemodelMountedComponentProfilesWaitForRecovery(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	profiles := st.NewTask("setup-profiles", "shared profiles")
	profiles.Set("snap-setup", snapstate.SnapSetup{ComponentExclusiveOperation: true})
	shared := state.NewTaskSet(profiles)
	shared.MarkEdge(profiles, snapstate.SnapSetupEdge)
	batch := []*state.TaskSet{mountedComponentBranch(st, profiles), mountedComponentBranch(st, profiles), shared}
	lastDownload, firstInstall, err := devicestate.OrderRemodelDownloadsBeforeInstalls([]devicestate.RemodelTaskSetGroup{batch})
	c.Assert(err, IsNil)
	recovery := st.NewTask("create-recovery-system", "recovery")
	recovery.WaitFor(lastDownload)
	firstInstall.WaitFor(recovery)
	c.Check(profiles.WaitTasks(), testutil.DeepContains, recovery)
	chg := st.NewChange("remodel", "remodel")
	chg.AddTask(recovery)
	for _, ts := range batch {
		chg.AddAll(ts)
	}
	c.Check(chg.CheckTaskDependencies(), IsNil)
}

func (s *remodelTaskGraphSuite) TestRemodelOrderingSkipsEmptyAndChannelSwitchGroups(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()
	switchTask := st.NewTask("switch-snap-channel", "switch channel")
	ts := state.NewTaskSet(switchTask)
	switchTask.Set("snap-setup", snapstate.SnapSetup{})
	ts.MarkEdge(switchTask, snapstate.SnapSetupEdge)
	lastDownload, firstInstall, err := devicestate.OrderRemodelDownloadsBeforeInstalls([]devicestate.RemodelTaskSetGroup{
		nil, {state.NewTaskSet()}, {ts},
	})
	c.Assert(err, IsNil)
	c.Check(lastDownload, IsNil)
	c.Check(firstInstall, IsNil)
	c.Check(switchTask.WaitTasks(), HasLen, 0)
}
