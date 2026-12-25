# hufu-pr offline regression map

> Status: active
> Authority: reference
> Verified-Commit: — (working tree; pending commit)
> Supersedes: —
> Superseded-By: —

This map implements [issue #296](https://github.com/kjelly/hufu/issues/296).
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
  -run '^TestHufuPR(BlockedIntegrationIsNotReportedAsDefectFree|CancelledCounterEvidenceRepairKeepsCompletedParts|ReviewerDescribesMaskedGoAssignment|OfflineRegressionMapRunsInContracts)$'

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
| `mise run test-contracts` | Every row below. `internal/team` runs by name filter, `.agent-teams/hufu-pr/evidence` runs whole. |
| CI `test`, scopes `team` and `team-bounded-parts-*` | The same `internal/team` tests with `-race -short`. The multi-part lifecycle is split over three partitions. |
| CI `test`, scope `other` | `.agent-teams/hufu-pr/evidence` and the redaction unit tests in `internal/utils`. |
| CI `cgo-free` | All of the above without `-short`, with `CGO_ENABLED=0`. |

See [test layers](test-layers.md) for the partitions and their limits.

## Completion and multi-part review

| Case | Test | Package |
| --- | --- | --- |
| Small dual review without findings finishes; a rejected closeout is repaired without changing earlier results | `TestHufuPRFindingReview/dual review without findings` | `internal/team` |
| One-file review without findings runs through provider turns to the final acceptance | `TestHufuPRIntegratorSourceLocationReferencesPersistAndReplay/valid source location references persist and replay` | `internal/team` |
| Three parts, both models on every part, one missing patch listed, independent verification, stored report replayed | `TestHufuPRReviewsBoundedPartsForEveryModel/finish` | `internal/team` |
| Cross-file integration, duplicate candidates, actionable, low-priority, inconclusive and refuted judgments, follow-up rechecks | `TestHufuPRFindingReview/dual review with verified and inconclusive findings` | `internal/team` |
| Counter evidence reaches only its candidate, and the verifier still decides | `TestHufuPRFindingReview/localized dual review with shared and distinct defects` | `internal/team` |
| Candidate IDs and evidence kept across verification batches | `TestHufuPRFindingReview/dual review across verification batches` | `internal/team` |
| A repair cannot replace a pinned candidate or lower its severity | `TestHufuPRReviewerUsesBoundSubmissionContractWithIndependentEffort` | `internal/team` |
| Source read retried once; exhausted reads become inconclusive candidates with the gap | `TestHufuPRReviewsBoundedPartsForEveryModel/source retry`, `TestHufuPRReviewsBoundedPartsForEveryModel/source exhausted` | `internal/team` |
| Counter evidence associated with its candidate and delivered to the verifier, with stale-entry controls | `TestPR197CounterEvidenceCasesDeliveredToVerifier`, `TestCounterEvidenceAssociationAndStaleControls` | `.agent-teams/hufu-pr/evidence` |
| Parts keep coordinates and coverage; an inventory without patches spans parts | `TestReviewEvidencePartsKeepCoordinatesAndCoverage`, `TestReviewInventoryWithoutPatchesSpansBoundedParts` | `.agent-teams/hufu-pr/evidence` |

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
| Omitted and empty `counter_evidence` pass | `TestHufuPRIntegrationOptionalCounterEvidence/omitted`, `TestHufuPRIntegrationOptionalCounterEvidence/empty array` | `internal/team` |
| `null`, a wrong type and unread evidence are refused | `TestHufuPRIntegrationOptionalCounterEvidence/null`, `TestHufuPRIntegrationOptionalCounterEvidence/string instead of an array`, `TestHufuPRIntegrationOptionalCounterEvidence/entry citing evidence that was not read` | `internal/team` |
| The prompt example passes only with an evidence key issued in the task | `TestHufuPRIntegratorCounterEvidenceExample` | `internal/team` |
| Scope of masking in source excerpts, for the shapes of issue #183 | `TestMaskedSourceExcerptScope` | `.agent-teams/hufu-pr/evidence` |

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
| Only declared fields may be condensed | `TestCondensableFieldsDeclaration` | `internal/team` |

## Cancellation and reopening

| Case | Test | Package |
| --- | --- | --- |
| Commit of a reviewed revision interrupted; the reopened workspace resumes without a model call and still passes verification and acceptance | `TestHufuPRCondensedCounterEvidenceSurvivesInterruption` | `internal/team` |
| Cancelled during the repair turn: nothing downstream is dispatched, the rejected submission is kept whole, and the reopened workspace repeats no part, no model call and no GitHub call | `TestHufuPRCancelledCounterEvidenceRepairKeepsCompletedParts` | `internal/team` |
| Cancelled during the meaning review | `TestCandidateCondensationCancelledDuringReview` | `internal/team` |
| Coordinator provider fails after verification; the report is delivered on resume without a provider call | `TestHufuPRReviewsBoundedPartsForEveryModel/provider outage and resume` | `internal/team` |
| Replay keeps the verified payloads, bindings and receipts of every part; a finished review refuses resume | `TestHufuPRReviewsBoundedPartsForEveryModel/finish` | `internal/team` |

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

- The runtime offers no continuation for a repair turn that was cancelled on a
  workset leaf. `AssessResultCollectionRecovery` answers `blocked`, and the
  test above holds that answer together with the preserved parts. Continuing
  such a review needs a new run.
- Masking still rewrites a Go short variable declaration whose name contains a
  credential word, such as `token := …`, in the review evidence, and a
  limitation that quotes it is still refused without a repair turn. The
  reviewer guidance asks for the file, the function and the unchecked
  behaviour instead; the tests here hold that description, the refusal and
  the stage of the first rewrite. The redaction rule itself is unchanged.
- A limitation that copies the `[REDACTED]` marker of such a line is stored,
  but the delivered report shows the marker with a doubled closing bracket.
  The reviewer guidance forbids copying the marker; no test covers that input.
- Redaction rules are unit-tested in `internal/utils`, which runs in the short
  layer and not in `mise run test-contracts`.
- The cases use the two-file and three-file fixtures. They make no claim about
  a live review of PR #255 or PR #263.
