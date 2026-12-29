import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("model_reassessment.py").resolve()
FIXTURE = SCRIPT.parents[1] / "internal/evalharness/testdata/compare/valid.json"


class ReassessmentTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.plan = self.root / "plan.json"
        data = json.loads(FIXTURE.read_text())
        data["model_evaluation"] = dict(min_samples=1, min_pass_rate=1, max_p95_ms=1000,
                                        budget_micros=1000, min_savings_micros=1)
        for run in data["cases"][0]["repetitions"][0]["runs"]:
            run["workspace"] = str(self.root / run["workspace"])
        self.plan.write_text(json.dumps(data))
        self.digest = hashlib.sha256(self.plan.read_bytes()).hexdigest()
        self.env = {"PATH": str(self.root) + os.pathsep + os.environ["PATH"]}
        self.executable("hufu", """
import json, sys
assert sys.argv[1:3] == ['eval', 'compare']
m = json.load(open(sys.argv[3]))
runs = m['cases'][0]['repetitions'][0]['runs']
assert all(r['workspace'].startswith('/') for r in runs)
print(json.dumps(dict(comparable=True, model_evaluation=dict(
    thresholds=m['model_evaluation'], recommend_candidate=True,
    models=[dict(execution_target='local/example')]), pairs=runs)))
""")
        self.executable("collect", """
import json, sys
with open('calls', 'a') as f:
    f.write(sys.argv[1] + '\\n')
print(json.dumps([dict(workspace='/recordings', branch_id='main', run_id=i)
                  for i in ('fresh-a', 'fresh-b')]))
""")

    def executable(self, name, body):
        path = self.root / name
        path.write_text("#!" + sys.executable + "\n" + body)
        path.chmod(0o700)

    def invoke(self, name, *args, **settings):
        out = self.root / name
        result = subprocess.run([sys.executable, SCRIPT, self.plan, out, *args],
                                env=self.env | settings, cwd=self.root, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads((out / "summary.json").read_text())

    def test_manual_cron_and_replay(self):
        original = self.plan.read_bytes()
        self.assertEqual(self.invoke("manual", REASSESS_APPROVED_SHA256=self.digest,
                                     REASSESS_BUDGET_MICROS="1000")["collection"], "offline")
        self.invoke("monthly")
        self.assertFalse((self.root / "calls").exists())
        self.assertEqual(original, self.plan.read_bytes())
        self.plan = self.root / "manual/manifest.json"
        self.invoke("replay")
        for name in ("manifest.json", "report.json"):
            copies = [(self.root / run / name).read_bytes() for run in ("manual", "monthly", "replay")]
            self.assertEqual(len(set(copies)), 1)

    def test_live_reserves_both_runs_before_launch(self):
        auth = dict(REASSESS_APPROVED_SHA256=self.digest)
        for name, settings, reason in [
            ("unauthorized", dict(REASSESS_BUDGET_MICROS="1000"), "unauthorized"),
            ("missing", auth, "missing_budget"),
            ("zero", dict(auth, REASSESS_BUDGET_MICROS="0"), "missing_budget"),
            ("short", dict(auth, REASSESS_BUDGET_MICROS="999"), "budget_exhausted"),
        ]:
            with self.subTest(name=name):
                summary = self.invoke(name, "--live", "collect", **settings)
                self.assertEqual(summary["collection"], reason)
                self.assertFalse((self.root / "calls").exists())
        summary = self.invoke("exact", "--live", "collect", **auth, REASSESS_BUDGET_MICROS="1000")
        self.assertEqual(summary["collection"], "collected")
        self.assertEqual((self.root / "calls").read_text(), "1000\n")
        report = json.loads((self.root / "exact/report.json").read_text())
        self.assertEqual([r["run_id"] for r in report["pairs"]], ["fresh-a", "fresh-b"])
        self.plan = self.root / "exact/manifest.json"
        self.invoke("offline")
        self.assertEqual(report, json.loads((self.root / "offline/report.json").read_text()))
        self.assertEqual((self.root / "calls").read_text(), "1000\n")

    def test_threshold_budget_and_failed_collection(self):
        data = json.loads(self.plan.read_text())
        data["model_evaluation"]["budget_micros"] = 999
        self.plan.write_text(json.dumps(data))
        settings = dict(REASSESS_APPROVED_SHA256=hashlib.sha256(self.plan.read_bytes()).hexdigest(),
                        REASSESS_BUDGET_MICROS="2000")
        summary = self.invoke("limited", "--live", "collect", **settings)
        self.assertEqual(summary["collection"], "budget_exhausted")
        self.assertFalse((self.root / "calls").exists())

        data["model_evaluation"]["budget_micros"] = 1000
        self.plan.write_text(json.dumps(data))
        settings["REASSESS_APPROVED_SHA256"] = hashlib.sha256(self.plan.read_bytes()).hexdigest()
        self.executable("collect", """
with open('calls', 'a') as f:
    f.write('attempt')
raise SystemExit(1)
""")
        out = self.root / "failed"
        proc = subprocess.run([sys.executable, SCRIPT, self.plan, out, "--live", "collect"],
                              cwd=self.root, env=self.env | settings, capture_output=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual((self.root / "calls").read_text(), "attempt")
        self.assertEqual(json.loads((out / "summary.json").read_text())["reserved_micros"], 1000)
        self.assertFalse((out / "report.json").exists())

    def test_failed_import_keeps_primary_summary(self):
        settings = dict(REASSESS_APPROVED_SHA256=self.digest, REASSESS_BUDGET_MICROS="1000",
                        REASSESS_FIX_VERIFIED="yes", REASSESS_REGRESSION_PASSED_SHA256=self.digest)
        for collection, args in [("offline", []), ("collected", ["--live", "collect"])]:
            with self.subTest(collection=collection):
                out = self.root / collection
                proc = subprocess.run([sys.executable, SCRIPT, self.plan, out, *args, "--import-samples", "absent.json"],
                                      cwd=self.root, env=self.env | settings, capture_output=True)
                self.assertNotEqual(proc.returncode, 0)
                self.assertTrue((out / "report.json").exists())
                self.assertEqual(json.loads((out / "summary.json").read_text())["collection"], collection)

    def test_approval_cannot_follow_relative_workspaces(self):
        relative = self.plan.read_text().replace(str(self.root) + "/", "")
        digest = hashlib.sha256(relative.encode()).hexdigest()
        for name in ("original", "relocated"):
            folder = self.root / name
            folder.mkdir()
            self.plan = folder / "plan.json"
            self.plan.write_text(relative)
            result = self.invoke(name + "-out", "--live", "collect", "--import-samples", self.plan,
                                 REASSESS_APPROVED_SHA256=digest, REASSESS_BUDGET_MICROS="1000",
                                 REASSESS_FIX_VERIFIED="yes", REASSESS_REGRESSION_PASSED_SHA256=digest)
            self.assertEqual(result["collection"], "unresolved_workspace")
            self.assertEqual(result["import"], "unresolved_workspace")
            self.assertFalse((self.root / "calls").exists())
            self.assertFalse((self.root / (name + "-out") / "import").exists())

    def test_stability_export_requires_fix_and_regression(self):
        export = self.root / "samples.json"
        export.write_text(self.plan.read_text().replace("verify-output", "sample-01"))
        passed = dict(REASSESS_REGRESSION_PASSED_SHA256=hashlib.sha256(export.read_bytes()).hexdigest())
        fixed = dict(REASSESS_FIX_VERIFIED="yes")
        for name, settings in [("fix_unverified", passed), ("missing_regression", fixed),
                               ("unapproved_export", dict(fixed, REASSESS_REGRESSION_PASSED_SHA256=self.digest)),
                               ("imported", fixed | passed)]:
            with self.subTest(name=name):
                summary = self.invoke(name, "--import-samples", export, **settings)
                self.assertEqual(summary["import"], name)
                self.assertTrue((self.root / name / "report.json").exists())
                self.assertEqual((self.root / name / "import").exists(), name == "imported")
        self.assertIn("sample-01", (self.root / "imported/import/manifest.json").read_text())
        self.assertTrue((self.root / "imported/import/report.json").exists())
