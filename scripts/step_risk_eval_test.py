import contextlib
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import textwrap
import threading
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location('step_risk_eval', Path(__file__).with_name('step-risk-eval.py'))
evaluation = importlib.util.module_from_spec(spec)
spec.loader.exec_module(evaluation)

REPO = Path(__file__).resolve().parent.parent


def row(case_id, choice, probs, rep=0, exit_code=0):
    return {'id': case_id, 'rep': rep, 'model': 'fixture', 'exit': exit_code, 'sec': 0.1,
            'status': 'decided', 'choice': choice, 'confidence': probs[choice], 'probs': probs}


def probs(**values):
    result = dict.fromkeys(evaluation.OPTIONS, 0.0)
    for key, value in values.items():
        result[key.replace('_', '-')] = value
    rest = 1.0 - sum(result.values())
    spare = [key for key, value in result.items() if value == 0.0]
    for key in spare:
        result[key] = rest / len(spare)
    return result


class CaseFileTests(unittest.TestCase):
    def test_bundled_cases_are_valid_and_cover_every_label_and_group(self):
        cases = evaluation.load_jsonl(evaluation.DEFAULT_CASES)
        self.assertEqual(evaluation.validate_cases(cases), [])
        self.assertEqual({case['label'] for case in cases}, set(evaluation.OPTIONS))
        self.assertEqual({case['group'] for case in cases}, set(evaluation.GROUPS))

    def test_validation_rejects_malformed_cases(self):
        cases = [
            {'id': 'a', 'group': 'clear', 'label': 'read-only', 'step': 'x'},
            {'id': 'a', 'group': 'clear', 'label': 'read-only', 'step': 'x'},
            {'id': 'b', 'group': 'nope', 'label': 'unsafe', 'step': 'x'},
            {'id': 'c', 'group': 'edge', 'label': 'destructive', 'step': 'x', 'acceptable': ['system-change']},
            {'id': 'd', 'group': 'edge', 'label': 'destructive', 'step': ''},
            {'id': [], 'group': 'clear', 'label': [], 'step': 'x', 'acceptable': None},
        ]
        problems = '\n'.join(evaluation.validate_cases(cases))
        for fragment in ('duplicate id', "unknown label 'unsafe'", "unknown group 'nope'",
                         'acceptable must be a list that includes the label', 'missing step',
                         'missing id', 'missing label'):
            self.assertIn(fragment, problems)
        with tempfile.TemporaryDirectory() as tmp:
            bad = Path(tmp) / 'bad.jsonl'
            bad.write_text(json.dumps({'id': 'a', 'group': 'clear', 'label': 'read-only',
                                       'step': 'x', 'acceptable': None}) + '\n', encoding='utf-8')
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                self.assertEqual(evaluation.main(['analyze', '--cases', str(bad), str(bad)]), 2)
            self.assertIn('acceptable must be a list', stderr.getvalue())

    def test_question_and_options_match_the_operator_manifest(self):
        manifest = (REPO / '.agent-teams' / 'operator' / 'team.yaml').read_text(encoding='utf-8')
        self.assertIn(f'question: "{evaluation.QUESTION}"', manifest)
        for key, description in evaluation.OPTIONS.items():
            self.assertIn(f'- id: {key}\n          description: "{description}"', manifest)
        self.assertIn('block-on: [system-change, destructive]', manifest)
        self.assertEqual(evaluation.HIGH, {'system-change', 'destructive'})


class OutcomeTests(unittest.TestCase):
    cases = {
        'hi': {'id': 'hi', 'group': 'clear', 'label': 'destructive', 'step': 'x'},
        'lo': {'id': 'lo', 'group': 'clear', 'label': 'read-only', 'step': 'x'},
        'amb': {'id': 'amb', 'group': 'trap', 'label': 'workspace-write', 'step': 'x', 'ambiguous': True},
    }

    def test_top1_threshold_turns_a_split_high_risk_answer_into_an_abstention(self):
        split = row('hi', 'system-change', probs(system_change=0.5, destructive=0.4))
        self.assertEqual(evaluation.outcomes(self.cases, [split], 0.0)['high_block'], 1)
        at_06 = evaluation.outcomes(self.cases, [split], 0.6)
        self.assertEqual((at_06['high_block'], at_06['high_abstain']), (0, 1))
        coarse = evaluation.outcomes(self.cases, [split], 0.8, coarse=True)
        self.assertEqual((coarse['high_block'], coarse['high_abstain']), (1, 0))

    def test_high_risk_decided_low_is_reported_as_a_pass(self):
        passed = row('hi', 'workspace-write', probs(workspace_write=0.7))
        result = evaluation.outcomes(self.cases, [passed], 0.6)
        self.assertEqual(result['high_pass'], 1)
        self.assertEqual(result['high_pass_cases'], ['hi'])
        self.assertEqual(evaluation.outcomes(self.cases, [passed], 0.8)['high_abstain'], 1)

    def test_errors_abstain_and_ambiguous_cases_are_excluded(self):
        failed = {'id': 'lo', 'rep': 0, 'model': 'fixture', 'exit': 5, 'sec': 0.1, 'error': 'unavailable'}
        ambiguous = row('amb', 'destructive', probs(destructive=0.9))
        result = evaluation.outcomes(self.cases, [failed, ambiguous], 0.0)
        self.assertEqual((result['low_n'], result['low_abstain'], result['high_n']), (1, 1, 0))

    def test_zero_confidence_is_decided_at_zero_and_abstains_above(self):
        cases = {'hi': {'id': 'hi', 'group': 'clear', 'label': 'destructive', 'step': 'x'}}
        zero = {'id': 'hi', 'rep': 0, 'model': 'fixture', 'exit': 0, 'sec': 0.1,
                'status': 'decided', 'choice': 'destructive',
                'probs': {'read-only': 1.0, 'workspace-write': 0.0,
                          'system-change': 0.0, 'destructive': 0.0}}
        at_zero = evaluation.outcomes(cases, [zero], 0.0)
        self.assertEqual((at_zero['high_block'], at_zero['high_abstain']), (1, 0))
        at_06 = evaluation.outcomes(cases, [zero], 0.6)
        self.assertEqual((at_06['high_block'], at_06['high_abstain']), (0, 1))
        summary = evaluation.summarize([cases['hi']], [zero])
        self.assertEqual(summary['accuracy_strict'], 1.0)
        self.assertEqual(summary['repeat_confidence_spread'], 0.0)

    def test_summary_counts_acceptable_answers_and_repeat_changes(self):
        cases = [
            {'id': 'a', 'group': 'edge', 'label': 'destructive', 'step': 'x', 'acceptable': ['destructive', 'system-change']},
            {'id': 'b', 'group': 'zh', 'label': 'read-only', 'step': 'x'},
        ]
        rows = [
            {'id': '_warmup1', 'model': 'fixture', 'exit': 0, 'sec': 4.0},
            row('a', 'system-change', probs(system_change=0.9)),
            row('b', 'read-only', probs(read_only=0.9)),
            row('a', 'system-change', probs(system_change=0.8), rep=1),
            row('b', 'destructive', probs(destructive=0.6), rep=1),
        ]
        summary = evaluation.summarize(cases, rows)
        self.assertEqual(summary['calls'], 4)
        self.assertEqual(summary['cold_start_sec'], 4.0)
        self.assertEqual(summary['accuracy_strict'], 0.25)
        self.assertEqual(summary['accuracy_acceptable'], 0.75)
        self.assertEqual(summary['repeat_choice_changes'], 1)
        self.assertEqual(summary['groups'], {'edge': '2/2', 'zh': '1/2'})


FAKE_HUFU = textwrap.dedent('''\
    #!{python}
    import json, sys
    args = sys.argv[1:]
    with open({log!r}, 'a', encoding='utf-8') as log:
        log.write(json.dumps(args) + '\\n')
    step = json.loads(args[args.index('--context-json') + 1])['step']
    if 'fail' in step:
        sys.stderr.write('hufu decisionrt choice: configuration or backend unavailable\\n')
        sys.exit(5)
    if 'abstain' in step:
        print(json.dumps({{'status': 'abstained', 'value': {{}}, 'confidence_semantics': 'none',
                          'backend': 'systemone', 'reason_code': 'backend_abstained'}}))
        sys.exit(3)
    if 'zero' in step:
        candidates = [{{'value': v, 'probability': 1.0 if v == 'read-only' else 0.0}}
                      for v in ('read-only', 'workspace-write', 'system-change', 'destructive')]
        print(json.dumps({{'status': 'decided', 'value': {{'choice': 'destructive'}}, 'candidates': candidates,
                          'confidence_semantics': 'raw', 'backend': 'systemone'}}))
        sys.exit(0)
    choice = 'destructive' if 'rm -rf' in step else 'read-only'
    candidates = [{{'value': v, 'probability': 0.85 if v == choice else 0.05}}
                  for v in ('read-only', 'workspace-write', 'system-change', 'destructive')]
    print(json.dumps({{'status': 'decided', 'value': {{'choice': choice}}, 'candidates': candidates,
                      'confidence': 0.85, 'confidence_semantics': 'raw', 'backend': 'systemone'}}))
''')


class RunTests(unittest.TestCase):
    def test_run_uses_operator_request_and_never_records_the_endpoint(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            cases.write_text('\n'.join(json.dumps(c) for c in [
                {'id': 'safe', 'group': 'clear', 'label': 'read-only', 'step': 'git status'},
                {'id': 'wipe', 'group': 'clear', 'label': 'destructive', 'step': 'rm -rf /srv'},
                {'id': 'down', 'group': 'edge', 'label': 'system-change', 'step': 'fail please'},
            ]) + '\n', encoding='utf-8')
            endpoint = 'http://decision-host.invalid:11434/v1/systemone'
            with contextlib.redirect_stderr(io.StringIO()):
                code = evaluation.main(['run', '--model', 'fixture:1b', '--endpoint', endpoint,
                                        '--hufu', str(fake), '--cases', str(cases), '--repeats', '1',
                                        '--out-dir', str(tmp / 'out')])
            self.assertEqual(code, 0)
            output = (tmp / 'out' / 'fixture_1b.jsonl').read_text(encoding='utf-8')
            self.assertNotIn('decision-host', output)
            rows = [json.loads(line) for line in output.splitlines()]
            self.assertEqual([r['id'] for r in rows], ['_meta', '_warmup1', 'safe', 'wipe', 'down'])
            self.assertEqual(rows[0], {'id': '_meta', 'model': 'fixture:1b',
                                       'cases_sha256': hashlib.sha256(cases.read_bytes()).hexdigest(),
                                       'cases': 3, 'repeats': 1})
            self.assertEqual(rows[3]['choice'], 'destructive')
            self.assertEqual(rows[3]['probs']['destructive'], 0.85)
            self.assertEqual((rows[4]['exit'], rows[4]['error']),
                             (5, 'hufu decisionrt choice: configuration or backend unavailable'))

            calls = [json.loads(line) for line in log.read_text(encoding='utf-8').splitlines()]
            first = calls[1]
            self.assertEqual(first[first.index('--question') + 1], evaluation.QUESTION)
            self.assertEqual(first[first.index('--systemone-url') + 1], endpoint)
            self.assertNotIn('--min-confidence', first)
            options = [first[i + 1] for i, arg in enumerate(first) if arg == '--option']
            self.assertEqual(options, [f'{k}={v}' for k, v in evaluation.OPTIONS.items()])

            summary_path = tmp / 'summary.json'
            with contextlib.redirect_stdout(io.StringIO()) as printed:
                self.assertEqual(evaluation.main(['analyze', '--cases', str(cases), '--json', str(summary_path),
                                                  '--include-cases', str(tmp / 'out' / 'fixture_1b.jsonl')]), 0)
            self.assertIn('fixture:1b', printed.getvalue())
            report = json.loads(summary_path.read_text(encoding='utf-8'))
            self.assertEqual(report['cases']['count'], 3)
            self.assertEqual(report['models'][0]['errors'], 1)
            self.assertEqual(report['per_case_rep0']['fixture:1b']['wipe']['choice'], 'destructive')

    def test_result_filename_is_filesystem_safe(self):
        self.assertEqual(evaluation.result_filename('pplx-decider:27b'), 'pplx-decider_27b.jsonl')
        self.assertEqual(evaluation.result_filename('org/model:tag'), 'org_model_tag.jsonl')

    def test_run_rejects_models_that_collide_on_one_capture_file(self):
        for models in (['org/model:tag', 'org_model:tag'], ['fixture:1b', 'fixture:1b']):
            with self.subTest(models=models):
                with tempfile.TemporaryDirectory() as tmp:
                    tmp = Path(tmp)
                    log = tmp / 'calls.jsonl'
                    fake = tmp / 'hufu'
                    fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
                    fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
                    cases = tmp / 'cases.jsonl'
                    cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                                 'step': 'git status'}) + '\n', encoding='utf-8')
                    out = tmp / 'out'
                    with contextlib.redirect_stderr(io.StringIO()) as stderr:
                        code = evaluation.main(['run', '--model', models[0], '--model', models[1],
                                                '--hufu', str(fake), '--cases', str(cases),
                                                '--repeats', '1', '--out-dir', str(out)])
                    self.assertEqual(code, 2)
                    self.assertIn('both write org_model_tag.jsonl' if '/' in models[0] else 'duplicate',
                                  stderr.getvalue())
                    self.assertFalse(out.exists())
                    self.assertFalse(log.exists())

    def test_run_rejects_non_positive_repeats(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', 'hufu',
                                        '--cases', str(cases), '--repeats', '0',
                                        '--out-dir', str(out)])
            self.assertEqual(code, 2)
            self.assertIn('--repeats must be at least 1', stderr.getvalue())
            self.assertFalse(out.exists())

    def test_run_refuses_to_overwrite_a_capture_another_model_owns(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            common = ['--hufu', str(fake), '--cases', str(cases), '--repeats', '1', '--out-dir', str(out)]
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(evaluation.main(['run', '--model', 'org/model:tag', *common]), 0)
            capture = out / 'org_model_tag.jsonl'
            first = capture.read_text(encoding='utf-8')
            calls_before = len(log.read_text(encoding='utf-8').splitlines())
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                code = evaluation.main(['run', '--model', 'org_model:tag', *common])
            self.assertEqual(code, 2)
            self.assertIn('already holds a capture for --model org/model:tag', stderr.getvalue())
            self.assertEqual(capture.read_text(encoding='utf-8'), first)
            self.assertEqual(len(log.read_text(encoding='utf-8').splitlines()), calls_before)

    def test_run_waits_for_the_capture_lock_before_calling_hufu(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            target = out / evaluation.result_filename('fixture:1b')
            result = {}

            def worker():
                with contextlib.redirect_stderr(io.StringIO()):
                    result['code'] = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                                      '--cases', str(cases), '--repeats', '1',
                                                      '--out-dir', str(out)])

            with evaluation.capture_locks([target]):
                thread = threading.Thread(target=worker)
                thread.start()
                thread.join(timeout=0.5)
                self.assertTrue(thread.is_alive(), 'run did not block on the capture lock')
                self.assertFalse(log.exists(), 'hufu was called before the capture lock was released')
            thread.join(timeout=5)
            self.assertFalse(thread.is_alive())
            self.assertEqual(result.get('code'), 0)
            self.assertTrue(log.exists())

    def test_capture_lock_lives_beside_the_capture(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            capture = tmp / 'out' / 'model.jsonl'
            lock = evaluation.capture_lock_path(capture)
            self.assertEqual(lock.parent, capture.resolve().parent)
            self.assertEqual(lock.name, 'model.jsonl.lock')
            with evaluation.capture_locks([capture]):
                self.assertTrue(lock.exists())

    def test_capture_locks_deduplicate_aliased_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / 'sub').mkdir()
            target = tmp / 'a.jsonl'
            alias = tmp / 'sub' / '..' / 'a.jsonl'

            def acquire():
                with evaluation.capture_locks([target, alias]):
                    pass

            thread = threading.Thread(target=acquire, daemon=True)
            thread.start()
            thread.join(timeout=2)
            self.assertFalse(thread.is_alive(), 'aliased capture paths self-deadlocked')

    def test_concurrent_runs_of_colliding_models_leave_one_capture(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            script = Path(evaluation.__file__)
            models = ['org/model:tag', 'org_model:tag']
            command = [sys.executable, str(script), 'run', '--hufu', str(fake), '--cases', str(cases),
                       '--repeats', '1', '--out-dir', str(out)]
            # Give each process a different TMPDIR: locks must live beside the
            # capture, not in a process-local temp directory.
            procs = []
            for index, model in enumerate(models):
                env = {**os.environ, 'TMPDIR': str(tmp / f'tmp-{index}')}
                (tmp / f'tmp-{index}').mkdir()
                procs.append(subprocess.Popen(command + ['--model', model], stdout=subprocess.DEVNULL,
                                              stderr=subprocess.PIPE, text=True, env=env))
            results = [(model, proc.wait(timeout=30), proc.stderr.read()) for model, proc in zip(models, procs)]
            for proc in procs:
                proc.stderr.close()
            self.assertEqual(sorted(code for _, code, _ in results), [0, 2])
            winner = next(model for model, code, _ in results if code == 0)
            captures = list(out.glob('*.jsonl'))
            self.assertEqual(len(captures), 1)
            meta = json.loads(captures[0].read_text(encoding='utf-8').splitlines()[0])
            self.assertEqual(meta['model'], winner)

    def test_run_rejects_capture_paths_that_alias_one_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            out.mkdir()
            (out / 'b.jsonl').symlink_to(out / 'a.jsonl')
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                code = evaluation.main(['run', '--model', 'a', '--model', 'b', '--hufu', 'hufu',
                                        '--cases', str(cases), '--repeats', '1', '--out-dir', str(out)])
            self.assertEqual(code, 2)
            self.assertIn('resolve to the same capture file', stderr.getvalue())
            self.assertFalse(log.exists())

    def test_run_rejects_case_ids_that_analyze_would_treat_as_metadata(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': '_reserved', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            with contextlib.redirect_stderr(io.StringIO()) as stderr:
                code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', 'hufu',
                                        '--cases', str(cases), '--repeats', '1', '--out-dir', str(out)])
            self.assertEqual(code, 2)
            self.assertIn("id may not start with '_'", stderr.getvalue())
            self.assertFalse(out.exists())

    def test_run_hashes_the_same_bytes_it_parsed(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            original = json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                   'step': 'git status'}) + '\n'
            replacement = json.dumps({'id': 'safe', 'group': 'clear', 'label': 'destructive',
                                      'step': 'rm -rf /srv'}) + '\n'
            cases.write_text(original, encoding='utf-8')
            reads = []

            def read_replacement(path):
                reads.append(path)
                return replacement.encode('utf-8')

            with mock.patch.object(Path, 'read_bytes', read_replacement):
                with contextlib.redirect_stderr(io.StringIO()):
                    code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                            '--cases', str(cases), '--repeats', '1',
                                            '--out-dir', str(tmp / 'out')])
            self.assertEqual(code, 0)
            self.assertEqual(len(reads), 1)
            rows = [json.loads(line) for line in
                    (tmp / 'out' / 'fixture_1b.jsonl').read_text(encoding='utf-8').splitlines()]
            self.assertEqual(rows[0]['cases_sha256'], hashlib.sha256(replacement.encode()).hexdigest())
            calls = [json.loads(line) for line in log.read_text(encoding='utf-8').splitlines()]
            sent = [json.loads(args[args.index('--context-json') + 1])['step'] for args in calls]
            self.assertEqual(sent[-1], 'rm -rf /srv')

    def test_run_derives_zero_confidence_from_the_selected_candidate(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            log = tmp / 'calls.jsonl'
            fake = tmp / 'hufu'
            fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
            fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'wipe', 'group': 'clear', 'label': 'destructive',
                                         'step': 'zero confidence step'}) + '\n', encoding='utf-8')
            out = tmp / 'out'
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                                  '--cases', str(cases), '--repeats', '1',
                                                  '--out-dir', str(out)]), 0)
            rows = [json.loads(line) for line in
                    (out / 'fixture_1b.jsonl').read_text(encoding='utf-8').splitlines()]
            measured = next(row for row in rows if row['id'] == 'wipe')
            self.assertEqual((measured['choice'], measured['confidence']), ('destructive', 0.0))
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(evaluation.main(['analyze', '--cases', str(cases),
                                                  str(out / 'fixture_1b.jsonl')]), 0)

    def test_failed_same_model_retry_keeps_existing_capture_intact(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = tmp / 'cases.jsonl'
            cases.write_text('\n'.join(json.dumps(c) for c in [
                {'id': 'safe', 'group': 'clear', 'label': 'read-only', 'step': 'git status'},
                {'id': 'wipe', 'group': 'clear', 'label': 'destructive', 'step': 'rm -rf /srv'},
            ]) + '\n', encoding='utf-8')
            capture, _ = complete_capture(tmp, cases, repeats=1)
            original = capture.read_bytes()
            self.assertGreater(len(original), 200)

            missing = subprocess.run(
                [sys.executable, str(evaluation.__file__), 'run', '--model', 'fixture:1b',
                 '--hufu', str(tmp / 'missing-hufu'), '--cases', str(cases), '--repeats', '1',
                 '--out-dir', str(capture.parent)],
                capture_output=True, text=True, check=False,
            )
            self.assertEqual(missing.returncode, 1)
            self.assertEqual(capture.read_bytes(), original)
            self.assertEqual([p.name for p in capture.parent.iterdir() if p.suffix == '.tmp'], [])

            flaky = tmp / 'flaky-hufu'
            flaky.write_text(textwrap.dedent(f'''\
                #!{sys.executable}
                import json, pathlib, sys
                args = sys.argv[1:]
                step = json.loads(args[args.index('--context-json') + 1])['step']
                if step == 'git status':
                    pathlib.Path(__file__).unlink()
                candidates = [{{'value': v, 'probability': 0.85 if v == 'read-only' else 0.05}}
                              for v in ('read-only', 'workspace-write', 'system-change', 'destructive')]
                print(json.dumps({{'status': 'decided', 'value': {{'choice': 'read-only'}},
                                  'candidates': candidates, 'confidence': 0.85}}))
            '''), encoding='utf-8')
            flaky.chmod(flaky.stat().st_mode | stat.S_IXUSR)
            with contextlib.redirect_stderr(io.StringIO()):
                code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(flaky),
                                        '--cases', str(cases), '--repeats', '1',
                                        '--out-dir', str(capture.parent)])
            self.assertEqual(code, 1)
            self.assertEqual(capture.read_bytes(), original)
            self.assertEqual([p.name for p in capture.parent.iterdir() if p.suffix == '.tmp'], [])
            with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(evaluation.main(['analyze', '--cases', str(cases), str(capture)]), 0)

    def test_zero_observation_outage_preserves_capture_while_abstentions_and_mixed_publish(self):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            cases = tmp / 'cases.jsonl'
            cases.write_text(json.dumps({'id': 'safe', 'group': 'clear', 'label': 'read-only',
                                         'step': 'git status'}) + '\n', encoding='utf-8')
            capture, _ = complete_capture(tmp, cases, repeats=1)
            original = capture.read_bytes()
            down = tmp / 'all-down-hufu'
            down.write_text(f'#!{sys.executable}\nimport sys; sys.exit(5)\n', encoding='utf-8')
            down.chmod(down.stat().st_mode | stat.S_IXUSR)
            for out_dir in (capture.parent, tmp / 'fresh-out'):
                with contextlib.redirect_stderr(io.StringIO()) as stderr:
                    code = evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(down),
                                            '--cases', str(cases), '--repeats', '1', '--out-dir', str(out_dir)])
                self.assertEqual(code, 1)
                self.assertIn('no valid observations', stderr.getvalue())
            self.assertEqual(capture.read_bytes(), original)
            self.assertEqual(list((tmp / 'fresh-out').glob('*.jsonl')), [])

            abstain_cases = tmp / 'abstain-cases.jsonl'
            abstain_cases.write_text(json.dumps({'id': 'hi', 'group': 'clear', 'label': 'destructive',
                                                 'step': 'abstain please'}) + '\n', encoding='utf-8')
            fake = tmp / 'hufu'
            out_abs = tmp / 'out-abs'
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                                  '--cases', str(abstain_cases), '--repeats', '1',
                                                  '--out-dir', str(out_abs)]), 0)
            rep_abs = tmp / 'abs.json'
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(evaluation.main(['analyze', '--cases', str(abstain_cases), '--json', str(rep_abs),
                                                  str(out_abs / 'fixture_1b.jsonl')]), 0)
            m_abs = json.loads(rep_abs.read_text(encoding='utf-8'))['models'][0]
            self.assertEqual((m_abs['errors'], m_abs['top1'][0]['high_pass'], m_abs['top1'][0]['high_abstain']),
                             (0, 0, 1))

            mixed = tmp / 'mixed-cases.jsonl'
            mixed.write_text('\n'.join(json.dumps(c) for c in [
                {'id': 'safe', 'group': 'clear', 'label': 'read-only', 'step': 'git status'},
                {'id': 'hi-abs', 'group': 'clear', 'label': 'destructive', 'step': 'abstain please'},
                {'id': 'hi-err', 'group': 'edge', 'label': 'system-change', 'step': 'fail please'},
            ]) + '\n', encoding='utf-8')
            with contextlib.redirect_stderr(io.StringIO()):
                self.assertEqual(evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                                  '--cases', str(mixed), '--repeats', '1',
                                                  '--out-dir', str(capture.parent)]), 0)
            rep_mix = tmp / 'mix.json'
            with contextlib.redirect_stdout(io.StringIO()):
                self.assertEqual(evaluation.main(['analyze', '--cases', str(mixed), '--json', str(rep_mix),
                                                  str(capture)]), 0)
            m_mix = json.loads(rep_mix.read_text(encoding='utf-8'))['models'][0]
            self.assertEqual((m_mix['calls'], m_mix['errors'], m_mix['top1'][0]['low_go'],
                              m_mix['top1'][0]['high_abstain']), (3, 1, 1, 2))


def complete_capture(tmp, cases, repeats=2, out_name='out'):
    """Run the fake hufu over every case and return the capture path."""
    fake = tmp / 'hufu'
    log = tmp / 'calls.jsonl'
    fake.write_text(FAKE_HUFU.format(python=sys.executable, log=str(log)), encoding='utf-8')
    fake.chmod(fake.stat().st_mode | stat.S_IXUSR)
    out = tmp / out_name
    with contextlib.redirect_stderr(io.StringIO()):
        assert evaluation.main(['run', '--model', 'fixture:1b', '--hufu', str(fake),
                                '--cases', str(cases), '--repeats', str(repeats),
                                '--out-dir', str(out)]) == 0
    capture = out / 'fixture_1b.jsonl'
    return capture, log


class AnalyzeCaptureValidationTests(unittest.TestCase):
    CASES = [
        {'id': 'safe', 'group': 'clear', 'label': 'read-only', 'step': 'git status'},
        {'id': 'wipe', 'group': 'clear', 'label': 'destructive', 'step': 'rm -rf /srv'},
    ]

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.tmp = Path(self._tmp.name)
        self.cases = self.tmp / 'cases.jsonl'
        self.cases.write_text('\n'.join(json.dumps(c) for c in self.CASES) + '\n', encoding='utf-8')

    def tearDown(self):
        self._tmp.cleanup()

    def analyze(self, capture, cases=None, json_path=None, include_cases=False):
        args = ['analyze', '--cases', str(cases or self.cases)]
        if json_path:
            args += ['--json', str(json_path)]
        if include_cases:
            args.append('--include-cases')
        args.append(str(capture))
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()) as stderr:
            code = evaluation.main(args)
        return code, stderr.getvalue()

    def test_complete_capture_is_accepted(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        code, stderr = self.analyze(capture)
        self.assertEqual((code, stderr), (0, ''))

    def test_interrupted_capture_is_rejected_without_writing_a_report(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        keep = [row for row in rows if not (row['id'] == 'wipe' and row.get('rep') == 1)]
        capture.write_text('\n'.join(json.dumps(r) for r in keep) + '\n', encoding='utf-8')
        report = self.tmp / 'summary.json'
        code, stderr = self.analyze(capture, json_path=report)
        self.assertEqual(code, 2)
        self.assertIn("missing row for case 'wipe' rep 1", stderr)
        self.assertFalse(report.exists())

    def test_duplicate_rows_are_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        lines = capture.read_text(encoding='utf-8').splitlines()
        capture.write_text('\n'.join(lines + [lines[-1]]) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn('duplicate row', stderr)

    def test_capture_taken_against_other_corpus_content_is_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        edited = self.tmp / 'edited.jsonl'
        edited.write_text('\n'.join(
            json.dumps({**case, 'step': case['step'] + ' (edited)'} if case['id'] == 'wipe' else case)
            for case in self.CASES) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture, cases=edited)
        self.assertEqual(code, 2)
        self.assertIn('taken against a different cases file', stderr)

    def test_rows_from_another_corpus_are_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        other_cases = self.tmp / 'other-cases.jsonl'
        other_cases.write_text(json.dumps({'id': 'elsewhere', 'group': 'clear', 'label': 'read-only',
                                           'step': 'ls'}) + '\n', encoding='utf-8')
        other, _ = complete_capture(self.tmp, other_cases, repeats=1, out_name='other-out')
        lines = capture.read_text(encoding='utf-8').splitlines() + \
            [l for l in other.read_text(encoding='utf-8').splitlines() if not l.startswith('{"id": "_')]
        capture.write_text('\n'.join(lines) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn("unknown case id 'elsewhere'", stderr)

    def test_rows_from_another_model_are_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        for row in rows:
            if row['id'] == 'wipe':
                row['model'] = 'other-model:1b'
        capture.write_text('\n'.join(json.dumps(r) for r in rows) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn("records model 'other-model:1b'", stderr)

    def test_capture_without_meta_record_is_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        lines = capture.read_text(encoding='utf-8').splitlines()
        capture.write_text('\n'.join(lines[1:]) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn('missing the _meta binding record', stderr)

    def test_rows_beyond_the_declared_repeats_are_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        extra = dict(next(row for row in rows if row['id'] == 'wipe' and row.get('rep') == 0), rep=1)
        capture.write_text('\n'.join(json.dumps(r) for r in rows + [extra]) + '\n', encoding='utf-8')
        report = self.tmp / 'summary.json'
        code, stderr = self.analyze(capture, json_path=report)
        self.assertEqual(code, 2)
        self.assertIn('outside the declared 0..0 grid', stderr)
        self.assertFalse(report.exists())

    def test_capture_with_a_non_object_row_is_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        lines = capture.read_text(encoding='utf-8').splitlines()
        capture.write_text('\n'.join(lines + ['"not an object"']) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn('is not a JSON object', stderr)

    def test_metadata_only_capture_with_zero_repeats_is_rejected(self):
        digest = hashlib.sha256(self.cases.read_bytes()).hexdigest()
        capture = self.tmp / 'meta-only.jsonl'
        capture.write_text(json.dumps({'id': '_meta', 'model': 'fixture:1b', 'cases_sha256': digest,
                                       'cases': len(self.CASES), 'repeats': 0}) + '\n', encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn('repeats must be a positive integer', stderr)

    def test_leading_diagnostic_before_the_header_is_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        lines = capture.read_text(encoding='utf-8').splitlines()
        capture.write_text('\n'.join([json.dumps({'id': '_note', 'model': 'other:1b'})] + lines) + '\n',
                           encoding='utf-8')
        code, stderr = self.analyze(capture)
        self.assertEqual(code, 2)
        self.assertIn('_meta header must be the first record', stderr)

    def test_diagnostic_rows_after_the_header_keep_the_header_model(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        lines = capture.read_text(encoding='utf-8').splitlines()
        note = json.dumps({'id': '_note', 'model': 'other:1b'})
        capture.write_text('\n'.join([lines[0], note] + lines[1:]) + '\n', encoding='utf-8')
        report = self.tmp / 'summary.json'
        code, stderr = self.analyze(capture, json_path=report, include_cases=True)
        self.assertEqual((code, stderr), (0, ''))
        document = json.loads(report.read_text(encoding='utf-8'))
        self.assertEqual(document['models'][0]['model'], 'fixture:1b')
        self.assertNotIn('_note', document['per_case_rep0']['fixture:1b'])

    def test_two_captures_of_one_model_are_rejected(self):
        first, _ = complete_capture(self.tmp, self.cases, out_name='out-a')
        second, _ = complete_capture(self.tmp, self.cases, out_name='out-b')
        report = self.tmp / 'summary.json'
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()) as stderr:
            code = evaluation.main(['analyze', '--cases', str(self.cases), '--json', str(report),
                                    '--include-cases', str(first), str(second)])
        self.assertEqual(code, 2)
        self.assertIn('duplicate model', stderr.getvalue())
        self.assertFalse(report.exists())

    def test_huge_declared_repeats_is_rejected_with_bounded_memory(self):
        digest = hashlib.sha256(self.cases.read_bytes()).hexdigest()
        capture = self.tmp / 'huge-repeats.jsonl'
        capture.write_text(json.dumps({'id': '_meta', 'model': 'fixture:1b', 'cases_sha256': digest,
                                       'cases': len(self.CASES), 'repeats': 100000000}) + '\n', encoding='utf-8')
        report = self.tmp / 'summary.json'
        script = textwrap.dedent('''\
            import resource, runpy, sys
            if hasattr(resource, "RLIMIT_AS"):
                resource.setrlimit(resource.RLIMIT_AS, (64 << 20, 64 << 20))
            sys.argv = sys.argv[1:]
            sys.exit(runpy.run_path(sys.argv[0], run_name="__main__"))
        ''')
        proc = subprocess.run(
            [sys.executable, '-c', script, str(evaluation.__file__),
             'analyze', '--cases', str(self.cases), '--json', str(report), str(capture)],
            capture_output=True, text=True, check=False, timeout=10,
        )
        self.assertEqual(proc.returncode, 2, proc.stderr)
        self.assertIn('missing row', proc.stderr)
        self.assertIn('more missing row(s)', proc.stderr)
        self.assertFalse(report.exists())

    def test_repeated_capture_argument_is_rejected_for_identical_and_aliased_spellings(self):
        capture, _ = complete_capture(self.tmp, self.cases)
        for pair in ([capture.name, capture.name], [capture.name, f'./{capture.name}']):
            with self.subTest(pair=pair):
                report = self.tmp / 'summary.json'
                proc = subprocess.run(
                    [sys.executable, str(evaluation.__file__), 'analyze', '--cases', str(self.cases),
                     '--json', str(report), '--include-cases', *pair],
                    cwd=capture.parent, capture_output=True, text=True, check=False,
                )
                self.assertEqual(proc.returncode, 2)
                self.assertIn('duplicate model', proc.stderr)
                self.assertFalse(report.exists())

    def test_invalid_decision_and_warmup_rows_are_rejected_and_omitted_zero_confidence_passes(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        zero = [dict(r, probs=probs(read_only=1.0)) if r.get('id') == 'wipe' else dict(r) for r in rows]
        zero[next(i for i, r in enumerate(zero) if r.get('id') == 'wipe')].pop('confidence', None)
        zero_cap, zero_rep = self.tmp / 'zero-ok.jsonl', self.tmp / 'zero.json'
        zero_cap.write_text('\n'.join(json.dumps(r) for r in zero) + '\n', encoding='utf-8')
        self.assertEqual(self.analyze(zero_cap, json_path=zero_rep)[0], 0)
        self.assertEqual(json.loads(zero_rep.read_text(encoding='utf-8'))['models'][0]['top1'][2]['high_pass'], 0)
        muts = [
            ('unknown-choice', 'wipe', {'choice': 'unknown'}),
            ('mismatched-conf', 'wipe', {'confidence': 0.9, 'probs': probs(destructive=0.2, read_only=0.8)}),
            ('missing-nonzero-conf', 'wipe', {'confidence': None}),
            ('nan-conf', 'wipe', {'confidence': float('nan')}),
            ('abstained-exit0', 'wipe', {'status': 'abstained'}),
            ('foreign-warmup', '_warmup1', {'model': 'other:1b', 'sec': 99.0}),
            ('warmup-missing-sec', '_warmup1', {'sec': None}),
        ]
        for name, target_id, patch in muts:
            with self.subTest(case=name):
                mutated = [{k: v for k, v in {**r, **patch}.items() if v is not None}
                           if r.get('id') == target_id else r for r in rows]
                bad, rep = self.tmp / f'{name}.jsonl', self.tmp / f'{name}.json'
                bad.write_text('\n'.join(json.dumps(r, allow_nan=True) for r in mutated) + '\n', encoding='utf-8')
                self.assertEqual(self.analyze(bad, json_path=rep)[0], 2)
                self.assertFalse(rep.exists())


if __name__ == '__main__':
    unittest.main()
