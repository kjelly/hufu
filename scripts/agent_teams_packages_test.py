"""Keep every hand-maintained .agent-teams package list equal to the repository.

Go packages under .agent-teams/ fall outside ./..., so each CI and local entry
point names them explicitly. Adding a team package without updating one of
those lists silently drops it from that check (issue #113), so this test
compares each list with the Go package directories that actually exist.
"""

import re
import shlex
import subprocess
import tempfile
import tomllib
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
TEAMS = ".agent-teams"
PREFIX = f"./{TEAMS}/"


def actual_packages(root=ROOT):
    """Return .agent-teams directories holding Go files that go list would see."""
    packages = set()
    for path in (root / TEAMS).rglob("*.go"):
        relative = path.relative_to(root)
        # The go tool skips testdata and names starting with "." or "_" below
        # an explicit root; .agent-teams itself is named explicitly.
        if any(part == "testdata" or part[0] in "._" for part in relative.parts[1:]):
            continue
        packages.add(relative.parent.as_posix())
    return packages


def team_patterns(tokens):
    return [token for token in tokens if token.startswith(PREFIX)]


def coverage(patterns, packages):
    """Return the packages the patterns select and the patterns selecting none."""
    covered, stale = set(), []
    for pattern in patterns:
        path = pattern.removeprefix("./")
        if path.endswith("/..."):
            base = path.removesuffix("/...")
            matched = {p for p in packages if p == base or p.startswith(base + "/")}
        else:
            matched = {path} & packages
        if not matched:
            stale.append(pattern)
        covered |= matched
    return covered, stale


def job(workflow, name, following):
    return workflow.split(f"\n  {name}:\n", 1)[1].split(f"\n  {following}:\n", 1)[0]


def single_line(text, marker):
    lines = [line for line in text.splitlines() if marker in line]
    if len(lines) != 1:
        raise AssertionError(f"expected one line containing {marker!r}, found {len(lines)}")
    return lines[0]


def workflow_lists():
    workflow = (ROOT / ".github/workflows/ci.yml").read_text()
    lint = single_line(job(workflow, "lint", "checks"), "args: --timeout")
    vet = single_line(job(workflow, "checks", "test"), "go vet -p 2 ")
    return {
        "ci.yml lint job (golangci-lint args)": team_patterns(shlex.split(lint.split("args:", 1)[1])),
        "ci.yml checks job (go vet)": team_patterns(shlex.split(vet.split("run:", 1)[1])),
    }


def testlayers_list():
    source = (ROOT / "scripts/testlayers/main.go").read_text()
    call = single_line(source, 'exec.Command("go", "list", "-json"')
    return {"scripts/testlayers go list": team_patterns(re.findall(r'"([^"]*)"', call))}


def lint_scopes(tasks):
    """Return the lint-* tasks that `mise run lint` invokes, in order."""
    loop = single_line(tasks["lint"]["run"], "for scope in ")
    return loop.split("for scope in ", 1)[1].split(";", 1)[0].split()


def mise_lists():
    tasks = tomllib.loads((ROOT / ".mise.toml").read_text())["tasks"]
    # Only scopes the aggregate lint task runs count: a lint-* task it does
    # not invoke leaves its packages out of `mise run lint`.
    lint = [
        pattern
        for name in lint_scopes(tasks)
        for pattern in team_patterns(shlex.split(tasks[name]["run"]))
    ]
    return {
        ".mise.toml lint task (lint-* scopes it runs)": lint,
        ".mise.toml vet task": team_patterns(shlex.split(tasks["vet"]["run"])),
        ".mise.toml test task": [
            pattern
            for command in mise_test_commands(tasks)
            for pattern in team_patterns(command)
        ],
    }


def mise_test_commands(tasks):
    return [
        shlex.split(line)
        for line in tasks["test"]["run"].splitlines()
        if line.startswith("go test ")
    ]


class AgentTeamsPackageListTest(unittest.TestCase):
    def test_every_list_covers_exactly_the_repository_packages(self):
        packages = actual_packages()
        self.assertTrue(packages, "no Go packages found under .agent-teams")
        lists = {**workflow_lists(), **testlayers_list(), **mise_lists()}
        for name, patterns in lists.items():
            with self.subTest(list=name):
                covered, stale = coverage(patterns, packages)
                self.assertEqual(stale, [], f"{name} names patterns matching no Go package")
                self.assertEqual(sorted(packages - covered), [], f"{name} misses .agent-teams packages")

    def run_test_task(self, *args, fail_at=0):
        script = tomllib.loads((ROOT / ".mise.toml").read_text())["tasks"]["test"]["run"]
        stub = r"""
calls=0
go() {
    if [[ "$1" == list ]]; then
        case "$*" in
            "list -p 2 -race ./...") echo example/raceonly ;;
            "list -p 2 ./...") ;;
            *) return 11 ;;
        esac
        printf '%s\n' example/first github.com/kjelly/hufu/internal/team github.com/kjelly/hufu/internal/team/process
        return
    fi
    printf '%s\t' "$@"
    echo
    calls=$((calls+1))
    [[ $calls != $fail_at ]] || return 12
}
"""
        return subprocess.run(
            ["bash", "-c", f"fail_at={fail_at}\n" + stub + script, "test", *args],
            text=True, capture_output=True, check=False,
        )

    def test_full_test_task_partitions_team_once(self):
        result = self.run_test_task("-count=1", "-json", "-v", "-race")
        self.assertEqual(result.returncode, 0, result.stderr)
        commands = [line.rstrip("\t").split("\t") for line in result.stdout.splitlines()]
        base = ["test", "-p", "2", "-timeout", "30m"]
        for command in commands:
            self.assertEqual(command[:5], base)
            self.assertEqual(command[-4:], ["-count=1", "-json", "-v", "-race"])
            self.assertNotIn("-short", command)
        other, *team = [command[5:-4] for command in commands]
        self.assertEqual(other, ["example/raceonly", "example/first", "github.com/kjelly/hufu/internal/team/process",
                                 *team_patterns(other)])
        multipart = "TestHufuPRReviewsBoundedPartsForEveryModel"
        self.assertEqual(len(team), 5)
        self.assertEqual(team[-1], ["-run", f"^{multipart}$", "./internal/team"])
        names = {"Example", "FuzzInput", "Test", "Test_Extra", "Test中文", multipart + "Extra"}
        names.update("Test" + letter for letter in "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
        for path in (ROOT / "internal/team").glob("*_test.go"):
            names.update(re.findall(r"(?m)^func (Test\w*)\(", path.read_text()))
        self.assertIn(multipart, names)
        boundaries = {"TestA": 0, "TestG": 0, "TestH": 1, "TestQ": 1,
                      "TestR": 2, "TestS": 3, "FuzzInput": 3, multipart: 4}
        for name in names:
            matches = []
            for index, command in enumerate(team):
                self.assertEqual(command[-1], "./internal/team")
                flags = dict(zip(command[:-1:2], command[1:-1:2], strict=True))
                if re.search(flags.get("-run", ""), name) and not re.search(flags.get("-skip", "(?!)"), name):
                    matches.append(index)
            self.assertEqual(len(matches), 1, name)
            if name in boundaries:
                self.assertEqual(matches[0], boundaries[name], name)

    def test_full_test_task_stops_on_failure_and_rejects_filter_overrides(self):
        result = self.run_test_task(fail_at=3)
        self.assertEqual(result.returncode, 12)
        self.assertNotIn("example/raceonly", result.stdout)
        self.assertEqual(len(result.stdout.splitlines()), 3)
        for args in (
            ("-run=TestOne",), ("-skip", "TestOne"), ("--test.run=TestFoo",),
            ("-short",), ("-list=.",), ("-list", "."), ("-count=0",), ("-count", "0"),
            ("-timeout=0",), ("-timeout", "1h"), ("-p=8",), ("-p", "8"),
        ):
            with self.subTest(args=args):
                result = self.run_test_task(*args)
                self.assertEqual(result.returncode, 2)
                self.assertEqual(result.stdout, "")

    def test_lint_task_runs_every_lint_scope(self):
        tasks = tomllib.loads((ROOT / ".mise.toml").read_text())["tasks"]
        scopes = lint_scopes(tasks)
        defined = sorted(name for name in tasks if name.startswith("lint-"))
        self.assertEqual(len(scopes), len(set(scopes)), "mise lint task repeats a scope")
        self.assertEqual(sorted(scopes), defined, "mise lint task and lint-* tasks differ")

    def test_lint_scopes_parses_the_aggregate_loop(self):
        cases = [
            {"name": "listed scopes", "run": "f() {\n  for scope in lint-a lint-b; do\n    x\n  done\n}\n",
             "scopes": ["lint-a", "lint-b"]},
            {"name": "single scope", "run": "for scope in lint-a; do x; done", "scopes": ["lint-a"]},
        ]
        for case in cases:
            with self.subTest(case=case["name"]):
                self.assertEqual(lint_scopes({"lint": {"run": case["run"]}}), case["scopes"])
        with self.assertRaises(AssertionError):
            lint_scopes({"lint": {"run": "mise run lint-a"}})

    def test_coverage_reports_drift(self):
        packages = {f"{TEAMS}/a/x", f"{TEAMS}/a/x/y", f"{TEAMS}/b"}
        cases = [
            {"name": "exact and recursive", "patterns": [f"{PREFIX}a/x/...", f"{PREFIX}b"],
             "covered": packages, "stale": []},
            {"name": "missing package", "patterns": [f"{PREFIX}a/x/..."],
             "covered": {f"{TEAMS}/a/x", f"{TEAMS}/a/x/y"}, "stale": []},
            {"name": "exact root skips children", "patterns": [f"{PREFIX}a/x", f"{PREFIX}b"],
             "covered": {f"{TEAMS}/a/x", f"{TEAMS}/b"}, "stale": []},
            {"name": "removed package", "patterns": [f"{PREFIX}a/x/...", f"{PREFIX}b", f"{PREFIX}gone"],
             "covered": packages, "stale": [f"{PREFIX}gone"]},
            {"name": "recursive child and empty parent", "patterns": [f"{PREFIX}a/x/y/...", f"{PREFIX}a"],
             "covered": {f"{TEAMS}/a/x/y"}, "stale": [f"{PREFIX}a"]},
        ]
        for case in cases:
            with self.subTest(case=case["name"]):
                covered, stale = coverage(case["patterns"], packages)
                self.assertEqual(covered, case["covered"])
                self.assertEqual(stale, case["stale"])

    def test_actual_packages_skips_directories_go_ignores(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            for relative in ("team/pkg/a.go", "team/pkg/testdata/b.go", "team/_tool/c.go",
                             "team/.hidden/d.go", "team/pkg/notes.md"):
                path = root / TEAMS / relative
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text("package x\n")
            self.assertEqual(actual_packages(root), {f"{TEAMS}/team/pkg"})


if __name__ == "__main__":
    unittest.main()
