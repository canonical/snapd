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
	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/apparmor"
	"github.com/snapcore/snapd/interfaces/builtin"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/testutil"
)

type EfiVariablesInterfaceSuite struct {
	iface    interfaces.Interface
	slotInfo *snap.SlotInfo
	slot     *interfaces.ConnectedSlot
	plugInfo *snap.PlugInfo
	plug     *interfaces.ConnectedPlug
}

var _ = Suite(&EfiVariablesInterfaceSuite{
	iface: builtin.MustInterface("efi-variables"),
})

func (s *EfiVariablesInterfaceSuite) SetUpTest(c *C) {
	const mockPlugSnapInfoYaml = `name: other
version: 0
apps:
 app:
  command: foo
  plugs: [efi-variables]
`
	const mockSlotSnapInfoYaml = `name: core
version: 1.0
type: os
slots:
 efi-variables:
  interface: efi-variables
`

	s.slot, s.slotInfo = MockConnectedSlot(c, mockSlotSnapInfoYaml, nil, "efi-variables")
	s.plug, s.plugInfo = MockConnectedPlug(c, mockPlugSnapInfoYaml, nil, "efi-variables")
}

func (s *EfiVariablesInterfaceSuite) TestName(c *C) {
	c.Assert(s.iface.Name(), Equals, "efi-variables")
}

func (s *EfiVariablesInterfaceSuite) TestSanitizeSlot(c *C) {
	c.Assert(interfaces.BeforePrepareSlot(s.iface, s.slotInfo), IsNil)
}

func (s *EfiVariablesInterfaceSuite) TestSanitizePlug(c *C) {
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.plugInfo), IsNil)
}

func (s *EfiVariablesInterfaceSuite) TestAppArmorSpec(c *C) {
	// connected plugs have a non-nil security snippet for apparmor
	apparmorSpec := apparmor.NewSpecification(s.plug.AppSet())
	err := apparmorSpec.AddConnectedPlug(s.iface, s.plug, s.slot)
	c.Assert(err, IsNil)
	c.Assert(apparmorSpec.SecurityTags(), DeepEquals, []string{"snap.other.app"})
	snippet := apparmorSpec.SnippetForTag("snap.other.app")
	c.Assert(snippet, testutil.Contains, `/sys/firmware/efi/efivars/ r,`)
	c.Assert(snippet, testutil.Contains, `/sys/firmware/efi/efivars/* rw,`)
	c.Assert(snippet, testutil.Contains, `capability linux_immutable,`)
	c.Assert(snippet, Not(testutil.Contains), `capability sys_admin,`)
}

func (s *EfiVariablesInterfaceSuite) TestInterfaces(c *C) {
	c.Check(builtin.Interfaces(), testutil.DeepContains, s.iface)
}

func (s *EfiVariablesInterfaceSuite) TestStaticInfo(c *C) {
	si := interfaces.StaticInfoOf(s.iface)
	c.Check(si.Summary, Equals, "allows reading and writing EFI variables")
	c.Check(si.ImplicitOnCore, Equals, true)
	c.Check(si.ImplicitOnClassic, Equals, true)
	c.Check(si.BaseDeclarationPlugs, testutil.Contains, "allow-installation: false")
	c.Check(si.BaseDeclarationPlugs, testutil.Contains, "deny-auto-connection: true")
	c.Check(si.BaseDeclarationSlots, testutil.Contains, "slot-snap-type:\n        - core")
	c.Check(si.BaseDeclarationSlots, testutil.Contains, "deny-auto-connection: true")
}

func (s *EfiVariablesInterfaceSuite) TestAutoConnect(c *C) {
	// The base declaration controls auto-connection; the interface itself
	// allows a store assertion to override the default denial.
	c.Check(s.iface.AutoConnect(s.plugInfo, s.slotInfo), Equals, true)
}
