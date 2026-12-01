package team

import (
	"context"
	"errors"
	"slices"
)

// Keep an explicit graceful request distinct from budget/policy stops and
// wrapUpFromBlockedTask. Recovering a worker must not clear this request.
const (
	wrapUpFromGracefulRequest int32 = 3
	wrapUpFromBudgetDrain     int32 = 4
)

func (c *Coordinator) workflowDispatchDraining() bool {
	if c == nil || c.acceptanceRecovery.Load() {
		return false
	}
	state := c.wrapUp.Load()
	return state == wrapUpFromGracefulRequest || state == wrapUpFromBudgetDrain
}

func (c *Coordinator) startWorkflowBudgetDrain(reason string) {
	c.wrapUpMu.Lock()
	if c.workflowDispatchDraining() {
		c.wrapUpMu.Unlock()
		return
	}
	c.workflowBudgetDrainReason = reason
	c.wrapUp.Store(wrapUpFromBudgetDrain)
	c.wrapUpMu.Unlock()
	c.SetCurrentStage("wrapping_up")
	if c.budgetTripped.CompareAndSwap(false, true) {
		c.report(c.newEvent("budget_exceeded").withMessage(reason))
	}
}

func (c *Coordinator) budgetDrainReason() string {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	return c.workflowBudgetDrainReason
}

// workflowWrapUpReady is checked only at coordinator boundaries. Workers keep
// their normal tool, receipt and verification paths until they are terminal.
func (c *Coordinator) workflowWrapUpReady() bool {
	if !c.workflowDispatchDraining() || c.noProgressStopPending() {
		return false
	}
	w := c.phaseWorkflow
	if w == nil || !w.Enabled() || !IsValidTransition(w.State(), PhaseFailed) {
		return false
	}
	var pending []*TodoItem
	if c.taskTracker != nil {
		pending = pendingTodoItems(c.taskTracker.TodoList().Items())
	}
	if (len(pending) == 0 && w.verificationSatisfied()) || slices.ContainsFunc(pending, func(item *TodoItem) bool {
		return item.Status == TaskVerifying || item.Status == TaskInProgress && !c.worksetCollectionParked(item)
	}) {
		return false
	}
	return c.terminalSessionMgr == nil || c.terminalSessionMgr.RequireNoLeaks("") == nil
}

func (c *Coordinator) worksetCollectionParked(item *TodoItem) bool {
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	if c.parkedWorksetCollectionsRun != c.executionRunID {
		return false
	}
	return slices.ContainsFunc(c.parkedWorksetCollections, func(identity submitResultRuntimeIdentity) bool {
		return identity.TaskID == item.ID &&
			identity.DispatchID == item.DispatchID && identity.OccurrenceRevision == item.OccurrenceRevision
	})
}

// finalizeWorkflowWrapUp seals the invocation after its active work drains.
// Pending work and its phase remain available to ordinary resume.
func (c *Coordinator) finalizeWorkflowWrapUp(ctx context.Context) (string, bool) {
	if errors.Is(context.Cause(ctx), ErrInvocationStalled) || !c.workflowWrapUpReady() {
		return "", false
	}
	budget := c.wrapUp.Load() == wrapUpFromBudgetDrain
	reason := "graceful wrap-up requested before workflow verification completed"
	entry, cause := TerminalEntrySignal, "cancelled"
	if budget {
		entry, cause = TerminalEntryBudgetStop, "budget"
		reason = c.budgetDrainReason()
	}
	var items []*TodoItem
	if c.taskTracker != nil {
		items = c.taskTracker.TodoList().Items()
	}
	if !budget && len(pendingTodoItems(items)) == 0 {
		_ = c.phaseWorkflow.cancel("coordinator", "operator", reason)
	}
	c.saveCheckpoint()
	if checkpoint := c.ContinuationCheckpoint(); checkpoint != nil && (checkpoint.Status == "pending" || checkpoint.Status == "resumed") {
		c.saveContinuationCheckpoint(checkpoint.TurnCount, checkpoint.MaxTurns, reason, "aborted")
	}
	summary := c.summaryFromTodos(errors.New(reason))
	if summary == "" {
		summary = reason
	}
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: UnresolvedTaskReferences(items),
		Cancelled:       !budget,
		BudgetExceeded:  budget,
		Response:        summary,
		Reason:          reason,
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		GoalMode:        c.GoalMode(),
	})
	// Acceptance belongs to a completed workflow.
	evaluated.Acceptance = nil
	result := c.requestTerminalResult(ctx, entry, cause, false, &evaluated, nil)
	c.finishCalled.Store(true)
	c.coordinatorPolicyRepairPending.Store(false)
	return result.Response, true
}
