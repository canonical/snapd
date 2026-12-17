// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018 Canonical Ltd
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
	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/apparmor"
	"github.com/snapcore/snapd/interfaces/builtin"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/testutil"
)

type PowerControlInterfaceSuite struct {
	iface    interfaces.Interface
	slotInfo *snap.SlotInfo
	slot     *interfaces.ConnectedSlot
	plugInfo *snap.PlugInfo
	plug     *interfaces.ConnectedPlug
}

const powerControlMockPlugSnapInfoYaml = `name: consumer
version: 1.0
apps:
 app:
  command: foo
  plugs: [power-control]
`

const powerControlMockSlotSnapInfoYaml = `name: core
version: 1.0
type: os
slots:
 power-control:
  interface: power-control
`

var _ = Suite(&PowerControlInterfaceSuite{
	iface: builtin.MustInterface("power-control"),
})

func (s *PowerControlInterfaceSuite) SetUpTest(c *C) {
	s.slot, s.slotInfo = MockConnectedSlot(c, powerControlMockSlotSnapInfoYaml, nil, "power-control")
	s.plug, s.plugInfo = MockConnectedPlug(c, powerControlMockPlugSnapInfoYaml, nil, "power-control")
}

func (s *PowerControlInterfaceSuite) TestName(c *C) {
	c.Assert(s.iface.Name(), Equals, "power-control")
}

func (s *PowerControlInterfaceSuite) TestSanitizeSlot(c *C) {
	c.Assert(interfaces.BeforePrepareSlot(s.iface, s.slotInfo), IsNil)
}

func (s *PowerControlInterfaceSuite) TestSanitizePlug(c *C) {
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.plugInfo), IsNil)
}

func (s *PowerControlInterfaceSuite) TestUsedSecuritySystems(c *C) {
	// connected plugs have a non-nil security snippet for apparmor
	spec := apparmor.NewSpecification(s.plug.AppSet())
	err := spec.AddConnectedPlug(s.iface, s.plug, s.slot)
	c.Assert(err, IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.app"})
	c.Assert(spec.SnippetForTag("snap.consumer.app"), testutil.Contains, `/sys/devices/**/power/{,*} r,`)
}

func (s *PowerControlInterfaceSuite) TestPowerProfilesAppArmor(c *C) {
	spec := apparmor.NewSpecification(s.plug.AppSet())
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), IsNil)
	snippet := spec.SnippetForTag("snap.consumer.app")
	c.Assert(snippet, testutil.Contains, "#include <abstractions/dbus-strict>")
	for _, rule := range []string{
		`dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface="{net.hadess,org.freedesktop.UPower}.PowerProfiles"
    member={HoldProfile,ReleaseProfile}
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),`,
		`dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Properties
    member={Get,GetAll,Set}
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),`,
		`dbus (send)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Introspectable
    member=Introspect
    peer=(name="{net.hadess,org.freedesktop.UPower}.PowerProfiles"),`,
		`dbus (receive)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface=org.freedesktop.DBus.Properties
    member=PropertiesChanged
    peer=(label=unconfined),`,
		`dbus (receive)
    bus=system
    path="/{net/hadess,org/freedesktop/UPower}/PowerProfiles"
    interface="{net.hadess,org.freedesktop.UPower}.PowerProfiles"
    member=ProfileReleased
    peer=(label=unconfined),`,
	} {
		c.Check(snippet, testutil.Contains, rule)
	}
}

func (s *PowerControlInterfaceSuite) TestInterfaces(c *C) {
	c.Check(builtin.Interfaces(), testutil.DeepContains, s.iface)
}
