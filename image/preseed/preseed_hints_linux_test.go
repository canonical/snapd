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
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "gopkg.in/check.v1"

	"github.com/snapcore/snapd/image/preseed"
	"github.com/snapcore/snapd/testutil"
)

type PreseedHintsLinuxSuite struct {
	testutil.BaseTest

	root      string
	hintsFile string
}

var _ = Suite(&PreseedHintsLinuxSuite{})

func (s *PreseedHintsLinuxSuite) SetUpTest(c *C) {
	s.BaseTest.SetUpTest(c)
	s.root = c.MkDir()
	s.AddCleanup(preseed.MockSysfsRootDir(s.root))
	s.hintsFile = filepath.Join(c.MkDir(), "hints.json")
}

// mkdirIn creates the directory relPath under the fake sysfs root, and the
// directories leading to it, with permissions 0755 whatever the umask.
func (s *PreseedHintsLinuxSuite) mkdirIn(c *C, relPath string) string {
	p := s.root
	for _, comp := range strings.Split(relPath, "/") {
		p = filepath.Join(p, comp)
		if err := os.Mkdir(p, 0755); err != nil {
			c.Assert(os.IsExist(err), Equals, true, Commentf("%v", err))
			continue
		}
		c.Assert(os.Chmod(p, 0755), IsNil)
	}
	return p
}

// chmodIn changes the permissions of relPath under the fake sysfs root, and
// restores them at the end of the test so that it can be removed.
func (s *PreseedHintsLinuxSuite) chmodIn(c *C, relPath string, mode os.FileMode) {
	p := filepath.Join(s.root, relPath)
	info, err := os.Lstat(p)
	c.Assert(err, IsNil)
	c.Assert(os.Chmod(p, mode), IsNil)
	s.AddCleanup(func() { os.Chmod(p, info.Mode().Perm()) })
}

// mkfileModeIn creates a file at relPath under the fake sysfs root with the
// given permissions and size. The file is given some content, to show that
// only its size is captured, never its content.
func (s *PreseedHintsLinuxSuite) mkfileModeIn(c *C, relPath string, mode os.FileMode, size int64) string {
	s.mkdirIn(c, filepath.Dir(relPath))
	p := filepath.Join(s.root, relPath)
	c.Assert(os.WriteFile(p, []byte("device state\n"), 0600), IsNil)
	c.Assert(os.Truncate(p, size), IsNil)
	c.Assert(os.Chmod(p, mode), IsNil)
	return p
}

// mkfileIn creates a file at relPath under the fake sysfs root, looking like
// a typical sysfs attribute.
func (s *PreseedHintsLinuxSuite) mkfileIn(c *C, relPath string) string {
	return s.mkfileModeIn(c, relPath, 0644, 4096)
}

// mklinkIn creates a symlink at relPath under the fake sysfs root pointing at
// the raw target.
func (s *PreseedHintsLinuxSuite) mklinkIn(c *C, relPath, target string) string {
	s.mkdirIn(c, filepath.Dir(relPath))
	p := filepath.Join(s.root, relPath)
	c.Assert(os.Symlink(target, p), IsNil)
	return p
}

func (s *PreseedHintsLinuxSuite) hints(c *C) string {
	data, err := os.ReadFile(s.hintsFile)
	c.Assert(err, IsNil)
	return string(data)
}

// makeLedsDevice populates the fake root with one leds class link backed by a
// platform device directory, the shape a real system exposes.
func (s *PreseedHintsLinuxSuite) makeLedsDevice(c *C) {
	const device = "sys/devices/platform/leds/leds/input0::capslock"
	s.mkdirIn(c, "sys/class/leds")
	s.mkdirIn(c, device)
	s.mkfileIn(c, device+"/brightness")
	s.mkfileIn(c, device+"/power/control")
	// some attributes report their actual size
	s.mkfileModeIn(c, device+"/trigger", 0644, 0)
	s.mklinkIn(c, device+"/subsystem", "../../../../../class/leds")
	s.mklinkIn(c, "sys/class/leds/input0::capslock", "../../devices/platform/leds/leds/input0::capslock")
}

// makeSampleDevice populates the fake root with the device described by
// sampleHints.
func (s *PreseedHintsLinuxSuite) makeSampleDevice(c *C) {
	s.makeLedsDevice(c)
	s.mkfileModeIn(c, "sys/class/gpio/export", 0200, 4096)
	s.chmodIn(c, "sys", 0555)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteDeterministicJSON(c *C) {
	s.makeSampleDevice(c)

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	// every directory leading to a captured entry is described, with the
	// chains of nested directories merged into a single entry
	c.Check(s.hints(c), Equals, sampleHints)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteIsReproducible(c *C) {
	s.makeSampleDevice(c)
	s.mkdirIn(c, "sys/class/rtc")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)
	first := s.hints(c)

	c.Assert(os.Remove(s.hintsFile), IsNil)
	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)
	c.Check(s.hints(c), Equals, first)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteSortsEntries(c *C) {
	// created out of order, and across several classes
	for _, name := range []string{"input2::scrolllock", "input0::capslock", "input1::numlock"} {
		s.mkdirIn(c, "sys/devices/platform/leds/leds/"+name)
		s.mklinkIn(c, "sys/class/leds/"+name, "../../devices/platform/leds/leds/"+name)
	}
	s.mkfileIn(c, "sys/class/pwm/export")
	s.mkfileIn(c, "sys/class/gpio/export")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys": {
      "type": "directory",
      "permissions": "0755",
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
                  "permissions": "0644",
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
                },
                "input1::numlock": {
                  "type": "symlink",
                  "target": "../../devices/platform/leds/leds/input1::numlock"
                },
                "input2::scrolllock": {
                  "type": "symlink",
                  "target": "../../devices/platform/leds/leds/input2::scrolllock"
                }
              }
            },
            "pwm": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "export": {
                  "type": "file",
                  "permissions": "0644",
                  "size": 4096
                }
              }
            }
          }
        },
        "devices/platform/leds/leds": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "input0::capslock": {
              "type": "directory",
              "permissions": "0755"
            },
            "input1::numlock": {
              "type": "directory",
              "permissions": "0755"
            },
            "input2::scrolllock": {
              "type": "directory",
              "permissions": "0755"
            }
          }
        }
      }
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteMergesOnlySamePermissions(c *C) {
	s.mklinkIn(c, "sys/class/rtc/rtc0", "../../devices/platform/rtc/rtc/rtc0")
	s.mkfileIn(c, "sys/devices/platform/rtc/rtc/rtc0/name")
	s.chmodIn(c, "sys/devices/platform/rtc", 0750)

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	// "sys/devices/platform/rtc" breaks the chain of directories with the
	// same permissions
	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys": {
      "type": "directory",
      "permissions": "0755",
      "entries": {
        "class/rtc": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "rtc0": {
              "type": "symlink",
              "target": "../../devices/platform/rtc/rtc/rtc0"
            }
          }
        },
        "devices/platform": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "rtc": {
              "type": "directory",
              "permissions": "0750",
              "entries": {
                "rtc/rtc0": {
                  "type": "directory",
                  "permissions": "0755",
                  "entries": {
                    "name": {
                      "type": "file",
                      "permissions": "0644",
                      "size": 4096
                    }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteNothingFound(c *C) {
	// an empty root, no permitted class is present
	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteEmptyClassDirs(c *C) {
	// an empty class directory is still worth recording, interfaces look
	// at its existence
	s.mkdirIn(c, "sys/class/leds")
	s.mkdirIn(c, "sys/class/rtc")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys/class": {
      "type": "directory",
      "permissions": "0755",
      "entries": {
        "leds": {
          "type": "directory",
          "permissions": "0755"
        },
        "rtc": {
          "type": "directory",
          "permissions": "0755"
        }
      }
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteOnlyPermittedClasses(c *C) {
	s.mkdirIn(c, "sys/class/leds")
	// not in the permitted list
	s.mkfileIn(c, "sys/class/net/eth0/address")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys/class/leds": {
      "type": "directory",
      "permissions": "0755"
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteSkipsDevicesRoots(c *C) {
	// sys/devices roots are in the permitted list but are never walked on
	// their own: they are only captured behind a class link
	c.Check(preseed.PermitedSysfsOverlays, testutil.Contains, "sys/devices/platform")
	s.mkfileIn(c, "sys/devices/platform/unrelated/uevent")
	s.mkfileIn(c, "sys/devices/pci0000:00/0000:00:02.0/uevent")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteSkipsDanglingClassLink(c *C) {
	s.mkdirIn(c, "sys/class/leds")
	s.mklinkIn(c, "sys/class/leds/gone", "../../devices/platform/leds/leds/gone")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	// the class directory is recorded, the dangling link is not
	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys/class/leds": {
      "type": "directory",
      "permissions": "0755"
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteDirectSubdirOfClassDir(c *C) {
	// a real subdirectory sitting in the class directory rather than a
	// class link, with its direct files
	s.mkfileIn(c, "sys/class/gpio/gpiochip0/base")
	s.mkfileModeIn(c, "sys/class/gpio/export", 0200, 4096)

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys/class/gpio": {
      "type": "directory",
      "permissions": "0755",
      "entries": {
        "export": {
          "type": "file",
          "permissions": "0200",
          "size": 4096
        },
        "gpiochip0": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "base": {
              "type": "file",
              "permissions": "0644",
              "size": 4096
            }
          }
        }
      }
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteDedupsSharedDeviceDir(c *C) {
	// two class links backed by the same device directory
	s.mkfileIn(c, "sys/devices/platform/rtc/name")
	s.mklinkIn(c, "sys/class/rtc/rtc0", "../../devices/platform/rtc")
	s.mklinkIn(c, "sys/class/ptp/ptp0", "../../devices/platform/rtc")

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	c.Check(s.hints(c), Equals, `{
  "version": 1,
  "root": {
    "sys": {
      "type": "directory",
      "permissions": "0755",
      "entries": {
        "class": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "ptp": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "ptp0": {
                  "type": "symlink",
                  "target": "../../devices/platform/rtc"
                }
              }
            },
            "rtc": {
              "type": "directory",
              "permissions": "0755",
              "entries": {
                "rtc0": {
                  "type": "symlink",
                  "target": "../../devices/platform/rtc"
                }
              }
            }
          }
        },
        "devices/platform/rtc": {
          "type": "directory",
          "permissions": "0755",
          "entries": {
            "name": {
              "type": "file",
              "permissions": "0644",
              "size": 4096
            }
          }
        }
      }
    }
  }
}
`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteLogicalPathsExcludeCaptureRoot(c *C) {
	s.makeLedsDevice(c)

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	hints := s.hints(c)
	c.Check(strings.Contains(hints, s.root), Equals, false,
		Commentf("the capture root %q leaked into the hints document:\n%s", s.root, hints))
	for _, line := range strings.Split(hints, "\n") {
		c.Check(strings.Contains(line, `"/`), Equals, false, Commentf("absolute path in %q", line))
	}
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteResolvesCaptureRootSymlinks(c *C) {
	s.makeLedsDevice(c)
	// reach the same tree through a symlinked root, as /tmp based test
	// roots and some production roots do
	linkedRoot := filepath.Join(c.MkDir(), "root-link")
	c.Assert(os.Symlink(s.root, linkedRoot), IsNil)
	s.AddCleanup(preseed.MockSysfsRootDir(linkedRoot))

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	hints := s.hints(c)
	c.Check(strings.Contains(hints, linkedRoot), Equals, false)
	c.Check(strings.Contains(hints, s.root), Equals, false)
	c.Check(hints, Matches, `(?s).*"devices/platform/leds/leds/input0::capslock": \{.*`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteUnresolvableCaptureRoot(c *C) {
	s.AddCleanup(preseed.MockSysfsRootDir(filepath.Join(c.MkDir(), "missing")))

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `cannot resolve sysfs root ".*/missing": .*no such file or directory`)
	// no partially written file is left behind
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteExistingDestination(c *C) {
	c.Assert(os.WriteFile(s.hintsFile, []byte("keep me"), 0644), IsNil)

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `preseed hints file ".*/hints.json" already exists, remove it first`)
	// the existing file is left untouched
	c.Check(s.hintsFile, testutil.FileEquals, "keep me")
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteDestinationInMissingDir(c *C) {
	hintsFile := filepath.Join(c.MkDir(), "missing", "hints.json")

	err := preseed.WritePreseedHints(hintsFile)
	c.Check(err, ErrorMatches, `cannot create preseed hints file: open .*/missing/hints.json: no such file or directory`)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteFileTooBig(c *C) {
	// sparse, it takes no space
	s.mkfileModeIn(c, "sys/class/gpio/export", 0200, int64(preseed.MaxHintsFileSize)+1)

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, fmt.Sprintf(`cannot capture ".*/sys/class/gpio/export": size %d exceeds the maximum of %d bytes`,
		preseed.MaxHintsFileSize+1, preseed.MaxHintsFileSize))
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteClassDirNotADirectory(c *C) {
	// a permitted class path which is not a directory
	s.mkfileIn(c, "sys/class/leds")

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `cannot capture ".*/sys/class/leds": not a directory`)
	// the capture failed after the destination was claimed, nothing is
	// left behind
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteDeviceDirNotADirectory(c *C) {
	// the class link resolves to something which is not a directory
	s.mkfileIn(c, "sys/devices/platform/leds")
	s.mklinkIn(c, "sys/class/leds/broken", "../../devices/platform/leds")

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `cannot capture ".*/sys/devices/platform/leds": not a directory`)
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteClassDirReadError(c *C) {
	if os.Geteuid() == 0 {
		c.Skip("cannot test permission errors as root")
	}
	s.mkdirIn(c, "sys/class/leds")
	s.chmodIn(c, "sys/class/leds", 0000)

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `cannot read directory ".*/sys/class/leds": .*permission denied`)
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsWriteSubdirReadError(c *C) {
	// a class subdirectory whose direct files cannot be listed
	if os.Geteuid() == 0 {
		c.Skip("cannot test permission errors as root")
	}
	s.mkdirIn(c, "sys/class/gpio/gpiochip0")
	s.chmodIn(c, "sys/class/gpio/gpiochip0", 0000)

	err := preseed.WritePreseedHints(s.hintsFile)
	c.Check(err, ErrorMatches, `cannot read directory ".*/sys/class/gpio/gpiochip0": .*permission denied`)
	c.Check(s.hintsFile, testutil.FileAbsent)
}

func (s *PreseedHintsLinuxSuite) TestPreseedHintsRoundTrip(c *C) {
	s.makeSampleDevice(c)

	c.Assert(preseed.WritePreseedHints(s.hintsFile), IsNil)

	overlayDir, cleanup, err := preseed.CreateSysfsOverlayFromHints(s.hintsFile)
	c.Assert(err, IsNil)
	defer cleanup()

	// the overlay reproduces the captured topology, with the permissions
	// and sizes of the device and the symlink targets verbatim
	c.Check(overlayLayout(c, overlayDir), DeepEquals, sampleLayout)

	// and the class link resolves inside the overlay just like on the
	// captured system
	resolved, err := filepath.EvalSymlinks(filepath.Join(overlayDir, "sys/class/leds/input0::capslock"))
	c.Assert(err, IsNil)
	c.Check(resolved, Equals, filepath.Join(overlayDir, "sys/devices/platform/leds/leds/input0::capslock"))
}
