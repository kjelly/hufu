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
func runLifecycleAttempts(ctx context.Context, tasks []*team.TodoItem, events []IndexedEvent, runID string) ([]WorkerAttemptView, error) {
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
	views := make([]WorkerAttemptView, 0, len(attempts))
	for index, attempt := range attempts {
		view := attempt.view
		// A request_agent child run over the runtime transport starts twice
		// with one dispatch identity: when it is delegated and when its
		// executor admits it. The worker hub keeps both rows because a receipt
		// cannot be credited to either; the second start of a dispatch that
		// was still open is the same attempt here, as it is in the receipts.
		if index+1 < len(attempts) && !isTerminalWorkerStatus(attempt.lifecycleStatus) {
			next := attempts[index+1].view
			if next.TaskID == view.TaskID && next.Attempt == view.Attempt && next.OccurrenceAttempt == view.OccurrenceAttempt {
				continue
			}
		}
		// The worker hub labels the latest attempt with the task's current
		// status and lets a later occurrence that never dispatched (a retry
		// reset, then a skip) end it. Here the attempt keeps the outcome the
		// lifecycle of its own occurrence recorded.
		if isTerminalWorkerStatus(attempt.lifecycleStatus) || attempt.superseded {
			view.TaskStatus, view.FailureClass = string(attempt.lifecycleStatus), attempt.failureClass
		}
		views = append(views, view)
	}
	return views, nil
}

// receiptlessAttempts returns the lifecycle attempts of item in the run that
// no persisted execution receipt covers, in dispatch order. A receipt covers
// one attempt: when a dispatch number is reused after an attempt ended, the
// receipt belongs to the latest attempt it matches and the earlier one stays
// receiptless.
func receiptlessAttempts(item *team.TodoItem, runID string, views []WorkerAttemptView) []WorkerAttemptView {
	var own []WorkerAttemptView
	for _, view := range views {
		if view.TaskID == item.ID && view.InvocationRunID == runID {
			own = append(own, view)
		}
	}
	covered := make([]bool, len(own))
	for _, receipt := range item.ExecutionReceipts {
		if receipt.RunID != runID || receipt.TaskID != item.ID {
			continue
		}
		for index := len(own) - 1; index >= 0; index-- {
			if !covered[index] && receipt.Attempt == own[index].Attempt &&
				(receipt.OccurrenceAttempt == 0 || receipt.OccurrenceAttempt == own[index].OccurrenceAttempt) {
				covered[index] = true
				break
			}
		}
	}
	var out []WorkerAttemptView
	for index, view := range own {
		if !covered[index] {
			out = append(out, view)
		}
	}
	return out
}

// summarizeAttempts counts the run's attempts: every persisted receipt plus
// every lifecycle attempt without one. A receipt fails on a non-zero exit
// code; an attempt without a receipt fails when its lifecycle ended in error
// or blocked.
func summarizeAttempts(tasks []*team.TodoItem, runID string, views []WorkerAttemptView) AttemptSummary {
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
		for _, view := range receiptlessAttempts(item, runID, views) {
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
func appendReceiptlessAttempts(data *TaskData, item *team.TodoItem, query InspectQuery, views []WorkerAttemptView) {
	for _, view := range receiptlessAttempts(item, query.RunID, views) {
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
