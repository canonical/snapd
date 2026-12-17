#!/usr/bin/env python3
"""Write the latest-secboot run report to the GitHub step summary."""

import glob
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request

GROUPS = ("Packages", "Snaps", "Unit tests", "Nested")
NOTIFY_ENV = "LATEST_SECBOOT_NOTIFY"
WEBHOOK_ENV = "MATTERMOST_LATEST_SECBOOT_WEBHOOK_URL"
TRIGGER_ENV = "LATEST_SECBOOT_TRIGGER"
ACTOR_ENV = "LATEST_SECBOOT_ACTOR"
RUN_ID_ENV = "LATEST_SECBOOT_RUN_ID"
RUN_ATTEMPT_ENV = "LATEST_SECBOOT_RUN_ATTEMPT"
PREVIEW_BLOCKER = "[](mailto:advisory-tracker)"
SCHEDULE_TITLE = "Latest secboot CI (schedule)"
DEFERRED_NOTE = "Mattermost post deferred: re-run pending"
SENT_NOTE = "Mattermost post sent"
# Auto-rerun stops once the attempt reaches this value.
FINAL_ATTEMPT = 5
# Scheduled days with the same final result, not attempts. One push is one
# day; a re-run replaces that day's conclusion. Success counts immediately.
# Failure counts when it will not be re-run, or at FINAL_ATTEMPT. Exactly
# this many days, all success or all failure, is the Mattermost post.
STREAK = 4
NESTED_SNAP = "default test-keys snap"


def cell(value):
    return str(value or "").replace("|", "\\|").replace("\n", " ")


def classify(name):
    lowered = name.lower()
    if "vendor" in lowered:
        return None
    if any(
        skip in lowered
        for skip in (
            "go-channels",
            "snap-toolchain",
            "cache-build",
            "report",
            "sync test results",
        )
    ):
        return None
    if "package" in lowered:
        return "Packages"
    if "unit-test" in lowered:
        return "Unit tests"
    if "spread" in lowered or "nested" in lowered:
        return "Nested"
    if "snap" in lowered:
        return "Snaps"
    return None


def go_channel(name):
    match = re.search(
        r"\d+\.\d+(?:-fips)?/(?:stable|candidate|beta|edge)|latest/stable",
        name,
    )
    return match.group(0) if match else ""


def secboot_mode(name):
    lowered = name.lower()
    if "nosecboot" in lowered:
        return "nosecboot"
    if re.search(r"\bsecboot\b", lowered):
        return "secboot"
    return ""


def snap_toolchain(name):
    # FIPS is the word FIPS or the snap-builds-fips caller. The Go
    # channel 1.23-fips is separate. default and the other snap-builds
    # caller are the normal toolchain. The toolchain input is not part
    # of the GitHub job name.
    if re.search(r"\bFIPS\b", name) or "snap-builds-fips" in name:
        return "FIPS"
    if re.search(r"\bdefault\b", name, re.IGNORECASE) or re.search(
        r"\bsnap-builds\b", name
    ):
        return "normal"
    return ""


def snap_build(name):
    lowered = name.lower()
    if "pristine" in lowered:
        return "pristine"
    if "unit-test" not in lowered and re.search(r"\btest\b", lowered):
        return "test keys"
    return ""


def arch_of(name):
    lowered = name.lower()
    if "arm" in lowered:
        return "arm64"
    if re.search(
        r"amd64|ubuntu-\d|debian-|fedora-|centos-|"
        r"opensuse-|amazon-linux-|arch-linux-",
        lowered,
    ):
        return "amd64"
    return ""


def package_secboot(name):
    """Ubuntu and Debian packages compile secboot.

    The other distros pass nosecboot.
    """
    lowered = name.lower()
    if re.search(r"ubuntu|debian", lowered):
        return "secboot"
    if re.search(r"fedora|centos|opensuse|amazon-linux|arch-linux", lowered):
        return "nosecboot"
    return ""


def nested_variation(variant):
    if variant:
        return f"{NESTED_SNAP}, {variant}"
    return NESTED_SNAP


def package_of(name):
    match = re.search(
        r"((?:ubuntu|debian|fedora|centos|opensuse|"
        r"amazon-linux|arch-linux)[\w.-]*)",
        name,
        re.IGNORECASE,
    )
    return match.group(1) if match else name


def link(job):
    name = job.get("name") or ""
    url = job.get("html_url") or ""
    label = cell(name)
    return f"[{label}]({url})" if url else label


def conclusion_of(job):
    return job.get("conclusion") or job.get("status") or "unknown"


def spread_rows(paths):
    """One row per task. A later attempt replaces an earlier result.

    The attempt number is the third field of a spread-results artifact
    name. Paths without one are attempt 0, and a failure still wins
    inside that single attempt.
    """
    rank = {"failed": 3, "cancelled": 2, "passed": 1, "skipped": 0}
    chosen = {}
    chosen_attempt = {}
    for path in paths:
        attempt = _spread_attempt(path)
        try:
            with open(path, encoding="utf-8") as handle:
                data = json.load(handle)
        except (OSError, json.JSONDecodeError) as exc:
            print(f"::error::cannot read {path}: {exc}")
            continue
        for item in data.get("items") or []:
            if item.get("level") != "task" or item.get("verb") == "checking":
                continue
            if item.get("skipped"):
                result = "skipped"
            elif item.get("success"):
                result = "passed"
            else:
                result = "failed"
            name = item.get("name") or ""
            system = item.get("system") or ""
            variant = item.get("variant") or ""
            key = (name, system, variant)
            previous_attempt = chosen_attempt.get(key, -1)
            previous = chosen.get(key)
            if previous_attempt > attempt:
                continue
            if previous_attempt == attempt and previous is not None:
                if rank[result] <= rank[previous[0]]:
                    continue
            chosen_attempt[key] = attempt
            chosen[key] = (result, name, system, variant)
    return [chosen[key] for key in sorted(chosen)]


def _spread_attempt(path):
    match = re.search(r"spread-results-\d+-(\d+)-", path.replace("\\", "/"))
    if match is None:
        return 0
    return int(match.group(1))


def _run_id():
    """The CI run. The re-run workflow cannot override GITHUB_RUN_ID."""
    return os.environ.get(RUN_ID_ENV) or os.environ["GITHUB_RUN_ID"]


def _run_attempt():
    """The CI attempt. A re-run cannot override GITHUB_RUN_ATTEMPT."""
    return (
        os.environ.get(RUN_ATTEMPT_ENV)
        or os.environ.get("GITHUB_RUN_ATTEMPT")
        or "1"
    )


def fetch_attempt_jobs(attempt):
    repo = os.environ["GITHUB_REPOSITORY"]
    run_id = _run_id()
    raw = subprocess.check_output(
        [
            "gh",
            "api",
            "--paginate",
            (
                f"repos/{repo}/actions/runs/{run_id}"
                f"/attempts/{attempt}/jobs?per_page=100"
            ),
        ],
        text=True,
    )
    return _jobs_from_pages(raw)


def fetch_jobs():
    """Jobs from the attempt that just finished.

    The re-run check uses this. The report uses merge_jobs so a job
    that passed on an earlier attempt is not dropped.
    """
    return fetch_attempt_jobs(_run_attempt())


def merge_jobs(attempts):
    """Keep the latest job of each name. attempts is oldest first."""
    merged = {}
    order = []
    for jobs in attempts:
        for job in jobs:
            name = job.get("name") or ""
            if name not in merged:
                order.append(name)
            merged[name] = job
    return [merged[name] for name in order]


def fetch_jobs_for_report():
    try:
        attempt = int(_run_attempt())
    except ValueError:
        attempt = 1
    return merge_jobs(
        [fetch_attempt_jobs(number) for number in range(1, attempt + 1)]
    )


def _jobs_from_pages(raw):
    decoder = json.JSONDecoder()
    jobs = []
    index = 0
    while index < len(raw):
        while index < len(raw) and raw[index].isspace():
            index += 1
        if index >= len(raw):
            break
        page, index = decoder.raw_decode(raw, index)
        jobs.extend(page.get("jobs") or [])
    return jobs


def secboot_version():
    try:
        with open("go.mod", encoding="utf-8") as handle:
            text = handle.read()
    except OSError:
        return "unknown"
    match = re.search(r"github\.com/snapcore/secboot\s+(\S+)", text)
    return match.group(1) if match else "unknown"


def table(headers, rows):
    lines = [
        "| " + " | ".join(headers) + " |",
        "| " + " | ".join("---" for _ in headers) + " |",
    ]
    for row in rows:
        lines.append("| " + " | ".join(cell(column) for column in row) + " |")
    return lines


def disabled_arch_package(job):
    """The Arch package inside package-builds is skipped on purpose.

    include-arch is false. The separate Arch build still counts.
    """
    name = (job.get("name") or "").lower()
    return (
        conclusion_of(job) == "skipped"
        and "package-builds" in name
        and "arch-linux" in name
    )


def job_failed(job):
    """A failed setup job counts, and so does a skipped test job.

    Sync test results is skipped on self-hosted runners on purpose. A vendor
    job is not a package row; its failure still counts through the conclusion.
    The skipped Arch job inside package-builds is not a result.
    """
    if disabled_arch_package(job):
        return False
    conclusion = conclusion_of(job)
    if conclusion in (
        "failure",
        "cancelled",
        "timed_out",
        "startup_failure",
        "action_required",
    ):
        return True
    return (
        conclusion == "skipped" and classify(job.get("name") or "") is not None
    )


def streak_result(jobs, tasks):
    """The notice and exit result: failure, cancelled, or success.

    A day whose only counted problems are cancelled jobs is cancelled.
    same_streak ignores that, and the process exits 0 so GitHub does
    not store the day as a failure. A failed task is a real failure.
    """
    cancelled = False
    for job in jobs:
        if not job_failed(job):
            continue
        if conclusion_of(job) == "cancelled":
            cancelled = True
            continue
        return "failure"
    if any(result == "failed" for result, _, _, _ in tasks):
        return "failure"
    if cancelled:
        return "cancelled"
    return "success"


def _result_label(result):
    if result == "failure":
        return "failed"
    if result == "cancelled":
        return "cancelled"
    return "passed"


def markdown(jobs, tasks):
    grouped = {name: [] for name in GROUPS}
    for job in jobs:
        if disabled_arch_package(job):
            continue
        section = classify(job.get("name") or "")
        if section is None:
            continue
        grouped[section].append(job)

    return _render(grouped, tasks, streak_result(jobs, tasks))


def _package_row(job):
    name = job.get("name") or ""
    package = package_of(name)
    url = job.get("html_url") or ""
    shown = f"[{cell(package)}]({url})" if url else cell(package)
    return conclusion_of(job), shown, arch_of(name), package_secboot(name)


def _snap_row(job):
    name = job.get("name") or ""
    url = job.get("html_url") or ""
    arch = arch_of(name) or "amd64"
    shown = f"[{cell(arch)}]({url})" if url else cell(arch)
    return conclusion_of(job), shown, snap_toolchain(name), snap_build(name)


def _go_row(job):
    name = job.get("name") or ""
    url = job.get("html_url") or ""
    channel = go_channel(name)
    shown = (
        f"[{cell(channel or name)}]({url})" if url else cell(channel or name)
    )
    return conclusion_of(job), shown, secboot_mode(name)


# A nested group that dies before results.json has no task row. These
# conclusions still need a group row when another group did produce tasks.
_NESTED_GROUP_CONCLUSIONS = (
    "failure",
    "cancelled",
    "timed_out",
    "startup_failure",
    "action_required",
    "skipped",
)


def _failed_nested_groups(jobs):
    return [
        (conclusion_of(job), link(job))
        for job in jobs
        if conclusion_of(job) in _NESTED_GROUP_CONCLUSIONS
    ]


def _render(grouped, tasks, result):
    lines = ["# Snapd with latest secboot", ""]
    lines.append(f"**Result:** {_result_label(result)}")
    lines.append("")
    lines.extend(
        table(
            ("", ""),
            (
                ("Secboot", f"`{secboot_version()}`"),
                ("Snapd", f"`{os.environ.get('GITHUB_SHA', '')}`"),
                ("Branch", f"`{os.environ.get('GITHUB_REF_NAME', '')}`"),
            ),
        )
    )
    lines.append("")

    if grouped["Packages"]:
        lines.append("## Packages")
        lines.append("")
        lines.extend(
            table(
                ("Result", "Package", "Arch", "Secboot"),
                (_package_row(job) for job in grouped["Packages"]),
            )
        )
        lines.append("")

    if grouped["Snaps"]:
        lines.append("## Snaps")
        lines.append("")
        lines.extend(
            table(
                ("Result", "Arch", "Toolchain", "Build"),
                (_snap_row(job) for job in grouped["Snaps"]),
            )
        )
        lines.append("")

    if grouped["Unit tests"]:
        lines.append("## Unit tests")
        lines.append("")
        lines.extend(
            table(
                ("Result", "Go toolchain", "Secboot"),
                (_go_row(job) for job in grouped["Unit tests"]),
            )
        )
        lines.append("")

    if grouped["Nested"] or tasks:
        lines.append("## Nested")
        lines.append("")
        lines.append(
            "Nested guests build snapd from this commit "
            "and use the default test-keys snap."
        )
        lines.append("")
        if tasks:
            lines.extend(
                table(
                    ("Result", "System", "Test", "Variation"),
                    (
                        (result, system, name, nested_variation(variant))
                        for result, name, system, variant in tasks
                    ),
                )
            )
            # Successful groups are already represented by their tasks.
            rows = _failed_nested_groups(grouped["Nested"])
            if rows:
                lines.append("")
                lines.extend(table(("Result", "Group"), rows))
        else:
            rows = [
                (conclusion_of(job), link(job)) for job in grouped["Nested"]
            ]
            if not rows:
                rows = [("no spread results", "")]
            lines.extend(table(("Result", "Group"), rows))
        lines.append("")
    return "\n".join(lines).rstrip() + "\n", result == "failure"


def is_true(value):
    return (value or "").strip().lower() == "true"


def same_streak(current, previous):
    """Length of the leading run of current. previous is newest first."""
    if current not in ("success", "failure"):
        return 0
    streak = 1
    for conclusion in previous:
        if conclusion != current:
            break
        streak += 1
    return streak


def notice_kind(current, previous):
    """Return the outcome when this run makes a streak of exactly four.

    previous is newest first. A different conclusion, including cancelled,
    resets the streak. A longer streak has already been reported.
    """
    if same_streak(current, previous) == STREAK:
        return current
    return None


def notice_due(current, previous, previous_report):
    """Post on the fourth schedule result, and again only after a lost post.

    A missing previous report does not post again.
    """
    kind = notice_kind(current, previous)
    if kind is not None:
        return kind
    if same_streak(current, previous) <= STREAK:
        return None
    text = previous_report or ""
    if (
        "Mattermost post failed" in text
        or "Mattermost post skipped" in text
        or DEFERRED_NOTE in text
    ):
        return current
    return None


def _actor(run):
    return ((run.get("actor") or {}).get("login")) or ""


def expected_actor(env):
    """The GitHub App bot login that pushes the scheduled branch.

    An empty setting counts nothing, so Mattermost stays quiet until the
    variable is set.
    """
    return (env.get(ACTOR_ENV) or "").strip()


def is_schedule_run(run, env=None):
    """A daily run is the push made by the prepare workflow's GitHub App.

    The title alone is a commit subject, so a person can push it. The app
    actor is what the scheduled prepare workflow actually uses.
    """
    actor = expected_actor(os.environ if env is None else env)
    return (
        actor != ""
        and (run.get("display_title") or "") == SCHEDULE_TITLE
        and _actor(run) == actor
    )


def is_schedule_env(env):
    """Whether this attempt counts as the scheduled push.

    GITHUB_ACTOR is who started the run. A re-run keeps that actor;
    triggering_actor is who requested the re-run and is not consulted.
    """
    actor = expected_actor(env)
    return (
        actor != ""
        and env.get(TRIGGER_ENV) == "schedule"
        and env.get("GITHUB_ACTOR") == actor
    )


def schedule_conclusions(runs, this_run_id, env=None):
    """Completed schedule runs older than this one, newest first.

    The list is newest first. Runs newer than this one are ignored, so a
    re-run of an older day does not treat later days as its past. A manual
    run is omitted. An open schedule run older than this one stops the walk.
    This run missing from the list returns no history.
    """
    this = str(this_run_id)
    seen = False
    conclusions = []
    previous_id = ""
    for run in runs:
        if str(run.get("id") or "") == this:
            seen = True
            continue
        if not seen:
            continue
        if not is_schedule_run(run, env):
            continue
        if run.get("status") != "completed":
            break
        if not previous_id:
            previous_id = str(run.get("id") or "")
        conclusions.append(run.get("conclusion") or "")
    if not seen:
        return [], ""
    return conclusions, previous_id


def notify_allowed(env, current, jobs=None):
    """Post only for a real scheduled run, and only once a failure is final."""
    if not is_schedule_env(env):
        return False
    if current == "failure":
        try:
            attempt = int(env.get("GITHUB_RUN_ATTEMPT") or "1")
        except ValueError:
            attempt = 1
        if attempt < FINAL_ATTEMPT and (jobs is None or rerun_wanted(jobs)):
            return False
    return True


def rerun_wanted(jobs):
    """Another attempt can still change a nested, unit, or required result.

    Arch and the FIPS snaps are separate jobs, and the nested tests do not
    depend on them. A failure there is final: re-running it does not change
    the nested result.
    """
    required_packages = (
        "ubuntu-26.04-64",
        "ubuntu-24.04-64",
        "ubuntu-24.04-arm-64",
    )
    for job in jobs:
        conclusion = conclusion_of(job)
        if conclusion not in (
            "failure",
            "cancelled",
            "timed_out",
            "startup_failure",
            "action_required",
        ):
            continue
        name = job.get("name") or ""
        lowered = name.lower()
        if (
            "sync test results" in lowered
            or lowered.startswith("report")
            or "/ report" in lowered
        ):
            continue
        if any(
            token in lowered
            for token in (
                "go-channels",
                "snap-toolchain",
                "cache-build",
                "unit-test",
                "spread",
                "required-build",
            )
        ):
            return True
        if "package" in lowered and any(
            system in lowered for system in required_packages
        ):
            return True
        # toolchain: default is not part of the job name. FIPS is, because
        # that caller job is snap-builds-fips. Pristine has no word test.
        if (
            "snap" in lowered
            and "fips" not in lowered
            and re.search(r"\btest\b", lowered)
        ):
            return True
    return False


def _workflow_runs(raw):
    decoder = json.JSONDecoder()
    runs = []
    index = 0
    while index < len(raw):
        while index < len(raw) and raw[index].isspace():
            index += 1
        if index >= len(raw):
            break
        page, index = decoder.raw_decode(raw, index)
        runs.extend(page.get("workflow_runs") or [])
    return runs


def previous_schedule(env):
    repo = env.get("GITHUB_REPOSITORY") or ""
    run_id = str(env.get("GITHUB_RUN_ID") or "")
    raw = subprocess.check_output(
        [
            "gh",
            "api",
            "--paginate",
            (
                f"repos/{repo}/actions/workflows/"
                "latest-secboot-ci.yaml/runs?per_page=20"
            ),
        ],
        text=True,
    )
    return schedule_conclusions(_workflow_runs(raw), run_id, env)


def fetch_previous_report(run_id):
    """Return the previous schedule report, or None when it cannot be read."""
    if not run_id:
        return None
    with tempfile.TemporaryDirectory() as dest:
        try:
            subprocess.run(
                [
                    "gh",
                    "run",
                    "download",
                    str(run_id),
                    "-n",
                    "snapd-latest-secboot-report",
                    "-D",
                    dest,
                ],
                check=True,
                capture_output=True,
                text=True,
            )
        except (subprocess.CalledProcessError, OSError):
            return None
        chunks = []
        for path in glob.glob(os.path.join(dest, "**", "*"), recursive=True):
            if not os.path.isfile(path):
                continue
            with open(path, encoding="utf-8") as handle:
                chunks.append(handle.read())
        text = "\n".join(chunks)
        return text or None


def run_summary_url(env):
    run_id = env.get("GITHUB_RUN_ID") or ""
    server = (env.get("GITHUB_SERVER_URL") or "https://github.com").rstrip("/")
    repo = env.get("GITHUB_REPOSITORY") or ""
    return f"{server}/{repo}/actions/runs/{run_id}"


def mattermost_message(kind, version, url):
    if kind == "success":
        heading = (
            "## :white_check_mark: latest-secboot: "
            "four successive successful runs"
        )
    else:
        heading = "## :x: latest-secboot: four successive failed runs"
    return "\n".join(
        [
            PREVIEW_BLOCKER,
            heading,
            "",
            f"Secboot: `{version}`",
            f"[Run summary]({url})",
        ]
    )


class NotifyError(Exception):
    pass


def post_mattermost(url, message):
    request = urllib.request.Request(
        url,
        data=json.dumps({"text": message}).encode(),
        headers={
            "Content-Type": "application/json",
            "User-Agent": "snapd-latest-secboot",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            status = response.status
    except urllib.error.HTTPError as exc:
        raise NotifyError(f"HTTP {exc.code}") from exc
    except urllib.error.URLError as exc:
        raise NotifyError(str(exc.reason)) from exc
    except OSError as exc:
        # getresponse() raises TimeoutError, which is not a URLError.
        raise NotifyError(str(exc)) from exc
    if status >= 300:
        raise NotifyError(f"HTTP {status}")


def deferred_notice(env, current, jobs, previous):
    """Marker when this run is the fourth failure and a re-run may not start.

    A longer streak is a recovery of an earlier notice, not another deferral.
    """
    if not is_true(env.get(NOTIFY_ENV)):
        return None
    if not is_schedule_env(env):
        return None
    if current != "failure" or jobs is None or not rerun_wanted(jobs):
        return None
    try:
        attempt = int(env.get("GITHUB_RUN_ATTEMPT") or "1")
    except ValueError:
        attempt = 1
    if attempt >= FINAL_ATTEMPT:
        return None
    if same_streak(current, previous) != STREAK:
        return None
    return DEFERRED_NOTE


def already_sent(text):
    return SENT_NOTE in (text or "")


def notify_note(env, current, previous, version, post, previous_report=None):
    """Return SENT_NOTE after a post. A skip or failure is its own note.

    None means this attempt stays quiet. Mattermost post sent is not a
    lost-post marker, so the next day does not send it again.
    """
    if not is_true(env.get(NOTIFY_ENV)):
        return None
    kind = notice_due(current, previous, previous_report)
    if kind is None:
        return None
    url = (env.get(WEBHOOK_ENV) or "").strip()
    if url == "":
        return f"Mattermost post skipped: set {WEBHOOK_ENV}"
    message = mattermost_message(kind, version, run_summary_url(env))
    try:
        post(url, message)
    except NotifyError as exc:
        return f"Mattermost post failed: {exc}"
    return SENT_NOTE


def choose_note(
    env,
    current,
    jobs,
    conclusions,
    post,
    previous_report,
    own_report,
    version,
):
    """The Mattermost line for this attempt, or None when staying quiet.

    A later attempt of a run that already posted returns the sent marker
    and does not post again, so the replacement report keeps it. A failed
    webhook has no sent marker, so a later attempt retries it.
    """
    if already_sent(own_report):
        return SENT_NOTE
    recover = (
        not notify_allowed(env, current, jobs)
        and same_streak(current, conclusions) > STREAK
        and notice_due(current, conclusions, previous_report) is not None
    )
    if notify_allowed(env, current, jobs) or recover:
        return notify_note(
            env,
            current,
            conclusions,
            version,
            post,
            previous_report,
        )
    return deferred_notice(env, current, jobs, conclusions)


def main():
    jobs = fetch_jobs_for_report()
    tasks = spread_rows(
        glob.glob("spread-results/**/results.json", recursive=True)
    )
    body, _ = markdown(jobs, tasks)
    with open(
        "snapd-latest-secboot-report.md", "w", encoding="utf-8"
    ) as handle:
        handle.write(body)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as handle:
            handle.write(body)
    print(body)
    current = streak_result(jobs, tasks)
    note = None
    # A hand-started run still writes the report and does not move the streak.
    # A failure before the last attempt can still be re-run,
    # so it does not post.
    # When that withheld post was due, record it so a later day can send it if
    # the re-run command never starts.
    if is_schedule_env(os.environ):
        try:
            conclusions, previous_id = previous_schedule(os.environ)
            previous_report = None
            if same_streak(current, conclusions) > STREAK:
                previous_report = fetch_previous_report(previous_id)
            own_report = None
            try:
                attempt = int(_run_attempt())
            except ValueError:
                attempt = 1
            if attempt > 1:
                own_report = fetch_previous_report(_run_id())
            note = choose_note(
                os.environ,
                current,
                jobs,
                conclusions,
                post_mattermost,
                previous_report,
                own_report,
                secboot_version(),
            )
        except subprocess.CalledProcessError as exc:
            note = f"Mattermost post skipped: cannot list earlier runs: {exc}"
    if note:
        print(note, file=sys.stderr)
        extra = "\n" + note + "\n"
        with open(
            "snapd-latest-secboot-report.md", "a", encoding="utf-8"
        ) as handle:
            handle.write(extra)
        if summary:
            with open(summary, "a", encoding="utf-8") as handle:
                handle.write(extra)
    # A cancel-only day exits 0. GitHub then keeps the run cancelled
    # instead of recording a failure because this job failed.
    if current == "failure":
        sys.exit(1)


def _rerun_check():
    """Exit 0 to re-run, 2 when final, 1 when the check failed."""
    try:
        jobs = fetch_jobs()
    except (
        OSError,
        subprocess.CalledProcessError,
        json.JSONDecodeError,
    ) as exc:
        print(f"::error::cannot decide: {exc}")
        sys.exit(1)
    if rerun_wanted(jobs):
        print("re-run failed jobs")
        sys.exit(0)
    print("result is final")
    sys.exit(2)


if __name__ == "__main__":
    if os.environ.get("LATEST_SECBOOT_RERUN_CHECK") == "1":
        _rerun_check()
    main()
