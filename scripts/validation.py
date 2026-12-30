"""Local validation for a trusted Hufu checkout. Never execute stored commands."""

import argparse
from contextlib import ExitStack, contextmanager
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile

import combined_tests

REPO = "kjelly/hufu"
REGRESSION_MAP = "docs/reference/hufu-pr-offline-regression.md"
GO_KEYS = "GOVERSION GOOS GOARCH GOTOOLCHAIN CGO_ENABLED GOEXPERIMENT GOFLAGS GOWORK".split()


def output(*args):
    return subprocess.check_output(args, text=True, stderr=subprocess.PIPE).strip()


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def snapshot():
    origin = output("git", "remote", "get-url", "origin")
    if not re.fullmatch(r"(https://github\.com/|git@github\.com:)kjelly/hufu(\.git)?", origin):
        raise ValueError("expected kjelly/hufu origin")
    branch = output("git", "symbolic-ref", "--short", "HEAD")
    head = output("git", "rev-parse", "HEAD")
    base = output("git", "ls-remote", "--exit-code", "origin", "refs/heads/main").partition("\t")[0]
    if not all(re.fullmatch("[0-9a-f]{40}", sha) for sha in (head, base)):
        raise ValueError("missing full revisions")
    if output("git", "--no-optional-locks", "status", "--porcelain", "-uall"):
        raise ValueError("dirty checkout")
    go = json.loads(output("go", "env", "-json", *GO_KEYS))
    lint = output("golangci-lint", "version")
    if not lint or any(not isinstance(go.get(key), str) for key in GO_KEYS) or not all(
            go[key] for key in GO_KEYS[:5]):
        raise ValueError("incomplete toolchain information")
    # GOFLAGS can silently restrict the suite (-run, -skip, -short, tags).
    if go["GOFLAGS"] or go["GOWORK"] not in ("", "off"):
        raise ValueError("use default GOFLAGS and no external Go workspace for full coverage")
    settings = {k: v for k, v in os.environ.items()
                if k.startswith(("GO", "CGO_", "HUFU_")) or k in ("CC", "CXX", "TZ", "LANG")}
    return dict(repo=REPO, branch=branch, head=head, base_branch="main", base=base,
                clean=True, go=go["GOVERSION"], python=sys.version.split()[0],
                lint=digest(lint), settings=digest([go, settings]),
                tasks=digest(Path(".mise.toml").read_text()))


def plan(version):
    paths = output("git", "diff", "--name-only", "--no-renames", "-z",
                   version["base"] + "..." + version["head"], "--").split("\0")
    paths = [p for p in paths if p]
    code = [p for p in paths if p not in ("AGENTS.md", "README.md", "CONTRIBUTING.md")
            and not (p.startswith(("docs/", ".agents/skills/")) and p.endswith((".md", ".rst")))]
    tested = any(not p.startswith("scripts/") or not p.endswith(".py") for p in code)
    checks = {}
    if tested or REGRESSION_MAP in paths:
        # A renamed test breaks a documented map. Report that in seconds,
        # before the checks that take minutes.
        checks["test-maps"] = ["mise", "run", "test-maps"]
    if any(p.startswith("docs/") for p in paths):
        checks["docs"] = ["bin/check-docs"]
    if any(p.endswith(".py") for p in code):
        checks["scripts"] = ["python3", "-m", "unittest", "discover", "-s", "scripts", "-p", "*_test.py"]
    if code:
        checks["lint"] = ["mise", "run", "lint"]
    if tested:
        checks["vet"] = ["mise", "run", "vet"]
        # Same selection and timers as test-combined. Both groups must pass.
        for group, commands in combined_tests.groups():
            for index, command in enumerate(commands, 1):
                name = group if len(commands) == 1 else f"{group} {index}/{len(commands)}"
                checks[name] = command
    return checks


def private(info, directory):
    kind = stat.S_ISDIR if directory else stat.S_ISREG
    if (not kind(info.st_mode) or info.st_uid != os.getuid()
            or stat.S_IMODE(info.st_mode) != (0o700 if directory else 0o600)
            or (not directory and info.st_nlink != 1)):
        raise PermissionError("untrusted record path")


@contextmanager
def record_lock(path):
    # save() replaces the record inode. Lock a separate, empty sibling instead.
    lock = path.with_suffix(".lock")
    while True:
        fd = os.open(lock, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
        try:
            info = os.fstat(fd)
            if info.st_nlink == 0:
                continue
            private(info, False)
            fcntl.flock(fd, fcntl.LOCK_EX)
            # The previous holder may have removed this inode while we waited.
            # Reopen by name so new arrivals and waiters always share a lock.
            info = os.fstat(fd)
            if info.st_nlink == 0:
                continue
            private(info, False)
            if not os.path.samestat(info, lock.lstat()):
                raise PermissionError("lock path changed")
            try:
                yield
            finally:
                lock.unlink()
            return
        finally:
            os.close(fd)


def read_record(path, version):
    try:
        private(path.lstat(), False)
        record = json.loads(path.read_text())
        if not isinstance(record, dict) or record.get("version") != version:
            raise ValueError("version or environment mismatch")
        entries = record["checks"]
        if not isinstance(entries, dict):
            raise ValueError("invalid checks")
        return entries, "missing"
    except FileNotFoundError:
        return {}, "missing"
    except (KeyError, ValueError, RecursionError):
        return {}, "invalid record or version/settings changed"


@contextmanager
def store(version, write):
    root = Path(os.environ.get("XDG_STATE_HOME") or Path.home() / ".local/state")
    folder = root / "hufu/validation" / REPO / version["base"]
    path = folder / (version["head"] + ".md")
    with ExitStack() as stack:
        try:
            if not root.is_absolute() or folder.resolve() != folder or folder.is_relative_to(Path.cwd()):
                raise PermissionError("untrusted state location")
            if write:
                root.mkdir(parents=True, exist_ok=True, mode=0o700)
            for part in folder.relative_to(root).parts:
                root /= part
                if write:
                    root.mkdir(mode=0o700, exist_ok=True)
                private(root.lstat(), True)
            if write:
                stack.enter_context(record_lock(path))
            entries, reason = read_record(path, version)
        except FileNotFoundError:
            entries, reason = {}, "missing"
            if write:
                path = None  # Never save if the directory or lock disappeared.
        except OSError:
            entries, reason, path = {}, "untrusted or inaccessible record, reuse disabled", None
        yield path, entries, reason


def save(path, version, entries):
    if path is None:
        return
    with tempfile.NamedTemporaryFile("w", dir=path.parent, delete=False) as stream:
        try:
            json.dump(dict(version=version, checks=entries), stream, indent=2)
            stream.flush()
            os.replace(stream.name, path)
        finally:
            Path(stream.name).unlink(missing_ok=True)


def result(entry, command, missing):
    if entry is None:
        return missing
    if not isinstance(entry, dict) or entry.get("command") != command:
        return "invalid command or scope"
    if "exit" not in entry:
        return "incomplete"
    try:
        finished = datetime.fromisoformat(entry["completed"])
        if finished > datetime.now(timezone.utc) or type(entry["exit"]) is not int:
            return "invalid result"
    except (KeyError, ValueError, TypeError):
        return "invalid completion"
    return "passed" if entry["exit"] == 0 else "failed"


def validate(write, force):
    print("Local automated checks only. Review focused, race, integration and external requirements separately.")
    version = snapshot()
    checks = plan(version)
    if not checks:
        print("No automated checks selected. Verify documentation and scope manually.")
        return 0
    with store(version, write) as (path, entries, reason):
        print(path or reason)
        # Keep only evidence matching the locally derived command and scope.
        states = {name: result(entries.get(name), command, reason)
                  for name, command in checks.items()}
        entries = {name: {key: entries[name][key] for key in ("command", "exit", "completed")}
                   for name, state in states.items() if state in ("passed", "failed")}
        if entries and not force:
            # A private path protects against other accounts, not an untrusted
            # candidate running as the verifier. Never infer authorship from mode.
            print("Have you verified the trusted origin of this local record? [y/N]", flush=True)
            if sys.stdin.readline().strip().lower() != "y":
                print("Unverified source. No stored successes will be reused.")
                entries = {}
                states = {name: "unverified" if state == "passed" else state
                          for name, state in states.items()}
        if version != snapshot() or checks != plan(version):
            raise ValueError("inputs changed before validation")
        passed = True
        for name, command in checks.items():
            status = states[name]
            detail = ""
            if name in entries and not force:
                detail = f"exit={entries[name]['exit']} completed={entries[name]['completed']}"
            print(name, "forced" if force and write else status, detail, flush=True)
            if not write or (status == "passed" and not force):
                passed &= status == "passed"
                continue
            print("rerunning" if force else "running", name, flush=True)
            entries[name] = {"command": command}
            save(path, version, entries)
            code = subprocess.run(command).returncode
            if version != snapshot() or checks != plan(version):
                raise ValueError("inputs changed during validation")
            entries[name].update(exit=code, completed=datetime.now(timezone.utc).isoformat())
            save(path, version, entries)
            print(name, "exit", code)
            if code:
                return 1
        return int(not passed)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["status", "run"])
    parser.add_argument("--force", action="store_true")
    args = parser.parse_args()
    try:
        sys.exit(validate(args.action == "run", args.force and args.action == "run"))
    except subprocess.CalledProcessError as error:
        sys.exit(f"Validation incomplete: cannot verify {' '.join(error.cmd[:2])} (exit {error.returncode})")
    except OSError:
        sys.exit("Validation incomplete: check tools and private record permissions")
    except ValueError as error:
        sys.exit(f"Validation incomplete: {error}")
