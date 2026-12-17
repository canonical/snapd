#!/usr/bin/env python3

"""Create snapd GitHub security advisories as SNAPDENG Jira tickets.

Commands:
  summary       Overview of tickets. Writes the Actions summary. Replaces the
                tracking table on the parent issue when ADVISORY_TRACKER_CREATE
                is true. A workflow run with that variable also creates tickets
                and applies petnames and advisory team access. --dry-run reports
                those writes and does not perform them. Markdown by default,
                or JSON with --format json.
  sync          Create missing triage and draft tickets and announce them.
                --dry-run does not write. Replaces the tracking table when
                ADVISORY_TRACKER_CREATE is true.

A follow-up can continue after the petname is published on the advisory.
State sync then runs. The policy is how a move behaves when it is allowed:
to-advisory moves the advisory only upward, to the lowest child that is
ahead of it. to-jira moves a ticket only upward, when the advisory is ahead
of that ticket. both applies both policies. A row is allowed only when its
direction is to-advisory, to-jira, or both, and ADVISORY_TRACKER_CREATE is
true. none is not allowed to write.

Environment, all read from the process environment:
  SNAPD_ADVISORY_GITHUB_TOKEN  read advisories and update a summary
                               Repository security advisories: read and write
  GITHUB_TOKEN                 used when the advisory token is unset
  GITHUB_REPOSITORY            owner/name of this Actions run; used only for the run link
                               Advisories are always read from canonical/snapd
  JIRA_EMAIL                   Jira account email
  JIRA_API_TOKEN               API token for that account
  JIRA_BASE_URL                default https://warthogs.atlassian.net
  JIRA_BUG_LINK_FIELD          custom field id for Bug Link; looked up by name
                               when unset
  MATTERMOST_NEW_ADVISORY_WEBHOOK_URL
                               full incoming webhook; POST {"text": ...}
  ADVISORY_TRACKER_CREATE      the string true allows Jira ticket creation,
                               the parent tracking table, advisory state sync,
                               and the advisory petname and Snapd PSIRT
                               collaborator access
  ADVISORY_TRACKER_NOTIFY      the string true allows Mattermost posts.
                               A not-created notice is still posted when CREATE
                               is off
  GITHUB_SERVER_URL            server in the not-created run link
  GITHUB_RUN_ID                Actions run id in that link

The petname command and Python package are required for generating and
validating codenames.

sync --dry-run reads GitHub and Jira and does not create, rename, or post.
A new bug is titled "<pet name>: <GHSA>" with priority from the advisory
severity, or Medium when the severity is missing. A later run sets that
same priority when the ticket's priority differs. Its description is only
"GitHub-Advisory: <GHSA>"; the writeup stays on the advisory. HTTP 401 and
403 from GitHub or Jira abort the run. Other API failures are recorded
without the response body. A failed creation post does not undo the ticket.
A failed not-created post is recorded and the summary is still written.
Creation is refused while the parent has no child of the configured issue
type.
"""

from __future__ import annotations

import argparse
import html
import json
import os
import re
import subprocess
import sys
import unicodedata
import urllib.error
import urllib.parse
import urllib.request
from collections.abc import Callable, Mapping, Sequence
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from typing import Any

import petname

JIRA_TIMEOUT_SECONDS = 60
GITHUB_TIMEOUT_SECONDS = 60
ADVISORY_LIMIT = 2000
AUTOMATION_MARK = "advisory-tracker:"
TRACKING_HEADING = "Tracking table"
MATTERMOST_PREVIEW_BLOCKER = "[](mailto:advisory-tracker)"
SEVERITY_RANK = {"critical": 0, "high": 1, "medium": 2, "low": 3}
TABLE_HEADERS = ["Advisory", "Severity", "Age", "State", "Ticket", "Status", "Result"]
GITHUB_GROUP_SPAN = 4
JIRA_GROUP_SPAN = 3
CHANNELS = ("mattermost",)
BUG_LINK_FIELD_NAME = "Bug Link"
BUG_LINK_FIELD_ENV = "JIRA_BUG_LINK_FIELD"
NEW_ADVISORY_WEBHOOK = "MATTERMOST_NEW_ADVISORY_WEBHOOK_URL"
NOTIFY_EVENTS = ("created", "not_created")
ISSUE_FIELDS = (
    "summary",
    "status",
    "labels",
    "description",
    "assignee",
    "reporter",
    "created",
    "issuetype",
    "parent",
    "priority",
)
GHSA_RE = re.compile(r"^GHSA-[0-9a-z]{4}-[0-9a-z]{4}-[0-9a-z]{4}$")
ISSUE_KEY_RE = re.compile(r"^[A-Z][A-Z0-9]+-\d+$")
PROJECT_KEY_RE = re.compile(r"^[A-Z][A-Z0-9]+$")
CODENAME_RE = re.compile(
    r"\((?:aka\s+)?(?P<name>[A-Z][A-Za-z]+(?:\s+[A-Z][A-Za-z]+)+(?:\s+\d+)?)\)\s*$"
)
SUMMARY_SHAPE_RE = re.compile(r"^[A-Z][A-Za-z]+(?:\s+[A-Z][A-Za-z]+)+(?:\s+\d+)?$")
GENERATED_NAME_RE = re.compile(r"^[A-Z][A-Za-z]+(?:\s+[A-Z][A-Za-z]+)+$")
NAME_DRAW_LIMIT = 20
ADVISORY_TEAM_SLUG = "snapd-psirt"
ADVISORY_STATES = ("triage", "draft", "published", "closed")
ADVISORY_STATE_RANK = {name: rank for rank, name in enumerate(ADVISORY_STATES)}
SYNC_DIRECTIONS = ("none", "to-advisory", "to-jira", "both")
KEY_RE = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
MAP_KEY_RE = re.compile(r"[A-Za-z_][A-Za-z0-9_']*(?: [A-Za-z_][A-Za-z0-9_']*)*")


class TrackerError(Exception):
    def __init__(self, message: str, status: int | None = None) -> None:
        super().__init__(message)
        self.status = status


@dataclass(frozen=True)
class HttpResult:
    status: int
    headers: dict[str, str]
    body: bytes


class HttpClient:
    def request(
        self,
        method: str,
        url: str,
        headers: Mapping[str, str],
        body: bytes | None,
    ) -> HttpResult:
        raise NotImplementedError


class UrllibClient(HttpClient):
    def request(
        self,
        method: str,
        url: str,
        headers: Mapping[str, str],
        body: bytes | None,
    ) -> HttpResult:
        request = urllib.request.Request(
            url, data=body, headers=dict(headers), method=method
        )
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                header_map = {
                    key.lower(): value for key, value in response.headers.items()
                }
                return HttpResult(response.status, header_map, response.read())
        except urllib.error.HTTPError as exc:
            header_map = {key.lower(): value for key, value in exc.headers.items()}
            return HttpResult(exc.code, header_map, exc.read())
        except urllib.error.URLError as exc:
            host = urllib.parse.urlparse(url).netloc or "endpoint"
            raise TrackerError(f"cannot reach {host}: {exc.reason}") from exc


@dataclass(frozen=True)
class StateRelation:
    jira: str
    advisory: str
    direction: str

    def drives_advisory(self) -> bool:
        return self.direction in {"to-advisory", "both"}

    def drives_jira(self) -> bool:
        return self.direction in {"to-jira", "both"}


@dataclass(frozen=True)
class Config:
    parent_key: str
    project_key: str
    issue_type: str
    create_for_states: tuple[str, ...]
    priority_map: dict[str, str]
    min_description_chars: int
    notify: dict[str, tuple[str, ...]]
    state_map: tuple[StateRelation, ...]


@dataclass(frozen=True)
class Issue:
    key: str
    summary: str
    status: str
    labels: tuple[str, ...]
    description_text: str
    assignee: bool
    created: datetime
    issue_type: str
    parent_key: str
    assignee_id: str | None = None
    assignee_name: str | None = None
    reporter_id: str | None = None
    reporter_name: str | None = None
    bug_link: str | None = None
    priority: str | None = None


@dataclass
class AdvisoryRow:
    ghsa_id: str
    url: str
    cve_id: str | None
    summary: str
    codename: str | None
    state: str
    severity: str
    priority: str
    created: datetime | None
    ready: bool
    reasons: list[str]
    action: str
    issue_key: str | None
    issue_keys: list[str]
    issue_status: str | None
    notifications: list[str]
    error: str | None


@dataclass(frozen=True)
class Permissions:
    advisory_tracker_create: bool
    advisory_tracker_notify: bool


@dataclass(frozen=True)
class Inline:
    text: str
    href: str | None = None


@dataclass(frozen=True)
class TableCell:
    lines: tuple[tuple[Inline, ...], ...]
    header: bool = False
    colspan: int = 1
    align: str | None = None


@dataclass
class Report:
    parent: str
    mode: str
    confirmation_error: str | None
    errors: list[str]
    advisories: list[AdvisoryRow]
    permissions: Permissions
    create_for_states: tuple[str, ...] = ("triage", "draft")


def default_config_path() -> str:
    return os.path.normpath(
        os.path.join(
            os.path.dirname(os.path.abspath(__file__)), "..", "advisory-tracker_config.yaml"
        )
    )


def parse_scalar(raw: str) -> Any:
    if len(raw) >= 2 and raw[0] == raw[-1] and raw[0] in {'"', "'"}:
        inner = raw[1:-1]
        if raw[0] == '"':
            inner = inner.replace('\\"', '"').replace("\\n", "\n")
        return inner
    if raw in {"true", "True", "TRUE"}:
        return True
    if raw in {"false", "False", "FALSE"}:
        return False
    if raw in {"null", "Null", "NULL", "~"}:
        return None
    if re.fullmatch(r"-?\d+", raw):
        return int(raw)
    return raw


def _prepared_lines(text: str) -> list[tuple[int, str]]:
    lines: list[tuple[int, str]] = []
    for number, raw in enumerate(text.splitlines(), start=1):
        if raw.strip() == "" or raw.lstrip().startswith("#"):
            continue
        if "\t" in raw:
            raise TrackerError(
                f"cannot parse config: tabs are not allowed on line {number}"
            )
        indent = len(raw) - len(raw.lstrip(" "))
        lines.append((indent, raw.strip()))
    return lines


def _parse_at(lines: list[tuple[int, str]], index: int) -> tuple[Any, int]:
    if index >= len(lines):
        raise TrackerError("cannot parse config: unexpected end of file")
    indent, text = lines[index]
    if text.startswith("- "):
        return _parse_list(lines, index, indent)
    return _parse_map(lines, index, indent)


def _mapping_entry(text: str) -> tuple[str, str] | None:
    if text.startswith(("'", '"')):
        quote = text[0]
        end = text.find(quote, 1)
        if end < 1:
            return None
        tail = text[end + 1 :].lstrip()
        if not tail.startswith(":"):
            return None
        key = parse_scalar(text[: end + 1])
        if not isinstance(key, str) or key.strip() == "":
            return None
        return key, tail[1:].strip()
    key, sep, rest = text.partition(":")
    key = key.strip()
    if sep == "" or not MAP_KEY_RE.fullmatch(key):
        return None
    return key, rest.strip()


def _parse_map(
    lines: list[tuple[int, str]], index: int, indent: int
) -> tuple[dict[str, Any], int]:
    result: dict[str, Any] = {}
    while index < len(lines):
        line_indent, text = lines[index]
        if line_indent < indent:
            break
        if line_indent > indent or text.startswith("- "):
            raise TrackerError(
                f"cannot parse config: expected a mapping entry near {text}"
            )
        entry = _mapping_entry(text)
        if entry is None:
            raise TrackerError(f"cannot parse config: expected key: value near {text}")
        key, rest = entry
        if key in result:
            raise TrackerError(f"cannot parse config: duplicate key {key}")
        rest = rest.strip()
        index += 1
        if rest == "":
            if index < len(lines) and lines[index][0] > indent:
                value, index = _parse_at(lines, index)
            else:
                value = None
        elif rest in {"|", ">"}:
            raise TrackerError(
                "cannot parse config: multiline scalars are not supported"
            )
        else:
            value = parse_scalar(rest)
        result[key] = value
    return result, index


def _parse_list(
    lines: list[tuple[int, str]], index: int, indent: int
) -> tuple[list[Any], int]:
    items: list[Any] = []
    while index < len(lines):
        line_indent, text = lines[index]
        if line_indent < indent:
            break
        if line_indent > indent or not text.startswith("- "):
            raise TrackerError(
                f"cannot parse config: expected a list entry near {text}"
            )
        rest = text[2:].strip()
        index += 1
        key, sep, after = rest.partition(":")
        if sep and KEY_RE.fullmatch(key.strip()) and not rest.startswith(("'", '"')):
            item: dict[str, Any] = {}
            after = after.strip()
            item_key = key.strip()
            if after == "":
                if index < len(lines) and lines[index][0] > indent:
                    item[item_key], index = _parse_at(lines, index)
                else:
                    item[item_key] = None
            else:
                item[item_key] = parse_scalar(after)
            if index < len(lines) and lines[index][0] > indent:
                nested, index = _parse_map(lines, index, lines[index][0])
                overlap = set(item).intersection(nested)
                if overlap:
                    raise TrackerError(
                        f"cannot parse config: duplicate key {min(overlap)}"
                    )
                item.update(nested)
            items.append(item)
            continue
        if rest == "":
            if index >= len(lines):
                raise TrackerError("cannot parse config: empty list item")
            value, index = _parse_at(lines, index)
            items.append(value)
            continue
        items.append(parse_scalar(rest))
    return items, index


def parse_yaml(text: str) -> dict[str, Any]:
    lines = _prepared_lines(text)
    if not lines:
        raise TrackerError("cannot parse config: document is empty")
    value, index = _parse_at(lines, 0)
    if index != len(lines):
        raise TrackerError("cannot parse config: leftover content")
    if not isinstance(value, dict):
        raise TrackerError("cannot parse config: document must be a mapping")
    return value


def _require_mapping(value: Any, label: str) -> dict[str, Any]:
    if not isinstance(value, dict):
        raise TrackerError(f"cannot load config: {label} must be a mapping")
    return value


def _require_string(value: Any, label: str) -> str:
    if not isinstance(value, str) or value.strip() == "":
        raise TrackerError(f"cannot load config: {label} must be a non-empty string")
    return value


def _require_string_list(value: Any, label: str) -> tuple[str, ...]:
    if (
        not isinstance(value, list)
        or not value
        or not all(isinstance(item, str) and item.strip() for item in value)
    ):
        raise TrackerError(f"cannot load config: {label} must be a list of strings")
    return tuple(value)


def _string_map(value: Any, label: str) -> dict[str, str]:
    mapping = _require_mapping(value, label)
    result: dict[str, str] = {}
    for key, item in mapping.items():
        result[key] = _require_string(item, f"{label}.{key}")
    if not result:
        raise TrackerError(f"cannot load config: {label} must not be empty")
    return result


def load_config(path: str) -> Config:
    try:
        with open(path, encoding="utf-8") as handle:
            text = handle.read()
    except OSError as exc:
        raise TrackerError(f"cannot read config {path}: {exc.strerror}") from exc
    return config_from_mapping(parse_yaml(text))


def config_from_mapping(raw: Mapping[str, Any]) -> Config:
    parent_key = _require_string(raw.get("parent_key"), "parent_key")
    project_key = _require_string(raw.get("project_key"), "project_key")
    issue_type = _require_string(raw.get("issue_type"), "issue_type")
    if not ISSUE_KEY_RE.fullmatch(parent_key):
        raise TrackerError(
            f"cannot load config: parent_key {parent_key} is not an issue key"
        )
    if not PROJECT_KEY_RE.fullmatch(project_key):
        raise TrackerError(
            f"cannot load config: project_key {project_key} is not a project key"
        )
    if not parent_key.startswith(project_key + "-"):
        raise TrackerError("cannot load config: parent_key must belong to project_key")
    create_for_states = _require_string_list(
        raw.get("create_for_states"), "create_for_states"
    )
    priority_map = _string_map(raw.get("priority_map"), "priority_map")
    readiness = _require_mapping(raw.get("readiness"), "readiness")
    minimum = readiness.get("min_description_chars")
    if not isinstance(minimum, int) or minimum < 1:
        raise TrackerError(
            "cannot load config: readiness.min_description_chars "
            "must be a positive integer"
        )
    notify_raw = _require_mapping(raw.get("notify"), "notify")
    notify: dict[str, tuple[str, ...]] = {}
    for event in NOTIFY_EVENTS:
        if event not in notify_raw:
            raise TrackerError(f"cannot load config: notify.{event} is required")
        channels = notify_raw[event]
        if channels is None:
            channels = []
        if not isinstance(channels, list) or not all(
            isinstance(item, str) for item in channels
        ):
            raise TrackerError(
                f"cannot load config: notify.{event} must be a list of channels"
            )
        for channel in channels:
            if channel not in CHANNELS:
                raise TrackerError(f"cannot load config: unknown channel {channel}")
        notify[event] = tuple(channels)
    state_map = _state_map(raw.get("state_map"))
    return Config(
        parent_key=parent_key,
        project_key=project_key,
        issue_type=issue_type,
        create_for_states=create_for_states,
        priority_map=priority_map,
        min_description_chars=minimum,
        notify=notify,
        state_map=state_map,
    )


def _state_map(value: Any) -> tuple[StateRelation, ...]:
    if not isinstance(value, list) or not value:
        raise TrackerError("cannot load config: state_map must be a list")
    relations: list[StateRelation] = []
    seen_jira: set[str] = set()
    for item in value:
        if not isinstance(item, dict):
            raise TrackerError("cannot load config: state_map entries must be mappings")
        jira = _require_string(item.get("jira"), "state_map.jira")
        advisory = _require_string(item.get("advisory"), "state_map.advisory")
        direction = _require_string(item.get("direction"), "state_map.direction")
        if advisory not in ADVISORY_STATE_RANK:
            raise TrackerError(
                f"cannot load config: state_map advisory {advisory} is unknown"
            )
        if direction not in SYNC_DIRECTIONS:
            raise TrackerError(
                f"cannot load config: state_map direction {direction} is unknown"
            )
        if jira in seen_jira:
            raise TrackerError(f"cannot load config: duplicate Jira status {jira}")
        seen_jira.add(jira)
        relations.append(StateRelation(jira=jira, advisory=advisory, direction=direction))
    return tuple(relations)


def extract_codename(summary: str) -> str | None:
    match = CODENAME_RE.search(summary.strip())
    if match is None:
        return None
    return match.group("name")


def normalize_title(text: str) -> str:
    text = unicodedata.normalize("NFKC", text)
    text = re.sub(r"[\u200b-\u200d\ufeff\u2060]", "", text)
    return " ".join(text.split())


def petname_from_summary(summary: str) -> str | None:
    text = normalize_title(summary)
    if SUMMARY_SHAPE_RE.fullmatch(text):
        return text
    found = extract_codename(text)
    if found:
        return found
    lead = re.match(
        r"^(?P<name>[A-Z][A-Za-z]+(?:\s+[A-Z][A-Za-z]+)+"
        r"(?:\s+\d+)?)\s*[:\u2013\u2014-]\s+\S",
        text,
    )
    if lead and SUMMARY_SHAPE_RE.fullmatch(lead.group("name")):
        return lead.group("name")
    return None


def petname_from_issues(issues: list[Issue]) -> str | None:
    fallback = ""
    for issue in issues:
        name = petname_from_summary(issue.summary)
        if name is None:
            continue
        if normalize_title(issue.summary) == name:
            return name
        if fallback == "":
            fallback = name
    return fallback or None


def codename_key(name: str) -> str:
    compact = " ".join(name.split())
    base = re.sub(r"\s+\d+$", "", compact)
    return base.casefold()


def is_public_codename(name: str) -> bool:
    base = re.sub(r"\s+\d+$", "", " ".join(name.split()))
    parts = base.split(" ")
    if len(parts) != 2:
        return False
    return (
        parts[0].casefold() in petname.adjectives
        and parts[1].casefold() in petname.names
    )


def accepted_codename(summary: str) -> str | None:
    name = extract_codename(summary)
    if name is None or not is_public_codename(name):
        return None
    return name


def public_label(row: AdvisoryRow) -> str:
    if row.codename and is_public_codename(row.codename):
        return row.codename
    return row.ghsa_id


def format_petname(raw: str) -> str:
    words = [word for word in re.split(r"[\s_-]+", raw.strip()) if word]
    return " ".join(word[:1].upper() + word[1:].lower() for word in words)


def petname_words() -> str:
    try:
        completed = subprocess.run(
            ["petname", "--words", "2", "--separator", " "],
            check=False,
            capture_output=True,
            text=True,
            timeout=10,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise TrackerError(
            "cannot generate codename: petname is not available"
        ) from exc
    if completed.returncode != 0 or completed.stdout.strip() == "":
        raise TrackerError("cannot generate codename: petname failed")
    return completed.stdout.strip()


def choose_codename(source: Callable[[], str], used: set[str]) -> str:
    for _ in range(NAME_DRAW_LIMIT):
        formatted = format_petname(source())
        if GENERATED_NAME_RE.fullmatch(formatted) is None:
            continue
        key = codename_key(formatted)
        if key in used:
            continue
        used.add(key)
        return formatted
    raise TrackerError(
        f"cannot generate codename: no unused petname after {NAME_DRAW_LIMIT} draws"
    )


def collect_used_codenames(
    advisories: Sequence[Mapping[str, Any]], children: Sequence[Issue]
) -> set[str]:
    used: set[str] = set()
    for advisory in advisories:
        summary = advisory.get("summary")
        if isinstance(summary, str):
            name = extract_codename(summary)
            if name:
                used.add(codename_key(name))
    for issue in children:
        name = petname_from_summary(issue.summary)
        if name:
            used.add(codename_key(name))
    return used


def summary_with_codename(summary: str, codename: str) -> str:
    return f"{summary.rstrip()} ({codename})"


def readiness_reasons(advisory: Mapping[str, Any], config: Config) -> list[str]:
    reasons: list[str] = []
    summary = advisory.get("summary")
    if not isinstance(summary, str) or summary.strip() == "":
        reasons.append("missing summary")
    description = advisory.get("description")
    if (
        not isinstance(description, str)
        or len(description.strip()) < config.min_description_chars
    ):
        reasons.append(
            f"description is shorter than {config.min_description_chars} characters"
        )
    return reasons


def confirm_children(children: Sequence[Issue], config: Config) -> str | None:
    if not children:
        return "cannot confirm issue type: parent has no child tickets"
    if any(issue.issue_type == config.issue_type for issue in children):
        return None
    found = ", ".join(sorted({issue.issue_type for issue in children}))
    return (
        f"cannot confirm issue type: configured {config.issue_type} "
        f"does not match child issue type {found}"
    )


def _issue_rank(
    issue: Issue, parent_key: str, codename: str | None
) -> tuple[bool, bool, datetime, str]:
    named = codename is not None and issue.summary == codename
    child = issue.parent_key == parent_key
    return (not child, not named, issue.created, issue.key)


def select_issues(
    matches: Sequence[Issue], parent_key: str, codename: str | None
) -> tuple[Issue | None, list[Issue]]:
    unique: list[Issue] = []
    seen: set[str] = set()
    for issue in matches:
        if issue.key in seen:
            continue
        seen.add(issue.key)
        unique.append(issue)
    if not unique:
        return None, []
    primary = min(unique, key=lambda issue: _issue_rank(issue, parent_key, codename))
    others = sorted(
        (issue for issue in unique if issue.key != primary.key),
        key=lambda issue: issue.key,
    )
    return primary, [primary, *others]


def parse_time(value: str) -> datetime:
    text = value.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    if re.search(r"[+-]\d{4}$", text):
        text = text[:-2] + ":" + text[-2:]
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError as exc:
        raise TrackerError(f"cannot parse timestamp {value}") from exc
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=UTC)
    return parsed.astimezone(UTC)


def is_true(value: str | None) -> bool:
    return (value or "").strip().lower() == "true"


def permissions_from_env(env: Mapping[str, str]) -> Permissions:
    return Permissions(
        advisory_tracker_create=is_true(env.get("ADVISORY_TRACKER_CREATE")),
        advisory_tracker_notify=is_true(env.get("ADVISORY_TRACKER_NOTIFY")),
    )


def permission_line(permissions: Permissions) -> str:
    def word(enabled: bool) -> str:
        return "on" if enabled else "off"

    return (
        f"Permissions: create {word(permissions.advisory_tracker_create)}, "
        f"notify {word(permissions.advisory_tracker_notify)}"
    )


def workflow_event(env: Mapping[str, str]) -> bool:
    return (env.get("GITHUB_EVENT_NAME") or "") in {
        "schedule",
        "workflow_dispatch",
        "repository_dispatch",
    }


def summary_writes_allowed(tracker: Tracker) -> bool:
    return (
        workflow_event(tracker.env)
        and tracker.permissions.advisory_tracker_create
    )


def preview_writes_allowed(
    tracker: Tracker, report: Report, mode: str
) -> bool:
    if (
        not tracker.permissions.advisory_tracker_create
        or report.confirmation_error is not None
    ):
        return False
    return mode == "dry-run" or (
        mode == "summary" and summary_writes_allowed(tracker)
    )


def _adf_inline(content: list[Any]) -> str:
    parts: list[str] = []
    for child in content:
        if isinstance(child, dict) and child.get("type") == "hardBreak":
            parts.append("\n")
            continue
        parts.append(adf_to_text(child))
    return "".join(parts)


def adf_to_text(node: Any) -> str:
    if node is None:
        return ""
    if isinstance(node, str):
        return node
    if isinstance(node, list):
        return "\n".join(
            part for part in (adf_to_text(child) for child in node) if part
        )
    if isinstance(node, dict):
        # A formatted GHSA id is several text nodes in one paragraph. Joining
        # those nodes with a newline hides the id from ticket matching.
        if node.get("type") in {"paragraph", "heading", "codeBlock"}:
            content = node.get("content")
            return _adf_inline(content if isinstance(content, list) else [])
        if node.get("type") == "hardBreak":
            return "\n"
        parts: list[str] = []
        if isinstance(node.get("text"), str):
            parts.append(node["text"])
        if node.get("type") == "mention":
            attrs = node.get("attrs")
            mention = attrs.get("text") if isinstance(attrs, dict) else None
            if isinstance(mention, str):
                parts.append(mention)
        content = node.get("content")
        if isinstance(content, list):
            nested = adf_to_text(content)
            if nested:
                parts.append(nested)
        return "\n".join(parts)
    return ""


def adf_doc(paragraphs: list[str]) -> dict[str, Any]:
    content = []
    for paragraph in paragraphs:
        text = paragraph.strip()
        if text == "":
            continue
        content.append(
            {"type": "paragraph", "content": [{"type": "text", "text": text}]}
        )
    if not content:
        content.append(
            {
                "type": "paragraph",
                "content": [{"type": "text", "text": "GitHub advisory"}],
            }
        )
    return {"type": "doc", "version": 1, "content": content}


def _adf_text(text: str) -> dict[str, Any]:
    return {"type": "text", "text": text}


def _adf_link(text: str, href: str) -> dict[str, Any]:
    node = _adf_text(text)
    node["marks"] = [{"type": "link", "attrs": {"href": href}}]
    return node


def _adf_paragraph(parts: list[dict[str, Any]]) -> dict[str, Any]:
    return {"type": "paragraph", "content": parts}


def _adf_heading(text: str) -> dict[str, Any]:
    return {
        "type": "heading",
        "attrs": {"level": 3},
        "content": [_adf_text(text)],
    }


def _adf_hard_break() -> dict[str, Any]:
    return {"type": "hardBreak"}


def _adf_inline_nodes(line: tuple[Inline, ...]) -> list[dict[str, Any]]:
    nodes: list[dict[str, Any]] = []
    for index, part in enumerate(line):
        if index:
            nodes.append(_adf_text(" "))
        if part.href:
            nodes.append(_adf_link(part.text, part.href))
        else:
            nodes.append(_adf_text(part.text))
    return nodes


def _adf_cell_content(cell: TableCell) -> list[dict[str, Any]]:
    lines = [line for line in cell.lines if line]
    if not lines:
        parts: list[dict[str, Any]] = [_adf_text("-")]
    else:
        parts = []
        for index, line in enumerate(lines):
            if index:
                parts.append(_adf_hard_break())
            parts.extend(_adf_inline_nodes(line))
    # Jira rejects paragraph attrs.textAlign with INVALID_INPUT.
    return [_adf_paragraph(parts)]


def _adf_table_cell_model(cell: TableCell) -> dict[str, Any]:
    node: dict[str, Any] = {
        "type": "tableHeader" if cell.header else "tableCell",
        "content": _adf_cell_content(cell),
    }
    if cell.colspan > 1:
        node["attrs"] = {"colspan": cell.colspan}
    return node


def _adf_table_row_model(cells: Sequence[TableCell]) -> dict[str, Any]:
    return {
        "type": "tableRow",
        "content": [_adf_table_cell_model(cell) for cell in cells],
    }


def _updated_stamp(moment: datetime) -> str:
    return moment.astimezone(UTC).strftime("%Y-%m-%d %H:%M UTC")


def optional_run_url(env: Mapping[str, str]) -> str | None:
    try:
        return run_summary_url(env)
    except TrackerError:
        return None


def github_advisories_url() -> str:
    return f"https://github.com/{repository_name({})}/security/advisories"


def _plain_cell(text: str, *, header: bool = False) -> TableCell:
    if text == "":
        return TableCell(lines=(), header=header)
    return TableCell(lines=((Inline(text),),), header=header)


def _severity_cell(row: AdvisoryRow) -> TableCell:
    if row.severity in SEVERITY_RANK:
        return _plain_cell(row.severity)
    return _plain_cell("")


def _advisory_table_cell(row: AdvisoryRow) -> TableCell:
    ghsa = Inline(row.ghsa_id, href=row.url or None)
    label = public_label(row)
    if label == row.ghsa_id:
        return TableCell(lines=((ghsa,),))
    return TableCell(lines=((Inline(label), ghsa),))


def _ticket_table_cell(row: AdvisoryRow, jira_base: str) -> TableCell:
    keys = list(row.issue_keys)
    if not keys and row.issue_key:
        keys = [row.issue_key]
    if not keys:
        return TableCell(lines=())
    lines = tuple((Inline(key, href=f"{jira_base}/browse/{key}"),) for key in keys)
    return TableCell(lines=lines)


def _tracking_row_cells(
    row: AdvisoryRow, now: datetime | None, jira_base: str
) -> list[TableCell]:
    return [
        _advisory_table_cell(row),
        _severity_cell(row),
        _plain_cell(_age_cell(row, now)),
        _plain_cell(row.state),
        _ticket_table_cell(row, jira_base),
        _plain_cell(row.issue_status or ""),
        _plain_cell(_result_cell(row)),
    ]


def _group_header_cells(parent_key: str, jira_base: str) -> list[TableCell]:
    return [
        TableCell(
            lines=((Inline("Github", href=github_advisories_url()),),),
            header=True,
            colspan=GITHUB_GROUP_SPAN,
            align="center",
        ),
        TableCell(
            lines=((Inline("Jira", href=f"{jira_base}/browse/{parent_key}"),),),
            header=True,
            colspan=JIRA_GROUP_SPAN,
            align="center",
        ),
    ]


def _column_header_cells() -> list[TableCell]:
    return [_plain_cell(name, header=True) for name in TABLE_HEADERS]


def _empty_table_row() -> list[TableCell]:
    cells = [_plain_cell("") for _ in TABLE_HEADERS]
    cells[-1] = _plain_cell("No open advisories")
    return cells


def _html_inline(part: Inline) -> str:
    text = html.escape(part.text)
    if part.href:
        href = html.escape(part.href, quote=True)
        return f'<a href="{href}">{text}</a>'
    return text


def _html_line(line: tuple[Inline, ...]) -> str:
    return " ".join(_html_inline(part) for part in line)


def _html_cell(cell: TableCell) -> str:
    tag = "th" if cell.header else "td"
    attrs: list[str] = []
    if cell.colspan > 1:
        attrs.append(f'colspan="{cell.colspan}"')
    if cell.align == "center":
        attrs.append('align="center"')
        attrs.append('style="text-align:center"')
    inner = "<br>".join(_html_line(line) for line in cell.lines if line)
    attr = (" " + " ".join(attrs)) if attrs else ""
    return f"<{tag}{attr}>{inner}</{tag}>"


def _html_row(cells: Sequence[TableCell]) -> str:
    return "<tr>" + "".join(_html_cell(cell) for cell in cells) + "</tr>"


def _html_tracking_table(
    report: Report,
    omit_settled: bool,
    now: datetime | None,
    jira_base: str,
) -> str:
    rows = [
        _html_row(_group_header_cells(report.parent, jira_base)),
        _html_row(_column_header_cells()),
    ]
    body = [
        _html_row(_tracking_row_cells(row, now, jira_base))
        for row in ranked_advisories(report, omit_settled)
    ]
    if not body:
        body = [_html_row(_empty_table_row())]
    return (
        "<table>\n<thead>\n"
        + "\n".join(rows)
        + "\n</thead>\n<tbody>\n"
        + "\n".join(body)
        + "\n</tbody>\n</table>"
    )


def tracking_section(
    report: Report,
    moment: datetime,
    run_url: str | None,
    jira_base: str | None = None,
) -> list[dict[str, Any]]:
    base = jira_base or jira_base_url({})
    stamp = _updated_stamp(moment)
    if run_url:
        updated = _adf_paragraph(
            [
                _adf_text(f"Last updated {stamp}. "),
                _adf_link("Run summary", run_url),
            ]
        )
    else:
        updated = _adf_paragraph([_adf_text(f"Last updated {stamp}.")])
    data = [
        _tracking_row_cells(row, moment, base)
        for row in ranked_advisories(report, omit_settled=True)
    ]
    if not data:
        data = [_empty_table_row()]
    table = {
        "type": "table",
        "attrs": {"isNumberColumnEnabled": False, "layout": "default"},
        "content": [
            _adf_table_row_model(_group_header_cells(report.parent, base)),
            _adf_table_row_model(_column_header_cells()),
            *[_adf_table_row_model(row) for row in data],
        ],
    }
    return [_adf_heading(TRACKING_HEADING), updated, table]


def _is_tracking_start(node: Any) -> bool:
    if not isinstance(node, dict) or node.get("type") != "heading":
        return False
    return adf_to_text(node).strip() == TRACKING_HEADING


def description_with_tracking_table(
    existing: Any, section: list[dict[str, Any]]
) -> dict[str, Any]:
    kept: list[Any] = []
    if isinstance(existing, str) and existing.strip() != "":
        kept.append(_adf_paragraph([_adf_text(existing.strip())]))
    content = existing.get("content") if isinstance(existing, dict) else None
    if isinstance(content, list):
        for node in content:
            if _is_tracking_start(node):
                break
            kept.append(node)
    kept.extend(section)
    return {"type": "doc", "version": 1, "content": kept}


def publish_tracking_table(tracker: Tracker, report: Report) -> None:
    try:
        existing = tracker.description_of(tracker.config.parent_key)
        tracker.set_description(
            tracker.config.parent_key,
            description_with_tracking_table(
                existing,
                tracking_section(
                    report,
                    tracker.now,
                    optional_run_url(tracker.env),
                    jira_base_url(tracker.env),
                ),
            ),
        )
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        report.errors.append(str(exc))


def account_identity(value: Any) -> tuple[str | None, str | None]:
    if not isinstance(value, dict):
        return None, None
    account = value.get("accountId")
    name = value.get("displayName")
    account_id = account if isinstance(account, str) and account != "" else None
    display = name if isinstance(name, str) and name != "" else None
    return account_id, display


def bug_link_field_id(jira: Any, env: Mapping[str, str]) -> str:
    override = (env.get(BUG_LINK_FIELD_ENV) or "").strip()
    if override:
        return override
    fields = _call_jira(jira.get_fields)
    if not isinstance(fields, list):
        raise TrackerError(
            'cannot find Jira field "Bug Link"; '
            f"set {BUG_LINK_FIELD_ENV} to the customfield id"
        )
    matches = [
        field.get("id")
        for field in fields
        if isinstance(field, dict) and field.get("name") == BUG_LINK_FIELD_NAME
    ]
    found = [field_id for field_id in matches if isinstance(field_id, str)]
    if not found:
        raise TrackerError(
            'cannot find Jira field "Bug Link"; '
            f"set {BUG_LINK_FIELD_ENV} to the customfield id"
        )
    return found[0]


def _priority_name(value: Any) -> str | None:
    if not isinstance(value, dict):
        return None
    name = value.get("name")
    if isinstance(name, str) and name != "":
        return name
    return None


def _bug_link_value(fields: Mapping[str, Any], field_id: str) -> str | None:
    if field_id == "":
        return None
    value = fields.get(field_id)
    if isinstance(value, str) and value.strip():
        return value.strip()
    return None


def issue_from_json(
    payload: Mapping[str, Any], bug_link_field: str = ""
) -> Issue:
    key = payload.get("key")
    fields = payload.get("fields")
    if not isinstance(key, str) or not isinstance(fields, dict):
        raise TrackerError("cannot read Jira issue: response is missing key or fields")
    if not ISSUE_KEY_RE.fullmatch(key):
        raise TrackerError(f"cannot read Jira issue: unexpected key {key}")
    summary = fields.get("summary")
    status_raw = fields.get("status")
    status = status_raw if isinstance(status_raw, dict) else {}
    type_raw = fields.get("issuetype")
    issue_type = type_raw if isinstance(type_raw, dict) else {}
    status_name = status.get("name")
    type_name = issue_type.get("name")
    created = fields.get("created")
    if (
        not isinstance(summary, str)
        or summary == ""
        or not isinstance(status_name, str)
        or status_name == ""
        or not isinstance(type_name, str)
        or type_name == ""
        or not isinstance(created, str)
        or created == ""
    ):
        raise TrackerError(
            f"cannot read Jira issue {key}: "
            "missing summary, status, issuetype, or created"
        )
    labels = fields.get("labels") or []
    if not isinstance(labels, list) or not all(
        isinstance(label, str) for label in labels
    ):
        raise TrackerError(
            f"cannot read Jira issue {key}: labels are not a list of strings"
        )
    parent_raw = fields.get("parent")
    parent = parent_raw if isinstance(parent_raw, dict) else {}
    parent_key_raw = parent.get("key")
    parent_key = parent_key_raw if isinstance(parent_key_raw, str) else ""
    assignee_id, assignee_name = account_identity(fields.get("assignee"))
    reporter_id, reporter_name = account_identity(fields.get("reporter"))
    return Issue(
        key=key,
        summary=summary,
        status=status_name,
        labels=tuple(labels),
        description_text=adf_to_text(fields.get("description")),
        assignee=fields.get("assignee") is not None,
        created=parse_time(created),
        issue_type=type_name,
        parent_key=parent_key,
        assignee_id=assignee_id,
        assignee_name=assignee_name,
        reporter_id=reporter_id,
        reporter_name=reporter_name,
        bug_link=_bug_link_value(fields, bug_link_field),
        priority=_priority_name(fields.get("priority")),
    )


def description_doc(ghsa_id: str) -> dict[str, Any]:
    return adf_doc([f"GitHub-Advisory: {ghsa_id}"])


def ticket_summary(codename: str, ghsa_id: str) -> str:
    return f"{codename}: {ghsa_id}"


def jira_priority(config: Config, severity: str) -> str:
    mapped = config.priority_map.get(severity)
    if mapped:
        return mapped
    fallback = config.priority_map.get("medium")
    if fallback:
        return fallback
    return "Medium"


def _severity_rank(row: AdvisoryRow) -> int:
    if row.severity in SEVERITY_RANK:
        return SEVERITY_RANK[row.severity]
    return SEVERITY_RANK["medium"]


def _table_sort_key(row: AdvisoryRow) -> tuple[int, bool, datetime]:
    created = row.created or datetime.min.replace(tzinfo=UTC)
    return (_severity_rank(row), row.created is None, created)


def ranked_advisories(report: Report, omit_settled: bool = False) -> list[AdvisoryRow]:
    return sorted(
        displayed_advisories(report, omit_settled),
        key=_table_sort_key,
    )


def advisory_age_days(row: AdvisoryRow, now: datetime) -> int | None:
    if row.created is None:
        return None
    return (now.date() - row.created.date()).days


def _age_cell(row: AdvisoryRow, now: datetime | None) -> str:
    if now is None:
        return ""
    days = advisory_age_days(row, now)
    if days is None:
        return ""
    return f"{days}d"


def parse_advisory_created(value: Any) -> datetime | None:
    if not isinstance(value, str) or value.strip() == "":
        return None
    try:
        return parse_time(value)
    except TrackerError:
        return None


def jira_base_url(env: Mapping[str, str]) -> str:
    return (env.get("JIRA_BASE_URL") or "https://warthogs.atlassian.net").rstrip("/")


def jira_browse_url(env: Mapping[str, str], issue_key: str) -> str:
    return f"{jira_base_url(env)}/browse/{issue_key}"


def create_fields(
    config: Config, row: AdvisoryRow, bug_link_field: str
) -> dict[str, Any]:
    if row.codename is None:
        raise TrackerError(
            f"cannot create a ticket for {row.ghsa_id}: missing codename"
        )
    fields: dict[str, Any] = {
        "project": {"key": config.project_key},
        "parent": {"key": config.parent_key},
        "issuetype": {"name": config.issue_type},
        "summary": ticket_summary(row.codename, row.ghsa_id),
        "labels": [row.ghsa_id],
        "description": description_doc(row.ghsa_id),
        "priority": {"name": jira_priority(config, row.severity)},
    }
    if row.url != "" and bug_link_field != "":
        fields[bug_link_field] = row.url
    return fields


def repository_name(_env: Mapping[str, str]) -> str:
    """Return the public repository whose advisories are tracked.

    GITHUB_REPOSITORY names the repository where the workflow runs and is
    used only for the Actions run link.
    """
    return "canonical/snapd"


def github_token(env: Mapping[str, str]) -> str:
    token = env.get("SNAPD_ADVISORY_GITHUB_TOKEN") or env.get("GITHUB_TOKEN") or ""
    if token == "":
        raise TrackerError(
            "cannot list advisories: set SNAPD_ADVISORY_GITHUB_TOKEN or GITHUB_TOKEN"
        )
    return token


def connect_github(token: str) -> Any:
    """Return a GitHub client authenticated with a personal or app token."""
    try:
        from github import Auth, Github
    except ImportError as exc:
        raise TrackerError(
            "cannot import GitHub client, please install PyGithub"
        ) from exc
    return Github(
        auth=Auth.Token(token),
        per_page=100,
        timeout=GITHUB_TIMEOUT_SECONDS,
    )


def jira_settings(env: Mapping[str, str]) -> tuple[str, str, str]:
    email = env.get("JIRA_EMAIL") or ""
    token = env.get("JIRA_API_TOKEN") or ""
    if email == "" or token == "":
        raise TrackerError("cannot reach Jira: set JIRA_EMAIL and JIRA_API_TOKEN")
    base = (env.get("JIRA_BASE_URL") or "https://warthogs.atlassian.net").rstrip("/")
    return base, email, token


def connect_jira(url: str, email: str, token: str) -> Any:
    """Return a Jira Cloud v3 client (email + API token as Basic auth)."""
    try:
        from atlassian.jira import JiraCloud
    except ImportError as exc:
        raise TrackerError(
            "cannot import Jira Cloud client, please install atlassian-python-api"
        ) from exc
    return JiraCloud(
        url,
        username=email,
        password=token,
        timeout=JIRA_TIMEOUT_SECONDS,
        api_version=3,
    )


def _status_code(exc: BaseException) -> int | None:
    response = getattr(exc, "response", None)
    status = getattr(response, "status_code", None)
    if isinstance(status, int):
        return status
    return None


def _is_requests_error(exc: BaseException) -> bool:
    try:
        from requests.exceptions import RequestException
    except ImportError:
        return False
    return isinstance(exc, RequestException)


def _jira_failure(exc: BaseException) -> TrackerError:
    # The response body can echo the request. Keep it out of the summary.
    status = _status_code(exc)
    if status is not None:
        return TrackerError(f"cannot call Jira: HTTP {status}", status)
    return TrackerError(f"cannot reach Jira: {exc.__class__.__name__}")


def _call_jira(method: Callable[..., Any], *args: Any, **kwargs: Any) -> Any:
    try:
        return method(*args, **kwargs)
    except TrackerError:
        raise
    except Exception as exc:
        if _status_code(exc) is None and not _is_requests_error(exc):
            raise
        raise _jira_failure(exc) from exc


def _github_status(exc: BaseException) -> int | None:
    status = getattr(exc, "status", None)
    if isinstance(status, int):
        return status
    return None


def _is_github_error(exc: BaseException) -> bool:
    try:
        from github import GithubException
    except ImportError:
        return False
    return isinstance(exc, GithubException)


def _github_failure(exc: BaseException, action: str) -> TrackerError:
    # GitHub error data can echo the request. Keep it out of the summary.
    status = _github_status(exc)
    if action == "list":
        summary = "cannot list advisories"
    elif action == "team":
        summary = f"cannot add advisory team {ADVISORY_TEAM_SLUG}"
    else:
        summary = "cannot update advisory summary"
    if status in {401, 403}:
        if action == "list":
            return TrackerError(
                f"{summary}: "
                f"GitHub returned HTTP {status}. "
                "Set SNAPD_ADVISORY_GITHUB_TOKEN with access "
                "to repository security advisories",
                status,
            )
        return TrackerError(
            f"{summary}: "
            f"GitHub returned HTTP {status}. "
            "Set SNAPD_ADVISORY_GITHUB_TOKEN with write access "
            "to repository security advisories",
            status,
        )
    if status is not None:
        return TrackerError(f"{summary}: HTTP {status}", status)
    return TrackerError(f"cannot reach GitHub: {exc.__class__.__name__}")


def _call_github(
    method: Callable[..., Any], *args: Any, action: str, **kwargs: Any
) -> Any:
    try:
        return method(*args, **kwargs)
    except TrackerError:
        raise
    except Exception as exc:
        if (
            _github_status(exc) is None
            and not _is_github_error(exc)
            and not _is_requests_error(exc)
        ):
            raise
        raise _github_failure(exc, action) from exc


def _advisory_dict(item: Any) -> dict[str, Any]:
    if isinstance(item, dict):
        return item
    raw = getattr(item, "raw_data", None)
    if isinstance(raw, dict):
        return raw
    raise TrackerError("cannot list advisories: response was not an advisory")


def _json_bytes(payload: Mapping[str, Any] | None) -> bytes | None:
    if payload is None:
        return None
    return json.dumps(payload).encode("utf-8")


class Tracker:
    def __init__(
        self,
        config: Config,
        env: Mapping[str, str],
        client: HttpClient,
        now: datetime,
        jira: Any,
        github: Any,
        name_source: Callable[[], str] | None = None,
    ) -> None:
        self.config = config
        self.env = env
        self.client = client
        self.jira = jira
        self.github = github
        self.now = now
        self.name_source = name_source or petname_words
        self.repo = repository_name(env)
        self.permissions = permissions_from_env(env)
        self.bug_link_field = ""

    def issue_field_names(self) -> list[str]:
        names = list(ISSUE_FIELDS)
        if self.bug_link_field != "":
            names.append(self.bug_link_field)
        return names

    def update_advisory_summary(self, ghsa_id: str, summary: str) -> None:
        repo = _call_github(self.github.get_repo, self.repo, action="update")
        advisory = _call_github(
            repo.get_repository_advisory, ghsa_id, action="update"
        )
        _call_github(advisory.edit, summary=summary, action="update")

    def ensure_advisory_team(self, ghsa_id: str) -> None:
        repo = _call_github(self.github.get_repo, self.repo, action="team")
        advisory = _call_github(
            repo.get_repository_advisory, ghsa_id, action="team"
        )
        current = _advisory_dict(advisory)
        if current.get("state") not in {"triage", "draft"}:
            return
        teams = [team["slug"] for team in current.get("collaborating_teams") or []]
        if ADVISORY_TEAM_SLUG in teams:
            return
        # PyGithub 2.10.0 does not expose collaborating_teams in edit().
        result = self.client.request(
            "PATCH",
            f"https://api.github.com/repos/{self.repo}/security-advisories/{ghsa_id}",
            {
                "Authorization": f"Bearer {github_token(self.env)}",
                "Accept": "application/vnd.github+json",
                "Content-Type": "application/json",
                "User-Agent": "snapd-advisory-tracker",
                "X-GitHub-Api-Version": "2026-03-10",
            },
            _json_bytes({"collaborating_teams": [*teams, ADVISORY_TEAM_SLUG]}),
        )
        if result.status != 200:
            raise TrackerError(
                f"cannot add advisory team {ADVISORY_TEAM_SLUG}: HTTP {result.status}",
                result.status,
            )

    def fetch_advisories(self) -> list[dict[str, Any]]:
        repo = _call_github(self.github.get_repo, self.repo, action="list")
        found = _call_github(repo.get_repository_advisories, action="list")
        advisories: list[dict[str, Any]] = []
        try:
            for item in found:
                advisories.append(_advisory_dict(item))
                if len(advisories) >= ADVISORY_LIMIT:
                    break
        except TrackerError:
            raise
        except Exception as exc:
            if (
                _github_status(exc) is None
                and not _is_github_error(exc)
                and not _is_requests_error(exc)
            ):
                raise
            raise _github_failure(exc, "list") from exc
        return advisories

    def search(self, jql: str) -> list[Issue]:
        issues: list[Issue] = []
        page_token = ""
        for _ in range(20):
            payload: dict[str, Any] = {
                "jql": jql,
                "maxResults": 50,
                "fields": self.issue_field_names(),
            }
            if page_token:
                payload["nextPageToken"] = page_token
            result = _call_jira(
                self.jira.search_and_reconsile_issues_using_jql_post, data=payload
            )
            if not isinstance(result, dict):
                raise TrackerError("cannot search Jira: response was not an object")
            batch = result.get("issues") or []
            if not isinstance(batch, list):
                raise TrackerError("cannot search Jira: issues was not a list")
            issues.extend(
                issue_from_json(item, self.bug_link_field)
                for item in batch
                if isinstance(item, dict)
            )
            token = result.get("nextPageToken")
            if not isinstance(token, str) or token == "":
                return issues
            page_token = token
        raise TrackerError("cannot search Jira: pagination did not end")

    def get_issue(self, key: str) -> Issue:
        payload = _call_jira(
            self.jira.get_issue, key, fields=",".join(self.issue_field_names())
        )
        if not isinstance(payload, dict):
            raise TrackerError(f"cannot read Jira issue {key}")
        return issue_from_json(payload, self.bug_link_field)

    def create(self, fields: Mapping[str, Any]) -> Issue:
        payload = _call_jira(self.jira.create_issue, data={"fields": dict(fields)})
        if not isinstance(payload, dict) or not isinstance(payload.get("key"), str):
            raise TrackerError(
                "cannot create Jira issue: response did not include a key"
            )
        return self.get_issue(payload["key"])

    def set_bug_link(self, key: str, url: str) -> None:
        _call_jira(
            self.jira.edit_issue,
            key,
            data={"fields": {self.bug_link_field: url}},
        )

    def set_priority(self, key: str, name: str) -> None:
        _call_jira(
            self.jira.edit_issue,
            key,
            data={"fields": {"priority": {"name": name}}},
        )

    def set_advisory_state(self, ghsa_id: str, state: str) -> None:
        result = self._advisory_request(
            "PATCH",
            f"https://api.github.com/repos/{self.repo}/security-advisories/{ghsa_id}",
            {"state": state},
        )
        if result.status != 200:
            raise TrackerError(
                f"cannot set advisory state {state}: HTTP {result.status}",
                result.status,
            )

    def comment_on_issue(self, key: str, text: str) -> None:
        _call_jira(
            self.jira.add_comment,
            key,
            data={"body": adf_doc([text])},
        )

    def comment_on_advisory(self, ghsa_id: str, body: str) -> None:
        result = self._advisory_request(
            "POST",
            "https://api.github.com/repos/"
            f"{self.repo}/security-advisories/{ghsa_id}/comments",
            {"body": body},
        )
        if result.status not in {200, 201}:
            raise TrackerError(
                f"cannot comment on advisory: HTTP {result.status}",
                result.status,
            )

    def set_status(self, key: str, status_name: str) -> None:
        payload = _call_jira(self.jira.get_transitions, key) or {}
        if not isinstance(payload, dict):
            raise TrackerError(f"cannot move {key} to {status_name}")
        transitions = payload.get("transitions") or []
        if not isinstance(transitions, list):
            raise TrackerError(f"cannot move {key} to {status_name}")
        for trans in transitions:
            if not isinstance(trans, dict):
                continue
            dest = ((trans.get("to") or {}).get("name")) or ""
            if dest.lower() != status_name.lower():
                continue
            transition_id = trans.get("id")
            if isinstance(transition_id, int):
                transition_id = str(transition_id)
            if not isinstance(transition_id, str) or transition_id == "":
                continue
            _call_jira(
                self.jira.do_transition,
                key,
                data={"transition": {"id": transition_id}},
            )
            return
        raise TrackerError(f"cannot move {key} to {status_name}")

    def _advisory_request(
        self, method: str, url: str, payload: Mapping[str, Any]
    ) -> HttpResult:
        return self.client.request(
            method,
            url,
            {
                "Authorization": f"Bearer {github_token(self.env)}",
                "Accept": "application/vnd.github+json",
                "Content-Type": "application/json",
                "User-Agent": "snapd-advisory-tracker",
                "X-GitHub-Api-Version": "2026-03-10",
            },
            _json_bytes(payload),
        )

    def description_of(self, key: str) -> Any:
        payload = _call_jira(self.jira.get_issue, key, fields="description")
        if not isinstance(payload, dict):
            raise TrackerError(f"cannot read Jira issue {key}")
        fields = payload.get("fields")
        if not isinstance(fields, dict):
            raise TrackerError(f"cannot read Jira issue {key}")
        return fields.get("description")

    def set_description(self, key: str, document: Mapping[str, Any]) -> None:
        _call_jira(
            self.jira.edit_issue,
            key,
            data={"fields": {"description": dict(document)}},
        )


def _row_from_advisory(
    advisory: Mapping[str, Any], config: Config, repo: str
) -> AdvisoryRow:
    ghsa = advisory.get("ghsa_id")
    ghsa_id = ghsa if isinstance(ghsa, str) else ""
    summary_raw = advisory.get("summary")
    summary = summary_raw if isinstance(summary_raw, str) else ""
    state_raw = advisory.get("state")
    state = state_raw if isinstance(state_raw, str) else ""
    severity = advisory.get("severity")
    severity_text = severity.strip().lower() if isinstance(severity, str) else ""
    cve_raw = advisory.get("cve_id")
    cve = cve_raw if isinstance(cve_raw, str) else None
    url_raw = advisory.get("html_url")
    url = url_raw if isinstance(url_raw, str) else ""
    if url == "" and GHSA_RE.fullmatch(ghsa_id):
        url = f"https://github.com/{repo}/security/advisories/{ghsa_id}"
    reasons = readiness_reasons(advisory, config)
    return AdvisoryRow(
        ghsa_id=ghsa_id,
        url=url,
        cve_id=cve,
        summary=summary,
        codename=accepted_codename(summary) if summary else None,
        state=state,
        severity=severity_text,
        priority=jira_priority(config, severity_text),
        created=parse_advisory_created(advisory.get("created_at")),
        ready=not reasons,
        reasons=reasons,
        action="",
        issue_key=None,
        issue_keys=[],
        issue_status=None,
        notifications=[],
        error=None,
    )


def issue_references(issue: Issue, ghsa_id: str) -> bool:
    if ghsa_id == "":
        return False
    if any(ghsa_id in label for label in issue.labels):
        return True
    return ghsa_id in issue.summary or ghsa_id in issue.description_text


def _find_matches(
    tracker: Tracker, children: list[Issue], ghsa_id: str
) -> list[Issue]:
    jql = (
        f'project = "{tracker.config.project_key}" AND '
        f'(labels = "{ghsa_id}" OR text ~ "{ghsa_id}")'
    )
    parent_key = tracker.config.parent_key
    found = list(children)
    found.extend(tracker.search(jql))
    return [
        issue
        for issue in found
        if issue.key != parent_key and issue_references(issue, ghsa_id)
    ]


def outside_parent_error(ghsa_id: str, outside: list[Issue], parent_key: str) -> str:
    keys = ", ".join(issue.key for issue in outside)
    if len(outside) == 1:
        relation = "associated Jira ticket is not a child"
    else:
        relation = "associated Jira tickets are not children"
    return f"{ghsa_id} {keys}: {relation} of {parent_key}"


def _remember_error(report: Report, row: AdvisoryRow, message: str) -> None:
    row.error = message
    if message not in report.errors:
        report.errors.append(message)


def _attach(row: AdvisoryRow, issue: Issue, related: list[Issue]) -> None:
    row.issue_key = issue.key
    row.issue_keys = [item.key for item in related] or [issue.key]
    row.issue_status = issue.status


def created_message(row: AdvisoryRow, issue_key: str, env: Mapping[str, str]) -> str:
    ticket = f"[{issue_key}]({jira_browse_url(env, issue_key)})"
    if row.url:
        advisory = f"[{row.ghsa_id}]({row.url})"
    else:
        advisory = row.ghsa_id
    lines = [
        MATTERMOST_PREVIEW_BLOCKER,
        f"## :bug: {AUTOMATION_MARK} new advisory detected",
        "",
    ]
    if row.severity in SEVERITY_RANK:
        lines.append(f"Severity: {row.severity}")
    lines.extend(
        [
            f"GitHub-Advisory: {advisory}",
            f"Jira ticket created: {ticket}",
        ]
    )
    return "\n".join(lines)


def run_summary_url(env: Mapping[str, str]) -> str:
    run_id = env.get("GITHUB_RUN_ID") or ""
    if run_id == "":
        raise TrackerError("cannot send mattermost message: missing GITHUB_RUN_ID")
    server = (env.get("GITHUB_SERVER_URL") or "https://github.com").rstrip("/")
    repo = env.get("GITHUB_REPOSITORY") or ""
    if repo == "":
        raise TrackerError("cannot send mattermost message: missing GITHUB_REPOSITORY")
    return f"{server}/{repo}/actions/runs/{run_id}"


def not_created_message(env: Mapping[str, str], reason: str | None = None) -> str:
    lines = [
        MATTERMOST_PREVIEW_BLOCKER,
        f"## :exclamation: {AUTOMATION_MARK} a Jira ticket was not created",
        "",
    ]
    if reason:
        lines.append(reason)
    lines.append(f"[Run summary]({run_summary_url(env)})")
    return "\n".join(lines)


def _post_mattermost(tracker: Tracker, message: str) -> None:
    url = tracker.env.get(NEW_ADVISORY_WEBHOOK) or ""
    if url == "":
        raise TrackerError(
            f"cannot send mattermost message: set {NEW_ADVISORY_WEBHOOK}"
        )
    result = tracker.client.request(
        "POST",
        url,
        {
            "Content-Type": "application/json",
            "User-Agent": "snapd-advisory-tracker",
        },
        _json_bytes({"text": message}),
    )
    if result.status >= 300:
        raise TrackerError(
            f"cannot send mattermost message: HTTP {result.status}", result.status
        )


def _announce_created(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    issue_key: str,
    writes: Permissions,
) -> None:
    if not tracker.permissions.advisory_tracker_notify:
        if "not notified" not in row.notifications:
            row.notifications.append("not notified")
        return
    if "mattermost" not in tracker.config.notify.get("created", ()):
        return
    if not writes.advisory_tracker_notify:
        row.notifications.append("would notify")
        return
    message = created_message(row, issue_key, tracker.env)
    try:
        _post_mattermost(tracker, message)
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        message_error = f"{row.ghsa_id}: {exc}"
        row.error = str(exc)
        if message_error not in report.errors:
            report.errors.append(message_error)
        return
    row.notifications.append("notified")


def _publish_codename(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    issues: list[Issue],
    writes: Permissions,
    mode: str,
    used: set[str],
) -> None:
    name = row.codename or petname_from_issues(issues)
    if name is None or not is_public_codename(name):
        return
    used.add(codename_key(name))
    if not writes.advisory_tracker_create:
        row.codename = name
        # A summary outside a workflow run stops here. A workflow summary that
        # is allowed to write continues to the same decision sync uses.
        if mode == "summary" and not summary_writes_allowed(tracker):
            return
        if preview_writes_allowed(tracker, report, mode):
            row.notifications.append(f"would rename advisory {name}")
        elif not tracker.permissions.advisory_tracker_create:
            row.notifications.append("not renamed")
        return
    updated = summary_with_codename(row.summary, name)
    tracker.update_advisory_summary(row.ghsa_id, updated)
    row.summary = updated
    row.codename = name


def _blocked_creation(row: AdvisoryRow, states: Sequence[str]) -> bool:
    if row.state not in states or row.issue_key:
        return False
    return row.action in {"not_ready", "error", "refused", "not created"}


def _mark_not_created_notice(rows: Sequence[AdvisoryRow], text: str) -> None:
    for row in rows:
        if text not in row.notifications:
            row.notifications.append(text)


def _finish_not_created(
    tracker: Tracker, report: Report, command: str, dry_run: bool
) -> None:
    # A workflow summary uses the same notice as sync, at this same point.
    workflow_summary = command == "summary" and workflow_event(tracker.env)
    if command != "sync" and not workflow_summary:
        return
    rows = [
        row
        for row in report.advisories
        if _blocked_creation(row, report.create_for_states)
    ]
    if not rows:
        return
    channels = tracker.config.notify.get("not_created", ())
    if "mattermost" not in channels:
        return
    if not tracker.permissions.advisory_tracker_notify:
        _mark_not_created_notice(rows, "not notified")
        return
    if dry_run:
        _mark_not_created_notice(rows, "would notify")
        return
    reason = None
    if not tracker.permissions.advisory_tracker_create:
        reason = "Jira creation is not allowed"
    try:
        _post_mattermost(tracker, not_created_message(tracker.env, reason))
    except TrackerError as exc:
        message = f"cannot send not-created notice: {exc}"
        report.errors.append(message)
        for row in rows:
            if row.error:
                if message not in row.notifications:
                    row.notifications.append(message)
            else:
                row.error = message
        return
    _mark_not_created_notice(rows, "notified")


def _create_missing(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    advisory: Mapping[str, Any],
    writes: Permissions,
    used: set[str],
    mode: str,
) -> Issue | None:
    if row.state not in tracker.config.create_for_states:
        row.action = "skipped"
        return None
    if not row.ready:
        row.action = "not_ready"
        return None
    if mode == "summary" and not workflow_event(tracker.env):
        row.action = "untracked"
        return None
    if (
        report.confirmation_error
        and tracker.permissions.advisory_tracker_create
    ):
        row.action = "refused"
        row.error = report.confirmation_error
        return None
    if not writes.advisory_tracker_create:
        row.action = (
            "would create"
            if tracker.permissions.advisory_tracker_create
            else "not created"
        )
        if row.action == "would create":
            _announce_created(tracker, report, row, "new", writes)
        return None
    if row.codename is None:
        row.codename = choose_codename(tracker.name_source, used)
    try:
        issue = tracker.create(
            create_fields(tracker.config, row, tracker.bug_link_field)
        )
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        row.action = "error"
        _remember_error(report, row, f"{row.ghsa_id}: {exc}")
        return None
    row.action = "created"
    _attach(row, issue, [issue])
    _announce_created(tracker, report, row, issue.key, writes)
    return issue


def _ensure_bug_link(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    issue: Issue,
    writes: Permissions,
    mode: str,
) -> None:
    if issue.parent_key != tracker.config.parent_key:
        return
    if issue.bug_link or row.url == "":
        return
    if not writes.advisory_tracker_create:
        if preview_writes_allowed(tracker, report, mode):
            row.notifications.append("would set bug link")
        return
    try:
        tracker.set_bug_link(issue.key, row.url)
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        _remember_error(report, row, f"{row.ghsa_id}: {exc}")


def _ensure_priority(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    issue: Issue,
    writes: Permissions,
    mode: str,
) -> None:
    if issue.parent_key != tracker.config.parent_key:
        return
    desired = jira_priority(tracker.config, row.severity)
    if issue.priority == desired:
        return
    if not writes.advisory_tracker_create:
        if preview_writes_allowed(tracker, report, mode):
            row.notifications.append(f"would set priority {desired}")
        return
    try:
        tracker.set_priority(issue.key, desired)
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        _remember_error(report, row, f"{row.ghsa_id}: {exc}")


def _relation_for_jira(config: Config, status: str) -> StateRelation | None:
    for relation in config.state_map:
        if relation.jira == status:
            return relation
    return None


def _jira_target(config: Config, advisory_state: str) -> StateRelation | None:
    """Return the status a to-jira sync moves a lower ticket to.

    Several Jira statuses can share an advisory state. The first of those
    that drives Jira is the transition target, so file order chooses it.
    """
    for relation in config.state_map:
        if relation.advisory == advisory_state and relation.drives_jira():
            return relation
    return None


def _sync_note(
    tracker: Tracker, report: Report, row: AdvisoryRow, mode: str, text: str
) -> None:
    # A summary outside a workflow run only reports. It does not say the
    # move was refused. That matches the advisory rename path.
    if mode == "summary" and not summary_writes_allowed(tracker):
        return
    if preview_writes_allowed(tracker, report, mode):
        row.notifications.append(f"would {text}")
        return
    if (
        not tracker.permissions.advisory_tracker_create
        and "not synced" not in row.notifications
    ):
        row.notifications.append("not synced")


def _comment_change(tracker: Tracker, report: Report, row: AdvisoryRow, body: str) -> None:
    try:
        tracker.comment_on_advisory(row.ghsa_id, body)
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        _remember_error(report, row, f"{row.ghsa_id}: {exc}")


def _status_of(latest: dict[str, str], issue: Issue) -> str:
    return latest.get(issue.key, issue.status)


def _jira_is_behind(
    config: Config, status: str, advisory_state: str, target: str
) -> bool:
    """A to-jira move is allowed only while the ticket is strictly lower."""
    relation = _relation_for_jira(config, status)
    rank = ADVISORY_STATE_RANK.get(advisory_state)
    if relation is None or rank is None:
        return False
    return ADVISORY_STATE_RANK[relation.advisory] < rank and status != target


def _sync_states(
    tracker: Tracker,
    report: Report,
    row: AdvisoryRow,
    children: Sequence[Issue],
    writes: Permissions,
    mode: str,
    latest: dict[str, str],
) -> None:
    if not children:
        return
    paired: list[tuple[Issue, StateRelation]] = []
    for issue in children:
        relation = _relation_for_jira(
            tracker.config, _status_of(latest, issue)
        )
        if relation is None:
            continue
        paired.append((issue, relation))
    if not paired:
        return
    lowest_rank = min(ADVISORY_STATE_RANK[relation.advisory] for _, relation in paired)
    lowest = [
        (issue, relation)
        for issue, relation in paired
        if ADVISORY_STATE_RANK[relation.advisory] == lowest_rank
    ]
    target = lowest[0][1].advisory
    forwarded = False
    current_rank = ADVISORY_STATE_RANK.get(row.state)
    jira_ahead = (
        current_rank is not None and ADVISORY_STATE_RANK[target] > current_rank
    )
    if any(relation.drives_advisory() for _, relation in lowest) and jira_ahead:
        described = ", ".join(
            f"{_status_of(latest, issue)} ({issue.key})" for issue, _ in lowest
        )
        if target == "triage":
            _remember_error(report, row, f"{row.ghsa_id}: cannot set advisory state triage")
        elif not writes.advisory_tracker_create:
            _sync_note(tracker, report, row, mode, f"set state {target}")
        else:
            try:
                tracker.set_advisory_state(row.ghsa_id, target)
            except TrackerError as exc:
                if exc.status in {401, 403}:
                    raise
                _remember_error(report, row, f"{row.ghsa_id}: {exc}")
            else:
                previous = row.state
                row.state = target
                forwarded = True
                row.notifications.append(f"set state {target}")
                _comment_change(
                    tracker,
                    report,
                    row,
                    f"{AUTOMATION_MARK} set state from {previous} to {target}. "
                    f"Lowest child status is {described}.",
                )
    if forwarded:
        return
    backward = _jira_target(tracker.config, row.state)
    if backward is None:
        return
    lagging = [
        issue
        for issue, _relation in paired
        if _jira_is_behind(
            tracker.config, _status_of(latest, issue), row.state, backward.jira
        )
    ]
    if not lagging:
        return
    keys = ", ".join(issue.key for issue in lagging)
    if not writes.advisory_tracker_create:
        _sync_note(tracker, report, row, mode, f"set {keys} to {backward.jira}")
        for issue in lagging:
            latest[issue.key] = backward.jira
        return
    changed: list[str] = []
    for issue in lagging:
        status = _status_of(latest, issue)
        if not _jira_is_behind(tracker.config, status, row.state, backward.jira):
            continue
        try:
            tracker.set_status(issue.key, backward.jira)
        except TrackerError as exc:
            if exc.status in {401, 403}:
                raise
            _remember_error(report, row, f"{row.ghsa_id}: {exc}")
            continue
        latest[issue.key] = backward.jira
        changed.append(issue.key)
        if issue.key == row.issue_key:
            row.issue_status = backward.jira
        try:
            tracker.comment_on_issue(
                issue.key,
                f"{AUTOMATION_MARK} set status from {status} to {backward.jira} "
                f"because the advisory state is {row.state}.",
            )
        except TrackerError as exc:
            if exc.status in {401, 403}:
                raise
            _remember_error(report, row, f"{row.ghsa_id}: {exc}")
    if not changed:
        return
    row.notifications.append(f"set {', '.join(changed)} to {backward.jira}")


def _process(
    tracker: Tracker,
    report: Report,
    advisory: Mapping[str, Any],
    children: list[Issue],
    writes: Permissions,
    used: set[str],
    mode: str,
    latest: dict[str, str],
) -> None:
    row = _row_from_advisory(advisory, tracker.config, tracker.repo)
    report.advisories.append(row)
    if not GHSA_RE.fullmatch(row.ghsa_id):
        row.action = "error"
        _remember_error(report, row, "advisory is missing a GHSA id")
        return
    if row.state in {"triage", "draft"}:
        teams = advisory.get("collaborating_teams") or []
        has_team = any(team["slug"] == ADVISORY_TEAM_SLUG for team in teams)
        if writes.advisory_tracker_create:
            if not has_team:
                try:
                    tracker.ensure_advisory_team(row.ghsa_id)
                except TrackerError as exc:
                    if exc.status in {401, 403}:
                        raise
                    _remember_error(report, row, f"{row.ghsa_id}: {exc}")
        elif preview_writes_allowed(tracker, report, mode) and not has_team:
            row.notifications.append(f"would add advisory team {ADVISORY_TEAM_SLUG}")
    named_on_advisory = row.codename is not None
    _primary, related = select_issues(
        _find_matches(tracker, children, row.ghsa_id),
        tracker.config.parent_key,
        row.codename,
    )
    epic = [item for item in related if item.parent_key == tracker.config.parent_key]
    outside = [
        item for item in related if item.parent_key != tracker.config.parent_key
    ]
    issue = epic[0] if epic else None
    row.issue_keys = [item.key for item in related]
    if outside and not epic:
        row.action = "error"
        _remember_error(
            report,
            row,
            outside_parent_error(row.ghsa_id, outside, tracker.config.parent_key),
        )
        return
    created_now = False
    if issue is None:
        issue = _create_missing(tracker, report, row, advisory, writes, used, mode)
        if issue is None:
            return
        created_now = True
        related = [issue]
        row.issue_keys = [issue.key]
    else:
        _attach(row, issue, related)
        if row.action == "":
            row.action = "tracked"
    if not created_now:
        _ensure_bug_link(tracker, report, row, issue, writes, mode)
        _ensure_priority(tracker, report, row, issue, writes, mode)
    sync_children = epic if epic else [issue]
    if named_on_advisory:
        _sync_states(tracker, report, row, sync_children, writes, mode, latest)
        return
    try:
        _publish_codename(tracker, report, row, related, writes, mode, used)
    except TrackerError as exc:
        if exc.status in {401, 403}:
            raise
        _remember_error(report, row, str(exc))
    _sync_states(tracker, report, row, sync_children, writes, mode, latest)


def execute(
    config: Config,
    env: Mapping[str, str],
    client: HttpClient,
    now: datetime,
    command: str,
    dry_run: bool = False,
    name_source: Callable[[], str] | None = None,
    jira: Any = None,
    github: Any = None,
) -> Report:
    if command not in {"summary", "sync"}:
        raise TrackerError(f"cannot run advisory tracker: unknown command {command}")
    if jira is None:
        jira = connect_jira(*jira_settings(env))
    if github is None:
        github = connect_github(github_token(env))
    tracker = Tracker(config, env, client, now, jira, github, name_source)
    tracker.bug_link_field = bug_link_field_id(jira, env)
    mode = "summary" if command == "summary" else "dry-run" if dry_run else "apply"
    advisories = tracker.fetch_advisories()
    children = tracker.search(f"parent = {config.parent_key}")
    report = Report(
        parent=config.parent_key,
        mode=mode,
        confirmation_error=confirm_children(children, config),
        errors=[],
        advisories=[],
        permissions=tracker.permissions,
        create_for_states=config.create_for_states,
    )
    # A workflow summary performs the sync writes here. ADVISORY_TRACKER_CREATE
    # and ADVISORY_TRACKER_NOTIFY still decide which of those writes run.
    workflow_summary = command == "summary" and workflow_event(env) and not dry_run
    active = (
        (command == "sync" or workflow_summary)
        and not dry_run
        and report.confirmation_error is None
    )
    writes = Permissions(
        advisory_tracker_create=active and tracker.permissions.advisory_tracker_create,
        advisory_tracker_notify=active and tracker.permissions.advisory_tracker_notify,
    )
    used = collect_used_codenames(advisories, children)
    # Issue is frozen and the child list is loaded once. A status written
    # for one advisory has to be visible to the next, or a shared ticket
    # can be moved back down.
    latest: dict[str, str] = {}
    for advisory in advisories:
        try:
            _process(tracker, report, advisory, children, writes, used, mode, latest)
        except TrackerError as exc:
            if exc.status in {401, 403}:
                raise
            if report.advisories:
                row = report.advisories[-1]
                if row.action == "":
                    row.action = "error"
                _remember_error(
                    report,
                    row,
                    f"{row.ghsa_id or 'advisory'}: {exc}",
                )
            else:
                report.errors.append(str(exc))
    creating = tracker.permissions.advisory_tracker_create and (
        command == "sync" or workflow_summary
    )
    if report.confirmation_error and creating:
        if report.confirmation_error not in report.errors:
            report.errors.append(report.confirmation_error)
    _finish_not_created(tracker, report, command, dry_run)
    # The parent table is a Jira write. ADVISORY_TRACKER_CREATE allows it.
    publish_table = not dry_run and tracker.permissions.advisory_tracker_create
    if publish_table:
        publish_tracking_table(tracker, report)
    return report


def _result_cell(row: AdvisoryRow) -> str:
    result = row.error or row.action
    if row.notifications:
        return f"{result}; {', '.join(row.notifications)}"
    return result


def settled_without_error(state: str, error: str | None) -> bool:
    return state in {"published", "closed"} and not error


def displayed_advisories(
    report: Report, omit_settled: bool = False
) -> list[AdvisoryRow]:
    if not omit_settled:
        return list(report.advisories)
    return [
        row
        for row in report.advisories
        if not settled_without_error(row.state, row.error)
    ]


def _created_line(row: AdvisoryRow) -> str:
    ticket = row.issue_key or ""
    if row.codename and is_public_codename(row.codename):
        ticket = f"{ticket} ({row.codename})"
    return f"- `{row.ghsa_id}`: {ticket}"


def _not_created_reason(report: Report, row: AdvisoryRow) -> str:
    if row.action == "not_ready":
        return ", ".join(row.reasons) or "not ready"
    if row.action == "refused":
        return row.error or report.confirmation_error or "issue type does not match"
    if row.error:
        return row.error
    return row.action


def render_markdown(
    report: Report,
    omit_settled: bool = False,
    updated: datetime | None = None,
    jira_base: str | None = None,
) -> str:
    base = jira_base or jira_base_url({})
    lines = [
        "# Advisory tracker",
        "",
        permission_line(report.permissions),
    ]
    visible = ranked_advisories(report, omit_settled)
    if omit_settled:
        hidden = len(report.advisories) - len(visible)
        lines.append(f"Omitting {hidden} published or closed advisories with no error.")
    lines.append("")
    lines.append(_html_tracking_table(report, omit_settled, updated, base))
    created = [row for row in visible if row.action == "created"]
    lines.extend(["", "## Created", ""])
    if not created:
        lines.append("None.")
    for row in created:
        lines.append(_created_line(row))
    blocked = [
        row for row in visible if _blocked_creation(row, report.create_for_states)
    ]
    lines.extend(["", "## Not created", ""])
    if not blocked:
        lines.append("None.")
    for row in blocked:
        lines.append(f"- `{row.ghsa_id}`: {_not_created_reason(report, row)}")
    not_ready = [row for row in visible if row.reasons]
    lines.extend(["", "## Not ready for triage", ""])
    if not not_ready:
        lines.append("None.")
    for row in not_ready:
        lines.append(f"- `{row.ghsa_id}`: {', '.join(row.reasons)}")
    if report.errors:
        lines.extend(["", "## Errors", ""])
        for error in report.errors:
            lines.append(f"- {error}")
    lines.append("")
    return "\n".join(lines)


def render_json(report: Report, updated: datetime | None = None) -> str:
    payload = asdict(report)
    payload.pop("mode", None)
    omit_settled = report.mode == "summary"
    ranked = ranked_advisories(report, omit_settled=omit_settled)
    if omit_settled:
        payload["omitted_advisories"] = len(report.advisories) - len(ranked)
    advisories = []
    for item in ranked:
        row = asdict(item)
        row.pop("summary", None)
        row.pop("cve_id", None)
        row.pop("priority", None)
        row["age"] = _age_cell(item, updated)
        created = row.get("created")
        if isinstance(created, datetime):
            row["created"] = created.date().isoformat()
        codename = row.get("codename")
        if not isinstance(codename, str) or not is_public_codename(codename):
            row["codename"] = None
        advisories.append(row)
    payload["advisories"] = advisories
    return json.dumps(payload, indent=2) + "\n"


def write_step_summary(markdown: str, env: Mapping[str, str]) -> None:
    path = env.get("GITHUB_STEP_SUMMARY") or ""
    if path == "":
        return
    with open(path, "a", encoding="utf-8") as handle:
        handle.write(markdown)
        if not markdown.endswith("\n"):
            handle.write("\n")


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Track snapd GitHub advisories in Jira"
    )
    parser.add_argument("command", choices=("summary", "sync"))
    parser.add_argument("--config", default=default_config_path())
    parser.add_argument("--dry-run", action="store_true")
    parser.add_argument("--format", choices=("json", "markdown"), default="markdown")
    parser.add_argument("--output")
    return parser


def main(
    argv: list[str] | None = None,
    *,
    env: Mapping[str, str] | None = None,
    client: HttpClient | None = None,
    now: datetime | None = None,
) -> int:
    args = _parser().parse_args(sys.argv[1:] if argv is None else argv)
    environ = os.environ if env is None else env
    output_format = args.format if args.command == "summary" else "markdown"
    moment = now or datetime.now(UTC)
    try:
        report = execute(
            load_config(args.config),
            environ,
            client or UrllibClient(),
            moment,
            args.command,
            args.dry_run,
        )
    except TrackerError as exc:
        print(f"::error::{exc}", file=sys.stderr)
        return 1
    markdown = render_markdown(
        report,
        omit_settled=args.command == "summary",
        updated=moment,
        jira_base=jira_base_url(environ),
    )
    text = (
        render_json(report, updated=moment) if output_format == "json" else markdown
    )
    if output_format == "json":
        sys.stdout.write(text)
    else:
        sys.stdout.write(markdown)
    write_step_summary(
        render_markdown(
            report,
            omit_settled=True,
            updated=moment,
            jira_base=jira_base_url(environ),
        ),
        environ,
    )
    if args.output:
        with open(args.output, "w", encoding="utf-8") as handle:
            handle.write(text)
    for row in report.advisories:
        if row.reasons:
            print(
                f"::warning::{row.ghsa_id} is not ready: {', '.join(row.reasons)}",
                file=sys.stderr,
            )
    for error in report.errors:
        print(f"::error::{error}", file=sys.stderr)
    if args.command == "summary":
        if report.errors or any(row.error for row in report.advisories):
            return 1
        return 0
    if (
        report.confirmation_error
        and report.permissions.advisory_tracker_create
    ):
        return 2
    if report.errors or any(row.error for row in report.advisories):
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
