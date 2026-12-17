// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2020 Canonical Ltd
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

const powerControlSummary = `allows setting system power settings`

const powerControlBaseDeclarationSlots = `
  power-control:
    allow-installation:
      slot-snap-type:
        - core
    deny-auto-connection: true
`

// https://www.kernel.org/doc/Documentation/ABI/testing/sysfs-devices-power
const powerControlConnectedPlugAppArmor = `
# Description: This interface allows setting system power settings.

# Allow read of all power setting
/sys/devices/**/power/{,*} r,

# Allow configuring wakeup events for supported devices
/sys/devices/**/power/wakeup w,

# Allow configuring power management of supported devices at runtime
/sys/devices/**/power/control w,

# For now, omit configuring asynchronous callbacks since they are often unsafe
# Also omit autosuspend delay and PM QoS for now.
#/sys/devices/**/power/async w,
#/sys/devices/**/power/autosuspend_delay_ms w,
#/sys/devices/**/power/pm_qos* w,

# for android kernels, see https://android.googlesource.com/kernel/msm/+/android-msm-bullhead-3.10-marshmallow-dr/Documentation/devicetree/bindings/arm/msm/lpm-levels.txt
/sys/module/lpm_levels/parameters/sleep_disabled rw,

# Needed for ACPI modules to read and set values for battery charging thresholds & other functionality
# required by auto-cpufreq, reference: https://github.com/snapcore/snapd/pull/13722
# Both charge_start/stop_threshold (legacy ThinkPad naming) and
# charge_control_start/end_threshold (standardized kernel ABI since v4.16,
# Documentation/ABI/testing/sysfs-class-power) are allowed; they control the same
# underlying firmware state on supported hardware but use different sysfs names.
/sys/devices/**/power_supply/BAT[0-9]*/charge_start_threshold rw,
/sys/devices/**/power_supply/BAT[0-9]*/charge_stop_threshold rw,
/sys/devices/**/power_supply/BAT[0-9]*/charge_control_start_threshold rw,
/sys/devices/**/power_supply/BAT[0-9]*/charge_control_end_threshold rw,
# Allow reading all battery state files (capacity, voltage, current, health,
# identification, etc.). See Documentation/ABI/testing/sysfs-class-power.
/sys/devices/**/power_supply/BAT[0-9]*/** r,
/sys/devices/**/power_supply/AC/type r,
/sys/devices/**/power_supply/AC/online r,

# Allow reading the list of supported platform profiles
/sys/firmware/acpi/platform_profile_choices r,

# Allow setting the ACPI platform profile (low-power/balanced/performance)
# on supported hardware
/sys/firmware/acpi/platform_profile rw,

# Allow configuring power profiles through power-profiles-daemon
# Support both the legacy net.hadess and modern org.freedesktop.UPower APIs.
#include <abstractions/dbus-strict>

# Do not constrain the peer label here since the service is D-Bus activated.
dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface="{net.hadess,org.freedesktop.UPower}.PowerProfiles"
    member={HoldProfile,ReleaseProfile}
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),
dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Properties
    member={Get,GetAll,Set}
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),
dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Introspectable
    member=Introspect
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),

# Receive power profile changes and profile hold notifications
dbus (receive)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Properties
    member=PropertiesChanged
    peer=(label=unconfined),
dbus (receive)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface="{net.hadess,org.freedesktop.UPower}.PowerProfiles"
    member=ProfileReleased
    peer=(label=unconfined),
`

func init() {
	registerIface(&commonInterface{
		name:                  "power-control",
		summary:               powerControlSummary,
		implicitOnCore:        true,
		implicitOnClassic:     true,
		baseDeclarationSlots:  powerControlBaseDeclarationSlots,
		connectedPlugAppArmor: powerControlConnectedPlugAppArmor,
	})
}
