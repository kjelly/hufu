"""Read recent CI job evidence and print a sanitized report for artifact upload."""

from collections import defaultdict
from datetime import datetime, timedelta, timezone
from hashlib import sha256
from http.client import HTTPException
import json
import os
import re
import time
from urllib.error import HTTPError
from urllib.parse import urlencode
from urllib.request import Request, urlopen

from ci_failures import classify

PAGE_SIZE = 100
MAX_PAGES = 5
MAX_BYTES = 16 * 1024 * 1024


def digest(*parts):
    return sha256(json.dumps(parts, separators=(",", ":")).encode()).hexdigest()


def number(value):
    if type(value) is not int or value < 1:
        raise ValueError
    return value


def name(value):
    if not isinstance(value, str) or not value.strip():
        raise ValueError
    return value


class Actions:
    def __init__(self, repo, opener):
        self.root = f"https://api.github.com/repos/{repo}/actions/"
        self.open = opener
        self.deadline = time.monotonic() + 240
        self.remaining = 120

    def get(self, path):
        seconds = self.deadline - time.monotonic()
        if seconds <= 0 or not self.remaining:
            raise TimeoutError
        self.remaining -= 1
        request = Request(self.root + path, method="GET")
        # Job logs redirect to signed storage. Only GitHub receives credentials.
        request.add_unredirected_header("Authorization", "Bearer " + os.getenv("GITHUB_TOKEN", ""))
        with self.open(request, timeout=min(seconds, 15)) as response:
            data = response.read(MAX_BYTES + 1)
        if len(data) > MAX_BYTES:
            raise ValueError
        return data

    def pages(self, path, field, **params):
        seen = set()
        for page in range(1, MAX_PAGES + 1):
            query = urlencode(dict(params, page=page, per_page=PAGE_SIZE))
            result = json.loads(self.get(path + "?" + query))
            total, rows = result["total_count"], result[field]
            if type(total) is not int or total < 0 or not isinstance(rows, list):
                raise ValueError
            for row in rows:
                key = number(row["id"])
                if key not in seen:
                    seen.add(key)
                    yield row
            if len(seen) == total:
                return
            if len(rows) < PAGE_SIZE:
                break
        raise ValueError("partial page set")


def tests(data):
    try:
        yield from parse(data)
    except (ValueError, KeyError, TypeError, AttributeError):
        # Other jobs print unrelated JSON. Leave this job unexplained and keep collecting.
        yield None, "unknown", ""


def parse(data):
    # ci.yml tees go test -json to the timestamped Actions job log.
    diagnostics, running, failed = {}, set(), set()
    for line in data.decode().splitlines():
        _, _, payload = line.partition(" ")
        if not payload.startswith("{"):
            continue
        event = json.loads(payload)
        action, package = event["Action"], event.get("Package")
        if not event.get("Test"):
            # Build errors, package exits and timeouts have no failed test to report.
            if action == "fail" and (package not in failed or
                                     any(owner == package for owner, _ in running)):
                yield None, "unknown", ""
            continue
        test = int(digest(name(package), name(event["Test"]))[:13], 16) + 1
        if action == "run":
            running.add((package, test))
        elif action in ("pass", "fail", "skip"):
            running.discard((package, test))
        if action == "output":
            text = " ".join(event["Output"].split())
            if text and not text.startswith(("===", "--- ")):
                normalized = re.sub(r"0x[\da-fA-F]+|\b\d+(?:\.\d+)?s\b", "#", text)
                diagnostics[test] = digest(diagnostics.get(test), normalized)
        elif action in ("pass", "fail"):
            if action == "fail":
                failed.add(package)
            yield test, action, diagnostics.pop(test, "")


def collect_run(api, run, records, errors):
    attempt = number(run["run_attempt"])
    conclusion = name(run["conclusion"])
    if conclusion in ("cancelled", "skipped") or (conclusion == "success" and attempt == 1):
        return
    # Forks can reuse a branch name. GitHub reports null for a deleted fork.
    branch = (run["head_repository"] or {}).get("full_name", "").lower(), name(run["head_branch"])
    sha = name(run["head_sha"])
    if not re.fullmatch("[0-9a-f]{40}", sha):
        raise ValueError
    jobs = list(api.pages(f"runs/{run['id']}/jobs", "jobs", filter="all"))
    failed = {name(j["name"]) for j in jobs if j["conclusion"] in ("failure", "timed_out", "cancelled")}
    # ci-success only aggregates the underlying CI checks.
    failed.discard("ci-success")
    attempts = {number(j["run_attempt"]) for j in jobs}
    if not failed or len(attempts) != attempt or max(attempts) != attempt:
        errors.add("missing_evidence")
    for job in jobs:
        if job["name"] not in failed or job["conclusion"] == "skipped":
            continue
        if job["run_id"] != run["id"] or not job["labels"]:
            raise ValueError
        env = int(digest(job["name"], sorted(job["labels"]))[:13], 16) + 1
        source = dict(run_id=run["id"], job_id=job["id"], attempt=number(job["run_attempt"]),
                      sha=sha, environment_id=env)
        if job["conclusion"] == "timed_out":
            records[branch, None, digest("timeout", job["name"])].append(
                dict(source, outcome="infra_timeout"))
            continue
        if job["conclusion"] == "cancelled":
            # GitHub also cancels jobs that exceed timeout-minutes. The cause is not established.
            records[branch, None, digest("unknown", job["name"])].append(
                dict(source, outcome="unknown"))
            continue
        outcomes = set()
        for test, outcome, message in tests(api.get(f"jobs/{job['id']}/logs")):
            signature = digest("fail", message) if outcome == "fail" else None
            outcomes.add(outcome)
            if test is None:
                continue
            if outcome == "fail" and not message:
                # A parent may only emit a FAIL banner for unrelated child faults.
                signature = digest("unidentified", job["id"])
                outcome = "unknown"
            records[branch, test, signature].append(dict(source, test_id=test, outcome=outcome))
        if job["conclusion"] == "success" and outcomes == {"pass"}:
            continue
        if job["conclusion"] != "failure" or "fail" not in outcomes or "unknown" in outcomes:
            errors.add("missing_evidence")
            records[branch, None, digest("unknown", job["name"])].append(
                dict(source, outcome="unknown"))


def diagnose(repo, now, opener=urlopen):
    api = Actions(repo, opener)
    records = defaultdict(list)
    errors = set()
    start = now - timedelta(days=7)
    window = f"{start:%Y-%m-%dT%H:%M:%SZ}..{now:%Y-%m-%dT%H:%M:%SZ}"
    try:
        for run in api.pages("workflows/ci.yml/runs", "workflow_runs",
                             status="completed", created=window):
            collect_run(api, run, records, errors)
    except HTTPError as error:
        error.close()
        errors.add("collection_incomplete")
    except (OSError, HTTPException, ValueError, KeyError, TypeError, AttributeError):
        errors.add("collection_incomplete")

    items = []
    for (branch, test, signature), rows in records.items():
        if signature is None:
            continue
        passes = records.get((branch, test, None), [])
        reports = classify(rows + passes)
        if any(r["classification"] == "insufficient_evidence" for r in reports):
            errors.add("missing_evidence")
        items.append(dict(key=digest(repo.lower(), *branch, test, signature),
                          signature=signature, reports=reports))
    return dict(complete=not errors, errors=sorted(errors), window=window,
                items=sorted(items, key=lambda item: item["key"]))


if __name__ == "__main__":
    print(json.dumps(diagnose(os.environ["GITHUB_REPOSITORY"], datetime.now(timezone.utc)),
                     sort_keys=True))
