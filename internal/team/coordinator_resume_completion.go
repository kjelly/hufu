package team

import (
	"context"
	"errors"
	"fmt"
)

func (c *Coordinator) resumeInvocationTasks(ctx context.Context, prompt string, newWorkflowCycle bool) (string, bool, error) {
	resumed, resumeErr := c.ResumeInterruptedTasks(ctx)
	if cause := context.Cause(ctx); cause != nil {
		return "", true, c.finalizePublicInvocationFailureError(cause)
	}
	if errors.Is(resumeErr, errCoordinatorFatal) || resumeErr != nil && localResultRejectionReason(resumeErr) == RepairFailureCommit {
		return "", true, c.finalizePublicInvocationFailureError(resumeErr)
	}
	if response, stopped := c.finalizeWorkflowWrapUp(ctx); stopped {
		return response, true, runCompletionError(c.LastRunResult())
	}
	if _, explicit := ctx.Value(resultOnlyRepairKey{}).(string); explicit && resumeErr != nil {
		return "", true, c.finalizePublicInvocationFailureError(resumeErr)
	}
	if _, explicit := ctx.Value(resultOnlyRepairKey{}).(string); explicit && len(UnresolvedTaskReferences(c.taskTracker.TodoList().Items())) > 0 {
		return "", true, c.finalizePublicInvocationFailureError(fmt.Errorf("result-only recovery left other unresolved tasks; inspect their state before ordinary resume"))
	}
	if resumeErr != nil {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("resume: re-drove %d interrupted task(s), with errors: %v", resumed, resumeErr)))
	} else if resumed > 0 {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("resume: re-drove %d interrupted task(s) from checkpoint", resumed)))
	}
	if response, stopped := c.finalizeOperatorBlockedResume(ctx, prompt, newWorkflowCycle); stopped {
		return response, true, runCompletionError(c.LastRunResult())
	}
	c.continuationResume = nil
	return c.completeResumedWorksetReport(ctx)
}

func (c *Coordinator) deliverVerifiedWorksetOnResume(ctx context.Context) (string, error) {
	if cause := context.Cause(ctx); cause != nil {
		return "", c.finalizePublicInvocationFailureError(cause)
	}
	c.reconcileTaskStatusProjection()
	report, finished, err := c.completeResumedWorksetReport(ctx)
	if finished || err != nil {
		return report, err
	}
	if cause := context.Cause(ctx); cause != nil {
		return "", c.finalizePublicInvocationFailureError(cause)
	}
	return "", c.finalizePublicInvocationFailureError(fmt.Errorf("%w: no completed report", errWorksetReportDelivery))
}

func (c *Coordinator) completeResumedWorksetReport(ctx context.Context) (string, bool, error) {
	if report, handled, err := c.finalizeCompletedWorksetReport(ctx); err != nil {
		return "", true, c.finalizePublicInvocationFailureError(err)
	} else if handled {
		if err := c.checkWorksetReportCommit(); err != nil {
			return "", true, err
		}
		c.addSessionAssistantMessage(report)
		c.persistSessionRounds()
		c.finalizeNormalCompletion()
		c.report(c.newEvent("done").withMessage("verified workset finalized").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
		c.SetCurrentStage("idle")
		if result := c.LastRunResult(); result != nil && !IsRunOutcomeSuccess(result.Outcome) {
			return report, true, runCompletionError(result)
		}
		return report, true, nil
	}
	return "", false, nil
}

// finalizeOperatorBlockedResume closes failed recovery before coordinator
// generation when every remaining task explicitly requires operator action.
// Retryable work and tasks eligible for model replanning retain their normal
// continuation path. Completed task results and original receipts stay intact.
func (c *Coordinator) finalizeOperatorBlockedResume(ctx context.Context, prompt string, newWorkflowCycle bool) (string, bool) {
	if ctx.Err() != nil || c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return "", false
	}
	unresolved := UnresolvedTaskReferences(c.taskTracker.TodoList().Items())
	if len(unresolved) == 0 {
		return "", false
	}
	for _, item := range unresolved {
		if item.Status != string(TaskBlocked) || item.RetryDisposition != NeedsHuman {
			return "", false
		}
	}
	c.continuationResume = nil
	if !newWorkflowCycle {
		c.addSessionUserMessage(prompt)
	}
	response := c.finalizeTerminalUnresolvedRun(ctx)
	c.addSessionAssistantMessage(response)
	c.persistSessionRounds()
	c.finalizeNormalCompletion()
	c.report(c.newEvent("done").withMessage("resume requires operator review").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
	c.SetCurrentStage("idle")
	return response, true
}
