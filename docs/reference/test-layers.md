# Test layers

> Status: active
> Authority: reference
> Verified-Commit: `300041b84e45e7c53549bd53c753b6b0ac6ad860` (implementation base)
> Supersedes: undocumented short-mode membership
> Superseded-By: —

The entry points below implement [issue #32](https://github.com/kjelly/hufu/issues/32).
Run them from the repository root with the pinned mise toolchain. The package
universe includes `./...` and `./.agent-teams/hufu-dev/diagnostic-pilot/...`.
Every active top-level `Test` function is in short or integration; existing opt-in and
platform restrictions still apply. This is an incremental classification:
short still includes unreviewed persistence/process tests. It is not yet a
promise that every short test is a pure unit test.

| Entry | Local command | Required CI coverage |
| --- | --- | --- |
| Short, including pure unit tests | `mise run test-short` | Four race package groups: cli, team (six ordinary and three bounded-parts lifecycle shards), improver, other. Pushes to `main` and manual runs only |
| Reviewed process/PTY, persistence, architecture/generator cases | `mise run test-integration` | Three ordinary shards with race and no short flag. Pushes to `main` and manual runs only |
| Complete offline regression | `mise exec -- go run ./scripts/testlayers -layer full` | Four `cgo-free` shards execute all tests with `CGO_ENABLED=0`, a 20-minute package deadline, and no short flag. This is the test execution of a pull request |
| Active test inventory | `mise run test-inventory` | Every short/integration invocation validates the same discovered sources |
| Codex App Server integration | Partially active | Hermetic JSON-RPC transport tests run with a fake server; backend integration and live tests remain paused while the backend is temporarily unsupported |

`mise run test` runs the full local suite without `-short`. It first runs
all packages except the exact `internal/team` package without filters.
It then runs five sequential `internal/team` groups. Tests starting with
`TestA` through `TestG`, `TestH` through `TestQ` (except the multipart
lifecycle), and `TestR` have separate timers. The complement of `Test[A-R]`
includes examples, fuzz seeds and any other names. The final group runs
`TestHufuPRReviewsBoundedPartsForEveryModel` with all its subtests.

Each invocation retains `-p 2` and `-timeout 30m`. The task stops on the first
failure. This split limits cumulative time per group without promising a
shorter total run. The task accepts only `-count=1`, `-json`, `-v` and `-race`
so extra flags cannot override coverage or deadlines.
Use `mise run test -- -count=1 -json` for uncached timing
and `mise exec -- go test -p 2 ./internal/team -run ...` for targeted tests.

Live Codex smoke tests report
skipped even with `HUFU_CODEX_SMOKE=1`. Shared runtime tests continue to run.
All entry points retain normal Go build tags. Example tests and
fuzz seed corpora remain in short/full execution; shard zero owns them when
sharding is enabled. The inventory lists top-level `Test` functions, while
example/fuzz execution is retained separately. The inventory shows the tests active for the current GOOS/GOARCH, including external test
packages, rather than inventing coverage for inactive platform files.

## SQLite test backends

Data-operation tests use private in-memory SQLite databases, not a map-based
repository fake. `context.OpenSQLiteInMemory(projectionDir)` shares the durable
adapter's schema migrations, FTS, foreign-key enforcement and immediate write
transactions. Each call owns one connection and independent state, even when
calls use the same projection directory. Register cleanup after opening; closing
the last connection destroys the database. Do not enable shared-cache mode or
increase the connection count: another private in-memory connection is another
database.

The optional projection directory anchors Markdown output only. It contains no
`context.sqlite`, WAL or SHM for that handle. Pass an empty string for tests that
need no files; projection generation then fails explicitly instead of writing
into the current directory. Memory diagnostics report journal mode `memory`.
The ordinary `OpenSQLite(path)` entry remains file-backed and uses WAL.

Service, retrieval, scope, promotion and pure migration-engine tests use memory
where their assertions depend only on SQL state. Pure runtime-store document,
rollback and grant-index tests also use an isolated memory fixture with the
runtime schema. The former copied-database service fixture is no longer needed.

File-backed tests remain necessary for close/reopen persistence, recovery across
processes, WAL and writer contention, read-only snapshots, schema-upgrade backups,
file permissions and replacement detection, and CLI/inspection flows that locate
a database by workspace path. Keep these on the production adapter: replacing
their databases with memory would remove the behavior being tested. Optional
on-disk profiling fixtures also retain their storage semantics. Test layering and
required CI gates are unchanged by the backend switch.

## Selected job groups

The `plan` job runs `scripts/ci-plan.py` before the other jobs and selects the
job groups for the event. `lint`, `checks`, the race matrices (`test` and
`integration`) and the plain suite (`cgo-free`) each run only when selected.

| Event | Change set | `lint` | `checks` | `test`, `integration` | `cgo-free` |
| --- | --- | --- | --- | --- | --- |
| Pull request | Known, and limited to documentation | skipped | runs | skipped | runs |
| Pull request | Anything else, or not established | runs | runs | skipped | runs |
| Push, landed | Known, and limited to documentation | skipped | skipped | skipped | skipped |
| Push, landed | Anything else, or not established | skipped | skipped | runs | skipped |
| Push, not landed | Known, and limited to documentation | skipped | runs | skipped | runs |
| Push, not landed | Anything else, or not established | runs | runs | runs | runs |
| Manual run | Not established | runs | runs | runs | runs |

A push is *landed* when it adds exactly one commit to the previous branch tip,
that commit is the merge commit of one merged pull request into the pushed
branch, and every `ci-success` check run recorded for that pull request's head
passed. That pull request's run already covered lint, the checks and the plain
suite, so the push does not repeat them; for a source change the race matrices
still execute every test on the new commit. The `plan` job reads the pull
request and its check runs with a read-only token. A direct push, a rebase merge, several commits pushed
together, a failed, cancelled or pending gate, or an API failure is not a
landed push.

The receipt belongs to the pull request head merged with the base branch as it
was when that run started. If the base moved afterwards, no lint, checks or
plain run covers the exact merged tree; a manual run on `main` does.

A pull request runs every test once, without the race detector, in the four
`cgo-free` shards. The race matrices run on the push that lands the change on
`main`. To run them on a branch before merging, start the workflow manually:

```bash
gh workflow run CI --ref <branch>
```

A manual run and a push on the same ref do not cancel each other. See
[ADR 0010](../adr/0010-race-detection-after-merge.md) for the trade-off.

Documentation means the files exempt from a fix-evidence declaration: root
`AGENTS.md`, `README.md`, `CONTRIBUTING.md`, and Markdown or reStructuredText
under `docs/`. Both scripts share one definition. Some Go tests read those
files, for example the operator command reference, so the pull request still
runs the plain suite and the documentation checks. Lint and the race detector observe Go code,
which such a change set does not touch.

For a pull request the change set is GitHub's test merge commit against its
first parent. For a push it is the previous branch tip against the new one. If
the checkout is not that merge commit, the previous tip is missing or cannot be
fetched, or the event is of another type, the script selects every group.
Renames are counted as a deletion and an addition, so moving source into
`docs/` selects every group.

A newer commit in a pull request cancels the older run, because its change set
covers the whole pull request. Each push to `main` keeps its own run. A push is
compared only with the previous tip, so a documentation push that cancelled the
source push before it would leave that source without lint and race results.

`ci-success` compares each result with the plan. A selected group must report
`success`, an unselected one must report `skipped`, and a failed plan job fails
the gate. Its summary lists `skipped` for a group that did not run. A skipped
group is accepted only when the plan did not select it.

The Python tests under `scripts/` run in `checks`, which every pull request
selects.

## Stable CI shards

The team short/race job exceeded its 30-minute package deadline in
[run 42594298674](https://github.com/kjelly/hufu/actions/runs/42594298674).
The timeout occurred during a newly started recovery subtest after many earlier
cases had completed. It did not identify that recovery subtest as a hang.

CI split the ordinary team tests into three and later four partitions. They
grew until shard 3 reached the deadline on four of eight consecutive `main`
pushes, each time in a different test (for example
[run 51659754544](https://github.com/kjelly/hufu/actions/runs/51659754544)).
No test failed or stalled. The shard needed 21 to 23 minutes on an ordinary
runner. On the runs that timed out, the tests that completed in both took 1.4
to 1.5 times as long. Balancing alone could not restore headroom: the four
shards together carried about 6,100 s of top-level test time, roughly 1,500 s
each, and the timed-out runs had completed about 2,300 s when the deadline
fired.

CI now uses six ordinary team partitions, with indices 0 through 5. Each keeps
the 30-minute package and 40-minute job limits. Other package groups use one
partition. Every matrix partition must pass for the existing `ci-success` gate.
No test or integration guard was removed, and no timeout was increased.

The full race integration job reached its package deadline after the cross-batch
review case had passed in [run 46377871173](https://github.com/kjelly/hufu/actions/runs/46377871173).
Integration now uses the same three-index partitioning across its declared
tests. Each shard retains the 30-minute package and 40-minute job limits and
publishes its own inventory and timing evidence.

The full-scale review child previously ran in its own dedicated race job
([ADR 0003](../adr/0003-full-scale-race-integration.md)). Under
[ADR 0007](../adr/0007-bounded-scale-parameters-and-sharded-cgo-free.md), the
grouped review fixture uses a bounded batch limit (`primaryCount=2`, `batchLimit=3`)
with opt-in full-scale execution via `HUFU_FULL_SCALE_REVIEW=1`, so all three
subtests run in their ordinary integration shard with the 30-minute package and
40-minute job limits. `cgo-free` is partitioned into full non-`-short` shards
via `scripts/testlayers -layer full`, preserving complete `CGO_ENABLED=0`
coverage across all tests, examples, and fuzz seeds. ADR 0007 used two shards;
[ADR 0010](../adr/0010-race-detection-after-merge.md) raised the count to four
when this suite became the pull request's only test execution.

`scripts/testlayers` keeps each `-run` filter at or below 96 KiB, under the
Linux 128 KiB per-argument limit. When a combined filter would exceed it, the
runner executes each package separately and splits an oversized package filter
into consecutive `go test` invocations. Each invocation runs `TestMain`
separately and starts with fresh package-level state, so tests must not depend
on another test resetting shared state. The runner continues after a failed
invocation and reports every failure at the end.

The bounded review lifecycle, `TestHufuPRReviewsBoundedPartsForEveryModel`,
exercises offline coordinator lifecycles and previously exhausted the team-0 short race
shard in [run 47650438058](https://github.com/kjelly/hufu/actions/runs/47650438058).
The lifecycle later reached the package deadline on its own runner in
[run 49205155650](https://github.com/kjelly/hufu/actions/runs/49205155650).
Its scenarios now run across three required `team-bounded-parts-*` short
partitions. Each uses `-race -short` with a 30-minute package limit and a
40-minute job limit. The test assigns each scenario to one partition, and CI
checks that each dedicated runner reports a passing parent and one pass per
started scenario. The other short partitions skip the test. `mise run
test-short` and the full CGO-free suite still run every scenario inline.
[Bounded review lifecycle race sharding ADR](../adr/0008-shard-bounded-review-race.md)

The same lifecycle is the offline acceptance for `hufu-pr` dual-model review
and publication. It needs no model provider, GitHub access or credentials: a
local HTTP server scripts the coordinator, `scriptWorker` replays the two
reviewer models and the finding verifier, and a fake `gh` on `PATH` serves PR
#62 at fixed base and head SHAs and logs each publication request body. The
review fixture has two or three 180-line files, one per evidence part, plus
one file whose patch GitHub omits. The oversized publication adds 130 files
without patches to exceed GitHub's 65,536-character body limit. The tests
check the complete received body against the saved final response, and
assert that read-only reviews make no publication calls. Rerun it with:

```bash
mise exec -- go test -p 2 -count=1 -run 'TestHufuPR' ./internal/team
```

The same fixture covers source retry, bounded verifier submission and resume
for [issue #138](https://github.com/kjelly/hufu/issues/138). Setting
`PR_LOOKUP_SOURCE_FAILURES=N` makes the fake `gh` answer HTTP 502 to the first N
frozen source reads (each failure is logged and counted in `gh.log.failed`):

| Scenario (`TestHufuPRReviewsBoundedPartsForEveryModel/…`) | Injection | Expected |
| --- | --- | --- |
| `source retry` | one 502 | read retried once; findings verified as in `finish` |
| `source exhausted` | persistent 502 | at most three reads per file; verifier keeps candidates `inconclusive`; no actionable finding |
| `verifier reason overflow` | verifier submits a 701-character `reason`; the fixture seals its required reads in the task transcript | each submission is rejected with `max_length` at `/structured_payload/decisions/0/reason`; the candidate stays pinned; repair preparation reaches the real gate and refuses (`candidate_requires_review`: a claim is never shortened), so no repair submission exists; tasks stay blocked without decisions, one submission per task that ran, no actionable finding in the report |
| `provider outage and resume` | coordinator fails after verification | reopen with the original run; accepted reports and receipts read back; no worker or provider call |

`TestHufuPRVerifierReasonLengthBoundary` submits 700 and 701 Unicode characters
at the tool boundary: 701 reports the reason pointer, keeps the candidate and
refuses a repair that rewrites the reason. The `verifier reason overflow`
scenario drives the same rejection through the real `verify-findings` tasks.

### hufu-pr cross-stage acceptance evidence

[Parent issue #136](https://github.com/kjelly/hufu/issues/136) tracks an
acceptance gap: a successful review by itself does not show that evidence
survives interruption, that an uncertain publication is not duplicated, or
that later CLI queries recover the right invocation. Use the lifecycle above
and the history test below together. The first three gates share the scripted
PR/model fixture; the history gate reconstructs an equivalent continuation via
the canonical event writer, not from the review fixture's database.

| Gate | Scenarios and evidence | Merged change and CI receipt for its PR head |
| --- | --- | --- |
| [#137](https://github.com/kjelly/hufu/issues/137): review and publication | `finish`, `publish`, `oversized publication`: fixed source SHAs, finding locations and evidence IDs, zero publication calls by default, and complete received body within 65,536 Unicode code points when publishing. Compare the omission notice and retained content with the full saved report. | [PR #143](https://github.com/kjelly/hufu/pull/143), [ci-success](https://github.com/kjelly/hufu/actions/runs/49032752004/job/150830799467) |
| [#138](https://github.com/kjelly/hufu/issues/138): fault handling and resume | The 502, 700/701-character verifier, and provider-outage cases above. Check the original run's accepted results and receipts after reopening, with no worker rerun. | [PR #145](https://github.com/kjelly/hufu/pull/145), [ci-success](https://github.com/kjelly/hufu/actions/runs/49070224050/job/150949190074) |
| [#139](https://github.com/kjelly/hufu/issues/139): lost publication response | `lost publication visible` and `lost publication hidden`: the GitHub double accepts the create but withholds the response; close and resume the original run before verification. Both cases preserve the report and attempt and observe one POST and two publication-list GETs. Visible: one detail GET, verifier `done`, original issue URL recovered. Hidden: zero detail GETs, verifier `error` with an operator-attention reason, acceptance not satisfied. Neither case sends a second create. | [PR #147](https://github.com/kjelly/hufu/pull/147), [ci-success](https://github.com/kjelly/hufu/actions/runs/49098294408/job/151038093331) |
| [#140](https://github.com/kjelly/hufu/issues/140): large history | `TestResumedInvocationInLargeHistoryCLI`: 4,103 events, 2,049 runs, three branches, and a decoy invocation on a sibling branch. Two dispatches (one failed) and zero receipt-backed attempts are distinct counts. After adding 257 older large-payload events, broad lookup fails without partial output; exact-branch lookup finds the same saved results. Corrupting a sibling event then fails the hash check without returning results. | [PR #150](https://github.com/kjelly/hufu/pull/150), [ci-success](https://github.com/kjelly/hufu/actions/runs/49124656120/job/151122393391) |

The history test runs in the integration race layer. It starts fresh CLI
processes for `workspace status`, `inspect run`, `inspect task`, `inspect trace`,
and `results invocation`, then repeats the same reads. At #140's PR head,
`runtime.sqlite` measured 10,514,432 bytes before payload injection and
280,555,520 bytes after it; those observations are not size assertions.
Rerun the history fixture from the repository root:

```bash
mise exec -- go test -p 2 -parallel 4 -count=1 -v -run '^TestResumedInvocationInLargeHistoryCLI$' ./cmd/hufu
```

The linked receipts belong to the individual PR heads, not to a later
checkout. These are offline gates, not a live model or GitHub verification or
one uninterrupted test from review through CLI history. Publication recovery
covers a durably recorded but unconfirmed create, not a crash before that
checkpoint or an ambiguous update. The history test exercises the production
payload budget, not a million-event CLI fixture or a latency benchmark.
[#130](https://github.com/kjelly/hufu/issues/130) (nested mapping diagnostics)
was delivered separately in [PR #151](https://github.com/kjelly/hufu/pull/151);
[#117](https://github.com/kjelly/hufu/issues/117) (SQLite compression) has its
own compatibility and integrity acceptance and is not covered here.

### Dispatch and result repair regressions

The cross-batch finding review uses eight candidates from two models, filling
two batches of four. The localized case checks a partial third batch with nine
candidates. Set `HUFU_FULL_SCALE_PR_REVIEW=1` to exercise 60 candidates in
15 batches. The mapping limit test keeps all 12 submission cases and only
schedules the parent in parallel, so short nested cases do not repeatedly wait
behind unrelated tests for a parallel slot.

Use these offline cases from distinct project histories to check the boundary
where each failure occurred. They use synthetic inputs and local providers.

| Failure | Regression in `internal/team` | Evidence to check |
| --- | --- | --- |
| Early publication after zero findings ([#164](https://github.com/kjelly/hufu/issues/164)) | `TestHufuPRFindingReview/dual_review_without_findings` | No premature task, one report source, unchanged prior receipts after phase repair, zero GitHub writes. |
| Extra source IDs at closeout ([#162](https://github.com/kjelly/hufu/issues/162)) | `TestHufuPRFindingReview` | Reject supplied IDs, bind the collector and complete verification workset, reject truncated replay. |
| Overlong mapped text and ambiguous locator | `TestPinnedCandidateMappingValueLimit`, `TestHufuPRReviewerContextLocatorExclusivity` | Check the mapped value limit and exclusive locator choices. |
| Rejected submission after completed work | `TestFantasySubmitResultLoopRepairsWithoutWorkerReplay` | Repair the result without repeating worker execution. |
| Impossible source ordering (later-phase or same-batch required source, [#166](https://github.com/kjelly/hufu/issues/166)) | `TestContractSourceOrder` | Load-time finding and admission rejection; earlier-phase and optional prerequisite sources stay valid. |

```sh
mise exec -- go test -p 2 ./internal/team -run '^(TestHufuPRFindingReview|TestPinnedCandidateMappingValueLimit|TestHufuPRReviewerContextLocatorExclusivity|TestFantasySubmitResultLoopRepairsWithoutWorkerReplay|TestContractSourceOrder)$'
```

### Running shards locally

`-shard-index` and `-shard-count` also work locally. Default count 1 preserves
the original unfiltered short/full commands and integration selection. With
more shards the runner assigns each package/test-name pair in one of two ways.

- With `CGO_ENABLED=0`, use `scripts/testlayers/weights-cgo-free.json` for
  `-layer full` (including `-list`). Other runs use `scripts/testlayers/weights.json`.
  A test recorded in the selected file is placed by predicted
  wall time. The file holds, for every top-level test predicted to add at
  least 1 s, the seconds it adds to its package's wall time (see the model
  below). The runner takes packages heaviest first and, within a package,
  tests heaviest first. Each test goes to the shard that so far holds the
  least of that package, then the least in total, then the lowest index.
  `go test` runs a shard's packages concurrently, so every package is spread
  evenly, not only the shard totals. Short and integration tests are balanced
  separately, so each layer is balanced by itself.
- Any other test uses FNV-1a 64-bit modulo the shard count.

For one checkout, shard count and scope the assignment is reproducible and
independent of discovery order. Adding or removing a test without a recorded
weight moves no other test. Changing the count, the scope, the weights file or
the set of recorded tests present can repartition the recorded tests.

`-exclude-test <name>` removes a top-level test from the inventory before
sharding, and may be repeated. The ordinary team partitions pass the bounded
review lifecycle test, which the `team-bounded-parts-*` jobs own, so its
duration does not occupy an ordinary partition. The flag does not filter an
unsharded short or full run, which has no name filter; pair it with
`go test -skip` there.

Sharded commands use exact test-name filters. Examples and fuzz seeds run only
on shard zero for short/full layers, including packages with no assigned `Test`
function. Integration continues to select only its declared tests. Shared
filters fall back to separate package commands when a name could select a test
assigned to another layer or shard. Tests verify disjoint/complete assignment
and run a real Go fixture to check example and fuzz-seed execution.

#### Wall-time model

Summed elapsed time does not predict a shard's duration. Elapsed times of
tests that call `t.Parallel()` overlap, and a parent's elapsed time excludes
its parallel subtests. `internal/team` has both in quantity, so a first
allocation that balanced summed top-level elapsed time left the shards as
uneven as before: in [run 51778365895](https://github.com/kjelly/hufu/actions/runs/51778365895)
the six ordinary team packages took 624 to 1,066 s.

The weights therefore use this prediction of a package's elapsed time:

```text
package seconds = Σ elapsed(sequential top-level tests)
                + Σ elapsed(parallel tests and parallel subtests) / 3.0
```

A test or subtest is parallel when `go test -json` reports a `pause` event for
it. A sequential top-level test counts in full, including its sequential
subtests. The divisor is fitted to four race runs (51756880390, 51763989360,
51767650328 and 51778365895) on four-CPU runners with `-parallel 4`. Over the
97 package results of at least 30 s in their short and integration artifacts,
the mean absolute error is 1.7%. The 24 ordinary team packages are within
3.6%. The largest error is 13.8%, on an integration team package of about
240 s, where a few long parallel tests bound the wall time. Fitting on three
runs and predicting the fourth gives a divisor of 2.94 to 3.02 and a largest
error of 15.2%. Summing elapsed time without the divisor overestimates the
same team packages by up to 48%.

The recorded weights average four later `main` runs (52065368090, 52086923774,
52099104073 and 52115743151), because slow tests added after the first four
runs had no weight. The divisor was kept: over the 86 package results of at
least 30 s in the later runs the mean absolute error is 1.6% and the largest is
8.6%. Replaying the later runs gives these predicted package seconds for the
heaviest shard, as a range over the runs:

| Allocation | Hashed | Weights from the first four runs | Recorded weights |
| --- | --- | --- | --- |
| Six ordinary team shards | 1,227 to 1,632 | 1,075 to 1,534 | 1,084 to 1,241 |
| Three integration shards | 444 to 549 | 311 to 365 | 310 to 367 |
| Four full shards | 4,612 to 5,102 | 3,453 to 3,685 | 2,715 to 3,055 |

For a shard with several packages the figure is the larger of its largest
package and half the sum of its packages, because the runner passes `-p 2`.
The recorded weights were fitted to the runs they are replayed against, so
the last column shows the fit, not a measurement of a later run. Weights from
the first three of these runs, replayed against the fourth, gave a heaviest
team shard of 1,375 s, against 1,511 s hashed: slow tests that landed in between
were still hashed. Expect the balance to decay in the same way until the file
is regenerated. Runner speed alone moves a shard by 40 to
50%, so a single run cannot confirm or refute the balance. The full-layer
figures use race timings; `cgo-free` runs without the race detector and
publishes no per-test artifact. `TestHufuPRReviewsBoundedPartsForEveryModel`
alone is recorded at about 2,450 s, about a fifth of the recorded total, so with
four full shards its shard stays the heaviest in the race replay. Tests below the 1 s
threshold stay hashed; they add 78 to 125 predicted seconds to each ordinary
team shard.

#### PR cgo-free measurements (2026-12-28)

[Issue #405](https://github.com/kjelly/hufu/issues/405) concerns the four
full shards. The 93% figure from the local contract subset cannot predict
their balance. These successful code PRs used Go 1.27.5, Linux
`ubuntu-latest` (image ubuntu-26.04), `CGO_ENABLED=0`, `GOMAXPROCS=4`,
`-p 2 -count=1`, and the same four-way split. Each row links to the jobs
and logs. SHA is the PR head from the Actions API. Cache is the commit suffix
of the restored cgo-free archive shared by all four jobs, verified in logs.
The miss is a separate cold comparison.

Seconds in shard order 0/1/2/3. Queue is job creation to start (excludes
the upstream plan), restore/build/test are step durations, and job is start
to completion including setup and cleanup. Max and sum use job time, excluding
queue. The sum measures runner seconds before billing rounding.

| Run | Head | Cache | Queue | Restore | Build (0) | Test | Job | Max | Sum |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| [52316737504](https://github.com/kjelly/hufu/actions/runs/52316737504) | `38f23aecb7a2` | `9b6932176c7c` | 19/6/7/6 | 12/12/9/13 | 11 | 319/328/554/394 | 356/348/570/415 | 570 | 1689 |
| [52293951266](https://github.com/kjelly/hufu/actions/runs/52293951266) | `815feac46c62` | `f0cfa3e740b5` | 18/7/18/6 | 9/8/15/8 | 26 | 388/627/496/690 | 436/645/524/705 | 705 | 2310 |
| [52285571100](https://github.com/kjelly/hufu/actions/runs/52285571100) | `1f4782bd7d7e` | `f0cfa3e740b5` | 6/7/7/6 | 8/7/8/11 | 8 | 421/516/547/648 | 443/531/562/670 | 670 | 2206 |
| [52243631279](https://github.com/kjelly/hufu/actions/runs/52243631279) | `16db11f35a29` | `1cfd3da13902` | 6/7/7/13 | 6/9/6/14 | 7 | 363/544/616/455 | 382/562/629/480 | 629 | 2053 |
| [52205053631](https://github.com/kjelly/hufu/actions/runs/52205053631) | `e05c435cae37` | `3a311b3abf57` | 6/14/6/18 | 26/18/25/19 | 7 | 357/397/437/437 | 396/424/470/465 | 470 | 1755 |
| [52180877359](https://github.com/kjelly/hufu/actions/runs/52180877359) | `fdb74481dec4` | `e4ed443f6b3c` | 8/5/7/6 | 24/21/14/18 | 30 | 486/465/679/615 | 550/494/703/641 | 703 | 2388 |
| [52229022339](https://github.com/kjelly/hufu/actions/runs/52229022339) | `46c0f3260b79` | `miss` | 6/8/6/5 | 0/1/0/0 | 74 | 386/813/699/569 | 467/824/706/577 | 824 | 2574 |

The logs show 88/80/71/79 sequential go test commands per shard. The union
filter exceeds the argument budget, so package times add up despite `-p 2`.
Below, team is the rounded `ok` time for `internal/team`. Residual is the test
step minus **all** reported package times, including discovery, compilation,
linking and process startup. It cannot isolate any single overhead.

| Run | Team | Residual |
| --- | --- | --- |
| 52316737504 | 215/220/417/254 | 38/42/53/38 |
| 52293951266 | 218/364/314/404 | 104/165/125/147 |
| 52285571100 | 278/360/417/449 | 50/60/49/55 |
| 52243631279 | 207/347/426/277 | 82/102/107/78 |
| 52205053631 | 205/252/305/253 | 79/78/75/82 |
| 52180877359 | 276/258/416/326 | 119/133/178/156 |
| 52229022339 | 197/393/402/252 | 123/317/223/211 |

On warm runs shard 2 finished last four times and 3 twice. Neither the
extra build (7–30 s) nor the multipart lifecycle (always shard 0) explains
the tail. Team was the largest package on every shard. Even with identical
test selections in the first two runs, team on shard 1 varied from 220 to
364 s, while its residual went from 42 to 165 s. The cold run had a 317 s
residual on shard 1. Treat cross-run differences as noisy.

**Controlled replay and execution.** On Linux amd64 at `2b16150fdb03`,
run each full shard sequentially on the same six-CPU host with the CI
settings above. Append `-json` after `-- -timeout 20m` and save each stream
as `<run>/<index>/tests.jsonl`. Run
`mise exec -- go run -p 2 ./scripts/testlayers -write-weights <output> <run>`
once for the entire run. The candidate uses those 230 weights in the
existing allocator. For the trial, embed the generated file in a temporary
build of testlayers in place of the race weights. No changes to concurrency,
test names, filters, timeouts or the multipart scenario split are needed.

Replay both assignments using the same baseline events and the wall-time
model above, including tests below the recording threshold. Sum package
predictions because commands ran sequentially. Replay is an in-sample fit.
For a separate observation, execute the candidate and sum actual Go package
times for both runs. This excludes the build and variable cache warm-up
outside the test binaries. The initial shard populated the local build cache.
The local runs shared a host with other work.

| Seconds, shards 0/1/2/3 | Existing | Candidate |
| --- | --- | --- |
| Replay | 556/528/591/641 | 584/565/574/592 |
| Measured team | 397/430/498/502 | 433/487/445/468 |
| Measured all packages | 511/538/587/629 | 542/582/563/586 |
| Whole test command | 743/616/660/696 | 616/654/643/660 |

The slowest package sum fell 6.8% (629 to 586 s), with the range across
shards narrowing from 118 to 44 s. Total package time rose from 2,266 to
2,273 s (+0.3%). The command totals were 2,715 and 2,572 s, but the first
run used `go run` and filled caches while the second used a prebuilt runner.
Use the package comparison for attribution. This is one local pair, so
check several warm PRs before extrapolating the gain to hosted runners.

For each allocation compare the multiset of (package, top-level Test)
from four `-list` outputs with unsharded `-list`, then compare each shard
with its JSON run and terminal events. Both passed with exactly 9,824
tests across 87 packages (383 tests under `.agent-teams`), once each.
Counts changed from 2,327/2,433/2,488/2,576 to 2,428/2,398/2,438/2,560.
Shard zero alone ran the multipart lifecycle with 16 scenarios, one
example and seven fuzz targets with 18 seeds. Keep the race weights
separate when refreshing `weights-cgo-free.json`.

#### Race budget warnings and recalibration

Each short and integration job prints a `::warning::` annotation and a summary
row when a package uses more than 75% of its deadline. Treat that warning on a
team shard on an ordinary runner as the signal to recalibrate. It stays
non-blocking because runner speed alone moves a shard by 40 to 50%, so a slow
runner can still raise it under the six-shard allocation.

To recalibrate, download the `short-*` and `integration-*` artifacts of a few
recent successful runs into one directory per run and regenerate the weights:

```bash
gh run download <run-id> -R kjelly/hufu -D work/weights/<run-id> -p 'short-*' -p 'integration-*'
mise exec -- go run ./scripts/testlayers -write-weights scripts/testlayers/weights.json work/weights/<run-id>...
```

Each argument is one run. Within a run the command applies the wall-time model
to every passing top-level test across all `tests.jsonl` files, so a test
split over several jobs counts with its total. It then averages over the runs
that executed the test and keeps those of at least 1 s, rounded to 0.1 s. A
stale entry for a removed or renamed test is ignored, and a new slow test is
hashed until the file is regenerated. Refit the divisor, `parallelSpeedup` in
`scripts/testlayers/weights.go`, if the runner CPU count or `-parallel`
changes: compare each package's elapsed time (the `pass` event without a
test name) with the prediction above.

To compare allocations, apply the model per shard using
`scripts/testlayers -list` with the candidate count, and compare the predicted
package seconds with each other and with the package elapsed time of a
timed-out run. Regenerate the weights when one shard has become an outlier on
ordinary runners, and add shards when the mean per shard is the problem.

For example, execute the second ordinary team partition from the repository root:

```bash
mise exec -- go run ./scripts/testlayers -layer short -scope team -shard-index 1 -shard-count 6 -exclude-test TestHufuPRReviewsBoundedPartsForEveryModel -- -race -timeout 30m -skip '^TestHufuPRReviewsBoundedPartsForEveryModel$'
```

Each CI partition uploads the complete `inventory.json` plus its selected
`shard-inventory.json` and actual JSONL results. Artifact names include the partition to
prevent upload collisions. Package elapsed/deadline ratios describe the selected
partition. Compare workflow wall time and total runner seconds separately,
since additional runners can increase compilation and cache transfers.

## Membership and coverage

Use a standard, **first-statement, whole-test** guard for a reviewed integration
case, with no setup preceding it:

```go
func TestProcessContract(t *testing.T) {
    if testing.Short() {
        t.Skip("integration: mise run test-integration")
    }
    // The complete original fixture and assertions follow.
}
```

The runner uses `go list -json` and Go's AST parser. Every canonical short guard
automatically contributes the test to its package's exact integration filter;
there is no separate name manifest to forget. A helper-level, inverted, late,
or nested short guard fails discovery. This keeps each canonical guard coupled to
its replacement race CI execution. Tests without a short guard belong to short by
default, including tests in newly added packages. No existing assertions are
removed by this classification.

The integration runner uses an exact anchored union of test names and no
`-short`; subtests execute normally. Packages share one Go invocation with the
existing `-p 2` budget when their names cannot select any short test in another
participating package. If names collide, it falls back to per-package exact
filters. This avoids a second full unit execution, repeated Go invocations in
the common case, and unbounded database concurrency.
Both offline runners use `-p 2`, `-count=1`, and a default 20-minute package
timeout. The team and improver short CI groups override this to 30 minutes, with
40-minute job limits including setup, compilation and evidence upload. The cli
and other groups retain 20-minute package deadlines with 30-minute job limits.
Integration shards use 30-minute package deadlines and 40-minute job limits.
Additional Go test flags follow `--` (the final `-timeout` value wins), for example:

```bash
mise exec -- go run ./scripts/testlayers -layer integration -- -race
mise exec -- go run ./scripts/testlayers -layer short -scope team -- -race -timeout 30m
mise exec -- go run ./scripts/testlayers -list > work/test-inventory.json
```

The four short package scopes cover `cmd/hufu`, `internal/team`,
`internal/improver`, and all other packages. `ci-success` requires every job
group the plan selected: `lint`, `checks` (`docs`, `vet`, `build`, `eval-core`,
tooling tests), `cgo-free`, and, on a source push or a manual run, every short
and integration partition.
Race is preserved across both layers. CGO-free still executes the original
full release acceptance suite; compile-only checks do not replace it.

## First migration: all 31 moved top-level cases

| Source | Cases now guarded by short |
| --- | --- |
| `cmd/hufu/pty_e2e_test.go` | `TestE2E_VersionOutput`, `TestE2E_HelpOutput`, `TestE2E_DoctorCommand`, `TestE2E_ListCommand`, `TestE2E_TUILifecycle`, `TestE2E_NonInteractiveVersion`, `TestE2E_IsolatedEnvironment` |
| `cmd/hufu/chat_ui_e2e_test.go` | `TestE2E_ChatUI_TurnsCancelAndExit` |
| `cmd/hufu/improve_probe_pty_test.go` | `TestProbeBinaryTUICompletionAndTerminalRestore`, `TestProbeBinaryTUICancelDrainsBeforeExit` |
| `cmd/hufu/results_picker_pty_test.go` | `TestResultsPickerBinaryPTYSelectionCancelAndRestore` |
| `cmd/hufu/results_presentation_pty_test.go` | `TestResultsPresentationBinaryTTYAndPipe` |
| `internal/team/terminal_broker_test.go` | `TestTerminalBrokerAttachStreamsInputAndOutput`, `TestTerminalBrokerRejectsConcurrentAttach`, `TestTerminalAttachmentClientTransfersInputAndDetaches`, `TestTerminalBrokerTransferRequiresExplicitOperatorHandoff`, `TestTerminalBrokerDisconnectKeepsTaskPaused` |
| `internal/team/terminal_cleanup_test.go` | `TestTerminalCleanupLegacyDefaultsAndOwnershipGuard`, `TestTerminalCleanupGracefulCustodyTransferAndLeaseRevocation`, `TestTerminalCleanupEscalatesAndIsIdempotent`, `TestTerminalCleanupForcedStatePersistenceFailureStopsEscalation`, `TestTerminalCleanupCustodyBlocksOwnerAndConcurrentCleanup`, `TestTerminalCleanupActiveRoundAndIdentityMismatchAreFailClosed` |
| `internal/context/migrations_test.go` | `TestMigrateIsIdempotentAcrossReopen`, `TestOpenSQLiteRejectsTamperedMigrationChecksum`, `TestMigrateBacksUpExistingStoreBeforeApplyingNewMigration`, `TestMigrateSkipsBackupForBrandNewStore` |
| `internal/decisionrt/architecture_test.go` | `TestCoreDependencyBoundary` |
| `internal/decisionrt/backend/systemone/architecture_test.go` | `TestDependencyBoundary` |
| `internal/decisionrt/control/control_test.go` | `TestControlDependencyBoundary` |
| `internal/modelcatalog/catalog_test.go` | `TestGeneratorReproducesCommittedEmbeddedSnapshot` |

The broker errno predicate stays in short. Signal/terminal restore, pipe versus
PTY transport, custody/lease transfer, SQLite checksum/backup/reopen, dependency
boundaries and generator reproducibility retain their original assertions.
Other process, SQLite, crash/resume and locking cases remain in short until
reviewed; no broad file-name heuristic reclassifies them.

## Team timeout follow-up: six reviewed cases (issue #42)

These six cases were the >=10-second tail in the main `short-team` artifact
on `b3360c9a`. Each now has the whole-test guard above; the required integration
job discovers and executes it under race without `-short`. All original fixtures,
iteration counts and assertions remain intact. Full CGO-free execution also
continues to include them.

| Source | Case moved to integration | Fixture/contract retained |
| --- | --- | --- |
| `internal/team/hufu_dev_workflow_integration_test.go` | `TestHufuDevWorkflowStructuredHandoffAndArtifacts` | Three-worker handoff, real shell output/artifact offload, verification, acceptance and durable replay across six outcomes |
| `internal/team/memory_explain_test.go` | `TestExplainPersistentMemoryMatchesRuntimeSelection` | SQLite-backed adopted policy and runtime/explain ranking parity across four learning modes and five queries |
| `internal/team/session_data_race_test.go` | `TestSessionDataConcurrentCheckpointNoRace` | Four concurrent writers, manifest/checkpoint persistence and final coherent session state; still executed with the race detector |
| `internal/team/resource_order_test.go` | `TestSerializedMutationsDoNotInheritFailure` | Coordinator scheduler, serialized workspace writes, failure/dependency propagation and event-journal replay |
| `internal/team/compaction_state_test.go` | `TestRealPredecessorCompactionsUseIncrementalLineageValidation` | 64 persisted predecessor generations and one lineage range query per generation |
| `internal/team/team_action_dispatch_test.go` | `TestCompileCatalogActionTasksRejections` | Full Coordinator/event-store fixtures for 14 dispatch rejection scenarios; no provider may execute |

This brings integration membership to 37 cases on this implementation base.
The migration moves work between jobs; it does not claim to reduce total CPU.
Small pure parsing, scheduler predicates and rejection tests remain in short.
See the [timeout follow-up evidence](../archive/analyses/team-race-timeout-2026-10-24.md)
for validation, cache changes and the outstanding main-push stability check.

## First parallel batch

Only the seven top-level tests in `internal/team/discovery/prompt_test.go`, four in
`decision_diversity_test.go`, and three in `decision_explain_test.go` gain
`t.Parallel()`. Their fixtures are local maps/slices/structs, and the functions
parse mentions, rank bindings, count diversity, or format explanation records.
The synthetic registries never discover/load a team. They read the working
directory only when resolving their synthetic paths and do not change it.
These tests do not mutate environment, global opts, audit/logger configuration,
secret registries, or shared external processes. No Coordinator or database
fixture is newly parallelized. Existing subtest assertions stay intact.

Validate this batch in the complete team suite under race, plus repeated
shuffled focused runs, before expanding it. A passing focused run alone does
not establish isolation from other parallel tests in the package.

## Parallel review scenarios

The scenarios of `TestHufuPRReviewsBoundedPartsForEveryModel` in
`internal/team` run in parallel, two at a time, and the two subtests of
`TestReviewBundleSyntheticLessonAndInvalidEvidence` in `internal/improver` call
`t.Parallel()`. Each scenario already owned its checkout, workspace, scripted
provider and `gh` log. The parents stay serial, so their scenarios overlap only
with one another.

The fake `gh` used to be selected and configured through the process
environment, which a parallel test cannot change. A serial parent now calls
`sharePRLookupCommand` once to put one fake `gh` on `PATH`. Each scenario's
`fakePRLookupCheckout` then writes a `pr-lookup.env` file beside its own
checkout, and `setPRLookupEnv` appends to it. The command sources that file
through the `HUFU_REPOSITORY` variable the runtime passes to every action, and
fails when the file is missing. Tests that do not share a command keep using
`t.Setenv` through the same two helpers. `parallelPRReviewScenario` admits two
lifecycles at a time, because each one already runs its reviewer models and
action subprocesses concurrently.

No scenario, assertion or deadline changed. The bounded lifecycle still assigns
each scenario to one `team-bounded-parts-*` partition, and CI still requires one
pass per started scenario.

`TestHufuPRFindingReview` and `TestHufuPRLegacyRuntimeCollection` stay serial.
Their `analyze-pr` dispatch has a fixed 15-second deadline, and that step slows
down when another lifecycle competes for the CPUs. Under race on a shared
six-CPU host it took 3.6 to 4 s alone, 6.7 to 10.8 s with two lifecycles and
exceeded the deadline with four. Under heavier load from other jobs on that
host, the serial test also exceeded it once.

The recorded weights of the two changed tests come from serial runs, so they
are stale until the weights file is regenerated. The wall-time model is also not
fitted to the bounded lifecycle: a scenario's elapsed time includes its wait for
one of the two slots. In one local race run of partition 0 the model gave 832 s
for a package that took 959 s. The CI partitions of the lifecycle are fixed by
scenario, so its weight only affects the allocation of unpartitioned full shards.

## Measurement and CI cost

Use the [baseline procedure](test-performance-baseline.md) for equal-runner,
equal-flag, three-sample comparisons. After layering, `-short` intentionally
selects a different execution set: compare `short + integration` coverage as
well as the full suite, not just the shorter job. See the
[initial migration report](../archive/analyses/test-layers-2026-10-24.md).

The aggregate `ci-success` gate uses read-only Actions access to report observed
workflow wall time and total runner seconds across **all** attempts, with
pagination and duplicate job-ID protection. It includes queued/rerun gaps in
workflow wall time and reports the current aggregate job only through the
observation time; its later cleanup is not yet measurable. The tooling unit
tests run in the required other short group.

Each race short group and integration shard uploads raw test JSONL, command wall
and child user/system seconds, and Go build-cache size before/after testing.
Artifacts last 14 days. Each integration runner restores its own Go
cache and compiles/links its selected test packages, even when those packages
also run in short. Cache size is a storage observation, not a cache-hit ratio,
transfer duration, or CPU saving. The cache step logs supply restore/save timing.

Each race job also publishes `package-budget.json` and a summary table of terminal
Go package `Elapsed` divided by that job's actual package timeout. Test/subtest
elapsed values and command wall time are not added into this ratio. Ratios above
75% emit a workflow warning; missing terminal results or truncated JSONL are
reported as unavailable/incomplete, including failed discovery. A warning does
not replace the existing test exit status or mask failures.

The same report includes per-test timings and the 20 slowest top-level tests.
A parent's duration includes its subtests, so child durations are not added to
it. Repeated executions report their mean duration and run count; a failed
execution remains visible even if a later repetition passes. Missing elapsed
values remain unavailable.

To compare two archived reports from the same test layer, race settings and
comparable runners, pass the older `package-budget.json` explicitly:

```bash
python3 scripts/test-package-budget.py --timeout 30m \
  --evidence <current-evidence-directory> --summary <summary-file> \
  --baseline <previous-package-budget.json> --top 20
```

The JSON retains all observed top-level tests; `--top` only limits the summary.
Deltas are unavailable when no matching baseline measurement exists. CI emits
rankings automatically; it does not silently choose a historical comparison.

The `test`, `integration` and `cgo-free` jobs disable setup-go's cache and use
`actions/cache` v4.3.0 restore and save steps. setup-go keys its archive on
`go.sum` alone and never replaces a saved key, so a cache stayed as old as the
last dependency change and every job recompiled the tree. `lint` keeps
setup-go's cache and the golangci-lint action's own. `checks` keeps setup-go's
cache too: a push that lands a pull request skips it, so no `main` run would
refresh an archive for it.

Each archive holds the job's `GOCACHE` and the module cache `~/go/pkg/mod`.
The key is `go-<os>-<Go version>-<name>-<go.sum hash>-<commit>`. A job restores
that key, otherwise the newest archive with the same name and `go.sum` hash,
otherwise the newest with the same name. The names follow the `GOCACHE` paths:
`race-cli`, `race-improver`, `race-other`, `race-team`,
`race-integration-<shard>` and `cgo-free`. Ordinary team and bounded-parts
runners all compile `./internal/team` with `-race`, so they share `race-team`.
The four `cgo-free` shards compile the same packages and share `cgo-free`. Go
test uses `-count=1` so every selected case executes whatever the cache holds.

Only a push to `main` saves, also after a test failure but not after a
cancellation or an exact key hit. Pull requests restore `main`'s archives and
save nothing, so they no longer spend the repository's 10 GB cache quota. Of
the nine jobs sharing `race-team`, only `team-0` uploads.

Pull requests run `cgo-free` but cannot save, and a push that lands a pull
request skips `cgo-free`. The `warm-plain-cache` job fills that gap: on every
push to `main` it builds `cmd/hufu` and every `cgo-free` test binary with
`CGO_ENABLED=0` (`go run ./scripts/testlayers -layer full -- -run '^$'` runs no
test) and saves the `cgo-free` archive. It is not a dependency of `ci-success` and uses
`continue-on-error`, so its failure only costs later runs a warm start.
`cgo-free` itself never saves.

A `main` push that runs the race matrices therefore saves eight archives: four
short scopes, three integration shards and `cgo-free`. A documentation-only
push saves `cgo-free` alone. Before this change the per-job archives
measured 287 to 518 MB, so eight take roughly 3 GB, the quota holds about three
pushes, and GitHub evicts the least recently used archives. A restored archive is then at most a
few commits old instead of as old as `go.sum`.

An archive starts from the one it restored. The Go command deletes build-cache
entries unused for five days, at most once a day, which bounds that growth; no
workflow step trims the cache.

The summary and `package-budget.json` record the restored key as
`go_cache_restored_key`, or none after a miss. A restored key does not prove
every compilation action was cached. The first runs after this change miss,
because no archive exists under the new keys until a `main` push saves one.

For a completed CI comparison report both critical path (workflow wall time,
including setup/queue where relevant) and total runner seconds (sum of all job
start-to-finish durations), plus cache restore/save times and sizes. A shorter
short job does not establish a shorter workflow or lower total compute. The
additional runner may increase total cost; no CPU reduction is assumed. If team
remains the critical path, profile its remaining fixtures before considering
package extraction or test shards.
