// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2022 Canonical Ltd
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

package preseed_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/cmd/snaplock/runinhibit"
	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/image/preseed"
	"github.com/snapcore/snapd/osutil"
	apparmor_sandbox "github.com/snapcore/snapd/sandbox/apparmor"
	"github.com/snapcore/snapd/testutil"
)

func mockVersionFiles(c *C, rootDir1, version1, rootDir2, version2 string) {
	versions := []string{version1, version2}
	for i, root := range []string{rootDir1, rootDir2} {
		c.Assert(os.MkdirAll(filepath.Join(root, dirs.CoreLibExecDir), 0755), IsNil)
		infoFile := filepath.Join(root, dirs.CoreLibExecDir, "info")
		c.Assert(os.WriteFile(infoFile, []byte(fmt.Sprintf("VERSION=%s", versions[i])), 0644), IsNil)
	}
}

// mockTargetSnapd sets up what prepareClassicChroot needs to reach the
// point where it runs the snapd of the target system: a core snap in the
// seed, the path where it is mounted, and version files for both snapd
// candidates that pass every version check. The returned function restores
// the mocked variables.
func mockTargetSnapd(c *C, tmpDir string) func() {
	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	mockVersionFiles(c, targetSnapdRoot, "2.79", tmpDir, "2.41.0")
	return func() {
		restoreMountPath()
		restoreSystemSnapFromSeed()
	}
}

func (s *preseedSuite) TestChrootDoesntExist(c *C) {
	c.Assert(preseed.Classic("/non-existing-dir", nil), ErrorMatches, `chroot verification failed: cannot verify "/non-existing-dir": is not a directory`)
}

func (s *preseedSuite) TestChrootValidationUnhappy(c *C) {
	tmpDir := c.MkDir()
	defer osutil.MockMountInfo("")()

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches, "chroot verification failed: cannot preseed without the following mountpoints:\n - .*/dev\n - .*/proc\n - .*/sys/kernel/security")
}

func (s *preseedSuite) TestRunPreseedMountUnhappy(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", `
if [ "$1" = -t ] && [ "$2" = squashfs ]; then
  echo "something went wrong" 1>&2
  exit 32
fi
`)
	defer mockMountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches, `cannot prepare chroot: cannot mount .+ at .+ in preseed mode: exit status 32\n'mount -t squashfs -o ro,x-gdu.hide,x-gvfs-hide /a/core.snap .*/target-core-mounted-here' failed with: something went wrong\n`)
}

func (s *preseedSuite) TestChrootValidationUnhappyNoApparmor(c *C) {
	tmpDir := c.MkDir()
	defer mockChrootDirs(c, tmpDir, false)()

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches, `chroot verification failed: cannot preseed without access to ".*sys/kernel/security/apparmor"`)
}

func (s *preseedSuite) TestChrootValidationAlreadyPreseeded(c *C) {
	tmpDir := c.MkDir()
	snapdDir := filepath.Dir(dirs.SnapStateFile)
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, snapdDir), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(tmpDir, dirs.SnapStateFile), nil, os.ModePerm), IsNil)

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches, fmt.Sprintf("chroot verification failed: the system at %q appears to be preseeded, pass --reset flag to clean it up", tmpDir))
}

func (s *preseedSuite) TestChrootFailure(c *C) {
	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error {
		return fmt.Errorf("FAIL: %s", path)
	})
	defer restoreSyscallChroot()

	tmpDir := c.MkDir()
	defer mockChrootDirs(c, tmpDir, true)()

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches, fmt.Sprintf("cannot prepare chroot: cannot chroot into %s: FAIL: %s", tmpDir, tmpDir))
}

func (s *preseedSuite) TestRunPreseedHappy(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), fmt.Sprintf(`#!/bin/sh
	set -eu
	[ -L %s/snap/snapd/current ]
	[ "${SNAPD_PRESEED}" = "1" ]
`, tmpDir))
	defer mockTargetSnapd.Restore()

	mockSnapdFromDeb := testutil.MockCommand(c, filepath.Join(tmpDir, "usr/lib/snapd/snapd"), `#!/bin/sh
	exit 1
`)
	defer mockSnapdFromDeb.Restore()

	// snapd from the snap is newer than deb
	mockVersionFiles(c, targetSnapdRoot, "2.44.0", tmpDir, "2.41.0")

	c.Check(preseed.Classic(tmpDir, nil), IsNil)

	c.Assert(mockMountCmd.Calls(), HasLen, 3)
	c.Check(mockMountCmd.Calls()[0], DeepEquals, []string{"mount", "-t", "proc", "none", filepath.Join(tmpDir, "/proc")})
	c.Check(mockMountCmd.Calls()[1], DeepEquals, []string{"mount", "-t", "devtmpfs", "none", filepath.Join(tmpDir, "/dev")})
	// note, tmpDir, targetSnapdRoot are contactenated again cause we're not really chrooting in the test
	// and mocking dirs.RootDir
	c.Check(mockMountCmd.Calls()[2], DeepEquals, []string{"mount", "-t", "squashfs", "-o", "ro,x-gdu.hide,x-gvfs-hide", "/a/core.snap", filepath.Join(tmpDir, targetSnapdRoot)})

	c.Assert(mockTargetSnapd.Calls(), HasLen, 1)
	c.Check(mockTargetSnapd.Calls()[0], DeepEquals, []string{"snapd"})

	c.Assert(mockSnapdFromDeb.Calls(), HasLen, 0)

	c.Assert(mockUmountCmd.Calls(), HasLen, 3)
	c.Check(mockUmountCmd.Calls()[0], DeepEquals, []string{"umount", filepath.Join(tmpDir, targetSnapdRoot)})
	c.Check(mockUmountCmd.Calls()[1], DeepEquals, []string{"umount", "--lazy", filepath.Join(tmpDir, "/dev")})
	c.Check(mockUmountCmd.Calls()[2], DeepEquals, []string{"umount", filepath.Join(tmpDir, "/proc")})

	// relative chroot path works too
	tmpDirPath, relativeChroot := filepath.Split(tmpDir)
	pwd, err := os.Getwd()
	c.Assert(err, IsNil)
	defer func() {
		os.Chdir(pwd)
	}()
	c.Assert(os.Chdir(tmpDirPath), IsNil)
	c.Check(preseed.Classic(relativeChroot, nil), IsNil)
}

func (s *preseedSuite) TestRunPreseedHybridHappy(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	var gotLabel string
	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(rootDir, label string) (string, string, error) {
		gotLabel = label
		return "/a/core.snap", "", nil
	})
	defer restoreSystemSnapFromSeed()

	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), fmt.Sprintf(`#!/bin/sh
	set -eu
	[ -L %s/snap/snapd/current ]
	[ "${SNAPD_PRESEED}" = "1" ]
	[ "${SNAPD_PRESEED_HYBRID}" = "1" ]
`, tmpDir))
	defer mockTargetSnapd.Restore()

	mockSnapdFromDeb := testutil.MockCommand(c, filepath.Join(tmpDir, "usr/lib/snapd/snapd"), `#!/bin/sh
	exit 1
`)
	defer mockSnapdFromDeb.Restore()

	// snapd from the snap is newer than deb
	mockVersionFiles(c, targetSnapdRoot, "2.44.0", tmpDir, "2.41.0")

	c.Check(preseed.Hybrid(tmpDir, "system-label", nil), IsNil)
	c.Check(gotLabel, Equals, "system-label")

	c.Assert(mockMountCmd.Calls(), HasLen, 3)
	c.Check(mockMountCmd.Calls()[0], DeepEquals, []string{"mount", "-t", "proc", "none", filepath.Join(tmpDir, "/proc")})
	c.Check(mockMountCmd.Calls()[1], DeepEquals, []string{"mount", "-t", "devtmpfs", "none", filepath.Join(tmpDir, "/dev")})
	// note, tmpDir, targetSnapdRoot are contactenated again cause we're not really chrooting in the test
	// and mocking dirs.RootDir
	c.Check(mockMountCmd.Calls()[2], DeepEquals, []string{"mount", "-t", "squashfs", "-o", "ro,x-gdu.hide,x-gvfs-hide", "/a/core.snap", filepath.Join(tmpDir, targetSnapdRoot)})

	c.Assert(mockTargetSnapd.Calls(), HasLen, 1)
	c.Check(mockTargetSnapd.Calls()[0], DeepEquals, []string{"snapd"})

	c.Assert(mockSnapdFromDeb.Calls(), HasLen, 0)

	c.Assert(mockUmountCmd.Calls(), HasLen, 3)
	c.Check(mockUmountCmd.Calls()[0], DeepEquals, []string{"umount", filepath.Join(tmpDir, targetSnapdRoot)})
	c.Check(mockUmountCmd.Calls()[1], DeepEquals, []string{"umount", "--lazy", filepath.Join(tmpDir, "/dev")})
	c.Check(mockUmountCmd.Calls()[2], DeepEquals, []string{"umount", filepath.Join(tmpDir, "/proc")})
}

func (s *preseedSuite) TestRunPreseedHappyPremounted(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	// Faking that /proc is mounted
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "/proc/self"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(tmpDir, "/proc/self/cmdline"), []byte{}, 0644), IsNil)

	// Faking that /dev is mounted
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "/dev"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(tmpDir, "/dev/loop-control"), []byte{}, 0644), IsNil)

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), `#!/bin/sh
	if [ "$SNAPD_PRESEED" != "1" ]; then
		exit 1
	fi
`)
	defer mockTargetSnapd.Restore()

	mockSnapdFromDeb := testutil.MockCommand(c, filepath.Join(tmpDir, "usr/lib/snapd/snapd"), `#!/bin/sh
	exit 1
`)
	defer mockSnapdFromDeb.Restore()

	// snapd from the snap is newer than deb
	mockVersionFiles(c, targetSnapdRoot, "2.44.0", tmpDir, "2.41.0")

	c.Check(preseed.Classic(tmpDir, nil), IsNil)

	c.Assert(mockMountCmd.Calls(), HasLen, 1)
	// note, tmpDir, targetSnapdRoot are contactenated again cause we're not really chrooting in the test
	// and mocking dirs.RootDir
	c.Check(mockMountCmd.Calls()[0], DeepEquals, []string{"mount", "-t", "squashfs", "-o", "ro,x-gdu.hide,x-gvfs-hide", "/a/core.snap", filepath.Join(tmpDir, targetSnapdRoot)})

	c.Assert(mockTargetSnapd.Calls(), HasLen, 1)
	c.Check(mockTargetSnapd.Calls()[0], DeepEquals, []string{"snapd"})

	c.Assert(mockSnapdFromDeb.Calls(), HasLen, 0)

	c.Assert(mockUmountCmd.Calls(), HasLen, 1)
	c.Check(mockUmountCmd.Calls()[0], DeepEquals, []string{"umount", filepath.Join(tmpDir, targetSnapdRoot)})
}

func (s *preseedSuite) TestRunPreseedHappyDebVersionIsNewer(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, "usr/lib/snapd/"), 0755), IsNil)
	mockSnapdFromSnap := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), `#!/bin/sh
	exit 1
`)
	defer mockSnapdFromSnap.Restore()

	mockSnapdFromDeb := testutil.MockCommand(c, filepath.Join(tmpDir, "usr/lib/snapd/snapd"), `#!/bin/sh
	if [ "$SNAPD_PRESEED" != "1" ]; then
		exit 1
	fi
`)
	defer mockSnapdFromDeb.Restore()

	// snapd from the deb is newer than snap
	mockVersionFiles(c, targetSnapdRoot, "2.44.0", tmpDir, "2.45.0")

	c.Check(preseed.Classic(tmpDir, nil), IsNil)

	c.Assert(mockMountCmd.Calls(), HasLen, 3)
	c.Check(mockMountCmd.Calls()[0], DeepEquals, []string{"mount", "-t", "proc", "none", filepath.Join(tmpDir, "/proc")})
	c.Check(mockMountCmd.Calls()[1], DeepEquals, []string{"mount", "-t", "devtmpfs", "none", filepath.Join(tmpDir, "/dev")})
	// note, tmpDir, targetSnapdRoot are contactenated again cause we're not really chrooting in the test
	// and mocking dirs.RootDir
	c.Check(mockMountCmd.Calls()[2], DeepEquals, []string{"mount", "-t", "squashfs", "-o", "ro,x-gdu.hide,x-gvfs-hide", "/a/core.snap", filepath.Join(tmpDir, targetSnapdRoot)})

	c.Assert(mockSnapdFromDeb.Calls(), HasLen, 1)
	c.Check(mockSnapdFromDeb.Calls()[0], DeepEquals, []string{"snapd"})
	c.Assert(mockSnapdFromSnap.Calls(), HasLen, 0)
}

func (s *preseedSuite) TestRunPreseedUnsupportedVersion(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "usr/lib/snapd/"), 0755), IsNil)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, "usr/lib/snapd/"), 0755), IsNil)
	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), "")
	defer mockTargetSnapd.Restore()

	infoFile := filepath.Join(targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.43.0"), 0644), IsNil)

	// simulate snapd version from the deb
	infoFile = filepath.Join(filepath.Join(tmpDir, dirs.CoreLibExecDir, "info"))
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.41.0"), 0644), IsNil)

	c.Check(preseed.Classic(tmpDir, nil), ErrorMatches,
		`cannot prepare chroot: snapd 2.43.0 from the target system does not support preseeding, the minimum required version is 2.43.3\+`)
}

const chrootSeccompActionsPath = "/tmp/snapd-preseed-seccomp-actions"
const seccompActionsAvailPath = "/proc/sys/kernel/seccomp/actions_avail"

func (s *preseedSuite) TestRunPreseedSeccompActionsHappy(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	copyPath := filepath.Join(tmpDir, chrootSeccompActionsPath)
	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), fmt.Sprintf(`#!/bin/sh
	set -eu
	[ "${SNAPD_PRESEED}" = "1" ]
	# the copy of the actions file is what is bind-mounted over the chroot's actions_avail
	[ "$(cat %[1]s)" = "kill_process errno allow" ]
`, copyPath))
	defer mockTargetSnapd.Restore()

	mockSnapdFromDeb := testutil.MockCommand(c, filepath.Join(tmpDir, "usr/lib/snapd/snapd"), `#!/bin/sh
	exit 1
`)
	defer mockSnapdFromDeb.Restore()

	// the snapd run during preseeding must be new enough for its
	// snap-seccomp to honor the marker for a kernel without the log action
	mockVersionFiles(c, targetSnapdRoot, "2.79", tmpDir, "2.41.0")

	actionsFile := filepath.Join(c.MkDir(), "actions_avail")
	c.Assert(os.WriteFile(actionsFile, []byte("kill_process errno allow\n"), 0644), IsNil)

	// 2.79 is the minimum version, and is accepted
	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: actionsFile}), IsNil)

	c.Assert(mockTargetSnapd.Calls(), HasLen, 1)

	// the actions file is copied into the chroot and bind-mounted over the
	// chroot's actions_avail; the chroot's /proc is first made to receive
	// mounts only, so that no mount on top of it can propagate to the host's
	// /proc, and a procfs of our own is mounted over it to hold the bind
	// mount
	c.Check(mockMountCmd.Calls(), DeepEquals, [][]string{
		{"mount", "-t", "proc", "none", filepath.Join(tmpDir, "/proc")},
		{"mount", "-t", "devtmpfs", "none", filepath.Join(tmpDir, "/dev")},
		// note, tmpDir, targetSnapdRoot are concatenated again because we're not really chrooting in the test
		// and mocking dirs.RootDir
		{"mount", "-t", "squashfs", "-o", "ro,x-gdu.hide,x-gvfs-hide", "/a/core.snap", filepath.Join(tmpDir, targetSnapdRoot)},
		// the seccomp mounts are made once the version of the snapd to run is known
		{"mount", "--make-slave", filepath.Join(tmpDir, "/proc")}, // wokeignore:rule=slave
		{"mount", "-t", "proc", "none", filepath.Join(tmpDir, "/proc")},
		{"mount", "--bind", filepath.Join(tmpDir, chrootSeccompActionsPath), filepath.Join(tmpDir, seccompActionsAvailPath)},
	})
	// order of umounts is reversed, and the copy of the actions file is
	// removed as well
	c.Check(mockUmountCmd.Calls(), DeepEquals, [][]string{
		{"umount", filepath.Join(tmpDir, seccompActionsAvailPath)},
		{"umount", filepath.Join(tmpDir, "/proc")},
		{"umount", filepath.Join(tmpDir, targetSnapdRoot)},
		{"umount", "--lazy", filepath.Join(tmpDir, "/dev")},
		{"umount", filepath.Join(tmpDir, "/proc")},
	})
	c.Check(filepath.Join(tmpDir, chrootSeccompActionsPath), testutil.FileAbsent)
}

// If mount propagation from /proc cannot be stopped, preseeding must not go
// on: mounts on top of it could then be visible from the host.
func (s *preseedSuite) TestRunPreseedSeccompActionsStopPropagationFailure(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", `
if [ "$1" = --make-slave ]; then # wokeignore:rule=slave
  echo "nope" 1>&2
  exit 33
fi
`)
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	defer mockTargetSnapd(c, tmpDir)()

	actionsFile := filepath.Join(c.MkDir(), "actions_avail")
	c.Assert(os.WriteFile(actionsFile, []byte("allow\n"), 0644), IsNil)

	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: actionsFile}), ErrorMatches,
		fmt.Sprintf("cannot prepare chroot: cannot stop mount propagation from /proc: exit status 33\noutput: nope\n"))

	// everything mounted before the failure was unmounted again, and
	// neither a procfs of our own nor actions_avail was mounted
	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	c.Check(mockUmountCmd.Calls(), DeepEquals, [][]string{
		{"umount", filepath.Join(tmpDir, targetSnapdRoot)},
		{"umount", "--lazy", filepath.Join(tmpDir, "/dev")},
		{"umount", filepath.Join(tmpDir, "/proc")},
	})
	for _, call := range mockMountCmd.Calls() {
		c.Check(call, Not(DeepEquals), []string{"mount", "--bind", filepath.Join(tmpDir, chrootSeccompActionsPath), filepath.Join(tmpDir, seccompActionsAvailPath)})
	}
}

// The snapd run during preseeding must be new enough for its snap-seccomp
// to honor the marker for a kernel without the log action.
func (s *preseedSuite) TestRunPreseedSeccompActionsSnapdTooOld(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	// both snapd candidates are older than the minimum
	mockVersionFiles(c, targetSnapdRoot, "2.78.5", tmpDir, "2.70")

	mockTargetSnapd := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snapd"), "")
	defer mockTargetSnapd.Restore()

	actionsFile := filepath.Join(c.MkDir(), "actions_avail")
	c.Assert(os.WriteFile(actionsFile, []byte("allow\n"), 0644), IsNil)

	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: actionsFile}), ErrorMatches,
		"cannot prepare chroot: cannot use the seccomp actions file: snapd 2.78.5 from the target system does not support it, the minimum required version is 2.79")

	c.Check(mockTargetSnapd.Calls(), HasLen, 0)
	// nothing was bind-mounted over actions_avail
	for _, call := range mockMountCmd.Calls() {
		c.Check(call, Not(DeepEquals), []string{"mount", "--bind", filepath.Join(tmpDir, chrootSeccompActionsPath), filepath.Join(tmpDir, seccompActionsAvailPath)})
	}
}

func (s *preseedSuite) TestRunPreseedSeccompActionsChrootFailure(c *C) {
	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error {
		return fmt.Errorf("FAIL: %s", path)
	})
	defer restoreSyscallChroot()

	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	actionsFile := filepath.Join(c.MkDir(), "actions_avail")
	c.Assert(os.WriteFile(actionsFile, []byte("allow\n"), 0644), IsNil)

	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: actionsFile}), ErrorMatches,
		fmt.Sprintf("cannot prepare chroot: cannot chroot into %s: FAIL: %s", tmpDir, tmpDir))

	// nothing is written into the image when the chroot fails
	c.Check(filepath.Join(tmpDir, chrootSeccompActionsPath), testutil.FileAbsent)
}

// A symlink at the copy path must not redirect the write to a file outside
// the chroot.
func (s *preseedSuite) TestRunPreseedSeccompActionsSymlink(c *C) {
	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	defer mockTargetSnapd(c, tmpDir)()

	actionsFile := filepath.Join(c.MkDir(), "actions_avail")
	c.Assert(os.WriteFile(actionsFile, []byte("allow\n"), 0644), IsNil)

	// a file outside the chroot that the image points the copy path at
	victim := filepath.Join(c.MkDir(), "victim")
	c.Assert(os.WriteFile(victim, []byte("do not touch\n"), 0644), IsNil)

	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "tmp"), 0755), IsNil)
	c.Assert(os.Symlink(victim, filepath.Join(tmpDir, chrootSeccompActionsPath)), IsNil)

	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: actionsFile}), ErrorMatches,
		"cannot prepare chroot: cannot copy seccomp actions into the chroot: .*")

	contents, err := os.ReadFile(victim)
	c.Assert(err, IsNil)
	c.Check(contents, DeepEquals, []byte("do not touch\n"))
	// the symlink is still there, as created by the image
	link, err := os.Readlink(filepath.Join(tmpDir, chrootSeccompActionsPath))
	c.Assert(err, IsNil)
	c.Check(link, Equals, victim)
}

func (s *preseedSuite) TestRunPreseedSeccompActionsFileErrors(c *C) {
	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error {
		c.Fatalf("unexpected chroot")
		return nil
	})
	defer restoreSyscallChroot()

	tmpDir := c.MkDir()
	dirs.SetRootDir(tmpDir)
	defer mockChrootDirs(c, tmpDir, true)()

	missing := filepath.Join(tmpDir, "missing")
	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: missing}), ErrorMatches,
		`cannot read seccomp actions file: open .*/missing: no such file or directory`)

	empty := filepath.Join(tmpDir, "empty")
	c.Assert(os.WriteFile(empty, []byte(""), 0644), IsNil)
	c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: empty}), ErrorMatches,
		`cannot use seccomp actions file ".*/empty": no actions listed`)

	// noncanonical whitespace is rejected, as snapd would split the
	// mounted file into bogus actions
	for i, contents := range []string{
		"kill_process errno  allow\n", // repeated separator
		" allow errno\n",              // leading space
		"allow errno \n",              // trailing space
		"allow\terrno\n",              // tab
	} {
		noncanonical := filepath.Join(tmpDir, fmt.Sprintf("noncanonical-%d", i))
		c.Assert(os.WriteFile(noncanonical, []byte(contents), 0644), IsNil)
		c.Check(preseed.Classic(tmpDir, &preseed.ClassicOptions{SeccompActionsFile: noncanonical}), ErrorMatches,
			`cannot use seccomp actions file ".*": actions must be separated by exactly one space`)
	}
}

func (s *preseedSuite) TestReset(c *C) {
	startDir, err := os.Getwd()
	c.Assert(err, IsNil)
	defer func() {
		os.Chdir(startDir)
	}()

	for _, isRelative := range []bool{false, true} {
		tmpDir := c.MkDir()
		resetDirArg := tmpDir
		if isRelative {
			var parentDir string
			parentDir, resetDirArg = filepath.Split(tmpDir)
			os.Chdir(parentDir)
		}

		// mock some preseeding artifacts
		artifacts := []struct {
			path string
			// if symlinkTarget is not empty, then a path -> symlinkTarget symlink
			// will be created instead of a regular file.
			symlinkTarget string
		}{
			{dirs.SnapStateFile, ""},
			{dirs.SnapSystemKeyFile, ""},
			{filepath.Join(dirs.SnapDesktopFilesDir, "foo.desktop"), ""},
			{filepath.Join(dirs.SnapDesktopIconsDir, "foo.png"), ""},
			{filepath.Join(dirs.SnapMountPolicyDir, "foo.fstab"), ""},
			{filepath.Join(dirs.SnapBlobDir, "foo.snap"), ""},
			{filepath.Join(dirs.SnapUdevRulesDir, "foo-snap.bar.rules"), ""},
			{filepath.Join(dirs.SnapDBusSystemPolicyDir, "snap.foo.bar.conf"), ""},
			{filepath.Join(dirs.SnapDBusSessionServicesDir, "org.example.Session.service"), ""},
			{filepath.Join(dirs.SnapDBusSystemServicesDir, "org.example.System.service"), ""},
			{filepath.Join(dirs.SnapServicesDir, "snap.foo.service"), ""},
			{filepath.Join(dirs.SnapServicesDir, "snap.foo.timer"), ""},
			{filepath.Join(dirs.SnapServicesDir, "snap.foo.socket"), ""},
			{filepath.Join(dirs.SnapServicesDir, "snap-foo.mount"), ""},
			// In order to allow preseeding of images with older snapd, we need to also
			// add the mount in multi-user.target
			{filepath.Join(dirs.SnapServicesDir, "multi-user.target.wants", "snap-foo.mount"), ""},
			{filepath.Join(dirs.SnapServicesDir, "snapd.mounts.target.wants", "snap-foo.mount"), ""},
			{filepath.Join(dirs.SnapDataDir, "foo", "bar"), ""},
			{filepath.Join(dirs.SnapCacheDir, "foocache", "bar"), ""},
			{filepath.Join(apparmor_sandbox.CacheDir, "foo", "bar"), ""},
			{filepath.Join(dirs.SnapAppArmorDir, "foo"), ""},
			{filepath.Join(dirs.SnapAssertsDBDir, "foo"), ""},
			{filepath.Join(dirs.FeaturesDir, "foo"), ""},
			{filepath.Join(dirs.SnapDeviceDir, "foo-1", "bar"), ""},
			{filepath.Join(dirs.SnapCookieDir, "foo"), ""},
			{filepath.Join(dirs.SnapSeqDir, "foo.json"), ""},
			{filepath.Join(dirs.SnapMountDir, "foo", "bin"), ""},
			{filepath.Join(dirs.SnapSeccompDir, "foo.bin"), ""},
			{filepath.Join(runinhibit.InhibitDir, "foo.lock"), ""},
			// bash-completion symlinks
			{filepath.Join(dirs.CompletersDir, "foo.bar"), "/a/snapd/complete.sh"},
			{filepath.Join(dirs.CompletersDir, "foo"), "foo.bar"},
			{filepath.Join(dirs.LegacyCompletersDir, "foo.bar"), "/a/snapd/complete.sh"},
			{filepath.Join(dirs.LegacyCompletersDir, "foo"), "foo.bar"},
		}

		for _, art := range artifacts {
			fullPath := filepath.Join(tmpDir, art.path)
			// create parent dir
			c.Assert(os.MkdirAll(filepath.Dir(fullPath), 0755), IsNil)
			if art.symlinkTarget != "" {
				// note, symlinkTarget is not relative to tmpDir
				c.Assert(os.Symlink(art.symlinkTarget, fullPath), IsNil)
			} else {
				c.Assert(os.WriteFile(fullPath, nil, os.ModePerm), IsNil)
			}
		}

		emptiedDirs := []string{
			dirs.SnapDataDir,
			dirs.SnapCacheDir,
			apparmor_sandbox.CacheDir,
			dirs.SnapDesktopFilesDir,
			dirs.SnapDBusSessionServicesDir,
			dirs.SnapDBusSystemServicesDir,
			dirs.SnapMountDir,
		}

		removedDirs := []string{
			dirs.SnapAssertsDBDir,
			dirs.FeaturesDir,
			dirs.SnapDesktopIconsDir,
			dirs.SnapDeviceDir,
			dirs.SnapCookieDir,
			dirs.SnapMountPolicyDir,
			dirs.SnapAppArmorDir,
			dirs.SnapSeqDir,
			dirs.SnapSeccompBase,
		}

		checkArtifacts := func(exists bool) {
			for _, art := range artifacts {
				fullPath := filepath.Join(tmpDir, art.path)
				if art.symlinkTarget != "" {
					c.Check(osutil.IsSymlink(fullPath), Equals, exists, Commentf("offending symlink: %s", fullPath))
				} else {
					c.Check(osutil.FileExists(fullPath), Equals, exists, Commentf("offending file: %s", fullPath))
				}
				if exists {
					continue
				}
				dir := filepath.Dir(art.path)
				for _, d := range emptiedDirs {
					if strings.HasPrefix(dir, d) {
						c.Check(osutil.IsDirectory(filepath.Join(tmpDir, d)), Equals, true)
						entries, err := os.ReadDir(filepath.Join(tmpDir, d))
						c.Assert(err, IsNil)
						c.Check(len(entries), Equals, 0, Commentf("directory %s should be empty", d))
					}
				}
				for _, d := range removedDirs {
					if strings.HasPrefix(dir, d) {
						c.Check(osutil.IsDirectory(filepath.Join(tmpDir, d)), Equals, false)
					}
				}
			}
		}

		// validity
		checkArtifacts(true)

		snapdDir := filepath.Dir(dirs.SnapStateFile)
		c.Assert(os.MkdirAll(filepath.Join(tmpDir, snapdDir), 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(tmpDir, dirs.SnapStateFile), nil, os.ModePerm), IsNil)

		c.Assert(preseed.ResetPreseededChroot(resetDirArg), IsNil)

		checkArtifacts(false)

		// running reset again is ok
		c.Assert(preseed.ResetPreseededChroot(resetDirArg), IsNil)

		// reset complains if target directory doesn't exist
		c.Assert(preseed.ResetPreseededChroot("/non/existing/chrootpath"), ErrorMatches, `cannot reset non-existing directory "/non/existing/chrootpath"`)

		// reset complains if target is not a directory
		fooFile := filepath.Join(resetDirArg, "foo")
		c.Assert(os.WriteFile(fooFile, nil, os.ModePerm), IsNil)
		err = preseed.ResetPreseededChroot(fooFile)
		// the error message is always with an absolute file, so make the path
		// absolute if we are running the relative test to properly match
		if isRelative {
			var err2 error
			fooFile, err2 = filepath.Abs(fooFile)
			c.Assert(err2, IsNil)
		}
		c.Assert(err, ErrorMatches, fmt.Sprintf(`cannot reset %q, it is not a directory`, fooFile))
	}

}

func (s *preseedSuite) TestResetRexec(c *C) {
	tmpDir := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "usr/lib/snapd/"), 0755), IsNil)
	defer mockChrootDirs(c, tmpDir, true)()
	dirs.SetRootDir(tmpDir)

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, "usr/lib/snapd/"), 0755), IsNil)
	mockTargetSnapPreseed := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snap-preseed"), `#!/bin/sh
		test "$1" = --reset-chroot
	`)
	defer mockTargetSnapPreseed.Restore()

	// Before chroot
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir), 0755), IsNil)
	infoFile := filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.59"), 0644), IsNil)

	// After chroot
	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, dirs.CoreLibExecDir), 0755), IsNil)
	infoFile = filepath.Join(targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.59"), 0644), IsNil)

	infoFile = filepath.Join(filepath.Join(tmpDir, dirs.CoreLibExecDir, "info"))
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.58"), 0644), IsNil)

	c.Assert(preseed.ClassicReset(tmpDir), IsNil)

	c.Assert(mockTargetSnapPreseed.Calls(), HasLen, 1)
}

func (s *preseedSuite) TestHybridResetRexec(c *C) {
	tmpDir := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "usr/lib/snapd/"), 0755), IsNil)
	defer mockChrootDirs(c, tmpDir, true)()
	dirs.SetRootDir(tmpDir)

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	restoreSyscallChroot := preseed.MockSyscallChroot(func(path string) error { return nil })
	defer restoreSyscallChroot()

	var gotLabel string
	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(rootDir, label string) (string, string, error) {
		gotLabel = label
		return "/a/core.snap", "", nil
	})
	defer restoreSystemSnapFromSeed()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, "usr/lib/snapd/"), 0755), IsNil)
	mockTargetSnapPreseed := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snap-preseed"), `#!/bin/sh
		test "$1" = --reset-chroot
	`)
	defer mockTargetSnapPreseed.Restore()

	// Before chroot
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir), 0755), IsNil)
	infoFile := filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.59"), 0644), IsNil)

	// After chroot
	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, dirs.CoreLibExecDir), 0755), IsNil)
	infoFile = filepath.Join(targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.59"), 0644), IsNil)

	infoFile = filepath.Join(filepath.Join(tmpDir, dirs.CoreLibExecDir, "info"))
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.58"), 0644), IsNil)

	c.Assert(preseed.HybridReset(tmpDir, "system-label"), IsNil)
	c.Check(gotLabel, Equals, "system-label")

	c.Assert(mockTargetSnapPreseed.Calls(), HasLen, 1)
}

func (s *preseedSuite) TestResetRexecTooOld(c *C) {
	tmpDir := c.MkDir()
	c.Assert(os.MkdirAll(filepath.Join(tmpDir, "usr/lib/snapd/"), 0755), IsNil)

	mockMountCmd := testutil.MockCommand(c, "mount", "")
	defer mockMountCmd.Restore()

	mockUmountCmd := testutil.MockCommand(c, "umount", "")
	defer mockUmountCmd.Restore()

	calledResetPreseededChroot := false
	restoreResetPreseededChroot := preseed.MockResetPreseededChroot(func(path string) error {
		calledResetPreseededChroot = true
		return nil
	})
	defer restoreResetPreseededChroot()

	restoreSystemSnapFromSeed := preseed.MockSystemSnapFromSeed(func(string, string) (string, string, error) { return "/a/core.snap", "", nil })
	defer restoreSystemSnapFromSeed()

	targetSnapdRoot := filepath.Join(tmpDir, "target-core-mounted-here")
	restoreMountPath := preseed.MockSnapdMountPath(targetSnapdRoot)
	defer restoreMountPath()

	c.Assert(os.MkdirAll(filepath.Join(targetSnapdRoot, "usr/lib/snapd/"), 0755), IsNil)
	mockTargetSnapPreseed := testutil.MockCommand(c, filepath.Join(targetSnapdRoot, "usr/lib/snapd/snap-preseed"), `#!/bin/sh
		false
	`)
	defer mockTargetSnapPreseed.Restore()

	c.Assert(os.MkdirAll(filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir), 0755), IsNil)
	infoFile := filepath.Join(tmpDir, targetSnapdRoot, dirs.CoreLibExecDir, "info")
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.58"), 0644), IsNil)

	infoFile = filepath.Join(filepath.Join(tmpDir, dirs.CoreLibExecDir, "info"))
	c.Assert(os.WriteFile(infoFile, []byte("VERSION=2.58"), 0644), IsNil)

	c.Assert(preseed.ClassicReset(tmpDir), IsNil)

	c.Assert(calledResetPreseededChroot, Equals, true)

	c.Assert(mockTargetSnapPreseed.Calls(), HasLen, 0)
}
