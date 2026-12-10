// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2019-2022 Canonical Ltd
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

package preseed

import (
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/snapcore/snapd/dirs"
	"github.com/snapcore/snapd/logger"
	"github.com/snapcore/snapd/osutil"
	"github.com/snapcore/snapd/osutil/squashfs"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snapdtool"
	"github.com/snapcore/snapd/strutil"
	"github.com/snapcore/snapd/timings"
)

var (
	// snapdMountPath is where target core/snapd is going to be mounted in the target chroot
	snapdMountPath = "/tmp/snapd-preseed"
	syscallChroot  = syscall.Chroot
	// list of the permitted sysfs overlay paths
	// this list has to be kept in sync with sysfs paths used by snap interfaces, e.g. gpio
	permitedSysfsOverlays = []string{
		"sys/class/backlight", "sys/class/bluetooth", "sys/class/gpio",
		"sys/class/leds", "sys/class/ptp", "sys/class/pwm",
		"sys/class/rtc", "sys/class/video4linux", "sys/devices/platform",
		"sys/devices/pci0000:00"}
)

// checkChroot does a basic validity check of the target chroot environment, e.g. makes
// sure critical virtual filesystems (such as proc) are mounted. This is not meant to
// be exhaustive check, but one that prevents running the tool against a wrong directory
// by an accident, which would lead to hard to understand errors from snapd in preseed
// mode.
func checkChroot(preseedChroot string) error {
	exists, isDir, err := osutil.DirExists(preseedChroot)
	if err != nil {
		return fmt.Errorf("cannot verify %q: %v", preseedChroot, err)
	}
	if !exists || !isDir {
		return fmt.Errorf("cannot verify %q: is not a directory", preseedChroot)
	}

	if osutil.FileExists(filepath.Join(preseedChroot, dirs.SnapStateFile)) {
		return fmt.Errorf("the system at %q appears to be preseeded, pass --reset flag to clean it up", preseedChroot)
	}

	// validity checks of the critical mountpoints inside chroot directory.
	required := map[string]bool{}
	// required mountpoints are relative to the preseed chroot
	for _, p := range []string{"/sys/kernel/security", "/proc", "/dev"} {
		required[filepath.Join(preseedChroot, p)] = true
	}
	entries, err := osutil.LoadMountInfo()
	if err != nil {
		return fmt.Errorf("cannot parse mount info: %v", err)
	}
	for _, ent := range entries {
		if _, ok := required[ent.MountDir]; ok {
			delete(required, ent.MountDir)
		}
	}
	// non empty required indicates missing mountpoint(s)
	if len(required) > 0 {
		var sorted []string
		for path := range required {
			sorted = append(sorted, path)
		}
		sort.Strings(sorted)
		parts := append([]string{""}, sorted...)
		return fmt.Errorf("cannot preseed without the following mountpoints:%s", strings.Join(parts, "\n - "))
	}

	path := filepath.Join(preseedChroot, "/sys/kernel/security/apparmor")
	if exists := osutil.FileExists(path); !exists {
		return fmt.Errorf("cannot preseed without access to %q", path)
	}

	return nil
}

var systemSnapFromSeed = func(seedDir, sysLabel string) (systemSnap string, baseSnap string, err error) {
	logger.Debugf("open seed directory: %v, system label: %q", seedDir, sysLabel)
	seed, err := seedOpen(seedDir, sysLabel)
	if err != nil {
		return "", "", err
	}

	logger.Debugf("seed: %+v", seed)

	// load assertions into temporary database
	if err := seed.LoadAssertions(nil, nil); err != nil {
		return "", "", err
	}
	model := seed.Model()

	tm := timings.New(nil)

	if err := seed.LoadEssentialMeta(nil, tm); err != nil {
		return "", "", err
	}

	if model.Classic() {
		if model.HybridClassic() {
			fmt.Fprintf(Stdout, "ubuntu hybrid preseeding, base: %q\n", model.Base())
		} else {
			fmt.Fprintf(Stdout, "ubuntu classic preseeding\n")
		}
	} else {
		coreVersion, err := naming.CoreVersion(model.Base())
		if err != nil {
			return "", "", fmt.Errorf("preseeding of ubuntu core with base %s is not supported: %v", model.Base(), err)
		}
		if coreVersion >= 20 {
			fmt.Fprintf(Stdout, "UC20+ preseeding\n")
		} else {
			return "", "", fmt.Errorf("preseeding of ubuntu core with base %s is not supported: core20 or later is expected", model.Base())
		}
	}

	var required string
	if seed.UsesSnapdSnap() {
		required = "snapd"
	} else {
		required = "core"
	}

	var systemSnapPath, baseSnapPath string
	for _, ess := range seed.EssentialSnaps() {
		if ess.SnapName().String() == required {
			systemSnapPath = ess.Path
		}
		if ess.EssentialType == "base" {
			baseSnapPath = ess.Path
		}
	}

	if systemSnapPath == "" {
		return "", "", fmt.Errorf("%s snap not found", required)
	}

	return systemSnapPath, baseSnapPath, nil
}

const snapdPreseedSupportVer = `2.43.3+`

// snapdSeccompActionsVer is the first snapd version whose snap-seccomp
// honors the marker comment that snapd writes into a @complain profile
// when the kernel the profile is generated for has no log action. An older
// snap-seccomp compiles such a profile with SECCOMP_RET_LOG, which a
// kernel without the log action treats as a kill action, so every syscall
// of a devmode snap on the target would kill the process. The version is
// provisional, as the change that introduces the marker handling has not
// been released yet.
const snapdSeccompActionsVer = `2.79`
const snapdPreseedResetReexec = `2.59`

// chooseTargetSnapdVersion checks if the version of snapd under chroot env
// is good enough for preseeding. It checks both the snapd from the deb
// and from the seeded snap mounted under snapdMountPath and returns the
// information (path, version) about snapd to execute as part of preseeding
// (it picks the newer version of the two).
// The function must be called after syscall.Chroot(..).
func chooseTargetSnapdVersion() (*targetSnapdInfo, error) {
	// read snapd version from the mounted core/snapd snap
	snapdInfoDir := filepath.Join(snapdMountPath, dirs.CoreLibExecDir)
	verFromSnap, _, err := snapdtool.SnapdVersionFromInfoFile(snapdInfoDir)
	if err != nil {
		return nil, err
	}

	// read snapd version from the main fs under chroot (snapd from the deb);
	// assumes running under chroot already.
	hostInfoDir := filepath.Join(dirs.GlobalRootDir, dirs.CoreLibExecDir)
	verFromDeb, _, err := snapdtool.SnapdVersionFromInfoFile(hostInfoDir)
	if err != nil {
		return nil, err
	}

	res, err := strutil.VersionCompare(verFromSnap, verFromDeb)
	if err != nil {
		return nil, err
	}

	var whichVer, snapdPath, preseedPath string
	if res < 0 {
		// snapd from the deb under chroot is the candidate to run
		whichVer = verFromDeb
		snapdPath = filepath.Join(dirs.GlobalRootDir, dirs.CoreLibExecDir, "snapd")
		preseedPath = filepath.Join(dirs.GlobalRootDir, dirs.CoreLibExecDir, "snap-preseed")
	} else {
		// snapd from the mounted core/snapd snap is the candidate to run
		whichVer = verFromSnap
		snapdPath = filepath.Join(snapdMountPath, dirs.CoreLibExecDir, "snapd")
		preseedPath = filepath.Join(snapdMountPath, dirs.CoreLibExecDir, "snap-preseed")
	}

	res, err = strutil.VersionCompare(whichVer, snapdPreseedSupportVer)
	if err != nil {
		return nil, err
	}
	if res < 0 {
		return nil, fmt.Errorf("snapd %s from the target system does not support preseeding, the minimum required version is %s",
			whichVer, snapdPreseedSupportVer)
	}

	return &targetSnapdInfo{path: snapdPath, preseedPath: preseedPath, version: whichVer}, nil
}

// checkSeccompActionsSupport checks that snapd of the given version, which
// is the one preseeding runs, can generate seccomp profiles for a target
// kernel described by a seccomp actions file.
func checkSeccompActionsSupport(snapdVersion string) error {
	res, err := strutil.VersionCompare(snapdVersion, snapdSeccompActionsVer)
	if err != nil {
		return err
	}
	if res < 0 {
		return fmt.Errorf("cannot use the seccomp actions file: snapd %s from the target system does not support it, the minimum required version is %s",
			snapdVersion, snapdSeccompActionsVer)
	}
	return nil
}

// seccompActionsAvailPath is the path, relative to the root of the chroot,
// of the kernel file listing the seccomp actions supported by the running
// kernel. It is read by snapd, when computing the system key and deciding
// whether @complain profiles can use the log action. libseccomp does not
// read it: it asks the kernel which actions it supports with a syscall, so
// the compiled filters always match the kernel of the build host.
const seccompActionsAvailPath = "/proc/sys/kernel/seccomp/actions_avail"

// readSeccompActions reads the seccomp actions available in the target kernel
// from a file in the format of /proc/sys/kernel/seccomp/actions_avail. The
// actions are returned as a single space-separated line, without the
// trailing newline.
func readSeccompActions(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("cannot read seccomp actions file: %v", err)
	}
	// snapd reads the mounted file by splitting on single spaces, so the
	// file must already be in the canonical form of actions_avail: action
	// names separated by exactly one space, with at most one trailing
	// newline.
	contents := strings.TrimSuffix(string(data), "\n")
	if strings.ContainsAny(contents, "\t\n\v\f\r") || strings.Contains(contents, "  ") || strings.HasPrefix(contents, " ") || strings.HasSuffix(contents, " ") {
		return "", fmt.Errorf("cannot use seccomp actions file %q: actions must be separated by exactly one space", path)
	}
	if contents == "" {
		return "", fmt.Errorf("cannot use seccomp actions file %q: no actions listed", path)
	}
	return contents, nil
}

func prepareCore20Mountpoints(opts *preseedCoreOptions) (cleanupMounts func(), err error) {
	underPreseed := func(path string) string {
		return filepath.Join(opts.PreseedChrootDir, path)
	}

	underOverlay := func(path string) string {
		return filepath.Join(opts.SysfsOverlay, path)
	}

	if err := os.MkdirAll(filepath.Join(opts.WritableDir, "system-data", "etc"), 0755); err != nil {
		return nil, err
	}
	where := filepath.Join(snapdMountPath)
	if err := os.MkdirAll(where, 0755); err != nil {
		return nil, err
	}

	var mounted []string

	doUnmount := func(mnt string) {
		cmd := exec.Command("umount", mnt)
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(Stdout, "cannot unmount: %v\n'umount %s' failed with: %s", err, mnt, out)
		}
	}

	underWritable := func(path string) string {
		return filepath.Join(opts.WritableDir, path)
	}

	currentLink := underWritable("system-data/snap/snapd/current")
	currentSnapdMountPoint := underWritable("system-data/snap/snapd/preseeding")

	cleanupMounts = func() {
		path, err := os.Readlink(currentLink)
		if err == nil && path == "preseeding" {
			os.Remove(currentLink)
		}

		// unmount all the mounts but the first one, which is the base
		// and it is cleaned up last
		for i := len(mounted) - 1; i > 0; i-- {
			mnt := mounted[i]
			doUnmount(mnt)
		}

		entries, err := osutil.LoadMountInfo()
		if err != nil {
			fmt.Fprintf(Stdout, "cannot parse mount info when cleaning up mount points: %v", err)
			return
		}
		// cleanup after handle-writable-paths
		for _, ent := range entries {
			if ent.MountDir != opts.PreseedChrootDir && strings.HasPrefix(ent.MountDir, opts.PreseedChrootDir) {
				doUnmount(ent.MountDir)
			}
		}

		// finally, umount the base snap
		if len(mounted) > 0 {
			doUnmount(mounted[0])
		}

		// Remove mount point if empty
		os.Remove(currentSnapdMountPoint)
	}

	cleanupOnError := func() {
		if err == nil {
			return
		}

		if cleanupMounts != nil {
			cleanupMounts()
		}
	}
	defer cleanupOnError()

	mounts := [][]string{
		{"-o", "loop", opts.BaseSnapPath, opts.PreseedChrootDir},
		{"-o", "loop", opts.SnapdSnapPath, snapdMountPath},
		{"-t", "tmpfs", "tmpfs", underPreseed("run")},
		{"-t", "tmpfs", "tmpfs", underPreseed("var/tmp")},
		{"--bind", underPreseed("var/tmp"), underPreseed("tmp")},
		{"-t", "proc", "proc", underPreseed("proc")},
		{"-t", "sysfs", "sysfs", underPreseed("sys")},
		{"-t", "devtmpfs", "udev", underPreseed("dev")},
		{"-t", "securityfs", "securityfs", underPreseed("sys/kernel/security")},
		{"--bind", opts.WritableDir, underPreseed("writable")},
	}

	if opts.SysfsOverlay != "" {
		// bind mount only permitted directories under sys/class and sys/devices
		for _, dir := range permitedSysfsOverlays {
			info, err := os.Stat(underOverlay(dir))
			if err == nil && info.IsDir() {
				// ensure dir exists
				err := os.MkdirAll(underPreseed(dir), os.ModePerm)
				if err != nil {
					return nil, fmt.Errorf("cannot create overlay dir (%s): %v", underPreseed(dir), err)
				}
				mounts = append(mounts, []string{"--bind", underOverlay(dir), underPreseed(dir)})
			}
		}
	}

	var out []byte
	for _, mountArgs := range mounts {
		cmd := exec.Command("mount", mountArgs...)
		if out, err = cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("cannot prepare mountpoint in preseed mode: %v\n'mount %s' failed with: %s", err, strings.Join(mountArgs, " "), out)
		}
		mounted = append(mounted, mountArgs[len(mountArgs)-1])
	}

	if osutil.FileExists(underPreseed("/usr/lib/core/handle-writable-paths")) {
		cmd := exec.Command(underPreseed("/usr/lib/core/handle-writable-paths"), opts.PreseedChrootDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("handle-writable-paths failed with: %v\n%s", err, out)
		}
	} else if osutil.FileExists(underPreseed("/usr/lib/tmpfiles.d/core-writable.conf")) {
		cmd := exec.Command("systemd-tmpfiles", fmt.Sprintf("--root=%s", opts.PreseedChrootDir), "--create", "core-writable.conf")
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("systemd-tmpfiles failed with: %v\n%s", err, out)
		}
	}

	for _, dir := range []string{
		"etc/udev/rules.d", "etc/systemd/system", "etc/dbus-1/session.d",
		"etc/modprobe.d", "etc/modules-load.d",
		"var/lib/snapd/seed", "var/cache/snapd", "var/cache/apparmor",
		"var/snap", "snap", "var/lib/extrausers",
	} {
		if err = os.MkdirAll(filepath.Join(opts.WritableDir, dir), 0755); err != nil {
			return nil, err
		}
	}

	// because of the way snapd snap is built, we need the
	// 'current' symlink to exist when the snapd binary is
	// invoked, so that any runtime libraries will be correctly
	// resolved, so we bind-mount the snapd snap at a side
	// location, and create the symlink 'current' to point to that
	// location This symlink can then be easily replaced by snapd
	// as it preseeds the image
	if err := os.MkdirAll(filepath.Dir(currentLink), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(currentSnapdMountPoint, 0755); err != nil {
		return nil, err
	}
	if err := os.Symlink("preseeding", currentLink); err != nil {
		return nil, err
	}

	mounts = [][]string{
		{"--bind", underWritable("system-data/var/lib/snapd"), underPreseed("var/lib/snapd")},
		{"--bind", underWritable("system-data/var/cache/snapd"), underPreseed("var/cache/snapd")},
		{"--bind", underWritable("system-data/var/cache/apparmor"), underPreseed("var/cache/apparmor")},
		{"--bind", underWritable("system-data/var/snap"), underPreseed("var/snap")},
		{"--bind", underWritable("system-data/snap"), underPreseed("snap")},
		{"--bind", underWritable("system-data/etc/systemd"), underPreseed("etc/systemd")},
		{"--bind", underWritable("system-data/etc/dbus-1"), underPreseed("etc/dbus-1")},
		{"--bind", underWritable("system-data/etc/udev/rules.d"), underPreseed("etc/udev/rules.d")},
		{"--bind", underWritable("system-data/etc/modules-load.d"), underPreseed("etc/modules-load.d")},
		{"--bind", underWritable("system-data/etc/modprobe.d"), underPreseed("etc/modprobe.d")},
		{"--bind", underWritable("system-data/var/lib/extrausers"), underPreseed("var/lib/extrausers")},
		{"--bind", filepath.Join(snapdMountPath, "/usr/lib/snapd"), underPreseed("/usr/lib/snapd")},
		{"--bind", snapdMountPath, underPreseed("/snap/snapd/preseeding")},
		{"--bind", filepath.Join(opts.PrepareImageDir, "system-seed"), underPreseed("var/lib/snapd/seed")},
	}

	if opts.AppArmorKernelFeaturesDir != "" {
		mounts = append(mounts, []string{"--bind", opts.AppArmorKernelFeaturesDir, underPreseed("sys/kernel/security/apparmor/features")})
	}

	if opts.SeccompActionsFile != "" {
		mounts = append(mounts, []string{"--bind", opts.SeccompActionsCopyPath, underPreseed(seccompActionsAvailPath)})
	}

	for _, mountArgs := range mounts {
		cmd := exec.Command("mount", mountArgs...)
		if out, err = cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("cannot prepare mountpoint in preseed mode: %v\n'mount %s' failed with: %s", err, strings.Join(mountArgs, " "), out)
		}
		mounted = append(mounted, mountArgs[len(mountArgs)-1])
	}

	return cleanupMounts, nil
}

func systemForPreseeding(systemsDir string) (label string, err error) {
	systemLabels, err := filepath.Glob(filepath.Join(systemsDir, "systems", "*"))
	if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("cannot list available systems: %v", err)
	}
	if len(systemLabels) != 1 {
		return "", fmt.Errorf("expected a single system for preseeding, found %d", len(systemLabels))
	}
	return filepath.Base(systemLabels[0]), nil
}

var makePreseedTempDir = func() (string, error) {
	return os.MkdirTemp("", "preseed-")
}

var makeWritableTempDir = func() (string, error) {
	return os.MkdirTemp("", "writable-")
}

func prepareCore20Chroot(opts *CoreOptions) (popts *preseedCoreOptions, cleanup func(), err error) {
	popts = &preseedCoreOptions{
		CoreOptions: *opts,
	}
	sysDir := filepath.Join(opts.PrepareImageDir, "system-seed")
	popts.SystemLabel, err = systemForPreseeding(sysDir)
	if err != nil {
		return nil, nil, err
	}
	popts.SnapdSnapPath, popts.BaseSnapPath, err = systemSnapFromSeed(sysDir, popts.SystemLabel)
	if err != nil {
		return nil, nil, err
	}

	if popts.SnapdSnapPath == "" {
		return nil, nil, fmt.Errorf("snapd snap not found")
	}
	if popts.BaseSnapPath == "" {
		return nil, nil, fmt.Errorf("base snap not found")
	}

	popts.PreseedChrootDir, err = makePreseedTempDir()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot prepare uc20 chroot: %v", err)
	}
	popts.WritableDir, err = makeWritableTempDir()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot prepare uc20 chroot: %v", err)
	}

	if opts.SeccompActionsFile != "" {
		// bind-mount a copy with canonical contents rather than the file
		// itself; the copy must live outside PreseedChrootDir, over which
		// the base snap is mounted, and outside WritableDir/system-data,
		// which is packed into the preseed artifact. It is removed with
		// WritableDir.
		popts.SeccompActionsCopyPath = filepath.Join(popts.WritableDir, "seccomp-actions")
		actions, err := readSeccompActions(opts.SeccompActionsFile)
		if err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(popts.SeccompActionsCopyPath, []byte(actions+"\n"), 0644); err != nil {
			return nil, nil, fmt.Errorf("cannot copy seccomp actions file: %v", err)
		}
	}

	cleanupMounts, err := prepareCore20Mountpoints(popts)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot prepare uc20 mountpoints: %v", err)
	}

	cleanup = func() {
		cleanupMounts()
		if err := os.RemoveAll(popts.PreseedChrootDir); err != nil {
			fmt.Fprintf(Stdout, "%v", err)
		}
		if err := os.RemoveAll(popts.WritableDir); err != nil {
			fmt.Fprintf(Stdout, "%v", err)
		}
		if err := os.RemoveAll(snapdMountPath); err != nil {
			fmt.Fprintf(Stdout, "%v", err)
		}
	}

	if opts.SeccompActionsFile != "" {
		// preseeding runs snapd from the snapd snap of the seed, so it is
		// the one that has to support the seccomp actions file
		snapdInfoDir := filepath.Join(snapdMountPath, dirs.CoreLibExecDir)
		ver, _, err := snapdtool.SnapdVersionFromInfoFile(snapdInfoDir)
		if err == nil {
			err = checkSeccompActionsSupport(ver)
		}
		if err != nil {
			cleanup()
			return nil, nil, err
		}
	}

	return popts, cleanup, nil
}

func mountSnapdSnap(rootDir string, coreSnapPath string) (cleanup func(), err error) {
	// create mountpoint for core/snapd
	where := filepath.Join(rootDir, snapdMountPath)
	if err := os.MkdirAll(where, 0755); err != nil {
		return nil, err
	}

	removeMountpoint := func() {
		if err := os.Remove(where); err != nil {
			fmt.Fprintf(Stderr, "%v", err)
		}
	}

	fstype, fsopts := squashfs.FsType()
	mountArgs := []string{"-t", fstype, "-o", strings.Join(fsopts, ","), coreSnapPath, where}
	cmd := exec.Command("mount", mountArgs...)
	if out, err := cmd.CombinedOutput(); err != nil {
		removeMountpoint()
		return nil, fmt.Errorf("cannot mount %s at %s in preseed mode: %v\n'mount %s' failed with: %s", coreSnapPath, where, err, strings.Join(mountArgs, " "), out)
	}

	unmount := func() {
		fmt.Fprintf(Stdout, "unmounting: %s\n", where)
		cmd := exec.Command("umount", where)
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(Stderr, "%v", err)
		}
	}

	return func() {
		unmount()
		removeMountpoint()
	}, nil
}

func getSnapdVersion(rootDir, label string) (string, error) {
	coreSnapPath, _, err := systemSnapFromSeed(dirs.SnapSeedDirUnder(rootDir), label)
	if err != nil {
		return "", err
	}

	cleanup, err := mountSnapdSnap(rootDir, coreSnapPath)
	if err != nil {
		return "", err
	}
	defer cleanup()

	snapdInfoDir := filepath.Join(rootDir, snapdMountPath, dirs.CoreLibExecDir)
	ver, _, err := snapdtool.SnapdVersionFromInfoFile(snapdInfoDir)

	if err != nil {
		return "", err
	}

	return ver, nil
}

// chrootSeccompActionsPath is where the seccomp actions of the target kernel
// are copied to inside the chroot.
const chrootSeccompActionsPath = "/tmp/snapd-preseed-seccomp-actions"

// writeSeccompActionsCopy writes the seccomp actions of the target kernel
// into the chroot at chrootSeccompActionsPath. It must be called from inside
// the chroot (rootDir is then the root of the chroot, or "/"). The file is
// created exclusively, so an existing file is never truncated; if it cannot
// be written completely, the newly created file is removed again.
func writeSeccompActionsCopy(rootDir, seccompActions string) error {
	path := filepath.Join(rootDir, chrootSeccompActionsPath)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("cannot copy seccomp actions into the chroot: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return fmt.Errorf("cannot copy seccomp actions into the chroot: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(seccompActions + "\n"); err != nil {
		os.Remove(path)
		return fmt.Errorf("cannot copy seccomp actions into the chroot: %v", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return fmt.Errorf("cannot copy seccomp actions into the chroot: %v", err)
	}
	return nil
}

// prepareClassicChroot chroots into preseedChroot and prepares it for running
// snapd in preseed mode. If seccompActions is set, it is written into the
// chroot and bind-mounted over the chroot's actions_avail, so that snapd and
// the tools it runs use the seccomp actions of the target kernel.
func prepareClassicChroot(preseedChroot string, reset bool, label string, seccompActions string) (*targetSnapdInfo, func(), error) {
	if err := syscallChroot(preseedChroot); err != nil {
		return nil, nil, fmt.Errorf("cannot chroot into %s: %v", preseedChroot, err)
	}

	logger.Debugf("inside chroot: %s", preseedChroot)

	if err := os.Chdir("/"); err != nil {
		return nil, nil, fmt.Errorf("cannot chdir to /: %v", err)
	}

	// GlobalRootDir is now relative to chroot env. We assume all paths
	// inside the chroot to be identical with the host.
	rootDir := dirs.GlobalRootDir
	if rootDir == "" {
		rootDir = "/"
	}

	cleanups := []func(){}
	cleanup := func() {
		for _, c := range cleanups {
			c()
		}
	}
	addCleanup := func(fun func()) {
		cleanups = append([]func(){fun}, cleanups...)
	}
	defer func() {
		cleanup()
	}()

	// The best would have been to check if /proc is a mountpoint.
	// But we would need /proc/self/mountinfo for that.
	if !osutil.FileExists(filepath.Join(rootDir, "/proc/self/cmdline")) {
		cmd := exec.Command("mount", "-t", "proc", "none", filepath.Join(rootDir, "/proc"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("Cannot mount proc and /proc is not available: %s\nOutput: %s", err, out)
		}
		addCleanup(func() {
			cmd := exec.Command("umount", filepath.Join(rootDir, "/proc"))
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(Stdout, "cannot unmount /proc: %s\noutput: %s\n", err, out)
			}
		})
	}

	// We need loop devices to work to be able to mount the snap.
	if !osutil.FileExists(filepath.Join(rootDir, "/dev/loop-control")) {
		cmd := exec.Command("mount", "-t", "devtmpfs", "none", filepath.Join(rootDir, "/dev"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("Cannot mount devtmpfs and /dev/loop-control not available: %s\nOutput: %s", err, out)
		}
		addCleanup(func() {
			cmd := exec.Command("umount", "--lazy", filepath.Join(rootDir, "/dev"))
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(Stdout, "cannot unmount /dev: %s\noutput: %s\n", err, out)
			}
		})
	}

	coreSnapPath, _, err := systemSnapFromSeed(dirs.SnapSeedDirUnder(rootDir), label)
	if err != nil {
		return nil, nil, err
	}

	unmountSnapd, err := mountSnapdSnap(rootDir, coreSnapPath)
	if err != nil {
		return nil, nil, err
	}
	addCleanup(unmountSnapd)

	// because of the way snapd snap is built, we need the
	// 'current' symlink to exist when the snapd binary is
	// invoked, so that any runtime libraries will be correctly
	// resolved, so we bind-mount the snapd snap at a side
	// location, and create the symlink 'current' to point to that
	// location This symlink can then be easily replaced by snapd
	// as it preseeds the image
	currentLink := filepath.Join(rootDir, "snap/snapd/current")
	if err := os.MkdirAll(filepath.Dir(currentLink), 0755); err != nil {
		return nil, nil, err
	}
	if reset {
		os.Remove(currentLink)
	}
	if err := os.Symlink(snapdMountPath, currentLink); err != nil {
		return nil, nil, err
	}
	addCleanup(func() {
		path, err := os.Readlink(currentLink)
		if err == nil && path == snapdMountPath {
			os.Remove(currentLink)
		}
	})

	targetSnapd, err := chooseTargetSnapdVersion()
	if err != nil {
		return nil, nil, err
	}

	if seccompActions != "" {
		if err := checkSeccompActionsSupport(targetSnapd.version); err != nil {
			return nil, nil, err
		}

		// write the copy from inside the chroot, so that a symlink planted
		// in the image cannot redirect the write to a host file; create it
		// exclusively, so an existing file is never truncated
		if err := writeSeccompActionsCopy(rootDir, seccompActions); err != nil {
			return nil, nil, err
		}
		addCleanup(func() {
			if err := os.Remove(filepath.Join(rootDir, chrootSeccompActionsPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				fmt.Fprintf(Stdout, "cannot remove seccomp actions copy: %v\n", err)
			}
		})

		// If /proc in the chroot is a bind mount of the host's /proc, it
		// is usually shared with it, and mounts made on top of it would
		// propagate to the host's /proc. Make it receive mounts only first,
		// so that mounts no longer propagate from it to the host, while it
		// still receives mounts from there. This is not undone in cleanup: a
		// mount cannot be put back into its old peer group.
		procPath := filepath.Join(rootDir, "/proc")
		cmd := exec.Command("mount", "--make-slave", procPath) // wokeignore:rule=slave
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("cannot stop mount propagation from /proc: %v\noutput: %s", err, out)
		}

		// Mount a procfs of our own over whatever is mounted at /proc, to
		// hold the bind mount over actions_avail below. Unmounting the
		// procfs again in cleanup reveals the mount below.
		cmd = exec.Command("mount", "-t", "proc", "none", procPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("cannot mount proc: %v\noutput: %s", err, out)
		}
		addCleanup(func() {
			cmd := exec.Command("umount", procPath)
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(Stdout, "cannot unmount /proc: %s\noutput: %s\n", err, out)
			}
		})

		cmd = exec.Command("mount", "--bind", filepath.Join(rootDir, chrootSeccompActionsPath), filepath.Join(rootDir, seccompActionsAvailPath))
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, nil, fmt.Errorf("cannot bind mount seccomp actions: %v\noutput: %s", err, out)
		}
		addCleanup(func() {
			cmd := exec.Command("umount", filepath.Join(rootDir, seccompActionsAvailPath))
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(Stdout, "cannot unmount seccomp actions: %s\noutput: %s\n", err, out)
			}
		})
	}

	stolenCleanup := cleanup
	cleanup = func() {}
	return targetSnapd, stolenCleanup, nil
}

type preseedFilePatterns struct {
	Exclude []string `json:"exclude"`
	Include []string `json:"include"`
}

func createPreseedArtifact(opts *preseedCoreOptions) (digest []byte, err error) {
	artifactPath := filepath.Join(opts.PrepareImageDir, "system-seed", "systems", opts.SystemLabel, "preseed.tgz")
	systemData := filepath.Join(opts.WritableDir, "system-data")

	patternsFile := filepath.Join(opts.PreseedChrootDir, "usr/lib/snapd/preseed.json")
	pf, err := os.Open(patternsFile)
	if err != nil {
		return nil, err
	}
	defer pf.Close()

	var patterns preseedFilePatterns
	dec := json.NewDecoder(pf)
	if err := dec.Decode(&patterns); err != nil {
		return nil, err
	}

	args := []string{"-czf", artifactPath, "-p", "-C", systemData}
	for _, excl := range patterns.Exclude {
		args = append(args, "--exclude", excl)
	}
	for _, incl := range patterns.Include {
		// tar doesn't support globs for files to include, since we are not using shell we need to
		// handle globs explicitly.
		matches, err := filepath.Glob(filepath.Join(systemData, incl))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			relPath, err := filepath.Rel(systemData, m)
			if err != nil {
				return nil, err
			}
			args = append(args, relPath)
		}
	}

	cmd := exec.Command("tar", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%v (%s)", err, out)
	}

	sha3_384, _, err := osutil.FileDigest(artifactPath, crypto.SHA3_384)
	return sha3_384, err
}

// runPreseedMode runs snapd in a preseed mode. It assumes running in a chroot.
// The chroot is expected to be set-up and ready to use (critical system directories mounted).
func runPreseedMode(preseedChroot string, targetSnapd *targetSnapdInfo, hybrid bool) error {
	// run snapd in preseed mode
	cmd := exec.Command(targetSnapd.path)
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "SNAPD_PRESEED=1")
	if hybrid {
		cmd.Env = append(cmd.Env, "SNAPD_PRESEED_HYBRID=1")
	}
	cmd.Stderr = Stderr
	cmd.Stdout = Stdout

	// note, snapdPath is relative to preseedChroot
	fmt.Fprintf(Stdout, "starting to preseed root: %s\nusing snapd binary: %s (%s)\n", preseedChroot, targetSnapd.path, targetSnapd.version)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("error running snapd in preseed mode: %v\n", err)
	}

	return nil
}

func reexecReset(preseedChroot string, targetSnapd *targetSnapdInfo) error {
	cmd := exec.Command(targetSnapd.preseedPath, "--reset-chroot")
	cmd.Env = os.Environ()
	cmd.Stderr = Stderr
	cmd.Stdout = Stdout

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("Error while re-executing snap-preseed --reset: %v\n", err)
	}

	return nil
}

func runUC20PreseedMode(opts *preseedCoreOptions) error {
	cmd := exec.Command("chroot", opts.PreseedChrootDir, "/usr/lib/snapd/snapd")
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, "SNAPD_PRESEED=1")
	cmd.Stderr = Stderr
	cmd.Stdout = Stdout
	fmt.Fprintf(Stdout, "starting to preseed UC20+ system: %s\n", opts.PreseedChrootDir)

	if err := cmd.Run(); err != nil {
		var errno syscall.Errno
		if errors.As(err, &errno) && errno == syscall.ENOEXEC {
			return fmt.Errorf(`error running snapd, please try installing the "qemu-user-static" package: %v`, err)
		}

		return fmt.Errorf("error running snapd in preseed mode: %v\n", err)
	}

	digest, err := createPreseedArtifact(opts)
	if err != nil {
		return fmt.Errorf("cannot create preseed.tgz: %v", err)
	}

	if err := writePreseedAssertion(digest, opts); err != nil {
		return fmt.Errorf("cannot create preseed assertion: %v", err)
	}

	return nil
}

// Core20 runs preseeding of UC20 system prepared by prepare-image in prepareImageDir
// and stores the resulting preseed preseed.tgz file in system-seed/systems/<systemlabel>/preseed.tgz.
func Core20(opts *CoreOptions) error {
	var err error
	opts.PrepareImageDir, err = filepath.Abs(opts.PrepareImageDir)
	if err != nil {
		return err
	}

	// validate the actions file before setting up the chroot, so that a bad
	// file fails without creating any mounts
	if opts.SeccompActionsFile != "" {
		if _, err := readSeccompActions(opts.SeccompActionsFile); err != nil {
			return err
		}
	}

	popts, cleanup, err := prepareCore20Chroot(opts)
	if err != nil {
		return err
	}
	defer cleanup()

	return runUC20PreseedMode(popts)
}

func classicLikePreseed(chrootDir, label string, opts *ClassicOptions) error {
	var err error
	chrootDir, err = filepath.Abs(chrootDir)
	if err != nil {
		return err
	}

	var seccompActionsFile string
	if opts != nil {
		seccompActionsFile = opts.SeccompActionsFile
	}

	// validate the seccomp actions of the target kernel up front
	var seccompActions string
	if seccompActionsFile != "" {
		seccompActions, err = readSeccompActions(seccompActionsFile)
		if err != nil {
			return err
		}
	}

	if err := checkChroot(chrootDir); err != nil {
		return fmt.Errorf("chroot verification failed: %w", err)
	}

	// XXX: if prepareClassicChroot & runPreseedMode were refactored to
	// use "chroot" inside runPreseedMode (and not syscall.Chroot at the
	// beginning of prepareClassicChroot), then we could have a single
	// runPreseedMode/runUC20PreseedMode function that handles both classic
	// and core20.
	const reset = false
	targetSnapd, cleanup, err := prepareClassicChroot(chrootDir, reset, label, seccompActions)
	if err != nil {
		return fmt.Errorf("cannot prepare chroot: %w", err)
	}
	defer cleanup()

	// executing inside the chroot
	hybrid := label != ""
	return runPreseedMode(chrootDir, targetSnapd, hybrid)
}

// Classic runs preseeding of a classic ubuntu system pointed by chrootDir.
// opts can be nil.
func Classic(chrootDir string, opts *ClassicOptions) error {
	const label = ""
	return classicLikePreseed(chrootDir, label, opts)
}

// Hybrid runs preseeding of a hybrid classic ubuntu system with core boot
// components pointed by chrootDir and identified by a given system label.
// opts can be nil.
func Hybrid(chrootDir, label string, opts *ClassicOptions) error {
	return classicLikePreseed(chrootDir, label, opts)
}

func classicLikeReset(chrootDir, label string) error {
	var err error
	chrootDir, err = filepath.Abs(chrootDir)
	if err != nil {
		return err
	}

	snapdVersion, err := getSnapdVersion(chrootDir, label)
	if err != nil {
		return err
	}
	res, err := strutil.VersionCompare(snapdVersion, snapdPreseedResetReexec)
	if err != nil {
		return err
	}
	if res < 0 {
		return ResetPreseededChroot(chrootDir)
	}

	const reset = true
	targetSnapd, cleanup, err := prepareClassicChroot(chrootDir, reset, label, "")
	if err != nil {
		return err
	}
	defer cleanup()

	return reexecReset(chrootDir, targetSnapd)
}

func ClassicReset(chrootDir string) error {
	const label = ""
	return classicLikeReset(chrootDir, label)
}

func HybridReset(chrootDir, label string) error {
	logger.Debugf("reset hybrid %q", label)
	return classicLikeReset(chrootDir, label)
}

func MockSyscallChroot(f func(string) error) (restore func()) {
	osutil.MustBeTestBinary("mocking can be done only in tests")

	oldSyscallChroot := syscallChroot
	syscallChroot = f
	return func() { syscallChroot = oldSyscallChroot }
}

func MockSnapdMountPath(path string) (restore func()) {
	osutil.MustBeTestBinary("mocking can be done only in tests")

	oldMountPath := snapdMountPath
	snapdMountPath = path
	return func() { snapdMountPath = oldMountPath }
}

func MockSystemSnapFromSeed(f func(rootDir, sysLabel string) (string, string, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking can be done only in tests")

	oldSystemSnapFromSeed := systemSnapFromSeed
	systemSnapFromSeed = f
	return func() { systemSnapFromSeed = oldSystemSnapFromSeed }
}

func MockMakePreseedTempDir(f func() (string, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking can be done only in tests")

	old := makePreseedTempDir
	makePreseedTempDir = f
	return func() {
		makePreseedTempDir = old
	}
}

func MockMakeWritableTempDir(f func() (string, error)) (restore func()) {
	osutil.MustBeTestBinary("mocking can be done only in tests")

	old := makeWritableTempDir
	makeWritableTempDir = f
	return func() {
		makeWritableTempDir = old
	}
}
