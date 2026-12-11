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

package arch

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/snapcore/snapd/dirs"
)

// CPU identifies a single processor core by the implementer and part IDs
// reported by the kernel in /proc/cpuinfo. Part IDs are scoped to the
// implementer ID.
type CPU struct {
	Implementer uint64
	Part        uint64
}

// CPU implementer IDs as reported in /proc/cpuinfo.
const (
	CPUImplementerARM      = 0x41
	CPUImplementerQualcomm = 0x51
)

// littleInOrderParts lists, per implementer, the part IDs of known little
// in-order cores, as found in big.LITTLE-style heterogeneous systems.
var littleInOrderParts = map[uint64][]uint64{
	CPUImplementerARM: {
		0xc05, // Cortex-A5
		0xc07, // Cortex-A7
		0xc08, // Cortex-A8
		0xd01, // Cortex-A32
		0xd02, // Cortex-A34
		0xd03, // Cortex-A53
		0xd04, // Cortex-A35
		0xd05, // Cortex-A55
		0xd46, // Cortex-A510
		0xd80, // Cortex-A520
		0xd88, // Cortex-A520AE
		0xd8a, // Arm C1-Nano
		0xd8f, // Cortex-A320
	},
	// Note that newer Qualcomm Kryo silver cores identify themselves with
	// Arm part IDs (e.g. Kryo 6xx silver as Cortex-A55) and are covered by
	// the Arm entries above.
	CPUImplementerQualcomm: {
		0x801, // Kryo 2xx Silver
		0x803, // Kryo 3xx Silver
		0x805, // Kryo 4xx/5xx Silver
	},
}

// IsLittleInOrder reports whether c is a known little in-order core.
// Unknown implementers and parts are assumed to be big out-of-order cores.
func (c CPU) IsLittleInOrder() bool {
	parts, ok := littleInOrderParts[c.Implementer]
	if !ok {
		return false
	}
	for _, part := range parts {
		if part == c.Part {
			return true
		}
	}
	return false
}

// CPUs returns the CPUs present in the system as reported by
// /proc/cpuinfo. An error is returned if cpuinfo cannot be read, a
// processor lacks a valid implementer or part ID, or no CPUs are found.
func CPUs() ([]CPU, error) {
	data, err := os.ReadFile(filepath.Join(dirs.GlobalRootDir, "/proc/cpuinfo"))
	if err != nil {
		return nil, err
	}
	return parseCPUInfo(string(data))
}

func parseCPUInfo(data string) ([]CPU, error) {
	var cpus []CPU
	hasProcessor, hasPart, hasImplementer := false, false, false
	var part, implementer uint64
	for _, line := range strings.Split(data+"\n", "\n") {
		if strings.TrimSpace(line) == "" {
			if hasProcessor || hasPart || hasImplementer {
				if !hasPart {
					return nil, fmt.Errorf("missing CPU part for a processor")
				}
				if !hasImplementer {
					return nil, fmt.Errorf("missing CPU implementer for a processor")
				}
				cpus = append(cpus, CPU{Implementer: implementer, Part: part})
			}
			hasProcessor, hasPart, hasImplementer = false, false, false
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "processor":
			hasProcessor = true
		case "cpu part", "cpu implementer":
			field, digits := "CPU part", 3
			if strings.EqualFold(strings.TrimSpace(key), "cpu implementer") {
				field, digits = "CPU implementer", 2
			}
			value = strings.TrimSpace(value)
			if len(value) != digits+2 || !strings.EqualFold(value[:2], "0x") {
				return nil, fmt.Errorf("invalid %s %q", field, value)
			}
			id, err := strconv.ParseUint(value[2:], 16, digits*4)
			if err != nil {
				return nil, fmt.Errorf("invalid %s %q: %w", field, value, err)
			}
			if field == "CPU part" {
				part, hasPart = id, true
			} else {
				implementer, hasImplementer = id, true
			}
		}
	}
	if len(cpus) == 0 {
		return nil, fmt.Errorf("no CPU parts found")
	}
	return cpus, nil
}
