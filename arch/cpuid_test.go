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

package arch_test

import (
	"os"
	"path/filepath"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/arch"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/testutil"
)

type cpuidSuite struct {
	testutil.BaseTest
}

var _ = Suite(&cpuidSuite{})

func (s *cpuidSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	dirs.SetRootDir(c.MkDir())
	s.AddCleanup(func() { dirs.SetRootDir("/") })
}

func (s *cpuidSuite) writeCPUInfo(c *C, cpuinfo string) {
	c.Assert(os.MkdirAll(filepath.Join(dirs.GlobalRootDir, "proc"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(dirs.GlobalRootDir, "proc/cpuinfo"), []byte(cpuinfo), 0644), IsNil)
}

func (s *cpuidSuite) TestARMCPUs(c *C) {
	for _, tc := range []struct {
		cpuinfo string
		cpus    []arch.ARMCPU
	}{
		{"processor : 0\nCPU implementer : 0x41\nCPU part : 0xd0b\n", []arch.ARMCPU{{Implementer: 0x41, Part: 0xd0b}}},
		{"processor : 0\nCPU Part : 0xD0B\nCPU Implementer : 0X41\n\nprocessor : 1\nCPU implementer : 0x51\nCPU part : 0x801", []arch.ARMCPU{{Implementer: 0x41, Part: 0xd0b}, {Implementer: 0x51, Part: 0x801}}},
		{"processor : 0\nCPU implementer : 0x41\nCPU part : 0xd0b\n\nprocessor : 1\nCPU implementer : 0x41\nCPU part : 0xd03\n", []arch.ARMCPU{{Implementer: 0x41, Part: 0xd0b}, {Implementer: 0x41, Part: 0xd03}}},
		{"Features : fp asimd\n\nCPU implementer : 0x41\nCPU part : 0xd03\n\nFeatures : fp asimd\n", []arch.ARMCPU{{Implementer: 0x41, Part: 0xd03}}},
	} {
		s.writeCPUInfo(c, tc.cpuinfo)
		cpus, err := arch.ARMCPUs()
		c.Assert(err, IsNil, Commentf("%s", tc.cpuinfo))
		c.Check(cpus, DeepEquals, tc.cpus, Commentf("%s", tc.cpuinfo))
	}
}

func (s *cpuidSuite) TestARMCPUsErrors(c *C) {
	for _, tc := range []struct {
		cpuinfo string
		err     string
	}{
		{"processor : 0\nCPU implementer : 0x41\nCPU part : 0xd0b\n\nprocessor : 1\n", "missing CPU part"},
		{"processor : 0\nCPU part : 0xd0b\n", "missing CPU implementer"},
		{"processor : 0\nCPU implementer : 0x41\nCPU part : 0xd0b\n\nprocessor : 1\nCPU part : 0xd0c\n", "missing CPU implementer"},
		{"CPU implementer : 0x41\n\nCPU part : 0xd0b\n", "missing CPU part"},
		{"CPU implementer : invalid\nCPU part : 0xd0b\n", "invalid CPU implementer"},
		{"CPU implementer : 0x141\nCPU part : 0xd0b\n", "invalid CPU implementer"},
		{"CPU implementer : 0xgg\nCPU part : 0xd0b\n", "invalid CPU implementer"},
		{"processor : 0\nCPU part : invalid\n", "invalid CPU part"},
		{"CPU part : 123\n", "invalid CPU part"},
		{"CPU part : 0xzzz\n", "invalid CPU part"},
		{"Hardware : unknown\n", "no ARM CPU parts found"},
	} {
		s.writeCPUInfo(c, tc.cpuinfo)
		cpus, err := arch.ARMCPUs()
		c.Check(err, ErrorMatches, ".*"+tc.err+".*", Commentf("%s", tc.cpuinfo))
		c.Check(cpus, IsNil, Commentf("%s", tc.cpuinfo))
	}
}

func (s *cpuidSuite) TestARMCPUsUnreadable(c *C) {
	cpus, err := arch.ARMCPUs()
	c.Check(err, NotNil)
	c.Check(cpus, IsNil)
}

func (s *cpuidSuite) TestIsARMLittleInOrder(c *C) {
	// little in-order Arm cores
	for _, part := range []uint64{0xc05, 0xc07, 0xc08, 0xd01, 0xd02, 0xd03, 0xd04, 0xd05, 0xd46, 0xd80, 0xd88, 0xd8a, 0xd8f} {
		c.Check(arch.ARMCPU{Implementer: arch.CPUImplementerARM, Part: part}.IsARMLittleInOrder(), Equals, true, Commentf("part=%#x", part))
		// part IDs are scoped to the implementer ID
		c.Check(arch.ARMCPU{Implementer: 0x48, Part: part}.IsARMLittleInOrder(), Equals, false, Commentf("part=%#x", part))
	}
	// big out-of-order Arm cores
	for _, part := range []uint64{0xd07, 0xd08, 0xd0b, 0xd0c, 0xd47, 0xd4d, 0xd48, 0xd8b, 0xd8c, 0xd90} {
		c.Check(arch.ARMCPU{Implementer: arch.CPUImplementerARM, Part: part}.IsARMLittleInOrder(), Equals, false, Commentf("part=%#x", part))
	}
	// little in-order Qualcomm Kryo silver cores
	for _, part := range []uint64{0x801, 0x803, 0x805} {
		c.Check(arch.ARMCPU{Implementer: arch.CPUImplementerQualcomm, Part: part}.IsARMLittleInOrder(), Equals, true, Commentf("part=%#x", part))
	}
	// big out-of-order Qualcomm cores
	for _, part := range []uint64{0x200, 0x800, 0x802, 0x804, 0xc00, 0x001} {
		c.Check(arch.ARMCPU{Implementer: arch.CPUImplementerQualcomm, Part: part}.IsARMLittleInOrder(), Equals, false, Commentf("part=%#x", part))
	}
}
