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
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/snapcore/snapd/logger"
)

// sysfsRootDir is the root the live sysfs tree is read from. It is a variable
// so that tests can point it at a directory mimicking a device.
var sysfsRootDir = "/"

// sysfsCapture accumulates the sysfs topology of the running system as it is
// discovered. Entries are indexed by path so that the same path reached
// through several class links is only recorded once.
type sysfsCapture struct {
	// root is the resolved directory the live sysfs tree is read from,
	// "/" in production
	root string

	// entries are indexed by their slash-separated path relative to "/"
	entries map[string]overlayEntry
}

func newSysfsCapture() (*sysfsCapture, error) {
	// resolve the root once: a test root, and in principle a production
	// one, may itself contain symlinks which must not end up in the
	// logical paths
	root, err := filepath.EvalSymlinks(sysfsRootDir)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve sysfs root %q: %v", sysfsRootDir, err)
	}
	return &sysfsCapture{
		root:    root,
		entries: make(map[string]overlayEntry),
	}, nil
}

// sourcePath returns the live path to read for the sysfs path relPath, for
// example "sys/class/leds" under the capture root.
func (sc *sysfsCapture) sourcePath(relPath string) string {
	return filepath.Join(sc.root, relPath)
}

// logicalPath converts p, a path under the capture root, into the
// slash-separated path relative to "/" used in hints documents, for example
// "sys/class/leds". This keeps the capture root out of the produced document.
func (sc *sysfsCapture) logicalPath(p string) (string, error) {
	rel, err := filepath.Rel(sc.root, p)
	if err != nil {
		return "", fmt.Errorf("cannot determine the sysfs path of %q: %v", p, err)
	}
	rel = filepath.ToSlash(rel)
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("cannot capture %q: outside of the sysfs root %q", p, sc.root)
	}
	return rel, nil
}

// record adds the entry e, unless already known, together with all the
// directories leading to it, which a hints document describes explicitly.
func (sc *sysfsCapture) record(e overlayEntry) error {
	if _, ok := sc.entries[e.path]; ok {
		return nil
	}
	sc.entries[e.path] = e

	for parent := path.Dir(e.path); parent != "."; parent = path.Dir(parent) {
		if _, ok := sc.entries[parent]; ok {
			// and so are all of its own parents
			return nil
		}
		info, err := os.Lstat(sc.sourcePath(parent))
		if err != nil {
			return fmt.Errorf("cannot capture %q: %v", sc.sourcePath(parent), err)
		}
		if !info.IsDir() {
			return fmt.Errorf("cannot capture %q: not a directory", sc.sourcePath(parent))
		}
		sc.entries[parent] = overlayEntry{
			path: parent,
			typ:  hintsDirectory,
			mode: info.Mode().Perm(),
		}
	}
	return nil
}

func (sc *sysfsCapture) addDir(p string) error {
	logical, err := sc.logicalPath(p)
	if err != nil {
		return err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("cannot capture %q: %v", p, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("cannot capture %q: not a directory", p)
	}
	return sc.record(overlayEntry{
		path: logical,
		typ:  hintsDirectory,
		mode: info.Mode().Perm(),
	})
}

func (sc *sysfsCapture) addFile(p string) error {
	logical, err := sc.logicalPath(p)
	if err != nil {
		return err
	}
	info, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("cannot capture %q: %v", p, err)
	}
	if info.Size() > maxHintsFileSize {
		return fmt.Errorf("cannot capture %q: size %d exceeds the maximum of %d bytes", p, info.Size(), maxHintsFileSize)
	}
	return sc.record(overlayEntry{
		path: logical,
		typ:  hintsFile,
		mode: info.Mode().Perm(),
		size: info.Size(),
	})
}

func (sc *sysfsCapture) addLink(p, target string) error {
	logical, err := sc.logicalPath(p)
	if err != nil {
		return err
	}
	return sc.record(overlayEntry{
		path:   logical,
		typ:    hintsSymlink,
		target: target,
	})
}

// formatHintsPermissions returns the permission bits of mode as written in
// hints documents, for example "0755".
func formatHintsPermissions(mode os.FileMode) string {
	return fmt.Sprintf("%04o", mode.Perm())
}

// hintsTree returns the captured topology as the root entries of a hints
// document, or nil if nothing relevant was found on the system.
func (sc *sysfsCapture) hintsTree() hintsEntries {
	if len(sc.entries) == 0 {
		return nil
	}

	paths := make([]string, 0, len(sc.entries))
	for p := range sc.entries {
		paths = append(paths, p)
	}
	// a directory is a prefix of its entries, so it sorts before them
	sort.Strings(paths)

	root := make(hintsEntries)
	dirs := map[string]hintsEntries{".": root}
	for _, p := range paths {
		e := sc.entries[p]
		node := &hintsEntry{Type: e.typ}
		switch e.typ {
		case hintsDirectory:
			node.Permissions = formatHintsPermissions(e.mode)
			node.Entries = make(hintsEntries)
			dirs[p] = node.Entries
		case hintsFile:
			size := e.size
			node.Permissions = formatHintsPermissions(e.mode)
			node.Size = &size
		case hintsSymlink:
			node.Target = e.target
		}
		// all the parents were recorded along with the entry
		dirs[path.Dir(p)][path.Base(p)] = node
	}

	mergeHintsDirectories(root)
	return root
}

// mergeHintsDirectories rewrites entries so that each chain of nested
// directories, with the same permissions and no other entries along the way,
// is described by a single entry named after all of them, for example
// "devices/platform/leds".
func mergeHintsDirectories(entries hintsEntries) {
	for _, name := range sortedHintsNames(entries) {
		e := entries[name]
		if e.Type != hintsDirectory {
			continue
		}
		// merge the chains below first, the only remaining entry
		// then already names the whole chain below it
		mergeHintsDirectories(e.Entries)
		if len(e.Entries) != 1 {
			continue
		}
		for childName, child := range e.Entries {
			if child.Type == hintsDirectory && child.Permissions == e.Permissions {
				delete(entries, name)
				entries[name+"/"+childName] = child
			}
		}
	}
}

// captureFiles records the regular files found directly in dir, at the path
// the system resolves them to.
func (sc *sysfsCapture) captureFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot read directory %q: %v", dir, err)
	}

	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		p, err := filepath.EvalSymlinks(filepath.Join(dir, e.Name()))
		if err != nil {
			// vanished or unreadable, nothing to record
			continue
		}
		if err := sc.addFile(p); err != nil {
			return err
		}
	}

	return nil
}

// captureLinks records the symlinks found directly in dir, preserving their
// raw targets.
func (sc *sysfsCapture) captureLinks(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot read directory %q: %v", dir, err)
	}

	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		linkPath := filepath.Join(dir, e.Name())
		target, err := os.Readlink(linkPath)
		if err != nil {
			return fmt.Errorf("cannot read symlink %q: %v", linkPath, err)
		}
		if err := sc.addLink(linkPath, target); err != nil {
			return err
		}
	}

	return nil
}

// captureSubdirs records the subdirectories found directly in dir, at the path
// the system resolves them to, together with their direct regular files.
func (sc *sysfsCapture) captureSubdirs(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("cannot read directory %q: %v", dir, err)
	}

	for _, e := range entries {
		if !e.Type().IsDir() {
			continue
		}
		p, err := filepath.EvalSymlinks(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if err := sc.addDir(p); err != nil {
			return err
		}
		if err := sc.captureFiles(p); err != nil {
			return err
		}
	}

	return nil
}

// captureClassDir records classDir itself, the backing device directory behind
// each of its class symlinks, and the direct entries of both. An empty class
// directory is recorded as well, its mere existence matters to the interfaces
// looking at it.
func (sc *sysfsCapture) captureClassDir(classDir string) error {
	if err := sc.addDir(classDir); err != nil {
		return err
	}

	entries, err := os.ReadDir(classDir)
	if err != nil {
		return fmt.Errorf("cannot read directory %q: %v", classDir, err)
	}

	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		linkPath := filepath.Join(classDir, e.Name())

		// the backing device directory, as the system resolves it
		deviceDir, err := filepath.EvalSymlinks(linkPath)
		if err != nil {
			// dangling link, there is nothing to mirror behind it
			continue
		}

		// the raw target is preserved so that the overlay reproduces
		// the relative class links of the device verbatim
		target, err := os.Readlink(linkPath)
		if err != nil {
			return fmt.Errorf("cannot read symlink %q: %v", linkPath, err)
		}
		if err := sc.addLink(linkPath, target); err != nil {
			return err
		}
		if err := sc.addDir(deviceDir); err != nil {
			return err
		}

		if err := sc.captureSubdirs(deviceDir); err != nil {
			return err
		}
		if err := sc.captureFiles(deviceDir); err != nil {
			return err
		}
		if err := sc.captureLinks(deviceDir); err != nil {
			return err
		}
	}

	// regular files and subdirectories sitting directly in the class
	// directory rather than behind a class link
	if err := sc.captureFiles(classDir); err != nil {
		return err
	}
	return sc.captureSubdirs(classDir)
}

// captureSysfsHints inspects the permitted sys/class roots of the running
// system and returns the topology needed to reconstruct them elsewhere, as the
// root entries of a hints document, or nil if nothing relevant was found.
func captureSysfsHints() (hintsEntries, error) {
	sc, err := newSysfsCapture()
	if err != nil {
		return nil, err
	}

	for _, relPath := range permitedSysfsOverlays {
		// only the class roots are walked: the sys/devices paths are
		// captured as the real targets of the class symlinks, exactly
		// as the device exposes them
		if !strings.HasPrefix(relPath, "sys/class/") {
			continue
		}
		classDir := sc.sourcePath(relPath)
		if _, err := os.Lstat(classDir); err != nil {
			if os.IsNotExist(err) {
				// the class is not present on this system
				continue
			}
			return nil, fmt.Errorf("cannot stat %q: %v", classDir, err)
		}
		if err := sc.captureClassDir(classDir); err != nil {
			return nil, err
		}
	}

	return sc.hintsTree(), nil
}

// WritePreseedHints captures the properties of the running system that are
// needed to preseed an image for it on a different build host, and writes them
// to hintsFile as a preseed hints document. The destination must not exist yet
// and nothing is left behind if the capture or the write fails.
func WritePreseedHints(hintsFile string) (err error) {
	f, err := os.OpenFile(hintsFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("preseed hints file %q already exists, remove it first", hintsFile)
		}
		return fmt.Errorf("cannot create preseed hints file: %v", err)
	}
	// err is a named return value, so this runs on every exit path and can
	// still change what the function returns
	defer func() {
		// writes are buffered, so a write failure may only surface when
		// closing; report it unless something already went wrong, in
		// which case that error is the more informative one
		if cerr := f.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("cannot write preseed hints file %q: %v", hintsFile, cerr)
		}
		if err != nil {
			// never leave a partially written hints file behind
			if e := os.Remove(hintsFile); e != nil && !os.IsNotExist(e) {
				logger.Noticef("cannot remove partially written preseed hints file %q: %v", hintsFile, e)
			}
		}
	}()

	root, err := captureSysfsHints()
	if err != nil {
		return err
	}
	doc := &hintsDoc{
		Version: preseedHintsVersion,
		Root:    root,
	}
	// the produced document must be one this package can consume again,
	// rather than one rejected later at prepare-image time
	if _, err = expandHints(doc); err != nil {
		return fmt.Errorf("cannot capture sysfs hints: %v", err)
	}

	// deterministic, as maps are written with sorted keys, and human
	// inspectable, with a final newline
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot serialize preseed hints: %v", err)
	}
	data = append(data, '\n')

	if _, err = f.Write(data); err != nil {
		return fmt.Errorf("cannot write preseed hints file %q: %v", hintsFile, err)
	}

	// the deferred close reports any buffered write failure
	return nil
}
