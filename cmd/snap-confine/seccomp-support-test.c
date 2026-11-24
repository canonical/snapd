/*
 * Copyright (C) 2024 Canonical Ltd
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

#include "seccomp-support.c"
#include "seccomp-support-ext.c"

#include <glib.h>
#include <glib/gstdio.h>

#include "../libsnap-confine-private/test-utils.h"  // For rm_rf_tmp

static void make_seccomp_profile(struct sc_seccomp_file_header *hdr, int *fd, char **fname) {
    *fd = g_file_open_tmp(NULL, fname, NULL);
    g_assert_true(*fd > 0);
    int written = write(*fd, hdr, sizeof(struct sc_seccomp_file_header));
    g_assert_true(written == sizeof(struct sc_seccomp_file_header));
}

static void test_must_read_and_validate_header_from_file__happy(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 1,
    };
    char SC_CLEANUP(sc_cleanup_string) *profile = NULL;
    int SC_CLEANUP(sc_cleanup_close) fd = 0;
    make_seccomp_profile(&hdr, &fd, &profile);

    FILE *file SC_CLEANUP(sc_cleanup_file) = fopen(profile, "rb");
    sc_must_read_and_validate_header_from_file(file, profile, &hdr);
    g_assert_true(file != NULL);
}

static void test_must_read_and_validate_header_from_file__missing_file(void) {
    struct sc_seccomp_file_header hdr;
    const char *profile = "/path/to/missing/file";
    const char *expected_err = "cannot open seccomp filter /path/to/missing/file: No such file or directory\n";

    if (g_test_subprocess()) {
        FILE *file SC_CLEANUP(sc_cleanup_file) = fopen(profile, "rb");
        sc_must_read_and_validate_header_from_file(file, profile, &hdr);
        // the function above is expected to call die()
        g_assert_not_reached();
        // reference "file" to keep the compiler from warning
        // that "file" is unused
        g_assert_null(file);
    }
    g_test_trap_subprocess(NULL, 0, 0);
    g_test_trap_assert_failed();
    g_test_trap_assert_stderr(expected_err);
}

static void must_read_and_validate_header_from_file_dies_with(struct sc_seccomp_file_header hdr, const char *err_msg) {
    if (g_test_subprocess()) {
        char SC_CLEANUP(sc_cleanup_string) *profile = NULL;
        int SC_CLEANUP(sc_cleanup_close) fd = 0;
        make_seccomp_profile(&hdr, &fd, &profile);

        FILE *file SC_CLEANUP(sc_cleanup_file) = fopen(profile, "rb");
        sc_must_read_and_validate_header_from_file(file, profile, &hdr);
        // the function above is expected to call die()
        g_assert_not_reached();
        // reference "file" to keep the compiler from warning
        // that "file" is unused
        g_assert_null(file);
    }

    g_test_trap_subprocess(NULL, 0, 0);
    g_test_trap_assert_failed();
    g_test_trap_assert_stderr(err_msg);
}

static void test_must_read_and_validate_header_from_file__invalid_header(void) {
    //  when we stop supporting 14.04 we could just use hdr = {0}
    struct sc_seccomp_file_header hdr;
    memset(&hdr, 0, sizeof hdr);
    const char *expected_err = "unexpected seccomp header: 00\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

static void test_must_read_and_validate_header_from_file__invalid_version(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 0,
    };
    const char *expected_err = "unexpected seccomp file version: 0\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

static void test_must_read_and_validate_header_from_file__len_allow_too_big(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 1,
        .len_allow_filter = MAX_BPF_SIZE + 1,
    };
    const char *expected_err = "allow filter size too big 32769\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

static void test_must_read_and_validate_header_from_file__len_allow_no_multiplier(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 1,
        .len_allow_filter = sizeof(struct sock_filter) + 1,
    };
    const char *expected_err = "allow filter size not multiple of sock_filter\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

static void test_must_read_and_validate_header_from_file__len_deny_too_big(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 1,
        .len_deny_filter = MAX_BPF_SIZE + 1,
    };
    const char *expected_err = "deny filter size too big 32769\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

static void test_must_read_and_validate_header_from_file__len_deny_no_multiplier(void) {
    struct sc_seccomp_file_header hdr = {
        .header[0] = 'S',
        .header[1] = 'C',
        .version = 1,
        .len_deny_filter = sizeof(struct sock_filter) + 1,
    };
    const char *expected_err = "deny filter size not multiple of sock_filter\n";
    must_read_and_validate_header_from_file_dies_with(hdr, expected_err);
}

/* Create a directory layout root/.../bpf and place a "<tag>.src" file in it,
 * returning the bpf dir in out_bpf_dir (if not NULL). */
static char *make_seccomp_profiles_dir(const char *tag, char **out_bpf_dir) {
    char *root = g_dir_make_tmp("snapd-seccomp-test-XXXXXX", NULL);
    g_assert_nonnull(root);
    char *bpf_dir = g_build_filename(root, "var", "lib", "snapd", "seccomp", "bpf", NULL);
    g_assert_cmpint(g_mkdir_with_parents(bpf_dir, 0755), ==, 0);
    if (tag != NULL) {
        char *profile = g_build_filename(bpf_dir, tag, NULL);
        g_assert_true(g_file_set_contents(profile, "ALLOW\n", -1, NULL));
        g_free(profile);
    }
    if (out_bpf_dir != NULL) {
        *out_bpf_dir = bpf_dir;
    } else {
        g_free(bpf_dir);
    }
    return root;
}

static void test_seccomp_stat_has_strict_perms(void) {
    struct stat st = {0};

    /* root-owned, not writable by other */
    st.st_uid = 0;
    st.st_gid = 0;
    st.st_mode = S_IFREG | 0644;
    g_assert_true(sc_seccomp_stat_has_strict_perms(&st));
    st.st_mode = S_IFDIR | 0755;
    g_assert_true(sc_seccomp_stat_has_strict_perms(&st));
    st.st_mode = S_IFDIR | 0700;
    g_assert_true(sc_seccomp_stat_has_strict_perms(&st));

    /* not root-owned */
    st.st_uid = 1000;
    st.st_gid = 0;
    st.st_mode = S_IFREG | 0644;
    g_assert_false(sc_seccomp_stat_has_strict_perms(&st));
    st.st_uid = 0;
    st.st_gid = 1000;
    g_assert_false(sc_seccomp_stat_has_strict_perms(&st));

    /* writable by other */
    st.st_uid = 0;
    st.st_gid = 0;
    st.st_mode = S_IFREG | 0646;
    g_assert_false(sc_seccomp_stat_has_strict_perms(&st));
    st.st_mode = S_IFDIR | 0777;
    g_assert_false(sc_seccomp_stat_has_strict_perms(&st));
}

static void test_probe_security_tag_seccomp_profile__happy(void) {
    if (geteuid() != 0) {
        g_test_skip("the test requires root-owned files");
        return;
    }
    char *bpf_dir = NULL;
    char *root SC_CLEANUP(sc_cleanup_string) = make_seccomp_profiles_dir("snap.foo.bar.src", &bpf_dir);
    g_assert_nonnull(root);
    g_assert_cmpint(sc_probe_security_tag_seccomp_profile_in("snap.foo.bar", bpf_dir, 1), ==, SC_SECCOMP_PROFILE_OK);
    g_free(bpf_dir);
    rm_rf_tmp(root);
}

static void test_probe_security_tag_seccomp_profile__missing(void) {
    if (geteuid() != 0) {
        g_test_skip("the test requires root-owned files");
        return;
    }
    char *bpf_dir = NULL;
    /* no profile file created for the tag; use a short wait limit so that
     * the deterministic negative case does not spend the full production
     * timeout */
    char *root SC_CLEANUP(sc_cleanup_string) = make_seccomp_profiles_dir(NULL, &bpf_dir);
    g_assert_nonnull(root);
    g_assert_cmpint(sc_probe_security_tag_seccomp_profile_in("snap.foo.bar", bpf_dir, 1), ==,
                    SC_SECCOMP_PROFILE_MISSING);
    g_free(bpf_dir);
    rm_rf_tmp(root);
}

static void test_probe_security_tag_seccomp_profile__not_regular(void) {
    if (geteuid() != 0) {
        g_test_skip("the test requires root-owned files");
        return;
    }
    char *bpf_dir = NULL;
    char *root SC_CLEANUP(sc_cleanup_string) = make_seccomp_profiles_dir(NULL, &bpf_dir);
    g_assert_nonnull(root);
    /* create a directory where the profile file would be expected */
    char *profile = g_build_filename(bpf_dir, "snap.foo.bar.src", NULL);
    g_assert_cmpint(g_mkdir(profile, 0755), ==, 0);
    g_assert_cmpint(sc_probe_security_tag_seccomp_profile_in("snap.foo.bar", bpf_dir, 1), ==,
                    SC_SECCOMP_PROFILE_UNTRUSTED);
    g_free(profile);
    g_free(bpf_dir);
    rm_rf_tmp(root);
}

static void test_probe_security_tag_seccomp_profile__not_root_owned(void) {
    if (geteuid() != 0) {
        g_test_skip("the test requires the ability to chown to a non-root user");
        return;
    }
    char *bpf_dir = NULL;
    char *root SC_CLEANUP(sc_cleanup_string) = make_seccomp_profiles_dir("snap.foo.bar.src", &bpf_dir);
    g_assert_nonnull(root);
    /* make the profile file owned by a non-root user */
    char *profile = g_build_filename(bpf_dir, "snap.foo.bar.src", NULL);
    if (chown(profile, 1000, 1000) != 0) {
        /* the uid may not be mappable, e.g. inside a user namespace with a
         * single uid map */
        g_test_skip("cannot chown to a non-root user in this environment");
        g_free(profile);
        g_free(bpf_dir);
        rm_rf_tmp(root);
        return;
    }
    g_assert_cmpint(sc_probe_security_tag_seccomp_profile_in("snap.foo.bar", bpf_dir, 1), ==,
                    SC_SECCOMP_PROFILE_UNTRUSTED);
    g_free(profile);
    g_free(bpf_dir);
    rm_rf_tmp(root);
}

static void test_probe_security_tag_seccomp_profile__other_writable_dir(void) {
    if (geteuid() != 0) {
        g_test_skip("the test requires root-owned files");
        return;
    }
    char *bpf_dir = NULL;
    char *root SC_CLEANUP(sc_cleanup_string) = make_seccomp_profiles_dir("snap.foo.bar.src", &bpf_dir);
    g_assert_nonnull(root);
    /* make the bpf directory world writable */
    g_assert_cmpint(g_chmod(bpf_dir, 0777), ==, 0);
    g_assert_cmpint(sc_probe_security_tag_seccomp_profile_in("snap.foo.bar", bpf_dir, 1), ==,
                    SC_SECCOMP_PROFILE_UNTRUSTED);
    /* restore permissions so the cleanup can remove the tree */
    g_assert_cmpint(g_chmod(bpf_dir, 0755), ==, 0);
    g_free(bpf_dir);
    rm_rf_tmp(root);
}

static void __attribute__((constructor)) init(void) {
    g_test_add_func("/seccomp/stat_has_strict_perms", test_seccomp_stat_has_strict_perms);
    g_test_add_func("/seccomp/probe_security_tag_seccomp_profile/happy",
                    test_probe_security_tag_seccomp_profile__happy);
    g_test_add_func("/seccomp/probe_security_tag_seccomp_profile/missing",
                    test_probe_security_tag_seccomp_profile__missing);
    g_test_add_func("/seccomp/probe_security_tag_seccomp_profile/not_regular",
                    test_probe_security_tag_seccomp_profile__not_regular);
    g_test_add_func("/seccomp/probe_security_tag_seccomp_profile/not_root_owned",
                    test_probe_security_tag_seccomp_profile__not_root_owned);
    g_test_add_func("/seccomp/probe_security_tag_seccomp_profile/other_writable_dir",
                    test_probe_security_tag_seccomp_profile__other_writable_dir);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/happy",
                    test_must_read_and_validate_header_from_file__happy);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/missing_file",
                    test_must_read_and_validate_header_from_file__missing_file);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/invalid_header",
                    test_must_read_and_validate_header_from_file__invalid_header);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/invalid_version",
                    test_must_read_and_validate_header_from_file__invalid_version);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/len_allow_too_big",
                    test_must_read_and_validate_header_from_file__len_allow_too_big);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/len_allow_no_multiplier",
                    test_must_read_and_validate_header_from_file__len_allow_no_multiplier);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/len_deny_too_big",
                    test_must_read_and_validate_header_from_file__len_deny_too_big);
    g_test_add_func("/seccomp/must_read_and_validate_header_from_file/len_deny_no_multiplier",
                    test_must_read_and_validate_header_from_file__len_deny_no_multiplier);
}
