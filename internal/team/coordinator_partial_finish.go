package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"charm.land/fantasy"
)

func (t *finishTool) finishWorkflow(ctx context.Context, acknowledged bool) (fantasy.ToolResponse, bool, error) {
	if summary, finished := t.coordinator.finalizeWorkflowWrapUp(ctx); finished {
		return fantasy.NewTextResponse("FINISHED:" + summary), true, nil
	}
	w := t.coordinator.phaseWorkflow
	if w == nil {
		return fantasy.ToolResponse{}, false, nil
	}
	if acknowledged && w.State() == PhaseFailed {
		response, err := t.finishFailedWorkflow(ctx)
		return response, true, err
	}
	if err := w.requireFinished(); err != nil {
		return fantasy.NewTextErrorResponse("cannot finish: " + err.Error()), true, nil
	}
	return fantasy.ToolResponse{}, false, nil
}

// Acknowledging a failed workflow terminates through the canonical partial
// path. It cannot reopen dispatch, render an unaudited report, or run rollback.
func (t *finishTool) finishFailedWorkflow(ctx context.Context) (fantasy.ToolResponse, error) {
	c := t.coordinator
	items := c.taskTracker.TodoList().Items()
	if pending := pendingTodoItems(items); len(pending) > 0 {
		return fantasy.NewTextErrorResponse("cannot finish while worker tasks are unresolved or still running:\n" + formatPendingTasks(pending)), nil
	}
	if c.terminalSessionMgr != nil {
		if err := c.terminalSessionMgr.RequireNoLeaks(""); err != nil {
			return fantasy.NewTextErrorResponse("cannot finish while terminal sessions remain unresolved: " + err.Error()), nil
		}
	}
	c.SetWrapUp()
	c.acceptanceRecovery.Store(false)
	const reason = "workflow failed; ending with an acknowledged partial result"
	response := c.failedWorkflowResponse(ctx, reason, items)
	acceptance, acceptanceErr := c.runAcceptance(ctx, response)
	if acceptanceErr != nil {
		response += "\n\nAcceptance failed: " + acceptanceErr.Error()
	}
	if _, err := c.buildEvidenceManifest(ctx, false); err != nil {
		c.report(c.newEvent("error").withMessage("partial evidence manifest generation failed: " + err.Error()))
	}
	if err := c.finalizeEvidenceManifest(ctx, acceptance); err != nil {
		c.report(c.newEvent("error").withMessage("partial evidence manifest finalization failed: " + err.Error()))
	}
	state := AcceptanceNotConfigured
	if acceptance != nil {
		state = acceptance.State
	}
	unresolved := UnresolvedTaskReferences(items)
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: unresolved, Acceptance: state, Reason: reason, RunFailed: len(unresolved) == 0,
		Response: response, Stats: SummarizeRunStats(items), Metrics: c.Metrics(), GoalMode: c.GoalMode(),
	})
	// Preserve the evaluator's cancelled/blocked outcomes. A structural failure
	// with no unresolved task is still a run failure, never a completed claim.
	evaluated.Acceptance = acceptance
	c.lastEvidenceManifestMu.RLock()
	evaluated.EvidenceManifest = c.lastEvidenceManifest
	c.lastEvidenceManifestMu.RUnlock()
	if response, stop := t.prepareTerminalFinish(ctx, true, &evaluated, acceptance); stop {
		return response, nil
	}
	c.finishCalled.Store(true)
	c.coordinatorPolicyRepairPending.Store(false)
	return t.modelCompletionResponse(response), nil
}

// A downstream failure does not invalidate a complete, verified workset.
// Retain the ordinary failure detail and render only through the existing
// workset verifier, which refuses incomplete or stale evidence.
func (c *Coordinator) verifiedWorksetFailureResponse(ctx context.Context, reason string, items []*TodoItem) string {
	if ctx.Err() != nil || c.phaseWorkflow == nil || c.phaseWorkflow.State() != PhaseFailed {
		return ""
	}
	failed := failedTodoItems(items)
	contract, err := c.configuredFinalReportWorkset()
	if err != nil || contract == nil || len(failed) == 0 {
		return ""
	}
	report, err := c.renderFinalReportWorkset(ctx, contract)
	if err != nil || ctx.Err() != nil {
		return ""
	}
	return fmt.Sprintf("The run stopped early (%s).\n\n%s\n\n%s", reason, formatFailedTasks(failed), strings.TrimSpace(report))
}

func (c *Coordinator) failedWorkflowResponse(ctx context.Context, reason string, items []*TodoItem) string {
	if response := c.verifiedWorksetFailureResponse(ctx, reason, items); response != "" {
		return response
	}
	return c.summaryFromTodos(errors.New(reason))
}
