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

func init() {
	registerIface(&commonInterface{
		name:                  "easyanticheat-support",
		summary:               easyAntiCheatSupportSummary,
		implicitOnCore:        true,
		implicitOnClassic:     true,
		baseDeclarationSlots:  easyAntiCheatSupportBaseDeclarationSlots,
		connectedPlugAppArmor: easyAntiCheatSupportConnectedPlugAppArmor,
	})
}
