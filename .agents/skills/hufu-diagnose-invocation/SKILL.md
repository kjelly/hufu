---
name: hufu-diagnose-invocation
description: Investigate failed, stalled, or ongoing Hufu invocations through public interfaces to establish root causes, testing competing explanations and requesting authorization for bounded real-model probes when needed. When asked to fix a failure, correct confirmed defects and assess recovery when requested.
---

# Hufu Diagnose Invocation

Investigate the requested `inv-...` or `run-...` using Hufu's public diagnostic
interfaces. Treat their scoped, canonical output as the evidence boundary.
For a failure investigation, the required outcome is an evidence-backed causal
explanation of how the defect arose. The first observed invalid value is a
starting point, not automatically the root cause. Continue tracing upstream
and testing competing explanations while useful authorized checks remain.
Do not substitute recovery advice or a preventive improvement for attribution.

## Choose the mode

- **Diagnosis mode (default):** Assess progress or failure, attribute causes,
  run read-only recovery previews when relevant, and recommend improvements.
  Pasting an error or asking whether a run is progressing does not authorize
  source changes or execution of recovery.
- **Full repair mode:** When the user requests necessary fixes, diagnose first,
  correct confirmed defects within the authorized scope, complete validation,
  then reassess the original session and provide commands when recovery is in
  scope. An existing authorization covering those fixes is sufficient; do not
  repeatedly ask for permission to complete the same source changes.

Source repair and live recovery are separate actions. By default, hand the
recovery commands to the user to execute. Execute a retry, recovery publication,
resume, checkout, or other runtime-state mutation only when the user has also
authorized that action for the target. Preserve the original task's scope,
privacy, network, and evidence constraints in both modes.

Short requests are sufficient: an ID alone selects diagnosis mode; a request
such as "修正 inv-..." selects full repair mode. The user need not repeat the
runtime/team boundary, validation steps, or command-only recovery default.
Accept either invocation or run IDs. Discover missing team/workspace identities
through the public interfaces before asking the user for them.

Example requests in Codex chat:

```text
$hufu-diagnose-invocation inv-...

$hufu-diagnose-invocation 修正 inv-...
```

## Interface contract

- Use `hufu workspace status` to discover a target when no ID is supplied;
  use `hufu status`, `hufu inspect`, and `hufu results` for scoped diagnosis.
  Use JSON output for filtering, counting, and comparison; confirm flags with
  `--help` or full command help, such as `hufu help --all inspect run`.
  Resolve the diagnostic executable from the launch record before attributing
  failures. For a launch
  through `mise exec -- go run ./cmd/hufu`, use that checkout through mise or
  one reusable scratch binary built from it, rather than silently using PATH's
  `hufu`. Record revision/dirty state when available; `version dev` does not
  establish equivalence. Today's checkout may also differ from the launch.
  Recheck version-sensitive errors with the matching implementation before
  treating them as session corruption, policy drift, or a runtime defect.
- Obtain workspace, team, run, session, branch, and result identities from CLI
  output or the user's launch record. Do not reconstruct managed paths from
  project slugs or inspect process file descriptors to locate runtime storage.
- Do not query databases, parse checkpoints, or read internal audit/journal
  files directly as part of this workflow. Read-only access still couples the
  diagnosis to implementation details and can bypass scope and presentation
  guarantees. Do not scan the whole repository or `.git` for an invocation.
- If an interface lacks needed evidence, record the exact command, scope,
  version, and missing information. Try another documented diagnostic command
  or a debug export; report any remaining observability gap. Do not silently
  replace the interface with storage-specific queries or claim a missing
  feature without first checking the CLI.
- Diagnosis does not authorize retries, recovery, migration, session checkout,
  cancellation, or edits to runtime state. Recommend a concrete remedy from
  the evidence; perform it only within the user's authorized task.

The examples below assume variables have been populated from the user or CLI
output. Substitute the actual identities; do not infer IDs from task prose.

## 1. Resolve the target and scope

If no invocation or run ID is supplied, discover the latest started run for
the current registered project through the public read-only command:

```bash
hufu workspace status --output json
```

Confirm this command exists in the selected diagnostic executable. In a Hufu
checkout with an older PATH binary, use the checkout through mise, for example
`mise run run -- workspace status --output json`, or reuse a scratch binary
built from it. Do not treat an older binary's unknown-command error as missing
project data.

Use `data.latest` only when `data.complete` is true and `data.latest` is not
null. It supplies the exact workspace, team, invocation, session, branch and
`run.run_id`; use those identities for subsequent inspection. Each team row
selects its last `run_started` across all branches, including inactive ones;
the project selects by start timestamp, then team name for ties. This is the
latest started run, not the most recently updated result or proof of a live
process. State which target was selected and its start time. Never replace an
explicitly supplied target with this discovery result.

`data.teams` retains available rows when another workspace cannot be read.
When `complete=false`, `latest=null` prevents an uncertain project-wide choice;
inspect the row errors or request a team/ID instead of silently choosing a
surviving row. A complete result with `latest=null` means no registered team
has a recorded run start; do not guess an ID. An unregistered project must be
reported as such; diagnosis does not authorize registration. A project selector
can be passed as `hufu workspace status "$project_selector" --output json`.

For a known team, inspect the current workspace:

```bash
hufu status --team "$team_name" --json --workers
```

This returns the current workspace/run/invocation identities and task counts.
It describes the active session, which may already differ from the requested
invocation. Never substitute the latest run for the user's target.
After resume, a worker's `run_id` can remain its original logical task run;
use that attempt's `invocation_run_id` to inspect the new execution failure.
Otherwise a task query can return the ancestor's earlier failure instead.

For an invocation, discover its saved results and their run/branch identities:

```bash
hufu results invocation "$invocation_id" --team "$team_name" --all-branches --output json --limit 50
```

If the team is unknown, omit `--team` for this discovery query, then narrow
subsequent queries to the matching team and exact workspace. If the user
provided an exact workspace, pass `--workspace "$workspace"` explicitly.
Follow `next_cursor` using `--cursor` with the same query filters; the first
page is not the whole invocation. Saved result rows can represent different
attempts or snapshots of a task: use canonical task identity and run summaries
rather than counting rows as tasks.

`results` exposes saved results, not every in-flight task. An empty result page
alone does not establish that a run never started or has stopped. Check current
status and the supplied launch output as well.

For historical runs, resolve their branch from the returned result metadata or
`hufu session list --workspace "$workspace" --json`. `inspect` defaults to the
active branch; `results` defaults to the active lineage. Historical `not found`
responses therefore require a scope check before concluding data is missing.
Use an exact `--branch` for `inspect`; use `--all-branches` only for deliberate
historical discovery with `results`. Do not switch branches to inspect one.

## 2. Assess progress and outcome

For the current session:

```bash
hufu status --workspace "$workspace" --json --workers --verbose
```

For a specific run and its event timeline:

```bash
hufu inspect run "$run_id" --workspace "$workspace" --branch "$branch_id" --format json
hufu inspect trace "$run_id" --workspace "$workspace" --branch "$branch_id" --format json
```

Compare successive snapshots with the same scope. Look for new events,
worker/attempt changes, task transitions, retry activity, and freshness metadata.
These are separate CLI reads, so account for their observation times while a
run is changing. Do not classify a normal inference or verifier wait as a
failure merely because the terminal printed a 30-second waiting message.

Use the run's canonical outcome, acceptance, stop reason, and unresolved task
summary together. A report being present or a worker saying "done" does not
prove acceptance. Missing or unavailable observations are not zero failures or
proof of a deadlock. Describe uncertainty when progress cannot be established.

If runtime observations leave an OS-liveness question, supplement them with
only the process or terminal already identified by the launch record:

```bash
ps -p "$pid" -o pid,ppid,comm,pcpu,etime
tmux capture-pane -pt "$pane" -S -50
```

Use tmux only when the relevant pane is known. Do not dump all process arguments,
environments, or unrelated panes. Process presence and CPU activity supplement
CLI evidence; neither proves task success or a deadlock by itself.

## 3. Inspect the relevant failure or result

Choose the task from status/trace evidence and inspect its persisted attempts:

```bash
hufu inspect task "$task_id" --run "$run_id" --workspace "$workspace" --branch "$branch_id" --format json
```

Examine the reported failure class, reason, retry disposition, verification,
recovery, and attempt identities before deciding whether the cause is a
provider error, invalid submission, semantic rejection, or failed verification.
Do not infer failure classification or recovery permission from model prose.

Read the exact saved result or its complete structured payload when needed:

```bash
hufu results show "$result_id" --workspace "$workspace" --team "$team_name" --all-branches --output json
hufu results show "$result_id" --workspace "$workspace" --team "$team_name" --all-branches --payload
hufu results report "$result_id" --workspace "$workspace" --team "$team_name" --all-branches
```

Use JSON tools to compare these exported payloads against the owning team's
contract, such as exact source IDs, collection membership, or coverage gaps.
A missing payload must remain unavailable; do not reconstruct it from a
summary. For evidence provenance or replay consistency, use the relevant
public projection:

```bash
hufu inspect evidence "$run_id" --workspace "$workspace" --branch "$branch_id" --format json
hufu inspect replay "$run_id" --workspace "$workspace" --branch "$branch_id" --format json
```

When these interfaces cannot explain the failure, export a debug bundle:

```bash
hufu debug "$run_id" --workspace "$workspace"
```

The command writes a diagnostic archive in the current directory and refuses
to overwrite one. Use a scratch directory when an export is needed. Read the
export's manifest to discover included evidence; do not assume fixed archive
member names or reach back into live storage for omitted content. Treat export
errors and omissions explicitly, keep its redaction intact, and do not upload
or share the bundle without authorization.

For collector/result-format failures, especially repeated rejection across
tasks, follow [collector root-cause tracing](references/collector-root-cause.md)
before assigning responsibility. Use the exported request, response and repair
evidence to locate the first divergence; the terminal diagnostic alone is not
the root cause. Inspect only the source paths needed to explain that boundary.

## 4. Attribute the cause

| Layer | Evidence to establish |
| --- | --- |
| Hufu runtime | A reproducible scheduling, contract enforcement, persistence, recovery, or projection defect, tied to the relevant task/attempt and event evidence. |
| Agent team | A team schema, prompt, workflow, action adapter, or verification rule that caused the observed rejection or prevented valid recovery. |
| Target repository | A concrete defect in the reviewed code, tests, or documentation, supported by the target revision and actual verification evidence. |
| Provider/environment | An observed timeout, unavailable service/model, missing credential or executable, or permission failure. Do not mislabel it as a target-code defect. |

Read the smallest relevant source/config/test surface after locating the
failure through the interface. Source inspection explains behavior; it does
not replace the run's canonical evidence. Keep confirmed causes, hypotheses,
and missing evidence distinct. A strict gate rejecting an invalid result is
not by itself a runtime bug; successful execution does not prove the reviewed
repository has no defects.

For every failure diagnosis, explicitly assess **Hufu runtime** and **agent
team** responsibility. Do not stop at an error message or a classification
such as `protocol`, `invalid_schema`, or `needs_human`: these describe the
observed failure, not which component caused it. For each layer, state whether
it is a confirmed cause, a contributing factor, unsupported by the available
evidence, or unresolved with specific missing evidence. Attribute other causes
to the layers above when appropriate; do not force a runtime/team binary choice.

Separate the immediate trigger from factors that made repair fail or exhausted
its budget. For a result-contract failure, compare the actual submission,
model-facing schema and instructions, validation diagnostic, and repair
responses when available. Distinguish a model violating a valid contract from
contradictory team guidance or a runtime defect in schema presentation,
validation, or recovery. Multiple layers may contribute; explain the evidence
for each rather than assigning all responsibility to the layer that rejected
the result. A correctly rejecting validator does not exonerate the runtime's
request construction or response handling. Conversely, a stored invalid
collector response does not by itself prove the model generated those bytes:
identify whether it is raw transport data or an SDK/runtime projection.
Report the earliest demonstrated divergence, tested alternatives, and the exact
missing observation when upstream attribution remains unresolved. Do not label
an error message or an untested prompt improvement a confirmed root cause.

### Close the causal gap

For each unresolved boundary, identify the competing explanations and the
observation that would distinguish them. Perform available scoped interface
checks, relevant source tracing, and focused offline reproductions. If missing
provider evidence prevents attribution and a real-model probe could distinguish
the explanations, prepare a concrete bounded probe and actively request the
user's authorization; do not finish with only "raw response unavailable" or
"could test later". Reuse explicit existing authorization covering the same
destination, payload and request budget instead of asking again.

Before requesting authorization, specify the hypothesis, destination/provider
and model, whether the payload is synthetic, redacted or the full frozen task
content, the maximum requests, timeout and possible cost, and the observations
to capture. Prefer the smallest discriminating payload; explain when full
context is needed to reproduce the failure. Diagnosis alone does not authorize
external inference or sending private task content. Keep the probe separate
from live workflow recovery, exclude executable tools, and preserve the original
run. For collector probes, follow the capture procedure in
[collector root-cause tracing](references/collector-root-cause.md#capture-an-authorized-real-model-probe).

After authorization, execute within the agreed bounds and compare the results
with the predictions. A successful new request does not explain an earlier
failure or exonerate unobserved historical layers. Refine the hypothesis and
continue useful checks within the remaining authorization; request an extension
only when another concrete discriminating experiment justifies it. Do not
silently retry until success or exceed the approved budget.

Close with a confirmed causal chain when supported. If attribution remains
unresolved after the available checks and bounded experiments, label it
**root cause unresolved**, list the hypotheses tested and their results, and
state the precise missing evidence or external limitation. If authorization
is declined or unavailable, report that blocker and what can still be concluded.
Never invent certainty to satisfy the root-cause requirement.

For competing explanations, state which observation would distinguish them.
For example, an empty submission at the SDK boundary alone cannot distinguish
an empty provider response from lost stream events. Compare available wire
and SDK counts for the same attempt. If either is unavailable, report that gap
and limit conclusions to what was observed.

If the failure returned after a claimed fix, compare its trigger with the
earlier acceptance evidence using [hufu-retro](../hufu-retro/SKILL.md).
Keep the current diagnostic mode and reuse evidence already collected.

## 5. Correct confirmed defects when authorized

In full repair mode, apply the
[fix evidence workflow](../../../docs/reference/fix-evidence.md): define the
acceptance trigger, expected outcome and target/version/environment before the
patch. Turn the observed failure into an offline regression or cite an existing
test with adequate before/after evidence. Exercise the affected integration
boundary and relevant failure class before broad checks. If historical evidence
is missing, label that boundary unresolved; do not call a diagnostic improvement
proof that the original workflow is repaired.

For a workflow that fails again after a claimed fix, revisit the evidence,
acceptance boundary and recovery design before another patch or full rerun.
Use bounded scripted faults for long workflows, preserving completed work and
testing checkpoint reuse, call limits, cancellation and data safety. Existing
live-execution authorization remains valid within its target, operations and
budget; source repair does not expand it.

In diagnosis mode, skip source edits and proceed to recovery assessment and
recommendations. In full repair mode, choose the owner from the evidence:

| Owner | Allowed repair scope |
| --- | --- |
| Hufu runtime | Reusable mechanisms under `cmd/hufu/` or `internal/**`, with a team-independent regression case. Explain the violated invariant without relying on a concrete team name. |
| Agent team | Domain prompts, schemas, workflow, acceptance rules, and action adapters under the owning `.agent-teams/<team>/` directory. |
| Provider/environment | Correct a demonstrated configuration or integration defect within scope; otherwise report the external limitation and recovery prerequisites. |

Runtime must stay team-neutral: do not add team-name branches, domain vocabulary,
site-specific exceptions, or relaxed core policy solely to make one team pass.
Natural-language intent belongs in model-resolved typed inputs, with domain
guidance in the team and deterministic validation in the runtime. If the repair
cannot fit this boundary, resolve the design rather than moving team behavior
into core.

For runtime changes, apply
[harden-hufu-runtime](../harden-hufu-runtime/SKILL.md) and its required validation.
For team definition or workflow changes, use
[team-builder](../team-builder/SKILL.md) when relevant. Follow repository checks;
contract changes also require the offline contract regression gate. Reproduce
the observed failure and verify the affected replay or handoff, including
preservation of completed work and original receipts. Use isolated fixtures for
tests; they do not authorize running the user's live workflow.

A timeout, unavailable website, model violating a valid schema, or a gate
correctly rejecting invalid claims does not by itself establish a code defect.
If none is demonstrated, state that no source repair is justified yet and name
any evidence still needed; unresolved attribution is not proof that no defect
exists. Assess recovery when in scope. Do not manufacture a fix by increasing
budgets, changing models, weakening evidence requirements, or altering judgments
merely to obtain success.
Never edit historical events, checkpoints, receipts, or accepted payloads to
repair the source code's behavior.

## 6. Validate recovery and prepare commands

When the user only wants the cause and explicitly does not need the existing
work retained, keep the investigation focused on attribution and prevention;
skip recovery previews and commands unless they explain the failure itself.
Recovery limitations must not replace investigation of the original trigger.
The recovery requirements below apply when recovery is in scope.

For each confirmed cause or contributing factor, identify the owning layer,
the concrete change, why it addresses the observed failure, and how to verify
it. Tie recommendations to relevant source/configuration locations when
available. Keep team-specific prompts, schemas, and workflow fixes in the agent
team; use runtime changes for reusable runtime behavior. State which changes
were implemented and which remain conditional proposals.

Distinguish immediate recovery of the affected run from prevention of future
failures. State what work can be retained and what must be repaired only when
supported by canonical evidence or a documented read-only recovery assessment.
Check the installed CLI's supported flags and the original version/configuration
before recommending recovery commands; identify policy drift or other unmet
prerequisites. More retries, a larger budget, or a model change alone does not
explain or fix a contract defect. Preserve the authorization boundary above;
recommendations do not expand the source-repair or live-recovery authorization.

Before recommending another full run, inspect whether returned work and its
original transcript support result-only repair. Use the installed version's
`resume --repair-result <id> --dry-run` assessment. For changed result schemas,
check support for `resume --upgrade-contracts --dry-run`; report the retained
and retried tasks, exact plan hash and unsupported drift. Apply creates a
separate child and ordinary resume still verifies evidence and acceptance.
Do not recommend overwriting saved contracts or a fresh session merely to
suppress drift. Repeated identical rejected claims require diagnosis, not
another budget grant. These previews do not authorize applying recovery.
Check the assessment's disposition and failed checks, not just its exit code:
a successful read-only command can report `blocked`. Distinguish schema drift
from changed fan-out templates or other task execution contracts before giving
resume commands. A profile override cannot authorize those contract changes.

After any source or team fix, repeat the recovery assessment against the
original target using the repaired version. A previously passing preview is
not proof that the changed code or schema can resume the old session. Confirm
the binary/version and supported flags used for both the preview and the
commands handed to the user; do not preview with the repaired checkout and
then recommend an older executable on PATH. In this repository, use mise for
Go commands and preserve required environment/configuration without embedding
credentials in the command.

Provide copyable commands bound to the discovered team/workspace, branch,
run, and task as appropriate. Include the read-only preflight and its assessed
disposition, then the matching recovery command when eligible. Preserve saved
launch settings and frozen policy; for older hash-only settings, require the
known original values rather than guessing from today's defaults. Explain
what is retained, what may execute, and which prerequisites remain.

If the preview is blocked, report the exact failed checks and the supported
next step. Do not invent an executable recovery path or use `--new`, profile
overrides, or direct storage edits to bypass drift. For supported contract
recovery, provide the preview, exact plan hash, child-publication and child-resume
steps separately; publication alone does not prove the child can complete.
If the workflow is already complete, identify that state and explain the
appropriate follow-up entry point instead of requesting another repair.

## 7. Report the finding

Use the PR evidence contract to distinguish source validation, a bounded probe
and full-target acceptance. A single compliant response that never exercised
repair is not evidence that repair worked. State whether the original failure
was reproduced, which integration path was exercised and what remains unproven.

Scale the report to the question. Include:

- Current or terminal status, target identities and scope, and observation time.
- The decisive task/attempt transitions, immediate cause, and contributing
  factors, with an explicit assessment of Hufu runtime and agent team
  responsibility and any unresolved attribution. For collector failures, state
  which request/response boundary first contains the defect and whether the
  evidence distinguishes model output from provider/SDK transformations.
- Reproducible CLI commands and their relevant output, with code/file links
  where they establish the cause. Use normal Markdown file links.
- Concrete improvements with their owning layer and validation criteria,
  changed files when applicable, separate from run-recovery steps and
  prerequisites. State what was actually tested or assessed versus what
  remains a recommendation.
- For an authorized execute-and-fix request, verify the original command with
  the final repaired source. If it fails again, diagnose that exact new run
  rather than closing the request on offline validation alone.
- Separate source-fix validation, recovery-preflight eligibility, and actual
  workflow success. Explicitly state whether live recovery was executed; a
  passing test or preview is not a successful resumed run.
- Any missing evidence or interface limitation that limits the diagnosis or
  the proposed remedy.

If the user asked only whether progress is normal, answer that first. Do not
turn a status check into a full audit or claim an observability defect merely
because one command presents only a summary.
