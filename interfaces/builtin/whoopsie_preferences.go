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

const whoopsiePreferencesSummary = `allows changing Ubuntu crash-reporting settings`

const whoopsiePreferencesBaseDeclarationSlots = `
  whoopsie-preferences:
    allow-installation:
      slot-snap-type:
        - core
    deny-auto-connection: true
`

const whoopsiePreferencesConnectedPlugAppArmor = `
# Description: Allow changing Ubuntu crash-reporting settings through the
# com.ubuntu.WhoopsiePreferences service. The service checks polkit
# (com.ubuntu.whoopsiepreferences.change) before applying a change.

#include <abstractions/dbus-strict>

# The service is DBus activated and exits when idle, and clients address it by
# either its well-known or its unique name. Each send rule is therefore paired:
# peer=(name=...) covers messages to the well-known name, including those that
# activate the service before its label is known, and peer=(label=unconfined)
# covers messages to the unique name of the running service, as sent by
# GDBusProxy.

# Allow toggling crash reporting. GetIdentifier, which returns a stable
# machine identifier, and SetReportMetrics are not allowed.
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=com.ubuntu.WhoopsiePreferences
    member={SetReportCrashes,SetAutomaticallyReportCrashes}
    peer=(name=com.ubuntu.WhoopsiePreferences),
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=com.ubuntu.WhoopsiePreferences
    member={SetReportCrashes,SetAutomaticallyReportCrashes}
    peer=(label=unconfined),

# Allow reading properties and receiving change notifications.
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Properties
    member=Get{,All}
    peer=(name=com.ubuntu.WhoopsiePreferences),
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Properties
    member=Get{,All}
    peer=(label=unconfined),
dbus (receive)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Properties
    member=PropertiesChanged
    peer=(label=unconfined),

# Allow clients to introspect the service.
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Introspectable
    member=Introspect
    peer=(name=com.ubuntu.WhoopsiePreferences),
dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Introspectable
    member=Introspect
    peer=(label=unconfined),
`

func init() {
	registerIface(&commonInterface{
		name:                  "whoopsie-preferences",
		summary:               whoopsiePreferencesSummary,
		implicitOnClassic:     true,
		baseDeclarationSlots:  whoopsiePreferencesBaseDeclarationSlots,
		connectedPlugAppArmor: whoopsiePreferencesConnectedPlugAppArmor,
	})
}
