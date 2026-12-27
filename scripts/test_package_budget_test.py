import argparse
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('test-package-budget.py')
spec = importlib.util.spec_from_file_location('package_budget', SCRIPT)
budget = importlib.util.module_from_spec(spec)
spec.loader.exec_module(budget)


class PackageBudgetTests(unittest.TestCase):
    def test_workflow_keeps_deadlines_and_required_execution_contracts(self):
        # Guard the effective CI wiring as well as the standalone reporter.
        workflow = (SCRIPT.parents[1] / '.github/workflows/ci.yml').read_text()
        test_job = workflow.split('\n  test:\n', 1)[1].split('\n  integration:\n', 1)[0]
        integration = workflow.split('\n  integration:\n', 1)[1].split('\n  cgo-free:\n', 1)[0]
        checks_job = workflow.split('\n  checks:\n', 1)[1].split('\n  test:\n', 1)[0]
        self.assertIn('run: go mod tidy -diff', checks_job)
        self.assertIn('go vet -p 2 ', checks_job)
        self.assertIn('timeout-minutes: 5', checks_job)
        self.assertIn("if: always() && steps.setup-go.outcome == 'success'", checks_job)
        self.assertNotIn('|| true', checks_job)
        self.assertNotIn('Only the known x/sys', checks_job)
        self.assertIn('scope: team\n            package-timeout: 30m\n            job-timeout: 40', test_job)
        self.assertIn('scope: improver\n            package-timeout: 30m\n            job-timeout: 40', test_job)
        self.assertEqual(test_job.count('package-timeout: 20m'), 2)
        self.assertIn('timeout-minutes: ${{ matrix.job-timeout }}', test_job)
        self.assertEqual(test_job.count('scope: team\n'), 6)
        self.assertEqual(test_job.count('shard-count: 6'), 6)
        self.assertEqual(test_job.count('shard-count: 3'), 3)
        self.assertEqual(test_job.count('package-timeout: 30m\n            job-timeout: 40'), 10)
        for index in range(6):
            self.assertIn(f'partition: team-{index}\n            shard-index: {index}\n            shard-count: 6', test_job)
        for index in range(3):
            self.assertIn(f'partition: team-bounded-parts-{index}\n            shard-index: {index}\n            shard-count: 3', test_job)
        self.assertIn('BOUNDED_PARTS_CASE: TestHufuPRReviewsBoundedPartsForEveryModel', test_job)
        self.assertIn('TEST_SHARD_INDEX: ${{ matrix.shard-index }}', test_job)
        self.assertIn('TEST_SHARD_COUNT: ${{ matrix.shard-count }}', test_job)
        self.assertIn('name: short-${{ matrix.partition }}', test_job)
        self.assertIn(
            "GOCACHE: ${{ github.workspace }}/.cache/go-race-${{ (matrix.scope == 'team' || "
            "matrix.scope == 'team-bounded-parts') && 'team' || matrix.partition }}",
            test_job,
        )
        # The dedicated lifecycle test leaves the inventory before sharding, in
        # both the recorded shard inventory and the executed partition.
        self.assertIn('-shard-count "$TEST_SHARD_COUNT" -exclude-test "$BOUNDED_PARTS_CASE" -list', test_job)
        self.assertEqual(test_job.count('-exclude-test "$BOUNDED_PARTS_CASE"'), 2)
        # Dedicated partitions run their assigned lifecycle cases; the rest skip them.
        self.assertIn('if [[ "$TEST_SCOPE" == team-bounded-parts ]]', test_job)
        self.assertIn('HUFU_TEST_BOUNDED_PARTS_SHARD="$TEST_SHARD_INDEX"', test_job)
        self.assertIn('go test -p 2 -count=1 -race -json -short -timeout "$PACKAGE_TIMEOUT" -run "$selector" ./internal/team', test_job)
        self.assertIn('length > 0 and all(.[]; . == ["pass", "run"])', test_job)
        self.assertIn('-layer short -scope "$TEST_SCOPE" -shard-index "$TEST_SHARD_INDEX" -shard-count "$TEST_SHARD_COUNT" -exclude-test "$BOUNDED_PARTS_CASE" -- -race -json -timeout "$PACKAGE_TIMEOUT" -skip "$selector"', test_job)
        self.assertIn("all(.[]; .Package != $package or .Test != $test)", test_job)
        self.assertIn('shard-index: [0, 1, 2]', integration)
        self.assertNotIn('review-scale', integration)
        self.assertIn('TEST_SHARD_INDEX: ${{ matrix.shard-index }}', integration)
        self.assertIn('TEST_SHARD_COUNT: "3"', integration)
        self.assertIn('PACKAGE_TIMEOUT: 30m', integration)
        self.assertIn('timeout-minutes: 40', integration)
        self.assertIn('name: integration-${{ matrix.shard-index }}', integration)
        self.assertIn('.cache/go-race-integration-${{ matrix.shard-index }}', integration)
        self.assertIn('-shard-count "$TEST_SHARD_COUNT" -list > work/ci-tests/shard-inventory.json', integration)
        self.assertIn('-layer integration -shard-index "$TEST_SHARD_INDEX" -shard-count "$TEST_SHARD_COUNT" -- -race -json -timeout "$PACKAGE_TIMEOUT"', integration)
        for job in [test_job, integration]:
            self.assertIn('if: always()\n        env:\n          GO_CACHE_RESTORED_KEY: '
                          '${{ steps.go-cache.outputs.cache-matched-key }}', job)
            self.assertIn('scripts/test-package-budget.py --timeout "$PACKAGE_TIMEOUT"', job)
            self.assertIn('path: work/ci-tests/', job)
        cgo_free = workflow.split('\n  cgo-free:\n', 1)[1].split('\n  warm-plain-cache:\n', 1)[0]
        self.assertIn('shard-index: [0, 1, 2, 3]', cgo_free)
        self.assertIn('GOCACHE: ${{ github.workspace }}/.cache/go-cgo-free\n', cgo_free)
        self.assertIn('CGO_ENABLED=0 go run ./scripts/testlayers -layer full -shard-index ${{ matrix.shard-index }} -shard-count 4 -- -timeout 20m', cgo_free)
        self.assertIn('needs: [plan, lint, checks, test, integration, cgo-free]', workflow)

    def test_workflow_restores_go_caches_everywhere_and_saves_only_on_main(self):
        workflow = (SCRIPT.parents[1] / '.github/workflows/ci.yml').read_text()
        jobs = {name: workflow.split(f'\n  {name}:\n', 1)[1].split(f'\n  {following}:\n', 1)[0]
                for name, following in [('lint', 'checks'), ('checks', 'test'), ('test', 'integration'),
                                        ('integration', 'cgo-free'), ('cgo-free', 'warm-plain-cache'),
                                        ('warm-plain-cache', 'ci-success')]}
        # Lint keeps the golangci-lint action's own caching. A landed push skips
        # checks, so no main run would refresh an archive for it either.
        for name in ('lint', 'checks'):
            job = jobs.pop(name)
            self.assertIn('cache: true', job)
            self.assertNotIn('actions/cache', job)
        self.assertNotIn('actions/cache', workflow.split('\n  test:\n', 1)[0])
        # Pull requests run cgo-free but only main saves, and a landed push
        # skips cgo-free: the warm job is the one that saves its archive.
        warm, plain = jobs['warm-plain-cache'], jobs['cgo-free']
        self.assertIn("    if: github.event_name == 'push' && github.ref == 'refs/heads/main'\n", warm)
        self.assertIn('    continue-on-error: true\n', warm)
        self.assertNotIn('needs:', warm)
        self.assertNotIn('warm-plain-cache', workflow.split('\n  ci-success:\n', 1)[1].split('    steps:\n', 1)[0])
        # The same runner as cgo-free, so .agent-teams packages are compiled too.
        self.assertIn("CGO_ENABLED=0 go run ./scripts/testlayers -layer full -- -run '^$'\n", warm)
        for line in ('      CGO_ENABLED: "0"\n', '      GOCACHE: ${{ github.workspace }}/.cache/go-cgo-free\n'):
            self.assertIn(line, warm)
            self.assertIn(line, plain)
        self.assertNotIn('actions/cache/save@', plain)
        prefix = 'go-${{ runner.os }}-${{ env.GO_VERSION }}-${{ env.GO_CACHE_NAME }}-'
        names = {
            'test': "GO_CACHE_NAME: race-${{ (matrix.scope == 'team' || matrix.scope == 'team-bounded-parts') "
                    "&& 'team' || matrix.partition }}\n",
            'integration': 'GO_CACHE_NAME: race-integration-${{ matrix.shard-index }}\n',
            'cgo-free': 'GO_CACHE_NAME: cgo-free\n',
            'warm-plain-cache': 'GO_CACHE_NAME: cgo-free\n',
        }
        main_push = ("if: ${{ !cancelled() && github.event_name == 'push' && github.ref == 'refs/heads/main' "
                     "&& steps.go-cache.outcome == 'success' && steps.go-cache.outputs.cache-hit != 'true'")
        for name, job in jobs.items():
            with self.subTest(job=name):
                self.assertIn(names[name], job)
                self.assertIn('cache: false', job)
                self.assertNotIn('cache: true', job)
                paths = '          path: |\n            ${{ env.GOCACHE }}\n            ~/go/pkg/mod\n'
                saves = 0 if name == 'cgo-free' else 1
                # Restore and save must name identical paths: they select the archive version.
                self.assertEqual(job.count(paths), 1 + saves)
                self.assertEqual(job.count('uses: actions/cache/restore@'), 1)
                self.assertEqual(job.count('uses: actions/cache/save@'), saves)
                self.assertIn("          key: " + prefix + "${{ hashFiles('go.sum') }}-${{ github.sha }}\n", job)
                self.assertIn("          restore-keys: |\n            " + prefix + "${{ hashFiles('go.sum') }}-\n"
                              "            " + prefix + "\n", job)
                if not saves:
                    continue
                self.assertIn('          key: ${{ steps.go-cache.outputs.cache-primary-key }}\n', job)
                save = job.split('      - name: Save Go caches\n', 1)[1].split('\n', 1)[0].strip()
                self.assertTrue(save.startswith(main_push), save)
                # One of the nine jobs sharing the team archive uploads it.
                shared = (" && ((matrix.scope != 'team' && matrix.scope != 'team-bounded-parts') "
                          "|| matrix.partition == 'team-0') }}")
                self.assertEqual(save[len(main_push):], shared if name == 'test' else ' }}')
        for name in ('test', 'integration'):
            job = jobs[name]
            # The evidence step measures the cache directory even after a restore miss.
            self.assertLess(job.index('mkdir -p "$(go env GOCACHE)"'), job.index('cache-before.txt'))
            self.assertLess(job.index('- name: Restore Go caches'), job.index('- name: Create Go build cache directory'))

    def test_package_elapsed_not_sum_of_test_or_command_elapsed(self):
        events = [
            {'Action': 'start', 'Package': 'example/team'},
            {'Action': 'pass', 'Package': 'example/team', 'Test': 'TestSlow', 'Elapsed': 900},
            {'Action': 'pass', 'Package': 'example/team', 'Elapsed': 941.5},
            {'Action': 'fail', 'Package': 'example/other', 'Elapsed': 1600},
        ]
        rows, malformed = budget.packages_from_jsonl(map(json.dumps, events), 1800)
        self.assertEqual(malformed, 0)
        self.assertEqual(len(rows), 2)
        self.assertAlmostEqual(rows[1]['timeout_ratio'], 941.5 / 1800)
        self.assertEqual(rows[0]['status'], 'fail')
        summary, warnings = budget.render(rows, 1800, 0, 'true')
        self.assertIn('52.3%', summary)
        self.assertIn('88.9%', summary)
        self.assertEqual(len(warnings), 1)
        self.assertIn('example/other', warnings[0])

    def test_threshold_and_zero_elapsed(self):
        events = [
            {'Action': 'pass', 'Package': 'at', 'Elapsed': 1350},
            {'Action': 'pass', 'Package': 'above', 'Elapsed': 1350.1},
            {'Action': 'skip', 'Package': 'empty', 'Elapsed': 0},
        ]
        rows, _ = budget.packages_from_jsonl(map(json.dumps, events), 1800)
        _, warnings = budget.render(rows, 1800, 0, '')
        self.assertEqual(len(warnings), 1)
        self.assertTrue(warnings[0].startswith('above:'))

    def test_interrupted_json_and_missing_elapsed_are_visible(self):
        lines = ['{"Action":"start","Package":"aborted"}', '{"truncated',
                 '{"Action":"fail","Package":"build-failed"}', '', 'null']
        rows, malformed = budget.packages_from_jsonl(lines, 1200)
        summary, warnings = budget.render(rows, 1200, malformed, '')
        self.assertEqual(malformed, 1)
        self.assertIn('incomplete', summary)
        self.assertIn('build-failed', summary)
        self.assertEqual(len(warnings), 3)
        self.assertTrue(all(row['timeout_ratio'] is None for row in rows))

    def test_duration_validation(self):
        self.assertEqual(budget.timeout_seconds('30m'), 1800)
        self.assertEqual(budget.timeout_seconds('1h2m3.5s'), 3723.5)
        for value in ['0s', '-1m', '30', '20mgarbage', '']:
            with self.subTest(value=value), self.assertRaises(argparse.ArgumentTypeError):
                budget.timeout_seconds(value)

    def test_test_timings_rank_parents_without_double_counting_subtests(self):
        events = [
            {'Action': 'run', 'Package': 'p', 'Test': 'TestSlow'},
            {'Action': 'pass', 'Package': 'p', 'Test': 'TestSlow/child', 'Elapsed': 4},
            {'Action': 'fail', 'Package': 'p', 'Test': 'TestSlow', 'Elapsed': 6},
            {'Action': 'run', 'Package': 'p', 'Test': 'TestSlow'},
            {'Action': 'pass', 'Package': 'p', 'Test': 'TestSlow', 'Elapsed': 4},
            {'Action': 'skip', 'Package': 'p', 'Test': 'TestSkipped', 'Elapsed': 0},
            {'Action': 'run', 'Package': 'p', 'Test': 'TestInterrupted'},
            {'Action': 'pass', 'Package': 'p', 'Elapsed': 12},
        ]
        samples = {}
        packages, malformed = budget.packages_from_jsonl(map(json.dumps, events), 1200, samples)
        rows = budget.test_timings(samples, {'tests': [
            {'package': 'p', 'test': 'TestSlow', 'elapsed_seconds': 4},
            {'package': 'p', 'test': 'TestSkipped', 'elapsed_seconds': 0},
        ]})
        self.assertEqual(malformed, 0)
        self.assertEqual(packages[0]['elapsed_seconds'], 12)
        self.assertEqual([row['test'] for row in rows], ['TestSlow', 'TestSkipped', 'TestInterrupted'])
        self.assertEqual(rows[0]['status'], 'fail')
        self.assertEqual(rows[0]['runs'], 2)
        self.assertEqual(rows[0]['elapsed_seconds'], 5)
        self.assertEqual(rows[0]['delta_seconds'], 1)
        self.assertEqual(rows[0]['delta_ratio'], 0.25)
        self.assertIsNone(rows[1]['delta_ratio'])
        self.assertIsNone(rows[2]['elapsed_seconds'])
        summary = budget.render_tests(rows, 1)
        self.assertIn('TestSlow', summary)
        self.assertIn('+1.000', summary)
        self.assertNotIn('TestSkipped', summary)

    def test_cli_compares_an_explicit_baseline(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            event = {'Action': 'pass', 'Package': 'p', 'Test': 'TestRun', 'Elapsed': 2}
            (root / 'tests.jsonl').write_text(json.dumps(event) + '\n')
            baseline = root / 'previous.json'
            baseline.write_text(json.dumps({'tests': [
                {'package': 'p', 'test': 'TestRun', 'elapsed_seconds': 1}]}))
            result = subprocess.run(
                [sys.executable, str(SCRIPT), '--timeout', '30m', '--evidence', str(root),
                 '--summary', str(root / 'summary'), '--baseline', str(baseline)],
                capture_output=True, text=True, check=False)
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads((root / 'package-budget.json').read_text())
            self.assertEqual(report['tests'][0]['delta_seconds'], 1)
            self.assertIn('Slowest top-level tests', (root / 'summary').read_text())

    def test_cli_preserves_summary_and_creates_evidence_even_before_discovery(self):
        for has_results in [False, True]:
            with self.subTest(has_results=has_results), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                evidence = root / 'work/ci-tests'
                summary = root / 'summary'
                summary.write_text('existing metrics\n')
                if has_results:
                    evidence.mkdir(parents=True)
                    (evidence / 'tests.jsonl').write_text(json.dumps({
                        'Action': 'pass', 'Package': 'example/team', 'Elapsed': 1400}) + '\n')
                result = subprocess.run(
                    [sys.executable, str(SCRIPT), '--timeout', '30m',
                     '--evidence', str(evidence), '--summary', str(summary)],
                    env={**os.environ, 'GO_CACHE_RESTORED_KEY': 'go-Linux-1.27.5-race-team-abc-def'},
                    capture_output=True, text=True, check=False)
                self.assertEqual(result.returncode, 0, result.stderr)
                report = json.loads((evidence / 'package-budget.json').read_text())
                self.assertEqual(report['timeout_seconds'], 1800)
                self.assertEqual(report['go_cache_restored_key'], 'go-Linux-1.27.5-race-team-abc-def')
                self.assertIn('Go cache restored from: go-Linux-1.27.5-race-team-abc-def.', summary.read_text())
                self.assertEqual(len(report['packages']), int(has_results))
                self.assertTrue(summary.read_text().startswith('existing metrics\n'))
                self.assertIn('::warning::', result.stdout)
                self.assertIn('77.8%' if has_results else 'no package results', summary.read_text())


if __name__ == '__main__':
    unittest.main()
