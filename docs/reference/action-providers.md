# Action Providers

> Status: active
> Authority: reference
> Verified-Commit: `65775502`
> Supersedes: —
> Superseded-By: —

Action providers are team-owned adapters for structured runtime actions: a
command, an embedded Go package, or one tool of a declared MCP server. A team
declares a provider under `action-providers` and binds a static task to its
capability. Hufu passes the action as JSON, preserves the normal action
lifecycle, and records provider identity in lifecycle events and receipts.

The provider owns domain semantics. Hufu does not interpret Git, deployment,
cloud, database, or other domain-specific commands.

## Provider-authored failure explanations

A command or embedded Go action can explain a domain failure by writing one
strict JSON envelope to stdout **and exiting nonzero** (Go `Run` returns an
error). Do not mix a failure envelope with successful outputs or progress:

```json
{
  "error": {
    "failure_class": "execution",
    "message": "Cannot prepare evidence within its declared budget",
    "diagnosis": {
      "version": 1,
      "code": "capacity_exceeded",
      "summary": "Fixed evidence overhead exceeds the per-item budget",
      "cause_status": "confirmed",
      "cause": "Repeated dependency metadata cannot be reduced by splitting the primary input",
      "evidence": [
        {"name": "observed_bytes", "value": "411383"},
        {"name": "limit_bytes", "value": "393216"}
      ],
      "suggestions": ["Refine evidence partitioning while preserving coverage"]
    }
  }
}
```

`diagnosis` is optional. Existing `failure_class`/`message` envelopes and plain
stderr failures remain supported. Allowed failure classes are `execution`,
`environment`, `contract`, `protocol`, and `verify`. Cancellation and timeout
always take precedence over provider claims. An envelope is read only after a
nonzero process exit; launch errors and truncated Go stdout cannot supply one.
Unknown fields (including provider-supplied task IDs, receipt IDs, or recovery
dispositions), duplicate keys, trailing JSON and envelopes over 16 KiB are not
accepted as structured explanations. They remain failures with the ordinary
process diagnostic. An invalid optional diagnosis is omitted without changing
the process outcome.

`version` must be 1. `code` and evidence `name` use lowercase ASCII letters,
digits and underscores, with 1–100 bytes. `cause_status` is `confirmed`,
`hypothesis`, or `unresolved`: it describes the **provider's claim**, not an
independent runtime attribution. Summary and cause are required, limited to
500 and 2,000 bytes respectively. At most 16 evidence facts and eight suggestions
are accepted, with each value/suggestion limited to 500 bytes. Evidence values
are strings. Sensitive evidence names are masked; use nonsecret measurement
names such as `observed_bytes`. Text is secret-masked and terminal controls are
removed before persistence or presentation.

Hufu binds the explanation to the current task and action receipt, preserves
it in `runtime_error.diagnosis`, `failure_event.diagnosis`, action lifecycle
`action_diagnosis`, and the action receipt's `diagnosis`, and replays it through
the ordinary event/session path. Failure receipts also retain the runtime-owned
attempt, process exit code and bounded/redacted process `diagnostics` separately
from the concise provider message, so secondary errors remain inspectable.
Terminal/TUI failure details, reports, JSON,
`status` and `inspect task` use the same explanation. Runtime task states,
dependency blocking, attempt history and recovery dispositions remain the
authority for impact and eligibility. Suggestions are displayed as provider
suggestions; they do not execute commands, authorize retries or override policy.
No model call is needed to explain a measured domain failure. Providers that
lack evidence should report `unresolved` and identify the missing observation,
rather than inventing a cause. Historical failures without a diagnosis remain
available through their original diagnostics; Hufu does not rewrite receipts or
infer a new historical explanation.

## Provider types

### Progress frames

Command adapters may emit newline-delimited progress on stderr while stdout
remains the final result JSON:

```text
HUFU_ACTION_PROGRESS {"version":1,"kind":"stage","stage":"deploy","status":"started","message":"deployment started"}
```

`kind` is `stage` or `heartbeat`; optional `status` is `started`, `running`,
`completed`, or `failed`. Stage identifiers contain only lowercase ASCII letters,
digits, `_`, `-`, and `.`. Frames are limited to 4096 bytes, stage IDs to 128
bytes, and messages to 1024 bytes. Unknown fields, duplicate keys, invalid enums
and oversized frames remain diagnostic output. Runtime identity and timestamps
are assigned by Hufu, never supplied by the adapter. Secret and terminal-control
characters are removed before projection.

Observations appear in task/session state, the event stream, journal, terminal,
TUI and report. They cannot finish a task, reset verified-criterion progress, or
bypass acceptance. Custom in-process providers can call `ReportActionProgress`
on their runtime-supplied context. Command result output is bounded to 1 MiB;
diagnostic stderr is bounded independently from progress parsing.

On a nonzero exit, a command adapter may return a strict stdout failure envelope:

```json
{"error":{"failure_class":"environment","message":"resource limit reached"}}
```

Accepted classes are `execution`, `environment`, `contract`, `protocol`, and
`verify`. Unknown fields or classes are ignored; the process still fails as an
execution error. Process cancellation and timeout evidence always takes
precedence. Exit status and typed classification are persisted separately from
diagnostic stderr, whose prose cannot change the failure class. Shell exit
statuses 130 and 143, and direct SIGINT/SIGTERM exits on Unix, represent
cancellation. A failure envelope never grants permission to replay side effects.

Command actions and command input resolvers supervise their subprocesses with
bounded pipe draining. On Unix cancellation sends TERM to the owned process
group, allows a short cleanup interval for supervisors and PTY owners, then
sends KILL. Embedded Go adapters use the same cancellation boundary while
retaining their OS-thread-pinned parent-death protection. Other platforms retain
their native process cancellation with bounded pipe draining.

### Command provider

The legacy command form starts an external executable with an argv array. It
receives one JSON request on stdin and must write one JSON value to stdout:

```yaml
action-providers:
  prepare-workset:
    command: [bash, ./actions/prepare-workset.sh]
    dir: .
    timeout: 300
```

`command` is argv, not shell text. `dir` and `timeout` are optional; `timeout`
is expressed in seconds. Existing command providers remain supported.

`dir` and any relative path in `command` are resolved against the Hufu
process working directory, not the team directory. When `dir` is empty the
adapter runs in that working directory. Use absolute paths when a team can be
run from more than one directory.

### Embedded Go provider

Use the embedded Go runtime for a maintainer-authored static Go package:

```yaml
action-providers:
  prepare-workset:
    runtime: golang
    source: ./actions/prepare-workset
    mode: trusted-static
    timeout: 300
```

`source` is resolved relative to the team directory, not the process working
directory. `runtime: golang` and `mode: trusted-static` are required; `command`
and `dir` must not be set for this provider type.

The source directory must contain a package named `main` with exactly one
exported entrypoint:

```go
func Run(ctx context.Context, in io.Reader, out io.Writer) error
```

The package must be self-contained with respect to the embedded interpreter;
standard-library imports are supported. It must not declare a `main` function.
The runtime validates the source path, rejects symlinks, hashes the non-test Go
files, and verifies the hash again before execution. A source change therefore
fails closed instead of silently running a different adapter.

The embedded interpreter currently cannot faithfully execute a parallel assignment
with multiple right-hand expressions, a field destination, and an evaluated
function call on the right. Package inspection and the execution child reject
this form with `unsupported_parallel_field_call` and a source location before
running the adapter. Capture call results in local variables, then assign fields,
or use sequential field assignments when there are no evaluation-order dependencies.
Literal assignments, builtins and type conversions remain supported. For example:

```go
status, digest, size := "present", hash(data), int64(len(data))
row.Status, row.SHA256, row.ByteSize = status, digest, size
```

Example layout:

```text
.agent-teams/review-team/
├── team.yaml
├── coordinator.md
├── reviewer.md
└── actions/
    └── prepare-workset/
        ├── main.go
        └── main_test.go
```

`main_test.go` is useful for native tests but is not loaded by the runtime.
The Go action is trusted team code: it runs with the Hufu process user's
authority and may deliberately use `os`, `os/exec`, Git, and file I/O. Those
capabilities remain inside the pre-written adapter; Hufu core does not expose
a Git capability or turn this provider into a coding-agent tool.

### Verified action sources

Trusted Go providers can call `actionstate.ActionSources(ctx)` through
`github.com/kjelly/hufu/internal/actionstate`. This returns a versioned JSON
view (`version: 1`) of source tasks for the current action. The runtime selects
the checkpoint from its invocation environment and validates the active
occurrence before returning any data; adapters do not reconstruct store paths.

The view contains an opaque `input_id` and `tasks`. Each task exposes `ID`,
`Status`, `contract_id`, `evidence_from`, `workset_binding`, `typed_result`,
`verified_result`, and `verified_outputs`. Adapters must check the relevant
verification flag before consuming a source, and reject unsupported versions.
Invalid and unfinished tasks remain visible with false flags; they must not be
silently omitted from domain coverage. `result_error` and `outputs_error` are
diagnostics, not fields to interpret for authorization.

`verified_result` covers accepted model results, receipt identity, objective
verification, admitted origin, frozen inputs and the canonical payload hash.
Current-run legacy model results may omit input metadata; recovered sources
require the selected input snapshot and a runtime-issued origin grant.
`verified_outputs` additionally requires native action identity, an exact
nonempty input snapshot and both stored output hashes matching the complete
canonical output map. A completed command whose domain output reports failure
can still be valid evidence; teams own the decision to accept that outcome.

Verified native sources also expose `workspace`, resolved by the runtime from
their original action identity, including authorized recovery sources. Source
payloads, complete diagnostics and receipts remain unchanged in storage. Raw
receipts, verification fingerprints and recovery grants are not part of this
view. Team adapters own domain comparisons and coverage rules, while the runtime
owns these provenance checks. `SessionCheckpoint` remains available for legacy
adapters; new evidence consumers should use `ActionSources`.

### MCP provider

An `mcp` provider calls one tool of an MCP server that the team declares under
`mcp-servers`:

```yaml
mcp-servers:
  diagnostics:
    type: local
    command: [/opt/incident-team/bin/diagnostics-mcp]
    allowedTools: [collect_debug]

action-providers:
  diagnostics:
    runtime: mcp
    server: diagnostics
    tool: collect_debug
    timeout: 120
```

`server` must name a declared server exactly, and that server must be `local`
or `remote`. `tool` must pass the server's `allowedTools` and
`excludedTools`. `command`, `dir`, `source`, and `mode` must not be set, and
the command and Go providers reject `server` and `tool`. `hufu team validate`,
`hufu team lint`, and `--dry-run` check all of this without starting the
server.

Only `team.yaml` selects the server and tool; a model, proposal, catalog
argument, or payload cannot change them. The action `type` stays Hufu's action
identity and is not sent. The action `payload` must be one JSON object without
duplicate keys, at most 64 KiB. It is sent as the tool's arguments and must
satisfy the tool's input schema, which Hufu validates as full JSON Schema. The
schema may declare its own draft, but no external reference is loaded. The
server receives only these arguments: none of the `HUFU_*` values in
[Runtime environment](#runtime-environment) reach it.

An MCP action is read-only. A static task that uses an MCP provider must
declare `side_effect: none` explicitly, and a catalog entry must declare
`side-effect: none`; an MCP provider cannot back a run-input resolver. Like
every side-effect class, `none` is the maintainer's declaration, not a
sandbox: confirm that the bound tool does not change anything.

**Startup.** Every run binds each MCP provider to its tool before any model or
action call. The run does not start when the server failed to load, the server
does not expose the tool, or the tool's input schema does not compile. An
unrelated MCP server failure stays the ordinary warning.

**Worker isolation.** A bound tool leaves every worker tool surface, including
workers that inherit all tools and `use_dynamic_tool`. A worker that declares
the bound `server__tool` in `tools:` is a load error. Other tools of the same
server are unaffected. Workers see an MCP-backed catalog entry only through
`team_action_list` and `team_action_get`, which name no server or tool.

**Authorization.** Before the call is sent, Hufu authorizes exactly that
`server:tool` on behalf of the task's agent through its MCP authorization
policy, and records the decision as a `policy_decision` event.

**Timeout.** `timeout` (seconds) bounds the call together with the task's
deadline. With `timeout: 0` and no task deadline, the MCP default of 30
seconds applies. This differs from the command provider, where zero means no
limit.

**Result.** When the tool result has `structuredContent`, it must be a JSON
object and becomes the action's outputs. Otherwise the result must have
exactly one text block, which becomes `outputs.result`; the text is not parsed
as JSON. A tool error (`isError`), any other block shape, and more than 1 MiB of
raw content fail the action. The runtime output limits and a catalog output
schema then apply as for any provider; for a text result, the output schema
declares `result` as a string. An MCP result never declares artifacts.

**Identity and resume.** The provider name is `mcp:<server>/<tool>`. Its
identity adds the server, the tool, and a hash of the server configuration:
type, command, URL, allowed and excluded tools, `noOAuth`, and environment
variable names with digests of their values. The execution policy snapshot pins
that identity and the tool descriptor bound at startup, and each runtime action
receipt records `provider_descriptor_sha256`. A resume fails closed after the
server configuration or the tool's descriptor (name, description, or input
schema) changes; start a new session with `--new`. Hufu lists a server's tools
once, when the server loads, so a change on the server during a run is caught
at the next start, not mid-run.

**Errors.** An MCP action failure starts with a stable code:

| Code | Meaning | Tool called |
| --- | --- | --- |
| `mcp_action_bind_failed` | The provider could not be bound at startup | No |
| `mcp_action_unbound` | The provider was never bound | No |
| `mcp_action_payload_invalid` | The payload is not one JSON object or fails the input schema | No |
| `mcp_action_identity_missing` | No runtime-owned task attempt | No |
| `mcp_action_authorization_missing` | No runtime action authorizer | No |
| `mcp_action_descriptor_mismatch` | The tool no longer matches the bound descriptor | No |
| `mcp_action_authorization_denied` | The authorization policy denied the call | No |
| `mcp_action_transport_failed` | The call failed or timed out | Possibly |
| `mcp_action_tool_error` | The tool reported an error; its text is redacted | Yes |
| `mcp_action_result_invalid` | The result does not meet the result rules above | Yes |

A static task binds an MCP provider like any other:

```yaml
contracts:
  - id: collect-debug
    agent: reviewer
    phase: prepare
    side_effect: none
    action:
      capability: diagnostics
      type: collect_debug
      payload: '{"service":"api"}'
```

Both examples are kept loadable:
[internal/team/testdata/docs-mcp-action-catalog](../../internal/team/testdata/docs-mcp-action-catalog/team.yaml)
holds a dynamic team with an MCP-backed catalog entry, and
[internal/team/testdata/docs-mcp-action-workflow](../../internal/team/testdata/docs-mcp-action-workflow/team.yaml)
a workflow team with the static task. `TestMCPActionProviderDocExamplesLoad`
loads and lints both. Update them together with this section.

## Request and response contract

An action provider receives an `Action` envelope:

```json
{
  "capability": "prepare-workset",
  "type": "prepare",
  "payload": "{\"scope\":{\"kind\":\"last_n\",\"count\":10}}"
}
```

The adapter writes one JSON value. A structured result normally uses this
shape:

```json
{
  "outputs": {
    "manifest_path": "workset/workset-manifest.json"
  },
  "artifacts": []
}
```

Artifacts are re-identified and verified by Hufu after the provider returns;
an adapter cannot smuggle a trusted artifact reference through stdout.

For a run-input resolver, Hufu sends a `resolve_run_input` envelope and
requires the strict resolver response contract:

```json
{
  "status": "matched",
  "value": {"kind":"last_n","count":10},
  "evidence": [{"source":"prompt","start":7,"end":24,"kind":"last_commits"}],
  "resolver_version": "3"
}
```

Unknown fields, malformed JSON, oversized output, and non-zero adapter exits
are failures. Resolver providers should be deterministic and side-effect free.

An input may additionally declare `resolver.mode: semantic_json`. In that
mode Hufu first asks its provider-bound sidecar to translate the invocation
prompt into exactly one JSON value matching the input schema (or `null`). The
sidecar cannot return a command, action payload, path request, or prose. Hufu
strictly parses and schema-validates the value, then sends it to the declared
resolver provider as `candidate_value`. The provider must deterministically
validate team-owned cross-field rules and either return `matched` with the
candidate unchanged or return `invalid` with a diagnostic. It must not infer
meaning from the prompt or rewrite the candidate. Hufu allows one bounded
semantic repair using that diagnostic and revalidates the repaired value before
stamping resolver provenance and freezing the input snapshot. A second invalid
candidate fails closed. The deterministic resolver remains the fallback only
when semantic resolution is unavailable, returns `null`, or fails; invalid
semantic output is never silently replaced by a default.

A translation that fails, because the sidecar timed out, dropped its stream,
or returned something other than one JSON value, is attempted three times.
Each retry gets the declared `timeout` multiplied by the attempt number and a
larger output budget. When all three fail and neither an explicit value nor
the deterministic resolver supplies one, the input's default applies without
failing the run, but visibly: Hufu emits a warning naming the
`--input <name>=<json>` remedy, tells the coordinator that the default may not
be what the request asked for, and appends a `RUN INPUT DEFAULTED` notice with
the default value and the failure to the final answer. `--dry-run` never
invokes the semantic resolver. Command-shaped strings are rejected before provider
validation or snapshot/event persistence.

Team-owned vocabulary belongs in `resolver.semantic-guidance`. Hufu includes
this bounded repository-authored text in the semantic conversion prompt while
keeping the core runtime domain-neutral. For example, a review team can declare
that a named commit maps to its `last_n` variant while `working_tree` is reserved
for uncommitted changes. Guidance improves translation accuracy; the provider's
candidate validation remains the authoritative safety boundary.

Explicit `--input` or `--input-file` values do not bypass prompt resolution.
Hufu compares each explicit value with the resolver candidate after canonical
JSON validation: equal values retain the explicit source plus resolver
evidence, while different values fail with `input_prompt_conflict`. This is an
intentional fail-closed consistency check, not an override precedence rule. The
error shows both canonical values, redacted and bounded, so a misread prompt can
be told apart from an ambiguous one.

A supplemental semantic resolver can declare
`skip-semantic-if-explicit: {input: target, property: language}` when it has
no lookup schema. Hufu skips model-based resolution for the supplemental
input when a schema-validated explicit input supplies the named property.
Deterministic resolution and the usual assignment and default rules still
apply.

### Lookups with bounded semantic selection

A semantic resolver can declare `lookup-schema` under its resolver settings
when the model's initial intent and the final input have different shapes.
Hufu validates the initial candidate against that schema before calling the
resolver. The request includes `invocation_dir` when supplied by the caller
and `preview: true` for dry runs. Providers should avoid external calls in
preview mode.

The provider can return `matched` with a final value or `choices` with up to
ten records. Each choice has a final-schema `value`, a `label` for display and
selection, and an optional `description` for selection. Hufu validates each
value, rejects duplicates, and presents indexed labels and descriptions as
untrusted data to a second semantic call. Only an index from that response
can select a value. An unresolved selection reports the available labels.
The final value then uses the ordinary frozen input snapshot and action
bindings.

With `lookup-schema`, a structured explicit input skips semantic translation
and passes through the provider for validation. The provider may return the
same value or an error. On resume, Hufu uses the frozen input snapshot.

Lookup requests include `no_net: true` when the operator disables network
access. A network-backed resolver can reject that route while still resolving
local requests. With `use-coordinator-model: true`, a semantic resolver can
use the coordinator's selected model when a sidecar model is unavailable.

A resolver can list up to eight other inputs in `context-inputs`. Each must be
a declared input without its own resolver. The request then carries
`context_inputs`, an object with the canonical explicit value of each listed
input, or its default when no value was given. An input with neither is
omitted. A provider can use these values to reject a cross-input combination
before it performs external I/O. For example, `hufu-pr` lists
`pr.publish-review` so its target resolver rejects publication for an action
other than review before reading the checkout or calling GitHub.

Set `share-with-request: true` to deliver a frozen value as required
historical evidence to workers named in `delegation.share-request-with`.
This evidence is inserted into worker context as JSON after CLI prompt
processing and cannot grant tool authority.

A resolver may declare a `result-check` for a local Git checkout workflow.
The rule activates when the frozen string `property` equals `equals`. It names
two additional frozen fields, `head` for the expected Git HEAD and `items` for
an array of objects with unique `id` values. Only resolver-owned evidence can
activate the check. The coordinator sees the item count. Workers with the
sharing permission receive the entire array as evidence.

With nonempty items, dispatch admits one `producer` task and one `verifier`
task. Attempts retry on the same task occurrence. The rule's `verify-command`
is the exact team-owned `command_exit` check with mode `success` for both
tasks. Worker tools are scoped to the local checkout. The producer has
file editing tools, the verifier has read tools, and both may use the
optional exact read-only `inspect-command`.
Direct worker invocation is rejected for an active result check, so the
producer and verifier always run through the coordinated task lifecycle.
Only ordinary checkout-bound workers are admitted, using configured recovery
without reconciliation commands. Tool authorization applies to the effective
arguments after any runtime rewriting.

The verifier must cite the completed producer task with `evidence_from`.
Its structured `results` array must contain one disposition per frozen item
before a successful result is stored. A complete disposition outside
`accepted-statuses` remains evidence and blocks acceptance. A disposition listed in
`changed-statuses` requires a new Git-visible change after the producer starts
from a clean tracked worktree and index. The writer cannot overwrite existing
untracked files or write inside nested worktrees represented by opaque Git
directory entries. Hufu checks the frozen input HEAD before allowing each
scoped mutation and while observing the checkout. Filesystem identity also
protects alternative spellings of existing untracked, ignored, and runtime
control paths. Candidate capture checks the original untracked inventory.
The writer's receipt records both checkout fingerprints and new Git-visible
untracked paths.
Both objective checks cover these paths. The verifier receives the bounded
tracked patch and contents of the untracked paths as required evidence.
Capture rejects raw tracked changes that have no path in the Git patch.
When Git filtering changes a tracked file's bytes or Git classifies its change
as binary, verification receives its actual working-tree text in
`raw_tracked_files`. For binary-classified changes it also receives the original
text at the frozen HEAD in `head_text`. Both versions must be readable as text.
Its receipt records the evidence digest along with the same fingerprint and
inventory. Acceptance
uses the current invocation or canonically admitted receipts from the same
resume lineage and input snapshot. Result-only recovery reuses the original
observation. Hufu compares the current checkout when it accepts the result.
While this rule is active, checkout-backed evidence is the team acceptance gate.
An empty item array is accepted after validating the checkout, without dispatch.

## Runtime environment

Hufu adds invocation identity to the adapter environment when available:

| Variable | Meaning |
| --- | --- |
| `HUFU_WORKSPACE` | Invocation-scoped action workspace |
| `HUFU_REPOSITORY` | Resolved repository root |
| `HUFU_TEAM` | Team name |
| `HUFU_RUN_ID` | Coordinator run ID |
| `HUFU_TASK_ID` | Todo/task ID |
| `HUFU_ATTEMPT` | Current task attempt |
| `HUFU_ACTION_INVOCATION_ID` | Action invocation ID. It changes on every attempt, so it is not an idempotency key |
| `HUFU_RECOVERED_TASK_RUNS` | Runtime grant mapping retained task IDs to original receipt runs on the selected lineage. The inline JSON object is capped at 64 KiB. Trusted Go `ActionSources` also accepts a digest-bound grant file of up to 1 MiB in the current action workspace. The runtime replaces inherited values and supplies `{}` when no source is admitted |

The adapter should use the supplied action workspace for transient outputs.
Declared artifacts are copied into Hufu's workspace and receive verified
provenance after execution.

## Binding a provider to a task

The capability is referenced by a static task contract in a workflow team.
The workflow owns phase dispatch, so the team must bind task goals to
contracts, list the capability as required, give every phase a static
contract with `contract_id`, and, when verification is required,
declare an objective check in the verify phase. Actions in PREPARE or VERIFY
must explicitly declare `side_effect: none`; actions are not allowed in AUDIT:

```yaml
name: review-team
description: Prepares a review workset with an action provider, then reviews it
workflow:
  phases: [prepare, audit, execute, verify]
capabilities:
  required: [prepare-workset]
verification:
  required: true
delegation:
  bind-task-goal-contracts: true

action-providers:
  prepare-workset:
    runtime: golang
    source: ./actions/prepare-workset
    mode: trusted-static
    timeout: 300

contracts:
  - id: prepare-workset
    agent: reviewer
    phase: prepare
    side_effect: none
    action:
      capability: prepare-workset
      type: prepare
      payload: '{"scope":{"kind":"last_n","count":10}}'

  - id: audit-workset
    agent: reviewer
    phase: audit
    side_effect: none

  - id: review-workset
    agent: reviewer
    phase: execute
    side_effect: none

  - id: verify-review
    agent: verifier
    phase: verify
    side_effect: none
    verify-spec:
      type: command_exit
      command: test -s review.md
```

This example is kept loadable: the same team, with minimal `reviewer.md`,
`verifier.md`, and Go adapter, lives in
[internal/team/testdata/docs-action-provider-example](../../internal/team/testdata/docs-action-provider-example/team.yaml)
and `TestActionProvidersDocExampleLoads` loads it. Update both together.

Keep mutation in the adapter. Prepare, audit, and verify agents should receive
only the tools required for their attestation or verification work. Configure
retries only when replay is safe and idempotent; otherwise use reconciliation
or explicit recovery.

## Action catalog

An action catalog lets a team offer predefined actions to its model roles
without letting a model define them. Workers can inspect the actions they are
allowed to see and record typed recommendations; only the coordinator
dispatches one, and the runtime compiles it from the frozen catalog into an
ordinary action task. A model chooses which approved action to run and with
what arguments. It never chooses the provider, capability, action type, side
effect, or recovery, and it cannot bypass the normal task lifecycle.

### Declaring entries

Each entry names an `action-providers` capability, the provider's action type,
the worker the action runs as, and a typed argument schema:

```yaml
name: incident-team
description: Diagnoses a service incident and runs predefined diagnostics on request
action-providers:
  diagnostics:
    command: [/opt/incident-team/actions/diagnostics.sh]
    timeout: 120

action-catalog:
  collect-debug-bundle:
    description: Collect bounded runtime diagnostics for one service.
    capability: diagnostics
    type: collect_debug_bundle
    agent: runtime-engineer
    side-effect: none
    input-schema:
      type: object
      properties:
        service:
          type: string
          min-length: 1
          max-length: 128
        include-thread-dump:
          type: boolean
      required-properties: [service]
      additional-properties: false
    output-schema:
      type: object
      properties:
        summary:
          type: string
      required-properties: [summary]
    access:
      discover: [runtime-engineer, network-engineer]
      propose: [runtime-engineer, network-engineer]
    invocation:
      require-proposal: true
      allow-unattended: true
      max-invocations: 2

  rotate-service-logs:
    description: Rotate one service's local logs into the run workspace.
    capability: diagnostics
    type: rotate_service_logs
    agent: runtime-engineer
    side-effect: workspace_write
    recovery: manual
    input-schema:
      type: object
      properties:
        service:
          type: string
      required-properties: [service]
      additional-properties: false
    access:
      discover: [runtime-engineer]
```

| Field | Rule |
| --- | --- |
| ID (map key) | `^[a-z][a-z0-9-]{0,63}$` |
| `description` | 1–2048 bytes |
| `capability` | a configured `action-providers` capability |
| `type` | passed to the provider as the action type, 1–128 bytes |
| `agent` | the worker the task runs as; not the coordinator or `helper`, and inside `delegation.allowed-workers` when set |
| `side-effect` | `none` or `workspace_write` |
| `recovery` | `retry`, `manual`, or `never`; optional for `none` (defaults to `retry`), required for `workspace_write` |
| `input-schema` | the run-input schema dialect; the top level is an object, every object sets `additional-properties: false`, and `number` is not allowed (use `integer`) |
| `output-schema` | optional; validates the provider's `outputs` |
| `access.discover` / `access.propose` | workers that may inspect / recommend the entry; propose must be a subset of discover |
| `invocation.require-proposal` | dispatch needs a `recommended` proposal for the same arguments |
| `invocation.allow-unattended` | allow dispatch in unattended runs |
| `invocation.max-invocations` | 1–64 admitted tasks per session, default 1 |

Catalog keys are kebab-case: an entry uses `side-effect`, while a static task
contract uses `side_effect`. Property names in either schema must not be keys
that durable-event redaction rewrites. A team may declare at most 128 entries.

The same team is kept loadable in
[internal/team/testdata/docs-action-catalog-dynamic](../../internal/team/testdata/docs-action-catalog-dynamic/team.yaml);
`TestActionCatalogDocExamplesLoad` loads it.

### Validation

`hufu team lint` reports every catalog problem, and any error stops `LoadTeam`:

| Code | Meaning |
| --- | --- |
| `action_catalog_id_invalid` | the entry ID is not a valid action ID |
| `action_catalog_entry_invalid` | a required field is missing or too long, an unknown key, or more than 128 entries |
| `action_provider_missing` | the capability has no configured provider |
| `action_catalog_side_effect_unsupported` | the side effect is not `none` or `workspace_write` |
| `action_catalog_recovery_invalid` | recovery is not `retry`, `manual`, or `never` |
| `action_catalog_recovery_required` | a `workspace_write` entry does not set recovery |
| `action_catalog_input_schema_invalid` / `action_catalog_output_schema_invalid` | a schema breaks the rules above |
| `action_catalog_agent_unknown` | the agent or an access role is not a team agent |
| `action_catalog_agent_unreachable` | the agent is the coordinator, `helper`, or outside `allowed-workers` |
| `action_catalog_agent_unsupported` | a role declares `extra-models`, or an isolated-workspace agent runs a `workspace_write` entry |
| `action_catalog_access_invalid` | a duplicate role, or a proposer that cannot discover the entry |
| `action_catalog_proposer_unreachable` | `require-proposal` is set but no proposer can record a proposal |
| `action_catalog_invocation_invalid` | `max-invocations` is outside 1–64 |
| `action_catalog_phase_unreachable` | a workflow team has no phase that may run the entry |
| `action_catalog_tool_sequence_unsupported` | a closed `tool-sequence` lists a catalog tool |

A proposer counts only if the coordinator can dispatch it, team `tools-denied`
does not remove `team_action_propose`, and it does not run on an external agent
backend such as Codex, which does not receive Hufu tools. Startup repeats this
check after `--worker-model` and model selectors are resolved and fails before
any provider call when no proposer remains.

### Workers, proposals, and dispatch

A worker listed in `access.discover` gets `team_action_list` and
`team_action_get`, which show the entries it may see and their input schemas
but never the capability, type, agent, or provider. A worker listed in
`access.propose` also gets `team_action_propose`. A proposal records the action,
canonical arguments, an assessment (`recommended`, `candidate`, `defer`, or
`reject`), a rationale, an optional expected outcome, and artifact IDs the
worker may already read. It is a durable `team_action_proposed` event; it
creates no task and authorizes nothing by itself. Workers never see each
other's proposals.

The coordinator gets its own `team_action_list` / `team_action_get`, which add
the executing agent, invocations used, whether each action is dispatchable now
(with a blocked reason), and the latest proposals. It dispatches by adding a
task to the `agent` tool:

```json
{"agent": "runtime-engineer", "goal": "collect a debug bundle for api",
 "catalog_action": {"id": "collect-debug-bundle", "arguments": {"service": "api"}}}
```

A catalog task may set only `agent`, `goal`, `constraints`, `catalog_action`,
and, in a team without phases, `depends_on`. The runtime checks the catalog,
initial batch, durable journal, entry, agent, phase, unattended policy,
arguments, duplicates in the batch, required proposal, invocation budget, and
decision profile, in that order. A rejected dispatch creates nothing and
returns a `TEAM ACTION DISPATCH REJECTED:` error the coordinator can recover
from: it can inspect the entry, ask a worker for evidence or a proposal, or
continue without the action. After three such rejections in one invocation,
or during policy repair or wrap-up, a rejection takes the ordinary delegation
policy repair path.

The invocation budget counts every admitted catalog task in the session,
including one whose provider never started. `--new` starts a session with no
proposals and a fresh budget.

### Workflow teams

In a workflow team a catalog action may run in EXECUTE, and a `side-effect:
none` action may also run in PREPARE or VERIFY. The last static EXECUTE contract
moves the workflow to VERIFY as soon as it succeeds, so dispatch a mutating
catalog action before, or together with, that contract. A catalog task does not count as a
phase contract, and a failed catalog task does not fail the phase. Catalog
tasks in a workflow team cannot use `depends_on`.

```yaml
name: release-team
description: Prepares, applies, and verifies a release with a predefined preflight check
workflow:
  phases: [prepare, audit, execute, verify]
verification:
  required: true
delegation:
  bind-task-goal-contracts: true

action-providers:
  release-checks:
    command: [/opt/release-team/actions/release-checks.sh]
    timeout: 300

action-catalog:
  check-release-window:
    description: Report whether the release window is open for one environment.
    capability: release-checks
    type: check_release_window
    agent: executor
    side-effect: none
    input-schema:
      type: object
      properties:
        environment:
          type: string
          enum: [staging, production]
      required-properties: [environment]
      additional-properties: false
    access:
      discover: [preparer, executor]
      propose: [preparer]

contracts:
  - id: prepare-release
    agent: preparer
    phase: prepare
    side_effect: none
  - id: audit-release
    agent: auditor
    phase: audit
    side_effect: none
  - id: apply-release
    agent: executor
    phase: execute
    side_effect: workspace_write
    recovery: manual
  - id: verify-release
    agent: verifier
    phase: verify
    side_effect: none
    verify-spec:
      type: command_exit
      command: test -s release-notes.md
```

This team is kept loadable in
[internal/team/testdata/docs-action-catalog-workflow](../../internal/team/testdata/docs-action-catalog-workflow/team.yaml).

### Recovery, idempotency, and trust

`side-effect` is the maintainer's declaration about a trusted provider, not a
sandbox. The provider runs with the Hufu process's working directory and full
environment; the class only decides how Hufu schedules, replays, and gates the
task. A `workspace_write` entry therefore has to state its recovery:

- `retry` declares that the provider is idempotent by
  `HUFU_CATALOG_INVOCATION_ID`. An interrupted task is re-run on resume with the
  same ID, including a task whose provider finished but whose completion was
  not yet recorded.
- `manual` blocks an interrupted task for a human on resume.
- `never` skips it.

`HUFU_CATALOG_INVOCATION_ID` is stable across attempts and resumes of one
catalog task; `HUFU_ACTION_INVOCATION_ID` still changes on every attempt.

The catalog hash, which includes each entry's provider configuration (runtime,
source, mode, command, dir, timeout, the Go source digest, and for an MCP
provider its server, tool, and server configuration hash), is part of the
execution policy snapshot. Changing the catalog or its providers makes a resume
fail closed; start a new session with `--new`. A command provider's identity is
its argv, dir, and timeout, not the content of the script it runs: use the
embedded Go runtime when the adapter's content must be pinned.

When an entry declares an output schema, outputs that do not match fail the
task without a retry, because the provider has already run.

### Inspecting a catalog

```bash
hufu team action list [team-directory] [--team <name>] [--output text|json]
hufu team action show <action-id> [team-directory] [--team <name>] [--output text|json]
```

`list` summarizes each entry's capability, type, agent, side effect,
recovery, and invocation policy; its JSON output also carries access and the
entry hash. `show` prints one entry in full, adding its description, access,
entry hash, and input and output schemas. Neither shows the provider's
command, source, or directory. `hufu inspect task` shows a catalog task's
action, entry and arguments hashes, invocation ID, and linked proposals;
`hufu report` lists catalog tasks with their arguments hash only.

### Limits

- The `agent` tool schema is refreshed only when a new model stream starts, so
  `catalog_action` hidden while the initial batch is pending appears on the
  next stream.
- When more than 32 entries can run in the current phase, the schema omits the
  ID enum; the runtime still validates the ID.
- A session holds at most 256 proposals.

## Validation

Validate the team before invoking a model or running the action:

```bash
hufu team validate --team review-team
hufu list review-team
hufu doctor
hufu --agent-team review-team --dry-run "prepare the review workset"
```

For a Go adapter, also run its native tests and the repository validation
gates:

```bash
go test ./.agent-teams/review-team/actions/prepare-workset
go test ./...
go vet ./...
golangci-lint run
```

The dry run does not execute the action. A real smoke test should be read-only,
or have explicit authorization for the adapter's target system.
