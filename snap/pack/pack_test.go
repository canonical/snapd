// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2014-2016 Canonical Ltd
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

package pack_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/dirs"

	// for SanitizePlugsSlots
	_ "github.com/snapcore/snapd/interfaces/builtin"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/pack"
	"github.com/snapcore/snapd/snap/squashfs"
	"github.com/snapcore/snapd/testutil"
)

func Test(t *testing.T) { TestingT(t) }

type packSuite struct {
	testutil.BaseTest
}

var _ = Suite(&packSuite{})

func (s *packSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)

	// chdir into a tempdir
	pwd, err := os.Getwd()
	c.Assert(err, IsNil)
	s.AddCleanup(func() { os.Chdir(pwd) })
	err = os.Chdir(c.MkDir())
	c.Assert(err, IsNil)

	// use fake root
	dirs.SetRootDir(c.MkDir())
}

func (s *packSuite) TearDownTest(c *C) {
	s.BaseTest.TearDownTest(c)
}

func makeExampleSnapSourceDir(c *C, snapYamlContent string) string {
	tempdir := c.MkDir()
	c.Assert(os.Chmod(tempdir, 0755), IsNil)

	// use meta/snap.yaml
	metaDir := filepath.Join(tempdir, "meta")
	err := os.Mkdir(metaDir, 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(filepath.Join(metaDir, "snap.yaml"), []byte(snapYamlContent), 0644)
	c.Assert(err, IsNil)

	const helloBinContent = `#!/bin/sh
printf "hello world"
`

	// an example binary
	binDir := filepath.Join(tempdir, "bin")
	err = os.Mkdir(binDir, 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(filepath.Join(binDir, "hello-world"), []byte(helloBinContent), 0755)
	c.Assert(err, IsNil)

	// unusual permissions for dir
	tmpDir := filepath.Join(tempdir, "tmp")
	err = os.Mkdir(tmpDir, 0755)
	c.Assert(err, IsNil)
	// avoid umask
	err = os.Chmod(tmpDir, 01777)
	c.Assert(err, IsNil)

	// and file
	someFile := filepath.Join(tempdir, "file-with-perm")
	err = os.WriteFile(someFile, []byte(""), 0666)
	c.Assert(err, IsNil)
	err = os.Chmod(someFile, 0666)
	c.Assert(err, IsNil)

	// an example symlink
	err = os.Symlink("bin/hello-world", filepath.Join(tempdir, "symlink"))
	c.Assert(err, IsNil)

	return tempdir
}

func makeExampleComponentSourceDir(c *C, componentYaml string) string {
	tempdir := c.MkDir()
	c.Assert(os.Chmod(tempdir, 0755), IsNil)

	// use meta/snap.yaml
	metaDir := filepath.Join(tempdir, "meta")
	err := os.Mkdir(metaDir, 0755)
	c.Assert(err, IsNil)
	err = os.WriteFile(filepath.Join(metaDir, "component.yaml"), []byte(componentYaml), 0644)
	c.Assert(err, IsNil)
	return tempdir
}

func (s *packSuite) TestPackNoManifestFails(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")
	c.Assert(os.Remove(filepath.Join(sourceDir, "meta", "snap.yaml")), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, `.*/meta/snap\.yaml: no such file or directory`)
}

func (s *packSuite) TestPackInfoFromSnapYamlFails(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
no-colon
`)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, `cannot parse snap.yaml: yaml: line 4: could not find expected ':'`)
}

func (s *packSuite) TestPackInvalidUbuntuCoreTracksFails(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: snapd
version: 1.0
type: snapd
snapd-info:
  ubuntu-core-tracks:
    "18":
      latest: "18/stable"
`)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, `invalid ubuntu-core-tracks: target track "18/stable" for boot base version 18 is not a track-only channel`)
}

func (s *packSuite) TestPackSnapdInfoOnAppFails(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 1.0
snapd-info:
  ubuntu-core-tracks:
    "18":
      latest: "18"
`)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, `cannot specify snapd-info except on the snapd snap`)
}

func (s *packSuite) TestPackComponentBadName(c *C) {
	sourceDir := makeExampleComponentSourceDir(c, "{component: hello, version: 0}")
	pathName, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(pathName, Equals, "")
	c.Assert(err.Error(), Equals, `cannot parse component.yaml: incorrect component name "hello"`)
}

func (s *packSuite) TestPackComponentBadYaml(c *C) {
	sourceDir := makeExampleComponentSourceDir(c, "...")
	pathName, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(pathName, Equals, "")
	c.Assert(err.Error(), Equals, `cannot parse component.yaml: yaml: did not find expected node content`)
}

func (s *packSuite) TestPackMissingAppFails(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)
	c.Assert(os.Remove(filepath.Join(sourceDir, "bin", "hello-world")), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Check(err, testutil.ErrorIs, snap.ErrMissingPaths)
	c.Assert(err, ErrorMatches, `snap is unusable due to missing files: path "bin/hello-world" does not exist`)
}

func (s *packSuite) TestPackKernelModulesComponentNeedsKernelVersion(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: pc-kernel
version: 1
type: kernel
components:
  drivers:
    type: kernel-modules
`)

	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, `kernel snap with kernel-modules components must contain a modules/<kernel-version> directory`)

	c.Assert(os.MkdirAll(filepath.Join(sourceDir, "modules", "5.15.0-78-generic"), 0755), IsNil)
	var output bytes.Buffer
	c.Assert(pack.CheckSkeleton(&output, sourceDir), IsNil)
}

func (s *packSuite) TestPackKernelGadgetOSAppWithConfigureHookHappy(c *C) {
	for _, snapType := range []string{"kernel", "gadget", "os", "app"} {
		snapYaml := fmt.Sprintf(`name: %[1]s
version: 0
type: %[1]s`, snapType)
		sourceDir := makeExampleSnapSourceDir(c, snapYaml)
		c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", "configure"), []byte("#!/bin/sh"), 0755), IsNil)
		_, err := pack.Pack(sourceDir, pack.Defaults)
		c.Assert(err, IsNil)
	}
}

func (s *packSuite) TestPackKernelGadgetAppWithDefaultConfigureAndConfigureHookHappy(c *C) {
	for _, snapType := range []string{"kernel", "gadget", "app"} {
		snapYaml := fmt.Sprintf(`name: %[1]s
version: 0
type: %[1]s`, snapType)
		sourceDir := makeExampleSnapSourceDir(c, snapYaml)
		configureHooks := []string{"default-configure", "configure"}
		c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
		for _, hook := range configureHooks {
			c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", hook), []byte("#!/bin/sh"), 0755), IsNil)
		}
		_, err := pack.Pack(sourceDir, pack.Defaults)
		c.Assert(err, IsNil)
	}
}

func (s *packSuite) TestPackSnapdBaseWithConfigureHookError(c *C) {
	for _, snapType := range []string{"snapd", "base"} {
		snapYaml := fmt.Sprintf(`name: %[1]s
version: 0
type: %[1]s`, snapType)
		sourceDir := makeExampleSnapSourceDir(c, snapYaml)
		c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", "configure"), []byte("#!/bin/sh"), 0755), IsNil)
		_, err := pack.Pack(sourceDir, pack.Defaults)
		c.Check(err, ErrorMatches, fmt.Sprintf(`cannot validate snap %[1]q: cannot specify "configure" hook for %[1]q snap %[1]q`, snapType))
	}
}

func (s *packSuite) TestPackSnapdBaseOSWithDefaultConfigureHookError(c *C) {
	for _, snapType := range []string{"snapd", "base", "os"} {
		snapYaml := fmt.Sprintf(`name: %[1]s
version: 0
type: %[1]s`, snapType)
		sourceDir := makeExampleSnapSourceDir(c, snapYaml)
		c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
		c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", "default-configure"), []byte("#!/bin/sh"), 0755), IsNil)
		_, err := pack.Pack(sourceDir, pack.Defaults)
		// an error due to a prohibited hook for the snap type takes precedence over the
		// error for missing a configure hook when default-configure is present
		c.Check(err, ErrorMatches, fmt.Sprintf(`cannot validate snap %[1]q: cannot specify "default-configure" hook for %[1]q snap %[1]q`, snapType))
	}
}

func (s *packSuite) TestPackDefaultConfigureWithoutConfigureError(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)
	c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", "default-configure"), []byte("#!/bin/sh"), 0755), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Check(err, ErrorMatches, `cannot validate snap "hello": cannot specify "default-configure" hook without "configure" hook`)
}

func (s *packSuite) TestPackConfigureHooksPermissionsError(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)
	c.Assert(os.Mkdir(filepath.Join(sourceDir, "meta", "hooks"), 0755), IsNil)
	configureHooks := []string{"configure", "default-configure"}
	for _, hook := range configureHooks {
		c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "hooks", hook), []byte("#!/bin/sh"), 0644), IsNil)
		_, err := pack.Pack(sourceDir, pack.Defaults)
		c.Check(err, testutil.ErrorIs, snap.ErrBadModes)
		c.Check(err, ErrorMatches, fmt.Sprintf(`snap is unusable due to bad permissions: "meta/hooks/%s" should be executable, and isn't: -rw-r--r--`, hook))
		// Fix hook error to catch next hook's error
		c.Assert(os.Chmod(filepath.Join(sourceDir, "meta", "hooks", hook), 0755), IsNil)
	}
}

func (s *packSuite) TestPackSnapshotYamlExcludePathError(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)

	invalidSnapshotYaml := `exclude:
    - $SNAP_DATA/one
    - $SNAP_UNKNOWN_DIR/two
`
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "snapshots.yaml"), []byte(invalidSnapshotYaml), 0444), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, ErrorMatches, "snapshot exclude path must start with one of.*")
}

func (s *packSuite) TestPackSnapshotYamlPermissionsError(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)

	invalidSnapshotYaml := `exclude:
    - $SNAP_DATA/one
    - $SNAP_COMMON/two
`
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "snapshots.yaml"), []byte(invalidSnapshotYaml), 0411), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Check(err, testutil.ErrorIs, snap.ErrBadModes)
	c.Assert(err, ErrorMatches, `snap is unusable due to bad permissions: "meta/snapshots.yaml" should be world-readable, and isn't: -r----x--x`)
}

func (s *packSuite) TestPackSnapshotYamlHappy(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
`)

	invalidSnapshotYaml := `exclude:
    - $SNAP_DATA/one
    - $SNAP_COMMON/two
`
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "meta", "snapshots.yaml"), []byte(invalidSnapshotYaml), 0444), IsNil)
	_, err := pack.Pack(sourceDir, pack.Defaults)
	c.Assert(err, IsNil)
}

func (s *packSuite) TestValidateMissingAppFailsWithErrMissingPaths(c *C) {
	var buf bytes.Buffer
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
apps:
 foo:
  command: bin/hello-world
  plugs: [potato]
`)
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, IsNil)
	c.Check(buf.String(), Equals, "snap \"hello\" has bad plugs or slots: potato (unknown interface \"potato\")\n")

	buf.Reset()
	c.Assert(os.Remove(filepath.Join(sourceDir, "bin", "hello-world")), IsNil)

	err = pack.CheckSkeleton(&buf, sourceDir)
	c.Check(err, testutil.ErrorIs, snap.ErrMissingPaths)
	c.Assert(err, ErrorMatches, `snap is unusable due to missing files: path "bin/hello-world" does not exist`)
	c.Check(buf.String(), Equals, "")
}

func (s *packSuite) TestPackExcludesBackups(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")
	target := c.MkDir()
	// add a backup file
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "foo~"), []byte("hi"), 0755), IsNil)
	snapfile, err := pack.Pack(sourceDir, &pack.Options{TargetDir: c.MkDir()})
	c.Assert(err, IsNil)
	c.Assert(squashfs.New(snapfile).Unpack("*", target), IsNil)

	cmd := exec.Command("diff", "-qr", sourceDir, target)
	cmd.Env = append(cmd.Env, "LANG=C")
	out, err := cmd.Output()
	c.Check(err, NotNil)
	c.Check(string(out), Matches, `(?m)Only in \S+: foo~`)
}

func (s *packSuite) TestPackExcludesTopLevelDEBIAN(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")
	target := c.MkDir()
	// add a toplevel DEBIAN
	c.Assert(os.MkdirAll(filepath.Join(sourceDir, "DEBIAN", "foo"), 0755), IsNil)
	// and a non-toplevel DEBIAN
	c.Assert(os.MkdirAll(filepath.Join(sourceDir, "bar", "DEBIAN", "baz"), 0755), IsNil)
	snapfile, err := pack.Pack(sourceDir, &pack.Options{TargetDir: c.MkDir()})
	c.Assert(err, IsNil)
	c.Assert(squashfs.New(snapfile).Unpack("*", target), IsNil)
	cmd := exec.Command("diff", "-qr", sourceDir, target)
	cmd.Env = append(cmd.Env, "LANG=C")
	out, err := cmd.Output()
	c.Check(err, NotNil)
	c.Check(string(out), Matches, `(?m)Only in \S+: DEBIAN`)
	// but *only one* DEBIAN is skipped
	c.Check(strings.Count(string(out), "Only in"), Equals, 1)
}

func (s *packSuite) TestPackExcludesWholeDirs(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")
	target := c.MkDir()
	// add a file inside a skipped dir
	c.Assert(os.Mkdir(filepath.Join(sourceDir, ".bzr"), 0755), IsNil)
	c.Assert(os.WriteFile(filepath.Join(sourceDir, ".bzr", "foo"), []byte("hi"), 0755), IsNil)
	snapfile, err := pack.Pack(sourceDir, &pack.Options{TargetDir: c.MkDir()})
	c.Assert(err, IsNil)
	c.Assert(squashfs.New(snapfile).Unpack("*", target), IsNil)
	out, _ := exec.Command("find", sourceDir).Output()
	c.Check(string(out), Not(Equals), "")
	cmd := exec.Command("diff", "-qr", sourceDir, target)
	cmd.Env = append(cmd.Env, "LANG=C")
	out, err = cmd.Output()
	c.Check(err, NotNil)
	c.Check(string(out), Matches, `(?m)Only in \S+: \.bzr`)
}

func (s *packSuite) TestDebArchitecture(c *C) {
	c.Check(pack.DebArchitecture(&snap.Info{Architectures: []string{"foo"}}), Equals, "foo")
	c.Check(pack.DebArchitecture(&snap.Info{Architectures: []string{"foo", "bar"}}), Equals, "multi")
	c.Check(pack.DebArchitecture(&snap.Info{Architectures: nil}), Equals, "all")
}

func (s *packSuite) TestPackComponentSimple(c *C) {
	sourceDir := makeExampleComponentSourceDir(c, `component: hello+test
type: standard
version: 1.0.1
`)

	outputDir := filepath.Join(c.MkDir(), "output")
	absSnapFile := filepath.Join(c.MkDir(), "foo.comp")

	type T struct {
		outputDir, filename, expected string
	}

	table := []T{
		// no output dir, no filename -> default in .
		{"", "", "hello+test_1.0.1.comp"},
		// no output dir, relative filename -> filename in .
		{"", "foo.comp", "foo.comp"},
		// no putput dir, absolute filename -> absolute filename
		{"", absSnapFile, absSnapFile},
		// output dir, no filename -> default in outputdir
		{outputDir, "", filepath.Join(outputDir, "hello+test_1.0.1.comp")},
		// output dir, relative filename -> filename in outputDir
		{filepath.Join(outputDir, "inner"), "../foo.comp", filepath.Join(outputDir, "foo.comp")},
		// output dir, absolute filename -> absolute filename
		{outputDir, absSnapFile, absSnapFile},
	}

	for i, t := range table {
		comm := Commentf("%d", i)
		resultSnap, err := pack.Pack(sourceDir, &pack.Options{
			TargetDir: t.outputDir,
			SnapName:  t.filename,
		})
		c.Assert(err, IsNil, comm)

		// check that there is result
		_, err = os.Stat(resultSnap)
		c.Assert(err, IsNil, comm)
		c.Assert(resultSnap, Equals, t.expected, comm)

		// check that the content looks sane
		output, err := exec.Command("unsquashfs", "-ll", resultSnap).CombinedOutput()
		c.Assert(err, IsNil, comm)
		expr := fmt.Sprintf(`(?ms).*%s.*`, regexp.QuoteMeta("meta/component.yaml"))
		c.Assert(string(output), Matches, expr, comm)
	}
}

func (s *packSuite) TestPackComponentProvenance(c *C) {
	sourceDir := makeExampleComponentSourceDir(c, `component: hello+test
type: standard
version: 1.0.1
provenance: prov
`)

	result, err := pack.Pack(sourceDir, nil)
	c.Assert(err, IsNil)

	// check that there is result
	_, err = os.Stat(result)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "hello+test_1.0.1.comp")

	// check that the content looks sane
	output, err := exec.Command("unsquashfs", "-ll", result).CombinedOutput()
	c.Assert(err, IsNil)
	expr := fmt.Sprintf(`(?ms).*%s.*`, regexp.QuoteMeta("meta/component.yaml"))
	c.Assert(string(output), Matches, expr)
}

func (s *packSuite) TestPackComponentNoVersion(c *C) {
	sourceDir := makeExampleComponentSourceDir(c, `component: hello+test
type: standard
`)

	result, err := pack.Pack(sourceDir, nil)
	c.Assert(err, IsNil)

	// check that there is result
	_, err = os.Stat(result)
	c.Assert(err, IsNil)
	c.Assert(result, Equals, "hello+test.comp")

	// check that the content looks sane
	output, err := exec.Command("unsquashfs", "-ll", result).CombinedOutput()
	c.Assert(err, IsNil)
	expr := fmt.Sprintf(`(?ms).*%s.*`, regexp.QuoteMeta("meta/component.yaml"))
	c.Assert(string(output), Matches, expr)
}

func (s *packSuite) TestPackSimple(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 1.0.1
architectures: ["i386", "amd64"]
integration:
 app:
  apparmor-profile: meta/hello.apparmor
`)

	outputDir := filepath.Join(c.MkDir(), "output")
	absSnapFile := filepath.Join(c.MkDir(), "foo.snap")

	type T struct {
		outputDir, filename, expected string
	}

	table := []T{
		// no output dir, no filename -> default in .
		{"", "", "hello_1.0.1_multi.snap"},
		// no output dir, relative filename -> filename in .
		{"", "foo.snap", "foo.snap"},
		// no putput dir, absolute filename -> absolute filename
		{"", absSnapFile, absSnapFile},
		// output dir, no filename -> default in outputdir
		{outputDir, "", filepath.Join(outputDir, "hello_1.0.1_multi.snap")},
		// output dir, relative filename -> filename in outputDir
		{filepath.Join(outputDir, "inner"), "../foo.snap", filepath.Join(outputDir, "foo.snap")},
		// output dir, absolute filename -> absolute filename
		{outputDir, absSnapFile, absSnapFile},
	}

	for i, t := range table {
		comm := Commentf("%d", i)
		resultSnap, err := pack.Pack(sourceDir, &pack.Options{
			TargetDir: t.outputDir,
			SnapName:  t.filename,
		})
		c.Assert(err, IsNil, comm)

		// check that there is result
		_, err = os.Stat(resultSnap)
		c.Assert(err, IsNil, comm)
		c.Assert(resultSnap, Equals, t.expected, comm)

		// check that the content looks sane
		output, err := exec.Command("unsquashfs", "-ll", resultSnap).CombinedOutput()
		c.Assert(err, IsNil, comm)
		for _, needle := range []string{
			"meta/snap.yaml",
			"bin/hello-world",
			"symlink -> bin/hello-world",
		} {
			expr := fmt.Sprintf(`(?ms).*%s.*`, regexp.QuoteMeta(needle))
			c.Assert(string(output), Matches, expr, comm)
		}
	}

}

func (s *packSuite) TestPackGadgetValidate(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: funky-gadget
version: 1.0.1
type: gadget
`)

	var gadgetYamlContent = `
volumes:
  bad:
    bootloader: grub
    structure:
      - name: fs-struct
        type: DA,21686148-6449-6E6F-744E-656564454649
        size: 1M
        filesystem: ext4
        content:
          - source: foo/
            target: /
      - name: bare-struct
        type: DA,21686148-6449-6E6F-744E-656564454649
        size: 1M
        content:
          - image: bare.img

`
	err := os.WriteFile(filepath.Join(sourceDir, "meta/gadget.yaml"), []byte(gadgetYamlContent), 0644)
	c.Assert(err, IsNil)

	outputDir := filepath.Join(c.MkDir(), "output")
	absSnapFile := filepath.Join(c.MkDir(), "foo.snap")

	// gadget validation fails during layout
	_, err = pack.Pack(sourceDir, &pack.Options{
		TargetDir: outputDir,
		SnapName:  absSnapFile,
	})
	c.Assert(err, ErrorMatches, `structure #1 \("bare-struct"\): content "bare.img": stat .*/bare.img: no such file or directory`)

	err = os.WriteFile(filepath.Join(sourceDir, "bare.img"), []byte("foo"), 0644)
	c.Assert(err, IsNil)

	// gadget validation fails during content presence checks
	_, err = pack.Pack(sourceDir, &pack.Options{
		TargetDir: outputDir,
		SnapName:  absSnapFile,
	})
	c.Assert(err, ErrorMatches, `invalid volume "bad": structure #0 \("fs-struct"\), content source:foo/: source path does not exist`)

	err = os.Mkdir(filepath.Join(sourceDir, "foo"), 0644)
	c.Assert(err, IsNil)
	// all good now
	_, err = pack.Pack(sourceDir, &pack.Options{
		TargetDir: outputDir,
		SnapName:  absSnapFile,
	})
	c.Assert(err, IsNil)
}

func (s *packSuite) TestPackWithCompressionHappy(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")

	for _, comp := range []string{"", "xz", "lzo"} {
		snapfile, err := pack.Pack(sourceDir, &pack.Options{
			TargetDir:   c.MkDir(),
			Compression: comp,
		})
		c.Assert(err, IsNil)
		c.Assert(snapfile, testutil.FilePresent)
	}
}

func (s *packSuite) TestPackWithCompressionUnhappy(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, "{name: hello, version: 0}")

	for _, comp := range []string{"gzip", "zstd", "silly"} {
		snapfile, err := pack.Pack(sourceDir, &pack.Options{
			TargetDir:   c.MkDir(),
			Compression: comp,
		})
		c.Assert(err, ErrorMatches, fmt.Sprintf("cannot use compression %q", comp))
		c.Assert(snapfile, Equals, "")
	}
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetExists(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`)
	c.Assert(os.Mkdir(filepath.Join(sourceDir, "import"), 0755), IsNil)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, IsNil)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetMissing(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, ErrorMatches, `content interface plug "shared-data" target \$SNAP/import must exist and must be a directory, ensure it is present in the snap or created before packing`)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetNotDirectory(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`)
	c.Assert(os.WriteFile(filepath.Join(sourceDir, "import"), []byte(""), 0644), IsNil)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, ErrorMatches, `content interface plug "shared-data" target \$SNAP/import must exist and must be a directory, ensure it is present in the snap or created before packing`)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetOldBaseSkipped(c *C) {
	const snapYamlTemplate = `name: hello
version: 0
base: %s
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`
	for _, base := range []string{"core", "core18", "core20", "core22", "core24"} {
		sourceDir := makeExampleSnapSourceDir(c, fmt.Sprintf(snapYamlTemplate, base))
		var buf bytes.Buffer
		err := pack.CheckSkeleton(&buf, sourceDir)
		c.Assert(err, IsNil, Commentf("base: %s", base))
	}
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetBareBase(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: bare
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, ErrorMatches, `content interface plug "shared-data" target \$SNAP/import must exist and must be a directory, ensure it is present in the snap or created before packing`)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetEmptyBase(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
plugs:
 shared-data:
  interface: content
  target: $SNAP/import
`)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, IsNil)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetRuntimePathSkipped(c *C) {
	const snapYamlTemplate = `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: %s/import
`
	for _, prefix := range []string{"$SNAP_DATA", "$SNAP_COMMON"} {
		sourceDir := makeExampleSnapSourceDir(c, fmt.Sprintf(snapYamlTemplate, prefix))
		var buf bytes.Buffer
		err := pack.CheckSkeleton(&buf, sourceDir)
		c.Assert(err, IsNil, Commentf("target prefix: %s", prefix))
	}
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetNoPrefix(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: import
`)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, ErrorMatches, `content interface plug "shared-data" target import must exist and must be a directory, ensure it is present in the snap or created before packing`)
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetEdgeCases(c *C) {
	const snapYamlTemplate = `name: hello
version: 0
base: core26
plugs:
 shared-data:
  interface: content
  target: %s
`
	for _, tc := range []struct {
		target string
		ok     bool
	}{
		// all of these resolve to $SNAP and validation is always successful
		{"$SNAP", true},
		{"$SNAP/", true},
		{"/", true},
		// /path has implicit $SNAP prefix, leading / is stripped
		{"/import", false},
	} {
		sourceDir := makeExampleSnapSourceDir(c, fmt.Sprintf(snapYamlTemplate, tc.target))
		var buf bytes.Buffer
		err := pack.CheckSkeleton(&buf, sourceDir)
		if tc.ok {
			c.Assert(err, IsNil, Commentf("target: %s", tc.target))
		} else {
			c.Assert(err, ErrorMatches, `content interface plug "shared-data" target.*must exist and must be a directory.*`, Commentf("target: %s", tc.target))
		}
	}
}

func (s *packSuite) TestCheckSkeletonContentPlugTargetMultiplePlugs(c *C) {
	sourceDir := makeExampleSnapSourceDir(c, `name: hello
version: 0
base: core26
plugs:
 plug-existing:
  interface: content
  target: $SNAP/existing
 plug-missing:
  interface: content
  target: $SNAP/missing
`)
	c.Assert(os.Mkdir(filepath.Join(sourceDir, "existing"), 0755), IsNil)
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	c.Assert(err, ErrorMatches, `content interface plug "plug-missing" target \$SNAP/missing must exist and must be a directory, ensure it is present in the snap or created before packing`)
}

type layoutSourceTestCase struct {
	summary  string
	base     string
	layout   string   // layout fragment (indented, under "layout:" key)
	plugs    string   // plugs fragment (indented, under "plugs:" key)
	create   []string // paths to create: trailing "/" = dir, 'A -> B' = symlink A pointing to B, otherwise a file
	errMatch string   // expected error regex, "" = no error expected
}

func (s *packSuite) checkSkeletonLayoutPath(c *C, tc layoutSourceTestCase) {
	c.Logf("tc: %+v", tc)

	yamlStr := fmt.Sprintf("name: hello\nversion: 0\nbase: %s\n", tc.base)
	if tc.plugs != "" {
		yamlStr += "plugs:\n" + tc.plugs
	}
	yamlStr += "layout:\n" + tc.layout

	sourceDir := makeExampleSnapSourceDir(c, yamlStr)
	for _, f := range tc.create {
		if before, after, ok := strings.Cut(f, " -> "); ok {
			// "name -> target" creates a symlink
			path := filepath.Join(sourceDir, before)
			c.Assert(os.MkdirAll(filepath.Dir(path), 0755), IsNil)
			c.Assert(os.Symlink(after, path), IsNil)
		} else if strings.HasSuffix(f, "/") {
			path := filepath.Join(sourceDir, f)
			c.Assert(os.MkdirAll(path, 0755), IsNil)
		} else {
			path := filepath.Join(sourceDir, f)
			c.Assert(os.MkdirAll(filepath.Dir(path), 0755), IsNil)
			c.Assert(os.WriteFile(path, []byte(""), 0644), IsNil)
		}
	}
	var buf bytes.Buffer
	err := pack.CheckSkeleton(&buf, sourceDir)
	if tc.errMatch == "" {
		c.Assert(err, IsNil, Commentf("test: %s", tc.summary))
	} else {
		c.Assert(err, ErrorMatches, tc.errMatch, Commentf("test: %s", tc.summary))
	}
}

func (s *packSuite) TestCheckSkeletonLayoutSourceValid(c *C) {
	for _, tc := range []layoutSourceTestCase{
		{
			summary: "bind source directory exists",
			base:    "core26",
			layout:  " /opt/lib:\n  bind: $SNAP/lib\n",
			create:  []string{"lib/"},
		}, {
			summary: "bind-file source file exists",
			base:    "core26",
			layout:  " /opt/foo.conf:\n  bind-file: $SNAP/foo.conf\n",
			create:  []string{"foo.conf"},
		}, {
			// setup similar to what snapcraft desktop extension injects during build
			summary: "source under content target with full path present",
			base:    "core26",
			plugs:   " gnome:\n  interface: content\n  target: $SNAP/gnome-platform\n",
			layout:  " /usr/lib/webkit:\n  bind: $SNAP/gnome-platform/usr/lib/webkit\n",
			create:  []string{"gnome-platform/usr/lib/webkit/"},
		}, {
			// symlink target in $SNAP is not required to exist
			summary: "symlink layout not checked",
			base:    "core26",
			layout:  " /opt/data:\n  symlink: $SNAP/data\n",
		}, {
			summary: "$SNAP_DATA source skipped",
			base:    "core26",
			layout:  " /opt/lib:\n  bind: $SNAP_DATA/lib\n",
		}, {
			summary: "$SNAP_COMMON source skipped",
			base:    "core26",
			layout:  " /opt/lib:\n  bind: $SNAP_COMMON/lib\n",
		}, {
			summary: "tmpfs under $SNAP with directory present",
			base:    "core26",
			layout:  " $SNAP/tmpdir:\n  type: tmpfs\n",
			create:  []string{"tmpdir/"},
		}, {
			summary: "tmpfs at system path not checked",
			base:    "core26",
			layout:  " /usr/share/foo:\n  type: tmpfs\n",
		},
	} {
		s.checkSkeletonLayoutPath(c, tc)
	}
}

func (s *packSuite) TestCheckSkeletonLayoutSourceInvalid(c *C) {
	for _, tc := range []layoutSourceTestCase{
		{
			summary:  "bind source missing",
			base:     "core26",
			layout:   " /opt/lib:\n  bind: $SNAP/lib\n",
			errMatch: `layout "/opt/lib" source "\$SNAP/lib" must exist and be a directory, ensure it is present in the snap or created before packing`,
		}, {
			summary:  "bind source is a file not directory",
			base:     "core26",
			layout:   " /opt/lib:\n  bind: $SNAP/lib\n",
			create:   []string{"lib"},
			errMatch: `layout "/opt/lib" source "\$SNAP/lib" must exist and be a directory, ensure it is present in the snap or created before packing`,
		}, {
			summary:  "bind-file source is a directory not file",
			base:     "core26",
			layout:   " /opt/foo.conf:\n  bind-file: $SNAP/foo.conf\n",
			create:   []string{"foo.conf/"},
			errMatch: `layout "/opt/foo.conf" source "\$SNAP/foo.conf" must exist and be a file, ensure it is present in the snap or created before packing`,
		}, {
			summary:  "bind-file source is a symlink not file",
			base:     "core26",
			layout:   " /opt/foo.conf:\n  bind-file: $SNAP/foo.conf\n",
			create:   []string{"foo.conf -> some-target"},
			errMatch: `layout "/opt/foo.conf" source "\$SNAP/foo.conf" must exist and be a file, ensure it is present in the snap or created before packing`,
		}, {
			summary:  "tmpfs under $SNAP directory missing",
			base:     "core26",
			layout:   " $SNAP/missing:\n  type: tmpfs\n",
			errMatch: `layout "\$SNAP/missing" must exist as a directory in the snap, ensure it is present or created before packing`,
		}, {
			summary:  "tmpfs under $SNAP target is a file not directory",
			base:     "core26",
			layout:   " $SNAP/notadir:\n  type: tmpfs\n",
			create:   []string{"notadir"},
			errMatch: `layout "\$SNAP/notadir" must exist as a directory in the snap, ensure it is present or created before packing`,
		},
	} {
		s.checkSkeletonLayoutPath(c, tc)
	}
}

func (s *packSuite) TestCheckSkeletonLayoutSourceOldBaseSkipped(c *C) {
	for _, base := range []string{"core", "core18", "core20", "core22", "core24"} {
		s.checkSkeletonLayoutPath(c, layoutSourceTestCase{
			summary: "old base " + base,
			base:    base,
			layout:  " /opt/lib:\n  bind: $SNAP/lib\n",
		})
	}
}
