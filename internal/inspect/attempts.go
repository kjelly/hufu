package inspect

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/team"
)

// Attempt receipt states. An attempt is one dispatch of a task: the runtime
// marks its start with a task_started event carrying dispatch_attempt. An
// execution receipt is evidence an executor adds once the attempt produced a
// result; a native action that fails before producing one (and any attempt
// still running) has a lifecycle record but no receipt. Run, task, worker and
// trace projections all count that attempt, so the receipt state says which
// evidence backs it instead of dropping it from the total.
const (
	AttemptReceiptRecorded    = "recorded"
	AttemptReceiptUnavailable = "unavailable"
)

// runLifecycleAttempts projects the selected run's dispatch attempts from its
// lifecycle events with the worker hub's projection, so both agree on what an
// attempt is. It is run scoped: a derived branch still reports the attempts of
// a run it inherited, which the worker hub hides behind the fork boundary.
func runLifecycleAttempts(ctx context.Context, tasks []*team.TodoItem, events []IndexedEvent, runID string) ([]lifecycleAttempt, error) {
	if ctx == nil {
		// Status callers may run without a command context.
		ctx = context.Background()
	}
	scoped := make([]IndexedEvent, 0, len(events))
	for _, indexed := range events {
		if indexed.Event.RunID == runID && indexed.Event.Type != string(team.EventDerivedForkCreated) {
			scoped = append(scoped, indexed)
		}
	}
	attempts, err := projectLifecycleAttempts(ctx, tasks, scoped, time.Time{})
	if err != nil {
		return nil, err
	}
	attempts = slices.DeleteFunc(attempts, func(attempt lifecycleAttempt) bool { return attempt.view.InvocationRunID != runID })
	out := make([]lifecycleAttempt, 0, len(attempts))
	for index, attempt := range attempts {
		ended := attempt.closed || isTerminalWorkerStatus(attempt.lifecycleStatus)
		// A request_agent child run over the runtime transport starts twice
		// with one dispatch identity: when it is delegated and when its
		// executor admits it, an in_progress to in_progress commit. The
		// worker hub keeps both rows because a receipt cannot be credited to
		// either; here the second start of a dispatch that was still in
		// progress is the same attempt, as it is in the receipts. A start
		// from any other status (after a reset, a failure, or an approved
		// plan) launches a separate execution and is a new attempt.
		if index+1 < len(attempts) && !attempt.closed && attempt.lifecycleStatus == team.TaskInProgress {
			next := attempts[index+1].view
			if next.TaskID == attempt.view.TaskID && next.Attempt == attempt.view.Attempt && next.OccurrenceAttempt == attempt.view.OccurrenceAttempt {
				continue
			}
		}
		// The worker hub labels the latest attempt with the task's current
		// status, which a reset moves back to pending and a later occurrence
		// can end without dispatching. Here an attempt that ended keeps the
		// outcome its own dispatch recorded.
		if ended {
			attempt.view.TaskStatus, attempt.view.FailureClass = string(attempt.lifecycleStatus), attempt.failureClass
		}
		// Likewise the hub takes the target from any receipt with the
		// attempt's dispatch number, which can be an earlier dispatch's.
		attempt.view.ExecutionTarget = attempt.target
		out = append(out, attempt)
	}
	return out, nil
}

// receiptlessAttempts returns the lifecycle attempts of item in the run that
// no persisted execution receipt covers, in dispatch order. A receipt covers
// one attempt with its dispatch number: the last one whose events recorded
// it, otherwise the latest one that did not start with it already recorded. So a dispatch number reused after a reset or a failure
// leaves the other dispatch receiptless, including an earlier dispatch whose
// receipt a redispatch of the same model execution replaced.
func receiptlessAttempts(item *team.TodoItem, runID string, attempts []lifecycleAttempt) []WorkerAttemptView {
	var own []lifecycleAttempt
	for _, attempt := range attempts {
		if attempt.view.TaskID == item.ID && attempt.view.InvocationRunID == runID {
			own = append(own, attempt)
		}
	}
	covered := make([]bool, len(own))
	for _, receipt := range item.ExecutionReceipts {
		if receipt.RunID != runID || receipt.TaskID != item.ID {
			continue
		}
		key := attemptReceiptKey(receipt.RunID, receipt.TaskID, receipt.Attempt, receipt.ModelExecutionID)
		matches := func(attempt lifecycleAttempt) bool {
			return receipt.Attempt == attempt.view.Attempt &&
				(receipt.OccurrenceAttempt == 0 || receipt.OccurrenceAttempt == attempt.view.OccurrenceAttempt)
		}
		// One dispatch can record several receipts (judge candidates), so
		// the attempt that recorded this one may already be covered.
		owner := -1
		for index, attempt := range own {
			if attempt.ownReceipts[key] && matches(attempt) {
				owner = index
			}
		}
		for index := len(own) - 1; owner < 0 && index >= 0; index-- {
			_, prior := own[index].priorReceipts[key]
			if !covered[index] && !prior && matches(own[index]) {
				owner = index
			}
		}
		if owner >= 0 {
			covered[owner] = true
		}
	}
	var out []WorkerAttemptView
	for index, attempt := range own {
		if !covered[index] {
			out = append(out, attempt.view)
		}
	}
	return out
}

// summarizeAttempts counts the run's attempts: every persisted receipt plus
// every lifecycle attempt without one. A receipt fails on a non-zero exit
// code; an attempt without a receipt fails when its lifecycle ended in error
// or blocked.
func summarizeAttempts(tasks []*team.TodoItem, runID string, attempts []lifecycleAttempt) AttemptSummary {
	var summary AttemptSummary
	for _, item := range tasks {
		if item == nil {
			continue
		}
		for _, receipt := range item.ExecutionReceipts {
			if receipt.RunID != runID || receipt.TaskID != item.ID {
				continue
			}
			summary.Total++
			if receipt.ExitCode != nil && *receipt.ExitCode != 0 {
				summary.Failed++
			}
		}
		for _, view := range receiptlessAttempts(item, runID, attempts) {
			summary.Total++
			summary.WithoutReceipt++
			if isFailedWorkerStatus(team.TaskStatus(view.TaskStatus)) {
				summary.Failed++
			}
		}
	}
	return summary
}

// appendReceiptlessAttempts adds the task's attempts that have no receipt to
// its receipt-backed ones. Receipt fields stay empty for them: the lifecycle
// status and failure class are the evidence that exists.
func appendReceiptlessAttempts(data *TaskData, item *team.TodoItem, query InspectQuery, attempts []lifecycleAttempt) {
	for _, view := range receiptlessAttempts(item, query.RunID, attempts) {
		if query.Attempt > 0 && view.Attempt != query.Attempt {
			continue
		}
		data.Attempts = append(data.Attempts, AttemptData{
			Attempt: view.Attempt, Receipt: AttemptReceiptUnavailable, Status: view.TaskStatus, FailureClass: view.FailureClass,
			ExecutionTarget: view.ExecutionTarget, VerificationStatus: "unavailable",
		})
	}
	slices.SortStableFunc(data.Attempts, func(left, right AttemptData) int { return cmp.Compare(left.Attempt, right.Attempt) })
}
