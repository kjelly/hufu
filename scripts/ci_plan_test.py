import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import textwrap
import unittest
import urllib.error


SCRIPT = Path(__file__).with_name('ci-plan.py')
spec = importlib.util.spec_from_file_location('ci_plan', SCRIPT)
ci_plan = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ci_plan)

EVERYTHING = dict.fromkeys(ci_plan.GROUPS, True)


def git(root, *args):
    return subprocess.run(
        ['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *args],
        cwd=root, check=True, capture_output=True, text=True).stdout.strip()


class Repository:
    def __init__(self, directory):
        self.origin = Path(directory) / 'origin'
        self.origin.mkdir()
        git(self.origin, 'init', '-q', '-b', 'main')
        self.commit({'main.go': 'package main\n', 'docs/guide.md': '# Guide\n'})

    def commit(self, files, root=None):
        root = root or self.origin
        for name, content in files.items():
            path = root / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(content)
        git(root, 'add', '-A')
        git(root, 'commit', '-q', '-m', 'change')
        return git(root, 'rev-parse', 'HEAD')

    def shallow_checkout(self, directory, sha):
        # Like actions/checkout with fetch-depth 2: only the requested history.
        clone = Path(directory) / 'checkout'
        clone.mkdir()
        git(clone, 'init', '-q')
        git(clone, 'remote', 'add', 'origin', self.origin.as_uri())
        git(clone, 'fetch', '-q', '--depth=2', 'origin', sha)
        git(clone, 'checkout', '-q', '--detach', 'FETCH_HEAD')
        return clone


class SelectTests(unittest.TestCase):
    def test_pull_request_leaves_race_to_the_push(self):
        without_race = {**EVERYTHING, 'race': False}
        for paths in (['internal/team/a.go'], ['.github/workflows/ci.yml'], [], None):
            with self.subTest(paths=paths):
                self.assertEqual(ci_plan.select('pull_request', paths)[0], without_race)
                for event in ('push', 'workflow_dispatch', 'schedule', ''):
                    self.assertEqual(ci_plan.select(event, paths)[0], EVERYTHING)

    def test_only_a_push_with_a_landed_receipt_runs_race_alone(self):
        race_only = {'lint': False, 'checks': False, 'race': True, 'plain': False}
        for paths in (['internal/team/a.go'], [], None):
            with self.subTest(paths=paths):
                groups, reason = ci_plan.select('push', paths, 41)
                self.assertEqual(groups, race_only)
                self.assertIn('#41', reason)
                self.assertEqual(ci_plan.select('push', paths, None)[0], EVERYTHING)
                self.assertEqual(ci_plan.select('workflow_dispatch', paths, 41)[0], EVERYTHING)
                self.assertEqual(ci_plan.select('pull_request', paths, 41)[0], {**EVERYTHING, 'race': False})
        # A landed documentation change has a receipt for everything it needs.
        self.assertEqual(ci_plan.select('push', ['docs/guide.md'], 41)[0], dict.fromkeys(ci_plan.GROUPS, False))

    def test_only_a_known_documentation_change_skips_lint_and_race(self):
        docs = {**EVERYTHING, 'lint': False, 'race': False}
        cases = [
            (['docs/reference/test-layers.md'], docs),
            (['AGENTS.md', 'README.md', 'docs/adr/0001.rst'], docs),
            (['docs/reference/test-layers.md', 'internal/team/a.go'], EVERYTHING),
            (['docs/schema.json'], EVERYTHING),
            (['.agents/skills/pr-ready/SKILL.md'], EVERYTHING),
            (['.agent-teams/hufu-pr/reviewer.md'], EVERYTHING),
            (['.github/workflows/ci.yml'], EVERYTHING),
            ([], EVERYTHING),
            (None, EVERYTHING),
        ]
        for event in ('push', 'workflow_dispatch'):
            for paths, expected in cases:
                with self.subTest(event=event, paths=paths):
                    groups, reason = ci_plan.select(event, paths)
                    self.assertEqual(groups, expected)
                    self.assertTrue(reason)
        # The documentation checks and the suite that reads documentation
        # files stay selected for every change set.
        for paths, _ in cases:
            groups, _ = ci_plan.select('pull_request', paths)
            self.assertTrue(groups['checks'] and groups['plain'])


class ChangedPathsTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.directory = directory.name
        self.repository = Repository(self.directory)

    def merge_commit(self, files):
        origin = self.repository.origin
        base = git(origin, 'rev-parse', 'HEAD')
        git(origin, 'checkout', '-q', '-b', 'feature')
        head = self.repository.commit(files)
        git(origin, 'checkout', '-q', 'main')
        # The base moves after the branch point, as it does for a live PR.
        self.repository.commit({'unrelated.go': 'package main\n'})
        git(origin, 'merge', '-q', '--no-ff', '-m', 'test merge', 'feature')
        return base, head, git(origin, 'rev-parse', 'HEAD')

    def test_pull_request_reports_the_test_merge_against_its_base(self):
        _, head, merge = self.merge_commit({'docs/guide.md': '# Changed\n', 'docs/new.md': '# New\n'})
        checkout = self.repository.shallow_checkout(self.directory, merge)
        event = {'pull_request': {'head': {'sha': head}}}
        self.assertEqual(sorted(ci_plan.changed_paths('pull_request', event, checkout)),
                         ['docs/guide.md', 'docs/new.md'])

    def test_pull_request_is_unknown_unless_checkout_is_its_test_merge(self):
        _, head, merge = self.merge_commit({'docs/guide.md': '# Changed\n'})
        stale = {'pull_request': {'head': {'sha': 'f' * 40}}}
        cases = [(merge, stale), (head, {'pull_request': {'head': {'sha': head}}}), (merge, {})]
        for index, (sha, event) in enumerate(cases):
            with self.subTest(index=index), tempfile.TemporaryDirectory() as directory:
                checkout = self.repository.shallow_checkout(directory, sha)
                self.assertIsNone(ci_plan.changed_paths('pull_request', event, checkout))

    def test_push_fetches_the_previous_tip_and_reports_every_pushed_commit(self):
        before = git(self.repository.origin, 'rev-parse', 'HEAD')
        self.repository.commit({'docs/guide.md': '# Changed\n'})
        self.repository.commit({'docs/more.md': '# More\n'})
        after = self.repository.commit({'docs/last.md': '# Last\n'})
        checkout = self.repository.shallow_checkout(self.directory, after)
        event = {'before': before, 'after': after}
        self.assertEqual(sorted(ci_plan.changed_paths('push', event, checkout)),
                         ['docs/guide.md', 'docs/last.md', 'docs/more.md'])

    def test_push_is_unknown_without_a_reachable_previous_tip(self):
        before = git(self.repository.origin, 'rev-parse', 'HEAD')
        after = self.repository.commit({'docs/guide.md': '# Changed\n'})
        checkout = self.repository.shallow_checkout(self.directory, after)
        for event in ({'before': ci_plan.ZERO_SHA, 'after': after},
                      {'before': 'a' * 40, 'after': after},
                      {'before': before, 'after': 'b' * 40},
                      {'before': 'main', 'after': after},
                      {'after': after}, {}):
            with self.subTest(event=event):
                self.assertIsNone(ci_plan.changed_paths('push', event, checkout))

    def test_other_events_and_renames_out_of_source_run_everything(self):
        checkout = self.repository.shallow_checkout(self.directory, git(self.repository.origin, 'rev-parse', 'HEAD'))
        for event_name in ('schedule', 'workflow_dispatch', ''):
            self.assertIsNone(ci_plan.changed_paths(event_name, {}, checkout))
        before = git(self.repository.origin, 'rev-parse', 'HEAD')
        git(self.repository.origin, 'mv', 'main.go', 'docs/main.md')
        after = self.repository.commit({})
        with tempfile.TemporaryDirectory() as directory:
            moved = self.repository.shallow_checkout(directory, after)
            paths = ci_plan.changed_paths('push', {'before': before, 'after': after}, moved)
        self.assertEqual(sorted(paths), ['docs/main.md', 'main.go'])
        self.assertEqual(ci_plan.select('push', paths)[0], EVERYTHING)


class LandedPullRequestTests(unittest.TestCase):
    HEAD = 'c' * 40

    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.repository = Repository(directory.name)
        self.before = git(self.repository.origin, 'rev-parse', 'HEAD')
        self.after = self.repository.commit({'internal/a.go': 'package a\n'})
        self.checkout = self.repository.shallow_checkout(directory.name, self.after)
        self.event = {'before': self.before, 'after': self.after, 'ref': 'refs/heads/main'}
        self.requests = []

    def pull(self, **changes):
        return {'number': 41, 'merged_at': '2026-12-25T10:05:18Z', 'merge_commit_sha': self.after,
                'head': {'sha': self.HEAD}, 'base': {'ref': 'main'}, **changes}

    def gate(self, **changes):
        return {'name': 'ci-success', 'status': 'completed', 'conclusion': 'success',
                'app': {'slug': 'github-actions'}, **changes}

    def api(self, pulls=None, gates=None, total=None, error=None):
        pulls = [self.pull()] if pulls is None else pulls
        gates = [self.gate()] if gates is None else gates

        def get(path):
            self.requests.append(path)
            if error:
                raise error
            if path == f'/commits/{self.after}/pulls?per_page=100':
                return pulls
            if path == f'/commits/{self.HEAD}/check-runs?check_name=ci-success&filter=all&per_page=100':
                return {'total_count': len(gates) if total is None else total, 'check_runs': gates}
            raise AssertionError(path)
        return get

    def landed(self, event=None, **api):
        event = self.event if event is None else event
        return ci_plan.landed_pull_request(event, self.checkout, self.api(**api))

    def test_squash_commit_of_a_merged_pull_request_with_a_passing_gate(self):
        self.assertEqual(self.landed(), 41)
        self.assertEqual(len(self.requests), 2)
        # A rerun and a manual run on the same head also passed.
        self.assertEqual(self.landed(gates=[self.gate(), self.gate()]), 41)
        # An unrelated pull request that merely contains the commit is ignored.
        self.assertEqual(self.landed(pulls=[self.pull(), self.pull(number=7, merge_commit_sha='d' * 40)]), 41)

    def test_any_unverified_receipt_selects_the_plain_suite(self):
        cases = {
            'no pull request': {'pulls': []},
            'commit is not the merge commit': {'pulls': [self.pull(merge_commit_sha='d' * 40)]},
            'pull request is not merged': {'pulls': [self.pull(merged_at=None)]},
            'merged into another branch': {'pulls': [self.pull(base={'ref': 'release'})]},
            'two pull requests claim the commit': {'pulls': [self.pull(), self.pull(number=42)]},
            'invalid head': {'pulls': [self.pull(head={'sha': 'main'})]},
            'invalid number': {'pulls': [self.pull(number=True)]},
            'no gate': {'gates': []},
            'gate failed': {'gates': [self.gate(conclusion='failure')]},
            'gate cancelled': {'gates': [self.gate(conclusion='cancelled')]},
            'gate skipped': {'gates': [self.gate(conclusion='skipped')]},
            'gate still running': {'gates': [self.gate(status='in_progress', conclusion=None)]},
            'a rerun failed': {'gates': [self.gate(), self.gate(conclusion='failure')]},
            'gate from another app': {'gates': [self.gate(app={'slug': 'other'})]},
            'gate list is truncated': {'total': 101},
            'malformed pull request': {'pulls': [{'number': 41}]},
            'malformed gate': {'gates': [{'name': 'ci-success'}]},
            'API unavailable': {'error': urllib.error.URLError('down')},
            'API returns invalid data': {'error': ValueError('bad json')},
        }
        for name, api in cases.items():
            with self.subTest(name=name):
                self.assertIsNone(self.landed(**api))

    def test_push_that_is_not_one_commit_on_the_previous_tip_has_no_receipt(self):
        events = {
            'previous tip is not the parent': {**self.event, 'before': 'a' * 40},
            'checkout is another commit': {**self.event, 'after': 'b' * 40},
            'new branch': {**self.event, 'before': ci_plan.ZERO_SHA},
            'missing ref': {'before': self.before, 'after': self.after},
            'empty event': {},
        }
        for name, event in events.items():
            with self.subTest(name=name):
                self.requests.clear()
                self.assertIsNone(self.landed(event=event))
                self.assertEqual(self.requests, [])
        # Two commits pushed together: the tip's parent is not the previous tip.
        with tempfile.TemporaryDirectory() as directory:
            tip = self.repository.commit({'internal/b.go': 'package b\n'})
            checkout = self.repository.shallow_checkout(directory, tip)
            event = {'before': self.before, 'after': tip, 'ref': 'refs/heads/main'}
            self.assertIsNone(ci_plan.landed_pull_request(event, checkout, self.api()))


class CommandTests(unittest.TestCase):
    def run_plan(self, directory, event_name, event, **extra):
        root = Path(directory)
        (root / 'event.json').write_text(event if isinstance(event, str) else json.dumps(event))
        inherited = {key: value for key, value in os.environ.items()
                     if key not in ('GITHUB_API_URL', 'GH_TOKEN', 'GITHUB_REPOSITORY')}
        env = {**inherited, 'GITHUB_EVENT_NAME': event_name, 'GITHUB_EVENT_PATH': str(root / 'event.json'),
               'GITHUB_OUTPUT': str(root / 'output'), 'GITHUB_STEP_SUMMARY': str(root / 'summary'), **extra}
        result = subprocess.run([sys.executable, str(SCRIPT)], cwd=root, env=env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        return dict(line.split('=') for line in (root / 'output').read_text().splitlines())

    def test_command_writes_every_group_and_fails_open(self):
        everything = {group: 'true' for group in ci_plan.GROUPS}
        for event_name, event in [('push', 'not json'), ('schedule', []), ('', {})]:
            with self.subTest(event_name=event_name), tempfile.TemporaryDirectory() as directory:
                self.assertEqual(self.run_plan(directory, event_name, event), everything)
        with tempfile.TemporaryDirectory() as directory:
            self.assertEqual(self.run_plan(directory, 'pull_request', {}), {**everything, 'race': 'false'})

    def test_command_runs_the_plain_suite_when_the_receipt_cannot_be_read(self):
        # The API endpoint refuses the connection: the push keeps every group.
        with tempfile.TemporaryDirectory() as directory:
            repository = Repository(directory)
            before = git(repository.origin, 'rev-parse', 'HEAD')
            after = repository.commit({'internal/a.go': 'package a\n'})
            checkout = repository.shallow_checkout(directory, after)
            event = {'before': before, 'after': after, 'ref': 'refs/heads/main'}
            outputs = self.run_plan(checkout, 'push', event, GITHUB_API_URL='http://127.0.0.1:9',
                                    GH_TOKEN='unused', GITHUB_REPOSITORY='owner/repo')
        self.assertEqual(outputs, {group: 'true' for group in ci_plan.GROUPS})

    def test_command_skips_lint_and_race_for_a_documentation_push(self):
        with tempfile.TemporaryDirectory() as directory:
            repository = Repository(directory)
            before = git(repository.origin, 'rev-parse', 'HEAD')
            after = repository.commit({'docs/guide.md': '# Changed\n'})
            checkout = repository.shallow_checkout(directory, after)
            outputs = self.run_plan(checkout, 'push', {'before': before, 'after': after})
        self.assertEqual(outputs, {'lint': 'false', 'checks': 'true', 'race': 'false', 'plain': 'true'})


class WorkflowTests(unittest.TestCase):
    def setUp(self):
        self.workflow = (SCRIPT.parents[1] / '.github/workflows/ci.yml').read_text()

    def job(self, name):
        return re.split(r'\n\n  (?=\S)', self.workflow.split(f'\n  {name}:\n', 1)[1], maxsplit=1)[0]

    def test_a_push_does_not_cancel_the_run_of_the_push_before_it(self):
        # A push is planned against the previous tip only. Sharing one group per
        # branch would let a documentation push cancel a source push's race jobs.
        concurrency = self.workflow.split('\nconcurrency:\n', 1)[1].split('\n\n', 1)[0]
        self.assertEqual(concurrency.splitlines(), [
            "  group: ${{ github.workflow }}-${{ github.event_name == 'push' && github.sha || github.ref }}",
            '  cancel-in-progress: true',
        ])

    def test_each_group_follows_its_plan_output(self):
        plan = self.job('plan')
        self.assertIn('fetch-depth: 2', plan)
        self.assertIn('run: python3 scripts/ci-plan.py', plan)
        self.assertIn('    permissions:\n      checks: read\n      contents: read\n      pull-requests: read\n', plan)
        self.assertIn('          GH_TOKEN: ${{ github.token }}\n', plan)
        for group in ci_plan.GROUPS:
            self.assertIn(f'{group}: ${{{{ steps.plan.outputs.{group} }}}}', plan)
        for name, group in [('lint', 'lint'), ('checks', 'checks'), ('test', 'race'),
                            ('integration', 'race'), ('cgo-free', 'plain')]:
            with self.subTest(job=name):
                head = self.job(name).split('    steps:\n', 1)[0]
                self.assertIn('    needs: plan\n', head)
                self.assertIn(f"    if: needs.plan.outputs.{group} == 'true'\n", head)

    def test_pull_request_jobs_cover_tooling_and_the_whole_plain_suite(self):
        # Pull requests skip the race matrices, so nothing they need may live there.
        self.assertIn("run: python3 -m unittest discover -s scripts -p '*_test.py'", self.job('checks'))
        for name in ('test', 'integration'):
            self.assertNotIn('unittest', self.job(name))
        plain = self.job('cgo-free')
        self.assertIn('shard-index: [0, 1, 2, 3]', plain)
        self.assertIn('-layer full -shard-index ${{ matrix.shard-index }} -shard-count 4 ', plain)
        self.assertNotIn('-short', plain)
        triggers = self.workflow.split('\nconcurrency:', 1)[0]
        self.assertIn('  workflow_dispatch:\n', triggers)

    def test_gate_requires_every_selected_group_to_succeed(self):
        aggregate = self.workflow.split('  ci-success:\n', 1)[1]
        self.assertIn('needs: [plan, lint, checks, test, integration, cgo-free]', aggregate)
        gate = aggregate.split('      - name: Fail if any required check failed\n', 1)[1]
        gate = gate.split('      - name: Report workflow and runner cost\n', 1)[0]
        for variable, expression in [
                ('PLAN_LINT', 'needs.plan.outputs.lint'), ('PLAN_CHECKS', 'needs.plan.outputs.checks'),
                ('PLAN_RACE', 'needs.plan.outputs.race'), ('PLAN_PLAIN', 'needs.plan.outputs.plain'),
                ('RES_PLAN', 'needs.plan.result'), ('RES_LINT', 'needs.lint.result'),
                ('RES_CHECKS', 'needs.checks.result'), ('RES_TEST', 'needs.test.result'),
                ('RES_INTEGRATION', 'needs.integration.result'), ('RES_CGO_FREE', 'needs.cgo-free.result')]:
            self.assertIn(f'          {variable}: ${{{{ {expression} }}}}\n', gate)
        script = textwrap.dedent(gate.split('        run: |\n', 1)[1])
        script = script.replace("${{ contains(needs.*.result, 'failure') }}", 'false')
        script = script.replace("${{ contains(needs.*.result, 'cancelled') }}", 'false')
        self.assertNotIn('${{', script)
        passed = {'RES_PLAN': 'success', 'RES_LINT': 'success', 'RES_CHECKS': 'success', 'RES_TEST': 'success',
                  'RES_INTEGRATION': 'success', 'RES_CGO_FREE': 'success', 'PLAN_LINT': 'true',
                  'PLAN_CHECKS': 'true', 'PLAN_RACE': 'true', 'PLAN_PLAIN': 'true'}
        docs = {**passed, 'PLAN_LINT': 'false', 'PLAN_RACE': 'false', 'RES_LINT': 'skipped',
                'RES_TEST': 'skipped', 'RES_INTEGRATION': 'skipped'}
        cases = [
            ('all selected groups passed', passed, 0),
            ('documentation plan skips lint and race', docs, 0),
            ('landed push runs race alone', {**passed, 'PLAN_LINT': 'false', 'PLAN_CHECKS': 'false',
                                            'PLAN_PLAIN': 'false', 'RES_LINT': 'skipped', 'RES_CHECKS': 'skipped',
                                            'RES_CGO_FREE': 'skipped'}, 0),
            ('landed documentation push runs nothing', {
                **{key: 'false' for key in passed if key.startswith('PLAN_')}, 'RES_PLAN': 'success',
                **{key: 'skipped' for key in passed if key.startswith('RES_') and key != 'RES_PLAN'}}, 0),
            ('pull request plan skips race', {**passed, 'PLAN_RACE': 'false', 'RES_TEST': 'skipped',
                                             'RES_INTEGRATION': 'skipped'}, 0),
            ('selected lint was skipped', {**passed, 'RES_LINT': 'skipped'}, 1),
            ('selected race shard was skipped', {**passed, 'RES_TEST': 'skipped'}, 1),
            ('selected integration was skipped', {**passed, 'RES_INTEGRATION': 'skipped'}, 1),
            ('selected plain suite was skipped', {**passed, 'RES_CGO_FREE': 'skipped'}, 1),
            ('selected checks were skipped', {**passed, 'RES_CHECKS': 'skipped'}, 1),
            ('plan did not succeed', {**docs, 'RES_PLAN': 'skipped'}, 1),
            ('plan output is missing', {**passed, 'PLAN_RACE': ''}, 1),
            ('plan output is not a boolean', {**passed, 'PLAN_PLAIN': 'maybe'}, 1),
            ('unselected group ran and failed its result', {**docs, 'RES_LINT': 'failure'}, 1),
        ]
        for name, env, expected in cases:
            with self.subTest(name=name):
                result = subprocess.run(['bash', '-e', '-c', script], capture_output=True, text=True,
                                        env={'PATH': os.environ['PATH'], **env})
                self.assertEqual(result.returncode, expected, result.stdout + result.stderr)


if __name__ == '__main__':
    unittest.main()
