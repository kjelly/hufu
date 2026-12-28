"""Run fresh contracts and the complement of their top-level Go selections."""

from collections import defaultdict
from pathlib import Path
import shlex
import subprocess
import sys
import tomllib


def remainder(tasks, contracts):
    # Expand the full task's hidden patterns too. A contract on a parent
    # package does not cover any subpackages selected by /....
    hidden = [word for line in tasks["test"]["run"].splitlines()
              if line.startswith("go test ") for word in shlex.split(line)
              if word.startswith("./.agent-teams/")]
    if not hidden:
        raise ValueError("missing full-suite hidden packages")
    packages = subprocess.check_output(
        ["go", "list", "-p", "2", "-f", "{{.Dir}}", "./...", *hidden],
        text=True).splitlines()
    packages = {"./" + Path(pkg).resolve().relative_to(Path.cwd()).as_posix() for pkg in packages}

    excluded = defaultdict(list)
    for command in contracts:
        pattern = command[command.index("-run") + 1] if "-run" in command else None
        for pkg in command:
            if not pkg.startswith("./"):
                continue
            # The multipart exclusion is covered by its own earlier run.
            if "-skip" in command and command[command.index("-skip") + 1] not in excluded[pkg]:
                raise ValueError(f"uncovered contract exclusion for {pkg}")
            excluded[pkg].append(pattern)

    base = ["go", "test", "-p", "2", "-timeout", "30m", "-count=1"]
    other = sorted(packages - excluded.keys())
    if other:
        yield [*base, *other]
    for pkg, patterns in excluded.items():
        if None in patterns:
            continue
        skip = "|".join(patterns)
        if pkg == "./internal/team":
            # Preserve the full task's package timers. Multipart already ran.
            for group in ("^Test[A-G]", "^Test[H-Q]", "^TestR"):
                yield [*base, pkg, "-run", group, "-skip", skip]
            skip += "|^Test[A-R]"
        yield [*base, pkg, "-skip", skip]


def groups():
    tasks = tomllib.loads(Path(".mise.toml").read_text())["tasks"]
    contracts = [shlex.split(line) for line in tasks["test-contracts"]["run"]]
    remaining = list(remainder(tasks, contracts))
    return (("test-contracts", contracts), ("remaining tests", remaining))


def main(args):
    if args not in ([], ["-json"]):
        sys.exit("Combined tests accept only -json")
    passed = True
    for name, commands in groups():
        success = all(subprocess.run(command + args).returncode == 0 for command in commands)
        print(name, "PASS" if success else "FAIL", file=sys.stderr)
        passed &= success
    print("test (full suite)", "PASS" if passed else "FAIL", file=sys.stderr)
    return int(not passed)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
