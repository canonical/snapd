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

package osutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenContained opens path for reading such that the returned file is a
// regular file contained within root.
//
// root must be absolute. It is resolved with filepath.EvalSymlinks. The final
// component of path must not be a symlink (O_NOFOLLOW); intermediate symlinks
// that stay inside root are permitted. The check uses the descriptor that is
// returned, so a rename under root cannot swap the inode afterwards.
//
// No unprivileged user may be able to change how root is resolved.
// Resolution is sampled once, so that ability can make the sample too broad.
//
// This is for opening content that may be influenced by a less-privileged
// party, such as a file in a snap's mounted payload, where a symlink chain
// escaping root would cross a privilege boundary.
func OpenContained(root, path string) (f *os.File, retErr error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve container root %q: %v", root, err)
	}
	if !filepath.IsAbs(resolvedRoot) {
		return nil, fmt.Errorf("cannot use relative container root %q", root)
	}

	// Pin the candidate. O_NOFOLLOW rejects a final symlink with ELOOP.
	pfd, err := unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open %q: %v", path, err)
	}
	defer unix.Close(pfd)

	// A read open of a FIFO blocks until a writer connects. The inode type
	// cannot change while this descriptor is held.
	var pinned unix.Stat_t
	if err := unix.Fstat(pfd, &pinned); err != nil {
		return nil, fmt.Errorf("cannot stat %q: %v", path, err)
	}
	if pinned.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("cannot open %q: not a regular file", path)
	}

	// Reopen the pinned inode. The proc link refers to that inode, not to
	// the path, so it cannot be swapped for a different file.
	procfd := fmt.Sprintf("/proc/self/fd/%d", pfd)
	dfd, err := unix.Open(procfd, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot open %q for reading: %v", path, err)
	}
	defer func() {
		if retErr != nil {
			unix.Close(dfd)
		}
	}()

	resolved, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dfd))
	if err != nil {
		return nil, fmt.Errorf("cannot resolve %q: %v", path, err)
	}
	// Keep a trailing " (deleted)". Stripping it would make the sibling
	// "<root> (deleted)" compare equal to root.
	rel, err := filepath.Rel(resolvedRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, fmt.Errorf("path %q resolves outside its container root %q", path, root)
	}

	return os.NewFile(uintptr(dfd), path), nil
}
