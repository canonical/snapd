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

package preseed_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/image/preseed"
	"github.com/snapcore/snapd/testutil"
)

type PreseedHintsSuite struct {
	testutil.BaseTest
}

var _ = Suite(&PreseedHintsSuite{})

// writeHints writes content as a hints file and returns its path.
func (s *PreseedHintsSuite) writeHints(c *C, content string) string {
	hintsFile := filepath.Join(c.MkDir(), "hints.json")
	c.Assert(os.WriteFile(hintsFile, []byte(content), 0644), IsNil)
	return hintsFile
}

// mockOverlayDir makes the materializer use a fixed, already existing
// directory as the overlay, and returns it.
func (s *PreseedHintsSuite) mockOverlayDir(c *C) string {
	overlayDir := filepath.Join(c.MkDir(), "overlay")
	c.Assert(os.MkdirAll(overlayDir, 0755), IsNil)
	s.AddCleanup(preseed.MockMakeOverlayTempDir(func() (string, error) {
		return overlayDir, nil
	}))
	return overlayDir
}

// sysHints returns a hints document whose root is a "sys" directory with the
// given JSON entries.
func sysHints(entries string) string {
	return `{"version": 1, "root": {"sys": {"type": "directory", "permissions": "0555", "entries": {` + entries + `}}}}`
}

// overlayLayout returns one line per entry found under dir, sorted by
// filepath.WalkDir, as "d <perms> <path>", "f <perms> <size> <path>" or
// "l <path> -> <target>" with paths relative to dir.
func overlayLayout(c *C, dir string) []string {
	var layout []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			layout = append(layout, "l "+rel+" -> "+target)
		case d.IsDir():
			layout = append(layout, fmt.Sprintf("d %04o %s", info.Mode().Perm(), rel))
		case d.Type().IsRegular():
			layout = append(layout, fmt.Sprintf("f %04o %d %s", info.Mode().Perm(), info.Size(), rel))
		default:
			return fmt.Errorf("unexpected entry %s of type %s", rel, d.Type())
		}
		return nil
	})
	c.Assert(err, IsNil)
	return layout
}

const sampleHints = `{
  "version": 1,
  "root": {
    "sys": {
      "type": "directory",
      "permissions": "0555",
      "entries": {
        "class": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "gpio": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "export": {
                  "type": "file",
                  "permissions": "0200",
                  "size": 4096
                }
              }
            },
            "leds": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "input0::capslock": {
                  "type": "symlink",
                  "target": "../../devices/platform/leds/leds/input0::capslock"
                }
              }
            }
          }
        },
        "devices/platform/leds/leds/input0::capslock": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "brightness": {
              "type": "file",
              "permissions": "0644",
              "size": 4096
            },
            "power": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "control": {
                  "type": "file",
                  "permissions": "0644",
                  "size": 4096
                }
              }
            },
            "subsystem": {
              "type": "symlink",
              "target": "../../../../../class/leds"
            },
            "trigger": {
              "type": "file",
              "permissions": "0644",
              "size": 0
            }
          }
        }
      }
    }
  }
}
`

var sampleLayout = []string{
	"d 0555 sys",
	"d 0755 sys/class",
	"d 0755 sys/class/gpio",
	"f 0200 4096 sys/class/gpio/export",
	"d 0755 sys/class/leds",
	"l sys/class/leds/input0::capslock -> ../../devices/platform/leds/leds/input0::capslock",
	"d 0755 sys/devices",
	"d 0755 sys/devices/platform",
	"d 0755 sys/devices/platform/leds",
	"d 0755 sys/devices/platform/leds/leds",
	"d 0755 sys/devices/platform/leds/leds/input0::capslock",
	"f 0644 4096 sys/devices/platform/leds/leds/input0::capslock/brightness",
	"d 0755 sys/devices/platform/leds/leds/input0::capslock/power",
	"f 0644 4096 sys/devices/platform/leds/leds/input0::capslock/power/control",
	"l sys/devices/platform/leds/leds/input0::capslock/subsystem -> ../../../../../class/leds",
	"f 0644 0 sys/devices/platform/leds/leds/input0::capslock/trigger",
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlay(c *C) {
	overlayDir := s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sampleHints)

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	c.Assert(cleanup, NotNil)
	defer cleanup()
	c.Check(dir, Equals, overlayDir)

	// the intermediate directories of a name with several path components
	// get the permissions of the described directory
	c.Check(overlayLayout(c, dir), DeepEquals, sampleLayout)
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayNestedNames(c *C) {
	s.mockOverlayDir(c)
	// the same tree as sampleHints, without any name made of several path
	// components
	const dir755 = `"type": "directory", "permissions": "0755"`
	hintsFile := s.writeHints(c, sysHints(`
		"class": {`+dir755+`, "entries": {
			"gpio": {`+dir755+`, "entries": {
				"export": {"type": "file", "permissions": "0200", "size": 4096}
			}},
			"leds": {`+dir755+`, "entries": {
				"input0::capslock": {"type": "symlink", "target": "../../devices/platform/leds/leds/input0::capslock"}
			}}
		}},
		"devices": {`+dir755+`, "entries": {
			"platform": {`+dir755+`, "entries": {
				"leds": {`+dir755+`, "entries": {
					"leds": {`+dir755+`, "entries": {
						"input0::capslock": {`+dir755+`, "entries": {
							"brightness": {"type": "file", "permissions": "0644", "size": 4096},
							"power": {`+dir755+`, "entries": {
								"control": {"type": "file", "permissions": "0644", "size": 4096}
							}},
							"subsystem": {"type": "symlink", "target": "../../../../../class/leds"},
							"trigger": {"type": "file", "permissions": "0644", "size": 0}
						}}
					}}
				}}
			}}
		}}`))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(overlayLayout(c, dir), DeepEquals, sampleLayout)
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlaySparseFiles(c *C) {
	s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`
		"attr": {"type": "file", "permissions": "0444", "size": 65536}`))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	// files have the requested size, but nothing was ever written to them
	data, err := os.ReadFile(filepath.Join(dir, "sys/attr"))
	c.Assert(err, IsNil)
	c.Check(data, DeepEquals, make([]byte, 65536))
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayMaxFileSize(c *C) {
	s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(fmt.Sprintf(`
		"big": {"type": "file", "permissions": "0444", "size": %d}`, preseed.MaxHintsFileSize)))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(overlayLayout(c, dir), DeepEquals, []string{
		"d 0555 sys",
		fmt.Sprintf("f 0444 %d sys/big", preseed.MaxHintsFileSize),
	})
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayIgnoresUmask(c *C) {
	s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`
		"class": {"type": "directory", "permissions": "0777", "entries": {
			"export": {"type": "file", "permissions": "0666", "size": 0}
		}}`))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(overlayLayout(c, dir), DeepEquals, []string{
		"d 0555 sys",
		"d 0777 sys/class",
		"f 0666 0 sys/class/export",
	})
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayNoRoot(c *C) {
	overlayDir := s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, `{"version": 1}`)

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(dir, Equals, overlayDir)
	c.Check(overlayLayout(c, dir), HasLen, 0)
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayEmptyRoot(c *C) {
	for _, root := range []string{`{}`, `null`} {
		s.mockOverlayDir(c)
		hintsFile := s.writeHints(c, `{"version": 1, "root": `+root+`}`)

		dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Assert(err, IsNil)
		c.Check(overlayLayout(c, dir), HasLen, 0)
		cleanup()
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayEmptyDirectory(c *C) {
	s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`
		"class/leds": {"type": "directory", "permissions": "0755"},
		"kernel": {"type": "directory", "permissions": "0755", "entries": {}}`))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(overlayLayout(c, dir), DeepEquals, []string{
		"d 0555 sys",
		"d 0755 sys/class",
		"d 0755 sys/class/leds",
		"d 0755 sys/kernel",
	})
}

func (s *PreseedHintsSuite) TestPreseedHintsCreateSysfsOverlayUsesTempDir(c *C) {
	hintsFile := s.writeHints(c, sysHints(`"class/leds": {"type": "directory", "permissions": "0755"}`))

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	c.Check(filepath.Base(dir), Matches, "snapd-sysfs-overlay-.*")
	c.Check(filepath.Join(dir, "sys/class/leds"), testutil.FilePresent)

	cleanup()
	c.Check(dir, testutil.FileAbsent)
}

func (s *PreseedHintsSuite) TestPreseedHintsCleanupIsIdempotent(c *C) {
	overlayDir := s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`"class/leds": {"type": "directory", "permissions": "0755"}`))

	_, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)

	cleanup()
	c.Check(overlayDir, testutil.FileAbsent)
	// calling it again is a no-op and does not panic
	cleanup()
	c.Check(overlayDir, testutil.FileAbsent)
}

func (s *PreseedHintsSuite) TestPreseedHintsCleanupRemovesRestrictedDirectories(c *C) {
	overlayDir := s.mockOverlayDir(c)
	// directories which can neither be written to nor be listed, removing
	// their entries needs them to be made accessible first when not
	// running as root
	hintsFile := s.writeHints(c, sysHints(`
		"class": {"type": "directory", "permissions": "0500", "entries": {
			"locked": {"type": "directory", "permissions": "0000", "entries": {
				"secret": {"type": "file", "permissions": "0000", "size": 1}
			}}
		}}`))

	_, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)

	cleanup()
	c.Check(overlayDir, testutil.FileAbsent)
}

func (s *PreseedHintsSuite) TestPreseedHintsMissingFile(c *C) {
	missing := filepath.Join(c.MkDir(), "missing.json")

	_, _, err := preseed.CreateSysfsOverlayFromHints(missing)
	c.Check(err, ErrorMatches, `cannot open preseed hints file: open .*/missing.json: no such file or directory`)
}

func (s *PreseedHintsSuite) TestPreseedHintsMalformedJSON(c *C) {
	hintsFile := s.writeHints(c, `{"version": 1,`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*/hints.json": unexpected EOF`)
}

func (s *PreseedHintsSuite) TestPreseedHintsNotAnObject(c *C) {
	hintsFile := s.writeHints(c, `[]`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": json: cannot unmarshal array into Go value of type .*`)
}

func (s *PreseedHintsSuite) TestPreseedHintsEntriesNotAnObject(c *C) {
	for _, hints := range []string{
		`{"version": 1, "root": []}`,
		`{"version": 1, "root": "sys"}`,
		sysHints(`"class": {"type": "directory", "permissions": "0755", "entries": ["leds"]}`),
	} {
		hintsFile := s.writeHints(c, hints)

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": entries must be an object`, Commentf("hints %s", hints))
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsTrailingContent(c *C) {
	hintsFile := s.writeHints(c, `{"version": 1}{"version": 1}`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": unexpected content after the hints document`)
}

func (s *PreseedHintsSuite) TestPreseedHintsTrailingWhitespaceIsFine(c *C) {
	s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, "{\"version\": 1}\n\n")

	_, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	cleanup()
}

func (s *PreseedHintsSuite) TestPreseedHintsUnknownTopLevelField(c *C) {
	hintsFile := s.writeHints(c, `{"version": 1, "apparmor": {}}`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": json: unknown field "apparmor"`)
}

func (s *PreseedHintsSuite) TestPreseedHintsUnknownEntryField(c *C) {
	// unknown fields are rejected at every depth
	for _, hints := range []string{
		`{"version": 1, "root": {"sys": {"type": "directory", "permissions": "0555", "uid": 0}}}`,
		sysHints(`"class": {"type": "directory", "permissions": "0755", "entries": {
			"leds": {"type": "directory", "permissions": "0755", "uid": 0}
		}}`),
	} {
		hintsFile := s.writeHints(c, hints)

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": json: unknown field "uid"`)
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsFlatFormatIsRejected(c *C) {
	// the flat format of earlier development versions
	hintsFile := s.writeHints(c, `{"format": 1, "sysfs": {"directories": ["sys/class/leds"]}}`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot parse preseed hints file ".*": json: unknown field "format"`)
}

func (s *PreseedHintsSuite) TestPreseedHintsMissingVersion(c *C) {
	hintsFile := s.writeHints(c, `{"root": {}}`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": missing version`)
}

func (s *PreseedHintsSuite) TestPreseedHintsUnsupportedVersion(c *C) {
	for _, version := range []string{"2", "-1", "99"} {
		hintsFile := s.writeHints(c, `{"version": `+version+`}`)

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": unsupported version `+version+`, expected 1`)
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsVersionIsCurrent(c *C) {
	// the version written by the producer is the one the consumer accepts
	c.Check(preseed.PreseedHintsVersion, Equals, 1)
}

func (s *PreseedHintsSuite) TestPreseedHintsDuplicatedEntries(c *C) {
	for _, tc := range []struct {
		hints string
		name  string
	}{{
		`{"version": 1, "root": {
			"sys": {"type": "directory", "permissions": "0555"},
			"sys": {"type": "directory", "permissions": "0755"}
		}}`,
		"sys",
	}, {
		sysHints(`
			"class": {"type": "directory", "permissions": "0755", "entries": {
				"leds": {"type": "directory", "permissions": "0755"},
				"leds": {"type": "symlink", "target": "../../etc"}
			}}`),
		"leds",
	}} {
		hintsFile := s.writeHints(c, tc.hints)

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, fmt.Sprintf(`cannot parse preseed hints file ".*": duplicated entry %q`, tc.name))
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsUnsupportedTopLevelEntry(c *C) {
	for _, tc := range []struct {
		root string
		name string
	}{
		{`"dev": {"type": "directory", "permissions": "0755"}`, "dev"},
		{`"etc/passwd": {"type": "file", "permissions": "0644", "size": 0}`, "etc/passwd"},
		{`"system": {"type": "directory", "permissions": "0755"}`, "system"},
		{`"": {"type": "directory", "permissions": "0755"}`, ""},
		// reported even next to a valid "sys" entry
		{`"sys": {"type": "directory", "permissions": "0555"}, "tmp": {"type": "symlink", "target": "/"}`, "tmp"},
	} {
		hintsFile := s.writeHints(c, `{"version": 1, "root": {`+tc.root+`}}`)

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, fmt.Sprintf(`cannot use preseed hints file ".*": unsupported top level entry %q, only "sys" is supported`, tc.name))
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsMultiComponentTopLevelEntry(c *C) {
	s.mockOverlayDir(c)
	// "sys" can itself be merged with its only directory
	hintsFile := s.writeHints(c, `{"version": 1, "root": {"sys/class": {"type": "directory", "permissions": "0755"}}}`)

	dir, cleanup, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	c.Check(overlayLayout(c, dir), DeepEquals, []string{
		"d 0755 sys",
		"d 0755 sys/class",
	})
}

func (s *PreseedHintsSuite) TestPreseedHintsInvalidNames(c *C) {
	for _, tc := range []struct {
		name string
		err  string
	}{
		{"", `invalid entry name "sys/": empty name`},
		{"/class", `invalid entry name "sys//class": empty path component`},
		{"class/", `invalid entry name "sys/class/": empty path component`},
		{"class//leds", `invalid entry name "sys/class//leds": empty path component`},
		{".", `invalid entry name "sys/.": "." path component`},
		{"..", `invalid entry name "sys/..": ".." path component`},
		{"../../etc", `invalid entry name "sys/../../etc": ".." path component`},
		{"class/../../etc", `invalid entry name "sys/class/../../etc": ".." path component`},
		{"class/./leds", `invalid entry name "sys/class/./leds": "." path component`},
		{`class\leds`, `invalid entry name "sys/class\\leds": backslash in path component`},
	} {
		comment := Commentf("name %q", tc.name)
		quoted, err := json.Marshal(tc.name)
		c.Assert(err, IsNil)
		// every type of entry validates its name the same way
		for _, entry := range []string{
			`{"type": "directory", "permissions": "0755"}`,
			`{"type": "file", "permissions": "0644", "size": 0}`,
			`{"type": "symlink", "target": "t"}`,
		} {
			hintsFile := s.writeHints(c, sysHints(fmt.Sprintf(`%s: %s`, quoted, entry)))

			_, _, err = preseed.CreateSysfsOverlayFromHints(hintsFile)
			c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": `+regexp.QuoteMeta(tc.err), comment)
		}
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsOverlappingNames(c *C) {
	for _, tc := range []struct {
		entries string
		err     string
	}{{
		`"class": {"type": "directory", "permissions": "0755"},
		 "class/leds": {"type": "directory", "permissions": "0755"}`,
		`entries "sys/class" and "sys/class/leds" both describe "sys/class"`,
	}, {
		`"class/gpio": {"type": "directory", "permissions": "0755"},
		 "class/leds": {"type": "directory", "permissions": "0755"}`,
		`entries "sys/class/gpio" and "sys/class/leds" both describe "sys/class"`,
	}, {
		// a symlink could otherwise be created where a directory is
		// expected
		`"class": {"type": "symlink", "target": "/etc"},
		 "class/leds": {"type": "directory", "permissions": "0755"}`,
		`entries "sys/class" and "sys/class/leds" both describe "sys/class"`,
	}} {
		hintsFile := s.writeHints(c, sysHints(tc.entries))

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": `+regexp.QuoteMeta(tc.err))
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsInvalidEntries(c *C) {
	for _, tc := range []struct {
		entry string
		err   string
	}{
		{`{"permissions": "0755"}`, `missing type`},
		{`{"type": "fifo", "permissions": "0755"}`, `unknown type "fifo"`},
		{`{"type": "Directory", "permissions": "0755"}`, `unknown type "Directory"`},
		// permissions
		{`{"type": "directory"}`, `missing permissions`},
		{`{"type": "file", "size": 0}`, `missing permissions`},
		{`{"type": "directory", "permissions": "755"}`, `invalid permissions "755"`},
		{`{"type": "directory", "permissions": "00755"}`, `invalid permissions "00755"`},
		{`{"type": "directory", "permissions": "0789"}`, `invalid permissions "0789"`},
		{`{"type": "directory", "permissions": "4755"}`, `invalid permissions "4755"`},
		{`{"type": "directory", "permissions": "rwxr-xr-x"}`, `invalid permissions "rwxr-xr-x"`},
		{`{"type": "symlink", "permissions": "0777", "target": "t"}`, `permissions are not supported for symlinks`},
		// size
		{`{"type": "file", "permissions": "0644"}`, `missing size`},
		{`{"type": "file", "permissions": "0644", "size": -1}`, `invalid size -1`},
		{fmt.Sprintf(`{"type": "file", "permissions": "0644", "size": %d}`, preseed.MaxHintsFileSize+1),
			fmt.Sprintf(`size %d exceeds the maximum of %d bytes`, preseed.MaxHintsFileSize+1, preseed.MaxHintsFileSize)},
		{`{"type": "directory", "permissions": "0755", "size": 0}`, `size is only supported for files`},
		{`{"type": "symlink", "target": "t", "size": 0}`, `size is only supported for files`},
		// target
		{`{"type": "symlink"}`, `missing target`},
		{`{"type": "symlink", "target": ""}`, `missing target`},
		{`{"type": "directory", "permissions": "0755", "target": "t"}`, `target is only supported for symlinks`},
		{`{"type": "file", "permissions": "0644", "size": 0, "target": "t"}`, `target is only supported for symlinks`},
		// entries
		{`{"type": "file", "permissions": "0644", "size": 0, "entries": {}}`, `entries are only supported for directories`},
		{`{"type": "symlink", "target": "t", "entries": {"x": {"type": "directory", "permissions": "0755"}}}`,
			`entries are only supported for directories`},
	} {
		hintsFile := s.writeHints(c, sysHints(`"class": `+tc.entry))

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": invalid entry "sys/class": `+regexp.QuoteMeta(tc.err), Commentf("entry %s", tc.entry))
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsMultiComponentNameOnlyForDirectories(c *C) {
	for _, entry := range []string{
		`{"type": "file", "permissions": "0644", "size": 0}`,
		`{"type": "symlink", "target": "t"}`,
	} {
		hintsFile := s.writeHints(c, sysHints(`"class/gpio/export": `+entry))

		_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
		c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": invalid entry "sys/class/gpio/export": only directories can have a name with several path components`)
	}
}

func (s *PreseedHintsSuite) TestPreseedHintsInvalidNestedEntry(c *C) {
	// errors deep in the tree report the full path of the entry
	hintsFile := s.writeHints(c, sysHints(`
		"devices/platform": {"type": "directory", "permissions": "0755", "entries": {
			"leds/leds": {"type": "directory", "permissions": "0755", "entries": {
				"brightness": {"type": "file", "permissions": "0644"}
			}}
		}}`))

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot use preseed hints file ".*": invalid entry "sys/devices/platform/leds/leds/brightness": missing size`)
}

func (s *PreseedHintsSuite) TestPreseedHintsTempDirError(c *C) {
	s.AddCleanup(preseed.MockMakeOverlayTempDir(func() (string, error) {
		return "", errors.New("no space left on device")
	}))
	hintsFile := s.writeHints(c, `{"version": 1}`)

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot create sysfs overlay directory: no space left on device`)
}

// tooLongName is a valid entry name the filesystem refuses to create.
var tooLongName = strings.Repeat("x", 256)

func (s *PreseedHintsSuite) TestPreseedHintsRemovesPartialOverlayOnError(c *C) {
	overlayDir := s.mockOverlayDir(c)
	// the directories sorted before the one with a too long name are
	// created before the failure
	hintsFile := s.writeHints(c, sysHints(`
		"class": {"type": "directory", "permissions": "0755", "entries": {
			"gpio": {"type": "directory", "permissions": "0755"},
			"`+tooLongName+`": {"type": "directory", "permissions": "0755"}
		}}`))

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot create sysfs overlay directory "sys/class/x+": .*file name too long`)
	// nothing is left behind, including the entries created before the
	// failure
	c.Check(overlayDir, testutil.FileAbsent)
}

func (s *PreseedHintsSuite) TestPreseedHintsFileCreationError(c *C) {
	overlayDir := s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`
		"`+tooLongName+`": {"type": "file", "permissions": "0644", "size": 0}`))

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot create sysfs overlay file "sys/x+": .*file name too long`)
	c.Check(overlayDir, testutil.FileAbsent)
}

func (s *PreseedHintsSuite) TestPreseedHintsSymlinkCreationError(c *C) {
	overlayDir := s.mockOverlayDir(c)
	hintsFile := s.writeHints(c, sysHints(`
		"class": {"type": "directory", "permissions": "0755"},
		"`+tooLongName+`": {"type": "symlink", "target": "class"}`))

	_, _, err := preseed.CreateSysfsOverlayFromHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot create sysfs overlay symlink "sys/x+": .*file name too long`)
	c.Check(overlayDir, testutil.FileAbsent)
}
