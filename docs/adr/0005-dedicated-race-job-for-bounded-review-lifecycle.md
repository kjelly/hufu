# 0005. Dedicated race job for the bounded review lifecycle

> Status: superseded
> Authority: reference
> Verified-Commit: `2a929bf2` (failure evidence)
> Supersedes: —
> Superseded-By: [0008. Shard the bounded review lifecycle under race](0008-shard-bounded-review-race.md)

- Date: 2026-12-07

## Context

`TestHufuPRReviewsBoundedPartsForEveryModel` drives eight offline coordinator
lifecycles with scripted models: fetch, fan-out review, publication,
verification, finish and replay, including coordinator and worker output
exhaustion, a provider outage with resume, an unavailable patch inventory and
two report-language paths. At `2a929bf2` the team-0 short race shard spent 24
minutes in its first four scenarios and expired the 30-minute package deadline
in the fifth ([run 47650438058](https://github.com/kjelly/hufu/actions/runs/47650438058)).
The same shard needs 12.8 minutes for its other tests at the PR base
([run 47571428515](https://github.com/kjelly/hufu/actions/runs/47571428515)).

A CPU profile of the unavailable-inventory scenario attributed 45% of samples
to `saveCheckpoint`, which re-marshals, redacts and reloads the whole task list
on every task transition. The race detector multiplies that memory traffic: the
`finish` scenario takes 135 seconds under the CPU profiler with `-race` and 11
seconds without the race detector.

## Decision

Keep every lifecycle scenario and assertion, and reduce the durable session
each lifecycle replays: three one-file parts instead of seven, eight findings
with shorter details instead of twenty-eight, and shorter unavailable paths.
The inventory without patches now fits one part in the lifecycle, so an
inventory-only split across parts is covered by a unit test in the evidence
package. Under `-race -short` with `GOMAXPROCS=2` on one development host the
`finish` scenario fell from 418 to 123 seconds and the inventory scenario from
561 to 57 seconds; the whole reduced test takes 801 seconds.

The remaining cost still exceeds what a shared shard can absorb, so the test
runs in its own required short race partition, `team-bounded-parts`, with the
same 30-minute package and 40-minute job limits and the same `-race -short`
flags as the other short partitions. The cli, team-0, team-1, team-2, improver
and other partitions skip exactly that test and keep their limits. No guard,
assertion or example/fuzz execution is removed and no timeout is increased.

Rejected alternatives:

- A larger deadline for the three team shards gives unrelated tests extra
  time, the same trade-off [ADR 0003](0003-full-scale-race-integration.md)
  rejected. At the current deadline the slowest recent team-0 run (1002
  seconds) plus this test would exceed 90%.
- Moving the test to the integration layer lands it in one hash-selected
  ordinary shard whose elapsed time already varies from 261 to 948 seconds.
  Excluding it there alongside the full-scale review child needs a second
  `-skip` pattern that one Go regular expression cannot express for a
  top-level test and a nested child together.
- More hash shards cannot target one top-level test.

## Confirmation

CI checks the JSON events for exactly one `run` and one `pass` of the test in
its owning partition and for no event for it in every other partition, and the
measurement-tooling tests guard that wiring. The package-budget report of the
owning partition should stay below its 75% warning line. Require every short
partition and `ci-success` on the same PR head.
