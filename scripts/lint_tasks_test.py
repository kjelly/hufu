import os
import select
import shlex
import subprocess
import sys
import tempfile
import time
import tomllib
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent


class LintTasksTest(unittest.TestCase):
    def test_full_lint_runs_one_scope_per_task_with_memory_controls(self):
        config = tomllib.loads((ROOT / ".mise.toml").read_text())
        tasks = config["tasks"]
        expected_scopes = {
            "lint-core": ["./..."],
            "lint-hufu-code-review": [
                "./.agent-teams/hufu-code-review/reviewprep/...",
                "./.agent-teams/hufu-code-review/reviewgate/...",
                "./.agent-teams/hufu-code-review/reports/review-scope",
            ],
            "lint-hufu-pr": ["./.agent-teams/hufu-pr/evidence"],
            "lint-hufu-dev": [
                "./.agent-teams/hufu-dev/review-repair",
                "./.agent-teams/hufu-dev/diagnostic-pilot/...",
            ],
            "lint-web-research": ["./.agent-teams/web-research/tests"],
            "lint-taiex-forecast": ["./.agent-teams/taiex-forecast/tests"],
        }
        with tempfile.TemporaryDirectory() as temp:
            mise = Path(temp) / "mise"
            mise.write_text('#!/bin/sh\nprintf "%s\\n" "$@"\n[ "$2" != "$LINT_TEST_FAIL_SCOPE" ]\n')
            mise.chmod(0o755)
            command = ["sh", "-c", tasks["lint"]["run"].rstrip() + ' "$@"', "lint", "--timeout", "10m"]
            env = {**os.environ, "PATH": f"{temp}{os.pathsep}{os.environ['PATH']}"}
            successful = subprocess.run(command, env={**env, "LINT_TEST_FAIL_SCOPE": ""},
                                        check=True, capture_output=True, text=True)
            self.assertEqual(successful.stdout.splitlines(), [
                arg for name in expected_scopes for arg in ("run", name, "--", "--timeout", "10m")
            ])
            failed = subprocess.run(command, env={**env, "LINT_TEST_FAIL_SCOPE": "lint-core"},
                                    check=False, capture_output=True, text=True)
            self.assertEqual(failed.returncode, 1)
            self.assertEqual(failed.stdout.splitlines(), ["run", "lint-core", "--", "--timeout", "10m"])
        for name, paths in expected_scopes.items():
            with self.subTest(name=name):
                command = tasks[name]["run"].replace("{{vars.lint_command}}", config["vars"]["lint_command"])
                self.assertEqual(shlex.split(command), [
                    "env", "GOMEMLIMIT=2GiB", "GOGC=50", "python3", "scripts/run-golangci-lint.py",
                    "--concurrency=2", "--allow-serial-runners", *paths,
                ])

    def test_linked_worktrees_with_separate_tempdirs_serialize_until_exit(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repo = root / "repo"
            worktree = root / "worktree"
            first_tmp = root / "first-tmp"
            second_tmp = root / "second-tmp"
            for path in (repo, first_tmp, second_tmp):
                path.mkdir()
            for args in (
                ["init", "--quiet"],
                ["-c", "user.name=Lint Test", "-c", "user.email=lint@example.com",
                 "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "Fixture"],
                ["worktree", "add", "--quiet", "--detach", str(worktree)],
            ):
                subprocess.run(["git", *args], cwd=repo, check=True, capture_output=True)

            linter = root / "golangci-lint"
            linter.write_text('''#!/bin/sh
printf '%s\\n' "$@" > "$TMPDIR/started"
if [ "$LINT_TEST_HOLD" = yes ]; then exec sleep 60; fi
exit 7
''')
            linter.chmod(0o755)
            env = {**os.environ, "PATH": f"{root}{os.pathsep}{os.environ['PATH']}"}
            command = [sys.executable, str(ROOT / "scripts/run-golangci-lint.py"), "./..."]

            with subprocess.Popen(command, cwd=repo,
                                  env={**env, "TMPDIR": str(first_tmp), "LINT_TEST_HOLD": "yes"}) as first:
                try:
                    deadline = time.monotonic() + 5
                    while not (first_tmp / "started").exists() and time.monotonic() < deadline:
                        time.sleep(0.01)
                    self.assertTrue((first_tmp / "started").exists())
                    with subprocess.Popen(command, cwd=worktree, stderr=subprocess.PIPE,
                                          env={**env, "TMPDIR": str(second_tmp), "LINT_TEST_HOLD": "no"}) as second:
                        try:
                            readable, _, _ = select.select([second.stderr], [], [], 5)
                            self.assertTrue(readable, "second task did not report waiting for the shared lock")
                            self.assertIn(b"Waiting for golangci-lint", second.stderr.readline())
                            self.assertFalse((second_tmp / "started").exists())
                            first.terminate()
                            first.wait(timeout=5)
                            self.assertEqual(second.wait(timeout=5), 7)
                            self.assertEqual((second_tmp / "started").read_text().splitlines(), ["run", "./..."])
                        finally:
                            if second.poll() is None:
                                second.kill()
                finally:
                    if first.poll() is None:
                        first.kill()


if __name__ == "__main__":
    unittest.main()
