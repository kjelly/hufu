# Hufu documentation map

> Status: active
> Authority: normative
> Verified-Commit: `4e40ed0`
> Supersedes: the undocumented flat `docs/` layout
> Superseded-By: —

This directory is organized by document lifecycle and authority. The file you
are reading is the navigation and precedence contract; it is not a substitute
for code, tests, or an accepted ADR.

## Authority order

When two sources disagree, use this order:

```text
code + tests
    > accepted ADR
    > active normative architecture/spec
    > reference
    > guide
    > deprecation record
    > archive / postmortem / historical plan
```

An implementation plan or report in `archive/` must not be used as a request
to re-create an abstraction that already exists in the runtime.

## Active documentation

### Architecture and normative contracts

- [Responses API integration](architecture/responses-api.md) — explicit protocol
  configuration, provider boundaries, admission, accounting,
  durable binding and offline acceptance gates.

- [Execution runtime](architecture/execution-runtime.md) — canonical
  `ExecutionTarget` / `ExecutionBackend` model, admission, replay, and legacy
  compatibility.
- [Decision-aware runtime](architecture/decision-runtime.md) — decision
  stages, evidence, deterministic aggregation, routing, and commit gates.
- [DecisionPrimitive](architecture/decision-primitive.md) — bounded typed
  decisions, backend contracts, strict sidecar mapping, the System One
  decision-model adapter, the standalone `hufu decisionrt` CLI, native
  agent-team tools, and runtime control decisions.
- [有界唯讀診斷 belief loop（提案）](architecture/bounded-diagnostic-belief-loop.md)
  — staged proposal with offline fixtures, preparation, journal/replay and
  read-only inspection; live episodes and dispatch remain deferred.
- [Decision authoring UX](architecture/decision-authoring-ux.md) — canonical
  profile/request/routing schema, compatibility normalization, inspection,
  and dry-run migration contract.
- [Run outcome](architecture/run-outcome.md) — the policy implemented by
  `EvaluateRunOutcome` and `CompletionGate`.
- [Unified observability inspector](architecture/unified-observability-inspector.md)
  — read-only run, task, evidence, context, trace, and replay projections.
- [Operator experience](architecture/operator-experience.md) — explicit protocol contract with offline validation;
  scope, overview snapshot, deterministic next-action, CLI/TUI presentation,
  compatibility, and incremental delivery contract.
- [Model metadata](architecture/model-metadata.md) — model profile evidence,
  runtime introspection, and effective context admission.
- [Cost governance and portable team packages](architecture/cost-governance-and-portable-team-packages.md)
  — implementation-ready generation-cost admission, replayable projections,
  deterministic team packaging, inspection, and atomic local installation.
- [Chat-first TUI](architecture/chat-tui.md) — `hufu chat --ui chat`: turn
  controller, data authority, keys, and commands.
- [Workset](architecture/workset.md) — artifact-backed fan-out, immutable
  expansion receipts, typed results, and group verification.
- [Memory learning](architecture/memory-learning.md) — outcome attribution,
  replayable experience, and L3/L4 rollout boundaries.
- [Memory promotion](architecture/memory-promotion.md) — review-gated LTM,
  policy, and skill promotion.
- [Hybrid retrieval lineage scope](architecture/hybrid-retrieval-lineage-scope.md)
  — draft authorization design for exact, lexical, and vector retrieval; the
  current 100K workaround remains until the design is accepted.
- [Workspace versioning](architecture/workspace-versioning.md) — content-addressed
  snapshots of the subject root that session fork, checkout, and restore
  switch between; modes, locks, recovery, and GC.
- [SQLite maintenance policy](architecture/sqlite-maintenance-policy.md) —
  discovery evidence and the still-unmet authorization contract for any
  explicit maintenance operation.
- [Strict verification design](architecture/strict-verification.md) — a draft
  mechanism design and acceptance-case reference; code and tests remain
  authoritative for implementation status.

### Guides and references

- [Personal Web console](guides/personal-web.md) — submit tasks and browse saved team results from a browser.
- [Provider API protocol](reference/api-protocol.md) — explicit Chat/Responses
  selection, content/option limits, context accounting and resume diagnostics.

- [Responses API implementation evidence](reference/responses-api-validation.md) —
  baseline validation and incremental offline implementation results.

- [Test layers](reference/test-layers.md) — short/integration entry points, automatic
  membership, moved-case inventory and conservative parallelization for issue #32.
- [hufu-pr offline regression map](reference/hufu-pr-offline-regression.md) — the
  read-only PR review cases of issue #296, their tests, rerun commands and CI gates.
- [Read-only PR review stability, 31 December 2026](reference/hufu-pr-stability-2026-12-31.md)
  — first-run outcomes, repairs and blockers for the 34 fixed PRs in issue #331.
- [Tool execution baseline](reference/tool-execution-baseline.md) — offline policy decisions, adapter calls and benchmarks.
- [Operation policy](reference/operation-policy.md) — mode compatibility, storage upgrade, rollback and offline results.
- [Test performance baseline](reference/test-performance-baseline.md) — cache-separated
  Go test measurements, profiles and regression-contract inventory for issue #26.
- [Issue 26 performance acceptance](reference/issue26-performance-acceptance.md) —
  reproducible co-located captures, raw audits and completed measurement report.

- [定性 belief 基礎](reference/qualitative-belief.md) — provenance-bearing claims,
  explicit support/counterevidence, gaps and retractions; standalone pure Go API
  without runtime, storage or CLI integration.
- [Team manifest contracts](reference/team-manifest-contracts.md) — static
  execution contracts, workflow boundaries, compatible aliases and preview migration.

- [Replayable Bayesian belief state](reference/belief-state.md) — team models,
  receipt-scoped inference, journal recovery, and read-only inspection.
- [Diagnostic preparation and offline shadow](reference/diagnostic-preparation.md)
  — off-only runtime contracts, exact ranking, paired baseline, fixture episode
  journal/replay and read-only inspection.

- [Decision authoring](guides/decision-authoring.md)
- [Agent-team DecisionPrimitives](reference/decision-primitives.md) — trusted
  catalogs, explicit grants, bounded tool calls, and durable replay.
- [Offline CI failure report](reference/ci-failures.md) — replay sanitized job and test outcomes.
- [Monthly model reassessment](reference/model-reassessment.md) — manual and cron replay, collection budgets and approved imports.
- [Operator step-risk model evaluation](reference/step-risk-model-evaluation.md)
  — labeled step corpus, System One model comparison, `min-confidence` sweep,
  and the reproducible `scripts/step-risk-eval.py` harness.
- [Runtime control decisions](reference/control-decisions.md) — the shared
  `decision-runtime` transport every runtime decision inherits, off/active
  policy and per-point overrides for the agent matcher, unattended `ask_user`,
  path reviewer, and guard reviewer, and how to read their evidence.
- [Read-only runtime inspection](guides/inspect.md)
- [Historical task results](guides/historical-results.md) — team-scoped offline
  result lookup and source-linked LLM history queries without run IDs.
- [Managed workspace migration](guides/workspace-migration.md)
- [Operator journeys](guides/operator-journeys.md)
- [Operator CLI migration](guides/operator-cli-migration.md)
- [Operator troubleshooting and recovery](guides/operator-troubleshooting.md)
- [Operator experience preview and fallback](guides/operator-experience-preview.md)
- [最小 Chrome 遠端桌面](guides/chrome-desktop.md) — noVNC／CRD 共用桌面與預設 CDP。
- [SSH tool](guides/ssh-tool.md)
- [Action providers](reference/action-providers.md) — team-owned command,
  embedded Go, and MCP tool adapters for structured runtime actions.
- [Canonical context SQLite schema](reference/context-sqlite-schema.md)
- [Semantic memory retrieval](reference/semantic-retrieval.md) — off, shadow,
  active, and auto (per-request script routing) Ollama embedding lane for
  canonical memory, per-item freshness, and the `hufu context semantic`
  commands.
- [Team authoring baseline](reference/team-authoring-baseline.md) — pre-change
  build, full-suite, vet, lint, and coordinator-fallback evidence.
- [Context delivery baseline](reference/context-delivery-baseline.md) — pre-change
  full-suite results and the Unix socket temporary-path requirement.
- [Context delivery evaluation](reference/context-delivery-evaluation.md) — provider
  diagnostics, offline coverage and the extra-model baseline blocker.
- [Context query offline evaluation](reference/context-query-offline-progress.md) —
  bounded hints, paired receiver quality and PR-01 source-bound measurements.
- [Context query active evaluation](reference/context-query-active-evaluation.md) —
  explicit opt-in, runtime compatibility, final validation and measured limits.
- [Operator experience Phase 0 baseline](reference/operator-phase0-baseline.md)
  — preserved CLI contracts, deterministic journey corpus, and usability
  measurement entrypoint.
- [Cost and team-package Phase 0 baseline](reference/cost-package-baseline.md)
  — verified generation-call, persistence, schema, and package-ownership
  boundaries used by the implementation-ready cost/package contract.
- [Generated operator command reference](reference/operator-command-reference.md)
- [Workspace command reference](reference/workspace-command-reference.md)
- [Workspace versions SQLite schema](reference/workspace-versions-sqlite-schema.md)
- [Operator release readiness](reference/operator-release-readiness.md)
- [Operator requirement traceability](reference/operator-requirement-traceability.md)
- [Operator usability evaluation](reference/operator-usability-evaluation.md)
- [Improvement artifact schemas](reference/improvement-artifact-schemas.md)
- [Controlled harness probes](reference/controlled-harness-probes.md)
- [Agent definition format](reference/agent-format.md)
- [Configuration path expansion](reference/config-path-expansion.md) — single-pass
  `~`/`$VAR`/`${VAR}` expansion rules for effective profile `input-file` and
  `var-file` settings, `$$` escaping, and the path-field support inventory.
- [Skill discovery](reference/skill-discovery.md)
- [Execution compatibility sunset](deprecations/execution-compatibility.md)
- [Workset path fan-out deprecation](deprecations/workset-path-fanout.md)
- [Review scope template-variable bridge](deprecations/review-scope-template-var.md)
- [Legacy chromem memory store](deprecations/legacy-memory-store.md)
- [Accepted runtime-integrity ADR](adr/0001-runtime-integrity-improvements.md)

### Planning

- [DAG 派工掃描改善計畫](implementation-plans/vpp-inspired-agent-scheduling.md) — 離線量測重複掃描，驗證跳過非待派工前綴後的派工順序、重試與取消。
- [Agent runtime 功能補齊](implementation-plans/agent-runtime-completion.md) — 決策設定繼承、step 歸因、離線恢復回歸與跨 run economics 比較。

- [Runtime result collection](implementation-plans/runtime-result-collection.md)
- [Failed result collection recovery](implementation-plans/failed-result-collection-recovery.md)
  — remove ordinary workers' submit_result dependency through tool-free result
  collection, durable work evidence, bounded repair and compatible replay.
- [Fixed collection decision binding](implementation-plans/fixed-collection-decisions.md)
  — implementation-ready runtime assembly, durable decision slots, model inference
  under no-net, and hufu-code-review adoption with offline validation.
- [Controlled harness improvement](implementation-plans/controlled-harness-improvement.md)
  — paired structured-result probes, durable budgets, bounded proposals and
  review bundles, with offline acceptance.

- [Native image runtime](implementation-plans/native-image-runtime.md) — staged native image I/O, scope, persistence, offline validation and [implementation evidence](implementation-plans/native-image-runtime-progress.md).
- `implementation-plans/` contains active, versioned delivery plans. Plans are
  reference material subordinate to code, tests, and normative contracts;
  completed or superseded plans belong in `archive/implementation-plans/`.
- [Context delivery implementation plan](implementation-plans/context-delivery.md)
  — offline delivery assertions, bounded query hints, and explicit opt-in rollout.
- [Historical task results and LLM query plan](implementation-plans/historical-task-results-llm-query.md)
  — proposed natural-language history queries, durable result lookup, and source-linked answers without requiring run IDs.
- [Current roadmap](roadmap.md) — a small navigation list of active follow-up
  work. It is not an implementation-state database.

## Archive

- [Hufu Web 持久化任務佇列與配額冷卻續行](archive/implementation-plans/web-persistent-job-queue.md)
  — 佇列、冷卻續行及兩筆 Ollama Cloud 真實驗收紀錄。

- [Team YAML implementation record](implementation-plans/team-yaml-simplification.md)
  — completed coordinator lint correction, single-file presets, and inline
  workers; retained at the requested path with `Status: historical`.
- `archive/superseded-specs/` contains replaced architecture and consumer
  specifications, including the former `SubagentProvider`-first model and the
  old coding-team implementation spec.
- `archive/implementation-plans/` contains plans whose implementation has
  landed or whose remaining work is tracked elsewhere, including the
  [SQLite optimization implementation record](archive/implementation-plans/hufu-sqlite-optimization-plan.md),
  the [managed workspace registry implementation record](archive/implementation-plans/hufu-workspace-registry-improvement-plan.md),
  the [team action catalog implementation record](archive/implementation-plans/team-action-catalog.md),
  the [MCP-backed action provider implementation record](archive/implementation-plans/mcp-action-provider.md),
  the [DecisionPrimitive System One backend implementation record](archive/implementation-plans/decision-primitive-systemone-backend.md),
  the [DecisionPrimitive control decisions implementation record](archive/implementation-plans/decision-primitive-control-decisions.md),
  the [learning runtime gap closure record](archive/implementation-plans/learning-runtime-gap-closure.md),
  the [semantic retrieval runtime record](archive/implementation-plans/semantic-retrieval-runtime.md),
  the [EventStore memory query implementation record](archive/implementation-plans/eventstore-memory-query-implementation-plan.md),
  and the [replayable Bayesian belief implementation record](archive/implementation-plans/belief-evidence-implementation-plan.md).
- `archive/migration-reports/` contains completed cutover evidence and reports.
- `archive/roadmaps/` contains the retired large backlog roadmap.
- `archive/analyses/` contains investigations and proposals retained for
  historical context.
- `postmortems/` contains incident evidence and remediation history; it is not
  a runtime contract.

Historical documents remain intentionally unchanged where possible. Their
location is the lifecycle signal. If an archived document is useful for a
current change, verify every claim against code and tests first.

`docs/tmp/` is gitignored scratch space for local work and is not part of the
documentation authority chain. Do not link production guidance to files there.

## Document header

Every non-archived document should begin with these fields:

```text
Status: active | draft | deprecated | superseded | historical
Authority: normative | reference | guide
Verified-Commit: <commit or date>
Supersedes: <document or —>
Superseded-By: <document or —>
```

New code comments and active documents must use the canonical path of the
document they cite. Do not introduce a bare `spec.md §...` reference: the
repository has had several unrelated files with that name. Avoid machine-local
file-URI links and validation evidence that depends on a developer's home
directory.

`bin/check-docs` checks lifecycle headers in active documents and relative
links in active and archived documents. For an implementation claim that names
a Go function, use a link labeled `Go function: FunctionName` to its `.go`
file; the checker also verifies that the function is declared there.
