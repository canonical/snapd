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

package preseed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/snapcore/snapd/logger"
)

// preseedHintsVersion is the version of the preseed hints document written
// and understood by this package. It is bumped whenever the meaning of the
// existing fields changes.
const preseedHintsVersion = 1

// maxHintsFileSize is the largest size a file of a hints document may have.
// sysfs attributes report the page size of the device kernel, so this leaves
// plenty of room while preventing a hints document from making the overlay
// arbitrarily large.
const maxHintsFileSize = 16 * 1024 * 1024

// hintsTopLevelDir is the only top level directory a hints document may
// describe.
const hintsTopLevelDir = "sys"

// Types of the entries of a hints document.
const (
	hintsDirectory = "directory"
	hintsFile      = "file"
	hintsSymlink   = "symlink"
)

// hintsDoc is the on-disk representation of a preseed hints document. Hints
// describe the properties of a target device that are needed to preseed an
// image for it on a build host that is not the device itself.
type hintsDoc struct {
	// Version is the hints document version, see preseedHintsVersion.
	Version int `json:"version"`
	// Root describes the filesystem tree of the target device, starting
	// at "/". It is absent when nothing relevant was found on the device.
	Root hintsEntries `json:"root,omitempty"`
}

// hintsEntries maps the names of the entries of a directory to their
// description. A name made of several slash-separated components, for
// example "devices/platform", stands for a chain of nested directories which
// all have the permissions of the described directory.
type hintsEntries map[string]*hintsEntry

// hintsEntry describes one filesystem entry of the target device.
type hintsEntry struct {
	// Type is one of hintsDirectory, hintsFile or hintsSymlink.
	Type string `json:"type"`
	// Permissions are the octal permission bits of a directory or a
	// file, for example "0755".
	Permissions string `json:"permissions,omitempty"`
	// Size is the size of a file. Files are reproduced as sparse files of
	// that size, their content is never relevant for preseeding.
	Size *int64 `json:"size,omitempty"`
	// Target is the raw target of a symlink. It is reproduced verbatim and
	// deliberately not resolved: sysfs class links are relative and the
	// consumers of the overlay resolve them themselves.
	Target string `json:"target,omitempty"`
	// Entries are the entries of a directory.
	Entries hintsEntries `json:"entries,omitempty"`
}

// UnmarshalJSON decodes the entries of a directory. Unlike the default
// decoding of maps it rejects duplicated names, instead of silently keeping
// the last one, and it rejects unknown fields in the entries.
func (es *hintsEntries) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return nil
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("entries must be an object")
	}

	entries := make(hintsEntries)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		// object keys are always strings
		name := tok.(string)
		if _, ok := entries[name]; ok {
			return fmt.Errorf("duplicated entry %q", name)
		}
		var entry hintsEntry
		if err := dec.Decode(&entry); err != nil {
			return err
		}
		entries[name] = &entry
	}
	if _, err := dec.Token(); err != nil {
		return err
	}

	*es = entries
	return nil
}

// readPreseedHints reads and strictly decodes the single hints document in
// hintsFile, rejecting unknown fields, duplicated entries and unsupported
// versions.
func readPreseedHints(hintsFile string) (*hintsDoc, error) {
	f, err := os.Open(hintsFile)
	if err != nil {
		return nil, fmt.Errorf("cannot open preseed hints file: %v", err)
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()

	var doc hintsDoc
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("cannot parse preseed hints file %q: %v", hintsFile, err)
	}
	// a hints file carries exactly one document
	if dec.More() {
		return nil, fmt.Errorf("cannot parse preseed hints file %q: unexpected content after the hints document", hintsFile)
	}

	switch doc.Version {
	case 0:
		return nil, fmt.Errorf("cannot use preseed hints file %q: missing version", hintsFile)
	case preseedHintsVersion:
	default:
		return nil, fmt.Errorf("cannot use preseed hints file %q: unsupported version %d, expected %d", hintsFile, doc.Version, preseedHintsVersion)
	}

	return &doc, nil
}

// overlayEntry is one entry to create in the overlay, as expanded from a
// hints document.
type overlayEntry struct {
	// path is slash-separated and relative to "/", for example
	// "sys/class/leds"
	path   string
	typ    string
	mode   os.FileMode
	size   int64
	target string
}

var hintsPermissionsRegexp = regexp.MustCompile(`^0[0-7]{3}$`)

// parseHintsPermissions parses permission bits written as four octal digits,
// for example "0755".
func parseHintsPermissions(perms string) (os.FileMode, error) {
	if !hintsPermissionsRegexp.MatchString(perms) {
		return 0, fmt.Errorf("invalid permissions %q", perms)
	}
	mode, err := strconv.ParseUint(perms, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid permissions %q", perms)
	}
	return os.FileMode(mode), nil
}

// sortedHintsNames returns the names of entries in ascending order.
func sortedHintsNames(entries hintsEntries) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// joinHintsPath appends name to the hints path parent, which is empty for the
// root.
func joinHintsPath(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// splitHintsName returns the components of the entry name, checking that
// each of them names an entry inside of its parent directory.
func splitHintsName(name string) ([]string, error) {
	if name == "" {
		return nil, fmt.Errorf("empty name")
	}
	components := strings.Split(name, "/")
	for _, comp := range components {
		switch {
		case comp == "":
			return nil, fmt.Errorf("empty path component")
		case comp == "." || comp == "..":
			return nil, fmt.Errorf("%q path component", comp)
		case strings.ContainsRune(comp, '\\'):
			return nil, fmt.Errorf("backslash in path component")
		}
	}
	return components, nil
}

// validateHintsEntry checks that entry carries the fields of its type, and
// only them, and returns its mode and size.
func validateHintsEntry(entry *hintsEntry, multiComponent bool) (mode os.FileMode, size int64, err error) {
	switch entry.Type {
	case hintsDirectory, hintsFile, hintsSymlink:
	case "":
		return 0, 0, fmt.Errorf("missing type")
	default:
		return 0, 0, fmt.Errorf("unknown type %q", entry.Type)
	}

	if multiComponent && entry.Type != hintsDirectory {
		return 0, 0, fmt.Errorf("only directories can have a name with several path components")
	}

	if entry.Type == hintsSymlink {
		if entry.Permissions != "" {
			return 0, 0, fmt.Errorf("permissions are not supported for symlinks")
		}
	} else {
		if entry.Permissions == "" {
			return 0, 0, fmt.Errorf("missing permissions")
		}
		if mode, err = parseHintsPermissions(entry.Permissions); err != nil {
			return 0, 0, err
		}
	}

	if entry.Type == hintsFile {
		if entry.Size == nil {
			return 0, 0, fmt.Errorf("missing size")
		}
		size = *entry.Size
		if size < 0 {
			return 0, 0, fmt.Errorf("invalid size %d", size)
		}
		if size > maxHintsFileSize {
			return 0, 0, fmt.Errorf("size %d exceeds the maximum of %d bytes", size, maxHintsFileSize)
		}
	} else if entry.Size != nil {
		return 0, 0, fmt.Errorf("size is only supported for files")
	}

	if entry.Type == hintsSymlink {
		if entry.Target == "" {
			return 0, 0, fmt.Errorf("missing target")
		}
	} else if entry.Target != "" {
		return 0, 0, fmt.Errorf("target is only supported for symlinks")
	}

	if entry.Type != hintsDirectory && entry.Entries != nil {
		return 0, 0, fmt.Errorf("entries are only supported for directories")
	}

	return mode, size, nil
}

// expandHintsEntries validates entries, the entries of the directory at the
// hints path parent, and appends them to out, together with all their nested
// entries. Every directory is appended before its entries.
func expandHintsEntries(parent string, entries hintsEntries, out []overlayEntry) ([]overlayEntry, error) {
	names := sortedHintsNames(entries)

	// the first path component of every name, so that two names can
	// never describe the same entry, as for "devices" and
	// "devices/platform"
	firsts := make(map[string]string, len(names))
	for _, name := range names {
		p := joinHintsPath(parent, name)
		components, err := splitHintsName(name)
		if err != nil {
			return nil, fmt.Errorf("invalid entry name %q: %v", p, err)
		}
		if other, ok := firsts[components[0]]; ok {
			return nil, fmt.Errorf("entries %q and %q both describe %q",
				joinHintsPath(parent, other), p, joinHintsPath(parent, components[0]))
		}
		firsts[components[0]] = name

		entry := entries[name]
		mode, size, err := validateHintsEntry(entry, len(components) > 1)
		if err != nil {
			return nil, fmt.Errorf("invalid entry %q: %v", p, err)
		}

		// the intermediate directories of a name with several path
		// components share the permissions of the described directory
		for i := 1; i < len(components); i++ {
			out = append(out, overlayEntry{
				path: joinHintsPath(parent, strings.Join(components[:i], "/")),
				typ:  hintsDirectory,
				mode: mode,
			})
		}
		out = append(out, overlayEntry{
			path:   p,
			typ:    entry.Type,
			mode:   mode,
			size:   size,
			target: entry.Target,
		})

		if entry.Type == hintsDirectory {
			if out, err = expandHintsEntries(p, entry.Entries, out); err != nil {
				return nil, err
			}
		}
	}

	return out, nil
}

// expandHints validates the tree of the hints document and returns the flat
// list of the entries it describes, each directory before its entries.
func expandHints(doc *hintsDoc) ([]overlayEntry, error) {
	for _, name := range sortedHintsNames(doc.Root) {
		first, _, _ := strings.Cut(name, "/")
		if first != hintsTopLevelDir {
			return nil, fmt.Errorf("unsupported top level entry %q, only %q is supported", name, hintsTopLevelDir)
		}
	}
	return expandHintsEntries("", doc.Root, nil)
}

// makeOverlayTempDir creates the temporary directory backing a materialized
// sysfs overlay. It is a variable so that tests can inject failures.
var makeOverlayTempDir = func() (string, error) {
	return os.MkdirTemp("", "snapd-sysfs-overlay-")
}

// makeOverlayCleanup returns an idempotent function removing overlayDir.
func makeOverlayCleanup(overlayDir string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			// the overlay reproduces the permissions of the device,
			// including read-only directories which would prevent
			// removing their entries when not running as root
			err := filepath.WalkDir(overlayDir, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.IsDir() {
					// a directory is visited before being read,
					// so this also makes it listable
					err = os.Chmod(p, 0700)
				}
				return err
			})
			if err != nil {
				logger.Noticef("cannot make temporary sysfs overlay %q writable: %v", overlayDir, err)
			}
			if err := os.RemoveAll(overlayDir); err != nil {
				logger.Noticef("cannot remove temporary sysfs overlay %q: %v", overlayDir, err)
			}
		})
	}
}

// createSysfsOverlay populates overlayDir with entries, which must have been
// expanded from a validated hints document. Symlinks are created after
// directories and files so that no overlay path is ever resolved through a
// symlink coming from the hints document, and directories get their
// permissions last so that read-only ones can still be populated.
func createSysfsOverlay(overlayDir string, entries []overlayEntry) error {
	// hints paths are slash-separated and relative to "/", they are only
	// turned into filesystem paths, with filepath, when an entry is
	// actually created
	var dirs, links []overlayEntry
	for _, e := range entries {
		dst := filepath.Join(overlayDir, e.path)
		switch e.typ {
		case hintsDirectory:
			if err := os.Mkdir(dst, 0700); err != nil {
				return fmt.Errorf("cannot create sysfs overlay directory %q: %v", e.path, err)
			}
			dirs = append(dirs, e)
		case hintsFile:
			if err := createSysfsOverlayFile(dst, e); err != nil {
				return fmt.Errorf("cannot create sysfs overlay file %q: %v", e.path, err)
			}
		case hintsSymlink:
			links = append(links, e)
		}
	}

	for _, e := range links {
		if err := os.Symlink(e.target, filepath.Join(overlayDir, e.path)); err != nil {
			return fmt.Errorf("cannot create sysfs overlay symlink %q: %v", e.path, err)
		}
	}

	// entries come before their nested entries, so going backwards
	// changes the permissions of a directory once nothing else needs to
	// be created in it
	for i := len(dirs) - 1; i >= 0; i-- {
		e := dirs[i]
		if err := os.Chmod(filepath.Join(overlayDir, e.path), e.mode); err != nil {
			return fmt.Errorf("cannot set permissions of sysfs overlay directory %q: %v", e.path, err)
		}
	}

	return nil
}

// createSysfsOverlayFile creates the file dst as a sparse file of the size and
// permissions described by e. The content of the entries of the target device
// is never relevant for preseeding, so nothing is ever written to it.
func createSysfsOverlayFile(dst string, e overlayEntry) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err := f.Truncate(e.size); err != nil {
		f.Close()
		return err
	}
	// set explicitly, the mode given when creating the file is subject to
	// the umask
	if err := f.Chmod(e.mode); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// CreateSysfsOverlayFromHints materializes the preseed hints document in
// hintsFile as a temporary sysfs overlay directory, suitable for
// image.Options.SysfsOverlay. On success it returns the overlay directory and
// an idempotent cleanup function which the caller must invoke once it is done
// with the overlay. Nothing is left behind when an error is returned.
func CreateSysfsOverlayFromHints(hintsFile string) (overlayDir string, cleanup func(), err error) {
	doc, err := readPreseedHints(hintsFile)
	if err != nil {
		return "", nil, err
	}

	entries, err := expandHints(doc)
	if err != nil {
		return "", nil, fmt.Errorf("cannot use preseed hints file %q: %v", hintsFile, err)
	}

	overlayDir, err = makeOverlayTempDir()
	if err != nil {
		return "", nil, fmt.Errorf("cannot create sysfs overlay directory: %v", err)
	}
	cleanup = makeOverlayCleanup(overlayDir)

	if err := createSysfsOverlay(overlayDir, entries); err != nil {
		// never leave a partial overlay behind
		cleanup()
		return "", nil, err
	}

	return overlayDir, cleanup, nil
}
