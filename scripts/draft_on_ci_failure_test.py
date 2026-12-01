import copy
import unittest

import draft_on_ci_failure as automation


class DraftAfterFailureTest(unittest.TestCase):
    def setUp(self):
        self.run_event = {
            "id": 20, "run_number": 5, "run_attempt": 1,
            "status": "completed", "conclusion": "failure", "event": "pull_request",
            "path": automation.CI_PATH, "head_branch": "topic",
            "head_sha": "head", "head_repository": {"id": 2, "owner": {"login": "fork"}},
            "created_at": "2026-12-01T00:10:00Z", "pull_requests": [],
        }
        self.pr = {
            "number": 10, "state": "open", "draft": False, "node_id": "PR_ID",
            "created_at": "2026-12-01T00:00:00Z", "closed_at": None,
            "head": {"ref": "topic", "sha": "head", "repo": {"id": 2}},
            "base": {"ref": "main", "repo": {"id": 1}},
        }
        self.calls = []

    def execute(self, *, runs=None, pages=None, current=None, result=None, events=None):
        responses = {
            "repos/owner/repo/pulls": [[self.pr]] if pages is None else pages,
            "repos/owner/repo/actions/workflows/ci.yml/runs": [
                {"total_count": len(runs or [self.run_event]),
                 "workflow_runs": [self.run_event] if runs is None else runs},
            ],
            "repos/owner/repo/issues/10/events": [] if events is None else events,
            "repos/owner/repo/pulls/10": self.pr if current is None else current,
            "graphql": {"data": {"convertPullRequestToDraft": {"pullRequest": {
                "isDraft": True, "state": "OPEN", "headRefOid": "head", "baseRefName": "main",
            } if result is None else result}}},
        }

        def api(*args):
            path = args[0]
            self.calls.append(path)
            if path == "graphql":
                self.assertIn("id=PR_ID", args)
            if path == "repos/owner/repo/pulls":
                self.assertIn("--paginate", args)
                self.assertIn("state=all", args)
                self.assertIn(f"head={self.run_event['head_repository']['owner']['login']}:topic", args)
            if path.endswith("/runs"):
                self.assertIn("head_sha=head", args)
                self.assertIn("branch=topic", args)
                self.assertIn("event=pull_request", args)
            return responses[path]

        self.calls.clear()
        return automation.draft_after_failure(
            {"action": "completed", "repository": {"id": 1}, "workflow_run": self.run_event},
            "owner/repo", api,
        )

    def test_fork_without_linked_pr_uses_paginated_branch_lookup(self):
        wrong_repo = copy.deepcopy(self.pr)
        wrong_repo["head"]["repo"]["id"] = 3
        other_run = dict(self.run_event, id=21, run_number=6, head_repository={"id": 3})
        self.assertIn("Converted PR #10", self.execute(pages=[[wrong_repo], [self.pr]],
                                                       runs=[other_run, self.run_event]))
        self.assertEqual(self.calls[-2:], ["repos/owner/repo/pulls/10", "graphql"])

    def test_same_repository_uses_linked_pr_when_present(self):
        self.run_event["head_repository"] = {"id": 1, "owner": {"login": "owner"}}
        self.pr["head"]["repo"]["id"] = 1
        for linked in ([self.pr], []):
            with self.subTest(linked=bool(linked)):
                self.run_event["pull_requests"] = linked
                self.assertIn("Converted PR #10", self.execute())
                self.assertEqual("repos/owner/repo/pulls" in self.calls, not linked)

    def test_ineligible_run_does_not_call_github(self):
        for fields in ({"event": "push"}, {"conclusion": "cancelled"}, {"conclusion": "success"},
                       {"path": ".github/workflows/fix-evidence.yml"}, {"head_repository": None}):
            with self.subTest(fields=fields):
                original = self.run_event.copy()
                self.run_event.update(fields)
                self.assertIn("not an eligible", self.execute())
                self.assertEqual(self.calls, [])
                self.run_event = original

    def test_unknown_or_ambiguous_pr_does_not_convert(self):
        other_pr = copy.deepcopy(self.pr)
        other_pr.update(number=11, state="closed", closed_at="2026-12-01T00:15:00Z")
        other_pr["base"]["ref"] = "master"
        other_pr["head"]["sha"] = "different"
        created_later = dict(self.pr, created_at="2026-12-01T00:11:00Z")
        for pages in ([], [[created_later]], [[other_pr], [self.pr]]):
            with self.subTest(pages=pages):
                self.assertIn("unique PR", self.execute(pages=pages))
                self.assertNotIn("graphql", self.calls)

    def test_newer_run_or_attempt_supersedes_failure(self):
        for newer in (
            dict(self.run_event, id=21, run_number=6, status="queued"),
            dict(self.run_event, id=21, run_number=6, conclusion="success"),
            dict(self.run_event, run_attempt=2, status="in_progress", conclusion=None),
            dict(self.run_event, status="queued", conclusion=None),
        ):
            with self.subTest(newer=newer):
                runs = [newer] if newer["id"] == self.run_event["id"] else [self.run_event, newer]
                self.assertIn("no longer the latest", self.execute(runs=runs))
                self.assertNotIn("graphql", self.calls)

    def test_retargeted_or_reopened_pr_skips_stale_failure(self):
        for event_type in ("base_ref_changed", "reopened"):
            with self.subTest(event_type=event_type):
                events = [[{"event": event_type, "created_at": "2026-12-01T00:11:00Z"}]]
                self.assertIn("retargeted or reopened", self.execute(events=events))
                self.assertNotIn("graphql", self.calls)

    def test_rechecks_pr_immediately_before_conversion(self):
        for fields in ({"draft": True}, {"state": "closed"}, {"head": dict(self.pr["head"], sha="new")},
                       {"base": dict(self.pr["base"], ref="master")}):
            with self.subTest(fields=fields):
                self.assertIn("no longer open and Ready", self.execute(current=dict(self.pr, **fields)))
                self.assertNotIn("graphql", self.calls)

    def test_reports_revision_change_during_mutation(self):
        with self.assertRaisesRegex(RuntimeError, "unexpected state or revision"):
            self.execute(result={
                "isDraft": True, "state": "OPEN", "headRefOid": "new", "baseRefName": "main",
            })


if __name__ == "__main__":
    unittest.main()
