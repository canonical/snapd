// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) Canonical Ltd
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

package builtin

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/compatibility"
	"github.com/snapcore/snapd/interfaces/configfiles"
	"github.com/snapcore/snapd/interfaces/ldconfig"
	"github.com/snapcore/snapd/interfaces/symlinks"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/release"
	"github.com/snapcore/snapd/snap"
)

const cudaDriverLibsSummary = `allows exposing CUDA driver libraries to the system`

// Plugs only supported for the system on classic for the moment (note this is
// checked on "system" snap installation even though this is an implicit plug
// in that case) - in the future we will allow snaps having this as plug and
// this declaration will have to change.
const cudaDriverLibsBaseDeclarationPlugs = `
  cuda-driver-libs:
    allow-installation:
      plug-snap-type:
        - core
    allow-connection:
      slots-per-plug: *
    deny-auto-connection: true
`

// Installation only allowed if permitted by the snap declaration (for asserted snaps)
const cudaDriverLibsBaseDeclarationSlots = `
  cuda-driver-libs:
    allow-installation: false
    deny-auto-connection: true
`

// cudaDriverLibsInterface allows exposing CUDA driver libraries to the system or snaps.
type cudaDriverLibsInterface struct {
	commonInterface
}

func (iface *cudaDriverLibsInterface) BeforePrepareSlot(slot *snap.SlotInfo) error {
	var compatField string
	if err := slot.Attr("compatibility", &compatField); err != nil {
		return err
	}
	// Validate format of compatibility field - we don't actually need to do
	// anything else with it until we start to support regular snaps.
	if err := compatibility.IsValidExpression(compatField,
		&compatibility.CompatSpec{Dimensions: []compatibility.CompatDimension{
			{Tag: "cuda", Values: []compatibility.CompatRange{{Min: 0, Max: math.MaxUint}}},
			{Tag: "ubuntu", Values: []compatibility.CompatRange{{Min: 2404, Max: math.MaxUint}}},
		}}); err != nil {
		return err
	}
	if err := validateSourceDirs(slot, sourceDirAttr{attrName: "library-source", isOptional: false}); err != nil {
		return err
	}
	_, err := cudaToolSources(slot, slot.Snap)
	return err
}

// Use the same components as library-source. The slot cannot choose host
// command names or redirect the tools independently of the libraries.
func cudaToolSources(slot interfaces.Attrer, info *snap.Info) ([]string, error) {
	var enabled bool
	if err := slot.Attr("expose-nvidia-tools", &enabled); err != nil && !errors.Is(err, snap.AttributeNotFoundError{}) {
		return nil, err
	}
	if !enabled {
		return nil, nil
	}
	if info.Type() != snap.TypeKernel {
		return nil, fmt.Errorf("expose-nvidia-tools requires a kernel snap")
	}
	var libs []string
	if err := slot.Attr("library-source", &libs); err != nil {
		return nil, err
	}
	if len(libs) == 0 {
		return nil, fmt.Errorf("expose-nvidia-tools requires a non-empty library-source")
	}
	var sources []string
	for _, lib := range libs {
		name, _, isComponent, err := parseComponentPath(lib)
		if err != nil {
			return nil, err
		}
		comp := info.Components[name]
		if !isComponent || comp == nil || comp.Type != snap.StandardComponent {
			return nil, fmt.Errorf("expose-nvidia-tools requires standard component library sources, got %q", lib)
		}
		sources = append(sources, componentPrefix+name+")/usr/bin")
	}
	return sources, nil
}

var _ = interfaces.SymlinksUser(&cudaDriverLibsInterface{})
var _ = symlinks.ConnectedPlugCallback(&cudaDriverLibsInterface{})

func cudaToolDir() string {
	return filepath.Join(dirs.SnapExportDirUnder(dirs.GlobalRootDir), "cuda-bin")
}

func (iface *cudaDriverLibsInterface) TrackedDirectories() []string {
	return []string{cudaToolDir()}
}

func (iface *cudaDriverLibsInterface) SymlinksConnectedPlug(spec *symlinks.Specification, plug *interfaces.ConnectedPlug, slot *interfaces.ConnectedSlot) error {
	if !release.OnClassic {
		return nil
	}
	sources, err := cudaToolSources(slot, slot.Snap())
	if err != nil {
		return err
	}
	installed := slot.AppSet().ExpandSliceSnapVariablesInRootfs(sources)
	if len(installed) == 0 {
		return nil
	}
	bin := installed[0]
	// A second installed stream is ambiguous. Withdraw the tools rather
	// than guessing a winner or blocking a component transition.
	for _, dir := range installed[1:] {
		if dir != bin {
			return nil
		}
	}
	// Both directories must be part of the revisioned payload too.
	for _, dir := range []string{filepath.Dir(bin), bin} {
		fi, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			// A bad payload must not fail the system snap setup.
			logger.Noticef("cannot export CUDA tools: %q is not a real directory", dir)
			return nil
		}
	}
	for _, name := range []string{"nvidia-smi", "nvidia-debugdump"} {
		path := filepath.Join(bin, name)
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm()&0111 == 0 {
			logger.Noticef("cannot export CUDA tool %q: not a regular executable", path)
			continue
		}
		if err := spec.AddSymlink(path, filepath.Join(cudaToolDir(), name)); err != nil {
			return err
		}
	}
	return nil
}

func (iface *cudaDriverLibsInterface) LdconfigConnectedPlug(spec *ldconfig.Specification, plug *interfaces.ConnectedPlug, slot *interfaces.ConnectedSlot) error {
	// The plug can only be the system plug for the time being
	return addLdconfigLibDirs(spec, slot)
}

var _ = interfaces.ConfigfilesUser(&cudaDriverLibsInterface{})

const cudaDriverLibs = "cuda-driver-libs"

func (t *cudaDriverLibsInterface) PathPatterns() []string {
	return []string{systemLibrarySourcePath("*", "*", cudaDriverLibs)}
}

func (iface *cudaDriverLibsInterface) ConfigfilesConnectedPlug(spec *configfiles.Specification, plug *interfaces.ConnectedPlug, slot *interfaces.ConnectedSlot) error {
	// The plug can only be the system plug for the time being

	// Files used by snap-confine on classic
	if release.OnClassic {
		if err := addConfigfilesForSystemLibrarySourcePaths(cudaDriverLibs, spec, slot); err != nil {
			return err
		}
	}

	return nil
}

func (iface *cudaDriverLibsInterface) AutoConnect(*snap.PlugInfo, *snap.SlotInfo) bool {
	// TODO This might need changes when we support plugs in non-system
	// snaps for this interface.
	return true
}

func init() {
	registerIface(&cudaDriverLibsInterface{
		commonInterface: commonInterface{
			name:                 cudaDriverLibs,
			summary:              cudaDriverLibsSummary,
			baseDeclarationPlugs: cudaDriverLibsBaseDeclarationPlugs,
			baseDeclarationSlots: cudaDriverLibsBaseDeclarationSlots,
			// Not supported on core yet
			implicitPlugOnCore:       false,
			implicitPlugOnClassic:    true,
			parallelInstancesSlotErr: errParallelInstancesLibrarySource,
		},
	})
}
