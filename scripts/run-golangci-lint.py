#!/usr/bin/env python3
"""Run golangci-lint under a lock shared by linked Git worktrees."""

import fcntl
import os
import subprocess
import sys
from pathlib import Path


def main():
    command = ["golangci-lint", "run", *sys.argv[1:]]
    git_dir = subprocess.run(
        ["git", "rev-parse", "--path-format=absolute", "--git-common-dir"],
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        check=False,
    )
    if git_dir.returncode != 0:
        # Source archives still use golangci-lint's own temporary-directory lock.
        os.execvp(command[0], command)

    lock_path = Path(git_dir.stdout.rstrip("\n")) / "hufu-golangci-lint.lock"
    with lock_path.open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("Waiting for golangci-lint in another Hufu task or worktree", file=sys.stderr)
            fcntl.flock(lock, fcntl.LOCK_EX)

        # Keep the lock in the linter itself so it survives until the linter exits.
        # Keep the file in place so all worktrees always lock the same inode.
        os.set_inheritable(lock.fileno(), True)
        os.execvp(command[0], command)


if __name__ == "__main__":
    main()
