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
	"regexp"
	"sync"
)

// LazyRegexp returns a function that compiles a pattern on its first call and
// returns the cached *regexp.Regexp afterwards. It is meant for package-level
// regexps, to avoid compiling them at program startup.
func LazyRegexp(pattern string) func() *regexp.Regexp {
	// TODO:GOVERSION: use sync.OnceValue
	var once sync.Once
	var re *regexp.Regexp
	return func() *regexp.Regexp {
		once.Do(func() { re = regexp.MustCompile(pattern) })
		return re
	}
}
