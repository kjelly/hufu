"""Offline repair for trusted local Python fixtures. See ci_repair_test.py for input.

The operator pins the B1 scope, unittest IDs, editable arithmetic return and
expected A1 conditions in case. Supply one strict eval compare pair from the
trusted evaluator. The case budget covers BOTH settlements. Replay itself
uses no model. Only the proposed replacement expression is untrusted.

Keep the verifier's record separate from the proposed patch. At handoff call
publishable with that trusted record, the original case and actual patch.
This module has no publisher. A checkout isolates edits, not hostile tests.
"""

import ast
import difflib
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys
import tempfile

from ci_failures import SCOPE, classify


def digest(data):
    return hashlib.sha256(json.dumps(data, sort_keys=True, allow_nan=False).encode()).hexdigest()


def evidence(reports, case):
    scope = {key: case[key] for key in SCOPE}
    report, = [r for r in reports if all(r[k] == v for k, v in scope.items())]
    rows = [dict(obs, **scope) for obs in report["observations"]]
    if not isinstance(scope["sha"], str) or not re.fullmatch("[0-9a-f]{40}", scope["sha"]):
        raise ValueError
    if classify(rows) != [report] or report["classification"] != "consistent_failure":
        raise ValueError
    return report


def settlement(report, case):
    pair, = report["pairs"]
    if report["comparable"] is not True or pair["comparable"] is not True:
        raise ValueError
    expected = case["conditions"]
    if (expected["source_sha"] != case["sha"] or type(expected["max_run_micros"]) is not int
            or expected["max_run_micros"] <= 0):
        raise ValueError
    for key in ("input_hash", "environment_hash", "acceptance_hash"):
        if not re.fullmatch("sha256:[a-f0-9]{64}", expected[key]):
            raise ValueError
    labels = ["baseline", "candidate"]
    samples = pair["samples"]
    if sorted(s["selection"]["group"] for s in samples) != labels:
        raise ValueError
    ids = {s["selection"]["run_id"] for s in samples}
    if len(ids) != 2 or not all(ids) or any(s["observed"] != expected for s in samples):
        raise ValueError
    groups = report["groups"]
    if sorted(g["group"] for g in groups) != labels:
        raise ValueError
    total = 0
    for group in groups:
        cost = group["total_cost_micros"]
        if (group["run_count"] != 1 or group["incomplete_cost_run_count"] != 0
                or type(cost) is not int or cost < 0):
            raise ValueError
        if group["group"] == "candidate" and group["accepted_run_count"] != 1:
            raise ValueError
        total += cost
    return total


def candidate(case, original, proposal):
    # Reconstruct the whole edit. Never apply a submitted diff or execute a
    # proposed command. Only arithmetic on existing arguments is supported.
    path = case["path"]
    if not isinstance(proposal, dict) or list(proposal) != [path]:
        raise ValueError
    expr = proposal[path]
    if not isinstance(expr, str) or not re.fullmatch(r"[a-zA-Z0-9_ +*()/-]{1,128}", expr):
        raise ValueError
    old = case["expression"]
    names = {n.id for n in ast.walk(ast.parse(old, mode="eval")) if isinstance(n, ast.Name)}
    for node in ast.walk(ast.parse(expr, mode="eval")):
        if not isinstance(node, (ast.Expression, ast.BinOp, ast.Add, ast.Sub, ast.Mult,
                                 ast.Div, ast.FloorDiv, ast.Name, ast.Load, ast.Constant)):
            raise ValueError
        if isinstance(node, ast.Name) and node.id not in names:
            raise ValueError
    line = f"    return {old}\n"
    lines = original.splitlines(keepends=True)
    if not original.endswith("\n") or lines.count(line) != 1 or expr == old:
        raise ValueError
    lines[lines.index(line)] = f"    return {expr}\n"
    return "".join(lines)


# A skipped, absent, unexpected-success or errored test cannot prove either
# reproduction or success. Run a fresh interpreter for each frozen test ID.
RUN_TEST = """
import sys, unittest
sys.path.insert(0, ".")
name = sys.argv[1]
suite = unittest.defaultTestLoader.loadTestsFromName(name)
class Result(unittest.TestResult):
    def startTest(self, test):
        self.test_id = test.id()
        super().startTest(test)

result = Result()
suite.run(result)
if result.testsRun != 1 or result.test_id != name or result.skipped or result.errors or result.expectedFailures:
    sys.exit(2)
if result.wasSuccessful():
    sys.exit(10)
sys.exit(11 if result.failures else 2)
"""


def run_test(root, name, timeout):
    proc = subprocess.run([sys.executable, "-I", "-B", "-c", RUN_TEST, name],
                          cwd=root, env={}, timeout=timeout, stdin=subprocess.DEVNULL,
                          stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return {10: "pass", 11: "fail"}.get(proc.returncode, "error")


def verify(root, case, original, source, record):
    path = case["path"]
    file = root / path
    patch = "".join(difflib.unified_diff(
        original.splitlines(True), source.splitlines(True), "a/" + path, "b/" + path))
    # Pin the full tree before either test can leave side effects.
    def git(*args):
        return subprocess.check_output(["git", *args], cwd=root, env={},
                                       timeout=case["timeout"], stderr=subprocess.DEVNULL)

    git("add", "--", path)
    tree = git("write-tree").decode().strip()
    for name in (case["target"], case["regression"]):
        record["tests"].append(run_test(root, name, case["timeout"]))
        if record["tests"][-1] != "pass":
            return dict(record, reason="verification_failed")
    if file.read_bytes() != source.encode():
        return dict(record, reason="candidate_changed")
    return dict(record, reason="verified", patch=patch, candidate_digest=digest(patch),
                tree=tree, source=source)


def publishable(record, case, patch):
    return (record.get("reason") == "verified" and record.get("tests") == ["fail", "pass", "pass"]
            and record.get("case_digest") == digest(case) and record.get("sha") == case["sha"]
            and record.get("candidate_digest") == digest(patch))


def checkout(repo, root, case):
    for args in (["clone", "--shared", "--no-checkout", "--", str(Path(repo).resolve()), str(root)],
                 ["-C", str(root), "checkout", "--detach", case["sha"]]):
        subprocess.run(["git", *args], check=True, timeout=case["timeout"], env={},
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def replay(repo, reports, case, economics, proposal):
    record = dict(tests=[])
    try:
        report = evidence(reports, case)
        record.update(sha=case["sha"], case_digest=digest(case), report=report,
                      economics_digest=digest(economics), cost_micros=settlement(economics, case))
        if record["cost_micros"] > case["conditions"]["max_run_micros"]:
            return dict(record, reason="budget_exhausted")
        path = case["path"]
        if (not re.fullmatch(r"[a-zA-Z_]\w*\.py", path) or path.startswith("test")
                or path.endswith("_test.py") or case["target"] == case["regression"]
                or not case["timeout"] > 0):
            raise ValueError
    except (KeyError, ValueError, TypeError):
        return dict(record, reason="insufficient_evidence")

    try:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "baseline"
            checkout(repo, root, case)
            file = root / path
            if file.is_symlink() or not file.is_file():
                return dict(record, reason="out_of_scope")
            original = file.read_bytes().decode()
            record["tests"].append(run_test(root, case["target"], case["timeout"]))
            if record["tests"] != ["fail"]:
                return dict(record, reason="not_reproduced")
            try:
                source = candidate(case, original, proposal)
            except (SyntaxError, ValueError, TypeError):
                return dict(record, reason="out_of_scope")
            # Discard any test side effects. Only the frozen source edit
            # crosses into the independent verifier's clean checkout.
            root = Path(tmp) / "candidate"
            checkout(repo, root, case)
            file = root / path
            file.write_text(source)
            file.chmod(0o444)
            return verify(root, case, original, source, record)
    except subprocess.TimeoutExpired:
        return dict(record, reason="timeout")
    except (OSError, subprocess.CalledProcessError, UnicodeError):
        return dict(record, reason="checkout_failed")
