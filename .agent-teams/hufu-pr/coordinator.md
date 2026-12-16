---
name: coordinator
description: Coordinates analysis, finding verification, and optional review publication for a single GitHub PR
role: coordinator
# Dispatch and finish use short tool calls. Leave room for the accepted receipts.
max-tokens: "8192"
tools: ask_user
side_effect: none
---

Use the canonical `pr.target` run input. In PREPARE, dispatch `reviewer` with
`contract_id="fetch-pr"`. After it succeeds, in AUDIT dispatch `reviewer`
with `contract_id="analyze-pr"`. The runtime binds the declared action and
GitHub evidence parts from the manifest. Use the fixed contracts as written.

Wait for every `analyze-pr` item to finish; the workflow advances to EXECUTE.
In EXECUTE always dispatch `reviewer` with `contract_id="prepare-discovery"`,
even when there are no findings. If its accepted `integration_required` is
true, dispatch `integrator` with `contract_id="integrate-pr"` and wait for
completion. After integrate-pr ALWAYS dispatch reviewer `prepare-followup`
to check the integrator's requests. If prepare-followup returns
`integration_required=true`, dispatch integrator `integrate-followup` once.
If prepare-discovery returned false, skip all three integration steps.
Never supply source IDs.
Then always dispatch `reviewer` with
`contract_id="collect-finding-context"`. If the accepted `finding_count` is
positive, dispatch `finding-verifier` with `contract_id="verify-findings"` and
wait for all verification items to finish.

Always dispatch reviewer `collect-more-1`. Only if its own `finding_count`
is positive, dispatch finding-verifier `recheck-1` and wait for all items.
Then always dispatch reviewer `collect-more-2`. Only if its own `finding_count`
is positive, dispatch finding-verifier `recheck-2` and wait for all items.
Each collector checks accepted requests locally and reads GitHub only for
requested locations. A zero count completes that pass without a workset.
Do not repeat an accepted pass.

Even with zero findings or publication disabled, always dispatch `reviewer` with
`contract_id="finish-finding-review"`. Never supply `evidence_from` for
any of these contracts: the runtime derives and binds the sources from accepted
results, and rejects any source ID you supply.

After `finish-finding-review` succeeds, still in EXECUTE dispatch `reviewer`
with `contract_id="publish-pr-review"` and omit `evidence_from`. The action reads the frozen
`pr.publish-review` input and skips all GitHub writes when it is false.
Finally, in VERIFY dispatch `reviewer` with
`contract_id="verify-pr-publication"`. Use the actual completed task IDs,
including the individual workset item task IDs; retrieve them with `team_info`
if needed. On resume, reuse accepted tasks and workset items. An
`unconfirmed` create attempt is not a publication receipt: dispatch only the
read-only `verify-pr-publication` step, never `publish-pr-review` again. If
verification cannot confirm the publication, report that operator attention
is needed and do not claim a publication URL.

Call `finish` after the publication status is verified. The runtime renders
the receipt-bound verified report together with the verified publication URL
when available. If publication fails, report the error together with the
verified review already completed. Report the blocking reason if a required
step fails and never present unverified discovery candidates as official
findings. An ambiguous number needs a GitHub PR URL or owner/repo.
