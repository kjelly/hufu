"""Run a frozen C1 model comparison manually or from cron. See docs/reference/model-reassessment.md."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys


def write(path, data):
    path.write_text(json.dumps(data, indent=2, sort_keys=True, allow_nan=False) + "\n")


def compare(path):
    # Exit 1 also carries C1's complete report for incomparable pairs.
    proc = subprocess.run(["hufu", "eval", "compare", path], capture_output=True)
    if proc.returncode not in (0, 1) or not proc.stdout:
        raise ValueError("comparison failed; check the manifest and hufu version")
    report = json.loads(proc.stdout)
    if not report.get("model_evaluation") or report["comparable"] is not (proc.returncode == 0):
        raise ValueError("expected a C1 model evaluation")
    return report


def normalize(source, raw):
    plan = json.loads(raw)
    resolved = True
    for case in plan["cases"]:
        for rep in case["repetitions"]:
            for run in rep["runs"]:
                workspace = run.get("workspace")
                if not workspace:
                    resolved = False
                    continue
                run["workspace"] = str((source.parent / workspace).resolve())
                if run["workspace"] != workspace:
                    resolved = False
    return plan, resolved


def freeze(directory, plan):
    path = directory / "manifest.json"
    write(path, plan)
    return compare(path)


def collect(executable, plan, directory, summary):
    if os.environ.get("REASSESS_APPROVED_SHA256") != summary["sha256"]:
        return "unauthorized"
    budget = os.environ.get("REASSESS_BUDGET_MICROS", "")
    if not budget.isdecimal() or int(budget) <= 0:
        return "missing_budget"
    limit = min(int(budget), plan["model_evaluation"]["budget_micros"])
    # Reserve the worst case for the entire batch. Never launch a partial pair.
    slots = []
    reserve = 0
    for case in plan["cases"]:
        cap = case.get("max_run_micros") or 0
        if cap <= 0:
            return "missing_budget"
        for rep in case["repetitions"]:
            if sorted(r["group"] for r in rep["runs"]) != ["baseline", "candidate"]:
                return "incomplete_plan"
            slots.extend(rep["runs"])
            reserve += 2 * cap
    if reserve > limit:
        return "budget_exhausted"

    summary.update(collection="started", reserved_micros=reserve)
    write(directory / "summary.json", summary)
    write(directory / "plan.json", plan)
    proc = subprocess.run([executable, str(reserve)], input=json.dumps(plan).encode(),
                          capture_output=True, check=True)
    selections = json.loads(proc.stdout)
    if not isinstance(selections, list) or len(selections) != len(slots):
        raise ValueError("expected one new selection per slot")
    seen = {slot.get("run_id") for slot in slots}
    for slot, selection in zip(slots, selections):
        if set(selection) != {"workspace", "branch_id", "run_id"} or not Path(selection["workspace"]).is_absolute():
            raise ValueError("expected absolute workspace, branch_id and run_id")
        if not selection["run_id"] or selection["run_id"] in seen:
            raise ValueError("expected fresh run IDs")
        seen.add(selection["run_id"])
        slot.update(selection)
    return "collected"


def import_samples(source, directory):
    # The operator attests the fix and passing regression for this exact
    # de-identified export. Never take approval from the export itself.
    if os.environ.get("REASSESS_FIX_VERIFIED") != "yes":
        return "fix_unverified"
    approved = os.environ.get("REASSESS_REGRESSION_PASSED_SHA256")
    if not approved:
        return "missing_regression"
    raw = source.read_bytes()
    if hashlib.sha256(raw).hexdigest() != approved:
        return "unapproved_export"
    plan, resolved = normalize(source, raw)
    if not resolved:
        return "unresolved_workspace"
    target = directory / "import"
    target.mkdir()
    report = freeze(target, plan)
    write(target / "report.json", report)
    return "imported"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("--live", metavar="COLLECTOR")
    parser.add_argument("--import-samples", type=Path)
    args = parser.parse_args()
    directory = args.output
    directory.mkdir(mode=0o700)
    raw = args.manifest.read_bytes()
    summary = {"sha256": hashlib.sha256(raw).hexdigest(), "collection": "offline"}
    plan, resolved = normalize(args.manifest, raw)
    report = freeze(directory, plan)
    if args.live is not None:
        # Moving identical approved bytes must not change the workspaces.
        if not resolved:
            summary["collection"] = "unresolved_workspace"
        else:
            summary["collection"] = collect(args.live, plan, directory, summary)
        if summary["collection"] == "collected":
            report = freeze(directory, plan)
    write(directory / "report.json", report)
    # Record the settled primary result first. A broken import must not hide it.
    write(directory / "summary.json", summary)
    if args.import_samples:
        summary["import"] = import_samples(args.import_samples, directory)
        write(directory / "summary.json", summary)
    return int(not report["comparable"])


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError, TypeError, subprocess.CalledProcessError) as exc:
        sys.exit(f"Reassessment failed ({type(exc).__name__}). Check inputs and any reserved batch before rerunning.")
