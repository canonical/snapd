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
 *
 */

package builtin

import (
	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/apparmor"
	"github.com/snapcore/snapd/osutil"
)

const easyAntiCheatSupportSummary = `allows games to use the host Easy Anti-Cheat service`

// The Easy Anti-Cheat service is installed on the host by its own setup
// program (as root) and is socket activated by systemd. Connecting to it only
// lets games talk to that service, but since it is a privileged host service
// require a manual connection for now.
const easyAntiCheatSupportBaseDeclarationSlots = `
  easyanticheat-support:
    allow-installation:
      slot-snap-type:
        - core
    deny-auto-connection: true
`

const easyAntiCheatSupportConnectedPlugAppArmor = `
# Description: Can use the host Easy Anti-Cheat (EOS) service

# State written by the service setup; read to check that the service is
# installed and that the user is authorized to use it.
/var/lib/easyanticheat_eos/ r,
/var/lib/easyanticheat_eos/** r,

# The service listens on an abstract socket created by systemd.
unix (connect, send, receive) type=seqpacket peer=(label=unconfined, addr="@easyanticheat_eos"),

# Easy Anti-Cheat requires some kernel hardening to be in place and protected
# games check for it before launching. These only report system state.
/sys/kernel/iommu_groups/{,**} r,
/sys/kernel/security/lockdown r,
/sys/kernel/security/lsm r,
@{PROC}/sys/kernel/kexec_load_disabled r,
@{PROC}/sys/kernel/tainted r,

# Container detection by the service setup and the game.
owner @{PROC}/@{pid}/uid_map r,
`

// The service state lives on the host and isn't part of the snap's base, so
// it is bind mounted from the host. The setup program creates it only when
// the service is installed. If it is missing when the snap's mount namespace
// is created, snap-update-ns logs the failed mount and skips it. Preserved
// namespaces are not updated on later launches, so if the service is
// installed afterwards the namespace must be updated by snapd (for example
// by reconnecting the plug) or by running snap-update-ns for the snap.
const easyAntiCheatStateDir = "/var/lib/easyanticheat_eos"

type easyAntiCheatSupportInterface struct {
	commonInterface
}

func (iface *easyAntiCheatSupportInterface) AppArmorConnectedPlug(spec *apparmor.Specification, plug *interfaces.ConnectedPlug, slot *interfaces.ConnectedSlot) error {
	spec.AddSnippet(easyAntiCheatSupportConnectedPlugAppArmor)

	emit := spec.AddUpdateNSf
	emit("  # Read-only access to the host Easy Anti-Cheat service state\n")
	emit("  mount options=(bind) /var/lib/snapd/hostfs%[1]s/ -> %[1]s/,\n", easyAntiCheatStateDir)
	emit("  remount options=(bind, ro) %s/,\n", easyAntiCheatStateDir)
	emit("  umount %s/,\n", easyAntiCheatStateDir)
	// The mount point does not exist in the snap's base, so allow
	// snap-update-ns to create it with a writable mimic of /var/lib.
	apparmor.GenWritableProfile(emit, easyAntiCheatStateDir, 3)
	return nil
}

func init() {
	registerIface(&easyAntiCheatSupportInterface{commonInterface{
		name:                 "easyanticheat-support",
		summary:              easyAntiCheatSupportSummary,
		implicitOnCore:       false,
		implicitOnClassic:    true,
		baseDeclarationSlots: easyAntiCheatSupportBaseDeclarationSlots,
		connectedPlugMount: []osutil.MountEntry{{
			Name:    "/var/lib/snapd/hostfs" + easyAntiCheatStateDir,
			Dir:     easyAntiCheatStateDir,
			Options: []string{"bind", "ro"},
		}},
	}})
}
