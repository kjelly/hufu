# 0006. Bounded scale parameters and sharded CGO-free execution

> Status: active
> Authority: reference
> Verified-Commit: `d1c66c04` (PR #110 baseline)
> Supersedes: [0003. Dedicated race integration for full-scale review](0003-full-scale-race-integration.md)
> Superseded-By: —

- Date: 2026-12-07

## Context

Under PR #110 (`d1c66c04`, [run 47807289036](https://github.com/kjelly/hufu/actions/runs/47807289036)), CI critical-path wall time remained dominated by two jobs:

1. `integration-review-scale` took **28.0 minutes** to execute a single subtest (`TestHufuCodeReviewCompletesReportFromAcceptedInventory/accepted_report_over_a_single_evidence_inventory`) because the offline fixture instantiated 31 primary reviews (33 total sources) to cross the 32-source batch boundary under `-race`.
2. `cgo-free` took **22.7 minutes** because it ran the entire unsharded package suite under `CGO_ENABLED=0`, spending 17.2 minutes inside `internal/team` alone while the other 79 packages finished in ~4.3 minutes.
3. Meanwhile, `TestWorkerMemoryRecallsAncestorBeyondPostForkCandidateCeiling` spent ~7.5 minutes inserting 100,010 rows into pure-Go SQLite under `-race` to cross the 100,000-row session search limit.

## Decision

1. **Parameterize boundary scale fixtures instead of hardcoding production maximums in routine `-race` CI**:
   - Add a bounded, fail-closed `max_batch_size` (`1..32`) action payload field to `.agent-teams/hufu-code-review/reviewgate` (while keeping production `team.yaml` `max-sources: 32` and unit-testing 32-source/2000-source batching in `reviewgate`).
   - Run `TestHufuCodeReviewCompletesReportFromAcceptedInventory/accepted_report_over_a_single_evidence_inventory` with `primaryCount=2, batchLimit=3` (4 sources > 3 → 2 batches, covering grouped critique, synthesis, verification, and acceptance) and `t.Parallel()`, retaining opt-in full 33-source execution via `HUFU_FULL_SCALE_REVIEW=1`.
   - Remove the dedicated `integration-review-scale` job; all three `TestHufuCodeReviewCompletesReportFromAcceptedInventory` subtests run in their normal `integration-*` hash shard with a 30-minute package and 40-minute job limit.
   - Parameterize `defaultWorkerMemoryService`'s session search limit so `TestWorkerMemoryRecallsAncestorBeyondPostForkCandidateCeiling` verifies the default `100000` constant and exercises ceiling-crossing retrieval with 210 rows (`ceiling=200`).
2. **Shard `cgo-free` across two full non-`-short` runners**:
   - Retain ADR 0003's invariant that CI executes the complete test suite (no `-short`) under `CGO_ENABLED=0`.
   - Split `cgo-free` into two deterministic shards (`shard-index: [0, 1]`) using `scripts/testlayers -layer full -shard-index ${{ matrix.shard-index }} -shard-count 2` with `GOMAXPROCS=4` and per-shard `GOCACHE`, running `CGO_ENABLED=0 go build -v ./cmd/hufu` on shard `0`.

## Confirmation

- `reviewgate` unit tests (`TestReviewGateBatchSizeOverrideAndValidation`, `TestInventoryBatchesKeepMatchingSupplementAndCritique`, `TestGroupedInventoryFitsTheNativeOutputLimit`) verify the default 32-source batch limit, bounded overrides (`1..32`), and fail-closed rejection (`0`, `-1`, `33`).
- `TestHufuCodeReviewCompletesReportFromAcceptedInventory` verifies production `team.yaml` declares `max-sources: 32` on all four inventory contracts before executing grouped batching.
- `scripts/testlayers` unit tests (`TestShardInventoryIsCompleteDisjointAndStable`, `TestShardedCommandsKeepLayersAndPackageFilters`, `TestShardsExecuteExamplesAndFuzzSeedsExactlyOnce`) verify that 2-shard `-layer full` execution covers every test, example, and fuzz seed across all packages without gaps or duplicates.
- CI requires `lint`, `checks`, all `test` shards, all three `integration` shards, both `cgo-free` shards, and `ci-success` on the same PR head.
