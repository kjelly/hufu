# hufu-pr offline regression map

> Status: active
> Authority: reference
> Verified-Commit: — (working tree; pending commit)
> Supersedes: —
> Superseded-By: —

This map implements [issue #296](https://github.com/kjelly/hufu/issues/296).
The continuation of a cancelled repair turn comes from
[issue #307](https://github.com/kjelly/hufu/issues/307).
It lists the offline cases that take a read-only PR review from the bounded
parts to the stored report, and the test that holds each one. All of them use
a fixed PR snapshot, a fake GitHub CLI and scripted model replies. None needs
a real model, the GitHub network or a credential, and a read-only review makes
no publication call.

The behaviour fixes are tracked in #276, #279, #280, #281 and #295. This page
tracks only which test observes them.

## How to rerun

Run from the repository root with the pinned toolchain.

```bash
# Every case in the tables below, as CI's offline contract gate runs them.
mise run test-contracts

# The cases this map added.
mise exec -- go test -p 2 ./internal/team -count=1 \
  -run '^TestHufuPR(BlockedIntegrationIsNotReportedAsDefectFree|CancelledCounterEvidenceRepairKeepsCompletedParts|CancelledCounterEvidenceRepairStaysBlockedWithoutProof|ReviewerDescribesMaskedGoAssignment|MaskedEvidenceDescriptionsReachTheReport|MaskedEvidenceDescriptionsStayGuarded|OfflineRegressionMapRunsInContracts)$'

# The continuation policy without a team: target, budget and phase attribution.
mise exec -- go test -p 2 ./internal/team -count=1 \
  -run '^TestCancelled(ResultRepairTarget|ResultRepairBudget|PhaseIsAttributedToItsSingleRepair)$'

# One scenario of the multi-part lifecycle.
mise exec -- go test -p 2 ./internal/team -count=1 \
  -run '^TestHufuPRReviewsBoundedPartsForEveryModel$/^finish$'
```

`TestHufuPROfflineRegressionMapRunsInContracts` reads the tables on this page.
It fails when a row names a test or a subtest that its package does not
declare, or one that `mise run test-contracts` does not select. Add a row when
a case is added, in the form used below: the test in backticks, then the
package in backticks.

## CI coverage

| Gate | What runs |
| --- | --- |
| `mise run test-contracts` | Every row below. `internal/team` and `cmd/hufu` run by name filter, `.agent-teams/hufu-pr/evidence` runs whole. |
| CI `test`, scopes `team` and `team-bounded-parts-*` | The same `internal/team` tests with `-race -short`. The multi-part lifecycle is split over three partitions. |
| CI `test`, scope `other` | `.agent-teams/hufu-pr/evidence` and the redaction unit tests in `internal/utils`. |
| CI `cgo-free` | All of the above without `-short`, with `CGO_ENABLED=0`. |

The `test` rows run on source pushes to `main` and on manual runs. A pull request
runs these cases in `cgo-free`. See [test layers](test-layers.md) for the
partitions and their limits.

## Cross-team result contracts

Only hufu-pr currently opts into pinned candidate repair. Three of its schemas
enable pinning, and two of those declare text fields for shortening or
restatement. The other teams below need ordinary validation or evidence
binding. They serve as compatibility controls for advanced repair. A second
independent requirement for that repair is still missing. Keep its policy in
the declaring schemas. Synthetic variants test portability without enabling
features in a team.

| Consumer and boundary observed | Test | Package |
| --- | --- | --- |
| hufu-pr, actual repair consumer. The scripted provider sees the locator schema. Two finding-level matches stop before a correction (#460). Preview and restart retain the rejection. Nested matches and citations survive the dependency view. Safe requests reach integration. | `TestHufuPRReviewerFindingLocators`, `TestHufuPRReviewerNumberedRequestsReachIntegration` | `internal/team` |
| hufu-pr, unsafe request match in either slot or both (#461). A scripted worker stops at submission with a model-field source rejection. Cancellation, preview and replay preserve accepted work without more reads. | `TestHufuPRMaskedReviewerMatchStops` | `internal/team` |
| hufu-pr, safe request beside a sensitive target (#461). A scripted worker sends two verified lines, or one line and a gap when the second target shows only on the opposite side or in a hunk heading. Integration receives the same reads and limitation. | `TestHufuPRReviewerSensitiveSecondRequest` | `internal/team` |
| hufu-pr, cancelled citation move and operator authorization. Check the spent turn, accepted peers, changed policy, original receipts, execution counts and replay. | `TestHufuPRReviewerCancelledEvidenceMove`, `TestHufuPRMaskedTextRepairNeedsAuthenticEvidence`, `TestHufuPRMaskedTextRepairKeepsCompletedWork` | `internal/team` |
| web-research, compatibility control. Research, audit and synthesis v3 use local payload admission and external proposals with fixture task storage. Check nested limits, fixed membership, stale bindings, verification, accepted gaps and rendered citations. The separate transcript case checks quote delivery and downgrade at validation. | `TestContractDataflowResearchAcceptsEmptyAndMixedFindings`, `TestContractDataflowPreservesResearchBeyondPresentationLimits`, `TestContractDataflowBindsEveryResearchSourceDiagnostic` | `internal/team` |
| article-debate, compatibility control. Reading, audit and answer v1 reject an invalid judgment and allow full resubmission. Compare external canonicalization with local tool submission, then read the local judgments and quotes through dependencies and event replay. | `TestContractDataflowArticleDebate` | `internal/team` |
| ssh-ops, compatibility control. One simulated host, read-only checks, local verifier submission and report replay. Compare redacted receipt hashes and read counts across restart. Reject model overrides and inventory drift. | `TestSSHDiagnosticWorkflow`, `TestSSHDiagnosticOverride` | `internal/team` |
| Shared bindings. Both submission paths preserve the full observation in the task journal and reject changed native data. | `TestRuntimeResultInputsSubmissionAndReplay` | `internal/team` |
| hufu-code-review, supplemental compatibility coverage. Six legacy findings bind to local and external critic decisions at submission. | `TestHufuCodeReviewCriticSubmitsOnlyDecisionsForAllFindings` | `internal/team` |
| Synthetic contracts. Rename and reorder fields, nest the text and move the rejected row. Check the rejection pointer, permitted edit, reviewed result and disabled capability. | `TestCandidateCondensationFollowsContractShape` | `internal/team` |
| Architecture. Inspect Go comparisons, switch cases, indexes and string tests in production team code. Reject literal team decisions and concrete payload pointers while allowing fixture data and generic envelope fields. | `TestContractDataflowRuntimeDecisions`, `TestContractDataflowBusinessBranchCounterexample` | `internal/team` |

These cases use the existing short and full layers above. The syntax check
covers direct literals in the team package. Computed names and indirect
dispatch still need behavioral tests and review. No cloud model or real SSH
host is involved. Record focused timings with the tested revision in the PR.
Small cloud probes and the 34 hufu-pr samples in #331 are separate evidence.

## Completion and multi-part review

| Case | Test | Package |
| --- | --- | --- |
| Small dual review without findings finishes; a rejected closeout is repaired without changing earlier results | `TestHufuPRFindingReview/dual review without findings` | `internal/team` |
| One-file review without findings runs through provider turns to the final acceptance | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/valid source location references persist and replay` | `internal/team` |
| Three parts, both models on every part, one missing patch listed, independent verification, stored report replayed | `TestHufuPRReviewsBoundedPartsForEveryModel/finish` | `internal/team` |
| Cross-file integration, duplicate candidates, actionable, low-priority, inconclusive and refuted judgments, follow-up rechecks | `TestHufuPRFindingReview/dual review with verified and inconclusive findings` | `internal/team` |
| Counter evidence reaches only its candidate, and the verifier still decides | `TestHufuPRFindingReview/localized dual review with shared and distinct defects` | `internal/team` |
| #344: with two evidence parts and one candidate in each, the integrator submits in the first turn after its reads within 16,384 output tokens, and both candidates are verified separately and reach the saved report | `TestHufuPRIntegratorOutputBudget/submission fits after the reads` | `internal/team` |
| #344: a turn that spends its output on reasoning is repaired once from the delivered reads; a second one blocks the task without a structured result, repeated reviews or GitHub calls | `TestHufuPRIntegratorOutputBudget/one exhausted turn is repaired without new reads`, `TestHufuPRIntegratorOutputBudget/repeated exhaustion stops without a result` | `internal/team` |
| #345: a finished review with one `missing_context` and no candidate, or with several limitations, is accepted as `completed_with_gaps` on its first submission when the model follows the status rule in the submission tool; without limitations it is `success`, with or without a candidate | `TestHufuPRReviewerStatusFollowsLimitations/one missing context without candidates`, `TestHufuPRReviewerStatusFollowsLimitations/several limitations`, `TestHufuPRReviewerStatusFollowsLimitations/complete without limitations`, `TestHufuPRReviewerStatusFollowsLimitations/candidate without limitations`, `TestHufuPRReviewerStatusFollowsLimitations/candidate with a limitation` | `internal/team` |
| #345: a success that contradicts a listed limitation is set to `completed_with_gaps` by the runtime in the submitting call with the payload and the read kept; gaps without a limitation are refused and changed in place by the reviewer; a repair that claims an unlisted limitation, a repair that deletes the limitation and an unfinished review stay blocked | `TestHufuPRReviewerStatusFollowsLimitations/success with a limitation is corrected by the runtime`, `TestHufuPRReviewerStatusFollowsLimitations/gaps without a limitation are repaired in place`, `TestHufuPRReviewerStatusFollowsLimitations/repair cannot claim a limitation it did not list`, `TestResultEnvelopeInterruptedStatusPinAcceptsOnlyTheProjection`, `TestHufuPRReviewerStatusFollowsLimitations/unfinished review is blocked` | `internal/team` |
| #345: every submission example in the reviewer prompt pairs its status with its limitations, and one shows a sufficient patch with a single `missing_context` | `TestReviewerPromptExamplesPairStatusWithLimitations` | `.agent-teams/hufu-pr/evidence` |
| #345: the reviewer's limitation reaches the saved report without a repair | `TestHufuPRReviewerLimitationReachesReport` | `internal/team` |
| Candidate IDs and evidence kept across verification batches | `TestHufuPRFindingReview/dual review across verification batches` | `internal/team` |
| A repair cannot replace a pinned candidate or lower its severity | `TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort` | `internal/team` |
| Source read retried once; exhausted reads become inconclusive candidates with the gap | `TestHufuPRReviewsBoundedPartsForEveryModel/source retry`, `TestHufuPRReviewsBoundedPartsForEveryModel/source exhausted` | `internal/team` |
| Counter evidence associated with its candidate and delivered to the verifier, with stale-entry controls | `TestPR197CounterEvidenceCasesDeliveredToVerifier`, `TestCounterEvidenceAssociationAndStaleControls` | `.agent-teams/hufu-pr/evidence` |
| Parts keep coordinates and coverage; an inventory without patches spans parts | `TestReviewEvidencePartsKeepCoordinatesAndCoverage`, `TestReviewInventoryWithoutPatchesSpansBoundedParts` | `.agent-teams/hufu-pr/evidence` |

## Dispatch order

[Issue #329](https://github.com/kjelly/hufu/issues/329): the coordinator's
first request named the phase but not the contract it owns, and a model
matched `PREPARE` to `prepare-discovery`. These cases read the request that
precedes each dispatch, not the state after a policy repair.

| Case | Test | Package |
| --- | --- | --- |
| The request before each of `fetch-pr`, `analyze-pr` over several parts and `prepare-discovery` names that contract only, starting with the first request; the ordered path counts no policy repair | `TestHufuPRCoordinatorRequestNamesOnlyTheDueStep` | `internal/team` |
| A later step requested alone or in one batch with the due step is refused without a task or a GitHub call; the accepted fetch and parts are not repeated | `TestHufuPRRejectsStepsAheadOfTheDueOne` | `internal/team` |

The same projection without a team is held by
`TestCoordinatorPreflightNamesTheDueContractInTheFirstRequest` in
`internal/team`, which the ordinary test gate runs.

## Masking and optional counter evidence

| Case | Test | Package |
| --- | --- | --- |
| #276: the first rewrite of a Go short variable declaration named like a credential key happens when the review evidence is prepared; a real key and value beside it stay masked and the patch keeps its line ranges | `TestReviewEvidenceMasksGoShortDeclarationBeforeTheReviewerReadsIt` | `.agent-teams/hufu-pr/evidence` |
| #276: the example limitation in the reviewer guidance, naming the file, function and unchecked behaviour of a masked Go assignment, is stored with a matching receipt hash and reaches the delivered report | `TestHufuPRReviewerDescribesMaskedGoAssignment/file, function and unchecked behaviour are stored` | `internal/team` |
| #276: a limitation that writes the declaration back with its operator is refused at its field; the other model's part stays accepted and no repair starts | `TestHufuPRReviewerDescribesMaskedGoAssignment/declaration written back with its operator is rejected at its field` | `internal/team` |
| #276: a credential next to the assignment is refused at its field, without its value in the diagnostic or the events; the other model's part stays accepted | `TestHufuPRReviewerDescribesMaskedGoAssignment/credential beside the assignment is rejected without leaking` | `internal/team` |
| #295: line ranges and parenthesized references persist, replay and reach the report with matching hashes | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/valid source location references persist and replay` | `internal/team` |
| #295: a credential in the same sentence as a reference is refused without leaking | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/mixed source location and synthetic credential rejected without leaking` | `internal/team` |
| #295: credential shapes that resemble source references | `TestHufuPRIntegrationContractRejectsCredentialsBesideSourceReferences` | `internal/team` |
| #327: a spaced `==` comparison and a sentence after an identifier and a colon persist, replay and reach the report with matching hashes | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/valid comparison and identifier prose persist and replay` | `internal/team` |
| #327: a credential beside such a comparison or sentence is refused without leaking | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/mixed comparison and synthetic credential rejected without leaking` | `internal/team` |
| #328: with a masked comparison in the patch and in the requested source, the example `report` and `patch_redaction` impact of the integrator prompt are stored on the first pass and on the follow-up, and the example `reason` of the verifier prompt is stored as an inconclusive decision. The candidate ID, the gap kind and the evidence key are kept, the receipt hashes match, and the delivered report lists the impact once under the masked patch and the reason under the inconclusive candidate. The examples are read from the system prompts composed for the two workers | `TestHufuPRMaskedEvidenceDescriptionsReachTheReport/masked comparison is described and kept as a gap` | `internal/team` |
| #328: the same file with a readable comparison reaches both workers as written, records no gap and no masked line, and its candidate is decided | `TestHufuPRMaskedEvidenceDescriptionsReachTheReport/readable comparison needs no description` | `internal/team` |
| #328: a credential beside the integrator's description is refused at `/report` and `/limitations/0/impact`, and one beside the verifier's reason at `/decisions/0/reason`, with bound sources, without the value in the diagnostic or the events | `TestHufuPRMaskedEvidenceDescriptionsStayGuarded/integrator description beside a credential`, `TestHufuPRMaskedEvidenceDescriptionsStayGuarded/verifier reason beside a credential` | `internal/team` |
| #328: a safe description that cites an evidence key the task did not read is refused. No refusal repeats an accepted part or an accepted integration pass, and no report is assembled | `TestHufuPRMaskedEvidenceDescriptionsStayGuarded/integrator description with an unread evidence key`, `TestHufuPRMaskedEvidenceDescriptionsStayGuarded/verifier reason with an unread evidence key` | `internal/team` |
| Omitted and empty `counter_evidence` pass | `TestHufuPRIntegrationOptionalCounterEvidence/omitted`, `TestHufuPRIntegrationOptionalCounterEvidence/empty array` | `internal/team` |
| `null`, a wrong type and unread evidence are refused | `TestHufuPRIntegrationOptionalCounterEvidence/null`, `TestHufuPRIntegrationOptionalCounterEvidence/string instead of an array`, `TestHufuPRIntegrationOptionalCounterEvidence/entry citing evidence that was not read` | `internal/team` |
| The prompt example passes only with an evidence key issued in the task | `TestHufuPRIntegratorCounterEvidenceExample` | `internal/team` |
| Scope of masking in source excerpts, for the shapes of issue #183 | `TestMaskedSourceExcerptScope` | `.agent-teams/hufu-pr/evidence` |

## Restating masked text

[Issue #330](https://github.com/kjelly/hufu/issues/330): an integration whose
`report` and `limitations/*/impact` quote a value that redaction rewrites stops
as `source_invalid`. The operator can grant one turn that restates only those
fields.

| Case | Test | Package |
| --- | --- | --- |
| The preview starts no call and names both fields, the rejection, the retained tasks and one turn. One repair call and one meaning review change only the two texts. The parts, the work receipt, the rejection and the other fields are unchanged, no GitHub call is added, and the follow-up, independent verification and final acceptance still run. Replay keeps the original refusal, the grant and the revision. No provider request or stored file holds the value | `TestHufuPRMaskedTextRepairKeepsCompletedWork` | `internal/team` |
| A changed authorization, a forged receipt, the receipt of another transcript, a changed input snapshot, and a replaced or missing submission keep the preview blocked with the failed check and no call; `--repair-model` is refused | `TestHufuPRMaskedTextRepairNeedsAuthenticEvidence` | `internal/team` |
| A revision that copies the mark, one with a changed meaning and a cancelled turn each spend the budget; reopening does not return it and nothing completed is repeated | `TestHufuPRMaskedTextRepairBudgetIsNotReset` | `internal/team` |
| Without a team: declared text, undeclared text, the result envelope, a runtime-bound value, unread evidence and no submission are told apart | `TestMaskedTextRejectionIsPreservedOnlyWithProof` | `internal/team` |
| Without a team: one repair must restate every masked field; copied marks, returned values, cuts, edits to a severity or a gap and an unconfirmed meaning are refused | `TestMaskedTextRestatement` | `internal/team` |
| Which stopped tasks may be granted the turn, and which fields a schema may declare | `TestMaskedTextRepairTarget`, `TestRestatableFieldsDeclaration` | `internal/team` |

## Format and length faults

A rejection that keeps a candidate records the JSON Pointer of each issue on
it. The stringified payload in the first row cannot be parsed and keeps no
candidate; the receipt's repair provenance states the reason. The workflow
cases count the repair turns.

| Case | Test | Package |
| --- | --- | --- |
| Stringified payload with unescaped quotes stops without storing it | `TestHufuPRReviewerStringifiedUnescapedQuotesStopsSafely` | `internal/team` |
| Rejected extra field stops with the pointer and the evidence | `TestHufuPRReviewerRejectedExtraFieldStopsWithEvidence` | `internal/team` |
| A missing `gap_labels` gets a field-specific repair; a status-only edit is refused | `TestHufuPRMissingGapLabelsFieldRepair` | `internal/team` |
| 400 characters accepted, 401 refused at the entry's pointer | `TestHufuPRIntegratorCounterEvidenceSummaryLimit/at the hard limit`, `TestHufuPRIntegratorCounterEvidenceSummaryLimit/first entry over the hard limit` | `internal/team` |
| 401 characters that whitespace trimming brings to 400 are trimmed, not reworded | `TestCandidateCondensationKeepsWhitespaceTrimExact` | `internal/team` |
| 415 and 352 characters: only the first summary changes; the original, the second summary and the evidence are kept | `TestCandidateCondensationChangesOnlyTheRejectedSummary` | `internal/team` |
| The same pair through the workflow, the independent verification and the final acceptance | `TestHufuPRCondensedCounterEvidenceReachesAcceptance` | `internal/team` |
| Changed meaning, edits to other fields and truncation are refused | `TestCandidateCondensationRefusals` | `internal/team` |
| A revision still over the limit stops after one repair with the reason | `TestHufuPRCounterEvidenceStillOverLimitStopsWithReason` | `internal/team` |
| Reviewer finding detail of 1,200 characters is accepted; one that fits after trimming is trimmed, not reworded | `TestHufuPRReviewerDetailLength/at limit`, `TestHufuPRReviewerDetailLength/trim only` | `internal/team` |
| Reviewer finding detail of 1,201 or 1,216 characters: one meaning-checked edit by the original reviewer; a reopened workspace keeps the rejection, the accepted parts and the evidence | `TestHufuPRReviewerDetailLength/one over`, `TestHufuPRReviewerDetailLength/sixteen over` | `internal/team` |
| A detail revision that is still too long, cut off, changes the meaning or edits the severity is refused and the original is kept | `TestHufuPRReviewerDetailLength/still over`, `TestHufuPRReviewerDetailLength/cut off`, `TestHufuPRReviewerDetailLength/lost exception`, `TestHufuPRReviewerDetailLength/changed severity` | `internal/team` |
| A replaced candidate blocks the detail repair without repeating work | `TestHufuPRReviewerDetailRepairRequiresOriginalSource` | `internal/team` |
| Only declared fields may be condensed | `TestCondensableFieldsDeclaration` | `internal/team` |

## Cancellation and reopening

| Case | Test | Package |
| --- | --- | --- |
| Commit of a reviewed revision interrupted; the reopened workspace resumes without a model call and still passes verification and acceptance | `TestHufuPRCondensedCounterEvidenceSurvivesInterruption` | `internal/team` |
| Cancelled during the repair turn: nothing downstream is dispatched and the rejected submission is kept whole. Reopening, an ordinary resume and the preview repeat no part, no model call and no GitHub call; the preview reports the retained tasks and one remaining repair turn | `TestHufuPRCancelledCounterEvidenceRepairKeepsCompletedParts` | `internal/team` |
| The explicit continuation of that turn changes only the first summary. The second summary, the candidate IDs, the evidence and the hashes of both parts and their receipts are unchanged, with one repair call, one meaning review and no repeated part or integration. The review passes the independent verification and the final acceptance, and the stored report, the cancelled turn, the revision and the grant replay | `TestHufuPRCancelledCounterEvidenceRepairKeepsCompletedParts` | `internal/team` |
| A missing or mismatched receipt, a changed input snapshot, a changed execution authorization and a replaced submission keep the preview blocked, each with its failed check and no call | `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof/receipt missing`, `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof/receipt of another transcript`, `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof/input snapshot changed`, `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof/execution authorization changed`, `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof/rejected submission replaced` | `internal/team` |
| Selecting another submission model with `--repair-model` is refused before a grant, with no model call | `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof` | `internal/team` |
| A continuation cancelled again has spent the correction: the preview and the resume entry point refuse, the history keeps both turns and the grant, and nothing is repeated | `TestHufuPRCancelledCounterEvidenceRepairStaysBlockedWithoutProof` | `internal/team` |
| Without a team: which cancelled corrections may continue, that the grant adds one turn only, and that a cancelled phase is attributed to its single repair | `TestCancelledResultRepairTarget`, `TestCancelledResultRepairBudget`, `TestCancelledPhaseIsAttributedToItsSingleRepair` | `internal/team` |
| Cancelled during the meaning review | `TestCandidateCondensationCancelledDuringReview` | `internal/team` |
| Coordinator provider fails after verification; the report is delivered on resume without a provider call | `TestHufuPRReviewsBoundedPartsForEveryModel/provider outage and resume` | `internal/team` |
| Replay keeps the verified payloads, bindings and receipts of every part; a finished review refuses resume | `TestHufuPRReviewsBoundedPartsForEveryModel/finish` | `internal/team` |

## Continuing a cancelled repair turn

Three stops look alike after a reopening and are told apart by the preview,
`resume --repair-result <task> --dry-run`.

| Stop | Preview | Continuation |
| --- | --- | --- |
| Cancelled in the repair turn, before the repair model answered | `repair_submission`, one additional attempt | One repair call edits the rejected field |
| Revision saved, commit interrupted | `repair_submission`, no additional attempt | Local commit of the saved revision, no model call |
| Receipt, transcript, input snapshot, submission or authorization cannot be verified | `blocked`, with the failed check `target`, `sources` or `policy` | None |

The command line admits the first stop through
`TestValidateResumeRepairTargetAdmitsCancelledResultRepair` in `cmd/hufu`,
which `mise run test-contracts` also selects.

Before issue #307 the first stop had no continuation. The first check that
failed was `target` in `AssessResultCollectionRecovery`. The integration
submits directly, so it has no collection checkpoint, and it ended as `error`
with class `cancelled` instead of a blocked protocol task. The resume entry
point refused it for the same reason. Behind that check, the correction that
was reserved before the cancelled generation counted as spent, and the phase
closed by the cancellation had no task to attribute it to.

## Outcome consistency

| Case | Test | Package |
| --- | --- | --- |
| A review stopped at the integration is blocked in the canonical and the stored outcome, names the unresolved task and the rejected field, and carries no review verdict | `TestHufuPRBlockedIntegrationIsNotReportedAsDefectFree` | `internal/team` |
| One part that never delivers fails acceptance, live and after replay | `TestHufuPRReviewsBoundedPartsForEveryModel/worker output exhaustion` | `internal/team` |
| The stored report matches the delivered one, with gaps and inconclusive candidates | `TestHufuPRReviewsBoundedPartsForEveryModel/source exhausted`, `TestHufuPRReviewsBoundedPartsForEveryModel/verifier long reason` | `internal/team` |
| A read-only review makes no publication call | `TestHufuPRFindingReview`, `TestHufuPRCondensedCounterEvidenceReachesAcceptance` | `internal/team` |
| Publication outside a review is refused before GitHub | `TestHufuPRRejectsPublicationOutsideReviewBeforeGitHub` | `internal/team` |
| Default and detail reports separate confirmed findings from unconfirmed ones | `TestDefaultAndDetailFindingReports` | `.agent-teams/hufu-pr/evidence` |

## Known limits

- The continuation covers a schema correction that was cancelled before the
  repair model answered, with the rejected submission preserved, on a shared
  workspace. The task must have no side effects and a contract that cites tool
  evidence or a submission that follows required reads. The original target is
  kept: `--repair-model` is refused. It is granted once. A turn cancelled after an answer, a second
  cancellation, a cancelled task without a rejected submission and an isolated
  workspace stay blocked and need a new run.
- The receipt records no step both for a turn cancelled before the answer and
  for one cancelled while its answer was still being checked. Both get the one
  continuation; no test separates them.
- A revision that was saved before its commit was interrupted continues
  without a model call, as before. A cancellation that lands between saving a
  revision and committing it is not continued.
- The cancelled phase reopens only when the repaired task is its single
  unresolved task. `hufu inspect` does not suggest the continuation; the
  operator previews it with `resume --repair-result <task> --dry-run`.
- Masking still rewrites a Go short variable declaration whose name contains a
  credential word, such as `token := …`, in the review evidence, and a
  limitation of a part that quotes it is still refused without a repair turn. The
  reviewer guidance asks for the file, the function and the unchecked
  behaviour instead; the tests here hold that description, the refusal and
  the stage of the first rewrite. The redaction rule itself is unchanged.
- Since #327 a spaced `==` comparison whose right operand is a number, a name,
  a call or an empty string is kept, and so is a lowercase sentence of three
  or more words after `identifier: ` when the identifier does not end in a
  credential word. Still masked: `:=`, `===`, a hexadecimal or quoted operand,
  a label ending in a credential word such as `u.TotalTokens: the sum …`, and
  a sentence that is shorter, capitalized or not in ASCII letters. A sentence
  after a label such as `passwordHint:` shows its first word.
- The integrator and verifier guidance of #328 is held by scripted workers
  that submit the prompt examples. Whether a real model follows it is not
  tested here. A refused description stops the task as before. The integrator's
  can be restated after an operator's grant; the verifier's cannot. The cases use one added Go file whose comparison has a
  hexadecimal operand; a wholly withheld patch, a non-Go file and the
  `recheck-1` and `recheck-2` passes of the verifier are not exercised.
- A limitation that copies the `[REDACTED]` marker of such a line is stored,
  but the delivered report shows the marker with a doubled closing bracket.
  The reviewer guidance forbids copying the marker; no test covers that input.
- Restating masked text needs the redacted submission that is preserved at the
  rejection. Runs that stopped before issue #330, including the review of
  PR #263 that it reports, have none and need a new run. More than 16 masked
  fields, a field with no readable text left, a rejection inside a repair turn,
  a crash before the stopping receipt and an isolated workspace stay blocked. A
  cancelled restating turn is not continued. The meaning review is a model
  judgment, scripted here, and `hufu inspect` does not suggest the repair.
- Redaction rules are unit-tested in `internal/utils`, which runs in the short
  layer and not in `mise run test-contracts`.
- The cases use the two-file and three-file fixtures. They make no claim about
  a live review of PR #255 or PR #263.
