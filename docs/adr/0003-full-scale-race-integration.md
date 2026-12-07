# 0003. Dedicated race integration for full-scale review

> Status: superseded
> Authority: reference
> Verified-Commit: `47f0f0c7` (failure evidence)
> Supersedes: —
> Superseded-By: [0006. Bounded scale parameters and sharded CGO-free](0006-bounded-scale-parameters-and-sharded-cgo-free.md)

- Date: 2026-11-30

## Context

The 33-source review fixture checks grouped review, critique, synthesis, and
report acceptance. At `e29e39ef` the race package expired during checkpoint
redaction. Removing redundant JSON conversions let the full-size subtest
finish in 1089.79 seconds at `f47d3ef5`. The package still expired in later
tests. After sharding, the same child took 1599.31 seconds and its three-case
parent took 1791.46 seconds, near the 1800-second package deadline.
[First timeout](https://github.com/kjelly/hufu/actions/runs/46371346466/job/141688839616),
[checkpoint fix](https://github.com/kjelly/hufu/actions/runs/46377871173/job/141709606738),
and [sharded timeout](https://github.com/kjelly/hufu/actions/runs/46383838983/job/141729136640)
record these transitions.

## Decision

Run the full-size child in its own required race job with a 45-minute package
and 60-minute job deadline. The three ordinary shards retain their 30-minute
package and 40-minute job deadlines. They run both smaller sibling cases and
exclude only the dedicated child. CGO-free retains the complete package suite.

More hash shards cannot separate nested children. A larger deadline for all
shards gives unrelated tests extra time. Profiling can guide further changes
if the isolated test still consumes most of its budget. The dedicated job
adds a runner and an independent timing and artifact record.

## Confirmation

A bounded fixture with pinned Go 1.27.2 verified the exact child selector and
complementary exclusion. CI checks JSON events for exactly one successful
execution of the child in its owning job, zero executions in ordinary shards,
and successful execution of both siblings in the parent’s ordinary shard.
The full fixture and its assertions remain unchanged. Check dedicated timing
and require all four race jobs and `ci-success` on the same PR head.
