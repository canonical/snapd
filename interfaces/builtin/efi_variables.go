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

const efiVariablesSummary = `allows reading and writing EFI variables`

const efiVariablesBaseDeclarationPlugs = `
  efi-variables:
    allow-installation: false
    deny-auto-connection: true
`

const efiVariablesBaseDeclarationSlots = `
  efi-variables:
    allow-installation:
      slot-snap-type:
        - core
    deny-auto-connection: true
`

const efiVariablesConnectedPlugAppArmor = `
# Description: allows reading and writing EFI variables

# EFI variables are named values stored by UEFI firmware, often persistently
# across reboots, and exposed by Linux through efivarfs. They enable firmware
# configuration such as boot entries and boot order, Secure Boot key management,
# firmware update coordination, and vendor-specific settings such as dedicated
# GPU memory allocation. Firmware may impose additional authorization checks.
# Modifying these variables can affect system bootability and security, so this
# interface is generally reserved for platform manufacturers.

/sys/firmware/efi/efivars/ r,
/sys/firmware/efi/efivars/* rw,

# Non-standard EFI variables are created immutable by efivarfs. Updating or
# deleting them requires clearing FS_IMMUTABLE_FL with ioctl(FS_IOC_SETFLAGS).
# AppArmor cannot scope this capability to EFI variables: it also permits
# changing immutable and append-only flags on other files the snap can access.
# This is why the interface is super-privileged.
capability linux_immutable,
`

func init() {
	registerIface(&commonInterface{
		name:                     "efi-variables",
		summary:                  efiVariablesSummary,
		implicitOnCore:           true,
		implicitOnClassic:        true,
		baseDeclarationPlugs:     efiVariablesBaseDeclarationPlugs,
		baseDeclarationSlots:     efiVariablesBaseDeclarationSlots,
		connectedPlugAppArmor:    efiVariablesConnectedPlugAppArmor,
		parallelInstancesSlotErr: errParallelInstancesSystemSlot,
	})
}
