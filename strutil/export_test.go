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

package strutil

var (
	VersionIsValid = versionIsValid
	IsTestBinary   = isTestBinary
)

// testutil.Backup cannot be used here as testutil imports strutil.
func MockIsTestBinary(f func() bool) (restore func()) {
	prev := isTestBinary
	isTestBinary = f
	return func() { isTestBinary = prev }
}
