---
name: hufu-retro
description: Investigate why a Hufu workflow failed again after a claimed fix, a review missed the same defect class, or an agent repeated a mistake. Use for retrospectives and prevention proposals, including repeated CI omissions. For a first invocation failure start with hufu-diagnose-invocation.
---

# Hufu retrospective

Default to a read-only assessment. Work from the requested session, diff or
failure and relevant repository history. Keep diagnostics redacted. For live
invocation evidence use the public interfaces and access limits in
[hufu-diagnose-invocation](../hufu-diagnose-invocation/SKILL.md). A retrospective
does not authorize edits, retries, external writes or a new model run.

## Establish what escaped

1. Pin the trigger, observed outcome and expected behavior. For a workflow,
   locate the first divergence among durable tool work, accepted result and
   final acceptance using the [fix evidence workflow](../../../docs/reference/fix-evidence.md).
2. Use `git log -- <paths>` or `git log -S'<symbol>' -- <paths>` to locate the
   earlier change. Inspect its implementation **and tests** with `git show <sha>`.
   Compare the old acceptance claim with the failing version and actual inputs.
   Check whether the fix was present and whether the requirement changed.
3. Identify the smallest counterexample the earlier checks allowed. Classify it
   as a demonstrated regression, an uncovered sibling case, a changed requirement
   or unresolved. Cite the evidence that distinguishes them. Similar messages
   alone cannot establish a shared cause or who introduced it. If history is
   unavailable, name the missing evidence and keep the conclusion provisional.

## Choose a prevention measure

Inspect the existing check and its actual invocation in mise or CI first.
Prefer repairing a skipped or ineffective check over adding another one.

| Evidence | Suggested prevention |
| --- | --- |
| A package escaped one validation command | Compare discovered packages with each command's selection. See `fe900ab1` and `scripts/agent_teams_packages_test.py`. |
| A retry test starts with repair history already populated | Exercise the first repair from worker evidence and compare a later repair. See `193f8085` and `3c4c3fab`. |
| Replay keeps a field cleared by a live transition | Compare the resulting state after the same transitions through both paths. Include a sparse update that must retain evidence. See `e2cb072e`. |
| A rule is enforced correctly but blocks the requested outcome | Trace who needs the rule and where it belongs before changing validation. Compare `5b546657` and `b2553780`. |
| Each new rejection reason needs its own repair extension | Decide the disposition when the validation rule is added, and record it in the [rejection table](../../../docs/adr/0006-pinned-result-repair.md#rejection-dispositions). See `8465e0f7` and `1cfd3da1`. |
| The first submission breaks a limit the runtime already knew | Assert on the first provider request: lengths, required keys, allowed values and assigned IDs. See `02813a48`, `3af6bb1f` and `b445f78d`. |
| A redaction fix for one direction breaks the other | Add a kept case and a masked case together and avoid reading the surrounding text. See `afc4b209` and `905f9e4a`. |
| A prompt or setting fix reached one role only | List every role that submits the same kind of field and test them in one loop. Compare `4d30dd68` with `2a45b02c`, and see `2e274c30`. |
| A model call ended on its output limit and the output was still used | Check each path that calls a model for the length stop. See `2f7360a5` and `3c4c3fab`. |
| A preflight check disagrees with the real startup | Call the startup check from the preflight. See `49971207` and `3d32370b`. |

## Count by failure class

Before a third fix within two weeks, follow the
[counting rule](../../../docs/reference/fix-evidence.md#counting-recurring-fixes)
and review the design. Include sibling roles and shared validators in the
search. For example, filtering on `^fix` misses `8465e0f7` (#418) and both
changes to `internal/team/result_masked_text_repair.go` in the 2026-12-16
through 2026-12-29 window (#341 and #437). Inspect each change before deciding
whether it corrected the same defect or introduced a new requirement.
Reversals within one PR also warrant a design review.

Use these as examples. Verify current behavior before reporting a defect.
For repeated decisions in several paths, identify the canonical owner and
propose a shared transition if semantics agree. For a judgment or navigation
gap, put the decision or pointer where the next agent will need it.

## Close the loop

Rank proposals by impact. For each, give the prior evidence, missed condition,
smallest durable change, and the check that would reject the bad case while
accepting a valid neighbor. Distinguish proposed measures from verified ones.
If nothing escaped, explain why and avoid adding a rule.

When the task also calls for implementation, carry the counterexample into the
existing fix workflow. For runtime changes follow
[harden-hufu-runtime](../harden-hufu-runtime/SKILL.md), reusing this analysis.
Report what failed before and passed after, where the check runs, and any
remaining live acceptance gap.
