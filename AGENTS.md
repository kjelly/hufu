## Fork Identity

> This working copy is the `kjelly/hufu` fork. The Go module path is `github.com/kjelly/hufu`. Releases are published from this fork via `.goreleaser.yml` -> `release.github.owner = kjelly`.

## Project Overview

**hufu** is a Go CLI tool that orchestrates teams of LLM agents (via Ollama) to collaboratively accomplish tasks. Teams are discovered by name from configured search paths, and a single prompt can switch between multiple teams or invoke specific agents directly.

- **Module**: `github.com/kjelly/hufu`
- **Minimum Go version to build**: 1.27.5 ([`go.mod`](go.mod))
- **Development Go toolchain**: 1.27.5 ([`.mise.toml`](.mise.toml))
- **CLI framework**: cobra
- **LLM framework**: `charm.land/fantasy` (Charm's agent/LLM abstraction)
- **MCP client**: `github.com/mark3labs/mcp-go`

## Where to start

Read [the documentation map](docs/README.md) for the authority order. Use
[command examples](docs/reference/operator-command-reference.md) and
`hufu help --all <command>` for CLI behavior. See the
[agent format](docs/reference/agent-format.md) for team configuration,
[execution runtime](docs/architecture/execution-runtime.md) for dispatch and
recovery, and [workspace versioning](docs/architecture/workspace-versioning.md)
for persistence. Keep reference tables and examples in those documents.
For TUI or CLI reporter changes, follow [the TUI rules](internal/tui/AGENTS.md).

## Choose the workflow

Project skills live in `.agents/skills/`. Claude Code reads them through the
tracked symlink `.claude/skills`; add or edit skills only in `.agents/skills/`.

- For a failed invocation, start with [hufu-diagnose-invocation](.agents/skills/hufu-diagnose-invocation/SKILL.md).
  Use [hufu-run-and-recover](.agents/skills/hufu-run-and-recover/SKILL.md)
  for authorized execution and recovery. Diagnosis alone grants no retry.
- When a workflow fails again after a fix or a review misses the same class,
  use [hufu-retro](.agents/skills/hufu-retro/SKILL.md) before patching.
  Compare the earlier claim and test with the first divergence in this run.
  Distinguish a regression from an uncovered case or a changed requirement.
- For team definitions and result schemas, use [team-builder](.agents/skills/team-builder/SKILL.md).
  For runtime changes, use [harden-hufu-runtime](.agents/skills/harden-hufu-runtime/SKILL.md).
  Review runtime integrity with [hufu-runtime-code-review](.agents/skills/hufu-runtime-code-review/SKILL.md).
- Use [test-review](.agents/skills/test-review/SKILL.md) to check what the
  regression test actually observes. Pair a minimal redacted failure with
  a nearby valid input. Name the condition the previous test missed and
  confirm the new test runs in the relevant [test layer](docs/reference/test-layers.md).

### GitHub tasks

Read [hufu-pr-workflow](.agents/skills/hufu-pr-workflow/SKILL.md) first.
Then read the skill for the requested outcome. An Issue or PR number alone
grants no write access. Respect the user's scope and stop point even if the
skill describes further steps.

- Draft or file a new Issue with
  [hufu-create-issue](.agents/skills/hufu-create-issue/SKILL.md).
- Implement a specified Issue through a Draft PR with
  [issue-to-pr](.agents/skills/issue-to-pr/SKILL.md).
- Fix an existing Draft PR for review with
  [pr-ready](.agents/skills/pr-ready/SKILL.md), even when it links to an Issue.
- Review a Ready PR and decide whether to merge with
  [pr-review-merge](.agents/skills/pr-review-merge/SKILL.md).
- For a read-only PR review, use the shared workflow's isolated snapshot and
  mise rules. Use [code-reviewer](.agents/skills/code-reviewer/SKILL.md) only
  for analysis and feedback. Report findings only.
- For a status query, use the shared workflow alone and report the requested status.

Report each target's acceptance and remaining coverage separately. A blocked
review cannot support a claim that the PR has no defects.

## Build & Run

Use mise for all repository Go and golangci-lint commands, including scripts,
non-interactive shells, targeted tests, race tests, and verification runs.
Run `mise run <task>` or `mise exec -- <command>` from the repository root;
do not rely on the shell's bare `go`/`golangci-lint`, hardcode installed tool
paths or `GOROOT`, or fall back to a different toolchain. `.mise.toml` is the
source of truth for tool versions; use `mise install` if they are missing.
When upgrading Go, keep `.mise.toml` aligned with `go.mod`. Check the minimum
build version against `go.mod` and the development toolchain against `.mise.toml`
in `README.md`, `README.tw.md`, and `AGENTS.md`. Update the version in
`.github/workflows/ci.yml`, `release.yml` and `test-baseline.yml`, in
`scripts/test-baseline.py` and in the tests that pin it. Run
`git grep -n '<old version>'` and account for every remaining match.
`GOTOOLCHAIN=local` prevents Go from silently switching away from mise's version.
Preserve the operator's Go/build/lint caches and `GOTMPDIR`.

```bash
mise run build                          # Build binary
mise run run -- [prompt]                 # Run directly; CLI flags also pass through
mise run vet                            # Static analysis
mise run test                           # Run tests
mise run lint                           # Required lint gate for code changes
mise exec -- go test -p 2 ./internal/inspect -run TestBindReadTarget
```

The project defaults to `GOMAXPROCS=4`; Go build/test/vet tasks retain `-p 2`.
Parallel test execution (`-parallel`) within packages must be strictly bounded
by the CPU count (`runtime.NumCPU()`, `nproc`, or at most `GOMAXPROCS=4`) to
prevent memory saturation.
Run heavyweight validation tasks sequentially, not as parallel mise tasks.

### Codex build-cache lifecycle

- Preserve configured cache locations and reusable dependency artifacts. Remove
  obsolete Hufu build/test artifacts and abandoned work directories during
  development; preserving caches does not mean retaining every project revision.
- Record allocated `GOCACHE`, `GOTMPDIR`, and task scratch sizes before validation
  and after each implementation phase. Use 2 GiB as the default retained budget
  for task-specific build artifacts, separate from the 512 MiB scratch budget.
  If growth exceeds that budget, inspect and remove obsolete project outputs
  before starting another heavyweight command; account for necessary dependency
  builds separately rather than deleting reusable dependencies.
- Group edits before validation and reuse completed checks for unchanged source
  and settings. Reuse a baseline checkout and binary for the same revision;
  changing absolute checkout paths can create additional Go cache variants.
- Keep only needed current normal/race project outputs and one active baseline.
  Identify disposable cache entries by project/output provenance; timestamps
  alone do not establish ownership in a shared cache. Do not routinely run
  `go clean -cache` or `go clean -modcache`, or change cache paths/build flags as
  a space workaround.
- After a failed, cancelled, or interrupted command, check for its surviving
  processes and work directories. Once consumers exit, remove its exact owned
  leftovers, including those under configured `GOTMPDIR`. Recheck on resumption.
- At phase completion and handoff, remove superseded owned binaries, logs,
  checkouts, and cache outputs, preserving recovery evidence and deliverables.
  Report cache growth, cleanup, and any necessary retained large artifacts.

## Bug-fix acceptance

- For bug fixes and behavior changes, define the failing trigger, expected
  outcome, affected boundary, and completion evidence before implementation.
  Follow the [fix evidence workflow](docs/reference/fix-evidence.md).
- For new and existing bug reports, focus acceptance on preventing recurrence.
  Use available historical evidence. Missing logs, submissions or workspaces
  alone do not block closure. Document gaps and leave unproven historical
  causes unresolved. Demonstrate the failure and the corrected behavior with
  a redacted fixture, a synthetic case or a fresh run at the affected boundary.
  Diagnostic improvements alone cannot establish a fix.
- Recovering old data or resuming a particular run requires an explicit request.
  Preserve existing evidence and all required live checks. When the feature
  under test is persistence, data integrity or recovery, verify those guarantees
  even if the original workspace is unavailable.
- Cover the observed failure and relevant failure class before broad checks.
  For long workflows, include bounded repair, partial progress, restart/reuse,
  cancellation and data preservation where applicable. Reuse passed checks for
  unchanged code; retain all required project gates.
- When the same workflow fails again after a claimed fix, revisit the acceptance
  boundary, evidence and recovery design before another patch or full rerun.
  More retries, weaker validation, or one successful probe are not completion
  evidence for the entire workflow.
- Report source validation, bounded probes and full-target acceptance separately.
  Non-documentation PRs must include the structured fix evidence block described
  in the reference; CI checks its consistency, not the truth of an RCA.

## Required Validation

Any task that modifies Go source code, tests, or other code must run:

```bash
mise run lint
```

The command must complete successfully with no errors before the task is considered complete. If it reports errors, fix them and rerun the command; do not stop with known lint failures. Documentation-only changes do not require this code lint gate.

- Before Go validation, check free space on the filesystems containing the
  configured `GOTMPDIR`, `GOCACHE`, and `GOMODCACHE`, as well as `/tmp`.
  Free space in `/tmp` does not protect a full build-cache volume. Preserve
  configured paths and shared caches; resolve capacity before starting builds.
- Before restarting a quiet, low-CPU validation job, check `/proc/pressure/io`
  and the job's read-byte progress. A regular-file read can wait under I/O
  pressure; keep one validation owner instead of repeatedly restarting it.

## Documentation and Temporary Files

- Never commit files under `docs/tmp/`; it is gitignored scratch space and is not part of the documentation authority chain.
- If material from `docs/tmp/` must be retained in version control, move it to the appropriate permanent `docs/` lifecycle directory (for example, `docs/archive/implementation-plans/`) before staging it.
- The pre-commit configuration rejects staged additions, modifications, and renames into `docs/tmp/`; deletions and renames out of that directory remain allowed.

### Short paths for Unix socket tests

- Check the complete socket pathname in bytes, including the temporary root,
  generated directory name, and socket suffix. Linux pathname Unix sockets allow
  at most 107 bytes; `bind: invalid argument` can indicate an overlong path.
- In Go 1.27, `t.TempDir()` uses `GOTMPDIR` when set and includes the test name.
  Setting `TMPDIR` alone does not shorten those paths. Preserve configured
  `GOTMPDIR` and build caches. For socket fixtures, use a short directory from
  `os.MkdirTemp(os.TempDir(), "tb-")` under the private task `TMPDIR`, register
  `t.Cleanup`, and close socket/process consumers before removing the directory.
  Reuse `terminalBrokerTestWorkspace` for terminal broker tests.
- For PTY fixture HOME and workspaces, reuse `ptyTestDir`; also isolate the
  child process's working directory so project `hufu.yaml` cannot select real
  providers. Wait for a local fixture's readiness instead of a startup sleep.
- Fix the fixture instead of renaming tests, skipping failures, or retrying the
  same long path. Reviewing an immutable Git snapshot still runs that revision's
  fixtures; record its test failure in the review evidence rather than changing
  the snapshot or treating a working-tree fix as proof that it passed.

### Test conventions (internal/team)

- Name test files and functions after the behaviour under test, never after a
  ticket, work package, phase, or RCA number. Put a test next to the existing
  file for its subject instead of opening a scenario file per change.
- Build coordinators with `newTestCoordinator` and script workers with
  `scriptWorker` (`coordinator_fixture_test.go`). Do not add `&Coordinator{...}`
  literals or one-off `fantasy.Agent` fakes when the fixture is sufficient; set
  extra fields on the returned coordinator instead.
- Characterization tests written to guard a refactor are removed once the
  refactor lands and the behaviour has a behaviour-named test.
- Prefer one table-driven test per function over one test per case; assert on
  classes, statuses, and sentinel errors rather than exact message text.
- Keep test files under 800 lines, like source files. `terminal_session_test.go`,
  `runtime_workflow_test.go`, `worker_memory_ingestion_test.go` and
  `execution_contract_test.go` predate this rule: split them when they are next
  changed substantially, and do not add new files over the limit.

## Core / Agent-Team Boundary

- `cmd/hufu/` and `internal/**` are team-neutral runtime code. Do not introduce branches on a concrete team name or add a core flag, coordinator field, recovery rule, action-provider behavior, or filesystem policy solely for one agent team.
- Team-specific prompts, capabilities, workflow, acceptance, and action providers belong under `.agent-teams/<team>/`.
- Do not add per-team executables under `cmd/`, `bin/`, or `scripts/`. If a team appears to require a dedicated launcher or pre-runtime isolation mechanism, stop and obtain an explicit architecture decision instead of creating one implicitly.
- Change Hufu core only for a reusable, team-agnostic capability with an explicit product requirement and team-independent tests.
- Before completing a team-specific change, inspect `git diff -- cmd/hufu internal` and remove any newly introduced team-name branch or policy leakage.

### Model-Generated Structured Task Inputs

- When natural-language task descriptions determine execution scope, targets, filters, constraints, routing, or action parameters, use an LLM-backed structured-output resolver to translate the request into a schema-validated typed object.
- Do not interpret task prose with regular expressions, keyword tables, language-specific phrases, or other hard-coded semantic parsing in deterministic code or action providers.
- Keep responsibilities separate: the model interprets meaning, the schema defines the permitted data contract, and deterministic code validates and executes only the resulting structured object.
- Deterministic fallback code must not guess the user's intent. If model resolution is unavailable, ambiguous, invalid, or returns no value, use an explicitly declared safe default, request clarification, or fail closed as appropriate to the task's risk.
- Treat model output as untrusted data. Reject values that violate the schema, authorization boundary, resource limits, or cross-field invariants before any action executes.
- Keep domain-specific structured-input vocabulary and semantic guidance with the owning agent team, not in `cmd/hufu/` or `internal/**`.
- Declare every fixed vocabulary in a tool parameter (statuses, actions, kinds, severities) as a lowercase or snake_case `enum`, with no two values differing only in case. `tools.CanonicalToolArgumentCase` then folds a model's letter case automatically (`"BLOCKED"` → `"blocked"`) before validation. Do not write a hand-rolled exact `switch` on a model string without an enum or an explicit `strings.ToLower`.
- Team prompts must name the exact values the receiving tool accepts (for example `submit_result` status `blocked`, not `BLOCKED: <reason>`); case folding cannot map synonyms such as PASS→success or BLOCKER→error.

### Runtime-Owned Deterministic Result Data

- Bind data already determined by verified native actions or accepted task results in the runtime. Do not require a model to copy or reconstruct receipts, resolved scope, test diagnostics, source payloads, IDs, or hashes in `submit_result`; the model supplies semantic judgments and decisions.
- Use `x-hufu-runtime-inputs` for receipt-verified native outputs and `x-hufu-evidence-inputs` with `runtime_owned: true` for accepted source arrays. Keep concrete field bindings in the team's schema. See [result contract extensions](docs/reference/agent-format.md#收據驗證的-native-結果欄位).
- Omit runtime-owned fields from the model-facing submission schema, prompts, and repair examples. Reject model-supplied values for those fields even when identical; assemble them from authorized sources before validating, hashing, and storing the complete canonical payload.
- Verify source identity, current run, frozen input snapshot, receipts, and schema at binding time. Reject missing, stale, or mismatched sources; replay must validate the stored binding rather than rebuild historical results from newer outputs.
- Keep complete canonical receipts and diagnostics in storage. Compact model-facing summaries must not replace or truncate durable evidence. Track execution completion separately from outcome: a completed test command with `passed: false` remains valid review evidence, while acceptance follows the declared contract.
- When changing these contracts, verify model submission without deterministic fields, rejection of overrides and invalid sources, and exact receipt preservation through persistence and replay for both local and external submission paths.
- Keep semantic claims in one model-authored location. Use `x-hufu-result-projections` for envelope copies and invariant-bound severity; update schema, prompts and repair examples together. Never erase findings, lower severity or change a judgment to satisfy formatting.
- When both local gates are required, run `mise run test-combined` once on the
  clean candidate. It runs fresh contracts first, then the remaining full tests
  with the same environment. Record both results. A contract failure also fails
  the full suite. A remaining failure leaves a passed contract gate intact.
  Keep standalone `test-contracts` and `test` for individual checks. Run race,
  different build tags or changed inputs separately. Never reuse a partial run.
- Contract changes require running the local offline workflow regression gate (`mise run test-contracts`), including empty/mixed sources, rejected submissions, bounded repair and replay; in CI, all of those contract suites are covered by `cgo-free` on the pull request and by `test` + `integration` (via `scripts/testlayers` under `-race`) on the push to `main`, without a separate duplicate `contracts` job. Schema-only validation is insufficient evidence of a working handoff.
- Diagnose repeated failures from the exact task/attempt and rejection before retrying. Preserve completed work for result-only repair. For schema drift, preview controlled contract recovery; never edit historical receipts/checkpoints or bypass the ordinary resume policy check.

### Check the model submission boundary

Compare the tool schema sent to the provider with canonical validation after
binding. Document where constraints lost in projection are enforced. Derive
known key sets and counts from verified inputs in the owning team or runtime.
Keep semantic judgments with the model.

For a changed constraint, exercise the affected submission or handoff. Include
a bad model field alongside a valid runtime binding and a control with an
invalid source. Check the rejection path and owner, distinguish omitted from
rejected calls, and verify any allowed correction preserves accepted evidence
without repeating completed work. Include restart and replay when applicable.

Check the first request, not only the repair prompt. Every limit that
validation enforces and the runtime already knows must reach the model before
its first submission: lengths, required keys, allowed values, derived status,
assigned IDs and the contracts that are due. Put it in the schema description
or a runtime-built prompt section. Ask for text shorter than the hard limit.
Assert on the request sent to the provider. A valid first submission that
still needs a repair turn is a defect in the request.

## Core Mandates for Agents

1. **Always Write Unit Tests:** Whenever you modify existing code or implement a new feature, you **MUST** write or update the corresponding unit tests to verify your changes. A task is considered incomplete without passing tests.
2. **Prioritize Readability:** Code should be idiomatic, clear, and well-documented.
3. **Follow Workspace Standards:** Adhere strictly to the established architectural patterns and conventions defined in `AGENTS.md` and related documentation.

## Hufu Development Invariants

These rules apply when modifying Hufu's Go source code. They capture cross-cutting
execution contracts that are easy to break with an apparently local change.

- **Treat `Coordinator` as a state machine.** Runtime state, typed results,
  execution receipts, verification, and acceptance gates are authoritative;
  model prose is not.
- **Use canonical state transitions.** Do not mutate task status or result
  fields directly when an existing transition/API exists. Preserve checkpoint,
  task-journal, event, and status-projection updates together.
- **Occurrence lease ordering.** Opening a task attempt lease (`setCurrentTaskAttempt`)
  MUST occur *after* committing a state transition (`CommitTaskTransition` /
  `commitTaskTransitionFromCurrent`), never before. Transition commits bump
  `OccurrenceRevision` and revoke existing leases; acquiring the lease before
  committing will cause the transition commit to immediately invalidate the new
  lease, breaking subsequent `submit_result` calls with protocol errors.
- **Bind verification to durable contracts.** Invariant gates, scopes, and
  verification must evaluate the durable `TodoItem` contract, not transient
  scheduler definitions. Result-only repairs must rehydrate the runtime-owned
  workset scope from the durable occurrence (and clone it) to prevent evaluating
  against an empty path set or mutating checkpointed bindings.
- **Propagate lifecycle changes everywhere.** A new task, workflow, status, or
  lifecycle event must be traced through the event store/reducer, session
  persistence, task journal, CLI display, JSON output, reports, TUI reporter,
  and tests.
- **Trace every execution path before changing coordinator behavior.** Check
  normal workers, direct agents, extra-model execution, sidecar tasks,
  runtime actions, fast-path routing, unattended mode, and crash-resume.
- **Subprocess lifecycle and OS thread affinity.** When spawning child processes
  with Linux `SysProcAttr.Pdeathsig`, use `internal/processutil.StartAndWait` to
  pin the goroutine to its creating OS thread (`runtime.LockOSThread`) for both
  `Start` and `Wait`. The Go runtime scheduler can retire or migrate OS threads,
  which otherwise triggers `Pdeathsig` and prematurely terminates subprocesses.
- **Drain asynchronous routines on teardown and cancellation.** All async
  goroutines (e.g. reflexion, telemetry) must register with the coordinator's
  lifecycle `sync.WaitGroup` and be fully drained in `Close()` before tearing down
  event or context stores. Scheduler cancellation must drain in-progress tasks
  without triggering downstream DAG routes.
- **Keep tool authorization centralized.** Do not bypass policy gates,
  capability checks, denied-tool checks, or phase restrictions from a special
  execution path.
- **Treat closed tool sequences as contracts.** Preflight the concrete agent
  tool set before starting a worker. Do not add exploratory calls, hidden
  retries, alternate tools, or post-submit calls outside the declared
  sequence. Expected non-zero exit codes must be declared explicitly.
- **Centralize recovery decisions.** Route failure classification, retry,
  repair, reconciliation, and anti-thrashing through the existing recovery
  machinery. Do not add local retry loops that can replay side effects.
- **Fingerprint circuit breakers by stable category.** Classification of
  repeated model failures (e.g. `submit_result` loops) must derive from stable
  rejection categories, not raw error messages, JSON paths, or invariant IDs
  that an LLM can tweak to evade retry budgets.
- **Keep protocol repair side-effect free.** Repair may fix result, schema, or
  argument state, but must not silently replay a completed external or
  infrastructure mutation. Preserve the original transcript and receipt.
- **Fence rejected results that re-enter a repair prompt.** Result-only repair
  restates the worker's last rejected `submit_result` arguments (redacted;
  receipts keep a placeholder), because without them the repair turn has
  nothing to restate. A tool call becomes user-prompt text there, so wrap it
  with `fenceUntrusted` and label it as data. Failure classification and
  failure summaries still exclude model-controlled arguments.
- **Preserve receipt immutability across redaction.** Runtime outputs are
  normalized, redacted, and hashed at `CanonicalizeRuntimeOutputs`. Subsequent
  persistence sinks (session persistence, event payloads, task transitions)
  must NOT re-apply process-level redaction policies that rewrite canonical
  outputs when the learned-secret set grows, which would invalidate receipt hashes.
- **Scope event idempotency keys to session branch.** Event store idempotency
  keys must include the session branch ID (`branch_id + key`), preventing
  independent sibling or fork branches from colliding or suppressing each
  other's events.
- **Do not infer success from output.** A task or run is successful only after
  its typed result, objective verifier, receipt, and the applicable evidence or
  acceptance checks pass. Otherwise report `partial`, `blocked`, or another
  truthful non-success status. Presentation layers (TUI, summaries, reports)
  must never synthesize terminal states.
- **Check output limits on every changed model path.** For workers, direct
  agents, extra models and sidecars, test the same usable-looking response
  with both `stop` and `length`. On `length`, never accept the text as a
  complete result or execute a partial tool call. Discard sidecar output that
  must be complete. Keep a worker's partial text in its transcript, marked
  incomplete. Retain usage and completed receipts, and exercise the existing
  fallback or repair without replaying work. Check the downstream consumer.
  A role that submits a structured result declares its reasoning effort or
  inherits it from the team configuration.
- **Fail-closed unattended rollback.** Unattended acceptance failure must never
  default to destructive commands (e.g. `git reset --hard`). Rollback requires an
  explicitly configured `rollback:` command in team configuration; without it,
  Hufu fails closed without mutating user work.
- **Isolate static analysis for reviews.** Tools analyzing Git revisions or
  commit ranges must execute against an isolated archive snapshot (`git archive`),
  never against the live dirty working tree. Qualified symbols must resolve
  across imports, dependencies, and standard library catalogs before flagging
  missing symbols.
- **Keep Hufu core integration-independent.** Do not hardcode Pilot paths,
  commands, inventory names, action schemas, or consumer-specific worker names
  in `internal/`. Use generic workflow and `ActionProvider` interfaces.
- **Keep Hufu core consumer/team-independent.** Put a specific team's prompts,
  output formats, commands, acceptance criteria, and workflow rules in team
  configuration or its `verify`/`acceptance` contract. Modify runtime only
  when the same issue is demonstrably shared by multiple independent consumers.
- **Protect persistence and artifacts.** Use atomic persistence and existing
  locking mechanisms. Artifact references are opaque/content-addressed IDs,
  not Todo IDs or arbitrary filesystem paths. Redact secrets before writing
  subprocess output, audit logs, transcripts, receipts, reports, or sessions.
- **Test runtime changes at the contract boundary.** Add tests for parsing,
  policy and capability enforcement, plus a lifecycle/integration path covering
  failure, verification, and resume behavior. Run the full required validation
  commands before handing off the change.

### Additional implementation constraints

- Use `evidence_from` for earlier batches. Keep `depends_on` within the batch.
- Apply the attempt's artifact policy to implicit tools. Trust only sealed
  runtime markers for workspace access.
- Decode double-encoded JSON arrays in `submit_result` or reject them. Never
  hide their findings in a summary.
- Clone retained `bytes.Buffer.Bytes()` slices before resetting the buffer.
- Keep secret learning selective. A credential-like key can accompany a
  source identifier or expression. Preserve key-based redaction.

### Redaction rule changes

- For every change to `internal/utils/redact*`, add cases in both directions
  to the same test: text that must stay visible and a nearby credential that
  must still be masked. Include the reported input and the shapes the new
  exemption could let through. For comparison expressions, vary spacing,
  nested assignments and credential names ending in `Key` (see #332 and #343).
- Decide from the match itself. Do not infer from the surrounding text
  whether a match is a setting or a citation; see
  [ADR 0009](docs/adr/0009-source-locations-in-credential-redaction.md).
  When the match cannot be told apart safely, keep masking and guide the
  model to describe the code instead of quoting it.
- Run plain text and JSON with fresh learner state. Keep one accepted and one
  rejected submission through the affected team's result boundary; cover the
  remaining shapes in unit tests.
- A second commit that reverses part of the first is a signal to stop and
  narrow the rule, not to add another context check.

## Security & Tooling Standards

### 1. Agent Tool Trust (Implicit Allowlist)

**Specification:** The `tools` field in an agent's `.md` definition file is considered a **trusted configuration**.
- Any tool listed in the agent's Markdown file is automatically added to that agent's **explicit allowlist**.
- Tools in this implicit allowlist **bypass** the global `team.yaml` restrictions and will not prompt the user for permission.
- This allows for fine-grained, agent-specific capabilities while maintaining global safety defaults.

### 2. Go Tool Restrictions

- **Golang**: The model-facing `golang` tool filters packages such as `os`, `os/exec`, `net`, `syscall`, and `unsafe` in its Yaegi interpreter.

### 3. Bash Tool Security

- `--rbash` flag enables restricted bash mode
- `--no-net` blocks network access for agent subprocesses
- `--force-mcp` disables built-in execution/network tools (bash, sudo, ssh, golang, download, fetch, agentic_fetch), forcing use of MCP servers
- `--direnv` loads `.envrc`/`.env` environment files
- Dangerous commands (curl, wget, sudo, apt, etc.) are blocked by default

### 4. No Hardcoded Sensitive Information in Tracked Files

**Specification:** Tracked configuration files must never contain environment-specific identifiers. Only generic, universal values are allowed.

- **Applies to:** `hufu.yaml`, `~/.config/hufu/hufu.yaml` (local-only), `team.yaml`, agent `.md` frontmatter, Go source defaults in `internal/config/`, example configs, CI workflows, documentation.
- **Forbidden categories:**
  - **IPs:** Private IPv4 (`10.x`, `172.16-31.x`, `192.168.x`), public IPs
  - **API keys / tokens in config values:** `sk-xxx`, raw tokens; env-var refs like `$OPENAI_API_KEY` in config are allowed
  - **Embedded secrets:** `password=xxx`, `secret=xxx` in connection strings; env-var refs are allowed
  - **Internal hostnames:** e.g. `mycompany.okta.com`, `vpn-gateway.local`, `dc01.corp`
  - **Custom ports on specific hosts:** e.g. `:5432`, `:6379`, `:11434` when combined with a non-generic host
  - **Non-standard cloud endpoints:** e.g. `mycompany.cognitiveservices.azure.com`; standard public endpoints like `api.openai.com` are allowed
- **Allowed values:**
  - `localhost`, `127.0.0.1`, `0.0.0.0`
  - Default ports with generic hosts (e.g., `ollama:11434`, `api.openai.com`, `github.com`)
  - Env-var placeholders in config: `$OLLAMA_HOST`, `${PROVIDER_URL}`, `$DB_PASS`
  - GitHub Actions `secrets.GITHUB_TOKEN` syntax in CI workflows
- **Even commented-out values are forbidden** — git history preserves them forever. If a temporary override is needed, put it in a gitignored `hufu.yaml` override or an env var.
- **Verification before commit (config files only):**

  ```bash
  # Check for IPs
  git grep -nE '([0-9]{1,3}\.){3}[0-9]{1,3}' -- '*.yaml' '*.yml' '*.toml' '*.json' '*.env*'
  # Check for common secret patterns (excluding env-var references)
  git grep -nEi 'sk-[0-9a-zA-Z]{20,}|password\s*=\s*["'\''][^$][^'\''"]*|secret\s*=\s*["'\''][^$]' -- '*.yaml' '*.yml' '*.toml' '*.json' '*.env*'
  ```

  Both must return zero hits in config files. Test fixtures (`*_test.go`) and educational examples in tool description strings are exempt — they reference IPs as test data or anti-pattern examples, not as live configuration.

## Reusing local validation for a Draft PR

On a trusted clean branch with live `origin/main` available, run
`mise run validation-status` to inspect local evidence and `mise run validate`
to complete missing checks. Use `mise run validate -- --force` to rerun.
When Go tests are selected or the regression map changed, it runs
`mise run test-maps` first. That check takes seconds once the test binary is
built and fails when a renamed test is still named in
`docs/reference/hufu-pr-offline-regression.md`; run it alone after renaming a
test or subtest.
See [the handoff rules](.agents/skills/hufu-pr-workflow/SKILL.md#本機驗證交接)
for trust, scope and examples. Keep change-specific focused, race, integration
and external acceptance checks. If the tool is missing or cannot verify inputs,
use the standalone gates above. Local records never establish CI or independent
review.
