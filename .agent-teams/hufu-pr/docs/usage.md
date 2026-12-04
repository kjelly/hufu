# GitHub pull request tasks

`hufu-pr` takes one pull request target and one read-only task. It needs a configured model and `gh` on PATH with access to
that repository. The target can be outside the project where Hufu is running.

```bash
hufu run --team hufu-pr --new "Summarize kjelly/hufu#51"
hufu run --team hufu-pr --new "Why did CI fail on kjelly/hufu#51?"
hufu run --team hufu-pr --new "Review https://github.com/kjelly/hufu/pull/51"
hufu run --team hufu-pr --new "Assess whether kjelly/hufu#51 is ready to merge"
```

From a GitHub checkout, you can also use a PR number, part of a title, or a
description. Hufu uses the GitHub.com fetch remotes visible from the original
invocation directory. When they identify one repository, that repository
supplies the scope. An explicitly named repository or URL takes precedence.

```bash
hufu run --team hufu-pr --new '審查 PR #62'
hufu run --team hufu-pr --new '審查標題提到 race integration 的 PR'
hufu run --team hufu-pr --new '審查把全規模案例移到獨立 CI 工作的那個 PR'
```

Title and description requests search PR titles and bodies in the selected
repository. If the search cannot identify one clear match, the run stops
before evidence collection. When candidates are available, the diagnostic
lists their numbers, titles, and URLs so you can rerun with an explicit target.

A structured target supplied with `--input` or `--input-file` takes precedence
over the prompt. The `action` values are
`summarize`, `triage_ci`, `review`, and `assess_readiness`. For a structured
target, set `report_language` to a tag such as `zh-Hant` to choose the final
report language. With a prose request, the target resolver derives that
language from the request or an explicit language instruction.

```bash
hufu run --team hufu-pr --new --input 'pr.target={"action":"triage_ci","repository":"kjelly/hufu","number":51}' "Check CI failures for kjelly/hufu#51"
```

For a dual-model code review, supply two distinct backend-qualified targets
with tool-calling support through the typed `pr.review-models` input:

```bash
hufu run --team hufu-pr --new \
  --input 'pr.review-models=["ollama/qwen3:8b","ollama/llama3.1:8b"]' \
  'Review kjelly/hufu#51'
```

The team declares `pr.review-models` as a model-route input, so the models
you supply on the command line or in `--input-file` are admitted into the
run's execution policy when the run starts. You do not need to list them in
`model-list`. Each target must name a direct language-model backend that is
already configured, such as `ollama/` with a reachable Ollama endpoint or a
provider entry in your Hufu configuration with its credentials. The usual
provider, authentication and policy checks apply. Hufu rejects an invalid
selector, two selectors that name the same target after normalization (for
example `local/x` and `ollama/x`), or a target whose backend is not
configured. The error names `pr.review-models` and the rejected value, and
appears before any PR evidence is collected.

Before collecting evidence, Hufu also compares the two models the way the
backend resolves them. Ollama ignores case, drops a `:local`, `:cloud` or
`-cloud` source suffix and a `https://` scheme, treats `ollama.com` as its
default host, and fills an omitted host, namespace or tag. So `ollama/Qwen3`,
`ollama/qwen3:local`, `ollama/library/qwen3:latest` and
`ollama/https://registry.ollama.ai/library/qwen3` are one model, and Hufu
rejects any two of them with both values in the error. A local and a cloud
copy of one model count as the same model. Hufu also rejects Ollama digest
references and names Ollama would not accept, because their model cannot be
compared. Digest references include `sha256-…`, `name@digest`, a runner
prefix such as `llama.cpp:sha256-…`, and a default-qualified form such as
`library/sha256-…:latest` or `ollama.com/library/<hex>:latest`. Other backends compare model names
exactly, including case.

A resumed run keeps the models frozen when it started. Omit the input when
resuming, or repeat the same value; to review with different models, start
a new run with `--new`. A resolver, the coordinator or the PR workset cannot
add models to the run.

The `reviewer` executes both passes concurrently against the same frozen PR
evidence, subject to provider concurrency limits. Each pass must submit a
valid evidence-backed report. Omit this input to use the regular single-model
review. A failed discovery pass blocks completion. Summaries, CI diagnosis
and merge-readiness assessments use the regular model selection.
To use a separate model for verification, add
`--input 'pr.verifier-model="ollama/<model>"'` with a backend-qualified
target registered in `model-list`. This input pins the verification pass
to the selected model when the run has candidates. `pr.review-models` accepts
exactly two discovery targets when supplied.

When discovery identifies candidates, the GitHub adapter collects bounded
source excerpts at the frozen head and the merge base of the frozen
comparison. It checks each candidate's location against the frozen patch
and can read up to two requested callers, guards or tests. The read-only
finding verifier tests each candidate independently. A supported finding can
be actionable even if a single model found it. The final review includes
the verifier's title, trigger, and impact for actionable findings and
identifies low-priority, inconclusive and refuted candidates. When the
verifier gives actionable candidates at the same source location the same
title, trigger and impact, the report shows them once with all of their
discovery models and verification evidence. A missing or inconsistent changed
line or missing source context leaves a candidate inconclusive. The
bounded lookups can be exhausted on larger reviews. The runtime renders
the report from the accepted decisions and keeps the full discovery and
verification results in the session.

| Action | Evidence |
| --- | --- |
| Summarize | PR title, author description, branch names and GitHub change totals |
| Diagnose CI | PR check statuses, failed steps and excerpts from up to three failing or cancelled GitHub Actions jobs |
| Review | PR metadata, checks, the complete changed-file list, and complete patches that fit the evidence budget |
| Assess readiness | Draft and merge state, GitHub review decision, checks, and up to 100 review threads |

Review takes up to 256 changed files and 128 KiB of evidence. It reserves
space for the file list before adding patches and identifies paths whose
patches are unavailable or exceed the remaining budget. The other actions
use metadata or logs and do not download patches. CI excerpts include
selected diagnostics and a bounded log tail. The availability of job logs
depends on GitHub access and retention.

The trusted GitHub adapter masks recognizable credentials before publishing
evidence. If masking would invalidate a patch's line ranges, the report lists
the patch as unavailable. The reviewer reads only the assigned artifacts using
`view_artifact`, with local filesystem tools and worker tool network access
disabled. The collector validates a JSON report against the team contract.
The reviewer ends its final response with one `hufu-declaration` block that
declares `report_status`. The runtime binds that value from the sealed work
report, and blocking acceptance requires `delivered`. A missing or unusable
declaration, or a reply that contains only the declaration, rejects the
result, whatever status the collector claims. The reviewer must run on a
local language model with runtime result collection; an external backend or
`result-transport: tool` is rejected before dispatch.

Each report identifies the GitHub base and head SHAs. Multi-request actions
verify those SHAs again before publishing evidence. Merge readiness describes
the observed GitHub signals at collection time. The `passed` count includes
GitHub's successful, skipped, and neutral checks. Cancelled checks count as
failed and qualify for CI log collection. The team reports its findings in
Hufu, and GitHub operations are read-only.
GitHub's `HAS_HOOKS` state remains `undetermined` when its other signals pass.
The read-only assessment cannot establish the outcome of a pre-receive hook.
