import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import signal
import stat
import subprocess
import sys
import tempfile
import textwrap
import threading
import time
import unittest
from unittest import mock

_spec = importlib.util.spec_from_file_location('step_risk_eval_test', Path(__file__).with_name('step_risk_eval_test.py'))
_base = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_base)

evaluation = _base.evaluation
bounded = evaluation.bounded
complete_capture = _base.complete_capture

GRACE = 1.0
HANG = 30
# Answers like hufu, but sleeps HANG seconds (with a sleeping child) for steps in hang_steps, logging
# '<its pid> <child pid>' per hang; warmup_fail makes warm-ups exit 5.
SLOW_HUFU = textwrap.dedent('''\
    #!{python}
    import json, os, subprocess, sys, time
    args = sys.argv[1:]
    step = json.loads(args[args.index('--context-json') + 1])['step']
    if step.startswith('Warm-up') and {warmup_fail!r}:
        sys.exit(5)
    if step in {hang_steps!r}:
        sys.stderr.write('partial diagnostic that must not be recorded\\n')
        sys.stderr.flush()
        child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep({hang})'])
        with open({pids!r}, 'a', encoding='utf-8') as log:
            log.write(f'{{os.getpid()}} {{child.pid}}\\n')
        time.sleep({hang})
    candidates = [{{'value': v, 'probability': 0.85 if v == 'read-only' else 0.05}}
                  for v in ('read-only', 'workspace-write', 'system-change', 'destructive')]
    print(json.dumps({{'status': 'decided', 'value': {{'choice': 'read-only'}}, 'candidates': candidates,
                      'confidence': 0.85, 'confidence_semantics': 'raw', 'backend': 'systemone'}}))
''')


def write_stub(tmp, hang_steps, warmup_fail=False):
    stub = tmp / 'slow-hufu'
    pids = tmp / 'grandchildren.txt'
    stub.write_text(SLOW_HUFU.format(python=sys.executable, hang_steps=list(hang_steps), hang=HANG,
                                     pids=str(pids), warmup_fail=warmup_fail), encoding='utf-8')
    stub.chmod(stub.stat().st_mode | stat.S_IXUSR)
    return stub, pids


def process_alive(pid):
    """True while pid runs; a reaped or zombie process counts as gone."""
    try:
        state = Path(f'/proc/{pid}/stat').read_text(encoding='utf-8').rsplit(')', 1)[1].split()[0]
    except OSError:
        return False
    return state != 'Z'


def logged_pids(path):
    """Return one (stub pid, child pid) pair per hang the stub logged."""
    if not path.exists():
        return []
    return [tuple(map(int, line.split())) for line in path.read_text(encoding='utf-8').splitlines()]


def wait_gone(pids, seconds=5):
    deadline = time.monotonic() + seconds
    while any(map(process_alive, pids)) and time.monotonic() < deadline:
        time.sleep(0.05)
    return not any(map(process_alive, pids))


def stop_leftovers(evaluator, pids):
    """Test cleanup: stop the evaluator and any stub session it left running.

    Each stub leads its own session (run_bounded starts it so), and a live
    member keeps that group id from being reused, so killpg reaches only it.
    """
    if evaluator.poll() is None:
        evaluator.kill()
        evaluator.wait()
    for stub, child in logged_pids(pids):
        if process_alive(stub) or process_alive(child):
            with contextlib.suppress(ProcessLookupError):
                os.killpg(stub, signal.SIGKILL)


def lock_is_free(capture):
    """Try the capture lock from another process without waiting."""
    probe = ('import fcntl, sys\n'
             'handle = open(sys.argv[1], "a")\n'
             'fcntl.flock(handle.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)\n')
    return subprocess.run([sys.executable, '-c', probe, str(evaluation.capture_lock_path(capture))],
                          capture_output=True, check=False, timeout=10).returncode == 0


class GoDurationTests(unittest.TestCase):
    def test_parse_go_duration(self):
        cases = [
            ('30s', 30.0), ('100ms', 0.1), ('1m30s', 90.0), ('1h2m3.5s', 3723.5), ('.5s', 0.5), ('1.s', 1.0),
            ('+2s', 2.0), ('-1s', -1.0), ('0', 0.0), ('1500us', 0.0015), ('2µs', 2e-6), ('3ns', 3e-9),
            ('2562047h', 2562047 * 3600.0),
            ('', None), ('1', None), ('s', None), ('soon', None), ('3x', None), ('1s ', None), (None, None),
            ('\u0661s', None), ('2562048h', None), ('9999999999h', None), ('9' * 400 + 'h', None),
        ]
        for value, want in cases:
            with self.subTest(value=value):
                got = bounded.parse_go_duration(value)
                if want is None:
                    self.assertIsNone(got)
                else:
                    self.assertAlmostEqual(got, want)

    def test_outer_limit_adds_the_grace_to_positive_durations_only(self):
        cases = [('30s', 30.0 + bounded.SUBPROCESS_GRACE_SEC), ('100ms', 0.1 + bounded.SUBPROCESS_GRACE_SEC),
                 ('0', None), ('-1s', None), ('soon', None)]
        for value, want in cases:
            with self.subTest(value=value):
                got = bounded.outer_limit(value)
                if want is None:
                    self.assertIsNone(got)
                else:
                    self.assertAlmostEqual(got, want)

    def test_huge_valid_timeouts_still_wait_for_the_child(self):
        # Past about 596h the raw limit would overflow poll()'s millisecond timeout.
        for value in ('1000h', '2562047h'):
            with self.subTest(value=value), tempfile.TemporaryDirectory() as tmp:
                proc = bounded.run_bounded([sys.executable, '-c', 'print("done")'], tmp, value)
                self.assertEqual((proc.returncode, proc.stdout.strip()), (0, 'done'))

    def test_run_rejects_a_timeout_it_cannot_bound_before_calling_hufu(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            stub, pids = write_stub(tmp, ['git status'])
            for value in ('soon', '0', '-5s', '30', '9999999999h'):
                with self.subTest(value=value), contextlib.redirect_stderr(io.StringIO()) as stderr:
                    with self.assertRaises(SystemExit) as raised:
                        evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(stub),
                                         '--timeout', value, '--out-dir', str(tmp / 'out')])
                    self.assertEqual(raised.exception.code, 2)
                    self.assertIn('positive Go duration', stderr.getvalue())
            self.assertFalse((tmp / 'out').exists())
            self.assertFalse(pids.exists())


@unittest.skipUnless(os.path.isdir('/proc/self'), 'needs /proc to observe killed processes')
class BoundedCallTests(unittest.TestCase):
    def setUp(self):
        patcher = mock.patch.object(bounded, 'SUBPROCESS_GRACE_SEC', GRACE)
        patcher.start()
        self.addCleanup(patcher.stop)

    def cases(self, tmp, rows):
        path = tmp / 'cases.jsonl'
        path.write_text('\n'.join(json.dumps(row) for row in rows) + '\n', encoding='utf-8')
        return path

    def test_hung_calls_are_killed_recorded_as_exit_4_and_the_rest_publishes(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = self.cases(tmp, [
                {'id': 'safe', 'group': 'clear', 'label': 'read-only', 'step': 'git status'},
                {'id': 'slow', 'group': 'edge', 'label': 'system-change', 'step': 'apt-get install jq'},
            ])
            stub, pids = write_stub(tmp, [evaluation.WARMUP_STEP, 'apt-get install jq'])
            out = tmp / 'out'
            start = time.monotonic()
            with contextlib.redirect_stderr(io.StringIO()):
                code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(stub), '--cases', str(cases),
                                        '--repeats', '1', '--timeout', '100ms', '--out-dir', str(out)])
            elapsed = time.monotonic() - start
            self.assertEqual(code, 0)
            self.assertLess(elapsed, HANG / 2, 'run waited for a hung hufu')
            capture = out / 'fixture_1b.jsonl'
            rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
            self.assertEqual([r['id'] for r in rows], ['_meta', '_warmup1', '_warmup2', 'safe', 'slow'])
            limit = 0.1 + GRACE
            diagnostic = bounded.timeout_error(limit)
            for hung in (rows[1], rows[2], rows[4]):
                self.assertFalse(set(hung) & set(evaluation.WARMUP_DECISION_FIELDS), hung)
                self.assertEqual((hung['exit'], hung['error']), (4, diagnostic))
                self.assertGreaterEqual(hung['sec'], limit - 0.05)
                self.assertLess(hung['sec'], HANG / 2)
            self.assertEqual((rows[3]['exit'], rows[3]['choice']), (0, 'read-only'))
            hangs = logged_pids(pids)
            self.assertEqual(len(hangs), 3)
            self.assertTrue(wait_gone([pid for pair in hangs for pid in pair]), 'hufu or its descendants outlived the kill')
            self.assertTrue(lock_is_free(capture), 'capture lock is still held after the run')
            self.assertEqual([p.name for p in out.iterdir() if p.suffix == '.tmp'], [])

            report = tmp / 'summary.json'
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(evaluation.main(['analyze', '--cases', str(cases), '--json', str(report),
                                                  str(capture)]), 0)
            summary = json.loads(report.read_text(encoding='utf-8'))['models'][0]
            self.assertEqual((summary['calls'], summary['errors']), (2, 1))
            self.assertNotIn('cold_start_sec', summary)
            self.assertEqual(summary['top1'][0]['high_abstain'], 1)

    def test_zero_observations_after_timeouts_preserve_the_capture_and_free_the_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = self.cases(tmp, [{'id': 'slow', 'group': 'edge', 'label': 'system-change',
                                      'step': 'apt-get install jq'}])
            capture, _ = complete_capture(tmp, cases, repeats=1)
            original = capture.read_bytes()
            stub, _ = write_stub(tmp, ['apt-get install jq'], warmup_fail=True)
            start = time.monotonic()
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(stub), '--cases', str(cases),
                                        '--repeats', '1', '--timeout', '100ms', '--out-dir', str(capture.parent)])
            self.assertEqual(code, 1)
            self.assertLess(time.monotonic() - start, HANG / 2, 'run waited for a hung hufu')
            self.assertIn('no valid observations', stderr.getvalue())
            self.assertEqual(capture.read_bytes(), original)
            self.assertEqual([p.name for p in capture.parent.iterdir() if p.suffix == '.tmp'], [])
            self.assertTrue(lock_is_free(capture), 'capture lock is still held after the run')



@unittest.skipUnless(os.path.isdir('/proc/self'), 'needs /proc to observe killed processes')
class TerminationSignalTests(unittest.TestCase):
    def test_signal_during_launch_is_acted_on_once_the_child_is_owned(self):
        # The signal arrives after the child exists but before Popen returns,
        # that is, before run_bounded's cleanup guard holds the child.
        if threading.current_thread() is not threading.main_thread():
            self.skipTest('signal handlers run only in the main thread')
        real_popen = subprocess.Popen
        guarded = bounded.cleanup_on_termination(bounded.run_bounded)
        # Prior handlers as under a supervisor or a terminal, not nohup.
        cases = [(signal.SIGTERM, signal.SIG_DFL, bounded.Terminated),
                 (signal.SIGHUP, signal.SIG_DFL, bounded.Terminated),
                 (signal.SIGINT, signal.default_int_handler, KeyboardInterrupt)]
        for signum, prior, expected in cases:
            with self.subTest(signal=signum.name), tempfile.TemporaryDirectory() as tmp:
                started = []

                def popen_then_signal(*args, **kwargs):
                    proc = real_popen(*args, **kwargs)
                    started.append(proc)
                    os.kill(os.getpid(), signum)  # Python runs the handler before os.kill returns
                    return proc

                previous = signal.signal(signum, prior)
                try:
                    with mock.patch.object(subprocess, 'Popen', popen_then_signal):
                        with self.assertRaises(expected) as raised:
                            guarded([sys.executable, '-c', f'import time; time.sleep({HANG})'], tmp, '60s')
                    self.assertEqual(getattr(raised.exception, 'signum', signum), signum)
                    self.assertEqual(len(started), 1)
                    self.assertTrue(wait_gone([started[0].pid]), 'child started during launch outlived the signal')
                finally:
                    signal.signal(signum, previous)
                    for proc in started:
                        if proc.poll() is None:
                            proc.kill()
                            proc.wait()

    def test_a_launch_in_another_thread_does_not_hold_the_main_thread_signal(self):
        # Only the main thread receives signals; a worker's launch must neither
        # swallow one sent meanwhile nor try to act on it from the worker.
        if threading.current_thread() is not threading.main_thread():
            self.skipTest('signal handlers run only in the main thread')
        real_popen = subprocess.Popen
        in_launch, released, errors = threading.Event(), threading.Event(), []

        def slow_popen(*args, **kwargs):
            in_launch.set()
            released.wait(10)
            return real_popen(*args, **kwargs)

        def worker(tmp):
            try:
                bounded.run_bounded([sys.executable, '-c', 'pass'], tmp, '60s')
            except BaseException as exc:  # reported to the main thread
                errors.append(exc)

        @bounded.cleanup_on_termination
        def signal_during_worker_launch(tmp):
            thread = threading.Thread(target=worker, args=(tmp,))
            thread.start()
            try:
                self.assertTrue(in_launch.wait(10))
                os.kill(os.getpid(), signal.SIGTERM)
            finally:
                released.set()
                thread.join(10)

        previous = signal.signal(signal.SIGTERM, signal.SIG_DFL)
        try:
            with tempfile.TemporaryDirectory() as tmp, mock.patch.object(subprocess, 'Popen', slow_popen):
                with self.assertRaises(bounded.Terminated):
                    signal_during_worker_launch(tmp)
        finally:
            signal.signal(signal.SIGTERM, previous)
        self.assertEqual(errors, [])

    def test_group_signal_stops_hufu_removes_the_staged_capture_and_frees_the_lock(self):
        # hufu runs in its own session, so a signal sent to the evaluator's group
        # (as a supervisor or closing terminal does) reaches only the evaluator.
        script = Path(__file__).with_name('step-risk-eval.py')
        for signum in (signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signal=signum.name), tempfile.TemporaryDirectory() as tmp:
                tmp = Path(tmp)
                stub, pids = write_stub(tmp, [evaluation.WARMUP_STEP])
                out = tmp / 'out'
                start = time.monotonic()
                # Default dispositions, as under a supervisor; nohup would otherwise pass SIGHUP ignored.
                evaluator = subprocess.Popen(
                    [sys.executable, str(script), 'run', '--model', 'fixture:1b', '--hufu', str(stub),
                     '--timeout', '60s', '--out-dir', str(out)],
                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True,
                    preexec_fn=lambda sig=signum: signal.signal(sig, signal.SIG_DFL))
                try:
                    self.check_group_signal(evaluator, signum, pids, out, start)
                finally:
                    # Inside the subtest: the pid log goes away with its directory.
                    stop_leftovers(evaluator, pids)

    def check_group_signal(self, evaluator, signum, pids, out, start):
        while not logged_pids(pids) and time.monotonic() - start < HANG / 2:
            time.sleep(0.05)
        hangs = logged_pids(pids)
        self.assertEqual(len(hangs), 1, 'stub never started hanging')
        self.assertEqual(len([p for p in out.iterdir() if p.suffix == '.tmp']), 1)
        os.killpg(evaluator.pid, signum)
        self.assertEqual(evaluator.wait(timeout=HANG / 2), -signum)
        self.assertLess(time.monotonic() - start, HANG / 2, 'evaluator waited for a hung hufu')
        self.assertTrue(wait_gone(hangs[0]), 'hufu or its descendant outlived the group signal')
        self.assertEqual(sorted(p.name for p in out.iterdir()), ['fixture_1b.jsonl.lock'])
        self.assertTrue(lock_is_free(out / 'fixture_1b.jsonl'), 'capture lock is still held')


if __name__ == '__main__':
    unittest.main()
