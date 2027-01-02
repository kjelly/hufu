# 0006. Pinned result repair

> Status: active
> Authority: reference
> Verified-Commit: — (working tree; pending commit)
> Supersedes: —
> Superseded-By: —

- Date: 2026-12-07

## Context

A local structured result candidate records the model's rejected claims before
result-only correction. In PR #104, a length edit could replace a finding with
unrelated short text. Offline regressions reproduced additional loss paths:
a text limitation replaced by an empty array, a malformed limitation dropped
by a second full submission, and an over-cap rejection opening another full
submission. Independent review found the same full-submission escape for a
status-only rejection, and found that immediate commit and replay could consume
different arguments if candidate persistence redacted a patch. A follow-up
review found that a finding with an invalid severity such as `critical` could
still be accepted as `info` after an enum correction. A scalar of the wrong
type had the same replacement path.

## Options considered

1. Permit rewriting at one diagnosed pointer and rely on the model to preserve
   meaning. The schema and evidence checks cannot prove that two valid strings
   convey the same claim.
2. Ask the model to regenerate the full result. This can also lose unrelated
   findings and limitations and does not preserve the original candidate.
3. Make the durable candidate the only authority for a bounded local correction.

## Decision

Choose option 3 for local result schemas that explicitly set
`x-hufu-pinned-candidate-repair: true`. The schema hash freezes that choice.
The offline contract gate showed that existing tool-evidence and decision
contracts depend on full correction of rejected references. Those schemas
keep their existing submission transport unless they opt in. The hufu-pr
v2 reviewer enables the new mode. In that mode a pinned candidate ends
full-submission mode. Both ordinary
admission and candidate persistence reject attempts to overwrite the pin.
A rejected report that cannot be pinned stops instead of reopening full
submission. This applies not only above the storage cap, but also when the
canonical schema rejects an argument for which the smaller portable schema
produces no diagnostic. The terminal rejection retains the original failure
for review; it does not admit a result or enable a broader repair.
In this mode, replacement is allowed only for an exact surrounding-whitespace
trim that fits the length limit or the status derived by the runtime from the
pinned array. Type and enum diagnostics do not prove any replacement preserves
the original judgment. Legacy schemas retain their existing type and enum
correction behavior. Only a prepared, authenticated candidate can commit; the original
work, evidence and receipts are not replayed. An edit whose arguments would be
changed by persistence redaction is rejected before a successor is written.

Current commit and resumed commit consume the prepared artifact's arguments.
Historical accepted results are not retroactively rewritten. A genuinely
overlength claim remains blocked for review rather than being shortened at
the cost of its meaning. Because no edit can fit such a value, result-only
repair stops with `candidate_requires_review` before requesting a model turn.

### Amendment: declared fields may be reworded (2026-12-24)

Stopping on every overlength value discarded finished work for a few extra
characters. In the PR #255 re-review, a 415-character rebuttal with a limit of
400 ended the whole review. A schema may now list bounded model-authored text
in `x-hufu-condensable-fields`. The objection to option 1 still holds, because
schema and evidence checks cannot compare meaning. A reworded value therefore
needs a separate `runtime_result_condensation` decision that compares it with
the original. Only `equivalent` admits it. Any other answer, an abstention or a
failed call stops with `candidate_requires_review` and keeps the original.

The decision runs before the successor is stored, so a prepared candidate never
contains an unreviewed revision and a restart commits it without a model call.
The rewording uses the existing result-repair budget. Fields that are not
listed keep the rule above. The model comparison is a judgment, not a proof:
later verification and acceptance still apply, and both texts stay in the
durable decision request.

The candidate's evidence hash no longer covers the start and end times of its
source tasks. Events do not carry those times, so a reopened run could not
commit a prepared candidate whose sources had them.

### Amendment: masked text may be restated on request (2026-12-25)

A submission whose text redaction would rewrite is refused as `source_invalid`
and kept no candidate, so one quoted source line ended a review whose sources
were valid. Neither that class nor the `model_field` attribution proves that
only text is at fault. A schema may therefore list fields in
`x-hufu-restatable-fields`. At the rejection the runtime stores the redacted
submission only when redaction changes nothing but listed fields and the
redacted copy passes every other check of the live attempt, including its
sources and runtime-bound values.

The rejection still stops the task. An operator grant authenticates the
candidate against the rejected call, its receipt and its sources, and adds the
one existing schema correction. The original text is never stored or sent: the
model restates what the redacted copy still shows. A revision must be stable
under redaction before the separate `runtime_result_restatement` decision
compares it with the redacted original. That decision follows the rules above.
Automatic repair was rejected because the runtime cannot tell a quoted source
line from a leaked credential.

### Amendment: an empty array may be reconciled with its selector (2026-12-27)

In a PR #255 re-review, a reviewer submitted `context_status=insufficient`
with `requests=[]`. The bound contract requires a request for that status, so
the review stopped (#389). Neither field is wrong alone: the reviewer either
omitted a location or chose the wrong status. The runtime cannot tell which.

When a top-level contract rule requires entries for one enum value and forbids
them for the others, the rejection now names both fields. The original reviewer
may fill the empty array or select another declared enum value, using the
evidence it already read. This is an exception to the enum rule above, limited
to that conflict. The array holds no entries, so filling it overwrites no claim.
Changing the selector does replace a submitted judgment. It is allowed because
that judgment contradicts the rest of the submission, and the original stays in
the candidate chain. The runtime never picks a value. Populated arrays, ordinary
minimums and runtime-owned selectors remain closed. The complete contract is
validated again and the existing repair budget applies. Validation cannot prove
that the new choice is right, so verification and acceptance still apply.

### Amendment: conditional omissions may be filled (2026-12-29)

#416 reported verifier decisions that omitted fields the bound contract
requires only for some dispositions. The portable schema cannot express that
rule, so the rejection had no location to edit. Offline regressions reproduced
this, and the same stop for a reviewer that omitted a required kind of
limitation when its list already held an unrelated entry.

Canonical validation now also supplies these locations for pinned contracts
without runtime inputs. This is an exception to the rule above that a
canonical-only rejection stops, and it extends the empty-array amendment to
the same contracts. For them, conditional fields and empty-array conflicts
are named only after the portable shape is complete, because a missing
selector can make several conditional rules match. A decision that also lacks
an ordinary required field can therefore need a second correction. When the
original submission was itself rejected by the schema, the budget normally
allows only one, so the task stops and keeps the candidate. Failed `anyOf`,
`oneOf` and `not` alternatives name no field, since they do not establish
which one is required.

When an active top-level rule requires one entry with a constant string tag,
the rejection reports `missing_item`. The original worker may append one
matching object to a bounded array that still has room. It cannot change or
remove an existing entry, because a failed `contains` does not show that any
entry is wrong. The selector must be explicitly present, so a pending selector
edit never authorizes an append. The append, any projected status and any other
reported omission form one correction. It is not stored while diagnosis still
reports an error. Each diagnosis names at most one missing item, so a
submission that lacks two tagged entries cannot be repaired this way.

Text that is not valid JSON where an object is required stops with
`candidate_requires_review` before a model turn. Rebuilding a truncated object
would be the full regeneration rejected in option 2.

The complete contract is validated again within the existing repair budget.
Validation cannot prove that an added value follows from the evidence, so
verification and acceptance still apply.

### Amendment: one masked top-level field during the original attempt (2026-12-29)

Issue #434 permits the original read-only worker to spend its one correction
on a single declared top-level text field in a pinned candidate. The live
step receipt stands in for the terminal failure event used by operator repair.
The same transcript, candidate, source and equivalence checks apply. This
does not depend on telling a quotation from a credential. Only the masked
copy reaches repair. Nested and multiple fields still require an operator,
and a failed or cancelled attempt leaves no further turn to grant.

## Single observed reference

A portable array schema omits item counts. In #390 this left a rejected
citation array without a repair diagnostic. For pinned contracts with
runtime-owned reads, restore the upper bound locally when an evidence
selector names the elements of an array requiring exactly one reference.
The original worker sees the unchanged entry and its read observations.
It may replace only that array with one of its submitted references when
the reference supports the entire entry. If none suffices, report the gap
and stop. Normal source validation and independent verification still apply.
The runtime neither chooses by position nor removes duplicate citations.

## Unknown observed key

A portable schema sees an evidence key as any string. In #397 a key missing
one character was rejected without a location to edit, which stopped a review
with finished parts. For pinned contracts with runtime-owned reads, a rejected
submission that passes the portable schema and contains exactly one unknown
`ev_` key now names that slot. This is an exception to the rule above that a
canonical-only rejection stops.

The original worker may replace only that key with one issued for its own
observations. The runtime authenticates the observation, its authorization and
its assigned input before storing the successor. It never matches by similarity
or suggests a key, and it cannot prove that the source supports the claim, so
verification and acceptance still apply. Several unknown keys, mixed structural
errors and tasks with `evidence_from` still stop. An observation alone cannot
map a claim back to an earlier result.

## Submission fields beside the edits

Architecture review, 2026-12-28 (#413). Three read-only reviews of PR #62
ended blocked after verification. The first spent its output limit on
reasoning. In the next two, two verifiers sent well-formed edits together with
the `status` and `summary` that their instructions require on every submission.
The repair tool declared only `edits`, so an extra field voided the whole
repair and the task had no attempt left. The contract conflicted with the
instructions of any team that opts in; more prompt text would not remove that.

The repair tool now also declares both fields. They have no authority. The
preserved status always stands and the summary is not stored. A repair that
reports `success` may only be describing its own edits, so it never upgrades the
result. Any other status that differs may retract the result and is rejected. The
pinned candidate remains the only source of content. Any other field, including
a replacement payload, is still rejected.

## Edit classes

Architecture review, 2026-12-30. Each amendment above added an issue code
with its own branches in diagnosis, the repair prompt, edit admission and
the tool description. Every one argued the same point: why this edit cannot
replace a submitted judgment. There are four such reasons. A rule table in
`result_repair_rules.go` now assigns each repairable issue to one class.

| Class | Why no judgment is replaced | Issues |
| --- | --- | --- |
| mechanical | The runtime can compute the value | surrounding whitespace, object for a singleton array, undeclared null, `projected_status` |
| fill | The target is absent or empty | `missing_property`, `empty_array`, `missing_item` |
| select | The value comes from a set the runtime authenticates | `array_choice`, single citation, `evidence_reference_unknown` |
| reword | A separate decision compares both texts | condensable and restatable fields, undeclared text |

`move` belongs to the first class but is not tied to one issue. It also
resolves `one_of_overlap` when a field belongs to another alternative. An
issue without a rule is offered no edit, and any edit aimed at it is refused,
as before. Schemas that do not opt in keep their type and enum correction as a
fifth, unpinned class. The prompt, the admitted edit and the tool description
are read from the same rule. The description lists the clause of the rule that
handles each issue of the loaded candidate, so it offers no edit the candidate
cannot use. An undeclared key with a value is one such case: the description
and the prompt say that `remove` is refused and that only a move to a declared
field of the same name is admitted. A refused edit spends the worker's
correction, so this is stated before the call, not after it.

Two undeclared-key cases are narrower than the table: a sole undeclared null,
and a misplaced citation array. `candidatePropertyEdit` runs before the rules
are consulted and offers exactly one bound edit, or stops for review. The
bound edit then passes the same admission.

Rules read the schema and the candidate, never a team or a contract name.
A team opts in through its schema and declares which text may be reworded.
Admission and application stay in the runtime. A team program that applied
edits could not show that the pinned candidate remained the only source of
content, which is the reason option 3 was chosen.

### Amendment: the runtime applies a wholly mechanical correction (2026-12-30)

A mechanical edit has one admissible value, so asking the worker for it adds a
model turn and spends the only correction without adding a judgment. When every
issue of a newly pinned candidate is mechanical, the runtime derives the edits
and submits them through the same admission as a worker's edits. The complete
contract is validated again, the prepared successor is stored, and the result
commits in the original submission call. The rejected original remains the
parent in the candidate chain.

This applies only to pinned contracts. One issue of another class leaves the
whole correction to the worker if all issues admit edits. A structural
correction that reveals another issue now stops before a turn (see below). The runtime
therefore never stores a partial edit. It also declines when storage masked
any text of the submission, because masked text needs its author to restate it.
A task whose current receipt is already finished is also left to the worker,
because that receipt was written before this submission and must not vouch for
the correction after an interruption. Examples are a retry without an artifact
scope and a repair turn after the worker omitted its submission.
Three mechanical edits are left to the worker as well:

- `move`, because a field can have more than one declared destination.
- Removal of an undeclared null. Its key can carry a statement, and #231
  requires that the author withdraws it explicitly.
- A projected status of `success`. Gaps reported with an empty list project a
  clean success, and setting it would erase a doubt the worker stated.

If a derived edit cannot be applied, the original rejection stands. A
storage fault stops the task. If the complete correction fails canonical
schema validation, the worker has no alternative edit. The task stops with
`candidate_requires_review` and the reason, without a repair turn. This
holds both before storing a batch and after preparing a single edit.
If the successor is valid but its commit
fails, an operator can finish it locally without a model, as after a worker's
edit. Verification and acceptance still apply to the result.

The correction runs before the attempt has a finished receipt. An attempt with
an artifact scope stores one when it starts, but it proves only that scope. If
the process stops there, nothing proves the original evidence, even when the result had already
committed. Resume blocks the task with that reason, keeps the candidate and
starts no worker or model turn. The same holds for a candidate a worker
completed on resume when the original attempt never finished its receipt. An
isolated attempt whose world is gone is
dispatched again, as before, because its changes are lost.

Offline tests cover each derived edit, the three exclusions, a mixed rejection,
an unpinned contract and the interrupted pin, on a schema that belongs to no
team. The PR review lifecycle tests show the same corrections completing in
the submitting call.

### Amendment: one complete correction per pinned candidate (2027-01-01)

A reviewer can put two locators on the wrong objects. A research synthesizer
can omit an issued citation or supply it twice. Both contracts must keep the
association between a claim and its source. Only the reviewer opts into pinned
repair. The synthesis contract keeps its existing fixed collection validation
and ordinary resubmission. Article answers and receipt-bound SSH reports also
retain their existing contracts.

For pinned repair, `repairState.offer` evaluates the original document once
per preparation or admission. The tool lists only the resulting operations.
The runtime checks the exact source and target again before changing any
field. An occupied slot counts even if its value is identical. Array position
alone cannot establish ownership. In a tuple, `items` declares fields only
after the `prefixItems` positions. An opaque prefix entry in the candidate
view cannot supply a move destination. If the projected prefix length
differs from the compiled contract, candidate validation omits the tail
schema too. A move requires the author's confirmation.
The narrower observed citation rule still requires authenticated reads.
The preview combines proposed moves with all edits the mechanical rules
can derive from the original pin. A wrapper alone could activate a
conditional requirement that disappears once a title is trimmed.
The runtime checks this batch with the same `validateCandidateEditSet`
used at admission.
Applying edits one at a time could hide an overlap between a parent and
its child. Moves to sibling fields can share a new parent. The runtime
then diagnoses a copy with the changes applied using the same checks as
admission. A new omission or conflicting alternative stops preparation.
A move can create a missing parent or satisfy a choice between sibling
fields. The prompt and tool offer `add` only for omissions that remain.
The original diagnostics stay on the pin for move authorization and replay.
See `TestContractDataflowPinnedMoveOwnership`,
`TestContractDataflowPinnedMoveCreatesMissingParent`,
`TestContractDataflowPinnedMoveSatisfiesChoice` and
`TestHufuPRReviewerFindingLocators`.

Every pinned edit must clear all candidate diagnostics together. Before
saving multiple edits, the runtime authenticates the corrected envelope
and independent sources just as it does for ordinary submissions. A move
can introduce a receipt claim that the original envelope did not contain.
The runtime also validates combined claims against the bound contract,
including constraints absent from the tool projection.
Rejection before preparation leaves the original version in place. For a
single edit, a constraint checked only during final admission can still
block the prepared successor as described above. Legacy schemas retain
partial versioning.

A missing call has no rejected document. For a rejected call, keep the
first rejection and distinguish a preparation stop (which can consume a
repair attempt) from a provider call and from final acceptance. In the
[stability sample](https://github.com/kjelly/hufu/pull/463) nine reviewer
payloads failed to parse for binding. That evidence does not identify each
syntax error. A later success cannot replace a first run in #331.

## Rejection dispositions

For a pinned contract, first identify the rejection that actually stopped
submission. A structural error can pin a candidate even if a field also
contains masked text. Only a rejection caused by masking alone follows the
masked submission rules below. Every correction goes through full validation.

When changing a rejection, update its disposition and name the offline test
that observes it. The last column gives examples in `internal/team`. A gap
marks a case where the implementation was inspected without a matching
test. See [Confirmation](#confirmation) for the broader workflow checks.

| Rejection or edit | Disposition | Enforced in | Offline example |
| --- | --- | --- | --- |
| `max_length` exceeded only by surrounding whitespace | Exact trim that also meets `minLength`. The runtime applies it when the whole correction is mechanical | `trimmedLengthRepair`, `deriveTrim` | `TestCandidateCondensationKeepsWhitespaceTrimExact`, `TestMechanicalRepairCommitsWithoutAnotherTurn` |
| `max_length` in a condensable field | Original worker rewords. A separate decision must answer `equivalent` | `condenseCandidateField`, `reviewCondensations` | `TestCandidateCondensationChangesOnlyTheRejectedSummary` |
| `max_length` in any other field | Stop for review before a model turn | `repairState.offer` | `TestResultCandidateRepairPromptStopsForUntrimmableLength` |
| `projected_status` | Set the exact status the runtime derives. The runtime applies it when the whole correction is mechanical and the status is not `success` | `applyProjectedStatus`, `deriveProjectedStatus` | `TestHufuPRMissingGapLabelsFieldRepair`, `TestResultEnvelopeLeavesCleanSuccessToItsWorker` |
| `invalid_type`: an object where an array of objects is required | Wrap the unchanged object in a one-element array. The runtime applies it when the whole correction is mechanical | `candidateArrayWrapper`, `deriveWrapper` | `TestResultCandidateWrapsOnlyUnchangedObject`, `TestMechanicalRepairCommitsWithoutAnotherTurn` |
| Complete double-encoded JSON at a supported object or descriptive array field | Decode and check type, contents and bound sources. Reject invalid content | `canonicalToolArgumentObjects`, `normalizeSubmitResultInput` | `TestSubmitResultToolDecodesSerializedFindings`, `TestRuntimeResultInputsStringifiedUnescapedQuotes` |
| Malformed or truncated object text | Stop without reconstruction. An unreadable runtime binding fails as `source_invalid` before pinning. A pinned type error stops during preparation | `validateReadablePayloadSources`, `repairState.offer` | `TestHufuPRReviewerStringifiedUnescapedQuotesStopsSafely`, `TestHufuPRIntegratorStopsOnTruncatedObjectText`, `TestPinnedCandidateMalformedObjectText` |
| Wrong type in an overlapping alternative | Only a field required by a satisfied choice may move unchanged to a vacant same-name field. Exactly one choice must remain valid | `satisfiedCandidateChoices`, `candidateOverlapResolvable`, `repairState.offer` | `TestPinnedCandidateDiagnosesUnsupportedEdits`, `TestContractDataflowPinnedOverlapSibling` |
| Any other `invalid_type` or `invalid_enum` | Stop before a repair turn and keep the judgment | `repairState.offer` | `TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort` |
| `invalid_schema` reported by candidate validation, such as `minLength` | Keep the candidate and refuse replacement | `repairState.offer` | Gap |
| `missing_property`, including a conditionally required field | Original worker adds a declared field only if the complete preview still leaves it missing | `repairState.offer`, `applyScalar` | `TestContractDataflowPinnedTrimChangesOmission`, `TestContractDataflowPinnedMoveSatisfiesChoice`, `TestPinnedCandidateConditionalFields`, `TestHufuPRVerifierRepairsOnlyMissingDecisionFields` |
| `missing_item` | Original worker appends one entry with the required tag, together with any projected status | `applyTaggedItem`, `incompleteCandidateEdit` | `TestPinnedCandidateConditionalArrayAppend` |
| `empty_array` with `array_choice` | Original worker fills the empty array or selects an offered alternative | `repairArrayConflict` | `TestPinnedCandidateEmptyArray` |
| `max_items` of one on an observed evidence array | Original worker keeps one of the submitted references | `singleEvidenceIssue`, `replaceCandidateEvidence` | `TestArtifactEvidenceKeysPinnedSelection` |
| One unknown evidence key, no structural issue, verified runtime-owned reads and no `evidence_from` | Original worker replaces only that slot with a key issued for its own reads | `unknownEvidenceIssue`, `correctUnknownEvidence` | `TestArtifactEvidenceKeysRepairUnknownSelection` |
| Otherwise well-shaped submission with multiple unknown keys or an unknown key with `evidence_from` | Stop without offering a key edit | `allowsObservedKeyCorrection`, `unpinnableResultSubmission` | Gap |
| Non-null extra property at the payload root named for an observed citation array | Only the original worker can confirm a move to one missing required field of the same name. Require verified reads, no `evidence_from`, no other issues and valid resolved references. Otherwise keep the rejected candidate and stop before the model turn | `candidatePropertyEdit`, `checkCitationMove` | `TestHufuPRReviewerEvidencePlacement`, `TestHufuPRReviewerCancelledEvidenceMove`, `TestArtifactEvidenceKeysMisplacedReferences` |
| Other non-null `additional_property` with a single vacant destination of the same name | Author may move the value unchanged within the original entry | `candidateMoveTarget`, `moveResultCandidateValue` | `TestPinnedCandidateDiagnosesUnsupportedEdits` |
| Ambiguous, occupied, competing or overlapping destinations | Stop before a model turn. Refuse direct moves too | `repairState.offer`, `validateCandidateEditSet`, `checkPropertyEdit` | `TestContractDataflowPinnedMoveOwnership`, `TestContractDataflowPinnedMoveBatch`, `TestHufuPRReviewerFindingLocators` |
| A tuple field declared only by `items` | Refuse a move into the prefix. A unique declared tail destination remains eligible | `arrayElementSchema`, `candidateMoveTarget`, `candidateSchemaAtPath` | `TestContractDataflowPinnedTupleMove` |
| Multiple issues | Apply a complete, authorized set together or keep the original pin. Stop if any issue has no safe correction | `runPatch`, `validateLocalSubmissionSources`, `validateCandidateEdits` | `TestContractDataflowPinnedBatchAuthenticatesSources`, `TestContractDataflowPinnedAtomicEdits`, `TestResultCandidatePartialCorrectionFollowsContractMode` |
| `additional_property` whose value is null | Remove it | `applyRemoveNull` | `TestPinnedCandidateRemoveNullAdditionalProperty` |
| Sole issue is an undeclared top-level string with no move destination | Offer verbatim append or withdrawal only with an unmasked note and an unmasked top-level restatable target. Require an `equivalent` decision | `reviewableNote` | `TestHufuPRIntegrationUndeclaredNote`, `TestCandidateCondensationUndeclaredTextGuards` |
| No move destination and the note or all restatable targets are masked | Keep the pinned candidate and stop before a model turn | `reviewableNote`, `resultCandidateRepairPrompt` | `TestCandidateCondensationMaskedNoteStopsForReview` |
| Any other `additional_property` | Stop for review before a model turn | `repairState.offer` | `TestPinnedCandidateDiagnosesUnsupportedEdits` |
| `one_of_overlap` that no move resolves | Stop for review before a model turn | `candidateOverlapResolvable` | `TestPinnedCandidateDiagnosesUnsupportedEdits` |
| A structural rejection leaves a marker anywhere in the stored candidate | Keep the pin for review. Refuse the repair prompt and direct edits, even if the missing field is elsewhere | `newRepairState` | `TestMaskedTextBesideMissingField` |
| A tool evidence target, call ID or quotation contains a masking marker | Withhold citation credit. Apply the declared gap fallback and retain separate delivery diagnostics | `bindResultToolEvidence`, `matchingEvidenceQuote` | `TestResultContractToolEvidence`, `TestContractDataflowBindsEveryResearchSourceDiagnostic`, `TestContractDataflowMaskedCitations` |
| A cited origin contains a masking marker | Exclude it from the count of independent origins. Reject a corroboration claim below the declared minimum | `bindResultToolEvidence` | `TestResultEvidenceCorroborationCountsOnlyBoundSources` |
| A PR source locator or a candidate path for a Go declaration contains a masking marker | Record a gap before source retrieval or excerpt reuse | Team adapter `resolveExcerpt`, `reuseShownExcerpt`, `resolveSymbol` | `TestMaskedLookupStopsBeforeReadingSource`, `TestGoDeclarationLookupRejectsMaskedPaths` |
| Masking alone affects one eligible top-level field on the original read-only attempt | Allow one reviewed restatement if the live checks below pass | `canRestateMaskedText` | `TestHufuPRMaskedReportAutomaticRepair` |
| Masking alone affects nested or multiple eligible fields | Stop. A verified operator grant can permit one reviewed restatement under the conditions below | `maskedTextRepairTarget` | `TestHufuPRMaskedTextRepairKeepsCompletedWork` |
| External structured payload would change during persistence | Reject as `source_invalid` without a candidate or a formatting retry | `validateExternalResultPayload` | `TestSSHDiagnosticWorkflow` |
| Masking alone fails preservation checks | Reject as `source_invalid` without a new candidate | `maskedTextIssues`, `saveMaskedText` | `TestMaskedTextRejectionIsPreservedOnlyWithProof` |
| Invalid JSON or a non-object submission | Stop for review | `unpinnableResultSubmission` | `TestResultCandidateStopsOnlyPinnedModeWhenInputCannotBeCaptured` |
| Canonical-only rejection without an editable location, such as a payload `pattern` or a `maxItems` outside the evidence rule above | Stop for review without saving a candidate | `unpinnableResultSubmission` | `TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort` |
| Submission exceeds the preservation limit | Stop without pinning a partial report | `submitResultTool.Run` | `TestResultCandidateStopsRepairWhenReportExceedsPreservationLimit` |
| Truncated candidate diagnostics | Keep the candidate and stop for review before a model turn. Edits are also refused | `resultCandidateRepairPrompt`, `runPatch` | Gap |
| Canonical schema rejection of a complete runtime correction | Stop for review without a repair turn. A rejected batch keeps the original pin | `applyMechanicalRepair` | `TestContractDataflowPinnedMechanicalRejection`, `TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort` |
| Repair envelope beside `edits` | Ignore `summary` and status `success`. Reject other extra fields or a different status from the result after edits | `decodeCandidatePatch`, `runPatch` | `TestResultCandidateEditsMayCarrySubmissionFields` |

### Masked submissions

A redaction hit says that persistence would change the value. It does
not establish what was hidden. The second lookup in #461 already stopped
at submission after #430 and #439. Those changes guided the reviewer toward
safe locators. They left a separate case open when the submitted value
already contained the marker, so persistence had nothing left to change.

For #461, the rejected second match cannot establish which source line the
reviewer intended. Substituting a nearby line during repair could change
the question. The PR team therefore makes the choice before submission.
For sensitive code each request needs a visible, unmasked position on the
requested side of its assigned part. Keep any other safe request and record
the unresolved impact. With no safe request use `unlocatable`.
`TestHufuPRReviewerSensitiveSecondRequest` checks what reaches integration
when only the opposite side or a hunk heading names the second function.
`TestHufuPRMaskedReviewerMatchStops` checks that an unsafe submission still
stops before repair and preserves the accepted review on replay.

| Data and authority | First submission | Original attempt | Operator preview | Restart and replay |
| --- | --- | --- | --- | --- |
| Declared model prose | Reject unstable text. Preserve only a proven masked copy | One top-level field under the checks below | May identify multiple or nested fields for a single grant | Recheck the original identity, sources and budget. Never repeat reads |
| Other prose, including SSH assessment | Reject a masking hit | No restatement | No grant for masked text | Keep the refusal and accepted work |
| Exact lookup parameters | Reject unstable values. The consumer checks literal markers before lookup | No substitution or guessed alternative | No restatement | Preserve a gap or refusal |
| Evidence targets, quotes and references | Authenticate against observed or accepted sources. A marker cannot establish a match | Only the separately authorized reference selections above | No rewording of evidence | Verify the stored source binding and hashes |
| Runtime outputs, receipt IDs and frozen identities | Bind verified outputs already masked by the tool. Reject overrides and stale sources | No edits | Check original run, dispatch, transcript and receipt | Preserve canonical bytes and digests even as learned secrets change |

Compilation rejects attempts to declare evidence keys, workset paths
and IDs, tool citation records, bound source identities or runtime-owned
fields as restatable or condensable text. See
`TestRestatableFieldsExcludeToolEvidence` and
`TestRestatableFieldsExcludeSourceIdentity`.

The browser evidence contracts of `web-research` and `taiex-forecast`
both require an observed target and quotation. An intact passage on a
partly masked page remains usable. Only the former records separate
fetch, citation and delivery diagnostics. The SSH report binds
`recent_logs` from the read receipt. None of these three teams opts into text
restatement. Only the PR adapter interprets source locations.

Structural validation can reject a submission before the masking check.
The stored copy alone cannot distinguish a literal marker from text lost
during persistence. Editing that copy could silently accept the loss.
Keep it for review and stop before offering an edit. The separate
masking-only path below requires proof for every changed field.

Preservation and permission to edit are separate checks.

1. `saveMaskedText` can preserve a masked copy only on the original submission.
   Redaction must change only 1–16 declared restatable payload fields, each
   with readable text remaining. The masked copy must pass claims validation
   with the original sources and runtime bindings.
2. Both paths require `preservedMaskedText`. An isolated workspace, side
   effects, a previous repair or a missing transcript or receipt disqualifies
   the task. See `TestMaskedTextRepairTarget`.
3. The live path checks read-only metadata, at most one execution path, no
   execution world and the original step receipt. The stopped path requires
   a matching terminal failure receipt and an operator grant. Both authenticate
   the evidence and require an independent `equivalent` decision before
   accepting the restatement. See `TestHufuPRMaskedReportControls` and
   `TestHufuPRMaskedTextRepairNeedsAuthenticEvidence`.

## Confirmation

Offline tests exercise unrelated and truncated text, invalid collection types,
status-only repair, full replacement through a stale tool and through a
scripted reviewer, retention cap and redaction failures, and append failure.
The v2 reviewer fixture attempts to downgrade rejected enum and wrong-type
severities; replay must authenticate the original unprepared candidate.
A canonical-only `maxItems` rejection in the v2 reviewer must stop after the
original submit call, before the model can drop its limitations and resubmit.
They verify the original candidate and read receipts survive unsuccessful
repair, and that valid edits reach the same canonical admission on immediate
commit and replay. Run the offline contract gate for the full handoff.
