# Operator troubleshooting and recovery

> Status: active
> Authority: guide
> Verified-Commit: 2026-10-30
> Supersedes: —
> Superseded-By: —

Begin every incident with one read-only command:

```sh
hufu inspect overview --workspace ./workspace/dev-team
```

Its normal text output answers three questions without requiring inspection of
SQLite or JSONL files:

1. **State — what is happening?** Read `State`, `Activity`, `Outcome`,
   `Acceptance`, and `Completion`.
2. **What — why is it in that state?** Read `What`, `Attention`, `Integrity`,
   and the latest reason-coded changes.
3. **Next — what is the safest next action?** Read `Next`. It is a
   deterministic suggestion, not mutation authorization.

## Scope or selector failure

Confirm `Workspace`, `Team`, `Run`, and `Branch` in the overview. Use
`hufu session status` with the same exact selectors. Do not guess a sibling
branch or combine `--workspace` with `--workspace-root`.

## Result collection recovery

```sh
hufu status --team dev-team
hufu status --team dev-team --output json
```

`--json` is an alias for `--output json`. The JSON task counters still
include `total`, `done`, `error`, `skipped`, and `pending`. Counters now
match the saved task state. Use `pending` for queued tasks, `in_progress`
for running tasks, `verifying` for tasks under verification, and `blocked`
for blocked tasks. `error` counts failed tasks. Other available counts are
`planned`, `paused`, `protocol_incomplete`, and `unknown`.

If `status` reports a missing workspace, check the directory or list registered
workspaces with `hufu workspace status`. If the directory exists with no saved
session, check it for `runtime.sqlite`. If the database cannot be read, check
file permissions and run `PRAGMA quick_check` on a copy of the database and its
WAL, when present.

Plain `hufu status` also shows recovery hints for the canonically selected
run, without requiring `--workers`. `--output json` includes the same information
under `recovery`: unresolved task IDs, scoped inspection actions, and, for a
blocked result collection, an `assess-result-repair` action for each affected
task. The complete command has this form:

```sh
hufu resume --workspace ./workspace/dev-team --team dev-team \
  --run <run-id> --branch <branch-id> \
  --repair-result <task-id> --dry-run
```

Copy the complete suggested argv and use its working directory. Hufu restores
the source run's saved execution profile before checking policy compatibility.
These repair-preview flags belong to the top-level `hufu resume` command.
Each blocked collection has its own
preview, even when the primary action prioritizes another task's unknown
external effect. The primary action retains that safety priority. Availability
describes the read-only assessment command, not permission or a guarantee that
repair will succeed. Run the preview from the original project directory with the original
configuration and model overrides; it may still report policy drift, stale
sources, or exhausted recovery authority. Status itself does not call a model,
assess live repair eligibility, grant turns, or resume execution.

When several read-only direct submissions block the same failed phase,
preview each task separately. A `repair_submission` disposition permits one
bounded repair of the selected result using its original transcript. Apply
one task at a time, then check `status --workers` and preview the next task
against the updated branch. The command can exit unsuccessfully while a
sibling remains blocked. A completed task keeps its verified result. The
phase can reopen only after replay verifies each repair and all blockers
have cleared. An unrelated failure or uncertain side effect blocks repair.

For truncated Chat Completions streams, look in
`hufu inspect trace <run-id> --format json` under
`provider_invocation.stream_diagnostics`. The wire counters describe SSE
data lines before tool index normalization. The SDK counters describe
delivered text, reasoning and completed tool calls. Byte counts refer to
decoded strings. A wire argument fragment may be incomplete at the token
limit. A discrepancy alone cannot prove a parser defect. Check
`wire_unparsed`, `wire_errors` and whether the reader saw `[DONE]` first.
Absent diagnostics mean no observation is available. No raw content is
stored in these counters.

When a saved collection ran out of output, add `--repair-max-tokens 65536` to
its preview to assess a higher ceiling. Use the same value on the admitted
repair command. The grant applies to new collector calls for the chosen task.
It preserves the original worker receipt and consumed turns. Provider admission
and the result contract still apply.

Collection binds execution receipts from the original work and offers memory
attribution only for IDs injected into that attempt. For verified read-only
work, a preview can admit one bounded recollection cycle to correct an artifact
ID placed in the receipt field or a claim of memory use when attribution was
disabled and no memory manifest exists. The journal retains the immutable
reference to the original rejected response. Replacement results must pass the
normal result and source checks before they can be accepted.

Repair each eligible collection in the failed phase. Once all causal
collections are accepted, Hufu can release read-only tasks whose first
dispatch was deferred by the same policy scope. Ordinary resume dispatches
them and continues through the existing verification and acceptance.

## Interrupted work with known-safe effects

Inspect the task and evidence first. If the overview recommends resume, use
`hufu session resume` with its exact run and branch. If it recommends retry,
provide the exact task; the command rechecks active-target compatibility and
recovery eligibility before dispatch.

## Unknown external effect

Do not retry. Inspect the task/evidence, then use `hufu session reconcile`
only if the overview exposes it as eligible. Reconciliation records the
operator decision at the canonical owner; it is not inferred from logs.

## Integrity degraded or invalid

Keep the workspace unchanged and use read-only detail surfaces such as
`hufu inspect replay`, `hufu inspect evidence`, and `hufu audit verify`.
Do not use completion, refresh, or a UI action as a repair mechanism. Those
surfaces intentionally return unknown/empty when their store cannot be read.

## Learning data unavailable

```sh
hufu context learning --workspace ./workspace/dev-team --project project-id --team dev-team
```

`unknown` is not zero. A missing store, unsupported schema, or failed query is
reported as unavailable; it does not prove that no recall, outcome, or proposal
exists. Promotion review is human-only and approval remains separate from
application.

## Provider or model readiness

Use `hufu team check TEAM` for static compiler/policy checks. Opt in to bounded
network checks with `hufu team check TEAM --online`. A skipped online check
does not mean the provider is available or unavailable.

If normal interfaces cannot uniquely establish scope, stop before mutation and
preserve the workspace for inspection.

## Repeated empty output limits during direct submission

For a read-only task with authenticated tool evidence, the worker and its
first result-only repair can both end with `finish_reason=length` without
producing text or a tool call. Hufu stops before spending the last submission
turn on the same model when both streams ended cleanly and the wire and SDK
observations agree. Missing diagnostics, parsing errors, partial tool calls
and visible text leave the existing retry rules in place.

To use a different model for that last turn, set this optional field in
`team.yaml` (under `spec` for a versioned manifest).

```yaml
result-repair-fallback-model: ollama/deepseek-v4.1-flash:cloud
```

Choose a backend-qualified LLM route already in the execution policy, such as
the configured coordinator. An unknown route fails policy preparation. This
setting authorizes sending the task's original repair evidence to that model.
Make the choice before starting a run. Changing it affects resume compatibility.
The default is no automatic model change.

The original work receipt keeps its target and transcript. The first repair's
`retry_decision` records `stop_repeated_empty_length` or
`fallback_repeated_empty_length`. The second repair records the actual model.
The runtime reserves that turn before calling the provider. An interrupted
reservation cannot be retried automatically. A fallback can only submit a
result under the existing contract and gets no extra schema correction.
For a blocked task, preview `hufu resume --repair-result TASK_ID --dry-run`
with the original workspace and branch before granting further attempts.

If a submission was refused because redaction would rewrite its text, the
preview lists the fields that one repair turn may restate under
`restatable_fields`, with the original rejection. A read-only worker can spend the turn
automatically for a single declared top-level text field. A blocked preview
can mean that the turn was already spent or that the runtime could not prove
that only declared text is at fault. Runs that
stopped before this repair existed kept no submission and need a new run.
