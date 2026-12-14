// -*- Mode: Go; indent-tabs-mode: t -*-

/*
 * Copyright (C) 2018 Canonical Ltd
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

package strutil

import (
	"os"
	"regexp"
	"strings"
	"sync"
)

// isTestBinary mirrors osutil.IsTestBinary, which cannot be used here as
// osutil imports strutil. It avoids a regexp as it runs for every LazyRegexp
// at package init.
var isTestBinary = func() bool {
	if len(os.Args) == 0 {
		return false
	}
	exe := os.Args[0]
	return (strings.HasSuffix(exe, ".test") && strings.Contains(exe, "go-build")) ||
		strings.Contains(exe, "/debug.test")
}

// LazyRegexp returns a function that compiles a pattern on its first call and
// returns the cached *regexp.Regexp afterwards. It is meant for package-level
// regexps, to avoid compiling them at program startup. In test binaries the
// pattern is compiled immediately, so that invalid patterns are caught by
// unit tests even if they are never used.
func LazyRegexp(pattern string) func() *regexp.Regexp {
	if isTestBinary() {
		re := regexp.MustCompile(pattern)
		return func() *regexp.Regexp { return re }
	}

	// TODO:GOVERSION: use sync.OnceValue
	var once sync.Once
	var re *regexp.Regexp
	return func() *regexp.Regexp {
		once.Do(func() { re = regexp.MustCompile(pattern) })
		return re
	}
}
