// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2024 Canonical Ltd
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
	"errors"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/interfaces"
	"github.com/snapcore/snapd/interfaces/apparmor"
	"github.com/snapcore/snapd/interfaces/builtin"
	"github.com/snapcore/snapd/interfaces/seccomp"
	apparmor_sandbox "github.com/snapcore/snapd/sandbox/apparmor"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/snaptest"
	"github.com/snapcore/snapd/testutil"
)

type MicrocephSupportInterfaceSuite struct {
	testutil.BaseTest

	iface               interfaces.Interface
	slotInfo            *snap.SlotInfo
	slot                *interfaces.ConnectedSlot
	plugInfo            *snap.PlugInfo
	plug                *interfaces.ConnectedPlug
	identityPlugInfo    *snap.PlugInfo
	identityPlug        *interfaces.ConnectedPlug
	identityOffPlugInfo *snap.PlugInfo
	identityOffPlug     *interfaces.ConnectedPlug
}

var _ = Suite(&MicrocephSupportInterfaceSuite{
	iface: builtin.MustInterface("microceph-support"),
})

const microcephSupportConsumerYaml = `name: consumer
version: 0
plugs:
 smb-identity:
  interface: microceph-support
  user-identity-switching: true
apps:
 app:
  plugs: [microceph-support]
 smbd:
  plugs: [smb-identity]
`

const microcephSupportUserIdentitySwitchingFalseConsumerYaml = `name: consumer
version: 0
plugs:
 smb-identity:
  interface: microceph-support
  user-identity-switching: false
apps:
 smbd:
  plugs: [smb-identity]
`

const microcephSupportCoreYaml = `name: core
version: 0
type: os
slots:
  microceph-support:
`

func (s *MicrocephSupportInterfaceSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	// do not depend on the AppArmor features of the host
	s.AddCleanup(apparmor_sandbox.MockFeatures(nil, nil, nil, nil))

	s.plug, s.plugInfo = MockConnectedPlug(c, microcephSupportConsumerYaml, nil, "microceph-support")
	s.identityPlug, s.identityPlugInfo = MockConnectedPlug(c, microcephSupportConsumerYaml, nil, "smb-identity")
	s.identityOffPlug, s.identityOffPlugInfo = MockConnectedPlug(c, microcephSupportUserIdentitySwitchingFalseConsumerYaml, nil, "smb-identity")
	s.slot, s.slotInfo = MockConnectedSlot(c, microcephSupportCoreYaml, nil, "microceph-support")
}

func (s *MicrocephSupportInterfaceSuite) TearDownTest(c *C) {
	s.BaseTest.TearDownTest(c)
}

func (s *MicrocephSupportInterfaceSuite) TestName(c *C) {
	c.Assert(s.iface.Name(), Equals, "microceph-support")
}

func (s *MicrocephSupportInterfaceSuite) TestSanitizeSlot(c *C) {
	c.Assert(interfaces.BeforePrepareSlot(s.iface, s.slotInfo), IsNil)
}

func (s *MicrocephSupportInterfaceSuite) TestSanitizePlug(c *C) {
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.plugInfo), IsNil)
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.identityPlugInfo), IsNil)
	c.Assert(interfaces.BeforePreparePlug(s.iface, s.identityOffPlugInfo), IsNil)
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpec(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.app"})
	c.Assert(spec.SnippetForTag("snap.consumer.app"), testutil.Contains, "/sys/bus/rbd/add_single_major rwk,                         # add single major dev\n")
	c.Assert(spec.SnippetForTag("snap.consumer.app"), Not(testutil.Contains), "capability setuid,")
	// the parser does not support io_uring rules
	c.Assert(spec.SnippetForTag("snap.consumer.app"), Not(testutil.Contains), "allow io_uring,")
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpecIoUring(c *C) {
	restore := apparmor_sandbox.MockFeatures(nil, nil, []string{"io-uring"}, nil)
	defer restore()

	for _, plug := range []*interfaces.ConnectedPlug{s.plug, s.identityPlug} {
		appSet, err := interfaces.NewSnapAppSet(plug.Snap(), nil)
		c.Assert(err, IsNil)
		spec := apparmor.NewSpecification(appSet)
		c.Assert(spec.AddConnectedPlug(s.iface, plug, s.slot), IsNil)
		c.Assert(spec.SecurityTags(), HasLen, 1)
		tag := spec.SecurityTags()[0]
		c.Check(spec.SnippetForTag(tag), testutil.Contains, "\nallow io_uring,\n")
	}
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpecNoAppArmor(c *C) {
	restore := apparmor_sandbox.MockLevel(apparmor_sandbox.Unsupported)
	defer restore()

	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), IsNil)
	c.Assert(spec.SnippetForTag("snap.consumer.app"), testutil.Contains, "/sys/bus/rbd/add_single_major rwk,")
	c.Assert(spec.SnippetForTag("snap.consumer.app"), Not(testutil.Contains), "allow io_uring,")
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpecParserFeaturesError(c *C) {
	restore := apparmor_sandbox.MockFeatures(nil, nil, nil, errors.New("mocked parser error"))
	defer restore()

	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), ErrorMatches, "mocked parser error")
}

func (s *MicrocephSupportInterfaceSuite) TestSecCompSpec(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.plug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := seccomp.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.plug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.app"})
	snippet := spec.SnippetForTag("snap.consumer.app")
	c.Check(snippet, testutil.Contains, "\nio_uring_setup\n")
	c.Check(snippet, testutil.Contains, "\nio_uring_enter\n")
	c.Check(snippet, testutil.Contains, "\nio_uring_register\n")
	// a plain plug does not get the user identity switching policy
	c.Check(snippet, Not(testutil.Contains), "setgroups")
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpecUserIdentitySwitching(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.identityPlug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.identityPlug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.smbd"})
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "capability setuid,")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "capability setgid,")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "/sys/bus/rbd/add_single_major rwk,                         # add single major dev\n")
}

func (s *MicrocephSupportInterfaceSuite) TestAppArmorSpecUserIdentitySwitchingFalse(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.identityOffPlug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := apparmor.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.identityOffPlug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.smbd"})
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "/sys/bus/rbd/add_single_major rwk,                         # add single major dev\n")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), Not(testutil.Contains), "capability setuid,")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), Not(testutil.Contains), "capability setgid,")

	// user-identity-switching: false behaves like an absent attribute for seccomp too
	seccompSpec := seccomp.NewSpecification(appSet)
	c.Assert(seccompSpec.AddConnectedPlug(s.iface, s.identityOffPlug, s.slot), IsNil)
	c.Assert(seccompSpec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "io_uring_setup\n")
	c.Assert(seccompSpec.SnippetForTag("snap.consumer.smbd"), Not(testutil.Contains), "setgroups")
}

func (s *MicrocephSupportInterfaceSuite) TestSecCompSpecUserIdentitySwitching(c *C) {
	appSet, err := interfaces.NewSnapAppSet(s.identityPlug.Snap(), nil)
	c.Assert(err, IsNil)
	spec := seccomp.NewSpecification(appSet)
	c.Assert(spec.AddConnectedPlug(s.iface, s.identityPlug, s.slot), IsNil)
	c.Assert(spec.SecurityTags(), DeepEquals, []string{"snap.consumer.smbd"})
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "setgroups\n")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "setgroups32\n")
	c.Assert(spec.SnippetForTag("snap.consumer.smbd"), testutil.Contains, "io_uring_setup\n")
}

func (s *MicrocephSupportInterfaceSuite) TestSanitizePlugUserIdentitySwitchingBad(c *C) {
	const mockSnapYaml = `name: consumer
version: 0
plugs:
 smb-identity:
  interface: microceph-support
  user-identity-switching: bad
`
	info := snaptest.MockInfo(c, mockSnapYaml, nil)
	plug := info.Plugs["smb-identity"]
	c.Assert(interfaces.BeforePreparePlug(s.iface, plug), ErrorMatches, "microceph-support plug requires bool with 'user-identity-switching'")
}

func (s *MicrocephSupportInterfaceSuite) TestStaticInfo(c *C) {
	si := interfaces.StaticInfoOf(s.iface)
	c.Assert(si.ImplicitOnCore, Equals, true)
	c.Assert(si.ImplicitOnClassic, Equals, true)
	c.Assert(si.Summary, Equals, `allows operating as the MicroCeph service`)
	c.Assert(si.BaseDeclarationPlugs, testutil.Contains, "microceph-support")
}

func (s *MicrocephSupportInterfaceSuite) TestAutoConnect(c *C) {
	c.Check(s.iface.AutoConnect(nil, nil), Equals, true)
}

func (s *MicrocephSupportInterfaceSuite) TestInterfaces(c *C) {
	c.Check(builtin.Interfaces(), testutil.DeepContains, s.iface)
}
