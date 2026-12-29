import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from ci_failures import classify
import ci_repair as repair


SOURCE = """def difference(a, b):
    return a + b
"""
TESTS = """import unittest
from arithmetic import difference

class Checks(unittest.TestCase):
    def test_difference(self):
        self.assertEqual(difference(7, 2), 5)

class Regression(unittest.TestCase):
    def test_zero(self):
        self.assertEqual(difference(7, 0), 7)
"""


class RepairFixture(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.repo = self.root / "repo"
        self.repo.mkdir()
        self.git("init", "-q")
        (self.repo / "arithmetic.py").write_text(SOURCE)
        (self.repo / "test_math.py").write_text(TESTS)
        self.git("add", ".")
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org",
                 "commit", "-qm", "baseline")
        sha = self.git("rev-parse", "HEAD")
        (self.repo / "arithmetic.py").write_text("dirty")
        self.before = self.git("diff")
        self.rows = [dict(sha=sha, environment_id=1, test_id=2, outcome="fail",
                          run_id=1, job_id=i, attempt=i) for i in (1, 2)]
        self.case = dict(sha=sha, environment_id=1, test_id=2,
                         target="test_math.Checks.test_difference",
                         regression="test_math.Regression.test_zero",
                         path="arithmetic.py", expression="a + b", timeout=5)
        self.conditions = dict(source_sha=sha, max_run_micros=100,
                               acceptance_hash="sha256:" + "a"*64,
                               input_hash="sha256:" + "b"*64,
                               environment_hash="sha256:" + "c"*64)
        self.case["conditions"] = self.conditions.copy()
        labels = ("baseline", "candidate")
        samples = [dict(selection=dict(group=g, run_id=g), observed=self.conditions)
                   for g in labels]
        self.economics = dict(comparable=True, pairs=[dict(comparable=True, samples=samples)],
                              groups=[dict(group=g, run_count=1, incomplete_cost_run_count=0,
                                           accepted_run_count=int(g == "candidate"), total_cost_micros=c) for g, c in zip(labels, (30, 70))])
        self.proposal = {"arithmetic.py": "a - b"}

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, text=True).strip()

    def replay(self):
        with patch.object(tempfile, "tempdir", str(self.root)):
            result = repair.replay(self.repo, classify(self.rows), self.case,
                                   self.economics, self.proposal)
        self.assertEqual(list(self.root.iterdir()), [self.repo])
        self.assertEqual(self.git("diff"), self.before)
        self.assertEqual(self.git("status", "--porcelain"), "M arithmetic.py")
        return result


class RepairTest(RepairFixture):
    def test_verified_patch(self):
        record = self.replay()
        self.assertEqual(record["tests"], ["fail", "pass", "pass"])
        self.assertEqual(record["cost_micros"], 100)
        self.assertEqual(record["sha"], self.case["sha"])
        self.assertIn("+    return a - b", record["patch"])
        self.assertTrue(repair.publishable(record, self.case, record["patch"]))
        self.assertFalse(repair.publishable(record, self.case, record["patch"] + "extra"))
        self.case["timeout"] += 1
        self.assertFalse(repair.publishable(record, self.case, record["patch"]))

    def stopped(self, reason, tests):
        record = self.replay()
        self.assertEqual(record["reason"], reason)
        self.assertEqual(record["tests"], tests)
        self.assertNotIn("patch", record)
        self.assertFalse(repair.publishable(record, self.case, ""))

    def test_insufficient_or_unmatched_evidence(self):
        with patch.object(repair, "candidate") as generate:
            self.rows.pop()
            self.stopped("insufficient_evidence", [])
            self.rows.append(dict(self.rows[0], job_id=2))
            self.conditions["acceptance_hash"] = "sha256:" + "d"*64
            self.stopped("insufficient_evidence", [])
            self.conditions.update(self.case["conditions"])
            self.economics["groups"][0]["total_cost_micros"] = None
            self.stopped("insufficient_evidence", [])
            generate.assert_not_called()

    def test_budget_counts_both_settlements(self):
        self.economics["groups"][0]["total_cost_micros"] += 1
        self.stopped("budget_exhausted", [])

    def test_not_reproduced(self):
        self.case["target"], self.case["regression"] = self.case["regression"], self.case["target"]
        with patch.object(repair, "candidate") as generate:
            self.stopped("not_reproduced", ["pass"])
            generate.assert_not_called()

    def test_proposal_cannot_modify_acceptance(self):
        for path, edit in [("test_math.py", "@unittest.skip('skip')"),
                           ("test_math.py", "self.assertTrue(True)"),
                           ("timeout", 100), ("../outside.py", "a - b")]:
            with self.subTest(edit=edit):
                self.proposal = {"arithmetic.py": "a - b", path: edit}
                self.stopped("out_of_scope", ["fail"])
        self.proposal = {"arithmetic.py": "exit(0)"}
        self.stopped("out_of_scope", ["fail"])

    def test_verification_failure(self):
        self.proposal = {"arithmetic.py": "a * b"}
        self.stopped("verification_failed", ["fail", "fail"])
        self.proposal = {"arithmetic.py": "a - 2"}
        self.stopped("verification_failed", ["fail", "pass", "fail"])

    def test_timeout_after_reproduction(self):
        with patch.object(repair, "run_test", side_effect=["fail", subprocess.TimeoutExpired("test", 5)]):
            self.stopped("timeout", ["fail"])

    def test_skipped_regression(self):
        (self.repo / "test_math.py").write_text(TESTS.replace(
            "    def test_zero", "    @unittest.skip('disabled')\n    def test_zero"))
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org",
                 "commit", "-qm", "disabled", "test_math.py")
        sha = self.git("rev-parse", "HEAD")
        self.case["sha"] = self.conditions["source_sha"] = self.case["conditions"]["source_sha"] = sha
        for row in self.rows:
            row["sha"] = sha
        self.stopped("verification_failed", ["fail", "pass", "error"])

    def test_regression_cannot_alias_target(self):
        self.case["regression"] = "test_math.Checks"
        self.stopped("verification_failed", ["fail", "pass", "error"])

    def test_complete_settlement_without_acceptance(self):
        self.economics["groups"][1]["accepted_run_count"] = 0
        self.stopped("insufficient_evidence", [])
