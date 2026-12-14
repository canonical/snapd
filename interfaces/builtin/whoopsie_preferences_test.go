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

package builtin_test

import (
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/apparmor"
	"github.com/snapcore/snapd/interfaces/builtin"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/testutil"
)

type WhoopsiePreferencesInterfaceSuite struct {
	iface    interfaces.Interface
	slot     *interfaces.ConnectedSlot
	slotInfo *snap.SlotInfo
	plug     *interfaces.ConnectedPlug
	plugInfo *snap.PlugInfo
}

var _ = Suite(&WhoopsiePreferencesInterfaceSuite{
	iface: builtin.MustInterface("whoopsie-preferences"),
})

func (s *WhoopsiePreferencesInterfaceSuite) SetUpTest(c *C) {
	const coreYaml = `name: core
version: 1.0
type: os
slots:
 whoopsie-preferences:
  interface: whoopsie-preferences
`
	s.slot, s.slotInfo = MockConnectedSlot(c, coreYaml, nil, "whoopsie-preferences")

	const consumerYaml = `name: consumer
version: 1.0
apps:
 app:
  plugs: [whoopsie-preferences]
`
	s.plug, s.plugInfo = MockConnectedPlug(c, consumerYaml, nil, "whoopsie-preferences")
}

func (s *WhoopsiePreferencesInterfaceSuite) TestName(c *C) {
	c.Assert(s.iface.Name(), Equals, "whoopsie-preferences")
}

func (s *WhoopsiePreferencesInterfaceSuite) TestSanitize(c *C) {
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.plugInfo), IsNil)
	c.Assert(interfaces.BeforePrepareSlot(s.iface, s.slotInfo), IsNil)
}

func (s *WhoopsiePreferencesInterfaceSuite) TestAppArmorConnectedPlug(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.app"})
	snippet := spec.SnippetForTag("snap.consumer.app")

	c.Check(snippet, testutil.Contains, "#include <abstractions/dbus-strict>\n")
	for _, peer := range []string{
		"peer=(name=com.ubuntu.WhoopsiePreferences),",
		"peer=(label=unconfined),",
	} {
		c.Check(snippet, testutil.Contains, `dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=com.ubuntu.WhoopsiePreferences
    member={SetReportCrashes,SetAutomaticallyReportCrashes}
    `+peer+"\n")
		c.Check(snippet, testutil.Contains, `dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Properties
    member=Get{,All}
    `+peer+"\n")
		c.Check(snippet, testutil.Contains, `dbus (send)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Introspectable
    member=Introspect
    `+peer+"\n")
	}
	c.Check(snippet, testutil.Contains, `dbus (receive)
    bus=system
    path=/com/ubuntu/WhoopsiePreferences
    interface=org.freedesktop.DBus.Properties
    member=PropertiesChanged
    peer=(label=unconfined),
`)
	// Only the listed members are allowed; GetIdentifier and SetReportMetrics
	// are not.
	var members []string
	for _, line := range strings.Split(snippet, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "member=") {
			members = append(members, strings.TrimPrefix(line, "member="))
		}
	}
	c.Check(members, DeepEquals, []string{
		"{SetReportCrashes,SetAutomaticallyReportCrashes}",
		"{SetReportCrashes,SetAutomaticallyReportCrashes}",
		"Get{,All}",
		"Get{,All}",
		"PropertiesChanged",
		"Introspect",
		"Introspect",
	})
}

func (s *WhoopsiePreferencesInterfaceSuite) TestStaticInfo(c *C) {
	si := interfaces.StaticInfoOf(s.iface)
	c.Check(si.ImplicitOnCore, Equals, false)
	c.Check(si.ImplicitOnClassic, Equals, true)
	c.Check(si.Summary, Equals, "allows changing Ubuntu crash-reporting settings")
	c.Check(si.BaseDeclarationPlugs, Equals, "")
	c.Check(si.BaseDeclarationSlots, testutil.Contains, "whoopsie-preferences")
}

func (s *WhoopsiePreferencesInterfaceSuite) TestInterfaces(c *C) {
	c.Check(builtin.Interfaces(), testutil.DeepContains, s.iface)
}
