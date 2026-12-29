"""Opt-in draft publication. See docs/reference/ci-failures.md for trust boundaries."""

from copy import deepcopy
from http.client import HTTPException
import re
import time
from urllib.parse import quote

import ci_diagnostics as diagnostics
import ci_repair as repair


class Stop(Exception):
    """Only fixed, public reason codes may cross the publication boundary."""


def selected(report, repo, base, key, case):
    if report["complete"] is not True or report["errors"] != []:
        raise Stop("incomplete")
    item, = [i for i in report["items"] if i["key"] == key]
    # Only same-repository failures on the approved base are eligible.
    if (not re.fullmatch("[a-f0-9]{64}", item["signature"]) or
            diagnostics.digest(repo, repo, base, case["test_id"], item["signature"]) != key):
        raise Stop("wrong_key")
    return repair.evidence(item["reports"], case)


def prepare(checkout, report, repo, base, key, case, economics, proposal):
    """Trusted offline producer. Protect the returned digest separately from the bundle."""
    bundle = deepcopy(dict(report=report, repo=repo, base=base, key=key,
                           case=case, economics=economics))
    evidence = selected(bundle["report"], repo, base, key, bundle["case"])
    bundle["record"] = repair.replay(checkout, [evidence], bundle["case"],
                                     bundle["economics"], proposal)
    return bundle, repair.digest(bundle)


def validate(bundle, repo, base, patch):
    if (bundle["repo"] != repo or bundle["base"] != base or
            not re.fullmatch(r"[a-z0-9_.-]+/[a-z0-9_.-]+", repo) or not base):
        raise Stop("wrong_target")
    case, record, economics = (bundle[k] for k in ("case", "record", "economics"))
    evidence = selected(bundle["report"], repo, base, bundle["key"], case)
    cost = repair.settlement(economics, case)
    if cost > case["conditions"]["max_run_micros"]:
        raise Stop("budget_exhausted")
    if record["reason"] == "timeout":
        raise Stop("timeout")
    if not repair.publishable(record, case, patch) or patch != record["patch"]:
        raise Stop("unverified")
    if (record["report"] != evidence or record["economics_digest"] != repair.digest(economics)
            or record["cost_micros"] != cost):
        raise Stop("invalid_evidence")


REMOTE_ERRORS = (OSError, HTTPException, ValueError, KeyError, TypeError, AttributeError)


class Publisher:
    def __init__(self, request, authorize, deadline, bundle, result):
        self.request, self.authorize, self.deadline = request, authorize, deadline
        self.repo, self.base, self.key = (bundle[k] for k in ("repo", "base", "key"))
        self.case, self.record = bundle["case"], bundle["record"]
        self.head = "ci-repair/" + self.key
        self.marker = f"<!-- ci-repair:{self.key} -->"
        self.result = result
        self.branch_sha = None

    def call(self, path, body=None):
        if body is not None:
            if path == "pulls" and self.ref(self.head) != self.branch_sha:
                raise Stop("branch_conflict")
            if self.ref(self.base) != self.case["sha"]:
                raise Stop("stale_base")
            if self.authorize() is not True:
                raise Stop("denied")
        remaining = self.deadline - time.monotonic()
        if not remaining > 0:
            raise Stop("timeout")
        return self.request("GET" if body is None else "POST",
                            f"/repos/{self.repo}/{path}", body, min(15, remaining))

    def ref(self, branch):
        data = self.call("git/ref/heads/" + quote(branch, safe="/"))
        if data is None:  # Only a confirmed missing ref.
            return None
        if data["ref"] != "refs/heads/" + branch or data["object"]["type"] != "commit":
            raise Stop("unexpected_ref")
        sha = data["object"]["sha"]
        if not re.fullmatch("[a-f0-9]{40}", sha):
            raise Stop("unexpected_ref")
        return sha

    def listing(self, path):
        for page in range(1, diagnostics.MAX_PAGES + 1):
            rows = self.call(f"{path}?state=open&per_page={diagnostics.PAGE_SIZE}&page={page}")
            if not isinstance(rows, list):
                raise Stop("unknown")
            yield from rows
            if len(rows) < diagnostics.PAGE_SIZE:
                return
        raise Stop("incomplete_listing")

    def tracking(self, *, confirm=False):
        issues = {diagnostics.number(i["number"]) for i in self.listing("issues")
                  if "pull_request" not in i and self.marker in (i["body"] or "").splitlines()}
        self.result["issues"] = sorted(issues)
        pulls = set()
        for pr in self.listing("pulls"):
            head = pr["head"]
            same = head["ref"] == self.head and head["repo"]["full_name"].lower() == self.repo
            marked = self.marker in (pr["body"] or "").splitlines()
            if same or marked:
                if not (same and marked and pr["base"]["ref"] == self.base):
                    raise Stop("pr_conflict")
                number = diagnostics.number(pr["number"])
                self.result["pr"] = number
                if confirm and (pr["draft"] is not True or head["sha"] != self.branch_sha
                                or pr["base"]["sha"] != self.case["sha"]):
                    raise Stop("pr_conflict")
                pulls.add(number)
        if len(pulls) > 1:
            raise Stop("pr_conflict")
        return next(iter(pulls), None)

    def branch(self):
        sha = self.ref(self.head)
        if sha is None:
            return False
        commit = self.call("git/commits/" + sha)
        if ([p["sha"] for p in commit["parents"]] != [self.case["sha"]]
                or commit["tree"]["sha"] != self.record["tree"]):
            raise Stop("branch_conflict")
        self.result["branch"] = self.head
        self.branch_sha = sha
        return True

    def create_branch(self):
        base = self.call("git/commits/" + self.case["sha"])
        edit = dict(path=self.case["path"], mode="100644", type="blob",
                    content=self.record["source"])
        tree = self.call("git/trees", dict(base_tree=base["tree"]["sha"], tree=[edit]))
        if tree["sha"] != self.record["tree"]:
            raise Stop("tree_mismatch")
        commit = self.call("git/commits", dict(message="Repair CI failure " + self.key,
                                               parents=[self.case["sha"]], tree=tree["sha"]))
        self.call("git/refs", dict(ref="refs/heads/" + self.head, sha=commit["sha"]))

    def reconcile(self, read):
        """After an attempted write, read for up to 15 seconds. A timeout means unknown."""
        deadline, self.deadline = self.deadline, time.monotonic() + 15
        try:
            return read()
        except REMOTE_ERRORS:
            raise Stop("unknown") from None
        except Stop as exc:
            raise Stop("unknown" if str(exc) == "timeout" else str(exc)) from None
        finally:
            self.deadline = deadline

    def run(self):
        existing = self.tracking()
        if existing:
            return "existing"
        if not self.branch():
            lost = False
            try:
                self.create_branch()
            except REMOTE_ERRORS:
                lost = True
            if not self.reconcile(self.branch):
                return "unknown"
            if lost:  # The ref exists, but end this attempt read-only.
                return "branch_only"

        links = " ".join(f"#{n}" for n in self.result["issues"])
        body = (f"{self.marker}\nBase `{self.case['sha']}`\n"
                f"Patch digest `{self.record['candidate_digest']}`\n\n"
                f"Reproduction `{self.case['target']}` failed on base and passed on candidate.\n"
                f"Regression `{self.case['regression']}` passed on candidate.\n\n{links}")
        try:
            self.call("pulls", dict(head=self.head, base=self.base, draft=True,
                                    title="Repair CI failure " + self.key[:12], body=body))
        except REMOTE_ERRORS:
            pass  # The draft may exist. Only reads remain.
        return "draft_found" if self.reconcile(lambda: self.tracking(confirm=True)) else "unknown"


def publish(bundle, patch, *, repo, base, request, serialize, deadline, enabled=False,
            authorize=None):
    """authorize(repo, base, key, digest) must consult independent trusted approval."""
    result = {}
    if enabled is not True:
        return dict(reason="disabled")
    if authorize is None:
        return dict(reason="denied")
    try:
        bundle = deepcopy(bundle)
        validate(bundle, repo, base, patch)
        key, fingerprint = bundle["key"], repair.digest(bundle)
    except Stop as exc:
        return dict(reason=str(exc))
    except (KeyError, ValueError, TypeError, AttributeError):
        return dict(reason="invalid_evidence")

    def approved():
        try:
            return authorize(repo, base, key, fingerprint)
        except REMOTE_ERRORS:
            raise Stop("denied") from None

    try:
        if not time.monotonic() < deadline:
            raise Stop("timeout")
        if approved() is not True:
            raise Stop("denied")
        with serialize(repo, key, deadline):
            result["reason"] = Publisher(request, approved, deadline, bundle, result).run()
    except Stop as exc:
        result["reason"] = str(exc)
    except TimeoutError:
        result["reason"] = "timeout"
    except REMOTE_ERRORS:
        result["reason"] = "unknown"
    return result
