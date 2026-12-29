# Monthly model reassessment

> Status: active
> Authority: reference
> Verified-Commit: — (working tree)
> Supersedes: —
> Superseded-By: —

Use Python 3.11+ and a pinned `hufu` with `eval compare` on PATH. Prepare a
[paired comparison manifest](../../internal/evalharness/testdata/compare/README.md#offline-model-recommendation)
with `model_evaluation`. Freeze the model pair, case inputs, acceptance,
worker count, tools, versions, thresholds and recordings before scheduling.
Use a private output parent. From the checkout, run manually with a fresh
directory name each time.

```sh
python3 scripts/model_reassessment.py plan.json results/manual
python3 scripts/model_reassessment.py results/manual/manifest.json results/replay
```

To enable monthly runs, install this line in the operator's crontab after
setting PATH and adapting the paths. It runs on day one at 03:00 in cron's
timezone. Run the command after the five schedule fields to simulate it.
Remove the line to disable. No service or production configuration changes
are needed.

```cron
0 3 1 * * cd "$HOME/hufu" && python3 scripts/model_reassessment.py plan.json "results/monthly-$(date +\%Y-\%m)"
```

Keep the referenced event stores immutable and available at their resolved
paths. Each output contains the normalized manifest, `summary.json` with
the input SHA-256 and collection decision, and C1's full `report.json`
including observed models, results and recommendation when comparable.
Exit 1 for incomparable primary pairs preserves diagnostics. A skipped live
request leaves the original offline assessment. Check the summary before
using it. Replay needs the same Hufu version and recordings. Unknown model
weights can change future inference. Nothing applies recommendations.

For both approved operations below, use resolved absolute workspace paths
so moving the approved file cannot redirect a selection. Relative paths
work for ordinary offline comparisons. Review the normalized
`manifest.json` from such a run before approving it for collection.

## Optional paid collection

Default and replay commands only read recordings. To enable collection,
review the plan and a trusted site collector, then set
`REASSESS_APPROVED_SHA256` to the reviewed input file digest and
`REASSESS_BUDGET_MICROS` to a positive per-invocation USD micro amount
in the protected operator environment. Append `--live /path/to/collector`.
Remove the argument and unset approval to revoke. Never compute approval
from unattended input at launch.

The runner reserves both groups' maximum run costs for every repetition
before a single launch. The sum must fit both the operator cap and C1
budget. No partial batches or automatic retries. The collector receives
that sum as its sole argument and the normalized plan on stdin. It must
enforce each hard run cap including retries, use the reviewed model for
each group, and print a JSON array in manifest traversal order, one
`{"workspace":"/recordings","branch_id":"main","run_id":"new-id"}` per
slot. C1 checks the fresh recordings against the preserved `plan.json`.
After interruption or a collector error, inspect the started reservation
and reconcile billing before another launch. The site supplies the adapter
and enforces any shared or cross-month cap. This runner cannot police
arbitrary executables.

## Importing de-identified recordings

Keep external data out of the primary manifest. Supply a separate reviewed
C1 manifest with `--import-samples samples.json`. Use opaque case and run
IDs, sanitized workspaces and no raw reports or PR identifiers. A stability
summary alone lacks the paired event evidence. The runner evaluates the
export separately under `import/` and never sends it to the collector.

For hufu-pr data from #297, verify the recording revision contains the
[#308 fix](https://github.com/kjelly/hufu/pull/309) and retain successful
regression output for that revision before approving the export.

```sh
git merge-base --is-ancestor c18fac78a6d65383cf14c2bc5ba28ad1e6ea2c68 HEAD &&
  mise exec -- go test -p 2 -count=1 ./.agent-teams/hufu-pr/stability
```

Only after both checks and de-identification review, set
`REASSESS_FIX_VERIFIED=yes` and `REASSESS_REGRESSION_PASSED_SHA256` to
the reviewed export's SHA-256 in the operator environment. These are
operator attestations. The runner checks the digest, trusts the operator
to verify provenance and remove identifiers, and skips unapproved imports
without blocking the primary evaluation. An approved import that fails
exits nonzero after saving the primary report and summary, which then has
no `import` entry. Unset either to disable imports.
