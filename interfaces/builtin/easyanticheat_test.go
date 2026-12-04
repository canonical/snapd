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
	"github.com/snapcore/snapd/interfaces/mount"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/testutil"
)

type easyAntiCheatInterfaceSuite struct {
	iface        interfaces.Interface
	coreSlotInfo *snap.SlotInfo
	coreSlot     *interfaces.ConnectedSlot
	plugInfo     *snap.PlugInfo
	plug         *interfaces.ConnectedPlug
}

var _ = Suite(&easyAntiCheatInterfaceSuite{
	iface: builtin.MustInterface("easyanticheat"),
})

const easyAntiCheatConsumerYaml = `name: consumer
version: 0
apps:
 app:
  plugs: [easyanticheat]
`

const easyAntiCheatCoreYaml = `name: core
version: 0
type: os
slots:
  easyanticheat:
`

func (s *easyAntiCheatInterfaceSuite) SetUpTest(c *C) {
	s.plug, s.plugInfo = MockConnectedPlug(c, easyAntiCheatConsumerYaml, nil, "easyanticheat")
	s.coreSlot, s.coreSlotInfo = MockConnectedSlot(c, easyAntiCheatCoreYaml, nil, "easyanticheat")
}

func (s *easyAntiCheatInterfaceSuite) TestName(c *C) {
	c.Assert(s.iface.Name(), Equals, "easyanticheat")
}

func (s *easyAntiCheatInterfaceSuite) TestSanitizeSlot(c *C) {
	c.Assert(interfaces.BeforePrepareSlot(s.iface, s.coreSlotInfo), IsNil)
}

func (s *easyAntiCheatInterfaceSuite) TestSanitizePlug(c *C) {
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.plugInfo), IsNil)
}

func (s *easyAntiCheatInterfaceSuite) TestAppArmorSpec(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.coreSlot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.app"})
	snippet := spec.SnippetForTag("snap.consumer.app")
	c.Check(snippet, testutil.Contains, "/var/lib/easyanticheat_eos/** r,")
	c.Check(snippet, testutil.Contains, `unix (connect, send, receive) type=seqpacket peer=(label=unconfined, addr="@easyanticheat_eos"),`)
	c.Check(snippet, testutil.Contains, "/sys/kernel/security/lockdown r,")
	c.Check(snippet, testutil.Contains, "@{PROC}/sys/kernel/tainted r,")
}

func (s *easyAntiCheatInterfaceSuite) TestMountSpec(c *C) {
	spec := &mount.Specification{}
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.coreSlot), IsNil)
	c.Check(spec.MountEntries(), DeepEquals, []osutil.MountEntry{{
		Name:    "/var/lib/snapd/hostfs/var/lib/easyanticheat_eos",
		Dir:     "/var/lib/easyanticheat_eos",
		Options: []string{"bind", "ro"},
	}})
}

func (s *easyAntiCheatInterfaceSuite) TestAppArmorUpdateNS(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.coreSlot), IsNil)
	updateNS := strings.Join(spec.UpdateNS(), "")
	c.Check(updateNS, testutil.Contains, "  mount options=(bind) /var/lib/snapd/hostfs/var/lib/easyanticheat_eos/ -> /var/lib/easyanticheat_eos/,\n")
	c.Check(updateNS, testutil.Contains, "  remount options=(bind, ro) /var/lib/easyanticheat_eos/,\n")
	c.Check(updateNS, testutil.Contains, "  umount /var/lib/easyanticheat_eos/,\n")
	// writable mimic of /var/lib to create the mount point
	c.Check(updateNS, testutil.Contains, "  # Writable mimic /var/lib\n")
}

func (s *easyAntiCheatInterfaceSuite) TestStaticInfo(c *C) {
	si := interfaces.StaticInfoOf(s.iface)
	c.Assert(si.ImplicitOnCore, Equals, false)
	c.Assert(si.ImplicitOnClassic, Equals, true)
	c.Assert(si.Summary, Equals, `allows games to use the host Easy Anti-Cheat service`)
	c.Assert(si.BaseDeclarationSlots, testutil.Contains, "easyanticheat")
	c.Assert(si.BaseDeclarationSlots, testutil.Contains, "deny-auto-connection: true")
}

func (s *easyAntiCheatInterfaceSuite) TestInterfaces(c *C) {
	c.Check(builtin.Interfaces(), testutil.DeepContains, s.iface)
}
