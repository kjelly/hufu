#!/usr/bin/env python3
"""Select the CI job groups a workflow event needs.

A pull request leaves the race matrices to the push on its base branch. A push
that lands one merged pull request whose head passed `ci-success` runs only
those race matrices: it does not repeat the lint, checks and plain suite that
the pull request's run executed. Apart from that, every group runs
unless the changed paths are known and prove it unnecessary. An unknown or
unreadable change set, or an unverifiable receipt, selects everything else.
"""

import http.client
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request


# lint: golangci-lint. checks: docs, vet, build and eval suites.
# race: the `test` and `integration` race matrices. plain: the `cgo-free` suite.
GROUPS = ('lint', 'checks', 'race', 'plain')
ZERO_SHA = '0' * 40

_spec = importlib.util.spec_from_file_location(
    'fix_evidence', Path(__file__).with_name('check-fix-evidence.py'))
_evidence = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_evidence)


def commit_sha(value):
    return (isinstance(value, str) and len(value) in (40, 64)
            and all(c in '0123456789abcdef' for c in value))


def git(root, *args):
    return subprocess.run(['git', *args], cwd=root, check=True, capture_output=True).stdout


def diff_paths(root, base, head):
    # Disable rename detection: moving source into docs is a source deletion.
    output = git(root, 'diff', '--no-renames', '--name-only', '-z', base, head, '--')
    return [path.decode('utf-8') for path in output.split(b'\0') if path]


def changed_paths(event_name, event, root):
    """Return the event's changed paths, or None when they cannot be established."""
    try:
        if event_name == 'pull_request':
            # The workflow checks out GitHub's test merge commit: its first
            # parent is the base and its second parent is the PR head.
            parents = git(root, 'rev-list', '--parents', '-n', '1', 'HEAD').decode().split()
            if len(parents) != 3 or parents[2] != event['pull_request']['head']['sha']:
                return None
            return diff_paths(root, parents[1], parents[0])
        if event_name == 'push':
            before, after = event['before'], event['after']
            if not (commit_sha(before) and commit_sha(after)) or before == ZERO_SHA:
                return None
            if git(root, 'rev-parse', 'HEAD').decode().strip() != after:
                return None
            git(root, 'fetch', '--no-tags', '--depth=1', 'origin', before)
            return diff_paths(root, before, after)
    except (KeyError, TypeError, ValueError, OSError, subprocess.CalledProcessError):
        return None
    return None


def landed_pull_request(event, root, get):
    """Return the number of the merged pull request this push lands, if its
    head has a passing `ci-success` receipt; otherwise None.

    `get(path)` returns decoded JSON from the GitHub API for the repository.
    """
    try:
        before, after, ref = event['before'], event['after'], event['ref']
        if not (commit_sha(before) and commit_sha(after) and isinstance(ref, str)):
            return None
        # One new commit on top of the previous tip: a squash or merge commit.
        # A rebase merge or a direct multi-commit push has no single receipt.
        parents = git(root, 'rev-list', '--parents', '-n', '1', 'HEAD').decode().split()
        if len(parents) < 2 or parents[0] != after or parents[1] != before:
            return None
        landed = [pull for pull in get(f'/commits/{after}/pulls?per_page=100')
                  if pull['merge_commit_sha'] == after]
        if len(landed) != 1:
            return None
        pull = landed[0]
        head = pull['head']['sha']
        if not pull['merged_at'] or ref != 'refs/heads/' + pull['base']['ref'] or not commit_sha(head):
            return None
        number = pull['number']
        if type(number) is not int or number < 1:
            return None
        runs = get(f'/commits/{head}/check-runs?check_name=ci-success&filter=all&per_page=100')
        gates = [run for run in runs['check_runs']
                 if run['name'] == 'ci-success' and run['app']['slug'] == 'github-actions']
        # Every gate recorded for the head must have passed, including reruns
        # and manual runs. A pending, failed or cancelled one is no receipt.
        if not gates or runs['total_count'] != len(runs['check_runs']):
            return None
        if any(run['status'] != 'completed' or run['conclusion'] != 'success' for run in gates):
            return None
        return number
    except (KeyError, TypeError, ValueError, AttributeError, OSError, subprocess.CalledProcessError,
            http.client.HTTPException):
        return None


def api_getter(base, token, repository):
    def get(path):
        request = urllib.request.Request(
            f'{base}/repos/{urllib.parse.quote(repository, safe="/")}{path}',
            headers={'Authorization': 'Bearer ' + token, 'Accept': 'application/vnd.github+json',
                     'X-GitHub-Api-Version': '2022-11-28'})
        with urllib.request.urlopen(request, timeout=15) as response:
            return json.load(response)
    return get


def select(event_name, paths, landed=None):
    """Return {group: bool} and the reason for the selection.

    `landed` is the merged pull request a push lands with a passing receipt.
    """
    groups = dict.fromkeys(GROUPS, True)
    notes = []
    if event_name == 'pull_request':
        # The plain suite executes every test on the pull request. The race
        # matrices run on the push that lands it, and on a manual run.
        groups['race'] = False
        notes.append('pull request: race runs on the push to the base branch')
    if event_name == 'push' and landed:
        # That pull request's run executed lint, the checks and every test
        # without the race detector. Only the race matrices have no receipt;
        # they execute every test again on this commit.
        groups['lint'] = groups['checks'] = groups['plain'] = False
        notes.append(f'lands pull request #{landed} with a passing ci-success: only race runs')
    if not paths:
        notes.append('change set unavailable: no group skipped for its paths')
    elif _evidence.documentation_only(paths):
        # Go tests read some documentation files, so the plain suite and the
        # documentation checks still run. Lint and the race detector observe
        # only Go code, which this change set does not touch.
        groups['lint'] = groups['race'] = False
        notes.append(f'documentation-only change ({len(paths)} paths): lint and race skipped')
    else:
        notes.append(f'source change ({len(paths)} paths): no group skipped for its paths')
    return groups, '; '.join(notes)


def main():
    event_name = os.environ.get('GITHUB_EVENT_NAME', '')
    try:
        event = json.loads(Path(os.environ['GITHUB_EVENT_PATH']).read_text())
    except (KeyError, OSError, ValueError):
        event = {}
    paths = changed_paths(event_name, event, Path.cwd()) if isinstance(event, dict) else None
    landed = None
    if event_name == 'push' and isinstance(event, dict):
        try:
            get = api_getter(os.environ['GITHUB_API_URL'], os.environ['GH_TOKEN'],
                             os.environ['GITHUB_REPOSITORY'])
        except KeyError:
            get = None
        if get is not None:
            landed = landed_pull_request(event, Path.cwd(), get)
    groups, reason = select(event_name, paths, landed)
    lines = [f'{group}={"true" if groups[group] else "false"}' for group in GROUPS]
    print(f'CI plan for {event_name or "unknown event"}: {reason}')
    print('\n'.join(lines))
    output = os.environ.get('GITHUB_OUTPUT')
    if output:
        with open(output, 'a', encoding='utf-8') as handle:
            handle.write('\n'.join(lines) + '\n')
    summary = os.environ.get('GITHUB_STEP_SUMMARY')
    if summary:
        with open(summary, 'a', encoding='utf-8') as handle:
            handle.write(f'### CI plan\n\n{reason}\n\n```text\n' + '\n'.join(lines) + '\n```\n')
    return 0


if __name__ == '__main__':
    sys.exit(main())
