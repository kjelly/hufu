import json
from pathlib import Path
import subprocess
import sys
import unittest


SCRIPT = Path(__file__).with_name("ci_failures.py")
FAIL = dict(run_id=10, job_id=20, attempt=1, sha="a" * 40,
            environment_id=3, test_id=4, outcome="fail")
PASS = dict(FAIL, job_id=21, attempt=2, outcome="pass")


def replay(rows):
    return subprocess.run(
        [sys.executable, "-I", "-B", str(SCRIPT)], input=json.dumps(rows),
        text=True, capture_output=True, env={}, check=True,
    ).stdout


class FailureReportTest(unittest.TestCase):
    def test_comparable_attempts(self):
        raw = replay([FAIL, PASS, FAIL])
        self.assertEqual(raw, replay([PASS, FAIL]))
        report, = json.loads(raw)
        self.assertEqual(report["classification"], "flaky")
        self.assertEqual(report["reason"], "pass_and_fail")
        self.assertEqual(report["missing"], [])
        self.assertEqual(report["observations"], [
            dict(run_id=10, job_id=20, attempt=1, outcome="fail"),
            dict(run_id=10, job_id=21, attempt=2, outcome="pass"),
        ])

    def test_scope_boundaries(self):
        for change in (dict(sha="b" * 40), dict(environment_id=5), dict(test_id=5)):
            with self.subTest(change=change):
                report, = json.loads(replay([FAIL, dict(PASS, **change)]))
                self.assertEqual(report["classification"], "insufficient_evidence")
                self.assertEqual(report["missing"], ["another_job"])

    def test_distinct_failures(self):
        second = dict(PASS, outcome="fail")
        report, = json.loads(replay([FAIL, second, second]))
        self.assertEqual(report["classification"], "consistent_failure")
        self.assertEqual(len(report["observations"]), 2)
        duplicate, = json.loads(replay([FAIL, FAIL]))
        self.assertEqual(duplicate["classification"], "insufficient_evidence")
        conflict, = json.loads(replay([FAIL, dict(FAIL, outcome="pass")]))
        self.assertEqual(conflict["missing"], ["consistent_job_outcome"])

    def test_job_timeout_cannot_supply_a_test_failure(self):
        timeout = dict(FAIL, outcome="infra_timeout", test_id=None)
        report, = json.loads(replay([timeout, timeout, PASS]))
        self.assertEqual(report["classification"], "infrastructure_timeout")
        self.assertEqual(report["missing"], [])
        self.assertEqual(len(report["observations"]), 1)
        incomplete, = json.loads(replay([dict(timeout, job_id=None)]))
        self.assertEqual(incomplete["classification"], "insufficient_evidence")
        self.assertEqual(incomplete["missing"], ["job_id"])
        unknown, = json.loads(replay([dict(timeout, outcome="unknown", log="timeout")]))
        self.assertEqual(unknown["classification"], "insufficient_evidence")
        self.assertEqual(unknown["missing"], ["test_id", "outcome"])

    def test_missing_fields_and_private_data(self):
        private = "private-marker"
        for key in FAIL:
            with self.subTest(key=key):
                raw = replay([dict(FAIL, log=private, token=private, **{key: private}), PASS])
                self.assertNotIn(private, raw)
                report, = json.loads(raw)
                self.assertEqual(report["classification"], "insufficient_evidence")
                self.assertEqual(report["missing"], [key])

    def test_no_anomalies(self):
        self.assertEqual(json.loads(replay([])), [])
        self.assertEqual(json.loads(replay([PASS, PASS])), [])
