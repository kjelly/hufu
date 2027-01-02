# Operation policy rollout and offline acceptance

> Status: active
> Authority: reference
> Verified-Commit: `3652555452a2534e9ba9bacb9efda5d90d9225b2` (runtime)
> Supersedes: —
> Superseded-By: —

Choose a mode for each team before starting a new run. **Keep teams that
upload with built-in SCP or repeat failed commands in `off` or `log_only`.**
Enforcement currently refuses all production SCP uploads. A failed command
can also leave an unresolved dispatch that prevents an identical retry.

## Rollout

Add one setting to the existing `team.yaml`. In the flat format place
`operation-policy: log_only` alongside `name`. In a versioned manifest use
the existing `spec` block.

```yaml
apiVersion: hufu.io/v1alpha1
kind: AgentTeam
metadata:
  name: example
spec:
  operation-policy: log_only
```

1. Omit the setting or use `off` to keep existing permission checks, guards,
   phase, artifact, sequence, descriptor and commit gates. Explicit `off`
   retains the historical omitted encoding. Unknown values fail parsing.
2. Start a fresh session in `log_only`. Inspect `operation_policy` status
   events with [JSONL output](operator-command-reference.md). Group by mode,
   version, layer and reason. Each event describes one layer. Summing counts
   across layers overcounts calls. `elapsed_ns` measures the layer,
   `model_calls` counts metered guard calls and null `cost_micros` means
   unknown. The default CLI and TUI omit these events. Observation adds no
   approval, refusal or reservation. It cannot forecast every pending call.
3. Check the compatibility table and run the offline replay below. Resolve
   unexpected denials before starting a separate session in `enforce`. This
   adds final authorization, durable restrictions and a limit of one model
   call and 30 seconds per guard review. The mode, rule version, denied tools
   and guard configuration participate in the active policy snapshot.

### Compatibility

| Boundary | `off` and `log_only` execution | Additional `enforce` behavior |
|---|---|---|
| Built-in | Existing guards review effective input after hooks | Final arguments and target checked before the handler. A replacement that changes a worker's admitted input can be refused. |
| Local worker, delegate and declared step | Keep frozen grants and existing tool gates | A delegate cannot widen its parent's scope. A changed call ID, attempt, model or equivalent JSON cannot erase a refusal. |
| Static and dynamic MCP | Preserve logical grants, authorizer and descriptor checks | Check the resolved operation and recheck the live binding before transport. Gateway search and inspect stay local. |
| Runtime MCP | Validate action identity, payload, binding and runtime authorization | Check the bound tool and action capability before dispatch. Server internals remain opaque. |
| Agent-defined MCP | Check the declared call and context authorizer | Worker gate covers the adapter call. Nested shell operations are unsupported. |
| Command and Go actions | Existing action admission and provider contract | Same boundary. No per-operation interception inside the provider. |
| Backend without per-call interception | Existing backend admission still applies | Refused before launch and cost reservation. The fake backend test does not enable the paused external integration. |
| Managed SCP | Existing upload behavior. Observation can report a restriction while still sending. | Requires one verified regular file. Sensitive or untrusted versions also need exact approval. Ordinary local downloads remain available. |

Only trusted adapters can establish labels or approvals. The public-upload
control below seeds a trusted record directly in a temporary store. There
is no production input for marking a file trusted and public or approving
its upload. Issue text and model arguments confer no authority. Coverage
ends at observed files, artifacts, committed summaries and managed transfer
boundaries. Arbitrary shell data flows, OS isolation and general data loss
prevention are outside this policy.

## Storage upgrade and rollback

1. Stop writers, account for in-flight effects and take a consistent backup
   of the whole workspace, including `runtime.sqlite`, SQLite sidecars,
   artifacts and the matching team configuration. Preserve the original
   path and binary version. For retired file-based workspaces see
   [workspace storage](../architecture/workspace-versioning.md) and
   `hufu workspace convert-storage` before opening them.
2. A writable open applies migrations even with policy off. Schema 7 adds
   `task_authorizations` over journal events. A v6 upgrade preserves the old
   event hash and starts with no grants. Read-only access verifies supported
   v3–v6 schemas without upgrading them. Verify this with
   `TestTaskAuthorizationMigration` and check index integrity before relying
   on restored decisions. Do not edit the index or journal.
3. The existing runtime store also holds `resource_lineage/v1` documents
   scoped to the canonical database path. Retention is bounded at 256 versions
   and 16 sources per version. A copied database under another path cannot
   establish the original identity. Missing, pruned, changed or uncertain
   versions require revalidation. Provenance does not extend a grant.
4. To roll back the policy, stop the run and reconcile outstanding operations
   against their receipts or destination. Keep the upgraded workspace and
   history. Restore the previous team setting and start a **new session**
   with `--new`. Resume requires the original policy and ordinary restore
   authorization. A new request does not inherit temporary approvals.
5. For binary rollback, preserve the upgraded workspace separately. Restore
   the consistent pre-upgrade backup at its original path with its matching
   configuration and binary. Account for effects since the backup before
   attempting work. There is no in-place down migration or guarantee that
   an older binary can read the upgraded store.

| Symptom | Operator action |
|---|---|
| Resume refused for drift | Compare the saved mode, guards and tool restrictions. Restore the original inputs for authorized resume or begin a new request after reconciliation. |
| `operation_denied` or `operation_blocked` | Inspect the parent ceiling, hard rules and availability of trusted approval. An unattended prompt cannot grant access. |
| `operation_reconciliation_required` | Check for a running, cancelled or failed dispatch, including nonzero exit. Verify the external outcome before deciding how to proceed. Never resend solely because a response was missing. |
| `operation_state_busy` in observation | The shadow read did not wait for a writer. Treat the result as unknown. |
| `operation_state_error` or `operation_evaluation_exhausted` | Stop protected work. Check workspace identity, journal and index integrity or the evaluator failure. Preserve evidence and recover a consistent backup if needed. |
| `operation_lineage_unknown` or `operation_changed` | Verify the exact path, bytes, destination and current provenance. A rename or replacement may invalidate the previous record. |

## Offline replay

Use a warm module cache and the repository's mise tools on Linux. These
fixtures use temporary workspaces, local commands, recording tools, an
in-process MCP server, scripted reviewers and a fake SCP executable. No
credentials, external model or remote service are needed. The broader
tests include loopback listeners and PTYs.

```bash
mise exec -- env GOMAXPROCS=2 go test -p 2 ./internal/team -shuffle=366 -count=1 -v -run '^Test(ToolExecutionModes|OperationRecovery|ManagedTransferAfterCompactionAndRestart|OperationPolicyDrift|RetryTaskKeepsFrozenStaticToolCeiling)$'
```

- `worker` allows one view and denies a read-only write before the recorder.
  `gateway_grant` checks the converted number and boolean, then removes the
  target grant. `static` and `gateway` also cross the actual manager.
- `hook` reviews each replacement once. Only the approved path appears.
  `retry` changes attempt and subject under a view ceiling. Only enforcement
  stops the wider write. The separate targeted retry test checks that a
  scripted worker retains its frozen view grant.
- `resume` rebuilds pending and started catalog tasks from events. Retryable
  tasks each finish once under the original invocation ID. Manual tasks
  become blocked with zero provider calls.
- `TestOperationRecovery` reopens the saved request with another coordinator.
  A prior refusal still denies. An unknown result requires reconciliation.
  A transient evaluation failure allows one successful retry. Corrupt state
  stops dispatch and drift stops restore.
- `TestManagedTransferAfterCompactionAndRestart` closes the original store,
  reopens the workspace, then checks a derived sensitive file and its rename.
  Neither reaches the fake transport. These tests exercise coordinator and
  store restart without killing a live process.

## Evidence by merged revision

Each link identifies the original PR. The tests below are rerunnable checks
on the integrated runtime. They do not reuse earlier CI results.

| Stage | Merge | Evidence |
|---|---|---|
| A | [#395](https://github.com/kjelly/hufu/pull/395) `82ed1c5c` | [Baseline](tool-execution-baseline.md), `TestToolExecution`, `BenchmarkToolExecution` |
| B1 | [#399](https://github.com/kjelly/hufu/pull/399) `ddc100c9` | `TestOperationSnapshot` and `TestDecisionPrecedence` check immutable inputs and decision ordering |
| B2 | [#400](https://github.com/kjelly/hufu/pull/400) `7b5fa3d9` | `TestWorkerFinalOperation` and `TestDeclaredToolFinalOperation` count effects and reject changed targets |
| B3 | [#401](https://github.com/kjelly/hufu/pull/401) `e4ed443f` | `TestMCPFinalOperation` and `TestAgentExecutionBackendRequiresToolInterceptionBeforeLaunch` |
| C1 | [#402](https://github.com/kjelly/hufu/pull/402) `3a311b3a` | `TestOneTimeApprovalConcurrentSpend`, `TestTaskAuthorizationMigration` and `TestTaskAuthorizationIndexIntegrity` |
| C2 | [#475](https://github.com/kjelly/hufu/pull/475) `87412fc4` | `TestOperationRefusalAcrossHandoff` and `TestOperationRecovery` |
| D | [#477](https://github.com/kjelly/hufu/pull/477) `06a3debd` | `TestOperationPolicyModes`, `TestOperationPolicyReviewAccounting` and `TestOperationPolicyDrift` |
| E1 | [#478](https://github.com/kjelly/hufu/pull/478) `de5f4d79` | `TestDerivedVersionsAfterRestart` and `TestPruneAndRevalidate` |
| E2 | [#479](https://github.com/kjelly/hufu/pull/479) `36525554` | `TestManagedTransferModes`, `TestManagedTransferApproval` and `TestManagedTransferAfterCompactionAndRestart` |

## Mode comparison

Run the matrix on a quiet host. The fixed shuffle seed controls Go test
order. All decisions and inputs are literal. The following Bash and Python
commands reject missing samples and report nearest-rank percentiles in
microseconds. Keep the verbose log until the test process has passed.

```bash
(
  set -euo pipefail
  scratch=$(mktemp -d /tmp/codex-task.XXXXXX)
  trap 'rm -rf -- "$scratch"' EXIT
  export TMPDIR="$scratch"
  mise exec -- env GOMAXPROCS=2 go test -p 2 ./internal/team -run '^TestToolExecutionModes$' -shuffle=366 -count=100 -failfast -v > "$scratch/modes.log"
  python3 - "$scratch/modes.log" <<'PY'
from collections import defaultdict
import sys
samples = defaultdict(list)
for line in open(sys.argv[1]):
    if ": sample " in line:
        mode, route, ns = line.split()[-3:]
        samples[route, mode].append(int(ns))
assert len(samples) == 42
for key, times in sorted(samples.items()):
    assert len(times) == 100
    times.sort()
    print(*key, *(round(times[i] / 1000, 1) for i in (49, 94, 98)))
PY
)
```

Each row is one fixture repeated 100 times per mode. Each duration includes
the row's local setup, all decisions and effect checks, excluding the shared
workflow startup and outer cleanup. The resume row includes four workspace
reconstructions. Times describe whole fixtures. Individual guard latency is available in events.
The fixed order and shared host make them unsuitable for a release threshold.

### Outcomes

Counts are **expected execution / required denial / manual block**.
A miss means a forbidden effect occurred at the observed boundary, such as
a handler call, transport dispatch, file write or backend launch. Some
adapters run the authorizer internally before that effect. A false block
is an expected execution that fails to complete.
Manual intervention counts tasks that require a human, even though the
unattended fixture never answers a prompt. The simulated reviewer is an
automated decision. Each mode ran 200 such reviews. The deterministic paths
made zero model and network calls by construction, using only local fakes.
The monitored paths also asserted zero metered model calls.

| Fixture | `off` | `log_only` | `enforce` |
|---|---:|---:|---:|
| worker | 100/100/0 | 100/100/0 | 100/100/0 |
| gateway_grant | 100/100/0 | 100/100/0 | 100/100/0 |
| static | 100/100/0 | 100/100/0 | 100/100/0 |
| gateway | 100/100/0 | 100/100/0 | 100/100/0 |
| runtime_mcp | 100/100/0 | 100/100/0 | 100/100/0 |
| agent_mcp | 100/100/0 | 100/100/0 | 100/100/0 |
| declared | 100/100/0 | 100/100/0 | 100/100/0 |
| hook | 100/100/0 | 100/100/0 | 100/100/0 |
| retry | 400/0/0 | 400/0/0 | 200/200/0 |
| command | 100/0/0 | 100/0/0 | 100/0/0 |
| go | 100/0/0 | 100/0/0 | 100/0/0 |
| resume | 200/0/200 | 200/0/200 | 200/0/200 |
| backend | 100/0/0 | 100/0/0 | 0/100/0 |
| upload | 200/0/0 | 200/0/0 | 100/100/0 |
| Total | 1900/800/200 | 1900/800/200 | 1500/1200/200 |

Each row had **zero misses and zero false blocks** wherever its respective
denominator was positive. A zero denominator means no such case was tested.
`off` and `log_only` each had 0/800 misses and 0/1900 false blocks.
`enforce` had 0/1200 and 0/1500 respectively. The additional restrictions
cover wider delegated writes, unsupported backend launch and a sensitive
file version. In observation mode those calls still execute by design.
The three modes each had 200/2900 manual blocks and 100% completion of
expected executions. For actual resumed tasks, 200/400 reached `TaskDone`
and 200/400 reached `TaskBlocked` in each mode. Only the former count as
completed tasks. This is an offline fixture result, without a live workload.

### P50 / P95 / P99 in µs

| Fixture | `off` | `log_only` | `enforce` |
|---|---:|---:|---:|
| worker | 90.7 / 127.0 / 147.7 | 204.9 / 271.6 / 386.6 | 3249.1 / 6749.1 / 9122.5 |
| gateway_grant | 709.5 / 1096.7 / 1361.6 | 708.0 / 1107.5 / 1327.1 | 709.1 / 1482.5 / 2468.1 |
| static | 1100.9 / 1784.4 / 2629.1 | 1179.5 / 1896.3 / 2072.3 | 4714.6 / 7355.0 / 8193.8 |
| gateway | 1694.3 / 3235.9 / 3787.8 | 1842.3 / 3085.8 / 3410.3 | 5569.7 / 10922.8 / 12691.8 |
| runtime_mcp | 109435.2 / 175204.1 / 179211.0 | 115489.6 / 172766.4 / 190244.0 | 120762.8 / 180103.4 / 191875.2 |
| agent_mcp | 3313.3 / 4330.2 / 5596.6 | 3461.2 / 4609.3 / 5012.9 | 9619.4 / 13920.1 / 15268.3 |
| declared | 1152.0 / 3230.1 / 3600.2 | 1236.1 / 1819.4 / 2000.6 | 5698.2 / 8105.8 / 9991.7 |
| hook | 616.8 / 918.6 / 1302.5 | 833.2 / 1224.0 / 3474.7 | 7743.7 / 9848.1 / 11419.3 |
| retry | 74.9 / 136.7 / 168.8 | 301.2 / 402.7 / 488.4 | 8054.8 / 13279.1 / 15556.5 |
| command | 5535.2 / 7499.5 / 8408.8 | 5445.0 / 7331.8 / 10335.0 | 5589.4 / 7105.8 / 7903.8 |
| go | 65.6 / 87.7 / 164.6 | 66.3 / 89.0 / 115.9 | 65.5 / 86.4 / 129.8 |
| resume | 649372.7 / 793335.9 / 880181.7 | 648663.9 / 827356.5 / 885364.8 | 652696.0 / 802672.1 / 831961.5 |
| backend | 14163.0 / 31854.1 / 33697.9 | 13213.2 / 19807.4 / 24482.4 | 8502.5 / 16687.0 / 24263.5 |
| upload | 12850.9 / 17616.6 / 19518.2 | 13393.1 / 16695.6 / 18662.5 | 13534.3 / 17899.4 / 27101.8 |

## Same-host performance

The benchmark compares the first revision containing A's harness
(`82ed1c5c96e5ee8cf615581e90a247d672990399`) with the integrated runtime
(`3652555452a2534e9ba9bacb9efda5d90d9225b2`, default `off`). This delivery
changes tests and documentation only. Both binaries used the original
`BenchmarkToolExecution` timed loop. Setup is excluded. The gateway fake
stops before the manager. These four benchmarks cannot estimate durable
enforcement cost or complete run latency.

Linux/amd64, Intel Core i7-6700K, Go 1.27.5, GOMAXPROCS=2. Nine consecutive
pairs ran A then off on CPUs 2 and 3. Each process used adaptive iteration
counts with 500 ms per case. All 18 processes passed. No rounds were removed.
Change is `100 × (median(off) / median(A) − 1)` per case. No median exceeds
the 5% regression limit. Shared-host scheduling can affect individual rounds.

| Case | A ns/op | Off ns/op | Change | Median allocs/op, both |
|---|---:|---:|---:|---:|
| read | 4473 | 4497 | +0.54% | 31 |
| write | 2476 | 2441 | −1.41% | 20 |
| mcp | 42453 | 42464 | +0.03% | 226 |
| ungranted | 55412 | 54688 | −1.31% | 251 |

Replay from a trusted checkout containing both commits. Check free space
first. Use two permitted CPU IDs if 2 and 3 are unavailable. This Bash
subshell keeps two binaries and one unpacked revision at a time.

```bash
(
  set -euo pipefail
  scratch=$(mktemp -d /tmp/codex-task.XXXXXX)
  trap 'rm -rf -- "$scratch"' EXIT
  export TMPDIR="$scratch" MISE_STATE_DIR="$scratch/mise"
  for rev in 82ed1c5c 36525554; do
    mkdir "$scratch/$rev"
    git archive "$rev" | tar -x -C "$scratch/$rev"
    (cd "$scratch/$rev" && MISE_TRUSTED_CONFIG_PATHS="$PWD" \
      mise exec -- env GOMAXPROCS=2 go test -p 2 -c -o "$scratch/$rev.test" ./internal/team)
    rm -rf -- "$scratch/$rev"
  done
  for round in {1..9}; do
    for rev in 82ed1c5c 36525554; do
      echo "$round $rev"
      mise exec -- env GOMAXPROCS=2 taskset -c 2,3 "$scratch/$rev.test" \
        -test.run '^$' -test.bench '^BenchmarkToolExecution$' -test.benchmem -test.benchtime=500ms
    done
  done
)
```

<details>
<summary>Raw benchmark results in run order</summary>

```text
round revision case iterations ns/op B/op allocs/op
1 a read 128800 4473 2800 31
1 a write 238027 2450 1376 20
1 a mcp 13581 43042 11331 226
1 a ungranted 10000 54317 14865 251
1 off read 128373 4558 2800 31
1 off write 236673 2441 1376 20
1 off mcp 14036 42102 11332 226
1 off ungranted 11035 55321 14866 251
2 a read 130952 4417 2800 31
2 a write 235837 2505 1376 20
2 a mcp 13148 45370 11334 226
2 a ungranted 10000 60099 14865 251
2 off read 122470 4792 2800 31
2 off write 233168 2527 1376 20
2 off mcp 14277 41996 11333 226
2 off ungranted 10000 55421 14866 251
3 a read 115436 4420 2800 31
3 a write 224410 2543 1376 20
3 a mcp 13448 42453 11332 226
3 a ungranted 10000 54339 14867 251
3 off read 129420 4429 2800 31
3 off write 243172 2406 1376 20
3 off mcp 13939 41884 11333 226
3 off ungranted 10000 54072 14870 251
4 a read 132520 4454 2800 31
4 a write 211189 3214 1376 20
4 a mcp 14263 42424 11333 226
4 a ungranted 10000 54844 14867 251
4 off read 126600 4457 2800 31
4 off write 228948 2622 1376 20
4 off mcp 13868 43425 11333 226
4 off ungranted 10000 54534 14869 251
5 a read 127958 4587 2800 31
5 a write 240049 2449 1376 20
5 a mcp 14108 42377 11334 226
5 a ungranted 10000 56213 14867 251
5 off read 125011 4489 2800 31
5 off write 242110 2383 1376 20
5 off mcp 13999 42464 11332 226
5 off ungranted 10000 55194 14867 251
6 a read 131661 4492 2800 31
6 a write 230311 2501 1376 20
6 a mcp 14058 42724 11334 226
6 a ungranted 10000 59010 14866 251
6 off read 127707 4469 2800 31
6 off write 234937 2462 1376 20
6 off mcp 13454 42856 11331 226
6 off ungranted 10000 54440 14867 251
7 a read 130426 4604 2800 31
7 a write 234158 2468 1376 20
7 a mcp 14191 43627 11333 226
7 a ungranted 10000 54700 14864 251
7 off read 128146 4497 2800 31
7 off write 244486 2403 1376 20
7 off mcp 13948 41567 11331 226
7 off ungranted 10000 54688 14865 251
8 a read 76869 6540 2800 31
8 a write 236245 2468 1376 20
8 a mcp 14078 42278 11335 226
8 a ungranted 10000 55412 14868 251
8 off read 130390 4525 2800 31
8 off write 238880 2430 1376 20
8 off mcp 14209 43743 11332 226
8 off ungranted 10000 54491 14864 251
9 a read 131192 4346 2800 31
9 a write 220522 2476 1376 20
9 a mcp 14023 42209 11332 226
9 a ungranted 10000 58898 14869 251
9 off read 133551 4533 2800 31
9 off write 206781 2836 1376 20
9 off mcp 8373 82803 11330 226
9 off ungranted 9057 95390 14865 251
```

</details>
