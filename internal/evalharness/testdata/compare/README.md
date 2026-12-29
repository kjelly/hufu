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
