// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2016-2017 Canonical Ltd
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

package mount

import (
	"fmt"
	"os/exec"
	"path/filepath"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snapdtool"
)

// mountNsPath returns path of the mount namespace file of a given snap
func mountNsPath(instanceName naming.InstanceName) string {
	// NOTE: This value has to be synchronized with snap-confine
	return filepath.Join(dirs.SnapRunNsDir, fmt.Sprintf("%s.mnt", instanceName))
}

type runNamespaceToolOpts struct {
	// SnapIsLocked indicates that the snap lock has already been taken
	SnapIsLocked bool
}

// Run an internal tool on a given snap namespace, if one exists.
func runNamespaceTool(toolName string, instanceName naming.InstanceName, runOpts runNamespaceToolOpts) ([]byte, error) {
	mntFile := mountNsPath(instanceName)
	if osutil.FileExists(mntFile) {
		toolPath, err := snapdtool.InternalToolPath(toolName)
		if err != nil {
			return nil, err
		}

		var opts []string
		if runOpts.SnapIsLocked {
			opts = append(opts, "--snap-already-locked")
		}
		opts = append(opts, instanceName.String())
		cmd := exec.Command(toolPath, opts...)
		output, err := cmd.CombinedOutput()
		return output, err
	}
	return nil, nil
}

// Discard the mount namespace of a given snap.
func DiscardSnapNamespace(instanceName naming.InstanceName) error {
	output, err := runNamespaceTool("snap-discard-ns", instanceName, runNamespaceToolOpts{})
	if err != nil {
		return fmt.Errorf("cannot discard preserved mount namespace of snap %q: %s", instanceName, osutil.OutputErr(output, err))
	}
	return nil
}

// Discard the mount namespace of a given snap. The snap must be locked, which
// the tool is expected to verify.
func DiscardLockedSnapNamespace(instanceName naming.InstanceName) error {
	output, err := runNamespaceTool("snap-discard-ns", instanceName, runNamespaceToolOpts{
		SnapIsLocked: true,
	})
	if err != nil {
		return fmt.Errorf("cannot discard preserved mount namespace of snap %q: %s", instanceName, osutil.OutputErr(output, err))
	}
	return nil
}

// Update the mount namespace of a given snap.
func UpdateSnapNamespace(instanceName naming.InstanceName) error {
	output, err := runNamespaceTool("snap-update-ns", instanceName, runNamespaceToolOpts{})
	if err != nil {
		return fmt.Errorf("cannot update preserved mount namespace of snap %q: %s", instanceName, osutil.OutputErr(output, err))
	}
	return nil
}
