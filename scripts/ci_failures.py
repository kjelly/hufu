"""Classify sanitized Actions observations from stdin. See docs/reference/ci-failures.md."""

from collections import defaultdict
import json
import re
import sys


SOURCE = ("run_id", "job_id", "attempt")
SCOPE = ("sha", "environment_id", "test_id")
OUTCOMES = ("pass", "fail", "infra_timeout", "unknown")


def normalize(row):
    if not isinstance(row, dict):
        raise ValueError
    # Only project opaque identifiers and known outcomes. Never copy free text.
    data = {}
    for field in (*SOURCE, "environment_id", "test_id"):
        value = row.get(field)
        data[field] = value if type(value) is int and value > 0 else None
    sha = row.get("sha")
    data["sha"] = sha.lower() if isinstance(sha, str) and re.fullmatch(
        r"[0-9a-fA-F]{40}", sha) else None
    outcome = row.get("outcome")
    data["outcome"] = outcome if outcome in OUTCOMES else "unknown"
    return data


def classify(rows):
    if not isinstance(rows, list):
        raise ValueError
    groups = defaultdict(dict)
    for row in rows:
        data = normalize(row)
        outcome = data.pop("outcome")
        scope = tuple(data[k] for k in SCOPE)
        source = tuple(data[k] for k in SOURCE)
        missing = [k for k in (*SOURCE, *SCOPE) if data[k] is None]
        if outcome == "infra_timeout":
            # A job timeout does not require a test or establish a test failure.
            category = "infrastructure_timeout"
            missing = [k for k in missing if k != "test_id"]
            if missing:
                category = "insufficient_evidence"
        elif missing or outcome == "unknown":
            if outcome == "pass":
                continue
            category = "insufficient_evidence"
            if outcome == "unknown":
                missing.append("outcome")
        else:
            category = "test"

        observations = groups[scope, category, tuple(missing)]
        if source in observations and observations[source] != outcome:
            outcome = "conflict"
        observations[source] = outcome

    reports = []
    for (scope, category, missing), observations in groups.items():
        outcomes = set(observations.values())
        if category == "infrastructure_timeout":
            reason = "explicit_infra_timeout"
        elif category == "insufficient_evidence":
            reason = "incomplete_record"
        else:
            if "conflict" in outcomes:
                category, missing = "insufficient_evidence", ("consistent_job_outcome",)
                reason = "conflicting_job_results"
            elif "fail" not in outcomes:
                continue
            elif "pass" in outcomes:
                category, reason = "flaky", "pass_and_fail"
            elif len(observations) >= 2:
                category, reason = "consistent_failure", "repeated_failures_only"
            else:
                category, missing = "insufficient_evidence", ("another_job",)
                reason = "single_failure"

        reports.append(dict(
            zip(SCOPE, scope), classification=category, reason=reason, missing=list(missing),
            observations=[
                dict(zip(SOURCE, source), outcome=outcome)
                for source, outcome in sorted(observations.items())
            ],
        ))
    return sorted(reports, key=json.dumps)


if __name__ == "__main__":
    try:
        print(json.dumps(classify(json.load(sys.stdin)), sort_keys=True))
    except ValueError:
        sys.exit("Expected a JSON array of observations")
