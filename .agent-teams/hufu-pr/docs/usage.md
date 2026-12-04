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
`summarize`, `triage_ci`, `review`, and `assess_readiness`.
The resolver records the language requested in the prompt or the language
the user writes in. Set `response_language` on a structured target to
override it explicitly with a language tag such as `zh-TW`.

```bash
hufu run --team hufu-pr --new --input 'pr.target={"action":"triage_ci","repository":"kjelly/hufu","number":51}' "Check CI failures for kjelly/hufu#51"
```

For a dual-model code review, supply two distinct backend-qualified targets
with tool-calling support through the typed `pr.review-models` input. Register both targets in the
`model-list` in your Hufu configuration so they are admitted when the run
starts.

```yaml
model-list:
  - id: ollama/qwen3:8b
  - id: ollama/llama3.1:8b
```

```bash
hufu run --team hufu-pr --new \
  --input 'pr.review-models=["ollama/qwen3:8b","ollama/llama3.1:8b"]' \
  'Review kjelly/hufu#51'
```

The `reviewer` assesses each part of the same frozen PR evidence with both
models, subject to the team's concurrency limit. Every part and model must
submit a valid evidence-backed report. Hufu builds the final report directly
from accepted results, including the evidence gaps and unavailable patches
from the evidence collection. Findings with identical locations, severity,
summary, and detail appear once with every model and source listed. Each part
keeps its analysis and limitations. If the coordinator is interrupted after all
parts were verified, resume delivers those results without contacting a model
provider. A failed report blocks completion. Omit this input to use the regular single-model review. Summaries,
CI diagnosis and merge-readiness assessments use the regular model selection.
Use `hufu results final --team hufu-pr --all-branches` to read saved final reports.

| Action | Evidence |
| --- | --- |
| Summarize | PR title, author description, branch names and GitHub change totals |
| Diagnose CI | PR check statuses, failed steps and excerpts from up to three failing or cancelled GitHub Actions jobs |
| Review | PR metadata, checks, the complete changed-file list, and complete patches that fit the evidence budget |
| Assess readiness | Draft and merge state, GitHub review decision, checks, and up to 100 review threads |

Review takes up to 256 changed files and 128 KiB of source evidence. It reserves
space for the file list before adding patches and identifies paths whose
patches are unavailable or exceed the remaining budget. Larger reviews use
up to 16 parts of at most 32 KiB each. Parts keep the frozen base and head
SHAs. Hunk fragments retain the original context and show the exact line
ranges covered in each part. An oversized diff line is marked as omitted.
A reviewer records material gaps in the context of its assigned part.
Other actions use metadata or logs and do not download patches. CI excerpts include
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
