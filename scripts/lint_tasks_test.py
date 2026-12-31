import fcntl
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
# Keep fixture Git commands away from a caller's repository and hooks.
FIXTURE_ENV = {key: value for key, value in os.environ.items() if not key.startswith("GIT_")}
FIXTURE_ENV.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
FAKE_LINTER = '''#!/bin/sh
printf '%s\\n' "$@" > "$TMPDIR/started"
if [ "$LINT_TEST_HOLD" = yes ]; then exec sleep 60; fi
exit 7
'''


def make_fixture_repo(root):
    repo = root / "repo"
    repo.mkdir()
    for args in (
        ["init", "--quiet"],
        ["-c", "user.name=Lint Test", "-c", "user.email=lint@example.com",
         "-c", "commit.gpgsign=false", "commit", "--quiet", "--no-verify", "--allow-empty", "-m", "Fixture"],
    ):
        subprocess.run(["git", *args], cwd=repo, env=FIXTURE_ENV, check=True, capture_output=True)
    return repo


def make_fake_linter(directory):
    linter = directory / "golangci-lint"
    linter.write_text(FAKE_LINTER)
    linter.chmod(0o755)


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
            "lint-hufu-pr": ["./.agent-teams/hufu-pr/evidence", "./.agent-teams/hufu-pr/stability"],
            "lint-hufu-dev": [
                "./.agent-teams/hufu-dev/review-repair",
                "./.agent-teams/hufu-dev/diagnostic-pilot/...",
            ],
            "lint-web-research": ["./.agent-teams/web-research/tests"],
            "lint-taiex-forecast": ["./.agent-teams/taiex-forecast/tests", "./.agent-teams/taiex-forecast/cutoff"],
            "lint-ssh-ops": ["./.agent-teams/ssh-ops/scope", "./.agent-teams/ssh-ops-change/scope", "./.agent-teams/ssh-ops-batch/scope"],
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
            repo = make_fixture_repo(root)
            worktree = root / "worktree"
            first_tmp = root / "first-tmp"
            second_tmp = root / "second-tmp"
            for path in (first_tmp, second_tmp):
                path.mkdir()
            subprocess.run(["git", "worktree", "add", "--quiet", "--detach", str(worktree)],
                           cwd=repo, env=FIXTURE_ENV, check=True, capture_output=True)
            make_fake_linter(root)
            env = {**FIXTURE_ENV, "PATH": f"{root}{os.pathsep}{os.environ['PATH']}"}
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

    def test_unavailable_shared_lock_falls_back_to_the_linter(self):
        cases = [
            ("read-only Git directory", True, True),
            ("git missing from PATH", False, False),
        ]
        for name, git_on_path, read_only_git_dir in cases:
            with self.subTest(name=name), tempfile.TemporaryDirectory() as temp:
                if read_only_git_dir and os.geteuid() == 0:
                    self.skipTest("root ignores directory permissions")
                root = Path(temp)
                repo = make_fixture_repo(root)
                tools = root / "tools"
                tools.mkdir()
                make_fake_linter(tools)
                path = f"{tools}{os.pathsep}{os.environ['PATH']}" if git_on_path else str(tools)
                git_dir = repo / ".git"
                if read_only_git_dir:
                    git_dir.chmod(0o555)
                try:
                    result = subprocess.run(
                        [sys.executable, str(ROOT / "scripts/run-golangci-lint.py"), "./..."],
                        cwd=repo, env={**FIXTURE_ENV, "PATH": path, "TMPDIR": str(root)},
                        capture_output=True, text=True, timeout=10, check=False,
                    )
                finally:
                    git_dir.chmod(0o755)
                self.assertEqual(result.returncode, 7, result.stderr)
                self.assertIn("Shared golangci-lint lock unavailable", result.stderr)
                self.assertNotIn("Traceback", result.stderr)
                self.assertEqual((root / "started").read_text().splitlines(), ["run", "./..."])

    def test_read_only_existing_lock_still_serializes(self):
        if os.geteuid() == 0:
            self.skipTest("root ignores file permissions")
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            repo = make_fixture_repo(root)
            make_fake_linter(root)
            lock_path = repo / ".git" / "hufu-golangci-lint.lock"
            lock_path.touch()
            lock_path.chmod(0o444)
            with lock_path.open("r") as held:
                fcntl.flock(held, fcntl.LOCK_EX)
                with subprocess.Popen(
                    [sys.executable, str(ROOT / "scripts/run-golangci-lint.py"), "./..."],
                    cwd=repo, stderr=subprocess.PIPE,
                    env={**FIXTURE_ENV, "PATH": f"{root}{os.pathsep}{os.environ['PATH']}", "TMPDIR": str(root)},
                ) as waiting:
                    try:
                        readable, _, _ = select.select([waiting.stderr], [], [], 5)
                        self.assertTrue(readable, "linter did not report waiting for the read-only lock")
                        self.assertIn(b"Waiting for golangci-lint", waiting.stderr.readline())
                        self.assertFalse((root / "started").exists())
                        fcntl.flock(held, fcntl.LOCK_UN)
                        self.assertEqual(waiting.wait(timeout=5), 7)
                    finally:
                        if waiting.poll() is None:
                            waiting.kill()
            self.assertEqual((root / "started").read_text().splitlines(), ["run", "./..."])


if __name__ == "__main__":
    unittest.main()
