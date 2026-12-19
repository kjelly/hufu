package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"charm.land/fantasy"
)

const (
	workStopToolLoop = "tool_loop"
	// workStopReportIncomplete marks read-only work whose final report is
	// still cut short or empty after any bounded continuation.
	workStopReportIncomplete = "report_incomplete"
)

// terminalReportMissing reports whether the last step ended without a tool
// call and without a usable report: cut short by the provider or with no
// text. Fantasy's response falls back to earlier narration, so only the
// terminal step shows whether the report itself was delivered.
func terminalReportMissing(steps []fantasy.StepResult) bool {
	if !stalledWithoutToolCall(steps) {
		return false
	}
	last := steps[len(steps)-1]
	return abnormalFinish(last.FinishReason) || strings.TrimSpace(last.Content.Text()) == ""
}

// abnormalFinish reports whether the provider ended a step before the model
// could finish it: at the output limit, stopped by a content filter, with an
// error finish reason or with a finish reason it did not recognize. Fantasy
// warns on these stream finishes because the text may be incomplete, so
// text that ends this way is a fragment even when it is not empty.
func abnormalFinish(finish fantasy.FinishReason) bool {
	switch finish {
	case fantasy.FinishReasonLength, fantasy.FinishReasonContentFilter, fantasy.FinishReasonError, fantasy.FinishReasonUnknown:
		return true
	}
	return false
}

// A data-only collection may describe already performed work; it cannot make
// an unsafe operation replayable or complete a closed execution sequence.
func collectableToolLoop(ctx context.Context, err error, task TaskDef, dispositions *attemptToolDispositions) bool {
	loop, ok := errors.AsType[*toolLoopError](err)
	if !ok || loop.FailureClassOverride() != FailureExecution || ctx.Err() != nil ||
		len(task.Execution.ToolSequence) != 0 || task.PlanFirst && task.PlanID == "" ||
		(task.SideEffect != SideEffectNone && task.SideEffect != SideEffectBrowserInteraction) {
		return false
	}
	for _, disposition := range dispositions.snapshot() {
		if disposition.Kind == ToolExecutionPolicyDenied || disposition.Kind == ToolExecutionGuardDenied ||
			disposition.Kind == ToolExecutionCancelled || disposition.Kind == ToolExecutionBudgetExceeded {
			return false
		}
	}
	return true
}

// stoppedWorkStatuses lists the statuses a collection may claim for stopped
// work, or nil when the work returned normally. An incomplete report never
// completed the assigned process, so it cannot claim completed_with_gaps.
func stoppedWorkStatuses(stopReason string, runtimeCompletes bool) []string {
	statuses := []string{TaskResultStatusPartial, TaskResultStatusBlocked, TaskResultStatusFailed}
	switch stopReason {
	case workStopToolLoop:
		if !runtimeCompletes {
			return append(statuses, TaskResultStatusCompletedWithGaps)
		}
		return statuses
	case workStopReportIncomplete:
		return statuses
	default:
		return nil
	}
}

func validateStoppedWorkClaims(work *resultCollectionWork, input SubmitResultInput, runtimeCompletes bool) error {
	statuses := stoppedWorkStatuses(work.StopReason, runtimeCompletes)
	if statuses == nil || slices.Contains(statuses, input.Status) {
		return nil
	}
	stopped := "work stopped at a tool loop"
	if work.StopReason == workStopReportIncomplete {
		stopped = "work returned an incomplete report"
	}
	return rejectLocalResult(RepairFailureInvalidSchema, fmt.Errorf(
		"%s; preserve that limitation and use %s", stopped, strings.Join(statuses, ", ")))
}
