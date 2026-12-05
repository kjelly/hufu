"""Bounded hufu subprocesses for scripts/step-risk-eval.py.

`hufu decisionrt choice --timeout` bounds one attempt inside hufu, but a child
that ignores it would otherwise hold the evaluation, its staged capture and
its capture lock forever. The script waits at most the parsed --timeout plus a
finite grace for the child to time out and clean up on its own, then kills the
child's process group.

The child runs in its own session, so a SIGTERM or SIGHUP sent to the
evaluator's process group does not reach it. While `run` collects captures,
those signals raise Terminated instead, so the child's group is killed, the
staged capture is removed and the lock is released before the evaluator ends
by the same signal.
"""

import argparse
import contextlib
import functools
import os
import re
import signal
import subprocess
import sys
import threading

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
    # A signal during launch could otherwise unwind Popen after the child exists
    # but before the guard below owns it; hold it until then.
    _termination.defer()
    try:
        proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
                                cwd=workdir, start_new_session=True)
    except BaseException:
        _termination.resume()  # no child to clean up; a held signal takes precedence
        raise
    with proc:
        try:
            _termination.resume()
            stdout, stderr = proc.communicate(timeout=min(limit, _MAX_WAIT_SEC))
        except subprocess.TimeoutExpired:
            _kill_group(proc)
            return subprocess.CompletedProcess(cmd, 4, "", timeout_error(limit))
        finally:
            # Still unreaped after any other exception, Terminated included, or
            # one that interrupted the timeout branch before its kill.
            if proc.returncode is None:
                _kill_group(proc)
    return subprocess.CompletedProcess(cmd, proc.returncode, stdout, stderr)


TERMINATION_SIGNALS = (signal.SIGTERM, signal.SIGHUP)


class Terminated(BaseException):
    """A termination signal arrived while cleanup_on_termination was active."""

    def __init__(self, signum):
        super().__init__(signum)
        self.signum = signum


class _TerminationState:
    """Main-thread state of the cleanup_on_termination handler."""

    def __init__(self):
        self.handled = ()  # signals whose handler is installed
        self.deferring = False
        self.signum = None

    def handle(self, signum, _frame):
        if self.deferring:
            # Only record it: dispositions stay as they are for a child forked
            # now, and exec resets the handler itself to the default.
            self.signum = self.signum or signum
            return
        self.raise_for(signum)

    def raise_for(self, signum):
        if signum == signal.SIGINT:
            raise KeyboardInterrupt
        # Ignore later signals so they cannot interrupt the cleanup.
        for sig in self.handled:
            signal.signal(sig, signal.SIG_IGN)
        raise Terminated(signum)

    def _owns_signals(self):
        # Only the main thread receives signals, and only inside the decorator.
        return bool(self.handled) and threading.current_thread() is threading.main_thread()

    def defer(self):
        if self._owns_signals():
            self.deferring, self.signum = True, None

    def resume(self):
        """Stop deferring and act on a signal that arrived meanwhile."""
        if not self._owns_signals():
            return
        self.deferring = False
        signum, self.signum = self.signum, None
        if signum is not None:
            self.raise_for(signum)


_termination = _TerminationState()


def cleanup_on_termination(func):
    """Decorate func so SIGTERM and SIGHUP raise Terminated while it runs.

    The exception unwinds run_bounded and the capture context managers, which
    kill the child's group, remove the staged capture and release the lock. A
    signal the caller already ignores (for example SIGHUP under nohup) stays
    ignored, and later termination signals are ignored during that cleanup.
    While run_bounded launches a child the signal is held, and acted on once
    the child is owned by its cleanup; so is SIGINT, which still raises
    KeyboardInterrupt (only when Python's default SIGINT handler is in place).
    Python delivers signals only to the main thread, so a call from another
    thread runs func unchanged.
    """
    @functools.wraps(func)
    def wrapper(*args, **kwargs):
        if threading.current_thread() is not threading.main_thread():
            return func(*args, **kwargs)

        # Leave ignored signals alone, and handlers set outside Python (None),
        # which could not be restored afterwards.
        previous = {sig: old for sig in TERMINATION_SIGNALS
                    if (old := signal.getsignal(sig)) not in (signal.SIG_IGN, None)}
        if signal.getsignal(signal.SIGINT) is signal.default_int_handler:
            previous[signal.SIGINT] = signal.default_int_handler

        _termination.handled = tuple(previous)
        try:
            for sig in previous:
                signal.signal(sig, _termination.handle)
            return func(*args, **kwargs)
        finally:
            for sig, old in previous.items():
                signal.signal(sig, old)
            _termination.handled, _termination.deferring, _termination.signum = (), False, None
    return wrapper


def exit_with(main):
    """sys.exit(main()), but end by the received signal after a Terminated cleanup."""
    try:
        sys.exit(main())
    except Terminated as exc:
        signal.signal(exc.signum, signal.SIG_DFL)
        os.kill(os.getpid(), exc.signum)
        sys.exit(128 + exc.signum)
