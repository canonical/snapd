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

#include "udev-support.c"

#include <glib.h>

static void test_sc_security_to_udev_tag(void) {
    const char *security_tags[] = {
        "snap.foo.app",
        "snap.foo.hook.configure",
        "snap.foo+bar.hook.install",
        "snap.foo_instance+bar.hook.install",
    };
    const char *udev_tags[] = {
        "snap_foo_app",
        "snap_foo_hook_configure",
        "snap_foo__bar_hook_install",
        "snap_foo_instance__bar_hook_install",
    };

    for (size_t index = 0; index < G_N_ELEMENTS(security_tags); ++index) {
        char *tag SC_CLEANUP(sc_cleanup_string) = sc_security_to_udev_tag(security_tags[index]);
        g_assert_cmpstr(tag, ==, udev_tags[index]);
    }
}

static void test_sc_read_device_cgroup_options(void) {
    const char *policies[] = {
        "# old policy, no creation permission\n",
        "snap.foo.setup:allow-mknod-char=false\n",
        "snap.foo.setup:allow-mknod-char=yes\n",
        "snap.foo.setup:allow-mknod-char=TRUE\n",
        "snap.foo.other:allow-mknod-char=true\n",
        "snap.foo.setup:allow-mknod-char=true\n",
        "self-managed=true\nnon-strict=true\nsnap.foo.setup:allow-mknod-char=true\n",
        "snap.foo+comp.hook.install:allow-mknod-char=true\n",
        "snap.foo.setup:allow-mknod-block=true\n",
        "snap.foo.setup:allow-mknod-char=true\nsnap.foo.setup:allow-mknod-block=true\n",
        "snap.foo+comp.hook.install:allow-mknod-block=true\n",
        "snap.foo.setup:allow-mknod-block=false\n",
        "snap.foo.setup:allow-mknod-block=yes\n",
        "snap.foo.setup:allow-mknod-block=TRUE\n",
        "allow-mknod-char=true\nallow-mknod-block=true\n",
        ":allow-mknod-char=true\n:allow-mknod-block=true\n",
    };
    for (size_t i = 0; i < G_N_ELEMENTS(policies); i++) {
        FILE *stream SC_CLEANUP(sc_cleanup_file) = fmemopen((void *)policies[i], strlen(policies[i]), "r");
        g_assert_nonnull(stream);
        struct sc_device_cgroup_options opts = {0};
        sc_read_device_cgroup_options(stream, "snap.foo.setup", &opts);
        g_assert_cmpint(opts.allow_mknod_char, ==, i == 5 || i == 6 || i == 9);
        g_assert_cmpint(opts.allow_mknod_block, ==, i == 8 || i == 9);
        g_assert_cmpint(opts.self_managed, ==, i == 6);
        g_assert_cmpint(opts.non_strict, ==, i == 6);

        sc_read_device_cgroup_options(stream, "snap.foo+comp.hook.install", &opts);
        g_assert_cmpint(opts.allow_mknod_char, ==, i == 7);
        g_assert_cmpint(opts.allow_mknod_block, ==, i == 10);
    }
}

static void test_sc_setup_device_cgroup_from_existing(void) {
    if (g_test_subprocess()) {
        sc_setup_device_cgroup("snap.foo.setup", SC_DEVICE_CGROUP_MODE_REQUIRED, SC_DEVICE_CGROUP_FROM_EXISTING);
        g_assert_not_reached();
    }
    g_test_trap_subprocess(NULL, 0, 0);
    g_test_trap_assert_failed();
    g_test_trap_assert_stderr("*internal error: invalid device cgroup setup flags*");
}

static void __attribute__((constructor)) init(void) {
    g_test_add_func("/udev/security_to_udev_tag", test_sc_security_to_udev_tag);
    g_test_add_func("/udev/read_device_cgroup_options", test_sc_read_device_cgroup_options);
    g_test_add_func("/udev/setup_device_cgroup_from_existing", test_sc_setup_device_cgroup_from_existing);
}
