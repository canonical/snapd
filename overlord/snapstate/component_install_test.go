// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2023 Canonical Ltd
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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/client"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/sequence"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snapfile"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/store"
	"github.com/snapcore/snapd/testutil"
	. "gopkg.in/check.v1"
)

const (
	// Install from local file
	compOptIsLocal = 1 << iota
	// Component is being installed without matching assertions from the store
	compOptIsUnasserted
	// Component revision is already in snaps folder and mounted
	compOptRevisionPresent
	// Component revision is used by the currently active snap revision
	compOptIsActive
	// Component is of kernel-modules type
	compTypeIsKernMods
	// Current component is discarded at the end
	compCurrentIsDiscarded
	// Security profiles and kernel-module preparation are handled outside the
	// per-component task set, either by shared tasks or by the snap's tasks.
	compOptSharedSetup
	// Component is being installed with a snap that is being refreshed
	compOptDuringSnapRefresh
	// Component is being installed during a snap revert
	compOptDuringSnapRevert
)

func (s *snapmgrTestSuite) TestComponentInstallFlagsSharedSetupJSON(c *C) {
	const serialized = `{"joint-snap-components-install":true}`
	var flags snapstate.ComponentInstallFlags
	c.Assert(json.Unmarshal([]byte(serialized), &flags), IsNil)
	c.Check(flags.SharedSetup, Equals, true)

	data, err := json.Marshal(snapstate.ComponentInstallFlags{SharedSetup: true})
	c.Assert(err, IsNil)
	c.Check(string(data), Equals, serialized)
}

// opts is a bitset with compOpt* as possible values.
func expectedComponentInstallTasks(opts int) []string {
	beforeMount, beforeLink, link, postOpHooksAndAfter, discard := expectedComponentInstallTasksSplit(opts)
	return append(append(append(append(beforeMount, beforeLink...), link...), postOpHooksAndAfter...), discard...)
}

func expectedComponentInstallTasksSplit(opts int) (beforeMount, beforeLink, link, postOpHooksAndAfter, discard []string) {
	if opts&compOptIsLocal != 0 || opts&compOptRevisionPresent != 0 {
		beforeMount = []string{"prepare-component"}
	} else {
		beforeMount = []string{"download-component"}
	}

	if opts&compOptIsUnasserted == 0 {
		beforeMount = append(beforeMount, "validate-component")
	}

	// Revision is not the same as the current one installed
	if opts&compOptRevisionPresent == 0 {
		beforeLink = append(beforeLink, "mount-component")
	}

	if opts&compOptIsActive != 0 {
		beforeLink = append(beforeLink, "run-hook[pre-refresh]")
	}

	// Component is installed (implicit if compOptRevisionPresent is set)
	if opts&compOptIsActive != 0 && opts&compOptDuringSnapRefresh == 0 {
		beforeLink = append(beforeLink, "unlink-current-component")
	}

	if opts&compOptSharedSetup == 0 {
		beforeLink = append(beforeLink, "setup-profiles")
	}

	if opts&compOptDuringSnapRevert == 0 {
		link = []string{"link-component"}
	}

	// expect the install hook if the snap wasn't already installed
	if opts&compOptIsActive == 0 {
		postOpHooksAndAfter = []string{"run-hook[install]"}
	} else {
		postOpHooksAndAfter = []string{"run-hook[post-refresh]"}
	}

	if opts&compTypeIsKernMods != 0 && opts&compOptSharedSetup == 0 {
		postOpHooksAndAfter = append(postOpHooksAndAfter, "prepare-kernel-modules-components")
	}

	if opts&compCurrentIsDiscarded != 0 {
		discard = append(discard, "discard-component")
	}

	return beforeMount, beforeLink, link, postOpHooksAndAfter, discard
}

func checkSetupTasks(c *C, compOpts int, ts *state.TaskSet) {
	// Check presence of snap setup / component setup in the tasks
	var firstTaskID, snapSetupTaskID string
	var compSetup snapstate.ComponentSetup
	var snapsup snapstate.SnapSetup
	for i, t := range ts.Tasks() {
		switch i {
		case 0:
			if t.Change() == nil {
				// Add to a change so we can call snapstate.TaskComponentSetup
				chg := t.State().NewChange("install", "install...")
				chg.AddAll(ts)
			}
			c.Assert(t.Get("component-setup", &compSetup), IsNil)
			sn, err := snapstate.TaskSnapSetup(t)
			c.Assert(err, IsNil)
			snapsup = *sn
			firstTaskID = t.ID()
			if t.Has("snap-setup") {
				snapSetupTaskID = t.ID()
			} else {
				t.Get("snap-setup-task", &snapSetupTaskID)
			}
		default:
			var storedTaskID string
			c.Assert(t.Get("component-setup-task", &storedTaskID), IsNil)
			c.Assert(storedTaskID, Equals, firstTaskID)
			c.Assert(t.Get("snap-setup-task", &storedTaskID), IsNil)
			c.Assert(storedTaskID, Equals, snapSetupTaskID)
		}

		// ComponentSetup/SnapSetup found must match the ones from the first task
		csup, ssup, err := snapstate.TaskComponentSetup(t)
		c.Assert(err, IsNil)
		c.Assert(csup, DeepEquals, &compSetup)
		c.Assert(ssup, DeepEquals, &snapsup)
	}

	// we skip downloading assertions during reverts and when installing a
	// component from disk.
	c.Assert(
		compSetup.SkipAssertionsDownload,
		Equals,
		compOpts&compOptIsLocal != 0 || compOpts&compOptDuringSnapRevert != 0,
	)
}

func verifyComponentInstallTasks(c *C, opts int, ts *state.TaskSet) {
	kinds := taskKinds(ts.Tasks())

	expected := expectedComponentInstallTasks(opts)
	c.Assert(kinds, DeepEquals, expected)

	checkSetupTasks(c, opts, ts)

	t, err := ts.Edge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(err, IsNil)

	if opts&compOptIsUnasserted == 0 {
		c.Assert(t.Kind(), Equals, "validate-component")
	} else {
		c.Assert(t.Kind(), Equals, "prepare-component")
	}

}

func createTestComponent(c *C, snapName, compName string, snapInfo *snap.Info) (*snap.ComponentInfo, string) {
	return createTestComponentWithType(c, snapName, compName, "test", snapInfo)
}

func createTestComponentWithType(c *C, snapName, compName string, typ string, snapInfo *snap.Info) (*snap.ComponentInfo, string) {
	componentYaml := fmt.Sprintf(`component: %s+%s
type: %s
version: 1.0
`, snapName, compName, typ)
	compPath := snaptest.MakeTestComponent(c, componentYaml)
	compf, err := snapfile.Open(compPath)
	c.Assert(err, IsNil)

	ci, err := snap.ReadComponentInfoFromContainer(compf, snapInfo, &snap.ComponentSideInfo{
		Revision: snap.R(1),
	})
	c.Assert(err, IsNil)

	return ci, compPath
}

func createTestSnapInfoForComponent(c *C, snapName string, snapRev snap.Revision, compName string) *snap.Info {
	return createTestSnapInfoForComponents(c, snapName, snapRev, map[string]string{compName: "test"})
}

func createTestSnapInfoForComponents(c *C, snapName string, snapRev snap.Revision, compNamesToType map[string]string) *snap.Info {
	snapType := "app"
	for _, typ := range compNamesToType {
		if typ == "kernel-modules" {
			snapType = "kernel"
		}
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, `name: %s
type: %s
version: 1.1
components:
`, snapName, snapType)

	for compName, typ := range compNamesToType {
		fmt.Fprintf(&b, "  %s:\n    type: %s\n", compName, typ)
	}

	info, err := snap.InfoFromSnapYaml(b.Bytes())
	c.Assert(err, IsNil)

	var snapID string
	if !snapRev.Unset() && !snapRev.Local() {
		snapID = snapName + "-id"
	}

	info.SideInfo = snap.SideInfo{
		RealName: snapName,
		Revision: snapRev,
		SnapID:   snapID,
	}

	return info
}

func createTestSnapSetup(info *snap.Info, flags snapstate.Flags) *snapstate.SnapSetup {
	return &snapstate.SnapSetup{
		Base:        info.Base,
		SideInfo:    &info.SideInfo,
		Channel:     info.Channel,
		Flags:       flags.ForSnapSetup(),
		Type:        info.Type(),
		Version:     info.Version,
		PlugsOnly:   len(info.Slots) == 0,
		InstanceKey: info.InstanceKey,
	}
}

func setStateWithOneSnap(st *state.State, instanceName naming.InstanceName, snapRev snap.Revision) {
	ssi := &snap.SideInfo{RealName: instanceName.SnapName().String(), Revision: snapRev,
		SnapID: "some-snap-id"}
	snapstate.Set(st, instanceName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi, nil)}),
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
	})
}

func setStateWithOneComponent(st *state.State, instanceName naming.InstanceName,
	snapRev snap.Revision, compName string, compRev snap.Revision) {
	csi := snap.NewComponentSideInfo(naming.NewComponentRef(instanceName.SnapName(), compName), compRev)
	setStateWithComponents(st, instanceName, snapRev,
		[]*sequence.ComponentState{sequence.NewComponentState(csi, snap.StandardComponent)})
}

func setStateWithComponents(st *state.State, instanceName naming.InstanceName,
	snapRev snap.Revision, comps []*sequence.ComponentState) {
	ssi := &snap.SideInfo{RealName: instanceName.SnapName().String(), Revision: snapRev,
		SnapID: "some-snap-id"}
	snapstate.Set(st, instanceName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi, comps)}),
		Current: snapRev,
	})
}

// checkSingleComponentTaskSets attaches the component and shared task sets to a
// change so setup task references can be resolved through state.State.Task,
// then checks the shared security setup.
func checkSingleComponentTaskSets(c *C, tss []*state.TaskSet) {
	c.Assert(tss, HasLen, 2)
	componentTS, sharedTS := tss[0], tss[1]
	chg := componentTS.Tasks()[0].State().NewChange("install-component", "install component")
	for _, ts := range tss {
		chg.AddAll(ts)
	}
	profiles, err := sharedTS.Edge(snapstate.SnapSetupEdge)
	c.Assert(err, IsNil)
	c.Assert(profiles.Kind(), Equals, "setup-profiles")
	c.Check(componentTS.MaybeEdge(snapstate.SnapSetupEdge), IsNil)
	var setupIDs []string
	c.Assert(profiles.Get("component-setup-tasks", &setupIDs), IsNil)
	c.Check(setupIDs, DeepEquals, []string{componentTS.Tasks()[0].ID()})
	compsups, err := snapstate.ComponentSetupsForTask(profiles)
	c.Assert(err, IsNil)
	c.Assert(compsups, HasLen, 1)
	c.Check(compsups[0].RemoveComponentPath, Equals, true)
	c.Check(compsups[0].SharedSetup, Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponent(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{})
}

func (s *snapmgrTestSuite) TestInstallComponentPaths(c *C) {
	s.testInstallComponentPaths(c, client.TransactionPerSnap)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsTransactionAllSnaps(c *C) {
	s.testInstallComponentPaths(c, client.TransactionAllSnaps)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsRun(c *C) {
	s.testInstallComponentPathsRun(c, false)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsUndo(c *C) {
	s.testInstallComponentPathsRun(c, true)
}

func (s *snapmgrTestSuite) testInstallComponentPathsRun(c *C, fail bool) {
	info := createTestSnapInfoForComponents(c, "mysnap", snap.R(1), map[string]string{
		"one": "test", "two": "test", "existing": "test",
	})
	var components []snapstate.PathComponent
	infos := make(map[string]*snap.ComponentInfo)
	for _, name := range []string{"one", "two"} {
		ci, path := createTestComponent(c, "mysnap", name, info)
		infos[name] = ci
		components = append(components, snapstate.PathComponent{
			SideInfo: snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", name), snap.R(33)),
			Path:     path,
		})
	}
	s.AddCleanup(snapstate.MockReadComponentInfo(func(_ string, _ *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		return infos[csi.Component.ComponentName], nil
	}))

	s.state.Lock()
	defer s.state.Unlock()
	existing := naming.NewComponentRef("mysnap", "existing")
	setStateWithOneComponent(s.state, "mysnap", snap.R(1), "existing", snap.R(1))
	tss, err := snapstate.InstallComponentPaths(s.state, components, info, snapstate.Options{
		Flags: snapstate.Flags{Transaction: client.TransactionPerSnap},
	})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("install-component", "install local components")
	for _, ts := range tss {
		chg.AddAll(ts)
	}
	if fail {
		errorTask := s.state.NewTask("error-trigger", "fail after both components are installed")
		for _, ts := range tss {
			errorTask.WaitAll(ts)
		}
		errorTask.JoinLane(tss[0].Tasks()[0].Lanes()[0])
		chg.AddTask(errorTask)
	}
	s.settle(c)
	c.Check(chg.IsReady(), Equals, true)
	if fail {
		c.Assert(chg.Err(), ErrorMatches, "(?s).*error out.*")
		c.Check(tss[2].Tasks()[0].Status(), Equals, state.UndoneStatus)
	} else {
		c.Assert(chg.Err(), IsNil)
	}
	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, "mysnap", &snapst), IsNil)
	c.Check(snapst.IsComponentInCurrentSeq(existing), Equals, true)
	for _, comp := range components {
		c.Check(snapst.IsComponentInCurrentSeq(comp.SideInfo.Component), Equals, !fail)
	}
}

func (s *snapmgrTestSuite) TestInstallComponentPathsUnasserted(c *C) {
	info := createTestSnapInfoForComponents(c, "mysnap", snap.R(-1), map[string]string{
		"one": "test", "two": "test",
	})
	var components []snapstate.PathComponent
	var totalSize uint64
	for _, name := range []string{"one", "two"} {
		_, path := createTestComponent(c, "mysnap", name, info)
		fi, err := os.Stat(path)
		c.Assert(err, IsNil)
		totalSize += uint64(fi.Size())
		components = append(components, snapstate.PathComponent{
			SideInfo: snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", name), snap.Revision{}),
			Path:     path,
		})
	}
	var requiredSizes []uint64
	defer snapstate.MockOsutilCheckFreeSpace(func(path string, size uint64) error {
		requiredSizes = append(requiredSizes, size)
		return nil
	})()

	s.state.Lock()
	defer s.state.Unlock()
	setStateWithOneSnap(s.state, "mysnap", snap.R(-1))
	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, "mysnap", &snapst), IsNil)
	snapst.Sequence.Revisions[0].Snap.SnapID = ""
	snapst.Classic = true
	snapstate.Set(s.state, "mysnap", &snapst)
	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", "1000")
	tr.Commit()

	tss, err := snapstate.InstallComponentPaths(s.state, components, info, snapstate.Options{})
	c.Assert(err, IsNil)
	c.Check(requiredSizes, DeepEquals, []uint64{totalSize + 1000})
	chg := s.state.NewChange("install-component", "install unasserted components")
	for _, ts := range tss {
		chg.AddAll(ts)
	}
	for _, ts := range tss[:2] {
		verifyComponentInstallTasks(c, compOptIsLocal|compOptIsUnasserted|compOptSharedSetup, ts)
	}
	snapsup, err := snapstate.TaskSnapSetup(tss[2].Tasks()[0])
	c.Assert(err, IsNil)
	c.Check(snapsup.Classic, Equals, true)
}

func (s *snapmgrTestSuite) testInstallComponentPaths(c *C, transaction client.TransactionType) {
	info := createTestSnapInfoForComponents(c, "mysnap", snap.R(1), map[string]string{
		"one": "standard", "two": "kernel-modules",
	})
	_, onePath := createTestComponentWithType(c, "mysnap", "one", "standard", info)
	_, twoPath := createTestComponentWithType(c, "mysnap", "two", "kernel-modules", info)
	components := []snapstate.PathComponent{
		{SideInfo: snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", "one"), snap.R(2)), Path: onePath},
		{SideInfo: snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", "two"), snap.R(3)), Path: twoPath},
	}

	s.state.Lock()
	defer s.state.Unlock()
	setStateWithOneSnap(s.state, "mysnap", snap.R(1))

	tss, err := snapstate.InstallComponentPaths(s.state, components, info, snapstate.Options{
		Flags: snapstate.Flags{Transaction: transaction},
	})
	c.Assert(err, IsNil)
	c.Assert(tss, HasLen, 3)
	chg := s.state.NewChange("install-component", "install local components")
	for _, ts := range tss {
		chg.AddAll(ts)
		for _, task := range ts.Tasks() {
			c.Check(task.Lanes(), DeepEquals, []int{1})
		}
	}

	shared := tss[2].Tasks()
	c.Assert(shared, HasLen, 2)
	profiles, kmod := shared[0], shared[1]
	c.Assert(profiles.Kind(), Equals, "setup-profiles")
	c.Assert(kmod.Kind(), Equals, "prepare-kernel-modules-components")
	compsups, err := snapstate.ComponentSetupsForTask(profiles)
	c.Assert(err, IsNil)
	c.Assert(compsups, HasLen, 2)
	for i, ts := range tss[:2] {
		c.Check(compsups[i].CompSideInfo, DeepEquals, components[i].SideInfo)
		c.Check(compsups[i].CompPath, Equals, components[i].Path)
		c.Check(compsups[i].RemoveComponentPath, Equals, true)
		c.Check(compsups[i].SharedSetup, Equals, true)
		c.Check(tasksWithKind(ts, "setup-profiles"), HasLen, 0)
		mounts := tasksWithKind(ts, "mount-component")
		c.Assert(mounts, HasLen, 1)
		c.Check(profiles.WaitTasks(), testutil.DeepContains, mounts[0])
		links := tasksWithKind(ts, "link-component")
		c.Assert(links, HasLen, 1)
		c.Check(links[0].WaitTasks(), testutil.DeepContains, profiles)
		hooks := tasksWithKind(ts, "run-hook")
		c.Assert(hooks, HasLen, 1)
		c.Check(hooks[0].WaitTasks(), testutil.DeepContains, links[0])
		c.Check(kmod.WaitTasks(), testutil.DeepContains, hooks[0])
	}
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentUnasserted(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{
		unasserted: true,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentWithExistingClassic(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{
		snapIsClassic: true,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentWithLane(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{
		lane:        1,
		transaction: client.TransactionAllSnaps,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentTransactionAllSnaps(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{
		transaction: client.TransactionAllSnaps,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentTransactionPerSnap(c *C) {
	s.testInstallComponentPathsSingleComponent(c, testInstallComponentPathsSingleComponentOpts{
		transaction: client.TransactionPerSnap,
	})
}

type testInstallComponentPathsSingleComponentOpts struct {
	lane          int
	unasserted    bool
	transaction   client.TransactionType
	snapIsClassic bool
}

func (s *snapmgrTestSuite) testInstallComponentPathsSingleComponent(c *C, opts testInstallComponentPathsSingleComponentOpts) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	compRev := snap.R(33)
	if opts.unasserted {
		snapRev = snap.R(-1)
		compRev = snap.Revision{}
	}
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	if opts.snapIsClassic {
		info.Confinement = snap.ClassicConfinement
	}

	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	ssi := &snap.SideInfo{RealName: snapName, Revision: snapRev,
		SnapID: "some-snap-id"}
	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi, nil)}),
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
		Flags: snapstate.Flags{
			Classic: opts.snapIsClassic,
		},
	})

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, compRev)

	installOpts := snapstate.Options{
		UserID: s.user.ID,
		Flags: snapstate.Flags{
			Lane:        opts.lane,
			Transaction: opts.transaction,
		},
	}

	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info, installOpts)
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	expectedLane := opts.lane
	if opts.transaction != "" && opts.lane == 0 {
		expectedLane = 1
	}

	for _, ts := range tss {
		for _, t := range ts.Tasks() {
			c.Assert(t.Lanes(), DeepEquals, []int{expectedLane})
		}
	}

	compOpts := compOptIsLocal
	if opts.unasserted {
		compOpts |= compOptIsUnasserted
	}

	verifyComponentInstallTasks(c, compOpts|compOptSharedSetup, ts)

	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// File is not deleted
	c.Assert(osutil.FileExists(compPath), Equals, true)

	var snapsup snapstate.SnapSetup
	c.Assert(tss[1].Tasks()[0].Get("snap-setup", &snapsup), IsNil)

	// ensure that we didn't drop persistent classic flag when installing the
	// component
	c.Assert(snapsup.Classic, Equals, opts.snapIsClassic)
	c.Assert(snapsup.UserID, Equals, s.user.ID)
}

func (s *snapmgrTestSuite) TestInstallUnassertedComponentFailsWithAssertedSnap(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.Revision{})
	_, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, ErrorMatches, `cannot mix asserted snap and unasserted components`)
}

func (s *snapmgrTestSuite) TestInstallAssertedComponentFailsWithUnassertedSnap(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(-1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(1))
	_, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, ErrorMatches, `cannot mix unasserted snap and asserted components`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentWrongComponent(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	// The snap does not declare "mycomp"
	info := createTestSnapInfoForComponent(c, snapName, snapRev, "other-comp")
	_, compPath := createTestComponent(c, snapName, compName, nil)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(tss, IsNil)
	c.Assert(err, ErrorMatches, `.*"mycomp" is not a component for snap "mysnap"`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentWrongType(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	// The component in snap.yaml has type different to the one in component.yaml
	// (we have to set it in this way as parsers check for allowed types).
	info.Components[compName] = &snap.Component{
		Type: "random-comp-type",
	}

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(tss, IsNil)
	c.Assert(err.Error(), Equals,
		`inconsistent component type ("random-comp-type" in snap, "test" in component)`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentForParallelInstall(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	const snapKey = "key"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snap.R(1), compName)
	info.InstanceKey = snapKey
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	// The instance is already installed to make sure it is checked
	instanceName := snap.InstanceName(snapName, snapKey)
	ssi := &snap.SideInfo{RealName: snapName, Revision: snapRev}
	snapstate.Set(s.state, instanceName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi, nil)}),
		Current:     snapRev,
		InstanceKey: snapKey,
	})

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	verifyComponentInstallTasks(c, compOptIsLocal|compOptSharedSetup, ts)
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// File is not deleted
	c.Assert(osutil.FileExists(compPath), Equals, true)

	var snapsup snapstate.SnapSetup
	c.Assert(tss[1].Tasks()[0].Get("snap-setup", &snapsup), IsNil)
	c.Assert(snapsup.InstanceKey, Equals, snapKey)
	c.Assert(snapsup.ComponentExclusiveOperation, Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentWrongSnap(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, "mysnap", snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	otherInfo := createTestSnapInfoForComponent(c, "other-snap", snapRev, "mycomp")

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, "mysnap", snapRev)
	setStateWithOneSnap(s.state, "other-snap", snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, otherInfo,
		snapstate.Options{})
	c.Assert(tss, IsNil)
	c.Assert(err, ErrorMatches,
		`component "mysnap\+mycomp" is not a component for snap "other-snap"`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentCompRevisionPresent(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	compRev := snap.R(7)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	// Current component same revision to the one we install
	setStateWithOneComponent(s.state, snapName, snapRev, compName, compRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, compRev)
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	// note that we don't discard the component here, since the component
	// revision is the same as the one we install
	verifyComponentInstallTasks(c, compOptIsLocal|compOptRevisionPresent|compOptIsActive|compOptSharedSetup, ts)
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// Temporary file is deleted as component file is already in the system
	c.Assert(osutil.FileExists(compPath), Equals, false)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentCompRevisionPresentDiffSnapRev(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev1 := snap.R(1)
	snapRev2 := snap.R(2)
	compRev := snap.R(7)
	info := createTestSnapInfoForComponent(c, snapName, snapRev1, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	// There is a component with the same revision to the one we install
	// (but it is not for the currently active snap revision).
	ssi1 := &snap.SideInfo{RealName: snapName, Revision: snapRev1,
		SnapID: "some-snap-id"}
	ssi2 := &snap.SideInfo{RealName: snapName, Revision: snapRev2,
		SnapID: "some-snap-id"}
	csi := snap.NewComponentSideInfo(naming.NewComponentRef(snapName, compName), compRev)
	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi1, nil),
				sequence.NewRevisionSideState(ssi2,
					[]*sequence.ComponentState{sequence.NewComponentState(csi, snap.StandardComponent)}),
			}),
		Current: snapRev1,
	})

	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	// In this case there is no unlink-current-component, as the component
	// is not installed for the active snap revision.
	verifyComponentInstallTasks(c, compOptIsLocal|compOptRevisionPresent|compOptSharedSetup, ts)
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// Temporary file is deleted as component file is already in the system
	c.Assert(osutil.FileExists(compPath), Equals, false)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentCompAlreadyInstalled(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	compRev := snap.R(33)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	// Current component revision different to the one we install
	setStateWithOneComponent(s.state, snapName, snapRev, compName, snap.R(7))

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, compRev)
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	verifyComponentInstallTasks(c, compOptIsLocal|compOptIsActive|compCurrentIsDiscarded|compOptSharedSetup, ts)
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	c.Assert(osutil.FileExists(compPath), Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentSnapNotActive(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	compRev := snap.R(7)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	ssi := &snap.SideInfo{RealName: snapName, Revision: snapRev}
	csi := snap.NewComponentSideInfo(naming.NewComponentRef(snapName, compName), compRev)
	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active: false,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi,
					[]*sequence.ComponentState{sequence.NewComponentState(csi, snap.StandardComponent)})}),
		Current: snapRev,
	})

	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err.Error(), Equals, `cannot install component "mysnap+mycomp" for disabled snap "mysnap"`)
	c.Assert(tss, IsNil)
	c.Assert(osutil.FileExists(compPath), Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentRemodelConflict(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	tugc := s.state.NewTask("update-managed-boot-config", "update managed boot config")
	chg := s.state.NewChange("remodel", "remodel")
	chg.AddTask(tugc)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(tss, IsNil)
	c.Assert(err.Error(), Equals,
		`remodeling in progress, no other changes allowed until this is done`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsFromRemodelChange(c *C) {
	info := createTestSnapInfoForComponents(c, "mysnap", snap.R(1), map[string]string{
		"one": "test", "two": "test",
	})
	var components []snapstate.PathComponent
	for _, name := range []string{"one", "two"} {
		_, path := createTestComponent(c, "mysnap", name, info)
		components = append(components, snapstate.PathComponent{
			SideInfo: snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", name), snap.R(33)),
			Path:     path,
		})
	}
	s.state.Lock()
	defer s.state.Unlock()
	setStateWithOneSnap(s.state, "mysnap", snap.R(1))
	chg := s.state.NewChange("remodel", "remodel")
	chg.AddTask(s.state.NewTask("update-managed-boot-config", "update boot config"))
	tss, err := snapstate.InstallComponentPaths(s.state, components, info, snapstate.Options{
		ConflictOptions: snapstate.ConflictOptions{FromChange: chg.ID()},
	})
	c.Assert(err, IsNil)
	c.Assert(tss, HasLen, 3)
	for _, ts := range tss {
		chg.AddAll(ts)
	}
	c.Check(chg.CheckTaskDependencies(), IsNil)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentUpdateConflict(c *C) {
	const snapName = "some-snap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	tupd, err := snapstate.Update(s.state, snapName,
		&snapstate.RevisionOptions{Channel: ""}, s.user.ID,
		snapstate.Flags{})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("update", "update a snap")
	chg.AddAll(tupd)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(tss, IsNil)
	c.Assert(err.Error(), Equals,
		`snap "some-snap" has "update" change in progress`)
}

func (s *snapmgrTestSuite) TestInstallComponentUpdateConflict(c *C) {
	const snapName = "some-snap"
	const compName = "standard-component"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		return []store.SnapResourceResult{{
			DownloadInfo: snap.DownloadInfo{
				DownloadURL: "http://example.com/" + compName,
			},
			Name:      compName,
			Revision:  3,
			Type:      "component/standard",
			Version:   "1.0",
			CreatedAt: "2024-01-01T00:00:00Z",
		}}
	}

	tupd, err := snapstate.Update(s.state, snapName,
		&snapstate.RevisionOptions{Channel: ""}, s.user.ID,
		snapstate.Flags{})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("update", "update a snap")
	chg.AddAll(tupd)

	_, err = snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, info, nil, snapstate.Options{})
	c.Assert(err.Error(), Equals, `snap "some-snap" has "update" change in progress`)
}

func (s *snapmgrTestSuite) TestInstallComponentNoConflictWithOtherInstance(c *C) {
	const snapName = "some-snap"
	const compName = "standard-component"
	snapRev := snap.R(1)

	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", true)
	tr.Commit()

	setStateWithOneSnap(s.state, snapName, snapRev)
	ssi := &snap.SideInfo{RealName: snapName, Revision: snapRev, SnapID: "some-snap-id"}
	snapstate.Set(s.state, "some-snap_key", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{sequence.NewRevisionSideState(ssi, nil)}),
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
		InstanceKey:     "key",
	})

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		return []store.SnapResourceResult{{
			DownloadInfo: snap.DownloadInfo{
				DownloadURL: "http://example.com/" + compName,
			},
			Name:      compName,
			Revision:  3,
			Type:      "component/standard",
			Version:   "1.0",
			CreatedAt: "2024-01-01T00:00:00Z",
		}}
	}

	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	tss, err := snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("install-component", "install a component")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	// The in-progress change for the non-instance snap does not block the instance snap
	instanceInfo := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	instanceInfo.InstanceKey = "key"
	chg = s.state.NewChange("install-component", "install a component")
	tss, err = snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, instanceInfo, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	for _, ts := range tss {
		chg.AddAll(ts)
	}
	_, err = snapstate.Update(s.state, "some-snap_key", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, ErrorMatches, `snap "some-snap_key" has "install-component" change in progress`)

	// and the in-progress instance change does not block the plain snap
	for _, other := range s.state.Changes() {
		if other != chg {
			other.SetStatus(state.DoneStatus)
		}
	}
	_, err = snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestInstallComponentConflictsWithSelf(c *C) {
	const (
		snapName              = "some-snap"
		compName              = "standard-component"
		conflictComponentName = "kernel-modules-component"
	)

	typeMapping := map[string]string{
		compName:              "standard",
		conflictComponentName: "kernel-modules",
	}

	snapRev := snap.R(1)
	info := createTestSnapInfoForComponents(c, snapName, snapRev, typeMapping)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, 2)
		for _, name := range []string{compName, conflictComponentName} {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + name,
				},
				Name:     name,
				Revision: 3,
				Type:     "component/" + typeMapping[name],
				Version:  "1.0",
			})
		}
		return results
	}

	tss, err := snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("install-component", "install a component")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	_, err = snapstate.InstallComponents(context.TODO(), s.state, []string{conflictComponentName}, info, nil, snapstate.Options{})
	c.Assert(err.Error(), Equals, `snap "some-snap" has "install-component" change in progress`)
}

func (s *snapmgrTestSuite) TestInstallComponentCausesConflict(c *C) {
	const (
		snapName = "some-snap"
		compName = "standard-component"
	)

	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		return []store.SnapResourceResult{{
			DownloadInfo: snap.DownloadInfo{
				DownloadURL: "http://example.com/" + compName,
			},
			Name:      compName,
			Revision:  3,
			Type:      "component/standard",
			Version:   "1.0",
			CreatedAt: "2024-01-01T00:00:00Z",
		}}
	}

	tss, err := snapstate.InstallComponents(context.TODO(), s.state, []string{compName}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	chg := s.state.NewChange("install-component", "install a component")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	_, err = snapstate.Update(s.state, snapName, nil, s.user.ID, snapstate.Flags{})
	c.Assert(err.Error(), Equals, `snap "some-snap" has "install-component" change in progress`)
}

func (s *snapmgrTestSuite) TestInstallKernelModulesComponentPath(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponents(c, snapName, snapRev, map[string]string{compName: "kernel-modules"})
	_, compPath := createTestComponentWithType(c, snapName, compName, "kernel-modules", info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	verifyComponentInstallTasks(c, compOptIsLocal|compTypeIsKernMods|compOptSharedSetup, ts)
	c.Check(taskKinds(tss[1].Tasks()), DeepEquals, []string{"setup-profiles", "prepare-kernel-modules-components"})
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// File is not deleted
	c.Assert(osutil.FileExists(compPath), Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentCompRevisionPresentInTwoSeqPts(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	compRev := snap.R(7)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	s.state.Lock()
	defer s.state.Unlock()

	// Current component is present in current and in another sequence point
	ssi := &snap.SideInfo{RealName: snapName, Revision: snapRev,
		SnapID: "some-snap-id"}
	ssi2 := &snap.SideInfo{RealName: snapName, Revision: snap.R(10),
		SnapID: "some-snap-id"}
	currentCsi := snap.NewComponentSideInfo(naming.NewComponentRef(snapName, compName), snap.R(3))
	compsSi := []*sequence.ComponentState{
		sequence.NewComponentState(currentCsi, snap.StandardComponent),
	}
	snapst := &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(ssi, compsSi),
				sequence.NewRevisionSideState(ssi2, compsSi),
			}),
		Current: snapRev,
	}
	snapstate.Set(s.state, snapName, snapst)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName: snapName, ComponentName: compName}, compRev)
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	checkSingleComponentTaskSets(c, tss)
	ts := tss[0]

	verifyComponentInstallTasks(c, compOptIsLocal|compOptIsActive|compOptSharedSetup, ts)
	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// File is not deleted
	c.Assert(osutil.FileExists(compPath), Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentRun(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	ci, compPath := createTestComponent(c, snapName, compName, info)
	s.AddCleanup(snapstate.MockReadComponentInfo(func(
		compMntDir string, snapInfo *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		return ci, nil
	}))

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	cref := naming.NewComponentRef(snapName, compName)
	csi := snap.NewComponentSideInfo(cref, snap.R(33))
	tss, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info,
		snapstate.Options{})
	c.Assert(err, IsNil)
	c.Assert(tss, HasLen, 2)
	ts := tss[0]

	c.Assert(s.state.TaskCount(), Equals, len(tss[0].Tasks())+len(tss[1].Tasks()))
	// File is not deleted
	c.Assert(osutil.FileExists(compPath), Equals, true)

	chg := s.state.NewChange("install component", "...")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	s.settle(c)

	c.Assert(chg.Err(), IsNil)
	c.Assert(chg.IsReady(), Equals, true)
	verifyComponentInstallTasks(c, compOptIsLocal|compOptSharedSetup, ts)

	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, snapName, &snapst), IsNil)

	c.Assert(snapst.IsComponentInCurrentSeq(cref), Equals, true)
}

func (s *snapmgrTestSuite) TestInstallComponents(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithLane(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		lane:        1,
		transaction: client.TransactionAllSnaps,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithExistingClassic(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		snapIsClassic: true,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsTransactionAllSnaps(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		transaction: client.TransactionAllSnaps,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsTransactionPerSnap(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		transaction: client.TransactionPerSnap,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithSnapStateAndInstallOptsUserIDs(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		userIDSnapState:   s.user.ID,
		userIDInstallOpts: s.user2.ID,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithUserIDSnapState(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		userIDSnapState: s.user2.ID,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithUserIDInstallOpts(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		userIDInstallOpts: s.user.ID,
	})
}

func (s *snapmgrTestSuite) TestInstallComponentsParallelInstance(c *C) {
	s.testInstallComponents(c, testInstallComponentsOpts{
		instanceKey: "key",
	})
}

type testInstallComponentsOpts struct {
	lane              int
	transaction       client.TransactionType
	userIDInstallOpts int
	userIDSnapState   int
	snapIsClassic     bool
	instanceKey       string
}

func (s *snapmgrTestSuite) testInstallComponents(c *C, opts testInstallComponentsOpts) {
	const snapName = "some-snap"
	snapRev := snap.R(1)

	compNamesToType := map[string]string{
		"one": "test",
		"two": "test",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)
	if opts.snapIsClassic {
		info.Confinement = snap.ClassicConfinement
	}
	info.InstanceKey = opts.instanceKey
	instanceName := info.InstanceName()

	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{
		RealName: snapName,
		Revision: snapRev,
		SnapID:   "some-snap-id",
	}

	if opts.instanceKey != "" {
		// the non-instance snap must be left untouched
		setStateWithOneSnap(s.state, snapName, snapRev)
	}

	snapstate.Set(s.state, instanceName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos([]*sequence.RevisionSideState{
			sequence.NewRevisionSideState(si, nil),
		}),
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
		UserID:          opts.userIDSnapState,
		Flags: snapstate.Flags{
			Classic: opts.snapIsClassic,
		},
		InstanceKey: opts.instanceKey,
	})

	components := []string{"standard-component", "kernel-modules-component"}

	compNameToType := func(name string) snap.ComponentType {
		typ := strings.TrimSuffix(name, "-component")
		if typ == name {
			c.Fatalf("unexpected component name %q", name)
		}
		return snap.ComponentType(typ)
	}

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		c.Assert(info.InstanceName(), DeepEquals, instanceName)
		var results []store.SnapResourceResult
		for _, compName := range components {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + compName,
				},
				Name:      compName,
				Revision:  snap.R(3).N,
				Type:      fmt.Sprintf("component/%s", compNameToType(compName)),
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	installOpts := snapstate.Options{
		UserID: opts.userIDInstallOpts,
		Flags: snapstate.Flags{
			Lane:        opts.lane,
			Transaction: opts.transaction,
		},
	}

	tss, err := snapstate.InstallComponents(context.Background(), s.state, components, info, nil, installOpts)
	c.Assert(err, IsNil)

	setupTs := tss[len(tss)-1]

	setupProfiles := setupTs.Tasks()[0]
	c.Assert(setupProfiles.Kind(), Equals, "setup-profiles")

	snapsupSetupProfiles, err := snapstate.TaskSnapSetup(setupProfiles)
	c.Assert(err, IsNil)
	var expectedUserID int
	if opts.userIDSnapState != 0 {
		expectedUserID = opts.userIDSnapState
	} else {
		expectedUserID = opts.userIDInstallOpts
	}
	c.Assert(snapsupSetupProfiles.UserID, Equals, expectedUserID)

	s.fakeBackend.ops.MustFindOp(c, "storesvc-snap-action")
	for _, op := range s.fakeBackend.ops {
		if op.op == "storesvc-snap-action" || op.op == "storesvc-snap-action:action" {
			c.Assert(op.userID, Equals, expectedUserID,
				Commentf("expected userID %d in op %q but got %d", expectedUserID, op.op, op.userID))
		}
	}

	prepareKmodComps := setupTs.Tasks()[1]
	c.Assert(prepareKmodComps.Kind(), Equals, "prepare-kernel-modules-components")

	snapsupTask, err := setupTs.Edge(snapstate.SnapSetupEdge)
	c.Assert(err, IsNil)
	c.Assert(snapsupTask.Kind(), Equals, "setup-profiles")
	c.Assert(snapsupTask.Has("component-setup-tasks"), Equals, true)

	expectedLane := opts.lane
	if opts.transaction != "" && opts.lane == 0 {
		expectedLane = 1
	}

	// add to change so that we can use TaskComponentSetup
	chg := s.state.NewChange("install", "...")
	for _, ts := range tss {
		chg.AddAll(ts)

		for _, t := range ts.Tasks() {
			c.Assert(t.Lanes(), DeepEquals, []int{expectedLane})
		}
	}

	snapsup, err := snapstate.TaskSnapSetup(prepareKmodComps)
	c.Assert(err, IsNil)
	c.Assert(snapsup, NotNil)
	c.Assert(snapsup.ComponentExclusiveOperation, Equals, true)

	// ensure that we didn't drop persistent classic flag when installing the
	// component
	c.Assert(snapsup.Classic, Equals, opts.snapIsClassic)
	c.Assert(snapsup.InstanceKey, Equals, opts.instanceKey)

	for _, ts := range tss[0 : len(tss)-1] {
		task := ts.Tasks()[0]
		compsup, snapsup, err := snapstate.TaskComponentSetup(task)
		c.Assert(err, IsNil)
		c.Assert(compsup, NotNil)
		c.Assert(snapsup, NotNil)
		c.Assert(snapsup.InstanceName(), Equals, instanceName)
		c.Assert(filepath.Base(compsup.BlobPath(instanceName.String())), Equals,
			fmt.Sprintf("%s+%s_3.comp", instanceName, compsup.ComponentName()))

		opts := compOptSharedSetup
		if compNameToType(compsup.ComponentName()) == snap.KernelModulesComponent {
			opts |= compTypeIsKernMods
		}

		verifyComponentInstallTasks(c, opts, ts)

		linkTasks := tasksWithKind(ts, "link-component")
		c.Assert(linkTasks, HasLen, 1)

		// make sure that the link-component tasks wait on the all-inclusive
		// setup-profiles task
		c.Assert(linkTasks[0].WaitTasks(), testutil.DeepContains, setupProfiles)

		installHook := tasksWithKind(ts, "run-hook")
		c.Assert(installHook, HasLen, 1)

		// make sure that the run-hook[install] tasks wait on the all-inclusive
		// prepare-kernel-modules-components task
		c.Assert(prepareKmodComps.WaitTasks(), testutil.DeepContains, installHook[0])
	}
}

func (s *snapmgrTestSuite) TestInstallComponentsAlreadyInstalledError(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)

	compNamesToType := map[string]string{
		"one":   "test",
		"two":   "test",
		"three": "test",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)

	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{
		RealName: snapName,
		Revision: snapRev,
		SnapID:   "some-snap-id",
	}

	seq := snapstatetest.NewSequenceFromRevisionSideInfos([]*sequence.RevisionSideState{
		sequence.NewRevisionSideState(si, nil),
	})

	seq.AddComponentForRevision(snapRev, sequence.NewComponentState(&snap.ComponentSideInfo{
		Component: naming.NewComponentRef(snapName, "one"),
		Revision:  snap.R(1),
	}, snap.StandardComponent))

	seq.AddComponentForRevision(snapRev, sequence.NewComponentState(&snap.ComponentSideInfo{
		Component: naming.NewComponentRef(snapName, "two"),
		Revision:  snap.R(1),
	}, snap.StandardComponent))

	snapstate.Set(s.state, snapName, &snapstate.SnapState{
		Active:          true,
		Sequence:        seq,
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
	})

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"one", "two", "three"}, info, nil, snapstate.Options{})

	expectedErr := snap.AlreadyInstalledError{Components: map[string][]string{snapName: {"one", "two"}}}
	c.Assert(err, testutil.ErrorIs, expectedErr)
}

func (s *snapmgrTestSuite) TestInstallComponentsInvalidFlagAndTransaction(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	compNamesToType := map[string]string{
		"one": "standard",
		"two": "standard",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)

	s.state.Lock()
	defer s.state.Unlock()

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"one", "two"}, info, nil, snapstate.Options{
		Flags: snapstate.Flags{Lane: 1},
	})
	c.Assert(err, ErrorMatches, `cannot specify a lane without setting transaction to "all-snaps"`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentInvalidFlagAndTransaction(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	compNamesToType := map[string]string{
		"one": "standard",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)
	_, compPath := createTestComponentWithType(c, snapName, "one", "standard", info)

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName:      snapName,
		ComponentName: "one",
	}, snap.R(33))

	_, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info, snapstate.Options{
		Flags: snapstate.Flags{Lane: 1},
	})
	c.Assert(err, ErrorMatches, `cannot specify a lane without setting transaction to "all-snaps"`)
}

func (s *snapmgrTestSuite) TestInstallComponentsTooEarly(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	compNamesToType := map[string]string{
		"one": "standard",
		"two": "standard",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)

	restore := snapstatetest.MockDeviceModel(nil)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"one", "two"}, info, nil, snapstate.Options{
		Seed: true,
	})
	c.Assert(err, ErrorMatches, `.*too early for operation, device model not yet acknowledged`)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentTooEarly(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	compNamesToType := map[string]string{
		"one": "standard",
	}

	info := createTestSnapInfoForComponents(c, snapName, snapRev, compNamesToType)
	_, compPath := createTestComponentWithType(c, snapName, "one", "standard", info)

	restore := snapstatetest.MockDeviceModel(nil)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	csi := snap.NewComponentSideInfo(naming.ComponentRef{
		SnapName:      snapName,
		ComponentName: "one",
	}, snap.R(33))

	_, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info, snapstate.Options{
		Seed: true,
	})
	c.Assert(err, ErrorMatches, `.*too early for operation, device model not yet acknowledged`)
}

func (s *snapmgrTestSuite) TestInstallComponentsWithInvalidPresence(c *C) {
	expectedErr := fmt.Sprintf("cannot install component %q due to enforcing rules of validation set 16/developer/my-set/1", "some-snap+standard-component")
	s.testInstallComponentsWithValidationSets(c, []string{"standard-component", "kernel-modules-component"}, true, expectedErr, snapstate.Options{})
	s.testInstallComponentsWithValidationSets(c, []string{"standard-component", "kernel-modules-component"}, false, expectedErr, snapstate.Options{})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithInvalidRevision(c *C) {
	expectedErr := fmt.Sprintf("cannot install component %q at revision %s without --ignore-validation, revision %s is required by validation sets: 16/developer/my-set/1", "some-snap+standard-component-extra", snap.R(1), snap.R(2))
	s.testInstallComponentsWithValidationSets(c, []string{"standard-component-extra", "kernel-modules-component"}, true, expectedErr, snapstate.Options{})
	s.testInstallComponentsWithValidationSets(c, []string{"standard-component-extra", "kernel-modules-component"}, false, expectedErr, snapstate.Options{})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithValidRevision(c *C) {
	s.testInstallComponentsWithValidationSets(c, []string{"kernel-modules-component"}, true, "", snapstate.Options{})
	s.testInstallComponentsWithValidationSets(c, []string{"kernel-modules-component"}, false, "", snapstate.Options{})
}

func (s *snapmgrTestSuite) TestInstallComponentsWithIgnoreValidationFlag(c *C) {
	opts := snapstate.Options{
		Flags: snapstate.Flags{
			IgnoreValidation: true,
		},
	}
	s.testInstallComponentsWithValidationSets(c, []string{"standard-component-extra", "kernel-modules-component"}, false, "", opts)
}

func (s *snapmgrTestSuite) testInstallComponentsWithValidationSets(c *C, compNames []string, passValidationSets bool, expectedErrorMsg string, opts snapstate.Options) {
	instanceName := naming.NewInstanceName("some-snap", "")
	snapID := "aaqKhntON3vR7kwEbVPsILm7bUViPDzx"
	snapRev := snap.R(1)
	compRev := snap.R(1)
	compNamesToType := map[string]string{
		"standard-component":       "standard",
		"standard-component-extra": "standard",
		"kernel-modules-component": "kernel-modules",
	}

	info := createTestSnapInfoForComponents(c, instanceName.String(), snapRev, compNamesToType)
	info.SnapID = snapID

	s.state.Lock()
	defer s.state.Unlock()

	ssi := &snap.SideInfo{RealName: instanceName.SnapName().String(), Revision: snapRev, SnapID: snapID}
	snapstate.Set(s.state, instanceName, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{sequence.NewRevisionSideState(ssi, nil)}),
		Current:         snapRev,
		TrackingChannel: "channel-for-components",
	})

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		c.Assert(info.InstanceName(), DeepEquals, instanceName)
		var results []store.SnapResourceResult
		for compName, compType := range compNamesToType {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + compName,
				},
				Name:      compName,
				Revision:  compRev.N,
				Type:      fmt.Sprintf("component/%s", compType),
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	headers := map[string]any{
		"series":     "16",
		"account-id": "developer",
		"name":       "my-set",
		"sequence":   "1",
		"timestamp":  time.Now().Format(time.RFC3339),
		"snaps": []any{
			map[string]any{
				"name":     instanceName.SnapName().String(),
				"id":       snapID,
				"revision": fmt.Sprintf("%d", snapRev.N),
				"presence": "required",
				"components": map[string]any{
					"standard-component": map[string]any{
						"presence": "invalid",
					},
					"standard-component-extra": map[string]any{
						"presence": "required",
						"revision": "2",
					},
					"kernel-modules-component": map[string]any{
						"presence": "required",
						"revision": "1",
					},
				},
			},
		},
	}

	privKey, _ := assertstest.GenerateKey(1024)
	signingDB := assertstest.NewSigningDB("developer", privKey)
	assertion, err := signingDB.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)

	validSet := assertion.(*asserts.ValidationSet)
	vsets := snapasserts.NewValidationSets()
	vsets.Add(validSet)

	var tss []*state.TaskSet
	if passValidationSets {
		// Test by passing the validation sets to the function
		tss, err = snapstate.InstallComponents(context.TODO(), s.state, compNames, info, vsets, opts)
	} else {
		// Set up enforced validation set mocking to test without passing the validation sets to the function
		restore := snapstate.MockEnforcedValidationSets(func(st *state.State, vs ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
			vsets := snapasserts.NewValidationSets()

			err := vsets.Add(validSet)
			if err != nil {
				return nil, err
			}

			return vsets, nil
		})
		defer restore()
		tss, err = snapstate.InstallComponents(context.TODO(), s.state, compNames, info, nil, opts)
	}

	if expectedErrorMsg != "" {
		c.Assert(err, NotNil)
		c.Assert(err.Error(), Equals, expectedErrorMsg)
	} else {
		c.Assert(err, IsNil)
		setupTs := tss[len(tss)-1]

		setupProfiles := setupTs.Tasks()[0]
		c.Assert(setupProfiles.Kind(), Equals, "setup-profiles")

		prepareKmodComps := setupTs.Tasks()[1]
		c.Assert(prepareKmodComps.Kind(), Equals, "prepare-kernel-modules-components")

		snapsupTask, err := setupTs.Edge(snapstate.SnapSetupEdge)
		c.Assert(err, IsNil)
		c.Assert(snapsupTask.Kind(), Equals, "setup-profiles")
		c.Assert(snapsupTask.Has("component-setup-tasks"), Equals, true)
	}

}

func (s *snapmgrTestSuite) mockComponentResources(sizes map[string]int64) {
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, len(sizes))
		for name, size := range sizes {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + name,
					Size:        size,
				},
				Name:      name,
				Revision:  3,
				Type:      "component/standard",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = make(map[string]*snap.Component, len(sizes))
		for name := range sizes {
			info.Components[name] = &snap.Component{
				Type: snap.StandardComponent,
				Name: name,
			}
		}
		return nil
	}
}

func (s *snapmgrTestSuite) TestInstallComponentsDiskSpace(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponents(c, snapName, snapRev, map[string]string{
		"comp-1": "standard",
		"comp-2": "standard",
	})

	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, sz uint64) error {
		c.Check(path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
		requiredSizes = append(requiredSizes, sz)
		return nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)
	s.mockComponentResources(map[string]int64{"comp-1": 100, "comp-2": 200})

	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", "1000")
	tr.Commit()

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"comp-1", "comp-2"}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	c.Check(requiredSizes, DeepEquals, []uint64{1300})
}

func (s *snapmgrTestSuite) TestInstallComponentsDiskSpaceError(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponents(c, snapName, snapRev, map[string]string{
		"comp-1": "standard",
	})

	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)
	s.mockComponentResources(map[string]int64{"comp-1": 100})

	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation)
	tr.Commit()

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"comp-1"}, info, nil, snapstate.Options{})
	diskSpaceErr, ok := err.(*snapstate.InsufficientSpaceError)
	c.Assert(ok, Equals, true, Commentf("unexpected error: %v", err))
	c.Check(diskSpaceErr, ErrorMatches, `insufficient space in .* to perform "install" change for the following snaps: some-snap`)
	c.Check(diskSpaceErr.Path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
	c.Check(diskSpaceErr.Snaps, DeepEquals, []naming.InstanceName{"some-snap"})
	c.Check(diskSpaceErr.ChangeKind, Equals, "install")

	// no tasks are created
	c.Check(s.state.TaskCount(), Equals, 0)
}

func (s *snapmgrTestSuite) TestInstallComponentsDiskSpaceCheckSkippedIfReservationUnset(c *C) {
	const snapName = "some-snap"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponents(c, snapName, snapRev, map[string]string{
		"comp-1": "standard",
	})

	var checkFreeSpaceCalls int
	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		checkFreeSpaceCalls++
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)
	s.mockComponentResources(map[string]int64{"comp-1": 100})

	_, err := snapstate.InstallComponents(context.TODO(), s.state, []string{"comp-1"}, info, nil, snapstate.Options{})
	c.Assert(err, IsNil)
	c.Check(checkFreeSpaceCalls, Equals, 0)
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentDiskSpace(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	fi, err := os.Stat(compPath)
	c.Assert(err, IsNil)

	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, sz uint64) error {
		c.Check(path, Equals, filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd"))
		requiredSizes = append(requiredSizes, sz)
		return nil
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", "1000")
	tr.Commit()

	csi := snap.NewComponentSideInfo(naming.NewComponentRef(snapName, compName), snap.R(33))
	_, err = snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info, snapstate.Options{})
	c.Assert(err, IsNil)
	c.Check(requiredSizes, DeepEquals, []uint64{uint64(fi.Size()) + 1000})
}

func (s *snapmgrTestSuite) TestInstallComponentPathsSingleComponentDiskSpaceError(c *C) {
	const snapName = "mysnap"
	const compName = "mycomp"
	snapRev := snap.R(1)
	info := createTestSnapInfoForComponent(c, snapName, snapRev, compName)
	_, compPath := createTestComponent(c, snapName, compName, info)

	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	setStateWithOneSnap(s.state, snapName, snapRev)

	tr := config.NewTransaction(s.state)
	tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation)
	tr.Commit()

	csi := snap.NewComponentSideInfo(naming.NewComponentRef(snapName, compName), snap.R(33))
	_, err := snapstate.InstallComponentPaths(s.state, []snapstate.PathComponent{{SideInfo: csi, Path: compPath}}, info, snapstate.Options{})
	diskSpaceErr, ok := err.(*snapstate.InsufficientSpaceError)
	c.Assert(ok, Equals, true, Commentf("unexpected error: %v", err))
	c.Check(diskSpaceErr, ErrorMatches, `insufficient space in .* to perform "install" change for the following snaps: mysnap`)
	c.Check(diskSpaceErr.Snaps, DeepEquals, []naming.InstanceName{"mysnap"})
	c.Check(s.state.TaskCount(), Equals, 0)
}
