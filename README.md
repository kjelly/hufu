# hufu

`hufu` is a command-line tool written in Go that coordinates teams of multiple LLM agents (via Ollama), enabling them to work together on complex tasks through division of labor. Teams are discovered by name from configured search paths, and a single prompt can switch between multiple teams or invoke specific agents directly.

- **Module**: `github.com/kjelly/hufu`
- **Minimum Go version to build**: 1.27.5 ([`go.mod`](go.mod))
- **Development Go toolchain**: 1.27.5 ([`.mise.toml`](.mise.toml))
- **CLI framework**: [cobra](https://github.com/spf13/cobra)
- **LLM framework**: [charm.land/fantasy](https://charm.land/fantasy)
- **MCP client**: [github.com/mark3labs/mcp-go](https://github.com/mark3labs/mcp-go)

---

## Table of Contents

- [Features](#features)
- [Installation & Build](#installation--build)
- [Quick Start](#quick-start)
- [Standalone bounded decisions](#standalone-bounded-decisions)
- [CLI Flags Reference](#cli-flags-reference)
- [Prompt Syntax](#prompt-syntax)
- [Interactive Mode](#interactive-mode)
- [Team Configuration](#team-configuration)
- [Agent .md File Format](#agent-md-file-format)
- [MaxSteps Priority](#maxsteps-priority)
- [Team Directory Structure](#team-directory-structure)
- [Skills System](#skills-system)
- [Workspace Layout](#workspace-layout)
- [Memory System (RAG)](#memory-system-rag)
- [MCP Configuration](#mcp-configuration)
- [Multi-Provider Support](#multi-provider-support)
- [Sidecar System](#sidecar-system)
- [Guard System](#guard-system)
- [Worker Tools Reference](#worker-tools-reference)
- [Signal Handling](#signal-handling)
- [Loop Detection](#loop-detection)
- [Session Management](#session-management)
- [TUI Mode](#tui-mode)
- [Dry Run Mode](#dry-run-mode)
- [Plan-First Mode](#plan-first-mode)
- [Report Generation](#report-generation)
- [Idle Warning](#idle-warning)
- [Configuration File (hufu.yaml)](#configuration-file-hufuyaml)
- [Defaults Reference](#defaults-reference)

---

## Features

- 🤖 **Multi-Agent Collaboration** — Coordinator delegates tasks to workers, automatically orchestrating multi-round conversations
- 🔄 **Multi-Team Switching** — Switch between different teams or invoke specific agents in a single prompt
- 🧠 **Long-Term Memory** — Canonical SQLite memory, retrieved by exact and FTS5 search plus an optional Ollama semantic lane, is compiled into agent prompts within the context budget
- 🛠️ **18 Worker Tools** — Covering bash, file operations, remote execution, code interpreters, random, math, and more
- 🔌 **MCP Integration** — Supports local and remote MCP servers to extend agent capabilities
- 📋 **Skills System** — Reusable skill definitions, shareable across teams, with automatic skill detection
- 🎯 **Sidecar System** — Lightweight auxiliary LLM for skill matching and guard review
- 🛡️ **Guard System** — Rule-based output review (e.g., require tests, no profanity)
- ⚡ **Signal Control** — Ctrl+C for graceful shutdown, Ctrl+Z to inject additional prompts
- 📺 **TUI Mode** — Real-time Bubble Tea terminal UI for task tracking
- 🖥️ **PTY Handoff (experimental)** — Opt-in interactive terminal sessions with exclusive local human takeover
- 🔍 **Dry Run Mode** — Preview execution plan without running agents
- 📝 **Plan-First Mode** — Require agents to submit plans before execution
- 📊 **Report Generation** — Full execution report as markdown
- 🌐 **SSH Tool** — Enhanced with session management, error diagnostics, SCP support, SSH config integration, connection reuse, and audit logging
- ⚖️ **Multi-Model Judge** — Pick the best of N worker results via `--judge-model`
- 🎭 **Skeptic** — Challenge a single result before acceptance with adversarial verification
- 📈 **Escalation on Retry** — Automatically escalate to a stronger model when retries are needed
- 🔄 **DAG Task Scheduling** — Declare `on_failure` loops and `verify` commands for non-LLM task verification
- 🪞 **Reflexion** — Structured failure hints inform retries with deterministic local fallback
- 📓 **Task Journal** — Durable per-task results persisted to the `task_journal` table in `<control-root>/runtime.sqlite`
- 🔎 **Read-only Inspector** — Correlate canonical run, task, evidence, context, trace, and replay metadata without executing runtime behavior
- 🗂️ **Managed Workspaces** — Keep durable control state outside the subject repository, with explicit migration, trash, recovery, and garbage collection

---

## Installation & Build

Install [mise](https://mise.jdx.dev/getting-started.html), then run these commands
from the repository root. `.mise.toml` pins Go and golangci-lint; use
`mise exec -- <command>` for other Go tooling, including non-interactive shells.

```bash
# Install the pinned development tools
mise install

# Build binary
mise run build

# Run directly, with Hufu Git revision embedded at build time
mise run run -- [prompt]

# Validation (run sequentially)
mise run test
mise run vet
mise run lint
```

Local lint uses Python 3 to share a lock across linked Git worktrees, even when
their `TMPDIR` values differ. `mise run lint` checks the core and each team in
sequence. Run `mise run lint-core` for the core or `mise run lint-hufu-dev`
for a single team. `mise tasks` lists the available lint tasks.

---

### Hufu version in execution records

Each run records `hufu_build` in `runtime.sqlite`'s `run_started` event.
The version includes the release or development version, Git revision, dirty
state (when known), Go version, and identity source. Task inspection, execution
telemetry, JSON output, and saved run reports expose the recorded identity.
Resuming with another Hufu version preserves earlier runs; old records without
version metadata remain unknown.

For development, run from the Hufu repository root:

```bash
mise run run -- run --team my-team -- "your task"
mise run run -- version
# Equivalent explicit invocation:
mise exec -- go run -buildvcs=true -p 2 ./cmd/hufu run --team my-team -- "your task"
```

For repeated use, build once with `mise run build`, then use
`./hufu run --team my-team -- "your task"` and `./hufu version`.
Rebuild after source changes. Released binaries carry the release version too.

Plain `mise exec -- go run -p 2 ./cmd/hufu ...` also records a version:
when embedded VCS data is absent, Hufu observes its own verified source checkout
at startup and labels the source `runtime_git`. This is an observation at startup,
not a build-time snapshot. It never uses the subject project's current directory.
If the source checkout is unavailable, Git lookup fails, or source paths are
trimmed, revision and dirty state remain unknown. Prefer `-buildvcs=true` for
reliable build-time provenance. A dirty commit identifies the base revision and
uncommitted state, not the exact contents of those changes.

## Quick Start

For a standard coding team, create one YAML file:

```bash
hufu team create dev --preset coding-reviewed --single-file --model ollama/qwen3:8b
hufu team validate .agent-teams/dev
hufu list dev
```

The generated `team.yaml` contains `preset: coding-reviewed` and the explicit
model. Team Presets (`coding-single`, `coding-reviewed`, `research`, `safe-ops`)
expand in memory; no agent Markdown files are generated in this mode. Add
Markdown agents with different names for advanced contracts. All same-name
collisions are errors; `--force` does not replace manifest members. Existing
create defaults stay unchanged. A reviewed preset supplies a reviewer but does
not impose execution order or an objective review gate. Helper and runtime
permissions retain their existing behavior; a preset name is not an OS sandbox.
`safe-ops` still needs its existing reconciliation/recovery constraints to pass lint.

For a custom roster, author `team.yaml` with inline workers instead:

```yaml
agents:
  architect: readonly
  coder:
    preset: coding
    instructions: Implement the change, run tests, and report the result.
  reviewer: review
```

Each worker needs an Agent Preset (`readonly`, `coding`, `review`, `research`,
`writer`, or `ops`). You can combine inline workers, a Team Preset, and Markdown
members when their names differ. Use Markdown for a custom coordinator or
advanced contracts. Inline tools add to Preset grants; deny wins and an empty
final grant is rejected. Inline templates use manifest vars, before automatic
roster variables exist. See the [inline worker reference](docs/reference/agent-format.md#inline-worker).

### 0. Try it in 4 commands (no config)

```bash
# 1. Check that everything is wired up
hufu doctor

# 2. Use the built-in default team (no .agent-teams/ directory required)
hufu run --default --model ollama/qwen3:8b -- "say hello"

# 3. Scaffold your own team (creates .agent-teams/my-team/ with helper.md)
hufu init my-team --model ollama/qwen3:8b

# 4. Run a task with that team
hufu run --team my-team -- "review this codebase"
```

For repeated runs, add a named profile to `hufu.yaml`:

```yaml
profiles:
  coding:
    team: my-team
```

Then use `hufu run --profile coding -- "implement the feature"`. A run with a
TTY can open the team picker when no team is named; scripts should pass
`--team` or a profile that names the team. The root `hufu [prompt]` invocation
is compatibility syntax. Every command that accepts `--agent-team` also accepts
`--team`, including the root command, `chat`, `resume`, `retry`, and `reconcile`.

Execution commands print the same diagnostic identity lines to stderr:
`Invocation ID: inv-...` and `Run ID: run-... (team: ...)`. Each execution,
including resume, retry, reconcile, and each chat turn, has its own invocation
identity. These lines remain available with `--quiet` or `--no-summary` and do
not mix with the final answer on stdout. `run`, `decide`, and `resume` also
support `--event-format jsonl` for `invocation_identity` and `run_identity`
events. Read-only resume previews do not allocate an execution identity.

An interactive exploratory run can deliver an answer without an acceptance
contract. In a terminal, Hufu prints an explicit unverified warning and exits
successfully once the response is delivered; the persisted run remains
`unverified` with `goal_satisfied: false` and a canonical exit code of 7.
Non-terminal, `--quiet`, `--output json`, `--unattended`, and strict-verification
runs retain a nonzero process exit until the goal is verified. Automation
should use a team with an objective `acceptance:` contract rather than treating
an exploratory answer as verified work.

To make each task's explicit deliverables part of acceptance, use
`hufu run --team my-team --request-acceptance -- "your task"`. The runtime
freezes model-extracted requirements and checks actual execution evidence at
completion. See [per-request runtime acceptance](docs/reference/request-acceptance.md)
for configuration, evidence rules, and semantic-review limits.

Other useful commands:
```bash
hufu list              # show all discoverable teams and their agents
hufu list my-team      # show one team in detail
hufu chat --agent-team my-team  # interactive REPL with that team
hufu chat --default    # interactive REPL with the built-in team
hufu chat --agent-team my-team --ui chat  # full-screen chat-first TUI
hufu workspace path                            # print the active managed control root
hufu inspect run run-123                       # inspect persisted run facts
hufu inspect cost run-123                      # inspect generation-cost projection
hufu inspect control-decisions --all-branches  # runtime control decision statistics and recorded transports
hufu inspect semantic-retrieval run-123        # semantic memory routes, fallbacks, latency
```

### 1. Start Ollama

Ensure Ollama is running at the default address:

```bash
ollama serve
```

### 2. Create a Team

Create an `.agent-teams/` directory in your project root and add a team definition:

```bash
mkdir -p .agent-teams/my-team
```

Create `team.yaml` (optional — the directory name is used as the team name when the file is absent). Team manifests can use the versioned `hufu.io/v1alpha1` schema (shown below, and used by every bundled team under `.agent-teams/`) or the older flat schema with no `apiVersion`; both are fully supported and use identical field names — see [docs/archive/implementation-plans/team-schema-versioning.md](docs/archive/implementation-plans/team-schema-versioning.md) for the full schema and a `hufu team migrate --dry-run` command that converts a flat team.yaml for you:

```yaml
apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: my-team
spec:
  description: "My development team"
  model: ollama/qwen3:8b
  temperature: "0.2"
  max-tokens: "16384"
  skills: code-review,git-commit
```

For static execution constraints, use `spec.contracts` (or flat `contracts`).
The old `tasks` spelling remains readable with a deprecation warning. See
[Team manifest contracts](docs/reference/team-manifest-contracts.md) for workflow
boundaries, compatibility and `team migrate --dry-run --canonical-contracts`.

The flat schema is the same fields with no envelope:

```yaml
name: my-team
description: "My development team"
model: ollama/qwen3:8b
temperature: "0.2"
max-tokens: "16384"
skills: code-review,git-commit
```

Create `coordinator.md`:

```markdown
---
name: coordinator
description: "Task coordinator"
role: coordinator
model: ollama/qwen3:8b
---
You are the team coordinator, responsible for delegating tasks to team members and synthesizing results.
```

Create a worker agent, e.g. `developer.md`:

```markdown
---
name: developer
description: "Implementation specialist"
role: worker
tools: view,write,edit,bash,grep,glob,ls
model: ollama/qwen3:8b
---
You are a senior developer skilled at writing high-quality code.
```

#### Create a team-owned skill

Create a reusable skill under the team directory and include it from the team
or from an individual agent:

```bash
mkdir -p .agent-teams/my-team/skills/code-review
```

```markdown
<!-- .agent-teams/my-team/skills/code-review/SKILL.md -->
---
name: code-review
description: Perform a systematic code review
allowed-tools: view,grep,glob,bash
---
# Code Review

1. Inspect the relevant files with `view` and `glob`.
2. Search for risk patterns with `grep`.
3. Run the declared checks with `bash`.
4. Report findings with file locations and evidence.
```

Reference it in `team.yaml` or an agent frontmatter:

```yaml
# team.yaml
skills: code-review
```

```yaml
# developer.md frontmatter
skills: code-review
```

Team skills are discovered from `<team-dir>/skills/<skill-name>/SKILL.md`.
Project and global skill paths are also searched; see the [skill discovery
reference](docs/reference/skill-discovery.md) for precedence and promotion.

#### Add an action provider

Use a command provider for a legacy executable adapter, or use Hufu's embedded
Go runtime for a pre-written team-owned Go adapter. The Go adapter must export
`Run(context.Context, io.Reader, io.Writer) error`; it does not use `go run`:

```yaml
# team.yaml
action-providers:
  prepare-workset:
    runtime: golang
    source: ./actions/prepare-workset
    mode: trusted-static
    timeout: 300
```

```text
.agent-teams/my-team/
├── team.yaml
├── coordinator.md
├── developer.md
├── skills/
│   └── code-review/SKILL.md
└── actions/
    └── prepare-workset/main.go
```

Trusted-static Go actions may use Git, external processes, and file I/O as
part of their pre-written domain adapter. Those capabilities remain owned by
the script; Hufu core does not add a Git host capability. See the [action
provider reference](docs/reference/action-providers.md) for the request,
response, validation, provenance, and recovery contract.

An `action-catalog` turns providers into predefined actions that workers can
inspect and recommend and the coordinator can dispatch with typed arguments,
without letting a model choose the provider, side effect, or recovery. See the
[action catalog section](docs/reference/action-providers.md#action-catalog).

#### Machine-readable team requirements

Optional `requires` contracts let hufu reject contradictory teams before any
agent or workspace action. They are domain-neutral and are checked by team
loading, `hufu team validate`, `hufu doctor`, and the resolved runtime policy:

```yaml
# team.yaml
requires:
  environment: [CI_TOKEN]
  paths: [/srv/project]

# worker.md frontmatter
requires:
  tools: [bash]
  environment: [WORKER_TOKEN]
  paths: [/srv/project/artifacts]
  interactive: false
  network: true
  plan-first: true
```

The checker validates delegation references, allowed/denied tool conflicts,
required tool availability, `force-mcp`, `no-net`, unattended interaction,
plan-first, environment variables, and allowed paths. It does not infer
mandatory behavior from free-form prompts.

#### Decision authoring

Select a built-in rigor profile and, when decision formation is enabled,
declare its request contract with canonical authoring fields:

```yaml
request:
  objective: Keep the service reachable during migration.
  success-criteria:
    - id: reachable
      statement: The service remains reachable after migration.

decision:
  profile: standard
```

These read-only commands inspect the catalog and effective stage plan without
calling a provider or creating a workspace:

```bash
hufu decision profile list
hufu decision profile show standard
hufu decision plan --profile standard
```

Legacy `decision.default-profile`, `decision.request-contract`, and
`decision.routing-hints` remain accepted. Preview canonical YAML with
`hufu team migrate --dry-run --canonical-authoring <team-directory>`.

### 3. Run a Task

For browser access from a phone, tablet, or another computer, see the [personal Web console](docs/guides/personal-web.md).

```bash
# Explicit team (suitable for scripts)
go run ./cmd/hufu run --team my-team -- "Refactor the auth module"

# Named profile from hufu.yaml (the profile can select the team)
go run ./cmd/hufu run --profile coding -- "Refactor the auth module"

# With a TTY, omitting --team can open the interactive team picker
go run ./cmd/hufu run -- "Refactor the auth module"
```

---

## Standalone bounded decisions

`hufu decisionrt` explicitly invokes the small, decision-only
`DecisionPrimitive`; it is separate from the existing durable
`DecisionEngine` and the `hufu decision` commands. It does not load an agent
team, create a `DecisionRecord`, or execute the selected value as an action.

The available backends are `rule`, `sidecar`, and `systemone`. The default
`rule` backend always abstains. The `sidecar` backend requires an explicit
`--sidecar-model`; `--provider-url` defaults to the local Ollama endpoint
(`http://127.0.0.1:11434/v1`). If `--provider-api-key` is omitted, Hufu uses
`HUFU_PROVIDER_API_KEY` when set:

```bash
hufu decisionrt choice \
  --id size-policy --version v1 --purpose size-policy@v1 \
  --question "Select a size." \
  --option small=Small --option large=Large \
  --backend sidecar --sidecar-model qwen3:1b --json
```

The `systemone` backend sends the decision to a native decision model, such as
`nimble` served by Ollama 0.35 or later at `/v1/systemone`. It requires
`--systemone-model`. `--systemone-url` is the exact endpoint and defaults to
`http://127.0.0.1:11434/v1/systemone`. If `--systemone-api-key` is omitted,
Hufu uses `HUFU_SYSTEMONE_API_KEY` when set; the sidecar flags and key are not
used:

```bash
hufu decisionrt choice \
  --id route --version v1 --purpose model-route@v1 \
  --question "Select the execution class" \
  --option small="Small model" --option large="Large model" \
  --backend systemone --systemone-model nimble --json
```

A `systemone` result carries the probability of every candidate and reports
the selected probability as raw (uncalibrated) confidence, so
`--min-confidence` abstains with `low_confidence` when the model is unsure.
`--require-calibrated` always abstains for this backend, and `systemone` has
no fallback. An integer range with a single value is not supported by
`systemone`.

Each backend attempt has a 5-second default timeout, which `--timeout` can
raise to at most 60 seconds. Local decision-model latency depends on the
hardware, and a GPU host is recommended. While Ollama loads a model, the first
call can exceed the default; raise `--timeout`, warm the model with an earlier
request, or raise `OLLAMA_KEEP_ALIVE` on the server.

Use `hufu decisionrt validate`, `run`, or `backends` for JSON validation,
generic requests, and backend diagnostics. Stable exit codes distinguish the
outcomes: `0` decided, `2` invalid request/usage, `3` abstained, `4` technical
backend/runtime failure, and `5` configuration/backend unavailable.

### Runtime control decisions

Hufu separates shared decision connection settings (`decision-runtime`) from
per-point decision policy (`control-decisions`).

Configure shared inference transport once under `decision-runtime:` in
`hufu.yaml` or `team.yaml` so all `runtime_*` choices (including
`runtime_browser_page`, `runtime_judge`, `runtime_plan_review`, and the four
control points) inherit it automatically:

```yaml
decision-runtime:
  backend: systemone    # systemone | sidecar (defaults to sidecar unless systemone fields are set)
  systemone:
    endpoint: http://gpu-host:11434/v1/systemone
    model: nimble
    timeout: 20s

control-decisions:
  mode: active          # off (default) | active; applies only to the four control points
  points:
    path-reviewer: {mode: active, min-confidence: 0.95}
    agent-matcher: {backend: sidecar, timeout: 10s}   # explicit per-point transport override
```

Precedence resolves field by field as:
`point / entry override > team.yaml > ./hufu.yaml > ~/.config/hufu/hufu.yaml > default`.
`control-decisions.mode: active` applies **only** to the four control points
(`agent-matcher`, `ask-user`, `path-reviewer`, `guard-reviewer`) — it does not
switch other runtime decisions to `systemone` unless `decision-runtime` is
configured. On `active`, failures take the safe outcome without running a
second sidecar fallback inference (`shadow` is retired and rejected at load time).
Legacy top-level `control-decisions` transport keys (`backend`, `model`,
`endpoint`, `api-key-env`, `timeout`) are still normalized for compatibility
with a deprecation warning; same-layer conflicts against `decision-runtime` fail
closed. Inspect effective transports and sources with `--dry-run`,
`hufu team explain`, `hufu inspect control-decisions`, or `--report`. See
[Runtime control decisions](docs/reference/control-decisions.md).

### Semantic memory retrieval

Exact and FTS5 retrieval only match ASCII terms, so a Chinese goal cannot
reach a Chinese memory. Add a `semantic-retrieval:` block to hufu.yaml or
team.yaml to embed canonical memory with a local Ollama model:

```yaml
semantic-retrieval:
  mode: auto                       # off (default) | shadow | active | auto
  model: ollama/embeddinggemma:latest
```

`shadow` embeds and writes content-free traces without changing which
memories are selected; `active` fuses the semantic lane into shared and worker
memory ranking; `auto` uses the lane only for requests whose goal is mostly
text the lexical lane cannot read (Chinese, Japanese, Korean, Cyrillic, …) and
keeps English requests on the original lexical ranking. Requests that use the
lane fuse it with `fusion: score_normalized` by default. The model loads in the background, so a run never waits for
it, and any encoder failure falls back to exact and lexical retrieval. hufu
never pulls the model (`ollama pull embeddinggemma` first). Operate the index
with `hufu context semantic status|build|verify`; check per-task routes,
fallbacks, and latency with `hufu inspect semantic-retrieval` or the report's
Semantic Retrieval Runtime section. See
[Semantic memory retrieval](docs/reference/semantic-retrieval.md).

---

## CLI Flags Reference

| Flag | Short | Type | Default | Description |
|------|-------|------|---------|-------------|
| `--provider-url` | — | `string` | "" (hufu.yaml or `http://localhost:11434/v1`) | Ollama or OpenAI-compatible API base URL |
| `--provider-api-key` | — | `string` | "" | Provider API key |
| `--verbose` | `-v` | `bool` | `false` | Show full agent text output in real-time |
| `--workspace` | `-w` | `string` | `""` (active managed workspace) | Exact compatibility workspace override |
| `--new` | `-n` | `bool` | `false` | Archive old session and start fresh |
| `--temp` | `-t` | `bool` | `false` | Use a temporary directory as workspace |
| `--steps` | `-s` | `bool` | `false` | Pause for user confirmation before each batch of worker tasks |
| `--team`, `--agent-team` | — | `string` | `""` | Agent team name to load (equivalent spellings) |
| `--agent-team-search-path` | — | `string` | `""` | Team search paths (comma-separated), defaults to `.agent-teams/,~/.agent-teams/` |
| `--memory` | — | `bool` | `false` | Deprecated, no effect: runs always use canonical memory ([record](docs/deprecations/legacy-memory-store.md)) |
| `--memory-model` | — | `string` | `""` | Deprecated, no effect: configure the encoder in the `semantic-retrieval` block |
| `--archive-memory` | — | `bool` | `false` | Archive session summary to memory and exit |
| `--show-history` | — | `bool` | `false` | Show previous session history on resume |
| `--dry-run` | — | `bool` | `false` | LLM-free preview of skill matching and available agents (no model calls, no agent execution) |
| `--tui` | — | `bool` | `false` | Show a Bubble Tea TUI for real-time task tracking |
| `--tui-compact` | — | `bool` | `false` | Force the compact three-column TUI layout |
| `--display-mode` | — | `string` | `auto` | Status transport: `auto`, `terminal`, or `plain`; plain never emits terminal controls |
| `--theme` | — | `string` | config or `auto` | Semantic palette: `auto`, `light`, `dark`, or `mono` |
| `--display-preset` | — | `string` | config or `default` | Rendering policy: `default` or low-refresh `epaper` |
| `--no-color` | — | `bool` | `false` | Disable ANSI color; also honors `NO_COLOR` |
| `--no-spinner` | — | `bool` | `false` | Disable the waiting spinner; also honors `NO_SPINNER` |
| `--no-summary` | — | `bool` | `false` | Suppress the operator execution summary while preserving the final result and runtime behavior |
| `--enable-pty-terminal` | — | `bool` | `false` | Eagerly initialize experimental Linux/macOS PTY handoff; `pty:true` starts it automatically |
| `--rbash` | — | `bool` | `false` | Use restricted bash (rbash) for the bash tool |
| `--no-net` | — | `bool` | `false` | Block all network access for agent subprocesses |
| `--force-mcp` | — | `bool` | `false` | Force MCP mode: disable built-in execution/network tools (bash, sudo, ssh, golang, download, fetch, agentic_fetch), require MCP servers |
| `--direnv` | — | `bool` | `false` | Load `.envrc` / `.env` environment for the bash tool |
| `--think` | — | `bool` | `false` | Show coordinator decision reasoning |
| `--plan` | — | `bool` | `false` | Force plan-first mode: agents must submit plans before executing |
| `--auto-skills` | — | `bool` | `false` | Enable automatic skill detection via sidecar / LLM matching |
| `--report` | — | `bool` | `false` | Generate a full execution report as a markdown file |
| `--default` | — | `bool` | `false` | Use the built-in default team (coordinator + Helper); no `.agent-teams/` directory required (mutually exclusive with `--agent-team`). Discovers project skills from `.agents/skills/`, global skills from `~/.agents/skills/`, and respects `--skill` forced skills. |
| `--helper-tools` | — | `string` | `""` | Comma-separated extra tools for the default Helper worker when `--default` is set (e.g. `bash` or `bash,sudo,ssh`). Whitespace trimmed; empty entries dropped. Empty = baseline read-only toolset. |
| `--auto-approve` | — | `bool` | `false` | Automatically choose clearly safe `ask_user` options; dangerous or ambiguous choices still prompt the user |
| `--model` / `-m` | `-m` | `string` | `""` | Override the worker execution target only (for example `local/qwen3:8b` or `ollama/qwen3.5:27b`) |
| `--worker-model` | — | `[]string` | `nil` | Override the execution target of specific workers as `agent=target` (repeatable or comma-separated); wins over `--model` for that worker. See [Worker Model Selection](#worker-model-selection) |
| `--coordinator-model` / `-c` | `-c` | `string` | `""` | Override the coordinator's independent LLM target |
| `--context-window` | — | `int` | `0` | Explicit positive model context capacity in tokens for pre-provider admission; `0` uses provider metadata or the model registry |
| `--temperature` | — | `string` | `""` | Override sampling temperature |
| `--max-tokens` | — | `string` | `""` | Override max output tokens |
| `--top-p` | — | `string` | `""` | Override top-p value |
| `--top-k` | — | `string` | `""` | Override top-k value |
| `--sidecar-model` | — | `string` | `""` | Override the sidecar's independent LLM target |
| `--guard-model` | — | `string` | `""` | Override the guard's independent LLM target |
| `--judge-model` | — | `string` | `""` | Override the judge's independent LLM target |
| `--plan-reviewer-model` | — | `string` | `""` | Override the plan reviewer's independent LLM target |
| `--timeout` | — | `int64` | `0` | Override agent/coordinator timeout in seconds (e.g. `1800` for 30 min). `0` = use team/agent default. |
| `--graceful-wrap-up-timeout` | — | `duration` | `0` | Maximum wait after the first Ctrl+C before active work is cancelled. `0` uses 15 minutes, or `--timeout + 1m` when that is longer. Accepts values such as `45m` or `2h`; `hufu.yaml` may set `graceful-wrap-up-timeout`. |
| `--max-rounds` | — | `int` | `0` | Override team.yaml max-rounds (coordinator round limit) |
| `--max-concurrent` | — | `int` | `0` | Override team.yaml max-concurrent (parallel worker dispatch) |
| `--max-steps` | — | `int` | `0` | Override team.yaml max-steps (per-agent step budget) |
| `--no-journal` | — | `bool` | `false` | Disable task journal (per-task results persisted to the `task_journal` table in workspace/runtime.sqlite) |
| `--unattended` | — | `bool` | `false` | No human present: ask_user returns safe defaults, --steps/--tui disabled |
| `--max-duration` | — | `int64` | `0` | Budget: max total wall-clock seconds before forcing wrap-up |
| `--max-total-tokens` | — | `int64` | `0` | Budget: max cumulative LLM tokens before forcing wrap-up |
| `--auto-team` | — | `bool` | `false` | Auto-select the best team for the prompt |
| `--profile` | — | `string` | `""` | Apply a named flag bundle from hufu.yaml `profiles:` |
| `--quiet` | `-q` | `bool` | `false` | Suppress status output; print only the final result to stdout |
| `--output` | — | `string` | `""` | Final-result format: `text` (default) or `json` |
| `--template` | — | `string` | `""` | Load prompt template by name |
| `--fix` | — | `string` | `""` | Analyze previous execution data and suggest improvements |
| `--skill` | — | `[]string` | `nil` | Force-load specific skills (repeatable) |
| `--var` | — | `[]string` | `nil` | Set template variable `key=value` (repeatable) |
| `--var-file` | — | `[]string` | `nil` | Read template variables from a file (repeatable) |

### Worker Model Selection

`-m` / `--model` retargets every worker for one run; `--worker-model agent=target`
retargets individual workers and wins over `-m` for those workers. Both take the
same execution-target syntax (`local/qwen3:8b`, `ollama/qwen3.5:27b`, or a bare
model resolved through the team's backend defaults) and go through the same
backend, capability, and admission checks. They are runtime overlays: the
Git-tracked `.agent-teams/<team>/*.md` and `team.yaml` are never edited.
`hufu run`, `hufu decide`, `hufu chat`, and `hufu resume` accept the same flag.

```bash
# Change all workers temporarily
hufu run --team dev-team -m local/qwen3:8b -- "implement feature X"

# Change only the expensive roles
hufu run --team dev-team \
  -m local/qwen3:8b \
  --worker-model coder=ollama/qwen3.5:27b \
  --worker-model reviewer=ollama/qwen3.5:27b \
  -- "implement feature X"
```

To keep the choice without touching agent Markdown, save it as a profile in
`~/.config/hufu/hufu.yaml`. `worker-model` is one comma-separated string:

```yaml
profiles:
  coding-balanced:
    model: local/qwen3:8b
    worker-model: "coder=ollama/qwen3.5:27b,reviewer=ollama/qwen3.5:27b"
```

```bash
hufu run --team dev-team --profile coding-balanced -- "implement feature X"
```

For repeated runs in one project, put `default-profile` in that project's
`hufu.yaml`. The named profile can select the team as well as model, file
inputs (`input-file`, `var-file`), and run options:

```yaml
default-profile: coding
profiles:
  coding:
    team: dev-team
    model: ollama/qwen3:8b
    plan: "true"
  pr-review-a:
    team: hufu-pr
    workspace-root: "${HOME}/hufu work"
    allow-path:
      - "~/src"
      - '"./data,archive",${REVIEW_DIR}'
    input-file:
      - ${HOME}/.config/hufu/pr-review-base.yaml
      - "${CFG_DIR}/extra inputs.yaml"
    var-file:
      - ~/vars/$$shared.env
      - ./vars/override.yaml
```

```bash
hufu run -- "implement feature X"
hufu config             # inspect the project default and named profiles
```

In an active profile, `input-file` and `var-file` accept either a scalar string
or a YAML list of strings and support single-pass `~`, `~/`, `$VAR`, `${VAR}`,
and `$$` (literal `$`) expansion item by item after profile selection and CLI
`--input-file`/`--var-file` overrides, without recursion or shell execution.
List order, spaces, and literal commas are preserved (later `var-file` entries
override earlier keys), and relative paths remain relative to the current
working directory. Empty lists (`[]`), `null`/blank entries, and whitespace-only
entries in an active list fail closed with source, profile, flag, and item
position instead of dropping elements; single-value flags and `worker-model`
keep scalar profile strings and reject YAML lists. Passing `--input-file` or
`--var-file` on the CLI replaces the corresponding profile scalar or list as a
whole. Unset/empty variables and home lookup failures fail closed without
printing variable values, while prompts, `vars`, `inputs` payloads, schemas, and
commands remain unexpanded.

The same expansion applies to profile `workspace` (exact directory),
`workspace-root` (parent of the team directory), and `allow-path`. Each
`allow-path` scalar or list entry uses the flag's CSV syntax before expansion.
Repeated CLI grants replace the profile list. Global, project, team and agent
`allowed-paths` and `restricted-path` also expand once. Keep the same grants
when resuming a workspace. A change to their resolved values blocks resume.
See
[Configuration path expansion](docs/reference/config-path-expansion.md) for the
full path-field inventory, repeatable profile flag rules, and limitations.

The project default applies to `hufu run` only. An explicit `--profile` selects
another profile, and explicit run flags override values from the selected
profile. If the named default profile is missing or invalid, the run fails before
execution.

Effective worker target, highest priority first:

1. explicit CLI `--worker-model <agent>=<target>`
2. explicit CLI `-m` / `--model`
3. selected profile `worker-model` entry for the agent
4. selected profile `model`
5. agent Markdown frontmatter `model`
6. team `worker-model`
7. `hufu.yaml` `worker-model`
8. legacy `model` fallback

CLI `--worker-model` entries merge with the profile's entries by agent (the CLI
wins for the same agent), while an explicit `-m` ignores the profile's
`worker-model` entries. Within one source the last entry for an agent wins.
Worker names match case-insensitively; an unknown worker fails before any model
call (also under `--dry-run`), and the coordinator or an orchestrator cannot be
targeted — use `--coordinator-model`. Each team is validated when it is loaded,
so in a multi-team prompt every entry must name a worker of every selected team. Sidecar, guard, judge, plan reviewer, and
memory models keep their dedicated flags. When overrides are active the startup
header prints a `Worker models:` line.

An admitted task keeps its frozen execution target across retries. Every worker
target is also part of the run's frozen execution-policy snapshot, so resuming a
session requires the same overrides (or the same profile) as the original run;
a different worker target is rejected with `execution policy snapshot drift
detected` instead of silently mixing targets. Start a fresh session with `--new`
to switch targets.

### Usage Examples

```bash
# Use a custom Ollama address
go run ./cmd/hufu --provider-url http://192.168.1.100:11434/v1 "Analyze the code"

# Enable verbose mode to observe agent operations
go run ./cmd/hufu -v "Refactor the module"

# Override the managed default with an exact compatibility workspace
go run ./cmd/hufu -w /path/to/control-workspace "Fix the bug"

# Start a new session
go run ./cmd/hufu -n "New task"

# Use a temporary workspace
go run ./cmd/hufu -t "Quick test"

# Specify team and search paths
go run ./cmd/hufu --agent-team dev-team --agent-team-search-path "./teams,~/teams" "Develop feature"

# Archive session memory and exit
go run ./cmd/hufu --archive-memory

# TUI mode
go run ./cmd/hufu --tui "Refactor the module"

# Dry-run preview
go run ./cmd/hufu --dry-run "Refactor the module"

# Plan-first mode
go run ./cmd/hufu --plan "Implement a feature"

# Generate report
go run ./cmd/hufu --report "Build something"

# Step-by-step confirmation
go run ./cmd/hufu -s "Refactor the module"
```

---

## Prompt Syntax

`hufu` supports special syntax in prompts to switch teams or invoke specific agents:

| Syntax | Description | Example |
|--------|-------------|---------|
| `@<team-name> <task>` | Switch to the specified team and delegate the task | `@research-team Investigate API design` |
| `@<agent-name> <task>` | Directly invoke a specific agent | `@developer Implement the login feature` |
| Plain text | Passed to the current team's coordinator | `Refactor the auth module` |

### Multi-Team Switching Example

You can switch between multiple teams in a single prompt:

```bash
go run ./cmd/hufu "@research-team Investigate API design @dev-team Implement the feature @research-team Verify results"
```

This will sequentially:
1. Switch to `research-team` for investigation
2. Switch to `dev-team` for implementation
3. Switch back to `research-team` to verify results

### Advanced Agentic Patterns

`hufu` is designed to support modern agentic workflows seamlessly without hardcoding complex orchestration logic. By combining tools like `create_skill` and Prompt Chaining (`|`), you can achieve advanced patterns:

#### 1. Hierarchical / Dynamic Delegation (Pattern 2)
Agents can dynamically delegate subtasks or spawn specialized helpers during execution.
Instead of the Coordinator manually planning everything upfront, you can prompt an agent to write its own sub-tools:
```bash
go run ./cmd/hufu "@coder You are building a complex feature. If you need specialized help, use the create_skill tool to write a bash script that invokes 'hufu @specialist' as a subtask, then execute it."
```
This enables the agent to recursively spawn CLI processes or create skills on the fly for deep hierarchical delegation.

#### 2. Multi-Agent Debate / Cross-Examination (Pattern 3)
For high-stakes tasks (like code reviews or architecture decisions), you can force two different agents to debate and refine a solution until consensus is reached.
Use the Prompt Chaining syntax (`|`) and `{{PREV_RESULT}}` to chain multiple agents into a debate loop:
```bash
go run ./cmd/hufu "@generator Propose a system architecture | @auditor Critique the architecture proposed by generator and point out flaws: {{PREV_RESULT}} | @generator Based on the critique: {{PREV_RESULT}}, revise the architecture"
```

---

## Common Use Cases

### 1. Code Review with Multi-Model Judge

When you have multiple models available, use the judge to pick the best code review result:

```yaml
# team.yaml
model-list:
  - name: qwen3:1b
    provider: ollama
  - name: qwen3:8b
    provider: ollama
judge-model: qwen3:1b  # Cheap model for judging
```

```bash
# Run code review with multiple models, judge picks the best
go run ./cmd/hufu --agent-team code-review "Review the authentication module"
```

### 2. High-Stakes Decisions with Skeptic

For critical decisions, use adversarial verification to challenge the result:

```bash
# Instruct the coordinator to enforce adversarial verification
go run ./cmd/hufu --agent-team arch-team \
  "Design the database schema. Ensure the result is rigorously verified by 3 skeptics."
```

### 3. Escalating Retry for Stubborn Tasks

Enable escalation when tasks need stronger models on retry:

```yaml
# team.yaml
escalate-on-retry: true
model-list:
  - name: qwen3:1b
    provider: ollama
  - name: qwen3:8b
    provider: ollama
  - name: qwen3:30b
    provider: ollama
```

### 4. Deterministic Fallback with Execution Routes

Give workers an ordered list of targets and let a provider outage move an
attempt to the next one instead of failing the task:

```yaml
# hufu.yaml
execution-routes:
  coding:
    candidates:
      - ollama/qwen3:32b
      - openai/gpt-5.6-luna
    fallback-on: [rate_limited, provider_unavailable, model_unavailable]
```

```yaml
# team.yaml (default for workers), or an agent's frontmatter
execution-route: coding
```

A fallback happens only for the listed provider failures, and only when the
failed attempt left no side effect a new attempt would repeat. See
`docs/architecture/execution-runtime.md`.

### 5. Verify Deliverables with Shell Commands

Ensure tasks produce actual artifacts, not just claims:

```bash
# Provide clear instructions and verification criteria in your prompt
go run ./cmd/hufu --agent-team dev-team \
  "Implement the login feature. Set a verify command 'go test ./tests/login/...' to ensure it works."
```
### 6. Reflexion for Blind Retries

Even without a sidecar, retries get structured hints:

```bash
# Reflexion works without sidecar - deterministic error classification
go run ./cmd/hufu --agent-team dev-team "Implement complex feature"
# If it fails, reflexion classifies: timeout / missing file / permission error
```

### 7. Memory-Augmented Development

Learnings persist across sessions in canonical memory; every run uses it:

```bash
go run ./cmd/hufu "Refactor the API layer"

# Inspect what later sessions will recall
hufu context query --project <project> "How did we handle auth errors previously?"
```

### 8. Unattended Batch Processing

Run jobs with no human watching:

```bash
# Full unattended configuration
go run ./cmd/hufu \
  --unattended \
  --max-duration 3600 \
  --max-total-tokens 500000 \
  --no-journal \
  --profile batch \
  --agent-team pipeline \
  "Process all pending pull requests"
```

### 9. Plan-First for Complex Features

Require agents to submit plans before acting:

```bash
# Agents must propose plans first
go run ./cmd/hufu --plan "Implement a distributed caching layer"
```

### 10. Dry Run for Safe Exploration

Preview what would happen without executing:

```bash
# No LLM calls, no agent execution - just preview
go run ./cmd/hufu --dry-run --agent-team dev-team "Refactor the auth module"
```

### 11. Guardrails for Code Quality

Add output guardrails per agent:

```markdown
# researcher.md
---
name: researcher
guard:
  - require-tests
  - no-profanity
---
```

### 12. TUI for Real-Time Monitoring

Watch tasks progress in real-time:

```bash
# TUI mode shows task board, logs, skill usage
go run ./cmd/hufu --tui "Implement the new feature"
```

---

## Interactive Mode

When no prompt is provided and stdin is empty, `hufu` enters interactive mode:

1. **If no team can be inferred** — Displays a team selection menu for the user to choose
2. **After selecting a team** — Prompts the user to enter a task description

```bash
# Enter interactive mode
go run ./cmd/hufu

# Example output:
# ? Select a team:
#   > my-team
#     research-team
#     dev-team
#
# ? Enter task description:
```

---

## Team Configuration

The team configuration file is optional. Without it, the directory name identifies the team and built-in defaults apply. The legacy flat format below can omit `name`; versioned manifests still require `metadata.name`. Complete configuration reference:

```yaml
# === Optional identity ===
name: my-team                    # Defaults to the directory name (legacy flat format)

# === Optional Fields ===
description: "My development team"  # Team description

# === Execution Control ===
max-rounds: 10                   # Maximum coordination rounds (default: 10)
max-steps: 30                    # Agent default max steps (default: 30)
timeout: 600                     # Timeout in seconds (default: 600)
max-retries: 2                   # Maximum retries (default: 2)
max-concurrent: 8                # Maximum concurrent worker tasks (default: 8)

# === Workspace ===
workspace: workspace             # Legacy/unmanaged compatibility field; managed runs use ControlRoot

# === Execution Targets ===
# `model` remains accepted for legacy configurations. New teams should use
# the role-specific target keys below.
worker-model: local/qwen3:8b      # Worker backend/model target
coordinator-model: local/qwen3:8b # Coordinator LLM target
default-llm-backend: local         # Bare worker model target default

# === Legacy Model Settings ===
model: ollama/qwen3:8b
temperature: "0.2"               # Temperature value
max-tokens: "16384"               # Maximum output tokens
top-p: "0.9"                     # Top P value
top-k: "40"                      # Top K value

# === Provider ===
provider-url: http://localhost:11434/v1  # Provider URL override
provider-api-key: ""                      # Provider API key override

# === Multi-Provider Pool ===
providers:
  openai:
    url: https://api.openai.com/v1
    key: $OPENAI_API_KEY
    models: [gpt-4o, gpt-4-turbo]
    aliases:
      gpt-4: gpt-4o

# === Model List ===
model-list:
  - name: qwen3:8b
    provider: ollama
  - name: gpt-4o
    provider: openai

# === Sidecar / Guard / Judge Models ===
sidecar-model: qwen3:1b          # Lightweight model for skill matching
guard-model: qwen3:8b            # Model for guard / review tasks
judge-model: qwen3:1b            # Model for multi-model result selection (defaults to sidecar)
plan-reviewer-model: qwen3:8b   # Model for plan review tasks

# === Runtime decision transport and control-point policies ===
decision-runtime:
  backend: systemone              # systemone | sidecar (all runtime_* choices inherit this)
  systemone:
    model: nimble                 # endpoint defaults to http://127.0.0.1:11434/v1/systemone
    timeout: 20s

control-decisions:
  mode: active                    # off (default) | active; applies only to control points
  points:
    path-reviewer: {mode: active, min-confidence: 0.95}

# === Semantic memory retrieval (Ollama embeddings) ===
semantic-retrieval:
  mode: off                      # off (default) | shadow | active | auto
  # fusion: score_normalized     # legacy | rrf_normalized | score_normalized, for requests that use the lane
  model: ollama/embeddinggemma:latest   # or qwen3-embedding:0.6b
  # endpoint: http://127.0.0.1:11434  # non-loopback needs allow-remote-endpoint: true

# === Model-call timeouts ===
# A category applies to every call in it; leave one out to keep each call's
# own default, shown in parentheses.
timeouts:
  decision: 60s                 # Largest timeout decision-primitives and control-decisions may set (60s)
  # sidecar: 20s                # Duplicate checks (5-10s), failure reflection (30s), skill naming (5-10s)
  # review: 3m                  # Judge, skeptic, skill analysis (60s); decision stages, explain, fix (90s)
  # provider: 20s               # Model listing and lookup (5s), validation (10s), probes (3-30s)

# === Escalation ===
escalate-on-retry: false        # Escalate to next stronger model on retry (requires model-list)

# === Skills ===
skills: code-review,git-commit  # Skills to include
skills-exclude: debug            # Skills to exclude
auto-skills: false              # Enable automatic skill detection
auto-report: false              # Always write workspace/<team>/report.md after a team run

# === Outcome-driven Memory ===
memory-learning:
  mode: off                     # off | observe | shadow | active
  policy-version: memory-policy-v1
  prior-alpha: 1.0
  prior-beta: 1.0
  utility-percentile: 0.10
  max-credit-per-signal: 1.0
  min-confirmed-support: 2
  min-independent-tasks: 2
  max-harm-rate: 0.0

# === Security ===
allowed-paths: ["/home/user/projects", "/tmp"]  # Allowed file system paths
restricted-path: "/etc"                           # Restricted path
no-net: false                                     # Block network access
force-mcp: false                                  # Force MCP mode
auto-approve: false                               # Auto-select clearly safe ask_user options
shell: bash                                       # Default shell for MCP tools (searched from PATH)

# === MCP Tools (Agent-level) ===
# Defined in agent .md files, not team.yml
# See Agent Configuration section below

# === Template Variables ===
vars:
  project_name: "hufu"
  author: "anomalyco"

# === Notifications ===
notify:
  type: webhook
  url: "https://hooks.example.com/agent"

# === MCP Servers ===
mcp-servers:
  filesystem:
    type: local
    command: ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/path"]
  remote-api:
    type: remote
    url: "https://mcp-server.example.com/api"
    allowedTools: ["search", "query"]
```

> **Note**: `temperature`, `max-tokens`, `top-p`, and `top-k` values are represented as strings in YAML.

Outcome-driven memory is opt-in: set `memory-learning.mode` in team.yaml. A memory policy adopted through `hufu improve` overrides it, and `active` requires one; configured alone, `active` runs as `shadow`. `observe` records attempt-scoped exposure and validated `TaskResult.memory_uses` without changing selection; `shadow` also records reinforced ranking traces; only `active` changes prompt selection. A fresh session (`--new` or the `fresh-session` profile) never reads the prior session's archive, but with learning on it still reads confirmed persistent knowledge and records this run's typed results, so accepted runs keep adding to it. Inspect the content-free projection with `hufu context outcomes <id>`, `hufu context explain-memory <id> --project <id> --query <goal>`, `hufu context doctor --learning`, and rebuild it from the hash-chained event ledger with `hufu context rebuild --aggregates`.

Confirmed persistent context with repeated verified support can be promoted through an explicit human review flow:

```bash
hufu context promotion analyze --workspace workspace --project my-project --team my-team
hufu context learning --workspace workspace --project my-project --team my-team
hufu context promotion review promo-abc123 --workspace workspace --project my-project --team my-team
```

Analysis never changes team Markdown or installed skills, approval never applies a draft, and `apply` fails closed if its source evidence or target changed. Use `reject --reason ...` to close a proposal or `edit --draft-file ...` while it is still proposed. Team-policy promotion appends policy only to the team's single coordinator/orchestrator; it is not a team-wide runtime security contract. Proposed and rejected drafts are never loaded by the runtime.

See the [documentation map](docs/README.md) for the authority order and
current architecture references and [operator journeys](docs/guides/operator-journeys.md).
In particular, use the [L3/L4 outcome-driven
memory specification](docs/architecture/memory-learning.md) for contracts and
rollout gates, and the [LTM promotion specification](docs/architecture/memory-promotion.md)
for promotion lifecycle and safety boundaries.

---

## Agent .md File Format

Each agent is defined by a Markdown file with YAML frontmatter and a system prompt as the body:

```markdown
---
name: developer
description: Implementation specialist
role: worker
tools: view,write,edit,multiedit,bash,grep,glob,ls
skills: code-review
guard:
  - require-tests
  - no-profanity
model: ollama/qwen3:8b
temperature: "0.2"
max-tokens: "16384"
top-p: "0.9"
top-k: "40"
timeout: 300
max-retries: 2
max-steps: 50
provider-url: http://localhost:11434/v1
---
You are a senior developer skilled at writing high-quality, maintainable code.
Please follow best practices and ensure proper error handling.
```

### Frontmatter Fields

Frontmatter is optional: a plain `worker.md` uses its filename as the name and its entire body as the system prompt. An authored coordinator is optional; runtime preserves legacy role/name selection before using its built-in fallback. `team create --preset coding-reviewed` generates workers, without an authored coordinator.

| Field | Required | Default | Description |
|-------|----------|---------|-------------|
| `name` | ❌ | Filename stem | Agent name, used for `@<name>` invocation |
| `description` | ❌ | — | Agent description |
| `role` | ❌ | Filename convention | `coordinator.md` infers `coordinator`; other files infer `worker` |
| `tools` | ❌ | — | Available tools list (comma-separated) |
| `skills` | ❌ | — | Skills to load (comma-separated) |
| `guard` | ❌ | — | Guard rules (YAML list) |
| `model` | ❌ | Team default | LLM model to use |
| `temperature` | ❌ | Team default | Temperature value |
| `max-tokens` | ❌ | Team default | Maximum output tokens |
| `top-p` | ❌ | Team default | Top P value |
| `top-k` | ❌ | Team default | Top K value |
| `timeout` | ❌ | Team default | Timeout in seconds |
| `max-retries` | ❌ | `-1` (use team default) | Maximum retries |
| `max-steps` | ❌ | Team default | Maximum execution steps |
| `provider-url` | ❌ | Team default | Provider URL override |
| `provider-api-key` | ❌ | Team default | API key override |
| `allowed-paths` | ❌ | Team default | Allowed file system paths |
| `restricted-path` | ❌ | Team default | Restricted file system path |
| `no-net` | ❌ | Team default | Block network access |
| `force-mcp` | ❌ | Team default | Force MCP mode (disable execution/network tools) |
| `shell` | ❌ | Team default | Default shell for agent's MCP tools (e.g., `bash`, `zsh`, `nu`, or full path) |
| `mcp-tools` | ❌ | — | Custom MCP tools (dict format: `{tool-name: {cmd, desc, inputs, shell, dir}}`) |
| `requires` | ❌ | — | Machine-readable prerequisites: tools, environment, paths, interactive, network, plan-first |

> **Important**: The default value for `max-retries` is `-1`, meaning the team default is used; if explicitly set, it overrides the team default.

### MCP Tools (`mcp-tools`)

Define custom MCP tools for an agent. Each tool executes shell commands with parameter substitution:

```yaml
mcp-tools:
  run-tests:
    cmd: go test ./...
    desc: Run Go tests
    inputs: [package]

  build:
    cmd: go build -o /tmp/app ./...
    desc: Build the application

  calc:
    cmd: print ($env.V1 + $env.V2)
    desc: Calculate sum using nushell
    inputs: [a, b]
    shell: nu
```

**Parameter Mapping:**
- **Named parameters**: `url` → `$URL` environment variable
- **Positional parameters**: 1st input → `$V1`, 2nd → `$V2`, etc.
- **Shell priority**: `tool.shell` > `agent.shell` > `team.shell` > `hufu.yaml shell` > `bash` (default)

**Supported shells:** `bash`, `sh`, `zsh`, `fish`, `nu` (nushell), or any shell in PATH.

---

## MaxSteps Priority

When `max-steps` is configured in multiple places, the priority from highest to lowest is:

| Priority | Source | Description |
|----------|--------|-------------|
| 1 | `AgentConfig.MaxSteps` | Explicit override in code |
| 2 | `AgentDef.MaxSteps` | Setting in the agent `.md` file |
| 3 | `TeamConfig.MaxSteps` | Setting in `team.yml` |
| 4 | `DefaultMaxSteps` | Default: 30 for workers, 20 for coordinators |

---

## Team Directory Structure

Team files are organized in subdirectories under the search paths. Default search paths are `.agent-teams/` and `~/.agent-teams/`:

```
.agent-teams/
├── my-team/
│   ├── team.yaml              # Team configuration
│   ├── coordinator.md         # Coordinator agent definition
│   ├── researcher.md          # Worker agent definition
│   ├── writer.md              # Worker agent definition
│   └── .agents/
│       └── skills/
│           └── code-review/
│               └── SKILL.md   # Skill definition
```

### Search Paths

Team search paths are controlled by `--agent-team-search-path`:

```bash
# Default search paths
# .agent-teams/
# ~/.agent-teams/

# Custom search paths
go run ./cmd/hufu --agent-team-search-path "./teams,~/teams" "Task"
```

---

## Skills System

Skills are reusable definitions that enable agents to follow specific workflows.

### SKILL.md Format

```markdown
---
name: code-review
description: Perform a systematic code review
allowed-tools: view,grep,glob,bash
---
# Code Review

## Steps

1. Use `glob` to find all relevant source files
2. Use `view` to read each file one by one
3. Use `grep` to search for potential issue patterns
4. Summarize findings and suggest improvements
```

### Skill Search Paths

Skills are searched in the following order:

1. `<teamDir>/skills/<skill-name>/SKILL.md` — Team-specific skills (changed from `<teamDir>/.agents/skills/`)
2. `<current-directory>/.agents/skills/<skill-name>/SKILL.md` — Project skills
3. `~/.agents/skills/<skill-name>/SKILL.md` — Global skills (unchanged)

### Using Skills in Teams

```yaml
# team.yml
skills: code-review,git-commit    # Include skills
skills-exclude: debug             # Exclude skills
shell: bash                       # Default shell for MCP tools
```

```markdown
---
name: developer
tools: view,write,edit,bash
skills: code-review               # Agent-level skill
shell: bash                       # Agent-level shell
mcp-tools:
  run-tests:
    cmd: go test ./...
    desc: Run Go tests
    inputs: [package]
  build:
    cmd: go build -o /tmp/app ./...
    desc: Build the application
  lint:
    cmd: golangci-lint run
    desc: Run linter
    shell: bash
---
```

> **Note**: `allowed-tools` defines a subset of tools the skill can use, which is intersected with the agent's own `tools`.

---

## Workspace Layout

Without workspace flags, `hufu` discovers the subject repository and stores
durable control state in a registry-managed directory below the platform state
root. The source repository (`SubjectRoot`) and durable runtime state
(`ControlRoot`) must not overlap. Use `hufu workspace path` and
`hufu workspace subject-path` to print the exact paths.

Existing `<project>/workspace/<team>` data is never moved silently. Import it
with `hufu workspace migrate --team <team>`; the source remains unchanged. See
the [workspace migration guide](docs/guides/workspace-migration.md) and
[workspace command reference](docs/reference/workspace-command-reference.md).

Each managed control root uses this layout for inter-agent communication and
state tracking:

```
<control-root>/
├── tasks/               # Unified task files (merged inbox + outbox)
│   └── {team-name}/
│       └── {agent-name}/
│           └── {timestamp}.md
├── compaction_history.json  # Structured compaction history (13-section summaries)
├── shared/
│   └── skills/          # Copied SKILL.md files
├── status/              # Agent status files
├── history/             # Archived session files
├── logs/                # System and debug logs
├── runtime.sqlite       # Event journal and runtime state (session, task journal)
├── chat_history.md      # Human-readable conversation transcript
└── execution_trace.log  # Detailed execution trace log
```

Common management commands:

```bash
hufu workspace list --all
hufu workspace status                       # task summaries across project teams
hufu workspace status --output json         # latest run identities for diagnostics
hufu workspace doctor
hufu workspace delete --team default --yes   # recoverable rename to trash
hufu workspace restore <trash-id> --yes
hufu workspace gc                            # dry-run by default
hufu workspace gc --apply --yes
eval "$(hufu workspace shell-init bash)"      # defines hcd and hproj
```

`workspace status [selector]` reads the current registered project (or a project
ID, slug, or alias). It selects each team's last started run across all branches,
then the project's latest by start timestamp, with team name breaking ties.
JSON `data.latest` includes the workspace, team, invocation, session, branch,
`run.run_id`, outcome and task counts. `data.teams` includes task state counts
and per-workspace read errors. If any workspace is unavailable, `data.complete`
is false and `data.latest` is null; missing observations are never reported as
zero tasks. A complete response with `data.latest=null` means no run has started.
Each team row also preserves the registry lifecycle state in `registry_state`.
The text table separates `AVAILABILITY`, `REGISTRY_STATE`, `OUTCOME`, and `ERROR`. These are
read-only persisted observations, not process liveness checks.

### Directory Descriptions

| Directory/File | Description |
|----------------|-------------|
| `tasks/{team-name}/{agent-name}/` | Per-agent task files (task description, status, results) |
| `shared/skills/` | SKILL.md files copied from skill definitions |
| `status/` | Agent status tracking files |
| `history/` | Archived historical session files |
| `logs/` | System and debug logs |
| `runtime.sqlite` | Hash-chained event journal, session checkpoint and branches, conversation history, task journal, and decision index (SQLite in WAL mode, with `-wal`/`-shm` sidecars) |
| `compaction_history.json` | Structured compaction summary history |
| `chat_history.md` | Human-readable conversation transcript |
| `execution_trace.log` | Detailed execution trace log (TUI mode only) |

---

## Memory System

`hufu` keeps long-term memory in each workspace's canonical context store, so agents retain and query important information across sessions. Every run uses it; there is nothing to enable.

### Architecture

| Component | Description |
|-----------|-------------|
| **Canonical store** | `<workspace>/context.sqlite`, the only source of truth |
| **Retrieval** | Exact identifiers and FTS5 lexical search, plus an optional semantic lane |
| **Semantic lane** | Ollama embeddings kept as rebuildable generations in `context.sqlite`; off by default, see [semantic retrieval](docs/reference/semantic-retrieval.md) |

### How It Works

- **Prompt assembly**: Relevant canonical memories are compiled into agent prompts within the context budget
- **Archiving**: Session summaries are stored as canonical context items when a session ends

### Memory Tools

The default model-facing memory surface is read-only. Workers return findings,
decisions, open questions, verification, and artifacts through the typed
`TaskResult` contract; the runtime reduces that evidence into canonical session
context and proposes persistent candidates when eligible.

#### `memory_query`

Search long-term memory for knowledge relevant to the query.

```
memory_query(
  query: "API design decisions",               # required
  n: 5,                                        # optional, number of results (default 5, max 20)
  category: "architecture"                     # optional, category filter
)
```

### Configuration Priority

The semantic lane is configured by the `semantic-retrieval` block:

```
team.yaml > ./hufu.yaml > ~/.config/hufu/hufu.yaml > Defaults
```

`--memory`, `--memory-model`, and the `embedding-model` setting are deprecated
and have no effect ([deprecation record](docs/deprecations/legacy-memory-store.md)).

### Usage Examples

```bash
# Search canonical memory as a run would
hufu context query --project <project> "API design decisions"

# Embed new or edited memories for the semantic lane
hufu context semantic build

# Archive session memory and exit
go run ./cmd/hufu --archive-memory
```

---

## MCP Configuration

`hufu` supports Model Context Protocol (MCP) servers, enabling agents to use external tools and resources. Add an `mcp-servers` section to `team.yml`:

```yaml
mcp-servers:
  filesystem:
    type: local
    command: ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/path/to/dir"]
  remote-api:
    type: remote
    url: "https://mcp-server.example.com/api"
    allowedTools: ["search", "query"]
```

### MCPServerConfig Fields

| Field | Type | Description |
|-------|------|-------------|
| `type` | `string` | `"local"` or `"remote"` (auto-inferred from `command`/`url`) |
| `command` | `[]string` | Launch command for local server |
| `environment` | `map[string]string` | Environment variables |
| `url` | `string` | URL for remote server |
| `allowedTools` | `[]string` | Tool whitelist |
| `excludedTools` | `[]string` | Tool blacklist |
| `noOAuth` | `bool` | Disable OAuth |

### MCP Tool Naming

MCP tools in `hufu` use the following prefix format:

```
<serverName>__<toolName>
```

For example: `filesystem__read_file`, `remote-api__search`

### Security Restrictions

The following environment variables are blocked and cannot be set via `environment`:

- `LD_PRELOAD`
- `LD_LIBRARY_PATH`
- `DYLD_INSERT_LIBRARIES`
- `DYLD_LIBRARY_PATH`
- `__AFL_PRELOAD`

### Local MCP Server Example

```yaml
mcp-servers:
  filesystem:
    command: ["npx", "-y", "@modelcontextprotocol/server-filesystem", "/home/user/projects"]
    environment:
      NODE_ENV: production
  git:
    command: ["npx", "-y", "@modelcontextprotocol/server-git", "/home/user/repo"]
```

### Remote MCP Server Example

```yaml
mcp-servers:
  search-api:
    url: "https://search.example.com/mcp"
    allowedTools: ["search", "query", "suggest"]
  analytics:
    url: "https://analytics.example.com/mcp"
    excludedTools: ["admin_delete"]
```

---

## Multi-Provider Support

`hufu` supports multiple LLM providers simultaneously via the `providers` field in `team.yml`:

```yaml
providers:
  openai:
    url: https://api.openai.com/v1
    key: $OPENAI_API_KEY
    models: [gpt-4o, gpt-4-turbo]
    aliases:
      gpt-4: gpt-4o
  local:
    url: http://localhost:11434/v1
    key: ollama
    models: [qwen3:8b]
```

Agents can specify `provider-url` and `provider-api-key` individually in their `.md` frontmatter, or use the team's default.

---

## Sidecar System

The sidecar is a lightweight auxiliary LLM used for tasks that should not consume the main model's context window.

### Use Cases

- **Skill matching** — Match prompts to relevant skills
- **Guard review** — Review agent outputs against guard rules
- **Plan review** — Autonomous plan review before execution
- **Judge** — Pick the best of N worker results (defaults to sidecar model)
- **Skeptic** — Challenge a single result before acceptance

### Configuration

```yaml
sidecar-model: qwen3:1b   # Lightweight model for skill matching
guard-model: qwen3:8b     # Model for guard / review tasks
judge-model: qwen3:1b     # Model for multi-model result selection (defaults to sidecar)
```

---

## Guard System

The Guard system reviews agent outputs against configurable rules. Rules are defined per-agent via the `guard` field in `.md` frontmatter:

```yaml
guard:
  - require-tests
  - no-profanity
```

When a guard is triggered, the output is passed to the `guard-model` sidecar for review. If the review fails, the agent is asked to correct the output.

### Operation Policy

Set `operation-policy` in `team.yaml` (under `spec` in the versioned format) to stage enforcement of the final operation check:

- `off` (default): keep the existing guards and restrictions.
- `log_only`: emit `operation_policy` status events with layer, reason, elapsed time and cost. Tool calls and denial messages match `off`. Read the events with the JSONL event output; the default CLI and the TUI do not show them.
- `enforce`: also block operations outside the delegated scope and keep durable refusals. Each guard review gets one model call and 30 seconds. Denials omit rule and reviewer text.

Under `enforce`, a dispatched call that returns an error or is cancelled has an unresolved outcome. The same tool call with the same arguments is then refused with `operation_reconciliation_required` for the rest of that request, including after resume and from other agents. This covers a command that exits non-zero, so rerunning an identical failing test command is refused. An identical call is also refused while the first is still running, until it succeeds. `log_only` does not predict these refusals. Keep teams that depend on such reruns on `off` or `log_only`.

Under `enforce`, the built-in `scp` tool uploads only a single regular file whose exact version has recorded provenance. Sensitive or untrusted versions also need an exact approval. Hufu does not yet provide a way to classify a file as trusted and public or to approve an upload, so `enforce` currently refuses every `scp` upload. Downloads to a local path are unaffected. Keep teams that upload with `scp` on `off` or `log_only`.

The mode is frozen for the run, and resuming with another mode fails. Start a fresh session to change it.

See the [operation policy guide](docs/reference/operation-policy.md) for compatibility, storage upgrades, rollback and offline verification.

### Supported Rules

| Rule | Description |
|------|-------------|
| `require-tests` | Ensure test files are included in code changes |
| `no-profanity` | Block profanity |

You can implement custom rules by creating guard skill definitions in `skills/guard-<name>/SKILL.md` in your team directory.

### Skeptic (Adversarial Verification)

Beyond guard rules, you can request adversarial verification in your prompt. The Coordinator will instruct the skeptic to challenge the result before acceptance:

```bash
go run ./cmd/hufu --agent-team arch-team \
  "Implement the feature and use 2 skeptics to rigorously verify the design."
```

If the skeptic votes fail, the task is rejected and retried.

---

## Worker Tools Reference

`hufu` provides worker tools, along with 4 always-included tools and 5 coordinator tools:

### Worker Tools

| Tool | Description |
|------|-------------|
| `bash` | Execute bash commands (timeout: 120s, max 600s) |
| `sudo` | Execute commands with root privileges via sudo |
| `ssh` | Execute commands on remote hosts via SSH |
| `view` | Read file contents (with line numbers) |
| `write` | Write file contents, auto-creates directories |
| `edit` | Edit files by replacing exact text |
| `multiedit` | Atomically apply multiple edit operations |
| `grep` | Search file contents using regular expressions |
| `glob` | Search files using glob patterns |
| `ls` | List directory contents in a tree structure |
| `golang` | Execute Go code via the yaegi interpreter |
| `ask_user` | Ask the user a question (multiple choice / free text) |
| `download` | Download a file from a URL |
| `fetch` | Fetch URL content (text/markdown/html) |
| `agentic_fetch` | Fetch and analyze URL content |
| `random` | Generate random numbers / UUIDs |
| `math` | Evaluate mathematical expressions |

### Always-included Tools (available to all agents)

| Tool | Description |
|------|-------------|
| `agent` | Delegate tasks to other agents |
| `todo` | Manage task lists |
| `memory_query` | Search long-term memory |

### Coordinator Tools

| Tool | Description |
|------|-------------|
| `agent` | Delegate tasks to worker agents |
| `finish` | End the coordination process |
| `load_skill` | Load a skill definition |
| `save_skill` | Save a skill definition |
| `ask_user` | Ask the user a question |

### Specifying Tools in Agent .md

```markdown
---
name: developer
tools: view,write,edit,bash,grep,glob,ls
---
```

> **Note**: Always-included tools (`agent`, `todo`, `memory_query`) do not need
> to be specified in `tools`; they are automatically included. The deprecated
> `stm_write`, `ltm_update`, and `memory_save` compatibility aliases are
> canonical-only and default-disabled. A team or one agent must explicitly list
> an exact alias name to opt in; `tools: all`, an empty list, and template grants
> do not opt in. Persistent aliases create candidates only, never confirmed truth.

---

## Signal Handling

`hufu` supports the following signal operations:

| Signal | Key | Behavior |
|--------|-----|----------|
| `SIGINT` | `Ctrl+C` | First press: enter wrap-up mode and let active work finish for `--graceful-wrap-up-timeout`; second press: cancel immediately |
| `SIGTSTP` | `Ctrl+Z` | Inject an additional prompt via readline |
| `SIGUSR1` | — | Inject an additional prompt (alternative method) |

### Usage Scenarios

```bash
# Press Ctrl+C while running:
# First press → Agent attempts to complete current work and summarize results
# Second press → Force immediate exit

# Press Ctrl+Z while running:
# Enters prompt input, allowing injection of additional instructions
# e.g., "Please focus on performance optimization"

# Send SIGUSR1:
kill -USR1 <hufu-pid>
# Also injects an additional prompt
```

---

## Loop Detection

`hufu` includes a loop detection mechanism to prevent agents from repeatedly delegating the same task to the same agent:

- **Tracking**: Uses `agent:task` as the key to track delegated tasks
- **Detection Condition**: Triggers when the same task is delegated to the same agent multiple times
- **Warning Behavior**: Emits a `loop_warning` status event
- **Warning Content**: Includes the task description, agent name, and repetition count

---

## Session Management

`hufu` maintains independent session data for each team:

| Scenario | Behavior |
|----------|----------|
| Team switch | Saves the previous team's session (`SaveSessionMD`) |
| `Ctrl+C` exit | Saves the current session |
| `--new` flag | Archives the old session and starts a new one |
| `--temp` flag | Uses a temporary directory as workspace |

### Session Files

- `runtime.sqlite` — Structured session data (session checkpoint, branches, and message history) with the event journal
- `chat_history.md` — Human-readable conversation transcript
- `execution_trace.log` — Detailed execution trace log (TUI mode only)
- `history/` — Archived historical session files

---

## TUI Mode

Enable a real-time Bubble Tea terminal UI:

```bash
# TUI mode with task tracking
go run ./cmd/hufu --tui "Refactor the auth module"
```

The TUI displays:
- **Task list** — Pending, in progress, done, and error states with visual indicators
- **Tool calls / results** — Live agent tool execution logging
- **Skill usage** — Track which skills are loaded during the session
- **Wrap-up indicator** — Visual cue when the coordinator is finishing

> **Note**: `--tui` and `--steps` cannot be used together.

### Chat-first TUI

`hufu chat --ui chat` opens a full-screen conversation that keeps one team
loaded. Every message is one turn of the same coordinator conversation; each
turn shows its own progress card, final answer, and canonical outcome, and the
composer stays available afterwards.

```bash
hufu chat --agent-team dev-team --ui chat
hufu chat --default --ui chat --theme light --display-preset epaper
```

- `Enter` sends; `Ctrl+J` / `Alt+Enter` insert a newline; `Tab` completes
  `/commands` and `@names`.
- `Ctrl+C` cancels the running turn (the session stays open); when idle it
  clears the draft, then asks to quit.
- `Ctrl+T` switches to the task dashboard; `Ctrl+P` opens the command palette.
- Commands: `/help`, `/status`, `/cost`, `/save <path>`, `/reset`,
  `/team [name]`, `/cancel`, `/wrap`, `/theme [mode]`, `/exit`.

`--ui plain` (the default) keeps the line REPL and `--ui dashboard` (or
`--tui`) the task dashboard. See
[docs/architecture/chat-tui.md](docs/architecture/chat-tui.md).

The runtime dashboard's `c` prompt also supports multiline text: `Ctrl+J`,
`Alt+Enter` or `Shift+Enter` inserts a newline, `Enter` submits, and `Esc`
cancels. Multiline paste preserves line breaks, and long drafts scroll.

For CLI task entry, additional prompts and plain `hufu chat`, end a line with
`\` to continue on the next line. To enter a block with blank lines,
type `/multiline` first, then finish with `/end` on its own line. Use `\/end`
to include a literal `/end` line. `Ctrl+C` or EOF cancels the entire draft.

```text
hufu> /multiline
... Inspect the runtime input UI.
...
... Preserve line breaks in the task.
... /end
```

### Interactive PTY takeover (experimental)

The stateful `terminal` tool starts the local PTY broker automatically when an
agent explicitly requests `pty: true`. This does not change the ordinary
`bash` tool. `--enable-pty-terminal` remains available if you want the broker
created eagerly at startup.

```bash
hufu --tui --agent-team ops "run the interactive wizard"
# Or from another local terminal while hufu is still running:
hufu terminal attach <session-id> --workspace ./workspace
```

The TUI shows an attach hint when an agent starts a PTY; open that task's detail
view and press `t`. An attached user exclusively owns input, so the task and
active model round pause until `Ctrl-]` explicitly returns control. An
unexpected attach-client disconnect leaves the task paused; reconnect and
detach normally to resume. The local Unix socket is same-UID only, exists only
while its owning hufu process runs, and is unavailable in `--unattended` mode.

---

## Dry Run Mode

Preview execution plan without LLM calls:

```bash
# Preview skill matching and delegation
go run ./cmd/hufu --dry-run "Refactor the module"
```

Outputs (derived purely from team config, no LLM involved):
- Team name, model, sidecar model
- User prompt
- All available agents (name, role, model, tools, skills)
- All discovered skills
- Skills whose name/description keywords match the user prompt
- Note: the actual task delegation is **not** planned here; that requires the LLM. Dry-run only shows the agents that *could* be used.

---

## Plan-First Mode

Require agents to submit a plan before execution:

```bash
go run ./cmd/hufu --plan "Implement a feature"
```

---

## Multi-Model Judge

When a task can be executed by multiple models (via `model-list`), the judge picks the best result:

```bash
# Use a specific judge model
go run ./cmd/hufu --judge-model qwen3:1b "Implement a feature"
```

The judge resolves to the sidecar model by default to keep judging cheap. The main model is not used for judging to avoid doubling main-model cost.

---

## Skeptic (Adversarial Verification)

The skeptic challenges a single result before it is accepted. You can specify the need for adversarial verification directly in your prompt:

```bash
# Instruct the coordinator to delegate with adversarial verification
go run ./cmd/hufu --agent-team arch-team "Implement login. Request 2 skeptic votes for verification."
```

This runs 2 skeptic challenges; if any fail, the task is rejected.

---

## Escalation on Retry

When `escalate-on-retry` is enabled in team.yaml, a retry automatically escalates to the next stronger model in the `model-list`:

```yaml
escalate-on-retry: true
model-list:
  - name: qwen3:1b
    provider: ollama
  - name: qwen3:8b
    provider: ollama
```

---

## DAG Task Scheduling

DAG task scheduling is dynamically driven by your prompts. You don't need to write configuration files; simply instruct the Coordinator to set up dependencies, pipelines, or verification steps when delegating tasks. The Coordinator will automatically map these instructions into a parallel execution graph.

For example, to enforce a specific sequence and objective verification:

```bash
# Instruct the coordinator to set up a dependency chain and a verify command
go run ./cmd/hufu --agent-team dev-team \
  "First ask the researcher to gather auth best practices. Once done, ask the coder to implement the login feature. For the coder, set a verify command 'go test ./tests/login/...' to ensure it works."
```

### Verify Command

The `verify` instruction tells the Coordinator to attach a shell command check to a task. It runs after the agent reports success but before the task is marked done. A non-zero exit fails the task and triggers the retry path, preventing agents from falsely claiming completion.

---

## Reflexion (Failure Hints)

When a task fails, reflexion produces structured hints that inform retries:

- **With sidecar**: Uses the sidecar model to analyze the failure and suggest corrections
- **Without sidecar**: Falls back to deterministic local hints (timeout, missing file, permission, verification, step exhaustion, duplicate)

This ensures retries are never blind even without a sidecar configured.

---

## Task Journal

Per-task results are durably persisted to the `task_journal` table in `workspace/runtime.sqlite`:

```bash
# Disable task journal
go run ./cmd/hufu --no-journal "Task"
```

Each row is a JSON record with task metadata and results, useful for audit trails and crash recovery. `hufu debug` bundles export the journal as `logs/task_journal.jsonl`.

---

## Report Generation

Generate a full markdown report after execution:

```bash
go run ./cmd/hufu --report "Refactor the module"
```

The report includes:
- Task delegation summary
- Agent execution logs
- Tool and skill usage statistics
- Performance metrics

---

## Idle Warning

`hufu` includes a built-in idle detection mechanism:

- **Timer**: 30-second idle timer, resets on each status event
- **Trigger**: Outputs an idle warning to stderr after 30 seconds of no activity
- **Purpose**: Alerts the user that an agent may be stuck or waiting for input

---

## Configuration File (hufu.yaml)

`hufu` supports a YAML configuration file, loaded from the following locations in priority order:

| Priority | Path | Description |
|----------|------|-------------|
| 1 | `~/.config/hufu/hufu.yaml` | Global configuration |
| 2 | `./hufu.yaml` | Project configuration |

A top-level key that hufu.yaml does not define is ignored, and hufu prints one
warning naming the file and key. Team-only blocks such as `decision-primitives`
belong in team.yaml; hufu.yaml shares only `decision-runtime` backend settings.

### Configuration File Example

```yaml
provider-url: http://localhost:11434/v1
presentation:
  theme: auto
  display-preset: default
```

### Configuration Priority

Overall configuration priority:

```
CLI flag > hufu.yaml > Defaults
```

---

## Defaults Reference

Complete reference for all default values, including their source files:

### General Settings

| Setting | Default | Source |
|---------|---------|--------|
| Provider URL | `http://localhost:11434/v1` | `agent.go` |
| Semantic retrieval encoder | `ollama/embeddinggemma:latest`, mode `off` (`semantic-retrieval` block) | `internal/semantic/config.go` |

### Agent Settings

| Setting | Default | Source |
|---------|---------|--------|
| Max Steps (workers) | 30 | `agent.go` |
| Max Steps (coordinators) | 20 | `agent.go` |
| Agent Default Role | `worker` | `parse.go` |

### Team Settings

| Setting | Default | Source |
|---------|---------|--------|
| Team Max Rounds | 10 | `parse.go` |
| Team Timeout | 600s | `parse.go` |
| Team Max Retries | 2 | `parse.go` |

### Tool Timeouts & Limits

| Setting | Default | Source |
|---------|---------|--------|
| Bash Timeout | 120s | `bash.go` |
| Max Bash Timeout | 600s | `bash.go` |
| SSH Timeout | 30s | `ssh.go` |
| Golang Timeout | 120s | `golang.go` |
| Download Timeout | 300s | `download.go` |
| Fetch Timeout | 30s | `fetch.go` |
| MCP Timeout | 30s | `manager.go` |

### Tool Output Limits

| Setting | Default | Source |
|---------|---------|--------|
| View Limit | 2000 lines | `view.go` |
| Grep Limit | 100 matches | `grep.go` |
| Glob Limit | 100 results | `glob.go` |
| LS Limit | 1000 items | `ls.go` |

---

## Complete Usage Examples

### Basic Task Execution

```bash
# Run a task with the default team
go run ./cmd/hufu "Refactor the error handling logic in the auth module"
```

### Specifying a Team with Verbose Mode

```bash
# Specify a team and observe agent operations
go run ./cmd/hufu --agent-team dev-team -v "Implement the user login feature"
```

### Multi-Team Collaboration

```bash
# Have the research team investigate first, then the dev team implement
go run ./cmd/hufu "@research-team Investigate the best authentication approach @dev-team Implement based on the research"
```

### Direct Agent Invocation

```bash
# Directly invoke the developer agent
go run ./cmd/hufu "@developer Fix the memory leak in login.go"
```

### Using the Memory System

```bash
# Canonical memory is always on; inspect what a run would recall
hufu context query --project <project> "project architecture"

# Archive session memory
go run ./cmd/hufu --archive-memory
```

### Using a Temporary Workspace

```bash
# Quick experiment without affecting the existing workspace
go run ./cmd/hufu -t "Test a new algorithm idea"
```

### Starting a New Session

```bash
# Archive the old session and start fresh
go run ./cmd/hufu -n "A completely new task"
```

### Custom Search Paths

```bash
# Specify multiple team search paths
go run ./cmd/hufu --agent-team-search-path "./teams,~/projects/teams,/opt/teams" "Task"
```

---

## License

This project is licensed under the Apache License 2.0 - see the [LICENSE](LICENSE) file for details.

---

## Related Links

- **Ollama**: [https://ollama.com](https://ollama.com)
- **Cobra**: [https://github.com/spf13/cobra](https://github.com/spf13/cobra)
- **ChromaDB**: [https://www.trychroma.com](https://www.trychroma.com)
- **MCP**: [https://modelcontextprotocol.io](https://modelcontextprotocol.io)
