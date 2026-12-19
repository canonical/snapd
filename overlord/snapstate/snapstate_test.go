// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2016-2022 Canonical Ltd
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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	. "gopkg.in/check.v1"
	"gopkg.in/tomb.v2"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/bootloader"
	"github.com/snapcore/snapd/bootloader/bootloadertest"
	"github.com/snapcore/snapd/cmd/snaplock/runinhibit"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/dirs/dirstest"
	"github.com/snapcore/snapd/gadget"
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/osutil/squashfs"
	"github.com/snapcore/snapd/overlord"
	"github.com/snapcore/snapd/overlord/auth"
	"github.com/snapcore/snapd/overlord/dot/dottest"
	"github.com/snapcore/snapd/strutil"

	// So it registers Configure.
	_ "github.com/snapcore/snapd/overlord/configstate"
	"github.com/snapcore/snapd/overlord/configstate/config"
	"github.com/snapcore/snapd/overlord/hookstate"
	"github.com/snapcore/snapd/overlord/ifacestate/ifacerepo"
	"github.com/snapcore/snapd/overlord/restart"
	"github.com/snapcore/snapd/overlord/servicestate"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/backend"
	"github.com/snapcore/snapd/overlord/snapstate/sequence"
	"github.com/snapcore/snapd/overlord/snapstate/snapstatetest"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/overlord/swfeats/swfeatstest"
	"github.com/snapcore/snapd/release"
	"github.com/snapcore/snapd/sandbox"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/integrity"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/snapdenv"
	"github.com/snapcore/snapd/store"
	"github.com/snapcore/snapd/systemd"
	"github.com/snapcore/snapd/testutil"
	"github.com/snapcore/snapd/timeutil"
	"github.com/snapcore/snapd/wrappers"
)

func TestSnapManager(t *testing.T) { TestingT(t) }

type observedSeedRefreshCandidates struct {
	initial       [][]snapstate.SeedRefreshCandidate
	prerequisites []snapstate.SeedRefreshCandidate
	evictions     []snapstate.SeedRefreshEvictionPolicy
}

func mockSeedRefreshHooks(triggers []string) (*observedSeedRefreshCandidates, func()) {
	oldCreateSeedRefreshTasks := snapstate.CreateSeedRefreshTasks
	oldPendingSeedRefreshTasks := snapstate.PendingSeedRefreshTasks
	oldUpdateSeedRefreshChange := snapstate.UpdateSeedRefreshChange
	triggered := make(map[string]bool, len(triggers))
	for _, instanceName := range triggers {
		triggered[instanceName] = true
	}

	var observed observedSeedRefreshCandidates
	var currentSeedTS *snapstate.SeedRefreshTasks

	snapstate.CreateSeedRefreshTasks = func(st *state.State, _ snapstate.DeviceContext, candidates []snapstate.SeedRefreshCandidate, eviction snapstate.SeedRefreshEvictionPolicy) (*snapstate.SeedRefreshTasks, map[string]bool, error) {
		observed.initial = append(observed.initial, candidates)
		observed.evictions = append(observed.evictions, eviction)

		added := make(map[string]bool, len(candidates))
		for _, candidate := range candidates {
			if !triggered[candidate.InstanceName.String()] {
				continue
			}

			added[candidate.InstanceName.String()] = true
		}
		if len(added) == 0 {
			return nil, nil, nil
		}

		create := st.NewTask("create-recovery-system", "Create recovery system")
		restart.MarkTaskAsRestartBoundary(create, restart.RestartBoundaryDirectionDo)

		finalize := st.NewTask("finalize-recovery-system", "Finalize recovery system")
		finalize.WaitFor(create)
		finalize.Set("recovery-system-setup-task", create.ID())

		currentSeedTS = &snapstate.SeedRefreshTasks{
			Create:   create,
			Finalize: finalize,
		}
		return currentSeedTS, added, nil
	}

	snapstate.PendingSeedRefreshTasks = func(ts *state.TaskSet) (*snapstate.SeedRefreshTasks, error) {
		if currentSeedTS == nil {
			return nil, nil
		}

		for _, t := range ts.Tasks() {
			if t.ID() != currentSeedTS.Finalize.ID() || t.Status().Ready() {
				continue
			}

			if currentSeedTS.Create.Status() != state.DoStatus {
				return nil, fmt.Errorf("internal error: seed-refresh creation task has already started with status %s while finalization is still pending", currentSeedTS.Create.Status())
			}
			return currentSeedTS, nil
		}

		return nil, nil
	}

	snapstate.UpdateSeedRefreshChange = func(seedTS *snapstate.SeedRefreshTasks, _ snapstate.DeviceContext, candidate snapstate.SeedRefreshCandidate) (added bool, err error) {
		observed.prerequisites = append(observed.prerequisites, candidate)

		if !triggered[candidate.InstanceName.String()] {
			return false, nil
		}

		if seedTS == nil {
			return false, fmt.Errorf("missing recovery-system tasks")
		}

		return true, nil
	}

	return &observed, func() {
		snapstate.CreateSeedRefreshTasks = oldCreateSeedRefreshTasks
		snapstate.PendingSeedRefreshTasks = oldPendingSeedRefreshTasks
		snapstate.UpdateSeedRefreshChange = oldUpdateSeedRefreshChange
	}
}

type snapmgrBaseTest struct {
	testutil.BaseTest
	o       *overlord.Overlord
	state   *state.State
	se      *overlord.StateEngine
	snapmgr *snapstate.SnapManager

	fakeBackend *fakeSnappyBackend
	fakeStore   *fakeStore

	bl *bootloadertest.MockBootloader

	user  *auth.UserState
	user2 *auth.UserState
	user3 *auth.UserState

	restarts map[string]int

	restartHandler func(restart.RestartType)
}

// state must be locked by caller
func (s *snapmgrBaseTest) settle(c *C) {
	c.Logf(">>> settle start")
	defer c.Logf("<<< settle end")
	s.state.Unlock()
	defer s.state.Lock()

	requestedRestart := restart.RestartUnset
	s.restartHandler = func(rt restart.RestartType) {
		c.Logf("restart handler, requested kind: %v", rt)
		requestedRestart = rt
	}

	err := s.o.SettleWithBreakCondition(testutil.HostScaledTimeout(10*time.Second),
		func() bool {
			return requestedRestart != restart.RestartUnset
		})
	if err != nil {
		s.state.Lock()
		defer s.state.Unlock()
		c.Error(err)
		s.logTasks(c)
		c.FailNow()
	}
}

func (s *snapmgrBaseTest) logTasks(c *C) {
	for _, chg := range s.state.Changes() {
		c.Logf("\nChange %q (%s):", chg.Summary(), chg.Status())

		for _, t := range chg.Tasks() {
			c.Logf("  %s - %s", t.Summary(), t.Status())

			if t.Status() == state.ErrorStatus {
				c.Logf("    %s", strings.Join(t.Log(), "    \n"))
			}
		}
	}
}

var fakeRevDateEpoch = time.Date(2018, 1, 0, 0, 0, 0, 0, time.UTC)

func (s *snapmgrBaseTest) mockSystemctlCallsUpdateMounts(c *C) (restore func()) {
	r := systemd.MockSystemctl(func(args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "daemon-reload" {
			return []byte(""), nil
		}
		if len(args) == 3 && args[0] == "--no-reload" && args[1] == "enable" {
			return []byte(""), nil
		}
		if len(args) == 4 && args[0] == "--root" && args[2] == "enable" {
			// This command is run on preseeding
			return []byte(""), nil
		}
		if len(args) == 2 && args[0] == "restart" {
			value, ok := s.restarts[args[1]]
			if ok {
				s.restarts[args[1]] = value + 1
			}
			return []byte(""), nil
		}
		c.Errorf("unexpected and unhandled systemctl command: %+v", args)
		return nil, fmt.Errorf("broken test")
	})

	return r
}

func (s *snapmgrBaseTest) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	rd := c.MkDir()
	dirstest.MustMockCanonicalSnapMountDir(rd)
	dirs.SetRootDir(rd)

	s.o = overlord.Mock()
	s.state = s.o.State()
	s.state.Lock()
	_, err := restart.Manager(s.state, "boot-id-0", snapstatetest.MockRestartHandler(func(rt restart.RestartType, _ restart.RestartReason) {
		if s.restartHandler != nil {
			c.Logf("call test restart handler for restart type: %v", rt)
			s.restartHandler(rt)
		}
	}))

	s.state.Unlock()
	c.Assert(err, IsNil)

	s.BaseTest.AddCleanup(snap.MockSanitizePlugsSlots(func(snapInfo *snap.Info) {}))

	restoreCheckFreeSpace := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error { return nil })
	s.AddCleanup(restoreCheckFreeSpace)

	s.fakeBackend = &fakeSnappyBackend{}
	s.fakeBackend.emptyContainer = emptyContainer(c)
	s.fakeStore = &fakeStore{
		fakeCurrentProgress: 75,
		fakeTotalProgress:   100,
		fakeBackend:         s.fakeBackend,
		state:               s.state,
		downloadError:       make(map[string]error),
		refreshRevnos:       make(map[string]snap.Revision),
		idsToNames:          make(map[string]string),
		namesToAssertedIDs:  make(map[string]string),
		expectedDefaultDownloadOpts: &store.DownloadOptions{
			LeavePartialOnError: true,
		},
	}

	// make tests work consistently also in containers
	s.AddCleanup(squashfs.MockNeedsFuse(false))

	// setup a bootloader for policy and boot
	s.bl = bootloadertest.Mock("mock", c.MkDir())
	bootloader.Force(s.bl)
	s.AddCleanup(func() { bootloader.Force(nil) })

	oldSetupInstallHook := snapstate.SetupInstallHook
	oldSetupInstallComponentHook := snapstate.SetupInstallComponentHook
	oldSetupPostRefreshComponentHook := snapstate.SetupPostRefreshComponentHook
	oldSetupPreRefreshComponentHook := snapstate.SetupPreRefreshComponentHook
	oldSetupRemoveComponentHook := snapstate.SetupRemoveComponentHook
	oldSetupPreRefreshHook := snapstate.SetupPreRefreshHook
	oldSetupPostRefreshHook := snapstate.SetupPostRefreshHook
	oldSetupRemoveHook := snapstate.SetupRemoveHook
	oldSnapServiceOptions := snapstate.SnapServiceOptions
	oldEnsureSnapAbsentFromQuotaGroup := snapstate.EnsureSnapAbsentFromQuotaGroup
	snapstate.SetupInstallHook = hookstate.SetupInstallHook
	snapstate.SetupInstallComponentHook = hookstate.SetupInstallComponentHook
	snapstate.SetupPostRefreshComponentHook = hookstate.SetupPostRefreshComponentHook
	snapstate.SetupPreRefreshComponentHook = hookstate.SetupPreRefreshComponentHook
	snapstate.SetupPreRefreshHook = hookstate.SetupPreRefreshHook
	snapstate.SetupPostRefreshHook = hookstate.SetupPostRefreshHook
	snapstate.SetupRemoveHook = hookstate.SetupRemoveHook
	snapstate.SnapServiceOptions = servicestate.SnapServiceOptions
	snapstate.EnsureSnapAbsentFromQuotaGroup = servicestate.EnsureSnapAbsentFromQuota
	s.AddCleanup(snapstate.MockCheckSeedRefreshRemove(func(*state.State, snapstate.SeedRefreshCandidate, snapstate.DeviceContext) error { return nil }))
	_, restore := mockSeedRefreshHooks(nil)
	s.AddCleanup(restore)

	restore = snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		return snapasserts.NewValidationSets(), nil
	})
	s.AddCleanup(restore)

	s.snapmgr, err = snapstate.Manager(s.state, s.o.TaskRunner())
	c.Assert(err, IsNil)
	s.o.TaskRunner().AddHandler("update-cert-db", func(_ *state.Task, _ *tomb.Tomb) error {
		return nil
	}, nil)

	AddForeignTaskHandlers(s.o.TaskRunner(), s.fakeBackend)

	snapstate.SetSnapManagerBackend(s.snapmgr, s.fakeBackend)
	// set next cleanup to future, so cleanup doesn't run in tests
	snapstate.SetStoreCacheCleanNext(s.snapmgr, time.Now().Add(time.Hour))

	s.o.AddManager(s.snapmgr)
	s.o.AddManager(s.o.TaskRunner())
	s.se = s.o.StateEngine()
	c.Assert(s.o.StartUp(), IsNil)
	s.BaseTest.AddCleanup(func() { s.o.Stop() })

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(s.fakeBackend.ReadInfo))
	s.BaseTest.AddCleanup(snapstate.MockOpenSnapFile(s.fakeBackend.OpenSnapFile))
	revDate := func(info *snap.Info) time.Time {
		if info.Revision.Local() {
			panic("no local revision should reach revisionDate")
		}
		// for convenience a date derived from the revision
		return fakeRevDateEpoch.AddDate(0, 0, info.Revision.N)
	}
	s.BaseTest.AddCleanup(snapstate.MockRevisionDate(revDate))

	s.BaseTest.AddCleanup(func() {
		snapstate.SetupInstallHook = oldSetupInstallHook
		snapstate.SetupInstallComponentHook = oldSetupInstallComponentHook
		snapstate.SetupPostRefreshComponentHook = oldSetupPostRefreshComponentHook
		snapstate.SetupPreRefreshComponentHook = oldSetupPreRefreshComponentHook
		snapstate.SetupRemoveComponentHook = oldSetupRemoveComponentHook
		snapstate.SetupPreRefreshHook = oldSetupPreRefreshHook
		snapstate.SetupPostRefreshHook = oldSetupPostRefreshHook
		snapstate.SetupRemoveHook = oldSetupRemoveHook
		snapstate.SnapServiceOptions = oldSnapServiceOptions
		snapstate.EnsureSnapAbsentFromQuotaGroup = oldEnsureSnapAbsentFromQuotaGroup

		dirs.SetRootDir("/")
	})

	s.BaseTest.AddCleanup(snapstate.MockReRefreshRetryTimeout(time.Second / 200))
	s.BaseTest.AddCleanup(snapstate.MockReRefreshUpdateMany(func(context.Context, *state.State, []naming.InstanceName, []*snapstate.RevisionOptions, int, snapstate.UpdateFilter, *snapstate.Flags, string) ([]string, *snapstate.UpdateTaskSets, error) {
		return nil, nil, nil
	}))

	oldEstimateSnapshotSize := snapstate.EstimateSnapshotSize
	snapstate.EstimateSnapshotSize = func(st *state.State, instanceName string, users []string) (uint64, error) {
		return 1, nil
	}
	restoreInstallSize := snapstate.MockInstallSize(func(st *state.State, snaps []snapstate.MinimalInstallInfo, userID int, prqt snapstate.PrereqTracker) (uint64, error) {
		return 0, nil
	})
	s.AddCleanup(restoreInstallSize)

	oldAutomaticSnapshot := snapstate.AutomaticSnapshot
	snapstate.AutomaticSnapshot = func(st *state.State, instanceName string) (ts *state.TaskSet, err error) {
		task := st.NewTask("save-snapshot", "...")
		ts = state.NewTaskSet(task)
		return ts, nil
	}

	oldAutomaticSnapshotExpiration := snapstate.AutomaticSnapshotExpiration
	snapstate.AutomaticSnapshotExpiration = func(st *state.State) (time.Duration, error) { return 1, nil }
	s.BaseTest.AddCleanup(func() {
		snapstate.EstimateSnapshotSize = oldEstimateSnapshotSize
		snapstate.AutomaticSnapshot = oldAutomaticSnapshot
		snapstate.AutomaticSnapshotExpiration = oldAutomaticSnapshotExpiration
	})

	s.state.Lock()
	snapstate.ReplaceStore(s.state, s.fakeStore)
	s.user, err = auth.NewUser(s.state, auth.NewUserParams{
		Username:   "username",
		Email:      "email@test.com",
		Macaroon:   "macaroon",
		Discharges: []string{"discharge"},
	})
	c.Assert(err, IsNil)
	s.user2, err = auth.NewUser(s.state, auth.NewUserParams{
		Username:   "username2",
		Email:      "email2@test.com",
		Macaroon:   "macaroon2",
		Discharges: []string{"discharge2"},
	})
	c.Assert(err, IsNil)
	// 3 has no store auth
	s.user3, err = auth.NewUser(s.state, auth.NewUserParams{
		Username:   "username3",
		Email:      "email2@test.com",
		Macaroon:   "",
		Discharges: nil,
	})
	c.Assert(err, IsNil)

	s.state.Set("seeded", true)
	s.state.Set("seed-time", time.Now())

	r := snapstatetest.MockDeviceModel(DefaultModel())
	s.BaseTest.AddCleanup(r)

	s.state.Set("refresh-privacy-key", "privacy-key")
	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "os",
	})
	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})

	// commonly used revisions in tests
	defaultInfoFile := `
VERSION=2.54.3+g1.479e745-dirty
SNAPD_APPARMOR_REEXEC=1
`
	for _, snapName := range []string{"snapd", "core"} {
		for _, rev := range []string{"1", "11"} {
			infoFile := filepath.Join(dirs.SnapMountDir, snapName, rev, dirs.CoreLibExecDir, "info")
			err = os.MkdirAll(filepath.Dir(infoFile), 0755)
			c.Assert(err, IsNil)
			err = os.WriteFile(infoFile, []byte(defaultInfoFile), 0644)
			c.Assert(err, IsNil)
		}
	}

	repo := interfaces.NewRepository()
	ifacerepo.Replace(s.state, repo)
	s.state.Unlock()

	snapstate.AutoAliases = func(*state.State, *snap.Info) (map[string]string, error) {
		return nil, nil
	}

	s.AddCleanup(snapstate.MockSecurityProfilesDiscardLate(func(instanceName naming.InstanceName, rev snap.Revision, typ snap.Type) error {
		return nil
	}))
	s.AddCleanup(osutil.MockMountInfo(""))

	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		tsk := st.NewTask("mock-process-delayed-security-backend-effects", "Process delayed security backend effects")
		tsk.Set("mock-monitored-lanes", lanes)
		tsk.Set("mock-apply-in-lane", joinLane)
		return state.NewTaskSet(tsk)
	}))

	s.restarts = make(map[string]int)
	s.AddCleanup(s.mockSystemctlCallsUpdateMounts(c))

	restore = dottest.RegisterChangeExporter(c, s.state)
	s.AddCleanup(restore)

	s.AddCleanup(snapstate.MockValidatedIntegrityData(func(st *state.State, snapID string, rev snap.Revision) (*integrity.IntegrityDataParams, error) {
		return nil, integrity.ErrNoIntegrityDataFoundInRevision
	}))
}

func (s *snapmgrBaseTest) TearDownTest(c *C) {
	// the background catalog refresh must not outlive the test's root dir
	snapstate.StopCatalogRefresh(s.snapmgr)
	s.BaseTest.TearDownTest(c)
	snapstate.ValidateRefreshes = nil
	snapstate.AutoAliases = nil
	snapstate.CanAutoRefresh = nil
}

func (s *snapmgrTestSuite) TestDiskSpaceReservation(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, tc := range []struct {
		description string
		configured  bool
		value       any
		expected    uint64
		isSet       bool
	}{
		{description: "unset", isSet: false},
		{description: "nil", configured: true, value: nil, isSet: false},
		{description: "invalid", configured: true, value: "invalid", expected: snapstate.FallbackDiskSpaceReservation, isSet: true},
		{description: "numeric bytes", configured: true, value: 2048, expected: 2048, isSet: true},
		{description: "string bytes", configured: true, value: "4096", expected: 4096, isSet: true},
		{description: "quantity", configured: true, value: "1G", expected: 1024 * 1024 * 1024, isSet: true},
		{description: "zero", configured: true, value: 0, expected: 0, isSet: true},
	} {
		tr := config.NewTransaction(s.state)
		if tc.configured {
			c.Assert(tr.Set("core", "disk-reservation.size", tc.value), IsNil)
		}

		reservation, isSet := snapstate.DiskSpaceReservation(tr)
		c.Check(isSet, Equals, tc.isSet, Commentf(tc.description))
		c.Check(reservation, Equals, tc.expected, Commentf(tc.description))
	}
}

func (s *snapmgrTestSuite) TestCheckForAvailableSpace(c *C) {
	rootDir := c.MkDir()
	for _, tc := range []struct {
		description string
		totalSize   uint64
		reservation uint64
		expected    uint64
		err         string
	}{
		{description: "reservation", totalSize: 1024, reservation: 2048, expected: 3072},
		{description: "zero reservation", totalSize: 1024, expected: 1024},
		{description: "maximum required space", totalSize: ^uint64(0) - 1, reservation: 1, expected: ^uint64(0)},
		{description: "overflow", totalSize: ^uint64(0), reservation: 1, err: "cannot calculate required disk space: size overflow"},
	} {
		checkCalls := 0
		restore := snapstate.MockOsutilCheckFreeSpace(func(path string, size uint64) error {
			checkCalls++
			c.Check(path, Equals, rootDir, Commentf(tc.description))
			c.Check(size, Equals, tc.expected, Commentf(tc.description))
			return nil
		})
		err := snapstate.CheckForAvailableSpace(tc.totalSize, tc.reservation, []naming.InstanceName{naming.NewInstanceName(naming.SnapName("some-snap"), "")}, "install", rootDir, "")
		restore()
		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err, Commentf(tc.description))
			c.Check(checkCalls, Equals, 0, Commentf(tc.description))
			continue
		}

		c.Check(err, IsNil, Commentf(tc.description))
		c.Check(checkCalls, Equals, 1, Commentf(tc.description))
	}
}

func (s *snapmgrTestSuite) TestCheckForAvailableSpaceError(c *C) {
	rootDir := c.MkDir()
	instanceSnaps := []naming.InstanceName{naming.NewInstanceName(naming.SnapName("some-snap"), ""), naming.NewInstanceName(naming.SnapName("other-snap"), "")}
	noSpaceErr := &osutil.NotEnoughDiskSpaceError{}
	checkErr := errors.New("cannot check free space")
	for _, tc := range []struct {
		description   string
		checkError    error
		messagePrefix string
		expected      error
	}{
		{
			description: "insufficient space",
			checkError:  noSpaceErr,
			expected: &snapstate.InsufficientSpaceError{
				Path: rootDir, Snaps: instanceSnaps, ChangeKind: "remove",
			},
		},
		{
			description:   "insufficient space with prefix",
			checkError:    noSpaceErr,
			messagePrefix: "cannot create automatic snapshot",
			expected: &snapstate.InsufficientSpaceError{
				Path: rootDir, Snaps: instanceSnaps, ChangeKind: "remove",
				Message: fmt.Sprintf("cannot create automatic snapshot: %v", noSpaceErr),
			},
		},
		{
			description:   "other error is returned unchanged",
			checkError:    checkErr,
			messagePrefix: "cannot create automatic snapshot",
			expected:      checkErr,
		},
	} {
		restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
			return tc.checkError
		})
		err := snapstate.CheckForAvailableSpace(1024, 2048, instanceSnaps, "remove", rootDir, tc.messagePrefix)
		restore()
		c.Check(err, DeepEquals, tc.expected, Commentf(tc.description))
		if tc.checkError == checkErr {
			c.Check(err, Equals, checkErr, Commentf(tc.description))
		}
	}
}

type ForeignTaskTracker interface {
	ForeignTask(kind string, status state.Status, snapsup *snapstate.SnapSetup, compsup *snapstate.ComponentSetup) error
}

func AddForeignTaskHandlers(runner *state.TaskRunner, tracker ForeignTaskTracker) {
	// Add fake handlers for tasks handled by interfaces manager
	fakeHandler := func(task *state.Task, _ *tomb.Tomb) error {
		task.State().Lock()
		defer task.State().Unlock()
		kind := task.Kind()
		status := task.Status()
		snapsup, err := snapstate.TaskSnapSetup(task)
		if err != nil {
			return err
		}

		var compsup *snapstate.ComponentSetup
		if task.Has("component-setup") || task.Has("component-setup-task") {
			compsup, _, err = snapstate.TaskComponentSetup(task)
			if err != nil {
				return err
			}
		}

		return tracker.ForeignTask(kind, status, snapsup, compsup)
	}
	runner.AddHandler("setup-profiles", fakeHandler, fakeHandler)
	runner.AddHandler("auto-connect", fakeHandler, fakeHandler)
	runner.AddHandler("auto-disconnect", fakeHandler, nil)
	runner.AddHandler("remove-profiles", fakeHandler, fakeHandler)
	runner.AddHandler("discard-conns", fakeHandler, fakeHandler)
	runner.AddHandler("validate-snap", fakeHandler, nil)
	runner.AddHandler("validate-component", fakeHandler, nil)
	runner.AddHandler("transition-ubuntu-core", fakeHandler, nil)
	runner.AddHandler("update-gadget-assets", fakeHandler, nil)
	runner.AddHandler("update-managed-boot-config", fakeHandler, nil)

	runner.AddHandler("mock-process-delayed-security-backend-effects", func(task *state.Task, _ *tomb.Tomb) error {
		return nil
	}, nil)

	// Add handler to test full aborting of changes
	erroringHandler := func(task *state.Task, _ *tomb.Tomb) error {
		return errors.New("error out")
	}
	runner.AddHandler("error-trigger", erroringHandler, nil)

	runner.AddHandler("save-snapshot", func(task *state.Task, _ *tomb.Tomb) error {
		return nil
	}, nil)
	runner.AddHandler("run-hook", func(task *state.Task, _ *tomb.Tomb) error {
		return nil
	}, nil)
	runner.AddHandler("configure-snapd", func(t *state.Task, _ *tomb.Tomb) error {
		return nil
	}, nil)
}

type snapmgrTestSuite struct {
	snapmgrBaseTest
}

var _ = Suite(&snapmgrTestSuite{})

func (s *snapmgrTestSuite) TestCleanSnapStateGet(c *C) {
	snapst := snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "foo", Revision: snap.R(1)},
		}),
		Current:         snap.R(1),
		SnapType:        "os",
		TrackingChannel: "foo/stable",
		InstanceKey:     "bar",
	}

	s.state.Lock()

	defer s.state.Unlock()
	snapstate.Set(s.state, "no-instance-key", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	err := snapstate.Get(s.state, "bar", nil)
	c.Assert(err, ErrorMatches, "internal error: snapst is nil")

	err = snapstate.Get(s.state, "no-instance-key", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst, DeepEquals, snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})
}

func (s *snapmgrTestSuite) TestStore(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	sto := &store.Store{}
	snapstate.ReplaceStore(s.state, sto)
	store1 := snapstate.Store(s.state, nil)
	c.Check(store1, Equals, sto)

	// cached
	store2 := snapstate.Store(s.state, nil)
	c.Check(store2, Equals, sto)
}

func (s *snapmgrTestSuite) TestStoreWithDeviceContext(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	stoA := &store.Store{}
	snapstate.ReplaceStore(s.state, stoA)
	store1 := snapstate.Store(s.state, nil)
	c.Check(store1, Equals, stoA)

	stoB := &store.Store{}

	// cached
	store2 := snapstate.Store(s.state, &snapstatetest.TrivialDeviceContext{})
	c.Check(store2, Equals, stoA)

	// from context
	store3 := snapstate.Store(s.state, &snapstatetest.TrivialDeviceContext{CtxStore: stoB})
	c.Check(store3, Equals, stoB)
}

func (s *snapmgrTestSuite) TestUserFromUserID(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tests := []struct {
		ids     []int
		u       *auth.UserState
		invalid bool
	}{
		{[]int{0}, nil, false},
		{[]int{2}, s.user2, false},
		{[]int{99}, nil, true},
		{[]int{1, 99}, s.user, false},
		{[]int{99, 0}, nil, false},
		{[]int{99, 2}, s.user2, false},
		{[]int{99, 100}, nil, true},
	}

	for _, t := range tests {
		u, err := snapstate.UserFromUserID(s.state, t.ids...)
		c.Check(u, DeepEquals, t.u)
		if t.invalid {
			c.Check(err, Equals, auth.ErrInvalidUser)
		} else {
			c.Check(err, IsNil)
		}
	}
}

const (
	unlinkBefore = 1 << iota
	cleanupAfter
	runCoreConfigure
	doesReRefresh
	updatesGadget
	updatesGadgetAssets
	updatesBootConfig
	noConfigure
	noLastBeforeModificationsEdge
	preferInstalled
	localSnap
	localRevision
	needsKernelSetup
	isHybrid
	mockDelayedEffects
)

func taskKinds(tasks []*state.Task) []string {
	kinds := make([]string, len(tasks))
	for i, task := range tasks {
		k := task.Kind()
		if k == "run-hook" {
			var hooksup hookstate.HookSetup
			if err := task.Get("hook-setup", &hooksup); err != nil {
				panic(err)
			}
			k = fmt.Sprintf("%s[%s]", k, hooksup.Hook)
		}
		kinds[i] = k
	}
	return kinds
}

func verifyReRefreshTasks(c *C, ts *state.TaskSet) {
	c.Assert(ts.Tasks(), HasLen, 1)
	reRefresh := ts.Tasks()[0]
	c.Check(reRefresh.Kind(), Equals, "check-rerefresh")
	// nothing should wait on it
	c.Check(reRefresh.NumHaltTasks(), Equals, 0)
}

func verifyRemoveTasks(c *C, ts *state.TaskSet) {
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
	verifyUnlinkSnapReason(c, ts, "remove")
}

func verifyCoreRemoveTasks(c *C, ts *state.TaskSet) {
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
	verifyStopReason(c, ts, "remove")
	verifyUnlinkSnapReason(c, ts, "remove")
}

func checkIsAutoRefresh(c *C, tasks []*state.Task, expected bool) {
	for _, t := range tasks {
		if t.Kind() == "download-snap" {
			var snapsup snapstate.SnapSetup
			err := t.Get("snap-setup", &snapsup)
			c.Assert(err, IsNil)
			c.Check(snapsup.IsAutoRefresh, Equals, expected)
			return
		}
	}
	c.Fatalf("cannot find download-snap task in %v", tasks)
}

func checkIsContinuedAutoRefresh(c *C, tasks []*state.Task, expected bool) {
	for _, t := range tasks {
		if t.Kind() == "download-snap" {
			var snapsup snapstate.SnapSetup
			err := t.Get("snap-setup", &snapsup)
			c.Assert(err, IsNil)
			c.Check(snapsup.IsContinuedAutoRefresh, Equals, expected)
			return
		}
	}
	c.Fatalf("cannot find download-snap task in %v", tasks)
}

func (s *snapmgrTestSuite) TestLastIndexFindsLast(c *C) {
	snapst := &snapstate.SnapState{Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
		{Revision: snap.R(7)},
		{Revision: snap.R(11)},
		{Revision: snap.R(11)},
	})}
	c.Check(snapst.LastIndex(snap.R(11)), Equals, 2)
}

func (s *snapmgrTestSuite) TestSequenceSerialize(c *C) {
	si1 := &snap.SideInfo{RealName: "mysnap", SnapID: "snapid", Revision: snap.R(7)}
	si2 := &snap.SideInfo{RealName: "othersnap", SnapID: "otherid", Revision: snap.R(11)}

	// Without components
	snapst := &snapstate.SnapState{Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
		si1, si2,
	})}
	marshaled, err := json.Marshal(snapst)
	c.Assert(err, IsNil)
	c.Check(string(marshaled), Equals, `{"type":"","sequence":[{"name":"mysnap","snap-id":"snapid","revision":"7"},{"name":"othersnap","snap-id":"otherid","revision":"11"}],"current":"unset"}`)

	// With components
	snapst = &snapstate.SnapState{Sequence: snapstatetest.NewSequenceFromRevisionSideInfos([]*sequence.RevisionSideState{
		sequence.NewRevisionSideState(si1, []*sequence.ComponentState{
			sequence.NewComponentState(snap.NewComponentSideInfo(naming.NewComponentRef("mysnap", "mycomp"), snap.R(7)), snap.StandardComponent),
		}),
		sequence.NewRevisionSideState(si2, []*sequence.ComponentState{
			sequence.NewComponentState(snap.NewComponentSideInfo(naming.NewComponentRef("othersnap", "othercomp1"), snap.R(11)), snap.StandardComponent),
			sequence.NewComponentState(snap.NewComponentSideInfo(naming.NewComponentRef("othersnap", "othercomp2"), snap.R(14)), snap.StandardComponent),
		}),
	})}
	marshaled, err = json.Marshal(snapst)
	c.Assert(err, IsNil)
	c.Check(string(marshaled), Equals, `{"type":"","sequence":[{"name":"mysnap","snap-id":"snapid","revision":"7","components":[{"side-info":{"component":{"snap-name":"mysnap","component-name":"mycomp"},"revision":"7"},"type":"standard"}]},{"name":"othersnap","snap-id":"otherid","revision":"11","components":[{"side-info":{"component":{"snap-name":"othersnap","component-name":"othercomp1"},"revision":"11"},"type":"standard"},{"side-info":{"component":{"snap-name":"othersnap","component-name":"othercomp2"},"revision":"14"},"type":"standard"}]}],"current":"unset"}`)
}

func maybeMockClassicSupport(c *C) (restore func()) {
	if dirs.SupportsClassicConfinement() {
		return func() {}
	}

	d := filepath.Join(dirs.GlobalRootDir, "/var/lib/snapd/snap")
	err := os.MkdirAll(d, 0755)
	c.Assert(err, IsNil)
	snapSymlink := filepath.Join(dirs.GlobalRootDir, "snap")
	err = os.Symlink(d, snapSymlink)
	c.Assert(err, IsNil)

	return func() { os.Remove(snapSymlink) }
}

type fullFlags struct{ before, change, after, setup snapstate.Flags }

func (s *snapmgrTestSuite) testRevertTasksFullFlags(flags fullFlags, c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(7)},
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Flags:    flags.before,
		Current:  snap.R(11),
		SnapType: "app",
	})

	ts, err := snapstate.Revert(s.state, "some-snap", flags.change, "")
	c.Assert(err, IsNil)

	tasks := ts.Tasks()
	c.Assert(s.state.TaskCount(), Equals, len(tasks))
	c.Assert(taskKinds(tasks), DeepEquals, []string{
		"prerequisites",
		"prepare-snap",
		"prerequisites",
		"stop-snap-services",
		"remove-aliases",
		"unlink-current-snap",
		"setup-profiles",
		"link-snap",
		"auto-connect",
		"set-auto-aliases",
		"setup-aliases",
		"start-snap-services",
		"run-hook[configure]",
		"run-hook[check-health]",
	})
	// a revert is a special refresh
	verifyStopReason(c, ts, "refresh")

	snapsup, err := snapstate.TaskSnapSetup(tasks[0])
	c.Assert(err, IsNil)
	flags.setup.Revert = true
	c.Check(snapsup.Flags, Equals, flags.setup)
	c.Check(snapsup.Type, Equals, snap.TypeApp)
	c.Check(snapsup.Version, Equals, "some-snapVer")

	chg := s.state.NewChange("revert", "revert snap")
	chg.AddAll(ts)

	s.settle(c)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Flags, Equals, flags.after)
}

func (s *snapmgrTestSuite) testRevertTasks(flags snapstate.Flags, c *C) {
	s.testRevertTasksFullFlags(fullFlags{before: flags, change: flags, after: flags, setup: flags}, c)
}

func (s *snapmgrTestSuite) TestRevertTasks(c *C) {
	s.testRevertTasks(snapstate.Flags{}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksFromDevMode(c *C) {
	// the snap is installed in devmode, but the request to revert does not specify devmode
	s.testRevertTasksFullFlags(fullFlags{
		before: snapstate.Flags{DevMode: true}, // the snap is installed in devmode
		change: snapstate.Flags{},              // the request to revert does not specify devmode
		after:  snapstate.Flags{DevMode: true}, // the reverted snap is installed in devmode
		setup:  snapstate.Flags{DevMode: true}, // because setup said so
	}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksFromJailMode(c *C) {
	// the snap is installed in jailmode, but the request to revert does not specify jailmode
	s.testRevertTasksFullFlags(fullFlags{
		before: snapstate.Flags{JailMode: true}, // the snap is installed in jailmode
		change: snapstate.Flags{},               // the request to revert does not specify jailmode
		after:  snapstate.Flags{JailMode: true}, // the reverted snap is installed in jailmode
		setup:  snapstate.Flags{JailMode: true}, // because setup said so
	}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksFromClassic(c *C) {
	restore := maybeMockClassicSupport(c)
	defer restore()

	// the snap is installed in classic, but the request to revert does not specify classic
	s.testRevertTasksFullFlags(fullFlags{
		before: snapstate.Flags{Classic: true}, // the snap is installed in classic
		change: snapstate.Flags{},              // the request to revert does not specify classic
		after:  snapstate.Flags{Classic: true}, // the reverted snap is installed in classic
		setup:  snapstate.Flags{Classic: true}, // because setup said so
	}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksDevMode(c *C) {
	s.testRevertTasks(snapstate.Flags{DevMode: true}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksJailMode(c *C) {
	s.testRevertTasks(snapstate.Flags{JailMode: true}, c)
}

func (s *snapmgrTestSuite) TestRevertTasksClassic(c *C) {
	restore := maybeMockClassicSupport(c)
	defer restore()

	s.testRevertTasks(snapstate.Flags{Classic: true}, c)
}

func (s *snapmgrTestSuite) TestRevertCreatesNoGCTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(1)},
			{RealName: "some-snap", Revision: snap.R(2)},
			{RealName: "some-snap", Revision: snap.R(3)},
			{RealName: "some-snap", Revision: snap.R(4)},
		}),
		Current: snap.R(2),
	})

	ts, err := snapstate.RevertToRevision(s.state, "some-snap", snap.R(4), snapstate.Flags{}, "")
	c.Assert(err, IsNil)

	// ensure that we do not run any form of garbage-collection
	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"prerequisites",
		"prepare-snap",
		"prerequisites",
		"stop-snap-services",
		"remove-aliases",
		"unlink-current-snap",
		"setup-profiles",
		"link-snap",
		"auto-connect",
		"set-auto-aliases",
		"setup-aliases",
		"start-snap-services",
		"run-hook[configure]",
		"run-hook[check-health]",
	})
}

func (s *snapmgrTestSuite) TestEnableTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	ts, err := snapstate.Enable(s.state, "some-snap")
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"prepare-snap",
		"setup-profiles",
		"link-snap",
		"setup-aliases",
		"start-snap-services",
	})
}

func (s *snapmgrTestSuite) TestSwitchTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	ts, err := snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{Channel: "some-channel"}, nil)
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{"switch-snap"})
	c.Assert(ts.MaybeEdge(snapstate.SnapSetupEdge), NotNil)
}

func (s *snapmgrTestSuite) TestSwitchPrereqTracker(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	prqt := &testPrereqTracker{}
	_, err := snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{Channel: "some-channel"}, prqt)
	c.Assert(err, IsNil)

	c.Assert(prqt.infos[0].Channel, Equals, "some-channel")
}

func (s *snapmgrTestSuite) TestSwitchConflict(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	ts, err := snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{Channel: "some-channel"}, nil)
	c.Assert(err, IsNil)
	// need a change to make the tasks visible
	s.state.NewChange("switch-snap", "...").AddAll(ts)

	_, err = snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{Channel: "other-channel"}, nil)
	c.Check(err, ErrorMatches, `snap "some-snap" has "switch-snap" change in progress`)
}

func (s *snapmgrTestSuite) TestSwitchUnhappy(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	_, err := snapstate.Switch(s.state, "non-existing-snap", &snapstate.RevisionOptions{Channel: "some-channel"}, nil)
	c.Assert(err, ErrorMatches, `snap "non-existing-snap" is not installed`)
}

func (s *snapmgrTestSuite) TestSwitchRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
	})

	_, err := snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{Revision: snap.R(42)}, nil)
	c.Assert(err, ErrorMatches, "cannot switch revision")
}

func (s *snapmgrTestSuite) TestSwitchKernelTrackForbidden(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithKernelTrack("18"))
	defer r()
	snapstate.Set(s.state, "kernel", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "kernel", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "kernel", &snapstate.RevisionOptions{Channel: "new-channel"}, nil)
	c.Assert(err, ErrorMatches, `cannot switch from kernel track "18" as specified for the \(device\) model to "new-channel"`)
}

func (s *snapmgrTestSuite) TestSwitchKernelTrackRiskOnlyIsOK(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithKernelTrack("18"))
	defer r()
	snapstate.Set(s.state, "kernel", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "kernel", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "kernel", &snapstate.RevisionOptions{Channel: "18/beta"}, nil)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestSwitchKernelTrackRiskOnlyDefaultTrackIsOK(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithKernelTrack("18"))
	defer r()
	snapstate.Set(s.state, "kernel", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "kernel", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "kernel", &snapstate.RevisionOptions{Channel: "beta"}, nil)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestSwitchGadgetTrackForbidden(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithGadgetTrack("18"))
	defer r()
	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-gadget", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "brand-gadget", &snapstate.RevisionOptions{Channel: "new-channel"}, nil)
	c.Assert(err, ErrorMatches, `cannot switch from gadget track "18" as specified for the \(device\) model to "new-channel"`)
}

func (s *snapmgrTestSuite) TestSwitchGadgetTrackRiskOnlyIsOK(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithGadgetTrack("18"))
	defer r()
	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-gadget", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "brand-gadget", &snapstate.RevisionOptions{Channel: "18/beta"}, nil)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestSwitchGadgetTrackRiskOnlyDefaultTrackIsOK(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	r := snapstatetest.MockDeviceModel(ModelWithGadgetTrack("18"))
	defer r()
	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-gadget", Revision: snap.R(11)},
		}),
		TrackingChannel: "18/stable",
		Current:         snap.R(11),
		Active:          true,
	})

	_, err := snapstate.Switch(s.state, "brand-gadget", &snapstate.RevisionOptions{Channel: "beta"}, nil)
	c.Assert(err, IsNil)
}

func verifyUnlinkSnapReason(c *C, ts *state.TaskSet, reason string) {
	tl := tasksWithKind(ts, "unlink-snap")
	c.Check(tl, HasLen, 1)

	var unlinkReason string
	err := tl[0].Get("unlink-reason", &unlinkReason)
	c.Assert(err, IsNil)
	c.Check(unlinkReason, Equals, reason)

}

func (s *snapmgrTestSuite) TestDisableTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	ts, err := snapstate.Disable(s.state, "some-snap")
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	c.Assert(taskKinds(ts.Tasks()), DeepEquals, []string{
		"stop-snap-services",
		"remove-aliases",
		"unlink-snap",
		"remove-profiles",
	})
	verifyStopReason(c, ts, "disable")
	verifyUnlinkSnapReason(c, ts, "disable")
}

func (s *snapmgrTestSuite) TestEnableConflict(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	ts, err := snapstate.Enable(s.state, "some-snap")
	c.Assert(err, IsNil)
	// need a change to make the tasks visible
	s.state.NewChange("enable", "...").AddAll(ts)

	_, err = snapstate.Enable(s.state, "some-snap")
	c.Assert(err, ErrorMatches, `snap "some-snap" has "enable" change in progress`)
}

func (s *snapmgrTestSuite) TestDisableConflict(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	ts, err := snapstate.Disable(s.state, "some-snap")
	c.Assert(err, IsNil)
	// need a change to make the tasks visible
	s.state.NewChange("install", "...").AddAll(ts)

	_, err = snapstate.Disable(s.state, "some-snap")
	c.Assert(err, ErrorMatches, `snap "some-snap" has "install" change in progress`)
}

func (s *snapmgrTestSuite) TestDisableForbiddenSnapTypes(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, typ := range []snap.Type{snap.TypeGadget, snap.TypeKernel, snap.TypeOS, snap.TypeBase} {
		restore := snapstate.MockSnapReadInfo(func(naming.InstanceName, *snap.SideInfo) (*snap.Info, error) {
			return &snap.Info{
				SnapType: typ,
			}, nil
		})

		snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
				{RealName: "some-snap", Revision: snap.R(11)},
			}),
			Current: snap.R(11),
			Active:  true,
		})

		_, err := snapstate.Disable(s.state, "some-snap")
		c.Assert(err, ErrorMatches, `snap "some-snap" cannot be disabled`, Commentf("failed for snap type %q", typ))
		restore()
	}
}

func (s *snapmgrTestSuite) TestDoInstallWithSlots(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.ReplaceStore(s.state, contentStore{fakeStore: s.fakeStore, state: s.state})

	ts, err := snapstate.Install(context.Background(), s.state, "snap-content-slot", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	var snapsup snapstate.SnapSetup
	err = ts.Tasks()[0].Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)

	c.Check(snapsup.PlugsOnly, Equals, false)
}

func (s *snapmgrTestSuite) TestDoUpdateHadSlots(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(4)},
		}),
		Current:  snap.R(4),
		SnapType: "app",
	})

	snapstate.MockSnapReadInfo(func(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		if name != "some-snap" {
			return s.fakeBackend.ReadInfo(name, si)
		}

		info := &snap.Info{
			SideInfo: *si,
			SnapType: snap.TypeApp,
		}
		info.Slots = map[string]*snap.SlotInfo{
			"some-slot": {
				Snap:      info,
				Name:      "shared-content",
				Interface: "content",
				Attrs: map[string]any{
					"content": "shared-content",
				},
			},
		}
		return info, nil
	})

	ts, err := snapstate.Update(s.state, "some-snap", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	var snapsup snapstate.SnapSetup
	err = ts.Tasks()[0].Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)

	c.Check(snapsup.PlugsOnly, Equals, false)
}

func (s *snapmgrTestSuite) TestDisableSnapDisabledServicesSaved(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1", "svc2"}

	// reset the services to what they were before after the test is done
	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "services-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	disableChg := s.state.NewChange("disable", "disable a snap")
	ts, err := snapstate.Disable(s.state, "services-snap")
	c.Assert(err, IsNil)
	disableChg.AddAll(ts)

	s.settle(c)

	c.Assert(disableChg.Err(), IsNil)
	c.Assert(disableChg.IsReady(), Equals, true)

	// get the snap state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that the disabled services in this snap's state is what we
	// provided
	sort.Strings(snapst.LastActiveDisabledServices)
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"svc1", "svc2"})
}
func (s *snapmgrTestSuite) TestEnableSnapDisabledServicesPassedAroundHappy(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1", "svc2"}

	// reset the services to what they were before after the test is done
	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "services-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	disableChg := s.state.NewChange("disable", "disable a snap")
	disableTs, err := snapstate.Disable(s.state, "services-snap")
	c.Assert(err, IsNil)
	disableChg.AddAll(disableTs)

	s.settle(c)

	c.Assert(disableChg.Err(), IsNil)
	c.Assert(disableChg.IsReady(), Equals, true)

	// get the snap state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that the disabled services in this snap's state is what we
	// provided
	sort.Strings(snapst.LastActiveDisabledServices)
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"svc1", "svc2"})

	enableChg := s.state.NewChange("enable", "disable a snap")
	enableTs, err := snapstate.Enable(s.state, "services-snap")
	c.Assert(err, IsNil)
	enableChg.AddAll(enableTs)

	s.settle(c)

	c.Assert(enableChg.Err(), IsNil)
	c.Assert(enableChg.IsReady(), Equals, true)

	// check the ops that will be provided disabledServices
	svcStateOp := s.fakeBackend.ops.First("current-snap-service-states")
	c.Assert(svcStateOp, Not(IsNil))
	c.Assert(svcStateOp.disabledServices, DeepEquals, []string{"svc1", "svc2"})

	linkStateOp := s.fakeBackend.ops.First("start-snap-services")
	c.Assert(linkStateOp, Not(IsNil))
	c.Assert(linkStateOp.disabledServices, DeepEquals, []string{"svc1", "svc2"})
}

func (s *snapmgrTestSuite) TestEnableSnapDisabledServicesNotSaved(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1", "svc2"}

	// reset the services to what they were before after the test is done
	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "services-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	disableChg := s.state.NewChange("disable", "disable a snap")
	disableTs, err := snapstate.Disable(s.state, "services-snap")
	c.Assert(err, IsNil)
	disableChg.AddAll(disableTs)

	s.settle(c)

	c.Assert(disableChg.Err(), IsNil)
	c.Assert(disableChg.IsReady(), Equals, true)

	// get the snap state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that the disabled services in this snap's state is what we
	// provided
	sort.Strings(snapst.LastActiveDisabledServices)
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"svc1", "svc2"})

	enableChg := s.state.NewChange("enable", "disable a snap")
	enableTs, err := snapstate.Enable(s.state, "services-snap")
	c.Assert(err, IsNil)
	enableChg.AddAll(enableTs)

	s.settle(c)

	c.Assert(enableChg.Err(), IsNil)
	c.Assert(enableChg.IsReady(), Equals, true)

	// get the snap state again
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that there is nothing in the last active disabled services list
	// because we re-enabled the snap and there should be nothing we have to
	// keep track of in the state anymore
	c.Assert(snapst.LastActiveDisabledServices, HasLen, 0)
}

func (s *snapmgrTestSuite) TestEnableSnapMissingDisabledServicesMergedAndSaved(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1", "svc2"}

	// reset the services to what they were before after the test is done
	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "services-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
		// keep this to make gofmt 1.10 happy
		LastActiveDisabledServices: []string{"missing-svc3"},
	})

	disableChg := s.state.NewChange("disable", "disable a snap")
	disableTs, err := snapstate.Disable(s.state, "services-snap")
	c.Assert(err, IsNil)
	disableChg.AddAll(disableTs)

	s.settle(c)

	c.Assert(disableChg.Err(), IsNil)
	c.Assert(disableChg.IsReady(), Equals, true)

	// get the snap state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that the disabled services in this snap's state is what we
	// provided
	sort.Strings(snapst.LastActiveDisabledServices)
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"missing-svc3", "svc1", "svc2"})

	enableChg := s.state.NewChange("enable", "disable a snap")
	enableTs, err := snapstate.Enable(s.state, "services-snap")
	c.Assert(err, IsNil)
	enableChg.AddAll(enableTs)

	s.settle(c)

	c.Assert(enableChg.Err(), IsNil)
	c.Assert(enableChg.IsReady(), Equals, true)

	// get the snap state again
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that there is nothing in the last active disabled services list
	// because we re-enabled the snap and there should be nothing we have to
	// keep track of in the state anymore
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"missing-svc3"})
}

func (s *snapmgrTestSuite) TestEnableSnapMissingDisabledServicesSaved(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "services-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
		// keep this to make gofmt 1.10 happy
		LastActiveDisabledServices: []string{"missing-svc3"},
	})

	disableChg := s.state.NewChange("disable", "disable a snap")
	disableTs, err := snapstate.Disable(s.state, "services-snap")
	c.Assert(err, IsNil)
	disableChg.AddAll(disableTs)

	s.settle(c)

	c.Assert(disableChg.Err(), IsNil)
	c.Assert(disableChg.IsReady(), Equals, true)

	// get the snap state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that the disabled services in this snap's state is what we
	// provided
	sort.Strings(snapst.LastActiveDisabledServices)
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"missing-svc3"})

	enableChg := s.state.NewChange("enable", "disable a snap")
	enableTs, err := snapstate.Enable(s.state, "services-snap")
	c.Assert(err, IsNil)
	enableChg.AddAll(enableTs)

	s.settle(c)

	c.Assert(enableChg.Err(), IsNil)
	c.Assert(enableChg.IsReady(), Equals, true)

	// get the snap state again
	err = snapstate.Get(s.state, "services-snap", &snapst)
	c.Assert(err, IsNil)

	// make sure that there is nothing in the last active disabled services list
	// because we re-enabled the snap and there should be nothing we have to
	// keep track of in the state anymore
	c.Assert(snapst.LastActiveDisabledServices, DeepEquals, []string{"missing-svc3"})
}

func makeTestSnap(c *C, snapYamlContent string) (snapFilePath string) {
	return snaptest.MakeTestSnapWithFiles(c, snapYamlContent, nil)
}

func (s *snapmgrTestSuite) TestRevertRestoresConfigSnapshot(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
			{RealName: "some-snap", Revision: snap.R(2)},
		}),
		Current:  snap.R(2),
		SnapType: "app",
	})

	// set configuration for current snap
	tr := config.NewTransaction(s.state)
	tr.Set("some-snap", "foo", "100")
	tr.Commit()

	// make config snapshot for rev.1
	config.SaveRevisionConfig(s.state, "some-snap", snap.R(1))

	// modify for rev. 2
	tr = config.NewTransaction(s.state)
	tr.Set("some-snap", "foo", "200")
	tr.Commit()

	chg := s.state.NewChange("revert", "revert snap")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// config snapshot of rev. 2 has been made by 'revert'
	var cfgs map[string]any
	c.Assert(s.state.Get("revision-config", &cfgs), IsNil)
	c.Assert(cfgs["some-snap"], DeepEquals, map[string]any{
		"1": map[string]any{"foo": "100"},
		"2": map[string]any{"foo": "200"},
	})

	// current snap configuration has been restored from rev. 1 config snapshot
	tr = config.NewTransaction(s.state)
	var res string
	c.Assert(tr.Get("some-snap", "foo", &res), IsNil)
	c.Assert(res, Equals, "100")
}

func (s *snapmgrTestSuite) TestRevertNoRevertAgain(c *C) {
	siNew := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(77),
	}

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &siNew}),
		Current:  snap.R(7),
	})

	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, ErrorMatches, "no revision to revert to")
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRevertNothingToRevertTo(c *C) {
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
	})

	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, ErrorMatches, "no revision to revert to")
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRevertToRevisionNoValidVersion(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(77),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  snap.R(77),
	})

	ts, err := snapstate.RevertToRevision(s.state, "some-snap", snap.R("99"), snapstate.Flags{}, "")
	c.Assert(err, ErrorMatches, `cannot find revision 99 for snap "some-snap"`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRevertToRevisionAlreadyCurrent(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(77),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  snap.R(77),
	})

	ts, err := snapstate.RevertToRevision(s.state, "some-snap", snap.R("77"), snapstate.Flags{}, "")
	c.Assert(err, ErrorMatches, `already on requested revision`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRevertRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	siOld := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:  si.Revision,
	})

	chg := s.state.NewChange("revert", "revert a snap backwards")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:          "run-inhibit-snap-for-unlink",
			name:        "some-snap",
			inhibitHint: "refresh",
		},
		{
			op:   "discard-namespace-locked",
			name: "some-snap",
		},
		{
			op:                 "unlink-snap",
			path:               filepath.Join(dirs.SnapMountDir, "some-snap/7"),
			unlinkSkipBinaries: true,
			inhibitHint:        "refresh",
		},
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(2),
			},
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap",
			revno: snap.R(2),
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify that the R(2) version is active now and R(7) is still there
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	// last refresh time shouldn't be modified on revert.
	c.Check(snapst.LastRefreshTime, IsNil)
	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Current, Equals, snap.R(2))
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Sequence.Revisions[0], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(2),
	}, nil))
	c.Assert(snapst.Sequence.Revisions[1], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(7),
	}, nil))
	c.Check(snapst.RevertStatus, HasLen, 0)
	c.Assert(snapst.Block(), DeepEquals, []snap.Revision{snap.R(7)})
}

func (s *snapmgrTestSuite) TestRevertRevisionNotBlocked(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	siOld := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:  si.Revision,
	})

	chg := s.state.NewChange("revert", "revert a snap backwards")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{RevertStatus: snapstate.NotBlocked}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// verify that the R(2) version is active now and R(7) is still there
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	// last refresh time shouldn't be modified on revert.
	c.Check(snapst.LastRefreshTime, IsNil)
	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Current, Equals, snap.R(2))
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Sequence.Revisions[0], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(2),
	}, nil))
	c.Assert(snapst.Sequence.Revisions[1], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(7),
	}, nil))
	// we have reverted from rev 7 to rev 2, but rev 7 is marked as not blocked
	// due to revert.
	c.Check(snapst.RevertStatus, DeepEquals, map[int]snapstate.RevertStatus{
		7: snapstate.NotBlocked,
	})
	c.Assert(snapst.Block(), HasLen, 0)
}

func (s *snapmgrTestSuite) TestRevertRevisionNotBlockedUndo(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  si2.Revision,
		RevertStatus: map[int]snapstate.RevertStatus{
			3: snapstate.NotBlocked,
		},
	})

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{RevertStatus: snapstate.NotBlocked}, "")
	c.Assert(err, IsNil)
	tasks := ts.Tasks()
	last := tasks[len(tasks)-1]
	terr := s.state.NewTask("error-trigger", "provoking undo")
	terr.WaitFor(last)
	chg.AddAll(ts)
	chg.AddTask(terr)

	s.settle(c)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Current, Equals, snap.R(2))
	c.Check(snapst.RevertStatus, DeepEquals, map[int]snapstate.RevertStatus{
		3: snapstate.NotBlocked,
	})
}

func (s *snapmgrTestSuite) TestRevertWithBaseRunThrough(c *C) {
	s.revertWithBase(c, snap.R(1), "core18", func(chg *state.Change) bool { return false })
}

func (s *snapmgrTestSuite) TestRevertWithBaseUndo(c *C) {
	s.revertWithBase(c, snap.R(7), "core22", func(chg *state.Change) bool {
		// fail the change after the snap's new state is saved
		s.o.TaskRunner().AddHandler("fail", func(*state.Task, *tomb.Tomb) error {
			return errors.New("expected")
		}, nil)

		linkTask := findLastTask(chg, "link-snap")
		failingTask := s.state.NewTask("fail", "expected failure")
		chg.AddTask(failingTask)
		failingTask.WaitFor(linkTask)
		for _, lane := range linkTask.Lanes() {
			failingTask.JoinLane(lane)
		}

		return true
	})
}

func (s *snapmgrTestSuite) revertWithBase(c *C, expectedRev snap.Revision, expectedBase string, maybeFail func(*state.Change) bool) {
	si := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(7),
	}
	siOld := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(1),
	}

	s.state.Lock()
	defer s.state.Unlock()

	// core18 with snapd, no core snap
	snapstate.Set(s.state, "core", nil)
	// so we don't have to list the tasks for the core18 install
	snapstate.Set(s.state, "core18", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core18", SnapID: "core18-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "base",
	})

	snapstate.Set(s.state, "core22", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core22", SnapID: "core22-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "base",
	})
	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", SnapID: "snapd-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// test snap to revert
	snapstate.Set(s.state, "snap-core18-to-core22", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:  si.Revision,
		Base:     "core22",
	})

	chg := s.state.NewChange("revert", "revert a snap backwards")
	ts, err := snapstate.Revert(s.state, "snap-core18-to-core22", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	failing := maybeFail(chg)

	s.settle(c)

	if !failing {
		expected := fakeOps{
			{
				op:          "run-inhibit-snap-for-unlink",
				name:        "snap-core18-to-core22",
				inhibitHint: "refresh",
			},
			{
				op:   "discard-namespace-locked",
				name: "snap-core18-to-core22",
			},
			{
				op:                 "unlink-snap",
				path:               filepath.Join(dirs.SnapMountDir, "snap-core18-to-core22/7"),
				unlinkSkipBinaries: true,
				inhibitHint:        "refresh",
			},
			{
				op:    "setup-profiles:Doing",
				name:  "snap-core18-to-core22",
				revno: snap.R(1),
			},
			{
				op: "candidate",
				sinfo: snap.SideInfo{
					RealName: "snap-core18-to-core22",
					Revision: snap.R(1),
				},
			},
			{
				op:   "link-snap",
				path: filepath.Join(dirs.SnapMountDir, "snap-core18-to-core22/1"),
			},
			{
				op: "maybe-set-next-boot",
			},
			{
				op:    "auto-connect:Doing",
				name:  "snap-core18-to-core22",
				revno: snap.R(1),
			},
			{
				op: "update-aliases",
			},
		}
		// start with an easier-to-read error if this fails:
		c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
		c.Assert(s.fakeBackend.ops, DeepEquals, expected)
	}

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "snap-core18-to-core22", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Current, Equals, expectedRev)
	c.Assert(snapst.Base, Equals, expectedBase)
}

func (s *snapmgrTestSuite) TestParallelInstanceRevertRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	siOld := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Active:      true,
		SnapType:    "app",
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:     si.Revision,
		InstanceKey: "instance",
	})

	// another snap withouth instance key
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:  si.Revision,
	})

	chg := s.state.NewChange("revert", "revert a snap backwards")
	ts, err := snapstate.Revert(s.state, "some-snap_instance", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:          "run-inhibit-snap-for-unlink",
			name:        "some-snap_instance",
			inhibitHint: "refresh",
		},
		{
			op:   "discard-namespace-locked",
			name: "some-snap_instance",
		},
		{
			op:                 "unlink-snap",
			path:               filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			unlinkSkipBinaries: true,
			inhibitHint:        "refresh",
			otherInstances:     true,
		},
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap_instance",
			revno: snap.R(2),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(2),
			},
		},
		{
			op:             "link-snap",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance/2"),
			otherInstances: true,
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap_instance",
			revno: snap.R(2),
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify that the R(2) version is active now and R(7) is still there
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Current, Equals, snap.R(2))
	c.Assert(snapst.InstanceKey, Equals, "instance")
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Sequence.Revisions[0], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(2),
	}, nil))
	c.Assert(snapst.Sequence.Revisions[1], DeepEquals, sequence.NewRevisionSideState(&snap.SideInfo{
		RealName: "some-snap",
		Channel:  "",
		Revision: snap.R(7),
	}, nil))
	c.Assert(snapst.Block(), DeepEquals, []snap.Revision{snap.R(7)})

	// non instance snap is not affected
	var nonInstanceSnapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &nonInstanceSnapst)
	c.Assert(err, IsNil)
	c.Assert(nonInstanceSnapst.Current, Equals, snap.R(7))

}

func (s *snapmgrTestSuite) TestRevertWithLocalRevisionRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-7),
	}
	siOld := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&siOld, &si}),
		Current:  si.Revision,
	})

	chg := s.state.NewChange("revert", "revert a snap backwards")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Assert(s.fakeBackend.ops.Ops(), HasLen, 9)

	// verify that LocalRevision is still -7
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.LocalRevision(), Equals, snap.R(-7))
}

func (s *snapmgrTestSuite) TestRevertToRevisionNewVersion(c *C) {
	siNew := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
		SnapID:   "october",
	}

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
		SnapID:   "october",
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:          true,
		SnapType:        "app",
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &siNew}),
		Current:         snap.R(2),
		TrackingChannel: "latest/edge",
	})

	chg := s.state.NewChange("revert", "revert a snap forward")
	ts, err := snapstate.RevertToRevision(s.state, "some-snap", snap.R(7), snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:          "run-inhibit-snap-for-unlink",
			name:        "some-snap",
			inhibitHint: "refresh",
		},
		{
			op:   "discard-namespace-locked",
			name: "some-snap",
		},
		{
			op:                 "unlink-snap",
			path:               filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			unlinkSkipBinaries: true,
			inhibitHint:        "refresh",
		},
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:    "candidate",
			sinfo: siNew,
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify that the R(7) version is active now
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Check(snapst.Active, Equals, true)
	c.Check(snapst.Current, Equals, snap.R(7))
	c.Check(snapst.Sequence.Revisions, HasLen, 2)
	c.Check(snapst.TrackingChannel, Equals, "latest/edge")
	c.Check(snapst.CurrentSideInfo(), DeepEquals, &siNew)

	c.Check(snapst.Block(), HasLen, 0)
}

func (s *snapmgrTestSuite) TestRevertTotalUndoRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  si2.Revision,
	})

	chg := s.state.NewChange("revert", "revert a snap")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	tasks := ts.Tasks()
	last := tasks[len(tasks)-1]

	terr := s.state.NewTask("error-trigger", "provoking total undo")
	terr.WaitFor(last)
	chg.AddTask(terr)

	s.settle(c)

	expected := fakeOps{
		{
			op:          "run-inhibit-snap-for-unlink",
			name:        "some-snap",
			inhibitHint: "refresh",
		},
		{
			op:   "discard-namespace-locked",
			name: "some-snap",
		},
		{
			op:                 "unlink-snap",
			path:               filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			unlinkSkipBinaries: true,
			inhibitHint:        "refresh",
		},
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(1),
			},
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op: "update-aliases",
		},
		// undoing everything from here down...
		{
			op: "update-aliases",
		},
		{
			op:    "auto-connect:Undoing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:    "setup-profiles:Undoing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:     "maybe-set-next-boot",
			isUndo: true,
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Current, Equals, si2.Revision)
}

func (s *snapmgrTestSuite) TestRevertUndoRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  si2.Revision,
	})

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.fakeBackend.linkSnapFailTrigger = filepath.Join(dirs.SnapMountDir, "some-snap/1")

	s.settle(c)

	expected := fakeOps{
		{
			op:          "run-inhibit-snap-for-unlink",
			name:        "some-snap",
			inhibitHint: "refresh",
		},
		{
			op:   "discard-namespace-locked",
			name: "some-snap",
		},
		{
			op:                 "unlink-snap",
			path:               filepath.Join(dirs.SnapMountDir, "some-snap/2"),
			unlinkSkipBinaries: true,
			inhibitHint:        "refresh",
		},
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(1),
			},
		},
		{
			op:   "link-snap.failed",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		// undo stuff here
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/1"),
		},
		{
			op:    "setup-profiles:Undoing",
			name:  "some-snap",
			revno: snap.R(1),
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/2"),
		},
		{
			op:     "maybe-set-next-boot",
			isUndo: true,
		},
	}

	// ensure all our tasks ran
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify snaps in the system state
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Sequence.Revisions, HasLen, 2)
	c.Assert(snapst.Current, Equals, snap.R(2))
}

func (s *snapmgrTestSuite) TestRevertUndoMigrationAfterUnsetFlag(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:         true,
		SnapType:       "app",
		Sequence:       snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:        si2.Revision,
		MigratedHidden: true,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.DoneStatus)
	assertMigrationState(c, s.state, "some-snap", nil)
}

func (s *snapmgrTestSuite) TestRevertKeepMigrationWithSetFlag(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:         true,
		SnapType:       "app",
		Sequence:       snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:        si2.Revision,
		MigratedHidden: true,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.hidden-snap-folder", true), IsNil)
	tr.Commit()

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.DoneStatus)
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true})
}

func (s *snapmgrTestSuite) TestRevertDoHiddenMigration(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  si.Revision,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.hidden-snap-folder", true), IsNil)
	tr.Commit()

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.RevertToRevision(s.state, "some-snap", si2.Revision, snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.DoneStatus)
	s.fakeBackend.ops.MustFindOp(c, "hide-snap-data")
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true})

	snapst = &snapstate.SnapState{}
	snapstate.Get(s.state, "some-snap", snapst)
	c.Assert(snapst.Current, Equals, si2.Revision)
}

func (s *snapmgrTestSuite) TestUndoRevertDoHiddenMigration(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:   true,
		SnapType: "app",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:  si.Revision,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.hidden-snap-folder", true), IsNil)
	tr.Commit()

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.RevertToRevision(s.state, "some-snap", si2.Revision, snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	expectedErr := failAfterLinkSnap(s.o, chg)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	c.Assert(chg.Err(), ErrorMatches, fmt.Sprintf(`(.|\s)*%s\)?`, expectedErr.Error()))

	containsInOrder(c, s.fakeBackend.ops, []string{"hide-snap-data", "undo-hide-snap-data"})
	assertMigrationState(c, s.state, "some-snap", nil)

	snapst = &snapstate.SnapState{}
	snapstate.Get(s.state, "some-snap", snapst)
	c.Assert(snapst.Current, Equals, si.Revision)
}

func (s *snapmgrTestSuite) TestRevertFromCore22WithSetFlagKeepMigration(c *C) {
	c.Skip("TODO:Snap-folder: no automatic migration for core22 snaps to ~/Snap folder for now")

	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	restore := snapstate.MockSnapReadInfo(func(_ naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		info := &snap.Info{
			SideInfo: *si,
		}
		if si.Revision.N == 1 {
			info.Base = "core20"
		} else if si.Revision.N == 2 {
			info.Base = "core22"
		} else {
			panic(fmt.Sprintf("mocked readInfo: expecting revision 1 or 2 but got %d instead", si.Revision.N))
		}

		return info, nil
	})
	defer restore()

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:               si2.Revision,
		MigratedHidden:        true,
		MigratedToExposedHome: true,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.hidden-snap-folder", true), IsNil)
	tr.Commit()

	snapstate.Set(s.state, "core20", &snapstate.SnapState{
		Active:   true,
		SnapType: "base",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{Revision: snap.R(1)}}),
		Current:  snap.R(1),
	})

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Assert(chg.Err(), IsNil)
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true})
}

func (s *snapmgrTestSuite) TestRevertToCore22WithoutFlagSet(c *C) {
	c.Skip("TODO:Snap-folder: no automatic migration for core22 snaps to ~/Snap folder for now")

	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	restore := snapstate.MockSnapReadInfo(func(_ naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		return &snap.Info{
			SideInfo: *si,
			Base:     "core22",
		}, nil
	})
	defer restore()

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:               si2.Revision,
		MigratedHidden:        true,
		MigratedToExposedHome: true,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	snapstate.Set(s.state, "core22", &snapstate.SnapState{
		Active:   true,
		SnapType: "base",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{Revision: snap.R(1)}}),
		Current:  snap.R(1),
	})

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Assert(chg.Err(), IsNil)
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: true})
}

func (s *snapmgrTestSuite) TestRevertToCore22AfterRevertedHomeMigration(c *C) {
	// test reverting back to a core22 revision after reverting from it partially
	// (the HOME migration was disabled but the hidden one remained)
	opts := &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: false}
	s.testRevertToCore22AfterRevertedMigration(c, opts)
}

func (s *snapmgrTestSuite) TestRevertToCore22AfterRevertedFullMigration(c *C) {
	// test reverting back to a core22 revision after reverting from it fully (after
	// the first revert, both the hidden and HOME migration were reverted or disabled)
	opts := &dirs.SnapDirOptions{HiddenSnapDataDir: false, MigratedToExposedHome: false}
	s.testRevertToCore22AfterRevertedMigration(c, opts)
}

func (s *snapmgrTestSuite) testRevertToCore22AfterRevertedMigration(c *C, migrationState *dirs.SnapDirOptions) {
	c.Skip("TODO:Snap-folder: no automatic migration for core22 snaps to ~/Snap folder for now")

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

	restore := snapstate.MockSnapReadInfo(func(_ naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		if si.Revision == si1.Revision {
			return &snap.Info{
				SideInfo: *si,
				Base:     "core20",
			}, nil
		} else if si.Revision == si2.Revision {
			return &snap.Info{
				SideInfo: *si,
				Base:     "core22",
			}, nil
		}
		panic("unknown sideinfo")
	})
	defer restore()

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2}),
		Current:               si1.Revision,
		MigratedHidden:        migrationState.HiddenSnapDataDir,
		MigratedToExposedHome: migrationState.MigratedToExposedHome,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	snapstate.Set(s.state, "core22", &snapstate.SnapState{
		Active:   true,
		SnapType: "base",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{Revision: snap.R(1)}}),
		Current:  snap.R(1),
	})

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.RevertToRevision(s.state, "some-snap", si2.Revision, snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)
	c.Assert(chg.Err(), IsNil)
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: true})

	snapst = &snapstate.SnapState{}
	c.Assert(snapstate.Get(s.state, "some-snap", snapst), IsNil)
	c.Check(snapst.Current, Equals, si2.Revision)
}

func (s *snapmgrTestSuite) TestUndoRevertToCore22AfterRevertedHomeMigration(c *C) {
	// test reverting back to a core22 revision after reverting from it partially
	// (the HOME migration was disabled but the hidden one remained)
	opts := &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: false}
	s.testUndoRevertToCore22AfterRevertedMigration(c, opts)
}

func (s *snapmgrTestSuite) TestUndoRevertToCore22AfterRevertedFullMigration(c *C) {
	// test reverting back to a core22 revision after reverting from it partially
	// (the HOME migration was disabled but the hidden one remained)
	opts := &dirs.SnapDirOptions{HiddenSnapDataDir: false, MigratedToExposedHome: false}
	s.testUndoRevertToCore22AfterRevertedMigration(c, opts)
}

func (s *snapmgrTestSuite) testUndoRevertToCore22AfterRevertedMigration(c *C, migrationState *dirs.SnapDirOptions) {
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

	restore := snapstate.MockSnapReadInfo(func(_ naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		if si.Revision == si1.Revision {
			return &snap.Info{
				SideInfo: *si,
				Base:     "core20",
			}, nil
		} else if si.Revision == si2.Revision {
			return &snap.Info{
				SideInfo: *si,
				Base:     "core22",
			}, nil
		}
		panic("unknown sideinfo")

	})
	defer restore()

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si1, &si2}),
		Current:               si1.Revision,
		MigratedHidden:        migrationState.HiddenSnapDataDir,
		MigratedToExposedHome: migrationState.MigratedToExposedHome,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	snapstate.Set(s.state, "core22", &snapstate.SnapState{
		Active:   true,
		SnapType: "base",
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{Revision: snap.R(1)}}),
		Current:  snap.R(1),
	})

	chg := s.state.NewChange("revert", "install a revert")
	s.fakeBackend.linkSnapFailTrigger = filepath.Join(dirs.SnapMountDir, "/some-snap/2")

	ts, err := snapstate.RevertToRevision(s.state, "some-snap", si2.Revision, snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)

	assertMigrationState(c, s.state, "some-snap", migrationState)

	snapst = &snapstate.SnapState{}
	c.Assert(snapstate.Get(s.state, "some-snap", snapst), IsNil)
	c.Check(snapst.Current, Equals, si1.Revision)
}

func (s *snapmgrTestSuite) TestRevertUndoHiddenMigrationFails(c *C) {
	s.testRevertUndoHiddenMigrationFails(c, func(_ *overlord.Overlord, _ *state.Change) error {
		err := errors.New("boom")
		s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
			if op.op == "undo-hide-snap-data" {
				return err
			}

			return nil
		}

		return err
	})
}

func (s *snapmgrTestSuite) TestRevertUndoHiddenMigrationFailsAfterWritingState(c *C) {
	s.testRevertUndoHiddenMigrationFails(c, failAfterLinkSnap)
}

func (s *snapmgrTestSuite) testRevertUndoHiddenMigrationFails(c *C, prepFail prepFailFunc) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:         true,
		SnapType:       "app",
		Sequence:       snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:        si2.Revision,
		MigratedHidden: true,
	}
	snapstate.Set(s.state, "some-snap", snapst)
	c.Assert(snapstate.WriteSeqFile("some-snap", snapst), IsNil)

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "some-snap", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	expectedErr := prepFail(s.o, chg)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	c.Assert(chg.Err(), ErrorMatches, fmt.Sprintf(`(.|\s)*%s\)?`, expectedErr.Error()))

	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{HiddenSnapDataDir: true})
}

func (s *snapmgrTestSuite) TestRevertUndoExposedMigrationFailsAfterWritingState(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:               si2.Revision,
		MigratedHidden:        true,
		MigratedToExposedHome: true,
	}
	snapstate.Set(s.state, "snap-core18-to-core22", snapst)
	c.Assert(snapstate.WriteSeqFile("snap-core18-to-core22", snapst), IsNil)

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.hidden-snap-folder", true), IsNil)
	tr.Commit()

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "snap-core18-to-core22", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	expectedErr := failAfterLinkSnap(s.o, chg)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	c.Assert(chg.Err(), ErrorMatches, fmt.Sprintf(`(.|\s)*%s\)?`, expectedErr.Error()))

	// check migration is reverted and then re-done
	assertMigrationState(c, s.state, "snap-core18-to-core22", &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: true})
}

func (s *snapmgrTestSuite) TestRevertUndoFullMigrationFails(c *C) {
	s.testRevertUndoFullMigrationFails(c, func(_ *overlord.Overlord, _ *state.Change) error {
		err := errors.New("boom")
		s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
			if op.op == "undo-hide-snap-data" {
				return err
			}

			return nil
		}

		return err
	})
}

func (s *snapmgrTestSuite) TestRevertUndoFullMigrationFailsAfterWritingState(c *C) {
	s.testRevertUndoFullMigrationFails(c, failAfterLinkSnap)
}

func (s *snapmgrTestSuite) testRevertUndoFullMigrationFails(c *C, prepFail prepFailFunc) {
	s.state.Lock()
	defer s.state.Unlock()

	si := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(1),
	}
	si2 := snap.SideInfo{
		RealName: "snap-core18-to-core22",
		Revision: snap.R(2),
	}

	snapst := &snapstate.SnapState{
		Active:                true,
		SnapType:              "app",
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si, &si2}),
		Current:               si2.Revision,
		MigratedHidden:        true,
		MigratedToExposedHome: true,
	}
	snapstate.Set(s.state, "snap-core18-to-core22", snapst)
	c.Assert(snapstate.WriteSeqFile("snap-core18-to-core22", snapst), IsNil)

	chg := s.state.NewChange("revert", "install a revert")
	ts, err := snapstate.Revert(s.state, "snap-core18-to-core22", snapstate.Flags{}, "")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	expectedErr := prepFail(s.o, chg)

	s.settle(c)

	c.Assert(chg.Status(), Equals, state.ErrorStatus)
	c.Assert(chg.Err(), ErrorMatches, fmt.Sprintf(`(.|\s)*%s\)?`, expectedErr.Error()))

	assertMigrationState(c, s.state, "snap-core18-to-core22", &dirs.SnapDirOptions{HiddenSnapDataDir: true, MigratedToExposedHome: true})
}

func (s *snapmgrTestSuite) TestEnableDoesNotEnableAgain(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  snap.R(7),
		Active:   true,
	})

	ts, err := snapstate.Enable(s.state, "some-snap")
	c.Assert(err, ErrorMatches, `snap "some-snap" already enabled`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestEnableRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
		Channel:  "edge",
		SnapID:   "foo",
	}

	s.state.Lock()
	defer s.state.Unlock()

	flags := snapstate.Flags{
		DevMode:  true,
		JailMode: true,
		Classic:  true,
		TryMode:  true,
		Required: true,
	}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence:            snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:             si.Revision,
		Active:              false,
		TrackingChannel:     "latest/edge",
		Flags:               flags,
		AliasesPending:      true,
		AutoAliasesDisabled: true,
	})

	chg := s.state.NewChange("enable", "enable a snap")
	ts, err := snapstate.Enable(s.state, "some-snap")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op:    "candidate",
			sinfo: si,
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "some-snap/7"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Flags, DeepEquals, flags)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.AliasesPending, Equals, false)
	c.Assert(snapst.AutoAliasesDisabled, Equals, true)

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)
	c.Assert(info.Channel, Equals, "edge")
	c.Assert(info.SnapID, Equals, "foo")

	first := ts.Tasks()[0]
	snapsup, err := snapstate.TaskSnapSetup(first)
	c.Assert(err, IsNil)
	c.Check(snapsup, DeepEquals, &snapstate.SnapSetup{
		SideInfo:  &si,
		Flags:     flags,
		Type:      snap.TypeApp,
		Version:   "some-snapVer",
		PlugsOnly: true,
	})
}

func (s *snapmgrTestSuite) TestDisableRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		Active:   true,
		SnapType: "app",
	})

	chg := s.state.NewChange("disable", "disable a snap")
	ts, err := snapstate.Disable(s.state, "some-snap")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:   "remove-snap-aliases",
			name: "some-snap",
		},
		{
			op:          "unlink-snap",
			path:        filepath.Join(dirs.SnapMountDir, "some-snap/7"),
			inhibitHint: "disable",
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap",
			revno: snap.R(7),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, false)
	c.Assert(snapst.AliasesPending, Equals, true)

	first := ts.Tasks()[0]
	snapsup, err := snapstate.TaskSnapSetup(first)
	c.Assert(err, IsNil)
	c.Check(snapsup, DeepEquals, &snapstate.SnapSetup{
		SideInfo: &snap.SideInfo{
			RealName: "some-snap",
			Revision: snap.R(7),
		},
		Type:      snap.TypeApp,
		Version:   "some-snapVer",
		PlugsOnly: true,
	})
}

func (s *snapmgrTestSuite) TestParallelInstanceEnableRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
		Channel:  "edge",
		SnapID:   "foo",
	}

	s.state.Lock()
	defer s.state.Unlock()

	flags := snapstate.Flags{
		DevMode:  true,
		JailMode: true,
		Classic:  true,
		TryMode:  true,
		Required: true,
	}
	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Sequence:            snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:             si.Revision,
		Active:              false,
		TrackingChannel:     "latest/edge",
		Flags:               flags,
		AliasesPending:      true,
		AutoAliasesDisabled: true,
		InstanceKey:         "instance",
	})
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence:            snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:             si.Revision,
		Active:              false,
		TrackingChannel:     "latest/edge",
		Flags:               flags,
		AliasesPending:      true,
		AutoAliasesDisabled: true,
	})

	chg := s.state.NewChange("enable", "enable a snap")
	ts, err := snapstate.Enable(s.state, "some-snap_instance")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:    "setup-profiles:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op:    "candidate",
			sinfo: si,
		},
		{
			op:             "link-snap",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			otherInstances: true,
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
		{
			op: "update-aliases",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Flags, DeepEquals, flags)

	c.Assert(snapst.InstanceKey, Equals, "instance")
	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.AliasesPending, Equals, false)
	c.Assert(snapst.AutoAliasesDisabled, Equals, true)

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)
	c.Assert(info.Channel, Equals, "edge")
	c.Assert(info.SnapID, Equals, "foo")

	// the non-parallel instance is still disabled
	snapst = snapstate.SnapState{}
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst.InstanceKey, Equals, "")
	c.Assert(snapst.Active, Equals, false)
}

func (s *snapmgrTestSuite) TestParallelInstanceDisableRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		Active:   true,
	})
	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:     si.Revision,
		Active:      true,
		InstanceKey: "instance",
	})

	chg := s.state.NewChange("disable", "disable a snap")
	ts, err := snapstate.Disable(s.state, "some-snap_instance")
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	expected := fakeOps{
		{
			op:   "remove-snap-aliases",
			name: "some-snap_instance",
		},
		{
			op:             "unlink-snap",
			path:           filepath.Join(dirs.SnapMountDir, "some-snap_instance/7"),
			otherInstances: true,
			inhibitHint:    "disable",
		},
		{
			op:    "remove-profiles:Doing",
			name:  "some-snap_instance",
			revno: snap.R(7),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst.InstanceKey, Equals, "instance")
	c.Assert(snapst.Active, Equals, false)
	c.Assert(snapst.AliasesPending, Equals, true)

	// the non-parallel instance is still active
	snapst = snapstate.SnapState{}
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst.InstanceKey, Equals, "")
	c.Assert(snapst.Active, Equals, true)
}

type switchScenario struct {
	chanFrom string
	chanTo   string
	cohFrom  string
	cohTo    string
	summary  string
}

var switchScenarios = map[string]switchScenario{
	"no cohort at all": {
		chanFrom: "latest/stable",
		chanTo:   "some-channel/stable",
		cohFrom:  "",
		cohTo:    "",
		summary:  `Switch snap "some-snap" from channel "latest/stable" to "some-channel/stable"`,
	},
	"no cohort, from empty channel": {
		chanFrom: "",
		chanTo:   "some-channel/stable",
		cohFrom:  "",
		cohTo:    "",
		summary:  `Switch snap "some-snap" to channel "some-channel/stable"`,
	},
	"no cohort change requested": {
		chanFrom: "latest/stable",
		chanTo:   "some-channel/stable",
		cohFrom:  "some-cohort",
		cohTo:    "some-cohort",
		summary:  `Switch snap "some-snap" from channel "latest/stable" to "some-channel/stable"`,
	},
	"leave cohort": {
		chanFrom: "latest/stable",
		chanTo:   "latest/stable",
		cohFrom:  "some-cohort",
		cohTo:    "",
		summary:  `Switch snap "some-snap" away from cohort "…me-cohort"`,
	},
	"leave cohort, change channel": {
		chanFrom: "latest/stable",
		chanTo:   "latest/edge",
		cohFrom:  "some-cohort",
		cohTo:    "",
		summary:  `Switch snap "some-snap" from channel "latest/stable" to "latest/edge" and away from cohort "…me-cohort"`,
	},
	"leave cohort, change from empty channel": {
		chanFrom: "",
		chanTo:   "latest/stable",
		cohFrom:  "some-cohort",
		cohTo:    "",
		summary:  `Switch snap "some-snap" to channel "latest/stable" and away from cohort "…me-cohort"`,
	},
	"no channel at all": {
		chanFrom: "",
		chanTo:   "",
		cohFrom:  "some-cohort",
		cohTo:    "some-other-cohort",
		summary:  `Switch snap "some-snap" from cohort "…me-cohort" to "…er-cohort"`,
	},
	"no channel change requested": {
		chanFrom: "latest/stable",
		chanTo:   "latest/stable",
		cohFrom:  "some-cohort",
		cohTo:    "some-other-cohort",
		summary:  `Switch snap "some-snap" from cohort "…me-cohort" to "…er-cohort"`,
	},
	"no channel change requested, from empty cohort": {
		chanFrom: "latest/stable",
		chanTo:   "latest/stable",
		cohFrom:  "",
		cohTo:    "some-cohort",
		summary:  `Switch snap "some-snap" from no cohort to "…me-cohort"`,
	},
	"all change": {
		chanFrom: "latest/stable",
		chanTo:   "latest/edge",
		cohFrom:  "some-cohort",
		cohTo:    "some-other-cohort",
		summary:  `Switch snap "some-snap" from channel "latest/stable" to "latest/edge" and from cohort "…me-cohort" to "…er-cohort"`,
	},
	"all change, from empty channel": {
		chanFrom: "",
		chanTo:   "latest/stable",
		cohFrom:  "some-cohort",
		cohTo:    "some-other-cohort",
		summary:  `Switch snap "some-snap" to channel "latest/stable" and from cohort "…me-cohort" to "…er-cohort"`,
	},
	"all change, from empty cohort": {
		chanFrom: "latest/stable",
		chanTo:   "latest/edge",
		cohFrom:  "",
		cohTo:    "some-cohort",
		summary:  `Switch snap "some-snap" from channel "latest/stable" to "latest/edge" and from no cohort to "…me-cohort"`,
	},
	"all change, from empty channel and cohort": {
		chanFrom: "",
		chanTo:   "latest/stable",
		cohFrom:  "",
		cohTo:    "some-cohort",
		summary:  `Switch snap "some-snap" to channel "latest/stable" and from no cohort to "…me-cohort"`,
	},
	"no change": {
		chanFrom: "latest/stable",
		chanTo:   "latest/stable",
		cohFrom:  "some-cohort",
		cohTo:    "some-cohort",
		summary:  `No change switch (no-op)`,
	},
}

func (s *snapmgrTestSuite) TestSwitchScenarios(c *C) {
	for k, t := range switchScenarios {
		s.testSwitchScenario(c, k, t)
	}
}

func (s *snapmgrTestSuite) testSwitchScenario(c *C, desc string, t switchScenario) {
	comment := Commentf("%q (%+v)", desc, t)
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
		Channel:  t.chanFrom,
		SnapID:   "foo",
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:         si.Revision,
		TrackingChannel: t.chanFrom,
		CohortKey:       t.cohFrom,
	})

	summary := snapstate.SwitchSummary("some-snap", t.chanFrom, t.chanTo, t.cohFrom, t.cohTo)
	c.Check(summary, Equals, t.summary, comment)
	chg := s.state.NewChange("switch-snap", summary)
	ts, err := snapstate.Switch(s.state, "some-snap", &snapstate.RevisionOptions{
		Channel:     t.chanTo,
		CohortKey:   t.cohTo,
		LeaveCohort: t.cohFrom != "" && t.cohTo == "",
	}, nil)
	c.Assert(err, IsNil, comment)
	chg.AddAll(ts)

	s.settle(c)

	// switch is not really really doing anything backend related
	c.Assert(s.fakeBackend.ops, HasLen, 0, comment)

	expectedChanTo := t.chanTo
	if t.chanTo == "" {
		expectedChanTo = t.chanFrom
	}
	expectedCohTo := t.cohTo

	// ensure the desired channel/cohort has changed
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil, comment)
	c.Assert(snapst.TrackingChannel, Equals, expectedChanTo, comment)
	c.Assert(snapst.CohortKey, Equals, expectedCohTo, comment)

	// ensure the current info has not changed
	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil, comment)
	c.Assert(info.Channel, Equals, t.chanFrom, comment)
}

func (s *snapmgrTestSuite) TestParallelInstallSwitchRunThrough(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
		Channel:  "edge",
		SnapID:   "foo",
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:         si.Revision,
		TrackingChannel: "latest/edge",
	})

	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:         si.Revision,
		TrackingChannel: "latest/edge",
		InstanceKey:     "instance",
	})

	chg := s.state.NewChange("switch-snap", "switch snap to some-channel")
	ts, err := snapstate.Switch(s.state, "some-snap_instance", &snapstate.RevisionOptions{Channel: "some-channel"}, nil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	// switch is not really really doing anything backend related
	c.Assert(s.fakeBackend.ops, HasLen, 0)

	// ensure the desired channel has changed
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap_instance", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst.TrackingChannel, Equals, "some-channel/stable")

	// ensure the current info has not changed
	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)
	c.Assert(info.Channel, Equals, "edge")

	// Ensure that the non-instance snap is unchanged
	var nonInstanceSnapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-snap", &nonInstanceSnapst)
	c.Assert(err, IsNil)
	c.Assert(nonInstanceSnapst.TrackingChannel, Equals, "latest/edge")
}

func (s *snapmgrTestSuite) TestDisableDoesNotEnableAgain(c *C) {
	si := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  snap.R(7),
		Active:   false,
	})

	ts, err := snapstate.Disable(s.state, "some-snap")
	c.Assert(err, ErrorMatches, `snap "some-snap" already disabled`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestEnsureRemovesVulnerableCoreSnap(c *C) {
	s.testEnsureRemovesVulnerableSnap(c, "core")
}

func (s *snapmgrTestSuite) TestEnsureRemovesVulnerableSnapdSnap(c *C) {
	s.testEnsureRemovesVulnerableSnap(c, "snapd")
}

func (s *snapmgrTestSuite) testEnsureRemovesVulnerableSnap(c *C, instanceName naming.InstanceName) {
	// make the currently installed snap info file fixed but an old version
	// vulnerable
	fixedInfoFile := `
VERSION=2.57.6+g1.479e745-dirty
SNAPD_APPARMOR_REEXEC=1
`
	vulnInfoFile := `
VERSION=2.57.5+g1.479e745-dirty
SNAPD_APPARMOR_REEXEC=1
`

	// revision 1 vulnerable
	infoFile := filepath.Join(dirs.SnapMountDir, instanceName.String(), "1", dirs.CoreLibExecDir, "info")
	err := os.MkdirAll(filepath.Dir(infoFile), 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(infoFile, []byte(vulnInfoFile), 0644)
	c.Assert(err, IsNil)

	// revision 2 fixed
	infoFile2 := filepath.Join(dirs.SnapMountDir, instanceName.String(), "2", dirs.CoreLibExecDir, "info")
	err = os.MkdirAll(filepath.Dir(infoFile2), 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(infoFile2, []byte(fixedInfoFile), 0644)
	c.Assert(err, IsNil)

	// revision 11 fixed
	infoFile11 := filepath.Join(dirs.SnapMountDir, instanceName.String(), "11", dirs.CoreLibExecDir, "info")
	err = os.MkdirAll(filepath.Dir(infoFile11), 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(infoFile11, []byte(fixedInfoFile), 0644)
	c.Assert(err, IsNil)

	// use generic classic model
	r := snapstatetest.UseFallbackDeviceModel()
	defer r()

	st := s.state
	st.Lock()
	// ensure that only this specific snap is installed
	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "snapd", nil)

	snapSt := &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: instanceName.SnapName().String(), Revision: snap.R(1)},
			{RealName: instanceName.SnapName().String(), Revision: snap.R(2)},
			{RealName: instanceName.SnapName().String(), Revision: snap.R(11)},
		}),
		Current:  snap.R(11),
		SnapType: "os",
	}
	if instanceName == naming.Snapd {
		snapSt.SnapType = "snapd"
	}
	snapstate.Set(s.state, instanceName, snapSt)
	st.Unlock()

	// special policy only on classic
	r = release.MockOnClassic(true)
	defer r()
	ensureErr := s.snapmgr.Ensure()
	c.Assert(ensureErr, IsNil)

	// we should have created a single remove change for revision 1, revision 2
	// should have been left alone
	st.Lock()
	defer st.Unlock()

	allChgs := st.Changes()
	c.Assert(allChgs, HasLen, 1)
	removeChg := allChgs[0]
	c.Assert(removeChg.Status(), Equals, state.DoStatus)
	c.Assert(removeChg.Kind(), Equals, "remove-snap")
	c.Assert(removeChg.Summary(), Equals, fmt.Sprintf(`Remove inactive vulnerable %q snap (1)`, instanceName))

	c.Assert(removeChg.Tasks(), HasLen, 2)
	clearSnap := removeChg.Tasks()[0]
	discardSnap := removeChg.Tasks()[1]
	c.Assert(clearSnap.Kind(), Equals, "clear-snap")
	c.Assert(discardSnap.Kind(), Equals, "discard-snap")
	var snapsup snapstate.SnapSetup
	err = clearSnap.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)
	c.Assert(snapsup.SideInfo.Revision, Equals, snap.R(1))

	// and we set the appropriate key in the state
	var removeDone bool
	st.Get(instanceName.String()+"-snap-cve-2022-3328-vuln-removed", &removeDone)
	c.Assert(removeDone, Equals, true)
}

func (s *snapmgrTestSuite) TestEnsureChecksSnapdInfoFileOnClassicOnly(c *C) {
	// delete the core/snapd snap info files - they should always exist in real
	// devices, but deleting them here makes it so we can see the failure
	// trying to read the files easily

	infoFile := filepath.Join(dirs.SnapMountDir, "core", "1", dirs.CoreLibExecDir, "info")
	err := os.Remove(infoFile)
	c.Assert(err, IsNil)

	// special policy only on classic
	r := release.MockOnClassic(true)
	defer r()
	ensureErr := s.snapmgr.Ensure()
	c.Assert(ensureErr, ErrorMatches, "cannot open snapd info file.*")

	// if we are not on classic nothing happens
	r = release.MockOnClassic(false)
	defer r()

	ensureErr = s.snapmgr.Ensure()
	c.Assert(ensureErr, IsNil)
}

func (s *snapmgrTestSuite) TestEnsureSkipsCheckingSnapdSnapInfoFileWhenStateSet(c *C) {
	// we default from SetUp to having the core snap installed, remove it so we
	// only have the snapd snap available
	s.state.Lock()
	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})
	s.state.Unlock()

	s.testEnsureSkipsCheckingSnapdInfoFileWhenStateSet(c, "snapd")
}

func (s *snapmgrTestSuite) TestEnsureSkipsCheckingCoreSnapInfoFileWhenStateSet(c *C) {
	s.testEnsureSkipsCheckingSnapdInfoFileWhenStateSet(c, "core")
}

func (s *snapmgrTestSuite) TestEnsureSkipsCheckingBothCoreAndSnapdSnapsInfoFileWhenStateSet(c *C) {
	// special policy only on classic
	r := release.MockOnClassic(true)
	defer r()

	st := s.state
	// also set snapd snapd as installed
	st.Lock()
	snapstate.Set(st, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})
	st.Unlock()

	infoFileFor := func(snapName string) string {
		return filepath.Join(dirs.SnapMountDir, snapName, "1", dirs.CoreLibExecDir, "info")
	}

	// delete both snapd and core snap info files
	for _, snapName := range []string{"core", "snapd"} {
		err := os.Remove(infoFileFor(snapName))
		c.Assert(err, IsNil)
	}

	// make sure Ensure makes a whole hearted attempt to read both files - snapd
	// is tried first
	ensureErr := s.snapmgr.Ensure()
	c.Assert(ensureErr, ErrorMatches, fmt.Sprintf(`cannot open snapd info file "%s".*`, infoFileFor("snapd")))

	st.Lock()
	st.Set("snapd-snap-cve-2022-3328-vuln-removed", true)
	st.Unlock()

	// still unhappy about core file missing
	ensureErr = s.snapmgr.Ensure()
	c.Assert(ensureErr, ErrorMatches, fmt.Sprintf(`cannot open snapd info file "%s".*`, infoFileFor("core")))

	// but with core state flag set too, we are now happy
	st.Lock()
	st.Set("core-snap-cve-2022-3328-vuln-removed", true)
	st.Unlock()

	ensureErr = s.snapmgr.Ensure()
	c.Assert(ensureErr, IsNil)
}

func (s *snapmgrTestSuite) testEnsureSkipsCheckingSnapdInfoFileWhenStateSet(c *C, snapName string) {
	// special policy only on classic
	r := release.MockOnClassic(true)
	defer r()

	// delete the snap info file for this snap - they should always exist in
	// real devices, but deleting them here makes it so we can see the failure
	// trying to read the files easily
	infoFile := filepath.Join(dirs.SnapMountDir, snapName, "1", dirs.CoreLibExecDir, "info")
	err := os.Remove(infoFile)
	c.Assert(err, IsNil)

	// make sure it makes a whole hearted attempt to read it
	ensureErr := s.snapmgr.Ensure()
	c.Assert(ensureErr, ErrorMatches, "cannot open snapd info file.*")

	// now it should stop trying to check if state says so
	st := s.state
	st.Lock()
	st.Set(snapName+"-snap-cve-2022-3328-vuln-removed", true)
	st.Unlock()

	ensureErr = s.snapmgr.Ensure()
	c.Assert(ensureErr, IsNil)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesAtSeedPolicy(c *C) {
	// special policy only on classic
	r := release.MockOnClassic(true)
	defer r()
	// set at not seeded yet
	st := s.state
	st.Lock()
	st.Set("seeded", nil)
	st.Unlock()

	s.snapmgr.Ensure()

	st.Lock()
	defer st.Unlock()

	// check that refresh policies have run in this case
	var t1 time.Time
	err := st.Get("last-refresh-hints", &t1)
	c.Check(err, IsNil)
	tr := config.NewTransaction(st)
	err = tr.Get("core", "refresh.hold", &t1)
	c.Check(err, IsNil)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesAtSeedPolicyNopAtPreseed(c *C) {
	// special policy only on classic
	r := release.MockOnClassic(true)
	defer r()
	// set at not seeded yet
	st := s.state
	st.Lock()
	st.Set("seeded", nil)
	st.Unlock()
	// preseed time
	snapstate.SetPreseed(s.snapmgr, true)

	s.snapmgr.Ensure()

	st.Lock()
	defer st.Unlock()

	// check that refresh policies have *NOT* run in this case
	var t1 time.Time
	err := st.Get("last-refresh-hints", &t1)
	c.Check(err, testutil.ErrorIs, state.ErrNoState)
	tr := config.NewTransaction(st)
	err = tr.Get("core", "refresh.hold", &t1)
	c.Check(config.IsNoOption(err), Equals, true)
}

func (s *snapmgrTestSuite) TestEsnureCleansOldSideloads(c *C) {
	filenames := func() []string {
		filenames, _ := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
		return filenames
	}

	// prevent removing snap file
	snapstate.SetEnsuredDownloadsCleanedNext(s.snapmgr, time.Now().Add(time.Hour))

	defer snapstate.MockLocalInstallCleanupWait(200 * time.Millisecond)()
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0700), IsNil)
	// validity check; note * in go glob matches .foo
	c.Assert(filenames(), HasLen, 0)

	s0 := filepath.Join(dirs.SnapBlobDir, "some.snap")
	s1 := filepath.Join(dirs.SnapBlobDir, dirs.LocalInstallBlobTempPrefix+"-12345.snap")
	s2 := filepath.Join(dirs.SnapBlobDir, dirs.LocalInstallBlobTempPrefix+"-67890.snap")

	c.Assert(os.WriteFile(s0, nil, 0600), IsNil)
	c.Assert(os.WriteFile(s1, nil, 0600), IsNil)
	c.Assert(os.WriteFile(s2, nil, 0600), IsNil)

	t1 := time.Now()
	t0 := t1.Add(-time.Hour)

	c.Assert(os.Chtimes(s0, t0, t0), IsNil)
	c.Assert(os.Chtimes(s1, t0, t0), IsNil)
	c.Assert(os.Chtimes(s2, t1, t1), IsNil)

	// all there
	c.Assert(filenames(), DeepEquals, []string{s1, s2, s0})

	// set last cleanup in the future
	defer snapstate.MockLocalInstallLastCleanup(t1.Add(time.Minute))()
	s.snapmgr.Ensure()
	// all there ( -> cleanup not done)
	c.Assert(filenames(), DeepEquals, []string{s1, s2, s0})

	// set last cleanup to epoch
	snapstate.MockLocalInstallLastCleanup(time.Time{})

	now := t1
	restore := snapstate.MockTimeNow(func() time.Time {
		return now
	})
	defer restore()

	s.snapmgr.Ensure()
	// oldest sideload gone
	c.Assert(filenames(), DeepEquals, []string{s2, s0})

	now = t1.Add(200 * time.Millisecond)
	s.snapmgr.Ensure()
	// all sideloads gone
	c.Assert(filenames(), DeepEquals, []string{s0})
}

type cleaningFakeStore struct {
	fakeStore

	cleanDownloadsCacheCalls int
	cleanDownloadsCacheErr   error
}

func (f *cleaningFakeStore) CleanDownloadsCache() error {
	f.cleanDownloadsCacheCalls++
	return f.cleanDownloadsCacheErr
}

func (s *snapmgrTestSuite) TestEnsureContinuesIndependentSeededWorkWithoutDeviceContext(c *C) {
	cf := cleaningFakeStore{}
	s.state.Lock()
	snapstate.ReplaceStore(s.state, &cf)
	s.state.Unlock()

	restore := snapstatetest.MockDeviceContext(nil)
	defer restore()
	snapstate.SetStoreCacheCleanNext(s.snapmgr, time.Time{})

	err := s.snapmgr.Ensure()
	c.Check(err, testutil.ErrorIs, state.ErrNoState)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 1)
}

func (s *snapmgrTestSuite) TestEnsureSnapStoreCacheCleanHappy(c *C) {
	cf := cleaningFakeStore{}
	s.state.Lock()
	snapstate.ReplaceStore(s.state, &cf)
	s.state.Unlock()

	now := time.Now()
	// start with 0 time
	snapstate.SetStoreCacheCleanNext(s.snapmgr, time.Time{})

	restore := snapstate.MockTimeNow(func() time.Time {
		return now
	})
	defer restore()

	err := s.snapmgr.Ensure()
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 1)
	whenNext := snapstate.GetStoreCacheCleanNext(s.snapmgr)
	c.Check(whenNext, Equals, now.Add(24*time.Hour))

	// ensure cleanup runs
	snapstate.SetStoreCacheCleanNext(s.snapmgr, now.Add(-30*24*time.Hour))

	err = s.snapmgr.Ensure()
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 2)

	// advance time by tiny amount
	now = now.Add(200 * time.Millisecond)
	// cleanup does not run again
	err = s.snapmgr.Ensure()
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 2)
	// next cleanup time is unchanged
	c.Check(snapstate.GetStoreCacheCleanNext(s.snapmgr), Equals, whenNext)

	// advance time so that another cleanup happens
	now = whenNext.Add(time.Second)
	err = s.snapmgr.Ensure()
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 3)
}

func (s *snapmgrTestSuite) TestEnsureSnapStoreCacheCleanWithError(c *C) {
	cf := cleaningFakeStore{
		cleanDownloadsCacheErr: errors.New("mock error"),
	}

	s.state.Lock()
	snapstate.ReplaceStore(s.state, &cf)
	s.state.Unlock()

	now := time.Now()
	// ensure cleanup runs
	snapstate.SetStoreCacheCleanNext(s.snapmgr, now.Add(-30*24*time.Hour))

	restore := snapstate.MockTimeNow(func() time.Time {
		return now
	})
	defer restore()

	err := s.snapmgr.Ensure()
	// generic errors are dropped
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 1)
	// next cleanup runs after the default period
	c.Check(snapstate.GetStoreCacheCleanNext(s.snapmgr), Equals, now.Add(24*time.Hour))
}

func (s *snapmgrTestSuite) TestEnsureSnapStoreCacheCleanBusy(c *C) {
	cf := cleaningFakeStore{
		cleanDownloadsCacheErr: store.ErrCleanupBusy,
	}

	s.state.Lock()
	snapstate.ReplaceStore(s.state, &cf)
	s.state.Unlock()

	now := time.Now()
	// ensure cleanup runs
	snapstate.SetStoreCacheCleanNext(s.snapmgr, now.Add(-30*24*time.Hour))

	restore := snapstate.MockTimeNow(func() time.Time {
		return now
	})
	defer restore()

	err := s.snapmgr.Ensure()
	// busy error does not fail ensure
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 1)
	// cache busy are retried sooner
	c.Check(snapstate.GetStoreCacheCleanNext(s.snapmgr), Equals, now.Add(time.Hour))

	// advance time
	now = now.Add(time.Hour + time.Second)

	// back to the default period after another call
	cf.cleanDownloadsCacheErr = nil
	err = s.snapmgr.Ensure()
	c.Check(err, IsNil)
	c.Check(cf.cleanDownloadsCacheCalls, Equals, 2)
	c.Check(snapstate.GetStoreCacheCleanNext(s.snapmgr), Equals, now.Add(24*time.Hour))
}

func (s *snapmgrTestSuite) verifyRefreshLast(c *C) {
	var lastRefresh time.Time

	s.state.Get("last-refresh", &lastRefresh)
	c.Check(time.Now().Year(), Equals, lastRefresh.Year())
}

func makeTestRefreshConfig(st *state.State) {
	// avoid special at seed policy
	now := time.Now()
	st.Set("last-refresh", time.Date(2009, 8, 13, 8, 0, 5, 0, now.Location()))

	tr := config.NewTransaction(st)
	tr.Set("core", "refresh.timer", "00:00-23:59")
	tr.Commit()
}

func (s *snapmgrTestSuite) TestEnsureRefreshRefusesLegacyWeekdaySchedules(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	logbuf, restore := logger.MockLogger()
	defer restore()

	s.state.Set("last-refresh", time.Date(2009, 8, 13, 8, 0, 5, 0, time.UTC))
	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", "")
	tr.Set("core", "refresh.schedule", "00:00-23:59/mon@12:00-14:00")
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.se.Ensure()
	s.state.Lock()

	c.Check(logbuf.String(), testutil.Contains, `cannot use refresh.schedule configuration: cannot parse "mon@12:00": not a valid time`)
	schedule, legacy, err := s.snapmgr.RefreshSchedule()
	c.Assert(err, IsNil)
	c.Check(schedule, Equals, "00:00~24:00/4")
	c.Check(legacy, Equals, false)

	tr = config.NewTransaction(s.state)
	refreshTimer := "canary"
	refreshSchedule := "canary"
	c.Assert(tr.Get("core", "refresh.timer", &refreshTimer), IsNil)
	c.Assert(tr.Get("core", "refresh.schedule", &refreshSchedule), IsNil)
	c.Check(refreshTimer, Equals, "")
	c.Check(refreshSchedule, Equals, "00:00-23:59/mon@12:00-14:00")
}

func (s *snapmgrTestSuite) TestEnsureRefreshLegacyScheduleIsLowerPriority(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	s.state.Set("last-refresh", time.Date(2009, 8, 13, 8, 0, 5, 0, time.UTC))
	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", "00:00-23:59,,mon,12:00-14:00")
	// legacy schedule is invalid
	tr.Set("core", "refresh.schedule", "00:00-23:59/mon@12:00-14:00")
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.se.Ensure()
	s.state.Lock()

	// expecting new refresh.timer to have been used, fallback to legacy was
	// not attempted otherwise it would get reset to the default due to
	// refresh.schedule being garbage
	schedule, legacy, err := s.snapmgr.RefreshSchedule()
	c.Assert(err, IsNil)
	c.Check(schedule, Equals, "00:00-23:59,,mon,12:00-14:00")
	c.Check(legacy, Equals, false)
}

func (s *snapmgrTestSuite) TestEnsureRefreshFallbackToLegacySchedule(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", "")
	tr.Set("core", "refresh.schedule", "00:00-23:59")
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.se.Ensure()
	s.state.Lock()

	// refresh.timer is unset, triggering automatic fallback to legacy
	// schedule if that was set
	schedule, legacy, err := s.snapmgr.RefreshSchedule()
	c.Assert(err, IsNil)
	c.Check(schedule, Equals, "00:00-23:59")
	c.Check(legacy, Equals, true)
}

func (s *snapmgrTestSuite) TestEnsureRefreshFallbackToDefaultOnError(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", "garbage-in")
	tr.Set("core", "refresh.schedule", "00:00-23:59")
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.se.Ensure()
	s.state.Lock()

	// automatic fallback to default schedule if refresh.timer is set but
	// cannot be parsed
	schedule, legacy, err := s.snapmgr.RefreshSchedule()
	c.Assert(err, IsNil)
	c.Check(schedule, Equals, "00:00~24:00/4")
	c.Check(legacy, Equals, false)

	tr = config.NewTransaction(s.state)
	refreshTimer := "canary"
	refreshSchedule := "canary"
	c.Assert(tr.Get("core", "refresh.timer", &refreshTimer), IsNil)
	c.Assert(tr.Get("core", "refresh.schedule", &refreshSchedule), IsNil)
	c.Check(refreshTimer, Equals, "garbage-in")
	c.Check(refreshSchedule, Equals, "00:00-23:59")
}

func (s *snapmgrTestSuite) TestEnsureRefreshFallbackOnEmptyToDefaultSchedule(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", "")
	tr.Set("core", "refresh.schedule", "")
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.se.Ensure()
	s.state.Lock()

	// automatic fallback to default schedule if neither refresh.timer nor
	// refresh.schedule was set
	schedule, legacy, err := s.snapmgr.RefreshSchedule()
	c.Assert(err, IsNil)
	c.Check(schedule, Equals, "00:00~24:00/4")
	c.Check(legacy, Equals, false)

	tr = config.NewTransaction(s.state)
	refreshTimer := "canary"
	refreshSchedule := "canary"
	c.Assert(tr.Get("core", "refresh.timer", &refreshTimer), IsNil)
	c.Assert(tr.Get("core", "refresh.schedule", &refreshSchedule), IsNil)
	c.Check(refreshTimer, Equals, "")
	c.Check(refreshSchedule, Equals, "")
}

func (s *snapmgrTestSuite) TestEnsureRefreshesNoUpdate(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	makeTestRefreshConfig(s.state)

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	// nothing needs to be done, but last-refresh got updated
	c.Check(s.state.Changes(), HasLen, 0)
	s.verifyRefreshLast(c)

	// ensure the next-refresh time is reset and re-calculated
	c.Check(s.snapmgr.NextRefresh().IsZero(), Equals, true)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesAlreadyRanInThisInterval(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.CanAutoRefresh = func(*state.State) (bool, error) {
		return true, nil
	}
	nextRefresh := s.snapmgr.NextRefresh()
	c.Check(nextRefresh.IsZero(), Equals, true)

	now := time.Now()
	fakeLastRefresh := now.Add(-1 * time.Hour)
	s.state.Set("last-refresh", fakeLastRefresh)

	tr := config.NewTransaction(s.state)
	tr.Set("core", "refresh.timer", fmt.Sprintf("00:00-%02d:%02d", now.Hour(), now.Minute()))
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	// nothing needs to be done and no refresh was run
	c.Check(s.state.Changes(), HasLen, 0)

	var refreshLast time.Time
	s.state.Get("last-refresh", &refreshLast)
	c.Check(refreshLast.Equal(fakeLastRefresh), Equals, true)

	// but a nextRefresh time got calculated
	nextRefresh = s.snapmgr.NextRefresh()
	c.Check(nextRefresh.IsZero(), Equals, false)

	// run ensure again to test that nextRefresh again to ensure that
	// nextRefresh is not calculated again if nothing changes
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()
	c.Check(s.snapmgr.NextRefresh(), Equals, nextRefresh)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesWithUpdate(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	makeTestRefreshConfig(s.state)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// Ensure() also runs ensureRefreshes() and our test setup has an
	// update for the "some-snap" in our fake store
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	// verify we have an auto-refresh change scheduled now
	c.Assert(s.state.Changes(), HasLen, 1)
	chg := s.state.Changes()[0]
	c.Check(chg.Kind(), Equals, "auto-refresh")
	c.Check(chg.IsReady(), Equals, false)
	s.verifyRefreshLast(c)

	checkIsAutoRefresh(c, chg.Tasks(), true)
	checkIsContinuedAutoRefresh(c, chg.Tasks(), false)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesImmediateWithUpdate(c *C) {
	r := release.MockOnClassic(false)
	defer r()

	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	// lastRefresh is unset/zero => immediate refresh try

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// Ensure() also runs ensureRefreshes() and our test setup has an
	// update for the "some-snap" in our fake store
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	// verify we have an auto-refresh change scheduled now
	c.Assert(s.state.Changes(), HasLen, 1)
	chg := s.state.Changes()[0]
	c.Check(chg.Kind(), Equals, "auto-refresh")
	c.Check(chg.IsReady(), Equals, false)
	s.verifyRefreshLast(c)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesWithUpdateError(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	makeTestRefreshConfig(s.state)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// Ensure() also runs ensureRefreshes() and our test setup has an
	// update for the "some-snap" in our fake store
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	c.Check(s.state.Changes(), HasLen, 1)
	chg := s.state.Changes()[0]
	terr := s.state.NewTask("error-trigger", "simulate an error")
	tasks := chg.Tasks()
	for _, t := range tasks[:len(tasks)-2] {
		terr.WaitFor(t)
	}
	chg.AddTask(terr)

	// run the changes
	s.settle(c)

	s.verifyRefreshLast(c)
}

func (s *snapmgrTestSuite) TestEnsureRefreshesInFlight(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	makeTestRefreshConfig(s.state)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// simulate an in-flight change
	chg := s.state.NewChange("auto-refresh", "...")
	chg.SetStatus(state.DoStatus)
	c.Check(s.state.Changes(), HasLen, 1)

	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()

	// verify no additional change got generated
	c.Check(s.state.Changes(), HasLen, 1)
}

func mockAutoRefreshAssertions(f func(st *state.State, userID int) error) func() {
	origAutoRefreshAssertions := snapstate.AutoRefreshAssertions
	snapstate.AutoRefreshAssertions = f
	return func() {
		snapstate.AutoRefreshAssertions = origAutoRefreshAssertions
	}
}

func (s *snapmgrTestSuite) TestEnsureRefreshesWithUpdateStoreError(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	// avoid special at seed policy
	s.state.Set("last-refresh", time.Time{})
	autoRefreshAssertionsCalled := 0
	restore := mockAutoRefreshAssertions(func(st *state.State, userID int) error {
		// simulate failure in snapstate.AutoRefresh()
		autoRefreshAssertionsCalled++
		return fmt.Errorf("simulate store error")
	})
	defer restore()

	// check that no change got created and that autoRefreshAssertins
	// got called once
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()
	c.Check(s.state.Changes(), HasLen, 0)
	c.Check(autoRefreshAssertionsCalled, Equals, 1)

	// run Ensure() again and check that AutoRefresh() did not run
	// again because to test that lastRefreshAttempt backoff is working
	s.state.Unlock()
	s.snapmgr.Ensure()
	s.state.Lock()
	c.Check(s.state.Changes(), HasLen, 0)
	c.Check(autoRefreshAssertionsCalled, Equals, 1)
}

func (s *snapmgrTestSuite) testEnsureRefreshesDisabledViaSnapdControl(c *C, confSet func(*config.Transaction)) {
	st := s.state
	st.Lock()
	defer st.Unlock()
	snapstate.CanAutoRefresh = func(*state.State) (bool, error) { return true, nil }

	makeTestRefreshConfig(st)

	snapstate.Set(st, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// snapstate.AutoRefresh is called from AutoRefresh()
	autoRefreshAssertionsCalled := 0
	restore := mockAutoRefreshAssertions(func(st *state.State, userID int) error {
		autoRefreshAssertionsCalled++
		return nil
	})
	defer restore()

	tr := config.NewTransaction(st)
	confSet(tr)
	tr.Commit()

	// Ensure() also runs ensureRefreshes()
	st.Unlock()
	s.snapmgr.Ensure()
	st.Lock()

	// no refresh was called (i.e. no update to last-refresh)
	var lastRefresh time.Time
	st.Get("last-refresh", &lastRefresh)
	c.Check(lastRefresh.Year(), Equals, 2009)

	// AutoRefresh was not called
	c.Check(autoRefreshAssertionsCalled, Equals, 0)

	// The last refresh hints got updated
	var lastRefreshHints time.Time
	st.Get("last-refresh-hints", &lastRefreshHints)
	c.Check(lastRefreshHints.Year(), Equals, time.Now().Year())
}

func (s *snapmgrTestSuite) TestEnsureRefreshDisableLegacy(c *C) {
	f := func(tr *config.Transaction) {
		tr.Set("core", "refresh.timer", "")
		tr.Set("core", "refresh.schedule", "managed")
	}
	s.testEnsureRefreshesDisabledViaSnapdControl(c, f)
}

func (s *snapmgrTestSuite) TestEnsureRefreshDisableNew(c *C) {
	f := func(tr *config.Transaction) {
		tr.Set("core", "refresh.timer", "managed")
		tr.Set("core", "refresh.schedule", "")
	}
	s.testEnsureRefreshesDisabledViaSnapdControl(c, f)
}

func (s *snapmgrTestSuite) TestEnsureRefreshDisableNewTrumpsOld(c *C) {
	f := func(tr *config.Transaction) {
		tr.Set("core", "refresh.timer", "managed")
		tr.Set("core", "refresh.schedule", "00:00-12:00")
	}
	s.testEnsureRefreshesDisabledViaSnapdControl(c, f)
}

func (s *snapmgrTestSuite) TestDefaultRefreshScheduleParsing(c *C) {
	l, err := timeutil.ParseSchedule(snapstate.DefaultRefreshSchedule)
	c.Assert(err, IsNil)
	c.Assert(l, HasLen, 1)
}

func (s *snapmgrTestSuite) TestFinishRestartBasics(c *C) {
	r := release.MockOnClassic(true)
	defer r()

	st := s.state
	st.Lock()
	defer st.Unlock()

	task := st.NewTask("auto-connect", "...")

	// not restarting
	restart.MockPending(st, restart.RestartUnset)
	si := &snap.SideInfo{RealName: "some-app"}
	snaptest.MockSnap(c, "name: some-app\nversion: 1", si)
	snapsup := &snapstate.SnapSetup{SideInfo: si}
	err := snapstate.FinishRestart(task, snapsup,
		snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, IsNil)

	// restarting ... we always wait
	restart.MockPending(st, restart.RestartDaemon)
	err = snapstate.FinishRestart(task, snapsup, snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, FitsTypeOf, &state.Retry{})
}

func (s *snapmgrTestSuite) TestFinishRestartNoopWhenPreseeding(c *C) {
	r := release.MockOnClassic(true)
	defer r()

	restorePreseeding := snapdenv.MockPreseeding(true)
	defer restorePreseeding()

	st := s.state
	st.Lock()
	defer st.Unlock()

	task := st.NewTask("auto-connect", "...")

	// not restarting
	si := &snap.SideInfo{RealName: "some-app"}
	snaptest.MockSnap(c, "name: some-app\nversion: 1", si)
	snapsup := &snapstate.SnapSetup{SideInfo: si}
	err := snapstate.FinishRestart(task, snapsup, snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, IsNil)

	restart.MockPending(st, restart.RestartDaemon)
	err = snapstate.FinishRestart(task, snapsup, snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, IsNil)

	// verification: retry when not preseeding
	snapdenv.MockPreseeding(false)
	err = snapstate.FinishRestart(task, snapsup, snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, FitsTypeOf, &state.Retry{})
}

func (s *snapmgrTestSuite) TestFinishRestartWithTaskVariable(c *C) {
	r := release.MockOnClassic(true)
	defer r()

	st := s.state
	st.Lock()
	defer st.Unlock()

	task := st.NewTask("auto-connect", "...")

	si := &snap.SideInfo{RealName: "some-app"}
	snaptest.MockSnap(c, "name: some-app\nversion: 1\ntype: kernel", si)
	snapsup := &snapstate.SnapSetup{SideInfo: si}

	// Set pending reboot so we can use the Retry error to know if
	// FinishRestart would so something or not.
	restart.MockPending(st, restart.RestartDaemon)

	// Error if FinishRestart runs
	err := snapstate.FinishRestart(task, snapsup,
		snapstate.FinishRestartOptions{FinishRestartDefault: true})
	c.Check(err, FitsTypeOf, &state.Retry{})

	// No state.Retry failure if not running by default and
	// finish-restart is not set
	err = snapstate.FinishRestart(task, snapsup,
		snapstate.FinishRestartOptions{FinishRestartDefault: false})
	c.Check(err, IsNil)

	// Retry error if finish-restart is set, RunIfOldChange is ignored
	for _, runIfOldChange := range []bool{true, false} {
		finishRestart := true
		task.Set("finish-restart", &finishRestart)
		err = snapstate.FinishRestart(task, snapsup,
			snapstate.FinishRestartOptions{FinishRestartDefault: runIfOldChange})
		c.Check(err, FitsTypeOf, &state.Retry{})
	}

	// No error if unset though, RunIfOldChange is ignored
	for _, runIfOldChange := range []bool{true, false} {
		finishRestart := false
		task.Set("finish-restart", &finishRestart)
		err = snapstate.FinishRestart(task, snapsup,
			snapstate.FinishRestartOptions{FinishRestartDefault: runIfOldChange})
		c.Check(err, IsNil)
	}
}

func (s *snapmgrTestSuite) TestFinishRestartGeneratesSnapdWrappersOnCore(c *C) {
	r := release.MockOnClassic(false)
	defer r()

	var generateWrappersCalled bool
	restore := snapstate.MockGenerateSnapdWrappers(func(snapInfo *snap.Info, opts *backend.GenerateSnapdWrappersOptions) error {
		c.Assert(snapInfo.SnapName().String(), Equals, "snapd")
		c.Assert(opts, IsNil)
		generateWrappersCalled = true
		return nil
	})
	defer restore()

	st := s.state
	st.Lock()
	defer st.Unlock()

	for i, tc := range []struct {
		onClassic            bool
		expectedWrappersCall bool
		snapName             string
		snapYaml             string
	}{
		{
			onClassic: false,
			snapName:  "snapd",
			snapYaml: `name: snapd
type: snapd
`,
			expectedWrappersCall: true,
		},
		{
			onClassic: true,
			snapName:  "snapd",
			snapYaml: `name: snapd
type: snapd
`,
			expectedWrappersCall: false,
		},
		{
			onClassic:            false,
			snapName:             "some-snap",
			snapYaml:             `name: some-snap`,
			expectedWrappersCall: false,
		},
	} {
		generateWrappersCalled = false
		release.MockOnClassic(tc.onClassic)

		task := st.NewTask("auto-connect", "...")
		si := &snap.SideInfo{Revision: snap.R("x2"), RealName: tc.snapName}
		snapInfo := snaptest.MockSnapCurrent(c, string(tc.snapYaml), si)
		snapsup := &snapstate.SnapSetup{SideInfo: si, Type: snapInfo.SnapType}
		task.Set("snap-setup", snapsup)

		// restarting
		restart.MockPending(st, restart.RestartUnset)
		c.Assert(snapstate.FinishRestart(task, snapsup,
			snapstate.FinishRestartOptions{FinishRestartDefault: true}), IsNil)
		c.Check(generateWrappersCalled, Equals, tc.expectedWrappersCall, Commentf("#%d: %v", i, tc))

		c.Assert(os.RemoveAll(filepath.Join(snap.BaseDir(snapInfo.SnapName().String()), "current")), IsNil)
	}
}

type snapmgrQuerySuite struct {
	st      *state.State
	restore func()
}

var _ = Suite(&snapmgrQuerySuite{})

func (s *snapmgrQuerySuite) SetUpTest(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	restoreSanitize := snap.MockSanitizePlugsSlots(func(snapInfo *snap.Info) {})
	s.restore = func() {
		restoreSanitize()
	}

	s.st = st

	dirs.SetRootDir(c.MkDir())

	// Write a snap.yaml with fake name
	sideInfo11 := &snap.SideInfo{RealName: "name1", Revision: snap.R(11), EditedSummary: "s11", SnapID: "123123123"}
	sideInfo12 := &snap.SideInfo{RealName: "name1", Revision: snap.R(12), EditedSummary: "s12", SnapID: "123123123"}
	instanceSideInfo13 := &snap.SideInfo{RealName: "name1", Revision: snap.R(13), EditedSummary: "s13 instance", SnapID: "123123123"}
	snaptest.MockSnap(c, `
name: name0
version: 1.1
description: |
    Lots of text`, sideInfo11)
	snaptest.MockSnap(c, `
name: name0
version: 1.2
description: |
    Lots of text`, sideInfo12)
	snaptest.MockSnapInstance(c, "name1_instance", `
name: name0
version: 1.3
description: |
    Lots of text`, instanceSideInfo13)
	snapstate.Set(st, "name1", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo11, sideInfo12}),
		Current:  sideInfo12.Revision,
		SnapType: "app",
	})
	snapstate.Set(st, "name1_instance", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{instanceSideInfo13}),
		Current:     instanceSideInfo13.Revision,
		SnapType:    "app",
		InstanceKey: "instance",
	})

	// have also a snap being installed
	/*
		snapstate.Set(st, "installing", &snapstate.SnapState{
			Candidate: &snap.SideInfo{RealName: "installing", Revision: snap.R(1)},
		})
	*/
}

func (s *snapmgrQuerySuite) TearDownTest(c *C) {
	dirs.SetRootDir("")
	s.restore()
}

func (s *snapmgrQuerySuite) TestInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	info, err := snapstate.Info(st, "name1", snap.R(11))
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "name1")
	c.Check(info.Revision, Equals, snap.R(11))
	c.Check(info.Summary(), Equals, "s11")
	c.Check(info.Version, Equals, "1.1")
	c.Check(info.Description(), Equals, "Lots of text")
}

func (s *snapmgrQuerySuite) TestSnapStateCurrentInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	var snapst snapstate.SnapState
	err := snapstate.Get(st, "name1", &snapst)
	c.Assert(err, IsNil)

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "name1")
	c.Check(info.Revision, Equals, snap.R(12))
	c.Check(info.Summary(), Equals, "s12")
	c.Check(info.Version, Equals, "1.2")
	c.Check(info.Description(), Equals, "Lots of text")
	c.Check(info.Media, IsNil)
	c.Check(info.StoreURL, Equals, "")
	c.Check(info.Website(), Equals, "")
}

func (s *snapmgrQuerySuite) TestSnapStateCurrentInfoLoadsAuxiliaryStoreInfo(c *C) {
	storeInfo := backend.AuxStoreInfo{
		Media: snap.MediaInfos{{
			Type: "icon",
			URL:  "http://example.com/favicon.ico",
		}},
		StoreURL: "https://snapcraft.io/my-snap-name",
		Website:  "http://example.com/",
	}

	linkCtx := backend.LinkContext{} // doesn't matter for this test
	_, err := backend.InstallStoreMetadata("123123123", storeInfo, linkCtx)
	c.Check(err, IsNil)

	st := s.st
	st.Lock()
	defer st.Unlock()

	var snapst snapstate.SnapState
	err = snapstate.Get(st, "name1", &snapst)
	c.Assert(err, IsNil)

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "name1")
	c.Check(info.Revision, Equals, snap.R(12))
	c.Check(info.Summary(), Equals, "s12")
	c.Check(info.Version, Equals, "1.2")
	c.Check(info.Description(), Equals, "Lots of text")
	c.Check(info.Media, DeepEquals, storeInfo.Media)
	c.Check(info.StoreURL, Equals, storeInfo.StoreURL)
	c.Check(info.Website(), Equals, storeInfo.Website)
}

func (s *snapmgrQuerySuite) TestSnapStateCurrentInfoParallelInstall(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	var snapst snapstate.SnapState
	err := snapstate.Get(st, "name1_instance", &snapst)
	c.Assert(err, IsNil)

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "name1_instance")
	c.Check(info.Revision, Equals, snap.R(13))
	c.Check(info.Summary(), Equals, "s13 instance")
	c.Check(info.Version, Equals, "1.3")
	c.Check(info.Description(), Equals, "Lots of text")
}

func (s *snapmgrQuerySuite) TestSnapStateCurrentInfoBrokenParallelInstall(c *C) {
	si := &snap.SideInfo{RealName: "foo", Revision: snap.R(1)}
	snapst := &snapstate.SnapState{
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:     si.Revision,
		InstanceKey: "bar",
	}
	binDir := dirs.SnapBinariesDir
	c.Assert(os.MkdirAll(binDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(binDir, "foo_bar"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(binDir, "foo_bar.app"), nil, 0644), IsNil)

	// Simulate missing snap metadata
	restore := snapstate.MockSnapReadInfo(func(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
		c.Check(name.String(), Equals, "foo_bar")
		return nil, snap.NotFoundError{Snap: name, Revision: si.Revision}
	})
	defer restore()

	info, err := snapst.CurrentInfo()
	c.Assert(err, IsNil)
	// The SuggestedName must be a snap name, not an instance name,
	// to correctly find apps in GuessAppsForBroken.
	c.Check(info.SuggestedName, Equals, "foo")
	c.Check(info.InstanceKey, Equals, "bar")
	c.Check(info.InstanceName().String(), Equals, "foo_bar")
	c.Check(info.Apps, HasLen, 2)
	c.Check(info.Apps["foo"], Not(IsNil))
	c.Check(info.Apps["app"], Not(IsNil))
}

func (s *snapmgrQuerySuite) TestSnapStateCurrentInfoErrNoCurrent(c *C) {
	snapst := new(snapstate.SnapState)
	_, err := snapst.CurrentInfo()
	c.Assert(err, Equals, snapstate.ErrNoCurrent)

}

func (s *snapmgrQuerySuite) TestCurrentInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	info, err := snapstate.CurrentInfo(st, "name1")
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "name1")
	c.Check(info.Revision, Equals, snap.R(12))
}

func (s *snapmgrQuerySuite) TestCurrentInfoAbsent(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	_, err := snapstate.CurrentInfo(st, "absent")
	c.Assert(err, ErrorMatches, `snap "absent" is not installed`)
}

func (s *snapmgrQuerySuite) TestActiveInfos(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	infos, err := snapstate.ActiveInfos(st)
	c.Assert(err, IsNil)

	c.Check(infos, HasLen, 2)

	instanceName := "name1_instance"
	if infos[0].InstanceName().String() != instanceName && infos[1].InstanceName().String() != instanceName {
		c.Fail()
	}
	// need stable ordering
	if infos[0].InstanceName().String() == instanceName {
		infos[1], infos[0] = infos[0], infos[1]
	}

	c.Check(infos[0].InstanceName().String(), Equals, "name1")
	c.Check(infos[0].Revision, Equals, snap.R(12))
	c.Check(infos[0].Summary(), Equals, "s12")
	c.Check(infos[0].Version, Equals, "1.2")
	c.Check(infos[0].Description(), Equals, "Lots of text")

	c.Check(infos[1].InstanceName().String(), Equals, "name1_instance")
	c.Check(infos[1].Revision, Equals, snap.R(13))
	c.Check(infos[1].Summary(), Equals, "s13 instance")
	c.Check(infos[1].Version, Equals, "1.3")
	c.Check(infos[1].Description(), Equals, "Lots of text")
}

func (s *snapmgrQuerySuite) TestGadgetInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	deviceCtxNoGadget := deviceWithoutGadgetContext()
	deviceCtx := deviceWithGadgetContext("gadget")

	_, err := snapstate.GadgetInfo(st, deviceCtxNoGadget)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	_, err = snapstate.GadgetInfo(st, deviceCtx)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	sideInfo := &snap.SideInfo{
		RealName: "gadget",
		Revision: snap.R(2),
	}
	snaptest.MockSnap(c, `
name: gadget
type: gadget
version: v1
`, sideInfo)
	snapstate.Set(st, "gadget", &snapstate.SnapState{
		SnapType: "gadget",
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo}),
		Current:  sideInfo.Revision,
	})

	info, err := snapstate.GadgetInfo(st, deviceCtx)
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "gadget")
	c.Check(info.Revision, Equals, snap.R(2))
	c.Check(info.Version, Equals, "v1")
	c.Check(info.Type(), Equals, snap.TypeGadget)
}

func (s *snapmgrQuerySuite) TestKernelInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	deviceCtxNoKernel := &snapstatetest.TrivialDeviceContext{
		DeviceModel: ClassicModel(),
	}
	deviceCtx := &snapstatetest.TrivialDeviceContext{
		DeviceModel: MakeModel(map[string]any{
			"kernel": "pc-kernel",
		}),
	}

	_, err := snapstate.KernelInfo(st, deviceCtxNoKernel)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	_, err = snapstate.KernelInfo(st, deviceCtx)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	sideInfo := &snap.SideInfo{
		RealName: "pc-kernel",
		Revision: snap.R(3),
	}
	snaptest.MockSnap(c, `
name: pc-kernel
type: kernel
version: v2
`, sideInfo)
	snapstate.Set(st, "pc-kernel", &snapstate.SnapState{
		SnapType: "kernel",
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo}),
		Current:  sideInfo.Revision,
	})

	info, err := snapstate.KernelInfo(st, deviceCtx)
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "pc-kernel")
	c.Check(info.Revision, Equals, snap.R(3))
	c.Check(info.Version, Equals, "v2")
	c.Check(info.Type(), Equals, snap.TypeKernel)
}

func (s *snapmgrQuerySuite) TestBootBaseInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	deviceCtxNoBootBase := &snapstatetest.TrivialDeviceContext{
		DeviceModel: ClassicModel(),
	}
	deviceCtx := &snapstatetest.TrivialDeviceContext{
		DeviceModel: MakeModel20("gadget", map[string]any{
			"base": "core20",
		}),
	}

	// add core18 which is *not* used for booting
	si := &snap.SideInfo{RealName: "core18", Revision: snap.R(1)}
	snaptest.MockSnap(c, `
name: core18
type: base
version: v18
`, si)
	snapstate.Set(st, "core18", &snapstate.SnapState{
		SnapType: "base",
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
	})

	_, err := snapstate.BootBaseInfo(st, deviceCtxNoBootBase)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	// no boot-base in the state so ErrNoState
	_, err = snapstate.BootBaseInfo(st, deviceCtx)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	sideInfo := &snap.SideInfo{RealName: "core20", Revision: snap.R(4)}
	snaptest.MockSnap(c, `
name: core20
type: base
version: v20
`, sideInfo)
	snapstate.Set(st, "core20", &snapstate.SnapState{
		SnapType: "base",
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo}),
		Current:  sideInfo.Revision,
	})

	info, err := snapstate.BootBaseInfo(st, deviceCtx)
	c.Assert(err, IsNil)

	c.Check(info.InstanceName().String(), Equals, "core20")
	c.Check(info.Revision, Equals, snap.R(4))
	c.Check(info.Version, Equals, "v20")
	c.Check(info.Type(), Equals, snap.TypeBase)
}

func (s *snapmgrQuerySuite) TestCoreInfoInternal(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	for testNr, t := range []struct {
		expectedSnap  string
		instanceNames []naming.InstanceName
		errMatcher    string
	}{
		// nothing
		{"", []naming.InstanceName{}, state.ErrNoState.Error()},
		// single
		{"core", []naming.InstanceName{"core"}, ""},
		{"ubuntu-core", []naming.InstanceName{"ubuntu-core"}, ""},
		{"hard-core", []naming.InstanceName{"hard-core"}, ""},
		// unrolled loop to ensure we don't pass because
		// the order is randomly right
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		{"core", []naming.InstanceName{"core", "ubuntu-core"}, ""},
		// unknown combination
		{"", []naming.InstanceName{"duo-core", "single-core"}, `unexpected cores.*`},
		// multi-core is not supported
		{"", []naming.InstanceName{"core", "ubuntu-core", "multi-core"}, `unexpected number of cores, got 3`},
	} {
		// clear snapstate
		st.Set("snaps", map[string]*json.RawMessage{})

		for _, instanceName := range t.instanceNames {
			sideInfo := &snap.SideInfo{
				RealName: instanceName.SnapName().String(),
				Revision: snap.R(1),
			}
			snaptest.MockSnap(c, fmt.Sprintf("name: %q\ntype: os\nversion: %q\n", instanceName, instanceName), sideInfo)
			snapstate.Set(st, instanceName, &snapstate.SnapState{
				SnapType: string(snap.TypeOS),
				Active:   true,
				Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo}),
				Current:  sideInfo.Revision,
			})
		}

		info, err := snapstate.CoreInfoInternal(st)
		if t.errMatcher != "" {
			c.Assert(err, ErrorMatches, t.errMatcher)
		} else {
			c.Assert(info, NotNil)
			c.Check(info.InstanceName().String(), Equals, t.expectedSnap, Commentf("(%d) test %q %v", testNr, t.expectedSnap, t.instanceNames))
			c.Check(info.Type(), Equals, snap.TypeOS)
		}
	}
}

func (s *snapmgrQuerySuite) TestHasSnapOfType(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	// an app snap is already setup
	ok, err := snapstate.HasSnapOfType(st, snap.TypeApp)
	c.Assert(err, IsNil)
	c.Check(ok, Equals, true)

	for _, x := range []struct {
		snapName naming.InstanceName
		snapType snap.Type
	}{
		{
			snapName: "gadget",
			snapType: snap.TypeGadget,
		},
		{
			snapName: "core",
			snapType: snap.TypeOS,
		},
		{
			snapName: "kernel",
			snapType: snap.TypeKernel,
		},
		{
			snapName: "base",
			snapType: snap.TypeBase,
		},
	} {
		ok, err := snapstate.HasSnapOfType(st, x.snapType)
		c.Assert(err, IsNil)
		c.Check(ok, Equals, false, Commentf("%q", x.snapType))

		sideInfo := &snap.SideInfo{
			RealName: x.snapName.SnapName().String(),
			Revision: snap.R(2),
		}
		snapstate.Set(st, x.snapName, &snapstate.SnapState{
			SnapType: string(x.snapType),
			Active:   true,
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{sideInfo}),
			Current:  sideInfo.Revision,
		})

		ok, err = snapstate.HasSnapOfType(st, x.snapType)
		c.Assert(err, IsNil)
		c.Check(ok, Equals, true)
	}
}

func (s *snapmgrQuerySuite) TestPreviousSideInfo(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	var snapst snapstate.SnapState
	err := snapstate.Get(st, "name1", &snapst)
	c.Assert(err, IsNil)
	c.Assert(snapst.CurrentSideInfo(), NotNil)
	c.Assert(snapst.CurrentSideInfo().Revision, Equals, snap.R(12))
	c.Assert(snapstate.PreviousSideInfo(&snapst), NotNil)
	c.Assert(snapstate.PreviousSideInfo(&snapst).Revision, Equals, snap.R(11))
}

func (s *snapmgrQuerySuite) TestPreviousSideInfoNoCurrent(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	snapst := &snapstate.SnapState{}
	c.Assert(snapstate.PreviousSideInfo(snapst), IsNil)
}

func (s *snapmgrQuerySuite) TestAll(c *C) {
	st := s.st
	st.Lock()
	defer st.Unlock()

	snapStates, err := snapstate.All(st)
	c.Assert(err, IsNil)
	c.Assert(snapStates, HasLen, 2)

	n, err := snapstate.NumSnaps(st)
	c.Assert(err, IsNil)
	c.Check(n, Equals, 2)

	snapst := snapStates["name1"]
	c.Assert(snapst, NotNil)

	c.Check(snapst.Active, Equals, true)
	c.Check(snapst.CurrentSideInfo(), NotNil)

	info12, err := snap.ReadInfo("name1", snapst.CurrentSideInfo())
	c.Assert(err, IsNil)

	c.Check(info12.InstanceName().String(), Equals, "name1")
	c.Check(info12.Revision, Equals, snap.R(12))
	c.Check(info12.Summary(), Equals, "s12")
	c.Check(info12.Version, Equals, "1.2")
	c.Check(info12.Description(), Equals, "Lots of text")

	info11, err := snap.ReadInfo("name1", snapst.Sequence.Revisions[0].Snap)
	c.Assert(err, IsNil)

	c.Check(info11.InstanceName().String(), Equals, "name1")
	c.Check(info11.Revision, Equals, snap.R(11))
	c.Check(info11.Version, Equals, "1.1")

	instance := snapStates["name1_instance"]
	c.Assert(instance, NotNil)

	c.Check(instance.Active, Equals, true)
	c.Check(instance.CurrentSideInfo(), NotNil)

	info13, err := snap.ReadInfo("name1_instance", instance.CurrentSideInfo())
	c.Assert(err, IsNil)

	c.Check(info13.InstanceName().String(), Equals, "name1_instance")
	c.Check(info13.SnapName().String(), Equals, "name1")
	c.Check(info13.Revision, Equals, snap.R(13))
	c.Check(info13.Summary(), Equals, "s13 instance")
	c.Check(info13.Version, Equals, "1.3")
	c.Check(info13.Description(), Equals, "Lots of text")

	info13other, err := snap.ReadInfo("name1_instance", instance.Sequence.Revisions[0].Snap)
	c.Assert(err, IsNil)
	c.Check(info13, DeepEquals, info13other)
}

func (s *snapmgrQuerySuite) TestAllEmptyAndEmptyNormalisation(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	snapStates, err := snapstate.All(st)
	c.Assert(err, IsNil)
	c.Check(snapStates, HasLen, 0)

	n, err := snapstate.NumSnaps(st)
	c.Assert(err, IsNil)
	c.Check(n, Equals, 0)

	snapstate.Set(st, "foo", nil)

	snapStates, err = snapstate.All(st)
	c.Assert(err, IsNil)
	c.Check(snapStates, HasLen, 0)

	n, err = snapstate.NumSnaps(st)
	c.Assert(err, IsNil)
	c.Check(n, Equals, 0)

	snapstate.Set(st, "foo", &snapstate.SnapState{})

	snapStates, err = snapstate.All(st)
	c.Assert(err, IsNil)
	c.Check(snapStates, HasLen, 0)

	n, err = snapstate.NumSnaps(st)
	c.Assert(err, IsNil)
	c.Check(n, Equals, 0)
}

type snapStateSuite struct{}

var _ = Suite(&snapStateSuite{})

func (s *snapStateSuite) TestSnapStateDevMode(c *C) {
	snapst := &snapstate.SnapState{}
	c.Check(snapst.DevMode, Equals, false)
	snapst.Flags.DevMode = true
	c.Check(snapst.DevMode, Equals, true)
}

func (s *snapStateSuite) TestSnapStateType(c *C) {
	snapst := &snapstate.SnapState{}
	_, err := snapst.Type()
	c.Check(err, ErrorMatches, "snap type unset")

	snapst.SetType(snap.TypeKernel)
	typ, err := snapst.Type()
	c.Assert(err, IsNil)
	c.Check(typ, Equals, snap.TypeKernel)
}

func (s *snapStateSuite) TestCurrentSideInfoEmpty(c *C) {
	var snapst snapstate.SnapState
	c.Check(snapst.CurrentSideInfo(), IsNil)
	c.Check(snapst.Current.Unset(), Equals, true)
}

func (s *snapStateSuite) TestCurrentSideInfoSimple(c *C) {
	si1 := &snap.SideInfo{Revision: snap.R(1)}
	snapst := snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si1}),
		Current:  snap.R(1),
	}
	c.Check(snapst.CurrentSideInfo(), DeepEquals, si1)
}

func (s *snapStateSuite) TestCurrentSideInfoInOrder(c *C) {
	si1 := &snap.SideInfo{Revision: snap.R(1)}
	si2 := &snap.SideInfo{Revision: snap.R(2)}
	snapst := snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si1, si2}),
		Current:  snap.R(2),
	}
	c.Check(snapst.CurrentSideInfo(), DeepEquals, si2)
}

func (s *snapStateSuite) TestCurrentSideInfoOutOfOrder(c *C) {
	si1 := &snap.SideInfo{Revision: snap.R(1)}
	si2 := &snap.SideInfo{Revision: snap.R(2)}
	snapst := snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si1, si2}),
		Current:  snap.R(1),
	}
	c.Check(snapst.CurrentSideInfo(), DeepEquals, si1)
}

func (s *snapStateSuite) TestCurrentSideInfoInconsistent(c *C) {
	snapst := snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{Revision: snap.R(1)},
		}),
	}
	c.Check(func() { snapst.CurrentSideInfo() }, PanicMatches, `snapst.Current and snapst.Sequence.Revisions out of sync:.*`)
}

func (s *snapStateSuite) TestCurrentSideInfoInconsistentWithCurrent(c *C) {
	snapst := snapstate.SnapState{Current: snap.R(17)}
	c.Check(func() { snapst.CurrentSideInfo() }, PanicMatches, `cannot find snapst.Current in the snapst.Sequence.Revisions`)
}

func (s *snapmgrTestSuite) testRevertSequence(c *C, opts *opSeqOpts) *state.TaskSet {
	opts.revert = true
	opts.after = opts.before
	snapst, ts := s.testOpSequence(c, opts)
	// successful revert leaves current == via
	c.Check(snapst.Current.N, Equals, opts.via)

	c.Check(s.fakeBackend.ops.Count("copy-data"), Equals, 0)

	return ts
}

func (s *snapmgrTestSuite) testRevertFailureSequence(c *C, opts *opSeqOpts) *state.TaskSet {
	opts.revert = true
	opts.after = opts.before
	s.fakeBackend.linkSnapFailTrigger = fmt.Sprintf(filepath.Join(dirs.SnapMountDir, "some-snap/%d"), opts.via)
	snapst, ts := s.testOpSequence(c, opts)
	// a failed revert will always end with current unchanged
	c.Check(snapst.Current.N, Equals, opts.current)

	c.Check(s.fakeBackend.ops.Count("copy-data"), Equals, 0)
	c.Check(s.fakeBackend.ops.Count("undo-copy-snap-data"), Equals, 0)

	return ts
}

func (s *snapmgrTestSuite) testTotalRevertFailureSequence(c *C, opts *opSeqOpts) *state.TaskSet {
	opts.revert = true
	opts.fail = true
	opts.after = opts.before
	snapst, ts := s.testOpSequence(c, opts)
	// a failed revert will always end with current unchanged
	c.Check(snapst.Current.N, Equals, opts.current)

	c.Check(s.fakeBackend.ops.Count("copy-data"), Equals, 0)
	c.Check(s.fakeBackend.ops.Count("undo-copy-snap-data"), Equals, 0)

	return ts
}

// *** sequence tests ***

// 1. a boring update
// 1a. ... that works
func (s *snapmgrTestSuite) TestSeqNormal(c *C) {
	s.testUpdateSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 4, after: []int{2, 3, 4}})
}

// 1b. that fails during link
func (s *snapmgrTestSuite) TestSeqNormalFailure(c *C) {
	s.testUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 4})
}

// 1c. that fails after link
func (s *snapmgrTestSuite) TestSeqTotalNormalFailure(c *C) {
	// total updates are failures after sequence trimming => we lose a rev
	s.testTotalUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 4, after: []int{2, 3}})
}

// 2. a boring revert
// 2a. that works
func (s *snapmgrTestSuite) TestSeqRevert(c *C) {
	s.testRevertSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2})
}

// 2b. that fails during link
func (s *snapmgrTestSuite) TestSeqRevertFailure(c *C) {
	s.testRevertFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2})
}

// 2c. that fails after link
func (s *snapmgrTestSuite) TestSeqTotalRevertFailure(c *C) {
	s.testTotalRevertFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2})
}

// 3. a post-revert update
// 3a. that works
func (s *snapmgrTestSuite) TestSeqPostRevert(c *C) {
	s.testUpdateSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 4, after: []int{1, 2, 4}})
}

// 3b. that fails during link
func (s *snapmgrTestSuite) TestSeqPostRevertFailure(c *C) {
	s.testUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 4})
}

// 3c. that fails after link
func (s *snapmgrTestSuite) TestSeqTotalPostRevertFailure(c *C) {
	// lose a rev here as well
	s.testTotalUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 4, after: []int{1, 2}})
}

// 3d. manually requesting the one reverted away from
func (s *snapmgrTestSuite) TestSeqRefreshPostRevertSameRevno(c *C) {
	s.testUpdateSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 3, after: []int{1, 2, 3}})
}

// 4. a post-revert revert
// 4a. that works
func (s *snapmgrTestSuite) TestSeqRevertPostRevert(c *C) {
	s.testRevertSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 1})
}

// 4b. that fails during link
func (s *snapmgrTestSuite) TestSeqRevertPostRevertFailure(c *C) {
	s.testRevertFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 1})
}

// 4c. that fails after link
func (s *snapmgrTestSuite) TestSeqTotalRevertPostRevertFailure(c *C) {
	s.testTotalRevertFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 2, via: 1})
}

// 5. an update that missed a rev
// 5a. that works
func (s *snapmgrTestSuite) TestSeqMissedOne(c *C) {
	s.testUpdateSequence(c, &opSeqOpts{before: []int{1, 2}, current: 2, via: 4, after: []int{1, 2, 4}})
}

// 5b. that fails during link
func (s *snapmgrTestSuite) TestSeqMissedOneFailure(c *C) {
	s.testUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2}, current: 2, via: 4})
}

// 5c. that fails after link
func (s *snapmgrTestSuite) TestSeqTotalMissedOneFailure(c *C) {
	// we don't lose a rev here because len(Seq) < 3 going in
	s.testTotalUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2}, current: 2, via: 4, after: []int{1, 2}})
}

// 6. an update that updates to a revision we already have ("ABA update")
// 6a. that works
func (s *snapmgrTestSuite) TestSeqABA(c *C) {
	s.testUpdateSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2, after: []int{1, 3, 2}})
	c.Check(s.fakeBackend.ops[len(s.fakeBackend.ops)-1], DeepEquals, fakeOp{
		op:    "cleanup-trash",
		name:  "some-snap",
		revno: snap.R(2),
	})
}

// 6b. that fails during link
func (s *snapmgrTestSuite) TestSeqABAFailure(c *C) {
	s.testUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2})
	c.Check(s.fakeBackend.ops.First("cleanup-trash"), IsNil)
}

// 6c that fails after link
func (s *snapmgrTestSuite) TestSeqTotalABAFailure(c *C) {
	// we don't lose a rev here because ABA
	s.testTotalUpdateFailureSequence(c, &opSeqOpts{before: []int{1, 2, 3}, current: 3, via: 2, after: []int{1, 2, 3}})
	// XXX: TODO: NOTE!! WARNING!! etc
	//
	// if this happens in real life, things will be weird. revno 2 will
	// have data that has been copied from 3, instead of old 2's data,
	// because the failure occurred *after* nuking the trash. This can
	// happen when things are chained. Because of this, if it were to
	// *actually* happen the correct end sequence would be [1, 3] and not
	// [1, 2, 3]. IRL this scenario can happen if an update that works is
	// chained to an update that fails. Detecting this case is rather hard,
	// and the end result is not nice, and we want to move cleanup to a
	// separate handler & status that will cope with this better (so trash
	// gets nuked after all tasks succeeded).
}

func (s *snapmgrTestSuite) TestSeqRetainConf(c *C) {
	revseq := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}

	for i := 2; i <= 10; i++ {
		// wot, me, hacky?
		s.TearDownTest(c)
		s.SetUpTest(c)
		s.state.Lock()
		tr := config.NewTransaction(s.state)
		tr.Set("core", "refresh.retain", i)
		tr.Commit()
		s.state.Unlock()

		s.testUpdateSequence(c, &opSeqOpts{before: revseq[:9], current: 9, via: 10, after: revseq[10-i:]})
	}
}

func (s *snapmgrTestSuite) TestRefreshRetain(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	restore := release.MockOnClassic(true)
	defer restore()

	// default value for classic
	c.Assert(snapstate.RefreshRetain(st), Equals, 2)

	release.MockOnClassic(false)
	// default value for core
	c.Assert(snapstate.RefreshRetain(st), Equals, 3)

	buf, restoreLogger := logger.MockLogger()
	defer restoreLogger()

	for i, val := range []struct {
		input    any
		expected int
		msg      string
	}{
		{1, 1, "^$"},
		{json.Number("2"), 2, "^$"},
		{"6", 6, "^$"},
		// invalid => default value for core
		{map[string]any{"foo": "bar"}, 3, `.*internal error: refresh.retain system option has unexpected type: map\[string\]interface {}\n`},
	} {
		tr := config.NewTransaction(s.state)
		tr.Set("core", "refresh.retain", val.input)
		tr.Commit()
		c.Assert(snapstate.RefreshRetain(st), Equals, val.expected, Commentf("#%d", i))
		c.Assert(buf.String(), Matches, val.msg, Commentf("#%d", i))
		buf.Reset()
	}
}

func (s *snapmgrTestSuite) TestSnapStateLocalRevision(c *C) {
	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-7),
	}
	si11 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-11),
	}
	snapst := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si7, &si11}),
		Current:  si7.Revision,
	}
	c.Assert(snapst.LocalRevision(), Equals, snap.R(-11))
}

func (s *snapmgrTestSuite) TestSnapStateNoLocalRevision(c *C) {
	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	snapst := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si7}),
		Current:  si7.Revision,
	}
	c.Assert(snapst.LocalRevision().Unset(), Equals, true)
}

func (s *snapmgrTestSuite) TestSnapStateLocalComponentRevision(c *C) {
	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-7),
	}
	csi0 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(25))
	csi1 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(-3))
	csi2 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(-2))
	csi3 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "othercomp"), snap.R(-13))
	compsSi7 := []*sequence.ComponentState{
		sequence.NewComponentState(csi0, snap.StandardComponent),
		sequence.NewComponentState(csi1, snap.StandardComponent),
		sequence.NewComponentState(csi2, snap.StandardComponent),
		sequence.NewComponentState(csi3, snap.StandardComponent),
	}
	si11 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(-11),
	}
	csi4 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(-8))
	csi5 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "othercomp"), snap.R(-9))
	compsSi11 := []*sequence.ComponentState{
		sequence.NewComponentState(csi4, snap.StandardComponent),
		sequence.NewComponentState(csi5, snap.StandardComponent),
	}
	snapst := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(&si7, compsSi7),
				sequence.NewRevisionSideState(&si11, compsSi11),
				sequence.NewRevisionSideState(&si11, compsSi11),
			}),
		Current: si7.Revision,
	}

	c.Assert(snapst.LocalComponentRevision("mycomp"), Equals, snap.R(-8))
	c.Assert(snapst.LocalComponentRevision("othercomp"), Equals, snap.R(-13))
}

func (s *snapmgrTestSuite) TestSnapStateNoLocalComponentRevision(c *C) {
	si7 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(7),
	}
	csi1 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(3))
	csi2 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(2))
	csi3 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "othercomp"), snap.R(13))
	compsSi7 := []*sequence.ComponentState{
		sequence.NewComponentState(csi1, snap.StandardComponent),
		sequence.NewComponentState(csi2, snap.StandardComponent),
		sequence.NewComponentState(csi3, snap.StandardComponent),
	}
	si11 := snap.SideInfo{
		RealName: "some-snap",
		Revision: snap.R(11),
	}
	csi4 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "mycomp"), snap.R(8))
	csi5 := snap.NewComponentSideInfo(naming.NewComponentRef("some-snap", "othercomp"), snap.R(9))
	compsSi11 := []*sequence.ComponentState{
		sequence.NewComponentState(csi4, snap.StandardComponent),
		sequence.NewComponentState(csi5, snap.StandardComponent),
	}
	snapst := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(&si7, compsSi7),
				sequence.NewRevisionSideState(&si11, compsSi11),
			}),
		Current: si7.Revision,
	}

	c.Assert(snapst.LocalComponentRevision("mycomp"), Equals, snap.R(0))
	c.Assert(snapst.LocalComponentRevision("othercomp"), Equals, snap.R(0))
}

func tasksWithKind(ts *state.TaskSet, kind string) []*state.Task {
	var tasks []*state.Task
	for _, task := range ts.Tasks() {
		if task.Kind() == kind {
			tasks = append(tasks, task)
		}
	}
	return tasks
}

var gadgetYaml = `
defaults:
    somesnapidididididididididididid:
        key: value

volumes:
    volume-id:
        bootloader: grub
`

func (s *snapmgrTestSuite) prepareGadget(c *C, extraGadgetYaml ...string) {
	gadgetSideInfo := &snap.SideInfo{RealName: "the-gadget", SnapID: "the-gadget-id", Revision: snap.R(1)}
	gadgetInfo := snaptest.MockSnap(c, `
name: the-gadget
type: gadget
version: 1.0
`, gadgetSideInfo)

	gadgetYamlWhole := strings.Join(append([]string{gadgetYaml}, extraGadgetYaml...), "")
	err := os.WriteFile(filepath.Join(gadgetInfo.MountDir(), "meta/gadget.yaml"), []byte(gadgetYamlWhole), 0600)
	c.Assert(err, IsNil)

	snapstate.Set(s.state, "the-gadget", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&gadgetInfo.SideInfo}),
		Current:  snap.R(1),
		SnapType: "gadget",
	})
}

func deviceWithGadgetContext(gadgetName string) snapstate.DeviceContext {
	return &snapstatetest.TrivialDeviceContext{
		DeviceModel: MakeModel(map[string]any{
			"gadget": gadgetName,
		}),
	}
}

func deviceWithGadgetContext20(gadgetName string) snapstate.DeviceContext {
	return &snapstatetest.TrivialDeviceContext{
		DeviceModel: MakeModel20(gadgetName, nil),
	}
}

func deviceWithoutGadgetContext() snapstate.DeviceContext {
	return &snapstatetest.TrivialDeviceContext{
		DeviceModel: ClassicModel(),
	}
}

func verifyTransitionConnectionsTasks(c *C, ts *state.TaskSet) {
	c.Check(taskKinds(ts.Tasks()), DeepEquals, []string{
		"transition-ubuntu-core",
	})

	transIf := ts.Tasks()[0]
	var oldName, newName string
	err := transIf.Get("old-name", &oldName)
	c.Assert(err, IsNil)
	c.Check(oldName, Equals, "ubuntu-core")

	err = transIf.Get("new-name", &newName)
	c.Assert(err, IsNil)
	c.Check(newName, Equals, "core")
}

func (s *snapmgrTestSuite) TestTransitionCoreTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	tsl, err := snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)

	c.Assert(tsl, HasLen, 3)
	// 1. install core
	verifyInstallTasks(c, snap.TypeOS, runCoreConfigure, 0, tsl[0])
	// 2 transition-connections
	verifyTransitionConnectionsTasks(c, tsl[1])
	// 3 remove-ubuntu-core
	verifyCoreRemoveTasks(c, tsl[2])
}

func (s *snapmgrTestSuite) TestTransitionCoreTasksWithIntegrityData(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:          true,
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "os",
		TrackingChannel: "channel-with-integrity-data",
	})

	tsl, err := snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)
	c.Assert(tsl, HasLen, 3)

	snapsup, err := snapstate.TaskSnapSetup(tsl[0].Tasks()[0])
	c.Assert(err, IsNil)
	c.Check(snapsup.InstanceName().String(), Equals, "core")
	c.Assert(snapsup.IntegrityDataDownloadInfos, HasLen, 2)
	c.Check(snapsup.IntegrityDataDownloadInfos[0].Digest, Equals, "digest1")
	c.Check(snapsup.IntegrityDataDownloadInfos[1].Digest, Equals, "digest2")
}

func (s *snapmgrTestSuite) TestTransitionCoreTasksWithUbuntuCoreAndCore(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})
	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	tsl, err := snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)

	c.Assert(tsl, HasLen, 2)
	// 1. transition connections
	verifyTransitionConnectionsTasks(c, tsl[0])
	// 2. remove ubuntu-core
	verifyCoreRemoveTasks(c, tsl[1])
}

func (s *snapmgrTestSuite) TestTransitionCoreRunThrough(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:          true,
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "os",
		TrackingChannel: "latest/beta",
	})

	chg := s.state.NewChange("transition-ubuntu-core", "...")
	tsl, err := snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)
	for _, ts := range tsl {
		chg.AddAll(ts)
	}

	s.settle(c)

	// ensure all our tasks ran
	c.Assert(chg.Err(), IsNil)
	c.Assert(chg.IsReady(), Equals, true)
	c.Check(s.fakeStore.downloads, DeepEquals, []fakeDownload{{
		name: "core",
		// the transition has no user associcated with it
		macaroon: "",
		target:   filepath.Join(dirs.SnapBlobDir, "core_11.snap"),
	}})
	expected := fakeOps{
		{
			op: "storesvc-snap-action",
			curSnaps: []store.CurrentSnap{
				{
					InstanceName:    "ubuntu-core",
					SnapID:          "ubuntu-core-snap-id",
					Revision:        snap.R(1),
					TrackingChannel: "latest/beta",
					RefreshedDate:   fakeRevDateEpoch.AddDate(0, 0, 1),
					Epoch:           snap.E("1*"),
					Resources:       make(map[string]snap.Revision),
				},
			},
		},
		{
			op: "storesvc-snap-action:action",
			action: store.SnapAction{
				Action:       "install",
				InstanceName: "core",
				Channel:      "latest/beta",
			},
			revno: snap.R(11),
		},
		{
			op:   "storesvc-download",
			name: "core",
		},
		{
			op:    "validate-snap:Doing",
			name:  "core",
			revno: snap.R(11),
		},
		{
			op:  "current",
			old: "<no-current>",
		},
		{
			op:   "open-snap-file",
			path: filepath.Join(dirs.SnapBlobDir, "core_11.snap"),
			sinfo: snap.SideInfo{
				RealName: "core",
				SnapID:   "core-id",
				Channel:  "latest/beta",
				Revision: snap.R(11),
			},
		},
		{
			op:    "setup-snap",
			name:  "core",
			path:  filepath.Join(dirs.SnapBlobDir, "core_11.snap"),
			revno: snap.R(11),
		},
		{
			op:   "copy-data",
			path: filepath.Join(dirs.SnapMountDir, "core/11"),
			old:  "<no-old>",
		},
		{
			op:   "setup-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "core"),
		},
		{
			op:    "setup-profiles:Doing",
			name:  "core",
			revno: snap.R(11),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "core",
				SnapID:   "core-id",
				Channel:  "latest/beta",
				Revision: snap.R(11),
			},
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "core/11"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "core",
			revno: snap.R(11),
		},
		{
			op: "update-aliases",
		},
		{
			op:   "transition-ubuntu-core:Doing",
			name: "ubuntu-core",
		},
		{
			op:    "auto-disconnect:Doing",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:   "remove-snap-aliases",
			name: "ubuntu-core",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "ubuntu-core",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "ubuntu-core"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "ubuntu-core",
			path: filepath.Join(dirs.SnapDataDir, "ubuntu-core"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
			stype: "os",
		},
		{
			op:   "remove-snap-mount-units",
			name: "ubuntu-core",
		},
		{
			op:   "discard-namespace",
			name: "ubuntu-core",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "ubuntu-core",
		},
		{
			op:   "remove-inhibit-lock",
			name: "ubuntu-core",
		},
		{
			op:   "remove-snap-dir",
			name: "ubuntu-core",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core"),
		},
		{
			op:    "cleanup-trash",
			name:  "core",
			revno: snap.R(11),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestTransitionCoreRunThroughWithCore(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:          true,
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "os",
		TrackingChannel: "latest/stable",
	})
	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Active:          true,
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "core", SnapID: "core-snap-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "os",
		TrackingChannel: "latest/stable",
	})

	chg := s.state.NewChange("transition-ubuntu-core", "...")
	tsl, err := snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)
	for _, ts := range tsl {
		chg.AddAll(ts)
	}

	s.settle(c)

	// ensure all our tasks ran
	c.Assert(chg.Err(), IsNil)
	c.Assert(chg.IsReady(), Equals, true)
	c.Check(s.fakeStore.downloads, HasLen, 0)
	expected := fakeOps{
		{
			op:   "transition-ubuntu-core:Doing",
			name: "ubuntu-core",
		},
		{
			op:    "auto-disconnect:Doing",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:   "remove-snap-aliases",
			name: "ubuntu-core",
		},
		{
			op:   "unlink-snap",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:    "remove-profiles:Doing",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:    "list-non-snapctl-mounts-all",
			name:  "ubuntu-core",
			revno: snap.R(1),
		},
		{
			op:     "remove-snap-mount-units",
			name:   "ubuntu-core",
			origin: "mount-control",
		},
		{
			op:   "remove-snap-data",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:   "remove-snap-common-data",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
		},
		{
			op:   "remove-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "ubuntu-core"),
		},
		{
			op:   "remove-snap-data-dir",
			name: "ubuntu-core",
			path: filepath.Join(dirs.SnapDataDir, "ubuntu-core"),
		},
		{
			op:    "remove-snap-files",
			path:  filepath.Join(dirs.SnapMountDir, "ubuntu-core/1"),
			stype: "os",
		},
		{
			op:   "remove-snap-mount-units",
			name: "ubuntu-core",
		},
		{
			op:   "discard-namespace",
			name: "ubuntu-core",
		},
		{
			op:   "remove-freezer-cgroup",
			name: "ubuntu-core",
		},
		{
			op:   "remove-inhibit-lock",
			name: "ubuntu-core",
		},
		{
			op:   "remove-snap-dir",
			name: "ubuntu-core",
			path: filepath.Join(dirs.SnapMountDir, "ubuntu-core"),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestTransitionCoreStartsAutomatically(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	s.settle(c)

	c.Check(s.state.Changes(), HasLen, 1)
	c.Check(s.state.Changes()[0].Kind(), Equals, "transition-ubuntu-core")
}

func (s *snapmgrTestSuite) TestTransitionCoreTooEarly(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	s.state.Set("seeded", false)
	r := snapstatetest.MockDeviceModel(nil)
	defer r()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	s.settle(c)

	c.Check(s.state.Changes(), HasLen, 0)
	// not counted as a try
	var t time.Time
	err := s.state.Get("ubuntu-core-transition-last-retry-time", &t)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
}

func (s *snapmgrTestSuite) TestTransitionCoreTimeLimitWorks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	// tried 3h ago, no retry
	s.state.Set("ubuntu-core-transition-last-retry-time", time.Now().Add(-3*time.Hour))

	s.settle(c)

	c.Check(s.state.Changes(), HasLen, 0)

	// tried 7h ago, retry
	s.state.Set("ubuntu-core-transition-last-retry-time", time.Now().Add(-7*time.Hour))

	s.settle(c)

	c.Check(s.state.Changes(), HasLen, 1)

	var t time.Time
	s.state.Get("ubuntu-core-transition-last-retry-time", &t)
	c.Assert(time.Since(t) < 2*time.Minute, Equals, true)
}

func (s *snapmgrTestSuite) TestTransitionCoreNoOtherChanges(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})
	chg := s.state.NewChange("unrelated-change", "unfinished change blocks core transition")
	chg.SetStatus(state.DoStatus)

	s.settle(c)

	c.Check(s.state.Changes(), HasLen, 1)
	c.Check(s.state.Changes()[0].Kind(), Equals, "unrelated-change")
}

func (s *snapmgrTestSuite) TestTransitionCoreBlocksOtherChanges(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// if we have a ubuntu-core -> core transition
	chg := s.state.NewChange("transition-ubuntu-core", "...")
	chg.SetStatus(state.DoStatus)

	// other tasks block until the transition is done
	opts := &snapstate.RevisionOptions{Channel: "stable"}
	_, err := snapstate.Install(context.Background(), s.state, "some-snap", opts, s.user.ID, snapstate.Flags{})
	c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	c.Check(err, ErrorMatches, "ubuntu-core to core transition in progress, no other changes allowed until this is done")

	// and when the transition is done, other tasks run
	chg.SetStatus(state.DoneStatus)
	ts, err := snapstate.Install(context.Background(), s.state, "some-snap", opts, s.user.ID, snapstate.Flags{})
	c.Check(err, IsNil)
	c.Check(ts, NotNil)
}

func (s *snapmgrTestSuite) TestTransitionCoreValidationSetsInvalid(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "core",
				"id":       snaptest.AssertedSnapID("core"),
				"presence": "invalid",
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	restore := snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		return vsets, nil
	})
	s.AddCleanup(restore)

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	_, err = snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, ErrorMatches, `cannot install snap "core" due to enforcing rules of validation set 16/foo/bar/3`)
}

func (s *snapmgrTestSuite) TestTransitionCoreValidationSetsRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "core",
				"id":       snaptest.AssertedSnapID("core"),
				"presence": "required",
				"revision": "15",
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	restore := snapstate.MockEnforcedValidationSets(func(st *state.State, extraVss ...*asserts.ValidationSet) (*snapasserts.ValidationSets, error) {
		return vsets, nil
	})
	s.AddCleanup(restore)

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "ubuntu-core", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "ubuntu-core", SnapID: "ubuntu-core-snap-id", Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
	})

	_, err = snapstate.TransitionCore(s.state, "ubuntu-core", "core")
	c.Assert(err, IsNil)

	c.Assert(s.fakeBackend.ops, HasLen, 2)
	c.Assert(s.fakeBackend.ops[1], DeepEquals, fakeOp{
		op: "storesvc-snap-action:action",
		action: store.SnapAction{
			Action:         "install",
			InstanceName:   "core",
			Channel:        "",
			Revision:       snap.R(15),
			ValidationSets: []snapasserts.ValidationSetKey{"16/foo/bar/3"},
		},
		revno: snap.R(15),
	})
}

// Keep this test even though transition-to-snapd-snap experimental feature was removed
// to prove that the unlikely case of upgrading snapd with "transition-to-snapd-snap"
// in progress, will still block other changes as required.
func (s *snapmgrTestSuite) TestTransitionSnapdSnapBlocksOtherChanges(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// if we have a snapd transition
	chg := s.state.NewChange("transition-to-snapd-snap", "...")
	chg.SetStatus(state.DoStatus)

	// other tasks block until the transition is done
	_, err := snapstate.Install(context.Background(), s.state, "some-snap", &snapstate.RevisionOptions{Channel: "stable"}, s.user.ID, snapstate.Flags{})
	c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	c.Check(err, ErrorMatches, "transition to snapd snap in progress, no other changes allowed until this is done")

	// and when the transition is done, other tasks run
	chg.SetStatus(state.DoneStatus)
	ts, err := snapstate.Install(context.Background(), s.state, "some-snap", &snapstate.RevisionOptions{Channel: "stable"}, s.user.ID, snapstate.Flags{})
	c.Check(err, IsNil)
	c.Check(ts, NotNil)
}

func (s *snapmgrTestSuite) TestForceDevModeCleanupRunsForUbuntuCore(c *C) {
	s.checkForceDevModeCleanupRuns(c, "ubuntu-core", true)
}

func (s *snapmgrTestSuite) TestForceDevModeCleanupRunsForCore(c *C) {
	s.checkForceDevModeCleanupRuns(c, "core", true)
}

func (s *snapmgrTestSuite) TestForceDevModeCleanupSkipsRando(c *C) {
	s.checkForceDevModeCleanupRuns(c, "rando", false)
}

func (s *snapmgrTestSuite) checkForceDevModeCleanupRuns(c *C, name naming.InstanceName, shouldBeReset bool) {
	r := sandbox.MockForceDevMode(true)
	defer r()
	c.Assert(sandbox.ForceDevMode(), Equals, true)

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, name, &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: name.SnapName().String(),
			SnapID:   "id-id-id",
			Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
		Flags:    snapstate.Flags{DevMode: true},
	})

	var snapst1 snapstate.SnapState
	// validity check
	snapstate.Get(s.state, name, &snapst1)
	c.Assert(snapst1.DevMode, Equals, true)

	s.settle(c)

	var snapst2 snapstate.SnapState
	snapstate.Get(s.state, name, &snapst2)

	c.Check(snapst2.DevMode, Equals, !shouldBeReset)

	var n int
	s.state.Get("fix-forced-devmode", &n)
	c.Check(n, Equals, 1)
}

func (s *snapmgrTestSuite) TestForceDevModeCleanupRunsNoSnaps(c *C) {
	r := sandbox.MockForceDevMode(true)
	defer r()
	c.Assert(sandbox.ForceDevMode(), Equals, true)

	s.state.Lock()
	defer s.state.Unlock()

	s.settle(c)

	var n int
	s.state.Get("fix-forced-devmode", &n)
	c.Check(n, Equals, 1)
}

func (s *snapmgrTestSuite) TestForceDevModeCleanupSkipsNonForcedOS(c *C) {
	r := sandbox.MockForceDevMode(false)
	defer r()
	c.Assert(sandbox.ForceDevMode(), Equals, false)

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: "core",
			SnapID:   "id-id-id",
			Revision: snap.R(1)}}),
		Current:  snap.R(1),
		SnapType: "os",
		Flags:    snapstate.Flags{DevMode: true},
	})

	var snapst1 snapstate.SnapState
	// validity check
	snapstate.Get(s.state, "core", &snapst1)
	c.Assert(snapst1.DevMode, Equals, true)

	s.settle(c)

	var snapst2 snapstate.SnapState
	snapstate.Get(s.state, "core", &snapst2)

	// no change
	c.Check(snapst2.DevMode, Equals, true)

	// not really run at all in fact
	var n int
	s.state.Get("fix-forced-devmode", &n)
	c.Check(n, Equals, 0)
}

func (s *snapmgrTestSuite) TestEnsureAliasesV2(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.AutoAliases = func(st *state.State, info *snap.Info) (map[string]string, error) {
		switch info.InstanceName() {
		case "alias-snap":
			return map[string]string{
				"alias1": "cmd1",
				"alias2": "cmd2",
			}, nil
		}
		return nil, nil
	}

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "snapd", nil)
	snapstate.Set(s.state, "alias-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "alias-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  true,
	})

	s.state.Set("aliases", map[string]map[string]string{
		"alias-snap": {
			"alias1": "auto",
		},
	})

	s.state.Unlock()
	err := s.snapmgr.Ensure()
	s.state.Lock()
	c.Assert(err, IsNil)

	var gone any
	err = s.state.Get("aliases", &gone)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "alias-snap", &snapst)
	c.Assert(err, IsNil)

	c.Check(snapst.AutoAliasesDisabled, Equals, false)
	c.Check(snapst.AliasesPending, Equals, false)
	c.Check(snapst.Aliases, DeepEquals, map[string]*snapstate.AliasTarget{
		"alias1": {Auto: "cmd1"},
		"alias2": {Auto: "cmd2"},
	})

	expected := fakeOps{
		{
			op:   "remove-snap-aliases",
			name: "alias-snap",
		},
		{
			op: "update-aliases",
			aliases: []*backend.Alias{
				{Name: "alias1", Target: "alias-snap.cmd1"},
				{Name: "alias2", Target: "alias-snap.cmd2"},
			},
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestEnsureAliasesV2SnapDisabled(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.AutoAliases = func(st *state.State, info *snap.Info) (map[string]string, error) {
		switch info.InstanceName() {
		case "alias-snap":
			return map[string]string{
				"alias1": "cmd1",
				"alias2": "cmd2",
			}, nil
		}
		return nil, nil
	}

	snapstate.Set(s.state, "core", nil)
	snapstate.Set(s.state, "snapd", nil)
	snapstate.Set(s.state, "alias-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "alias-snap", Revision: snap.R(11)},
		}),
		Current: snap.R(11),
		Active:  false,
	})

	s.state.Set("aliases", map[string]map[string]string{
		"alias-snap": {
			"alias1": "auto",
		},
	})

	s.state.Unlock()
	err := s.snapmgr.Ensure()
	s.state.Lock()
	c.Assert(err, IsNil)

	var gone any
	err = s.state.Get("aliases", &gone)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "alias-snap", &snapst)
	c.Assert(err, IsNil)

	c.Check(snapst.AutoAliasesDisabled, Equals, false)
	c.Check(snapst.AliasesPending, Equals, true)
	c.Check(snapst.Aliases, DeepEquals, map[string]*snapstate.AliasTarget{
		"alias1": {Auto: "cmd1"},
		"alias2": {Auto: "cmd2"},
	})

	expected := fakeOps{
		{
			op:   "remove-snap-aliases",
			name: "alias-snap",
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestEnsureAliasesV2MarkAliasTasksInError(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	s.state.Set("aliases", map[string]map[string]string{
		"alias-snap": {
			"alias1": "auto",
		},
	})

	// pending old alias task
	t := s.state.NewTask("alias", "...")
	t.Set("aliases", map[string]string{})
	chg := s.state.NewChange("alias chg", "...")
	chg.AddTask(t)

	s.state.Unlock()
	err := s.snapmgr.Ensure()
	s.state.Lock()
	c.Assert(err, IsNil)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(chg.IsReady(), Equals, true)
	c.Check(t.Status(), Equals, state.ErrorStatus)
}

func (s *snapmgrTestSuite) TestConflictManyIgnoresConfdbChanges(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.RegisterAffectedSnapsByAttr("hook-setup", func(t *state.Task) ([]string, error) {
		var hooksup hookstate.HookSetup
		if err := t.Get("hook-setup", &hooksup); err != nil {
			return nil, fmt.Errorf("internal error: cannot obtain hook data from task: %s", t.Summary())
		}
		return []string{hooksup.Snap}, nil
	})

	type testcase struct {
		kind  string
		fails bool
	}

	tcs := []testcase{
		{
			kind:  "random",
			fails: true,
		},
		{
			kind: "get-confdb",
		},
		{
			kind: "set-confdb",
		},
	}

	for i, tc := range tcs {
		chg := s.state.NewChange(tc.kind, "")
		for _, hook := range []string{"load-view-setup", "save-view-setup", "change-view-setup", "observe-view-setup", "query-view-setup"} {
			hookSup := &hookstate.HookSetup{
				Snap: "some-snap",
				Hook: hook,
			}
			chg.AddTask(hookstate.HookTask(s.state, "summary", hookSup, nil))
		}

		err := snapstate.CheckChangeConflictMany(s.state, []string{"some-snap"}, "")
		cmt := Commentf("testcase %d (0-indexed)", i)
		if tc.fails {
			c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{}, cmt)
		} else {
			c.Assert(err, IsNil, cmt)
		}
		chg.SetStatus(state.DoneStatus)
	}
}

func (s *snapmgrTestSuite) TestConflictMany(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, instanceName := range []naming.InstanceName{"a-snap", "b-snap"} {
		snapstate.Set(s.state, instanceName, &snapstate.SnapState{
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
				{RealName: instanceName.SnapName().String(), Revision: snap.R(11)},
			}),
			Current: snap.R(11),
			Active:  false,
		})

		ts, err := snapstate.Enable(s.state, instanceName)
		c.Assert(err, IsNil)
		// need a change to make the tasks visible
		s.state.NewChange("enable", "...").AddAll(ts)
	}

	// things that should be ok:
	for _, m := range [][]string{
		{}, //nothing
		{"c-snap"},
		{"c-snap", "d-snap", "e-snap", "f-snap"},
	} {
		c.Check(snapstate.CheckChangeConflictMany(s.state, m, ""), IsNil)
	}

	// things that should not be ok:
	for _, m := range [][]string{
		{"a-snap"},
		{"a-snap", "b-snap"},
		{"a-snap", "c-snap"},
		{"b-snap", "c-snap"},
	} {
		err := snapstate.CheckChangeConflictMany(s.state, m, "")
		c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{})
		c.Check(err, ErrorMatches, `snap "[^"]*" has "enable" change in progress`)
	}
}

func (s *snapmgrTestSuite) TestConflictChangeId(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snaps := []naming.InstanceName{"a", "b", "c"}
	changes := make([]*state.Change, len(snaps))

	for i, name := range snaps {
		snapstate.Set(s.state, name, &snapstate.SnapState{
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
				{RealName: name.SnapName().String(), Revision: snap.R(11)},
			}),
			Current: snap.R(11),
		})

		ts, err := snapstate.Enable(s.state, name)
		c.Assert(err, IsNil)

		changes[i] = s.state.NewChange("enable", "...")
		changes[i].AddAll(ts)
	}

	for i, name := range snaps {
		err := snapstate.CheckChangeConflictMany(s.state, []string{name.String()}, "")
		c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{})

		conflictErr := err.(*snapstate.ChangeConflictError)
		c.Assert(conflictErr.ChangeID, Equals, changes[i].ID())
	}
}

func (s *snapmgrTestSuite) TestConflictRemodeling(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	chg := s.state.NewChange("remodel", "...")
	chg.SetStatus(state.DoingStatus)

	err := snapstate.CheckChangeConflictMany(s.state, []string{"a-snap"}, "")
	c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	c.Check(err, ErrorMatches, `remodeling in progress, no other changes allowed until this is done`)

	// a remodel conflicts with another remodel
	err = snapstate.CheckChangeConflictRunExclusively(s.state, "remodel")
	c.Check(err, ErrorMatches, `remodeling in progress, no other changes allowed until this is done`)

	// we have a remodel change in state, a remodel change triggers are conflict
	err = snapstate.CheckChangeConflictRunExclusively(s.state, "create-recovery-system")
	c.Check(err, ErrorMatches, `remodeling in progress, no other changes allowed until this is done`)
}

func (s *snapmgrTestSuite) TestConflictCreateRecovery(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	chg := s.state.NewChange("create-recovery-system", "...")
	c.Check(chg.IsReady(), Equals, false)
	chg.SetStatus(state.DoingStatus)

	err := snapstate.CheckChangeConflictMany(s.state, []string{"a-snap"}, "")
	c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	c.Check(err, ErrorMatches, `creating recovery system in progress, no other changes allowed until this is done`)

	// remodeling conflicts with a change that creates a recovery system
	err = snapstate.CheckChangeConflictRunExclusively(s.state, "remodel")
	c.Check(err, ErrorMatches, `creating recovery system in progress, no other changes allowed until this is done`)

	// so does another another create recovery system change
	err = snapstate.CheckChangeConflictRunExclusively(s.state, "create-recovery-system")
	c.Check(err, ErrorMatches, `creating recovery system in progress, no other changes allowed until this is done`)
}

func (s *snapmgrTestSuite) TestConflictSeedRefresh(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, kind := range []string{"refresh-snap", "revert-snap", "install-snap"} {
		chg := s.state.NewChange(kind, "...")
		chg.AddTask(s.state.NewTask("create-recovery-system", "..."))
		chg.SetStatus(state.DoingStatus)

		err := snapstate.CheckChangeConflictMany(s.state, []string{"a-snap"}, "")
		c.Check(err, FitsTypeOf, &snapstate.ChangeConflictError{}, Commentf("change kind: %s", kind))
		c.Check(err, ErrorMatches, `seed refresh in progress, no other changes allowed until this is done`, Commentf("change kind: %s", kind))

		err = snapstate.CheckChangeConflictRunExclusively(s.state, "create-recovery-system")
		c.Check(err, ErrorMatches, `seed refresh in progress, no other changes allowed until this is done`, Commentf("change kind: %s", kind))

		chg.SetStatus(state.DoneStatus)
	}
}

func (s *snapmgrTestSuite) TestConflictExclusive(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	chg := s.state.NewChange("install-snap-a", "...")
	chg.SetStatus(state.DoingStatus)

	// a remodel conflicts with any other change
	err := snapstate.CheckChangeConflictRunExclusively(s.state, "remodel")
	c.Check(err, ErrorMatches, `other changes in progress \(conflicting change "install-snap-a"\), change "remodel" not allowed until they are done`)
	c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	conflictErr := err.(*snapstate.ChangeConflictError)
	c.Assert(conflictErr.ChangeID, Equals, chg.ID())

	// and so does the  remodel conflicts with any other change
	err = snapstate.CheckChangeConflictRunExclusively(s.state, "create-recovery-system")
	c.Check(err, ErrorMatches, `other changes in progress \(conflicting change "install-snap-a"\), change "create-recovery-system" not allowed until they are done`)
	c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{})
	conflictErr = err.(*snapstate.ChangeConflictError)
	c.Assert(conflictErr.ChangeID, Equals, chg.ID())
}

func (s *snapmgrTestSuite) TestConflictExclusiveBlockedByRefreshOrRevert(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, kind := range []string{"refresh-snap", "revert-snap"} {
		chg := s.state.NewChange(kind, "...")
		t := s.state.NewTask("prepare-snap", "task")
		t.Set("snap-setup", &snapstate.SnapSetup{
			SideInfo: &snap.SideInfo{
				RealName: "some-snap",
				Revision: snap.R(2),
			},
		})
		chg.AddTask(t)
		chg.SetStatus(state.DoingStatus)

		err := snapstate.CheckChangeConflictRunExclusively(s.state, "remodel")
		c.Assert(err, FitsTypeOf, &snapstate.ChangeConflictError{}, Commentf("change kind: %s", kind))
		c.Check(err, ErrorMatches, `other changes in progress \(conflicting change "`+kind+`"\), change "remodel" not allowed until they are done`)

		cerr := err.(*snapstate.ChangeConflictError)
		c.Check(cerr.ChangeID, Equals, chg.ID())

		chg.SetStatus(state.DoneStatus)
	}
}

type contentStore struct {
	*fakeStore
	state *state.State
}

func (s contentStore) SnapAction(ctx context.Context, currentSnaps []*store.CurrentSnap, actions []*store.SnapAction, assertQuery store.AssertionQuery, user *auth.UserState, opts *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
	sars, _, err := s.fakeStore.SnapAction(ctx, currentSnaps, actions, assertQuery, user, opts)
	if err != nil {
		return nil, nil, err
	}
	if len(sars) < 1 || len(sars) > 2 {
		panic("expected to be queried for install of 1 or 2 snaps at a time")
	}

	var res []store.SnapActionResult
	for _, s := range sars {
		info := s.Info
		switch info.InstanceName() {
		case "snap-content-plug":
			info.Plugs = map[string]*snap.PlugInfo{
				"some-plug": {
					Snap:      info,
					Name:      "shared-content",
					Interface: "content",
					Attrs: map[string]any{
						"default-provider": "snap-content-slot",
						"content":          "shared-content",
					},
				},
			}
		case "snap-content-plug-compat":
			info.Plugs = map[string]*snap.PlugInfo{
				"some-plug": {
					Snap:      info,
					Name:      "shared-content",
					Interface: "content",
					Attrs: map[string]any{
						"default-provider": "snap-content-slot:some-slot",
						"content":          "shared-content",
					},
				},
			}
		case "snap-content-slot":
			info.Slots = map[string]*snap.SlotInfo{
				"some-slot": {
					Snap:      info,
					Name:      "shared-content",
					Interface: "content",
					Attrs: map[string]any{
						"content": "shared-content",
					},
				},
			}
		case "snap-content-circular1":
			info.Plugs = map[string]*snap.PlugInfo{
				"circular-plug1": {
					Snap:      info,
					Name:      "circular-plug1",
					Interface: "content",
					Attrs: map[string]any{
						"default-provider": "snap-content-circular2",
						"content":          "circular2",
					},
				},
			}
			info.Slots = map[string]*snap.SlotInfo{
				"circular-slot1": {
					Snap:      info,
					Name:      "circular-slot1",
					Interface: "content",
					Attrs: map[string]any{
						"content": "circular1",
					},
				},
			}
		case "snap-content-circular2":
			info.Plugs = map[string]*snap.PlugInfo{
				"circular-plug2": {
					Snap:      info,
					Name:      "circular-plug2",
					Interface: "content",
					Attrs: map[string]any{
						"default-provider": "snap-content-circular1",
						"content":          "circular2",
					},
				},
			}
			info.Slots = map[string]*snap.SlotInfo{
				"circular-slot2": {
					Snap:      info,
					Name:      "circular-slot2",
					Interface: "content",
					Attrs: map[string]any{
						"content": "circular1",
					},
				},
			}
		}
		res = append(res, store.SnapActionResult{Info: info})
	}
	return res, nil, err
}

func (s *snapmgrTestSuite) TestSnapManagerLegacyRefreshSchedule(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, t := range []struct {
		in     string
		out    string
		legacy bool
	}{
		{"", snapstate.DefaultRefreshSchedule, false},
		{"invalid schedule", snapstate.DefaultRefreshSchedule, false},
		{"8:00-12:00", "8:00-12:00", true},
		// using the legacy configuration option with a new-style
		// refresh.timer string is rejected (i.e. the legacy parser is
		// used for the parsing)
		{"0:00~24:00/24", snapstate.DefaultRefreshSchedule, false},
	} {
		if t.in != "" {
			tr := config.NewTransaction(s.state)
			tr.Set("core", "refresh.timer", "")
			tr.Set("core", "refresh.schedule", t.in)
			tr.Commit()
		}
		scheduleStr, legacy, err := s.snapmgr.RefreshSchedule()
		c.Check(err, IsNil)
		c.Check(scheduleStr, Equals, t.out)
		c.Check(legacy, Equals, t.legacy)
	}
}

func (s *snapmgrTestSuite) TestSnapManagerRefreshSchedule(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, t := range []struct {
		in  string
		out string
	}{
		{"", snapstate.DefaultRefreshSchedule},
		{"invalid schedule", snapstate.DefaultRefreshSchedule},
		{"8:00-12:00", "8:00-12:00"},
		// this is only valid under the new schedule parser
		{"9:00~15:00/2,,mon,20:00", "9:00~15:00/2,,mon,20:00"},
	} {
		if t.in != "" {
			tr := config.NewTransaction(s.state)
			tr.Set("core", "refresh.timer", t.in)
			tr.Commit()
		}
		scheduleStr, legacy, err := s.snapmgr.RefreshSchedule()
		c.Check(err, IsNil)
		c.Check(scheduleStr, Equals, t.out)
		c.Check(legacy, Equals, false)
	}
}

func (s *snapmgrTestSuite) TestParallelInstallValidateFeatureFlag(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	info := &snap.Info{
		InstanceKey: "foo",
	}

	// parallel instances are enabled by default
	err := snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, IsNil)

	// various forms of disabling
	tr := config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", false)
	tr.Commit()

	err = snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, ErrorMatches, `experimental feature disabled - test it by setting 'experimental.parallel-instances' to true`)

	tr = config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", "")
	tr.Commit()

	err = snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, IsNil)

	tr = config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", nil)
	tr.Commit()

	err = snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, IsNil)

	tr = config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", "veryfalse")
	tr.Commit()

	err = snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, ErrorMatches, `parallel-instances can only be set to 'true' or 'false', got "veryfalse"`)

	// enable parallel instances
	tr = config.NewTransaction(s.state)
	tr.Set("core", "experimental.parallel-instances", true)
	tr.Commit()

	err = snapstate.ValidateFeatureFlags(s.state, info)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestCheckSnapMountDirForParallelClassicInstall(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	unrelatedMountInfo := "104 23 0:19 /snapd/ns /run/snapd/ns rw,nosuid,noexec,relatime - tmpfs tmpfs rw,size=99840k,mode=755"
	mountEntry := func(dir string) string {
		return fmt.Sprintf("660 30 8:1 / %s rw,relatime shared:1 - ext4 /dev/sda1 rw", dir)
	}
	snapMountDirMounted := unrelatedMountInfo + "\n" + mountEntry(dirs.SnapMountDir)
	bothMounted := unrelatedMountInfo + "\n" + mountEntry(dirs.SnapMountDir) + "\n" + mountEntry(dirs.SnapDataDir)

	needsUpdate := `cannot install classic snap "some-snap_foo" as parallel instance: the snapd native package needs updating to support parallel installed classic snaps`
	needsEnable := `cannot install classic snap "some-snap_foo" as parallel instance: snap.mount needs to be started, and var-snap.mount needs to be enabled and started`

	for _, t := range []struct {
		summary      string
		instanceKey  string
		classic      bool
		installed    bool
		mountInfo    string
		unitsPresent bool
		errMatch     string
	}{
		{
			summary:     "strict confinement with instance key is never checked",
			instanceKey: "foo",
			classic:     false,
			mountInfo:   unrelatedMountInfo,
		},
		{
			summary:     "classic confinement without instance key is never checked",
			instanceKey: "",
			classic:     true,
			mountInfo:   unrelatedMountInfo,
		},
		{
			summary:     "refresh of an already installed parallel classic instance is not checked",
			instanceKey: "foo",
			classic:     true,
			installed:   true,
			mountInfo:   unrelatedMountInfo,
		},
		{
			summary:     "fresh install fails and reports a package update is needed when the unit files are missing",
			instanceKey: "foo",
			classic:     true,
			mountInfo:   unrelatedMountInfo,
			errMatch:    regexp.QuoteMeta(needsUpdate),
		},
		{
			summary:      "fresh install names both units when neither mount point exists but both unit files are present",
			instanceKey:  "foo",
			classic:      true,
			mountInfo:    unrelatedMountInfo,
			unitsPresent: true,
			errMatch:     regexp.QuoteMeta(needsEnable),
		},
		{
			summary:      "fresh install fails the same way when only snap mount dir is a mount point",
			instanceKey:  "foo",
			classic:      true,
			mountInfo:    snapMountDirMounted,
			unitsPresent: true,
			errMatch:     regexp.QuoteMeta(needsEnable),
		},
		{
			summary:     "fresh install of a parallel classic instance succeeds when both mount points exist",
			instanceKey: "foo",
			classic:     true,
			mountInfo:   bothMounted,
		},
	} {
		c.Logf("scenario: %s", t.summary)

		restore := osutil.MockMountInfo(t.mountInfo)
		defer restore()

		if t.unitsPresent {
			unitDir := filepath.Join(dirs.GlobalRootDir, "/usr/lib/systemd/system")
			c.Assert(os.MkdirAll(unitDir, 0755), IsNil)
			for _, unit := range []string{"snap.mount", "var-lib-snapd-snap.mount", "var-snap.mount"} {
				c.Assert(os.WriteFile(filepath.Join(unitDir, unit), nil, 0644), IsNil)
			}
		}

		confinement := snap.StrictConfinement
		if t.classic {
			confinement = snap.ClassicConfinement
		}
		info := &snap.Info{
			SuggestedName: "some-snap",
			InstanceKey:   t.instanceKey,
			Confinement:   confinement,
		}

		var snapst snapstate.SnapState
		if t.installed {
			snapst.Current = snap.R(1)
		}

		err := snapstate.CheckSnapMountDirForParallelClassicInstall(s.state, info, &snapst)
		if t.errMatch != "" {
			c.Assert(err, ErrorMatches, t.errMatch)
		} else {
			c.Assert(err, IsNil)
		}

		os.RemoveAll(filepath.Join(dirs.GlobalRootDir, "/usr/lib/systemd/system"))
	}
}

func (s *snapmgrTestSuite) TestCheckSnapMountDirForParallelClassicInstallFirstSnap(c *C) {
	unitDir := filepath.Join(dirs.GlobalRootDir, "/usr/lib/systemd/system")
	c.Assert(os.MkdirAll(unitDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(unitDir, "var-snap.mount"), nil, 0644), IsNil)

	mountInfo := fmt.Sprintf("660 30 8:1 / %s rw,relatime shared:1 - ext4 /dev/sda1 rw", dirs.SnapDataDir)
	restore := osutil.MockMountInfo(mountInfo)
	defer restore()

	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	info := &snap.Info{SuggestedName: "some-snap", InstanceKey: "foo", Confinement: snap.ClassicConfinement}
	err := snapstate.CheckSnapMountDirForParallelClassicInstall(st, info, &snapstate.SnapState{})
	c.Assert(err, ErrorMatches, regexp.QuoteMeta(`cannot install classic snap "some-snap_foo" as parallel instance: the snapd native package needs updating to support parallel installed classic snaps`))

	c.Assert(os.WriteFile(filepath.Join(unitDir, "snap.mount"), nil, 0644), IsNil)
	err = snapstate.CheckSnapMountDirForParallelClassicInstall(st, info, &snapstate.SnapState{})
	c.Assert(err, IsNil)

	// An existing snap means that an unmounted parent cannot be assumed safe
	// to activate over its already mounted revisions.
	snapstate.Set(st, "other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "other-snap", Revision: snap.R(1)},
		}),
		Current: snap.R(1),
	})
	err = snapstate.CheckSnapMountDirForParallelClassicInstall(st, info, &snapstate.SnapState{})
	c.Assert(err, ErrorMatches, regexp.QuoteMeta(`cannot install classic snap "some-snap_foo" as parallel instance: snap.mount needs to be started, and var-snap.mount needs to be enabled and started`))
}

func (s *snapmgrTestSuite) TestCheckSnapMountDirForParallelClassicInstallAlternateMountDir(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	originalRoot := dirs.GlobalRootDir
	altRoot := c.MkDir()
	dirstest.MustMockAltSnapMountDir(altRoot)
	dirs.SetRootDir(altRoot)
	defer dirs.SetRootDir(originalRoot)

	unitDir := filepath.Join(altRoot, "/usr/lib/systemd/system")
	c.Assert(os.MkdirAll(unitDir, 0755), IsNil)
	for _, unit := range []string{"var-lib-snapd-snap.mount", "var-snap.mount"} {
		c.Assert(os.WriteFile(filepath.Join(unitDir, unit), nil, 0644), IsNil)
	}

	restore := osutil.MockMountInfo("")
	defer restore()

	info := &snap.Info{SuggestedName: "some-snap", InstanceKey: "foo", Confinement: snap.ClassicConfinement}
	err := snapstate.CheckSnapMountDirForParallelClassicInstall(s.state, info, &snapstate.SnapState{})
	c.Assert(err, ErrorMatches, regexp.QuoteMeta(`cannot install classic snap "some-snap_foo" as parallel instance: var-lib-snapd-snap.mount needs to be started, and var-snap.mount needs to be enabled and started`))
}

func (s *snapmgrTestSuite) TestInjectTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	lane := s.state.NewLane()

	// setup main task and two tasks waiting for it; all part of same change
	chg := s.state.NewChange("change", "")
	t0 := s.state.NewTask("task1", "")
	chg.AddTask(t0)
	t0.JoinLane(lane)
	t01 := s.state.NewTask("task1-1", "")
	t01.WaitFor(t0)
	chg.AddTask(t01)
	t02 := s.state.NewTask("task1-2", "")
	t02.WaitFor(t0)
	chg.AddTask(t02)

	// setup extra tasks
	t1 := s.state.NewTask("task2", "")
	t2 := s.state.NewTask("task3", "")
	ts := state.NewTaskSet(t1, t2)

	snapstate.InjectTasks(t0, ts)

	// verify that extra tasks are now part of same change
	c.Assert(t1.Change().ID(), Equals, t0.Change().ID())
	c.Assert(t2.Change().ID(), Equals, t0.Change().ID())
	c.Assert(t1.Change().ID(), Equals, chg.ID())

	c.Assert(t1.Lanes(), DeepEquals, []int{lane})

	// verify that halt tasks of the main task now wait for extra tasks
	c.Assert(t1.HaltTasks(), HasLen, 2)
	c.Assert(t2.HaltTasks(), HasLen, 2)
	c.Assert(t1.HaltTasks(), DeepEquals, t2.HaltTasks())

	ids := []string{t1.HaltTasks()[0].Kind(), t2.HaltTasks()[1].Kind()}
	sort.Strings(ids)
	c.Assert(ids, DeepEquals, []string{"task1-1", "task1-2"})

	// verify that extra tasks wait for the main task
	c.Assert(t1.WaitTasks(), HasLen, 1)
	c.Assert(t1.WaitTasks()[0].Kind(), Equals, "task1")
	c.Assert(t2.WaitTasks(), HasLen, 1)
	c.Assert(t2.WaitTasks()[0].Kind(), Equals, "task1")
}

func (s *snapmgrTestSuite) TestInjectTasksWithNullChange(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// setup main task
	t0 := s.state.NewTask("task1", "")
	t01 := s.state.NewTask("task1-1", "")
	t01.WaitFor(t0)

	// setup extra task
	t1 := s.state.NewTask("task2", "")
	ts := state.NewTaskSet(t1)

	snapstate.InjectTasks(t0, ts)

	c.Assert(t1.Lanes(), DeepEquals, []int{0})

	// verify that halt tasks of the main task now wait for extra tasks
	c.Assert(t1.HaltTasks(), HasLen, 1)
	c.Assert(t1.HaltTasks()[0].Kind(), Equals, "task1-1")
}

func (s *snapmgrTestSuite) TestInjectTasksMainAborted(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	lane := s.state.NewLane()

	chg := s.state.NewChange("change", "")
	t0 := s.state.NewTask("task1", "")
	// Emulate scenario when the task handler is being executed.
	t0.SetStatus(state.DoingStatus)
	chg.AddTask(t0)
	t0.JoinLane(lane)

	t01 := s.state.NewTask("task1-1", "")
	t02 := s.state.NewTask("task1-2", "")
	ts := state.NewTaskSet(t01, t02)

	// This will abort the main task.
	chg.Abort()
	snapstate.InjectTasks(t0, ts)

	// verify that extra tasks are on hold
	c.Assert(t01.Status(), Equals, state.HoldStatus)
	c.Assert(t02.Status(), Equals, state.HoldStatus)
}

func hasConfigureTask(ts *state.TaskSet) bool {
	for _, tk := range taskKinds(ts.Tasks()) {
		if tk == "run-hook[configure]" {
			return true
		}
	}
	return false
}

func (s *snapmgrTestSuite) TestNoConfigureForBasesTask(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// normal snaps get a configure task
	opts := &snapstate.RevisionOptions{Channel: "some-channel"}
	ts, err := snapstate.Install(context.Background(), s.state, "some-snap", opts, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Check(hasConfigureTask(ts), Equals, true)

	// but bases do not for install
	ts, err = snapstate.Install(context.Background(), s.state, "some-base", opts, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Check(hasConfigureTask(ts), Equals, false)

	// or for refresh
	snapstate.Set(s.state, "some-base", &snapstate.SnapState{
		Active:          true,
		TrackingChannel: "latest/edge",
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "some-base", SnapID: "some-base-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "base",
	})
	ts, err = snapstate.Update(s.state, "some-base", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Check(hasConfigureTask(ts), Equals, false)
}

func (s *snapmgrTestSuite) TestSnapdSnapOnCoreWithoutBase(c *C) {
	s.state.Lock()
	defer s.state.Unlock()
	r := release.MockOnClassic(false)
	defer r()

	// remove snapd snap added for snapmgrBaseTest
	snapstate.Set(s.state, "snapd", nil)

	// it is now possible to install snapd snap on a system with core
	_, err := snapstate.Install(context.Background(), s.state, "snapd", &snapstate.RevisionOptions{Channel: "some-channel"}, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestNoConfigureForSnapdSnap(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// remove snapd snap added for snapmgrBaseTest
	snapstate.Set(s.state, "snapd", nil)

	// snapd cannot be installed unless the model uses a base snap
	r := snapstatetest.MockDeviceModel(ModelWithBase("core18"))
	defer r()

	// but snapd do not for install
	ts, err := snapstate.Install(context.Background(), s.state, "snapd", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Check(hasConfigureTask(ts), Equals, false)

	// or for refresh
	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Active:          true,
		TrackingChannel: "latest/edge",
		Sequence:        snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "snapd", SnapID: "snapd-snap-id", Revision: snap.R(1)}}),
		Current:         snap.R(1),
		SnapType:        "app",
	})
	ts, err = snapstate.Update(s.state, "snapd", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Check(hasConfigureTask(ts), Equals, false)

}

func (s *snapmgrTestSuite) TestCanLoadOldSnapSetupWithoutType(c *C) {
	// ensure we don't crash when loading a SnapSetup json without
	// a type set
	oldSnapSetup := []byte(`{
 "snap-path":"/some/path",
 "side-info": {
    "channel": "edge",
    "name": "some-snap",
    "revision": "1",
    "snap-id": "some-snap-id"
 }
}`)
	var snapsup snapstate.SnapSetup
	err := json.Unmarshal(oldSnapSetup, &snapsup)
	c.Assert(err, IsNil)
	c.Check(snapsup.SnapPath, Equals, "/some/path")
	c.Check(snapsup.SideInfo, DeepEquals, &snap.SideInfo{
		Channel:  "edge",
		RealName: "some-snap",
		Revision: snap.R(1),
		SnapID:   "some-snap-id",
	})
	c.Check(snapsup.Type, Equals, snap.Type(""))
}

func (s *snapmgrTestSuite) TestHasOtherInstances(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-snap_instance", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)},
		}),
		Current:     snap.R(3),
		SnapType:    "app",
		InstanceKey: "instance",
	})
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-other-snap", SnapID: "some-other-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	other, err := snapstate.HasOtherInstances(s.state, "some-snap")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)
	other, err = snapstate.HasOtherInstances(s.state, "some-snap_instance")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)
	other, err = snapstate.HasOtherInstances(s.state, "some-other-snap")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, false)
	// other snaps like only looks at the name of the refence snap
	other, err = snapstate.HasOtherInstances(s.state, "some-other-snap_instance")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)

	// remove the snap without instance key
	snapstate.Set(s.state, "some-snap", nil)
	// some-snap_instance is like some-snap
	other, err = snapstate.HasOtherInstances(s.state, "some-snap")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)
	other, err = snapstate.HasOtherInstances(s.state, "some-snap_instance")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, false)

	// add another snap with instance key
	snapstate.Set(s.state, "some-snap_other", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)},
		}),
		Current:     snap.R(3),
		SnapType:    "app",
		InstanceKey: "other",
	})
	other, err = snapstate.HasOtherInstances(s.state, "some-snap")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)
	other, err = snapstate.HasOtherInstances(s.state, "some-snap_instance")
	c.Assert(err, IsNil)
	c.Assert(other, Equals, true)
}

func (s *snapmgrTestSuite) TestRequestSalt(c *C) {
	si := snap.SideInfo{
		RealName: "other-snap",
		Revision: snap.R(7),
		SnapID:   "other-snap-id",
	}
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "other-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:  si.Revision,
		SnapType: "app",
	})
	snapstate.Set(s.state, "other-snap_instance", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{&si}),
		Current:     si.Revision,
		SnapType:    "app",
		InstanceKey: "instance",
	})

	// clear request-salt to have it generated
	s.state.Set("refresh-privacy-key", nil)

	_, err := snapstate.Install(context.Background(), s.state, "some-snap", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, ErrorMatches, "internal error: request salt is unset")

	s.state.Set("refresh-privacy-key", "privacy-key")

	chg := s.state.NewChange("install", "install a snap")
	ts, err := snapstate.Install(context.Background(), s.state, "some-snap", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	s.settle(c)

	c.Assert(len(s.fakeBackend.ops) >= 1, Equals, true)
	storeAction := s.fakeBackend.ops[0]
	c.Assert(storeAction.op, Equals, "storesvc-snap-action")
	c.Assert(storeAction.curSnaps, HasLen, 2)
	c.Assert(s.fakeStore.seenPrivacyKeys["privacy-key"], Equals, true)
}

type canDisableSuite struct{}

var _ = Suite(&canDisableSuite{})

func (s *canDisableSuite) TestCanDisable(c *C) {
	for _, tt := range []struct {
		typ        snap.Type
		canDisable bool
	}{
		{snap.TypeApp, true},
		{snap.TypeGadget, false},
		{snap.TypeKernel, false},
		{snap.TypeOS, false},
	} {
		info := &snap.Info{SnapType: tt.typ}
		c.Check(snapstate.CanDisable(info), Equals, tt.canDisable)
	}
}

func (s *snapmgrTestSuite) TestGadgetConnections(c *C) {
	r := release.MockOnClassic(false)
	defer r()

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	deviceCtxNoGadget := deviceWithoutGadgetContext()
	deviceCtx := deviceWithGadgetContext("the-gadget")

	s.state.Lock()
	defer s.state.Unlock()

	_, err := snapstate.GadgetConnections(s.state, deviceCtxNoGadget)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	_, err = snapstate.GadgetConnections(s.state, deviceCtx)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)

	s.prepareGadget(c, `
connections:
  - plug: snap1idididididididididididididi:plug
    slot: snap2idididididididididididididi:slot
`)

	conns, err := snapstate.GadgetConnections(s.state, deviceCtx)
	c.Assert(err, IsNil)
	c.Check(conns, DeepEquals, []gadget.Connection{
		{Plug: gadget.ConnectionPlug{SnapID: "snap1idididididididididididididi", Plug: "plug"}, Slot: gadget.ConnectionSlot{SnapID: "snap2idididididididididididididi", Slot: "slot"}}})
}

func (s *snapmgrTestSuite) TestGadgetConnectionsUC20(c *C) {
	r := release.MockOnClassic(false)
	defer r()

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	// use a UC20 model context
	deviceCtx := deviceWithGadgetContext20("the-gadget")

	s.state.Lock()
	defer s.state.Unlock()

	// provide a uc20 gadget structure
	s.prepareGadget(c, `
        bootloader: grub
        structure:
        - name: ubuntu-seed
          role: system-seed
          filesystem: vfat
          type: EF,C12A7328-F81F-11D2-BA4B-00A0C93EC93B
          size: 1200M
        - name: ubuntu-boot
          role: system-boot
          filesystem: ext4
          type: 83,0FC63DAF-8483-4772-8E79-3D69D8477DE4
          # whats the appropriate size?
          size: 750M
        - name: ubuntu-data
          role: system-data
          filesystem: ext4
          type: 83,0FC63DAF-8483-4772-8E79-3D69D8477DE4
          size: 1G
connections:
  - plug: snap1idididididididididididididi:plug
    slot: snap2idididididididididididididi:slot
`)

	conns, err := snapstate.GadgetConnections(s.state, deviceCtx)
	c.Assert(err, IsNil)
	c.Check(conns, DeepEquals, []gadget.Connection{
		{Plug: gadget.ConnectionPlug{SnapID: "snap1idididididididididididididi", Plug: "plug"}, Slot: gadget.ConnectionSlot{SnapID: "snap2idididididididididididididi", Slot: "slot"}}})
}

func (s *snapmgrTestSuite) TestSnapManagerCanStandby(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// no snaps -> can standby
	s.state.Set("snaps", nil)
	c.Assert(s.snapmgr.CanStandby(), Equals, true)

	// snaps installed -> can *not* standby
	snapstate.Set(s.state, "core", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "core", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "os",
	})
	c.Assert(s.snapmgr.CanStandby(), Equals, false)
}

func (s *snapmgrTestSuite) TestResolveChannelPinnedTrack(c *C) {
	type test struct {
		snap        naming.InstanceName
		cur         string
		new         string
		exp         string
		kernelTrack string
		gadgetTrack string
		err         string
	}

	for i, tc := range []test{
		// neither kernel nor gadget
		{snap: "some-snap"},
		{snap: "some-snap", new: "stable", exp: "stable"},
		{snap: "some-snap", new: "foo/stable", exp: "foo/stable"},
		{snap: "some-snap", new: "stable/with-branch", exp: "stable/with-branch"},
		{snap: "some-snap", new: "supertrack/stable", exp: "supertrack/stable"},
		{snap: "some-snap", new: "supertrack/stable/with-branch", exp: "supertrack/stable/with-branch"},
		// kernel or gadget snap set, but unrelated snap
		{snap: "some-snap", new: "stable", exp: "stable", kernelTrack: "18"},
		{snap: "some-snap", new: "foo/stable", exp: "foo/stable", kernelTrack: "18"},
		{snap: "some-snap", new: "foo/stable", exp: "foo/stable", gadgetTrack: "18"},
		// no pinned track
		{snap: "kernel", new: "latest/stable", exp: "latest/stable"},
		{snap: "kernel", new: "stable", exp: "stable"},
		{snap: "brand-gadget", new: "stable", exp: "stable"},
		// not a risk only request
		{snap: "kernel", new: "", kernelTrack: "18"},
		{snap: "brand-gadget", new: "", gadgetTrack: "18"},
		{snap: "kernel", new: "latest/stable", kernelTrack: "18", err: "cannot switch from kernel track.*"},
		{snap: "kernel", new: "latest/stable/hotfix-123", kernelTrack: "18", err: "cannot switch from kernel track.*"},
		{snap: "kernel", new: "foo/stable", kernelTrack: "18", err: "cannot switch from kernel track.*"},
		{snap: "brand-gadget", new: "foo/stable", exp: "18/stable", gadgetTrack: "18", err: "cannot switch from gadget track.*"},
		{snap: "kernel", new: "18/stable", exp: "18/stable", kernelTrack: "18"},
		{snap: "kernel", new: "18/stable", exp: "18/stable"},
		{snap: "brand-gadget", new: "18/stable", exp: "18/stable", gadgetTrack: "18"},
		{snap: "brand-gadget", new: "18/stable", exp: "18/stable"},
		// risk/branch within a track
		{snap: "kernel", new: "stable/hotfix-123", exp: "18/stable/hotfix-123", kernelTrack: "18"},
		{snap: "kernel", new: "18/stable/hotfix-123", exp: "18/stable/hotfix-123", kernelTrack: "18"},
		// risk only defaults to pinned gadget track
		{snap: "brand-gadget", new: "stable", exp: "17/stable", gadgetTrack: "17"},
		{snap: "brand-gadget", new: "edge", exp: "17/edge", gadgetTrack: "17"},
		// risk only defaults to pinned kernel track
		{snap: "kernel", new: "stable", exp: "17/stable", kernelTrack: "17"},
		{snap: "kernel", new: "edge", exp: "17/edge", kernelTrack: "17"},
		// risk only defaults to current track
		{snap: "some-snap", new: "stable", cur: "stable", exp: "stable"},
		{snap: "some-snap", new: "stable", cur: "latest/stable", exp: "latest/stable"},
		{snap: "some-snap", new: "stable", cur: "sometrack/edge", exp: "sometrack/stable"},
	} {
		if tc.kernelTrack != "" && tc.gadgetTrack != "" {
			c.Fatalf("%d: setting both kernel and gadget tracks is not supported by the test", i)
		}
		var model *asserts.Model
		switch {
		case tc.kernelTrack != "":
			model = ModelWithKernelTrack(tc.kernelTrack)
		case tc.gadgetTrack != "":
			model = ModelWithGadgetTrack(tc.gadgetTrack)
		default:
			model = DefaultModel()
		}
		deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}
		s.state.Lock()
		ch, err := snapstate.ResolveChannel(tc.snap, tc.cur, tc.new, deviceCtx)
		s.state.Unlock()
		comment := Commentf("tc %d: %#v", i, tc)
		if tc.err != "" {
			c.Check(err, ErrorMatches, tc.err, comment)
		} else {
			c.Check(err, IsNil, comment)
			c.Check(ch, Equals, tc.exp, comment)
		}
	}
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnInstall(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	// task added on install
	ts, err := snapstate.Install(context.Background(), s.state, "brand-gadget", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	verifyInstallTasks(c, snap.TypeGadget, mockDelayedEffects, 0, ts)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnRefresh(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "brand-gadget", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-gadget", SnapID: "brand-gadget-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "gadget",
	})

	// and on update
	ts, err := snapstate.Update(s.state, "brand-gadget", &snapstate.RevisionOptions{}, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	verifyUpdateTasks(c, snap.TypeGadget, doesReRefresh|mockDelayedEffects, 0, ts)

}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnKernelRefresh(c *C) {
	s.testGadgetUpdateTaskAddedOnUCKernelRefresh(c, DefaultModel(), doesReRefresh)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnUC20KernelRefresh(c *C) {
	s.testGadgetUpdateTaskAddedOnUCKernelRefresh(c, MakeModel20("brand-gadget", nil), doesReRefresh)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnUC24KernelRefresh(c *C) {
	s.testGadgetUpdateTaskAddedOnUCKernelRefresh(c,
		MakeModel20("brand-gadget", map[string]any{"base": "core24"}),
		doesReRefresh|needsKernelSetup)
}

func (s *snapmgrTestSuite) testGadgetUpdateTaskAddedOnUCKernelRefresh(c *C, model *asserts.Model, opts int) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(model)()

	snapstate.Set(s.state, "brand-kernel", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-kernel", SnapID: "brand-kernel-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "kernel",
	})

	// and on update
	ts, err := snapstate.Update(s.state, "brand-kernel", &snapstate.RevisionOptions{}, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	verifyUpdateTasks(c, snap.TypeKernel, opts|mockDelayedEffects, 0, ts)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnUCKernelRefreshHybrid(c *C) {
	s.testGadgetUpdateTaskAddedOnUCKernelRefreshHybrid(c, "core24",
		doesReRefresh|needsKernelSetup|isHybrid)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnUCKernelRefreshHybridOldBase(c *C) {
	defer release.MockReleaseInfo(&release.OS{ID: "ubuntu", VersionID: "22.04"})()
	s.testGadgetUpdateTaskAddedOnUCKernelRefreshHybrid(c, "core22",
		doesReRefresh|isHybrid)
}

func (s *snapmgrTestSuite) TestGadgetUpdateTaskAddedOnUCKernelRefreshHybridWrongBase(c *C) {
	defer release.MockReleaseInfo(&release.OS{ID: "ubuntu", VersionID: "24.04"})()
	s.testGadgetUpdateTaskAddedOnUCKernelRefreshHybrid(c, "core22",
		doesReRefresh|needsKernelSetup|isHybrid)
}

func (s *snapmgrTestSuite) testGadgetUpdateTaskAddedOnUCKernelRefreshHybrid(c *C, base string, opts int) {
	restore := release.MockOnClassic(true)
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(MakeModelClassicWithModes(
		"brand-gadget", map[string]any{"base": base}))()

	snapstate.Set(s.state, "brand-kernel", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "brand-kernel", SnapID: "brand-kernel-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "kernel",
	})

	// and on update
	ts, err := snapstate.Update(s.state, "brand-kernel",
		&snapstate.RevisionOptions{}, 0, snapstate.Flags{})
	c.Assert(err, IsNil)

	c.Assert(s.state.TaskCount(), Equals, len(ts.Tasks()))
	verifyUpdateTasks(c, snap.TypeKernel, opts|mockDelayedEffects, 0, ts)
}

func (s *snapmgrTestSuite) TestForSnapSetupResetsFlags(c *C) {
	flags := snapstate.Flags{
		DevMode:                   true,
		JailMode:                  true,
		Classic:                   true,
		TryMode:                   true,
		Revert:                    true,
		RemoveSnapPath:            true,
		IgnoreValidation:          true,
		Required:                  true,
		SkipConfigure:             true,
		Unaliased:                 true,
		Amend:                     true,
		IsAutoRefresh:             true,
		NoReRefresh:               true,
		RequireTypeBase:           true,
		AllowUnsupportedInstances: true,
	}
	flags = flags.ForSnapSetup()

	// certain flags get reset, others are not touched
	c.Check(flags, DeepEquals, snapstate.Flags{
		DevMode:                   true,
		JailMode:                  true,
		Classic:                   true,
		TryMode:                   true,
		Revert:                    true,
		RemoveSnapPath:            true,
		IgnoreValidation:          true,
		Required:                  true,
		SkipConfigure:             false,
		Unaliased:                 true,
		Amend:                     true,
		IsAutoRefresh:             true,
		NoReRefresh:               false,
		RequireTypeBase:           false,
		AllowUnsupportedInstances: true,
	})
}

const servicesSnap = `name: hello-snap
version: 1
apps:
 hello:
   command: bin/hello
 svc1:
  command: bin/hello
  daemon: forking
  before: [svc2]
 svc2:
  command: bin/hello
  daemon: forking
  after: [svc1]
`

func (s *snapmgrTestSuite) runStartSnapServicesWithDisabledServices(c *C, disabled ...string) {
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "hello-snap", SnapID: "hello-snap-id", Revision: snap.R(1)}
	snaptest.MockSnap(c, servicesSnap, si)

	snapstate.Set(s.state, "hello-snap", &snapstate.SnapState{
		Active:                     true,
		Sequence:                   snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:                    si.Revision,
		SnapType:                   "app",
		LastActiveDisabledServices: disabled,
	})

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	chg := s.state.NewChange("services..", "")
	t := s.state.NewTask("start-snap-services", "")
	sup := &snapstate.SnapSetup{SideInfo: si}
	t.Set("snap-setup", sup)
	chg.AddTask(t)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.DoneStatus)

	expected := fakeOps{
		{
			op:       "start-snap-services",
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
	}
	c.Check(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestStartSnapServicesWithDisabledServicesNowApp(c *C) {
	// mock the logger
	buf, loggerRestore := logger.MockLogger()
	defer loggerRestore()

	s.runStartSnapServicesWithDisabledServices(c, "hello")

	// check the log for the notice
	c.Assert(buf.String(), Matches, `(?s).*previously disabled service hello is now an app and not a service\n.*`)
}

func (s *snapmgrTestSuite) TestStartSnapServicesWithDisabledServicesMissing(c *C) {
	// mock the logger
	buf, loggerRestore := logger.MockLogger()
	defer loggerRestore()

	s.runStartSnapServicesWithDisabledServices(c, "old-disabled-svc")

	// check the log for the notice
	c.Assert(buf.String(), Matches, `(?s).*previously disabled service old-disabled-svc no longer exists\n.*`)
}

func (s *snapmgrTestSuite) TestStartSnapServicesUndo(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "hello-snap", SnapID: "hello-snap-id", Revision: snap.R(1)}
	snaptest.MockSnap(c, servicesSnap, si)

	snapstate.Set(s.state, "hello-snap", &snapstate.SnapState{
		Active:                     true,
		Sequence:                   snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:                    si.Revision,
		SnapType:                   "app",
		LastActiveDisabledServices: []string{"old-svc"},
	})

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	chg := s.state.NewChange("services..", "")
	t := s.state.NewTask("start-snap-services", "")
	sup := &snapstate.SnapSetup{SideInfo: si}
	t.Set("snap-setup", sup)
	chg.AddTask(t)
	terr := s.state.NewTask("error-trigger", "provoking total undo")
	terr.WaitFor(t)
	terr.JoinLane(t.Lanes()[0])
	chg.AddTask(terr)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(t.Status(), Equals, state.UndoneStatus)

	expected := fakeOps{
		{
			op:       "start-snap-services",
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
		{
			op:       "stop-snap-services:",
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
	}
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	var oldDisabledSvcs []string
	c.Check(t.Get("old-last-active-disabled-services", &oldDisabledSvcs), IsNil)
	c.Check(oldDisabledSvcs, DeepEquals, []string{"old-svc"})
}

func (s *snapmgrTestSuite) TestStopSnapServicesUndo(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1"}

	// reset the services to what they were before after the test is done
	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	si := &snap.SideInfo{RealName: "hello-snap", SnapID: "hello-snap-id", Revision: snap.R(1)}
	snaptest.MockSnap(c, servicesSnap, si)

	snapstate.Set(s.state, "hello-snap", &snapstate.SnapState{
		Active:                     true,
		Sequence:                   snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:                    si.Revision,
		SnapType:                   "app",
		LastActiveDisabledServices: []string{"old-svc"},
	})

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	chg := s.state.NewChange("services..", "")
	t := s.state.NewTask("stop-snap-services", "")
	sup := &snapstate.SnapSetup{SideInfo: si}
	t.Set("snap-setup", sup)
	chg.AddTask(t)
	terr := s.state.NewTask("error-trigger", "provoking total undo")
	terr.WaitFor(t)
	terr.JoinLane(t.Lanes()[0])
	chg.AddTask(terr)

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(t.Status(), Equals, state.UndoneStatus)

	expected := fakeOps{
		{
			op:               "current-snap-service-states",
			disabledServices: []string{"svc1"},
		},
		{
			op:       "stop-snap-services:",
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
		{
			op:               "start-snap-services",
			services:         []string{"svc1", "svc2"},
			disabledServices: []string{"svc1"},
			path:             filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
		},
	}
	c.Check(s.fakeBackend.ops, DeepEquals, expected)

	var oldDisabledSvcs []string
	c.Check(t.Get("old-last-active-disabled-services", &oldDisabledSvcs), IsNil)
	c.Check(oldDisabledSvcs, DeepEquals, []string{"old-svc"})

	var disabled wrappers.DisabledServices
	c.Check(t.Get("disabled-services", &disabled), IsNil)
	c.Check(disabled, DeepEquals, wrappers.DisabledServices{
		SystemServices: []string{"svc1"},
		UserServices:   map[int][]string{},
	})
}

func (s *snapmgrTestSuite) TestStopSnapServicesErrInUndo(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "hello-snap", SnapID: "hello-snap-id", Revision: snap.R(1)}
	snaptest.MockSnap(c, servicesSnap, si)

	snapstate.Set(s.state, "hello-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	// using MockSnap, we want to read the bits on disk
	snapstate.MockSnapReadInfo(snap.ReadInfo)

	chg := s.state.NewChange("services..", "")
	t := s.state.NewTask("stop-snap-services", "")
	sup := &snapstate.SnapSetup{SideInfo: si}
	t.Set("snap-setup", sup)
	chg.AddTask(t)
	terr := s.state.NewTask("error-trigger", "provoking total undo")
	terr.WaitFor(t)
	terr.JoinLane(t.Lanes()[0])
	chg.AddTask(terr)

	s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
		if op.op == "start-snap-services" {
			return fmt.Errorf("start-snap-services mock error")
		}
		return nil
	}

	s.settle(c)

	c.Assert(chg.IsReady(), Equals, true)
	c.Assert(chg.Err(), ErrorMatches, `(?s)cannot perform the following tasks:.*- +\(start-snap-services mock error\).*`)
	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(t.Status(), Equals, state.ErrorStatus)

	expected := fakeOps{
		{
			op: "current-snap-service-states",
		},
		{
			op:       "stop-snap-services:",
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
		{
			// failed after this op
			op:       "start-snap-services",
			services: []string{"svc1", "svc2"},
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
		},
	}
	c.Check(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) testStopSnapServicesOnStopFailure(c *C, reason snap.ServiceStopReason) {
	s.state.Lock()
	defer s.state.Unlock()

	prevCurrentlyDisabled := s.fakeBackend.servicesCurrentlyDisabled
	s.fakeBackend.servicesCurrentlyDisabled = []string{"svc1"}

	defer func() {
		s.fakeBackend.servicesCurrentlyDisabled = prevCurrentlyDisabled
	}()

	si := &snap.SideInfo{RealName: "hello-snap", SnapID: "hello-snap-id", Revision: snap.R(1)}
	snaptest.MockSnap(c, servicesSnap, si)

	snapstate.Set(s.state, "hello-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	snapstate.MockSnapReadInfo(snap.ReadInfo)

	chg := s.state.NewChange("services..", "")
	t := s.state.NewTask("stop-snap-services", "")
	sup := &snapstate.SnapSetup{SideInfo: si}
	t.Set("snap-setup", sup)
	t.Set("stop-reason", reason)
	chg.AddTask(t)

	// Mock error in StopServices
	s.fakeBackend.maybeInjectErr = func(op *fakeOp) error {
		if op.op == fmt.Sprintf("stop-snap-services:%s", reason) {
			return fmt.Errorf("mock stop failure")
		}
		return nil
	}

	s.settle(c)

	c.Check(chg.Status(), Equals, state.ErrorStatus)
	c.Check(t.Status(), Equals, state.ErrorStatus)

	expected := fakeOps{
		{
			op:               "current-snap-service-states",
			disabledServices: []string{"svc1"},
		},
		{
			op:       fmt.Sprintf("stop-snap-services:%s", reason),
			path:     filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
			services: []string{"svc1", "svc2"},
		},
	}
	skipUndo := reason == snap.StopReasonRemove || reason == snap.StopReasonDisable
	if !skipUndo {
		expected = append(expected, fakeOp{
			// Should be triggered due to mock error in StopServices
			op:               "start-snap-services",
			services:         []string{"svc1", "svc2"},
			disabledServices: []string{"svc1"},
			path:             filepath.Join(dirs.SnapMountDir, "hello-snap/1"),
		})
	}
	c.Check(s.fakeBackend.ops, DeepEquals, expected)
}

func (s *snapmgrTestSuite) TestStopSnapServicesStartsStoppedServicesOnStopFailureForRefresh(c *C) {
	s.testStopSnapServicesOnStopFailure(c, snap.StopReasonRefresh)
}

func (s *snapmgrTestSuite) TestStopSnapServicesDoesNotStartStoppedServicesOnStopFailureForRemove(c *C) {
	s.testStopSnapServicesOnStopFailure(c, snap.StopReasonRemove)
}

func (s *snapmgrTestSuite) TestEnsureAutoRefreshesAreDelayed(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	t0 := time.Now()
	// with no changes in flight still works and we set the auto-refresh time as
	// at least one minute past the start of the test
	chgs, err := s.snapmgr.EnsureAutoRefreshesAreDelayed(time.Minute)
	c.Assert(err, IsNil)
	c.Assert(chgs, HasLen, 0)

	var holdTime time.Time
	tr := config.NewTransaction(s.state)
	err = tr.Get("core", "refresh.hold", &holdTime)
	c.Assert(err, IsNil)
	// use After() == false in case holdTime is _exactly_ one minute later than
	// t0, in which case both After() and Before() will be false
	c.Assert(t0.Add(time.Minute).After(holdTime), Equals, false)

	// now make some auto-refresh changes to make sure we get those figured out
	chg0 := s.state.NewChange("auto-refresh", "auto-refresh-the-things")
	chg0.AddTask(s.state.NewTask("nop", "do nothing"))

	// make it in doing state
	chg0.SetStatus(state.DoingStatus)

	// this one will be picked up too
	chg1 := s.state.NewChange("auto-refresh", "auto-refresh-the-things")
	chg1.AddTask(s.state.NewTask("nop", "do nothing"))
	chg1.SetStatus(state.DoStatus)

	// this one won't, it's Done
	chg2 := s.state.NewChange("auto-refresh", "auto-refresh-the-things")
	chg2.AddTask(s.state.NewTask("nop", "do nothing"))
	chg2.SetStatus(state.DoneStatus)

	// nor this one, it's Undone
	chg3 := s.state.NewChange("auto-refresh", "auto-refresh-the-things")
	chg3.AddTask(s.state.NewTask("nop", "do nothing"))
	chg3.SetStatus(state.UndoneStatus)

	// now we get our change ID returned when calling EnsureAutoRefreshesAreDelayed
	chgs, err = s.snapmgr.EnsureAutoRefreshesAreDelayed(time.Minute)
	c.Assert(err, IsNil)
	// more helpful error message if we first compare the change ID's
	expids := []string{chg0.ID(), chg1.ID()}
	sort.Strings(expids)
	c.Assert(chgs, HasLen, len(expids))
	gotids := []string{chgs[0].ID(), chgs[1].ID()}
	sort.Strings(gotids)
	c.Assert(expids, DeepEquals, gotids)

	sort.SliceStable(chgs, func(i, j int) bool {
		return chgs[i].ID() < chgs[j].ID()
	})

	c.Assert(chgs, DeepEquals, []*state.Change{chg0, chg1})
}

func (s *snapmgrTestSuite) TestInstallModeDisableFreshInstall(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	oldServicesSnapYaml := servicesSnapYaml
	servicesSnapYaml += `
  svcInstallModeDisable:
    daemon: simple
    install-mode: disable
`
	defer func() { servicesSnapYaml = oldServicesSnapYaml }()

	installChg := s.state.NewChange("install", "...")
	installTs, err := snapstate.Install(context.Background(), s.state, "services-snap", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)
	installChg.AddAll(installTs)

	s.settle(c)

	c.Assert(installChg.Err(), IsNil)
	c.Assert(installChg.IsReady(), Equals, true)

	op := s.fakeBackend.ops.First("start-snap-services")
	c.Assert(op, Not(IsNil))
	c.Check(op.disabledServices, DeepEquals, []string{"svcInstallModeDisable"})
}

func (s *snapmgrTestSuite) TestInstallModeDisableUpdateServiceNotDisabled(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	oldServicesSnapYaml := servicesSnapYaml
	servicesSnapYaml += `
  svcInstallModeDisable:
    daemon: simple
    install-mode: disable
`
	defer func() { servicesSnapYaml = oldServicesSnapYaml }()

	// pretent services-snap is installed and no service is disabled in
	// this install (i.e. svcInstallModeDisable is active)
	si := &snap.SideInfo{
		RealName: "services-snap", SnapID: "services-snap-id", Revision: snap.R(7),
	}
	snapstate.Set(s.state, "services-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		Active:   true,
	})
	snaptest.MockSnap(c, string(servicesSnapYaml), si)

	updateChg := s.state.NewChange("refresh", "...")
	updateTs, err := snapstate.Update(s.state, "services-snap", &snapstate.RevisionOptions{Channel: "some-channel"}, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	updateChg.AddAll(updateTs)

	s.settle(c)

	c.Assert(updateChg.Err(), IsNil)
	c.Assert(updateChg.IsReady(), Equals, true)

	op := s.fakeBackend.ops.First("start-snap-services")
	c.Assert(op, Not(IsNil))
	c.Check(op.disabledServices, HasLen, 0)
}

func (s *snapmgrTestSuite) TestInstallModeDisableFreshInstallEnabledByHook(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	oldServicesSnapYaml := servicesSnapYaml
	servicesSnapYaml += `
  svcInstallModeDisable:
    daemon: simple
    install-mode: disable
`
	defer func() { servicesSnapYaml = oldServicesSnapYaml }()

	// XXX: should this become part of managers_test.go ?
	// pretent we have a hook that enables the service on install
	runner := s.o.TaskRunner()
	runner.AddHandler("run-hook", func(t *state.Task, _ *tomb.Tomb) error {
		var snapst snapstate.SnapState
		st.Lock()
		err := snapstate.Get(st, "services-snap", &snapst)
		// Use Check here, Assert causes deadlock
		c.Check(err, IsNil)
		st.Unlock()

		snapst.ServicesEnabledByHooks = []string{"svcInstallModeDisable"}
		st.Lock()
		snapstate.Set(st, "services-snap", &snapst)
		st.Unlock()
		return nil
	}, nil)

	installChg := s.state.NewChange("install", "...")
	installTs, err := snapstate.Install(context.Background(), s.state, "services-snap", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)
	installChg.AddAll(installTs)

	s.settle(c)

	c.Assert(installChg.Err(), IsNil)
	c.Assert(installChg.IsReady(), Equals, true)

	op := s.fakeBackend.ops.First("start-snap-services")
	c.Assert(op, Not(IsNil))
	c.Check(op.disabledServices, HasLen, 0)
}

func (s *snapmgrTestSuite) TestInstallModeDisableFreshInstallEnabledByHookMixedServices(c *C) {
	// fake two sockets, one for 0 and one for 1000
	err := os.MkdirAll(path.Join(dirs.XdgRuntimeDirBase, "0", "snapd-session-agent.socket"), 0700)
	c.Assert(err, IsNil)
	err = os.MkdirAll(path.Join(dirs.XdgRuntimeDirBase, "1000", "snapd-session-agent.socket"), 0700)
	c.Assert(err, IsNil)

	st := s.state
	st.Lock()
	defer st.Unlock()

	oldServicesSnapYaml := servicesSnapYaml
	servicesSnapYaml += `
  svc-disable-foo:
    daemon: simple
    install-mode: disable
  svc-disable-bar:
    daemon: simple
    install-mode: disable
  svc-disable-bar-user:
    daemon: simple
    daemon-scope: user
    install-mode: disable
`
	defer func() { servicesSnapYaml = oldServicesSnapYaml }()

	// pretent we have a hook that enables the service on install
	runner := s.o.TaskRunner()
	runner.AddHandler("run-hook", func(t *state.Task, _ *tomb.Tomb) error {
		var snapst snapstate.SnapState
		st.Lock()
		err := snapstate.Get(st, "services-snap", &snapst)
		st.Unlock()
		c.Assert(err, IsNil)
		snapst.ServicesEnabledByHooks = []string{"svc-disable-bar"}
		snapst.UserServicesEnabledByHooks = map[int][]string{
			0: {"svc-disable-bar-user"},
		}
		st.Lock()
		snapstate.Set(st, "services-snap", &snapst)
		st.Unlock()
		return nil
	}, nil)

	installChg := s.state.NewChange("install", "...")
	installTs, err := snapstate.Install(context.Background(), s.state, "services-snap", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)
	installChg.AddAll(installTs)

	s.settle(c)

	c.Assert(installChg.Err(), IsNil)
	c.Assert(installChg.IsReady(), Equals, true)

	op := s.fakeBackend.ops.First("start-snap-services")
	c.Assert(op, Not(IsNil))
	c.Check(op.disabledServices, DeepEquals, []string{"svc-disable-foo"})
	c.Check(op.disabledUserServices, testutil.DeepUnsortedMatches, map[int][]string{
		// Because it was enabled specifically for user 0, and the available users
		// are 0 and 1000, then it must now be disabled just for 1000
		1000: {"svc-disable-bar-user"},
	})
}

func (s *snapmgrTestSuite) TestSnapdRefreshTasks(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", SnapID: "snapd-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})

	// setup a classic model so the device context says we are on classic
	defer snapstatetest.MockDeviceModel(ClassicModel())()

	chg := s.state.NewChange("snapd-refresh", "refresh snapd")
	ts, err := snapstate.Update(s.state, "snapd", nil, 0, snapstate.Flags{})
	c.Assert(err, IsNil)
	c.Assert(err, IsNil)
	chg.AddAll(ts)

	// up until daemon restart caused by snapd installation
	s.settle(c)
	kind := restart.Pending(s.state)
	c.Check(kind, Equals, restart.RestartDaemon)
	restart.MockPending(s.state, restart.RestartUnset)
	// run through to the end
	s.settle(c)

	// various backend operations, but no unlink-current-snap
	expected := fakeOps{
		{
			op: "storesvc-snap-action",
			curSnaps: []store.CurrentSnap{
				{
					InstanceName:  "snapd",
					SnapID:        "snapd-snap-id",
					Revision:      snap.R(1),
					RefreshedDate: fakeRevDateEpoch.AddDate(0, 0, 1),
					Epoch:         snap.E("1*"),
					Resources:     make(map[string]snap.Revision),
				},
			},
		},
		{
			op: "storesvc-snap-action:action",
			action: store.SnapAction{
				Action:       "refresh",
				SnapID:       "snapd-snap-id",
				InstanceName: "snapd",
				Flags:        store.SnapActionEnforceValidation,
			},
			revno: snap.R(11),
		},
		{
			op:   "storesvc-download",
			name: "snapd",
		},
		{
			op:    "validate-snap:Doing",
			name:  "snapd",
			revno: snap.R(11),
		},
		{
			op:  "current",
			old: filepath.Join(dirs.SnapMountDir, "snapd/1"),
		},
		{
			op:   "open-snap-file",
			path: filepath.Join(dirs.SnapBlobDir, "snapd_11.snap"),
			sinfo: snap.SideInfo{
				RealName: "snapd",
				SnapID:   "snapd-snap-id",
				Revision: snap.R(11),
			},
		},
		{
			op:    "setup-snap",
			name:  "snapd",
			path:  filepath.Join(dirs.SnapBlobDir, "snapd_11.snap"),
			revno: snap.R(11),
		},
		{
			op:   "remove-snap-aliases",
			name: "snapd",
		},
		{
			op:   "copy-data",
			path: filepath.Join(dirs.SnapMountDir, "snapd/11"),
			old:  filepath.Join(dirs.SnapMountDir, "snapd/1"),
		},
		{
			op:   "setup-snap-save-data",
			path: filepath.Join(dirs.SnapDataSaveDir, "snapd"),
		},
		{
			op:    "setup-profiles:Doing",
			name:  "snapd",
			revno: snap.R(11),
		},
		{
			op: "candidate",
			sinfo: snap.SideInfo{
				RealName: "snapd",
				SnapID:   "snapd-snap-id",
				Revision: snap.R(11),
			},
		},
		{
			op:   "link-snap",
			path: filepath.Join(dirs.SnapMountDir, "snapd/11"),
		},
		{
			op: "maybe-set-next-boot",
		},
		{
			op:    "auto-connect:Doing",
			name:  "snapd",
			revno: snap.R(11),
		},
		{
			op: "update-aliases",
		},
		{
			op:    "cleanup-trash",
			name:  "snapd",
			revno: snap.R(11),
		},
	}
	// start with an easier-to-read error if this fails:
	c.Assert(s.fakeBackend.ops.Ops(), DeepEquals, expected.Ops())
	c.Assert(s.fakeBackend.ops, DeepEquals, expected)

	// verify that the R(2) version is active now and R(7) is still there
	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "snapd", &snapst)
	c.Assert(err, IsNil)

	c.Assert(snapst.Active, Equals, true)
	c.Assert(snapst.Current, Equals, snap.R(11))
}

func (s *snapmgrTestSuite) TestInstalledSnaps(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	snaps, ignoreValidation, err := snapstate.InstalledSnaps(st)
	c.Assert(err, IsNil)
	c.Check(snaps, HasLen, 0)
	c.Check(ignoreValidation, HasLen, 0)

	snapstate.Set(st, "foo", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "foo", Revision: snap.R(23), SnapID: "foo-id"}}),
		Current:  snap.R(23),
	})
	snaptest.MockSnap(c, string(`name: foo
version: 1`), &snap.SideInfo{Revision: snap.R("13")})

	seq := snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{RealName: "bar", Revision: snap.R(5), SnapID: "bar-id"}})
	seq.AddComponentForRevision(snap.R(5), sequence.NewComponentState(&snap.ComponentSideInfo{
		Component: naming.NewComponentRef("bar", "comp"),
		Revision:  snap.R(55),
	}, snap.StandardComponent))

	snapstate.Set(st, "bar", &snapstate.SnapState{
		Active:   true,
		Sequence: seq,
		Current:  snap.R(5),
		Flags:    snapstate.Flags{IgnoreValidation: true},
	})
	snaptest.MockSnap(c, string(`name: bar
version: 1`), &snap.SideInfo{Revision: snap.R("5")})

	snaps, ignoreValidation, err = snapstate.InstalledSnaps(st)
	c.Assert(err, IsNil)
	c.Check(snaps, testutil.DeepUnsortedMatches, []*snapasserts.InstalledSnap{
		snapasserts.NewInstalledSnap("foo", "foo-id", snap.R("23"), nil),
		snapasserts.NewInstalledSnap("bar", "bar-id", snap.R("5"), []snapasserts.InstalledComponent{{
			ComponentRef: naming.NewComponentRef("bar", "comp"),
			Revision:     snap.R(55),
		}}),
	})

	c.Check(ignoreValidation, DeepEquals, map[string]bool{"bar": true})
}

func (s *snapmgrTestSuite) addSnapsForRemodel(c *C, withComponents bool) {
	si := &snap.SideInfo{
		RealName: "some-base", Revision: snap.R(1),
	}
	snaptest.MockSnapCurrent(c, "name: some-base\nversion: 1.0\ntype: base\n", si)
	snapstate.Set(s.state, "some-base", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "base",
	})

	si = &snap.SideInfo{
		RealName: "some-kernel", Revision: snap.R(2),
	}
	snaptest.MockSnapCurrent(c, "name: some-kernel\nversion: 1.0\ntype: kernel\n", si)
	seq := snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si})
	if withComponents {
		seq.AddComponentForRevision(si.Revision, sequence.NewComponentState(&snap.ComponentSideInfo{
			Component: naming.NewComponentRef("some-kernel", "comp-1"),
			Revision:  snap.R(22),
		}, snap.KernelModulesComponent))

		seq.AddComponentForRevision(si.Revision, sequence.NewComponentState(&snap.ComponentSideInfo{
			Component: naming.NewComponentRef("some-kernel", "comp-2"),
			Revision:  snap.R(33),
		}, snap.KernelModulesComponent))
	}
	snapstate.Set(s.state, "some-kernel", &snapstate.SnapState{
		Active:   true,
		Sequence: seq,
		Current:  si.Revision,
		SnapType: "kernel",
	})

	si = &snap.SideInfo{
		RealName: "some-gadget", Revision: snap.R(3),
	}
	snaptest.MockSnapCurrent(c, "name: some-gadget\nversion: 1.0\ntype: gadget\n", si)
	snapstate.Set(s.state, "some-gadget", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "gadget",
	})
}

var nonReLinkKinds = []string{
	"prepare-kernel-snap",
	"copy-snap-data",
	"setup-profiles",
	"auto-connect",
	"set-auto-aliases",
	"setup-aliases",
	"run-hook[install]",
	"run-hook[default-configure]",
	"start-snap-services",
	"run-hook[configure]",
	"run-hook[check-health]",
	"discard-old-kernel-snap-setup",
	"mount-component",
}

func kindsToSet(kinds []string) map[string]bool {
	s := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		s[k] = true
	}
	return s
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrKernelHappy(c *C) {
	s.testRemodelLinkNewBaseOrKernelHappy(c, DefaultModel(), 0)
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrUC20KernelHappy(c *C) {
	s.testRemodelLinkNewBaseOrKernelHappy(c, MakeModel20("brand-gadget", nil), 0)
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrUC20KernelHappyWithKmodComponent(c *C) {
	s.testRemodelLinkNewBaseOrKernelHappy(c, MakeModel20("brand-gadget", nil), 0)
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrUC24KernelHappy(c *C) {
	// UC24 model has additional tasks for the kernel
	s.testRemodelLinkNewBaseOrKernelHappy(c,
		MakeModel20("brand-gadget", map[string]any{"base": "core24"}),
		needsKernelSetup)
}

func (s *snapmgrTestSuite) testRemodelLinkNewBaseOrKernelHappy(c *C, model *asserts.Model, opts int) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(model)()

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}
	ts, err := snapstate.LinkNewBaseOrKernel(s.state, "some-kernel", "", deviceCtx)
	c.Assert(err, IsNil)

	tasks := ts.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeKernel, opts, 0, 0, []string{"prepare-snap"}, nil, kindsToSet(nonReLinkKinds)))
	c.Assert(tasks, HasLen, 3)

	tPrepare := tasks[0]
	tUpdateGadgetAssets := tasks[1]
	tLink := tasks[2]

	c.Assert(tPrepare.Kind(), Equals, "prepare-snap")
	c.Assert(tPrepare.Summary(), Equals, `Prepare snap "some-kernel" (2) for remodel`)
	c.Assert(tPrepare.Has("snap-setup"), Equals, true)
	c.Assert(tUpdateGadgetAssets.Kind(), Equals, "update-gadget-assets")
	c.Assert(tUpdateGadgetAssets.Summary(), Equals, `Update assets from kernel "some-kernel" (2) for remodel`)
	c.Assert(tLink.Kind(), Equals, "link-snap")
	c.Assert(tLink.Summary(), Equals, `Make snap "some-kernel" (2) available to the system during remodel`)
	c.Assert(tLink.WaitTasks(), DeepEquals, []*state.Task{tUpdateGadgetAssets})
	c.Assert(ts.MaybeEdge(snapstate.MaybeRebootEdge), Equals, tLink)

	ts, err = snapstate.LinkNewBaseOrKernel(s.state, "some-base", "", deviceCtx)
	c.Assert(err, IsNil)
	tasks = ts.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeBase, 0, 0, 0, []string{"prepare-snap"}, nil, kindsToSet(nonReLinkKinds)))
	c.Assert(tasks, HasLen, 2)
	tPrepare = tasks[0]
	tLink = tasks[1]
	c.Assert(tPrepare.Kind(), Equals, "prepare-snap")
	c.Assert(tPrepare.Summary(), Equals, `Prepare snap "some-base" (1) for remodel`)
	c.Assert(tPrepare.Has("snap-setup"), Equals, true)
	c.Assert(tLink.Kind(), Equals, "link-snap")
	c.Assert(tLink.Summary(), Equals, `Make snap "some-base" (1) available to the system during remodel`)
	c.Assert(ts.MaybeEdge(snapstate.MaybeRebootEdge), Equals, tLink)
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseUpdatesCertDB(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	// Use a model whose base matches the installed "some-base" snap, so
	// that shouldScheduleUpdateCertDBForRefresh returns true.
	model := MakeModel20("brand-gadget", map[string]any{"base": "some-base"})
	defer snapstatetest.MockDeviceModel(model)()
	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	// Linking the model base injects an update-cert-db task.
	ts, err := snapstate.LinkNewBaseOrKernel(s.state, "some-base", "", deviceCtx)
	c.Assert(err, IsNil)
	tasks := ts.Tasks()
	c.Assert(tasks, HasLen, 3)
	c.Assert(tasks[0].Kind(), Equals, "prepare-snap")
	c.Assert(tasks[1].Kind(), Equals, "link-snap")
	c.Assert(tasks[2].Kind(), Equals, "update-cert-db")
	c.Assert(tasks[2].Summary(), Equals, "Update certificate database")

	// Linking a kernel does not inject update-cert-db.
	ts, err = snapstate.LinkNewBaseOrKernel(s.state, "some-kernel", "", deviceCtx)
	c.Assert(err, IsNil)
	for _, t := range ts.Tasks() {
		c.Assert(t.Kind(), Not(Equals), "update-cert-db")
	}
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrKernelWithComponent(c *C) {
	model := MakeModel20("brand-gadget", nil)

	restore := release.MockOnClassic(false)
	defer restore()

	s.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(model)()

	const withComponents = true
	s.addSnapsForRemodel(c, withComponents)

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}
	ts, err := snapstate.LinkNewBaseOrKernel(s.state, "some-kernel", "", deviceCtx)
	c.Assert(err, IsNil)

	comps := []string{"comp-1", "comp-2"}
	startTasks := []string{"prepare-snap"}

	tasks := ts.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeKernel, 0, 0, 0, startTasks, comps, kindsToSet(nonReLinkKinds)))
	c.Assert(tasks, HasLen, 5)

	prepare := ts.MaybeEdge(snapstate.SnapSetupEdge)
	c.Assert(prepare, NotNil)
	c.Assert(prepare.Kind(), Equals, "prepare-snap")
	c.Assert(prepare.Has("snap-setup"), Equals, true)

	link := ts.MaybeEdge(snapstate.MaybeRebootEdge)
	c.Assert(link, NotNil)
	c.Assert(link.Kind(), Equals, "link-snap")

	for _, t := range ts.Tasks() {
		if t.Kind() == "link-component" {
			c.Assert(t.Has("component-setup"), Equals, true)
		}
	}
}

func (s *snapmgrTestSuite) TestRemodelAddLinkNewBaseOrKernelWithComponent(c *C) {
	model := MakeModel20("brand-gadget", nil)

	restore := release.MockOnClassic(false)
	defer restore()

	s.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(model)()

	const withComponents = true
	s.addSnapsForRemodel(c, withComponents)

	switchSnap := s.state.NewTask("switch-snap", "switch snap")
	switchSnap.Set("snap-setup", &snapstate.SnapSetup{
		SideInfo: &snap.SideInfo{RealName: "some-kernel", Revision: snap.R(2)},
		Type:     "kernel",
		Channel:  "new-channel",
	})

	ts := state.NewTaskSet(switchSnap)

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}
	ts, err := snapstate.AddLinkNewBaseOrKernel(s.state, ts, deviceCtx)
	c.Assert(err, IsNil)

	comps := []string{"comp-1", "comp-2"}
	startTasks := []string{"switch-snap"}

	tasks := ts.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeKernel, 0, 0, 0, startTasks, comps, kindsToSet(nonReLinkKinds)))
	c.Assert(tasks, HasLen, 5)

	link := ts.MaybeEdge(snapstate.MaybeRebootEdge)
	c.Assert(link, NotNil)
	c.Assert(link.Kind(), Equals, "link-snap")

	for _, t := range ts.Tasks() {
		if t.Kind() == "link-component" {
			c.Assert(t.Has("component-setup"), Equals, true)
		}
	}
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrKernelBadType(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snaptest.MockSnapCurrent(c, "name: snap-gadget\nversion: 1.0\n", si)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	ts, err := snapstate.LinkNewBaseOrKernel(s.state, "some-snap", "", nil)
	c.Assert(err, ErrorMatches, `internal error: cannot link type app`)
	c.Assert(ts, IsNil)

	ts, err = snapstate.LinkNewBaseOrKernel(s.state, "some-gadget", "", nil)
	c.Assert(err, ErrorMatches, `internal error: cannot link type gadget`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelLinkNewBaseOrKernelNoRemodelConflict(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	tugc := s.state.NewTask("update-managed-boot-config", "update managed boot config")
	chg := s.state.NewChange("remodel", "remodel")
	chg.AddTask(tugc)

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: DefaultModel()}
	_, err := snapstate.LinkNewBaseOrKernel(s.state, "some-base", chg.ID(), deviceCtx)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelAddLinkNewBaseOrKernel(c *C) {
	s.testRemodelAddLinkNewBaseOrKernel(c, DefaultModel(), 0)
}

func (s *snapmgrTestSuite) TestRemodelAddLinkNewBaseOrUC20Kernel(c *C) {
	s.testRemodelAddLinkNewBaseOrKernel(c, MakeModel20("brand-gadget", nil), 0)
}

func (s *snapmgrTestSuite) TestRemodelAddLinkNewBaseOrUC24Kernel(c *C) {
	// UC24 model has additional tasks for the kernel
	s.testRemodelAddLinkNewBaseOrKernel(c,
		MakeModel20("brand-gadget", map[string]any{"base": "core24"}),
		needsKernelSetup)
}

func (s *snapmgrTestSuite) testRemodelAddLinkNewBaseOrKernel(c *C, model *asserts.Model, opts int) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	defer snapstatetest.MockDeviceModel(model)()

	s.addSnapsForRemodel(c, false)

	// try a kernel snap first
	si := &snap.SideInfo{RealName: "some-kernel", Revision: snap.R(2)}
	tPrepare := s.state.NewTask("prepare-snap", "test task")
	snapsup := &snapstate.SnapSetup{
		SideInfo: si,
		Type:     "kernel",
	}
	tPrepare.Set("snap-setup", snapsup)
	testTask := s.state.NewTask("test-task", "test task")
	ts := state.NewTaskSet(tPrepare, testTask)

	deviceCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: model}
	tsNew, err := snapstate.AddLinkNewBaseOrKernel(s.state, ts, deviceCtx)
	c.Assert(err, IsNil)
	c.Assert(tsNew, NotNil)
	tasks := tsNew.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeKernel, opts, 0, 0, []string{"prepare-snap", "test-task"}, nil, kindsToSet(nonReLinkKinds)))
	// since this is the kernel, we have our task + test task + update-gadget-assets + link-snap
	c.Assert(tasks, HasLen, 4)
	tUpdateGadgetAssets := tasks[2]
	tLink := tasks[3]
	c.Assert(tUpdateGadgetAssets.Kind(), Equals, "update-gadget-assets")
	c.Assert(tUpdateGadgetAssets.Summary(), Equals, `Update assets from kernel "some-kernel" (2) for remodel`)
	c.Assert(tLink.Kind(), Equals, "link-snap")
	c.Assert(tLink.Summary(), Equals, `Make snap "some-kernel" (2) available to the system during remodel`)
	c.Assert(tLink.WaitTasks(), DeepEquals, []*state.Task{
		// waits for last task in the set
		tUpdateGadgetAssets,
	})
	for _, tsk := range []*state.Task{tLink, tUpdateGadgetAssets} {
		var ssID string
		c.Assert(tsk.Get("snap-setup-task", &ssID), IsNil)
		c.Assert(ssID, Equals, tPrepare.ID())
	}
	c.Assert(tsNew.MaybeEdge(snapstate.MaybeRebootEdge), Equals, tLink)

	// try with base snap
	si = &snap.SideInfo{RealName: "some-base", Revision: snap.R(1)}
	tPrepare = s.state.NewTask("prepare-snap", "test task")
	tPrepare.Set("snap-setup", &snapstate.SnapSetup{
		SideInfo: si,
		Type:     "base",
	})
	ts = state.NewTaskSet(tPrepare)
	tsNew, err = snapstate.AddLinkNewBaseOrKernel(s.state, ts, deviceCtx)
	c.Assert(err, IsNil)
	c.Assert(tsNew, NotNil)
	tasks = tsNew.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(snap.TypeBase, 0, 0, 0, []string{"prepare-snap"}, nil, kindsToSet(nonReLinkKinds)))
	// since this is the base, we have our task + link-snap only
	c.Assert(tasks, HasLen, 2)
	tLink = tasks[1]
	c.Assert(tLink.Kind(), Equals, "link-snap")
	c.Assert(tLink.Summary(), Equals, `Make snap "some-base" (1) available to the system during remodel`)
	var ssID string
	c.Assert(tLink.Get("snap-setup-task", &ssID), IsNil)
	c.Assert(ssID, Equals, tPrepare.ID())
	c.Assert(tsNew.MaybeEdge(snapstate.MaybeRebootEdge), Equals, tLink)

	// but bails when there is no task with snap setup
	ts = state.NewTaskSet()
	tsNew, err = snapstate.AddLinkNewBaseOrKernel(s.state, ts, deviceCtx)
	c.Assert(err, ErrorMatches, `internal error: cannot identify task with snap-setup`)
	c.Assert(tsNew, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelSwitchNewGadget(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	ts, err := snapstate.SwitchToNewGadget(s.state, "some-gadget", "")
	c.Assert(err, IsNil)
	tasks := ts.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(
		snap.TypeGadget, 0, 0, 0, []string{"prepare-snap"}, nil, kindsToSet(append(nonReLinkKinds, "link-snap"))),
	)
	c.Assert(tasks, HasLen, 3)
	tPrepare := tasks[0]
	tUpdateGadgetAssets := tasks[1]
	tUpdateGadgetCmdline := tasks[2]
	c.Assert(tPrepare.Kind(), Equals, "prepare-snap")
	c.Assert(tPrepare.Summary(), Equals, `Prepare snap "some-gadget" (3) for remodel`)
	c.Assert(tPrepare.Has("snap-setup"), Equals, true)
	c.Assert(tUpdateGadgetAssets.Kind(), Equals, "update-gadget-assets")
	c.Assert(tUpdateGadgetAssets.Summary(), Equals, `Update assets from gadget "some-gadget" (3) for remodel`)
	c.Assert(tUpdateGadgetAssets.WaitTasks(), DeepEquals, []*state.Task{tPrepare})
	c.Assert(tUpdateGadgetCmdline.Kind(), Equals, "update-gadget-cmdline")
	c.Assert(tUpdateGadgetCmdline.Summary(), Equals, `Update kernel command line from gadget "some-gadget" (3) for remodel`)
	c.Assert(tUpdateGadgetCmdline.WaitTasks(), DeepEquals, []*state.Task{tUpdateGadgetAssets})
}

func (s *snapmgrTestSuite) TestRemodelSwitchNewGadgetNoRemodelConflict(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponents = false
	s.addSnapsForRemodel(c, withComponents)

	tugc := s.state.NewTask("update-managed-boot-config", "update managed boot config")
	chg := s.state.NewChange("remodel", "remodel")
	chg.AddTask(tugc)

	_, err := snapstate.SwitchToNewGadget(s.state, "some-gadget", chg.ID())
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelSwitchNewGadgetBadType(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponent = false
	s.addSnapsForRemodel(c, withComponent)

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snaptest.MockSnapCurrent(c, "name: snap-gadget\nversion: 1.0\n", si)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})
	ts, err := snapstate.SwitchToNewGadget(s.state, "some-snap", "")
	c.Assert(err, ErrorMatches, `internal error: cannot link type app`)
	c.Assert(ts, IsNil)
	ts, err = snapstate.SwitchToNewGadget(s.state, "some-kernel", "")
	c.Assert(err, ErrorMatches, `internal error: cannot link type kernel`)
	c.Assert(ts, IsNil)
	ts, err = snapstate.SwitchToNewGadget(s.state, "some-base", "")
	c.Assert(err, ErrorMatches, `internal error: cannot link type base`)
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelSwitchNewGadgetConflictExclusiveKind(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	const withComponent = false
	s.addSnapsForRemodel(c, withComponent)

	tugc := s.state.NewTask("some-random-task", "...")
	chg := s.state.NewChange("transition-ubuntu-core", "...")
	chg.AddTask(tugc)

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snaptest.MockSnapCurrent(c, "name: snap-gadget\nversion: 1.0\n", si)
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})
	ts, err := snapstate.SwitchToNewGadget(s.state, "some-snap", "")
	c.Assert(err, ErrorMatches, "ubuntu-core to core transition in progress, no other changes allowed until this is done")
	c.Assert(ts, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelAddGadgetAssetTasks(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "some-gadget", Revision: snap.R(3)}
	tPrepare := s.state.NewTask("prepare-snap", "test task")
	snapsup := &snapstate.SnapSetup{
		SideInfo: si,
		Type:     "gadget",
	}
	tPrepare.Set("snap-setup", snapsup)
	testTask := s.state.NewTask("test-task", "test task")
	ts := state.NewTaskSet(tPrepare, testTask)

	tsNew, err := snapstate.AddGadgetAssetsTasks(s.state, ts)
	c.Assert(err, IsNil)
	c.Assert(tsNew, NotNil)
	tasks := tsNew.Tasks()
	c.Check(taskKinds(tasks), DeepEquals, expectedDoInstallTasks(
		snap.TypeGadget, 0, 0, 0, []string{"prepare-snap", "test-task"}, nil, kindsToSet(append(nonReLinkKinds, "link-snap"))),
	)
	// since this is the gadget, we have our task + test task + update assets + update cmdline
	c.Assert(tasks, HasLen, 4)
	tUpdateGadgetAssets := tasks[2]
	tUpdateGadgetCmdline := tasks[3]
	c.Assert(tUpdateGadgetAssets.Kind(), Equals, "update-gadget-assets")
	c.Assert(tUpdateGadgetAssets.Summary(), Equals, `Update assets from gadget "some-gadget" (3) for remodel`)
	c.Assert(tUpdateGadgetAssets.WaitTasks(), DeepEquals, []*state.Task{
		// waits for the last task in the set
		testTask,
	})
	c.Assert(tUpdateGadgetCmdline.Kind(), Equals, "update-gadget-cmdline")
	c.Assert(tUpdateGadgetCmdline.Summary(), Equals, `Update kernel command line from gadget "some-gadget" (3) for remodel`)
	c.Assert(tUpdateGadgetCmdline.WaitTasks(), DeepEquals, []*state.Task{
		tUpdateGadgetAssets,
	})
	for _, tsk := range []*state.Task{tUpdateGadgetAssets, tUpdateGadgetCmdline} {
		var ssID string
		c.Assert(tsk.Get("snap-setup-task", &ssID), IsNil)
		c.Assert(ssID, Equals, tPrepare.ID())
	}

	// but bails when there is no task with snap setup
	ts = state.NewTaskSet()
	tsNew, err = snapstate.AddGadgetAssetsTasks(s.state, ts)
	c.Assert(err, ErrorMatches, `internal error: cannot identify task with snap-setup`)
	c.Assert(tsNew, IsNil)
}

func (s *snapmgrTestSuite) TestRemodelAddGadgetAssetNoRemodelConflict(c *C) {
	restore := release.MockOnClassic(false)
	defer restore()

	s.BaseTest.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	s.state.Lock()
	defer s.state.Unlock()

	si := &snap.SideInfo{RealName: "some-gadget", Revision: snap.R(3)}
	tPrepare := s.state.NewTask("prepare-snap", "test task")
	snapsup := &snapstate.SnapSetup{
		SideInfo: si,
		Type:     "gadget",
	}
	tPrepare.Set("snap-setup", snapsup)

	tugc := s.state.NewTask("update-managed-boot-config", "update managed boot config")
	chg := s.state.NewChange("remodel", "remodel")
	ts := state.NewTaskSet(tPrepare, tugc)
	chg.AddTask(tugc)

	tsNew, err := snapstate.AddGadgetAssetsTasks(s.state, ts)
	c.Assert(err, IsNil)
	c.Assert(tsNew, NotNil)
}

func (s *snapmgrTestSuite) TestMigrateHome(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.move-snap-home-dir", true), IsNil)
	tr.Commit()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	chg := s.state.NewChange("migrate-home", "...")
	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap"})
	c.Assert(err, IsNil)
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	s.settle(c)

	c.Assert(tss, HasLen, 1)
	c.Assert(taskNames(tss[0].Tasks()), DeepEquals, []string{
		`prepare-snap`,
		`stop-snap-services`,
		`unlink-current-snap`,
		`migrate-snap-home`,
		`link-snap`,
		`start-snap-services`,
	})

	c.Assert(chg.Err(), IsNil)
	c.Assert(chg.IsReady(), Equals, true)

	var undo backend.UndoInfo
	migrateTask := findLastTask(chg, "migrate-snap-home")
	c.Assert(migrateTask.Get("undo-exposed-home-init", &undo), IsNil)
	c.Assert(undo.Created, HasLen, 1)

	s.fakeBackend.ops.MustFindOp(c, "init-exposed-snap-home")

	// check unlink-reason
	unlinkTask := findLastTask(chg, "unlink-current-snap")
	c.Assert(unlinkTask, NotNil)
	var unlinkReason string
	unlinkTask.Get("unlink-reason", &unlinkReason)
	c.Check(unlinkReason, Equals, "home-migration")

	// binaries removal should not be skipped when unlink-reason is home-migration
	unlinkSnapOp := s.fakeBackend.ops.MustFindOp(c, "unlink-snap")
	c.Check(unlinkSnapOp.unlinkSkipBinaries, Equals, false)

	// check migration is off in state and seq file
	assertMigrationState(c, s.state, "some-snap", &dirs.SnapDirOptions{MigratedToExposedHome: true})
}

func (s *snapmgrTestSuite) TestMigrateHomeUndo(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.move-snap-home-dir", true), IsNil)
	tr.Commit()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
	})

	chg := s.state.NewChange("migrate-home", "...")
	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap"})
	c.Assert(err, IsNil)

	c.Assert(tss, HasLen, 1)
	c.Assert(taskNames(tss[0].Tasks()), DeepEquals, []string{
		`prepare-snap`,
		`stop-snap-services`,
		`unlink-current-snap`,
		`migrate-snap-home`,
		`link-snap`,
		`start-snap-services`,
	})

	for _, ts := range tss {
		chg.AddAll(ts)
	}

	// fail the change after the link-snap task (after state is saved)
	s.o.TaskRunner().AddHandler("fail", func(*state.Task, *tomb.Tomb) error {
		return errors.New("boom")
	}, nil)

	failingTask := s.state.NewTask("fail", "expected failure")
	chg.AddTask(failingTask)
	linkTask := findLastTask(chg, "link-snap")
	failingTask.WaitFor(linkTask)
	for _, lane := range linkTask.Lanes() {
		failingTask.JoinLane(lane)
	}

	s.settle(c)

	c.Assert(chg.Err(), ErrorMatches, `(.|\s)* expected failure \(boom\)`)
	c.Assert(chg.IsReady(), Equals, true)

	s.fakeBackend.ops.MustFindOp(c, "init-exposed-snap-home")
	s.fakeBackend.ops.MustFindOp(c, "undo-init-exposed-snap-home")

	// check migration is off in state and seq file
	assertMigrationState(c, s.state, "some-snap", nil)
}

func (s *snapmgrTestSuite) TestMigrateHomeFailIfUnsetFeature(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap"})
	c.Check(tss, IsNil)
	c.Assert(err, ErrorMatches, `cannot migrate to ~/Snap: flag "experimental.move-snap-home-dir" is not set`)
}

func (s *snapmgrTestSuite) TestMigrateHomeFailIfSnapNotInstalled(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.move-snap-home-dir", true), IsNil)
	tr.Commit()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})

	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap", "other-snap"})
	c.Check(tss, IsNil)
	c.Assert(err, ErrorMatches, `snap "other-snap" is not installed`)
}

func (s *snapmgrTestSuite) TestMigrateHomeInstanceSetsInstanceKey(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.move-snap-home-dir", true), IsNil)
	tr.Commit()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:   true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:  si.Revision,
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-snap_foo", &snapstate.SnapState{
		Active:      true,
		Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:     si.Revision,
		SnapType:    "app",
		InstanceKey: "foo",
	})

	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap_foo"})
	c.Assert(err, IsNil)
	c.Assert(tss, HasLen, 1)

	prepare := tss[0].Tasks()[0]
	snapsup, err := snapstate.TaskSnapSetup(prepare)
	c.Assert(err, IsNil)
	c.Check(snapsup.InstanceKey, Equals, "foo")
	c.Check(snapsup.InstanceName().String(), Equals, "some-snap_foo")
}

func (s *snapmgrTestSuite) TestMigrateHomeFailIfAlreadyMigrated(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.move-snap-home-dir", true), IsNil)
	tr.Commit()

	si := &snap.SideInfo{RealName: "some-snap", Revision: snap.R(3)}
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active:                true,
		Sequence:              snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
		Current:               si.Revision,
		SnapType:              "app",
		MigratedToExposedHome: true,
	})

	tss, err := snapstate.MigrateHome(s.state, []naming.InstanceName{"some-snap"})
	c.Check(tss, IsNil)
	c.Assert(err, ErrorMatches, `cannot migrate "some-snap" to ~/Snap: already migrated`)
}

func taskNames(tasks []*state.Task) []string {
	var names []string

	for _, t := range tasks {
		names = append(names, t.Kind())
	}

	return names
}

func (s *snapmgrTestSuite) TestMigrationTriggers(c *C) {
	c.Skip("TODO:Snap-folder: no automatic migration for core22 snaps to ~/Snap folder for now")

	testCases := []struct {
		oldBase  string
		newBase  string
		opts     snapstate.DirMigrationOptions
		expected snapstate.Migration
	}{
		// refreshing to core22 or later
		{
			oldBase:  "core20",
			newBase:  "core22",
			expected: snapstate.Full,
		},
		{
			oldBase:  "core20",
			newBase:  "core22",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true},
			expected: snapstate.Home,
		},
		{
			oldBase:  "core20",
			newBase:  "core22",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, UseHidden: true},
			expected: snapstate.Home,
		},
		{
			oldBase:  "core20",
			newBase:  "core24",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, UseHidden: true},
			expected: snapstate.Home,
		},
		{
			oldBase:  "core20",
			newBase:  "core24",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, MigratedToExposedHome: true},
			expected: snapstate.None,
		},
		// reverting to another core22
		{
			oldBase:  "core24",
			newBase:  "core22",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, MigratedToExposedHome: true},
			expected: snapstate.None,
		},
		{
			oldBase:  "core20",
			newBase:  "core20",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true},
			expected: snapstate.RevertHidden,
		},
		{
			oldBase:  "core22",
			newBase:  "core20",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, MigratedToExposedHome: true},
			expected: snapstate.RevertFull,
		},
		{
			oldBase:  "core22",
			newBase:  "core20",
			opts:     snapstate.DirMigrationOptions{MigratedToHidden: true, MigratedToExposedHome: true, UseHidden: true},
			expected: snapstate.DisableHome,
		},
	}

	for _, t := range testCases {
		action := snapstate.TriggeredMigration(t.oldBase, t.newBase, &t.opts)
		if action != t.expected {
			c.Errorf("expected install from %q to %q w/ %+v to result in %q but got %q", t.oldBase, t.newBase, t.opts, t.expected, action)
		}
	}
}

func (s *snapmgrTestSuite) TestExcludeFromRefreshAppAwareness(c *C) {
	c.Check(snapstate.ExcludeFromRefreshAppAwareness(snap.TypeApp), Equals, false)
	c.Check(snapstate.ExcludeFromRefreshAppAwareness(snap.TypeGadget), Equals, false)
	c.Check(snapstate.ExcludeFromRefreshAppAwareness(snap.TypeSnapd), Equals, true)
	c.Check(snapstate.ExcludeFromRefreshAppAwareness(snap.TypeOS), Equals, true)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementError(c *C) {
	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		// not expecting any calls
		panic("unexpected call")
	}))

	s.state.Lock()
	defer s.state.Unlock()

	info := &snap.SideInfo{
		Revision: snap.R(1),
		SnapID:   "some-other-snap-id",
		RealName: "some-other-snap",
	}
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{info}),
		Current:  info.Revision,
		Active:   true,
	})

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "some-snap",
				"id":       "mysnapdddddddddddddddddddddddddd",
				"presence": "required",
				"revision": "1",
			},
			map[string]any{
				"name":     "some-other-snap",
				"id":       "mysnapcccccccccccccccccccccccccc",
				"presence": "required",
				"revision": "2",
			},
		},
	}

	storeSigning := assertstest.NewStoreStack("can0nical", nil)
	a, err := storeSigning.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	valErr := &snapasserts.ValidationSetsValidationError{
		MissingSnaps:       map[string]map[snap.Revision][]string{"some-snap": {snap.R(1): {"foo/bar"}}},
		WrongRevisionSnaps: map[string]map[snap.Revision][]string{"some-other-snap": {snap.R(2): {"foo/bar"}}},
		Sets:               map[string]*asserts.ValidationSet{"foo/bar": vs},
	}
	pinnedSeqs := map[string]int{"foo/bar": 3}

	var calledEnforce bool
	restore := snapstate.MockEnforceValidationSets(func(_ *state.State, usrKeysToVss map[string]*asserts.ValidationSet, pinned map[string]int, snaps []*snapasserts.InstalledSnap, snapsToIgnore map[string]bool, _ int) error {
		calledEnforce = true
		c.Check(pinned, DeepEquals, pinnedSeqs)
		c.Check(snaps, testutil.DeepUnsortedMatches, []*snapasserts.InstalledSnap{
			{SnapRef: naming.NewSnapRef("core", ""), Revision: snap.R(1)},
			{SnapRef: naming.NewSnapRef("snapd", ""), Revision: snap.R(1)},
			{SnapRef: naming.NewSnapRef("some-other-snap", "some-other-snap-id"), Revision: snap.R(2)},
			{SnapRef: naming.NewSnapRef("some-snap", "some-snap-id"), Revision: snap.R(1)}})
		c.Check(snapsToIgnore, HasLen, 0)
		return nil
	})
	defer restore()

	tss, affected, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, valErr, pinnedSeqs, s.user.ID)
	c.Assert(err, IsNil)
	c.Assert(affected, DeepEquals, []string{"some-other-snap", "some-snap"})

	chg := s.state.NewChange("refresh-to-enforce", "")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	s.settle(c)
	c.Assert(chg.Err(), IsNil)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-other-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Current, Equals, snap.R(2))

	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Current, Equals, snap.R(1))

	c.Assert(calledEnforce, Equals, true)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorHookContextCompatibility(c *C) {
	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		// not expecting any calls
		panic("unexpected call")
	}))

	s.state.Lock()
	defer s.state.Unlock()

	info := &snap.SideInfo{
		Revision: snap.R(1),
		SnapID:   snaptest.AssertedSnapID("some-other-snap"),
		RealName: "some-other-snap",
	}
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{info}),
		Current:  info.Revision,
		Active:   true,
	})

	s.fakeStore.registerID("some-other-snap", snaptest.AssertedSnapID("some-other-snap"))
	s.fakeStore.registerID("some-snap", snaptest.AssertedSnapID("some-snap"))

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "some-snap",
				"id":       snaptest.AssertedSnapID("some-snap"),
				"presence": "required",
				"revision": "1",
			},
			map[string]any{
				"name":     "some-other-snap",
				"id":       snaptest.AssertedSnapID("some-other-snap"),
				"presence": "required",
				"revision": "2",
			},
		},
	}

	storeSigning := assertstest.NewStoreStack("can0nical", nil)
	a, err := storeSigning.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	verr := &snapasserts.ValidationSetsValidationError{
		MissingSnaps:       map[string]map[snap.Revision][]string{"some-snap": {snap.R(1): {"foo/bar"}}},
		WrongRevisionSnaps: map[string]map[snap.Revision][]string{"some-other-snap": {snap.R(2): {"foo/bar"}}},
		Sets:               map[string]*asserts.ValidationSet{"foo/bar": vs},
	}

	tss, _, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, verr, nil, s.user.ID)
	c.Assert(err, IsNil)

	chg := s.state.NewChange("resolve-validation-sets", "")
	hookSetup := &hookstate.HookSetup{Snap: "some-snap", Hook: "install"}
	hookTask := hookstate.HookTask(s.state, "run install hook", hookSetup, nil)
	chg.AddTask(hookTask)
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	ctx, err := hookstate.NewContext(hookTask, s.state, hookSetup, nil, "")
	c.Assert(err, IsNil)

	pending, err := ctx.PendingValidationSets()
	c.Assert(err, IsNil)
	c.Assert(pending, NotNil)
	c.Assert(pending.Keys(), DeepEquals, []snapasserts.ValidationSetKey{snapasserts.NewValidationSetKey(vs)})
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorInvalidComponents(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	verr := &snapasserts.ValidationSetsValidationError{
		ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
			"foo": {
				InvalidComponents: map[string][]string{
					"bar": {"vset/1"},
				},
			},
		},
	}

	_, _, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, verr, nil, s.user.ID)
	c.Assert(err, ErrorMatches, `cannot auto-resolve validation set constraints that require removing components: "foo\+bar"`)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorComponents(c *C) {
	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		// not expecting any calls
		panic("unexpected call")
	}))

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "snap-with-missing-comps-at-wrong-rev",
				"id":       snaptest.AssertedSnapID("snap-with-missing-comps-at-wrong-rev"),
				"presence": "required",
				"revision": "2",
				"components": map[string]any{
					"one": map[string]any{
						"presence": "required",
						"revision": "11",
					},
					"two": map[string]any{
						"presence": "required",
						"revision": "22",
					},
				},
			},
			map[string]any{
				"name":     "snap-with-wrong-rev-comp-at-wrong-rev",
				"id":       snaptest.AssertedSnapID("snap-with-wrong-rev-comp-at-wrong-rev"),
				"presence": "required",
				"revision": "2",
				"components": map[string]any{
					"three": map[string]any{
						"presence": "required",
						"revision": "33",
					},
				},
			},
			map[string]any{
				"name":     "snap-with-wrong-rev-comp",
				"id":       snaptest.AssertedSnapID("snap-with-wrong-rev-comp"),
				"presence": "required",
				"revision": "1",
				"components": map[string]any{
					"four": map[string]any{
						"presence": "required",
						"revision": "44",
					},
				},
			},
			map[string]any{
				"name":     "snap-with-missing-comps",
				"id":       snaptest.AssertedSnapID("snap-with-missing-comps"),
				"presence": "required",
				"revision": "1",
				"components": map[string]any{
					"five": map[string]any{
						"presence": "required",
						"revision": "55",
					},
				},
			},
			map[string]any{
				"name":     "snap-missing-with-missing-comps",
				"id":       snaptest.AssertedSnapID("snap-missing-with-missing-comps"),
				"presence": "required",
				"revision": "1",
				"components": map[string]any{
					"six": map[string]any{
						"presence": "required",
						"revision": "66",
					},
				},
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	newRef := func(name string) naming.SnapRef {
		return naming.NewSnapRef(name, snaptest.AssertedSnapID(name))
	}

	newSeq := func(name string, rev snap.Revision, comps ...snap.ComponentSideInfo) sequence.SnapSequence {
		seq := snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: name,
			SnapID:   snaptest.AssertedSnapID(name),
			Revision: rev,
		}})
		for _, comp := range comps {
			// since we take a pointer to comp here, we've gotta copy it out of
			// the loop variable.
			// TODO:GOVERSION: can be removed once we're on go 1.22
			comp := comp
			err := seq.AddComponentForRevision(rev, sequence.NewComponentState(&comp, snap.TestComponent))
			c.Assert(err, IsNil)
		}
		return seq
	}

	opts := testResolveValidationSetsEnforcementErrorComponentsOpts{
		vsets: vsets,
		affected: []string{
			"snap-with-missing-comps-at-wrong-rev",
			"snap-with-wrong-rev-comp-at-wrong-rev",
			"snap-with-wrong-rev-comp",
			"snap-with-missing-comps",
			"snap-missing-with-missing-comps",
		},
		expected: []*snapasserts.InstalledSnap{{
			SnapRef:  newRef("snap-with-missing-comps-at-wrong-rev"),
			Revision: snap.R(2),
			Components: []snapasserts.InstalledComponent{{
				ComponentRef: naming.NewComponentRef("snap-with-missing-comps-at-wrong-rev", "one"),
				Revision:     snap.R(11),
			}, {
				ComponentRef: naming.NewComponentRef("snap-with-missing-comps-at-wrong-rev", "two"),
				Revision:     snap.R(22),
			}},
		}, {
			SnapRef:  newRef("snap-with-wrong-rev-comp-at-wrong-rev"),
			Revision: snap.R(2),
			Components: []snapasserts.InstalledComponent{{
				ComponentRef: naming.NewComponentRef("snap-with-wrong-rev-comp-at-wrong-rev", "three"),
				Revision:     snap.R(33),
			}},
		}, {
			SnapRef:  newRef("snap-with-wrong-rev-comp"),
			Revision: snap.R(1),
			Components: []snapasserts.InstalledComponent{{
				ComponentRef: naming.NewComponentRef("snap-with-wrong-rev-comp", "four"),
				Revision:     snap.R(44),
			}},
		}, {
			SnapRef:  newRef("snap-with-missing-comps"),
			Revision: snap.R(1),
			Components: []snapasserts.InstalledComponent{{
				ComponentRef: naming.NewComponentRef("snap-with-missing-comps", "five"),
				Revision:     snap.R(55),
			}},
		}, {
			SnapRef:  newRef("snap-missing-with-missing-comps"),
			Revision: snap.R(1),
			Components: []snapasserts.InstalledComponent{{
				ComponentRef: naming.NewComponentRef("snap-missing-with-missing-comps", "six"),
				Revision:     snap.R(66),
			}},
		}},
		componentsPerSnap: map[string][]snap.ComponentSideInfo{
			"snap-with-missing-comps-at-wrong-rev": {
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-with-missing-comps-at-wrong-rev", "one"), Revision: snap.R(11)},
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-with-missing-comps-at-wrong-rev", "two"), Revision: snap.R(22)},
			},
			"snap-with-wrong-rev-comp-at-wrong-rev": {
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-with-wrong-rev-comp-at-wrong-rev", "three"), Revision: snap.R(33)},
			},
			"snap-with-wrong-rev-comp": {
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-with-wrong-rev-comp", "four"), Revision: snap.R(44)},
			},
			"snap-with-missing-comps": {
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-with-missing-comps", "five"), Revision: snap.R(55)},
			},
			"snap-missing-with-missing-comps": {
				snap.ComponentSideInfo{Component: naming.NewComponentRef("snap-missing-with-missing-comps", "six"), Revision: snap.R(66)},
			},
		},
		current: []snapstate.SnapState{{
			Current:  snap.R(1),
			Active:   true,
			Sequence: newSeq("snap-with-missing-comps-at-wrong-rev", snap.R(1)),
		}, {
			Current: snap.R(1),
			Active:  true,
			Sequence: newSeq("snap-with-wrong-rev-comp-at-wrong-rev", snap.R(1), snap.ComponentSideInfo{
				Component: naming.NewComponentRef("snap-with-wrong-rev-comp-at-wrong-rev", "three"),
				Revision:  snap.R(32),
			}),
		}, {
			Current: snap.R(1),
			Active:  true,
			Sequence: newSeq("snap-with-wrong-rev-comp", snap.R(1), snap.ComponentSideInfo{
				Component: naming.NewComponentRef("snap-with-wrong-rev-comp", "four"),
				Revision:  snap.R(43),
			}),
		}, {
			Current:  snap.R(1),
			Active:   true,
			Sequence: newSeq("snap-with-missing-comps", snap.R(1)),
		}},
	}

	s.testResolveValidationSetsEnforcementErrorComponents(c, opts)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorBaseOrdering(c *C) {
	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "snap-1",
				"id":       snaptest.AssertedSnapID("snap-1"),
				"presence": "required",
				"revision": "2",
			},
			map[string]any{
				"name":     "some-base",
				"id":       snaptest.AssertedSnapID("some-base"),
				"presence": "required",
				"revision": "2",
			},
			map[string]any{
				"name":     "kernel",
				"id":       snaptest.AssertedSnapID("kernel"),
				"presence": "required",
				"revision": "2",
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	newRef := func(name string) naming.SnapRef {
		return naming.NewSnapRef(name, snaptest.AssertedSnapID(name))
	}

	newSeq := func(name string, rev snap.Revision, comps ...snap.ComponentSideInfo) sequence.SnapSequence {
		seq := snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
			RealName: name,
			SnapID:   snaptest.AssertedSnapID(name),
			Revision: rev,
		}})
		for _, comp := range comps {
			// since we take a pointer to comp here, we've gotta copy it out of
			// the loop variable.
			// TODO:GOVERSION: can be removed once we're on go 1.22
			comp := comp
			err := seq.AddComponentForRevision(rev, sequence.NewComponentState(&comp, snap.TestComponent))
			c.Assert(err, IsNil)
		}
		return seq
	}

	opts := testResolveValidationSetsEnforcementErrorComponentsOpts{
		vsets: vsets,
		affected: []string{
			"snap-1",
			"some-base",
			"kernel",
		},
		expected: []*snapasserts.InstalledSnap{{
			SnapRef:  newRef("snap-1"),
			Revision: snap.R(2),
		}, {
			SnapRef:  newRef("some-base"),
			Revision: snap.R(2),
		}, {
			SnapRef:  newRef("kernel"),
			Revision: snap.R(2),
		}},
		current: []snapstate.SnapState{{
			Current:  snap.R(1),
			Active:   true,
			Sequence: newSeq("snap-1", snap.R(1)),
		}, {
			Current:  snap.R(1),
			Active:   true,
			Sequence: newSeq("kernel", snap.R(1)),
		}},
	}

	s.testResolveValidationSetsEnforcementErrorComponents(c, opts)
}

// Regression test for validation-set enforcement ordering when snapd and app
// snaps are refreshed together.
//
// This test exists because older snapd had a task-set chaining bug where empty
// intermediate task-set groups could break dependency propagation between
// non-empty groups. In that case, apps could miss the expected dependency on
// snapd and run concurrently with a snapd refresh.
func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorSnapdAndTwoAppsOrdering(c *C) {
	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		panic("unexpected call")
	}))

	s.state.Lock()
	defer s.state.Unlock()

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		if info.SnapName() == "snapd" {
			info.SnapType = snap.TypeSnapd
		}
		return nil
	}

	for _, name := range []naming.InstanceName{"snapd", "app-1", "app-2"} {
		sid := snaptest.AssertedSnapID(name.String())
		if name == naming.Snapd {
			sid = "snapd-snap-id"
		}
		s.fakeStore.registerID(name.String(), sid)

		snapstate.Set(s.state, name, &snapstate.SnapState{
			Active: true,
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
				RealName: name.SnapName().String(),
				SnapID:   sid,
				Revision: snap.R(1),
			}}),
			Current: snap.R(1),
		})
	}

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			// validation-set assertion snap IDs must be assertion-valid IDs.
			map[string]any{"name": "snapd", "id": snaptest.AssertedSnapID("snapd"), "presence": "required", "revision": "2"},
			map[string]any{"name": "app-1", "id": snaptest.AssertedSnapID("app-1"), "presence": "required", "revision": "2"},
			map[string]any{"name": "app-2", "id": snaptest.AssertedSnapID("app-2"), "presence": "required", "revision": "2"},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)

	installed, _, err := snapstate.InstalledSnaps(s.state)
	c.Assert(err, IsNil)

	err = vsets.CheckInstalledSnaps(installed, nil)
	c.Assert(err, NotNil)
	verr, ok := err.(*snapasserts.ValidationSetsValidationError)
	c.Assert(ok, Equals, true)

	restore := snapstate.MockEnforceValidationSets(func(_ *state.State, _ map[string]*asserts.ValidationSet, _ map[string]int, _ []*snapasserts.InstalledSnap, _ map[string]bool, _ int) error {
		return nil
	})
	defer restore()

	tss, affected, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, verr, nil, s.user.ID)
	c.Assert(err, IsNil)
	c.Assert(affected, DeepEquals, []string{"app-1", "app-2", "snapd"})

	const classic = false
	validateEnforcementOrder(c, s.state, tss, classic)

	findTaskSetBySnap := func(name string) *state.TaskSet {
		for _, ts := range tss {
			if len(ts.Tasks()) == 1 && ts.Tasks()[0].Kind() == "enforce-validation-sets" {
				continue
			}

			snapsup, err := snapstate.TaskSnapSetup(ts.Tasks()[0])
			if err != nil || snapsup.ComponentExclusiveOperation {
				continue
			}
			if snapsup.InstanceName().String() == name {
				return ts
			}
		}
		return nil
	}

	snapdTS := findTaskSetBySnap("snapd")
	app1TS := findTaskSetBySnap("app-1")
	app2TS := findTaskSetBySnap("app-2")
	c.Assert(snapdTS, NotNil)
	c.Assert(app1TS, NotNil)
	c.Assert(app2TS, NotNil)

	snapdEnd := snapdTS.MaybeEdge(snapstate.EndEdge)
	c.Assert(snapdEnd, NotNil)

	for _, appTS := range []*state.TaskSet{app1TS, app2TS} {
		appBegin := appTS.MaybeEdge(snapstate.BeginEdge)
		c.Assert(appBegin, NotNil)
		c.Check(waitsOnTransitively(appBegin, snapdEnd), Equals, true)
	}
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorSplitRefreshClassic(c *C) {
	const classic = true
	s.testResolveValidationSetsEnforcementErrorSplitRefresh(c, classic)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorSplitRefreshCore(c *C) {
	const classic = false
	s.testResolveValidationSetsEnforcementErrorSplitRefresh(c, classic)
}

func (s *snapmgrTestSuite) testResolveValidationSetsEnforcementErrorSplitRefresh(c *C, classic bool) {
	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		panic("unexpected call")
	}))

	s.state.Lock()
	defer s.state.Unlock()

	restore := release.MockOnClassic(classic)
	s.AddCleanup(restore)

	_, infos := s.setupSplitRefreshAppDependsOnModelBase(c, true)

	// since the fake store doesn't use real snap ids for these snaps, but
	// validation set assertions require real ids, we have to do this hack here.
	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		switch info.SnapName() {
		case "snapd":
			info.SnapType = snap.TypeSnapd
		case "kernel":
			info.SnapType = snap.TypeKernel
		case "gadget":
			info.SnapType = snap.TypeGadget
			info.Base = "core18"
		case "core18":
			info.SnapType = snap.TypeBase
		case "some-base":
			info.SnapType = snap.TypeBase
		case "some-base-snap":
			info.Base = "some-base"
		case "some-snap-with-core18-base":
			info.Base = "core18"
		}
		return nil
	}

	for _, info := range infos {
		info.SnapID = snaptest.AssertedSnapID(info.RealName)
		s.fakeStore.registerID(info.RealName, info.SnapID)

		var snapst snapstate.SnapState
		err := snapstate.Get(s.state, naming.InstanceName(info.RealName), &snapst)
		c.Assert(err, IsNil)

		snapstate.Set(s.state, naming.InstanceName(info.RealName), &snapstate.SnapState{
			Active: snapst.Active,
			Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{{
				RealName: info.RealName, SnapID: info.SnapID, Revision: snapst.Current},
			}),
			Current:         snapst.Current,
			TrackingChannel: snapst.TrackingChannel,
			SnapType:        snapst.SnapType,
		})
	}

	validationSnaps := make([]any, 0, len(infos))
	expectedAffected := make([]string, 0, len(infos))
	for _, info := range infos {
		validationSnaps = append(validationSnaps, map[string]any{
			"name":     info.RealName,
			"id":       info.SnapID,
			"presence": "required",
			"revision": fmt.Sprintf("%d", info.Revision.N),
		})
		expectedAffected = append(expectedAffected, info.RealName)
	}

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps":        validationSnaps,
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)

	installed, _, err := snapstate.InstalledSnaps(s.state)
	c.Assert(err, IsNil)

	err = vsets.CheckInstalledSnaps(installed, nil)
	c.Assert(err, NotNil)
	verr, ok := err.(*snapasserts.ValidationSetsValidationError)
	c.Assert(ok, Equals, true)

	restore = snapstate.MockEnforceValidationSets(func(_ *state.State, usrKeysToVss map[string]*asserts.ValidationSet, pinned map[string]int, snaps []*snapasserts.InstalledSnap, snapsToIgnore map[string]bool, _ int) error {
		return nil
	})
	defer restore()

	tss, affected, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, verr, nil, s.user.ID)
	c.Assert(err, IsNil)
	c.Assert(affected, testutil.DeepUnsortedMatches, expectedAffected)

	chg := s.state.NewChange("refresh-to-enforce", "")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	validateEnforcementOrder(c, s.state, tss, classic)

	// stop at the daemon restart caused by refreshing snapd
	s.settle(c)
	c.Check(restart.Pending(s.state), Equals, restart.RestartDaemon)

	// continue until the essential refreshes block on reboot
	restart.MockPending(s.state, restart.RestartUnset)
	s.settle(c)

	if classic {
		// snapd, the application snaps, and the non-essential bases are done
		for _, name := range []string{"snapd", "some-base", "some-base-snap", "some-snap-with-core18-base"} {
			t := findTaskForSnap(c, chg, "auto-connect", name)
			c.Assert(t.Status(), Equals, state.DoneStatus, Commentf("expected task %q for %q to be done before reboot: %s", t.Kind(), name, t.Status()))
		}

		// the essential set is still pending at the shared reboot boundary
		for _, name := range []string{"kernel", "gadget", "core18"} {
			t := findTaskForSnap(c, chg, "auto-connect", name)
			c.Assert(t.Status(), Equals, state.DoStatus, Commentf("expected task %q for %q to still be pending reboot: %s", t.Kind(), name, t.Status()))
		}
	} else {
		t := findTaskForSnap(c, chg, "auto-connect", "snapd")
		c.Assert(t.Status(), Equals, state.DoneStatus, Commentf("expected task %q for %q to be done before reboot: %s", t.Kind(), "snapd", t.Status()))

		// on core, without split refresh, the non-essential snaps are still
		// behind the essential reboot boundary
		for _, name := range []string{"some-base", "some-base-snap", "some-snap-with-core18-base", "kernel", "gadget", "core18"} {
			t := findTaskForSnap(c, chg, "auto-connect", name)
			c.Assert(t.Status(), Equals, state.DoStatus, Commentf("expected task %q for %q to still be pending reboot: %s", t.Kind(), name, t.Status()))
		}
	}

	link := findTaskForSnap(c, chg, "link-snap", "kernel")
	c.Assert(link.Status(), Equals, state.WaitStatus, Commentf("expected kernel link-snap to wait for restart"))

	enforce := findLastTask(chg, "enforce-validation-sets")
	c.Assert(enforce, NotNil)
	c.Check(enforce.Status(), Equals, state.DoStatus)

	// one final reboot, shared by the essential snaps
	s.mockRestartAndSettle(c, chg)

	for _, name := range []string{"kernel", "gadget", "core18", "some-snap-with-core18-base"} {
		t := findTaskForSnap(c, chg, "auto-connect", name)
		c.Assert(t.Status(), Equals, state.DoneStatus, Commentf("expected task %q for %q to be done after reboot: %s", t.Kind(), name, t.Status()))
	}

	c.Check(chg.IsReady(), Equals, true)
	c.Check(chg.Status(), Equals, state.DoneStatus)
}

type testResolveValidationSetsEnforcementErrorComponentsOpts struct {
	expected          []*snapasserts.InstalledSnap
	affected          []string
	vsets             *snapasserts.ValidationSets
	componentsPerSnap map[string][]snap.ComponentSideInfo
	current           []snapstate.SnapState
}

func validateEnforcementOrder(c *C, st *state.State, tss []*state.TaskSet, classic bool) {
	deviceCtx, err := snapstate.DeviceCtxFromState(st, nil)
	c.Assert(err, IsNil)

	essentials := []string{"snapd"}
	for _, sn := range deviceCtx.Model().EssentialSnaps() {
		essentials = append(essentials, sn.SnapName().String())
	}

	type snapTaskSet struct {
		ts      *state.TaskSet
		begin   *state.Task
		snapsup *snapstate.SnapSetup
	}

	var (
		stss             []snapTaskSet
		snaps, comps     []*state.Task
		enforce          *state.Task
		essentialTaskIDs []string
		snapdTaskIDs     []string
	)
	for _, ts := range tss {
		if len(ts.Tasks()) == 1 && ts.Tasks()[0].Kind() == "enforce-validation-sets" {
			enforce = ts.Tasks()[0]
			continue
		}
		if len(ts.Tasks()) == 1 && ts.Tasks()[0].Kind() == "update-cert-db" {
			continue
		}

		snapsup, err := snapstate.TaskSnapSetup(ts.Tasks()[0])
		c.Assert(err, IsNil)

		if snapsup.ComponentExclusiveOperation {
			comps = append(comps, ts.Tasks()...)
			continue
		}

		snaps = append(snaps, ts.Tasks()...)

		stss = append(stss, snapTaskSet{
			ts:      ts,
			begin:   ts.MaybeEdge(snapstate.BeginEdge),
			snapsup: snapsup,
		})

		if strutil.ListContains(essentials, snapsup.SideInfo.RealName) {
			for _, t := range ts.Tasks() {
				essentialTaskIDs = append(essentialTaskIDs, t.ID())
				if snapsup.SideInfo.RealName == "snapd" {
					snapdTaskIDs = append(snapdTaskIDs, t.ID())
				}
			}
		}
	}

	tasksByName := make(map[string]*state.TaskSet)
	for _, sts := range stss {
		tasksByName[sts.snapsup.InstanceName().String()] = sts.ts
	}

	// verify ordering between snaps
	for _, sts := range stss {
		if classic && !strutil.ListContains(essentials, sts.snapsup.InstanceName().String()) {
			// in the split-refresh classic case, the only direct dependency that
			// non-essential snap tasks gain on the essential set is via snapd.
			for _, t := range sts.begin.WaitTasks() {
				if strutil.ListContains(essentialTaskIDs, t.ID()) {
					c.Assert(strutil.ListContains(snapdTaskIDs, t.ID()), Equals, true)
				}
			}
		}

		switch {
		case strutil.ListContains(essentials, sts.snapsup.InstanceName().String()):
			// essential snap updates may depend on other essential snaps, but not
			// on non-essential work.
			for _, t := range sts.begin.WaitTasks() {
				c.Assert(strutil.ListContains(essentialTaskIDs, t.ID()), Equals, true)
			}
		case sts.snapsup.Type == snap.TypeBase:
			// non-essential bases should only wait on tasks that come from
			// essential snap updates
			for _, t := range sts.begin.WaitTasks() {
				c.Assert(strutil.ListContains(essentialTaskIDs, t.ID()), Equals, true)
			}
		default:
			// all other updates and installs should at a minimum wait on snapd if
			// it is part of the change. if the snap uses a base, it should also
			// wait for that base's local-modification phase, and then for the base
			// to link before it proceeds past its own mount phase.
			if snapdTS := tasksByName["snapd"]; snapdTS != nil {
				for _, t := range snapdTS.Tasks() {
					c.Assert(waitsOnTransitively(sts.begin, t), Equals, true)
				}
			}

			if baseTS := tasksByName[sts.snapsup.Base]; baseTS != nil {
				if classic && strutil.ListContains(essentials, sts.snapsup.Base) {
					// in the split-refresh classic case, non-essential snaps do not
					// gain a dependency on refreshed essential bases. they proceed
					// against the already-installed base and only wait on snapd
					break
				}
				mountSnap := findMountSnap(c, sts.ts)
				if baseMount := findMountSnap(c, baseTS); baseMount != nil {
					c.Assert(waitsOnTransitively(mountSnap, baseMount), Equals, true)
				}
				if findKindInTaskSet(sts.ts, "mount-snap") != nil {
					firstPostMount := firstTaskAfterMount(c, sts.ts)
					c.Assert(waitsOnTransitively(firstPostMount, baseTS.MaybeEdge(snapstate.MaybeRebootEdge)), Equals, true)
				} else {
					c.Assert(waitsOnTransitively(mountSnap, baseTS.MaybeEdge(snapstate.MaybeRebootEdge)), Equals, true)
				}
			}
		}
	}

	c.Assert(enforce, NotNil)

	// components wait on all snaps
	for _, st := range snaps {
		for _, ct := range comps {
			c.Check(waitsOnTransitively(ct, st), Equals, true)
		}
	}

	all := make([]*state.Task, 0, len(snaps)+len(comps))
	all = append(all, snaps...)
	all = append(all, comps...)

	// and enforce waits on everything
	for _, t := range all {
		c.Check(waitsOnTransitively(enforce, t), Equals, true)
	}
}

func (s *snapmgrTestSuite) testResolveValidationSetsEnforcementErrorComponents(c *C, opts testResolveValidationSetsEnforcementErrorComponentsOpts) {
	s.state.Lock()
	defer s.state.Unlock()

	for _, sn := range opts.current {
		name := sn.CurrentSideInfo().RealName
		snapstate.Set(s.state, naming.InstanceName(name), &sn)
	}

	for _, name := range opts.affected {
		s.fakeStore.registerID(name, snaptest.AssertedSnapID(name))
	}

	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		var results []store.SnapResourceResult
		for _, csi := range opts.componentsPerSnap[info.InstanceName().String()] {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + csi.Component.ComponentName,
				},
				Name:      csi.Component.ComponentName,
				Revision:  csi.Revision.N,
				Type:      "component/test",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = make(map[string]*snap.Component)
		for _, csi := range opts.componentsPerSnap[info.InstanceName().String()] {
			info.Components[csi.Component.ComponentName] = &snap.Component{
				Type: snap.TestComponent,
				Name: csi.Component.ComponentName,
			}
		}
		return nil
	}

	pinnedSeqs := map[string]int{"foo/bar": 3}
	var calledEnforce bool
	restore := snapstate.MockEnforceValidationSets(func(_ *state.State, usrKeysToVss map[string]*asserts.ValidationSet, pinned map[string]int, snaps []*snapasserts.InstalledSnap, snapsToIgnore map[string]bool, _ int) error {
		calledEnforce = true
		c.Check(pinned, DeepEquals, pinnedSeqs)
		installed := []*snapasserts.InstalledSnap{
			{SnapRef: naming.NewSnapRef("core", ""), Revision: snap.R(1)},
			{SnapRef: naming.NewSnapRef("snapd", ""), Revision: snap.R(1)},
		}

		installed = append(installed, opts.expected...)

		c.Check(snaps, testutil.DeepUnsortedMatches, installed)
		c.Check(snapsToIgnore, HasLen, 0)
		return nil
	})
	defer restore()

	s.AddCleanup(snapstate.MockReadComponentInfo(func(
		compMntDir string, snapInfo *snap.Info, csi *snap.ComponentSideInfo) (*snap.ComponentInfo, error) {
		return &snap.ComponentInfo{
			Component:         csi.Component,
			Type:              snap.TestComponent,
			CompVersion:       "1.0",
			ComponentSideInfo: *csi,
		}, nil
	}))

	installed, _, err := snapstate.InstalledSnaps(s.state)
	c.Assert(err, IsNil)

	err = opts.vsets.CheckInstalledSnaps(installed, nil)
	c.Assert(err, NotNil)
	verr := err.(*snapasserts.ValidationSetsValidationError)

	tss, affected, err := snapstate.ResolveValidationSetsEnforcementError(context.Background(), s.state, verr, pinnedSeqs, s.user.ID)
	c.Assert(err, IsNil)
	c.Assert(affected, testutil.DeepUnsortedMatches, opts.affected)

	chg := s.state.NewChange("refresh-to-enforce", "")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	const classic = false
	validateEnforcementOrder(c, s.state, tss, classic)

	s.settle(c)
	c.Assert(chg.Err(), IsNil)

	for _, sn := range opts.expected {
		var got snapstate.SnapState
		err := snapstate.Get(s.state, sn.SnapName().AsInstanceName(), &got)
		c.Assert(err, IsNil)
		c.Check(got.Current, Equals, sn.Revision)

		expectedComps := make([]*sequence.ComponentState, 0, len(sn.Components))
		for _, comp := range sn.Components {
			expectedComps = append(expectedComps, sequence.NewComponentState(&snap.ComponentSideInfo{
				Component: comp.ComponentRef,
				Revision:  comp.Revision,
			}, snap.TestComponent))
		}
		gotComps := got.Sequence.Revisions[got.LastIndex(got.Current)].Components
		c.Check(gotComps, testutil.DeepUnsortedMatches, expectedComps)
	}

	c.Assert(calledEnforce, Equals, true)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorReverse(c *C) {
	// fail to enforce the validation set at the end to trigger an undo

	s.AddCleanup(snapstate.MockProcessDelayedSecurityBackendEffects(func(st *state.State, lanes []int, joinLane int) (ts *state.TaskSet) {
		// not expecting any calls
		panic("unexpected call")
	}))

	expectedErr := errors.New("expected")
	restore := snapstate.MockEnforceValidationSets(func(*state.State, map[string]*asserts.ValidationSet, map[string]int, []*snapasserts.InstalledSnap, map[string]bool, int) error {
		return expectedErr
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	info := &snap.SideInfo{
		Revision: snap.R(1),
		SnapID:   "some-other-snap-id",
		RealName: "some-other-snap",
	}
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{info}),
		Current:  info.Revision,
		Active:   true,
	})

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "some-snap",
				"id":       "mysnapdddddddddddddddddddddddddd",
				"presence": "required",
			},
			map[string]any{
				"name":     "some-other-snap",
				"id":       "mysnapcccccccccccccccccccccccccc",
				"presence": "required",
				"revision": "2",
			},
		},
	}

	storeSigning := assertstest.NewStoreStack("can0nical", nil)
	a, err := storeSigning.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	valErr := &snapasserts.ValidationSetsValidationError{
		MissingSnaps:       map[string]map[snap.Revision][]string{"some-snap": {snap.R(1): {"foo/bar"}}},
		WrongRevisionSnaps: map[string]map[snap.Revision][]string{"some-other-snap": {snap.R(2): {"foo/bar"}}},
		Sets:               map[string]*asserts.ValidationSet{"foo/bar": vs},
	}
	pinnedSeqs := map[string]int{"foo/bar": 3}

	tss, affected, err := snapstate.ResolveValidationSetsEnforcementError(context.TODO(), s.state, valErr, pinnedSeqs, s.user.ID)
	c.Assert(err, IsNil)
	c.Assert(affected, DeepEquals, []string{"some-other-snap", "some-snap"})

	chg := s.state.NewChange("refresh-to-enforce", "")
	for _, ts := range tss {
		chg.AddAll(ts)
	}

	s.settle(c)
	c.Assert(chg.Err(), ErrorMatches, fmt.Sprintf(`(.|\s)*%s\)?`, expectedErr))
	c.Assert(chg.Status(), Equals, state.ErrorStatus)

	var snapst snapstate.SnapState
	err = snapstate.Get(s.state, "some-other-snap", &snapst)
	c.Assert(err, IsNil)
	c.Check(snapst.Current, Equals, snap.R(1))

	err = snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(err, testutil.ErrorIs, state.ErrNoState)
}

func (s *snapmgrTestSuite) TestResolveValidationSetsEnforcementErrorWithInvalidSnaps(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	valErr := &snapasserts.ValidationSetsValidationError{
		InvalidSnaps:       map[string][]string{"snap-a": {"foo/bar"}},
		MissingSnaps:       map[string]map[snap.Revision][]string{"snap-b": {snap.R(1): []string{"foo/bar"}}},
		WrongRevisionSnaps: map[string]map[snap.Revision][]string{"snap-c": {snap.R(2): []string{"foo/bar"}}},
	}

	_, _, err := snapstate.ResolveValidationSetsEnforcementError(context.TODO(), s.state, valErr, nil, s.user.ID)
	c.Assert(err, ErrorMatches, "cannot auto-resolve validation set constraints that require removing snaps: \"snap-a\"")
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMounts(c *C) {
	s.testEnsureSnapStateRewriteMounts(c, "app")
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsSnapdSnap(c *C) {
	s.testEnsureSnapStateRewriteMounts(c, "snapd")
}

func (s *snapmgrTestSuite) testEnsureSnapStateRewriteMounts(c *C, snapType string) {
	restore := snapstate.MockEnsuredMountsUpdated(s.snapmgr, false)
	defer restore()

	testSnapSideInfo := &snap.SideInfo{RealName: "test-snap", Revision: snap.R(42)}
	testSnapState := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{testSnapSideInfo}),
		Current:  snap.R(42),
		Active:   true,
		SnapType: snapType,
	}
	testYaml := `name: test-snap
version: v1
apps:
  test-snap:
    command: bin.sh
`

	s.state.Lock()
	snapstate.Set(s.state, "test-snap", testSnapState)
	snaptest.MockSnapCurrent(c, testYaml, testSnapSideInfo)
	s.state.Unlock()

	what := fmt.Sprintf("%s/%s_%s.snap", "/var/lib/snapd/snaps", "test-snap", "42")
	unitName := systemd.EscapeUnitNamePath(dirs.StripRootDir(filepath.Join(dirs.SnapMountDir, "test-snap", fmt.Sprintf("%s.mount", "42"))))
	mountFile := filepath.Join(dirs.SnapServicesDir, unitName)
	mountContent := fmt.Sprintf(`
[Unit]
Description=Mount unit for test-snap, revision 42
After=snapd.mounts-pre.target
Before=snapd.mounts.target
Before=local-fs.target

[Mount]
What=%s
Where=%s/test-snap/42
Type=squashfs
Options=nodev,ro,x-gdu.hide,x-gvfs-hide,otheroptions
LazyUnmount=yes

[Install]
WantedBy=snapd.mounts.target
WantedBy=multi-user.target
`[1:], what, dirs.SnapMountDir)
	os.MkdirAll(dirs.SnapServicesDir, 0755)
	err := os.WriteFile(mountFile, []byte(mountContent), 0644)
	c.Assert(err, IsNil)

	s.restarts[unitName] = 0

	err = s.snapmgr.Ensure()
	c.Assert(err, IsNil)

	// no restarts of mount unit expected even if changed
	c.Assert(s.restarts[unitName], Equals, 0)

	expectedContent := fmt.Sprintf(`
[Unit]
Description=Mount unit for test-snap, revision 42
After=snapd.mounts-pre.target
Before=snapd.mounts.target

[Mount]
What=%s
Where=%s/test-snap/42
Type=squashfs
Options=nodev,ro,x-gdu.hide,x-gvfs-hide
LazyUnmount=yes

[Install]
WantedBy=snapd.mounts.target
WantedBy=multi-user.target
`[1:], what, dirs.StripRootDir(dirs.SnapMountDir))

	c.Assert(mountFile, testutil.FileEquals, expectedContent)
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsNoChange(c *C) {
	restore := snapstate.MockEnsuredMountsUpdated(s.snapmgr, false)
	defer restore()

	testSnapSideInfo := &snap.SideInfo{RealName: "test-snap", Revision: snap.R(42)}
	testSnapState := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{testSnapSideInfo}),
		Current:  snap.R(42),
		Active:   true,
		SnapType: "app",
	}
	testYaml := `name: test-snap
version: v1
apps:
  test-snap:
    command: bin.sh
`

	s.state.Lock()
	snapstate.Set(s.state, "test-snap", testSnapState)
	snaptest.MockSnapCurrent(c, testYaml, testSnapSideInfo)
	s.state.Unlock()

	what := fmt.Sprintf("%s/%s_%s.snap", "/var/lib/snapd/snaps", "test-snap", "42")
	unitName := systemd.EscapeUnitNamePath(dirs.StripRootDir(filepath.Join(dirs.SnapMountDir, "test-snap", fmt.Sprintf("%s.mount", "42"))))
	mountFile := filepath.Join(dirs.SnapServicesDir, unitName)
	mountContent := fmt.Sprintf(`
[Unit]
Description=Mount unit for test-snap, revision 42
After=snapd.mounts-pre.target
Before=snapd.mounts.target

[Mount]
What=%s
Where=%s/test-snap/42
Type=squashfs
Options=nodev,ro,x-gdu.hide,x-gvfs-hide
LazyUnmount=yes

[Install]
WantedBy=snapd.mounts.target
WantedBy=multi-user.target
`[1:], what, dirs.StripRootDir(dirs.SnapMountDir))
	os.MkdirAll(dirs.SnapServicesDir, 0755)
	err := os.WriteFile(mountFile, []byte(mountContent), 0644)
	c.Assert(err, IsNil)

	s.restarts[unitName] = 0

	err = s.snapmgr.Ensure()
	c.Assert(err, IsNil)

	c.Assert(s.restarts[unitName], Equals, 0)

	c.Assert(mountFile, testutil.FileEquals, mountContent)
}

type ensureSnapStateRewriteMountsCreatedOpts struct {
	withIntegrityData  bool
	dmverityDisabled   bool
	integrityLookupErr error
	expectedErr        string
}

func (s *snapmgrTestSuite) testEnsureSnapStateRewriteMountsCreated(c *C, opts ensureSnapStateRewriteMountsCreatedOpts) {
	s.AddCleanup(snapstate.MockDmverityEnabledForTesting(func() bool { return !opts.dmverityDisabled }))
	useIntegrity := opts.withIntegrityData && !opts.dmverityDisabled

	idp := &integrity.IntegrityDataParams{
		Type:   "dm-verity",
		Digest: "deadbeef",
	}
	testSnapSideInfo := &snap.SideInfo{RealName: "test-snap", SnapID: "test-snap-id", Revision: snap.R(42)}
	restore := snapstate.MockValidatedIntegrityData(func(st *state.State, snapID string, rev snap.Revision) (*integrity.IntegrityDataParams, error) {
		if !opts.withIntegrityData {
			return nil, integrity.ErrNoIntegrityDataFoundInRevision
		}
		if snapID != testSnapSideInfo.SnapID {
			return nil, integrity.ErrNoIntegrityDataFoundInRevision
		}
		c.Check(rev, Equals, testSnapSideInfo.Revision)
		return idp, nil
	})
	defer restore()

	lookupCalls := 0
	restore = snapstate.MockIntegrityLookupDataAndCrossCheck(func(snapPath string, params *integrity.IntegrityDataParams) (string, error) {
		lookupCalls++
		c.Check(params, DeepEquals, idp)
		if opts.integrityLookupErr != nil {
			return "", opts.integrityLookupErr
		}
		return params.IntegrityFile(snapPath)
	})
	defer restore()

	testSnapState := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{testSnapSideInfo}),
		Current:  snap.R(42),
		Active:   true,
		SnapType: "app",
	}
	testYaml := `name: test-snap
version: v1
apps:
  test-snap:
    command: bin.sh
`

	s.state.Lock()
	snapstate.Set(s.state, "test-snap", testSnapState)
	info := snaptest.MockSnapCurrent(c, testYaml, testSnapSideInfo)
	s.state.Unlock()

	what := fmt.Sprintf("%s/%s_%s.snap", "/var/lib/snapd/snaps", "test-snap", "42")
	unitName := systemd.EscapeUnitNamePath(dirs.StripRootDir(filepath.Join(dirs.SnapMountDir, "test-snap", fmt.Sprintf("%s.mount", "42"))))
	mountFile := filepath.Join(dirs.SnapServicesDir, unitName)
	if osutil.FileExists(mountFile) {
		c.Assert(os.Remove(mountFile), IsNil)
	}

	restore = snapstate.MockEnsuredMountsUpdated(s.snapmgr, false)
	defer restore()

	s.restarts[unitName] = 0

	err := s.snapmgr.Ensure()

	if useIntegrity {
		c.Check(lookupCalls, Equals, 1)
	} else {
		c.Check(lookupCalls, Equals, 0)
	}

	if opts.expectedErr != "" {
		c.Assert(err, ErrorMatches, opts.expectedErr)
		c.Check(err, testutil.ErrorIs, opts.integrityLookupErr)
		c.Check(s.restarts[unitName], Equals, 0)
		c.Check(mountFile, testutil.FileAbsent)
		return
	}
	c.Assert(err, IsNil)

	c.Assert(s.restarts[unitName], Equals, 1)

	options := "nodev,ro,x-gdu.hide,x-gvfs-hide"
	if useIntegrity && opts.integrityLookupErr == nil {
		integrityMountOpts, err := idp.MountOptions(info.MountFile())
		c.Assert(err, IsNil)
		options = options + "," + strings.Join(integrityMountOpts, ",")
	}

	expectedContent := fmt.Sprintf(`
[Unit]
Description=Mount unit for test-snap, revision 42
After=snapd.mounts-pre.target
Before=snapd.mounts.target

[Mount]
What=%s
Where=%s/test-snap/42
Type=squashfs
Options=%s
LazyUnmount=yes

[Install]
WantedBy=snapd.mounts.target
WantedBy=multi-user.target
`[1:], what, dirs.StripRootDir(dirs.SnapMountDir), options)

	c.Assert(mountFile, testutil.FileEquals, expectedContent)
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsCreated(c *C) {
	s.testEnsureSnapStateRewriteMountsCreated(c, ensureSnapStateRewriteMountsCreatedOpts{})
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsWithIntegrityData(c *C) {
	s.testEnsureSnapStateRewriteMountsCreated(c, ensureSnapStateRewriteMountsCreatedOpts{
		withIntegrityData: true,
	})
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsWithIntegrityDataDmverityDisabled(c *C) {
	s.testEnsureSnapStateRewriteMountsCreated(c, ensureSnapStateRewriteMountsCreatedOpts{
		withIntegrityData: true,
		dmverityDisabled:  true,
	})
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsWithIntegrityDataNotExist(c *C) {
	s.testEnsureSnapStateRewriteMountsCreated(c, ensureSnapStateRewriteMountsCreatedOpts{
		withIntegrityData:  true,
		integrityLookupErr: fmt.Errorf("%w: missing", integrity.ErrDmVerityDataNotFound),
	})
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteMountsWithIntegrityDataInvalid(c *C) {
	s.testEnsureSnapStateRewriteMountsCreated(c, ensureSnapStateRewriteMountsCreatedOpts{
		withIntegrityData:  true,
		integrityLookupErr: fmt.Errorf(`%w: expected "dm-verity" but found "foo"`, integrity.ErrUnexpectedIntegrityDataType),
		expectedErr:        `cannot validate integrity data for snap-id "test-snap-id" \(revision 42\): unexpected integrity data type: expected "dm-verity" but found "foo"`,
	})
}

func (s *snapmgrTestSuite) TestEnsureSnapStateRewriteDesktopFiles(c *C) {
	restore := snapstate.MockEnsuredDesktopFilesUpdated(s.snapmgr, false)
	defer restore()

	testSnapSideInfo := &snap.SideInfo{RealName: "test-snap", Revision: snap.R(42)}
	testSnapState := &snapstate.SnapState{
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{testSnapSideInfo}),
		Current:  snap.R(42),
		Active:   true,
		SnapType: "app",
	}
	testYaml := `name: test-snap
version: v1
apps:
  test-snap:
    command: bin.sh
`

	s.state.Lock()
	snapstate.Set(s.state, "test-snap", testSnapState)
	info := snaptest.MockSnapCurrent(c, testYaml, testSnapSideInfo)
	s.fakeBackend.addSnapApp("test-snap", "test-snap", snap.R(42))
	s.state.Unlock()

	guiDir := filepath.Join(info.MountDir(), "meta", "gui")
	c.Assert(os.MkdirAll(guiDir, 0o755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(guiDir, "test-snap.desktop"), []byte(`
[Desktop Entry]
Name=test
Exec=test-snap
`[1:]), 0o644), IsNil)

	var mockOldDesktopFile = []byte(`
[Desktop Entry]
Name=old-content
X-SnapInstanceName=test-snap`)
	desktopFile := filepath.Join(dirs.SnapDesktopFilesDir, "test-snap_test-snap.desktop")
	otherDesktopFile := filepath.Join(dirs.SnapDesktopFilesDir, "test-snap_other.desktop")
	c.Assert(os.MkdirAll(dirs.SnapDesktopFilesDir, 0o755), IsNil)
	c.Assert(os.WriteFile(desktopFile, mockOldDesktopFile, 0o644), IsNil)
	c.Assert(os.WriteFile(otherDesktopFile, mockOldDesktopFile, 0o644), IsNil)

	err := s.snapmgr.Ensure()
	c.Assert(err, IsNil)

	expectedContent := fmt.Sprintf(`
[Desktop Entry]
X-SnapInstanceName=test-snap
Name=test
X-SnapAppName=test-snap
Exec=%s/test-snap
`[1:], dirs.SnapBinariesDir)

	c.Assert(desktopFile, testutil.FileEquals, expectedContent)
	c.Assert(otherDesktopFile, testutil.FileAbsent)
}

func (s *snapmgrTestSuite) TestEnsureSnapStateDownloadsCleanedBlockedOnSeeding(c *C) {
	called := 0
	restore := snapstate.MockCleanDownloads(func(st *state.State) error {
		called++
		return nil
	})
	defer restore()

	s.state.Lock()
	s.state.Set("seeded", false)
	s.state.Unlock()

	c.Check(s.snapmgr.Ensure(), Equals, nil)
	c.Check(s.snapmgr.Ensure(), Equals, nil)

	// never attempt removing snaps during seeding because
	// state is not yet initialized with seeded snaps
	c.Check(called, Equals, 0)
}

func (s *snapmgrTestSuite) TestEnsureSnapStateDownloadsCleaned(c *C) {
	start := snapstate.GetEnsuredDownloadsCleanedNext(s.snapmgr)
	c.Check(start.IsZero(), Equals, true)

	now := time.Now()
	restore := snapstate.MockTimeNow(func() time.Time {
		return now
	})
	defer restore()

	mockedRetention := 4 * time.Hour
	restore = snapstate.MockMaxUnusedDownloadRetention(mockedRetention)
	defer restore()

	called := 0
	restore = snapstate.MockCleanDownloads(func(st *state.State) error {
		called++
		return nil
	})
	defer restore()

	c.Check(s.snapmgr.Ensure(), Equals, nil)

	// called once
	c.Check(called, Equals, 1)

	// simulate ensure called many times
	for i := 0; i < 5; i++ {
		c.Check(s.snapmgr.Ensure(), Equals, nil)
	}

	// check that next is set reasonably
	next := snapstate.GetEnsuredDownloadsCleanedNext(s.snapmgr)
	c.Check(next, Equals, now.Add(mockedRetention/4))

	restore = snapstate.MockTimeNow(func() time.Time {
		return next.Add(time.Second)
	})
	defer restore()

	c.Check(s.snapmgr.Ensure(), Equals, nil)

	// called again
	c.Check(called, Equals, 2)

	next2 := snapstate.GetEnsuredDownloadsCleanedNext(s.snapmgr)
	c.Check(next2.Equal(next.Add(time.Second).Add(mockedRetention/4)), Equals, true)
}

func (s *snapmgrTestSuite) TestSaveRefreshCandidatesOnAutoRefresh(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-other-snap", SnapID: "some-other-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// precondition check
	var cands map[string]*snapstate.RefreshCandidate
	err := s.state.Get("refresh-candidates", &cands)
	c.Assert(err, testutil.ErrorIs, &state.NoStateError{})

	names, tss, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Assert(tss, NotNil)
	c.Check(names, DeepEquals, []string{"some-other-snap", "some-snap"})

	// check that refresh-candidates in the state were updated
	err = s.state.Get("refresh-candidates", &cands)
	c.Assert(err, IsNil)

	c.Assert(cands, HasLen, 2)
	c.Check(cands["some-snap"], NotNil)
	c.Check(cands["some-other-snap"], NotNil)
}

func (s *snapmgrTestSuite) TestAutoRefreshComponentsForParallelInstances(c *C) {
	snapName := naming.SnapName("some-snap")
	instanceName := naming.NewInstanceName(snapName, "key")
	componentName := "standard-component"
	snapID := "some-snap-id"
	channel := "channel-for-components"
	snapRev := snap.R(1)
	componentRev := snap.R(1)

	snapYAML := `name: some-snap
version: 1.0
components:
  standard-component:
    type: standard
`

	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "experimental.parallel-instances", true), IsNil)
	tr.Commit()

	cref := naming.NewComponentRef(snapName, componentName)
	for _, name := range []naming.InstanceName{snapName.AsInstanceName(), instanceName} {
		si := &snap.SideInfo{
			RealName: snapName.String(),
			SnapID:   snapID,
			Revision: snapRev,
			Channel:  channel,
		}
		snaptest.MockSnapInstance(c, name.String(), snapYAML, si)

		componentState := sequence.NewComponentState(
			snap.NewComponentSideInfo(cref, componentRev), snap.StandardComponent)
		seq := snapstatetest.NewSequenceFromRevisionSideInfos(
			[]*sequence.RevisionSideState{
				sequence.NewRevisionSideState(si, []*sequence.ComponentState{componentState}),
			},
		)
		snapstate.Set(s.state, name, &snapstate.SnapState{
			Active:          true,
			Sequence:        seq,
			Current:         snapRev,
			TrackingChannel: channel,
			SnapType:        "app",
			InstanceKey:     name.InstanceKey(),
		})
	}

	s.AddCleanup(snapstate.MockReadComponentInfo(func(
		_ string, _ *snap.Info, csi *snap.ComponentSideInfo,
	) (*snap.ComponentInfo, error) {
		return &snap.ComponentInfo{
			Component:         csi.Component,
			Type:              snap.StandardComponent,
			ComponentSideInfo: *csi,
		}, nil
	}))

	s.fakeStore.refreshRevnos[snapID] = snap.R(2)
	seenResources := make(map[naming.InstanceName]bool)
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		seenResources[info.InstanceName()] = true
		return []store.SnapResourceResult{{
			DownloadInfo: snap.DownloadInfo{DownloadURL: "http://example.com/" + componentName},
			Name:         componentName,
			Revision:     3,
			Type:         "component/standard",
			Version:      "1.0",
			CreatedAt:    "2024-01-01T00:00:00Z",
		}}
	}

	updated, taskSets, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Check(updated, DeepEquals, []string{snapName.String(), instanceName.String()})
	c.Assert(taskSets.Refresh, Not(IsNil))
	c.Check(seenResources, DeepEquals, map[naming.InstanceName]bool{
		snapName.AsInstanceName(): true,
		instanceName:              true,
	})

	chg := s.state.NewChange("auto-refresh", "refresh snaps")
	for _, ts := range taskSets.Refresh {
		chg.AddAll(ts)
	}

	componentTasks := make(map[naming.InstanceName]int)
	for _, ts := range taskSets.Refresh {
		for _, task := range ts.Tasks() {
			if !task.Has("component-setup") {
				continue
			}

			compsup, snapsup, err := snapstate.TaskComponentSetup(task)
			c.Assert(err, IsNil)
			name := snapsup.InstanceName()
			c.Check(snapsup.Flags.IsAutoRefresh, Equals, true)
			c.Check(filepath.Base(compsup.BlobPath(name.String())), Equals,
				fmt.Sprintf("%s+%s_3.comp", name, componentName))
			componentTasks[name]++
		}
	}
	c.Check(componentTasks, DeepEquals, map[naming.InstanceName]int{
		snapName.AsInstanceName(): 1,
		instanceName:              1,
	})
}

func (s *snapmgrTestSuite) testBackoffOnAutoRefresh(c *C, afterReboot bool) {
	s.state.Lock()
	defer s.state.Unlock()

	badRevison := snap.R(12)
	badSnapst := &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
		RefreshFailures: &snap.RefreshFailuresInfo{
			Revision:        badRevison,
			FailureCount:    1,
			LastFailureTime: time.Now(),
		},
	}
	if afterReboot {
		badSnapst.RefreshFailures.LastFailureSeverity = snap.RefreshFailureSeverityAfterReboot
	}
	snapstate.Set(s.state, "some-snap", badSnapst)
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-other-snap", SnapID: "some-other-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	s.fakeStore.refreshRevnos["some-snap-id"] = badRevison
	names, tss, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Assert(tss, NotNil)
	// some-snap auto-refresh skipped
	c.Check(names, DeepEquals, []string{"some-other-snap"})

	// Failure delay is capped at 2 weeks for normal snaps
	badSnapst.RefreshFailures.FailureCount = 100
	badSnapst.RefreshFailures.LastFailureTime = time.Now().Add(-(2*7*24 - 1) * time.Hour)
	if afterReboot {
		// The delay is doubled for snaps whose refresh fail after a reboot (e.g. kernel, gadget ...etc)
		badSnapst.RefreshFailures.LastFailureTime = time.Now().Add(-2 * (2*7*24 - 1) * time.Hour)
	}
	snapstate.Set(s.state, "some-snap", badSnapst)
	names, _, err = snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	// some-snap auto-refresh skipped
	c.Check(names, DeepEquals, []string{"some-other-snap"})
	// But backoff delay is capped at two weeks
	badSnapst.RefreshFailures.LastFailureTime = time.Now().Add(-(2 * 7 * 24) * time.Hour)
	if afterReboot {
		// The delay is doubled for snaps whose refresh fail after a reboot (e.g. kernel, gadget ...etc)
		badSnapst.RefreshFailures.LastFailureTime = time.Now().Add(-2 * (2 * 7 * 24) * time.Hour)
	}
	snapstate.Set(s.state, "some-snap", badSnapst)
	names, _, err = snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Check(names, DeepEquals, []string{"some-other-snap", "some-snap"})
}

func (s *snapmgrTestSuite) TestBackoffOnAutoRefresh(c *C) {
	const afterReboot = false
	s.testBackoffOnAutoRefresh(c, afterReboot)
}

func (s *snapmgrTestSuite) TestBackoffOnAutoRefreshAfterReboot(c *C) {
	const afterReboot = true
	s.testBackoffOnAutoRefresh(c, afterReboot)
}

func (s *snapmgrTestSuite) TestBackoffOnAutoRefreshWithNewRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	badRevison := snap.R(12)
	badSnapst := &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
		RefreshFailures: &snap.RefreshFailuresInfo{
			Revision:        badRevison,
			FailureCount:    3,
			LastFailureTime: time.Now(),
		},
	}
	snapstate.Set(s.state, "some-snap", badSnapst)
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-other-snap", SnapID: "some-other-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	s.fakeStore.refreshRevnos["some-snap-id"] = badRevison
	names, tss, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Assert(tss, NotNil)
	// some-snap auto-refresh skipped
	c.Check(names, DeepEquals, []string{"some-other-snap"})

	// Check that new revision resets RefreshFailures
	s.fakeStore.refreshRevnos["some-snap-id"] = snap.R(13)
	// First make sure RefreshFailures is not nil
	var snapst snapstate.SnapState
	snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(snapst.RefreshFailures.FailureCount, Equals, 3)
	// Trigger new auto-refresh (with new revision from fakestore)
	names, tss, err = snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Assert(tss, NotNil)
	// some-snap auto-refresh not skipped
	c.Check(names, DeepEquals, []string{"some-other-snap", "some-snap"})
	// And RefreshFailures is reset
	snapstate.Get(s.state, "some-snap", &snapst)
	c.Assert(snapst.RefreshFailures, IsNil)
}

type customStore struct {
	*fakeStore

	customSnapAction func(context.Context, []*store.CurrentSnap, []*store.SnapAction, store.AssertionQuery, *auth.UserState, *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error)
}

type throttledRefreshResponseMode int

const (
	throttledRefreshResponseEchoCurrent throttledRefreshResponseMode = iota
	throttledRefreshResponseOmit
)

func (s customStore) SnapAction(ctx context.Context, currentSnaps []*store.CurrentSnap, actions []*store.SnapAction, assertQuery store.AssertionQuery, user *auth.UserState, opts *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
	return s.customSnapAction(ctx, currentSnaps, actions, assertQuery, user, opts)
}

func (s *snapmgrTestSuite) TestSaveMonitoredRefreshCandidatesOnAutoRefreshThrottled(c *C) {
	s.testSaveMonitoredRefreshCandidatesOnAutoRefreshThrottled(c, throttledRefreshResponseEchoCurrent)
}

func (s *snapmgrTestSuite) TestSaveMonitoredRefreshCandidatesOnAutoRefreshThrottledOmitted(c *C) {
	s.testSaveMonitoredRefreshCandidatesOnAutoRefreshThrottled(c, throttledRefreshResponseOmit)
}

func (s *snapmgrTestSuite) testSaveMonitoredRefreshCandidatesOnAutoRefreshThrottled(c *C, responseMode throttledRefreshResponseMode) {
	s.state.Lock()
	defer s.state.Unlock()

	logbuf, restore := logger.MockLogger()
	defer restore()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-other-snap", SnapID: "some-other-snap-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})
	snapstate.Set(s.state, "snap-c", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snap-c", SnapID: "snap-c-id", Revision: snap.R(1)},
		}),
		Current:  snap.R(1),
		SnapType: "app",
	})

	// simulate existing refresh hint from older refresh with
	// some-other-snap being monitored
	cands := map[string]*snapstate.RefreshCandidate{
		"some-other-snap": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{RealName: "some-other-snap", Revision: snap.R(2)},
			},
			Monitored: true,
		},
		"snap-c": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{RealName: "snap-c", Revision: snap.R(2)},
			},
		},
	}
	s.state.Set("refresh-candidates", &cands)

	// simulate store throttling some snaps' during auto-refresh
	isThrottled := map[string]bool{
		"some-other-snap-id": true,
		"snap-c-id":          true,
	}
	type requestRecord struct {
		opts    store.RefreshOptions
		snapIDs map[string]bool
	}
	var requests []requestRecord
	sto := customStore{fakeStore: s.fakeStore}
	sto.customSnapAction = func(ctx context.Context, cs []*store.CurrentSnap, sa []*store.SnapAction, aq store.AssertionQuery, us *auth.UserState, ro *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
		var actionResult []store.SnapActionResult
		currentRevisionBySnapID := make(map[string]snap.Revision, len(cs))
		for _, cur := range cs {
			currentRevisionBySnapID[cur.SnapID] = cur.Revision
		}

		snapIDs := map[string]bool{}
		for _, action := range sa {
			snapIDs[action.SnapID] = true
			if isThrottled[action.SnapID] && ro.Scheduled && responseMode == throttledRefreshResponseOmit {
				continue
			}

			info, err := s.fakeStore.lookupRefresh(refreshCand{snapID: action.SnapID})
			c.Assert(err, IsNil)
			if isThrottled[action.SnapID] && ro.Scheduled && responseMode == throttledRefreshResponseEchoCurrent {
				info.Revision = currentRevisionBySnapID[action.SnapID]
			}
			actionResult = append(actionResult, store.SnapActionResult{Info: info})
		}

		requests = append(requests, requestRecord{
			opts:    *ro,
			snapIDs: snapIDs,
		})

		return actionResult, nil, nil
	}
	snapstate.ReplaceStore(s.state, &sto)

	names, tss, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)
	c.Assert(tss, NotNil)
	c.Check(names, DeepEquals, []string{"some-other-snap", "some-snap"})

	// check store request was retried
	c.Check(requests, HasLen, 2)

	// first time, all snaps were requested
	c.Check(requests[0].snapIDs["some-snap-id"], Equals, true)
	c.Check(requests[0].snapIDs["some-other-snap-id"], Equals, true)
	c.Check(requests[0].snapIDs["snap-c-id"], Equals, true)
	// auto-refresh -> scheduled
	c.Check(requests[0].opts.Scheduled, Equals, true)

	// second time, only some-other-snap was retried because it
	// was in old refresh-candidates and was monitored as well
	c.Check(requests[1].snapIDs["some-snap-id"], Equals, false)
	c.Check(requests[1].snapIDs["some-other-snap-id"], Equals, true)
	c.Check(requests[1].snapIDs["snap-c-id"], Equals, false)
	// retry mimicking manual refresh
	c.Check(requests[1].opts.Scheduled, Equals, false)

	// check that refresh-candidates in the state were updated
	var newCands map[string]*snapstate.RefreshCandidate
	err = s.state.Get("refresh-candidates", &newCands)
	c.Assert(err, IsNil)

	c.Assert(newCands, HasLen, 2)
	c.Check(newCands["some-snap"], NotNil)
	c.Check(newCands["some-other-snap"], NotNil)

	// snap-c was throttled by the store and not retried (not monitored);
	// verify it was logged
	c.Check(logbuf.String(), testutil.Contains, `auto-refresh: snaps with available updates deferred by the store: "snap-c"`)
}

func (s *snapmgrTestSuite) TestAutoRefreshThrottleDetectionNotLoggedForAlreadyRefreshed(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	logbuf, restore := logger.MockLogger()
	defer restore()

	// snap-c is already at revision 2 (the target from refresh-candidates),
	// meaning it was already refreshed since the last hints query
	snapstate.Set(s.state, "snap-c", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snap-c", SnapID: "snap-c-id", Revision: snap.R(2)},
		}),
		Current:  snap.R(2),
		SnapType: "app",
	})

	// refresh-candidates says snap-c has an update to R(2), but the snap
	// is already at R(2), so it should not be reported as throttled
	cands := map[string]*snapstate.RefreshCandidate{
		"snap-c": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{RealName: "snap-c", Revision: snap.R(2)},
			},
		},
	}
	s.state.Set("refresh-candidates", &cands)

	// store returns current revision (R(2)) for snap-c
	sto := customStore{fakeStore: s.fakeStore}
	sto.customSnapAction = func(ctx context.Context, cs []*store.CurrentSnap, sa []*store.SnapAction, aq store.AssertionQuery, us *auth.UserState, ro *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
		var actionResult []store.SnapActionResult
		for _, cur := range cs {
			info, err := s.fakeStore.lookupRefresh(refreshCand{snapID: cur.SnapID})
			c.Assert(err, IsNil)
			info.Revision = cur.Revision
			actionResult = append(actionResult, store.SnapActionResult{Info: info})
		}
		return actionResult, nil, nil
	}
	snapstate.ReplaceStore(s.state, &sto)

	_, _, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)

	// snap-c was already refreshed, so it should NOT be logged as throttled
	c.Check(logbuf.String(), Not(testutil.Contains), "deferred by the store")
}

func (s *snapmgrTestSuite) TestAutoRefreshThrottleDetectionNotLoggedForRemovedSnap(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	logbuf, restore := logger.MockLogger()
	defer restore()

	// refresh-candidates has a stale entry for snap-c, but snap-c
	// is no longer installed (it was removed since the last hints query)
	cands := map[string]*snapstate.RefreshCandidate{
		"snap-c": {
			SnapSetup: snapstate.SnapSetup{
				SideInfo: &snap.SideInfo{RealName: "snap-c", Revision: snap.R(2)},
			},
		},
	}
	s.state.Set("refresh-candidates", &cands)

	// store returns current revision for any snap it's asked about
	sto := customStore{fakeStore: s.fakeStore}
	sto.customSnapAction = func(ctx context.Context, cs []*store.CurrentSnap, sa []*store.SnapAction, aq store.AssertionQuery, us *auth.UserState, ro *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
		return nil, nil, nil
	}
	snapstate.ReplaceStore(s.state, &sto)

	_, _, err := snapstate.AutoRefresh(context.Background(), s.state)
	c.Assert(err, IsNil)

	// snap-c was removed, so it should NOT be logged as throttled
	c.Check(logbuf.String(), Not(testutil.Contains), "deferred by the store")
}

func (s *snapmgrTestSuite) TestRefreshCandidatesMergeFlags(c *C) {
	si := &snap.SideInfo{
		RealName: "some-snap",
	}
	cand := &snapstate.RefreshCandidate{
		SnapSetup: snapstate.SnapSetup{
			SideInfo: si,
			Flags: snapstate.Flags{
				Classic:     true,
				NoReRefresh: true,
			},
		},
	}

	s.state.Lock()
	defer s.state.Unlock()
	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si})})

	globalFlags := &snapstate.Flags{IsAutoRefresh: true, IsContinuedAutoRefresh: true}
	snapsup, _, err := cand.SnapSetupForUpdate(s.state, globalFlags)
	c.Assert(err, IsNil)
	c.Assert(snapsup, NotNil)
	c.Assert(*snapsup, DeepEquals, snapstate.SnapSetup{
		SideInfo: si,
		Flags: snapstate.Flags{
			Classic:                true,
			NoReRefresh:            true,
			IsAutoRefresh:          true,
			IsContinuedAutoRefresh: true,
		},
	})
}

func (s *snapmgrTestSuite) TestReRefreshSummary(c *C) {
	type testcase struct {
		snaps         []string
		isAutoRefresh bool
		summary       string
	}

	cases := []testcase{
		{},
		{
			snaps:         []string{"one"},
			isAutoRefresh: true,
			summary:       `Monitoring snap "one" to determine whether extra refresh steps are required`,
		},
		{
			snaps:         []string{"one", "two"},
			isAutoRefresh: true,
			summary:       `Monitoring snaps "one", "two" to determine whether extra refresh steps are required`,
		},
		{
			snaps:         []string{"one", "two", "three"},
			isAutoRefresh: true,
			summary:       `Monitoring snaps "one", "two", "three" to determine whether extra refresh steps are required`,
		},
		{
			snaps:         []string{"one", "two", "three", "four"},
			isAutoRefresh: true,
			summary:       `Monitoring 4 snaps to determine whether extra refresh steps are required`,
		},
		{
			snaps:         []string{"one", "two", "three"},
			isAutoRefresh: false,
			summary:       `Monitoring snaps "one", "two", "three" to determine whether extra refresh steps are required`,
		},
		{
			snaps:         []string{"one", "two", "three", "four"},
			isAutoRefresh: false,
			summary:       `Monitoring snaps "one", "two", "three", "four" to determine whether extra refresh steps are required`,
		},
	}

	for _, tc := range cases {
		summary := snapstate.ReRefreshSummary(tc.snaps, &snapstate.Flags{IsAutoRefresh: tc.isAutoRefresh})
		cmt := Commentf("unexpected re-refresh summary for %d snaps (auto-refresh: %t)", len(tc.snaps), tc.isAutoRefresh)
		c.Check(summary, Equals, tc.summary, cmt)
	}
}

func (s *snapmgrTestSuite) TestEndEdgeSetCorrectlyHealthCheck(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// Under normal circumstances the end-edge is set on the run-hook task
	opts := &snapstate.RevisionOptions{Channel: "some-channel"}
	ts, err := snapstate.Install(context.Background(), s.state, "some-snap", opts, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)

	// find the correct task, and ensure it has the correct edge set
	var t *state.Task
	for _, task := range ts.Tasks() {
		if task.Kind() == "run-hook" {
			var hooksup hookstate.HookSetup
			if err := task.Get("hook-setup", &hooksup); err != nil {
				panic(err)
			}
			if hooksup.Hook == "check-health" {
				t = task
				break
			}
		}
	}
	c.Assert(t, NotNil)
	c.Check(ts.MaybeEdge(snapstate.EndEdge).ID(), Equals, t.ID())
}

func (s *snapmgrTestSuite) TestEndEdgeSetCorrectlyNoConfigure(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	mockSnap := makeTestSnap(c, `name: some-snap
version: 1.0
`)

	// For snaps that skip configure, we expect the end-edge to be set to either of
	// cleanup task, or start snap services
	ts, err := snapstate.InstallPath(s.state, &snap.SideInfo{
		RealName: "some-snap",
		SnapID:   "some-snap-id",
		Revision: snap.R(8),
	}, mockSnap, "", "", snapstate.Flags{SkipConfigure: true}, nil)
	c.Assert(err, IsNil)

	var t *state.Task
	for _, task := range ts.Tasks() {
		if task.Kind() == "start-snap-services" {
			t = task
			break
		}
	}
	c.Assert(t, NotNil)
	c.Check(ts.MaybeEdge(snapstate.EndEdge).ID(), Equals, t.ID())
}

func (s *snapmgrTestSuite) TestEndEdgeSetCorrectlyNoConfigureRefresh(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Flags:  snapstate.Flags{DevMode: true},
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)},
		}),
		Current:         snap.R(1),
		SnapType:        "app",
		TrackingChannel: "wibbly/stable",
	})

	mockSnap := makeTestSnap(c, `name: some-snap
version: 1.0
epoch: 1
`)

	// For snaps that skip configure, we expect the end-edge to be set to either of
	// cleanup task, or start snap services
	ts, err := snapstate.InstallPath(s.state, &snap.SideInfo{RealName: "some-snap"}, mockSnap, "", "edge", snapstate.Flags{SkipConfigure: true}, nil)
	c.Assert(err, IsNil)

	var t *state.Task
	for _, task := range ts.Tasks() {
		if task.Kind() == "cleanup" {
			t = task
			break
		}
	}
	c.Assert(t, NotNil)
	c.Check(ts.MaybeEdge(snapstate.EndEdge).ID(), Equals, t.ID())
}

func (s *snapmgrTestSuite) TestDownload(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	prqt := testPrereqTracker{}
	ts, info, err := snapstate.Download(context.Background(), s.state, "foo", nil, c.MkDir(), snapstate.RevisionOptions{}, snapstate.Options{
		PrereqTracker: &prqt,
	})
	c.Assert(err, IsNil)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "foo",
		Revision: snap.R(11),
		SnapID:   "foo-id",
		Channel:  "stable",
	})

	c.Check(ts.Tasks(), HasLen, 2)

	downloadSnap := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(downloadSnap, NotNil)
	c.Check(downloadSnap.Kind(), Equals, "download-snap")
	c.Check(downloadSnap, DeepEquals, ts.MaybeEdge(snapstate.SnapSetupEdge))

	var snapsup snapstate.SnapSetup
	err = downloadSnap.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)

	validateSnap := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(validateSnap, NotNil)
	c.Check(validateSnap.Kind(), Equals, "validate-snap")

	var snapsupTaskID string
	err = validateSnap.Get("snap-setup-task", &snapsupTaskID)
	c.Assert(err, IsNil)
	c.Check(snapsupTaskID, Equals, downloadSnap.ID())

	c.Check(prqt.infos, DeepEquals, []*snap.Info{info})
}

func (s *snapmgrTestSuite) TestDownloadWithIntegrityData(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	ts, _, err := snapstate.Download(context.Background(), s.state, "foo", nil, c.MkDir(), snapstate.RevisionOptions{
		Channel: "channel-with-integrity-data",
	}, snapstate.Options{})
	c.Assert(err, IsNil)

	snapsup, err := snapstate.TaskSnapSetup(ts.MaybeEdge(snapstate.SnapSetupEdge))
	c.Assert(err, IsNil)
	c.Assert(snapsup.IntegrityDataDownloadInfos, HasLen, 2)
	c.Check(snapsup.IntegrityDataDownloadInfos[0].Digest, Equals, "digest1")
	c.Check(snapsup.IntegrityDataDownloadInfos[1].Digest, Equals, "digest2")
}

func (s *snapmgrTestSuite) TestDownloadWithIntegrityDataDiskSpace(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	downloadDir := c.MkDir()

	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, sz uint64) error {
		c.Check(path, Equals, downloadDir)
		requiredSizes = append(requiredSizes, sz)
		return nil
	})
	defer restore()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "disk-reservation.size", "1000"), IsNil)
	tr.Commit()

	_, _, err := snapstate.Download(context.Background(), s.state, "foo", nil, downloadDir, snapstate.RevisionOptions{
		Channel: "channel-with-integrity-data",
	}, snapstate.Options{})
	c.Assert(err, IsNil)

	// the fake store gives a snap size of 5 and integrity data sizes of 10
	// and 20
	c.Check(requiredSizes, DeepEquals, []uint64{1000 + 5 + 10 + 20})
}

func (s *snapmgrTestSuite) TestTotalInstallSize(c *C) {
	integrityInfos := []snap.IntegrityDataDownloadInfo{
		{DownloadInfo: snap.DownloadInfo{Size: 10}},
		{DownloadInfo: snap.DownloadInfo{Size: 20}},
	}

	for _, tc := range []struct {
		dlInfo         *snap.DownloadInfo
		integrityInfos []snap.IntegrityDataDownloadInfo
		expected       int64
	}{
		{&snap.DownloadInfo{Size: 5}, nil, 5},
		{&snap.DownloadInfo{Size: 5}, integrityInfos[:1], 15},
		// all integrity data variants are accounted for
		{&snap.DownloadInfo{Size: 5}, integrityInfos, 35},
		{&snap.DownloadInfo{}, nil, 0},
		{nil, nil, 0},
	} {
		cmt := Commentf("download info: %+v, integrity infos: %+v", tc.dlInfo, tc.integrityInfos)

		rc := &snapstate.RefreshCandidate{SnapSetup: snapstate.SnapSetup{
			DownloadInfo:               tc.dlInfo,
			IntegrityDataDownloadInfos: tc.integrityInfos,
		}}
		c.Check(rc.TotalInstallSize(), Equals, tc.expected, cmt)

		// installSnapInfo always carries a download info
		if tc.dlInfo == nil {
			continue
		}
		info := &snap.Info{
			DownloadInfo:               *tc.dlInfo,
			IntegrityDataDownloadInfos: tc.integrityInfos,
		}
		c.Check(snapstate.InstallSnapInfo{Info: info}.TotalInstallSize(), Equals, tc.expected, cmt)
	}
}

func (s *snapmgrTestSuite) TestDownloadWithComponents(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	components := map[string]snap.Revision{
		"comp-1": snap.R(1),
		"comp-2": snap.R(2),
	}

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, len(components))
		for comp, rev := range components {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + comp,
				},
				Name:      comp,
				Revision:  rev.N,
				Type:      "component/standard",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = map[string]*snap.Component{
			"comp-1": {
				Type: snap.StandardComponent,
				Name: "comp-1",
			},
			"comp-2": {
				Type: snap.StandardComponent,
				Name: "comp-2",
			},
		}
		return nil
	}

	downloadDir := c.MkDir()
	ts, info, err := snapstate.Download(
		context.Background(),
		s.state,
		"snap-1",
		[]string{"comp-1", "comp-2"},
		downloadDir,
		snapstate.RevisionOptions{},
		snapstate.Options{},
	)
	c.Assert(err, IsNil)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "snap-1",
		Revision: snap.R(11),
		SnapID:   snaptest.AssertedSnapID("snap-1"),
		Channel:  "stable",
	})

	kinds := make([]string, 0, len(ts.Tasks()))
	for _, t := range ts.Tasks() {
		kinds = append(kinds, t.Kind())
	}
	c.Assert(kinds, DeepEquals, []string{
		"download-snap",
		"validate-snap",
		"download-component",
		"validate-component",
		"download-component",
		"validate-component",
	})

	last := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(last, NotNil)
	c.Check(last.Kind(), Equals, "validate-component")

	begin := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(begin, NotNil)
	c.Check(begin.Kind(), Equals, "download-snap")
	c.Check(begin, DeepEquals, ts.MaybeEdge(snapstate.SnapSetupEdge))

	const componentExclusive = false
	verifySnapAndComponentSetupsForDownload(c, begin, ts, downloadDir, componentExclusive)
}

func (s *snapmgrTestSuite) TestDownloadWithComponentsWithMismatchValidationSets(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	components := map[string]snap.Revision{
		"comp-1": snap.R(1),
		"comp-2": snap.R(2),
	}

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, len(components))
		for comp, rev := range components {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + comp,
				},
				Name:      comp,
				Revision:  rev.N + 1,
				Type:      "component/standard",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = map[string]*snap.Component{
			"comp-1": {
				Type: snap.StandardComponent,
				Name: "comp-1",
			},
			"comp-2": {
				Type: snap.StandardComponent,
				Name: "comp-2",
			},
		}
		return nil
	}

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "snap-1",
				"id":       snaptest.AssertedSnapID("snap-1"),
				"presence": "required",
				"revision": "11",
				"components": map[string]any{
					"comp-1": map[string]any{
						"presence": "required",
						"revision": "1",
					},
				},
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	_, _, err = snapstate.Download(
		context.Background(),
		s.state,
		"snap-1",
		[]string{"comp-1", "comp-2"},
		c.MkDir(),
		snapstate.RevisionOptions{
			ValidationSets: vsets,
		},
		snapstate.Options{},
	)
	c.Assert(err, ErrorMatches, `cannot download component "snap-1\+comp-1" at revision 2 without --ignore-validation, revision 1 is required by validation sets: 16/foo/bar/3`)
}

func (s *snapmgrTestSuite) TestDownloadWithComponentsWithValidationSets(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	components := map[string]snap.Revision{
		"comp-1": snap.R(1),
		"comp-2": snap.R(2),
	}

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, len(components))
		for comp, rev := range components {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + comp,
				},
				Name:      comp,
				Revision:  rev.N,
				Type:      "component/standard",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = map[string]*snap.Component{
			"comp-1": {
				Type: snap.StandardComponent,
				Name: "comp-1",
			},
			"comp-2": {
				Type: snap.StandardComponent,
				Name: "comp-2",
			},
		}
		return nil
	}

	headers := map[string]any{
		"type":         "validation-set",
		"timestamp":    time.Now().Format(time.RFC3339),
		"authority-id": "foo",
		"series":       "16",
		"account-id":   "foo",
		"name":         "bar",
		"sequence":     "3",
		"snaps": []any{
			map[string]any{
				"name":     "snap-1",
				"id":       snaptest.AssertedSnapID("snap-1"),
				"presence": "required",
				"revision": "11",
				"components": map[string]any{
					"comp-1": map[string]any{
						"presence": "required",
						"revision": "1",
					},
					"comp-2": map[string]any{
						"presence": "required",
						"revision": "2",
					},
				},
			},
		},
	}

	signing := assertstest.NewStoreStack("can0nical", nil)
	a, err := signing.Sign(asserts.ValidationSetType, headers, nil, "")
	c.Assert(err, IsNil)
	vs := a.(*asserts.ValidationSet)

	vsets := snapasserts.NewValidationSets()
	err = vsets.Add(vs)
	c.Assert(err, IsNil)
	c.Assert(vsets.Conflict(), IsNil)

	downloadDir := c.MkDir()
	ts, info, err := snapstate.Download(
		context.Background(),
		s.state,
		"snap-1",
		[]string{"comp-1", "comp-2"},
		downloadDir,
		snapstate.RevisionOptions{
			ValidationSets: vsets,
		},
		snapstate.Options{},
	)
	c.Assert(err, IsNil)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "snap-1",
		Revision: snap.R(11),
		SnapID:   snaptest.AssertedSnapID("snap-1"),
	})

	kinds := make([]string, 0, len(ts.Tasks()))
	for _, t := range ts.Tasks() {
		kinds = append(kinds, t.Kind())
	}
	c.Assert(kinds, DeepEquals, []string{
		"download-snap",
		"validate-snap",
		"download-component",
		"validate-component",
		"download-component",
		"validate-component",
	})

	last := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(last, NotNil)
	c.Check(last.Kind(), Equals, "validate-component")

	begin := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(begin, NotNil)
	c.Check(begin.Kind(), Equals, "download-snap")

	const componentExclusive = false
	verifySnapAndComponentSetupsForDownload(c, begin, ts, downloadDir, componentExclusive)
}

func (s *snapmgrTestSuite) TestDownloadComponents(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	components := map[string]snap.Revision{
		"comp-1": snap.R(1),
		"comp-2": snap.R(2),
	}

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.fakeStore.snapResourcesFn = func(info *snap.Info) []store.SnapResourceResult {
		results := make([]store.SnapResourceResult, 0, len(components))
		for comp, rev := range components {
			results = append(results, store.SnapResourceResult{
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "http://example.com/" + comp,
				},
				Name:      comp,
				Revision:  rev.N,
				Type:      "component/standard",
				Version:   "1.0",
				CreatedAt: "2024-01-01T00:00:00Z",
			})
		}
		return results
	}

	s.fakeStore.mutateSnapInfo = func(info *snap.Info) error {
		info.Components = map[string]*snap.Component{
			"comp-1": {
				Type: snap.StandardComponent,
				Name: "comp-1",
			},
			"comp-2": {
				Type: snap.StandardComponent,
				Name: "comp-2",
			},
		}
		return nil
	}

	downloadDir := c.MkDir()
	ts, err := snapstate.DownloadComponents(
		context.Background(),
		s.state,
		"snap-1",
		[]string{"comp-1", "comp-2"},
		downloadDir,
		snapstate.RevisionOptions{},
		snapstate.Options{},
	)
	c.Assert(err, IsNil)

	kinds := make([]string, 0, len(ts.Tasks()))
	for _, t := range ts.Tasks() {
		kinds = append(kinds, t.Kind())
	}
	c.Assert(kinds, DeepEquals, []string{
		"download-component",
		"validate-component",
		"download-component",
		"validate-component",
	})

	last := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(last, NotNil)
	c.Check(last.Kind(), Equals, "validate-component")

	begin := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(begin, NotNil)
	c.Check(begin.Kind(), Equals, "download-component")
	c.Check(begin, DeepEquals, ts.MaybeEdge(snapstate.SnapSetupEdge))

	const componentExclusive = true
	verifySnapAndComponentSetupsForDownload(c, begin, ts, downloadDir, componentExclusive)
}

func verifySnapAndComponentSetupsForDownload(c *C, begin *state.Task, ts *state.TaskSet, downloadDir string, componentExclusive bool) {
	var snapsup snapstate.SnapSetup
	err := begin.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)
	c.Check(snapsup.DownloadBlobDir, Equals, downloadDir)

	expectedDownloadDir := downloadDir
	if expectedDownloadDir == "" {
		expectedDownloadDir = dirs.SnapBlobDir
	}

	c.Check(snapsup.BlobPath(), Equals, filepath.Join(
		expectedDownloadDir,
		fmt.Sprintf("%s_%s.snap", snapsup.InstanceName(), snapsup.Revision()),
	))

	c.Assert(snapsup.ComponentExclusiveOperation, Equals, componentExclusive)

	var compsupTaskIDs []string
	err = begin.Get("component-setup-tasks", &compsupTaskIDs)
	c.Assert(err, IsNil)
	c.Assert(compsupTaskIDs, HasLen, 2)

	for _, t := range ts.Tasks()[1:] {
		var snapsupTaskID string
		err := t.Get("snap-setup-task", &snapsupTaskID)
		c.Assert(err, IsNil)
		c.Check(snapsupTaskID, Equals, begin.ID())
	}

	for _, t := range ts.Tasks() {
		if t.Has("component-setup") {
			var compsup snapstate.ComponentSetup
			err := t.Get("component-setup", &compsup)
			c.Assert(err, IsNil)
			c.Check(compsup.DownloadBlobDir, Equals, downloadDir)

			c.Check(compsup.BlobPath(compsup.CompSideInfo.Component.SnapName.String()), Equals, filepath.Join(
				expectedDownloadDir,
				fmt.Sprintf("%s+%s_%s.comp", snapsup.InstanceName(), compsup.ComponentName(), compsup.Revision()),
			))

			c.Assert(t.ID(), Equals, compsupTaskIDs[0])
			compsupTaskIDs = compsupTaskIDs[1:]
		}
	}

	c.Assert(compsupTaskIDs, HasLen, 0)
}

func (s *snapmgrTestSuite) TestDownloadSpecifyRevision(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	downloadDir := c.MkDir()
	ts, info, err := snapstate.Download(context.Background(), s.state, "foo", nil, downloadDir, snapstate.RevisionOptions{
		Revision: snap.R(2),
	}, snapstate.Options{})
	c.Assert(err, IsNil)

	c.Check(ts.Tasks(), HasLen, 2)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "foo",
		Revision: snap.R(2),
		SnapID:   "foo-id",
		Channel:  "stable",
	})

	downloadSnap := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(downloadSnap, NotNil)
	c.Check(downloadSnap.Kind(), Equals, "download-snap")

	var snapsup snapstate.SnapSetup
	err = downloadSnap.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)
	c.Check(snapsup.Revision(), Equals, snap.R(2))

	validateSnap := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(validateSnap, NotNil)
	c.Check(validateSnap.Kind(), Equals, "validate-snap")

	var snapsupTaskID string
	err = validateSnap.Get("snap-setup-task", &snapsupTaskID)
	c.Assert(err, IsNil)
	c.Check(snapsupTaskID, Equals, downloadSnap.ID())
}

func (s *snapmgrTestSuite) TestDownloadSpecifyDownloadDir(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	downloadDir := c.MkDir()

	ts, info, err := snapstate.Download(context.Background(), s.state, "foo", nil, downloadDir, snapstate.RevisionOptions{
		Revision: snap.R(1),
	}, snapstate.Options{})
	c.Assert(err, IsNil)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "foo",
		Revision: snap.R(1),
		SnapID:   "foo-id",
		Channel:  "stable",
	})

	c.Check(ts.Tasks(), HasLen, 2)

	downloadSnap := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(downloadSnap, NotNil)
	c.Check(downloadSnap.Kind(), Equals, "download-snap")

	var snapsup snapstate.SnapSetup
	err = downloadSnap.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)
	c.Check(snapsup.BlobPath(), Equals, filepath.Join(downloadDir, "foo_1.snap"))

	validateSnap := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(validateSnap, NotNil)
	c.Check(validateSnap.Kind(), Equals, "validate-snap")

	var snapsupTaskID string
	err = validateSnap.Get("snap-setup-task", &snapsupTaskID)
	c.Assert(err, IsNil)
	c.Check(snapsupTaskID, Equals, downloadSnap.ID())
}

func (s *snapmgrTestSuite) TestDownloadOutOfSpace(c *C) {
	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation), IsNil)
	tr.Commit()

	downloadDir := c.MkDir()
	_, _, err := snapstate.Download(context.Background(), s.state, "foo", nil, downloadDir, snapstate.RevisionOptions{
		Revision: snap.R(2),
	}, snapstate.Options{})
	c.Assert(err, NotNil)

	diskSpaceErr, ok := err.(*snapstate.InsufficientSpaceError)
	c.Assert(ok, Equals, true)
	c.Check(diskSpaceErr, ErrorMatches, `insufficient space in .* to perform "download" change for the following snaps: foo`)
	c.Check(diskSpaceErr.Path, Equals, downloadDir)
	c.Check(diskSpaceErr.Snaps, DeepEquals, []naming.InstanceName{naming.NewInstanceName(naming.SnapName("foo"), "")})
}

func (s *snapmgrTestSuite) testDownloadWithComponentsDiskSpace(c *C, skipSnap bool) {
	s.state.Lock()
	defer s.state.Unlock()

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.mockComponentResources(map[string]int64{"comp-1": 100, "comp-2": 200})

	downloadDir := c.MkDir()

	var requiredSizes []uint64
	restore := snapstate.MockOsutilCheckFreeSpace(func(path string, sz uint64) error {
		c.Check(path, Equals, downloadDir)
		requiredSizes = append(requiredSizes, sz)
		return nil
	})
	defer restore()

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "disk-reservation.size", "1000"), IsNil)
	tr.Commit()

	var err error
	if skipSnap {
		_, err = snapstate.DownloadComponents(context.Background(), s.state, "snap-1",
			[]string{"comp-1", "comp-2"}, downloadDir, snapstate.RevisionOptions{}, snapstate.Options{})
	} else {
		_, _, err = snapstate.Download(context.Background(), s.state, "snap-1",
			[]string{"comp-1", "comp-2"}, downloadDir, snapstate.RevisionOptions{}, snapstate.Options{})
	}
	c.Assert(err, IsNil)

	// the fake store gives a snap size of 5
	expected := uint64(1000 + 100 + 200)
	if !skipSnap {
		expected += 5
	}
	c.Check(requiredSizes, DeepEquals, []uint64{expected})
}

func (s *snapmgrTestSuite) TestDownloadWithComponentsDiskSpace(c *C) {
	const skipSnap = false
	s.testDownloadWithComponentsDiskSpace(c, skipSnap)
}

func (s *snapmgrTestSuite) TestDownloadComponentsDiskSpace(c *C) {
	const skipSnap = true
	s.testDownloadWithComponentsDiskSpace(c, skipSnap)
}

func (s *snapmgrTestSuite) TestDownloadComponentsOutOfSpace(c *C) {
	restore := snapstate.MockOsutilCheckFreeSpace(func(string, uint64) error {
		return &osutil.NotEnoughDiskSpaceError{}
	})
	defer restore()

	s.state.Lock()
	defer s.state.Unlock()

	s.fakeStore.registerID("snap-1", snaptest.AssertedSnapID("snap-1"))
	s.mockComponentResources(map[string]int64{"comp-1": 100})

	tr := config.NewTransaction(s.state)
	c.Assert(tr.Set("core", "disk-reservation.size", snapstate.FallbackDiskSpaceReservation), IsNil)
	tr.Commit()

	downloadDir := c.MkDir()
	_, err := snapstate.DownloadComponents(context.Background(), s.state, "snap-1",
		[]string{"comp-1"}, downloadDir, snapstate.RevisionOptions{}, snapstate.Options{})
	diskSpaceErr, ok := err.(*snapstate.InsufficientSpaceError)
	c.Assert(ok, Equals, true, Commentf("unexpected error: %v", err))
	c.Check(diskSpaceErr, ErrorMatches, `insufficient space in .* to perform "download" change for the following snaps: snap-1`)
	c.Check(diskSpaceErr.Path, Equals, downloadDir)
}

func (s *snapmgrTestSuite) TestDownloadSpecifyCohort(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	opts := snapstate.RevisionOptions{Channel: "some-channel", CohortKey: "cohort-key"}
	ts, info, err := snapstate.Download(context.Background(), s.state, "foo", nil, c.MkDir(), opts, snapstate.Options{})
	c.Assert(err, IsNil)

	c.Check(ts.Tasks(), HasLen, 2)

	c.Check(info.SideInfo, DeepEquals, snap.SideInfo{
		RealName: "foo",
		Revision: snap.R(666),
		SnapID:   "foo-id",
		Channel:  "some-channel",
	})

	downloadSnap := ts.MaybeEdge(snapstate.BeginEdge)
	c.Assert(downloadSnap, NotNil)
	c.Check(downloadSnap.Kind(), Equals, "download-snap")

	var snapsup snapstate.SnapSetup
	err = downloadSnap.Get("snap-setup", &snapsup)
	c.Assert(err, IsNil)
	c.Check(snapsup.Revision(), Equals, snap.R(666))

	c.Check(snapsup.CohortKey, Equals, "cohort-key")
	c.Check(snapsup.Channel, Equals, "some-channel")

	validateSnap := ts.MaybeEdge(snapstate.LastBeforeLocalModificationsEdge)
	c.Assert(validateSnap, NotNil)
	c.Check(validateSnap.Kind(), Equals, "validate-snap")

	var snapsupTaskID string
	err = validateSnap.Get("snap-setup-task", &snapsupTaskID)
	c.Assert(err, IsNil)
	c.Check(snapsupTaskID, Equals, downloadSnap.ID())
}

func initSnapDownloads(c *C, revisions []snap.Revision) {
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	for _, rev := range revisions {
		fileName := fmt.Sprintf("some-snap_%s.snap", rev)
		c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, fileName), nil, 0644), IsNil)
	}
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsSequences(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	initSnapDownloads(c, []snap.Revision{snap.R(1), snap.R(1111), snap.R(2), snap.R(3)})
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_5.snap.partial"), nil, 0644), IsNil)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)}},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)

	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	// revisions not in sequence or partial downloads should be removed
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsRefreshHint(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	initSnapDownloads(c, []snap.Revision{snap.R(1), snap.R(11111), snap.R(2), snap.R(3), snap.R(4)})
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "other-snap_4.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "other-snap_5.snap.partial"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "other-snap_6.snap.partial"), nil, 0644), IsNil)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)}},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})
	snapstate.Set(s.state, "other-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "other-snap", SnapID: "other-snap-id", Revision: snap.R(4)}},
			},
		},
		Current:  snap.R(4),
		SnapType: "app",
	})
	refreshHints := map[string]*snapstate.RefreshCandidate{
		"some-snap": {
			SnapSetup: snapstate.SnapSetup{
				Type: "app",
				SideInfo: &snap.SideInfo{
					RealName: "some-snap",
					Revision: snap.R(4),
				},
			},
		},
		"other-snap": {
			SnapSetup: snapstate.SnapSetup{
				Type: "app",
				SideInfo: &snap.SideInfo{
					RealName: "other-snap",
					Revision: snap.R(5),
				},
			},
		},
	}
	s.state.Set("refresh-candidates", refreshHints)

	// check the first snap
	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	// revisions of some-snap not in refresh hint or sequence should be removed
	c.Check(matches, DeepEquals, []string{
		// other snaps are untouched
		filepath.Join(dirs.SnapBlobDir, "other-snap_4.snap"),
		filepath.Join(dirs.SnapBlobDir, "other-snap_5.snap.partial"),
		filepath.Join(dirs.SnapBlobDir, "other-snap_6.snap.partial"),

		// exists in sequence
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
		// fully downloaded revision in refresh hint
		filepath.Join(dirs.SnapBlobDir, "some-snap_4.snap"),
	})

	// and now the other snap
	err = snapstate.CleanSnapDownloads(s.state, "other-snap")
	c.Check(err, IsNil)
	matches, err = filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	// revisions of other-snap not in refresh hint or sequence should be removed
	c.Check(matches, DeepEquals, []string{
		// revisions in sequence should be kept
		filepath.Join(dirs.SnapBlobDir, "other-snap_4.snap"),
		// as well as partial downloads of snaps in refresh hints
		filepath.Join(dirs.SnapBlobDir, "other-snap_5.snap.partial"),

		// other snaps are untouched
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_4.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsOngoingChange(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	initSnapDownloads(c, []snap.Revision{snap.R(1), snap.R(2), snap.R(3), snap.R(4)})

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)}},
			},
		},
		Current:  snap.R(1),
		SnapType: "app",
	})
	mkSnapSetup := func(revision snap.Revision) *snapstate.SnapSetup {
		return &snapstate.SnapSetup{
			SideInfo: &snap.SideInfo{
				RealName: "some-snap",
				Revision: revision,
			},
		}
	}
	chg1 := s.state.NewChange("chg-1", "")
	chg2 := s.state.NewChange("chg-2", "")
	tsk1 := s.state.NewTask("download-snap", "")
	tsk2 := s.state.NewTask("pre-download-snap", "")
	tsk3 := s.state.NewTask("download-snap", "")
	tsk1.Set("snap-setup", mkSnapSetup(snap.R(2)))
	tsk2.Set("snap-setup", mkSnapSetup(snap.R(3)))
	tsk3.Set("snap-setup", mkSnapSetup(snap.R(4)))
	chg1.AddTask(tsk1)
	chg2.AddTask(tsk2)
	chg2.AddTask(tsk3)
	// mark ready
	chg1.SetStatus(state.DoneStatus)

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	// revisions in a finished change, or pointed to by a pre-download task should be removed
	c.Check(matches, DeepEquals, []string{
		// revisions in sequence should be kept
		filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"),
		// revisions pointed to by a download task in an ongoing change should be kept
		filepath.Join(dirs.SnapBlobDir, "some-snap_4.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsLocalRevisions(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	initSnapDownloads(c, []snap.Revision{snap.R("x1"), snap.R("x2"), snap.R("x3")})

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R("x2")}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R("x3")}},
			},
		},
		Current:  snap.R("x3"),
		SnapType: "app",
	})

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		// revisions in sequence should be kept
		filepath.Join(dirs.SnapBlobDir, "some-snap_x2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_x3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsParallelInstalls(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	// parallel install downloads
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_1_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_3_x3.snap"), nil, 0644), IsNil)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(4)}},
			},
		},
		Current:  snap.R(4),
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-snap_1", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(1)}},
			},
		},
		Current:     snap.R(1),
		SnapType:    "app",
		InstanceKey: "1",
	})
	snapstate.Set(s.state, "some-snap_3", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(-3)}},
			},
		},
		Current:     snap.R(-3),
		SnapType:    "app",
		InstanceKey: "3",
	})

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		// parallel installs should not be affected
		filepath.Join(dirs.SnapBlobDir, "some-snap_1_1.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3_x3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsKeepsNewDownloads(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	initSnapDownloads(c, []snap.Revision{snap.R(1), snap.R(1111), snap.R(2), snap.R(3)})

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)}},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})

	restore := snapstate.MockMaxUnusedDownloadRetention(10 * time.Second)
	defer restore()

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	// all snaps will be kept because retention period is still going
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_1111.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
	})

	// simulate retention period passed
	restore = snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	err = snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)
	matches, err = filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		// parallel installs should not be affected
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsIntegrityData(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	for _, name := range []string{
		// unused revision, removed with its integrity data
		"some-snap_1.snap",
		"some-snap_1_aaa.dmverity",
		"some-snap_1_bbb.dmverity.partial",
		// revision in sequence, kept with its integrity data
		"some-snap_2.snap",
		"some-snap_2_ccc.dmverity",
		"some-snap_2_ddd.dmverity.partial",
		// parallel instance some-snap_1 revision 2 shares the some-snap_1_ prefix
		"some-snap_1_2.snap",
		"some-snap_1_2_eee.dmverity",
	} {
		c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, name), nil, 0644), IsNil)
	}

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
			},
		},
		Current:  snap.R(2),
		SnapType: "app",
	})
	snapstate.Set(s.state, "some-snap_1", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
			},
		},
		Current:     snap.R(2),
		SnapType:    "app",
		InstanceKey: "1",
	})

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)

	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-snap_1_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_1_2_eee.dmverity"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2_ccc.dmverity"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2_ddd.dmverity.partial"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsIntegrityDataFollowsSnapAge(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(time.Hour)
	defer restore()

	old := time.Now().Add(-2 * time.Hour)
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	for _, tc := range []struct {
		name string
		old  bool
	}{
		// old snap with new integrity data, both are removed
		{"some-snap_1.snap", true},
		{"some-snap_1_aaa.dmverity", false},
		// new snap with old integrity data, both are kept
		{"some-snap_2.snap", false},
		{"some-snap_2_bbb.dmverity", true},
	} {
		fn := filepath.Join(dirs.SnapBlobDir, tc.name)
		c.Assert(os.WriteFile(fn, nil, 0644), IsNil)
		if tc.old {
			c.Assert(os.Chtimes(fn, old, old), IsNil)
		}
	}

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, IsNil)

	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2_bbb.dmverity"),
	})
}

func (s *snapmgrTestSuite) TestCleanSnapDownloadsIntegrityDataRemovalError(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"), nil, 0644), IsNil)
	// a non-empty directory cannot be removed with os.Remove
	integrityDir := filepath.Join(dirs.SnapBlobDir, "some-snap_1_aaa.dmverity")
	c.Assert(os.MkdirAll(integrityDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(integrityDir, "file"), nil, 0644), IsNil)

	err := snapstate.CleanSnapDownloads(s.state, "some-snap")
	c.Check(err, ErrorMatches, ".*some-snap_1_aaa.dmverity: directory not empty")

	// the snap is kept so that its integrity data can be found on retry
	c.Check(filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"), testutil.FilePresent)
}

func (s *snapmgrTestSuite) TestCleanDownloads(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	// check that we delete leftovers of non-existing snaps
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	// revision not in sequence should be removed
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_1_aaa.dmverity"), nil, 0644), IsNil)
	// both files will be kept as revisions are present in the state
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_2_bbb.dmverity"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"), nil, 0644), IsNil)
	// unlikely but a duplicate of a fully downloaded snap
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap.partial"), nil, 0644), IsNil)
	// all of the rest goes away
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-snap_1_ccc.dmverity.partial"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-other-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-yet-another-snap_1.snap.partial"), nil, 0644), IsNil)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)}},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})

	err := snapstate.CleanDownloads(s.state)
	c.Check(err, IsNil)

	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2_bbb.dmverity"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanDownloadsKeepsNewDownloads(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// check that we delete leftovers of non-existing snaps
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-other-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-yet-another-snap_1.snap.partial"), nil, 0644), IsNil)

	snapstate.Set(s.state, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(2)}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(3)}},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})

	restore := snapstate.MockMaxUnusedDownloadRetention(10 * time.Second)
	defer restore()

	err := snapstate.CleanDownloads(s.state)
	c.Check(err, IsNil)
	// all snaps will be kept because retention period is still going
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "some-other-other-snap_1.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-other-snap_1.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_1.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-yet-another-snap_1.snap.partial"),
	})

	// simulate retention period passed
	restore = snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	err = snapstate.CleanDownloads(s.state)
	c.Check(err, IsNil)

	matches, err = filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		// revisions in sequence should be kept
		filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"),
		filepath.Join(dirs.SnapBlobDir, "some-snap_3.snap"),
	})
}

func (s *snapmgrTestSuite) TestCleanDownloadsKeepsPendingDownloads(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	// check that we delete leftovers of non-existing snaps
	c.Assert(os.MkdirAll(dirs.SnapBlobDir, 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap_2.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "other-snap_11.snap.partial"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-other-snap_1.snap"), nil, 0644), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.SnapBlobDir, "some-snap+standard-component_3.comp.partial"), nil, 0644), IsNil)

	chgSnap := s.state.NewChange("install", "install a snap")
	ts, err := snapstate.Install(context.Background(), s.state, "other-snap", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	chgSnap.AddAll(ts)

	snapRev := snap.R(1)
	compName := "standard-component"
	info := createTestSnapInfoForComponent(c, "some-snap", snapRev, compName)

	setStateWithOneSnap(s.state, "some-snap", snapRev)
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

	chgComp := s.state.NewChange("install", "install a component")
	tss, err := snapstate.InstallComponents(context.Background(), s.state,
		[]string{compName}, info, nil, snapstate.Options{UserID: s.user.ID})
	c.Assert(err, IsNil)
	for _, ts := range tss {
		chgComp.AddAll(ts)
	}

	restore := snapstate.MockMaxUnusedDownloadRetention(0)
	defer restore()

	err = snapstate.CleanDownloads(s.state)
	c.Check(err, IsNil)
	// the partial file is kept as we have a pending operation, other files are gone
	matches, err := filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, DeepEquals, []string{
		filepath.Join(dirs.SnapBlobDir, "other-snap_11.snap.partial"),
		filepath.Join(dirs.SnapBlobDir, "some-snap+standard-component_3.comp.partial"),
	})

	// abort both changes, making partial files no longer needed
	chgSnap.Abort()
	c.Check(chgSnap.IsReady(), Equals, true)

	chgComp.Abort()
	c.Check(chgComp.IsReady(), Equals, true)

	// clean again, the partial file should be removed
	err = snapstate.CleanDownloads(s.state)
	c.Check(err, IsNil)
	// all snaps will be kept because retention period is still going
	matches, err = filepath.Glob(filepath.Join(dirs.SnapBlobDir, "*"))
	c.Assert(err, IsNil)
	c.Check(matches, HasLen, 0)
}

func (s *snapmgrTestSuite) TestRefreshInhibitProceedTime(c *C) {
	snapst := snapstate.SnapState{}
	st := s.state
	st.Lock()
	defer st.Unlock()

	// No pending refresh
	c.Check(snapst.RefreshInhibitProceedTime(s.state).IsZero(), Equals, true)

	// Refresh inhibited
	refreshInhibitedTime := time.Date(2024, 2, 12, 18, 36, 56, 0, time.UTC)
	snapst.RefreshInhibitedTime = &refreshInhibitedTime
	expectedRefreshInhibitProceedTime := refreshInhibitedTime.Add(snapstate.MaxInhibitionDuration(st))
	c.Check(snapst.RefreshInhibitProceedTime(s.state), Equals, expectedRefreshInhibitProceedTime)
}

func (s *snapmgrTestSuite) TestChangeStatusRecordsChangeUpdateNotice(c *C) {

	st := s.state
	st.Lock()
	defer st.Unlock()

	chg := st.NewChange("refresh", "")

	s.o.TaskRunner().AddHandler("fake-task", func(task *state.Task, tomb *tomb.Tomb) error { return nil }, nil)

	var prev *state.Task
	addTask := func(name string) {
		t := st.NewTask(name, "")
		chg.AddTask(t)
		if prev != nil {
			t.WaitFor(prev)
		}
		prev = t
	}

	for i := 0; i < 5; i++ {
		addTask("fake-task")
	}

	s.settle(c)

	// Check notice is recorded on change status updates
	notices := s.state.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["type"], Equals, "change-update")
	c.Check(n["key"], Equals, chg.ID())
	c.Check(n["last-data"], DeepEquals, map[string]any{"kind": "refresh"})
	// Default -> Doing -> Done
	c.Check(n["occurrences"], Equals, 3.0)
}

func (s *snapmgrTestSuite) TestChangeStatusUndoRecordsChangeUpdateNotice(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	chg := st.NewChange("refresh", "")

	s.o.TaskRunner().AddHandler("fake-task", func(task *state.Task, tomb *tomb.Tomb) error { return nil }, nil)

	var prev *state.Task
	addTask := func(name string) {
		t := st.NewTask(name, "")
		chg.AddTask(t)
		if prev != nil {
			t.WaitFor(prev)
		}
		prev = t
	}

	for i := 0; i < 5; i++ {
		addTask("fake-task")
	}
	addTask("error-trigger")
	for i := 0; i < 5; i++ {
		addTask("fake-task")
	}

	s.settle(c)

	// Check notice is recorded on change status updates
	notices := s.state.Notices(nil)
	c.Assert(notices, HasLen, 1)
	n := noticeToMap(c, notices[0])
	c.Check(n["type"], Equals, "change-update")
	c.Check(n["key"], Equals, chg.ID())
	c.Check(n["last-data"], DeepEquals, map[string]any{"kind": "refresh"})
	// Default -> Doing -> Undo -> Abort -> Undo -> Error
	c.Check(n["occurrences"], Equals, 6.0)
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

func (s *snapmgrTestSuite) TestCheckExpectedRestartNoEnv(c *C) {
	os.Unsetenv("SNAPD_REVERT_TO_REV")

	st := s.state
	st.Lock()
	defer st.Unlock()

	// no snapd related change in the state
	err := snapstate.CheckExpectedRestart(st)
	c.Assert(err, IsNil)

	// procure a non-ready change for the snapd snap in the state
	snapstate.Set(st, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1), SnapID: "snapd-snap-id"},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})

	chg := s.state.NewChange("refresh-snap", "snapd refresh")
	ts, err := snapstate.Update(s.state, "snapd", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	chg.Set("snap-names", []string{"snapd"})
	chg.AddAll(ts)

	// but since the env variable is still unset, we just proceed with execution
	err = snapstate.CheckExpectedRestart(st)
	c.Assert(err, IsNil)

	// pretend everything up to auto-connect is done, as if daemon restart
	// was requested
	for _, tsk := range chg.Tasks() {
		if tsk.Kind() == "auto-connect" {
			break
		}
		tsk.SetStatus(state.DoneStatus)
	}

	// but even then we just proceed with execution
	err = snapstate.CheckExpectedRestart(st)
	c.Assert(err, IsNil)
}

func (s *snapmgrTestSuite) TestCheckExpectedRestartFromSnapFailure(c *C) {
	os.Setenv("SNAPD_REVERT_TO_REV", "1")
	defer os.Unsetenv("SNAPD_REVERT_TO_REV")

	st := s.state
	st.Lock()
	defer st.Unlock()

	// no snapd related change in the state
	err := snapstate.CheckExpectedRestart(st)
	// indicating we should exit
	c.Assert(err, Equals, snapstate.ErrUnexpectedRuntimeRestart)

	// procure a non-ready change for the snapd snap in the state
	snapstate.Set(st, "snapd", &snapstate.SnapState{
		Active: true,
		Sequence: snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{
			{RealName: "snapd", Revision: snap.R(1), SnapID: "snapd-snap-id"},
		}),
		Current:  snap.R(1),
		SnapType: "snapd",
	})

	chg := s.state.NewChange("refresh-snap", "snapd refresh")
	tss, err := snapstate.Update(s.state, "snapd", nil, s.user.ID, snapstate.Flags{})
	c.Assert(err, IsNil)
	chg.Set("snap-names", []string{"snapd"})
	chg.AddAll(tss)

	err = snapstate.CheckExpectedRestart(st)
	// snapd should proceed with execution (possibly rolling back)
	c.Assert(err, Equals, snapstate.ErrUnexpectedRuntimeRestart)

	// pretend everything up to auto-connect is done
	for _, tsk := range chg.Tasks() {
		if tsk.Kind() == "auto-connect" {
			break
		}
		tsk.SetStatus(state.DoneStatus)
	}

	// if snap-failure was to call snapd now, the restart would not be
	// unexpected
	err = snapstate.CheckExpectedRestart(st)
	// now a restart is not unexpected
	c.Assert(err, IsNil)

	// now mark each task as ready
	for _, ts := range chg.Tasks() {
		ts.SetStatus(state.DoneStatus)
	}
	c.Assert(chg.IsReady(), Equals, true)

	// now there are no non-ready changes related to the snapd snap, which
	// means restart with the env varialbe set would indicate a failure at
	// runtime
	err = snapstate.CheckExpectedRestart(st)
	// snapd should proceed with execution (possibly rolling back)
	c.Assert(err, Equals, snapstate.ErrUnexpectedRuntimeRestart)
}

func (s *snapmgrTestSuite) TestCheckExpectedRestartFromStartUpRequestsStop(c *C) {
	os.Setenv("SNAPD_REVERT_TO_REV", "1")
	defer os.Unsetenv("SNAPD_REVERT_TO_REV")

	s.state.Lock()
	// make sure we have an expected state
	err := snapstate.CheckExpectedRestart(s.state)
	c.Assert(err, Equals, snapstate.ErrUnexpectedRuntimeRestart)
	s.state.Unlock()

	// startup asserts the runtime failure state
	err = s.snapmgr.StartUp()
	c.Check(err, Equals, snapstate.ErrUnexpectedRuntimeRestart)
}

func (s *snapmgrTestSuite) TestStartUpCleansUpGateAutoRefreshLeftovers(c *C) {
	logbuf, restore := logger.MockLogger()
	defer restore()

	st := s.state
	st.Lock()

	holdUntil := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	hold := &snapstate.HoldState{
		Level:     snapstate.HoldAutoRefresh,
		FirstHeld: holdUntil.Add(-time.Hour),
		HoldUntil: holdUntil,
	}
	st.Set("snaps-hold", map[string]map[string]*snapstate.HoldState{
		// only held by a snap, removed completely
		"snap-a": {"snap-c": hold},
		// held by a snap and by the system, the system hold is kept
		"snap-b": {"snap-c": hold, "system": hold},
		// only held by the system, kept
		"snap-d": {"system": hold},
		// no holds, removed
		"snap-e": {},
	})

	// stale gate-refresh lock is released, other locks are kept
	info := runinhibit.InhibitInfo{Previous: snap.R(1)}
	c.Assert(runinhibit.LockWithHint("snap-a", runinhibit.HintInhibitedGateRefresh, info, nil), IsNil)
	c.Assert(runinhibit.LockWithHint("snap-b", runinhibit.HintInhibitedForRefresh, info, nil), IsNil)
	st.Unlock()

	c.Assert(s.snapmgr.StartUp(), IsNil)

	hint, _, err := runinhibit.IsLocked("snap-a", nil)
	c.Assert(err, IsNil)
	c.Check(hint, Equals, runinhibit.HintNotInhibited)
	hint, current, err := runinhibit.IsLocked("snap-b", nil)
	c.Assert(err, IsNil)
	c.Check(hint, Equals, runinhibit.HintInhibitedForRefresh)
	c.Check(current, Equals, info)
	c.Check(logbuf.String(), testutil.Contains, "released stale gate-refresh run inhibition locks of snaps: snap-a")

	st.Lock()
	defer st.Unlock()

	var gating map[string]map[string]*snapstate.HoldState
	c.Assert(st.Get("snaps-hold", &gating), IsNil)
	c.Check(gating, DeepEquals, map[string]map[string]*snapstate.HoldState{
		"snap-b": {"system": hold},
		"snap-d": {"system": hold},
	})
}

func (s *snapmgrTestSuite) mockParallelInstancesForMigration(c *C) {
	s.AddCleanup(snapstate.MockSnapReadInfo(snap.ReadInfo))
	repo := ifacerepo.Get(s.state)
	c.Assert(repo.AddInterface(&testParallelInstancesSupportedInterface{}), IsNil)
	c.Assert(repo.AddInterface(&testParallelInstancesPlugRejectingInterface{}), IsNil)

	const okYaml = `name: some-snap
version: 1
plugs:
  pi-ok-plug:
    interface: pi-ok-iface
`
	const nokYaml = `name: some-snap
version: 1
plugs:
  pi-ok-plug:
    interface: pi-ok-iface
  pi-nok-plug:
    interface: pi-nok-plug-iface
`
	si := &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(7)}
	for _, tc := range []struct {
		instanceKey string
		yaml        string
	}{
		{"", nokYaml},
		{"ok", okYaml},
		{"nok", nokYaml},
	} {
		instanceName := snap.InstanceName("some-snap", tc.instanceKey)
		snaptest.MockSnapInstance(c, instanceName.String(), tc.yaml, si)
		snapstate.Set(s.state, instanceName, &snapstate.SnapState{
			Active:      true,
			Sequence:    snapstatetest.NewSequenceFromSnapSideInfos([]*snap.SideInfo{si}),
			Current:     si.Revision,
			SnapType:    "app",
			InstanceKey: tc.instanceKey,
		})
	}
}

func (s *snapmgrTestSuite) TestMigrateParallelInstancesWithUnsupportedInterfaces(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	s.mockParallelInstancesForMigration(c)
	link := s.state.NewTask("link-snap", "install parallel instance")
	link.Set("snap-setup", &snapstate.SnapSetup{
		SideInfo:    &snap.SideInfo{RealName: "some-snap", Revision: snap.R(8)},
		InstanceKey: "in-flight",
	})
	s.state.NewChange("install", "Install parallel instance").AddTask(link)

	c.Assert(snapstate.MigrateAllowUnsupportedInstances(s.state), IsNil)
	var migrationPending bool
	c.Assert(link.Get("allow-unsupported-instances-migration-pending", &migrationPending), IsNil)
	c.Check(migrationPending, Equals, true)

	for name, expected := range map[naming.InstanceName]bool{
		"some-snap":     false,
		"some-snap_ok":  false,
		"some-snap_nok": true,
	} {
		var snapst snapstate.SnapState
		c.Assert(snapstate.Get(s.state, name, &snapst), IsNil)
		c.Check(snapst.AllowUnsupportedInstances, Equals, expected, Commentf(name.String()))
	}

	var done bool
	c.Assert(s.state.Get("allow-unsupported-instances-migrated", &done), IsNil)
	c.Check(done, Equals, true)
}

func (s *snapmgrTestSuite) TestMigrateParallelInstancesWaitsForStartedLinkSnap(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	startedLink := s.state.NewTask("link-snap", "install parallel instance")
	startedLink.Set("snap-setup", &snapstate.SnapSetup{
		SideInfo:    &snap.SideInfo{RealName: "some-snap", Revision: snap.R(8)},
		InstanceKey: "started",
	})
	startedLink.SetStatus(state.DoingStatus)

	pendingLink := s.state.NewTask("link-snap", "install parallel instance")
	pendingLink.Set("snap-setup", &snapstate.SnapSetup{
		SideInfo:    &snap.SideInfo{RealName: "some-snap", Revision: snap.R(9)},
		InstanceKey: "pending",
	})
	otherTask := s.state.NewTask("configure-snap", "configure snap")
	otherTask.SetStatus(state.DoingStatus)
	chg := s.state.NewChange("install", "Install parallel instances")
	chg.AddTask(startedLink)
	chg.AddTask(pendingLink)
	chg.AddTask(otherTask)

	c.Assert(snapstate.MigrateAllowUnsupportedInstances(s.state), IsNil)

	var done bool
	c.Assert(s.state.Get("allow-unsupported-instances-migrated", &done), testutil.ErrorIs, state.ErrNoState)
	var migrationPending bool
	c.Assert(startedLink.Get("allow-unsupported-instances-migration-pending", &migrationPending), testutil.ErrorIs, state.ErrNoState)
	c.Assert(pendingLink.Get("allow-unsupported-instances-migration-pending", &migrationPending), IsNil)
	c.Check(migrationPending, Equals, true)

	startedLink.SetStatus(state.DoStatus)
	c.Assert(snapstate.MigrateAllowUnsupportedInstances(s.state), IsNil)

	c.Assert(s.state.Get("allow-unsupported-instances-migrated", &done), IsNil)
	c.Check(done, Equals, true)
	c.Check(otherTask.Status(), Equals, state.DoingStatus)
	c.Assert(startedLink.Get("allow-unsupported-instances-migration-pending", &migrationPending), IsNil)
	c.Check(migrationPending, Equals, true)
}

func (s *snapmgrTestSuite) TestMigrateParallelInstancesRunsOnce(c *C) {
	s.state.Lock()
	defer s.state.Unlock()

	s.state.Set("allow-unsupported-instances-migrated", true)
	s.mockParallelInstancesForMigration(c)

	c.Assert(snapstate.MigrateAllowUnsupportedInstances(s.state), IsNil)

	// instance installed after the migration ran is not migrated
	var snapst snapstate.SnapState
	c.Assert(snapstate.Get(s.state, "some-snap_nok", &snapst), IsNil)
	c.Check(snapst.AllowUnsupportedInstances, Equals, false)
}

func (s *snapmgrTestSuite) TestResealingTasksAreRegistered(c *C) {
	expectedTaskKinds := []string{
		//snapmgr
		"link-snap",
		"unlink-snap",
		"unlink-current-snap",
		"prepare-kernel-modules-components",
		// fdemgr
		"efi-secureboot-db-update-prepare",
		"efi-secureboot-db-update",
		"fde-add-platform-keys",
		// devicemgr
		"set-model",
		"create-recovery-system",
		"remove-recovery-system",
		"fde-reprovision",
		"finalize-recovery-system",
		"update-managed-boot-config",
		"update-gadget-cmdline",
		"update-gadget-assets",
	}
	registeredTaskKinds := snapstate.ResealingTaskKinds()
	sort.Strings(expectedTaskKinds)
	sort.Strings(registeredTaskKinds)
	c.Assert(registeredTaskKinds, DeepEquals, expectedTaskKinds)
}

func (s *snapmgrTestSuite) TestResealingTaskBlocked(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	mockResealingTask := st.NewTask("update-gadget-cmdline", "Some task we know is unconditionally a resealing task")
	mockNonResealingTask := st.NewTask("mock-non-resealing-task", "Pretend this is not a resealing task")

	type testcase struct {
		kind           string
		expectNoReseal bool

		withSnapType snap.Type
	}

	tcs := []testcase{
		// snapmgr
		{kind: "link-snap", withSnapType: snap.TypeKernel},
		{kind: "link-snap", withSnapType: snap.TypeGadget},
		{kind: "link-snap", withSnapType: snap.TypeBase},
		{kind: "link-snap", withSnapType: snap.TypeOS, expectNoReseal: true},
		{kind: "link-snap", withSnapType: snap.TypeApp, expectNoReseal: true},
		{kind: "link-snap", withSnapType: snap.TypeSnapd, expectNoReseal: true},
		{kind: "link-snap", expectNoReseal: true},
		{kind: "unlink-snap", withSnapType: snap.TypeKernel},
		{kind: "unlink-snap", withSnapType: snap.TypeGadget},
		{kind: "unlink-snap", withSnapType: snap.TypeBase},
		{kind: "unlink-snap", withSnapType: snap.TypeOS, expectNoReseal: true},
		{kind: "unlink-snap", withSnapType: snap.TypeApp, expectNoReseal: true},
		{kind: "unlink-snap", withSnapType: snap.TypeSnapd, expectNoReseal: true},
		{kind: "unlink-snap", expectNoReseal: true},
		{kind: "unlink-current-snap", withSnapType: snap.TypeKernel},
		{kind: "unlink-current-snap", withSnapType: snap.TypeGadget},
		{kind: "unlink-current-snap", withSnapType: snap.TypeBase},
		{kind: "unlink-current-snap", withSnapType: snap.TypeOS, expectNoReseal: true},
		{kind: "unlink-current-snap", withSnapType: snap.TypeApp, expectNoReseal: true},
		{kind: "unlink-current-snap", withSnapType: snap.TypeSnapd, expectNoReseal: true},
		{kind: "unlink-current-snap", expectNoReseal: true},
		{kind: "prepare-kernel-modules-components"},
		// fdemgr
		{kind: "efi-secureboot-db-update-prepare"},
		{kind: "efi-secureboot-db-update"},
		{kind: "fde-add-platform-keys"},
		// devicemgr
		{kind: "set-model"},
		{kind: "create-recovery-system"},
		{kind: "remove-recovery-system"},
		{kind: "fde-reprovision"},
		{kind: "finalize-recovery-system"},
		{kind: "update-managed-boot-config"},
		{kind: "update-gadget-cmdline"},
		{kind: "update-gadget-assets"},
	}

	var testedTaskKinds []string

	for i, tc := range tcs {
		cmt := Commentf("tcs[%d] failed, task kind %q", i, tc.kind)

		if !strutil.ListContains(testedTaskKinds, tc.kind) {
			testedTaskKinds = append(testedTaskKinds, tc.kind)
		}

		resealingTask := st.NewTask(tc.kind, "Resealing task being tested")

		if tc.withSnapType != "" {
			si := &snap.SideInfo{RealName: "some-snap"}
			snapsup := &snapstate.SnapSetup{SideInfo: si, Type: tc.withSnapType}
			resealingTask.Set("snap-setup", snapsup)
		}

		// no other resealing tasks are running, No blocking.
		c.Check(snapstate.ResealingTaskBlocked(resealingTask, nil), Equals, false, cmt)
		c.Check(snapstate.ResealingTaskBlocked(resealingTask, []*state.Task{mockNonResealingTask}), Equals, false, cmt)

		c.Check(snapstate.ResealingTaskBlocked(resealingTask, []*state.Task{mockResealingTask}), Equals, !tc.expectNoReseal, cmt)
	}

	// Make sure all registered resealing tasks are tested.
	registeredTaskKinds := snapstate.ResealingTaskKinds()
	sort.Strings(registeredTaskKinds)
	sort.Strings(testedTaskKinds)
	c.Assert(testedTaskKinds, DeepEquals, registeredTaskKinds, Commentf("Tested task kinds do not match registered task kinds"))
}

func (s *refreshSuite) TestSetMaxInhibitionDays(c *C) {
	st := s.state
	st.Lock()
	defer st.Unlock()

	tr := config.NewTransaction(st)
	var maxInhibitionDays int
	tr.Get("core", "refresh.max-inhibition-days", &maxInhibitionDays)
	c.Assert(maxInhibitionDays, Equals, 0)
	maxInhibitionDuration := snapstate.MaxInhibitionDuration(st)
	c.Assert(maxInhibitionDuration, Equals, 14*24*time.Hour-time.Second)
	err := tr.Set("core", "refresh.max-inhibition-days", 10)
	c.Assert(err, IsNil)
	tr.Commit()
	tr.Get("core", "refresh.max-inhibition-days", &maxInhibitionDays)
	c.Assert(maxInhibitionDays, Equals, 10)
	maxInhibitionDuration = snapstate.MaxInhibitionDuration(st)
	c.Assert(maxInhibitionDuration, Equals, 10*24*time.Hour-time.Second)
}

func (s *snapStateSuite) TestUnmountAllSnaps(c *C) {
	st := state.New(nil)
	st.Lock()
	defer st.Unlock()

	snapstate.Set(st, "some-snap", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(5)}},
				{Snap: &snap.SideInfo{RealName: "some-snap", SnapID: "some-snap-id", Revision: snap.R(6)}},
			},
		},
		Current:  snap.R(5),
		SnapType: "app",
	})

	snapstate.Set(st, "kernel-snap-with-components", &snapstate.SnapState{
		Active: true,
		Sequence: sequence.SnapSequence{
			Revisions: []*sequence.RevisionSideState{
				{
					Snap: &snap.SideInfo{RealName: "kernel-snap-with-components", SnapID: "kernel-snap-with-components-id", Revision: snap.R(2)},
					Components: []*sequence.ComponentState{
						sequence.NewComponentState(&snap.ComponentSideInfo{
							Component: naming.NewComponentRef("kernel-snap-with-components", "standard-component"),
							Revision:  snap.R(22),
						}, snap.StandardComponent),
						sequence.NewComponentState(&snap.ComponentSideInfo{
							Component: naming.NewComponentRef("kernel-snap-with-components", "test-other-component"),
							Revision:  snap.R(33),
						}, snap.StandardComponent),
					},
				},
				{
					Snap: &snap.SideInfo{RealName: "kernel-snap-with-components", SnapID: "kernel-snap-with-components-id", Revision: snap.R(3)},
					Components: []*sequence.ComponentState{
						sequence.NewComponentState(&snap.ComponentSideInfo{
							Component: naming.NewComponentRef("kernel-snap-with-components", "standard-component"),
							Revision:  snap.R(22),
						}, snap.StandardComponent),
						sequence.NewComponentState(&snap.ComponentSideInfo{
							Component: naming.NewComponentRef("kernel-snap-with-components", "test-other-component"),
							Revision:  snap.R(55),
						}, snap.StandardComponent),
					},
				},
			},
		},
		Current:  snap.R(3),
		SnapType: "app",
	})

	umount := testutil.MockCommand(c, "umount", "")
	defer umount.Restore()

	err := snapstate.UnmountAllSnaps(st)
	c.Assert(err, IsNil)

	expected := [][]string{
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/some-snap/5")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/some-snap/6")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/kernel-snap-with-components/components/mnt/standard-component/22")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/kernel-snap-with-components/components/mnt/test-other-component/33")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/kernel-snap-with-components/2")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/kernel-snap-with-components/components/mnt/test-other-component/55")},
		{"umount", "-d", "-l", filepath.Join(dirs.SnapMountDir, "/kernel-snap-with-components/3")},
	}

	calls := umount.Calls()
	sort.Slice(calls, func(i, j int) bool {
		return calls[i][3] < calls[j][3]
	})
	sort.Slice(expected, func(i, j int) bool {
		return expected[i][3] < expected[j][3]
	})

	c.Assert(calls, DeepEquals, expected)
}

func (s *snapStateSuite) TestEnsureLoopLogging(c *C) {
	swfeatstest.CheckEnsureLoopLogging("snapmgr.go", c, true, "autorefresh.go", "catalogrefresh.go", "refreshhints.go")
}

func (s *snapStateSuite) TestShouldScheduleUpdateCertDBForRefresh(c *C) {
	modelBaseCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: ModelWithBase("core18")}
	remodelCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: ModelWithBase("core18"), Remodeling: true}
	classicCtx := &snapstatetest.TrivialDeviceContext{DeviceModel: MakeModelClassicWithModes("pc", nil)}

	tests := []struct {
		name         string
		ctx          snapstate.DeviceContext
		snapType     snap.Type
		instanceName naming.InstanceName
		expected     bool
	}{
		{name: "base-snap refresh", ctx: modelBaseCtx, snapType: snap.TypeBase, instanceName: "core18", expected: true},
		{name: "remodel refresh path", ctx: remodelCtx, snapType: snap.TypeBase, instanceName: "core18", expected: true},
		{name: "remodel install path", ctx: remodelCtx, snapType: snap.TypeBase, instanceName: "core18", expected: true},
		{name: "non-base snap", ctx: modelBaseCtx, snapType: snap.TypeApp, instanceName: "core18", expected: false},
		{name: "classic model", ctx: classicCtx, snapType: snap.TypeBase, instanceName: "core22", expected: false},
		{name: "non-model base", ctx: modelBaseCtx, snapType: snap.TypeBase, instanceName: "some-base", expected: false},
		{name: "model base", ctx: modelBaseCtx, snapType: snap.TypeBase, instanceName: "core18", expected: true},
	}

	for _, tc := range tests {
		c.Check(snapstate.ShouldScheduleUpdateCertDBForRefresh(
			tc.instanceName, tc.snapType, tc.ctx), Equals, tc.expected, Commentf(tc.name))
	}
}

func verifyDelayedEffectsTasks(c *C, ts *state.TaskSet, expectedLanes []int, expectedJoinLane int) {
	c.Assert(ts.Tasks(), HasLen, 1)
	c.Check(taskKinds(ts.Tasks()), DeepEquals, []string{"mock-process-delayed-security-backend-effects"})
	eff := ts.Tasks()[0]
	var lanes []int
	c.Check(eff.Get("mock-monitored-lanes", &lanes), IsNil)
	sort.Ints(lanes)
	if expectedLanes != nil {
		c.Check(lanes, DeepEquals, expectedLanes)
	}
	var applyInLane int = -42
	c.Check(eff.Get("mock-apply-in-lane", &applyInLane), IsNil)
	c.Check(applyInLane, Equals, expectedJoinLane)
}
