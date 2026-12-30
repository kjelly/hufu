"""Exercise the handoff across processes with counted commands and local Git."""

from contextlib import chdir, contextmanager, redirect_stdout
import io
import json
import os
from pathlib import Path
import select
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

SCRIPT = Path(__file__).with_name("validation.py").resolve()


class ValidationTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name)
        self.repo = self.root / "repo"
        self.repo.mkdir()
        self.env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
        self.env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1",
                        XDG_STATE_HOME=str(self.root / "state"), FIXTURE=str(self.root),
                        PATH=f"{self.root}:{os.environ['PATH']}")
        self.git("init", "-q", "-b", "main")
        self.git("remote", "add", "origin", "https://github.com/kjelly/hufu")
        self.commit()
        self.git("switch", "-qc", "feature")
        (self.repo / "sample.go").touch()
        (self.repo / ".mise.toml").write_text("""
[tasks.test]
run = "go test ./.agent-teams/demo"
[tasks.test-contracts]
run = ["go test ./contract"]
""")
        self.commit()
        for name, body in {
            "git": f"""
if [ "$1" = ls-remote ]; then set -- rev-parse main; fi
exec "{shutil.which('git')}" "$@"
""",
            "go": '''
if [ "$1" = list ]; then echo "$PWD/pkg"; exit 0; fi
if [ "$1" = test ]; then exec mise "$@"; fi
echo '{"GOVERSION":"go1.27.5","GOFLAGS":"","GOWORK":"","GOOS":"linux","GOARCH":"amd64","CGO_ENABLED":"1","GOEXPERIMENT":"","GOTOOLCHAIN":"local"}'
''',
            "golangci-lint": "echo lint-version",
            "mise": """
echo "$*" >> "$FIXTURE/log"
if [ "$2" = "$HOLD" ]; then
    echo ready >&2
    read -r release || exit 4
fi
if [ "$2" = "$DIRTY" ]; then touch changed; fi
if [ "$2" = "$MOVE" ]; then git branch -f main HEAD; fi
if [ "$2" = "$FAIL" ]; then exit 7; fi
""",
        }.items():
            path = self.root / name
            path.write_text("#!/bin/sh\n" + body + "\n")
            path.chmod(0o700)

    def git(self, *args):
        subprocess.run(["git", *args], env=self.env, cwd=self.repo, check=True, capture_output=True)

    def commit(self):
        self.git("add", ".")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.org",
                 "commit", "-qm", "fixture", "--allow-empty")

    def invoke(self, *args, ok=True, answer="y", **env):
        result = subprocess.run([sys.executable, str(SCRIPT), *args], cwd=self.repo,
                                env=self.env | env, input=answer + "\n", capture_output=True, text=True, timeout=15)
        self.assertEqual(result.returncode == 0, ok, result.stdout + result.stderr)
        return result.stdout + result.stderr

    def calls(self):
        return (self.root / "log").read_text().splitlines()

    def calls_after(self, *args):
        self.invoke(*args)
        return self.calls()

    def record(self):
        return next((self.root / "state").rglob("*.md"))

    def clone(self):
        self.git("clone", "-q", ".", str(self.root / "other"))
        self.repo = self.root / "other"
        self.git("branch", "main", "origin/main")
        self.git("remote", "set-url", "origin", "https://github.com/kjelly/hufu")

    def test_handoff(self):
        status = self.invoke("status", ok=False)
        self.assertIn("missing", status)
        self.assertIn(str(self.root / "state/hufu/validation/kjelly/hufu"), status)
        self.assertFalse((self.root / "state").exists())
        self.invoke("run")
        expected = ["run test-maps", "run lint", "run vet", "test ./contract",
                    "test -p 2 -timeout 30m -count=1 ./pkg"]
        self.assertEqual(self.calls(), expected)
        self.clone()
        self.invoke("status")
        self.invoke("run")
        self.assertEqual(self.calls(), expected)
        self.invoke("run", "--force")
        self.assertEqual(self.calls(), expected * 2)

    def test_focused_only(self):
        self.invoke("run")
        data = json.loads(self.record().read_text())
        entry = data["checks"]["remaining tests"]
        entry["command"] = ["go", "test", "-run", "TestOne"]
        data["checks"] = {"remaining tests": entry}
        self.record().write_text(json.dumps(data))
        self.assertIn("invalid command", self.invoke("status", ok=False))
        self.invoke("run")
        self.assertEqual(self.calls()[5:], self.calls()[:5])

    def test_documented_map_runs_first_and_alone_for_its_document(self):
        self.assertEqual(self.calls_after("run")[0], "run test-maps")
        path = self.repo / "docs/reference/hufu-pr-offline-regression.md"
        path.parent.mkdir(parents=True)
        tasks = (self.repo / ".mise.toml").read_text()
        self.git("checkout", "-q", "main")
        (self.repo / ".mise.toml").write_text(tasks)
        checker = self.repo / "bin/check-docs"
        checker.parent.mkdir()
        checker.write_text('#!/bin/sh\necho docs >> "$FIXTURE/log"\n')
        checker.chmod(0o700)
        self.commit()
        self.git("switch", "-qc", "docs-only")
        path.write_text("map\n")
        self.commit()
        (self.root / "log").unlink()
        self.assertEqual(self.calls_after("run"), ["run test-maps", "docs"])

    def test_base_moves_during_validation(self):
        self.assertIn("changed", self.invoke("run", MOVE="lint", ok=False))
        self.assertEqual(self.calls(), ["run test-maps", "run lint"])
        self.assertNotIn("exit", json.loads(self.record().read_text())["checks"]["lint"])
        self.assertEqual(len(list(self.record().parent.parent.glob("*/*.md"))), 1)

    def test_invalid_evidence_is_never_executed(self):
        self.invoke("run")
        data = json.loads(self.record().read_text())
        data["checks"]["lint"]["command"] = ["touch", "unexpected"]
        data["checks"]["vet"]["completed"] = "yesterday"
        data["checks"]["test-contracts"]["exit"] = False
        self.record().write_text(json.dumps(data))
        self.invoke("run")
        self.assertEqual(self.calls()[5:], self.calls()[1:4])
        self.assertFalse((self.repo / "unexpected").exists())

    def test_partial_and_focused(self):
        self.invoke("run", FAIL="vet", ok=False)
        self.assertIn("vet failed", self.invoke("status", ok=False))
        self.invoke("run")
        self.assertEqual(self.calls()[:4], ["run test-maps", "run lint", "run vet", "run vet"])
        self.assertEqual(len(self.calls()), 6)
        data = json.loads(self.record().read_text())
        data["checks"]["remaining tests"]["command"] = ["go", "test", "-run", "TestOne"]
        self.record().write_text(json.dumps(data))
        self.invoke("run")
        self.assertEqual(self.calls()[6:], self.calls()[5:6])

    def test_resume_inside_contract_group(self):
        config = self.repo / ".mise.toml"
        config.write_text(config.read_text().replace('["go test ./contract"]',
                                                     '["go test ./contract", "go test ./second"]'))
        self.commit()
        self.invoke("run", FAIL="./second", ok=False)
        self.assertEqual(self.calls(), ["run test-maps", "run lint", "run vet", "test ./contract", "test ./second"])
        self.invoke("run")
        self.assertEqual(self.calls()[5:], ["test ./second", "test -p 2 -timeout 30m -count=1 ./pkg"])

    def test_unverified_private_record(self):
        self.invoke("run")
        self.assertIn("unverified", self.invoke("status", ok=False, answer=""))
        self.assertIn("Unverified", self.invoke("run", answer="n"))
        self.assertEqual(self.calls()[5:], self.calls()[:5])

    def test_untrusted_and_corrupt(self):
        self.invoke("run")
        path = self.record()
        path.write_text("{")
        self.invoke("run")
        self.assertEqual(len(self.calls()), 10)
        path.chmod(0o644)
        self.assertIn("untrusted", self.invoke("run"))
        self.assertEqual(len(self.calls()), 15)
        target = path.with_suffix(".target")
        path.rename(target)
        path.symlink_to(target)
        self.assertIn("untrusted", self.invoke("run"))
        self.assertTrue(path.is_symlink())
        self.assertEqual(len(self.calls()), 20)

    def test_environment_and_checkout(self):
        self.invoke("run", HUFU_SECRET="sensitive-value")
        self.assertNotIn("sensitive-value", self.record().read_text())
        self.invoke("run")
        self.assertEqual(len(self.calls()), 10)
        self.invoke("run", "--force", DIRTY="vet", ok=False)
        self.assertIn("dirty", self.invoke("status", ok=False))
        (self.repo / "changed").unlink()
        self.assertIn("incomplete", self.invoke("status", ok=False))
        self.invoke("run")
        self.assertEqual(self.calls()[10:], ["run test-maps", "run lint", "run vet", "run vet"])

    def test_untrusted_lock_disables_reuse_and_writes(self):
        self.invoke("run")
        record = self.record()
        saved = record.read_bytes()
        lock = record.with_suffix(".lock")
        target = self.root / "target"
        target.touch(mode=0o600)
        for kind in ("symlink", "hardlink", "public"):
            with self.subTest(kind=kind):
                if kind == "symlink":
                    lock.symlink_to(target)
                elif kind == "hardlink":
                    lock.hardlink_to(target)
                else:
                    lock.touch()
                    lock.chmod(0o644)
                before = len(self.calls())
                self.assertIn("untrusted", self.invoke("run"))
                self.assertEqual(len(self.calls()), before + 5)
                self.assertEqual(record.read_bytes(), saved)
                lock.unlink()

    def test_failed_completion_write_leaves_check_incomplete(self):
        self.invoke("run")
        record = self.record()
        replace = os.replace

        def fail_vet(source, destination):
            checks = json.loads(Path(source).read_text())["checks"]
            if "exit" in checks["vet"] and self.calls()[-1] == "run vet":
                raise OSError("cannot publish vet result")
            replace(source, destination)

        with mock.patch.object(sys, "path", [str(SCRIPT.parent), *sys.path]):
            import validation
        with chdir(self.repo), mock.patch.dict(os.environ, self.env, clear=True), \
                mock.patch.object(os, "replace", fail_vet), redirect_stdout(io.StringIO()):
            with self.assertRaisesRegex(OSError, "cannot publish vet result"):
                validation.validate(write=True, force=True)
        self.assertEqual(list(record.parent.iterdir()), [record])
        self.assertIn("vet incomplete", self.invoke("status", ok=False))
        self.invoke("run")
        self.assertEqual(self.calls()[5:], ["run test-maps", "run lint", "run vet", "run vet"])
        self.invoke("status")

    @contextmanager
    def validator(self, *args, **env):
        # Report real contention before making the ordinary blocking call.
        probe = """
import fcntl, runpy, sys
flock = fcntl.flock
def observe(fd, operation):
    try:
        flock(fd, operation | fcntl.LOCK_NB)
    except BlockingIOError:
        print("waiting", file=sys.stderr, flush=True)
        flock(fd, operation)
fcntl.flock = observe
sys.path.insert(0, sys.argv.pop(1))
sys.argv.pop(0)
runpy.run_path(sys.argv[0], run_name="__main__")
"""
        cmd = [sys.executable, "-c", probe, str(SCRIPT.parent), str(SCRIPT), "run", *args]
        with subprocess.Popen(cmd, env=self.env | env, cwd=self.repo, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as process:
            try:
                yield process
            finally:
                if process.poll() is None:
                    process.kill()
                process.communicate(timeout=5)

    def expect(self, process, event):
        self.assertTrue(select.select([process.stderr], [], [], 10)[0], f"no {event} signal")
        self.assertEqual(process.stderr.readline().strip(), event)

    def finish(self, process):
        out, err = process.communicate(input="y\n", timeout=10)
        self.assertEqual(process.returncode, 0, out + err)
        return out

    def test_distinct_heads_run_concurrently(self):
        original = self.repo
        with self.validator(HOLD="vet") as first:
            self.expect(first, "ready")
            first_record = self.record()
            paused = first_record.read_bytes()
            self.clone()
            self.commit()
            with self.validator(HOLD="vet") as second:
                self.expect(second, "ready")
                self.finish(second)
            self.assertEqual(first_record.read_bytes(), paused)
            self.invoke("status")
            self.finish(first)
        self.invoke("status")
        self.repo = original
        self.invoke("status")
        self.assertEqual(len(list(first_record.parent.glob("*.md"))), 2)

    def test_same_head_waiter_reuses_completed_checks(self):
        with self.validator(HOLD="vet") as first:
            self.expect(first, "ready")
            self.clone()
            with self.validator() as second:
                self.expect(second, "waiting")
                self.finish(first)
                self.assertIn("vet passed", self.finish(second))
        self.assertEqual(len(self.calls()), 5)
        self.invoke("status")

    def test_interrupted_force_and_concurrent_resume(self):
        self.invoke("run")
        with self.validator("--force", HOLD="vet") as first:
            self.expect(first, "ready")
            self.assertIn("vet incomplete", self.invoke("status", ok=False))
            with self.validator() as second:
                self.expect(second, "waiting")
                first.kill()
                first.communicate(timeout=5)
                self.finish(second)
        self.assertEqual(self.calls()[5:], ["run test-maps", "run lint", "run vet", "run vet"])
        self.invoke("status")
