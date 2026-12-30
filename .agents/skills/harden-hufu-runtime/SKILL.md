---
name: harden-hufu-runtime
description: Use when modifying Hufu coordinator execution, workflow phases, task/result contracts, tool authorization, persistence, recovery, receipts, evidence, action providers, or their integration tests. Guide impact tracing, runtime contract enforcement, projection updates, failure semantics, and full validation.
---

# Harden Hufu Runtime

Apply this workflow to cross-cutting Hufu runtime changes. Read the repository
root `AGENTS.md` first; this skill supplements its always-on rules and does not
replace package-specific guidance.

## Change Workflow

### Acceptance before implementation

For fixes and behavior changes, use the repository's
[fix evidence workflow](../../../docs/reference/fix-evidence.md). State the
failing trigger, expected outcome, target/version/environment and completion
boundary before editing. Keep confirmed causes, hypotheses and missing evidence
separate; a diagnostic improvement may be complete while the original workflow
remains unresolved.

If the same workflow fails again after a claimed fix, revisit the failure class,
acceptance boundary and recovery design before another patch or full rerun.
Do not substitute larger budgets, weaker validation or one successful probe for
evidence that the declared target can complete.

For a recurrence, use [hufu-retro](../hufu-retro/SKILL.md) once to identify
what the earlier check missed. Before implementing a fix, use the
[test boundary guidance](../test-review/SKILL.md#hufu-regression-boundaries)
to choose an observable failing case. Carry it through the fix and refactor.

### 1. Classify the change

Identify the canonical owner before editing. Use the closest existing package
and abstraction rather than adding a parallel mechanism.

| Change area | Primary surfaces to inspect |
| --- | --- |
| Task/result/status | `internal/team/todo*`, `task_result*`, `coordinator_task_run.go` |
| Lifecycle/events | `coordinator_eventstore.go`, `event_store.go`, `event_reducers.go`, `execution_events.go` |
| CLI projections | `cmd/hufu/display.go`, `json_output.go`, `report.go`, `team_runner.go` |
| Tool authorization | `tool_policy_gate.go`, `tool_deny.go`, `delegation_policy.go`, phase capability checks |
| Workflow/actions | `action_provider.go`, `execution_context.go`, `phase.go`, `runtime_workflow.go`, `contract_compile.go` |
| Recovery/persistence | `recovery.go`, `disposition.go`, `anti_thrashing.go`, `event_store.go`, session and evidence/receipt code |

### 2. Trace all execution paths

Before changing coordinator behavior, inspect normal workers, direct-agent
execution, extra-model execution, sidecar tasks, runtime actions, fast-path
routing, unattended mode, dry-run mode, and crash-resume. A behavior fixed in
only one path is not fixed.

Trace the readers as well as the writers. When the runtime starts to produce a
stored state in a new way, the code that reads that state still assumes the
old producer. Examples are a candidate or result changed without a model turn,
a result committed from a different call, and a receipt written with fewer
fields. Before implementing such a path:

1. Search for every reader of the fields the new path writes or leaves unset:
   the candidate and its flags, the receipt, repair provenance, failure
   reasons and the events.
2. For each reader, write down what it must do with the new state. Cover
   ordinary resume, operator result repair and its dry run, repair budgets and
   attempt counts, the reported failure reason, and audit replay.
3. Decide the outcome of each failure inside the new path: a refused step, a
   storage fault, a later check that rejects the stored state, and an
   interruption between two writes. Each one needs a recorded reason and a
   way forward that does not start a step which cannot run.
4. Turn each answer into an offline test before the change is reviewed.

A new path that passes its own tests can still strand a valid result if a
reader was not checked.

For a provider output limit, test a parseable response ending in `length`
against an identical response ending in `stop`. Assert what reaches the next
prompt, decision or tool. Also check that a partial tool call cannot execute.
Use `TestCompactorRequiresCompleteOutput` as the compaction example. At
`5409678e`, `internal/sidecar/sidecar.go` checks the finish reason only for
profiles with `RequireCompleteOutput`. The classifier, decision and judge
profiles leave it unset. Trace their callers separately before claiming
coverage. A reasoning-only response with no text exercises a different case.

### 3. Preserve runtime invariants

- Treat `Coordinator` as a state machine. Runtime state, typed results,
  execution receipts, objective verification, and acceptance gates are
  authoritative; model prose is not.
- Use canonical task transition APIs. Preserve checkpoint, task-journal,
  event-store, and status-projection updates together; do not mutate status or
  result fields directly when a transition API exists.
- Enforce occurrence lease ordering. Opening a task attempt lease
  (`setCurrentTaskAttempt`) must occur *after* committing a state transition
  (`CommitTaskTransition`), never before. Transition commits bump
  `OccurrenceRevision` and revoke existing leases; acquiring before committing
  immediately revokes the lease, causing subsequent `submit_result` calls to fail.
- Bind verification to durable contracts. Invariant gates, scopes, and
  verification must evaluate the durable `TodoItem` contract, not transient
  scheduler definitions. Result-only repairs must rehydrate and clone the
  runtime-owned workset scope from the durable occurrence.
- Pin subprocesses to their creating OS thread. When managing child processes
  with Linux `SysProcAttr.Pdeathsig`, use `internal/processutil.StartAndWait` to
  lock the goroutine to the spawning OS thread (`runtime.LockOSThread`) for both
  `Start` and `Wait`.
- Drain asynchronous routines before teardown and cancellation. Background
  goroutines (reflexion, telemetry) must be registered with the coordinator's
  lifecycle `sync.WaitGroup` and drained before closing event or context stores.
  Scheduler cancellation must drain in-progress tasks without launching dependent
  DAG nodes.
- Route tool authorization through the central policy gate. Do not bypass
  denied-tool, capability, phase, or unattended checks from a special path.
- Treat closed tool sequences as literal contracts. Preflight the concrete
  worker tool set, preserve slot order, and do not add exploratory calls,
  hidden retries, alternate tools, or post-submit calls. Declare expected
  non-zero exit codes explicitly.
- Route failure classification, retry, repair, reconciliation, and
  anti-thrashing through the existing recovery machinery. Never replay a
  completed side effect during protocol repair.
- Fingerprint circuit breakers by stable category. Repeated failure detection
  must fingerprint on stable rejection categories, not variable error strings,
  JSON paths, or invariant IDs that models can manipulate.
- Preserve receipt immutability across redaction. Canonical runtime outputs are
  redacted and receipt-hashed once at `CanonicalizeRuntimeOutputs`. Downstream
  persistence sinks must not re-apply process-level redactions that alter output
  bytes and invalidate receipt hashes.
- Scope event idempotency keys to session branch. Idempotency keys in the event
  store must include the session branch ID (`branch_id + key`) to prevent
  collision across sibling or fork branches.
- Fail closed on unattended rollback. Acceptance failure in unattended mode must
  never default to destructive commands (e.g. `git reset --hard`). Rollback
  requires an explicit configured command; otherwise fail closed.
- Isolate static analysis in Git archive snapshots. Review tools analyzing
  specific revisions must execute against temporary archive snapshots
  (`git archive`), never against the live dirty working tree.
- Keep Hufu core integration-independent. Put consumer-specific commands,
  schemas, inventory, and paths behind generic workflow or `ActionProvider`
  interfaces; do not add Pilot-specific branches to `internal/`.
- Treat artifact references as opaque/content-addressed IDs. Do not confuse
  artifact references with Todo IDs, checkpoint paths, or arbitrary filesystem
  paths.
- Redact secrets before persisting subprocess output, audit logs, transcripts,
  receipts, reports, or sessions, and preserve existing atomic-write and
  workspace-scope protections.

### 4. Propagate observable behavior

When adding or changing a task, workflow, status, or lifecycle event, update
every relevant consumer: event store and reducer, session persistence, task
journal, CLI display, JSON output, reports, TUI reporter, and tests. Do not
declare a feature complete after updating only the coordinator or only one
output format.

### 5. Preflight before model or side-effect execution

Prefer deterministic validation before starting a worker or action provider:

- validate team/workflow/phase configuration and task references;
- resolve required executables and verifier commands;
- verify capabilities, tool grants, closed-sequence tools, paths, and provider
  registrations;
- reject contradictory contracts before an LLM call or external mutation.

If a contract is invalid, fix the contract or fail with a diagnostic. Do not
make the model discover a static configuration error through a failed action.

A preflight command such as `hufu doctor` or `hufu team check` calls the check
that run startup uses. A second implementation drifts and fails a working
configuration.

### Decide the repair path with the validation rule

A new or changed validation rule creates a rejection that a worker can hit
after its work is durable. Document the conditions for each applicable outcome.

- The original worker may correct named fields within the existing budget.
- An operator grant is required first.
- The task stops for review. State whether a candidate can be retained safely.
  Failed masking proofs and oversized submissions must not create a candidate.

Record the choice in the
[rejection table](../../../docs/adr/0006-pinned-result-repair.md#rejection-dispositions)
and test it at the rejecting boundary. A rule that leaves the rejection
without a location to edit needs the stop written down, not discovered in a
live run. Before a third fix of the same class within two weeks, follow the
[design review rule](../../../docs/reference/fix-evidence.md#counting-recurring-fixes).
Test a permitted edit beside a refused one. Assert whether the candidate is
kept, who can act next and whether completed work runs again.

### 6. Test the contract boundary

For runtime changes, add or update tests covering the applicable layers:

- parsing, schema, and typed-result validation;
- policy, capability, tool-sequence, and phase enforcement;
- event, receipt, evidence, CLI/JSON/report, and TUI projections;
- failed verification, retry/repair without side-effect replay, and
  anti-thrashing;
- atomic persistence and crash-resume behavior;
- secret redaction and workspace/write-path isolation.

Use existing fixtures and test seams. Do not make Hufu tests depend on a Pilot
checkout, external binary, live provider, or consumer-specific fixture.

Start with the observed failure and neighboring cases, then exercise the actual
integration boundary before broad gates. For long workflows, inject relevant
format/length, transport, cancellation and repair failures offline; verify call
bounds, checkpoint reuse, retained progress and data preservation. Do not require
a new test when an existing test supplies adequate before/after evidence.

For result contracts, exercise the complete producer → inventory → consumer →
verification/acceptance path offline, with empty and mixed source schemas and a
rejected submission followed by a bounded field repair. Test local and external
submissions, runtime-owned override rejection, original receipt preservation,
and canonical replay. Run `mise run test-contracts` locally after changing these surfaces (in CI, `test`, `integration`, and `cgo-free` execute the same suites without a separate `contracts` job).

For contract recovery, keep the parent immutable. Bind a preview to the exact
source head and old/new policies; revalidate retained payload bytes, invalidate
impacted consumers and reopen verification/acceptance. Refuse changes in scope,
execution authority and unsafe replay. Test stale plans, partial publication,
new-process replay and ordinary resume after publication. A successful branch
creation is not evidence that the resumed task or acceptance passed.
Exercise receipt-bound worksets under a different invocation ID after publication:
build the worker's artifact scope, read its assigned CAS input, and verify the
workset source and completion. Preserve original artifact occurrence identities;
reject substituted results, inputs, receipts and unrelated branch sources.
Include native output fact/result bindings, acceptance assertions and offline
audit replay; they must use the same admitted origin runs as artifact access.
Native adapters that validate receipt run IDs also need the runtime-owned
`HUFU_RECOVERED_TASK_RUNS` grant. Test its propagation, rejection without a grant,
and replacement of inherited values instead of weakening adapter checks.
Include actions bound to frozen run inputs: compare the materialized occurrence
contract, preserve its payload and receipts, and reject changed input snapshots,
bindings and payloads. An unbound static-template fixture cannot cover this path.
Keep normal resume, result-only collection and contract-upgrade policy checks
consistent. Test unused-backend environment compatibility without replacing the
original policy hash, and reject environment drift on reachable backends.
Metadata-only recovery needs explicit operator selection, managed versioning-off
state with no version history, static goal binding and only read-only source and
future contracts. Test source immutability, shared files, mode/hash mismatch and
ordinary child resume; never use it to bypass native workspace protections.

### 7. Validate and report

Run each required command separately after the change:

```bash
mise run test
mise run vet
mise run lint
```

For integration or infrastructure mutation, run only with explicit
authorization and report the actual command, exit code, acceptance result,
verification evidence, and unresolved tasks. Passing unit tests or a model
success message is not evidence that an external workflow completed.

Classify the outcome as source validation, a bounded probe, or full-target
acceptance, with the actual workload/environment and remaining limitations.
Complete the PR evidence block from observed results. Reuse passed checks for
unchanged source/settings while preserving all required gates; do not make the
user repeatedly run the whole workflow as the primary regression test.

## Stop Conditions

Pause implementation and resolve the design first when:

- the canonical owner or transition API is unclear;
- a new path would bypass policy, receipt, verification, or persistence;
- a repair would replay an external side effect;
- a proposed change requires consumer-specific logic in Hufu core; or
- the test plan cannot distinguish success, partial completion, blocked state,
  and verification failure.
