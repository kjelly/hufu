# GitHub pull request tasks

`hufu-pr` takes one pull request target and one analysis task. It needs a
configured model and a recent `gh` on PATH with access to the target
repository. Reviews use `gh pr view --json baseRefOid` and `gh api --slurp`.
The target can be outside the project where Hufu is running.
The team definition and the `hufu` executable on PATH must come from
compatible revisions; see [Check the Hufu executable](#check-the-hufu-executable)
before a review.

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

The `reviewer` assesses each part of the same frozen PR evidence with both
models, subject to the team's concurrency limit. Every part and model must
submit a valid evidence-backed report. Summaries, CI diagnosis, and
merge-readiness assessments use the regular model selection.
To use a separate model for finding verification, add
`--input 'pr.verifier-model="ollama/<model>"'` with a backend-qualified
target registered in `model-list`. This input pins the verification pass
to the selected model when discovery reports candidates.

Each reviewer submits a `context_status` and a `requests` array, empty when
no lookup is needed. Split patches include a partial index of Go declarations
from the masked diff whenever it fits without displacing code. Use `sufficient` for a self-contained
review or a non-review action. For a missing dependency use `insufficient`
and request one or two source locations in
`requests` even with an empty `findings` array. If no locator exists, use
`unlocatable` and explain why in a `missing_context` limitation.
Use a repository-relative
path, side (`new` or `old`) and a line number or unique exact match.
Check each request independently. For secrets, redaction code and their tests,
use only an unmasked line verified on that path and side in the assigned part.
Keep other safe requests and record the unresolved impact in `missing_context`.
For non-sensitive code without a known line, use a unique exact
Go declaration such as `func resolveMode(` or `type StreamDiagnostics struct`.
The collector indexes declarations from frozen diff hunks, verified excerpts and parsed source files by snapshot.
It can correct a guessed filename within the same directory. Multiple
possible files leave a gap. A hint from a patch requires confirmation
against the pinned source. This index does not scan the entire repository
or change the reported finding's anchor.
A reviewer may attach a `hypothesis` of up to 180 characters to a request.
The integrator receives the question in the review brief. A hypothesis
does not create a finding or consume a verification slot. Record missing
evidence in limitations when there is no reachable failure to report.
`prepare-discovery` interleaves the requests across passes, deduplicates
locations, and considers up to eight. Its 16 requests and 20 seconds of
source lookup time count against the shared verification budget.

Split reviews, reviews with overlapping candidate anchors and reviews
with insufficient or unlocatable context run a read-only `integrate-pr`
pass. It reads up to 96 KiB of integration data with bounded summaries, candidate references,
numbered limitations, requested excerpts and up to 64 KiB of redacted
diff excerpts from the frozen PR. All available patches are included when
they fit. Otherwise the collector samples up to 32 files, sizes small patches
first and prefers complete hunks. The report counts clipped and omitted
patches. The collector splits larger inputs into ordered fragments of at most
32 KiB each for the same integrator. All fragments require complete read
coverage. Each finding cites one of their observed evidence keys. The integrator may request
two additional locations in one `integrate-followup` pass. Each request
includes a short question. The handoff keeps those questions separately
from the bounded report and prior candidate summaries. Its collector
charges at most six more HTTP attempts and ten seconds against the same
source budget. Any remaining requests become explicit gaps. The report discloses missing
reads and truncation. The integrator can link equivalent reviewer limitations
to earlier visible notes. Scope facts remain mandatory.
Each limitation has a `kind` and an `impact`. The report appends unique
impacts of `patch_redaction` and `evidence_redaction` to their corresponding
verified notices. Each summary line is limited to 440 bytes of encoded text. When
that shortens or omits impacts, the next line states how many are not shown in
full and gives the `hufu results report` command for the detailed record. That
record lists every distinct impact in full on its own row, within its 60 KiB limit.
Unmatched impacts remain visible as separate limitations. Original candidates
and new cross-file candidates go through the same independent verification.
The integrator receives up to 8 KiB of complete candidate claims. It may
link candidates through `candidate_duplicates` when they describe the
same trigger, cause and impact at the same file, side and line. The
collector verifies references and keeps up to three aliases per
representative before applying the verification cap. Verification retains
the original claims and attribution, and the strongest severity applies.
Unlinked candidates remain independent even on the same line.
Both collectors always run to record their decisions. A self-contained single
part without overlapping candidates skips both integrator workers and performs no discovery source reads.

When discovery identifies candidates, the GitHub adapter collects bounded
source excerpts at the frozen head and the merge base of the frozen
comparison. It checks each candidate's location against the frozen patch
and can read up to two requested callers, guards, or tests. For a Go line or
unique match the collector prefers the enclosing function when it fits in
8,192 bytes. The verifier can also receive up to three complete
same-file callers or callees found by name, including guards and tests.
These hints require checking receiver identity. Cross-file dependencies
can be requested explicitly.
The collector checks the hashes, order, review identity, pass and
revision of prior discovery artifacts before reusing successful excerpts.
Covered lines and identical source requests can reuse those reads.
The verifier receives up to 24 KiB of additional excerpts, prioritizing
the anchor directory and yielding space to requested evidence.
The source reader scans each entire file for credentials before extracting
any lines. For Go source, it replaces affected lines with placeholders
when masking preserves physical line numbers. An excerpt whose anchor line is
masked, or a file-wide request containing masked lines, records a gap. Other excerpts stay
readable and list the placeholder lines in `masked_lines`; those lines cannot
establish a claim. A changed line count or incomplete credential
scan withholds the entire file, as does a mask inside a multi-line Go string or block comment. Other files, oversized functions and parse failures use a
bounded window around the physical source line.

The read-only `finding-verifier` tests each candidate independently.
Up to four candidates get one task each so that each worker sees only its
own evidence key. Larger inventories use batches of at most four candidates
within the existing fifteen-task limit. Every decision must still cite the
artifact assigned to its own candidate ID. At submission, the initial
verification and both rechecks compare each decision with the frozen plan
for that batch. A mismatch goes back to the same verifier within its step
budget. Collection checks the accepted decisions again. When
a material premise needs another caller, callee, guard, producer or test,
an `inconclusive` decision can request up to two additional locations.
Two local actions, `collect-more-1` and `collect-more-2`, record the
request count even when it is zero so the final report can bind every
pass on replay. Only requested candidates trigger GitHub lookups and
`recheck-1` or `recheck-2` verification. Each pass carries forward
the original change and the verified excerpts. The latest accepted decision
replaces only its own candidate. After two passes any outstanding request
remains inconclusive. Both actionable and low-priority observations require
a concrete trigger and impact. A direct contradiction is refuted. When only secondary context has a
gap, the verifier can set `refutes_anchor: true` on a refutation if the
verified anchor alone disproves a necessary premise. This exception
cannot authorize an actionable or low-priority decision.
A supported finding can
be `actionable` even if a single model found it. The default final review
includes the verifier's `title`, `trigger`, and `impact` for actionable
findings and lists low-priority observations. When inconclusive or refuted
candidates exist, it reports their counts without listing their individual
contents and points to `hufu results report --team hufu-pr` (or
`hufu results report --team hufu-pr --all-branches --run <run-id>`) for the
full per-candidate review record. Each reason can display up to 2,000 Unicode characters before escaping.
Large reports shorten explanations to respect publication and runtime
budgets. The stored decisions retain the complete reasons. When the
verifier gives actionable candidates at the same source location the same
`title`, `trigger`, and `impact`, the report shows them once with all of
their discovery models and verification evidence. A missing or inconsistent
changed line or missing material source context leaves a candidate `inconclusive`.
The candidate evidence states why the change could not be checked. Its
`gap_kind` is `github_patch_gaps` for a patch that GitHub omitted or
truncated, `patch_budget` for a patch beyond the evidence budget,
`patch_redaction` for a patch withheld after credential masking, and
`no_matching_changed_line` when the patch is available and the line or its
content differs. The adapter attempts each merge-base and file lookup up to
three times when GitHub times out or returns a 5xx response. All passes
share 24 file lookups (including rereads between passes), 48 requests
and 60 seconds of collection time. Model time between passes is excluded. A response for another base
SHA or path is rejected without a retry.
The bounded lookups can be exhausted on larger reviews. Hufu renders the
final report directly from the verified completion result, including
evidence gaps and unavailable patches, and keeps full discovery and
verification results in the session. If the coordinator is interrupted after
the workflow has verified the parts, finding review, and publication status,
resume delivers those results without contacting a model provider.
Use `hufu results final --team hufu-pr --all-branches` to read saved final reports.

### Check the Hufu executable

The integration result contract (`schemas/integration-v1.json`) declares an
evidence selector on `counter_evidence`, which the integrator may omit. Only
a Hufu executable built from revision `1d5413a9` (#255, 2026-12-19) or later
accepts that. The `v2.1.0` release predates it. An older executable running
this team definition rejects a valid integrator result that omits the field.
`submit_result` reports `source_invalid` with:

```text
/structured_payload/counter_evidence: observed evidence selector requires an array
```

The run then ends as `blocked` / `policy_violation` with exit code 7. This is
an outdated executable. The model did not make a mistake, and the outcome
says nothing about the PR under review. Hufu does not compare the two
revisions for you, so check before the review:

```bash
command -v hufu      # the executable the run will use
hufu version         # for example: hufu dev+9f53031deb41
git -C <hufu-checkout> merge-base --is-ancestor 1d5413a9 <revision> && echo supported
```

`<revision>` is the part after the last `+` in the first line of
`hufu version`, without any `.dirty` suffix. If the check prints nothing, or
the line shows no revision, update the checkout,
rebuild with `mise run build` from its root, and put the new `hufu` where
`command -v hufu` points. Then start the review again with `--new`. A saved
run also records the executable in `hufu_build`; `hufu inspect run` shows it.

With a supported executable the integrator may omit `counter_evidence` or
submit `[]`. `null`, a value that is not an array, and an entry citing an
evidence key the task did not read are still rejected.

### Publish a code review

Enable publication with `--input pr.publish-review=true` when running `review`.
The GitHub CLI account must be able to comment on the PR and create issues in
the repository.

```bash
hufu run --team hufu-pr --new --input pr.publish-review=true \
  'Review kjelly/hufu#51'
```

After every review pass and finding verification delivers a verified report,
Hufu checks the current PR state through `gh`. An unmerged PR gets a review
summary in its conversation. A merged PR gets an issue in the same repository
with the original PR link, reviewed commit SHAs, verified findings, and
limitations. Re-running under the same GitHub account updates its matching
Hufu comment or issue for that PR. A different account can create a separate
publication. If the same account has multiple matching publications, keep one
before rerunning.
Read the verified publication URL with `hufu results report --team hufu-pr`.
If the create request gets no confirmed response, Hufu keeps the verified
report and records the attempt without claiming publication. If the run was
interrupted before verification, use `hufu resume --team hufu-pr --run <run-id>`
with the original workspace and model settings; do not start a new review to
check the outcome. Verification looks for the original account, destination,
marker, and submitted body. It only reads GitHub. If it cannot confirm a
match, the run reports that operator attention is needed and does not send
another create request. Check the original PR conversation or repository
issues before taking any manual action.

A changed reviewed head still stops an initial publication. This recovery
covers a recorded ambiguous create, not a lost update (`PATCH`) response or a
process killed before the create attempt could be recorded.
Omit `pr.publish-review` for read-only analysis. Publication applies only to
`review`; another action with `pr.publish-review=true` fails while Hufu
resolves the target, before it reads the checkout or calls GitHub.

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
the patch as unavailable. The `reviewer` and `finding-verifier` read only the
assigned artifacts using `view_artifact`, with local filesystem tools and
worker tool network access disabled. Each worker delivers its structured
payload in one accepted `submit_result` call. Hufu adds the frozen PR scope
and the observed files read, validates the cited evidence, and requires a
verified result from every model assigned to each part or batch.

`ollama/deepseek-v4.1-flash:cloud` uses `reasoning-effort: none` by default. Its
reasoning stream can otherwise exhaust the output budget before it submits a
report. `ollama/glm-5.3-flash:cloud` and other reviewer targets use `low`.
The `integrator` and `finding-verifier` follow the same settings. Without them
either model could spend its whole 16,384-token budget on reasoning after the
last read. `--var PR_REVIEW_DISABLE_THINKING=true` requests `none` for every
reviewer, integrator and verifier model. Ollama translates this to disabled
thinking on supported models.
Inspect the run trace for `provider_invocation_settled` events to see the
finish reason and token usage when the provider reports them.

Each report identifies the GitHub base and head SHAs. Multi-request actions
verify those SHAs again before publishing evidence. Merge readiness describes
the observed GitHub signals at collection time. The `passed` count includes
GitHub's successful, skipped, and neutral checks. Cancelled checks count as
failed and qualify for CI log collection. The team reports its findings in Hufu.
GitHub's `HAS_HOOKS` state remains `undetermined` when its other signals pass.
The read-only assessment cannot establish the outcome of a pre-receive hook.

## Measuring review stability on real pull requests

For the phase-two length events and how to check individual provider calls,
see the [compactor investigation](compactor.md).

The probes below measure one tool submission. The `stability` command
measures whether a read-only review of a real pull request runs from start
to a valid saved report. Its statistics are computed offline from recorded
runs. Only `run -live` starts a model.

`stability/samples.json` fixes the targets: 34 merged pull requests in five
classes (`small`, `large_multi_part`, `cross_file`, `sensitive` and
`dual_model`) with the base and head SHAs GitHub reported on the selection
date. Classes are selection hypotheses, not review results. The report puts
those SHAs next to the SHAs each review froze and marks a difference. A
frozen base or head counts only as a 40-character lowercase hexadecimal SHA.
Each is checked on its own; a missing, abbreviated, uppercase or otherwise
malformed one prints as `unknown` and is never filled in from the sample or
from the other side.

Check the tool without any model, network or credential:

```bash
mise exec -- go test -p 2 -count=1 ./.agent-teams/hufu-pr/stability
mise exec -- go run ./.agent-teams/hufu-pr/stability report -samples .agent-teams/hufu-pr/stability/samples.json
```

The following **opt-in** command starts one real review per target and
consumes model quota. It refuses to start without `-live`, a token and time
limit for each review, and a token and time budget for the whole benchmark.
Run it from the checkout whose team definition is under test, after
[checking the Hufu executable](#check-the-hufu-executable).

```bash
mise exec -- go run ./.agent-teams/hufu-pr/stability run -live \
  -samples .agent-teams/hufu-pr/stability/samples.json -dir <benchmark-dir> \
  -review-models ollama/<model-a>,ollama/<model-b> \
  -max-total-tokens 2000000 -max-duration 1800 \
  -token-budget 68000000 -time-budget 61200
```

Each review runs as `hufu run --team hufu-pr --new` in its own workspace
under `<benchmark-dir>/workspaces/<settings-id>` with `pr.publish-review=false`,
`--max-total-tokens` and `--max-duration`. `dual_model` targets also get
`pr.review-models`; the others use the configured default route. The command
appends one record per review to `<benchmark-dir>/records.jsonl` and writes
`settings-<id>.json` with the Hufu version, the team revision, the models,
the limits, the sample file hash and the start date. The settings ID covers
all of these except the start date and the two whole-benchmark budgets. A
target that already has a live record or a workspace for the same settings ID
is never run again, so an interrupted benchmark can be continued and a failed
or interrupted first execution stays on record. Earlier reviews count against
the budgets when it continues; raise a budget to run the remaining targets.
The default route comes from the local Hufu configuration and is not part of
the ID, so keep it unchanged during a benchmark. The report lists the routes
the reviews used. A review is not started when the remaining budget cannot cover
its limit; that target is reported as not run. An unmeasured review is
charged its full limit.

When the command is stopped before a review starts, including before the
first one, it starts no further target and exits with an error. A target that
was not started gets no record, stays `not_run`, and is charged nothing. A
review that was already running when the command was stopped keeps the record
of what it saved, and continuing does not run it again.

Read the result at any time:

```bash
mise exec -- go run ./.agent-teams/hufu-pr/stability report \
  -samples .agent-teams/hufu-pr/stability/samples.json \
  -records <benchmark-dir>/records.jsonl -settings <benchmark-dir>/settings-<id>.json \
  [-annotations annotations.json]
```

The report states separately that the tool is checked offline, how many
sample targets have a live first execution, and whether the suggested
thresholds (direct completion at least 95%, cumulative at least 98%) are
met. The thresholds are `not evaluable` until every sample target has a live
first execution.

| Term | Rule |
| --- | --- |
| Version | Hufu revision (12 characters), team revision and settings ID. Runs of different versions are reported in separate sections. |
| First execution | The earliest record of a target in a version. Only it can count as direct or automatically repaired. |
| Completed | Run outcome `completed`, acceptance `passed`, and a saved report that reads back with a final response. |
| `direct` | First execution completed with no automatic repair. |
| `auto_repaired` | First execution completed after protocol or coordinator-policy repair in the same run. |
| `completed_after_intervention` | First execution did not complete; a later run did. |
| `incomplete` | No recorded run completed. |
| Denominator | Targets with a usable first execution. `not_run`, `first_run_missing` and `not_read_only` targets are excluded and listed under missing data. |
| Repair success | Of first executions that attempted a repair, those that completed. |
| Redone work | Tasks an earlier run finished that a follow-up run executed again, by workflow stage and position. |
| Blocked stage | For a first execution that did not complete, the stage whose task ended `blocked`, `error` or `protocol_incomplete`. Skipped, pending and unfinished tasks do not count. It is `unknown` when no task or more than one stage ended that way. |

Every rate is printed with its numerator and denominator, and an empty
denominator prints `no samples`. A missing duration, token count, retry
count or repair count is counted as missing, never as zero. The same run
recorded twice is counted once.

To record a follow-up after a person intervened, save that run's report and
add it with the intervention that produced it. `-trace` and `-routes` are
optional; without them the token count and the redone work are missing. A
trace must carry the same `data.run_id` as the report. `import` rejects a
trace of another run, or one that names no run, and writes no record; import
again with the right trace or without `-trace`. A trace of the same run with
no usage data leaves the token count missing.

```bash
hufu results report --team hufu-pr --all-branches --workspace <workspace> --run <run-id> --output json > report.json
hufu inspect trace <run-id> --workspace <workspace> --output json > trace.json
hufu inspect routes <run-id> --workspace <workspace> --output json > routes.json
mise exec -- go run ./.agent-teams/hufu-pr/stability import -records <benchmark-dir>/records.jsonl \
  -report report.json -trace trace.json -routes routes.json \
  -intervention manual -team-revision <revision> -settings-id <id>
```

Use `-intervention new_session` for a review restarted with `--new`. Records
hold the target, run ID, revisions, routes, outcome, counts and SHAs. They
hold no prompt, path, account or model text, so the report can be shared and
each row traced to its run with `hufu inspect run <run-id>`.

An annotation file holds an independent reviewer's judgment of one run's
report. State what the reviewer examined in `scope`.

```json
{"annotations": [{"target": "kjelly/hufu#255", "run_id": "<run-id>", "scope": "whole diff, no tests executed",
  "findings": [{"id": "1", "verdict": "confirmed", "reported_severity": "high", "expected_severity": "medium", "evidence_lost": false}]}]}
```

`verdict` is `confirmed`, `false_positive`, `missed` or `undetermined`. The
report counts each verdict, lost evidence and severity changes. An annotated
run that did not complete is listed as not assessed and adds to no count: a
blocked review is not evidence of a defect-free pull request. Annotations
are matched by `run_id`. One repeated with the same content is counted once
and the report states how many repeats it ignored. When annotations of
one run differ, including in their target, the run is listed as not assessed
and none of them counts until the file is reconciled.

The tool does not rerun a target, resume a run, extract findings from a
report or price tokens. It has not been run against the models; see the
report's status section for what a given result covers.

## Comparing evidence sizes

The offline test checks synthetic diff sizes and stream classification.
The following opt-in command also sends nine synthetic requests through
local Ollama at `127.0.0.1:11434` to `ergo:cloud`. It consumes cloud quota.
Each request allows 90 seconds and up to 16,384 output tokens.

```bash
mise exec -- go test -p 2 -timeout 15m -count=1 -v ./.agent-teams/hufu-pr/evidence -run '^TestReviewEvidenceSizeComparison$' -args -live-review-size
```

Each round rotates 2, 16 and 32 KiB prefixes of the same fictional Go diff.
Reasoning effort stays at `low`. Compare the frequency of `length` separately
from `stop` without a tool call. A submitted sample means the stream ended
with a `submit_result` call containing JSON. This probe uses a simplified
schema and executes no tools or workflow validation. It cannot establish
that a real PR or a repair turn will succeed.

### Comparing reviewer tools across models

Run the offline checks first. The mock reviewer test compares the complete
submission tool sent to the provider after the evidence reads with
`evidence/testdata/reviewer-submit.json`. If that snapshot drifts, inspect
the mock request and update the fixture before comparing models. The stored
report schema includes runtime-owned fields that the model never sees.

```bash
mise exec -- go test -p 2 -count=1 -timeout 15m ./.agent-teams/hufu-pr/evidence ./internal/team -run '^(TestReviewEvidenceSizeComparison|TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort)$'
```

The following **opt-in** command consumes cloud quota through local Ollama.
It sends 36 sequential requests with a combined output ceiling of 589,824
tokens. Use it separately from `-live-review-size`. A failed request counts
as a trial and is never retried by the harness.

```bash
mise exec -- go test -p 2 -count=1 -timeout 60m -v ./.agent-teams/hufu-pr/evidence -run '^TestReviewEvidenceSizeComparison$' -args -live-review-matrix
```

Each of three rounds covers both models, both tool definitions and all three
prefix sizes. The order rotates. The user prompt and requested reasoning
effort (`low`) stay fixed, including on DeepSeek, whose reviewer default is
`none`. The tool definition varies as a whole, including its description.
The only advertised tool is inert. The probe records counts and finish
reasons without logging generated text or arguments.

`submitted` requires a single JSON submission ending in `tool_calls`.
`schema_valid` additionally checks those arguments against the advertised
parameters. It says nothing about review quality, runtime-owned bindings
or acceptance by the full workflow. Treat a failed stream as missing data.

#### Observations on 2026-12-16

These observations used the tool snapshot at `8ef5612b` (before #188 added
`requests[].hypothesis`). The command above uses the current snapshot;
the updated tool was checked offline, not rerun on the cloud models.

All 36 streams completed. The last column lists completion tokens in round
order. All 31 tool finishes contained one schema-valid submission. The five
`stop` finishes did not yield a qualifying submission.

| Model | Tool | KiB | length | stop | tool_calls | Valid | Output tokens |
|---|---|---:|---:|---:|---:|---:|---|
| deepseek-v4.1-flash:cloud | reviewer | 2 | 0 | 0 | 3 | 3 | 324, 291, 336 |
| deepseek-v4.1-flash:cloud | reviewer | 16 | 0 | 0 | 3 | 3 | 402, 300, 439 |
| deepseek-v4.1-flash:cloud | reviewer | 32 | 0 | 0 | 3 | 3 | 404, 341, 668 |
| deepseek-v4.1-flash:cloud | simple | 2 | 0 | 0 | 3 | 3 | 195, 245, 202 |
| deepseek-v4.1-flash:cloud | simple | 16 | 0 | 0 | 3 | 3 | 298, 214, 236 |
| deepseek-v4.1-flash:cloud | simple | 32 | 0 | 0 | 3 | 3 | 240, 507, 305 |
| ergo:cloud | reviewer | 2 | 0 | 0 | 3 | 3 | 297, 404, 412 |
| ergo:cloud | reviewer | 16 | 0 | 0 | 3 | 3 | 310, 476, 423 |
| ergo:cloud | reviewer | 32 | 0 | 0 | 3 | 3 | 297, 873, 289 |
| ergo:cloud | simple | 2 | 0 | 1 | 2 | 2 | 437, 378, 219 |
| ergo:cloud | simple | 16 | 0 | 2 | 1 | 1 | 294, 353, 798 |
| ergo:cloud | simple | 32 | 0 | 2 | 1 | 1 | 394, 348, 311 |

The larger prefixes did not reproduce exhaustion in these single-turn
trials. Only the simple tool on Ergo produced `stop`, including at 2 KiB.
With three trials per cell, a fictional repetitive diff and no prior tool
history, the experiment cannot identify the cause of exhaustion during
a real review or establish a safe evidence size.
