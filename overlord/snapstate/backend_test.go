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
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/boot"
	"github.com/snapcore/snapd/cmd/snaplock"
	"github.com/snapcore/snapd/cmd/snaplock/runinhibit"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/overlord/auth"
	"github.com/snapcore/snapd/overlord/snapstate"
	"github.com/snapcore/snapd/overlord/snapstate/backend"
	"github.com/snapcore/snapd/overlord/state"
	"github.com/snapcore/snapd/progress"
	"github.com/snapcore/snapd/randutil"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/integrity"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/snapfile"
	"github.com/snapcore/snapd/store"
	"github.com/snapcore/snapd/store/storetest"
	"github.com/snapcore/snapd/strutil"
	"github.com/snapcore/snapd/timings"
	"github.com/snapcore/snapd/wrappers"
)

type fakeOp struct {
	op string

	name  string
	path  string
	revno snap.Revision
	sinfo snap.SideInfo
	stype snap.Type

	componentName                   string
	componentPath                   string
	componentRev                    snap.Revision
	componentSideInfo               snap.ComponentSideInfo
	componentSkipAssertionsDownload bool
	componentRemoveOpts             backend.RemoveComponentOpts

	curSnaps []store.CurrentSnap
	action   store.SnapAction

	old string

	aliases   []*backend.Alias
	rmAliases []*backend.Alias

	userID int

	otherInstances         bool
	unlinkFirstInstallUndo bool
	unlinkSkipBinaries     bool

	skipKernelExtraction bool
	integrityDataParams  integrity.IntegrityDataParams

	services                   []string
	removedServices            []string
	disabledServices           []string
	disabledGlobalUserServices []string
	legacyDisabledUserServices map[int][]string
	userServiceEnablement      *wrappers.UserServiceEnablement

	vitalityRank int

	inhibitHint runinhibit.Hint

	requireSnapdTooling bool

	dirOpts  *dirs.SnapDirOptions
	dirs     []string
	origin   string
	undoInfo *backend.UndoInfo

	currentComps []*snap.ComponentSideInfo
	finalComps   []*snap.ComponentSideInfo

	containerName     string
	containerFileName string

	snapLocked bool
	isUndo     bool

	sha3 string
}

type fakeOps []fakeOp

func (ops fakeOps) MustFindOp(c *C, opName string) *fakeOp {
	for _, op := range ops {
		if op.op == opName {
			return &op
		}
	}
	c.Errorf("cannot find operation with op: %q, all ops: %v", opName, ops.Ops())
	c.FailNow()
	return nil
}

func (ops fakeOps) Ops() []string {
	opsOps := make([]string, len(ops))
	for i, op := range ops {
		opsOps[i] = op.op
	}

	return opsOps
}

func (ops fakeOps) Count(op string) int {
	n := 0
	for i := range ops {
		if ops[i].op == op {
			n++
		}
	}
	return n
}

func (ops fakeOps) Filter(op string) fakeOps {
	var filtered fakeOps
	for i := range ops {
		if ops[i].op == op {
			filtered = append(filtered, ops[i])
		}
	}
	return filtered
}

func (ops fakeOps) First(op string) *fakeOp {
	for i := range ops {
		if ops[i].op == op {
			return &ops[i]
		}
	}

	return nil
}

type fakeDownload struct {
	name     string
	macaroon string
	target   string
	opts     *store.DownloadOptions
}

type fakeIconDownload struct {
	name   string
	target string
	url    string
}

type byName []store.CurrentSnap

func (bna byName) Len() int      { return len(bna) }
func (bna byName) Swap(i, j int) { bna[i], bna[j] = bna[j], bna[i] }
func (bna byName) Less(i, j int) bool {
	return bna[i].InstanceName < bna[j].InstanceName
}

type byAction []*store.SnapAction

func (ba byAction) Len() int      { return len(ba) }
func (ba byAction) Swap(i, j int) { ba[i], ba[j] = ba[j], ba[i] }
func (ba byAction) Less(i, j int) bool {
	if ba[i].Action == ba[j].Action {
		if ba[i].Action == "refresh" {
			return ba[i].SnapID < ba[j].SnapID
		} else {
			return ba[i].InstanceName < ba[j].InstanceName
		}
	}
	return ba[i].Action < ba[j].Action
}

type fakeStore struct {
	storetest.Store

	mu sync.Mutex

	// download options are normalized to nil if they match the expected default value
	expectedDefaultDownloadOpts *store.DownloadOptions

	downloads           []fakeDownload
	iconDownloads       []fakeIconDownload
	refreshRevnos       map[string]snap.Revision
	fakeBackend         *fakeSnappyBackend
	fakeCurrentProgress int
	fakeTotalProgress   int
	// snap -> error map for simulating download errors
	downloadError   map[string]error
	state           *state.State
	seenPrivacyKeys map[string]bool

	// snapResourcesFn is called for each snap that gets returned by SnapAction,
	// it should return the resources that the snap should have.
	snapResourcesFn func(*snap.Info) []store.SnapResourceResult

	downloadCallback     func()
	downloadIconCallback func(targetPath string)

	namesToAssertedIDs map[string]string
	idsToNames         map[string]string

	mutateSnapInfo func(*snap.Info) error

	cleanupDownloadArtifactsError map[string]error
}

func (f *fakeStore) registerID(name, id string) {
	f.namesToAssertedIDs[name] = id
	f.idsToNames[id] = name
}

func (f *fakeStore) snapResources(info *snap.Info) []store.SnapResourceResult {
	if f.snapResourcesFn == nil {
		return nil
	}
	return f.snapResourcesFn(info)
}

func (f *fakeStore) pokeStateLock() {
	// the store should be called without the state lock held. Try
	// to acquire it.
	f.state.Lock()
	f.state.Unlock()
}

func (f *fakeStore) SnapInfo(ctx context.Context, spec store.SnapSpec, user *auth.UserState) (*snap.Info, error) {
	f.pokeStateLock()

	_, instanceKey := snap.SplitInstanceName(spec.Name)
	if instanceKey != "" {
		return nil, fmt.Errorf("internal error: unexpected instance name: %q", spec.Name)
	}
	sspec := snapSpec{
		Name: spec.Name,
	}
	info, err := f.snap(sspec)

	userID := 0
	if user != nil {
		userID = user.ID
	}
	f.fakeBackend.appendOp(&fakeOp{op: "storesvc-snap", name: spec.Name, revno: info.Revision, userID: userID})

	return info, err
}

func (f *fakeStore) appendDownload(dl *fakeDownload) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloads = append(f.downloads, *dl)
}

func (f *fakeStore) appendIconDownload(dl *fakeIconDownload) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.iconDownloads = append(f.iconDownloads, *dl)
}

type snapSpec struct {
	Name     string
	Channel  string
	Revision snap.Revision
	Cohort   string
}

func (f *fakeStore) snap(spec snapSpec) (*snap.Info, error) {
	if spec.Revision.Unset() {
		switch {
		case spec.Cohort != "":
			spec.Revision = snap.R(666)
		case spec.Channel == "channel-for-7":
			spec.Revision = snap.R(7)
		default:
			spec.Revision = snap.R(11)
		}
	}

	confinement := snap.StrictConfinement

	typ := snap.TypeApp
	epoch := snap.E("1*")

	snapID := spec.Name + "-id"
	if id, ok := f.namesToAssertedIDs[spec.Name]; ok {
		snapID = id
	}

	switch spec.Name {
	case "core", "core16", "ubuntu-core", "some-core":
		typ = snap.TypeOS
	case "some-base", "other-base", "some-other-base", "yet-another-base", "core18", "core20", "core22", "core24", "bare":
		typ = snap.TypeBase
	case "some-kernel":
		typ = snap.TypeKernel
	case "some-gadget", "brand-gadget":
		typ = snap.TypeGadget
	case "some-snapd":
		typ = snap.TypeSnapd
	case "snapd":
		typ = snap.TypeSnapd
	case "some-snap-now-classic":
		confinement = "classic"
	case "some-epoch-snap":
		epoch = snap.E("42")
	case "firmware-updater":
		snapID = "EI0D1KHjP8XiwMZKqSjuh6W8zvcowUVP"
	case "snapd-desktop-integration":
		snapID = "IrwRHakqtzhFRHJOOPxKVPU0Kk7Erhcu"
	case "prompting-client":
		snapID = "aoc5lfC8aUd2VL8VpvynUJJhGXp5K6Dj"
	case "snap-store":
		snapID = "gjf3IPXoRiipCu9K0kVu52f0H56fIksg"
	}

	if spec.Name == "snap-unknown" {
		return nil, store.ErrSnapNotFound
	}

	info := &snap.Info{
		Architectures: []string{"all"},
		SideInfo: snap.SideInfo{
			RealName: spec.Name,
			Channel:  spec.Channel,
			SnapID:   snapID,
			Revision: spec.Revision,
		},
		Version: spec.Name + "Ver",
		DownloadInfo: snap.DownloadInfo{
			DownloadURL: "https://some-server.com/some/path.snap",
			Size:        5,
		},
		Confinement: confinement,
		SnapType:    typ,
		Epoch:       epoch,
	}
	switch spec.Channel {
	case "channel-no-revision":
		return nil, &store.RevisionNotAvailableError{}
	case "channel-for-devmode":
		info.Confinement = snap.DevModeConfinement
	case "channel-for-classic":
		info.Confinement = snap.ClassicConfinement
	case "channel-for-paid":
		info.Prices = map[string]float64{"USD": 0.77}
		info.SideInfo.Paid = true
	case "channel-for-private":
		info.SideInfo.Private = true
	case "channel-for-layout":
		info.Layout = map[string]*snap.Layout{
			"/usr": {
				Snap:    info,
				Path:    "/usr",
				Symlink: "$SNAP/usr",
			},
		}
	case "channel-for-base/stable":
		info.Base = "some-base"
	case "channel-for-user-daemon":
		info.Apps = map[string]*snap.AppInfo{
			"user-daemon": {
				Snap:        info,
				Name:        "user-daemon",
				Daemon:      "simple",
				DaemonScope: "user",
			},
		}
	case "channel-for-components":
		info.Components = map[string]*snap.Component{
			"standard-component": {
				Type: snap.StandardComponent,
				Name: "standard-component",
			},
			"standard-component-extra": {
				Type: snap.StandardComponent,
				Name: "standard-component",
			},
			"kernel-modules-component": {
				Type: snap.KernelModulesComponent,
				Name: "kernel-modules-component",
			},
		}
	case "channel-for-dbus-activation":
		slot := &snap.SlotInfo{
			Snap:      info,
			Name:      "dbus-slot",
			Interface: "dbus",
			Attrs: map[string]any{
				"bus":  "system",
				"name": "org.example.Foo",
			},
			Apps: make(map[string]*snap.AppInfo),
		}
		info.Apps = map[string]*snap.AppInfo{
			"dbus-daemon": {
				Snap:        info,
				Name:        "dbus-daemon",
				Daemon:      "simple",
				DaemonScope: snap.SystemDaemon,
				ActivatesOn: []*snap.SlotInfo{slot},
				Slots: map[string]*snap.SlotInfo{
					slot.Name: slot,
				},
			},
		}
		slot.Apps["dbus-daemon"] = info.Apps["dbus-daemon"]
	case "channel-for-confdb":
		info.Plugs = map[string]*snap.PlugInfo{
			"my-plug": {
				Snap:      info,
				Interface: "confdb",
				Name:      "my-plug",
				Attrs: map[string]any{
					"account": "my-publisher",
					"view":    "my-reg/my-view",
				},
			},
		}
	case "channel-for-media":
		info.Media = snap.MediaInfos{
			snap.MediaInfo{
				Type:   "icon",
				URL:    "http://example.com/icon.png",
				Width:  100,
				Height: 100,
			},
			snap.MediaInfo{
				Type: "website",
				URL:  "http://example.com",
			},
		}
		info.StoreURL = "https://snapcraft.io/example-snap"
	case "channel-for-desktop-file-ids":
		info.Plugs = map[string]*snap.PlugInfo{
			"desktop": {
				Snap:      info,
				Interface: "desktop",
				Name:      "desktop",
				Attrs: map[string]any{
					"desktop-file-ids": []any{"org.example.Foo"},
				},
			},
		}
	case "channel-with-integrity-data":
		info.IntegrityDataDownloadInfos = []snap.IntegrityDataDownloadInfo{
			{
				IntegrityDataParams: integrity.IntegrityDataParams{
					Version:       1,
					Type:          "dm-verity",
					HashAlg:       "sha256",
					DataBlockSize: 1000,
					HashBlockSize: 1000,
					Salt:          "salt",
					Digest:        "digest1",
				},
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "foo_1_digest1.dmverity",
				},
			},
			{
				IntegrityDataParams: integrity.IntegrityDataParams{
					Version:       1,
					Type:          "dm-verity",
					HashAlg:       "sha512",
					DataBlockSize: 4096,
					HashBlockSize: 4096,
					Salt:          "salt",
					Digest:        "digest2",
				},
				DownloadInfo: snap.DownloadInfo{
					DownloadURL: "foo_1_digest2.dmverity",
				},
			},
		}
	}

	if spec.Name == "provenance-snap" {
		info.SnapProvenance = "prov"
	}

	if f.mutateSnapInfo != nil {
		if err := f.mutateSnapInfo(info); err != nil {
			return nil, err
		}
	}

	return info, nil
}

type refreshCand struct {
	snapID           string
	channel          string
	revision         snap.Revision
	block            []snap.Revision
	ignoreValidation bool
}

func (f *fakeStore) lookupRefresh(cand refreshCand) (*snap.Info, error) {
	var name string

	typ := snap.TypeApp
	epoch := snap.E("1*")
	base := ""

	switch cand.snapID {
	case "":
		panic("store refresh APIs expect snap-ids")
	case "other-snap-id":
		return nil, store.ErrNoUpdateAvailable
	case "fakestore-please-error-on-refresh":
		return nil, fmt.Errorf("failing as requested")
	case "services-snap-id":
		name = "services-snap"
	case "some-snap-id":
		name = "some-snap"
	case "some-other-snap-id":
		name = "some-other-snap"
	case "some-epoch-snap-id":
		name = "some-epoch-snap"
		epoch = snap.E("42")
	case "some-snap-now-classic-id":
		name = "some-snap-now-classic"
	case "some-snap-was-classic-id":
		name = "some-snap-was-classic"
	case "some-snap-with-core18-base":
		name = "some-snap-with-core18-base"
		base = "core18"
	case "core-snap-id":
		name = "core"
		typ = snap.TypeOS
	case "core18-snap-id":
		name = "core18"
		typ = snap.TypeBase
	case "core22-id":
		name = "core22"
		typ = snap.TypeBase
	case "snap-core18-to-core22-id":
		name = "snap-core18-to-core22"
		base = "core22"
	case "snap-for-core24-id":
		name = "snap-for-core24"
	case "snap-with-snapd-control-id":
		name = "snap-with-snapd-control"
	case "producer-id":
		name = "producer"
	case "consumer-id":
		name = "consumer"
	case "some-base-id":
		name = "some-base"
		typ = snap.TypeBase
	case "snap-content-plug-id":
		name = "snap-content-plug"
	case "snap-content-slot-id":
		name = "snap-content-slot"
	case "snapd-snap-id", "snapd-without-version-id":
		name = "snapd"
		typ = snap.TypeSnapd
	case "kernel-id":
		name = "kernel"
		typ = snap.TypeKernel
	case "gadget-core18-id":
		name = "gadget"
		typ = snap.TypeGadget
		base = "core18"
	case "brand-kernel-id":
		name = "brand-kernel"
		typ = snap.TypeKernel
	case "brand-gadget-id":
		name = "brand-gadget"
		typ = snap.TypeGadget
	case "alias-snap-id":
		name = "snap-id"
	case "snap-c-id":
		name = "snap-c"
	case "outdated-consumer-id":
		name = "outdated-consumer"
	case "outdated-producer-id":
		name = "outdated-producer"
	// for validation-sets testing
	case "aaqKhntON3vR7kwEbVPsILm7bUViPDzx":
		name = "some-snap"
	// for validation-sets testing
	case "bgtKhntON3vR7kwEbVPsILm7bUViPDzx":
		name = "some-other-snap"
	case "some-base-snap-id":
		name = "some-base-snap"
		base = "some-base"
	case "provenance-snap-id":
		name = "provenance-snap"
		typ = snap.TypeKernel
	case "app-snap-with-components-id":
		name = "app-snap-with-components"
		typ = snap.TypeApp
	case "kernel-snap-with-components-id":
		name = "kernel-snap-with-components"
		typ = snap.TypeKernel
	default:
		name = f.idsToNames[cand.snapID]
		if name == "" {
			panic(fmt.Sprintf("refresh: unknown snap-id: %s", cand.snapID))
		}
	}

	revno := snap.R(11)
	if r := f.refreshRevnos[cand.snapID]; !r.Unset() {
		revno = r
	}
	confinement := snap.StrictConfinement
	var components map[string]*snap.Component
	switch cand.channel {
	case "channel-for-7/stable":
		revno = snap.R(7)
	case "channel-for-classic/stable":
		confinement = snap.ClassicConfinement
	case "channel-for-devmode/stable":
		confinement = snap.DevModeConfinement
	case "channel-for-components", "channel-for-components-only-component-refresh":
		components = map[string]*snap.Component{
			"standard-component": {
				Type: snap.StandardComponent,
				Name: "standard-component",
			},
			"kernel-modules-component": {
				Type: snap.KernelModulesComponent,
				Name: "kernel-modules-component",
			},
			"standard-component-extra": {
				Type: snap.StandardComponent,
				Name: "standard-component-extra",
			},
			"standard-component-present-in-sequence": {
				Type: snap.StandardComponent,
				Name: "standard-component-present-in-sequence",
			},
		}
	}
	if name == "some-snap-now-classic" {
		confinement = "classic"
	}

	info := &snap.Info{
		SnapType: typ,
		SideInfo: snap.SideInfo{
			RealName: name,
			Channel:  cand.channel,
			SnapID:   cand.snapID,
			Revision: revno,
		},
		Version: name + "Ver",
		DownloadInfo: snap.DownloadInfo{
			DownloadURL: "https://some-server.com/some/path.snap",
			Sha3_384:    "<some-hash>",
		},
		Confinement:   confinement,
		Architectures: []string{"all"},
		Epoch:         epoch,
		Base:          base,
		Components:    components,
	}

	if strings.HasSuffix(cand.snapID, "-without-version-id") {
		info.Version = ""
	}

	if name == "outdated-consumer" {
		info.Plugs = map[string]*snap.PlugInfo{
			"content-plug": {
				Snap:      info,
				Interface: "content",
				Attrs: map[string]any{
					"content":          "some-content",
					"default-provider": "outdated-producer",
				},
			},
		}
	} else if name == "outdated-producer" {
		info.Slots = map[string]*snap.SlotInfo{
			"content-slot": {
				Snap:      info,
				Interface: "content",
				Attrs:     map[string]any{"content": "some-content"},
			},
		}
	} else if name == "provenance-snap" {
		info.SnapProvenance = "prov"
	}

	switch cand.channel {
	case "channel-for-layout/stable":
		info.Layout = map[string]*snap.Layout{
			"/usr": {
				Snap:    info,
				Path:    "/usr",
				Symlink: "$SNAP/usr",
			},
		}
	case "channel-for-base/stable":
		info.Base = "some-base"
	case "channel-for-core22/stable":
		info.Base = "core22"
		info.Revision = snap.R(2)
	case "channel-for-confdb":
		info.Plugs = map[string]*snap.PlugInfo{
			"my-plug": {
				Snap:      info,
				Interface: "confdb",
				Name:      "my-plug",
				Attrs: map[string]any{
					"account": "my-publisher",
					"view":    "my-reg/my-view",
				},
			},
		}
	}

	if f.mutateSnapInfo != nil {
		if err := f.mutateSnapInfo(info); err != nil {
			return nil, err
		}
	}

	var hit snap.Revision
	if cand.revision != revno {
		hit = revno
	}
	for _, blocked := range cand.block {
		if blocked == revno {
			hit = snap.Revision{}
			break
		}
	}

	if !hit.Unset() {
		return info, nil
	}

	// this is a special case for testing the case where we only refresh
	// component revisions
	if cand.channel == "channel-for-components-only-component-refresh" {
		return info, nil
	}

	return nil, store.ErrNoUpdateAvailable
}

func (f *fakeStore) SnapAction(ctx context.Context, currentSnaps []*store.CurrentSnap, actions []*store.SnapAction, assertQuery store.AssertionQuery, user *auth.UserState, opts *store.RefreshOptions) ([]store.SnapActionResult, []store.AssertionResult, error) {
	if ctx == nil {
		panic("context required")
	}
	f.pokeStateLock()
	if assertQuery != nil {
		panic("no assertion query support")
	}

	if len(currentSnaps) == 0 && len(actions) == 0 {
		return nil, nil, &store.SnapActionError{NoResults: true}
	}
	if len(actions) > 7 {
		panic("fake SnapAction unexpectedly called with more than 7 actions")
	}

	curByInstanceName := make(map[string]*store.CurrentSnap, len(currentSnaps))
	curSnaps := make(byName, len(currentSnaps))
	for i, cur := range currentSnaps {
		if cur.InstanceName == "" || cur.SnapID == "" || cur.Revision.Unset() {
			return nil, nil, fmt.Errorf("internal error: incomplete current snap info")
		}
		curByInstanceName[cur.InstanceName.String()] = cur
		curSnaps[i] = *cur
	}
	sort.Sort(curSnaps)

	userID := 0
	if user != nil {
		userID = user.ID
	}
	if len(curSnaps) == 0 {
		curSnaps = nil
	}
	f.fakeBackend.appendOp(&fakeOp{
		op:       "storesvc-snap-action",
		curSnaps: curSnaps,
		userID:   userID,
	})

	if f.seenPrivacyKeys == nil {
		// so that checks don't topple over this being uninitialized
		f.seenPrivacyKeys = make(map[string]bool)
	}
	if opts != nil && opts.PrivacyKey != "" {
		f.seenPrivacyKeys[opts.PrivacyKey] = true
	}

	sorted := make(byAction, len(actions))
	copy(sorted, actions)
	sort.Sort(sorted)

	refreshErrors := make(map[string]error)
	installErrors := make(map[string]error)
	downloadErrors := make(map[string]error)
	var res []store.SnapActionResult
	for _, a := range sorted {
		switch a.Action {
		case "install", "refresh", "download":
		default:
			panic("not supported")
		}

		if a.InstanceName == "" {
			return nil, nil, fmt.Errorf("internal error: action without instance name")
		}

		snapName, instanceKey := snap.SplitInstanceName(a.InstanceName)

		if a.Action == "install" || a.Action == "download" {
			spec := snapSpec{
				Name:     snapName,
				Channel:  a.Channel,
				Revision: a.Revision,
				Cohort:   a.CohortKey,
			}
			info, err := f.snap(spec)
			if err != nil {
				if a.Action == "install" {
					installErrors[a.InstanceName] = err
				} else {
					downloadErrors[a.InstanceName] = err
				}
				continue
			}
			f.fakeBackend.appendOp(&fakeOp{
				op:     "storesvc-snap-action:action",
				action: *a,
				revno:  info.Revision,
				userID: userID,
			})
			info.InstanceKey = instanceKey

			sar := store.SnapActionResult{
				Info: info,
			}
			if opts.IncludeResources {
				sar.Resources = f.snapResources(info)
			}

			// TODO by default fakestore returns a snap info for a snap with integrity data
			// if the "channel-with-integrity-data" is used in tests. This should actually
			// be made configurable to respect a new option in the opts field which the actual
			// store will use and that will indicate whether it should return integrity data
			// information.

			if strings.HasSuffix(snapName, "-with-default-track") && strutil.ListContains([]string{"stable", "candidate", "beta", "edge"}, a.Channel) {
				sar.RedirectChannel = "2.0/" + a.Channel
			}
			res = append(res, sar)
			continue
		}

		// refresh

		cur := curByInstanceName[a.InstanceName]
		if cur == nil {
			return nil, nil, fmt.Errorf("internal error: no matching current snap for %q", a.InstanceName)
		}
		channel := a.Channel
		if channel == "" {
			channel = cur.TrackingChannel
		}
		ignoreValidation := cur.IgnoreValidation
		if a.Flags&store.SnapActionIgnoreValidation != 0 {
			ignoreValidation = true
		} else if a.Flags&store.SnapActionEnforceValidation != 0 {
			ignoreValidation = false
		}
		cand := refreshCand{
			snapID:           a.SnapID,
			channel:          channel,
			revision:         cur.Revision,
			block:            cur.Block,
			ignoreValidation: ignoreValidation,
		}
		info, err := f.lookupRefresh(cand)
		var hit snap.Revision
		if info != nil {
			if !a.Revision.Unset() {
				info.Revision = a.Revision
			}
			hit = info.Revision
		}
		f.fakeBackend.appendOp(&fakeOp{
			op:     "storesvc-snap-action:action",
			action: *a,
			revno:  hit,
			userID: userID,
		})

		if err == store.ErrNoUpdateAvailable {
			refreshErrors[cur.InstanceName.String()] = err
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if !a.Revision.Unset() {
			info.Channel = ""
		}
		info.InstanceKey = instanceKey
		res = append(res, store.SnapActionResult{
			Info:      info,
			Resources: f.snapResources(info),
		})
	}

	if len(refreshErrors)+len(installErrors)+len(downloadErrors) > 0 || len(res) == 0 {
		if len(refreshErrors) == 0 {
			refreshErrors = nil
		}
		if len(installErrors) == 0 {
			installErrors = nil
		}
		if len(downloadErrors) == 0 {
			downloadErrors = nil
		}
		return res, nil, &store.SnapActionError{
			NoResults: len(refreshErrors)+len(installErrors)+len(downloadErrors)+len(res) == 0,
			Refresh:   refreshErrors,
			Install:   installErrors,
			Download:  downloadErrors,
		}
	}

	return res, nil, nil
}

func (f *fakeStore) SuggestedCurrency() string {
	f.pokeStateLock()

	return "XTS"
}

func (f *fakeStore) Download(ctx context.Context, name, targetFn string, snapInfo *snap.DownloadInfo, pb progress.Meter, user *auth.UserState, dlOpts *store.DownloadOptions) error {
	f.pokeStateLock()

	if _, key := snap.SplitInstanceName(name); key != "" {
		return fmt.Errorf("internal error: unsupported download with instance name %q", name)
	}
	if f.downloadCallback != nil {
		f.downloadCallback()
	}

	var macaroon string
	if user != nil {
		macaroon = user.StoreMacaroon
	}
	// only add the options if they differ from the defaults
	dflt := f.expectedDefaultDownloadOpts
	if dflt == nil {
		dflt = &store.DownloadOptions{}
	}
	if dlOpts != nil && *dlOpts == *dflt {
		dlOpts = nil
	}
	f.appendDownload(&fakeDownload{
		macaroon: macaroon,
		name:     name,
		target:   targetFn,
		opts:     dlOpts,
	})
	f.fakeBackend.appendOp(&fakeOp{op: "storesvc-download", name: name})

	if pb != nil {
		pb.SetTotal(float64(f.fakeTotalProgress))
		pb.Set(float64(f.fakeCurrentProgress))
	}

	if e, ok := f.downloadError[name]; ok {
		return e
	}

	return nil
}

func (f *fakeStore) DownloadIcon(ctx context.Context, name string, targetPath string, downloadURL string) error {
	// we don't want to hold state lock while waiting on the icon download
	f.pokeStateLock()

	if f.downloadIconCallback != nil {
		f.downloadIconCallback(targetPath)
	}
	f.appendIconDownload(&fakeIconDownload{
		name:   name,
		target: targetPath,
		url:    downloadURL,
	})
	f.fakeBackend.appendOp(&fakeOp{op: "storesvc-download-icon", name: name})

	return nil
}

func (f *fakeStore) WriteCatalogs(ctx context.Context, _ io.Writer, _ store.SnapAdder) error {
	if ctx == nil {
		panic("context required")
	}
	f.pokeStateLock()

	f.fakeBackend.appendOp(&fakeOp{
		op: "x-commands",
	})

	return nil
}

func (f *fakeStore) Sections(ctx context.Context, _ *auth.UserState) ([]string, error) {
	if ctx == nil {
		panic("context required")
	}
	f.pokeStateLock()

	f.fakeBackend.appendOp(&fakeOp{
		op: "x-sections",
	})

	return nil, nil
}

func (f *fakeStore) CleanDownloadsCache() error {
	return nil
}

func (f *fakeStore) CleanupDownloadArtifacts(targetFn string, dl *snap.DownloadInfo) error {
	f.pokeStateLock()

	cksum := "<not-provided>"
	if dl != nil {
		cksum = dl.Sha3_384
	}

	f.fakeBackend.appendOp(&fakeOp{op: "storesvc-cleanup-download-artifacts",
		sha3: cksum,
		path: targetFn,
	})

	if f.cleanupDownloadArtifactsError != nil {
		return f.cleanupDownloadArtifactsError[cksum]
	}
	return nil
}

type fakeSnappyBackend struct {
	ops fakeOps
	mu  sync.Mutex

	linkSnapWaitCh      chan int
	linkSnapWaitTrigger string
	linkSnapFailTrigger string
	linkSnapMaybeReboot bool
	linkSnapRebootFor   map[string]bool

	copySnapDataFailTrigger string
	emptyContainer          snap.Container

	servicesCurrentlyDisabled           []string
	globalUserServicesCurrentlyDisabled []string
	legacyUserServicesCurrentlyDisabled map[int][]string
	userServiceEnablement               *wrappers.UserServiceEnablement
	queryDisabledServicesError          error
	queryUserServiceEnablementError     error

	lockDir string

	// TODO cleanup triggers above
	maybeInjectErr func(*fakeOp) error

	infos map[string]map[snap.Revision]*snap.Info

	nonSnapctlMounts []string
}

func (f *fakeSnappyBackend) maybeErr(op *fakeOp) error {
	if f.maybeInjectErr == nil {
		return nil
	}

	return f.maybeInjectErr(op)
}

func (f *fakeSnappyBackend) OpenSnapFile(snapFilePath string, si *snap.SideInfo) (*snap.Info, snap.Container, error) {
	op := fakeOp{
		op:   "open-snap-file",
		path: snapFilePath,
	}

	if si != nil {
		op.sinfo = *si
	}

	var info *snap.Info
	if !osutil.IsDirectory(snapFilePath) {
		name := filepath.Base(snapFilePath)
		split := strings.Split(name, "_")
		if len(split) >= 2 {
			// <snap>_<rev>.snap
			// <snap>_<instance-key>_<rev>.snap
			name = split[0]
		}

		info = &snap.Info{SuggestedName: name, Architectures: []string{"all"}}
		if name == "some-snap-now-classic" {
			info.Confinement = "classic"
		}
		if name == "some-epoch-snap" {
			info.Epoch = snap.E("42")
		} else {
			info.Epoch = snap.E("1*")
		}
	} else {
		// for snap try only
		snapf, err := snapfile.Open(snapFilePath)
		if err != nil {
			return nil, nil, err
		}

		info, err = snap.ReadInfoFromSnapFile(snapf, si)
		if err != nil {
			return nil, nil, err
		}
	}

	if info == nil {
		return nil, nil, fmt.Errorf("internal error: no mocked snap for %q", snapFilePath)
	}
	f.appendOp(&op)
	return info, f.emptyContainer, nil
}

// XXX: this is now something that is overridden by tests that need a
//
//	different service setup so it should be configurable and part
//	of the fakeSnappyBackend?
var servicesSnapYaml = `name: services-snap
apps:
  svc1:
    daemon: simple
    before: [svc3]
  svc2:
    daemon: simple
    after: [svc1]
  svc3:
    daemon: simple
    before: [svc2]
`

func (f *fakeSnappyBackend) SetupSnap(snapFilePath string, instanceName naming.InstanceName, si *snap.SideInfo, dev snap.Device, opts *backend.SetupSnapOptions, p progress.Meter) (snap.Type, *backend.InstallRecord, error) {
	p.Notify("setup-snap")
	revno := snap.R(0)
	if si != nil {
		revno = si.Revision
	}
	op := &fakeOp{
		op:    "setup-snap",
		name:  instanceName.String(),
		path:  snapFilePath,
		revno: revno,
	}
	if opts != nil {
		op.skipKernelExtraction = opts.SkipKernelExtraction
		if opts.IntegrityDataParams != nil {
			op.integrityDataParams = *opts.IntegrityDataParams
		}
	}
	f.appendOp(op)
	snapType := snap.TypeApp
	switch si.RealName {
	case "core":
		snapType = snap.TypeOS
	case "gadget":
		snapType = snap.TypeGadget
	}
	if instanceName == "borken-in-setup" {
		return snapType, nil, fmt.Errorf("cannot install snap %q", instanceName)
	}
	if instanceName == "some-snap-no-install-record" {
		return snapType, nil, nil
	}
	return snapType, &backend.InstallRecord{}, nil
}

func (f *fakeSnappyBackend) SetupKernelSnap(instanceName naming.InstanceName, rev snap.Revision, currentComps []*snap.ComponentSideInfo, reason backend.SetupKernelReason, meter progress.Meter) error {
	meter.Notify("prepare-kernel-snap")
	op := &fakeOp{
		op: "prepare-kernel-snap",
	}
	f.appendOp(op)
	if err := f.maybeErr(op); err != nil {
		return err
	}
	return nil
}

func (f *fakeSnappyBackend) RemoveKernelSnapSetup(instanceName naming.InstanceName, rev snap.Revision, meter progress.Meter) error {
	meter.Notify("remove-kernel-snap-setup")
	f.appendOp(&fakeOp{
		op: "remove-kernel-snap-setup",
	})
	return nil
}

func (f *fakeSnappyBackend) SetupComponent(compFilePath string, compPi snap.ContainerPlaceInfo, dev snap.Device, meter progress.Meter) (installRecord *backend.InstallRecord, err error) {
	meter.Notify("setup-component")
	f.appendOp(&fakeOp{
		op:                "setup-component",
		containerName:     compPi.ContainerName(),
		containerFileName: compPi.Filename(),
	})
	if strings.HasSuffix(compPi.ContainerName(), "+broken") {
		return nil, fmt.Errorf("cannot set-up component %q", compPi.ContainerName())
	}
	return &backend.InstallRecord{}, nil
}

func (f *fakeSnappyBackend) SetupKernelModulesComponents(currentComps, finalComps []*snap.ComponentSideInfo, ksnapName string, ksnapRev snap.Revision, meter progress.Meter) error {
	meter.Notify("prepare-kernel-modules-components")
	op := &fakeOp{
		op:           "prepare-kernel-modules-components",
		currentComps: currentComps,
		finalComps:   finalComps,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UndoSetupComponent(cpi snap.ContainerPlaceInfo, installRecord *backend.InstallRecord, dev snap.Device, removeOpts backend.RemoveComponentOpts, meter progress.Meter) error {
	meter.Notify("undo-setup-component")
	f.appendOp(&fakeOp{
		op:                  "undo-setup-component",
		containerName:       cpi.ContainerName(),
		containerFileName:   cpi.Filename(),
		componentRemoveOpts: removeOpts,
	})
	if strings.HasSuffix(cpi.ContainerName(), "+brokenundo") {
		return fmt.Errorf("cannot undo set-up of component %q", cpi.ContainerName())
	}
	return nil
}

func (f *fakeSnappyBackend) RemoveComponentDir(cpi snap.ContainerPlaceInfo) error {
	f.appendOp(&fakeOp{
		op:                "remove-component-dir",
		containerName:     cpi.ContainerName(),
		containerFileName: cpi.Filename(),
	})
	return nil
}

func (f *fakeSnappyBackend) ReadInfo(name naming.InstanceName, si *snap.SideInfo) (*snap.Info, error) {
	if name == "borken" && si.Revision == snap.R(2) {
		return nil, errors.New(`cannot read info for "borken" snap`)
	}
	if name == "borken-undo-setup" && si.Revision == snap.R(2) {
		return nil, errors.New(`cannot read info for "borken-undo-setup" snap`)
	}
	if name == "not-there" && si.Revision == snap.R(2) {
		return nil, &snap.NotFoundError{Snap: name, Revision: si.Revision}
	}
	snapName := name.SnapName().String()
	instanceKey := name.InstanceKey()
	// naive emulation for now, always works
	info := &snap.Info{
		SuggestedName: snapName,
		Version:       snapName + "Ver",
		SideInfo:      *si,
		Architectures: []string{"all"},
		SnapType:      snap.TypeApp,
		Epoch:         snap.E("1*"),
	}
	if strings.Contains(snapName, "alias-snap") {
		// only for the switch below
		snapName = "alias-snap"
	}
	switch snapName {
	case "snap-with-empty-epoch":
		info.Epoch = snap.Epoch{}
	case "some-epoch-snap":
		info.Epoch = snap.E("13")
	case "some-snap-with-base":
		info.Base = "core18"
	case "gadget", "brand-gadget":
		info.SnapType = snap.TypeGadget
	case "core":
		info.SnapType = snap.TypeOS
	case "core16":
		info.SnapType = snap.TypeBase
	case "snapd":
		info.SnapType = snap.TypeSnapd
	case "some-base":
		info.SnapType = snap.TypeBase
	case "app-snap-with-components":
		info.Components = map[string]*snap.Component{
			"standard-component": {
				Type: snap.StandardComponent,
				Name: "standard-component",
			},
			"standard-component-two": {
				Type: snap.StandardComponent,
				Name: "standard-component-two",
			},
		}
	case "kernel-snap-with-components":
		info.Components = map[string]*snap.Component{
			"standard-component": {
				Type: snap.StandardComponent,
				Name: "standard-component",
			},
			"kernel-modules-component": {
				Type: snap.KernelModulesComponent,
				Name: "kernel-modules-component",
			},
		}
		info.SnapType = snap.TypeKernel
	case "services-snap":
		var err error
		// fix services after/before so that there is only one solution
		// to dependency ordering
		info, err = snap.InfoFromSnapYaml([]byte(servicesSnapYaml))
		if err != nil {
			panic(err)
		}
		info.SideInfo = *si
	case "alias-snap":
		var err error
		info, err = snap.InfoFromSnapYaml([]byte(`name: alias-snap
apps:
  cmd1:
  cmd2:
  cmd3:
  cmd4:
  cmd5:
  cmddaemon:
    daemon: simple
`))
		if err != nil {
			panic(err)
		}
		info.SideInfo = *si
	case "snap-core18-to-core22":
		info.Base = "core18"
		if info.Revision.N > 1 {
			info.Base = "core22"
		}
	case "snap-for-core24":
		info.Base = "core24"
	}

	if snapInfos, ok := f.infos[name.String()]; ok {
		if storedInfo, ok := snapInfos[si.Revision]; ok {
			storedInfo.SideInfo = *si
			info = storedInfo
		}
	}

	info.InstanceKey = instanceKey
	return info, nil
}

func (f *fakeSnappyBackend) addSnapApp(name, app string, rev snap.Revision) {
	if f.infos == nil {
		f.infos = make(map[string]map[snap.Revision]*snap.Info)
	}

	snapYaml := fmt.Sprintf(`name: %s
apps:
  %s:
`, name, app)

	info, err := snap.InfoFromSnapYaml([]byte(snapYaml))
	if err != nil {
		panic(err)
	}

	if f.infos[name] == nil {
		f.infos[name] = make(map[snap.Revision]*snap.Info)
	}
	f.infos[name][rev] = info
}

func (f *fakeSnappyBackend) ClearTrashedData(si *snap.Info) {
	f.appendOp(&fakeOp{
		op:    "cleanup-trash",
		name:  si.InstanceName().String(),
		revno: si.Revision,
	})
}

func (f *fakeSnappyBackend) StoreInfo(st *state.State, name naming.InstanceName, channel string, userID int, flags snapstate.Flags) (*snap.Info, error) {
	return f.ReadInfo(name, &snap.SideInfo{
		RealName: name.String(),
	})
}

func (f *fakeSnappyBackend) CopySnapData(newInfo, oldInfo *snap.Info, opts *dirs.SnapDirOptions, p progress.Meter) error {
	p.Notify("copy-data")
	op := &fakeOp{
		op:   "copy-data",
		path: newInfo.MountDir(),
		old:  "<no-old>",
	}

	if oldInfo != nil {
		op.old = oldInfo.MountDir()
	}

	if opts != nil && opts.HiddenSnapDataDir {
		op.dirOpts = opts
	}

	if newInfo.MountDir() == f.copySnapDataFailTrigger {
		op.op = "copy-data.failed"
		f.appendOp(op)
		return errors.New("fail")
	}

	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) SetupSnapSaveData(info *snap.Info, _ snap.Device, meter progress.Meter) error {
	op := &fakeOp{
		op:   "setup-snap-save-data",
		path: info.CommonDataSaveDir(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) MaybeSetNextBoot(
	info *snap.Info, dev snap.Device, isUndo bool) (boot.RebootInfo, error) {

	op := &fakeOp{
		op:     "maybe-set-next-boot",
		isUndo: isUndo,
	}
	f.appendOp(op)

	reboot := false
	if f.linkSnapMaybeReboot {
		reboot = info.Type() == snap.TypeKernel || info.InstanceName().String() == dev.Base() ||
			(f.linkSnapRebootFor != nil && f.linkSnapRebootFor[info.InstanceName().String()])
	}

	return boot.RebootInfo{RebootRequired: reboot}, nil
}

func (f *fakeSnappyBackend) LinkSnap(info *snap.Info, dev snap.Device, linkCtx backend.LinkContext, tm timings.Measurer) (err error) {
	if info.MountDir() == f.linkSnapWaitTrigger {
		f.linkSnapWaitCh <- 1
		<-f.linkSnapWaitCh
	}

	vitalityRank := 0
	if linkCtx.ServiceOptions != nil {
		vitalityRank = linkCtx.ServiceOptions.VitalityRank
	}

	op := &fakeOp{
		op:   "link-snap",
		path: info.MountDir(),

		vitalityRank:        vitalityRank,
		requireSnapdTooling: linkCtx.RequireMountedSnapdSnap,

		otherInstances: linkCtx.HasOtherInstances,
	}

	if info.MountDir() == f.linkSnapFailTrigger {
		op.op = "link-snap.failed"
		f.appendOp(op)
		return errors.New("fail")
	}

	f.appendOp(op)

	return nil
}

func (f *fakeSnappyBackend) LinkComponent(cpi snap.ContainerPlaceInfo, snapRev snap.Revision) error {
	op := &fakeOp{
		op:   "link-component",
		path: cpi.MountDir(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func svcSnapMountDir(svcs []*snap.AppInfo) string {
	if len(svcs) == 0 {
		return "<no services>"
	}
	if svcs[0].Snap == nil {
		return "<snapless service>"
	}
	return svcs[0].Snap.MountDir()
}

func cloneUserServices(services map[int][]string) map[int][]string {
	if services == nil {
		return nil
	}
	cloned := make(map[int][]string, len(services))
	for uid, units := range services {
		cloned[uid] = append([]string(nil), units...)
	}
	return cloned
}

func cloneUserServiceEnablement(enablement *wrappers.UserServiceEnablement) *wrappers.UserServiceEnablement {
	if enablement == nil {
		return nil
	}
	return &wrappers.UserServiceEnablement{
		EnabledUnits: cloneUserServices(enablement.EnabledUnits),
		MaskedUnits:  cloneUserServices(enablement.MaskedUnits),
	}
}

func (f *fakeSnappyBackend) StartServices(svcs []*snap.AppInfo, disabledSvcs *wrappers.DisabledServices, userServiceEnablement *wrappers.UserServiceEnablement, meter progress.Meter, tm timings.Measurer) error {
	startupOrdered, err := snap.SortServices(svcs)
	if err != nil {
		return err
	}
	services := make([]string, 0, len(startupOrdered))
	for _, svc := range startupOrdered {
		services = append(services, svc.Name)
	}
	op := fakeOp{
		op:       "start-snap-services",
		path:     svcSnapMountDir(startupOrdered),
		services: services,
	}
	// only add the services to the op if there's something to add
	if disabledSvcs != nil {
		if len(disabledSvcs.SystemServices) != 0 {
			op.disabledServices = disabledSvcs.SystemServices
		}
		if len(disabledSvcs.LegacyPerUserServices) != 0 {
			op.legacyDisabledUserServices = disabledSvcs.LegacyPerUserServices
		}
		if len(disabledSvcs.GlobalUserServices) != 0 {
			op.disabledGlobalUserServices = disabledSvcs.GlobalUserServices
		}
	}
	if userServiceEnablement != nil && (len(userServiceEnablement.EnabledUnits) != 0 || len(userServiceEnablement.MaskedUnits) != 0) {
		op.userServiceEnablement = cloneUserServiceEnablement(userServiceEnablement)
	}
	f.appendOp(&op)
	return f.maybeErr(&op)
}

func (f *fakeSnappyBackend) StopServices(svcs []*snap.AppInfo, rmSvcs map[string]*snap.AppInfo, disabledSvcs *wrappers.DisabledServices, userServiceEnablement *wrappers.UserServiceEnablement, reason snap.ServiceStopReason, undoer backend.Undoer, meter progress.Meter, tm timings.Measurer) error {
	meter.Notify("stop-services")

	var svcNames []string
	if len(svcs) != 0 {
		svcNames = make([]string, 0, len(svcs))
		for _, svc := range svcs {
			svcNames = append(svcNames, svc.Name)
		}
		sort.Strings(svcNames)

	}

	var rmSvcNames []string
	if len(rmSvcs) != 0 {
		rmSvcNames = make([]string, 0, len(rmSvcs))
		for _, svc := range rmSvcs {
			rmSvcNames = append(rmSvcNames, svc.Name)
		}
		sort.Strings(rmSvcNames)
	}

	undoer.AddUndo(func() error {
		return f.StartServices(svcs, disabledSvcs, userServiceEnablement, meter, tm)
	})

	op := &fakeOp{
		op:              fmt.Sprintf("stop-snap-services:%s", reason),
		path:            svcSnapMountDir(svcs),
		services:        svcNames,
		removedServices: rmSvcNames,
	}
	if disabledSvcs != nil && (len(disabledSvcs.GlobalUserServices) != 0 || len(disabledSvcs.LegacyPerUserServices) != 0 || userServiceEnablement != nil && (len(userServiceEnablement.EnabledUnits) != 0 || len(userServiceEnablement.MaskedUnits) != 0)) {
		op.disabledServices = append([]string(nil), disabledSvcs.SystemServices...)
		op.disabledGlobalUserServices = append([]string(nil), disabledSvcs.GlobalUserServices...)
		op.legacyDisabledUserServices = cloneUserServices(disabledSvcs.LegacyPerUserServices)
		op.userServiceEnablement = cloneUserServiceEnablement(userServiceEnablement)
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) KillSnapApps(instanceName naming.InstanceName, reason snap.AppKillReason, tm timings.Measurer) error {
	testLock, err := snaplock.OpenLock(instanceName.String())
	if err != nil {
		return err
	}
	defer testLock.Close()

	op := &fakeOp{
		op:   fmt.Sprintf("kill-snap-apps:%s", reason),
		name: instanceName.String(),
		// Check if snap lock is held when terminating pids
		snapLocked: testLock.TryLock() == osutil.ErrAlreadyLocked,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) QueryDisabledServices(info *snap.Info, meter progress.Meter) (*wrappers.DisabledServices, error) {
	systemDisabled := make(map[string]bool)
	for _, svc := range f.servicesCurrentlyDisabled {
		systemDisabled[svc] = true
	}
	globalUserDisabled := make(map[string]bool)
	for _, svc := range f.globalUserServicesCurrentlyDisabled {
		globalUserDisabled[svc] = true
	}
	legacyUserDisabled := make(map[int]map[string]bool)
	for uid, svcs := range f.legacyUserServicesCurrentlyDisabled {
		umi := make(map[string]bool)
		for _, svc := range svcs {
			umi[svc] = true
		}
		legacyUserDisabled[uid] = umi
	}

	var systemServices, globalUserServices []string
	legacyPerUserServices := make(map[int][]string)
	for _, svc := range info.Services() {
		switch svc.DaemonScope {
		case snap.UserDaemon:
			if globalUserDisabled[svc.Name] {
				globalUserServices = append(globalUserServices, svc.Name)
			}
			for uid, umi := range legacyUserDisabled {
				if umi[svc.Name] {
					legacyPerUserServices[uid] = append(legacyPerUserServices[uid], svc.Name)
				}
			}
		default:
			if systemDisabled[svc.Name] {
				systemServices = append(systemServices, svc.Name)
			}
		}
	}

	op := &fakeOp{
		op:                         "current-snap-service-states",
		disabledServices:           f.servicesCurrentlyDisabled,
		disabledGlobalUserServices: f.globalUserServicesCurrentlyDisabled,
		legacyDisabledUserServices: f.legacyUserServicesCurrentlyDisabled,
	}
	f.appendOp(op)

	return &wrappers.DisabledServices{
		SystemServices:        systemServices,
		GlobalUserServices:    globalUserServices,
		LegacyPerUserServices: legacyPerUserServices,
	}, f.queryDisabledServicesError
}

func (f *fakeSnappyBackend) QueryUserServiceEnablement(info *snap.Info, globallyDisabled []string) (*wrappers.UserServiceEnablement, error) {
	enablement := cloneUserServiceEnablement(f.userServiceEnablement)
	if enablement == nil {
		enablement = &wrappers.UserServiceEnablement{}
	}
	if f.userServiceEnablement != nil || f.queryUserServiceEnablementError != nil {
		f.appendOp(&fakeOp{
			op:                         "current-user-service-enablement",
			disabledGlobalUserServices: append([]string(nil), globallyDisabled...),
			userServiceEnablement:      cloneUserServiceEnablement(enablement),
		})
	}
	return enablement, f.queryUserServiceEnablementError
}

func (f *fakeSnappyBackend) UndoSetupSnap(s snap.PlaceInfo, typ snap.Type, installRecord *backend.InstallRecord, dev snap.Device, p progress.Meter) error {
	p.Notify("setup-snap")
	op := &fakeOp{
		op:    "undo-setup-snap",
		name:  s.InstanceName().String(),
		path:  s.MountDir(),
		stype: typ,
	}
	f.appendOp(op)
	if s.InstanceName() == "borken-undo-setup" {
		return errors.New(`cannot undo setup of "borken-undo-setup" snap`)
	}
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UndoCopySnapData(newInfo *snap.Info, oldInfo *snap.Info, opts *dirs.SnapDirOptions, p progress.Meter) error {
	p.Notify("undo-copy-data")
	old := "<no-old>"
	if oldInfo != nil {
		old = oldInfo.MountDir()
	}
	op := &fakeOp{
		op:   "undo-copy-snap-data",
		path: newInfo.MountDir(),
		old:  old,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UndoSetupSnapSaveData(newInfo, oldInfo *snap.Info, _ snap.Device, meter progress.Meter) error {
	old := "<no-old>"
	if oldInfo != nil {
		old = oldInfo.CommonDataSaveDir()
	}
	op := &fakeOp{
		op:   "undo-setup-snap-save-data",
		path: newInfo.CommonDataSaveDir(),
		old:  old,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UnlinkSnap(info *snap.Info, linkCtx backend.LinkContext, meter progress.Meter) error {
	meter.Notify("unlink")
	op := &fakeOp{
		op:   "unlink-snap",
		path: info.MountDir(),

		unlinkFirstInstallUndo: linkCtx.FirstInstall,
		unlinkSkipBinaries:     linkCtx.SkipBinaries,
		otherInstances:         linkCtx.HasOtherInstances,
		inhibitHint:            linkCtx.RunInhibitHint,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UnlinkComponent(cpi snap.ContainerPlaceInfo, snapRev snap.Revision) error {
	op := &fakeOp{
		op:   "unlink-component",
		path: cpi.MountDir(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapFiles(s snap.PlaceInfo, typ snap.Type, installRecord *backend.InstallRecord, dev snap.Device, meter progress.Meter) error {
	meter.Notify("remove-snap-files")
	op := &fakeOp{
		op:    "remove-snap-files",
		path:  s.MountDir(),
		stype: typ,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapData(info *snap.Info, opts *dirs.SnapDirOptions) error {
	op := &fakeOp{
		op:   "remove-snap-data",
		path: info.MountDir(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapCommonData(info *snap.Info, opts *dirs.SnapDirOptions) error {
	op := &fakeOp{
		op:   "remove-snap-common-data",
		path: info.MountDir(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapSaveData(info *snap.Info, _ snap.Device) error {
	op := &fakeOp{
		op:   "remove-snap-save-data",
		path: snap.CommonDataSaveDir(info.InstanceName().String()),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapDataDir(info *snap.Info, otherInstances bool, opts *dirs.SnapDirOptions) error {
	op := &fakeOp{
		op:             "remove-snap-data-dir",
		name:           info.InstanceName().String(),
		path:           snap.BaseDataDir(info.InstanceName().String()),
		otherInstances: otherInstances,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) ListNonSnapctlMountsInSnapRevDataDirs(info *snap.Info, opts *dirs.SnapDirOptions) ([]string, error) {
	op := &fakeOp{
		op:    "list-non-snapctl-mounts-rev",
		name:  info.InstanceName().String(),
		revno: info.Revision,
	}
	f.appendOp(op)
	return f.nonSnapctlMounts, f.maybeErr(op)
}

func (f *fakeSnappyBackend) ListNonSnapctlMountsInSnapAllDataDirs(info *snap.Info, opts *dirs.SnapDirOptions) ([]string, error) {
	op := &fakeOp{
		op:    "list-non-snapctl-mounts-all",
		name:  info.InstanceName().String(),
		revno: info.Revision,
	}
	f.appendOp(op)
	return f.nonSnapctlMounts, f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveContainerMountUnits(s snap.ContainerPlaceInfo, meter progress.Meter, origin string, baseDirs []string) error {
	op := &fakeOp{
		op:     "remove-snap-mount-units",
		name:   s.ContainerName(),
		origin: origin,
		dirs:   baseDirs,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapDir(s snap.PlaceInfo, otherInstances bool) error {
	op := &fakeOp{
		op:             "remove-snap-dir",
		name:           s.InstanceName().String(),
		path:           snap.BaseDir(s.InstanceName().String()),
		otherInstances: otherInstances,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) DiscardSnapNamespace(instanceName naming.InstanceName) error {
	op := &fakeOp{
		op:   "discard-namespace",
		name: instanceName.String(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) DiscardLockedSnapNamespace(instanceName naming.InstanceName) error {
	op := &fakeOp{
		op:   "discard-namespace-locked",
		name: instanceName.String(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveAllSnapAppArmorProfiles() error {
	op := &fakeOp{
		op: "remove-apparmor-profiles",
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapInhibitLock(instanceName naming.InstanceName, stateUnlocker runinhibit.Unlocker) error {
	op := &fakeOp{
		op:   "remove-inhibit-lock",
		name: instanceName.String(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) Candidate(sideInfo *snap.SideInfo) {
	var sinfo snap.SideInfo
	if sideInfo != nil {
		sinfo = *sideInfo
	}
	f.appendOp(&fakeOp{
		op:    "candidate",
		sinfo: sinfo,
	})
}

func (f *fakeSnappyBackend) CurrentInfo(curInfo *snap.Info) {
	old := "<no-current>"
	if curInfo != nil {
		old = curInfo.MountDir()
	}
	f.appendOp(&fakeOp{
		op:  "current",
		old: old,
	})
}

func (f *fakeSnappyBackend) ForeignTask(kind string, status state.Status, snapsup *snapstate.SnapSetup, compsup *snapstate.ComponentSetup) error {
	op := &fakeOp{
		op:    kind + ":" + status.String(),
		name:  snapsup.InstanceName().String(),
		revno: snapsup.Revision(),
	}

	if compsup != nil {
		op.componentName = compsup.ComponentName()
		op.componentPath = compsup.CompPath
		op.componentRev = compsup.Revision()
		op.componentSideInfo = *compsup.CompSideInfo
		op.componentSkipAssertionsDownload = compsup.SkipAssertionsDownload
	}

	f.appendOp(op)
	return f.maybeErr(op)
}

type byAlias []*backend.Alias

func (ba byAlias) Len() int      { return len(ba) }
func (ba byAlias) Swap(i, j int) { ba[i], ba[j] = ba[j], ba[i] }
func (ba byAlias) Less(i, j int) bool {
	return ba[i].Name < ba[j].Name
}

func (f *fakeSnappyBackend) UpdateAliases(add []*backend.Alias, remove []*backend.Alias) error {
	if len(add) != 0 {
		add = append([]*backend.Alias(nil), add...)
		sort.Sort(byAlias(add))
	}
	if len(remove) != 0 {
		remove = append([]*backend.Alias(nil), remove...)
		sort.Sort(byAlias(remove))
	}
	op := &fakeOp{
		op:        "update-aliases",
		aliases:   add,
		rmAliases: remove,
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RemoveSnapAliases(instanceName naming.InstanceName) error {
	op := &fakeOp{
		op:   "remove-snap-aliases",
		name: instanceName.String(),
	}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) RunInhibitSnapForUnlink(info *snap.Info, hint runinhibit.Hint, stateUnlocker runinhibit.Unlocker, decision func() error) (lock *osutil.FileLock, err error) {
	// The concern separation between callers of RunInhibitSnapForUnlink() and
	// the backend isn't great; the fake implementation has to follow what the
	// real backend implementation does to keep the snapstate tests realistic.

	f.appendOp(&fakeOp{
		op:          "run-inhibit-snap-for-unlink",
		name:        info.InstanceName().String(),
		inhibitHint: hint,
	})
	// XXX: returning a real lock is somewhat annoying
	lock, err = snaplock.OpenLock(info.InstanceName().String())
	if err != nil {
		return nil, err
	}
	lock.Lock()

	lockToClose := lock
	defer func() {
		if err != nil {
			lockToClose.Close()
		}
	}()

	if err := decision(); err != nil {
		return nil, err
	}

	inhibitInfo := runinhibit.InhibitInfo{Previous: info.SnapRevision()}
	if err := runinhibit.LockWithHint(info.InstanceName(), hint, inhibitInfo, stateUnlocker); err != nil {
		return nil, err
	}

	return lock, err
}

func (f *fakeSnappyBackend) HideSnapData(instanceName naming.InstanceName) error {
	op := &fakeOp{op: "hide-snap-data", name: instanceName.String()}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) UndoHideSnapData(instanceName naming.InstanceName) error {
	op := &fakeOp{op: "undo-hide-snap-data", name: instanceName.String()}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) InitExposedSnapHome(instanceName naming.InstanceName, rev snap.Revision, opts *dirs.SnapDirOptions) (*backend.UndoInfo, error) {
	op := &fakeOp{op: "init-exposed-snap-home", name: instanceName.String(), revno: rev}
	f.appendOp(op)
	if err := f.maybeErr(op); err != nil {
		return nil, err
	}

	return &backend.UndoInfo{Created: []string{randutil.RandomString(10)}}, nil
}

func (f *fakeSnappyBackend) UndoInitExposedSnapHome(instanceName naming.InstanceName, undoInfo *backend.UndoInfo) error {
	op := &fakeOp{op: "undo-init-exposed-snap-home", name: instanceName.String(), undoInfo: undoInfo}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) InitXDGDirs(info *snap.Info) error {
	op := &fakeOp{op: "init-xdg-dirs", name: info.InstanceName().String()}
	f.appendOp(op)
	return f.maybeErr(op)
}

func (f *fakeSnappyBackend) appendOp(op *fakeOp) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ops = append(f.ops, *op)
}
