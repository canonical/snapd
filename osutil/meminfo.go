// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2021 Canonical Ltd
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

package osutil

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

var (
	procMeminfo = "/proc/meminfo"
)

// TotalUsableMemory returns the total usable memory in the system in bytes.
//
// Usable means (MemTotal - CmaTotal), i.e. the total amount of memory
// minus the space reserved for the CMA (Contiguous Memory Allocator).
//
// CMA memory is taken up by e.g. the framebuffer on the Raspberry Pi or
// by DSPs on specific boards.
func TotalUsableMemory() (totalMem uint64, err error) {
	values, err := readMeminfo([]string{"MemTotal", "CmaTotal"})
	if err != nil {
		return 0, err
	}
	if values[0] == nil || *values[0] == 0 {
		return 0, fmt.Errorf("cannot determine the total amount of memory in the system from %s", procMeminfo)
	}
	totalMem = *values[0]
	if values[1] != nil {
		totalMem -= *values[1]
	}
	return totalMem, nil
}

// AvailableMemory returns the estimated amount of memory available for
// starting new applications, without swapping, in bytes.
//
// It corresponds to the MemAvailable field of /proc/meminfo.
func AvailableMemory() (uint64, error) {
	values, err := readMeminfo([]string{"MemAvailable"})
	if err != nil {
		return 0, err
	}
	if values[0] == nil {
		return 0, fmt.Errorf("cannot determine the amount of available memory in the system from %s", procMeminfo)
	}
	return *values[0], nil
}

// readMeminfo returns the requested memory fields in bytes, in request order.
// Missing fields have nil entries, distinct from fields whose value is zero.
func readMeminfo(names []string) ([]*uint64, error) {
	f, err := os.Open(procMeminfo)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	s := bufio.NewScanner(f)

	values := make([]*uint64, len(names))
	for s.Scan() {
		l := strings.TrimSpace(s.Text())
		for i, name := range names {
			if !strings.HasPrefix(l, name+":") {
				continue
			}
			fields := strings.Fields(l)
			if len(fields) != 3 || fields[2] != "kB" {
				return nil, fmt.Errorf("cannot process unexpected meminfo entry %q", l)
			}
			v, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("cannot convert memory size value: %v", err)
			}
			value := v * 1024
			values[i] = &value
		}
	}
	if err := s.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func MockProcMeminfo(newPath string) (restore func()) {
	MustBeTestBinary("mocking can only be done from tests")
	oldProcMeminfo := procMeminfo
	procMeminfo = newPath
	return func() {
		procMeminfo = oldProcMeminfo
	}
}
