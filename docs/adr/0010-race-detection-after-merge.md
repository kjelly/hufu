# 0010. Run race detection after merge and the plain suite on pull requests

> Status: active
> Authority: reference
> Verified-Commit: `2a45b02c` (measurement base)
> Supersedes: —
> Superseded-By: —

- Date: 2026-12-25

## Context and problem statement

Every pull request and every push to `main` ran 20 jobs: lint, checks, twelve
short race partitions, three integration race shards, two `cgo-free` shards and
the gate. One run used about 250 runner-minutes and took 20 to 22 minutes when
it ran alone.

Jobs queued whenever two runs overlapped. On
[run 51767650328](https://github.com/kjelly/hufu/actions/runs/51767650328) a
second run was active, the team partitions waited 6 to 12 minutes for a runner,
and the run took 34 minutes. Runs between 2026-12-24 and 2026-12-25 took up to
47 minutes.

On [run 51763989360](https://github.com/kjelly/hufu/actions/runs/51763989360)
the race partitions spent about 11,900 s executing tests. The two `cgo-free`
shards executed the same tests without the race detector in about 2,000 s. A
pull request therefore executed every test twice, and the race execution cost
about six times as much as the plain one.

## Decision drivers

- Shorten the wait for a pull request result and reduce queueing between
  overlapping runs.
- Keep every test executing on every pull request.
- Keep race detection on every source change that reaches `main`.
- Keep the release constraint, `CGO_ENABLED=0`, exercised by real tests.

## Considered options

1. Keep both executions on pull requests and add shards.
2. Run the race matrices on pull requests and the plain suite after merge.
3. Run the plain suite on pull requests and the race matrices after merge.

## Decision outcome

Choose option 3. Option 1 adds jobs to runs that already queue behind each other.
Option 2 keeps the expensive execution on the path people wait for.

- The `plan` job does not select `test` and `integration` for a `pull_request`
  event. `ci-success` accepts their `skipped` result only for that plan.
- `cgo-free` executes every test, example and fuzz seed on the pull request. It
  uses four shards instead of two because it is now the critical path.
- A push to `main` selects the race matrices unless it is known to touch only
  documentation, so each source change that lands runs them in full. It does not
  repeat lint, the checks or the plain suite when it lands one merged pull
  request whose head passed `ci-success`; see
  [selected job groups](../reference/test-layers.md#selected-job-groups).
- `workflow_dispatch` runs every group on a chosen ref. Use it before merging a
  change to concurrency, locking, process lifecycle or shared state.
- The Python tooling tests move from the `other` race partition to `checks`.

### Consequences

- A pull request runs lint, checks, four plain shards and the gate: eight jobs
  including `plan`, against 20 before.
- A data race is reported after the change is on `main`, not before. The failed
  run names the commit. `draft-on-ci-failure` acts only on pull request runs,
  so nothing reverts or flags the merged change automatically.
- Each push to `main` keeps its own run, so a race failure is attributed to the
  push that introduced it. Pushes in quick succession run their race matrices at
  the same time and can queue behind each other.
- Landed pushes do not save the Go build caches of `lint` and `checks` on
  `main`. After `go.sum` or the Go version changes, each pull request starts
  those jobs cold until a manual run on `main` saves them. The
  `warm-plain-cache` job saves the `cgo-free` cache on every push to `main`.
- A green `ci-success` on a pull request no longer implies a race-detector
  receipt. [Fix evidence](../reference/fix-evidence.md) records this.
- Tests guarded by `testing.Short()` still run on the pull request, because the
  plain suite does not use `-short`.

## Confirmation

- `scripts/ci_plan_test.py` checks the selection per event and executes the
  `ci-success` gate shell against plan outputs and job results.
- `scripts/test_package_budget_test.py` checks the four-shard `cgo-free` wiring.
- The four-shard critical path is confirmed by this change's own pull request
  run. The race matrices are confirmed by the first push to `main` after it
  merges.
