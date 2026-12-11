// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2024 Canonical Ltd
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
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/sequence"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snaptest"
	. "gopkg.in/check.v1"
)

type handlersComponentsSuite struct {
	baseHandlerSuite
}

var _ = Suite(&handlersComponentsSuite{})

func (s *handlersComponentsSuite) SetUpTest(c *C) {
	s.baseHandlerSuite.SetUpTest(c)
	s.AddCleanup(snapstatetest.MockDeviceModel(DefaultModel()))
}

func (s *handlersComponentsSuite) TestComponentSetupTaskFirstTask(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// make a new task which will be the component-setup-task for
	// other tasks and write a ComponentSetup to it
	t := s.state.NewTask("prepare-component", "test")
	const snapName = "mysnap"
	const compName = "mycomp"
	compRev := snap.R(7)
	cref := naming.NewComponentRef(snapName, compName)
	csi := snap.NewComponentSideInfo(cref, compRev)
	compsup := snapstate.NewComponentSetup(csi, snap.KernelModulesComponent, "")
	t.Set("component-setup", compsup)
	s.state.NewChange("sample", "...").AddTask(t)

	// Check that the returned task contains the data
	setupTask, err := snapstate.ComponentSetupTask(t)
	c.Assert(err, IsNil)
	var newcompsup snapstate.ComponentSetup
	err = setupTask.Get("component-setup", &newcompsup)
	c.Assert(err, IsNil)
}

func (s *handlersComponentsSuite) TestComponentsAwaitingRelink(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	for _, layout := range []string{"direct", "reference", "batch"} {
		change := s.state.NewChange("test", "component rollback")
		profiles := s.state.NewTask("setup-profiles", "profiles")
		profiles.Set("snap-setup", snapstate.SnapSetup{
			SideInfo:                    &snap.SideInfo{RealName: "mysnap", Revision: snap.R(1)},
			ComponentExclusiveOperation: true,
		})
		change.AddTask(profiles)
		setup := profiles
		if layout != "direct" {
			setup = s.state.NewTask("prepare-component", "setup")
			setup.Set("snap-setup-task", profiles.ID())
			change.AddTask(setup)
		}
		ref := naming.NewComponentRef("mysnap", "mycomp")
		setup.Set("component-setup", snapstate.NewComponentSetup(snap.NewComponentSideInfo(ref, snap.R(2)), snap.StandardComponent, ""))
		old := sequence.NewComponentState(snap.NewComponentSideInfo(ref, snap.R(1)), snap.StandardComponent)
		switch layout {
		case "reference":
			profiles.Set("component-setup-task", setup.ID())
		case "batch":
			profiles.Set("component-setup-tasks", []string{setup.ID()})
		}
		// Additions have no saved old component, in any metadata layout.
		components, err := snapstate.ComponentsAwaitingRelink(profiles)
		c.Assert(err, IsNil)
		c.Check(components, HasLen, 0)
		setup.Set("unlinked-component", old)
		components, err = snapstate.ComponentsAwaitingRelink(profiles)
		c.Assert(err, IsNil)
		c.Check(components, DeepEquals, []*sequence.ComponentState{old}, Commentf("layout: %s", layout))
	}
}

func (s *handlersComponentsSuite) TestComponentsAwaitingRelinkRequiresComponentOnlyOperation(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	profiles := s.state.NewTask("setup-profiles", "profiles")
	// Leave ComponentExclusiveOperation unset
	profiles.Set("snap-setup", snapstate.SnapSetup{
		SideInfo: &snap.SideInfo{RealName: "mysnap", Revision: snap.R(1)},
	})
	_, err := snapstate.ComponentsAwaitingRelink(profiles)
	c.Assert(err, ErrorMatches, "internal error: cannot find components awaiting relink for a non-component-only operation")
}

func (s *handlersComponentsSuite) TestComponentsAwaitingRelinkMixedBatch(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	change := s.state.NewChange("test", "mixed component rollback")
	snapsupTask := s.state.NewTask("prepare-snap", "snap setup")
	snapsupTask.Set("snap-setup", snapstate.SnapSetup{ComponentExclusiveOperation: true})
	change.AddTask(snapsupTask)
	profiles := s.state.NewTask("setup-profiles", "profiles")
	change.AddTask(profiles)
	// Resolve the batch through the snap setup task rather than directly.
	profiles.Set("snap-setup-task", snapsupTask.ID())
	var setupIDs []string
	var expected []*sequence.ComponentState
	for _, name := range []string{"replacement-one", "addition", "replacement-two"} {
		setup := s.state.NewTask("prepare-component", "setup")
		change.AddTask(setup)
		ref := naming.NewComponentRef("mysnap", name)
		setup.Set("component-setup", snapstate.NewComponentSetup(snap.NewComponentSideInfo(ref, snap.R(2)), snap.StandardComponent, ""))
		setupIDs = append(setupIDs, setup.ID())
		if name != "addition" {
			old := sequence.NewComponentState(snap.NewComponentSideInfo(ref, snap.R(1)), snap.StandardComponent)
			setup.Set("unlinked-component", old)
			expected = append(expected, old)
		}
	}
	snapsupTask.Set("component-setup-tasks", setupIDs)
	components, err := snapstate.ComponentsAwaitingRelink(profiles)
	c.Assert(err, IsNil)
	c.Check(components, DeepEquals, expected)

	// Malformed undo metadata must not be mistaken for a component addition.
	s.state.Task(setupIDs[1]).Set("unlinked-component", "invalid")
	_, err = snapstate.ComponentsAwaitingRelink(profiles)
	c.Assert(err, NotNil)
}

func (s *handlersComponentsSuite) TestComponentSetupTaskLaterTask(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	t := s.state.NewTask("prepare-component", "test")

	const snapName = "mysnap"
	const compName = "mycomp"
	compRev := snap.R(7)
	cref := naming.NewComponentRef(snapName, compName)
	csi := snap.NewComponentSideInfo(cref, compRev)
	compsup := snapstate.NewComponentSetup(csi, snap.KernelModulesComponent, "")
	// setup component-setup for the first task
	t.Set("component-setup", compsup)

	// make a new task and reference the first one in component-setup-task
	t2 := s.state.NewTask("next-task-comp", "test2")
	t2.Set("component-setup-task", t.ID())

	chg := s.state.NewChange("sample", "...")
	chg.AddTask(t)
	chg.AddTask(t2)

	// Check that the returned task contains the data
	setupTask, err := snapstate.ComponentSetupTask(t2)
	c.Assert(err, IsNil)
	var newcompsup snapstate.ComponentSetup
	err = setupTask.Get("component-setup", &newcompsup)
	c.Assert(err, IsNil)
	// and is the expected task
	c.Assert(setupTask.ID(), Equals, t.ID())
}

func (s *handlersComponentsSuite) TestComponentSetupsForTaskComponentInstall(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	t := s.state.NewTask("prepare-component", "test")

	const snapName = "mysnap"
	const compName = "mycomp"
	compRev := snap.R(7)
	cref := naming.NewComponentRef(snapName, compName)
	csi := snap.NewComponentSideInfo(cref, compRev)
	compsup := snapstate.NewComponentSetup(csi, snap.KernelModulesComponent, "")
	// setup component-setup for the first task
	t.Set("component-setup", compsup)
	t.Set("snap-setup", snapstate.SnapSetup{
		Version: "1.0",
	})

	// make a new task and reference the first one in component-setup-task
	t2 := s.state.NewTask("next-task-comp", "test2")
	t2.Set("component-setup-task", t.ID())
	t2.Set("snap-setup-task", t.ID())

	chg := s.state.NewChange("sample", "...")
	chg.AddTask(t)
	chg.AddTask(t2)

	t2.SetStatus(state.DoingStatus)
	t.SetStatus(state.DoingStatus)

	setups, err := snapstate.ComponentSetupsForTask(t2)
	c.Assert(err, IsNil)

	c.Assert(setups, HasLen, 1)
	c.Check(setups[0], DeepEquals, compsup)

	setups, err = snapstate.ComponentSetupsForTask(t)
	c.Assert(err, IsNil)

	c.Assert(setups, HasLen, 1)
	c.Check(setups[0], DeepEquals, compsup)
}

func (s *handlersComponentsSuite) TestComponentSetupsForTaskSnapWithoutComponents(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	t := s.state.NewTask("prepare-component", "test")

	t.Set("snap-setup", snapstate.SnapSetup{
		Version: "1.0",
	})

	// make a new task and reference the first one in component-setup-task
	t2 := s.state.NewTask("next-task-comp", "test2")
	t2.Set("snap-setup-task", t.ID())

	chg := s.state.NewChange("sample", "...")
	chg.AddTask(t)
	chg.AddTask(t2)

	setups, err := snapstate.ComponentSetupsForTask(t2)
	c.Assert(err, IsNil)

	c.Check(setups, HasLen, 0)

	setups, err = snapstate.ComponentSetupsForTask(t)
	c.Assert(err, IsNil)

	c.Check(setups, HasLen, 0)
}

func (s *handlersComponentsSuite) TestComponentInfoFromComponentSetup(c *C) {
	s.testComponentInfoFromComponentSetup(c, "key")
}

func (s *handlersComponentsSuite) TestComponentInfoFromComponentSetupInstance(c *C) {
	s.testComponentInfoFromComponentSetup(c, "")
}

func (s *handlersComponentsSuite) testComponentInfoFromComponentSetup(c *C, instanceKey string) {
	const snapName = "mysnap"
	const compName = "mycomp"
	compRev := snap.R(7)
	cref := naming.NewComponentRef(snapName, compName)
	csi := snap.NewComponentSideInfo(cref, compRev)

	info := &snap.Info{
		SideInfo: snap.SideInfo{
			RealName: snapName,
			Revision: snap.R(2),
		},
		InstanceKey: instanceKey,
		Components: map[string]*snap.Component{
			"mycomp": {
				Type: snap.StandardComponent,
				Name: compName,
			},
		},
	}

	realCompInfo := snaptest.MockComponent(c, "component: mysnap+mycomp\ntype: standard\nversion: 1", info, *csi)
	_ = realCompInfo

	compsup := snapstate.NewComponentSetup(csi, snap.KernelModulesComponent, "")

	compInfo, err := snapstate.ComponentInfoFromComponentSetup(compsup, info)
	c.Assert(err, IsNil)

	c.Check(compInfo.Component, Equals, cref)
	c.Check(compInfo.Type, Equals, snap.StandardComponent)
	c.Check(compInfo.ComponentSideInfo.Revision, Equals, compRev)
}
