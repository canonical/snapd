/*
 * Copyright (C) 2021 Canonical Ltd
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

#ifndef SNAP_DEVICE_HELPER_H
#define SNAP_DEVICE_HELPER_H

struct sdh_invocation {
    const char *action;
    const char *tagname;
    const char *major;
    const char *minor;
    const char *subsystem;
};

int snap_device_helper_run(const struct sdh_invocation *inv);
int snap_device_helper_allow_nvidia_devices(const char *security_tag, const char *snap_instance);

#endif /* SNAP_DEVICE_HELPER_H */
