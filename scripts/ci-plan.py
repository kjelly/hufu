#!/usr/bin/env python3
"""Select the CI job groups a workflow event needs.

A pull request leaves the race matrices to the push on its base branch. Apart
from that, every group runs unless the changed paths are known and prove it
unnecessary. An unknown or unreadable change set selects everything else.
"""

import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys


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


def select(event_name, paths):
    """Return {group: bool} and the reason for the selection."""
    groups = dict.fromkeys(GROUPS, True)
    notes = []
    if event_name == 'pull_request':
        # The plain suite executes every test on the pull request. The race
        # matrices run on the push that lands it, and on a manual run.
        groups['race'] = False
        notes.append('pull request: race runs on the push to the base branch')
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
    groups, reason = select(event_name, paths)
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
