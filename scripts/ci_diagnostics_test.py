from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
import json
from pathlib import Path
import unittest
from unittest.mock import patch
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlsplit

import ci_diagnostics as ci


NOW = datetime(2026, 1, 8, tzinfo=timezone.utc)
RUN = dict(id=1, head_repository=dict(full_name="owner/repo"), head_branch="main", head_sha="a"*40, conclusion="success", run_attempt=2)
JOB = dict(id=10, run_id=1, run_attempt=1, name="test (team-0)", conclusion="failure",
           labels=["ubuntu-latest"])
PASS = dict(JOB, id=11, run_attempt=2, conclusion="success")


def log(action, message="private-marker: wrong result 12", test="TestExample"):
    base = dict(Package="example/pkg", Test=test)
    return b"".join(b"2026-01-01T00:00:00Z " + json.dumps(event).encode() + b"\n"
                    for event in [dict(base, Action="output", Output=message),
                                  dict(base, Action=action)])


class Response:
    def __init__(self, data):
        self.data = data if isinstance(data, bytes) else json.dumps(data).encode()

    def __enter__(self):
        return self

    def __exit__(self, *args):
        pass

    def read(self, limit):
        return self.data[:limit]


class DiagnosticsTest(unittest.TestCase):
    def setUp(self):
        self.runs = [RUN]
        self.jobs = {1: [JOB, PASS]}
        self.logs = {10: log("fail"), 11: log("pass")}
        self.requests = []

    def api(self, request, timeout):
        self.assertEqual(request.get_method(), "GET")
        self.assertLessEqual(timeout, 15)
        self.requests.append(request)
        url = urlsplit(request.full_url)
        query = parse_qs(url.query)
        if url.path.endswith("/ci.yml/runs"):
            self.assertEqual(query["created"], ["2026-01-01T00:00:00Z..2026-01-08T00:00:00Z"])
            return Response(dict(total_count=len(self.runs), workflow_runs=self.runs))
        key = int(url.path.split("/")[-2])
        if url.path.endswith("/jobs"):
            self.assertEqual(query["filter"], ["all"])
            return Response(dict(total_count=len(self.jobs[key]), jobs=self.jobs[key]))
        self.assertTrue(url.path.endswith("/logs"))
        data = self.logs[key]
        if isinstance(data, Exception):
            raise data
        return Response(data)

    def replay(self, repo="owner/repo"):
        return ci.diagnose(repo, NOW, self.api)

    def test_concurrent_replay(self):
        with ThreadPoolExecutor(2) as pool:
            first, second = pool.map(self.replay, ["owner/repo"]*2)
        self.assertEqual(first, second)
        self.assertTrue(first["complete"])
        item, = first["items"]
        report, = item["reports"]
        self.assertEqual(report["classification"], "flaky")
        self.assertEqual(len(report["observations"]), 2)
        self.assertNotIn("private-marker", json.dumps(first))

    def test_keys_and_grouping(self):
        original = self.replay()["items"][0]["key"]
        self.assertNotEqual(original, self.replay("another/repo")["items"][0]["key"])
        self.runs.append(dict(RUN, id=2, head_sha="b"*40, run_attempt=1, conclusion="failure"))
        self.jobs[2] = [dict(JOB, run_id=2, id=12)]
        self.logs[12] = log("fail", "private-marker: wrong result 12")
        item, = self.replay()["items"]
        self.assertEqual(item["key"], original)
        self.assertEqual(ci.digest("owner/repo", "owner/repo", "main", item["reports"][0]["test_id"], item["signature"]), original)
        self.assertEqual(len(item["reports"]), 2)
        for branch, evidence in (("other", log("fail")), ("main", log("fail", "panic")),
                                 ("main", log("fail", test="TestOther"))):
            self.runs[1]["head_branch"] = branch
            self.logs[12] = evidence
            keys = {i["key"] for i in self.replay()["items"]}
            self.assertIn(original, keys)
            self.assertEqual(len(keys), 2)

    @patch.object(ci, "PAGE_SIZE", 2)
    def test_page_overlap(self):
        expected = self.replay()
        self.runs.extend([dict(RUN, id=i, run_attempt=1) for i in (2, 3)])

        def overlap(request, timeout):
            response = self.api(request, timeout)
            if "/ci.yml/runs?" in request.full_url:
                page = int(parse_qs(urlsplit(request.full_url).query)["page"][0])
                rows = self.runs[:2] if page == 1 else [RUN, self.runs[2]]
                return Response(dict(total_count=3, workflow_runs=rows))
            return response

        self.assertEqual(ci.diagnose("owner/repo", NOW, overlap), expected)

    def test_no_anomalies(self):
        self.runs = [dict(RUN, run_attempt=1)]
        report = self.replay()
        self.assertTrue(report["complete"])
        self.assertEqual(report["items"], [])
        self.assertEqual(len(self.requests), 1)

    def test_incomplete(self):
        for failure in (TimeoutError(), HTTPError("", 429, "private-marker", {}, None),
                        b"", b"timestamp {broken"):
            with self.subTest(failure=failure):
                self.logs[10] = failure
                report = self.replay()
                self.assertFalse(report["complete"])
                self.assertNotIn("private-marker", json.dumps(report))
        self.jobs[1] = []
        self.assertFalse(self.replay()["complete"])

    def test_page_budget(self):
        with patch.object(ci, "PAGE_SIZE", 1), patch.object(ci, "MAX_PAGES", 1):
            def truncated(request, timeout):
                self.api(request, timeout)
                return Response(dict(total_count=2, workflow_runs=[dict(RUN, run_attempt=1)]))
            result = ci.diagnose("owner/repo", NOW, truncated)
            self.assertFalse(result["complete"])
            self.assertEqual(len(self.requests), 1)

    def test_workflow(self):
        path = Path(__file__).resolve().parents[1] / ".github/workflows/ci-diagnostics.yml"
        workflow = path.read_text()
        self.assertIn("on:\n  schedule:\n    - cron: '17 5 * * 1'\n  workflow_dispatch:\n\npermissions:", workflow)
        self.assertIn("permissions:\n  contents: read\n  actions: read\n\nconcurrency:", workflow)
        self.assertEqual(workflow.count("permissions:"), 1)
        self.assertIn("persist-credentials: false", workflow)
        self.assertIn("group: ci-diagnostics", workflow)
        self.assertIn("timeout-minutes: 8", workflow)
        self.assertIn("scripts/ci_diagnostics.py > ci-diagnostics.json", workflow)
        self.assertLess(workflow.index("actions/upload-artifact@"), workflow.index("jq -e"))

    def test_normalized_output(self):
        self.logs[10] = log("fail", "panic at 0xabcdef after 1.2s")
        first = self.replay()
        self.logs[10] = log("fail", "panic  at 0x1234 after 3s")
        self.assertEqual(self.replay(), first)
        self.logs[11] = b""
        self.assertFalse(self.replay()["complete"])

    def test_explicit_timeout(self):
        self.runs = [dict(RUN, run_attempt=1, conclusion="failure")]
        self.jobs[1] = [dict(JOB, conclusion="timed_out")]
        item, = self.replay()["items"]
        self.assertEqual(item["reports"][0]["classification"], "infrastructure_timeout")

    def test_banner_only_failures_cannot_establish_a_shared_fault(self):
        self.runs = [dict(RUN, conclusion="failure")]
        self.jobs[1] = [JOB, dict(PASS, conclusion="failure")]
        self.logs = {job: log("fail", "--- FAIL: TestExample (0.00s)") for job in (10, 11)}
        report = self.replay()
        self.assertFalse(report["complete"])
        self.assertEqual(len(report["items"]), 2)
        for item in report["items"]:
            self.assertEqual(item["reports"][0]["classification"], "insufficient_evidence")

    def test_package_failure_beside_a_failed_test(self):
        def events(*rows):
            return b"".join(b"2026-01-01T00:00:00Z " + json.dumps(row).encode() + b"\n"
                            for row in rows)

        explained = dict(Action="fail", Package="example/pkg")
        hang = dict(Action="run", Package="example/pkg", Test="TestHang")
        for scenario, rows, complete in (
                ("explained by the failed test", [explained], True),
                ("other tests finished", [hang, dict(hang, Action="skip"), explained], True),
                ("build failure", [explained, dict(Action="build-fail", ImportPath="example/broken"),
                                   dict(Action="fail", Package="example/broken")], False),
                ("unfinished test", [hang, explained], False)):
            with self.subTest(scenario):
                self.logs[10] = log("fail") + events(*rows)
                report = self.replay()
                self.assertEqual(report["complete"], complete)
                found = sorted(r["classification"] for i in report["items"] for r in i["reports"])
                self.assertEqual(found, ["flaky"] if complete else ["flaky", "insufficient_evidence"])

    def test_unparseable_job_does_not_stop_collection(self):
        expected, = self.replay()["items"]
        self.runs = [dict(RUN, id=2), RUN]
        self.jobs[2] = [dict(JOB, id=20, run_id=2, name="checks"),
                        dict(PASS, id=21, run_id=2, name="checks")]
        # The checks job prints indented eval reports.
        self.logs[20] = self.logs[21] = b'timestamp {\ntimestamp   "suite": "x"\ntimestamp }\n'
        report = self.replay()
        self.assertEqual(report["errors"], ["missing_evidence"])
        self.assertIn(expected, report["items"])
        self.assertEqual(len(report["items"]), 2)

    def test_cancelled_job_is_not_dropped(self):
        # GitHub concludes a job that exceeds timeout-minutes as cancelled.
        expected, = self.replay()["items"]
        cancelled = dict(JOB, id=20, name="test (team-1)", conclusion="cancelled")
        for retry in ("success", "cancelled"):
            with self.subTest(retry=retry):
                self.jobs[1] = [JOB, PASS, cancelled,
                                dict(cancelled, id=21, run_attempt=2, conclusion=retry)]
                self.logs[21] = log("pass")
                report = self.replay()
                self.assertEqual(report["errors"], ["missing_evidence"])
                self.assertIn(expected, report["items"])
                self.assertEqual(len(report["items"]), 2)

    def test_fork_branches_stay_separate(self):
        self.runs.append(dict(RUN, id=2, head_sha="b"*40))
        self.jobs[2] = [dict(JOB, run_id=2), dict(PASS, run_id=2)]
        self.assertEqual(len(self.replay()["items"]), 1)
        for fork in (dict(full_name="fork/repo"), None):
            with self.subTest(fork=fork):
                self.runs[1]["head_repository"] = fork
                self.assertEqual(len(self.replay()["items"]), 2)
