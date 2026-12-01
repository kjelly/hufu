"""Convert a PR after its current CI run fails."""

import json
import os
from pathlib import Path
import subprocess


CI_PATH = ".github/workflows/ci.yml"
CI_BASES = {"main", "master"}
CONVERT = """
mutation($id: ID!) {
  convertPullRequestToDraft(input: {pullRequestId: $id}) {
    pullRequest { isDraft state headRefOid baseRefName }
  }
}
"""


def github(*args):
    output = subprocess.check_output(["gh", "api", *args], text=True)
    return json.loads(output)


def list_pages(api, path, **parameters):
    args = [path, "--method", "GET", "--paginate", "--slurp", "-f", "per_page=100"]
    for name, value in parameters.items():
        args.extend(["-f", f"{name}={value}"])
    return api(*args)


def same_source(pr, run, repo_id):
    return (
        (pr["head"].get("repo") or {}).get("id") == run["head_repository"]["id"]
        and pr["head"]["ref"] == run["head_branch"]
        and pr["base"]["repo"]["id"] == repo_id
    )


def find_pr(api, path, run, repo_id):
    linked = run["pull_requests"]
    if linked:
        candidates = [
            pr for pr in linked
            if same_source(pr, run, repo_id) and pr["head"]["sha"] == run["head_sha"]
        ]
    else:
        owner = run["head_repository"]["owner"]["login"]
        pages = list_pages(api, f"{path}/pulls", state="all", head=f"{owner}:{run['head_branch']}")
        # Include historical candidates. Another PR from this branch could have
        # closed or moved to a different SHA since the failed run started.
        candidates = [
            pr for page in pages for pr in page
            if same_source(pr, run, repo_id)
            and pr["created_at"] <= run["created_at"]
            and (not pr["closed_at"] or pr["closed_at"] >= run["created_at"])
        ]
    if len(candidates) == 1:
        return candidates[0]
    return None


def latest_failure(api, path, run):
    pages = list_pages(
        api, f"{path}/actions/workflows/ci.yml/runs",
        event="pull_request", branch=run["head_branch"], head_sha=run["head_sha"],
    )
    matching = [
        item for page in pages for item in page["workflow_runs"]
        if (item.get("head_repository") or {}).get("id") == run["head_repository"]["id"]
    ]
    if not matching or any(page["total_count"] >= 1000 for page in pages):
        return False
    latest = max(matching, key=lambda item: item["run_number"])
    return (
        latest["id"] == run["id"]
        and latest["run_attempt"] == run["run_attempt"]
        and latest["status"] == "completed"
        and latest["conclusion"] == "failure"
    )


def draft_after_failure(event, repository, api=github):
    run = event["workflow_run"]
    if not (
        event["action"] == "completed"
        and run["event"] == "pull_request"
        and run["path"] == CI_PATH
        and run["conclusion"] == "failure"
        and run["head_repository"]
        and run["head_branch"]
        and run["head_sha"]
    ):
        return "Skipped: not an eligible PR CI failure."

    path = f"repos/{repository}"
    repo_id = event["repository"]["id"]
    candidate = find_pr(api, path, run, repo_id)
    if candidate is None:
        return "Skipped: CI could not be matched to a unique PR."
    number = candidate["number"]
    pages = list_pages(api, f"{path}/issues/{number}/events")
    if any(
        item["event"] in {"base_ref_changed", "reopened"} and item["created_at"] >= run["created_at"]
        for page in pages for item in page
    ):
        return f"Skipped: PR #{number} was retargeted or reopened after this CI run began."
    if not latest_failure(api, path, run):
        return "Skipped: failure is no longer the latest CI result."

    pr = api(f"{path}/pulls/{number}")
    if not (
        pr["state"] == "open"
        and not pr["draft"]
        and same_source(pr, run, repo_id)
        and pr["base"]["ref"] in CI_BASES
        and pr["base"]["ref"] == candidate["base"]["ref"]
        and pr["head"]["sha"] == run["head_sha"]
    ):
        return f"Skipped: PR #{number} is no longer open and Ready on the failing revision."

    result = api("graphql", "-f", f"query={CONVERT}", "-f", f"id={pr['node_id']}")
    updated = result["data"]["convertPullRequestToDraft"]["pullRequest"]
    if updated != {
        "isDraft": True, "state": "OPEN", "headRefOid": run["head_sha"],
        "baseRefName": pr["base"]["ref"],
    }:
        raise RuntimeError(f"Draft conversion returned an unexpected state or revision for PR #{number}")
    return f"Converted PR #{number} to draft after CI run {run['id']} attempt {run['run_attempt']} failed."


if __name__ == "__main__":
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text(encoding="utf-8"))
    print(draft_after_failure(event, os.environ["GITHUB_REPOSITORY"]))
