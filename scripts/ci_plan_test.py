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


class CommandTests(unittest.TestCase):
    def run_plan(self, directory, event_name, event):
        root = Path(directory)
        (root / 'event.json').write_text(event if isinstance(event, str) else json.dumps(event))
        env = {**os.environ, 'GITHUB_EVENT_NAME': event_name, 'GITHUB_EVENT_PATH': str(root / 'event.json'),
               'GITHUB_OUTPUT': str(root / 'output'), 'GITHUB_STEP_SUMMARY': str(root / 'summary')}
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
