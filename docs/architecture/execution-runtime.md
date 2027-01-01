# Hufu execution runtime

> Status: active
> Authority: normative
> Verified-Commit: —（本次工作樹，尚未提交）
> Supersedes: `archive/superseded-specs/subagent-provider-runtime-spec.md`, `archive/superseded-specs/runtime-composability.md`
> Superseded-By: —

This document is the current execution abstraction. The former
`SubagentProvider`-first documents are historical design records; they are not
the scheduler's canonical identity.

## Canonical model

```text
ExecutionSelector
        │ resolve once
        ▼
ExecutionTarget + ExecutionTopology (+ ExecutionCandidates for a route)
        │ frozen before task_created
        ▼
ExecutionRegistry
        │ validates and selects
        ▼
ExecutionBackend / BackendBinding
        │ runs one authorized attempt
        ▼
AttemptRequest → AttemptResult → receipt / verification / lifecycle events
```

- `ExecutionSelector` is untrusted user or configuration input. A bare model
  is not durable identity until a configured default LLM backend resolves it.
- `ExecutionTarget` is the durable pair `{backend, model}`. A task occurrence
  freezes its target and ordered topology before dispatch. A worker bound to
  an execution route also freezes the route's ordered candidates
  (`ExecutionCandidates`, carried in the occurrence's `execution_route`);
  candidate 0 is the `ExecutionTarget`, and the topology stays `[primary]`.
- `ExecutionRegistry` is the only worker-backend registry. It validates the
  target, rejects unknown backends, and prevents undeclared scheduler-side
  fallback: the only fallback is the deterministic route policy below.
- `ExecutionBackend` owns transport-specific execution. Hufu retains task
  lifecycle, tool authorization, verification, receipts, recovery, and final
  outcome ownership.
- `BackendBinding` records the session/attempt binding selected for the frozen
  target. The binding is evidence, not a permission to retarget the task.
  A task holds one backend session per branch. Its identity, backend and
  session ID, never changes; attempt, execution world, cwd, and turn are
  execution details that may change between attempts.
  - The `backend_session_bound` event is durable before any turn starts and
    uses the per-task idempotency key `backend-session-bound:<task>`. It
    records the task's first binding, so its `attempt` and
    `execution_world_id` belong to that binding. Each later attempt's session
    and world are in its execution receipt and in the task transition's
    `backend_binding`.
  - The first event under that key is the anchor. Every later binding on the
    active lineage, in a session event or in a task transition, must name the
    anchor's identity. A history written before the per-task key has no
    anchor: its last binding wins, and the next bind writes the anchor.
  - Before an attempt starts its backend, it applies this rule to the active
    lineage: a projected binding must match the durable one, and an empty
    projection resumes the durable session rather than opening a new one.
    Startup replay does not enforce the rule, so `hufu reconcile` and
    `hufu retry` still reach a task whose binding conflicts.
  - A backend that resumes a different session fails the task as
    `session_resume_mismatch`. Contradictory or unverifiable identity evidence
    (a second session, another backend, a broken hash chain or lineage) fails
    it as `identity_conflict`. Both block the task for reconciliation
    (`ReconcileOnly`) and are never retried or replanned automatically. A
    storage I/O fault while reading or appending the binding is
    `environment`. A mismatch during result repair keeps the `protocol`
    disposition, because the turn has already changed the workspace.
- `ExecutionWorld` is the Hufu-owned workspace/effect boundary for providers
  that can run native process or filesystem operations. Its capabilities do
  not grant authorization by themselves.

The implementation lives in [`internal/execution`](../../internal/execution),
the registry/backends in [`internal/team`](../../internal/team), and the
canonical attempt contract in `AttemptRequest`.

## Required worker completion

An outcome team may declare `acceptance.required-workers` as a list of worker
names. Acceptance requires at least one completed model-worker task with an
explicit `status: success` typed result for each name. An empty run, a missing
stage, a failed or `completed_with_gaps` stage, or a runtime-owned action using
the same agent name cannot satisfy the check. A team whose stages can finish
their work while reporting an external limitation, such as a research team
that records an inaccessible source, may set
`acceptance.required-workers-accept-gaps: true`; a `completed_with_gaps`
result then also satisfies the check, while `partial`, `failed`, and `blocked`
still do not. Staged coding teams leave it unset. Team loading rejects
unknown, coordinator, and duplicate worker names. This check complements
`require-no-unresolved-tasks`; it proves the declared stages ran, while the
team's verifications and result contracts still define what their work must
achieve.

For a fixed first batch, `delegation.initial-batch` with `exact: true` also
enforces the complete ordered worker list before the first task is created.
The batch contract is durable across resume. A model-generated request
contract can be attached to an upstream resolver worker through
`result-contract`; dependent workers start only after that worker submits a
schema-validated successful result. The schema is pinned in the execution
policy snapshot and cannot be changed by a coordinator task payload.

CLI route and team-selection preflights own a private `.selection-*` control
directory beneath the selected workspace root. Each preflight retains its own
canonical context, events and frozen auxiliary policy for audit; it never
installs that policy into the actual team's event lineage. Inspect its records
by passing that control directory explicitly with `--workspace`. Dry-run does
not construct or invoke a selection preflight. Explicit non-default teams
continue to skip selection entirely.

When resuming, execution policy drift is rejected before provider preflight.
The error lists changed snapshot fields, identifies model routes, contract
owners and MCP servers, and shows old/new numeric or boolean settings. Entry
identities are bounded, redacted and escaped for terminal output. Diagnostics
use the same historical snapshot shape and unused-backend environment rules
as admission; they do not rewrite the saved policy. Endpoint/credential,
schema-content and other hash-only changes are identified by their fingerprint
field; their underlying old values were not retained and cannot be reconstructed.
Restore the original settings to resume, or use `--new` to archive the previous
session and begin with the current settings.

Frozen input and accepted payload decoding remove JSON transport whitespace added
by checkpoint or export formatting. Machine projections store compact JSON to
preserve embedded canonical values. String and number spellings, member order,
receipts and existing hashes remain unchanged and are validated before reuse.

Successful receipt ambiguity is scoped to the admitted task occurrence when the
canonical winning receipt's positive `occurrence_attempt` equals the durable
task's `retries + 1`. Earlier known occurrences remain immutable history and do
not compete with that winner. Competing producers within the current occurrence,
unknown legacy occurrence numbers, and mismatched lifecycle counters retain the
conservative ambiguity check. Audit certification and report diagnostics share
this rule; it does not change canonical winning-receipt selection.

New compatible local sessions use runtime result collection by default. Static
`result-transport: runtime|tool` in team configuration or agent frontmatter is
pinned in the execution policy; an agent override takes precedence over the
team default. Dynamic task JSON cannot change it. Historical policies without
the optional collection block retain tool transport and their original hash.
An implicit default preserves a closed sequence containing `submit_result`;
explicit runtime mode conflicts with that sequence and fails preflight.
External workers, native actions, auxiliary tasks and plan submission retain
their existing protocols.

Tool, collection and external proposal decoders reject duplicate object keys
and trailing JSON/text before interpreting claims. Their distinct canonical
owners, native evidence checks and shared completion expectations are documented
in [result transport contracts](../reference/result-transport-contracts.md).

The work phase has no `submit_result` authority in runtime mode. After work
returns, the runtime seals its complete report, transcript, source inputs and
original attempt identity before starting a separate `result_collection`
invocation on the admitted work target. New requests freeze the model-facing
claims schema and require the provider's `return_result` function response
unless the immutable model profile explicitly rules out tool support.
This is a data channel with no executable handler: admission counts its actual
wire schema, while the collector retains zero work-tool authority. The adapter
requires a single `result` object argument and passes that object's exact bytes
to strict JSON decoding and shared result admission. Keeping claims nested
avoids function transports that turn empty top-level array arguments into
objects; the adapter never coerces those values. Duplicate or extra envelope
members, non-object results, unknown or multiple function responses are denied
before any handler runs. Separate explanatory text cannot become claims. Older
endpoints that ignore the requested function may still supply a bare JSON object, subject to
the same strict validation and bounded repair. Explicitly text-only models and
historical frozen text requests retain their original text transport.
The accepted source is `collected`, with the same contract, evidence, verifier,
terminal and workspace integration gates as a tool submission. Runtime-owned
fields are still assembled from verified sources; the model cannot override them.

For runtime-collection workers with `none` or `browser_interaction` side effects,
a tool-loop stop can also seal existing work and enter this data-only collection
path. Closed tool sequences, planning, cancelled contexts and observed policy or
guard denials are excluded. No worker or browser tools are replayed. Collection
uses its existing two-turn budget and cannot submit unqualified `success` after
this stop: it must preserve the limitation in `completed_with_gaps`, `partial`,
`blocked` or `failed`. Ordinary contract, evidence, verification and request
acceptance gates still decide whether that result completes the task or goal.
The sealed work retains its unsuccessful receipt and complete transcript. The
current receipt records `work_stop_reason: tool_loop`; after a valid collection,
its exit code describes the collected attempt, without rewriting the sealed
work. Invalid collection preserves its checkpoint for bounded result-only
recovery after restart. `inspect task` and `status --workers --verbose` display
loop evidence for the affected attempt. Their JSON views include `tool_loop`
with the stop reason, triggering call ID, threshold, count, and up to three
recent counted outcomes. `results_omitted` counts earlier outcomes left out
of the record. Repeated tool arguments are compared exactly after
canonicalization. The displayed fingerprint uses redacted arguments and a
process-local key that is never stored. Fingerprints from different processes
can differ for identical arguments. Repeated deterministic `submit_result` rejections are grouped by
failure category and report a protocol failure fingerprint instead.
A runtime-collection worker with `none` side effects whose terminal step
called no tool and either ended on an abnormal finish reason or returned no
text gets one tool-free continuation on the same transcript while its step
budget allows. Abnormal finish reasons are the output limit, a content filter,
a provider error finish and a finish reason the provider did not map; text
the provider cut short is not a delivered report even when it is not empty.
Only the terminal step counts: earlier narration does not deliver the
report. If the report is still cut short or empty, the current receipt records
`work_stop_reason: report_incomplete` and collection must use `partial`,
`blocked` or `failed`, never `success` or `completed_with_gaps`.
When a bounded `return_result` argument envelope is rejected, its complete
SDK-delivered arguments are redacted and retained in the immutable response
blob, alongside a runtime-owned `response_issue` with the JSON Pointer,
expected type, actual type and rejection code. These are SDK arguments, not a
capture of the provider's raw HTTP response. The issue prevents those bytes
from entering claims admission, even when they resemble valid claims. Repair
prompts retain the rejected arguments as untrusted evidence and report
`response_channel_failure` plus `format_feedback.stage: response_envelope`;
for example `/result` expects `object` but received `string`. No automatic
JSON-string decoding, type coercion or executable tool call is permitted.
The original work receipt, turn budget and source checks remain authoritative
through persistence, recovery previews and result-only repair. Legacy response
blobs retain their original interpretation; missing historical arguments cannot
be reconstructed from an old diagnostic. Oversized response arguments remain
rejected by the existing byte limit without silently retaining a truncated value.
Declared string entries in `files_read` and `files_modified` are converted
losslessly to `{path: ...}` before DTO decoding. Duplicate keys, unknown fields
and unsupported shorthand remain invalid.

A collector response wrapped entirely in one JSON code block may be normalized
to its enclosed object before strict claims validation. Both LF and CRLF frames
are supported. The complete original response remains in its immutable CAS blob;
the prepared claims store the validated JSON separately. Extra prose, multiple
frames, duplicate keys, non-object roots and oversized responses are rejected.
This transport normalization does not change the tool submission decoder or
permit runtime-owned fields, invalid source references or forged receipts.

Each attempt has one collection call and at most one JSON/schema
(including result-envelope consistency) or declared representation repair.
A failed `equals_projection` assertion (see Ordered result projections) qualifies
when its `pointer` is `/findings` or `/invariant_verification/assessments`, its
reference array lies under `structured_payload`, no other assertion fails,
and the result declares no artifacts. A declared `equals_by_items` assertion
on `/status` also qualifies when its payload-derived empty/nonempty labels are
both successful statuses. Both assertion cases require no artifacts and no
other failing assertion. Without runtime severity binding, a violated
invariant's linked finding severity can be repaired to match its verified
definition; the model authors that severity and the runtime validates it.

With `x-hufu-result-projections`, the model authors the payload source arrays
once; the runtime derives the corresponding outer findings and assessments.
When `bind_invariant_severity: true`, the model must omit severity on findings
linked by violated invariant claims. The runtime fills those severities from
definitions verified against the original work context manifest before canonical
validation and hashing. Unlinked findings remain model-authored. This binding
does not remove findings, change invariant judgments, or substitute evidence to
obtain a passing result. Repair follows the same ownership rule and never
supplies a duplicate outer projection. Other assertion or attestation failures stop collection;
every repaired result must still pass attestation. See
[the projection contract](../reference/agent-format.md#同一份語意結果的外層投影).
Invariant summaries remain limited to 1000 runes; extended explanations belong
in `details`. The runtime does not truncate a claim to make it valid. A
turn is reserved durably before dispatch, so a lost in-flight call counts
against the two-turn limit. Provider failure, cancellation, an authorized-source
identity or integrity mismatch,
storage failure or exhausted repair budget stops result collection, retaining
work and isolated/fanout delivery artifacts. Resume uses received, prepared or
accepted durable bytes before considering another permitted model call. It
never redispatches completed work to repair a report. A storage continuation
uses durable claims or remaining turns without adding model turns. When no
response survived and the original turn budget is exhausted, an explicit
`--repair-result` grant authorizes up to two further collector turns, preserving
all earlier consumed reservations. Ordinary resume does not grant that allowance.
Collection usage, including cache counters, is accounted
separately from the frozen work usage.

Temporary storage failures leave the last collection checkpoint open for
ordinary recovery. The runtime seals the returned work before reopening its
transcript and seals every returned collector response against the reserved
invocation before publishing the received checkpoint. A restart can publish
that response with the original usage and turn count. Cancellation records
the collection stop against the current work and consumed turns. Failure
diagnostics keep the collection failure distinct from earlier worker errors.

Extra-model fanout captures fresh or resumed dispatch at the parent. On resume,
each leaf uses the sealed work for its topology slot and current DAG attempt.
The parent seals the aggregate against the accepted slots before recording
completion. A restart after a completion write failure publishes the same
aggregate without repeating leaf work or judge generation.

Reopening a submission issues a random dispatch lease ID. Lease IDs must remain
distinct across process restarts; a process-local counter can repeat a persisted
lease and make an otherwise valid recovery fail its checkpoint validation.

Inspect derives content-free collection state, turns and failure reason from
receipts and checkpoint events. CLI JSON and reports expose these fields;
TUI step updates identify collection of the saved result. None of these
projections converts a blocked collection into task success. To select legacy
behavior, start a new session with `result-transport: tool`. Keep the newer
binary for sessions containing collection events; downgrading a binary or
editing the database is not a rollback procedure.

With `result-transport: tool`, result-only repair exposes only `submit_result` and requests a required tool
call from the LLM provider. This applies to initial repair, schema-only repair,
step-budget finalization and resumed repair. Provider compliance is still
checked: prose alone, an invalid payload or an incomplete result does not
complete the task.

Schema-only repair receives the complete rejected submission as fenced data,
including its findings and evidence references. The JSON is never cut at a
fixed character limit: model-context admission checks the complete repair
request and fails closed if it cannot fit. When the worker only produced
prose, the first result-repair turn's rejected submission supplies that data
to the second turn, including during resumed repair. Stream callbacks preserve
the arguments when returned steps omit them. Receipt prompt copies omit those
model-controlled arguments; repair does not add tools or replay execution.

Complete structured result payloads and their rendered final reports are bounded
at 2 MiB, including records copied by runtime evidence binding. The same limit
applies during assembly, validation, persistence replay, and evidence delivery;
an oversized aggregate fails preflight without dropping a source record.

Provider-facing result schemas retain portable fields, required properties and
enum values even when the full schema uses local `$defs` references or
unsupported conditional constraints. References are inlined within bounded
depth and node limits. The full pinned schema remains authoritative; constraints
omitted from provider guidance are still enforced on submission. Cyclic or
unresolvable shapes fall back to an open payload property with the contract
identity and full schema instructions.

Repeated `submit_result` argument rejections, including portable-schema
preflight and DTO decoding, share a stable failure category. After three
rejections, the worker stream stops and enters the existing bounded result-only
repair path. Changing JSON paths or call IDs cannot bypass that limit, and
result-only repair does not replay worker tools.

Result-only repair validates tool-backed citations against the original
attempt's observations through a read-only context, without appending repair
activity to its transcript. Resumed repair reads only the content-addressed
transcript pinned by the original receipt, verifies its digest, frozen input
snapshot and result schema, and retains the original execution attempt number.
Tool-evidence repair receives the complete retained read-only observations
(bounded by the transcript's 16 MiB evidence limit), including later pages and
quotes past a page's navigation. Context admission fails closed if this source
text cannot fit; it is not silently clipped to a prefix. Other repairs retain
bounded excerpts. Citation binding uses the full verified evidence, and stored
receipts and payloads retain their exact hashes. A checkpoint with authenticated
observations can be repaired even when its last assistant message is empty.

A tool-evidence contract with `side_effect: none` may use one final result-only
turn if its first repair stream fails or returns no `submit_result` call after
successful read-only observations. Live and resumed repairs normally share a
two-turn limit. If the first turn produced no submission or failed preparation
and the second first reaches a schema rejection, exactly one additional
schema-only correction is permitted. Two missing calls, repeated schema errors,
and a failed third turn cannot extend that budget. Resumed repairs checkpoint
each generation's diagnostic and used budget before the next call, and restore
the last rejection when continuing a schema correction. Exhausted repair requires
reconciliation with the original receipt, rather than a new worker attempt
submitting from history without its original evidence. The separate bounded
capability fallback for tasks without a tool-evidence contract still requires
proof that all recorded work tools were observations and starts a clean worker
context. Tool-evidence contracts, unknown tools and mutating tools never
authorize that fallback.

Request acceptance provides requirement-specific eligible source IDs. Observed
requirements accept only observed sources; response requirements must cite the
delivered candidate response. A mixed-kind proof is rejected even if it also
contains valid observations. One proof-repair turn may remove ineligible sources
or select existing quotations, but cannot change the frozen requirements or
upgrade a negative verdict. A still-invalid repair persists its validation error.

A blocked task stops new delegation while its occurrence or reliability scope
remains unresolved. If the original permitted retry later completes and its
reliability scope clears, Hufu releases that task-derived stop. Other blocked
occurrences and explicit operator, budget, or workflow wrap-up requests still
prevent delegation. Successful recovery never erases the earlier failure
receipt or bypasses the final acceptance checks.

An explicit graceful wrap-up request lets active workers finish their result,
receipt, and verification steps. An unfinished run ends as `cancelled` and
preserves completed task evidence. Undispatched pending work keeps its phase
open for same-session resume. An unfinished phase with no pending work records
`CANCELLED` and enters `FAILED`. A completed VERIFY phase follows the normal
finish and acceptance gates. Budget and task-derived stops retain their own
dispositions.

Argument errors retain the rejected field's full path. When a full tool
example exceeds 2 KiB, feedback uses the rejected schema's allowed fields and
a bounded local example instead of repeating an entire fixed collection.
The local example is explicitly not a complete submission.
For a union with exactly one branch matching the submitted JSON type, an
invalid value reports that branch's rejected member (for example
`files_read[0].path`), rather than only reporting an invalid object. This
improves repair feedback without accepting an invalid union alternative.

Schemas can declare `x-hufu-fixed-collections` to separate known membership
from model judgment. The runtime builds source-hash-bound row keys from accepted
evidence and supplies a required manifest to workers and result-only repairs.
Each manifest includes a `submission_pointer` rooted at `/structured_payload`;
the collection's `items_pointer` is relative to that payload, not to the outer
`submit_result` arguments.
Workers submit keyed decision objects with required finite string enums; the
runtime generates the array, order, identities and copied values before schema
validation and receipt hashing. Unknown, missing or duplicate keys and fixed
field overrides are rejected within the attempt. Runtime-owned payload metadata
pins source hashes for commit, dependency, replay and report validation. This
uses the existing worker protocol and policy gates without semantic keyword parsing.
Without `decision_groups`, workers continue submitting their enum values. With
that opt-in extension, `decision_primitive` binds a finite choice to the durable
source/row/field and the runtime injects the settled values; result-only repair
does not infer missing choices. Runtime request/state choices use the same
catalog and started/settled/reused journal, with bounded immutable input snapshots.
`decision-runtime` supplies inference defaults independently of general sidecar
generation. `no-net` restricts tools/subprocesses, not trusted model or System One
inference; denied tools, phase policy, budgets and force-mcp still apply.
See [control decisions](../reference/control-decisions.md) and the
[fixed collection contract](../reference/agent-format.md#固定集合與有限選項決策).

A task's explicit `on_failure` edge owns its failure routing before generic
criterion retry. Its failure-class allowlist, repair limit, replay policy and
failure-signature checks remain authoritative even when an acceptance
criterion is still failed. A denied or exhausted edge cannot fall back to
criterion routing. Transient action-provider retries retain their existing
same-task policy. Successful tasks that made no criterion progress can still
route bounded criterion remediation.

When either failure route selects another task, the source's canonical failure
class, attempt, findings and verification diagnostic are redacted and committed
with the target's reset. A pending repair receives the same context through a
task transition without consuming a retry. An append failure publishes neither
the reset nor the new context. SQLite replay restores the context and worker
dispatch includes it in the required failure-context input. Criterion routing
cannot restart a terminal task with its own failure edge, and counts retries
already consumed by other routes or restored from the durable occurrence.

Blocking acceptance self-healing respects unresolved task recovery
dispositions. A task requiring `reconcile_only` or `needs_human` prevents
acceptance from reopening worker dispatch, even when the task's side-effect
class is `none`. An acknowledged finish ends with failed acceptance and the
original unresolved task; it cannot create a fresh task to bypass that
disposition. A runtime-verified resolution removes that blocker. Tasks allowing
`retry_worker` or `replan_required` retain the existing bounded self-healing
window.

## Structured step execution evidence

A structured step's selected `Model` is a proposal, not proof that a provider
was invoked. New receipts distinguish `tool_call`, `model_generation`, and
`unknown`, and keep `proposed_model` separate from `model_execution_ids`.
The default declared-tool adapter reports `tool_call`. This describes its
direct execution; auxiliary generation inside a tool retains its ordinary
task-level profile and cost accounting. A custom runner cannot attest a model
invocation by returning a model name or an ID in its result.

The coordinator's private step scope observes the existing admitted provider
commit and settlement boundary. A `model_generation` receipt must cite every
observed provider invocation ID for the same run, branch, task, attempt,
occurrence revision, step, and repair attempt. Reused, unknown, late or
conflicting bindings are rejected. Returning with an unfinished provider
invocation fails the step. An unobserved custom runner and historical receipts
without these fields remain `unknown`; no historical invocation is invented.
This adds neither a generative runner nor a second source of charges.

Provider commit binds `execution_target` in the existing profile invocation
projection from its immutable provider identity and selector syntax. Cost
admission uses that bound target, rather than applying a named default to a
transport already selected for a bare model. The step projection obtains actual
targets from these linked invocations, preserving all IDs and targets when a
step makes several calls. Explicit profile and ledger targets must agree. Legacy
bare-model telemetry without sufficient target evidence remains unavailable;
historical receipts, prices and hashes are never rewritten to fill that gap.

New complete receipts use a version-1 blob in the existing content-addressed
artifact store. The journal's `structured_step_receipt_recorded` event binds the
blob's digest, size and runtime occurrence; its safe summary is checked against
the complete canonical body. `structured_step_invocation_observed` binds each
actual call to its committed profile source. A named artifact digest is encoded
as a name/sha256 pair, so an output named `api_key` is not mistaken for a secret
whose digest should be replaced. Human diagnostics are redacted before their
full stdout/stderr references are hashed. The 64 MiB blob limit rejects an
oversize receipt explicitly; it does not truncate diagnostics or relax
redaction.

The registry is a selected-lineage cache. Authoritative result claims select
the currently authorized occurrence, or the verified original work occurrence
of a result-only checkpoint. Native tool-call IDs may repeat in different
occurrences; the storage key includes the complete occurrence, and an ambiguous
unscoped lookup does not choose a historical receipt. Source corruption or
missing CAS bytes prevents startup admission. Receipt CAS is validated after
canonical projection recovery, so rebuilding healthy journal metadata cannot
clear a newly detected receipt-integrity admission barrier. These receipts do not authorize
step replay or promise exactly-once external operations. The standalone
in-memory execution engine does not create a durable coordinator invocation.

Task inspect, trace and saved reports expose the same safe attribution without
raw tool diagnostics. New immutable report snapshots use report schema 2 and
capture native summaries at the terminal journal transaction, without opening
CAS or mutable checkpoints in that transaction. Report schema 1 remains readable
and is compared using its original projection; viewing it can show unknown
historical attribution without updating its stored bytes. Live inspect verifies
the complete cited CAS body. A report cannot use a legacy schema to omit native
step evidence recorded by its own run.

## Frozen task execution envelope

Every new task occurrence resolves an immutable `TaskExecutionEnvelope` before
leaf execution. The envelope binds four identities that must continue to agree
through retry, resume, direct-agent execution, declared steps, and backend
dispatch:

```text
task occurrence digest
    + ResolvedWorkerTools / LogicalToolsetDigest
    + EffectiveTaskResourceScope / ResourceScopeDigest
    + frozen execution target
```

The durable `TaskResourceScopeSnapshot` and
`DynamicToolAuthorizationSnapshot` are created before `task_created`. The
dynamic snapshot freezes two things:

- the manager MCP targets, by name and descriptor digest;
- the `StaticToolCeiling`: the built-in and agent-scoped MCP tool names the
  worker's configuration grants.

The ceiling is phase-free. The phase gate hides execution tools outside
EXECUTE on every resolution, but it is not frozen.

Restored occurrences reuse those snapshots. Every resolution applies them:
each attempt, retry, result repair, resume, extra-model leaf, route fallback,
and declared structured step. Current configuration may narrow a frozen
capability or make it unavailable, but live resources and tools cannot widen
an existing occurrence.

An extra-model leaf retains the parent's frozen agent definitions and binds
only its indexed admitted target. It cannot rewrite the parent topology or
refreeze policy to admit another model. Parent policy validation precedes
leaf profile discovery and actual provider admission checks it again. Each
leaf has private task lifecycle state; the parent owns the single durable
occurrence lifecycle, and receives each leaf's context/memory manifests before
provider dispatch and receipts before completing the occurrence. Model
execution identity separates parallel manifests and retries, while outcome
credit remains capped across the parent occurrence. Provider token accounting
charges each leaf once; parent lifecycle telemetry aggregates receipt usage
without charging it again.

Private leaf retry fingerprints stay in their private task projection. Only
the parent publishes canonical task failure fingerprints; leaf diagnostics
remain in execution receipts. Publishing a leaf fingerprint under the shared
task ID would otherwise change the parent only during event replay.
Before launching a fanout leaf, the public parent establishes the provider
proxy boundary. Leaves cannot create clients against the direct upstream while
the parent watchdog has no proxy to abort; a startup failure prevents dispatch.
Configured skeptic votes use the parent's public provider boundary and sidecar,
while retaining each leaf's model-execution identity. The skeptic consumes the
text result without inheriting image access. If every vote abstains, the
existing verification contract rejects completion.

Tool schema normalization also owns its input. Admission serialization and
Fantasy receive fresh nested schema containers, preserving the raw tool
definition used for authorization digests across parallel workers.

- A tool added to an agent's `tools:` after admission is ignored for that
  occurrence.
- A tool removed or newly denied is dropped.
- Either difference is recorded once as a content-free
  `static_tool_grant_narrowed` event.

`hufu retry --task` reuses the same occurrence, so it keeps the frozen ceiling.
To run with a newly granted tool, start a new occurrence: replan or start a new
run. Snapshots from before the ceiling existed (version 1) are rejected, so
such occurrences cannot be resumed or retried.

Cache and in-flight de-duplication use both the logical toolset and
resource-scope digests; the provider-visible schema digest is telemetry, not
cache authority.

## Resource-aware scheduling and path enforcement

Tasks declare typed resource claims with `read`, `write`, or `exclusive`
access. Workspace resources use canonical hierarchical names, so overlapping
ancestors and descendants conflict when either side can mutate. The DAG
scheduler may run disjoint bounded writers concurrently; malformed, unknown,
or unenforceable scopes fail closed or retain the conservative whole-root
claim instead of claiming unsafe parallelism.

Interactive `ask_user` waits, including Chrome manual verification, yield the
DAG task's team concurrency slot once its other parallel tool calls and model
requests have stopped working. The scheduler can then admit independent pending tasks. The waiting
occurrence remains `in_progress`: its dependency edges, attempt lease and resource
claims stay intact. Browser adapters retain their tab lock throughout the wait.
A real answer must reacquire a team slot before returning to the worker; queued
re-entry excludes working-time timeout consumption and remains cancellable.
New tool calls from that task also require a slot. Contended Chrome tab locks and runtime semaphore waits (including backend,
provider and media limits) yield capacity too, so another worker cannot hold the
last slot while waiting for a resource owned by a human-waiting task. Re-entry
into the team slot uses a separate unmanaged wait to avoid recursive yielding. Nested tool gateway wrappers
count as one call, and overlapping waits release capacity only once.

This is process-local capacity accounting, not a durable task suspension or a
checkpoint. Ordinary crash/resume and side-effect recovery policies still apply.
Direct-agent and coordinator calls outside a DAG have no team slot to release.
Unattended defaults and automatic answers do not yield capacity. Waiting does
not free provider/backend limits held by independently running requests.

Mutations in one batch whose claims conflict run in batch order. The runtime
records that order on each task as `order_after`, separate from `depends_on`.
A task waits until every task in its `order_after` has finished, whatever the
outcome. Only a declared `depends_on` blocks a task when its producer fails or
is blocked.

For eligible local file tools, an authored artifact-backed workset can derive
bounded read/write paths. Those paths are installed from the frozen envelope
at every leaf entrypoint. On supported platforms the file operations use an
`os.Root`-anchored implementation, reject escapes and final symlinks, and
perform atomic writes with identity rechecks. Tools without a proven path
scope—including shell, terminal, custom, and MCP operations—remain
conservatively scoped.

## Isolated worker workspaces

A worker agent (or a team default) can set `worker-workspace: {mode: isolated,
integrate: on-verified}`. The terms below are distinct:

- the **subject root** is the source project the team works on;
- the **control root** is Hufu's own directory for the project (session
  workspace, runtime workspace, and state); it never overlaps the subject
  root when isolation is enabled;
- an **attempt world** is a private copy of the subject root under
  `<control root>/attempt-worlds/<world id>/root`, and it is the attempt's
  **execution root**: the root its tools and verification resolve against;
- the **runtime workspace** (`<control root>/runtime`) and **workspace version
  snapshots** are unrelated to attempt worlds, and the user's **Git working
  tree** and `.git` are never written.

Admission freezes the policy on the occurrence. Only a `workspace_write`
task of an LLM-backend worker runs isolated; a read-only task of the same
agent runs shared. Team load rejects isolated agents that combine the mode
with extra-models, an external agent backend, MCP tools, a phase workflow,
`tools: all`, or the sudo, scp, golang, or terminal tools, and task
admission rejects structured steps, actions, fan-out, and a non-managed
workspace. `request_agent` refuses isolated sub-agents, which it would run
inline in the subject root. An isolated setting is never silently downgraded:
a world that cannot be prepared (a nested repository, a special file, a
symlink out of the project) blocks the task as an environment failure.

Each dispatch attempt gets a new world with a random ID. Preparation copies
the managed files—including uncommitted and untracked ones, excluding ignored
files and `.git`—under a shared integration lock, and records a kind-aware
baseline manifest. The attempt's file tools resolve paths in the world and
refuse writes into the subject root or another world; shells start in the
world with `GIT_CEILING_DIRECTORIES` set. Verification runs in the world,
while verification fingerprints stay on the subject root so repeated-failure
detection keeps working. The subject root is not changed while the attempt
runs.

After verification and every other completion check pass, and before
`TaskDone`, the attempt's delta (new paths the project ignores are dropped)
is applied to the subject root under the exclusive integration lock. Every
path's precondition is checked before anything is written: the current state
must equal the attempt's baseline, or already equal its final state. Any
other state is a `workspace_conflict`: nothing is written, the world is
deleted, and the worker retries from the current subject root within its
retry budget. Writes use temp files and renames that never follow symlinks,
deletions run last, and the result is verified. An apply that fails part-way
is retried once and otherwise blocks the task (`workspace_apply_incomplete`,
`needs_human`) with the world kept. Because the apply precedes `TaskDone`,
downstream tasks see the changes. A failed attempt's world is discarded, so
its writes never reach the subject root or the next attempt.

Isolated writers hold a whole-root **read** claim (resource scope snapshot
version 2), so they run alongside each other and alongside readers, while
shared writers still hold the exclusive claim.

The lifecycle is durable: `attempt_workspace_prepared`,
`attempt_workspace_apply_started` (carrying the verified result,
verification, receipt, and coordinator output the task completes with),
`attempt_workspace_apply_conflicted`, `attempt_workspace_applied`,
`attempt_workspace_discarded`, and `attempt_workspace_orphan_removed`. The
world state is derived from the session's global events, not from a
branch-filtered view.

Every public entry point that can dispatch a worker (`Run`, direct agent,
targeted retry and reconcile, `ContinueWithPrompt`) reconciles attempt worlds
after the task journal is initialized and before any dispatch or resume
decision, whatever the execution profile:

- a world that was **applying** is applied again (the apply is re-entrant)
  and its task completes from the recorded evidence; if the apply cannot be
  proven, the task is blocked and the world kept;
- a world that was **applied** while its task is not done completes the task
  without re-running the worker or repeating verification (worker memory
  ingestion, STM, and reflexion are skipped);
- the latest **prepared** world of a `protocol_incomplete` task is kept for
  its result-only repair, which applies it before `TaskDone`; if that world
  is gone, the task is re-dispatched instead of completing from its repair
  provenance;
- any other world of the current branch is deleted, but a world that is
  applying, or applied while its task is not done, never is;
- a world of another session branch is only reported, and a directory
  without a valid owner marker is left alone.

Known limits of v1: a shell can still write the subject root through an
absolute path (bash has no path scope); a concurrent read-only task can
observe a multi-file apply half-way; and another Hufu process on the same
subject root is protected only by the per-path preconditions. If a crash
leaves the subject root mid-apply, the next admission records it as an
`external_drift` workspace version snapshot before recovery completes the
apply, exactly as for any interrupted run.

### Internal isolated phase policy

Public YAML still rejects isolated phase workflows. The internal
`on-phase-verified` policy freezes the supplied group of admitted occurrences,
their contracts, dependencies and resolved tools against one managed-file
manifest. It accepts only built-in LLM workers with bounded file tools.
Writers require `workspace_write`. Readers use `none` and get their own
private copy of the same baseline unless they depend on a phase writer.

At the internal dispatch boundary, a dependent reader waits for every writer
in the frozen group. The coordinator reopens their private worlds in task ID
order and checks the deltas against staged evidence. It applies the changes
to a fresh private copy using the existing path preconditions. Equivalent
edits converge. Conflicting edits or missing evidence leave the reader
without a world. The read-only scope identifies the completed candidate by
its file manifest digest. Replay requires the original worlds and evidence.
A resumed invocation has a new run ID, so replay looks up staged evidence by
the run in the writer's receipt. Recovery keeps those worlds.
The subject stays unchanged.

Before dispatch, the caller must construct file tools with the private root
as their working directory and use the bounded path context from
`bindWorld`. Binding checks world ownership, the private copy and the current
subject against the frozen baseline. The initial policy rejects managed
symlinks and, in a Git project, nested repositories. These checks provide no
OS sandbox or continuous monitoring of external edits. Public scheduling remains disabled.

### Internal isolated phase convergence

The scheduler owns worker admission, provider backoff, leases and token
settlement. After draining a wave it can ask the internal convergence
policy for a sorted retry set, a terminal decision or a single publication
handoff. The policy starts no workers. It accepts only frozen occurrences
and runtime evidence. A changed dependency digest invalidates its consumer.
A missing required source blocks integration. Repair requires a fresh
occurrence with the new digest. Unaffected writers keep their original
receipts and staged worlds. Dependent reviews see the entire merged
candidate and must run again after a writer changes.

The first incompatible writer in merge order can retry. Failed required
criteria route through the existing criterion links. A blocked criterion
routes to the prerequisite that failed, even an optional one, and leaves its
own writer's evidence intact. `on-failure-classes` restricts only the
`on_failure` back-edge, so it does not limit these repairs. A combined failure
with no attributable repair requires replanning. A newly verified writer,
a conflict cleared by a complete merge or a newly satisfied required
criterion or prerequisite counts once. Two consecutive rounds without progress stop the
phase. The DAG remediation ceiling and each task's recovery policy and
remaining retries also apply. Rerunning an invalidated review spends that
review's own retries, so a review with none left stops the phase.

Cancellation and exhausted budgets stop dispatch. Resume requires fresh
admission, available quota and revalidated staged evidence. An uncertain
publish requires reconciliation of the existing intent before any further
work. Late completions cannot reopen a terminal decision. Round counters
are local to one invocation. Public scheduling and run completion remain
separate from this internal policy.

### Internal isolated phase publication

The internal publisher requires a managed subject with active workspace
versioning and a shared project lock. It rebuilds one private candidate and
checks the live combined verification seal, required reviewers, staged
contributions, acceptance contract and original baseline. A serialized
acceptance result cannot start publication.

Before changing the subject, the coordinator retains the owned candidate,
baseline and combined delta. It records a branch-scoped `phase_publish_intent`
in the event store. This binds the originating run, workspace, subject,
phase, occurrences, evidence and candidate digests. A project barrier names
that intent. Each `phase_path_started` event records progress in write
then delete order. The coordinator compares the complete managed manifest
against the expected state, rechecks destinations and verifies the complete
final digest before recording `phase_published`. Only this receipt permits
the writers to finish. The normal run acceptance and evidence gates still
apply.

A phase reader takes a private snapshot under the project lock. An existing
reader keeps its pinned copy. New readers and version checkpoints cannot
capture an interrupted publication. On restart only the original branch may
resume the intent. Attempted paths must already match their final state.
Every remaining path and unrelated managed file must match the baseline.
With a receipt, recovery only finishes missing task transitions. Ambiguous
progress, including a crash between recording a path and changing it, stops
for human reconciliation. Retain the barrier, event log and worlds for
inspection. Recovery never rolls back external edits.

This protocol covers cooperating phase readers and workspace version
operations. External readers can see intermediate changes. Noncooperating
writers can race a final check and rename or deletion. The project lock
does not provide filesystem-wide atomicity. Publication performs no Git
commit or push.

### Staged work-item evidence

The internal contribution contract records local verification for a single
exclusive work-item attempt. It leaves the task in verification. Acceptance
requires a separate decision. No team policy selects staging yet, and the
existing `on-verified` path continues to apply verified changes directly.

The coordinator checks the live writer lease and the delta against the
original sealed verification checkpoint. The content-addressed artifact
binds the run, branch, task, occurrence attempt, frozen work-item digest
(including the contract and dependencies), delta and manifest digests, and
the execution receipt digest including the verifier result. The staging
event also records a digest of the admitting lease. A fresh fence does
not change the identity of unchanged verified work.

The `contribution_staged` event and its task-journal projection commit in
one transaction. Before commit, a retry with the same verified evidence
can reuse an orphan artifact. After commit, replay checks the canonical
event, receipt, verification seal and artifact even if cache compaction
has removed the journal projection. Missing or inconsistent evidence
blocks reuse. Neither operation invokes the worker, verifier or apply path.

## Stable dynamic MCP tool surface

`ResolvedWorkerTools` distinguishes the provider surface (`Tools` / `Names`)
from the logical authorization surface (`AuthorizedNames` /
`DynamicTargets`). On a new ordinary attempt, eligible manager-owned MCP tools
are represented to the model by one fixed-schema `use_dynamic_tool` gateway.
Agent command tools, schema-ineligible tools, closed tool sequences, and
result-repair/resume protocol surfaces stay direct.

The gateway's catalog is an immutable attempt-local projection of the frozen
snapshot. `search` and `inspect` disclose only that catalog. `call` validates a
closed JSON Schema subset locally, rechecks the exact logical target against
the coordinator policy and MCP `ToolAuthorizer`, verifies the live descriptor
fingerprint, and only then invokes transport. The provider schema therefore
stays stable while the logical digest changes with target inventory or schema.

Execution receipts retain bounded `ToolInvocationReceipt` entries containing
both gateway and logical identities. Transcript, audit, status, retry
evidence, last-operation tracking, and shadow projections use the logical MCP
target with the parent model call ID; a gateway call still consumes only one
model tool step.

The canonical `task_protocol_incomplete` event records a recoverable result
checkpoint and remains available for inspection and crash recovery. The legacy
execution-event compatibility export omits that checkpoint: it records the
subsequent verification/completion or terminal failed/blocked/cancelled outcome.
A successfully repaired submission therefore does not acquire a terminal error
in the compatibility stream.

Each completed result-repair generation also records its provider finish reason,
token usage, text/reasoning byte counts and tool-call count in the attempt's
`repair_provenance.history[].generation`. The diagnostic contains no generated
reasoning or duplicate source content. Legacy receipts and failures before a
completed generation omit it; an observed generation with no provider finish
reason records `unknown`. A `no_tool_call` classification alone therefore does
not imply that the model returned prose or exhausted its output allowance.
Numeric reasoning-token usage survives redaction. Readers accept the historical
`"[REDACTED]"` reasoning-token marker as unavailable/zero telemetry while
preserving the remaining diagnostic; other invalid string counts are rejected.

## Backend identity

`ollama` is the canonical built-in LLM backend name. `local` is accepted only
as a historical alias and canonicalizes to `ollama`:

```text
input:    local/qwen3:8b
durable:  ollama/qwen3:8b
```

The alias rule is intentionally narrow. It does not equate named LLM or agent
backends, and it does not change the model leaf. New configuration and newly
written durable events must use `ollama`; old workspaces may still contain
`local` or legacy provider fields while compatibility is retained.

## Admission, resume, and replay invariants

New public invocations bind a canonical run-input snapshot. A fresh input
context persists an empty snapshot even for teams that declare no inputs;
later no-input turns retain that exact snapshot and record its original run,
so completed sources keep their identity. Task canonicalization binds
that snapshot before decision admission for ordinary workers, actions (with or
without payload input bindings), sidecars, direct invocations, delegated
subagents and agent-created TODOs. Task creation and execution admission reject
missing, partial or different bindings rather than silently replacing them.
The same identity propagates into execution receipts and collection checkpoints
through the ordinary occurrence projection.
Offline audit validates ordinary invocation-bound worker receipts independently
of action materialization and optional request-acceptance contracts. Ordinary
replay and follow-up turns of legacy no-input contexts retain their existing unbound form; they do not
create a snapshot for historical work or authorize result-collection recovery.

Historical checkpoints missing this binding remain readable but cannot be
automatically rebound for recovery. Even when the run has a valid snapshot,
that snapshot alone does not authenticate an unbound task's sealed work or
accepted source receipts. Recovery diagnostics distinguish a missing task
binding from a missing snapshot; passing new inputs cannot supply historical
proof. No snapshot or receipt is synthesized from present-day task prose.

`hufu resume --branch <existing-branch> [--run <source-run>]` selects the exact
canonical event lineage before loading the coordinator. It refuses missing or
empty sources, never falls back to main, and atomically retains the outgoing
branch when activating the selected source. Before any model execution, it
checks the restored results against replay, their frozen inputs, pinned result
contracts, original receipts and content-addressed transcript bytes. A refusal
names available branches for read-only inspection; it does not start a fresh
workflow or regenerate accepted payloads.

New CLI sessions include a versioned `launch` object in the canonical execution
policy event in `runtime.sqlite`. The same SQLite event commit and policy hash
cover the startup values, so a crash cannot publish a policy without its launch
settings. It records team and per-agent generation parameters, timeouts, worker
and coordinator targets, resolved auxiliary targets (including disabled roles),
execution-route choices, concurrency/round/step limits, goal mode, request
acceptance and the allowlisted execution options. It does not store executable
shell text, argv, provider URLs, API keys, environment values, or prompt text.
Credentials must still be available from the current environment/configuration.

`resume` restores these values from the selected branch's verified event lineage
before applying explicit CLI/profile overrides and before model resolution or
MCP/provider startup. Ordinary resume, result-only repair and contract recovery
previews use the same restoration. Consequently `hufu resume --team <team>` no
longer needs the original model/generation/timeout flags for new sessions.
Explicit overrides still pass through normal policy-drift checks; restoration
does not authorize changed tools, contracts, providers, network access or replay.
Current host restrictions remain in force. Team definitions and provider
registrations are still required; this is not a saved copy of the entire host.
Old policies without `launch` stay unchanged and still require matching original
settings: a hash-only historical setting cannot be reconstructed from today's
defaults. No launch snapshot is backfilled into an old event or checkpoint.

An admitted batch of independent, read-only workset tasks can stop dispatching
when the invocation wall-clock budget is exhausted. Active tasks settle through their
normal verification and receipt paths. The invocation records a partial
outcome and preserves the workflow phase and unstarted task IDs.
An active read-only occurrence can finish model steps through an already loaded,
ready Ollama account. The same dispatch, model, task timeout, and provider
admission checks still apply. A cooldown or resend cannot wait past the
invocation limit. An interrupted read-only attempt keeps its receipt for
normal resume. If the worker already returned, resume retains its sealed work
and the original collection turn accounting.
Ordinary resume validates the frozen batch and schedules eligible pending tasks
under the saved concurrency policy. Started attempts, dependency edges, and
other recovery policies continue through the existing recovery checks.

Legacy bound tasks can omit `invariant_verification` in their original event
projection even when the static contract hash covered it. Checkpoint loading,
canonical projection replacement, and resume preflight restore this field only
when the complete current static contract reproduces that hash. Resume rejects
projected invariant claims without a verified invariant mode before providers
start; it never treats the projection as an ordinary task to bypass attestation.

For result-schema changes, ordinary resume still refuses policy drift. The
operator can preview a controlled recovery from the active canonical branch:

```sh
hufu resume --team <team> --workspace <control-root> --upgrade-contracts --dry-run
hufu resume --team <team> --workspace <control-root> --upgrade-contracts \
  --recovery-branch <new-name> --plan-hash <sha256-from-preview>
hufu resume --team <team> --workspace <control-root> --branch <returned-branch-id>
```

Before execution, `hufu resume --team <team> --workspace <control-root>
--branch <branch> --dry-run` checks ordinary source admission: policy
compatibility, frozen inputs, retained results/receipts and pending artifact
scopes. For the active branch, it also checks the mutable checkpoint against
canonical replay using the startup parity and safe-prefix rules. A previously
recorded projection barrier is eligible to clear on startup only after full
parity is restored; preview verifies that proof without changing the barrier.
Selecting another branch checks that branch's canonical source because
activation will rebuild its checkpoint. It reports accepted, resumable and
terminal unresolved task counts.
The check does not activate a branch or call tools/models. Provider reachability,
workspace materialization and future verification/acceptance remain execution
checks; passing source preflight is not a completed run. A shared workset receipt
is verified against its canonical carrier while each consumer keeps its own
exact frozen binding; every child need not store another receipt copy.

If the team's configured profile forbids historical restore, explicitly select
a restore-enabled profile, such as `--execution-profile default`, for all three
commands. The ordinary evidence and execution-policy checks still apply.

The default preview is a readable summary; use `--output json` for the full
machine-readable plan. Each task includes a `reason`, its original `source_status`,
and `affected_by` upstream task IDs when applicable. `original_failure` identifies
an originally failed/blocked task; `upstream_changed` identifies an accepted result
invalidated by an upstream retry or changed result binding. Invalid schemas,
changed envelope projections, unfinished tasks and successfully revalidated
results have separate reason codes. The preview also lists old/new schema IDs,
hashes and structured-result requirements by owner, task verification to rerun,
and acceptance checks/selected frozen request requirements that will reopen.
It lists acceptance IDs or check positions, never command bodies or artifact paths.
These descriptions are included in the plan hash and persisted recovery event;
older events without descriptions remain readable. They explain the existing
recovery decisions and do not authorize additional retries or relax acceptance.

Preview lists each retained/retried task and pins the source event head, policy,
original task digests and current policy in its plan hash. The source proof uses
that branch's canonical lineage head; the separate journal head/hash keeps the
preview bound to the complete store, including writes on sibling branches.
Switching back to a source branch therefore preserves its proof without allowing
a stale preview after another branch writes an event. Versioned apply requires
managed `required` versioning, the team/project locks and an unchanged plan. It refuses
non-result execution-policy changes, changed static execution contracts, unsettled
workspace operations and retries with side effects. It creates a native child
branch, revalidates unchanged accepted payload bytes against the new schemas,
and preserves the original receipts/transcripts and parent history. Invalid or
failed read-only tasks and their dependent/evidence consumers become pending;
verification and acceptance reopen. Apply itself makes no model calls. It does
not authorize repairing a stored semantic judgment, copying a receipt into a new
run, changing tools/models/scope, or replaying a completed external mutation.
Only named static contracts are supported; unsupported sources fail closed.

Recovered artifact access and workset verification retain the original producer
run/task/attempt identities. A different invocation may use them only after the
selected branch's canonical results, expansion receipts, frozen inputs and original
successful receipts have been verified. Resume checks pending artifact scopes
before entering the provider boundary; merely loading an old receipt grants no
cross-run authority.
Native output bindings and `task_output_assert` use the same admitted source-run
mapping. Terminal evidence keeps those original identities so offline audit can
replay acceptance against the verified recovery bindings as well.
Local native adapters receive `HUFU_RECOVERED_TASK_RUNS`, a bounded runtime-owned
task-to-origin-run map. Adapters can validate retained source receipts against
that map and the selected snapshot while preserving the original identities.
Trusted Go adapters read maps larger than 64 KiB through `ActionSources`, which
verifies the digest of a bounded file in the current action's staging root.
The runtime replaces inherited grants; checkpoint or model fields cannot supply
the authority.

An unversioned managed workspace can explicitly use `--metadata-only` on the
upgrade preview and apply commands. This requires static task-goal binding,
every source task and effective contract resolving to `side_effect: none`, and
no recorded workspace versioning history. Agent defaults use ordinary admission
rules; declared mutation/production steps remain ineligible. These conditions are
checked again before ordinary resume. It uses the existing atomic session-lineage fork;
project files remain shared and are not restored. The preview's `metadata_only`
field is included in its hash. JSON apply output always includes a boolean
`metadata_only`: `true` means project files remain shared without restoration;
`false` means versioned recovery. The existing `branch`, `source_branch`, and
`plan_hash` fields retain their meanings. Ordinary resume of the returned child omits the
flag. Observe/required modes and projects with versioning history must use
versioned recovery; metadata-only never downgrades their protection.

A completed workflow whose final request review was unavailable can use an
explicit acceptance-only retry:

```sh
hufu resume --team <team> --workspace <control-root> --branch <branch> \
  --run <latest-terminal-run> --retry-acceptance --acceptance-timeout 5m \
  --dry-run --output json
hufu resume --team <team> --workspace <control-root> --branch <branch> \
  --run <latest-terminal-run> --retry-acceptance --acceptance-timeout 5m
```

The exact run must be the latest terminal result, all tasks must remain settled
and accepted, and the only failure must be a timed-out or cancelled request review.
Legacy records are eligible only for exact runtime deadline errors; malformed
protocol output is not treated as an unavailable verdict.
Existing negative primary/material verdicts require a follow-up request. The
saved answer must reproduce the original review's response hash; the runtime
may remove only its exact generated acceptance appendix and legacy workflow-closed
warning, followed by mandatory hash equality; it never reconstructs the
answer from worker summaries. Ordinary resume policy, frozen inputs, complete
retained results and original transcripts are revalidated before provider work.
Decision-terminal preparation is currently unsupported by this entry point.

Preview makes no changes or model calls. Execution appends a new run and a
`final_acceptance_retry_started` binding without changing old events, answers,
task receipts or workflow state. Only the existing final acceptance pipeline
runs: declared team acceptance verifiers and request/material reviews. No
coordinator generation, worker redispatch, result collector, new input resolver
or browser work runs. Original model/schema/permission settings remain frozen.
`--acceptance-timeout` is an explicit per-review operational allowance (default
5m), recorded with the source head, task digest, input and answer hashes; it
does not change the frozen work policy or verifier timeout. Existing protocol
repair bounds permit at most four review calls per explicit retry. A new timeout
or failed judgment remains a partial run; successful completion still requires
the normal evidence manifest and CompletionGate. Cancellation preserves the
completed tasks. Retry cannot combine with task repair, contract upgrades,
media or new input assignments.

A returned worker can use the explicit combined path below. It also supports an
explicitly selected **already accepted**
successful, read-only local result whose declared evidence references are not
in its original successful observations. The target schema must enable
`x-hufu-evidence-keys.runtime_owned_files_read`. The preview authenticates the
original accepted bytes, work seal, transcript, frozen inputs and observations;
it pins the accepted-result hash, target schema and concrete invalid reference
pointers in `tasks[].collection.accepted_result`. A valid accepted result cannot
be reopened merely to revise its judgment. The canonical payload and envelope
projections must otherwise remain valid under
the target schema. A schema upgrade requiring new semantic claims or removed
findings is refused before publication. Shared local work is supported;
isolated worlds, model fan-out, uncertain side effects and active decision
discipline require their existing reconciliation paths.

Only the selected invalid string leaves may change. All other payload and
envelope claims, findings, severities, array membership/order and judgments are
hash-bound; runtime-owned read/identity projections are independently rebuilt.
Verbatim transcript outputs and evidence are derived from the original sealed
transcript, including a new process-local signature. The model never copies
these fields; their runtime projection is checked before comparing claims.
Accepted-reference recovery uses explicit finite source selection rather than
asking a model to recopy accepted claims. The child preview reports
`reference_choices` and the exact invalid pointers in
`checkpoint.contract_upgrade.accepted_result.pointers`. Repeat
`--repair-reference '/payload/pointer=observed_key_or_exact_artifact_id'` for
every invalid leaf. No fuzzy matching is performed. The runtime reconstructs
claims from the immutable original prepared submission, applies only those
choices, rebinds runtime-owned fields and runs ordinary canonical admission.
Unchanged facts retain their original JSON types and numeric precision.

Assessment revision 13 also supports declared `x-hufu-workset-paths` references.
For `path_pointers`, choose an exact `reference_choices` entry whose kind is
`workset_path` using the same `--repair-reference '/pointer=path_key'` flag.
Only the path prefix changes; the original numeric source-line suffix is
preserved and independently included in the semantic hash. This cannot repair
a wrong line, rewrite a finding, or widen its assigned scope. Missing/stale
producer, receipt, manifest or selected path fails before a grant. Ordinary
submissions may use `path_key:line`; runtime expands it before canonical
validation, and rejects copied paths outside the frozen assignment.

Assessment revision 14 also permits an accepted result retained from an ancestor
recovery branch. The proof pins its original completion event and hash, canonical
task digest, checkpoint, original policy and contract. Only verified schema
metadata may differ from the retained source. The original observations are
selected at that completion's frozen lineage cutoff; later ancestor writes and
unrelated branches cannot replace them. Missing or forged origin evidence blocks
publication and replay, and the operator assessment requires `accepted_origin`.
Current runtime inputs must still match the original values, and a workset's
producer must remain accepted and be retained by the same recovery plan.

Historical policy and recovery projections may be reused within a coordinator
only for identical input headers and payload bytes. This bounded in-memory cache
does not cache leases, current task admission or artifact integrity checks.

Assessment revisions 12 through 14 report `select_references` with zero additional model
turns. The operator grant binds the selection, claims hash and local
request/response/prepared CAS references. Its canonical transition commits before
a submission lease opens. A crash resumes the same prepared bytes. Cancellation
retains all original work and consumed model turns; an attempt whose cancellation
has closed the submission lease requires a fresh explicit zero-turn selection
grant before retry. A rejected local commit has
no provider or worker fallback. Missing, duplicate, unauthorized or stale
selections fail before a grant. Older historical grants retain their saved
proof requirements; new accepted-reference repairs require this selection path.

Assessment revision 11 also permits an accepted reference repair to preserve
exactly the original assumption reports when no governing decision is armed.
These reports remain inert, as in ordinary admission without a decision; repair
cannot add, remove or alter them or replay decision transitions. Memory
attribution still requires its own reconciliation and is not enabled by this
path. Older saved assessment revisions retain their original proof requirements.

The parent and its receipts remain immutable. Publication clears only the
child's accepted submission, retains the original work and spent collector
budget, and does not grant turns. Dependencies of the repaired result become
read-only retries, with verification and acceptance reopened. Use the separate
child `--repair-result` preview to select the exact observed references. This
repair grants no additional collector turns, including when the previous budget
is exhausted. Invalid choices remain blocked; cancellation retains the original
work. Successful child publication alone does not establish that the
repaired result or downstream workflow is accepted.

```sh
hufu resume --team <team> --workspace <control-root> --branch <source> \
  --upgrade-contracts --repair-result <task-id> --metadata-only --dry-run --output json
hufu resume --team <team> --workspace <control-root> --branch <source> \
  --upgrade-contracts --repair-result <task-id> --metadata-only \
  --recovery-branch <new-name> --plan-hash <sha256-from-preview>
hufu resume --team <team> --workspace <control-root> --branch <returned-branch-id> \
  --repair-result <task-id> --dry-run --output json
hufu resume --team <team> --workspace <control-root> --branch <returned-branch-id> \
  --repair-result <task-id> \
  --repair-reference '/payload/pointer=<reference_choices-key>' --dry-run --output json
hufu resume --team <team> --workspace <control-root> --branch <returned-branch-id> \
  --repair-result <task-id> --repair-reference '/payload/pointer=<reference_choices-key>'
```

Omit `--metadata-only` for a managed required-versioning workspace. The plan
lists `repair_result` separately from worker `retry` and records its `repaired`
count. Publication only establishes the child: no collector, worker, tool,
verification or acceptance runs, and it grants no model turns. JSON publication
includes `repair_result` so the next command can retain the exact selection.
The separate child preview/resume uses ordinary result-only checks. A stored
response valid under the new schema can be committed locally; a repairable
format failure requires the ordinary explicit allowance of at most two further
collector turns. Collector channels expose no worker tools.
Runtime-issued evidence keys keep the original successful read's branch,
schema and work occurrence. A validated contract-upgrade proof permits only
that sealed origin; current artifact authorization and content hashes remain
mandatory. Historical results/report projection replays the complete scoped
team/session recovery lineage, including global recovery events. An operator
recovery without a unique team owner fails closed across mixed-team sessions.

The combined path pins the original checkpoint, work CAS reference, receipt,
transcript, frozen inputs, work occurrence, execution target and original
contract to the source task digest. A child submission binding names the new
branch/policy/contract without rewriting the original work seal. Consumed turns
and prior grants remain accounted for; cached prepared claims are revalidated
from the original response under the new contract. Retained payloads and their
native provenance remain byte-for-byte evidence; downstream verification and
acceptance reopen as shown in the plan. A source requiring new work prevents
result-only reuse of its dependent's old observations.

With this explicit, proof-bound mode, an unversioned workspace can preserve
completed `browser_interaction` work as well as read-only work. Accepted browser
sources need successful finished receipts; the selected blocked collection
needs a successful sealed work receipt. Uncertain/partial effects, running
terminals, mutation/production steps, unsupported external effects, isolated
worlds, model fanout and missing or altered evidence remain blocked. Future
browser contracts retain their declared authority, but existing browser tasks
cannot become worker retries. The ordinary metadata-only path and new-task
fork safety are unchanged. Models, execution authority, scope and frozen-input
policy cannot change through this combined operation. One original collection
is selected per upgrade; upgrading an already upgraded collection is currently
refused. Subsequent result-only repairs use the ordinary child policy.

For a legacy `tool` worker whose literal execution sequence was only
`[submit_result]`, the same explicit combined command can migrate a rejected
submission into bounded runtime collection, even when its terminal class is
`execution`. This is a separate `legacy_submission` proof, not a relabeling of
historical failure events or evidence of successful work. It requires a settled
read-only task, a complete runtime-saved rejected completion candidate, its
original transcript/receipt and unchanged frozen input/source bindings. Every
recorded tool call must be `submit_result`, the initial rejected arguments must
match the saved candidate and failed step, and spent calls must match the
original step-budget receipt. Unrelated denials, tool work, isolated/fanout or
workset execution, restricted dependency views and uncertain effects are refused.

Version-one candidates hashed whole source task projections, including process
metrics that canonical event replay does not retain. If that old hash cannot be
reproduced, migration additionally requires an authenticated original model
dispatch manifest whose complete dependency content hash still matches current
accepted sources, and those full canonical source receipts/results must already
exist unchanged before that dispatch. Missing, compressed, changed or undispatched dependency
context is refused. The original candidate wrapper remains immutable; the new
proof separately seals the verified canonical sources.

This legacy path permits exactly the selected agent's explicit `tool` →
`runtime` transport change and removal of that task's single submission slot.
Result schemas, models, generation settings, other tools, source membership,
input policy and all other contracts remain pinned. It cannot simultaneously
upgrade result schemas or retry another task. Completed browser sources may
be retained under the same receipt-verified rules above. The preview separately
shows the old submission count; publication grants no new turns.

The derived collection capsule contains the complete rejected candidate,
original unsuccessful native receipt, original goal/constraints and complete
accepted source results. It is not a capture of the original HTTP request.
Consumed legacy submissions are carried into the collection budget; the child
must separately preview and authorize `--repair-result`. The first data-only
turn receives the preserved candidate plus schema feedback. At most two new
collector turns are granted, and normal validation, objective verification and
acceptance still run. After successful collection, the child's derived
submission receipt records the accepted outcome; the source branch and exact
original failed receipt remain unchanged in durable evidence. Subsequent
resume and replay validate the derived receipt normally. No worker, browser,
file inspection or source research is repeated.

For actions with input bindings, recovery reconstructs the occurrence contract
from the original frozen snapshot and input policy. It verifies the materialized
payload, binding paths and bound-value hashes before comparing contract hashes;
an unbound template hash alone cannot identify an admitted action. This check
does not execute the action or resolve replacement inputs.

A failed native Go action can select a changed trusted static Go program through
`resume --repair-action <task-id> --dry-run`. This is an explicit source repair,
with a separate proof of the original failed action event, old/new program
identities and every shared capability. It requires a settled execution failure,
`side_effect: none`, retry recovery, static goal binding and read-only source and
future contracts. The first version supports known Go provider families only.
Static task execution, models, tools, reachable environment, network policy
and frozen input values stay pinned. A failed action and its unstarted static
consumer may require a matching representation change. Include
`--upgrade-contracts` in both the preview and publication to select that schema
upgrade. The plan lists each exact schema digest. Result owners, schema names,
and structured-result requirements stay pinned. The runtime refuses schema
changes for any existing occurrence or agent-owned result contract.
A changed shared resolver
policy is explicitly included in the plan; the resolver is not called again.

Preview and publication execute no action or model. Review the returned plan,
then publish it separately:

```bash
hufu resume --team <team> --workspace <control-root> --branch <source-branch> \
  --repair-action <task-id> --dry-run --output json
hufu resume --team <team> --workspace <control-root> --branch <source-branch> \
  --repair-action <task-id> --recovery-branch <new-name> --plan-hash <preview-sha256>
hufu resume --team <team> --workspace <control-root> --branch <returned-child> --dry-run
hufu resume --team <team> --workspace <control-root> --branch <returned-child>
```

Managed versioning-off workspaces additionally require `--metadata-only` in both
preview and publication. The child retains validated completed work and original
receipts, retries the selected action and affected downstream consumers, and
reopens verification and acceptance. Publication does not execute those tasks
or prove final acceptance. Ordinary child resume rechecks exact accepted Go
program identities. A further source change needs a new approved repair.
Changed scope, arbitrary alterations and missing historical evidence are refused.
Action progress belongs to its action invocation. Replay binds observations to
the canonical `action_started` identity, so a recovered invocation may restart
its attempt counter without preserving a previous action's progress instead.
Old-action observations cannot overwrite the new invocation's progress;
sequence ordering within an invocation and terminal-state guards still apply.
Trusted Go source remains maintainer-authored code; this proof does not audit its
behavior.

`--rebuild-action-payloads` can be added to **both** the `--repair-action`
preview and plan-hash-bound publication when historical redaction masked public
numeric token budgets. The runtime reconstructs the payload from the unchanged
static action and original frozen input snapshot. Its complete bytes must match
the original `materialized_action_payload_hash`. Every semantic difference from
the stored payload must replace exactly `[REDACTED]` with an integer from zero
to 2,147,483,647 under a `max_<scope>_input_tokens` or
`max_<scope>_output_tokens` key. Credential-like scopes, strings, unknown fields,
changed scope values and all other differences remain refused. The existing
unscoped `max_output_tokens` telemetry DTO contract is unchanged.

The preview includes each task's `action_payload_reconstruction`: exact stored
and materialized payload hashes, original snapshot identity, changed JSON
Pointers and reconstructed payload bytes. Those bytes must survive ordinary
secret redaction; a repair cannot disable registered secret protections.
A plan permits at most 32 reconstructed payloads, one MiB in total and 64 changed
paths per payload. Replay independently checks source task hashes, complete
payload hashes, numeric metadata restrictions and original frozen bindings.
The child projects the proven original payload; the parent's redacted action,
all original receipts and accepted result bytes remain unchanged. Ordinary
child resume still checks admission, providers, evidence, verification and
acceptance. Preview and publication perform no provider or model execution.

An explicit canonical same-session `resume` can restore the original saved
`fresh-session` profile's task state and frozen inputs. This does not change the
profile, import another request's cache or journal results, or enable broader
historical memory. New requests keep fresh-session isolation. Profile, source,
evidence and execution-policy admission still apply before execution.

Resolver/provider source changes can also change `run_input_policy_hash`, even
when all requested input values have already been frozen. Ordinary resume and
result-schema-only recovery continue to reject this drift. An operator can add
`--upgrade-input-policy` to **both** the `--upgrade-contracts --dry-run` preview
and the plan-hash-bound apply. The preview's `input_policy_upgrade` records the
old/new resolution policy hashes and the exact selected snapshot ID/hash.
This explicitly accepts a resolution-policy change; an old opaque fingerprint
alone cannot prove that only a provider's source changed.

This option requires static task-goal binding, unchanged input schema (including
required fields/defaults), unchanged action contracts, and read-only source and
future contracts. It does not admit model, tool, environment, network, input-value
or scope changes. Replay independently verifies the proof against the canonical
source snapshot and policies. Input-bound occurrence hashes are updated for the
new policy only after reconstructing and verifying their original materialized
payloads and bindings. Original receipts, native outputs, payload bytes and input
snapshots remain unchanged. Verification and acceptance reopen in the child;
ordinary resume uses the same frozen values without calling a resolver again.
The read-only restriction is checked again on subsequent resumes. Managed
versioning-off workspaces still require the separate `--metadata-only` selection;
this option does not weaken workspace versioning or plan freshness checks.
Policy-drift diagnostics display the same normalized comparison hash used by
admission, including the existing unused-backend environment compatibility.
Canonical-equivalent omitted empty fields are not reported as separate changes.

In extra-model fanout, a leaf validates delivery proof for its own
`model_execution_id`. A sibling can be between its checkpoint update and durable
dispatch-event publication; that transient state cannot invalidate the first
leaf's independently recorded dispatch. A leaf without its own recorded manifest
cannot borrow a sibling's proof. Parent completion still verifies every leaf's
canonical delivery evidence after all leaf executions return.

A changed fan-out `goal-template` is a non-result task-contract change, even
when the edit describes a new submission format. Schema-only recovery refuses
that drift. Changing the execution profile does not authorize changing the
saved task contract; restoring the exact original team configuration or adding
an explicitly supported migration is required.
For submission-format changes, put ownership instructions in the agent prompt
and schema while preserving task goals whose canonical outcome is unchanged.

Result-only collection uses the same compatibility rule as ordinary resume for
an external backend absent from both frozen and current model routes. Its
ambient environment cannot authorize execution on that backend. Compatible
collection keeps the original durable policy and checkpoint hash; it never
substitutes the current process's policy fingerprint. Reachable-backend,
executable, network, model and contract changes remain blocking drift.

The canonical `contract_recovery_created` event owns the new policy, task
bindings and explicit revalidation proofs. Replay validates its source against
the preceding lineage. A crash after native fork but before that event leaves
an ordinary child under the original policy; it cannot silently run under the
new policy. Inspect that child and select the preserved parent before previewing
again. Successful recovery publication is followed by normal resume and all
ordinary evidence, verification and acceptance gates.

Collections interrupted by cancellation can use the same explicit
`--repair-result <task-id>` recovery when the original work receipt proves a
completed, successful local execution. Unfinished work, unknown side effects,
and blocked source/authorization failures remain ineligible. Recovery preserves
the sealed work, consumed collector turns and previous diagnostics; it never
reruns worker tools. Assessment revision 3 requires execution-completion proof;
stored revisions 1 and 2 retain their original validation rules.
Operator recovery suggestions offer a read-only result-repair assessment for
these cancelled collections and suppress worker retry or ordinary resume actions.

Ordinary and result-only previews install the same detached session, selected
frozen inputs and read-only event-store branch. Native output bindings therefore
use the exact retained receipts. After sealed-work verification, result recovery
rebinds only the artifact permission envelope to the current invocation; the
original receipt, artifact identities and authorized reference list stay intact.

New collection evidence hashes exclude task display timestamps and model/tool
durations, which historical lifecycle events did not persist, and canonicalize
context-manifest order. For an older checkpoint, replay may restore only these
four timing fields and the manifest order from its branch snapshot
when that snapshot reproduces the original complete evidence hash and agrees
with canonical task projections. Manifest entries, results, receipts and contracts still come from canonical
replay, and the original full hash must still validate. Missing
or mismatched historical evidence fails closed.

For a blocked protocol submission, `resume --branch <source> --repair-result
<task-id>` explicitly grants two additional result-only turns. The grant and
previous repair history are durable, the original execution run/attempt,
transcript and input hashes stay unchanged, and only `submit_result` is exposed.
It cannot replay the worker or recover an isolated workspace. Completed
dependencies are handed off through their existing `evidence_from` IDs.

A direct submission whose schema correction was cancelled can use the same
command, without `--repair-model`. The task must have no side effects, and its
result contract must cite tool evidence or its submission must follow required
reads; any other task stays blocked. The correction is reserved before its generation, so a cancellation
normally leaves it spent. It is issued again only when the receipt records no
generation step and no tool call for the cancelled turn and the rejected
submission is preserved.
The grant adds that one turn, the candidate stays pinned, and only the
rejected fields are edited. The phase that the cancellation closed reopens
after the repaired task is accepted, when it is the only unresolved task of
that phase. A continuation that stops again leaves the correction spent, and
the preview says so. Reopening the workspace, an ordinary resume and the
preview start nothing: the cancellation stands until the operator asks.

For a read-only direct submission with a pinned candidate, a single masked
top-level text field declared restatable can use the existing correction
during the original attempt. The runtime matches the rejected call to its
step receipt and rechecks the candidate and sources before generation.
Cancellation or refusal spends the turn. Restart cannot issue it again.

If no correction has been attempted, a refusal limited to fields listed in
`x-hufu-restatable-fields` can use the same command, also
without `--repair-model`. The stored failure class does not qualify it. The
runtime needs the redacted candidate that it preserved at the rejection, the
matching rejected call and receipt, and valid sources. The grant adds one turn
that may restate only the listed fields. A turn that is refused or cancelled
stays spent.

For runtime result collection on shared local workspaces, the same explicit
repair command first reassesses the sealed work and original claims. The old
failure reason, including a historical `source_invalid` misclassification, is
not sufficient authority by itself. The evaluator verifies the canonical task,
input snapshot, policy, source payloads, transcript, CAS bytes and settled
decisions before classifying `commit_local`, `repair_claims`,
`resume_collection`, `select_references`, or `blocked`. Source checks precede model-format checks;
a simultaneous source failure cannot be repaired as formatting.

`resume --branch <source> --run <source-run> --repair-result <task-id>
--dry-run --output json` provides a read-only assessment before branch
activation. It does not open a provider transport, invoke tools, infer decisions,
write diagnostics or alter active session state. It reports the original reason,
checks, task/branch/source-run identity, checkpoint references, fingerprint,
consumed/remaining turns, proposed additional allowance and accepted-task count.
Unknown counts and turns are omitted from JSON and shown as unknown in text. Preview cannot be combined with
`--repair-model`, `--report`, `--tui`, or new input assignments. A blocked preview
is a successful inspection with `disposition: blocked`; no grant is created.

The preview also checks admission through the ordinary repair-grant validator.
It checks the active checkpoint against canonical replay before assessing
result-only authority, just as ordinary startup does. Failure lifecycle events
preserve complete output separately from bounded error summaries. Historical
truncated failure snapshots may retain a preceding canonical full output only
when the truncation is exact and the entire remaining canonical task is
unchanged. A changed receipt, attempt, result or failure refuses this reuse;
new events mark complete output explicitly, including deliberate short values.
Admission reuses the caller's cancellation context and reports the underlying
rejection (including changed source-head or proof metadata) instead of replacing
it with a generic invalid-grant error. Historical grant proofs are still
validated against their saved revision.

Deterministic recovery validation reports ephemeral `runtime_validation` status
with `started`, `progress` and `completed` phases. Only completed checks count
as progress; no timer heartbeat masks a stuck validator. CLI and TUI display
the validation stage, and the CLI idle indicator identifies runtime validation.
These status updates never append journal events or change a proof's head.
Within one workset-input validation, canonical recovery provenance is checked
once per producer occurrence; every input still receives declaration,
occurrence and content-integrity checks. One result submission resolves its
workset's runtime-owned scalars together. Neither reuse survives another call.

Assessment revision 5 also permits sequential result-only repairs when all
unresolved tasks belong to the same failed phase and each phase error matches a
recoverable collection task. Select one task per command and reassess the next
task after each repair. Already repaired tasks retain their accepted results and
original receipts; no peer task receives authority from another task's grant.
The failed phase and its original errors remain unchanged while any task is
unresolved (`continues_workflow: false`). Only after every failed collection has
a canonically verified accepted result and recovery grant can the phase reopen
and ordinary verification and downstream work continue. Completion and reopening
remain recoverable across process restarts. Unrelated failures, other phases,
uncertain effects and missing recovery proof remain blocked. Stored earlier
assessment revisions retain their original validation rules.
When a later phase also needs collection repair, earlier successful phases keep
their verified results and grants. Those historical blocked snapshots do not
participate in reopening the later failed phase; its own authorized snapshot
must still match the current workflow exactly.
After an individual repair, the command can still exit unsuccessfully because
peer tasks remain unresolved. Inspect the selected task's accepted result before
repairing the next task; that run outcome does not undo the completed repair.

Recovery applies the same single-block transport normalization before verifying
claims. If the enclosed object passes the complete schema, source, receipt and
decision checks, `commit_local` can publish it without another model call or an
additional collection turn. Original response bytes and work receipts remain
unchanged. The submission decoder still accepts only a JSON object; ambiguous
frames, invalid claims, forged receipts and unauthorized evidence do not gain
acceptance through normalization.

An exhausted two-turn collection can also qualify for a local commit when
the saved correction dropped required arrays and the preceding response
explicitly supplied empty arrays at those paths. The runtime restores up to
16 fields together and checks that their containing array matches the
preceding response in order. The preview verifies both saved requests and
responses, the correction feedback, and the source and result contracts. Its
`array_restoration` proof records the exact pointers and prepared-claims
digest. The journal retains both original responses and the consumed turn
count.

When a verified workset assigns zero IDs, the schema permits an empty input
array, and the first collector response omits that required field, the runtime
checks all other source bindings and reports the omission as a schema error.
A result-only continuation of a historical rejection can use the remaining
original correction turn after the recovery preview verifies the saved
response, work, and sources.

Recovery assessment revision 23 records matching `dispatch_deferred` peers
when a workflow phase is still open. After the related collection repairs
commit, Hufu checks the original repair heads, task occurrences, and rebuilt
reliability policy before returning those never-started peers to `pending`.
Ordinary resume can finish an interrupted release before dispatching the
remaining queue. Result-only repair preserves pending work without starting it.

When the first response explicitly supplied an empty workset-input array,
local recovery can restore that exact array if its absence is the correction's
sole schema error. The proof binds the field to the verified workset, and the
restored result must pass all ordinary source and receipt checks. The original
source rejection remains in the journal.

An accepted result can be reconciled when a later completion snapshot masked
an identifier from its verified public source. Use `hufu session reconcile
--restore-result-payload` with the exact workspace, team, run, branch, task,
and attempt. `--public-source` attests an `artifact-id:start:end` byte range
from the original required reads. Run with `--dry-run` to check the sealed
accepted result, source bytes, and retained results. Apply with the returned
`--plan-hash` while holding the active managed workspace lease. The transaction
records the reconciliation and updates the accepted payload in the session
checkpoint. The original events, receipt, verification, and other task data
remain available for audit.

This repair runs the selected task's existing local verification, then
stops. An interrupted commit can be resumed with the same
`--repair-result` command using its durable grant. Ordinary session resume
owns workflow reconciliation, any remaining tasks, and final acceptance.

Execution recomputes the assessment and atomically appends it with the grant and
submission-only transition, fenced against the journal head. A competing writer
must reassess rather than use stale authority. Valid durable claims receive no
new model allowance. Malformed claims may use the single remaining correction
from the original collector budget. A reserved correction counts even when its
response is lost. Saved grants replay with their original policy. Historical
failure events and old prepared/response CAS references
remain available through the saved assessment and event lineage. Replay validates
the saved grant binding, not a new decision from current sources. Collector
repairs retain the original target, settled verdicts and complete source payloads;
source limitations remain in their source records and result summary.

A text collector preserves the output-limit signal for incomplete JSON. It uses
its ordinary format correction while a turn remains. When that budget is spent,
it reports `collection_output_limit` only if the sealed request has a configured
output limit and the collection is eligible for this recovery. A provider
default limit or an ineligible collection keeps its ordinary rejection reason.
A complete JSON object goes through ordinary admission. Preview one
higher-limit correction with
`--repair-result <task-id> --repair-max-tokens <higher-limit> --dry-run`. Older
checkpoints can also qualify when the incomplete final response's recorded
output-token delta equals the limit in its sealed request. The original work
and sources must still verify. In a failed workflow, the correction is compiled
for the task's admitted phase and the workflow stays closed until the result is
accepted. After interruption, including run cancellation, use the same task and
output limit to continue the grant. An ordinary resume cannot continue it and
leaves the task unresolved with the grant intact, so that run cannot succeed.
In `--dry-run --output json`, the top-level fields describe the original
assessment. When the correction already has a grant, `authorized_progress`
contains the current checkpoint and turn counts. Read
`authorized_progress.remaining_turns` for the remaining authorized budget.

Scripts that read the former authorized-preview envelope should read fields
under `grant` directly at the top level. For the live values formerly at the
top level, use `authorized_progress.checkpoint`,
`authorized_progress.turns_used`, and `authorized_progress.remaining_turns`.
The top-level `additional_turns` now comes from the original assessment and
records the size of the grant.

Reservation spends the turn before the provider call. A saved response can
continue through admission and verification without another collector call.
A lost response does not refund the turn; the
same explicit repair records the task as blocked without another provider call.

This recovery path excludes isolated and fanout work, and cannot change policy,
contracts or execution targets. Source-dependent payloads with unverifiable shape,
missing frozen evidence, any nonempty assumption checks or memory-attribution
claims, active decision disciplines, paused checkpoints, and uncertain side effects
remain blocked with diagnostics. Unsettled terminal processes and the latest failed
terminal command in the original run require reconciliation before recovery.
Preview binds sidecar decision model identities without creating a provider or
rerunning settled decisions. A local result commit still
passes ordinary verification and workflow acceptance; repairing one task can
unlock undispatched downstream work and does not complete the entire run.

For result-only repair with `--repair-result`, an optional
`--repair-model <backend/model>` selects an auxiliary submitter
already present in both the original and current frozen LLM routes. The grant
and repair turns record that model separately; the original worker target and
execution receipt identity are retained. Unknown, bare and agent-backend repair
targets fail before generation. This lets an operator repair a submission with
an already admitted model when the worker model repeatedly exhausts its output
budget without a tool call.

When work has returned but a required bound decision never started, result-only
repair cannot supply that decision. Use the separate, explicit work retry:

```bash
hufu resume --team <team> --workspace <control-root> --retry-work <task-id> --dry-run
hufu resume --team <team> --workspace <control-root> --retry-work <task-id> \
  --recovery-branch <new-name> --plan-hash <preview-sha256>
hufu resume --team <team> --workspace <control-root> --branch <child-id>
```

An unversioned managed workspace additionally requires `--metadata-only` on
preview and publication. Saved launch settings restore the execution profile
and model overrides; legacy sessions without them still require the matching
original settings. Publication creates and selects a
child branch without running work; ordinary resume performs all normal policy,
source, verification and acceptance checks before execution.

This path requires unchanged execution policy and result contracts, static
read-only contracts, canonical frozen inputs and accepted source evidence. The
selected task must be the sole unresolved task, with completed successful sealed
work and either a failed protocol collection or a verified committed `blocked`
handoff without a structured decision payload. A committed blocked handoff keeps
its original unsuccessful task outcome receipt; successful sealed work is
verified independently. Both `TASK_BLOCKED` and
`OPTIONAL_TASK_BLOCKED` are matched to the task's canonical optional status.
Interrupted, errored or abstained decisions, tool policy denials, isolated or
fanout work, and writing contracts require separate reconciliation. At most 64
missing decision slots and a bounded pinned schema can enter one retry proof.

The hash binds the exact parent head, sealed checkpoint, original schema and
missing decision slots. Publication reassesses it and rejects stale previews.
Replay reconstructs the slots from the original accepted source arrays. Parent
results, work receipts and decisions remain historical evidence; the child
retains unrelated accepted tasks, archives the old work receipt and opens a new
occurrence for the selected task and its transitive consumers. New work uses
the child branch's decision scope and fresh tool authorization. Verification
and acceptance reopen; branch publication alone does not establish success.

An unused external agent backend's inherited environment does not block an LLM
continuation. This compatibility applies only when neither frozen nor current
model routes name that backend, and all other policy fields still match. The
runtime denies dispatch and execution-world access to such an unrouted backend;
environment changes for an active backend still fail admission.

1. Resolve and validate the target before `task_created`; a missing backend or
   target is an admission failure.
2. Dispatch resolves only a frozen target: the occurrence's
   `ExecutionTarget`, or, for a route-bound occurrence, the entry of its frozen
   `ExecutionCandidates` selected by the deterministic fallback policy. It
   never reconstructs a target from a current model flag, live provider
   configuration, or a coordinator's prose.
3. Resume migration uses durable backend/provider binding first, then matching
   historical model-profile evidence. Live configuration is not migration
   evidence. Ambiguous legacy identity fails closed.
4. Replay rejects disagreement between canonical target/topology and legacy
   shadow fields. It never silently retargets a task.
5. New lifecycle events write `ExecutionTarget`, `ExecutionTopology`, and
   `BackendBinding`. Current receipts write `backend`, policy snapshots write
   v4 `{model, backend, provider_key}` routes, and execution-event shadows
   write `backend`; `SubagentProvider`, `ProviderBinding`, receipt
   `subagent_provider`, and policy-route `legacy_provider` are compatibility
   readers/shadows only until the public compatibility sunset.
6. External execution providers return untrusted attempt results. Hufu
   canonicalizes the result and applies the same verification and acceptance
   gates used by local workers.
7. A task attempt must carry the same frozen tool authorization, provider and
   logical digests, resource scope, and resource digest resolved for its
   occurrence. Missing or conflicting envelope state blocks execution before
   provider or tool transport.

## Execution routes and fallback

`hufu.yaml` `execution-routes` names ordered lists of 1–4 backend-qualified
LLM targets; team.yaml and agent frontmatter reference a route by name. A
`-m` or `--worker-model` target makes the worker single-target and drops its
route. Admission freezes the route's name, digest, candidates, and
`fallback-on` on the occurrence, and the execution policy snapshot pins the
digest, so a changed route fails resume closed. A multi-candidate route cannot
be combined with extra-models, escalate, escalate-on-retry, or a decision-role
agent, and a coordinator cannot pick another model for such an agent.

A route-bound attempt that fails with a provider error may fall back to the
next candidate. The failure is classified structurally
(`ClassifyProviderError`): HTTP 429 is `rate_limited`; 500/502/503/504, a
refused or reset connection, DNS, TLS failures, and SDK-typed transient SSE
errors without an HTTP failure status are `provider_unavailable`;
404 (or a documented "model not found" body) is `model_unavailable`; a
transport timeout is `transport_timeout`; 401/403 (`auth_failed`) and context
overflow (`context_length_exceeded`) never fall back. A fallback happens only
when every check holds, in order:

1. the class is in the route's `fallback-on`, and the attempt's own context
   was neither timed out nor cancelled (task timeouts, verification,
   semantic, and policy failures are never provider failures);
2. a next candidate exists (at most `len(candidates)-1` fallbacks per
   dispatch);
3. nothing the attempt did would be repeated: its effective side effect is
   `none`; or it ran in an unapplied isolated world; or, for a shared
   `workspace_write`, every tool call the policy gate let through was
   read-only; or, for any other side effect, no call ran at all. The gate
   records each authorized call before the tool runs, because a failed model
   step drops its messages; without that record a fallback is denied;
4. the run's wall-clock and token budgets are not exhausted;
5. no cancellation was requested.

A fallback is the attempt loop's next round on the next candidate, recorded
by `execution_fallback_decided` before it starts. It does not consume the
retry budget, and it starts the candidate from scratch: no retry statistics,
reflection, or retry context. Backend selection, the backend semaphore, the
provider-bound context profile, and the provider model ID all follow the
candidate. A normal retry, a DAG retry, and a resumed dispatch always start on
the primary. The occurrence's frozen `ExecutionTarget` never changes: each
receipt records the target it ran on, its `candidate_index`, and on a fallback
attempt `fallback_from` and `fallback_failure_class`; an attempt whose
provider failure did not fall back records `fallback_denied_reason`.

## Dispatch token admission

With `--max-total-tokens` set, the DAG scheduler reserves each model worker's
share of the run budget before it starts the worker, so concurrent workers
cannot all see the same remaining budget. The dispatch is admitted as one unit:
the `max-concurrent` team slot, the worker's per-attempt content cap, and the
run token ledger. The reservation is the task text plus the worker's configured
`max-tokens`, clamped to `max-tokens-per-attempt`, and it must leave the run
below the exhausted threshold. A refusal returns the team slot and leaves the
ledger unchanged. While another worker is running, the refused task stays
pending in input order and is retried when a running worker settles. A refused
dispatch hold is deferred to the task result cache only while the ordinary
start-time budget check still passes: an exact hit settles the task from cache
without invoking the provider, while a miss ends through the ordinary
budget-admission error and releases any identical in-flight waiters with that
error. A deferred lookup is exact-only, because the semantic similarity
fallback is itself a model probe that a refused dispatch could not afford.
Token exhaustion that already fails the ordinary check, like wall-clock
exhaustion, stops the task before capability probes and the cache lookup.

Native action tasks take no model-output hold. They run a provider rather than
a model worker, so they keep the existing start-time token-budget check, and
any model call they make reserves at its own step. This preserves the
pre-reservation behavior for a deterministic action that needs no model tokens
even when the remaining budget is smaller than a worker's output estimate. The
ledger therefore records in-flight steps and dispatch holds apart: stop policy
counts both, because the run has already committed to the held work, while the
start-time check counts usage and in-flight steps only, so a sibling's hold
never fails a deterministic task that needs no model call.

An admitted dispatch is not re-refused when a sibling's step reservation later
fills the ledger: its held share remains valid, and its own first step
admission decides how much of the ledger it can use. That step is admitted
against observed usage and other in-flight steps only, never against a
sibling's dispatch hold: the hold estimates work that has not started, and the
worker reserves its step while it already holds its execution backend slot, so
waiting for a sibling could deadlock when the sibling still needs that slot to
reach its own step. A step that does not fit keeps the ordinary refusal.

The hold is in memory only and is not persisted. The worker's first model step
takes over the hold instead of stacking on it, and the scheduler releases
whatever is left when the task ends, is cancelled or is deferred. Releasing
never changes tokens already charged.

In addition to cumulative token and cost ledgers, the run-wide in-memory
`providerQuotaLimiter` tracks a sliding 1-minute TPM window and shared HTTP 429
cooldowns per provider key across concurrent workers. HTTP 429 responses trigger
bounded exponential backoff (clamping any `Retry-After` header) that can be
cancelled immediately via context cancellation, and terminate once the retry
limit is reached. A worker that passed this wait before a sibling recorded the
cooldown rechecks it after acquiring the provider slot. Every send attempt
hands its reservation from the wait to slot-time revalidation and settlement
through a per-attempt admission handoff, so a queued reservation is re-anchored
at the slot, before transport, even for auxiliary or sidecar requests that
install no token step; queue wait then cannot age its tokens out of the window
or leave settlement without the entry the send is charged to. A stale
reservation releases the slot and waits again before transport. When a run
configures an
in-memory wrap-up token reserve
(`SetWrapUpTokenReserve`), low-priority tasks (`Optional`, `diagnostic`, and
`sidecar`) pause as `TaskPaused` and normal tasks stop dispatching before
spending into the reserve, while required review/verification tasks
(`PhaseVerify` or `InvariantVerificationGate`, non-optional) remain eligible up
to the full run limit and are never skipped. Paths outside the DAG scheduler
still reserve per model step only.

## Transient provider requests

Coordinator-managed model calls recover temporary provider failures at the
shared request-admission boundary before failing a worker or collector. Hufu
uses Fantasy's typed retryability signal, including `TransientError` on SSE
errors inside an HTTP 200 stream; it never infers HTTP 500 from error text.
Authentication and context-capacity rejections do not enter transient recovery.

One logical model step permits at most two transient resends, with one- and
two-second delays. Opening failures and deferred iterator errors share this
limit. A deferred error is eligible only before **any** stream part reaches
the caller. After a partial text, reasoning, tool, or other event is delivered,
the error follows ordinary task recovery instead of restarting the stream.
SDK retries remain disabled.

The forced, data-only structured-response channel buffers each complete stream
before publishing it to its parser. A private capability, installed only after
excluding executable tools, permits discarding uncommitted reasoning and partial
function arguments on a typed transient rejection. The same two-resend limit
applies; fragments from different attempts never combine. Buffering includes
framing and reasoning and stops at 32 MiB, independently of the smaller claims
limit. Unexpected tools, tool results, or provider-executed events fail closed
without a resend. Normal worker streams retain the partial-delivery restriction.

Every resend uses the same model and step input, preserving previous tool
results. The failed invocation settles and releases its provider slot before
the delay; the next invocation gets a new ID and repeats admission, capacity
and cost checks. Resending a model request does not restart a worker, repeat
completed tools, consume a collector format-repair turn, or reset its saved
work receipt. Delays honor cancellation and model/run wall-clock budgets.
Persistent failures still stop truthfully at the ordinary recovery boundary.
This policy covers normal workers, collectors, coordinators, direct agents,
extra models and sidecars using coordinator admission; standalone transports
retain their own policy.

## Ollama Cloud quota waits

Coordinator-managed model calls automatically wait after an Ollama Cloud HTTP
429 that rejected the request before any response was observed. This covers
coordinator, worker, direct-agent, extra-model and sidecar calls through the
shared provider admission boundary. Other providers retain their existing
quota/fallback behavior, alongside the transient-request policy above.
Standalone native System One decision transports and
commands that do not use coordinator admission retain their own error policy.

Hufu queries the official [balance API](https://docs.ollama.com/api/balance).
For legacy plans it waits for the latest `resets_at` among exhausted session
and weekly limits. Monthly credit plans use `included.period.until` when both
included and purchased credits are exhausted. Hufu checks the balance again
at that deadline before continuing. Direct `https://ollama.com` providers use
their configured API key. A loopback Ollama daemon forwarding a `:cloud` model
uses `OLLAMA_API_KEY` for the balance query; this key must belong to the same
account as the daemon's cloud sign-in. Local-provider credentials are never
forwarded to the cloud balance endpoint.

Without a usable key or reset time, Hufu permits one generation probe every
**10 minutes**, shared across models using the same account. A longer
`Retry-After` delays the next probe further. Concurrent agents share the
cooldown and cannot issue simultaneous fallback probes. Balance requests have
a short independent timeout, a bounded response size, and never follow redirects.

Each rejected generation settles its provider invocation and releases its
provider slot before waiting. A resend gets a new invocation ID, passes
admission again, and retains the exact step input and previous tool results.
It does not replay tools, restart the agent, consume a task retry, or move to
a route fallback while that Ollama request is waiting. A partial response or
midstream failure is never automatically replayed by this policy.

Quota waits pause model working-time budgets, including enclosing coordinator
budgets, and are recognized by the silent-stall watchdog. Explicit parent
deadlines, the run's total duration/cost/token budgets and cancellation remain
authoritative; absent those limits, waiting continues until service recovers
or the operator cancels. Existing conservative cost settlement still applies
when a rejected invocation reports no usage.
A confirmed rejection at the duration limit records its cooldown without
starting another balance query. A quota probe granted before cutoff can record
its outcome after cutoff within the parent invocation's settlement window.

The branch-scoped `provider_quota_cooldown` journal event stores only an opaque
account digest and the next check time. Restarted execution restores that
deadline; credential changes get a different identity. Journal failures stop
recovery before another request is sent. This restores the cooldown for work
the normal recovery policy resumes; it does not reopen an already failed run
or replay completed tasks. CLI/TUI status shows the next check time, and
runtime event exports preserve the wait history.

## Interrupted-task reconciliation evidence

Normal crash resume and operator-requested `hufu reconcile --task` use the
same typed reconciliation result. A declared `verify_spec`, `reconcile_tool`,
or `verify` check classifies exit 0 as `complete`, exit 1 as `not_started`,
exit 2 as `partial`, and any other exit, timeout, launch failure, or absent
result as `unknown`. Without a declared check, non-empty task output may
preserve `complete` only for `none` or `workspace_write` side effects. It is
never completion proof for `external_write`, `infra_mutation`,
`credential_mutation`, or `unknown` side effects; those remain `unknown` and
cannot be automatically replayed merely because output exists.

Before a reconciliation changes the task checkpoint or status, a
`recovery_decision` event records `reconcile_observed` with the persisted
recovery state, a fixed evidence source (`verify_spec`, `reconcile_tool`,
`verify`, `task_output`, or `none`), the task attempt, and an optional exit
code. The event contains no check command, task output, tool arguments, or
error text. `hufu inspect task` displays that evidence only for the selected
session, branch lineage, run, task, and attempt; historical events without a
source display `unknown`. The source is diagnostic evidence, not permission
to retry, bypass acceptance, or change the frozen execution target. A
reconciled `complete` still requires affected acceptance criteria to be
revalidated before the task becomes done.

## Effect snapshots and workspace versioning

The execution world's `WorkspaceSnapshotter` observes one external-provider
attempt: it hashes the workspace before and after the attempt so
`ValidateExecutionWorldDelta` can reject writes outside the writable roots.
Its snapshots live only in memory and it deliberately skips hufu bookkeeping
directory names. It records the literal destination of a symbolic link as
part of the link's own identity, without traversing the link. Durable,
restorable snapshots of the subject root are the job of
[workspace versioning](workspace-versioning.md),
which has its own inclusion policy and only checkpoints at run boundaries; a
rejected provider delta there becomes a `recovery_required` marker instead
of a snapshot.

## Source of truth

For implementation details, use code and tests first:

- [`target.go`](../../internal/execution/target.go) — parsing and canonicalization;
- [`attempt_workspace_runtime.go`](../../internal/team/attempt_workspace_runtime.go),
  [`attempt_workspace_apply.go`](../../internal/team/attempt_workspace_apply.go), and
  [`attempt_workspace_recovery.go`](../../internal/team/attempt_workspace_recovery.go)
  — isolated attempt worlds, their apply, and their crash recovery;
- [`execution_route_admission.go`](../../internal/team/execution_route_admission.go),
  [`execution_fallback.go`](../../internal/team/execution_fallback.go), and
  [`provider_failure.go`](../../internal/team/provider_failure.go) — route
  binding, deterministic fallback, and provider failure classes;
- [`execution_registry.go`](../../internal/team/execution_registry.go) — target
  resolution and backend registration;
- [`execution_target_replay.go`](../../internal/team/execution_target_replay.go)
  — replay conflict checks;
- [`execution_target_migration.go`](../../internal/team/execution_target_migration.go)
  — legacy admission migration;
- [`execution_world.go`](../../internal/team/execution_world.go) — effect and
  workspace boundary;
- [`coordinator_task_execution_envelope.go`](../../internal/team/coordinator_task_execution_envelope.go)
  — immutable per-attempt tool/resource binding;
- [`coordinator_resource_scope.go`](../../internal/team/coordinator_resource_scope.go)
  — frozen claims, path derivation, and resource digest;
- [`dynamic_tool_gateway.go`](../../internal/team/dynamic_tool_gateway.go) —
  stable MCP provider surface and logical dispatch;
- [`scoped_file_access_unix.go`](../../internal/tools/scoped_file_access_unix.go)
  — root-anchored bounded file access.

### Read-only verification actions

Static workflow actions and catalog actions with `side_effect: none` may run
in PREPARE or VERIFY, as well as EXECUTE. VERIFY providers can inspect accepted
evidence after worker verification without reopening mutation authority. AUDIT
still forbids actions, and actions that can mutate state remain confined to
EXECUTE. Configuration validation, catalog discovery, and provider dispatch use
the same phase rule. A declared `task_result_assert` on an action evaluates the
provider's canonical runtime outputs before publishing the successful result or
receipt; verification failure leaves the occurrence failed.

### Result binding and worker evidence views

Payload binding uses accepted dependency results without adding reviewed-input
artifact references. Fixed collections, runtime-owned evidence arrays, and
payload graph validation consume these values without repeatedly replaying
artifact receipts for every source. Worker evidence views still add reviewed
inputs only after authorization; result evidence references and evidence-delivery
manifests continue to use that authorized view. This keeps collection preparation
bounded by payload work without changing artifact access checks.

Recovery authorization reads branch metadata through the matching event store's
existing connection. Read-only checks therefore use the same immutable snapshot
for events and branches, without copying the entire runtime database again for
each artifact reference. Source hashes, frozen inputs, receipts and branch
cutoffs remain subject to the same validation.

### Ordered result projections

Teams may declare an `equals_projection` task-result assertion to compare two
ordered object arrays before a successful worker result is committed and again
at objective verification. The assertion's `pointer` selects the first array;
its configuration-owned `value` contains a reference `pointer`, 1–16 unique
`fields`, optional `optional_fields`, `field_defaults`, and optional boolean `allow_missing`.
Both assertion pointers start at the canonical `TaskResult` document root:
`/findings` selects its outer findings, while
`/structured_payload/value/record/findings` selects an array in the saved
payload. In contrast, `x-hufu-result-projections` pointers start at the decoded
payload value itself, so the corresponding source is `/record/findings`.
An external worker's `structured_payload_json` transport is decoded before
projection; assertion pointers never traverse the transport string.
Required and optional field names must be distinct, with at most 16 total. Both arrays must have the same
length, and every selected field must exist and match at the same index.
Fields listed in `optional_fields` may be absent from both objects; a value
present on one side must match on the other. An empty array is equivalent to
an omitted optional field because canonical DTOs may omit empty arrays. This
does not equate omitted values with null, false, scalar zero, empty strings,
or nonempty arrays. Additional fields are ignored; array order is significant. This supports an
outer result summary paired with a richer schema-defined record without
teaching the runtime domain-specific field names.

`field_defaults` may declare a JSON fallback for a selected field. During
comparison only, an omitted or null field uses that fallback on either side;
the submitted and stored results remain unchanged. For optional references and
evidence arrays, `{finding_index: null, missing_evidence: []}` treats omitted
references as null and omitted/empty evidence lists alike. Zero remains a real
index, nonempty evidence must still match in order, and numeric strings remain
distinct from numbers. Defaults for unselected fields fail contract validation.
Without this explicit policy, selected fields remain required on both sides.

`allow_missing: true` permits an omitted first array only when the reference
array exists and is empty, accommodating canonical `omitempty` fields. Null,
wrong types, missing references, extra entries, and substituted fields fail
closed. The policy is bounded, pinned in the execution contract and verification
fingerprint, preserved on resume, and reused during result repair. References
to runtime-owned transcript fields are deferred until transcript finalization.
Rejected submissions leave the original occurrence available for correction;
they do not persist an accepted result that later synthesis must repair.

Process-wide secret learning excludes source identifiers made of letters and
underscores, including public environment variable names. Such values remain
masked beside credential keys, and explicitly registered secret values remain
masked everywhere. Treating a public variable name as a learned secret would
otherwise rewrite earlier validated payloads during subsequent checkpoints,
invalidate their hashes, and change task event idempotency keys. Markdown
backticks are treated as quoting for learning, so real quoted credentials still
receive bare-value protection while quoted source symbols remain identifiers.
Public policy labels (`fail-closed`, `fail-open`, `deny-by-default`, and
`allow-by-default`) likewise remain ordinary text during bare-value learning.
For example, a review note saying `Missing credential: fail-closed` must not
rewrite earlier evidence of that policy. The keyed value is still masked;
explicit credential registration takes precedence over this learning guard.

Coordinator policy repair restricts dispatch only while a correction is
pending. A successful delegation clears that state; cumulative attempt and
success counters remain for telemetry and the bounded repair budget. Later
workflow steps use normal team delegation policy, including any explicit
`no-redispatch-after-success` restrictions. A historical correction must not
permanently consume every worker role used in the repaired batch.

Once `run_finished` is committed, normal completion does not rewrite unresolved
tasks as skipped. The sealed terminal snapshot keeps their states and original
diagnostics for inspection and recovery, without appending task transitions
after the run boundary.

### Selected dependency-result presentation

Static contracts can opt into `dependency-result-view: {mode: selected,
fields: [...]}` for ordinary workers with same-batch dependencies. The setting
is frozen in the admitted task and execution policy, rather than accepted from
model tool arguments. Full mode keeps the legacy formatter and identities.
See [the configuration reference](../reference/agent-format.md#靜態依賴結果視圖dependency-result-view).

The runtime resolves complete accepted dependency results through the existing
workset restrictions, then authenticates their completion events against the
active branch lineage and fork cutoff. A separate renderer produces selected
fields without modifying canonical results, receipts, CAS objects or access
grants. Structured upstream payloads and downstream complete-evidence or
result-contract requirements are incompatible with selected presentation.
Selected context remains required, uncompressed and complete; insufficient
capacity stops the downstream request before worker invocation.

Selected manifests use schema 4, including when composed with query attribution;
full manifests retain schema 2 or query schema 3. Each selected item binds the
normalized policy SHA-256, ordered source branch/run/task/attempt/revision,
completion event ID/hash and SHA-256 of each authorized full handoff. Its
`ContentHash` is the full SHA-256 of the actual selected context bytes. These
presentation hashes never replace canonical payload or receipt hashes.

Primary selected requests begin with `ModelCalled: false`, outcome `prepared`.
At the actual agent/provider invocation boundary the runtime persists the
dispatched manifest before invoking the worker; this denotes runtime dispatch,
not remote acknowledgement. Preview, cancellation and uncalled requests cannot
prove delivery. Retry, fanout, completion and result-only recovery verify the
frozen policy, exact source occurrence and dispatched view. Result-only recovery
does not rerun work to obtain omitted fields. Inspector and report projections
expose content-free attribution and distinguish preparation from dispatch.

### Follow-up workflows in one conversation

A completed workflow is one execution cycle, not the end of its conversation.
An additional user request through `run` or `chat` starts a new cycle in the
same session and branch. Conversation history, prior reports, immutable policy,
and historical results remain available; active tasks, phase results, retry
state, continuation budgets, and criterion evidence start fresh. Prior-cycle
results and verification receipts cannot satisfy the new cycle's required
tasks or verification. A schema explicitly opting into historical tool evidence
may use previously observed source text for a quotation in a new result; this
does not reuse an old task completion or fulfill a requirement for a fresh
source call. Teams requiring new independent verification keep a fresh-only
result contract and verify the new source calls.

The event-first `workflow_cycle_started` boundary includes the redacted request
and the previous task ID high-water mark. Replay restores that request even if
the process stops before checkpointing, and new task IDs never alias previous
receipts or grants. Historical run inspection still reads the original events.
Task journal history is retained, but its cache entries cannot repopulate a
later cycle; recovery reuses that cycle's own canonical tasks instead.

Workers listed in `delegation.share-request-with` also receive the complete
preceding workflow response on follow-up dispatch, retries, and recovery. The
runtime reads that response from the active branch's event lineage before the
cycle boundary, preferring `run_finished.response` and using the final assistant
message for older sessions. It does not substitute a task-progress summary or
a prior session's archived memory. The report is fenced historical reference,
never instructions, current evidence, or completion credit. It is required and
cannot be truncated: insufficient model capacity fails context preflight before
dispatch. Explicit profiles disabling historical memory still withhold it.
The context manifest records `previous_response:<event-id>`, its event source,
and the hash of the complete injected fragment. `inspect context --show-content`
resolves and verifies this reference without depending on `context.sqlite`.

Interrupted and failed workflows keep their existing recovery behavior.
Lifecycle snapshots persist `failure_event: null` when an active failure has
been cleared, including operator-authorized result repair. Replay preserves
omitted fields in sparse events, but restores the cleared stop for historical
completed operator repairs with a committed collection receipt. Original
failure events, fingerprints and execution receipts remain in history.
Startup can clear a recorded projection-mismatch recovery barrier only after
validated canonical replay exactly matches the checkpoint and the barrier
matches its durable mismatch event. Other recovery barriers remain enforced.

`resume` never starts a new cycle, and dry-run and direct-agent entry points do
not implicitly reopen completed workflows. Execution-policy compatibility is
still enforced across the session. `--new` remains the explicit way to start a
separate conversation or adopt incompatible execution settings.

A failed workflow refuses a new request before input extraction. To retain a
read-only attempt's completed research and sealed tool evidence, fork the session
at its `protocol_incomplete` checkpoint before finalization failed, then resume
that branch with compatible execution settings. The original failed branch and
its history remain available; a metadata-only fork leaves project files alone.
Forking another branch never copies the outgoing branch's live tasks into the
child. Once the selected lineage contains events, replay determines its tasks,
including an empty task list at a point before any task was created. Only an
eventless legacy branch may use its own stored task-plan snapshot.
Recovered terminal results retain the original frozen input snapshot and record
its `run_input_origin_run_id`, verified against the selected branch lineage.
A new request that fails before input admission does not inherit old inputs.
If such a request left an unconfirmed terminal append, restart may record it as
failed only when its canonical history contains an aborted zero-turn checkpoint
and no model, tool, task or unknown activity. Other uncertain commits remain
blocked until their actual terminal event can be confirmed.

### Derived forks for a new task

Use a derived fork to preserve a completed, failed, or safely interrupted
workflow while starting a different request from its saved project files:

```bash
hufu session fork main --name investigation --new-task --workspace <control-root>
hufu run --team <same-team> -- "Investigate a new question from this snapshot."
```

This requires a managed Linux workspace, required workspace versioning, a
verified materializable source snapshot, and exclusive workspace/project
locks. Off/observe mode and `--metadata-only` are rejected. Preflight is
read-only and precedes workspace recovery: pending terminal commits, version
recovery, unfinished isolated applies, paused tasks, and uncertain external
effects require inspection and reconciliation first. Typed read-only or
workspace-write attempts can be forked without replaying their work; external
effects need explicit settled recovery metadata.

The branch row durably records immutable source event/snapshot identities,
hashes, capture provenance, team, and visible task-ID high-water mark. Its
snapshot commit and `derived_fork_created` event publish atomically. An
incomplete branch cannot be interpreted as an ordinary fork. Existing native
fork recovery either removes an eventless incomplete child or completes a
durable publication forward.

The child starts as `awaiting_new_request`, with no executable parent tasks,
conversation, compaction, input snapshots, acceptance evidence, retries, or
historical grants. Parent events, results, receipts and reports remain
unchanged. An ordinary fork of this pending child retains the original pending
lineage. Resume, direct-agent, chat, dry-run, empty requests, and decision intent
cannot activate it.

The first nonempty canonical execute `run` for the same team establishes a
version-1 `workflow_cycle_started` envelope with kind `derived_fork`, the
original native event reference and a fresh invocation identity. It admits the
child's current execution policy and fresh inputs; new task IDs exceed the
source high-water mark. The first cycle withholds unscoped parent memory and
automatic previous-response sharing. Explicit `--inherit-result worker=<id>`
grants still work and commit with the cycle atomically. Later follow-ups use
the ordinary conversation rules. A derived fork never clears the failed
parent's workflow state.

Offline overview and status expose the committed source branch/run membership,
snapshot, capture provenance and first-cycle identity as `derived_fork`
metadata. Before the first request, the selected child reports
`awaiting_new_request` without inventing a run, invocation or successful outcome.
Its next action requests input rather than offering to resume the parent's work.
The current worker hub starts at the native fork boundary; explicitly selected
historical parent runs retain their original report and attempts. Reading these
views neither activates the branch nor migrates its database.

Recovery settles completed phase contracts through the same workflow observer
as normal execution before building the coordinator's phase-scoped tools. This
also covers a checkpoint taken after task completion but before phase settlement,
even when no task needs replay. The resulting workflow snapshot is persisted as
a canonical event and checkpoint; pending or operator-blocked tasks do not
advance, and objective VERIFY evidence and phase order remain required.
Ordinary resume and its read-only preflight also validate the restored
coordinator conversation before provider work. Legacy history limits preserve
complete tool-call/result groups and the original request. Invalid pairing
diagnostics identify the kind of mismatch, message/part positions and a bounded
hash of the provider call ID, without including model-controlled IDs or content.
Providers may recycle an ID in a later completed exchange. Request and legacy
history projections assign collision-free aliases to these closed pairs while
preserving messages, arguments and results. Native observations, historical
receipts and stored legacy history remain unchanged; concurrent collisions,
orphan results and missing results are rejected before provider work.
Completed results retained across a fork revalidate decisions against their
recorded provenance in the admitted ancestor lineage. New submissions still
require decisions in the current occurrence scope; they cannot import an
ancestor decision by supplying its provenance.
The closed context-purpose registry permits terminal-phase context only for
coordinator delivery, compaction, final-summary repair and acceptance review,
with the exact declared role and trigger. Context manifests keep `DONE` or
`FAILED`; this does not reopen dispatch or admit a new failed-workflow request.

The evidence manifest can retain completed executions from earlier runs in the
selected branch when their canonical task, successful receipt, result and frozen
input snapshot match the admitted recovery request. Its recovery snapshot ID
and hash bind that reuse; each execution binding retains the original run,
producer, attempt and transcript. Artifact occurrences remain attached to that
execution, and immutable artifact metadata and receipts are not rewritten.
Terminal validation and independent audit compare the recovery snapshot with
the admitted inputs and re-derive the original winning receipt. A loaded session
without input admission, another branch, changed result or mismatched receipt
cannot authorize reuse.

Independent audit validates a projected branch against the complete physical
event journal when visible neighbors are separated by events from other
branches. It requires the exact canonical branch projection, preserving deletion
and tampering detection without treating legitimate branch gaps as broken links.

After interrupted-task recovery, if every unresolved task is blocked with
`needs_human`, resume seals the existing unresolved result without starting the
coordinator model. Completed results, failed-task evidence and the required
operator action remain in the canonical result. Pending work, worker retries,
replanning and reconciliation retain their existing continuation behavior.

Coordinator streams retain the first hard tool failure independently of the
provider library's tool-result handling. A fatal error or exhausted policy
repair stops later tool dispatches and model requests, even when Fantasy turns
the error into a tool result and ignores the result callback's error. The failed
tool observation remains in history and the original runtime sentinel reaches
terminal finalization. Recoverable tool-error responses retain their bounded
correction path; worker streams do not inherit a coordinator's hard-stop state.

### Bounded artifact search

The built-in view tool accepts search_text for authorized artifact_ref inputs.
It searches exact literal UTF-8 text and returns absolute byte offsets plus
small excerpts, enabling focused follow-up byte reads. max_matches defaults to
1 (maximum 8), context_bytes defaults to 256 bytes on each side (maximum 1024),
and max_scan_bytes bounds the scanned window (1024 to 4194304 bytes, default
4194304). byte_offset chooses its start; search does not accept file_path,
line offset/limit or byte_limit. Scans preserve overlap at continuation windows
so literals crossing a boundary are not skipped. Excerpts preserve UTF-8, and
the total response respects both an 8 KiB cap and the attempt's artifact read
output budget. Incomplete scans explicitly identify unseen content.

Authorization uses the same artifact opener, policy gate and trusted read
metadata as ordinary view. Only returned excerpts enter decision observations;
a search is navigation and evidence for those excerpts, never a claim that the
model observed all scanned source. Denied, cancelled and invalid-text searches
issue no successful-read evidence. The mechanism interprets no domain-specific
snapshot format or task language.

Bound-decision observation publication also admits the exact encoded context
before exposing a new artifact response. The check uses every source row and
its declared decision-group limit, including the finding, prior reads and
JSON metadata. A capacity denial withholds the entire new response and its
read authority, without publishing an observation or poisoning the earlier
prefix. Parallel publications serialize this check and journal append; a
durable idempotent read is not counted twice. Existing observed evidence is
never silently removed or summarized, and historical context integrity errors
still fail closed.

### On-demand historical observations

A worker can explicitly declare `recall_observation` to retain and retrieve
successful observation tool results within the visible conversation branch.
The runtime uses the existing immutable artifact store and records a
`tool_observation_recorded` publication with its producer, tool call, timestamp,
and artifact digest. No model-generated summary replaces the source bytes.
Capture is bounded to 32 observations per task attempt, 1 MiB of output and
64 KiB of arguments per observation. Oversized, failed, mutating, unknown, and
protocol tool results are not retained. MCP sources require the existing
maintainer-owned `sideEffect: none` and `filesystem: none` policy; gateway
capture occurs after logical authorization and before output truncation.
Dependency artifacts read through `view.artifact_ref` are excluded so their
attempt-local grants do not become historical grants.

The tool supports `action: search` and `action: read`. Search uses literal
model-supplied text in stored arguments and output, returning bounded previews
and opaque observation IDs. It inspects at most 64 authorized candidates or
8 MiB of decoded source data per call. Follow `next_offset` even when a page
has no matching rows; `-1` means the search is exhausted. A read delivers up to
32 KiB of UTF-8 text, with byte offsets and `next_offset` for further fragments.
The runtime validates the original artifact and records a
`tool_observation_read` event before returning content. That event binds the
original publication and digest, original observation time, current read call,
range, content format, and the SHA-256 of the exact delivered fragment.
`inspect trace` exposes the publication and read references without source
content; task transcripts retain the delivered historical evidence.

Access is restricted to the same team and worker identity and the active branch's
visible ancestry. Current source-tool grants, team denials, session denials,
MCP input policy, and network restrictions still apply. An explicit profile
disabling historical memory withholds recall. Bound worksets, coordinators,
and implicit `all` tool grants do not acquire this capability. Reads do not
execute the original tool, become fresh observations, restore prior task cache
entries, or satisfy an objective requirement to perform a new source call.
Storage failure only makes an observation unavailable for reuse; it never
replays a source call. Read integrity or attribution failures return no content.
The current task/run's own observations remain in its normal tool history;
recall excludes that occurrence rather than duplicating its live transcript.

Result schemas can explicitly admit historical evidence with
`x-hufu-tool-evidence.allow_historical: true` and a `historical_pointer` naming
a nullable provenance field in each source object. Their existing extraction
rules produce `evidence_text` and a source target from the immutable result.
Only exact text fragments actually read into the current runner-owned
transcript can support quotations. Runtime assigns the provenance field and
binds the citation to the current recall call while retaining the original
producer reference; search previews and model-supplied provenance earn no
evidence credit. A matching fresh observation takes precedence. Among multiple matches of the
same kind, the first successful matching observation in the current transcript
wins; original source time does not implicitly select a newer observation.
`evidence_text` is the recall response's `content_format` value, not an extension
key or a result-schema property. The response's `content` contains the extracted
fragment. The nullable provenance field's complete schema and pointer semantics
are specified in [Agent format](../reference/agent-format.md#同一對話的歷史觀測結果).
Schemas without
this opt-in retain their current-attempt evidence requirements, including
external-provider submissions without a local transcript.

Teams decide freshness, relevance, and independent verification. For example,
web-research lets each research track reuse its own historical snapshots when
their observation time fits the question; the verifier still opens sources
independently under a fresh-evidence contract. No webpage, URL interpretation,
or team-specific freshness rule lives in the runtime. The first version uses
literal lookup, not semantic ranking, and does not backfill old transcripts.
Changing tool grants or result schemas still requires a new compatible session
under the execution-policy snapshot rules.


### Rejected result candidates

A schema-rejected `submit_result` may produce a `task_result_candidate` event.
The event points to an immutable CAS envelope containing the redacted submission
and its branch, original run/task/attempt, contract, frozen input and accepted
source bindings. The event is appended before the Todo projection is updated;
an append failure publishes neither a candidate nor an accepted result. Task
transition snapshots and replay carry the candidate reference. A new worker
attempt clears it; a result-only continuation retains it.

Repair tools pin one candidate version before provider execution. Changes to the
selected branch, schema, inputs, source results or candidate bytes fail closed.
The runtime applies bounded local edits to a fresh decoded copy, validates the
whole submission, and uses the original occurrence reservation and result commit
path. It rechecks the pinned candidate under the reservation to prevent a stale
repair from winning a race. Rejected intermediate versions are durable; the final
accepted result still depends on the existing result commit and lifecycle gates.
No candidate is used as a dependency result or as acceptance evidence.

`inspect` task JSON exposes candidate version, opaque artifact ID, hash and issue
count, without the raw rejected report. Replay comparison includes candidate
identity. Candidate capture and local repair do not introduce another retry
budget or authorize any execution tools.

A schema-valid local patch is also saved as a new candidate version with
`prepared: true` **before** result submission. This state means only that the
model-facing schema passed, never that evidence or acceptance passed. Recovery
rehydrates its CAS bytes, branch/contract/input/source bindings and original
sealed transcript, checks the static result-only tool policy and the central
execution gate, then runs the original full submission transaction. It requires
no provider access or new model turn. A candidate left in an interrupted worker
state is routed to result finalization, never worker replay. A committed result
whose lifecycle checkpoint was interrupted is finalized using the same result.
An explicit result-only continuation of a blocked, prepared submission uses the
existing operator grant with `additional_attempts: 0` and no replacement model.
It never extends the model budget. The repair receipt records
`prepared_candidate_sha256`; local completion retains
the original run, transcript, repair history and consumed model-turn count.

Submission tool responses carry runtime-authored client metadata distinguishing
`invalid_schema`, `source_invalid`, `contract_rejected`, and `commit_failed`.
Only the first permits another formatting repair. The other reasons stop with
an actionable diagnostic; they do not request another model turn or authorize
worker replay. Legacy responses without this metadata retain their historical
classification. Candidate storage failures are explicit `commit_failed` tool
responses, so the provider adapter cannot discard their classification as an
untyped execution error. External worker proposal protocols are unchanged.

### Native browser interaction boundary

`browser_interaction` tasks may use explicitly granted native Chrome button
controls while retaining read-only project roots and read claims. This is a
state-changing, non-replayable side-effect class with manual recovery by default;
failed or interrupted clicks must not be repeated as read-only tool calls.
Ordinary MCP observation policies stay `none`. A `browser_interaction` worker
policy is valid only for native `chrome-cdp` `browser_click`, not external
servers or same-name handlers. Frozen catalogs, task authority, normal denies,
network restrictions and artifact scope still apply. Result-only repair cannot
acquire this interaction authority. See [native Chrome controls](../reference/chrome-cdp.md#button-interaction-and-popup-handling).
