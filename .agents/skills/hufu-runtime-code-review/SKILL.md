---
name: hufu-runtime-code-review
description: Review Hufu runtime-integrity changes for correctness, security, recovery safety, and projection consistency. Use for local diffs or pull requests that touch coordinator execution, task/result contracts, workflow phases, tool authorization, terminal or MCP actions, persistence, recovery, receipts, evidence, sessions, or their integration tests—especially under internal/team, internal/tools, internal/context, or cmd/hufu.
---

# Hufu Runtime Code Review

Perform a finding-first, read-only review of Hufu's cross-cutting runtime
behavior. Treat runtime state, typed results, receipts, objective verification,
and persisted evidence as authoritative; do not accept model prose as proof of
completion.

## Establish Scope

Read the repository `AGENTS.md` and the changed code in context. Identify the
intended behavior from the change description, tests, nearby contracts, and
callers. Ignore unrelated dirty-worktree changes.

Evaluate the requested outcome and repository invariants separately. Trace
the original trigger through the changed path before consulting the author's
test assertions. Then check the same path against the applicable contracts
and adjacent paths below. For example, correct validation at a length limit
does not establish that a review can reach publication. If the required
outcome is unclear, flag that uncertainty separately from proven violations.

Map each relevant change to its canonical surfaces before judging it:

| Change area | Inspect together |
| --- | --- |
| Task, result, or status | `todo*`, `task_result*`, `coordinator_task_run.go`, status projections |
| Events or observability | event store, reducers, execution events, CLI/JSON/report/TUI projections |
| Authorization | policy gate, deny logic, delegation policy, phase capability filters |
| Workflow or actions | runtime workflow, phase/context, contract compilation, action providers |
| Persistence or recovery | session/checkpoint, receipts, evidence/artifacts, failure disposition, anti-thrashing |
| Secrets or workspace access | redaction, audit/transcript/report/session sinks, path and artifact authorization |

## Trace Every Affected Execution Path

For each behavior change, explicitly consider normal workers, direct-agent
execution, subagents, sidecars, plan reviewers, retry/repair, runtime actions,
fast-path routing, dry-run, unattended mode, and crash-resume. Report a
concrete missed path when the code updates only a subset; do not assume a
shared-looking helper covers all callers.

When a change produces a stored state in a new way, such as a candidate, a
result or a receipt written without the step that used to write it, list the
readers of that state and check each one against the new producer. Include
ordinary resume, operator result repair and its dry run, repair budgets, the
reported failure reason and audit replay. Report a reader that still assumes
the old producer as a finding.

## Review Invariants

### Policy and model-visible tools

- Require every agent creation and tool execution path to use the central policy
  gate. Check that the model-visible tool set and the runtime allowlist match.
- Require phase, capability, closed-sequence, unattended, path, and MCP checks
  to apply to special paths as well as ordinary workers.
- Reject designs that turn a denied tool call into an aborted model round when a
  recoverable tool error is required to preserve attempt evidence.

### Concurrency, subprocesses, and teardown

- Require subprocesses using Linux `SysProcAttr.Pdeathsig` to use
  `internal/processutil.StartAndWait` (or pin OS thread via `runtime.LockOSThread`)
  so Go runtime thread retirement cannot kill child processes prematurely.
- Check that all asynchronous goroutines (reflexion, telemetry) register with the
  coordinator `sync.WaitGroup` and are drained before closing event or context stores.
- Verify that scheduler cancellation drains admitted in-progress tasks without
  triggering downstream DAG routing or workspace corruption.

### Task completion and state projections

- Follow every task transition through the canonical transition API. Check the
  Todo state, checkpoint, task journal, event store, receipt, session, and
  user-facing projections together.
- Enforce occurrence lease ordering: verify `setCurrentTaskAttempt` is called
  *after* committing a state transition, so `OccurrenceRevision` increments do
  not revoke the active lease.
- Require verification gates to bind to the durable `TodoItem` contract, and
  result-only repairs to rehydrate the runtime-owned workset scope from the
  durable occurrence.
- Reject UI/display layers that synthesize terminal task states (e.g. rewriting
  pending or in-progress to done/skipped); presentations must truthfully reflect
  the canonical task snapshot.
- Require the same completion gate on normal completion, protocol repair, and
  resumed tasks: typed-result validation, terminal evidence, objective
  verification, and acceptance where configured.
- Flag direct field mutation or a success path that bypasses a required
  projection, verifier, or terminal failure check.

### Recovery, retries, and side effects

- Confirm that failure classification, retry, repair, reconciliation, and
  anti-thrashing use the established recovery machinery.
- Require circuit breakers and repetition detectors to fingerprint on stable
  rejection categories, not variable error strings or JSON paths.
- Require receipts and failure evidence to distinguish cancellation, timeout,
  step/token budget exhaustion, protocol incompleteness, verification failure,
  and permission denial.
- Reject automatic replay of a completed or potentially completed side effect,
  including during protocol repair or crash-resume.
- Require unattended rollback to fail closed without an explicit configured
  `rollback:` command.

### Persistence, artifacts, and secrets

- Check backward reads, migrations, and reconstruction when a persisted type or
  serialized field changes. Preserve atomic writes and failure recovery.
- Confirm that canonical runtime outputs are shielded from secondary redaction
  across persistence sinks, preserving the deterministic receipt hash.
- Confirm event idempotency keys are scoped to the session branch (`branch_id + key`).
- Require redaction before every durable or displayed sink: subprocess output,
  transcript, audit record, receipt, session, report, event payload, and
  context store.
- Treat artifact references as opaque, content-addressed identifiers. Flag
  paths, Todo IDs, or unverified references used in place of authorized
  artifact access.

### Workflow contracts and review isolation

- Require static configuration, executable availability, task references,
  phase/capability grants, and closed tool sequences to be preflighted before a
  model call or external action.
- Verify that static code analysis for reviews executes against an isolated
  temporary archive snapshot (`git archive`) of the target revision, never
  against a live dirty worktree.
- Verify that code symbol resolvers check imports, external dependencies, and
  standard library catalogs before flagging missing symbols.
- Verify that `bytes.Buffer.Bytes()` slices are cloned before resetting or
  reusing the buffer.
- Verify that phase restrictions filter both built-in and MCP tools, in both
  the model-visible set and execution-time authorization.
- Keep Hufu core integration-neutral; require consumer-specific behavior to
  live behind generic workflow or `ActionProvider` contracts.

## Evaluate Tests and Validation

Require focused tests for every changed invariant. Select applicable cases:

- parser/schema and static-contract rejection;
- allow/deny enforcement, including direct, repair, sidecar, and phase paths;
- normal, failed, repaired, and resumed lifecycle/projection results;
- non-replay of side effects and retry/budget behavior;
- redaction, artifact authorization, atomic persistence, and legacy-session
  compatibility.

Run proportionate read-only checks when practical. For changed Go code, name
the required repository gates (`go test ./...`, `go vet ./...`, and
`golangci-lint run`) and distinguish commands actually run from those not run.

## Compare Stated Behavior With the Code

Read every statement the change makes about its own behavior: ADRs, reference
documents, comments, tool descriptions, prompts and the PR description. For
each one, find the code and the test that make it true. A model acts on a tool
description or a prompt as written, so a statement that promises more than
the code does is a defect, not a wording problem.

When a statement and the code disagree, decide which one is intended. If the
statement describes the intended behavior, the finding is against the code,
and the fix is a code change with a test that fails without it. Rewording the
statement to match weaker code is acceptable only when the weaker behavior is
the intended one, and the report must say so. Do not close such a finding on a
text edit alone.

## Report Findings

Report demonstrable findings first, ordered by severity. For each finding,
include the precise file and location, affected execution path, failing
scenario, violated invariant, and minimal fix direction. Avoid speculative
style feedback and do not alter source code, commits, or review state unless
explicitly asked.

When no finding remains, state the paths and invariants inspected, residual
untested risks, and validation performed.
