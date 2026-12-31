# Read-only PR review stability on 31 December 2026

> Status: active
> Authority: reference
> Verified-Commit: `9ea732800a96bf6348f86f36bb5c05f6ff67c2ef`
> Supersedes: —
> Superseded-By: —

[Issue #331](https://github.com/kjelly/hufu/issues/331) asked whether Hufu
could finish a read-only review of each of 34 fixed pull requests. **Neither
target was met.** Nine reviews finished directly. Automatic repair brought
another eleven through acceptance in the same run. Fourteen remained blocked.
A blocked review provides no verdict on defects in the pull request.

| Route | First runs | Direct | Including automatic repair | Blocked |
|---|---:|---:|---:|---:|
| Configured default | 26 | 7 | 16 | 10 |
| Two review models | 8 | 2 | 4 | 4 |
| All | 34 | 9/34 (26.5%) | 20/34 (58.8%) | 14 |
| Required | 34 | ≥33/34 (95% threshold) | 34/34 (98% threshold) | 0 |

Of the 21 runs that entered repair, 11 finished (52.4%). The saved metrics
count 29 successful protocol repairs in 37 attempts. These counters include
preparation failures and can differ from the number of model calls. For
example, #180 recorded three attempts and one success. Its reviewer receipt
shows two repair turns after an omitted submission. No run recorded a
coordinator policy repair or a task retry. There were no human interventions,
resumes or replacement sessions. The rate of completed work repeated across
runs has no denominator.

## What was measured

The executable and team came from the same clean revision above. It includes
the comparison and identifier redaction changes (#332), guidance for describing
masked evidence (#333), dispatch ordering (#334), bounded text repair (#341),
verifier assignment checks (#391), verifier budget handling (#414), conditional
field repair (#418), repair admission rules (#440) and detail guidance (#453).

The [sample list](../../.agent-teams/hufu-pr/stability/samples.json) fixes the
targets and both SHAs. We ran #263, #255, #66 and #83 first, then the remaining
targets in sample order. Each ran once in a separate empty workspace with
an explicit `pr.target` and `pr.publish-review=false`.
The [25 December baseline](https://github.com/kjelly/hufu/issues/331)
used default routing even for #255. The [26 December run](../../.agent-teams/hufu-pr/docs/compactor.md)
used an earlier revision. Neither contributes to these rates.

Two reviews earlier on 31 December also blocked. They ran at `e68b2d7e` with
DeepSeek and MiniMax as reviewers, so they are a separate configuration and
are not counted here. [#460](https://github.com/kjelly/hufu/issues/460)
records #255 and [#461](https://github.com/kjelly/hufu/issues/461) records
#298. The direct pass of #298 below does not show that #461 is fixed.

The coordinator and sidecar used `ollama/deepseek-v4.1-flash:cloud`.
The default reviewer route used `ollama/glm-5.3-flash:cloud`. Each
`dual_model` target requested DeepSeek then GLM for every part. The limits
were 2,000,000 tokens and 1,800 seconds per review, 68,000,000 tokens and
61,200 seconds overall. The 918 provider settlements reported 15,207,868
tokens over 3,999.491 seconds summed across runs. Median duration was
96.970 seconds. Median usage was 374,649 tokens.

All 34 first dispatches requested `fetch-pr`. All frozen base and head SHAs
matched the sample. Each run had a matching `run_finished` event and a
readable saved report. All 20 passes had `completed`, `goal_satisfied=true`,
`acceptance=passed`, zero unresolved tasks and a verified unpublished result.
The other 14 stopped before publication with unresolved tasks. Their saved
reports describe incomplete reviews. No independent labels were supplied to
measure false positives, missed defects or severity changes.

## Historical checks

- **#263** passed 12/12 tasks directly. Two patches were masked. Integration
  accepted `/report` and both `/limitations/*/impact` values. The final report
  retained gaps in output accounting and settlement failure handling. One
  324-character counter-evidence summary concerned candidate `2/0`. The
  independent verifier marked it inconclusive. Neither the old rejection nor
  a masked-text repair occurred in this run.
- **#255** blocked at 11/12. Both models finished all three parts. Task 3
  omitted `submit_result` and task 5 omitted `requests`. Each recovered once.
  Integration supplied no counter-evidence, so this run did not exercise a
  nonempty handoff. Verifier task 12 received `3/0`. Its first submission
  had a non-string `decisions[0].title` and an undeclared `decisions[0].type`.
  Repair preparation stopped because it could neither rename nor discard
  that field. The candidate and read receipts remained available. No decision
  was accepted.
- **#66** passed 11/11. The reviewer omitted `requests` on task 2 and
  corrected it in one repair. There was no verifier batch.
- **#83** blocked at 6/7. Four reviews covered two parts. Tasks 3 and 5
  corrected missing `context_status` and limitation kinds respectively.
  Integrator task 7 submitted a 582-character `counter_evidence[0].summary`.
  Its correction still had 554 characters against a limit of 400. No
  verification batch was issued, so the [#388 check](https://github.com/kjelly/hufu/issues/388)
  was unobserved live on #83.

For each accepted verifier batch, the sorted decision IDs matched the frozen
plan's keys including multiplicity. That covered 24 assignments in 13 batches
on #62, #91, #263, #294 and #298, including two rechecks on #294. It does
not establish live correction of a duplicate or missing ID. On #62 the
integrator supplied a 290-character counter-evidence summary for `4/1`
and that ID received a decision.

## Where the 14 reviews stopped

| Stage | PRs | Evidence from the first run |
|---|---|---|
| Reviewer | #73, #95, #104, #177, #188, #197, #224, #262, #283 | A string-valued `structured_payload` could not be parsed for binding. #73 also had an undeclared field on task 5. On #104 task 6 the corrected third lookup still lacked a locator. |
| Reviewer | #290 | Three missing limitation kinds and an undeclared nested `summary` on task 3. The extra field prevented repair preparation. |
| Integration | #83, #179 | The correction still exceeded 400 characters. On #179 follow-up task 15 it went from 843 to 699. |
| Integration | #214 | Redaction would rewrite `/findings/0/detail`. The rejected content is withheld. |
| Verification | #255 | The extra decision field prevented a safe edit. |

Malformed reviewer payloads were the most frequent blocker (9/34).
[Issue #416](https://github.com/kjelly/hufu/issues/416) covers related format
failures, [#281](https://github.com/kjelly/hufu/issues/281) covers shortening,
and [#330](https://github.com/kjelly/hufu/issues/330) covers masked text.
These earlier issues are closed. The live evidence identifies the rejected
fields but cannot establish why the models produced them.

Issue #331 stays open to track the missed targets and these blockers. #460
and #461 are open for the misplaced lookup fields and masked lookup text seen
in the earlier configuration. Neither covers the malformed payloads, the
overlong summaries, the masked detail on #214 or the extra fields on #255
and #290.

## First-run ledger

The [stability tool](../../.agent-teams/hufu-pr/docs/usage.md#measuring-review-stability-on-real-pull-requests)
imported the saved reports, traces and routes with source `live` and settings
ID `dea79eac05dc` computed from the version, team commit, sample hash,
review models and per-run limits. Its report found 34 unique first runs and
no missing data. The table adds task counts and rejection details from the
same runs. Repairs are successes over attempts. A dash means no attempt.
For a blocked run, successful corrections in other tasks still count.

| PR | Run ID | Result | Done | Repairs | Seconds | Tokens | Submission evidence |
|---:|---|---|---:|---:|---:|---:|---|
| 38 | `run-20261231T073006.946903834Z-1347e85071fa` | direct | 13/13 | — | 106.269 | 565,723 | — |
| 49 | `run-20261231T073156.198494171Z-77e86b272803` | repaired | 16/16 | 2/2 | 173.530 | 732,205 | Missing lookup path and inconsistent status corrected |
| 62 | `run-20261231T073454.583956945Z-192ee65c2ac2` | repaired | 22/22 | 2/2 | 287.677 | 1,125,770 | Two missing requests arrays corrected |
| 66 | `run-20261231T072604.058207850Z-045bdbeef747` | repaired | 11/11 | 1/1 | 88.127 | 375,318 | Missing requests array corrected |
| 73 | `run-20261231T073950.749782929Z-acd05b6c469c` | blocked | 4/6 | 0/1 | 77.561 | 306,033 | Extra field and malformed payload |
| 79 | `run-20261231T074111.581056954Z-343a6ce7e41f` | direct | 10/10 | — | 79.683 | 347,599 | — |
| 83 | `run-20261231T072734.311802605Z-8a48ce70de49` | blocked | 6/7 | 2/3 | 113.986 | 433,515 | Two reviewer corrections, summary still too long |
| 91 | `run-20261231T074233.030093303Z-56600d5f24b6` | repaired | 19/19 | 1/1 | 193.948 | 798,836 | Missing limitation kinds corrected |
| 95 | `run-20261231T074552.745593270Z-4dd10d4fa242` | blocked | 6/7 | — | 65.907 | 284,518 | Malformed payload |
| 96 | `run-20261231T074700.757793161Z-44f64f6ba3b2` | repaired | 14/14 | 1/1 | 99.036 | 469,405 | Missing requests array corrected |
| 102 | `run-20261231T074843.759381181Z-cc56edb6dfd5` | repaired | 10/10 | 1/1 | 76.336 | 330,472 | Missing requests array corrected |
| 104 | `run-20261231T075003.207229166Z-2e63c190a6c2` | blocked | 4/6 | 2/3 | 93.699 | 306,161 | Two corrections, malformed payload and missing locator |
| 169 | `run-20261231T075144.154336676Z-e525498f48e6` | direct | 10/10 | — | 64.902 | 332,451 | — |
| 177 | `run-20261231T075250.820537021Z-a18e9d23a5de` | blocked | 2/3 | — | 57.591 | 159,354 | Malformed payload |
| 179 | `run-20261231T075349.600137114Z-547c293d692a` | blocked | 14/15 | 3/4 | 226.042 | 789,732 | Three corrections, follow-up summary still too long |
| 180 | `run-20261231T075749.976106848Z-3f0104d98a5f` | repaired | 12/12 | 1/3 | 178.854 | 637,000 | Omitted submission, then invalid payload type, corrected |
| 185 | `run-20261231T080053.556691642Z-9ebe65fb8252` | repaired | 11/11 | 1/1 | 92.058 | 489,745 | Missing requests array corrected |
| 188 | `run-20261231T080228.255731295Z-022bf2540d8a` | blocked | 4/5 | 2/2 | 94.905 | 293,768 | Two corrections, malformed payload |
| 197 | `run-20261231T080407.419964587Z-ad228101ed31` | blocked | 2/3 | — | 66.180 | 245,598 | Malformed payload |
| 210 | `run-20261231T080514.876654179Z-37003fad199b` | direct | 11/11 | — | 93.589 | 395,291 | — |
| 214 | `run-20261231T080650.521621031Z-337495fcec8f` | blocked | 3/4 | 1/1 | 114.090 | 288,332 | Omission corrected, detail would be masked |
| 224 | `run-20261231T080847.776969374Z-e96861811772` | blocked | 1/2 | — | 47.390 | 95,945 | Malformed payload |
| 226 | `run-20261231T080936.211420566Z-a45fa27a207c` | direct | 10/10 | — | 71.881 | 321,204 | — |
| 239 | `run-20261231T081049.749532284Z-a20e3d4f18af` | repaired | 10/10 | 1/1 | 165.088 | 342,118 | Missing requests array corrected |
| 240 | `run-20261231T081338.228327278Z-df676d8a7d0d` | direct | 10/10 | — | 100.082 | 373,981 | — |
| 241 | `run-20261231T081519.984610069Z-efd3de34966d` | direct | 10/10 | — | 80.869 | 331,302 | — |
| 255 | `run-20261231T072300.116155192Z-18cde584f2a6` | blocked | 11/12 | 2/3 | 151.830 | 525,551 | Two corrections, invalid decision fields |
| 262 | `run-20261231T081642.870202806Z-0cc225ec4937` | blocked | 4/5 | 1/1 | 79.622 | 345,279 | Lookup path corrected, malformed payload |
| 263 | `run-20261231T072057.931822283Z-25938c9e768d` | direct | 12/12 | — | 106.713 | 418,797 | — |
| 274 | `run-20261231T081806.637456228Z-b71b772c5d69` | repaired | 11/11 | 1/1 | 147.104 | 480,151 | Missing requests array corrected |
| 283 | `run-20261231T082037.138712026Z-53ce99d597d0` | blocked | 5/6 | 1/1 | 160.488 | 263,796 | Requests corrected, malformed payload |
| 290 | `run-20261231T082321.001841419Z-e7d96d5b98e2` | blocked | 6/7 | 1/2 | 140.534 | 432,976 | Requests corrected, missing kinds and extra summary |
| 294 | `run-20261231T082547.204569963Z-e87a263ab2b6` | repaired | 21/21 | 2/2 | 214.095 | 1,119,075 | Missing requests and omitted recheck corrected |
| 298 | `run-20261231T082926.570954945Z-9d7474389f01` | direct | 13/13 | — | 89.825 | 450,867 | — |

## Offline checks

The stability package and 24 focused `internal/team` tests passed on the
measured revision. See the [offline regression map](hufu-pr-offline-regression.md)
for fixture boundaries. These use scripted responses and a fake GitHub CLI.

- `TestHufuPRFindingReview` exercises missing, duplicate and stale IDs, checks
  rejection before resubmission and carries the corrected decisions through
  final review. `TestHufuPRVerifierRejectsPersistentAssignmentMismatch`
  repeats the wrong ID in repair and checks that no result is accepted.
- `TestHufuPRMaskedEvidenceDescriptionsStayGuarded` and
  `TestHufuPRMaskedTextRepairKeepsCompletedWork` exercise both rejected
  integration fields and preservation of earlier work.
- `TestHufuPRCondensedCounterEvidenceReachesAcceptance` and
  `TestHufuPRCounterEvidenceStillOverLimitStopsWithReason` cover a successful
  handoff and an over-limit correction. `TestHufuPRReviewsBoundedPartsForEveryModel`
  includes multiple parts, source exhaustion and provider outage with resume.
- `TestHufuPRReviewerStringifiedUnescapedQuotesStopsSafely`,
  `TestHufuPRIntegratorStopsOnTruncatedObjectText` and
  `TestHufuPRVerifierStopsAmbiguousSubmissions` cover malformed submissions.
  `TestHufuPRVerifierConditionalRepair` and
  `TestHufuPRVerifierRepairsOnlyMissingDecisionFields` cover correctable
  omissions. These fixtures establish the response to specific failures,
  without establishing a cause for every malformed live payload.
