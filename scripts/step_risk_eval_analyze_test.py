import contextlib
import hashlib
import importlib.util
import io
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import textwrap
import unittest

_spec = importlib.util.spec_from_file_location('step_risk_eval_test', Path(__file__).with_name('step_risk_eval_test.py'))
_base = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_base)

evaluation = _base.evaluation
probs = _base.probs
complete_capture = _base.complete_capture


def _reject_nan_constant(constant):
    raise ValueError(f'non-standard JSON constant: {constant}')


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

    def _seed_valid_report(self, name='summary.json'):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1, out_name='seed-out')
        report = self.tmp / name
        code, stderr = self.analyze(capture, json_path=report)
        self.assertEqual((code, stderr), (0, ''))
        return report, report.read_bytes()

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

    def test_invalid_warmup_ids_or_decision_fields_are_rejected(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        muts = [
            ('fake-warmup-id', {'id': '_warmupFake'}, 'invalid warm-up id'),
            ('contradictory-status', {'status': 'abstained'}, "exit 0 requires status 'decided'"),
            ('overflowing-confidence', {'confidence': 10 ** 400}, 'confidence disagrees'),
        ]
        for name, patch, fragment in muts:
            with self.subTest(case=name):
                mutated = [dict(r, **patch) if r.get('id') == '_warmup1' else r for r in rows]
                bad, rep = self.tmp / f'{name}.jsonl', self.tmp / f'{name}.json'
                bad.write_text('\n'.join(json.dumps(r) for r in mutated) + '\n', encoding='utf-8')
                code, stderr = self.analyze(bad, json_path=rep)
                self.assertEqual(code, 2)
                self.assertIn(fragment, stderr)
                self.assertFalse(rep.exists())

    def test_legacy_timing_only_warmup_supplies_first_attempt_cold_start(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        meta = rows[0]
        measured = [r for r in rows if not r['id'].startswith('_')]
        rebuilt = [meta,
                   {'id': '_warmup2', 'model': 'fixture:1b', 'exit': 0, 'sec': 99.0},
                   {'id': '_warmup1', 'model': 'fixture:1b', 'exit': 0, 'sec': 4.0}] + measured
        legacy = self.tmp / 'legacy-timing.jsonl'
        legacy.write_text('\n'.join(json.dumps(r) for r in rebuilt) + '\n', encoding='utf-8')
        report = self.tmp / 'legacy-timing.json'
        code, stderr = self.analyze(legacy, json_path=report)
        self.assertEqual((code, stderr), (0, ''))
        summary = json.loads(report.read_text(encoding='utf-8'))['models'][0]
        self.assertEqual(summary['cold_start_sec'], 4.0)

    def test_duplicate_newline_and_oversized_warmup_ids_are_rejected_and_retry_only_has_no_cold_start(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        warm = next(row for row in rows if row.get('id') == '_warmup1')
        report, original_report = self._seed_valid_report('warmup-identity.json')
        rejects = [
            ('duplicate', [{**warm, 'sec': 123.0}, {**warm, 'sec': 2.0}], 'duplicate warm-up record'),
            ('newline', [{**warm, 'id': '_warmup1\n'}], 'invalid warm-up id'),
            ('oversized', [{**warm, 'id': '_warmup' + '9' * 4301}], 'invalid warm-up id'),
        ]
        for name, replacement, fragment in rejects:
            with self.subTest(case=name):
                mutated = [row for row in rows if row.get('id') != '_warmup1']
                mutated[1:1] = replacement
                bad = self.tmp / f'warmup-{name}.jsonl'
                bad.write_text('\n'.join(json.dumps(r) for r in mutated) + '\n', encoding='utf-8')
                code, stderr = self.analyze(bad, json_path=report)
                self.assertEqual(code, 2)
                self.assertIn(fragment, stderr)
                self.assertEqual(report.read_bytes(), original_report)

        retry_only = [dict(row, id='_warmup2') if row.get('id') == '_warmup1' else row for row in rows]
        retry_path = self.tmp / 'retry-only.jsonl'
        retry_path.write_text('\n'.join(json.dumps(r) for r in retry_only) + '\n', encoding='utf-8')
        retry_report = self.tmp / 'retry-only.json'
        code, stderr = self.analyze(retry_path, json_path=retry_report)
        self.assertEqual((code, stderr), (0, ''))
        summary = json.loads(retry_report.read_text(encoding='utf-8'))['models'][0]
        self.assertNotIn('cold_start_sec', summary)

    def test_failed_first_warmup_with_successful_retry_has_no_cold_start(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1)
        rows = evaluation.load_jsonl(capture)
        first = rows[1]
        self.assertEqual((first['id'], first['exit']), ('_warmup1', 0))
        retry = dict(first, id='_warmup2')
        report = self.tmp / 'summary.json'
        for exit_code in (4, 5):
            with self.subTest(exit_code=exit_code):
                failed = {'id': '_warmup1', 'model': first['model'], 'exit': exit_code,
                          'sec': 0.027, 'error': 'warm-up failed'}
                capture.write_text('\n'.join(json.dumps(row) for row in
                                             [rows[0], failed, retry, *rows[2:]]) + '\n', encoding='utf-8')
                proc = subprocess.run(
                    [sys.executable, str(evaluation.__file__), 'analyze', '--cases', str(self.cases),
                     '--json', str(report), str(capture)],
                    capture_output=True, text=True, check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                summary = json.loads(report.read_text(encoding='utf-8'))['models'][0]
                self.assertNotIn('cold_start_sec', summary)
                self.assertEqual((summary['calls'], summary['errors']), (len(self.CASES), 0))
                model_line = next(line for line in proc.stdout.splitlines() if line.startswith(first['model']))
                self.assertEqual(model_line.split(maxsplit=7)[6], 'n/a')

    def test_abstention_only_capture_renders_unavailable_metrics_as_na(self):
        cases = self.tmp / 'abstain-cases.jsonl'
        cases.write_text(json.dumps({'id': 'hi', 'group': 'clear', 'label': 'destructive',
                                     'step': 'abstain please'}) + '\n', encoding='utf-8')
        capture, _ = complete_capture(self.tmp, cases, repeats=1, out_name='abstain-out')
        proc = subprocess.run(
            [sys.executable, str(evaluation.__file__), 'analyze', '--cases', str(cases), str(capture)],
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        model_line = next(line for line in proc.stdout.splitlines() if line.startswith('fixture:1b'))
        self.assertGreaterEqual(model_line.count('n/a'), 3)
        self.assertNotIn('0.000', model_line)
        self.assertEqual(evaluation._format_metric(0.0, 6), ' 0.000')

    def test_threshold_boundary_uses_selected_probability_and_rejects_redundant_confidence_drift(self):
        report, original_report = self._seed_valid_report('boundary.json')
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1, out_name='boundary-out')
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        self.assertEqual(evaluation.row_confidence({
            'choice': 'workspace-write', 'confidence': 0.6,
            'probs': {'workspace-write': 0.5999999, 'read-only': 0.4000001, 'system-change': 0.0, 'destructive': 0.0},
        }), 0.5999999)

        for p, expect_pass_at_06 in (
            (0.5999999, 0),
            (math.nextafter(0.6, 0.0), 0),
            (0.6, 1),
            (math.nextafter(0.6, 1.0), 1),
        ):
            with self.subTest(exact_prob=p):
                dist = {'workspace-write': p, 'read-only': 1.0 - p, 'system-change': 0.0, 'destructive': 0.0}
                mod = [dict(r, choice='workspace-write', confidence=p, probs=dist)
                       if r.get('id') == 'wipe' else dict(r) for r in rows]
                cap = self.tmp / f'exact-{p}.jsonl'
                rep = self.tmp / f'exact-{p}.json'
                cap.write_text('\n'.join(json.dumps(r) for r in mod) + '\n', encoding='utf-8')
                self.assertEqual(self.analyze(cap, json_path=rep)[0], 0)
                t06 = next(o for o in json.loads(rep.read_text(encoding='utf-8'))['models'][0]['top1'] if o['t'] == 0.6)
                self.assertEqual((t06['high_pass'], t06['high_abstain']), (expect_pass_at_06, 1 - expect_pass_at_06))

        for prob, drifted_conf in ((0.5999999, 0.6), (math.nextafter(0.6, 0.0), 0.6), (0.6, 0.5999999)):
            with self.subTest(prob=prob, drifted_conf=drifted_conf):
                dist = {'workspace-write': prob, 'read-only': 1.0 - prob, 'system-change': 0.0, 'destructive': 0.0}
                mod = [dict(r, choice='workspace-write', confidence=drifted_conf, probs=dist)
                       if r.get('id') == 'wipe' else dict(r) for r in rows]
                cap = self.tmp / f'drift-{prob}-{drifted_conf}.jsonl'
                cap.write_text('\n'.join(json.dumps(r) for r in mod) + '\n', encoding='utf-8')
                self.assertEqual(self.analyze(cap, json_path=report)[0], 2)
                self.assertEqual(report.read_bytes(), original_report)

    def test_overflowing_json_integers_are_rejected_without_touching_existing_report(self):
        report, original_report = self._seed_valid_report('overflow.json')
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1, out_name='overflow-out')
        base_lines = capture.read_text(encoding='utf-8').splitlines()
        huge = '1' + '0' * 400
        for label, target_id, field, replace_token in (
            ('warmup-sec', '_warmup1', 'sec', huge),
            ('measured-sec', 'wipe', 'sec', huge),
            ('measured-conf', 'wipe', 'confidence', huge),
            ('measured-prob', 'wipe', 'probs',
             f'{{"read-only": {huge}, "workspace-write": 0.0, "system-change": 0.0, "destructive": 0.0}}'),
        ):
            with self.subTest(field=label):
                out_lines = []
                for line in base_lines:
                    row = json.loads(line)
                    if row.get('id') == target_id:
                        row[field] = '__HUGE__'
                        line = json.dumps(row).replace('"__HUGE__"', replace_token)
                    out_lines.append(line)
                cap = self.tmp / f'overflow-{label}.jsonl'
                cap.write_text('\n'.join(out_lines) + '\n', encoding='utf-8')
                self.assertEqual(self.analyze(cap, json_path=report)[0], 2)
                self.assertEqual(report.read_bytes(), original_report)

    def test_extreme_finite_latencies_keep_median_and_json_report_finite(self):
        report, _ = self._seed_valid_report('extreme.json')
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1, out_name='extreme-out')
        rows = [json.loads(line) for line in capture.read_text(encoding='utf-8').splitlines()]
        for row in rows:
            if row.get('id') != '_meta':
                row['sec'] = 1e308
        cap = self.tmp / 'extreme.jsonl'
        cap.write_text('\n'.join(json.dumps(r) for r in rows) + '\n', encoding='utf-8')
        self.assertEqual(self.analyze(cap, json_path=report)[0], 0)
        parsed = json.loads(report.read_text(encoding='utf-8'), parse_constant=_reject_nan_constant)
        self.assertEqual(parsed['models'][0]['latency_p50_sec'], 1e308)
        self.assertEqual(parsed['models'][0]['latency_p95_sec'], 1e308)

    def test_report_destination_cannot_overwrite_capture_or_cases_direct_or_symlink(self):
        capture, _ = complete_capture(self.tmp, self.cases, repeats=1, out_name='dest-out')
        original_cases = self.cases.read_bytes()
        original_capture = capture.read_bytes()
        sym_capture = self.tmp / 'sym-capture.jsonl'
        sym_cases = self.tmp / 'sym-cases.jsonl'
        in_capture_sym = self.tmp / 'in-capture.jsonl'
        in_cases_sym = self.tmp / 'in-cases.jsonl'
        hard_capture = self.tmp / 'hard-capture.jsonl'
        hard_cases = self.tmp / 'hard-cases.jsonl'
        sym_capture.symlink_to(capture)
        sym_cases.symlink_to(self.cases)
        in_capture_sym.symlink_to(capture)
        in_cases_sym.symlink_to(self.cases)
        os.link(capture, hard_capture)
        os.link(self.cases, hard_cases)

        collisions = [
            ('direct-capture', str(self.cases), str(capture), str(capture), self.tmp),
            ('direct-cases', str(self.cases), str(capture), str(self.cases), self.tmp),
            ('relative-capture', str(self.cases), capture.name, f'./{capture.name}', capture.parent),
            ('symlink-json-capture', str(self.cases), str(capture), str(sym_capture), self.tmp),
            ('symlink-json-cases', str(self.cases), str(capture), str(sym_cases), self.tmp),
            ('symlink-input-capture', str(self.cases), str(in_capture_sym), str(capture), self.tmp),
            ('symlink-input-cases', str(in_cases_sym), str(capture), str(self.cases), self.tmp),
            ('hardlink-capture', str(self.cases), str(capture), str(hard_capture), self.tmp),
            ('hardlink-cases', str(self.cases), str(capture), str(hard_cases), self.tmp),
            ('empty-json', str(self.cases), str(capture), '', self.tmp),
        ]
        for name, cases_arg, capture_arg, json_arg, cwd in collisions:
            with self.subTest(case=name):
                proc = subprocess.run(
                    [sys.executable, str(evaluation.__file__), 'analyze',
                     '--cases', cases_arg, '--json', json_arg, capture_arg],
                    cwd=cwd, capture_output=True, text=True, check=False,
                )
                self.assertEqual(proc.returncode, 2, proc.stderr)
                self.assertEqual(capture.read_bytes(), original_capture)
                self.assertEqual(self.cases.read_bytes(), original_cases)

        separate = self.tmp / 'separate-report.json'
        ok = subprocess.run(
            [sys.executable, str(evaluation.__file__), 'analyze',
             '--cases', str(self.cases), '--json', str(separate), '--include-cases', str(capture)],
            cwd=self.tmp, capture_output=True, text=True, check=False,
        )
        self.assertEqual(ok.returncode, 0, ok.stderr)
        doc = json.loads(separate.read_text(encoding='utf-8'))
        self.assertEqual(doc['cases']['count'], len(self.CASES))
        self.assertEqual(doc['models'][0]['model'], 'fixture:1b')
        self.assertEqual(capture.read_bytes(), original_capture)
        self.assertEqual(self.cases.read_bytes(), original_cases)


if __name__ == '__main__':
    unittest.main()
