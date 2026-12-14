# 0008. Shard the bounded review lifecycle under race

> Status: active
> Authority: reference
> Verified-Commit: `d64e7edf` (failure evidence)
> Supersedes: [0005. Dedicated race job for the bounded review lifecycle](0005-dedicated-race-job-for-bounded-review-lifecycle.md)
> Superseded-By: —

- Date: 2026-12-14

## Context and problem statement

The dedicated `team-bounded-parts` race job passed in about 27 minutes on
[PR #155](https://github.com/kjelly/hufu/actions/runs/49198556191/job/151350524315).
On the documentation-only [PR #158](https://github.com/kjelly/hufu/pull/158), it
hit the 30-minute package deadline during `provider outage and resume`, after
eleven other scenarios had passed. The remaining scenarios could not run.
[Timeout log](https://github.com/kjelly/hufu/actions/runs/49205155650/job/151385917643)

## Decision drivers

- Exercise every lifecycle scenario under `-race -short` in required CI.
- Preserve the fixtures, assertions and existing package and job deadlines.
- Preserve full execution for local and CGO-free runs.

## Considered options

1. Keep all scenarios in one job with a longer deadline.
2. Reduce fixture cost further while maintaining all assertions.
3. Assign scenarios to three required jobs under the existing deadlines.

## Decision outcome

Use three required `team-bounded-parts-*` jobs because the independent scenarios
can run in separate Go test processes. Keep the fixture reductions recorded in
ADR 0005. The test assigns each scenario to a single shard and uses the shard
index from CI. Based on PR #155 timings, each group sums to roughly 9 minutes.

### Consequences

- Each group has its own 30-minute package and 40-minute job limits.
- The workflow uses two additional runners, each with a distinct race cache.
- The other short jobs skip the parent test. The unpartitioned local and
  CGO-free suites run all scenarios in their existing order.

### Confirmation

The matrix tests check that the three indices are unique and the deadlines stay
fixed. Each dedicated job requires a passing parent and one pass per started
scenario. Verify all three jobs and `ci-success` on the same PR head, and use the
package-budget reports to confirm adequate margin below the 30-minute limit.
