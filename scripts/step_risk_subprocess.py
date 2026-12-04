"""Bounded hufu subprocesses for scripts/step-risk-eval.py.

`hufu decisionrt choice --timeout` bounds one attempt inside hufu, but a child
that ignores it would otherwise hold the evaluation, its staged capture and
its capture lock forever. The script waits at most the parsed --timeout plus a
finite grace for the child to time out and clean up on its own, then kills the
child's process group.
"""

import argparse
import contextlib
import os
import re
import signal
import subprocess

# Seconds a child gets past --timeout before its process group is killed.
SUBPROCESS_GRACE_SEC = 5.0
GO_DURATION_UNITS = {"ns": 1e-9, "us": 1e-6, "µs": 1e-6, "μs": 1e-6, "ms": 1e-3, "s": 1.0, "m": 60.0, "h": 3600.0}
# ASCII digits only, as Go accepts; \d would also match other Unicode digits.
_GO_DURATION_PART = re.compile(r"([0-9]+\.?[0-9]*|\.[0-9]+)(ns|us|µs|μs|ms|s|m|h)")
# Go rejects durations beyond int64 nanoseconds (about 2562047h). The float sum
# here rejects a few values within a microsecond below that bound as well.
_GO_DURATION_MAX_NS = 2**63 - 1
# Longest wait handed to communicate() (about 23 days): far beyond any timeout
# hufu accepts, and within poll()'s millisecond C int, so no wait overflows.
_MAX_WAIT_SEC = 2_000_000.0


def parse_go_duration(value):
    """Return seconds for a Go time.ParseDuration string, or None when it does not parse."""
    if not isinstance(value, str):
        return None
    sign, body = (-1.0, value[1:]) if value[:1] == "-" else (1.0, value[1:] if value[:1] == "+" else value)
    if body == "0":
        return 0.0
    total, pos = 0.0, 0
    while pos < len(body):
        part = _GO_DURATION_PART.match(body, pos)
        if part is None:
            return None
        total += float(part.group(1)) * GO_DURATION_UNITS[part.group(2)]
        pos = part.end()
    if not body or total * 1e9 > _GO_DURATION_MAX_NS + (sign < 0):
        return None
    return sign * total


def outer_limit(timeout):
    """Return the outer wait in seconds for a positive Go duration, or None when it is not one."""
    seconds = parse_go_duration(timeout)
    return seconds + SUBPROCESS_GRACE_SEC if seconds is not None and seconds > 0 else None


def go_duration_arg(value):
    """argparse type: accept a positive Go duration and keep its text unchanged for hufu."""
    if outer_limit(value) is None:
        raise argparse.ArgumentTypeError(f"must be a positive Go duration such as 30s or 1m30s, got {value!r}")
    return value


def timeout_error(limit):
    """Fixed diagnostic recorded instead of the killed child's partial output."""
    return f"step-risk-eval: hufu did not exit within {limit:g}s (--timeout plus {SUBPROCESS_GRACE_SEC:g}s grace); killed"


def _kill_group(proc):
    # The group id is the child's pid. Until the child is reaped that id stays
    # reserved; after an interrupt the child may already be reaped, and the kill
    # then reaches whatever remains of its group or finds none.
    with contextlib.suppress(ProcessLookupError, PermissionError):
        os.killpg(proc.pid, signal.SIGKILL)
    proc.wait()


def run_bounded(cmd, workdir, timeout):
    """Run cmd in its own process group for at most outer_limit(timeout) seconds.

    A child still running at the limit has its process group killed and reaped,
    and the result reports exit 4 with only the fixed timeout diagnostic as stderr.
    """
    limit = outer_limit(timeout)
    if limit is None:
        raise ValueError(f"timeout must be a positive Go duration, got {timeout!r}")
    with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                          cwd=workdir, start_new_session=True) as proc:
        try:
            stdout, stderr = proc.communicate(timeout=min(limit, _MAX_WAIT_SEC))
        except subprocess.TimeoutExpired:
            _kill_group(proc)
            return subprocess.CompletedProcess(cmd, 4, "", timeout_error(limit))
        except BaseException:
            _kill_group(proc)
            raise
    return subprocess.CompletedProcess(cmd, proc.returncode, stdout, stderr)
