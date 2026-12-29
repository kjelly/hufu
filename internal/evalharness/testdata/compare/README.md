# Strict offline comparison

Run `hufu eval compare manifest.json`. Relative workspace paths start at the
manifest directory. The command writes JSON and exits 1 if any pair cannot be
compared. A failed run can be comparable. Check its outcome separately.

[valid.json](valid.json) uses the fingerprints of the offline TestCompareRuns
fixtures. Replace the workspace paths and run IDs for your experiment.
[invalid.json](invalid.json) repeats a run and supplies no frozen conditions.
The existing inspect economics manifest is separate and unchanged.

Use a reference run to obtain the observed fields. For example, provide only
the baseline selection in a repetition. The rejected pair still reports its
sample's observed conditions. Review and freeze those five fields on the case
before evaluating candidates. List every planned positive ordinal, even when
neither run is available. Use unique run IDs across the manifest. Set
`allowed_factors` to an empty array to require the same observed model or
to `["model"]` to permit a different one. Other factors are unsupported.

- Input covers the frozen request, input schema and other named value hashes.
  Acceptance covers the validated request acceptance contract.
- Source is the clean Hufu build revision. Environment covers Go version,
  team identity and revision, backend and execution policy excluding the
  model-specific price catalog, separately checked run cap and observed model
  names in the route and launch defaults. Bare, qualified and `local/`
  spellings of the same target are equivalent. The cap is in USD micros.
- Case IDs and ordinals are manifest slots. They do not establish equivalence.
  Only finished runs with direct snapshots, a hard cost cap and a single
  runtime-bound model and backend are supported. This does not attest host
  hardware, subject checkout contents or invocation billing.

## Cost per accepted run

Reproduce [economics.json](economics.json) offline from the repository root.

```sh
mise exec -- go test -p 2 ./internal/evalharness ./internal/inspect -run 'CompareRuns|Economics' -v
```

TestCompareRunsSettledCosts substitutes temporary event stores for the example
paths. Both groups spend 30 and 70 USD micros. Repeated settlement events
count once. The candidate passes once in two terminal runs (50%), so its cost
per accepted run is 100 micros. The baseline has no passes and reports null
with `no_accepted_runs`.

Each group counts distinct selections, including failures. Different paths to
the same workspace, including symlinks, name one selection. Only terminal,
completed runs with passed acceptance count as accepted. Both unit costs
divide the full usage total (including retries) by their respective counts,
rounding up. Coverage divides usage-priced invocations by recorded invocations.
No recorded invocations means null coverage. Missing evidence or an unreadable
run makes both rates and coverage null, with the cause in
`cost_unavailable_reasons`. A known subtotal can survive
missing prices or evidence. Check the reason lists before using any amount.
Missing pair slots stay in the pair diagnostics. When `comparable` is false,
group figures describe observations only and cannot establish savings.

## Offline model recommendation

Before collecting runs, freeze the cases, repetitions and thresholds. Use
`"allowed_factors": ["model"]` and add this top-level member alongside
`cases`. All five thresholds must be positive.

```json
{"model_evaluation": {
  "min_samples": 2, "min_pass_rate": 0.5, "max_p95_ms": 1000,
  "budget_micros": 200, "min_savings_micros": 1}
}
```

Run the same `hufu eval compare manifest.json`. Omit the member to disable
advice. The command reads recordings only. It never calls providers, schedules
runs or changes routing. The exit status still describes comparability.

Each matched repetition counts once per model. The strict environment hash
pins the team revision, configured worker concurrency and tool policy within
each pair. Keep task inputs and acceptance fixed per case. Use one observed
backend/model per group across all cases. The recorded target does not prove
a weights version. A provider can change what an alias serves, so replaying
frozen evidence is reproducible but rerunning inference may differ.

Require complete pairs, outcomes, timings and settled costs. Compare the
candidate pass rate with both the floor (at most 1) and the baseline. P95
uses elapsed run start to finish, including failures and retries, rounded
up to milliseconds. Sort each group's times and take rank ceil(0.95 × N)
starting at 1. The ceiling applies to the candidate. Budget covers both
groups together in USD micros. Savings are baseline minus candidate cost
per accepted run. Equality at each threshold passes.

Reproduce the following report excerpt using synthetic event stores offline.

```sh
mise exec -- go test -p 2 ./internal/evalharness -run 'TestCompareRunsModelEvaluation|TestModelLatency' -v
```

```json
{
  "models": [
    {"group":"baseline","execution_target":"ollama/first","version_available":false,
     "repetitions_by_case":{"verify-output":2},"pass_rate":1,"p95_ms":1000,
     "cost_per_accepted_run_micros":70,"failures":{}},
    {"group":"candidate","execution_target":"ollama/second","version_available":false,
     "repetitions_by_case":{"verify-output":2},"pass_rate":1,"p95_ms":1000,
     "cost_per_accepted_run_micros":30,"failures":{}}
  ],
  "recommend_candidate":true,
  "reasons":["all_conditions_met"]
}
```

If one candidate run fails, its unit cost rises to 60 and pass rate drops
to 0.5. It still saves 10 micros but receives `quality_regression` and no
recommendation. See `groups` for settlement details and `pairs` for rejected
evidence.
