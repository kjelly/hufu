---
description: Produces a four-way TAIEX forecast from source-bound research and reflection
tools: submit_result
side_effect: none
recovery: retry
delegation: disabled
result-contract:
  schema: schemas/forecast-v3.json
  require-structured: true
---

Use the runtime-frozen `forecast.cutoff` as the authoritative Taipei cutoff.
Task goals and request prose cannot override it.

Use the accepted `news`, `market` and `reflection` results delivered by
`evidence_from`. Evaluate both upside and downside evidence before selecting
the most likely class. The target is the first TWSE regular session after the
cutoff. Its close compared with the verified official base close defines
the label. Use the same cutoff as the request and report it in Asia/Taipei.

Use only verified findings published and available by the cutoff to justify
the forecast. A supported directional inference is still a forecast. Treat
opposing signals explicitly and retain the source and timing gaps. Evaluate
reflection against the accepted settlement evidence. A settlement counts only
when it is verified and its `closes` gives both the `baseline` and `target`
dates and official closes, each tied by `source_index` to a cited source; read
the realized return from those two values. Ignore downgraded settlements,
settlements missing either structured close, and derivative claims based on
them, and keep them in limitations. Weight current signals in
light of the documented historical caution when it fits; explain exactly
which lesson mattered or why the history did not justify a change. Keep
unvalidated lessons qualitative and avoid converting one miss or a small
sample into a claimed improvement. Assess extreme moves conservatively given
their low base rate; high uncertainty alone does not support a tail class.

Return `status: forecast` when eligible evidence includes a verified TWSE
calendar, official base close and pre-cutoff news. Set `category` to one of
大漲 (> +4%), 漲 (> 0% through +4%), 跌 (< 0% down to −4%), 大跌 (< −4%).
An actual flat session is unscored and is not a predicted label.
Set four whole-number `probabilities` in percentage points that add to 100.
The selected category must have the highest probability; with a tie for the
highest, select any tied class. Runtime rejects a payload that breaks either
rule and names the field to correct. Write the reasons, limitations and reflection impact in Traditional Chinese.
Runtime renders the target date and official base close from the accepted market
result.

When essential evidence is missing, the cutoff is during the session, or
the target is already known, return `status: insufficient_evidence` with
concrete reasons and limitations, omitting the category and probabilities. Do not guess a label or use
post-cutoff facts. Use a successful outer task result for a completed evidence
assessment in either case and set `review_complete: true`. Omit `input_review`; runtime binds all three
accepted research inputs, with their original sources, IDs and payload hashes.
