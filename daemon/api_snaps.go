// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2015-2024 Canonical Ltd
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

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/client"
	"github.com/snapcore/snapd/i18n"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/overlord/assertstate"
	"github.com/snapcore/snapd/overlord/auth"
	"github.com/snapcore/snapd/overlord/servicestate"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/overlord/swfeats"
	"github.com/snapcore/snapd/progress"
	"github.com/snapcore/snapd/sandbox"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/channel"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/strutil"
)

const (
	installCmdAction  = "install"
	refreshCmdAction  = "refresh"
	revertCmdAction   = "revert"
	switchCmdAction   = "switch"
	holdCmdAction     = "hold"
	unholdCmdAction   = "unhold"
	snapshotCmdAction = "snapshot"
	removeCmdAction   = "remove"
	enableCmdAction   = "enable"
	disableCmdAction  = "disable"
	reinstallCmdAction = "reinstall"
)

var (
	// see daemon.go:canAccess for details how the access is controlled
	snapCmd = &Command{
		Path: "/v2/snaps/{name}",
		GET:  getSnapInfo,
		POST: postSnap,
		Actions: []string{
			installCmdAction, refreshCmdAction, revertCmdAction,
			switchCmdAction, holdCmdAction, unholdCmdAction,
			removeCmdAction, enableCmdAction, disableCmdAction,
			reinstallCmdAction,
		},
		ReadAccess:  interfaceOpenAccess{Interfaces: []string{"snap-interfaces-requests-control", "snap-refresh-observe", "desktop-launch"}},
		WriteAccess: authenticatedAccess{Polkit: polkitActionManage},
	}

	snapsCmd = &Command{
		Path: "/v2/snaps",
		GET:  getSnapsInfo,
		POST: postSnaps,
		Actions: []string{
			installCmdAction, refreshCmdAction, revertCmdAction,
			switchCmdAction, holdCmdAction, unholdCmdAction,
			snapshotCmdAction, removeCmdAction, enableCmdAction,
			disableCmdAction, reinstallCmdAction,
		},
		ReadAccess:  interfaceOpenAccess{Interfaces: []string{"snap-refresh-observe", "desktop-launch"}},
		WriteAccess: authenticatedAccess{Polkit: polkitActionManage},
	}
)

var (
	installSnapChangeKind  = swfeats.RegisterChangeKind(installCmdAction + "-snap")
	refreshSnapChangeKind  = swfeats.RegisterChangeKind(refreshCmdAction + "-snap")
	switchSnapChangeKind   = swfeats.RegisterChangeKind(switchCmdAction + "-snap")
	holdSnapChangeKind     = swfeats.RegisterChangeKind(holdCmdAction + "-snap")
	unholdSnapChangeKind   = swfeats.RegisterChangeKind(unholdCmdAction + "-snap")
	snapshotSnapChangeKind = swfeats.RegisterChangeKind(snapshotCmdAction + "-snap")
	removeSnapChangeKind   = swfeats.RegisterChangeKind(removeCmdAction + "-snap")
	revertSnapChangeKind   = swfeats.RegisterChangeKind(revertCmdAction + "-snap")
	enableSnapChangeKind   = swfeats.RegisterChangeKind(enableCmdAction + "-snap")
	disableSnapChangeKind  = swfeats.RegisterChangeKind(disableCmdAction + "-snap")
	reinstallSnapChangeKind = swfeats.RegisterChangeKind(reinstallCmdAction + "-snap")
)

func getSnapInfo(c *Command, r *http.Request, user *auth.UserState) Response {
	vars := muxVars(r)
	name := vars["name"]

	st := c.d.overlord.State()
	about, err := localSnapInfo(st, name)
	if err != nil {
		if err == errNoSnap {
			return SnapNotFound(name, err)
		}

		return InternalError("%v", err)
	}

	sd := servicestate.NewStatusDecorator(progress.Null)

	result := injectSnapIconURL(mapLocal(about, sd))

	return SyncResponse(result)
}

func injectSnapIconURL(result *client.Snap) *client.Snap {
	if result.Icon == "" || strings.HasPrefix(result.Icon, "http") {
		return result
	}
	result.Icon = ""

	route := snapIconCmd.d.router.Get(snapIconCmd.Path)
	if route != nil {
		url, err := route.URL("name", result.Name)
		if err == nil {
			result.Icon = url.String()
		}
	}

	return result
}

func changeKind(action string) (string, bool) {
	switch action {
	case installCmdAction:
		return installSnapChangeKind, true
	case refreshCmdAction:
		return refreshSnapChangeKind, true
	case switchCmdAction:
		return switchSnapChangeKind, true
	case holdCmdAction:
		return holdSnapChangeKind, true
	case unholdCmdAction:
		return unholdSnapChangeKind, true
	case snapshotCmdAction:
		return snapshotSnapChangeKind, true
	case removeCmdAction:
		return removeSnapChangeKind, true
	case revertCmdAction:
		return revertSnapChangeKind, true
	case enableCmdAction:
		return enableSnapChangeKind, true
	case disableCmdAction:
		return disableSnapChangeKind, true
	case reinstallCmdAction:
		return reinstallSnapChangeKind, true
	}
	return "", false
}

func postSnap(c *Command, r *http.Request, user *auth.UserState) Response {
	decoder := json.NewDecoder(r.Body)
	var inst snapInstruction
	if err := decoder.Decode(&inst); err != nil {
		return BadRequest("cannot decode request body into snap instruction: %v", err)
	}

	st := c.d.overlord.State()
	st.Lock()
	defer st.Unlock()

	if user != nil {
		inst.userID = user.ID
	}

	vars := muxVars(r)
	inst.Snaps = []naming.InstanceName{naming.InstanceName(vars["name"])}

	if len(inst.CompsRaw) > 0 {
		// must be a string slice for /v2/snaps/<snap>
		if err := inst.setCompsFromRawList(); err != nil {
			return BadRequest("%s", err)
		}
	}

	if err := inst.validate(); err != nil {
		return BadRequest("%s", err)
	}

	impl := inst.dispatch()
	if impl == nil {
		return BadRequest("unknown action %s", inst.Action)
	}

	res, err := impl(r.Context(), &inst, st)
	if err != nil {
		return inst.errToResponse(err)
	}

	changeKind, ok := changeKind(inst.Action)
	if !ok {
		return BadRequest("unknown action %s", inst.Action)
	}

	chg := newChange(st, changeKind, res.Summary, res.Tasksets, instanceNamesToStringsTODORemove(res.Affected))
	if len(res.Tasksets) == 0 {
		chg.SetStatus(state.DoneStatus)
	}

	if inst.SystemRestartImmediate {
		chg.Set("system-restart-immediate", true)
	}

	apiData := map[string]any{}
	if len(res.Affected) > 0 {
		apiData["snap-names"] = res.Affected
	}
	if len(res.AffectedComponents) > 0 {
		apiData["components"] = res.AffectedComponents
	}

	chg.Set("api-data", apiData)

	ensureStateSoon(st)

	return AsyncResponse(nil, chg.ID())
}

type snapRevisionOptions struct {
	Channel  string        `json:"channel"`
	Revision snap.Revision `json:"revision"`

	CohortKey   string `json:"cohort-key"`
	LeaveCohort bool   `json:"leave-cohort"`
}

func (ropt *snapRevisionOptions) validate() error {
	if ropt.CohortKey != "" {
		if ropt.LeaveCohort {
			return fmt.Errorf("cannot specify both cohort-key and leave-cohort")
		}
		if !ropt.Revision.Unset() {
			return fmt.Errorf("cannot specify both cohort-key and revision")
		}
	}

	if ropt.Channel != "" {
		_, err := channel.Parse(ropt.Channel, "-")
		if err != nil {
			return err
		}
	}
	return nil
}

type snapInstruction struct {
	progress.NullMeter

	Action string `json:"action"`
	Amend  bool   `json:"amend"`
	snapRevisionOptions
	CompsRaw                  json.RawMessage                  `json:"components"`
	CompsForSnaps             map[naming.InstanceName][]string `json:"-"`
	DevMode                   bool                             `json:"devmode"`
	JailMode                  bool                             `json:"jailmode"`
	Classic                   bool                             `json:"classic"`
	IgnoreValidation          bool                             `json:"ignore-validation"`
	AllowUnsupportedInstances bool                             `json:"allow-unsupported-instances"`
	IgnoreRunning             bool                             `json:"ignore-running"`
	Unaliased                 bool                             `json:"unaliased"`
	Prefer                    bool                             `json:"prefer"`
	Purge                     bool                             `json:"purge,omitempty"`
	Terminate                 bool                             `json:"terminate"`
	SystemRestartImmediate    bool                             `json:"system-restart-immediate"`
	Transaction               client.TransactionType           `json:"transaction"`
	Snaps                     []naming.InstanceName            `json:"snaps"`
	Users                     []string                         `json:"users"`
	SnapshotOptions           map[string]*snap.SnapshotOptions `json:"snapshot-options"`
	ValidationSets            []string                         `json:"validation-sets"`
	QuotaGroupName            string                           `json:"quota-group"`
	Time                      string                           `json:"time"`
	HoldLevel                 string                           `json:"hold-level"`

	// The fields below should not be unmarshalled into. Do not export them.
	userID int
}

func (inst *snapInstruction) setCompsFromRawList() error {
	compsList := []string{}
	if err := json.Unmarshal(inst.CompsRaw, &compsList); err != nil {
		return err
	}
	inst.CompsForSnaps = make(map[naming.InstanceName][]string, len(compsList))
	inst.CompsForSnaps[inst.Snaps[0]] = compsList
	return nil
}

func (inst *snapInstruction) setCompsFromRawMap() error {
	return json.Unmarshal(inst.CompsRaw, &inst.CompsForSnaps)
}

func (inst *snapInstruction) revnoOpts() *snapstate.RevisionOptions {
	return &snapstate.RevisionOptions{
		Channel:     inst.Channel,
		Revision:    inst.Revision,
		CohortKey:   inst.CohortKey,
		LeaveCohort: inst.LeaveCohort,
	}
}

func (inst *snapInstruction) modeFlags() (snapstate.Flags, error) {
	return modeFlags(inst.DevMode, inst.JailMode, inst.Classic)
}

func (inst *snapInstruction) installFlags() (snapstate.Flags, error) {
	flags, err := inst.modeFlags()
	if err != nil {
		return snapstate.Flags{}, err
	}
	if inst.Unaliased {
		flags.Unaliased = true
	}
	if inst.IgnoreRunning {
		flags.IgnoreRunning = true
	}
	if inst.IgnoreValidation {
		flags.IgnoreValidation = true
	}
	flags.AllowUnsupportedInstances = inst.AllowUnsupportedInstances
	if inst.Prefer {
		flags.Prefer = true
	}
	flags.QuotaGroupName = inst.QuotaGroupName

	return flags, nil
}

func (inst *snapInstruction) holdLevel() snapstate.HoldLevel {
	switch inst.HoldLevel {
	case "auto-refresh":
		return snapstate.HoldAutoRefresh
	case "general":
		return snapstate.HoldGeneral
	default:
		panic("not validated hold level")
	}
}

// cleanSnapshotOptions cleans the snapshot options.
//
// With default marshalling, some permutations of valid JSON definitions of snapshot-options e.g.
//   - `"snapshot-options": { "snap1": {} }`
//   - `"snapshot-options": { "snap1": {exclude: []} }`
//
// results in a pointer to SnapshotOptions object with a nil or zero length exclusion list
// which in turn will be marshalled to JSON as `options: {}` when we rather want it omitted.
// The cleaning step ensures that we only populate map entries for snapshot options that contain
// usable content that we want to be marshalled downstream.
func (inst *snapInstruction) cleanSnapshotOptions() {
	for name, options := range inst.SnapshotOptions {
		if options.Unset() {
			delete(inst.SnapshotOptions, name)
		}
	}
}

func (inst *snapInstruction) validateSnapshotOptions() error {
	if inst.SnapshotOptions == nil {
		return nil
	}
	if inst.Action != "snapshot" {
		return fmt.Errorf("snapshot-options can only be specified for snapshot action")
	}
	for name, options := range inst.SnapshotOptions {
		if !strutil.ListContains(inst.Snaps, naming.InstanceName(name)) {
			return fmt.Errorf("cannot use snapshot-options for snap %q that is not listed in snaps", name)
		}
		if err := options.Validate(); err != nil {
			return fmt.Errorf("invalid snapshot-options for snap %q: %v", name, err)
		}
	}

	return nil
}

func (inst *snapInstruction) validate() error {
	if inst.AllowUnsupportedInstances {
		if inst.Action != installCmdAction && inst.Action != refreshCmdAction {
			return fmt.Errorf("allow-unsupported-instances can only be specified for install or refresh")
		}
		for _, instanceName := range inst.Snaps {
			if instanceName.InstanceKey() == "" {
				return fmt.Errorf("allow-unsupported-instances can only be used with parallel instances")
			}
		}
	}

	if inst.CohortKey != "" {
		if inst.Action != installCmdAction && inst.Action != refreshCmdAction && inst.Action != switchCmdAction {
			return fmt.Errorf("cohort-key can only be specified for install, refresh, or switch")
		}
	}
	if inst.LeaveCohort {
		if inst.Action != refreshCmdAction && inst.Action != switchCmdAction {
			return fmt.Errorf("leave-cohort can only be specified for refresh or switch")
		}
	}
	if inst.Action == installCmdAction {
		for _, snapName := range inst.Snaps {
			// FIXME: alternatively we could simply mutate *inst
			//        and s/ubuntu-core/core/ ?
			if snapName == "ubuntu-core" {
				return fmt.Errorf(`cannot install "ubuntu-core", please use "core" instead`)
			}
		}
	}
	switch inst.Transaction {
	case "":
	case client.TransactionPerSnap, client.TransactionAllSnaps:
		if inst.Action != installCmdAction && inst.Action != refreshCmdAction {
			return fmt.Errorf(`transaction type is unsupported for %q actions`, inst.Action)
		}
	default:
		return fmt.Errorf("invalid value for transaction type: %s", inst.Transaction)
	}
	if inst.QuotaGroupName != "" && inst.Action != installCmdAction {
		return fmt.Errorf("quota-group can only be specified on install")
	}

	if inst.Action == holdCmdAction {
		if inst.Time == "" {
			return errors.New("hold action requires a non-empty time value")
		} else if inst.Time != "forever" {
			if _, err := time.Parse(time.RFC3339, inst.Time); err != nil {
				return fmt.Errorf(`hold action requires time to be "forever" or in RFC3339 format: %v`, err)
			}
		}
		if inst.HoldLevel == "" {
			return errors.New("hold action requires a non-empty hold-level value")
		} else if !(inst.HoldLevel == "auto-refresh" || inst.HoldLevel == "general") {
			return errors.New(`hold action requires hold-level to be either "auto-refresh" or "general"`)
		}
	}

	if inst.Action != holdCmdAction {
		if inst.Time != "" {
			return errors.New(`time can only be specified for the "hold" action`)
		}
		if inst.HoldLevel != "" {
			return errors.New(`hold-level can only be specified for the "hold" action`)
		}
	}

	if inst.Unaliased && inst.Prefer {
		return errUnaliasedPreferConflict
	}
	if inst.Prefer && inst.Action != installCmdAction {
		return fmt.Errorf("the prefer flag can only be specified on install")
	}

	if inst.Terminate && inst.Action != removeCmdAction {
		return fmt.Errorf(`terminate can only be specified for the "remove" action`)
	}
	if inst.Terminate && !inst.Revision.Unset() {
		return fmt.Errorf(`terminate can only be specified when revision is unset`)
	}

	if err := inst.validateSnapshotOptions(); err != nil {
		return err
	}

	if inst.Action == snapshotCmdAction {
		inst.cleanSnapshotOptions()
	}

	if len(inst.CompsRaw) > 0 {
		switch inst.Action {
		case removeCmdAction, installCmdAction, refreshCmdAction:
		default:
			return fmt.Errorf("%q action is not supported for components", inst.Action)
		}
	}

	return inst.snapRevisionOptions.validate()
}

type snapInstructionResult struct {
	Summary            string
	Affected           []naming.InstanceName
	AffectedComponents map[naming.InstanceName][]string
	Tasksets           []*state.TaskSet
	Result             map[string]any
}

var errDevJailModeConflict = errors.New("cannot use devmode and jailmode flags together")
var errClassicDevmodeConflict = errors.New("cannot use classic and devmode flags together")
var errUnaliasedPreferConflict = errors.New("cannot use unaliased and prefer flags together")
var errNoJailMode = errors.New("this system cannot honour the jailmode flag")

func modeFlags(devMode, jailMode, classic bool) (snapstate.Flags, error) {
	flags := snapstate.Flags{}
	devModeOS := sandbox.ForceDevMode()
	switch {
	case jailMode && devModeOS:
		return flags, errNoJailMode
	case jailMode && devMode:
		return flags, errDevJailModeConflict
	case devMode && classic:
		return flags, errClassicDevmodeConflict
	}
	// NOTE: jailmode and classic are allowed together. In that setting,
	// jailmode overrides classic and the app gets regular (non-classic)
	// confinement.
	flags.JailMode = jailMode
	flags.Classic = classic
	flags.DevMode = devMode
	return flags, nil
}

func snapInstall(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if len(inst.Snaps[0]) == 0 {
		return nil, errors.New(i18n.G("cannot install snap with empty name"))
	}

	if inst.CohortKey == "" {
		logger.Noticef("Installing snap %q revision %s", inst.Snaps[0], inst.Revision)
	} else {
		logger.Noticef("Installing snap %q from cohort %q", inst.Snaps[0], strutil.ElliptLeft(inst.CohortKey, 10))
	}

	installedSnaps, installedComponents, tss, err := installationTaskSets(ctx, st, inst)
	if err != nil {
		return nil, err
	}

	return &snapInstructionResult{
		Summary:            installRefreshMessage(inst.Snaps[0], inst),
		Tasksets:           tss,
		Affected:           installedSnaps,
		AffectedComponents: installedComponents,
	}, nil
}

func installRefreshMessage(instanceName naming.InstanceName, inst *snapInstruction) string {
	var b strings.Builder
	if inst.Action == "install" {
		fmt.Fprintf(&b, i18n.G("Install %q snap"), instanceName)
	} else {
		fmt.Fprintf(&b, i18n.G("Refresh %q snap"), instanceName)
	}

	if inst.Channel != "stable" && inst.Channel != "" {
		fmt.Fprintf(&b, i18n.G(" from %q channel"), inst.Channel)
	}
	if inst.CohortKey != "" {
		fmt.Fprintf(&b, i18n.G(" from %q cohort"), strutil.ElliptLeft(inst.CohortKey, 10))
	}

	if comps := inst.CompsForSnaps[instanceName]; len(comps) > 0 {
		if len(comps) > 1 {
			fmt.Fprintf(&b, i18n.G(" with components %s"), strutil.Quoted(comps))
		} else {
			fmt.Fprintf(&b, i18n.G(" with component %s"), strutil.Quoted(comps))
		}
	}

	return b.String()
}

func multiInstallRefreshMessage(snaps []naming.InstanceName, inst *snapInstruction) string {
	if len(snaps) == 1 {
		return installRefreshMessage(snaps[0], inst)
	}

	var b strings.Builder
	if inst.Action == "install" {
		fmt.Fprint(&b, i18n.G("Install snaps"))
	} else {
		fmt.Fprint(&b, i18n.G("Refresh snaps"))
	}

	for i, name := range snaps {
		fmt.Fprintf(&b, " %q", name)

		if comps := inst.CompsForSnaps[name]; len(comps) > 0 {
			b.WriteString(" (")
			if len(comps) > 1 {
				fmt.Fprintf(&b, i18n.G("with components %s"), strutil.Quoted(comps))
			} else {
				fmt.Fprintf(&b, i18n.G("with component %s"), strutil.Quoted(comps))
			}
			b.WriteRune(')')
		}

		if i < len(snaps)-1 {
			b.WriteRune(',')
		}
	}
	return b.String()
}

func snapUpdate(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	// TODO: bail if revision is given (and != current?), *or* behave as with install --revision?
	flags, err := inst.modeFlags()
	if err != nil {
		return nil, err
	}
	if inst.IgnoreValidation {
		flags.IgnoreValidation = true
	}
	if inst.IgnoreRunning {
		flags.IgnoreRunning = true
	}
	flags.AllowUnsupportedInstances = inst.AllowUnsupportedInstances
	if inst.Amend {
		flags.Amend = true
	}

	// we need refreshed snap-declarations to enforce refresh-control as best as we can
	if err = assertstateRefreshSnapAssertions(st, inst.userID, nil); err != nil {
		return nil, err
	}

	// TODO: once we completely move away from the old snapstate API, this
	// backwards compatibility bit should be removed
	if flags.Transaction == "" {
		flags.Transaction = client.TransactionPerSnap
	}

	goal := snapstateStoreUpdateGoal(snapstate.StoreUpdate{
		InstanceName:         inst.Snaps[0],
		RevOpts:              *inst.revnoOpts(),
		AdditionalComponents: inst.CompsForSnaps[inst.Snaps[0]],
	})

	ts, err := snapstateUpdateOne(ctx, st, goal, nil, snapstate.Options{
		Flags:  flags,
		UserID: inst.userID,
	})
	if err != nil {
		return nil, err
	}

	return &snapInstructionResult{
		Summary:            installRefreshMessage(inst.Snaps[0], inst),
		Tasksets:           []*state.TaskSet{ts},
		Affected:           inst.Snaps,
		AffectedComponents: inst.CompsForSnaps,
	}, nil
}

func snapRemove(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if len(inst.CompsForSnaps) > 0 {
		msg, allTaskSets, err := removeSnapComponents(inst, st)
		if err != nil {
			return nil, err
		}
		return &snapInstructionResult{
			Summary:            msg,
			Tasksets:           allTaskSets,
			AffectedComponents: inst.CompsForSnaps,
		}, nil
	} else {
		return removeSnap(inst, st)
	}
}

func removeSnap(inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	flags := &snapstate.RemoveFlags{Purge: inst.Purge, Terminate: inst.Terminate}
	ts, err := snapstateRemove(st, inst.Snaps[0], inst.Revision, flags)
	if err != nil {
		return nil, err
	}

	return &snapInstructionResult{
		Summary:  fmt.Sprintf(i18n.G("Remove %q snap"), inst.Snaps[0]),
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

func removeSnapComponents(inst *snapInstruction, st *state.State) (msg string, allTaskSets []*state.TaskSet, err error) {
	compsMsg := make([]string, 0, len(inst.CompsForSnaps))
	for snap, comps := range inst.CompsForSnaps {
		// We call from here only when we remove components, not the
		// full snap, so we need to refresh the security profiles.
		tss, err := snapstateRemoveComponents(st, snap, comps,
			snapstate.RemoveComponentsOpts{RefreshProfile: true})
		if err != nil {
			return "", nil, err
		}
		allTaskSets = append(allTaskSets, tss...)
		compsMsg = append(compsMsg, fmt.Sprintf(i18n.G("%v for %q snap"), comps, snap))
	}

	msg = fmt.Sprintf(i18n.G("Remove component(s) %s"), strings.Join(compsMsg, ", "))
	return msg, allTaskSets, nil
}

func snapRevert(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	var ts *state.TaskSet

	flags, err := inst.modeFlags()
	if err != nil {
		return nil, err
	}

	if inst.Revision.Unset() {
		ts, err = snapstateRevert(st, inst.Snaps[0], flags, "")
	} else {
		ts, err = snapstateRevertToRevision(st, inst.Snaps[0], inst.Revision, flags, "")
	}
	if err != nil {
		return nil, err
	}

	msg := fmt.Sprintf(i18n.G("Revert %q snap"), inst.Snaps[0])
	return &snapInstructionResult{
		Summary:  msg,
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

func snapEnable(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if !inst.Revision.Unset() {
		return nil, errors.New("enable takes no revision")
	}
	ts, err := snapstate.Enable(st, inst.Snaps[0])
	if err != nil {
		return nil, err
	}

	msg := fmt.Sprintf(i18n.G("Enable %q snap"), inst.Snaps[0])
	return &snapInstructionResult{
		Summary:  msg,
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

func snapDisable(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if !inst.Revision.Unset() {
		return nil, errors.New("disable takes no revision")
	}
	ts, err := snapstate.Disable(st, inst.Snaps[0])
	if err != nil {
		return nil, err
	}

	msg := fmt.Sprintf(i18n.G("Disable %q snap"), inst.Snaps[0])
	return &snapInstructionResult{
		Summary:  msg,
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

func snapSwitch(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if !inst.Revision.Unset() {
		return nil, errors.New("switch takes no revision")
	}
	ts, err := snapstateSwitch(st, inst.Snaps[0], inst.revnoOpts(), nil)
	if err != nil {
		return nil, err
	}

	var msg string
	switch {
	case inst.LeaveCohort && inst.Channel != "":
		msg = fmt.Sprintf(i18n.G("Switch %q snap to channel %q and away from cohort"), inst.Snaps[0], inst.Channel)
	case inst.LeaveCohort:
		msg = fmt.Sprintf(i18n.G("Switch %q snap away from cohort"), inst.Snaps[0])
	case inst.CohortKey == "" && inst.Channel != "":
		msg = fmt.Sprintf(i18n.G("Switch %q snap to channel %q"), inst.Snaps[0], inst.Channel)
	case inst.CohortKey != "" && inst.Channel == "":
		msg = fmt.Sprintf(i18n.G("Switch %q snap to cohort %q"), inst.Snaps[0], strutil.ElliptLeft(inst.CohortKey, 10))
	default:
		msg = fmt.Sprintf(i18n.G("Switch %q snap to channel %q and cohort %q"), inst.Snaps[0], inst.Channel, strutil.ElliptLeft(inst.CohortKey, 10))
	}
	return &snapInstructionResult{
		Summary:  msg,
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

type snapActionFunc func(context.Context, *snapInstruction, *state.State) (*snapInstructionResult, error)

func snapReinstall(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if len(inst.Snaps[0]) == 0 {
		return nil, errors.New(i18n.G("cannot reinstall snap with empty name"))
	}

	opts := &snapstate.ReinstallOptions{
		Channel: inst.Channel,
		Purge:   inst.Purge,
	}

	ts, err := snapstate.Reinstall(st, inst.Snaps[0], opts)
	if err != nil {
		return nil, err
	}

	return &snapInstructionResult{
		Summary:  fmt.Sprintf(i18n.G("Reinstall %q snap"), inst.Snaps[0]),
		Tasksets: []*state.TaskSet{ts},
		Affected: inst.Snaps,
	}, nil
}

var snapInstructionDispTable = map[string]snapActionFunc{
	installCmdAction: snapInstall,
	refreshCmdAction: snapUpdate,
	removeCmdAction:  snapRemove,
	revertCmdAction:  snapRevert,
	enableCmdAction:  snapEnable,
	disableCmdAction: snapDisable,
	switchCmdAction:  snapSwitch,
	holdCmdAction:    snapHoldMany,
	unholdCmdAction:  snapUnholdMany,
	reinstallCmdAction: snapReinstall,
}

func (inst *snapInstruction) dispatch() snapActionFunc {
	if len(inst.Snaps) != 1 {
		logger.Panicf("dispatch only handles single-snap ops; got %d", len(inst.Snaps))
	}
	return snapInstructionDispTable[inst.Action]
}

func (inst *snapInstruction) errToResponse(err error) *apiError {
	if len(inst.Snaps) == 0 {
		return errToResponse(err, nil, BadRequest, "cannot %s: %v", inst.Action)
	}

	return errToResponse(err, instanceNamesToStringsTODORemove(inst.Snaps), BadRequest, "cannot %s %s: %v", inst.Action, strutil.Quoted(inst.Snaps))
}

func postSnaps(c *Command, r *http.Request, user *auth.UserState) Response {
	contentType := r.Header.Get("Content-Type")

	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return BadRequest("cannot parse content type: %v", err)
	}

	if mediaType == "application/json" {
		charset := strings.ToUpper(params["charset"])
		if charset != "" && charset != "UTF-8" {
			return BadRequest("unknown charset in content type: %s", contentType)
		}
		return snapOpMany(c, r, user)
	}

	if !strings.HasPrefix(contentType, "multipart/") {
		return BadRequest("unknown content type: %s", contentType)
	}

	return sideloadOrTrySnap(r.Context(), c, r.Body, params["boundary"], user)
}

func snapOpMany(c *Command, r *http.Request, user *auth.UserState) Response {
	decoder := json.NewDecoder(r.Body)
	var inst snapInstruction
	if err := decoder.Decode(&inst); err != nil {
		return BadRequest("cannot decode request body into snap instruction: %v", err)
	}

	// TODO: inst.Amend, etc?
	if inst.Channel != "" || !inst.Revision.Unset() || inst.DevMode || inst.JailMode || inst.CohortKey != "" || inst.LeaveCohort || inst.Prefer || inst.AllowUnsupportedInstances {
		return BadRequest("unsupported option provided for multi-snap operation")
	}
	if len(inst.CompsRaw) > 0 {
		// must be a map of snaps to components for /v2/snaps
		if err := inst.setCompsFromRawMap(); err != nil {
			return BadRequest("%s", err)
		}
	}

	if err := inst.validate(); err != nil {
		return BadRequest("%v", err)
	}

	st := c.d.overlord.State()
	st.Lock()
	defer st.Unlock()

	if user != nil {
		inst.userID = user.ID
	}

	op := inst.dispatchForMany()
	if op == nil {
		return BadRequest("unsupported multi-snap operation %q", inst.Action)
	}

	res, err := op(r.Context(), &inst, st)
	if err != nil {
		return inst.errToResponse(err)
	}

	changeKind, ok := changeKind(inst.Action)
	if !ok {
		return BadRequest("unknown action %s", inst.Action)
	}

	chg := newChange(st, changeKind, res.Summary, res.Tasksets, instanceNamesToStringsTODORemove(res.Affected))
	if len(res.Tasksets) == 0 {
		chg.SetStatus(state.DoneStatus)
	}

	if inst.SystemRestartImmediate {
		chg.Set("system-restart-immediate", true)
	}

	apiData := map[string]any{}
	if len(res.Affected) > 0 {
		apiData["snap-names"] = res.Affected
	}
	if len(res.AffectedComponents) > 0 {
		apiData["components"] = res.AffectedComponents
	}

	chg.Set("api-data", apiData)

	ensureStateSoon(st)

	return AsyncResponse(res.Result, chg.ID())
}

type snapManyActionFunc func(context.Context, *snapInstruction, *state.State) (*snapInstructionResult, error)

func (inst *snapInstruction) dispatchForMany() (op snapManyActionFunc) {
	switch inst.Action {
	case refreshCmdAction:
		if len(inst.ValidationSets) > 0 {
			op = snapEnforceValidationSets
		} else {
			op = snapUpdateMany
		}
	case installCmdAction:
		op = snapInstallMany
	case removeCmdAction:
		op = snapRemoveMany
	case snapshotCmdAction:
		// see api_snapshots.go
		op = snapshotMany
	case holdCmdAction:
		op = snapHoldMany
	case unholdCmdAction:
		op = snapUnholdMany
	}
	return op
}

func installationTaskSets(ctx context.Context, st *state.State, inst *snapInstruction) ([]naming.InstanceName, map[naming.InstanceName][]string, []*state.TaskSet, error) {
	expectOneSnap := len(inst.Snaps) == 1
	opts := snapstate.Options{
		UserID:        inst.userID,
		ExpectOneSnap: expectOneSnap,
	}

	if expectOneSnap {
		flags, err := inst.installFlags()
		if err != nil {
			return nil, nil, nil, err
		}
		opts.Flags = flags
	} else {
		opts.Flags.Transaction = inst.Transaction
	}

	revOpts := snapstate.RevisionOptions{}
	if expectOneSnap {
		revOpts = *inst.revnoOpts()
	}

	installedSnaps := make([]naming.InstanceName, 0, len(inst.Snaps))
	installedComponents := make(map[naming.InstanceName][]string)
	alreadyInstalledComponents := make(map[string][]string)

	var (
		tss   []*state.TaskSet
		snaps []snapstate.StoreSnap
	)
	for _, name := range inst.Snaps {
		var snapst snapstate.SnapState
		if err := snapstate.Get(st, name, &snapst); err != nil && !errors.Is(err, state.ErrNoState) {
			return nil, nil, nil, err
		}

		comps := inst.CompsForSnaps[name]

		if !snapst.IsInstalled() {
			installedSnaps = append(installedSnaps, name)
			snaps = append(snaps, snapstate.StoreSnap{
				InstanceName: name,
				Components:   comps,
				RevOpts:      revOpts,
			})
			if len(comps) > 0 {
				installedComponents[name] = comps
			}
		} else if len(comps) > 0 {
			info, err := snapst.CurrentInfo()
			if err != nil {
				return nil, nil, nil, err
			}

			var compsToInstall []string
			var alreadyInstalled []string
			for _, comp := range comps {
				if snapst.CurrentComponentSideInfo(naming.NewComponentRef(name.SnapName(), comp)) == nil {
					compsToInstall = append(compsToInstall, comp)
				} else {
					alreadyInstalled = append(alreadyInstalled, comp)
				}
			}

			if len(alreadyInstalled) > 0 {
				alreadyInstalledComponents[name.String()] = alreadyInstalled
			}

			if len(compsToInstall) > 0 {
				installedComponents[name] = compsToInstall
				// TODO: check disk space for the whole install request. each
				// InstallComponents call checks one snap independently, and the
				// later InstallWithGoal check excludes these components. all
				// checks can pass even when the combined size does not fit.
				ts, err := snapstateInstallComponents(ctx, st, compsToInstall, info, nil, opts)
				if err != nil {
					return nil, nil, nil, err
				}

				tss = append(tss, ts...)
			}
		}
	}

	// this means that we're installing a set of components for one snap that is
	// already installed
	if len(snaps) == 0 {
		if len(tss) == 0 {
			return nil, nil, nil, snap.NewAlreadyInstalledError(instanceNamesToStringsTODORemove(inst.Snaps), alreadyInstalledComponents)
		}
		// we don't need to construct the AlreadyInstalledError when at
		// at least one of the snaps/components are not already installed
		// since we want them to get installed. In that case,
		// we will figure out which snaps/components were already installed
		// by comparing the requested and changed snaps/components later.
		return installedSnaps, installedComponents, tss, nil
	}

	_, ts, err := snapstateInstallWithGoal(ctx, st, snapstateStoreInstallGoal(snaps...), opts)
	if err != nil {
		return nil, nil, nil, err
	}

	tss = append(tss, ts...)

	return installedSnaps, installedComponents, tss, nil
}

func snapInstallMany(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	for _, name := range inst.Snaps {
		if len(name) == 0 {
			return nil, errors.New(i18n.G("cannot install snap with empty name"))
		}
	}

	if len(inst.Snaps) == 0 {
		return nil, errors.New(i18n.G("cannot install zero snaps"))
	}

	installedSnaps, installedComponents, tasksets, err := installationTaskSets(ctx, st, inst)
	if err != nil {
		return nil, err
	}

	return &snapInstructionResult{
		Summary:            multiInstallRefreshMessage(inst.Snaps, inst),
		Affected:           installedSnaps,
		AffectedComponents: installedComponents,
		Tasksets:           tasksets,
	}, nil
}

func snapUpdateMany(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	// we need refreshed snap-declarations to enforce refresh-control as best as
	// we can, this also ensures that snap-declarations and their prerequisite
	// assertions are updated regularly; update validation sets assertions only
	// if refreshing all snaps (no snap names explicitly requested).
	opts := &assertstate.RefreshAssertionsOptions{
		IsRefreshOfAllSnaps: len(inst.Snaps) == 0,
	}
	if err := assertstateRefreshSnapAssertions(st, inst.userID, opts); err != nil {
		return nil, err
	}

	updates := make([]snapstate.StoreUpdate, 0, len(inst.Snaps))
	for _, name := range inst.Snaps {
		updates = append(updates, snapstate.StoreUpdate{
			InstanceName:         name,
			AdditionalComponents: inst.CompsForSnaps[name],
		})
	}

	flags := snapstate.Flags{
		IgnoreRunning: inst.IgnoreRunning,
		Transaction:   inst.Transaction,
	}

	// TODO: once we completely move away from the old snapstate API, this
	// backwards compatibility bit should be removed
	if flags.Transaction == "" {
		flags.Transaction = client.TransactionPerSnap
	}

	goal := snapstateStoreUpdateGoal(updates...)
	updated, uts, err := snapstateUpdateWithGoal(ctx, st, goal, nil, snapstate.Options{
		Flags:  flags,
		UserID: inst.userID,
	})
	if err != nil {
		if opts.IsRefreshOfAllSnaps {
			if err := assertstateRestoreValidationSetsTracking(st); err != nil && !errors.Is(err, state.ErrNoState) {
				return nil, err
			}
		}
		return nil, err
	}
	tasksets := uts.Refresh

	var msg string
	switch len(updated) {
	case 0:
		if len(inst.Snaps) != 0 {
			// TRANSLATORS: the %s is a comma-separated list of quoted snap names
			msg = fmt.Sprintf(i18n.G("Refresh snaps %s: no updates"), strutil.Quoted(inst.Snaps))
		} else {
			msg = i18n.G("Refresh all snaps: no updates")
		}
	case 1:
		msg = installRefreshMessage(naming.InstanceName(updated[0]), inst)
	default:
		msg = multiInstallRefreshMessage(stringsToInstanceNamesTODORemove(updated), inst)
	}

	return &snapInstructionResult{
		Summary:  msg,
		Affected: stringsToInstanceNamesTODORemove(updated),
		Tasksets: tasksets,
	}, nil
}

func snapEnforceValidationSets(ctx context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if len(inst.ValidationSets) > 0 && len(inst.Snaps) != 0 {
		return nil, fmt.Errorf("snap names cannot be specified with validation sets to enforce")
	}

	snaps, ignoreValidationSnaps, err := snapstate.InstalledSnaps(st)
	if err != nil {
		return nil, err
	}

	// we need refreshed snap-declarations, this ensures that snap-declarations
	// and their prerequisite assertions are updated regularly; do not update all
	// validation-set assertions (this is implied by passing nil opts) - only
	// those requested via inst.ValidationSets will get updated by
	// assertstateTryEnforceValidationSets below.
	if err := assertstateRefreshSnapAssertions(st, inst.userID, nil); err != nil {
		return nil, err
	}

	var tss []*state.TaskSet
	var affected []string
	err = assertstateTryEnforcedValidationSets(st, inst.ValidationSets, inst.userID, snaps, ignoreValidationSnaps)
	if err != nil {
		vErr, ok := err.(*snapasserts.ValidationSetsValidationError)
		if !ok {
			return nil, err
		}

		tss, affected, err = meetSnapConstraintsForEnforce(ctx, inst, st, vErr)
		if err != nil {
			return nil, err
		}
	}

	summary := fmt.Sprintf("Enforce validation sets %s", strutil.Quoted(inst.ValidationSets))
	if len(affected) != 0 {
		summary = fmt.Sprintf("%s for snaps %s", summary, strutil.Quoted(affected))
	}

	return &snapInstructionResult{
		Summary:  summary,
		Affected: stringsToInstanceNamesTODORemove(affected),
		Tasksets: tss,
	}, nil
}

func meetSnapConstraintsForEnforce(ctx context.Context, inst *snapInstruction, st *state.State, vErr *snapasserts.ValidationSetsValidationError) ([]*state.TaskSet, []string, error) {
	// Save the sequence numbers so we can pin them later when enforcing the sets again
	pinnedSeqs := make(map[string]int, len(inst.ValidationSets))

	trackedSets, err := assertstate.ValidationSets(st)
	if err != nil {
		return nil, nil, err
	}

	// make sure to re-pin the already existing validation sets that were
	// considered when creating this enforcement error
	for key := range vErr.Sets {
		tr, ok := trackedSets[key]

		// new validation sets won't be found in the already tracked sets
		if !ok {
			continue
		}

		// ignore any that are not pinned
		if tr.PinnedAt == 0 {
			continue
		}

		pinnedSeqs[key] = tr.PinnedAt
	}

	// also pin new validation sets that are not yet tracked
	for _, vsStr := range inst.ValidationSets {
		account, name, sequence, err := snapasserts.ParseValidationSet(vsStr)
		if err != nil {
			return nil, nil, err
		}

		if sequence == 0 {
			continue
		}

		pinnedSeqs[fmt.Sprintf("%s/%s", account, name)] = sequence
	}

	return snapstateResolveValSetsEnforcementError(ctx, st, vErr, pinnedSeqs, inst.userID)
}

func snapRemoveMany(_ context.Context, inst *snapInstruction, st *state.State) (*snapInstructionResult, error) {
	if len(inst.Snaps) == 0 && len(inst.CompsForSnaps) == 0 {
		return nil, fmt.Errorf("cannot remove zero snaps")
	}

	var compsTaskSets, snapsTaskSets []*state.TaskSet
	var removedSnaps []naming.InstanceName
	var removedComponents map[naming.InstanceName][]string
	var snapsMsg, compsMsg string
	var err error
	if len(inst.CompsForSnaps) > 0 {
		removedComponents = inst.CompsForSnaps
		for snap := range inst.CompsForSnaps {
			if strutil.ListContains(inst.Snaps, snap) {
				return nil, fmt.Errorf(i18n.G("unexpected request to remove some components and also the full snap (which would remove all components) for %q"), snap)
			}
		}
		compsMsg, compsTaskSets, err = removeSnapComponents(inst, st)
		if err != nil {
			return nil, err
		}
	}
	if len(inst.Snaps) > 0 {
		flags := &snapstate.RemoveFlags{Purge: inst.Purge, Terminate: inst.Terminate}
		removedSnaps, snapsTaskSets, err = snapstateRemoveMany(st, inst.Snaps, flags)
		if err != nil {
			return nil, err
		}
		switch len(inst.Snaps) {
		case 1:
			snapsMsg = fmt.Sprintf(i18n.G("Remove snap %q"), inst.Snaps[0])
		default:
			quoted := strutil.Quoted(inst.Snaps)
			// TRANSLATORS: the %s is a comma-separated list of quoted snap names
			snapsMsg = fmt.Sprintf(i18n.G("Remove snaps %s"), quoted)
		}
	}

	tasksets := make([]*state.TaskSet, 0, len(compsTaskSets)+len(snapsTaskSets))
	tasksets = append(tasksets, compsTaskSets...)
	tasksets = append(tasksets, snapsTaskSets...)
	var msg string
	if snapsMsg == "" {
		msg = compsMsg
	} else if compsMsg == "" {
		msg = snapsMsg
	} else {
		msg = fmt.Sprintf("%s - %s", snapsMsg, compsMsg)
	}
	return &snapInstructionResult{
		Summary:            msg,
		Affected:           removedSnaps,
		AffectedComponents: removedComponents,
		Tasksets:           tasksets,
	}, nil
}

// query many snaps
func getSnapsInfo(c *Command, r *http.Request, user *auth.UserState) Response {
	if shouldSearchStore(r) {
		logger.Noticef("Jumping to \"find\" to better support legacy request %q", r.URL)
		return searchStore(c, r, user)
	}

	query := r.URL.Query()
	var sel snapSelect
	switch query.Get("select") {
	case "":
		sel = snapSelectNone
	case "all":
		sel = snapSelectAll
	case "enabled":
		sel = snapSelectEnabled
	case "refresh-inhibited":
		sel = snapSelectRefreshInhibited
	default:
		return BadRequest("invalid select parameter: %q", sel)
	}
	var wanted map[string]bool
	if ns := query.Get("snaps"); len(ns) > 0 {
		nsl := strutil.CommaSeparatedList(ns)
		wanted = make(map[string]bool, len(nsl))
		for _, name := range nsl {
			wanted[name] = true
		}
	}

	st := c.d.overlord.State()
	found, err := allLocalSnapInfos(st, sel, wanted)
	if err != nil {
		return InternalError("cannot list local snaps! %v", err)
	}

	results := make([]*json.RawMessage, len(found))

	sd := servicestate.NewStatusDecorator(progress.Null)
	for i, x := range found {
		name := x.info.InstanceName()
		rev := x.info.Revision

		data, err := json.Marshal(injectSnapIconURL(mapLocal(x, sd)))
		if err != nil {
			return InternalError("cannot serialize snap %q revision %s: %v", name, rev, err)
		}
		raw := json.RawMessage(data)
		results[i] = &raw
	}

	return &findResponse{
		Results: results,
		Sources: []string{"local"},
	}
}

func shouldSearchStore(r *http.Request) bool {
	// we should jump to the old behaviour iff q is given, or if
	// sources is given and either empty or contains the word
	// 'store'.  Otherwise, local results only.

	query := r.URL.Query()

	if _, ok := query["q"]; ok {
		logger.Debugf("use of obsolete \"q\" parameter: %q", r.URL)
		return true
	}

	if src, ok := query["sources"]; ok {
		logger.Debugf("use of obsolete \"sources\" parameter: %q", r.URL)
		if len(src) == 0 || strings.Contains(src[0], "store") {
			return true
		}
	}

	return false
}

func snapHoldMany(_ context.Context, inst *snapInstruction, st *state.State) (res *snapInstructionResult, err error) {
	var msg string
	var tss []*state.TaskSet
	if len(inst.Snaps) == 0 {
		if inst.holdLevel() == snapstate.HoldGeneral {
			return nil, errors.New("holding general refreshes for all snaps is not supported")
		}
		patchValues := map[string]any{"refresh.hold": inst.Time}
		ts, err := configstateConfigureInstalled(st, naming.Core, patchValues, 0)
		if err != nil {
			return nil, err
		}

		tss = []*state.TaskSet{ts}
		msg = i18n.G("Hold auto-refreshes for all snaps")
	} else {
		holdLevel := inst.holdLevel()
		if err := snapstateHoldRefreshesBySystem(st, holdLevel, inst.Time, inst.Snaps); err != nil {
			return nil, err
		}
		msgFmt := i18n.G("Hold general refreshes for %s")
		if holdLevel == snapstate.HoldAutoRefresh {
			msgFmt = i18n.G("Hold auto-refreshes for %s")
		}
		msg = fmt.Sprintf(msgFmt, strutil.Quoted(inst.Snaps))
	}

	return &snapInstructionResult{
		Summary:  msg,
		Affected: inst.Snaps,
		Tasksets: tss,
	}, nil
}

func snapUnholdMany(_ context.Context, inst *snapInstruction, st *state.State) (res *snapInstructionResult, err error) {
	var msg string
	var tss []*state.TaskSet

	if len(inst.Snaps) == 0 {
		patchValues := map[string]any{"refresh.hold": nil}
		ts, err := configstateConfigureInstalled(st, naming.Core, patchValues, 0)
		if err != nil {
			return nil, err
		}

		tss = []*state.TaskSet{ts}
		msg = i18n.G("Remove auto-refresh hold on all snaps")
	} else {
		if err := snapstateProceedWithRefresh(st, "system", inst.Snaps); err != nil {
			return nil, err
		}

		msg = fmt.Sprintf(i18n.G("Remove refresh hold on %s"), strutil.Quoted(inst.Snaps))
	}

	return &snapInstructionResult{
		Summary:  msg,
		Affected: inst.Snaps,
		Tasksets: tss,
	}, nil
}
