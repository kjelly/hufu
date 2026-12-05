#!/usr/bin/env python3
"""Run golangci-lint under a lock shared by linked Git worktrees."""

import fcntl
import os
import subprocess
import sys
from pathlib import Path


def shared_lock():
    """Return the held worktree lock, or None outside a Git checkout."""
    git_dir = subprocess.run(
        ["git", "rev-parse", "--path-format=absolute", "--git-common-dir"],
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        check=False,
    )
    if git_dir.returncode != 0:
        return None

    # Keep the file in place so all worktrees always lock the same inode.
    lock_path = Path(git_dir.stdout.rstrip("\n")) / "hufu-golangci-lint.lock"
    try:
        lock = lock_path.open("a")
    except OSError:
        # A read-only mount can still lock a file that another worktree created.
        lock = lock_path.open("r")
    try:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            print("Waiting for golangci-lint in another Hufu task or worktree", file=sys.stderr)
            fcntl.flock(lock, fcntl.LOCK_EX)
    except BaseException:
        lock.close()
        raise
    return lock


def main():
    command = ["golangci-lint", "run", *sys.argv[1:]]
    try:
        lock = shared_lock()
    except OSError as error:
        # A sandbox may leave the shared Git directory read-only or omit git.
        print(f"Shared golangci-lint lock unavailable ({error}); using golangci-lint's own lock",
              file=sys.stderr)
        lock = None
    if lock is not None:
        # Keep the lock in the linter itself so it survives until the linter exits.
        os.set_inheritable(lock.fileno(), True)
    # Without the shared lock, golangci-lint still uses its temporary-directory lock.
    os.execvp(command[0], command)


if __name__ == "__main__":
    main()
