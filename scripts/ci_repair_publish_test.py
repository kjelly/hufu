from concurrent.futures import ThreadPoolExecutor
from copy import deepcopy
import threading
import time
from unittest.mock import patch

import ci_diagnostics as diagnostics
import ci_repair as repair
import ci_repair_publish as publication
from ci_failures import classify
from ci_repair_test import RepairFixture


REPO = "owner/repo"


class GitHub:
    def __init__(self, bundle):
        sha = bundle["case"]["sha"]
        self.record = bundle["record"]
        self.refs = {"main": sha}
        self.commits = {sha: dict(tree=dict(sha="a"*40))}
        self.writes = []
        self.pulls = []
        self.issues = []
        self.lose = None
        self.fail_reconciliation = False
        self.unreadable = False

    def __call__(self, method, url, body, timeout):
        assert 0 < timeout <= 15 and url.startswith(f"/repos/{REPO}/")
        path = url.removeprefix(f"/repos/{REPO}/")
        if method == "GET":
            if self.unreadable:
                raise OSError("sensitive")
            if path.startswith("git/ref/heads/"):
                branch = path.removeprefix("git/ref/heads/")
                if branch in self.refs:
                    return dict(ref="refs/heads/" + branch,
                                object=dict(type="commit", sha=self.refs[branch]))
                return None
            if path.startswith("git/commits/"):
                return self.commits[path.split("/")[-1]]
            name, query = path.split("?")
            assert query.startswith("state=open&per_page=")
            page = int(query.split("=")[-1])
            size = diagnostics.PAGE_SIZE
            return {"issues": self.issues, "pulls": self.pulls}[name][(page-1)*size:page*size]

        assert method == "POST"
        self.writes.append(path)
        if path == "git/trees":
            assert body == dict(base_tree="a"*40, tree=[dict(path="arithmetic.py", mode="100644",
                                type="blob", content="def difference(a, b):\n    return a - b\n")])
            return dict(sha=self.record["tree"])
        if path == "git/commits":
            self.commits["b"*40] = dict(tree=dict(sha=body["tree"]),
                                        parents=[dict(sha=p) for p in body["parents"]])
            return dict(sha="b"*40)
        if path == "git/refs":
            branch = body["ref"].removeprefix("refs/heads/")
            assert branch not in self.refs
            self.refs[branch] = body["sha"]
        elif path == "pulls":
            assert body["draft"] is True
            self.pulls.append(dict(number=42, body=body["body"], draft=True,
                                   base=dict(ref=body["base"], sha=self.refs[body["base"]]),
                                   head=dict(repo=dict(full_name=REPO), ref=body["head"],
                                             sha=self.refs[body["head"]])))
        else:
            raise AssertionError(path)
        if self.lose == path:
            self.unreadable = self.fail_reconciliation
            raise TimeoutError("sensitive")


class PublicationTest(RepairFixture):
    def setUp(self):
        super().setUp()
        signature = diagnostics.digest("fail", "example")
        self.key = diagnostics.digest(REPO, REPO, "main", 2, signature)
        item = dict(key=self.key, signature=signature, reports=classify(self.rows))
        report = dict(complete=True, errors=[], items=[item])
        self.bundle, self.approval = publication.prepare(
            self.repo, report, REPO, "main", self.key, self.case, self.economics, self.proposal)
        self.api = GitHub(self.bundle)
        self.lock = threading.Lock()
        self.marker = f"<!-- ci-repair:{self.key} -->"

    def publish(self, **changes):
        def serialize(repo, key, deadline):
            self.assertEqual((repo, key), (REPO, self.key))
            return self.lock

        args = dict(bundle=self.bundle, patch=self.bundle["record"]["patch"],
                    repo=REPO, base="main", enabled=True, deadline=time.monotonic()+10,
                    serialize=serialize, request=self.api,
                    authorize=lambda r, b, k, d: (r, b, k, d) == (REPO, "main", self.key, self.approval))
        return publication.publish(**(args | changes))

    def test_stops_before_any_write(self):
        for reason, changes in [
                ("disabled", dict(enabled=False)), ("denied", dict(authorize=None)),
                ("wrong_target", dict(repo="another/repo")), ("timeout", dict(deadline=0)),
                ("unverified", dict(patch="changed")), ("wrong_target", dict(base="other"))]:
            with self.subTest(reason=reason):
                self.assertEqual(self.publish(**changes)["reason"], reason)
        for reason, field, value in [
                ("incomplete", "report", dict(complete=False)),
                ("invalid_evidence", "record", dict(report={})),
                ("unverified", "record", dict(tests=["fail", "pass", "fail"])),
                ("timeout", "record", dict(reason="timeout")),
                ("denied", "record", dict(source="changed")),
                ("invalid_evidence", "record", dict(economics_digest="changed"))]:
            bundle = deepcopy(self.bundle)
            bundle[field].update(value)
            self.assertEqual(self.publish(bundle=bundle)["reason"], reason)
        bundle = deepcopy(self.bundle)
        bundle["report"]["items"][0]["signature"] = "0"*64
        self.assertEqual(self.publish(bundle=bundle)["reason"], "wrong_key")
        bundle = deepcopy(self.bundle)
        bundle["economics"]["groups"][0]["total_cost_micros"] += 1
        self.assertEqual(self.publish(bundle=bundle)["reason"], "budget_exhausted")
        self.api.refs["main"] = "f"*40
        self.assertEqual(self.publish()["reason"], "stale_base")
        self.assertEqual(self.api.writes, [])

    @patch.object(diagnostics, "PAGE_SIZE", 1)
    def test_concurrent_reruns_link_open_issue(self):
        self.api.issues = [dict(number=1, body="other"), dict(number=2, body=self.marker)]
        self.api.pulls.append(dict(number=3, body=None, head=dict(ref="other")))
        start = threading.Barrier(2)

        def run(_):
            start.wait(timeout=5)
            return self.publish()

        with ThreadPoolExecutor(2) as pool:
            results = list(pool.map(run, range(2)))
        self.assertCountEqual([r["reason"] for r in results], ["existing", "draft_found"])
        self.assertEqual(self.publish()["pr"], 42)
        self.assertEqual(self.api.writes, ["git/trees", "git/commits", "git/refs", "pulls"])
        body = self.api.pulls[-1]["body"]
        for value in (self.marker, "#2", self.case["sha"], self.bundle["record"]["candidate_digest"],
                      self.case["target"], self.case["regression"], "failed", "passed"):
            self.assertIn(value, body)

    def test_lost_ref_then_lost_draft_response(self):
        self.api.lose = "git/refs"
        self.assertEqual(self.publish()["reason"], "branch_only")
        self.assertFalse(self.api.pulls)
        self.api.lose = "pulls"
        self.assertEqual(self.publish()["pr"], 42)
        self.assertEqual(self.publish()["reason"], "existing")
        self.assertEqual(self.api.writes, ["git/trees", "git/commits", "git/refs", "pulls"])

    def test_authority_and_base_rechecked_before_draft(self):
        self.api.lose = "git/refs"
        self.assertEqual(self.publish()["reason"], "branch_only")
        self.api.writes.clear()
        approvals = iter([True, False])
        self.assertEqual(self.publish(authorize=lambda *_: next(approvals))["reason"], "denied")
        self.api.refs["main"] = "e"*40
        self.assertEqual(self.publish()["reason"], "stale_base")
        self.assertEqual(self.api.writes, [])

    def test_lost_response_requires_same_draft_and_revisions(self):
        for changed in ("draft", "head", "base"):
            with self.subTest(changed=changed):
                api = GitHub(self.bundle)
                api.lose = "pulls"

                def request(method, path, body, timeout):
                    try:
                        return api(method, path, body, timeout)
                    except TimeoutError:
                        pr, = api.pulls
                        if changed == "draft":
                            pr["draft"] = False
                        else:
                            pr[changed]["sha"] = "f"*40
                        raise

                result = self.publish(request=request)
                self.assertEqual(result["reason"], "pr_conflict")
                self.assertEqual(result["pr"], 42)
                self.assertEqual(api.writes.count("pulls"), 1)

    def test_unconfirmed_write_stops(self):
        self.api.lose = "pulls"
        self.api.fail_reconciliation = True
        self.assertEqual(self.publish()["reason"], "unknown")
        self.assertEqual(self.api.writes.count("pulls"), 1)
        self.api.unreadable = False
        self.assertEqual(self.publish()["pr"], 42)
        self.assertEqual(len(self.api.pulls), 1)

    def test_timeout_after_write_is_not_reported_as_unpublished(self):
        for path, unreadable, expected in [
                ("git/refs", True, "unknown"), ("pulls", True, "unknown"),
                ("git/refs", False, "timeout"), ("pulls", False, "draft_found")]:
            with self.subTest(path=path, unreadable=unreadable):
                api = GitHub(self.bundle)
                clock = [100]

                def request(method, url, body, timeout):
                    if unreadable and path in api.writes:
                        raise TimeoutError("sensitive")
                    response = api(method, url, body, timeout)
                    if method == "POST" and url.endswith("/" + path):
                        clock[0] = 111  # The write succeeded, but the attempt expired.
                    return response

                with patch.object(publication.time, "monotonic", lambda: clock[0]):
                    result = self.publish(request=request, deadline=110)
                self.assertEqual(result["reason"], expected)
                if not unreadable:
                    self.assertEqual(result["branch"], "ci-repair/" + self.key)
                    self.assertEqual(result.get("pr"), 42 if path == "pulls" else None)
                self.assertEqual(api.writes.count(path), 1)
                self.assertEqual(len(api.pulls), int(path == "pulls"))

    def test_foreign_branch_or_pull(self):
        branch = "ci-repair/" + self.key
        self.api.refs[branch] = "b"*40
        for parent, tree in [("f"*40, self.bundle["record"]["tree"]), (self.case["sha"], "f"*40)]:
            self.api.commits["b"*40] = dict(parents=[dict(sha=parent)], tree=dict(sha=tree))
            self.assertEqual(self.publish()["reason"], "branch_conflict")
        self.api.pulls.append(dict(number=4, body="other", base=dict(ref="main"),
                                   head=dict(ref=branch, repo=dict(full_name=REPO))))
        self.assertEqual(self.publish()["reason"], "pr_conflict")
        self.assertEqual(self.api.writes, [])
