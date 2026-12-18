#!/usr/bin/env python3

import importlib.util
import json
import os
import tempfile
import unittest

_PATH = os.path.join(os.path.dirname(__file__), "latest-secboot-report.py")
_SPEC = importlib.util.spec_from_file_location("latest_secboot_report", _PATH)
if _SPEC is None or _SPEC.loader is None:
    raise RuntimeError(f"cannot load {_PATH}")
report = importlib.util.module_from_spec(_SPEC)
_SPEC.loader.exec_module(report)

NOTIFY_ENV = report.NOTIFY_ENV
WEBHOOK_ENV = report.WEBHOOK_ENV
NotifyError = report.NotifyError
is_true = report.is_true
mattermost_message = report.mattermost_message
notice_kind = report.notice_kind
notify_note = report.notify_note


class NoticeKindTests(unittest.TestCase):
    def test_fourth_success_posts(self):
        self.assertEqual(
            notice_kind("success", ["success", "success", "success"]),
            "success",
        )

    def test_fourth_failure_posts(self):
        self.assertEqual(
            notice_kind("failure", ["failure", "failure", "failure"]),
            "failure",
        )

    def test_three_in_a_row_stays_quiet(self):
        self.assertIsNone(notice_kind("success", ["success", "success"]))

    def test_longer_streak_stays_quiet(self):
        self.assertIsNone(
            notice_kind(
                "success", ["success", "success", "success", "success"]
            )
        )
        self.assertIsNone(
            notice_kind(
                "failure", ["failure", "failure", "failure", "failure"]
            )
        )

    def test_other_result_resets(self):
        self.assertIsNone(
            notice_kind("failure", ["success", "success", "success"])
        )
        self.assertIsNone(notice_kind("success", ["failure"]))

    def test_cancelled_resets(self):
        self.assertIsNone(
            notice_kind(
                "success", ["cancelled", "success", "success", "success"]
            )
        )
        self.assertIsNone(
            notice_kind(
                "failure", ["cancelled", "failure", "failure", "failure"]
            )
        )


class NotifyGateTests(unittest.TestCase):
    def test_only_true_enables_notify(self):
        self.assertTrue(is_true("true"))
        self.assertTrue(is_true(" TRUE "))
        self.assertFalse(is_true("false"))
        self.assertFalse(is_true(""))
        self.assertFalse(is_true(None))

    def test_notify_off_does_not_post(self):
        calls = []
        note = notify_note(
            {NOTIFY_ENV: "false", WEBHOOK_ENV: "https://hooks.example/hook"},
            "success",
            ["success", "success", "success"],
            "v1",
            lambda url, message: calls.append((url, message)),
        )
        self.assertIsNone(note)
        self.assertEqual(calls, [])

    def test_missing_webhook_is_recorded(self):
        note = notify_note(
            {NOTIFY_ENV: "true", WEBHOOK_ENV: ""},
            "failure",
            ["failure", "failure", "failure"],
            "v1",
            lambda url, message: None,
        )
        self.assertIn(WEBHOOK_ENV, note)

    def test_fourth_success_posts_run_link(self):
        calls = []
        env = {
            NOTIFY_ENV: "true",
            WEBHOOK_ENV: "https://hooks.example/hook",
            "GITHUB_SERVER_URL": "https://github.com",
            "GITHUB_REPOSITORY": "canonical/snapd",
            "GITHUB_RUN_ID": "99",
        }
        note = notify_note(
            env,
            "success",
            ["success", "success", "success"],
            "v1.2.3",
            lambda url, message: calls.append((url, message)),
        )
        self.assertEqual(note, report.SENT_NOTE)
        self.assertEqual(calls[0][0], "https://hooks.example/hook")
        self.assertIn("four successive successful runs", calls[0][1])
        self.assertIn(
            "https://github.com/canonical/snapd/actions/runs/99", calls[0][1]
        )
        self.assertIn("v1.2.3", calls[0][1])

    def test_webhook_error_is_recorded(self):
        def fail(url, message):
            raise NotifyError("HTTP 500")

        note = notify_note(
            {NOTIFY_ENV: "true", WEBHOOK_ENV: "https://hooks.example/hook"},
            "failure",
            ["failure", "failure", "failure"],
            "v1",
            fail,
        )
        self.assertIn("HTTP 500", note)

    def test_message_starts_with_preview_blocker(self):
        text = mattermost_message(
            "failure",
            "v1",
            "https://github.com/canonical/snapd/actions/runs/1",
        )
        self.assertTrue(text.startswith("[](mailto:advisory-tracker)"))
        self.assertIn(
            "[Run summary](https://github.com/canonical/snapd/actions/runs/1)",
            text,
        )

    def test_longer_streak_retries_a_lost_post(self):
        previous = ["success", "success", "success", "success"]
        self.assertEqual(
            report.notice_due(
                "success", previous, "Mattermost post failed: HTTP 500"
            ),
            "success",
        )
        self.assertEqual(
            report.notice_due(
                "failure", ["failure"] * 4, "Mattermost post skipped: set HOOK"
            ),
            "failure",
        )
        self.assertEqual(
            report.notice_due(
                "failure", ["failure"] * 4, report.DEFERRED_NOTE
            ),
            "failure",
        )
        self.assertIsNone(
            report.notice_due("success", previous, "posted fine")
        )
        self.assertIsNone(report.notice_due("success", previous, None))
        self.assertIsNone(
            report.notice_due("failure", ["failure"] * 4, report.SENT_NOTE)
        )

    def test_retry_posts_when_the_previous_report_failed(self):
        calls = []
        note = notify_note(
            {NOTIFY_ENV: "true", WEBHOOK_ENV: "https://hooks.example/hook"},
            "success",
            ["success", "success", "success", "success"],
            "v1",
            lambda url, message: calls.append((url, message)),
            "Mattermost post failed: HTTP 500",
        )
        self.assertEqual(note, report.SENT_NOTE)
        self.assertEqual(len(calls), 1)

    def test_sent_marker_survives_three_replacements(self):
        calls = []
        env = {
            NOTIFY_ENV: "true",
            WEBHOOK_ENV: "https://hooks.example/hook",
            report.TRIGGER_ENV: "schedule",
            report.ACTOR_ENV: APP_ACTOR,
            "GITHUB_ACTOR": APP_ACTOR,
            "GITHUB_RUN_ATTEMPT": "2",
        }
        jobs = [
            {
                "name": "spread nested-ubuntu-26.04 / run-spread",
                "conclusion": "failure",
            }
        ]
        previous = ["failure", "failure", "failure", "failure"]

        def post(url, message):
            calls.append(message)

        first = report.choose_note(
            env,
            "failure",
            jobs,
            previous,
            post,
            report.DEFERRED_NOTE,
            None,
            "v1",
        )
        self.assertEqual(first, report.SENT_NOTE)
        self.assertEqual(len(calls), 1)
        # The next replacement must keep the marker without posting.
        second = report.choose_note(
            env,
            "failure",
            jobs,
            previous,
            post,
            report.DEFERRED_NOTE,
            first,
            "v1",
        )
        self.assertEqual(second, report.SENT_NOTE)
        third = report.choose_note(
            env,
            "failure",
            jobs,
            previous,
            post,
            report.DEFERRED_NOTE,
            second,
            "v1",
        )
        self.assertEqual(third, report.SENT_NOTE)
        self.assertEqual(len(calls), 1)


APP_ACTOR = "latest-secboot[bot]"


def _schedule(
    run_id, conclusion, status="completed", actor=APP_ACTOR, title=None
):
    return {
        "id": run_id,
        "status": status,
        "conclusion": conclusion,
        "display_title": title or report.SCHEDULE_TITLE,
        "actor": {"login": actor},
    }


class ScheduleStreakTests(unittest.TestCase):
    def setUp(self):
        self._old_actor = os.environ.get(report.ACTOR_ENV)
        os.environ[report.ACTOR_ENV] = APP_ACTOR

    def tearDown(self):
        if self._old_actor is None:
            os.environ.pop(report.ACTOR_ENV, None)
        else:
            os.environ[report.ACTOR_ENV] = self._old_actor

    def test_manual_runs_are_omitted(self):
        runs = [
            _schedule(9, "failure"),
            _schedule(5, "failure", title="Latest secboot CI (manual)"),
            _schedule(4, "success"),
            _schedule(2, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, ["success", "success"])
        self.assertEqual(previous_id, "4")

    def test_open_schedule_run_stops_the_streak(self):
        runs = [
            _schedule(9, "success"),
            _schedule(8, "", status="in_progress"),
            _schedule(7, "success"),
            _schedule(6, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, [])
        self.assertEqual(previous_id, "")

    def test_open_run_hides_older_results(self):
        runs = [
            _schedule(9, "failure"),
            _schedule(8, "success"),
            _schedule(7, "", status="in_progress"),
            _schedule(6, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, ["success"])
        self.assertEqual(previous_id, "8")

    def test_newer_completed_run_is_not_history(self):
        runs = [
            _schedule(10, "failure"),
            _schedule(9, "success"),
            _schedule(8, "success"),
            _schedule(7, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, ["success", "success"])
        self.assertEqual(previous_id, "8")

    def test_newer_open_run_does_not_hide_older_history(self):
        runs = [
            _schedule(10, "", status="in_progress"),
            _schedule(9, "failure"),
            _schedule(8, "success"),
            _schedule(7, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, ["success", "success"])
        self.assertEqual(previous_id, "8")

    def test_missing_current_run_has_no_history(self):
        runs = [
            _schedule(8, "success"),
            _schedule(7, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "99")
        self.assertEqual(conclusions, [])
        self.assertEqual(previous_id, "")

    def test_human_schedule_title_is_ignored(self):
        runs = [
            _schedule(9, "failure"),
            _schedule(4, "success", actor="octocat"),
            _schedule(3, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, ["success"])
        self.assertEqual(previous_id, "3")

    def test_passed_env_chooses_the_actor(self):
        os.environ[report.ACTOR_ENV] = "someone-else[bot]"
        runs = [
            _schedule(9, "failure"),
            _schedule(3, "success", actor=APP_ACTOR),
        ]
        conclusions, previous_id = report.schedule_conclusions(
            runs,
            "9",
            {report.ACTOR_ENV: APP_ACTOR},
        )
        self.assertEqual(conclusions, ["success"])
        self.assertEqual(previous_id, "3")

    def test_empty_actor_counts_nothing(self):
        os.environ[report.ACTOR_ENV] = ""
        runs = [
            _schedule(9, "failure"),
            _schedule(3, "success"),
        ]
        conclusions, previous_id = report.schedule_conclusions(runs, "9")
        self.assertEqual(conclusions, [])
        self.assertEqual(previous_id, "")


class NotifyAllowedTests(unittest.TestCase):
    def _env(self, attempt="1"):
        return {
            report.TRIGGER_ENV: "schedule",
            report.ACTOR_ENV: APP_ACTOR,
            "GITHUB_ACTOR": APP_ACTOR,
            "GITHUB_RUN_ATTEMPT": attempt,
        }

    def test_success_can_post_on_the_first_attempt(self):
        self.assertTrue(report.notify_allowed(self._env("1"), "success"))

    def test_failure_waits_for_the_last_attempt(self):
        self.assertFalse(report.notify_allowed(self._env("1"), "failure"))
        self.assertFalse(report.notify_allowed(self._env("4"), "failure"))
        self.assertTrue(report.notify_allowed(self._env("5"), "failure"))

    def test_human_actor_does_not_post(self):
        env = self._env("5")
        env["GITHUB_ACTOR"] = "octocat"
        self.assertFalse(report.notify_allowed(env, "failure"))
        self.assertFalse(report.notify_allowed(env, "success"))

    def test_empty_actor_does_not_post(self):
        env = self._env("5")
        env[report.ACTOR_ENV] = ""
        self.assertFalse(report.notify_allowed(env, "success"))
        self.assertFalse(report.notify_allowed(env, "failure"))

    def test_extra_package_failure_is_final(self):
        jobs = [
            {"name": "Package arch-linux-64", "conclusion": "failure"},
            {
                "name": "spread nested-ubuntu-26.04 / run-spread",
                "conclusion": "success",
            },
        ]
        self.assertFalse(report.rerun_wanted(jobs))
        self.assertTrue(report.notify_allowed(self._env("1"), "failure", jobs))

    def test_default_test_snap_without_default_token_is_rerun(self):
        jobs = [
            {
                "name": ('snap-builds (["ubuntu-26.04"], test) / snap-builds'),
                "conclusion": "failure",
            }
        ]
        self.assertTrue(report.rerun_wanted(jobs))

    def test_fips_and_pristine_snaps_are_final(self):
        fips = [
            {
                "name": "snap-builds-fips (test) / snap-builds",
                "conclusion": "failure",
            }
        ]
        pristine = [
            {
                "name": (
                    'snap-builds (["ubuntu-26.04"], pristine)' " / snap-builds"
                ),
                "conclusion": "failure",
            }
        ]
        self.assertFalse(report.rerun_wanted(fips))
        self.assertFalse(report.rerun_wanted(pristine))

    def test_spread_failure_is_rerun(self):
        jobs = [
            {
                "name": "spread nested-ubuntu-26.04 / run-spread",
                "conclusion": "failure",
            },
        ]
        self.assertTrue(report.rerun_wanted(jobs))
        self.assertFalse(
            report.notify_allowed(self._env("1"), "failure", jobs)
        )

    def test_due_failure_waiting_on_rerun_is_deferred(self):
        jobs = [
            {
                "name": "spread nested-ubuntu-26.04 / run-spread",
                "conclusion": "failure",
            },
        ]
        env = self._env("1")
        env[report.NOTIFY_ENV] = "true"
        env[report.WEBHOOK_ENV] = "https://hooks.example/hook"
        note = report.deferred_notice(
            env,
            "failure",
            jobs,
            ["failure", "failure", "failure"],
        )
        self.assertEqual(note, report.DEFERRED_NOTE)
        quiet = dict(env)
        self.assertIsNone(
            report.deferred_notice(
                quiet,
                "failure",
                jobs,
                ["failure"],
            )
        )
        final = dict(env)
        final["GITHUB_RUN_ATTEMPT"] = "5"
        self.assertIsNone(
            report.deferred_notice(
                final,
                "failure",
                jobs,
                ["failure", "failure", "failure"],
            )
        )
        longer = ["failure", "failure", "failure", "failure"]
        self.assertIsNone(report.deferred_notice(env, "failure", jobs, longer))
        calls = []
        posted = report.notify_note(
            env,
            "failure",
            longer,
            "v1",
            lambda url, message: calls.append(message),
            report.DEFERRED_NOTE,
        )
        self.assertEqual(posted, report.SENT_NOTE)
        self.assertEqual(len(calls), 1)
        self.assertIn("four successive failed runs", calls[0])


class ReportTableTests(unittest.TestCase):
    def test_unclassified_failure_fails_the_report(self):
        text, failed = report.markdown(
            [{"name": "go-channels", "conclusion": "failure"}],
            [],
        )
        self.assertTrue(failed)
        self.assertIn("**Result:** failed", text)
        self.assertNotIn("## Packages", text)

    def test_skipped_arch_inside_package_builds_is_ignored(self):
        text, failed = report.markdown(
            [
                {
                    "name": "package-builds / Package arch-linux-64",
                    "conclusion": "skipped",
                },
                {
                    "name": "Package arch-linux-64 / build-arch",
                    "conclusion": "success",
                },
            ],
            [],
        )
        self.assertFalse(failed)
        self.assertIn("**Result:** passed", text)
        self.assertEqual(text.count("arch-linux-64"), 1)

    def test_skipped_separate_arch_fails(self):
        _, failed = report.markdown(
            [
                {
                    "name": "Package arch-linux-64 / build-arch",
                    "conclusion": "skipped",
                }
            ],
            [],
        )
        self.assertTrue(failed)

    def test_skipped_spread_fails(self):
        _, failed = report.markdown(
            [
                {
                    "name": "spread nested-ubuntu-26.04 / run-spread",
                    "conclusion": "skipped",
                }
            ],
            [],
        )
        self.assertTrue(failed)

    def test_skipped_sync_does_not_fail(self):
        _, failed = report.markdown(
            [
                {
                    "name": "spread nested-ubuntu-26.04 / Sync test results",
                    "conclusion": "skipped",
                }
            ],
            [],
        )
        self.assertFalse(failed)

    def test_vendor_row_is_excluded(self):
        text, failed = report.markdown(
            [
                {
                    "name": "package-builds / Create go vendor",
                    "conclusion": "success",
                }
            ],
            [],
        )
        self.assertFalse(failed)
        self.assertNotIn("Create go vendor", text)
        self.assertNotIn("## Packages", text)

    def test_vendor_failure_still_fails(self):
        _, failed = report.markdown(
            [
                {
                    "name": "package-builds / Create go vendor",
                    "conclusion": "failure",
                }
            ],
            [],
        )
        self.assertTrue(failed)

    def test_startup_and_approval_fail_the_report(self):
        for conclusion in ("startup_failure", "action_required"):
            _, failed = report.markdown(
                [{"name": "go-channels", "conclusion": conclusion}],
                [],
            )
            self.assertTrue(failed, conclusion)

    def test_package_arch_and_secboot(self):
        text, _ = report.markdown(
            [
                {"name": "Package fedora-44-64", "conclusion": "success"},
                {
                    "name": "Package ubuntu-24.04-arm-64",
                    "conclusion": "success",
                },
                {"name": "Package arch-linux-64", "conclusion": "success"},
                {"name": "Package debian-sid-64", "conclusion": "success"},
            ],
            [],
        )
        self.assertIn("| success | fedora-44-64 | amd64 | nosecboot |", text)
        self.assertIn(
            "| success | ubuntu-24.04-arm-64 | arm64 | secboot |", text
        )
        self.assertIn("| success | arch-linux-64 | amd64 | nosecboot |", text)
        self.assertIn("| success | debian-sid-64 | amd64 | secboot |", text)

    def test_nested_variation_names_the_snap(self):
        text, _ = report.markdown(
            [],
            [
                (
                    "passed",
                    "tests/nested/manual/muinstaller-real",
                    "ubuntu-26.04-64",
                    "encrypted",
                ),
                (
                    "passed",
                    "tests/nested/core/core-fde-state",
                    "ubuntu-26.04-64",
                    "",
                ),
            ],
        )
        self.assertIn(
            "Nested guests build snapd from this commit "
            "and use the default test-keys snap.",
            text,
        )
        self.assertIn("default test-keys snap, encrypted", text)
        self.assertIn(
            "| passed | ubuntu-26.04-64 | "
            "tests/nested/core/core-fde-state | "
            "default test-keys snap |",
            text,
        )

    def test_later_attempt_replaces_a_job(self):
        jobs = report.merge_jobs(
            [
                [
                    {"name": "unit-tests", "conclusion": "success"},
                    {"name": "spread nested", "conclusion": "failure"},
                ],
                [{"name": "spread nested", "conclusion": "success"}],
            ]
        )
        by_name = {job["name"]: job["conclusion"] for job in jobs}
        self.assertEqual(by_name["unit-tests"], "success")
        self.assertEqual(by_name["spread nested"], "success")

    def test_later_spread_pass_replaces_a_failure(self):
        with tempfile.TemporaryDirectory() as dest:
            old = os.path.join(
                dest, "spread-results-9-1-group", "results.json"
            )
            new = os.path.join(
                dest, "spread-results-9-2-group", "results.json"
            )
            os.makedirs(os.path.dirname(old))
            os.makedirs(os.path.dirname(new))
            with open(old, "w", encoding="utf-8") as handle:
                json.dump(self._results(False), handle)
            with open(new, "w", encoding="utf-8") as handle:
                json.dump(self._results(True), handle)
            rows = report.spread_rows([old, new])
        self.assertEqual(rows[0][0], "passed")

    def _results(self, success):
        return {
            "items": [
                {
                    "level": "task",
                    "name": "tests/nested/core/core-fde-state",
                    "system": "ubuntu-26.04-64",
                    "success": success,
                    "skipped": False,
                }
            ]
        }


if __name__ == "__main__":
    unittest.main()
