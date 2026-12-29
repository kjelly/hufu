"""Exercise the local gates with real Go selection and injected failures."""

import json
import os
import shlex
from pathlib import Path
import subprocess
import tempfile
import tomllib
import unittest

ROOT = Path(__file__).resolve().parents[1]


class CombinedTests(unittest.TestCase):
    def test_union_and_failures(self):
        tasks = tomllib.loads((ROOT / ".mise.toml").read_text())["tasks"]
        with tempfile.TemporaryDirectory() as work:
            repo = Path(work).resolve() / "repo"
            repo.mkdir()
            # go list keeps a symlinked working directory in its output.
            root = repo.with_name("link")
            root.symlink_to(repo)
            (root / "go.mod").write_text("module github.com/kjelly/hufu\n\ngo 1.24\n")
            (root / ".mise.toml").write_bytes((ROOT / ".mise.toml").read_bytes())
            packages = {token for line in tasks["test-contracts"]["run"]
                        for token in shlex.split(line) if token.startswith("./")}
            packages.update(token.removesuffix("/...") for line in tasks["test"]["run"].splitlines()
                            if line.startswith("go test ") for token in shlex.split(line)
                            if token.startswith("./"))
            for pkg in packages | {"internal/team/child",
                                   ".agent-teams/hufu-code-review/reviewgate/child"}:
                path = root / pkg
                path.mkdir(parents=True, exist_ok=True)
                (path / "sample_test.go").write_text('''package sample
import ("testing"; "os"; "fmt")
func TestOther(t *testing.T) { t.Log(os.Getenv("FAIL")) }
func Example() { fmt.Println("ok")
 // Output: ok
}
func FuzzSample(f *testing.F) { f.Add("seed"); f.Fuzz(func(t *testing.T, s string){}) }
''' + ('''
func TestHufuPRReviewsBoundedPartsForEveryModel(t *testing.T) {}
func TestHufuPRIntegrator(t *testing.T) {}
func TestHufuPRReviewer(t *testing.T) {}
func TestHufuPRVerifier(t *testing.T) {}
func TestHufuPRContract(t *testing.T) { if os.Getenv("FAIL")=="contract" { t.Fail() } }
func TestAlpha(t *testing.T) {}
func TestZulu(t *testing.T) {}
func TestRemaining(t *testing.T) { if os.Getenv("FAIL")=="full" { t.Fail() } }
''' if path == root / "internal/team" else "")
                    + ("\nfunc TestResumeAcceptanceRetry(t *testing.T) {}\n"
                       if path == root / "cmd/hufu" else ""))

            def run(command, failure=""):
                result = subprocess.run(command, cwd=root, capture_output=True, text=True,
                                        env=dict(os.environ, FAIL=failure, GOWORK="off", PWD=str(root)))
                self.assertEqual(result.returncode, int(bool(failure)), result.stderr + result.stdout[:900])
                events = [json.loads(line) for line in result.stdout.splitlines()]
                if failure:
                    self.assertIn("test-contracts " + ("FAIL" if failure == "contract" else "PASS"),
                                  result.stderr)
                    self.assertIn("test (full suite) FAIL", result.stderr)
                    self.assertIn("TestHufuPRContract" if failure == "contract" else "TestRemaining",
                                  [e.get("Test") for e in events if e["Action"] == "fail"])
                return [(e["Package"], e["Test"]) for e in events if e["Action"] == "run"]

            full = run(["bash", "-c", tasks["test"]["run"], "test", "-json", "-count=1"])
            contracts = [case for line in tasks["test-contracts"]["run"]
                         for case in run([*shlex.split(line), "-json"])]
            self.assertTrue(set(contracts) < set(full))
            self.assertTrue(any("/.agent-teams/" in pkg for pkg, _ in contracts))
            self.assertIn(("github.com/kjelly/hufu/internal/team", "TestHufuPRReviewsBoundedPartsForEveryModel"),
                          contracts)
            for suffix in ("Contract", "Integrator", "Reviewer", "Verifier"):
                self.assertEqual([name for _, name in contracts].count("TestHufuPR" + suffix), 1)
            self.assertIn("FuzzSample/seed#0", [name for _, name in full])
            self.assertIn("Example", [name for _, name in full])
            command = ["python3", str(ROOT / "scripts/combined_tests.py"), "-json"]
            self.assertCountEqual(run(command), full)
            for failure in ("contract", "full"):
                with self.subTest(failure=failure):
                    run(command, failure)
