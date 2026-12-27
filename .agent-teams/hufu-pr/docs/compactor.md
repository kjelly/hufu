# When a background summary reaches the output limit

[Issue #359](https://github.com/kjelly/hufu/issues/359) concerns the
[fixed sample](../stability/samples.json) from
[#331](https://github.com/kjelly/hufu/issues/331), phase two on 2026-12-26 UTC.
Hufu and team revision `55d88e959f2626b59915a995203dd14d569abf3a`, settings
`c889198133aa`, allowed 2,000,000 tokens and 1,800 seconds per review with
publication disabled. The 34 first-run records matched both sample SHAs for
each PR. The audit counts each affected PR once per agent and each
`finish_reason=length` settlement once per invocation.

| Agent | Cases | Events | Output limit | Detail |
|---|---:|---:|---:|---|
| compactor | 34 | 37 | 4,096 | Two each on #66, #102 and #241, one elsewhere |
| reviewer | 1 | 1 | 16,384 | #179 |
| integrator | 0 | 0 | — | Excludes the phase-one #263 run |

Across 1,140 provider calls the reviews used 17,587,257 tokens and took
4,019.260 seconds summed over runs. Of the 31 cases with one compactor
length event, 21 passed directly and three after repair. All three cases
with two events passed directly. Overall 27/34 passed (79.4%). No case
escaped truncation, so this comparison cannot attribute the seven failures
to the compactor or estimate a change in completion rate.

## Invocation evidence

Only the seven incomplete reviews retained their workspaces. In each, the
fourth compactor settlement ended at 4,096 with 38 input and 6,528 cache-read
tokens. The next coordinator manifest included project instructions. The
last column is the compiler estimate for that item, distinct from provider
usage. Times span model profile resolution to settlement.

| PR | Run ID | Compactor invocation ending in length | ms | Project tokens |
|---|---|---|---:|---:|
| 62 | `run-20261226T001959.217472549Z-03804bc71e89` | `pinv-20261226002010.162320216-156c06520026000807a11139765cb3cc` | 13,561 | 4,937 |
| 73 | `run-20261226T002352.917257831Z-9794c8f551ab` | `pinv-20261226002401.432785502-4d0e4d21ace9c7b84a39966b13d72f5d` | 13,203 | 5,333 |
| 179 | `run-20261226T004649.134380341Z-948fc538ec1a` | `pinv-20261226004657.152452629-4121f3a4400dbe4d23f4800cde938e90` | 13,475 | 4,956 |
| 255 | `run-20261226T010527.245099192Z-9d9367a5505e` | `pinv-20261226010536.714822628-89652962c73e49a0d1f2ed2619d54935` | 12,532 | 5,401 |
| 262 | `run-20261226T010708.924954954Z-511c3a14af69` | `pinv-20261226010726.501387900-0e9338d47d9cc072643a002aafc2565c` | 13,320 | 4,552 |
| 263 | `run-20261226T010901.386574863Z-204bc90f7266` | `pinv-20261226010911.805690433-7654def3594dbb39b9c96b33facccedb` | 14,791 | 8,269 |
| 283 | `run-20261226T011114.649467125Z-993d5c2be176` | `pinv-20261226011124.481959345-5241e7eda5892685c75a999c2799009d` | 14,525 | 5,199 |

For comparison, in that same #179 run the following compactor call
`pinv-20261226004716.992741819-85b4e4052247827b66c9631f61839450` ended
normally (`stop`, 51 input, 6,528 cache read, 3,387 output, 4,096 limit).
It occurred in task context after coordinator startup. The reviewer call
`pinv-20261226004751.431329540-aa40847c8a5a60b15b05f535c0969b94` used
12,310 input, 7,234 cache read and 16,384 output tokens.

The seven capped calls cost 74,634 reported tokens and 95.407 seconds in
total. The other 28 compactor calls stopped normally at the same limit and
used 126,810 tokens and 122.984 seconds. These different inputs are not
paired trials. The audit for the other 27 cases lacks per-call usage.

To repeat the comparison, use the [trace export](usage.md#measuring-review-stability-on-real-pull-requests).
Select `provider_invocation_settled` entries by `data.run_id` and
`ref.agent_id`. Match `provider_invocation.invocation_id` to the journal's
`model_profile_resolved` payload in the same run for `max_output_tokens.value`.
Read finish reason and usage from the settlement. Missing usage is unknown.
A settlement alone cannot establish that the response entered the prompt.

## Same-budget offline comparison

At the benchmark revision and at `97cf8af7`, the sidecar accepted nonempty
partial text. The coordinator could substitute it for project instructions
over 4,000 bytes. An empty answer already fell back to the source. The
manifest shows inclusion but does not retain the exact answer.

On `97cf8af7` and with the fix, the scripted coordinator test made one
call per case at the same 4,096-token limit. The normal summary preserved
the publication restriction, candidate and evidence reference in both
versions. With a nonempty length stop the old prompt lost all three.
The fixed prompt kept the full source and excluded the partial answer.
There is no retry. Usage is still observed for durable calls. Structured
compaction rejects even parseable partial JSON, leaving the existing
invariant checks and verified history to supply context.

Run from the repository root:

```sh
mise exec -- go test -p 2 ./internal/sidecar ./internal/team -run 'TestCompactorRequiresCompleteOutput|TestCoordinatorProjectContextCompactionFinishReason'
```

This change does not save the tokens or time already spent on generation.
Keeping the source can increase later prompt costs. Existing context limits,
worker previews and normal summaries can still omit information. No live
post-change cohort was run, so downstream cost, latency and completion
changes remain unmeasured.
