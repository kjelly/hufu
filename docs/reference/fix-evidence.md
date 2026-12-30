# Fix evidence and acceptance

> Status: active
> Authority: reference
> Verified-Commit: — (working tree; pending commit)
> Supersedes: —
> Superseded-By: —

Use this workflow for bug fixes and behavior changes. Scale investigation to
the risk; documentation and routine maintenance do not require a fabricated
root cause or unnecessary tests.

## Before changing behavior

Define the trigger, expected outcome, target/version/environment and affected
boundary. Distinguish observed facts, confirmed causes, hypotheses and missing
evidence. Reproduce the failure offline when possible, retaining the necessary
redacted request, response and repair evidence through supported interfaces.
If evidence is missing, improve diagnostics and label the original cause
unresolved rather than guessing it.

Inspect related failure modes and consumers before choosing the fix. For a long
workflow, use scripted faults to cover relevant format/length errors, transport
failures, bounded repair, cancellation, checkpoint reuse and preservation of
completed work. Preserve judgments, receipts and source data; raising limits,
truncating claims or weakening a gate needs a justified design, not a green run.

## Validation and completion

For a result or handoff failure, record three checkpoints. The tool work and
its receipt are durable, the result is validated against its bound contract,
and the workflow meets its final acceptance criteria. If result validation
fails after the work is durable, preserve the work and use result-only repair.
After a result changes, reopen affected handoffs and final acceptance.

Use this order for the offline regression. Reproduce the original failure at
the rejecting boundary, verify the fix, reopen the persisted state, and drive
the affected consumers through acceptance. Check unchanged work and receipts,
bounded repeated failures, and cancellation or interruption where applicable.
Then run the full validation gates. An authorized original-workload resume
uses the proved path and records its own final acceptance.

Verify the original failure, relevant neighboring cases and affected integration
boundary before running broader required checks. Keep required gates and reuse
passed results for unchanged source/settings. An existing test may be the
regression if its before/after evidence demonstrates the defect.

Live execution stays within existing authorization for the named target,
operations and budget. A new permission is needed only outside that scope.
Offline success, one compliant model response and a passing probe demonstrate
their tested scope; none alone proves the whole target workflow completed.
When that workflow fails again after a claimed fix, revisit the evidence,
acceptance boundary and recovery design before another patch or full rerun.
After two unsuccessful fixes for the same workflow failure, suspend further
commits and open an architecture review. Record the observed transitions,
contract expectations and test evidence in the ADR before resuming commits.

Record the remaining limitations and a supported recovery path that retains
completed work. Do not use the user repeatedly rerunning the full workflow as
the primary test strategy. Diagnostic improvements can be delivered separately
while the original workflow remains unresolved.

## Counting recurring fixes

Count recurrences by failure class as well as by workflow. A class is the
rejecting boundary together with the kind of defect, such as a rejected result
that has no repair path or a redaction rule that masks source text. A new
Issue number, field name or role does not start a new class. Before the third
fix for one class within two weeks, review the design with
[hufu-retro](../../.agents/skills/hufu-retro/SKILL.md). Record in the PR the
shared cause, or the evidence that the cases are unrelated. Inspect the target
branch with
`git log --first-parent --since='2 weeks ago' <base> -- <paths>`. Include
shared code and other roles that use the same contract. Read the diffs and
tests regardless of commit title. Count distinct fixes, grouping commits
from one repair together. An isolated archive has no history, so run this
query in the source repository against the verified base SHA.

## PR evidence contract

Every non-documentation PR includes exactly one `hufu-fix-evidence` fenced JSON
block, as in [.github/pull_request_template.md](../../.github/pull_request_template.md).
Use actual observations, commands and artifact/test references; do not invent
successful checks. Do not include credentials or raw private model responses.

Check the drafted description before creating or editing the PR. CI applies
the same lint only after the push, when a rejected description costs a full
run:

```bash
python3 scripts/check-fix-evidence.py --body-file <draft.md>
```

It compares `origin/main` with `HEAD`; `--base` and `--head` name other
revisions. Commit first and run it from a clean checkout of the head revision:
regression paths are looked up in the working tree, so an uncommitted test
passes here and fails in CI.

List under `checks` only the source checks the change must pass. A trial that
explores another target, such as enabling the behavior for a second team,
goes in `workflow.limitations` with its outcome. A `failed` entry in `checks`
contradicts `source_fix` and `workflow_complete`, and the lint rejects it.

Keep **author declarations (claims)** and **CI receipts** distinct:

- **Author declarations (claims)**: Everything inside the PR description's
  `hufu-fix-evidence` block — `cause`, `cause_status`, `acceptance`,
  `regressions`, self-reported local `checks`, and `workflow` scope/limitations.
  Self-reported `checks[].result: "passed"` entries are author claims, not
  independently verified execution receipts.
- **CI receipts**: The actual GitHub Actions run/job outcomes, run URL, head
  SHA, and exit statuses produced by the `CI` workflow (`lint`, `checks`,
  `test`, `integration`, `cgo-free`, aggregated by `CI / ci-success` and
  summarized in the `ci-success` job summary). A pull request run has no
  `test` or `integration` receipt: the race matrices run on the push to `main`.

For changes under `cmd/` or `internal/`, explain in the PR how another
agent team can use the changed behavior. Keep policies specific to code
review or another domain in the owning team.

### Declaration tiers

1. **Documentation-only exemption**: Diffs touching only root `AGENTS.md`,
   `README.md`, `CONTRIBUTING.md`, or Markdown/reStructuredText under `docs/`
   require no `hufu-fix-evidence` block.
2. **Skill-only compact maintenance**: Diffs touching only Markdown files under
   `.agents/skills/` (optionally alongside documentation-only files) may use
   either the full format below or a compact `maintenance` block with `kind`
   (`"maintenance"`), `acceptance`, and `limitations` (plus optional `checks`).
   Renaming source code into `.agents/skills/` or `docs/` does not qualify
   because diff detection runs with `--no-renames`.
3. **Full declaration**: All other changes — including Go/Python source,
   `.agent-teams/` prompts/schemas/tests, scripts, and `.github/workflows/` —
   require the full fields below.

| Field | Contract |
| --- | --- |
| `kind` | `bugfix`, `behavior`, or `maintenance` |
| `acceptance` | Concrete trigger and expected observable outcome |
| `cause_status` | `confirmed`, `hypothesis`, `unresolved`, or `not_applicable`; bug fixes cannot use `not_applicable` |
| `cause`, `cause_evidence` | Explanation and references; confirmed causes require evidence |
| `regressions` | For bug fixes/behavior changes, at least one repository test with `path`, `scenario`, `before`, and `after`; existing tests are allowed |
| `checks` | Author-declared source-validation claims, each with `command`, `result` (`passed`, `failed`, `not_run`), and `evidence` (optional in the skill-only compact format) |
| `limitations` | Required top-level field for the skill-only compact `maintenance` format (otherwise recorded under `workflow.limitations`) |
| `workflow.level` | `offline`, `bounded_probe`, `full_target`, or `not_applicable` |
| `workflow.claim` | `partial`, `source_fix`, or `workflow_complete` |
| `workflow.scope` | Version/environment, workload and boundary actually tested |
| `workflow.evidence` | Artifact/output references; required except for `not_applicable` |
| `workflow.limitations` | Required unless full-target acceptance is claimed; explain why if no workflow applies |

`source_fix` and `workflow_complete` require passed source checks; a bug fix
also needs a confirmed cause. `workflow_complete` additionally requires
`full_target` evidence. An unresolved diagnosis or failed/deferred required
check uses `partial`. Deferred live validation belongs in workflow limitations;
it must not be described as executed or expand authorization.

## CI enforcement and limits

`CI / ci-success` in `.github/workflows/ci.yml` is the **single required PR
gate**. The `CI` workflow triggers on `pull_request` default events (`opened`,
`synchronize`, `reopened`) — never on `edited` or `ready_for_review` — so
editing a PR description or converting between Draft and Ready never adds
duplicate check runs for the same head SHA in `statusCheckRollup`. Consumers
matching `CI / ci-success` by name receive one determinable result per head
without deduplication workarounds.

A green `CI / ci-success` establishes two distinct things:

1. **CI receipts**: Every CI job group the `plan` job selected for this change
   set executed and succeeded on this head SHA, as recorded in the
   `ci-success` job summary. The groups are `lint`, `checks`, `test`,
   `integration` and `cgo-free`. A group the plan did not select reports
   `skipped` in that summary and has no receipt; see
   [selected job groups](test-layers.md#selected-job-groups). On a pull
   request the plan never selects `test` or `integration`, so a green gate
   there carries no race-detector receipt for the head. The `CI` run of the
   push that lands the change on `main` provides it, as does a manual run of
   the workflow on the branch.
2. **Declaration format lint**: `scripts/check-fix-evidence.py --refresh-pr`
   read the current PR description via a read-only token (keeping source diff
   selection bound to the event's base/head SHAs; read failures fail closed
   without printing PR content or tokens) and confirmed that the
   `hufu-fix-evidence` JSON block is syntactically and internally consistent at
   the time `ci-success` ran.

A green `CI / ci-success` does **not** mean CI executed commands listed in the
PR body's `checks`, verified external artifacts, established root-cause truth,
or certified model reliability. Those fields remain author claims that must be
reviewed against the diff and CI job receipts before merge. If the PR
description is edited after `ci-success` completes, human or coding-agent
reviewers inspect the current description directly before merge (and can rerun
`ci-success` if needed). Because `CI / ci-success` is the sole required gate,
`.github/workflows/draft-on-ci-failure.yml` covers failures of that gate after
a PR becomes Ready.

### Branch rules status

Workflow files cannot configure server-side branch protection or rulesets.
As of this revision, `main` has **no** server-side branch protection or ruleset
configured (`gh api repos/kjelly/hufu/rules/branches/main` returns `[]`),
because repository-level rulesets are owned and enabled by the repository
administrator outside Git. Until the maintainer enables a branch ruleset on
`main` requiring the single status check `ci-success`, the `pr-ready` and
`pr-review-merge` workflows enforce `CI / ci-success` before Ready transition
and merge. GitHub branch protection and rulesets, when enabled, remain
authoritative for required checks and approvals.
