// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2014-2021 Canonical Ltd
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

package wrappers

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/progress"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/quota"
	"github.com/snapcore/snapd/strutil"
	"github.com/snapcore/snapd/systemd"
	"github.com/snapcore/snapd/timeout"
	"github.com/snapcore/snapd/timings"
	"github.com/snapcore/snapd/usersession/client"
	"github.com/snapcore/snapd/wrappers/internal"
)

// ServiceScope indicates the scope of services that can be present in a snap, which
// may be affected by an operation.
type ServiceScope string

const (
	// ServiceScopeAll indicates both system and user services of a snap.
	ServiceScopeAll ServiceScope = ""
	// ServiceScopeSystem indicates just the system services of a snap.
	ServiceScopeSystem ServiceScope = "system"
	// ServiceScopeUser indicates just the user services of a snap.
	ServiceScopeUser ServiceScope = "user"
)

func (sc ServiceScope) matches(dscope snap.DaemonScope) bool {
	switch sc {
	case ServiceScopeAll:
		return true
	case ServiceScopeSystem:
		return dscope == snap.SystemDaemon
	case ServiceScopeUser:
		return dscope == snap.UserDaemon
	}
	return false
}

type Interacter interface {
	Notify(status string)
}

// wait this time between TERM and KILL
var killWait = 5 * time.Second

// ScopeOptions provides ways to limit the effects of service operations
// to a certain scope, including which users and service type.
type ScopeOptions struct {
	// Scope determines the types of services affected. This can be either
	// or both of system services and user services.
	Scope ServiceScope `json:"scope,omitempty"`
	// Users if set, determines which users the operation should include, if
	// the scope includes user services.
	Users []string `json:"users,omitempty"`
}

type userServiceClient struct {
	cli   *client.Client
	inter Interacter
}

func newUserServiceClientUids(uids []int, inter Interacter) (*userServiceClient, error) {
	return &userServiceClient{
		cli:   client.NewForUids(uids...),
		inter: inter,
	}, nil
}

func newUserServiceClientNames(users []string, inter Interacter) (*userServiceClient, error) {
	uids, err := osutil.UsernamesToUids(users)
	if err != nil {
		return nil, err
	}
	var keys []int
	for uid := range uids {
		keys = append(keys, uid)
	}
	return newUserServiceClientUids(keys, inter)
}

func (c *userServiceClient) stopServices(disable bool, reason snap.ServiceStopReason, services ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout.DefaultTimeout))
	defer cancel()

	failures, err := c.cli.ServicesStop(ctx, services, disable)
	for _, f := range failures {
		c.inter.Notify(fmt.Sprintf("Could not stop service %q for uid %d: %s", f.Service, f.Uid, f.Error))
	}

	// if the request is removal, then we want to just log it
	if err != nil && reason == snap.StopReasonRemove {
		logger.Noticef("cannot stop user-services for snap during removal: %v", err)
		err = nil
	}
	return err
}

// startServices attempts to start the provided list of services on each available
// system user. 'disabledServices' can be used to filter services that should be ignored on a per-user basis.
// It will return an error if any of the services fail to start.
func (c *userServiceClient) startServices(enable bool, disabledServices map[int][]string, services ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout.DefaultTimeout))
	defer cancel()

	startFailures, stopFailures, err := c.cli.ServicesStart(ctx, services, client.ClientServicesStartOptions{
		Enable:           enable,
		DisabledServices: disabledServices,
	})
	for _, f := range startFailures {
		// If we manage to not receive a comm error, but still receive an error for failing to start one of
		// the services, then propagate the first one instead of ignoring any start errors.
		if err == nil {
			err = fmt.Errorf("could not start service %q for uid %d: %s", f.Service, f.Uid, f.Error)
		}
		c.inter.Notify(fmt.Sprintf("could not start service %q for uid %d: %s", f.Service, f.Uid, f.Error))
	}
	for _, f := range stopFailures {
		c.inter.Notify(fmt.Sprintf("while trying to stop previously started service %q for uid %d: %s", f.Service, f.Uid, f.Error))
	}
	return err
}

func maskedUserUnits(enablement *UserServiceEnablement, apps []*snap.AppInfo) map[int][]string {
	masked := make(map[int][]string, len(enablement.MaskedUnits))
	for uid, units := range enablement.MaskedUnits {
		masked[uid] = append(masked[uid], units...)
		for _, app := range apps {
			service, activators := internal.SnapServiceUnits(app)
			if strutil.ListContains(units, service) {
				masked[uid] = append(masked[uid], activators...)
			}
		}
	}
	return masked
}

func filterUnits(units, excluded []string) []string {
	var filtered []string
	for _, unit := range units {
		excludedUnit := false
		for _, excludedName := range excluded {
			if unit == excludedName || strings.Contains(unit, excludedName) {
				excludedUnit = true
				break
			}
		}
		if !excludedUnit {
			filtered = append(filtered, unit)
		}
	}
	return filtered
}

func (c *userServiceClient) startServicesWithEnablement(enable bool, enablement *UserServiceEnablement, apps []*snap.AppInfo, globallyEnabledServices []string) error {
	masked := maskedUserUnits(enablement, apps)
	if len(globallyEnabledServices) > 0 {
		// Global enablement is managed by snapd. Session agents only start the
		// units, excluding units masked for a particular user.
		if err := c.startServices(false, masked, globallyEnabledServices...); err != nil {
			return err
		}
	}

	for uid, units := range enablement.EnabledUnits {
		units = filterUnits(units, masked[uid])
		if len(units) == 0 {
			continue
		}
		uidClient, err := newUserServiceClientUids([]int{uid}, c.inter)
		if err != nil {
			return err
		}
		if err := uidClient.startServices(enable, nil, units...); err != nil {
			return err
		}
	}
	return nil
}

func (c *userServiceClient) restartServices(reload bool, services ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout.DefaultTimeout))
	defer cancel()
	failures, err := c.cli.ServicesRestart(ctx, services, reload)
	for _, f := range failures {
		c.inter.Notify(fmt.Sprintf("Could not restart service %q for uid %d: %s", f.Service, f.Uid, f.Error))
	}
	return err
}

func reloadOrRestartServices(sysd systemd.Systemd, cli *userServiceClient, reload bool, scope snap.DaemonScope, svcs []string) error {
	switch scope {
	case snap.SystemDaemon:
		if reload {
			if err := sysd.ReloadOrRestart(svcs); err != nil {
				return err
			}
		} else {
			if err := sysd.Restart(svcs); err != nil {
				return err
			}
		}
	case snap.UserDaemon:
		if err := cli.restartServices(reload, svcs...); err != nil {
			return err
		}
	default:
		panic("unknown app.DaemonScope")
	}

	return nil
}

func serviceIsActivated(app *snap.AppInfo) bool {
	return len(app.Sockets) > 0 || app.Timer != nil || len(app.ActivatesOn) > 0
}

func serviceIsSlotActivated(app *snap.AppInfo) bool {
	return len(app.ActivatesOn) > 0
}

// SnapServiceUnits returns the primary and activation units for app.
func SnapServiceUnits(app *snap.AppInfo) (service string, activators []string) {
	return internal.SnapServiceUnits(app)
}

func filterServicesForStart(apps []*snap.AppInfo, disabledSvcs *DisabledServices, scope ServiceScope) (sys []*snap.AppInfo, usr []*snap.AppInfo) {
	isSystemSvcDisabled := func(name string) bool {
		return disabledSvcs != nil && strutil.ListContains(disabledSvcs.SystemServices, name)
	}

	for _, app := range apps {
		if !app.IsService() {
			continue
		}

		// Verify that scope covers this service
		if !scope.matches(app.DaemonScope) {
			continue
		}

		if app.DaemonScope == snap.SystemDaemon {
			// For system-services we can just filter on the name
			// and disable it if it matches
			if isSystemSvcDisabled(app.Name) {
				continue
			}
			sys = append(sys, app)
		} else if app.DaemonScope == snap.UserDaemon {
			usr = append(usr, app)
		}
	}
	return sys, usr
}

func filterGloballyEnabledUserServices(disabledSvcs *DisabledServices, originalSvcs []*snap.AppInfo) []*snap.AppInfo {
	if disabledSvcs == nil {
		return originalSvcs
	}

	var filtered []*snap.AppInfo
	for _, svc := range originalSvcs {
		if strutil.ListContains(disabledSvcs.GlobalUserServices, svc.Name) {
			continue
		}
		filtered = append(filtered, svc)
	}
	return filtered
}

// StartServicesOptions carries additional parameters for StartService.
type StartServicesOptions struct {
	Enable bool
	ScopeOptions
}

// StartServices starts service units for the applications from the snap which
// are services. Service units will be started in the order provided by the
// caller.
func StartServices(apps []*snap.AppInfo, disabledSvcs *DisabledServices, userServiceEnablement *UserServiceEnablement, opts *StartServicesOptions, inter Interacter, tm timings.Measurer) (err error) {
	if opts == nil {
		opts = &StartServicesOptions{}
	}

	systemSysd := systemd.New(systemd.SystemMode, inter)
	userGlobalSysd := systemd.New(systemd.GlobalUserMode, inter)
	cli, err := newUserServiceClientNames(opts.Users, inter)
	if err != nil {
		return err
	}

	// When starting and enabling services, act on the activated units instead of
	// the services activated by those units. And since 'static' service units does
	// not need to be enabled, we can save that.
	const includeActivatedServices = false

	sysApps, userApps := filterServicesForStart(apps, disabledSvcs, opts.Scope)
	systemServices := serviceUnitsFromApps(sysApps, includeActivatedServices)
	userAppsForGlobalEnable := filterGloballyEnabledUserServices(disabledSvcs, userApps)
	userServicesForGlobalEnable := serviceUnitsFromApps(userAppsForGlobalEnable, includeActivatedServices)
	var undoStart bool
	defer func() {
		if err == nil {
			return
		}

		// Undo logic for user services is handled by user session agent,
		// we only handle undo logic for system services in this function
		if undoStart && len(sysApps) > 0 {
			// filteredApps could have been sorted according to their startup
			// ordering, stop them in reverse order
			for i, j := 0, len(sysApps)-1; i < j; i, j = i+1, j-1 {
				sysApps[i], sysApps[j] = sysApps[j], sysApps[i]
			}

			// Stop them one-by-one to maintain order, the issue is if we just send all of them down
			// to systemd, it will spawn a process for each stop anyway, just simultaneously.
			for _, app := range sysApps {
				// when collecting service units again here, for stopping, we want to ensure
				// we include activated service units this time, as they might have been started
				// in the mean time.
				svc, activators := internal.SnapServiceUnits(app)
				if e := systemSysd.Stop(append(activators, svc)); e != nil {
					inter.Notify(fmt.Sprintf("While trying to stop previously started service %q: %v", svc, e))
				}
			}
		}

		// always disable if enable was requested, as we do this pre-start
		if opts.Enable {
			if len(systemServices) != 0 {
				if e := systemSysd.DisableNoReload(systemServices); e != nil {
					inter.Notify(fmt.Sprintf("While trying to disable previously enabled services %q: %v", systemServices, e))
				}
				if e := systemSysd.DaemonReload(); e != nil {
					inter.Notify(fmt.Sprintf("While trying to do daemon-reload: %v", e))
				}
			}

			// Do a global disable for user services if the scope was all users
			if len(userServicesForGlobalEnable) > 0 && len(opts.Users) == 0 {
				if e := userGlobalSysd.DisableNoReload(userServicesForGlobalEnable); e != nil {
					inter.Notify(fmt.Sprintf("While trying to disable previously enabled user services %q: %v", userServicesForGlobalEnable, e))
				}
			}
		}
	}()

	if opts.Enable {
		timings.Run(tm, "enable-services", fmt.Sprintf("enable services %q", systemServices), func(nested timings.Measurer) {
			if len(systemServices) != 0 {
				if err = systemSysd.EnableNoReload(systemServices); err != nil {
					return
				}
				if err = systemSysd.DaemonReload(); err != nil {
					return
				}
				undoStart = true
			}

			// Do a global enable for user services if the scope was all users
			// and the service is new (i.e it does not appear in the disabled
			// service list)
			if len(userServicesForGlobalEnable) != 0 && len(opts.Users) == 0 {
				if err = userGlobalSysd.EnableNoReload(userServicesForGlobalEnable); err == nil {
					// make sure we atleast disable them again if we successfully enabled
					// them
					undoStart = true
				}
			}
		})
		if err != nil {
			return err
		}
	}

	timings.Run(tm, "start-services", "start services", func(nestedTm timings.Measurer) {
		for _, srv := range systemServices {
			// let the cleanup know some services may have been started
			undoStart = true

			// starting all services at once does not create a
			// single transaction, but instead spawns multiple jobs,
			// make sure the services started in the original order
			// by bringing them up one by one, see:
			// https://github.com/systemd/systemd/issues/8102
			// https://lists.freedesktop.org/archives/systemd-devel/2018-January/040152.html
			timings.Run(nestedTm, "start-service", fmt.Sprintf("start service %q", srv), func(_ timings.Measurer) {
				err = systemSysd.Start([]string{srv})
			})
			if err != nil {
				return
			}
		}
	})
	if undoStart && err != nil {
		// cleanup is handled in a defer
		return err
	}

	userServices := serviceUnitsFromApps(userApps, includeActivatedServices)
	if len(userServices) != 0 {
		// Undo logic is handled by user session agent, we only handle undo logic for system services
		// in this function
		timings.Run(tm, "start-user-services", "start user services", func(nested timings.Measurer) {
			if userServiceEnablement == nil {
				// Preserve the legacy behavior for explicit service-control callers.
				var disabledUserServices map[int][]string
				if disabledSvcs != nil {
					disabledUserServices = disabledSvcs.LegacyPerUserServices
				}
				err = cli.startServices(opts.Enable, disabledUserServices, userServices...)
				return
			}
			globallyEnabledServices := serviceUnitsFromApps(userAppsForGlobalEnable, includeActivatedServices)
			err = cli.startServicesWithEnablement(opts.Enable, userServiceEnablement, userApps, globallyEnabledServices)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func userDaemonReload() error {
	cli := client.New()
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout.DefaultTimeout))
	defer cancel()
	return cli.ServicesDaemonReload(ctx)
}

func tryFileUpdate(path string, desiredContent []byte) (old *osutil.MemoryFileState, modified bool, err error) {
	newFileState := osutil.MemoryFileState{
		Content: desiredContent,
		Mode:    os.FileMode(0644),
	}

	// get the existing content (if any) of the file to have something to
	// rollback to if we have any errors

	// note we can't use FileReference here since we may be modifying
	// the file, and the FileReference.State() wouldn't be evaluated
	// until _after_ we attempted modification
	oldFileState := osutil.MemoryFileState{}

	if st, err := os.Stat(path); err == nil {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		oldFileState.Content = b
		oldFileState.Mode = st.Mode()
		newFileState.Mode = st.Mode()

		// save the old state of the file
		old = &oldFileState
	}

	if mkdirErr := os.MkdirAll(filepath.Dir(path), 0755); mkdirErr != nil {
		return nil, false, mkdirErr
	}
	ensureErr := osutil.EnsureFileState(path, &newFileState)
	switch ensureErr {
	case osutil.ErrSameState:
		// didn't change the file
		return old, false, nil
	case nil:
		// we successfully modified the file
		return old, true, nil
	default:
		// some other fatal error trying to write the file
		return nil, false, ensureErr
	}
}

type SnapServiceOptions struct {
	// VitalityRank is the rank of all services in the specified snap used by
	// the OOM killer when OOM conditions are reached.
	VitalityRank int

	// QuotaGroup is the quota group for the specified snap.
	QuotaGroup *quota.Group
}

// ObserveChangeCallback can be invoked by EnsureSnapServices to observe
// the previous content of a unit and the new on a change.
// unitType can be "service", "socket", "timer". name is empty for a timer.
type ObserveChangeCallback func(app *snap.AppInfo, grp *quota.Group, unitType string, name, old, new string)

// EnsureSnapServicesOptions is the set of options applying to the
// EnsureSnapServices operation. It does not include per-snap specific options
// such as VitalityRank or RequireMountedSnapdSnap from AddSnapServiceOptions,
// since those are expected to be provided in the snaps argument.
type EnsureSnapServicesOptions struct {
	// Preseeding is whether the system is currently being preseeded, in which
	// case there is not a running systemd for EnsureSnapServicesOptions to
	// issue commands like systemctl daemon-reload to.
	Preseeding bool

	// RequireMountedSnapdSnap is whether the generated units should depend on
	// the snapd snap being mounted, this is specific to systems like UC18 and
	// UC20 which have the snapd snap and need to have units generated
	RequireMountedSnapdSnap bool

	// IncludeServices provides the option for allowing filtering which services
	// that should be configured. The service list must be in the format my-snap.my-service.
	// If this list is not provided, then all services will be included.
	IncludeServices []string
}

// ensureSnapServicesContext is the context for EnsureSnapServices.
// EnsureSnapServices supports transactional update/write of systemd service
// files and slice files. A part of this is to support rollback of files and
// also keep track of whether a restart of systemd daemon is required.
type ensureSnapServicesContext struct {
	// snaps, observeChange, opts and inter are the arguments
	// taken by EnsureSnapServices. They are here to allow sub-functions
	// to easier access these, and keep parameter lists shorter.
	snaps         map[*snap.Info]*SnapServiceOptions
	observeChange ObserveChangeCallback
	opts          *EnsureSnapServicesOptions
	inter         Interacter

	// note: is not used when preseeding is set in opts.Preseeding
	sysd                     systemd.Systemd
	systemDaemonReloadNeeded bool
	userDaemonReloadNeeded   bool
	// modifiedUnits is the set of units that were modified and the previous
	// state of the unit before modification that we can roll back to if there
	// are any issues.
	// note that the rollback is best effort, if we are rebooted in the middle,
	// there is no guarantee about the state of files, some may have been
	// updated and some may have been rolled back, higher level tasks/changes
	// should have do/undo handlers to properly handle the case where this
	// function is interrupted midway
	modifiedUnits map[string]*osutil.MemoryFileState
}

// restore is a helper function which should be called in case any errors happen
// during the write/update of systemd files
func (es *ensureSnapServicesContext) restore() {
	for file, state := range es.modifiedUnits {
		if state == nil {
			// we don't have anything to rollback to, so just remove the
			// file
			if err := os.Remove(file); err != nil {
				es.inter.Notify(fmt.Sprintf("while trying to remove %s due to previous failure: %v", file, err))
			}
		} else {
			// rollback the file to the previous state
			if err := osutil.EnsureFileState(file, state); err != nil {
				es.inter.Notify(fmt.Sprintf("while trying to rollback %s due to previous failure: %v", file, err))
			}
		}
	}

	if !es.opts.Preseeding {
		if es.systemDaemonReloadNeeded {
			if err := es.sysd.DaemonReload(); err != nil {
				es.inter.Notify(fmt.Sprintf("while trying to perform systemd daemon-reload due to previous failure: %v", err))
			}
		}
		if es.userDaemonReloadNeeded {
			if err := userDaemonReload(); err != nil {
				es.inter.Notify(fmt.Sprintf("while trying to perform user systemd daemon-reload due to previous failure: %v", err))
			}
		}
	}
}

// reloadModified uses the modifiedSystemServices/userDaemonReloadNeeded to determine whether a reload
// is required from systemd to take the new systemd files into effect. This is a NOP
// if opts.Preseeding is set
func (es *ensureSnapServicesContext) reloadModified() error {
	if es.opts.Preseeding {
		return nil
	}

	if es.systemDaemonReloadNeeded {
		if err := es.sysd.DaemonReload(); err != nil {
			return err
		}
	}
	if es.userDaemonReloadNeeded {
		if err := userDaemonReload(); err != nil {
			return err
		}
	}
	return nil
}

// ensureSnapServiceSystemdUnits takes care of writing .service files for all services
// registered in snap.Info apps.
func (es *ensureSnapServicesContext) ensureSnapServiceSystemdUnits(snapInfo *snap.Info, opts *internal.SnapServicesUnitOptions) error {
	handleFileModification := func(app *snap.AppInfo, unitType string, name, path string, content []byte) error {
		old, modifiedFile, err := tryFileUpdate(path, content)
		if err != nil {
			return err
		}

		if modifiedFile {
			if es.observeChange != nil {
				var oldContent []byte
				if old != nil {
					oldContent = old.Content
				}
				es.observeChange(app, nil, unitType, name, string(oldContent), string(content))
			}
			es.modifiedUnits[path] = old

			// also mark that we need to reload either the system or
			// user instance of systemd
			switch app.DaemonScope {
			case snap.SystemDaemon:
				es.systemDaemonReloadNeeded = true
			case snap.UserDaemon:
				es.userDaemonReloadNeeded = true
			}
		}

		return nil
	}

	// lets sort the service list before generating them for
	// consistency when testing
	services := snapInfo.Services()
	sort.Slice(services, func(i, j int) bool {
		return services[i].Name < services[j].Name
	})

	var svcQuotaMap map[string]*quota.Group
	if opts.QuotaGroup != nil {
		svcQuotaMap = opts.QuotaGroup.ServiceMap()
	}

	// note that the Preseeding option is not used here at all
	for _, svc := range services {
		// if an inclusion list is provided, then we want to make sure this service
		// is included.
		// TODO: add an AppInfo.FullName member
		fullServiceName := fmt.Sprintf("%s.%s", snapInfo.InstanceName(), svc.Name)
		if len(es.opts.IncludeServices) > 0 && !strutil.ListContains(es.opts.IncludeServices, fullServiceName) {
			continue
		}

		// create services first; this doesn't trigger systemd

		// get the correct quota group for the service we are generating.
		quotaGrp := opts.QuotaGroup
		if quotaGrp != nil {
			// the service map contains quota group overrides if the service
			// entry exists.
			quotaGrp = svcQuotaMap[fullServiceName]
			if quotaGrp == nil {
				// default to the parent quota group, which may also be nil.
				quotaGrp = opts.QuotaGroup
			}
		}

		// Generate new service file state, make an app-specific generateSnapServicesOptions
		// to avoid modifying the original copy, if we were to override the quota group.
		content, err := internal.GenerateSnapServiceUnitFile(svc, &internal.SnapServicesUnitOptions{
			QuotaGroup:              quotaGrp,
			VitalityRank:            opts.VitalityRank,
			CoreMountedSnapdSnapDep: opts.CoreMountedSnapdSnapDep,
		})
		if err != nil {
			return err
		}

		path := svc.ServiceFile()
		if err := handleFileModification(svc, "service", svc.Name, path, content); err != nil {
			return err
		}

		// Generate systemd .socket files if needed
		socketFiles, err := internal.GenerateSnapSocketUnitFiles(svc)
		if err != nil {
			return err
		}
		for name, content := range socketFiles {
			path := svc.Sockets[name].File()
			if err := handleFileModification(svc, "socket", name, path, content); err != nil {
				return err
			}
		}

		if svc.Timer != nil {
			content, err := internal.GenerateSnapServiceTimerUnitFile(svc)
			if err != nil {
				return err
			}
			path := svc.Timer.File()
			if err := handleFileModification(svc, "timer", "", path, content); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureSnapsSystemdServices takes care of writing .service files for all apps in the provided snaps
// list, and also returns a quota group set that represents all quota groups for the set of snaps
// provided if they are a part of any.
func (es *ensureSnapServicesContext) ensureSnapsSystemdServices() (*quota.QuotaGroupSet, error) {
	neededQuotaGrps := &quota.QuotaGroupSet{}

	for s, snapSvcOpts := range es.snaps {
		if s.Type() == snap.TypeSnapd {
			return nil, fmt.Errorf("internal error: adding explicit services for snapd snap is unexpected")
		}
		if snapSvcOpts == nil {
			snapSvcOpts = &SnapServiceOptions{}
		}

		// always use RequireMountedSnapdSnap options from the global options
		genServiceOpts := &internal.SnapServicesUnitOptions{
			VitalityRank: snapSvcOpts.VitalityRank,
			QuotaGroup:   snapSvcOpts.QuotaGroup,
		}
		if es.opts.RequireMountedSnapdSnap {
			// on core 18+ systems, the snapd tooling is exported
			// into the host system via a special mount unit, which
			// also adds an implicit dependency on the snapd snap
			// mount thus /usr/bin/snap points
			genServiceOpts.CoreMountedSnapdSnapDep = SnapdToolingMountUnit
		}

		if snapSvcOpts.QuotaGroup != nil {
			// AddAllNecessaryGroups also adds all sub-groups to the quota group set. So this
			// automatically covers any other quota group that might be set in snapSvcOpts.ServiceQuotaMap
			if err := neededQuotaGrps.AddAllNecessaryGroups(snapSvcOpts.QuotaGroup); err != nil {
				// this error can basically only be a circular reference
				// in the quota group tree
				return nil, err
			}
		}

		if err := es.ensureSnapServiceSystemdUnits(s, genServiceOpts); err != nil {
			return nil, err
		}
	}
	return neededQuotaGrps, nil
}

func (es *ensureSnapServicesContext) ensureSnapSlices(quotaGroups *quota.QuotaGroupSet) error {
	handleSliceModification := func(grp *quota.Group, path string, content []byte) error {
		old, modifiedFile, err := tryFileUpdate(path, content)
		if err != nil {
			return err
		}

		if modifiedFile {
			if es.observeChange != nil {
				var oldContent []byte
				if old != nil {
					oldContent = old.Content
				}
				es.observeChange(nil, grp, "slice", grp.Name, string(oldContent), string(content))
			}

			es.modifiedUnits[path] = old

			// also mark that we need to reload the system instance of systemd
			// TODO: also handle reloading the user instance of systemd when
			// needed
			es.systemDaemonReloadNeeded = true
		}

		return nil
	}

	// now make sure that all of the slice units exist
	for _, grp := range quotaGroups.AllQuotaGroups() {
		content := internal.GenerateQuotaSliceUnitFile(grp)

		sliceFileName := grp.SliceFileName()
		path := filepath.Join(dirs.SnapServicesDir, sliceFileName)
		if err := handleSliceModification(grp, path, content); err != nil {
			return err
		}
	}
	return nil
}

func (es *ensureSnapServicesContext) ensureSnapJournaldUnits(quotaGroups *quota.QuotaGroupSet) error {
	handleJournalModification := func(grp *quota.Group, path string, content []byte) error {
		old, fileModified, err := tryFileUpdate(path, content)
		if err != nil {
			return err
		}

		if !fileModified {
			return nil
		}

		// suppress any event and restart if we actually did not do anything
		// as it seems modifiedFile is set even when the file does not exist
		// and when the new content is nil.
		if (old == nil || len(old.Content) == 0) && len(content) == 0 {
			return nil
		}

		if es.observeChange != nil {
			var oldContent []byte
			if old != nil {
				oldContent = old.Content
			}
			es.observeChange(nil, grp, "journald", grp.Name, string(oldContent), string(content))
		}

		es.modifiedUnits[path] = old
		return nil
	}

	for _, grp := range quotaGroups.AllQuotaGroups() {
		if len(grp.Services) > 0 {
			// ignore service sub-groups
			continue
		}

		contents := internal.GenerateQuotaJournaldConfFile(grp)
		fileName := grp.JournalConfFileName()

		path := filepath.Join(dirs.SnapSystemdDir, fileName)
		if err := handleJournalModification(grp, path, contents); err != nil {
			return err
		}
	}
	return nil
}

// ensureJournalQuotaServiceUnits takes care of writing service drop-in files for all journal namespaces.
func (es *ensureSnapServicesContext) ensureJournalQuotaServiceUnits(quotaGroups *quota.QuotaGroupSet) error {
	handleFileModification := func(grp *quota.Group, path string, content []byte) error {
		old, fileModified, err := tryFileUpdate(path, content)
		if err != nil {
			return err
		}

		if fileModified {
			if es.observeChange != nil {
				var oldContent []byte
				if old != nil {
					oldContent = old.Content
				}
				es.observeChange(nil, grp, "service", grp.Name, string(oldContent), string(content))
			}
			es.modifiedUnits[path] = old
		}
		return nil
	}

	for _, grp := range quotaGroups.AllQuotaGroups() {
		if grp.JournalLimit == nil {
			continue
		}

		if err := os.MkdirAll(grp.JournalServiceDropInDir(), 0755); err != nil {
			return err
		}

		dropInPath := grp.JournalServiceDropInFile()
		content := internal.GenerateQuotaJournalServiceFile(grp)
		if err := handleFileModification(grp, dropInPath, content); err != nil {
			return err
		}
	}

	return nil
}

// EnsureSnapServices will ensure that the specified snap services' file states
// are up to date with the specified options and infos. It will add new services
// if those units don't already exist, but it does not delete existing service
// units that are not present in the snap's Info structures.
// There are two sets of options; there are global options which apply to the
// entire transaction and to every snap service that is ensured, and options
// which are per-snap service and specified in the map argument.
// If any errors are encountered trying to update systemd units, then all
// changes performed up to that point are rolled back, meaning newly written
// units are deleted and modified units are attempted to be restored to their
// previous state.
// To observe which units were added or modified a
// ObserveChangeCallback calllback can be provided. The callback is
// invoked while processing the changes. Because of that it should not
// produce immediate side-effects, as the changes are in effect only
// if the function did not return an error.
// This function is idempotent.
func EnsureSnapServices(snaps map[*snap.Info]*SnapServiceOptions, opts *EnsureSnapServicesOptions, observeChange ObserveChangeCallback, inter Interacter) (err error) {
	if opts == nil {
		opts = &EnsureSnapServicesOptions{}
	}

	context := &ensureSnapServicesContext{
		snaps:         snaps,
		observeChange: observeChange,
		opts:          opts,
		inter:         inter,
		sysd:          systemd.New(systemd.SystemMode, inter),
		modifiedUnits: make(map[string]*osutil.MemoryFileState),
	}

	defer func() {
		if err == nil {
			return
		}
		context.restore()
	}()

	quotaGroups, err := context.ensureSnapsSystemdServices()
	if err != nil {
		return err
	}

	if err := context.ensureSnapSlices(quotaGroups); err != nil {
		return err
	}

	if err := context.ensureSnapJournaldUnits(quotaGroups); err != nil {
		return err
	}

	if err := context.ensureJournalQuotaServiceUnits(quotaGroups); err != nil {
		return err
	}

	return context.reloadModified()
}

// serviceUnitsFromApps returns a list of service units ordered by
// the same order that 'app' is passed into.
func serviceUnitsFromApps(apps []*snap.AppInfo, includeActivatedServices bool) []string {
	// process all services of the snap in the order specified by the
	// caller; before batched calls were introduced, the sockets and timers
	// were started first, followed by other non-activated services
	var markedServices []string
	// first, gather all socket and timer units
	for _, app := range apps {
		// Get all units for the service, but we only deal with
		// the activators here.
		_, activators := internal.SnapServiceUnits(app)
		if len(activators) == 0 {
			// just skip if there are no activated units
			continue
		}
		markedServices = append(markedServices, activators...)
	}

	// now collect all services
	for _, app := range apps {
		if serviceIsActivated(app) && !includeActivatedServices {
			continue
		}
		markedServices = append(markedServices, app.ServiceName())
	}
	return markedServices
}

// filterAppsForStop filters a list of a snap apps based on the following criteria
//  1. They must be services
//  2. They must have a service unit
//  3. If the reason for the stop is a refresh and the service is not being removed,
//     it must not be marked as "endure" (i.e., it persists through refreshes)
//  4. The services must match the provided scope in flags.Scope
//     (i. e) whether we are restarting user or system services (or both)
//
// The result is then two lists of snap service apps, separated by system/user type
// that are valid for being stopped.
func filterAppsForStop(apps []*snap.AppInfo, removedSvcs map[string]*snap.AppInfo, reason snap.ServiceStopReason, opts *StopServicesOptions) (sys []*snap.AppInfo, usr []*snap.AppInfo) {
	for _, app := range apps {
		// Handle the case where service file doesn't exist and don't try to stop it as it will fail.
		// This can happen with snap try when snap.yaml is modified on the fly and a daemon line is added.
		if !app.IsService() || !osutil.FileExists(app.ServiceFile()) {
			continue
		}
		// Skip stop on refresh when refresh mode is set to something
		// other than "restart" (or "" which is the same)
		if reason == snap.StopReasonRefresh {
			logger.Debugf(" %s refresh-mode: %v", app.Name, app.RefreshMode)
			switch app.RefreshMode {
			case "endure":
				if _, removed := removedSvcs[app.Name]; !removed {
					// skip this service if it's not being removed
					continue
				}
			}
		}
		// Verify that scope covers this service
		if !opts.Scope.matches(app.DaemonScope) {
			continue
		}
		// Is the service slot activated, then lets warn the user this doesn't have any
		// real effect if a disable was requested
		if opts.Disable && serviceIsSlotActivated(app) {
			logger.Noticef("Disabling %s may not have the intended effect as the service is currently always activated by a slot", app.Name)
		}
		switch app.DaemonScope {
		case snap.SystemDaemon:
			sys = append(sys, app)
		case snap.UserDaemon:
			usr = append(usr, app)
		}
	}
	return sys, usr
}

// StopServicesOptions carries additional parameters for StopServices.
type StopServicesOptions struct {
	Disable bool
	ScopeOptions
}

// StopServices stops and optionally disables service units for the applications
// from the snap which are services eligible for stopping (i.e,. services marked
// as "endure" that are not being removed should persist).
func StopServices(svcs []*snap.AppInfo, removedSvcs map[string]*snap.AppInfo, opts *StopServicesOptions, reason snap.ServiceStopReason, inter Interacter, tm timings.Measurer) error {
	if opts == nil {
		opts = &StopServicesOptions{}
	}

	if reason != snap.StopReasonOther {
		logger.Debugf("StopServices called for %q, reason: %v", svcs, reason)
	} else {
		logger.Debugf("StopServices called for %q", svcs)
	}

	sysd := systemd.New(systemd.SystemMode, inter)
	userGlobalSysd := systemd.New(systemd.GlobalUserMode, inter)
	cli, err := newUserServiceClientNames(opts.Users, inter)
	if err != nil {
		return err
	}

	// Ensure we stop all running services, also services started by
	// activators. When disabling this is not necessary, but seems like
	// doing this on a 'static' service is a no-op anyway, so no harm here.
	const includeActivatedServices = true

	sysApps, userApps := filterAppsForStop(svcs, removedSvcs, reason, opts)
	systemServices := serviceUnitsFromApps(sysApps, includeActivatedServices)
	userServices := serviceUnitsFromApps(userApps, includeActivatedServices)

	if len(systemServices) > 0 {
		logger.Debugf("stopping system services: %v", systemServices)
	}

	// Save any potentially expensive calls if there is no need
	if len(userServices) != 0 {
		logger.Debugf("stopping user services: %v", userServices)
		timings.Run(tm, "stop-user-services", "stop user services", func(nested timings.Measurer) {
			err = cli.stopServices(opts.Disable, reason, userServices...)
		})
		if err != nil {
			return err
		}
	}

	timings.Run(tm, "stop-services", "stop services", func(nestedTm timings.Measurer) {
		for _, srv := range systemServices {
			timings.Run(nestedTm, "stop-service", fmt.Sprintf("stop service %q", srv), func(_ timings.Measurer) {
				err = sysd.Stop([]string{srv})
			})
			if err != nil {
				// Sometimes, services can fail to stop for weird reasons due to weird host setup. For instance,
				// the fwupd services can fail their systemctl stop call if the host already has fwupd installed
				// through the deb package (because of dbus allocations), and this blocks updating/removal of the
				// fwupd snap, even though the service is not actually (ever) running.
				// So to combat this, when a stop call fails, we check whether it is actually running, and if it is
				// not running, then it was probably not a reason to abort everything.
				sts, serr := sysd.Status([]string{srv})
				if serr != nil || len(sts) != 1 {
					// okay this is completely off, lets just abort
					return
				}

				// Let's only abort if the service is still running
				if sts[0].Active {
					return
				}

				// Still log the issue though!
				logger.Noticef("cannot stop service %q: %v", srv, err)
				err = nil
			}
		}
	})
	if err != nil {
		return err
	}

	if opts.Disable {
		if len(systemServices) > 0 {
			if err := sysd.DisableNoReload(systemServices); err != nil {
				return err
			}
			if err := sysd.DaemonReload(); err != nil {
				return err
			}
		}

		// Do a global disable for user services if the scope was all users
		if len(userServices) > 0 && len(opts.Users) == 0 {
			if e := userGlobalSysd.DisableNoReload(userServices); e != nil {
				inter.Notify(fmt.Sprintf("While trying to disable previously enabled user services %q: %v", userServices, e))
			}
		}
	}
	return nil
}

// RemoveQuotaGroup ensures that the slice file for a quota group is removed. It
// assumes that the slice corresponding to the group is not in use anymore by
// any services or sub-groups of the group when it is invoked. To remove a group
// with sub-groups, one must remove all the sub-groups first.
// This function is idempotent, if the slice file doesn't exist no error is
// returned.
func RemoveQuotaGroup(grp *quota.Group, inter Interacter) error {
	// TODO: it only works on leaf sub-groups currently
	if len(grp.SubGroups) != 0 {
		return fmt.Errorf("internal error: cannot remove quota group with sub-groups")
	}

	systemSysd := systemd.New(systemd.SystemMode, inter)

	// remove the slice file
	err := os.Remove(filepath.Join(dirs.SnapServicesDir, grp.SliceFileName()))
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	if err == nil {
		// we deleted the slice unit, so we need to daemon-reload
		if err := systemSysd.DaemonReload(); err != nil {
			return err
		}
	}
	return nil
}

// RemoveSnapServices disables and removes service units for the applications
// from the snap which are services. The optional flag indicates whether
// services are removed as part of undoing of first install of a given snap.
func RemoveSnapServices(s *snap.Info, inter Interacter) error {
	if s.Type() == snap.TypeSnapd {
		return fmt.Errorf("internal error: removing explicit services for snapd snap is unexpected")
	}
	systemSysd := systemd.New(systemd.SystemMode, inter)
	userSysd := systemd.New(systemd.GlobalUserMode, inter)
	var removedSystem, removedUser bool
	systemUnits := []string{}
	userUnits := []string{}
	systemUnitFiles := []string{}

	// collect list of system units to disable and remove
	for _, app := range s.Apps {
		if !app.IsService() || !osutil.FileExists(app.ServiceFile()) {
			continue
		}

		switch app.DaemonScope {
		case snap.SystemDaemon:
			removedSystem = true
		case snap.UserDaemon:
			removedUser = true
		}
		serviceName := filepath.Base(app.ServiceFile())

		for _, socket := range app.Sockets {
			path := socket.File()
			socketServiceName := filepath.Base(path)
			logger.Noticef("RemoveSnapServices - socket %s", socketServiceName)
			switch app.DaemonScope {
			case snap.SystemDaemon:
				systemUnits = append(systemUnits, socketServiceName)
			case snap.UserDaemon:
				userUnits = append(userUnits, socketServiceName)
			}
			systemUnitFiles = append(systemUnitFiles, path)
		}

		if app.Timer != nil {
			path := app.Timer.File()

			timerName := filepath.Base(path)
			logger.Noticef("RemoveSnapServices - timer %s", timerName)
			switch app.DaemonScope {
			case snap.SystemDaemon:
				systemUnits = append(systemUnits, timerName)
			case snap.UserDaemon:
				userUnits = append(userUnits, timerName)
			}
			systemUnitFiles = append(systemUnitFiles, path)
		}

		logger.Noticef("RemoveSnapServices - disabling %s", serviceName)
		switch app.DaemonScope {
		case snap.SystemDaemon:
			systemUnits = append(systemUnits, serviceName)
		case snap.UserDaemon:
			userUnits = append(userUnits, serviceName)
		}
		systemUnitFiles = append(systemUnitFiles, app.ServiceFile())
	}

	// disable all collected systemd units
	if err := systemSysd.DisableNoReload(systemUnits); err != nil {
		return err
	}

	// disable all collected user units
	if err := userSysd.DisableNoReload(userUnits); err != nil {
		return err
	}

	// remove unit filenames
	for _, systemUnitFile := range systemUnitFiles {
		if err := os.Remove(systemUnitFile); err != nil && !os.IsNotExist(err) {
			logger.Noticef("Failed to remove socket file %q: %v", systemUnitFile, err)
		}
	}

	// only reload if we actually had services
	if removedSystem {
		if err := systemSysd.DaemonReload(); err != nil {
			return err
		}
	}
	if removedUser {
		if err := userDaemonReload(); err != nil {
			return err
		}
	}

	return nil
}

// RestartServicesOptions carries additional parameters for RestartServices.
type RestartServicesOptions struct {
	// Reload set if we might need to reload the service definitions.
	Reload bool
	// AlsoEnabledNonActive set if we to restart also enabled but not running units
	AlsoEnabledNonActive bool
	ScopeOptions
}

func restartServicesByStatus(svcsSts []*internal.ServiceStatus, explicitServices []string,
	opts *RestartServicesOptions, sysd systemd.Systemd, cli *userServiceClient, tm timings.Measurer) error {
	shouldRestart := func(active, enabled bool, name string) bool {
		// If the unit was explicitly mentioned in the command line, restart it
		// even if it is disabled; otherwise, we only restart units which are
		// currently enabled or running. Reference:
		// https://forum.snapcraft.io/t/command-line-interface-to-manipulate-services/262/47
		if !active && !strutil.ListContains(explicitServices, name) {
			if !opts.AlsoEnabledNonActive {
				logger.Noticef("not restarting inactive unit %s", name)
				return false
			} else if !enabled {
				logger.Noticef("not restarting disabled and inactive unit %s", name)
				return false
			}
		}
		return true
	}

	for _, st := range svcsSts {
		unitName := st.ServiceUnitStatus().Name
		unitActive := st.ServiceUnitStatus().Active
		unitEnabled := st.ServiceUnitStatus().Enabled
		unitScope := snap.SystemDaemon
		if st.IsUserService() {
			unitScope = snap.UserDaemon
		}

		var unitsToRestart []string

		// If the service is activated, then we must also consider its activators.
		// On reload we skip activators and only operate on the active primary
		// unit.
		if len(st.ActivatorUnitStatuses()) != 0 {
			if !opts.Reload {
				for _, act := range st.ActivatorUnitStatuses() {
					// Use the primary name here for shouldRestart, as the caller
					// will never refer directly to the sub-services.
					if shouldRestart(act.Active, act.Enabled, unitName) {
						unitsToRestart = append(unitsToRestart, act.Name)
					}
				}
			}

			// If the primary unit was running then we restart it, for the primary
			// unit we cannot take enabled into account as that is static for activated
			// services.
			if unitActive {
				unitsToRestart = append(unitsToRestart, unitName)
			}
		} else {
			if shouldRestart(unitActive, unitEnabled, unitName) {
				unitsToRestart = append(unitsToRestart, unitName)
			}
		}

		if len(unitsToRestart) == 0 {
			continue
		}

		var err error
		timings.Run(tm, "restart-service", fmt.Sprintf("restart service(s) %s", unitName), func(nested timings.Measurer) {
			err = reloadOrRestartServices(sysd, cli, opts.Reload, unitScope, unitsToRestart)
		})
		if err != nil {
			// there is nothing we can do about failed service
			return err
		}
	}
	return nil
}

// RestartServices restarts or reloads services in `svcs`. If reload flag is set
// then "systemctl reload-or-restart" is attempted. For activated services,
// reload skips activators and only applies to the active primary unit. The
// services mentioned in `explicitServices` should be a subset of the services
// in svcs. For ordinary services, entries in `explicitServices` are always
// restarted regardless of their state. For activated services,
// `explicitServices` and AlsoEnabledNonActive only affect activators; the
// primary unit is still only restarted or reloaded when it is already active.
// The list of `explicitServices` needs to use systemd unit names.
//
// TODO: change explicitServices format to be less unusual, more consistent
// (introduce AppRef?)
func RestartServices(apps []*snap.AppInfo, explicitServices []string,
	opts *RestartServicesOptions, inter Interacter, tm timings.Measurer) error {
	if opts == nil {
		opts = &RestartServicesOptions{}
	}
	sysd := systemd.New(systemd.SystemMode, inter)

	// Get service statuses for each of the apps
	sysSvcs, _, err := internal.QueryServiceStatusMany(apps, sysd, nil)
	if err != nil {
		return err
	}
	usrSvcsMap, err := internal.QueryUserServiceStatusMany(apps)
	if err != nil {
		return err
	}

	// Handle restart of system services if scope was set
	if opts.Scope != ServiceScopeUser {
		if err := restartServicesByStatus(sysSvcs, explicitServices, opts, sysd, nil, tm); err != nil {
			return err
		}
	}

	// Handle restart of the user services if scope was set
	if opts.Scope != ServiceScopeSystem {
		// Get a list of the uids that we are affecting
		uids, err := osutil.UsernamesToUids(opts.Users)
		if err != nil {
			return err
		}

		for uid, stss := range usrSvcsMap {
			// If specific users were specified, i.e self, then make sure we only
			// restart services for that user
			if len(uids) > 0 && uids[uid] == "" {
				continue
			}

			// Create a new client, only targeting that user
			cli, err := newUserServiceClientUids([]int{uid}, inter)
			if err != nil {
				return err
			}

			if err := restartServicesByStatus(stss, explicitServices, opts, sysd, cli, tm); err != nil {
				return err
			}
		}
	}
	return nil
}

// DisabledServices represents an overview of which services in a snap
// are currently disabled, both of system services and user services.
// User services are indexed by the system uid as user services may run
// in one instance per user.
type DisabledServices struct {
	SystemServices []string
	// GlobalUserServices contains user services which are globally disabled.
	GlobalUserServices []string `json:"GlobalUserServices,omitempty"`
	// Deprecated: LegacyPerUserServices is retained only for decoding task data written
	// by older snapd versions. New code must use UserServiceEnablement instead.
	LegacyPerUserServices map[int][]string `json:"UserServices"`
}

// UserServiceEnablement records explicit per-user unit enablement and masks.
// Unit names are used because service activation units can be configured
// independently.
type UserServiceEnablement struct {
	EnabledUnits map[int][]string
	MaskedUnits  map[int][]string
}

func disabledServiceNames(sts []*internal.ServiceStatus) []string {
	// add all disabled services to the list
	var names []string
	for _, st := range sts {
		if !st.IsEnabled() {
			names = append(names, st.Name())
		}
	}

	// sort for easier testing
	sort.Strings(names)
	return names
}

// QueryDisabledServices returns a list of all currently disabled snap services
// in the snap.
func QueryDisabledServices(info *snap.Info, pb progress.Meter) (*DisabledServices, error) {
	sysd := systemd.New(systemd.SystemMode, pb)
	globalUserSysd := systemd.New(systemd.GlobalUserMode, pb)
	ssts, usts, err := internal.QueryServiceStatusMany(info.Services(), sysd, globalUserSysd)
	if err != nil {
		return nil, err
	}

	return &DisabledServices{
		SystemServices:     disabledServiceNames(ssts),
		GlobalUserServices: disabledServiceNames(usts),
	}, nil
}

// QueryUserServiceEnablement queries per-user enablement and masks. Enabled
// state is only authoritative for globally disabled services: preserving
// redundant per-user enablement of globally enabled services would require
// globally disabling them, reloading each user manager, and querying again.
func QueryUserServiceEnablement(info *snap.Info, globallyDisabled []string) (*UserServiceEnablement, error) {
	var units []string
	unitToApp := make(map[string]string)
	for _, app := range info.Services() {
		if app.DaemonScope != snap.UserDaemon {
			continue
		}
		service, activators := internal.SnapServiceUnits(app)
		for _, unit := range append(activators, service) {
			units = append(units, unit)
			unitToApp[unit] = app.Name
		}
	}
	if len(units) == 0 {
		return &UserServiceEnablement{}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout.DefaultTimeout))
	defer cancel()
	cli := client.New()
	if err := cli.ServicesDaemonReload(ctx); err != nil {
		return nil, err
	}
	statuses, err := internal.QueryUserServiceStatusMany(info.Services())
	if err != nil {
		return nil, err
	}

	result := &UserServiceEnablement{}
	for uid, serviceStatuses := range statuses {
		for _, serviceStatus := range serviceStatuses {
			unitStatuses := append(serviceStatus.ActivatorUnitStatuses(), serviceStatus.ServiceUnitStatus())
			for _, status := range unitStatuses {
				// Older running session agents do not report UnitFileState. Their
				// Enabled boolean still preserves explicit enablement for globally
				// disabled services, but cannot distinguish masks from disabled units.
				if status.UnitFileState == "" && status.Enabled && strutil.ListContains(globallyDisabled, unitToApp[status.Name]) {
					if result.EnabledUnits == nil {
						result.EnabledUnits = make(map[int][]string)
					}
					result.EnabledUnits[uid] = append(result.EnabledUnits[uid], status.Name)
					continue
				}
				switch status.UnitFileState {
				case "enabled", "enabled-runtime":
					if strutil.ListContains(globallyDisabled, unitToApp[status.Name]) {
						if result.EnabledUnits == nil {
							result.EnabledUnits = make(map[int][]string)
						}
						result.EnabledUnits[uid] = append(result.EnabledUnits[uid], status.Name)
					}
				case "masked", "masked-runtime":
					if result.MaskedUnits == nil {
						result.MaskedUnits = make(map[int][]string)
					}
					result.MaskedUnits[uid] = append(result.MaskedUnits[uid], status.Name)
				}
			}
		}
	}
	return result, nil
}
