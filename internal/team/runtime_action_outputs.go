package team

import (
	"context"
	"fmt"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

// failRuntimeAction records a structured action failure on the todo, in the
// failure journal, and on the action lifecycle stream, and returns err.
func (c *Coordinator) failRuntimeAction(task TaskDef, todoID, actionID string, startedAt time.Time, err error) error {
	runtimeErr := c.phaseWorkflow.actionExecutionError(task, err)
	runtimeErr.ReceiptID = actionID
	_ = c.taskTracker.TodoList().SetRuntimeError(todoID, &runtimeErr)
	class := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err})
	c.PersistFailureWithClass(task.Agent, task.Goal, todoID, c.FailureDetail(err, FailureSourceError), RetryNone, class)
	c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
	return err
}

// canonicalizeRuntimeActionOutputs validates a provider's outputs before any
// declared artifact is ingested or a workset projection is written, so a
// rejected result leaves no ingested artifact or current-workset.json behind.
func (c *Coordinator) canonicalizeRuntimeActionOutputs(task TaskDef, todoID, actionID string, startedAt time.Time, result ActionResult) (map[string]any, string, error) {
	outputs, hash, err := CanonicalizeRuntimeOutputs(result.Outputs)
	if err != nil {
		return nil, "", fmt.Errorf("canonicalize structured action outputs: %w", c.failRuntimeAction(task, todoID, actionID, startedAt, err))
	}
	if err := c.validateCatalogActionOutputs(task, outputs); err != nil {
		return nil, "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	return outputs, hash, nil
}

// completeRuntimeAction publishes and verifies native results. A reconciled
// action can enter here without invoking its provider or dispatching again.
func (c *Coordinator) completeRuntimeAction(ctx context.Context, task TaskDef, actionEnv ActionEnvironment, startedAt time.Time, rawResult any, actionResult ActionResult) (string, error) {
	todoID, attempt := actionEnv.TaskID, actionEnv.Attempt
	actionID, actionRoot := actionEnv.ActionInvocationID, actionEnv.Workspace
	runtimeOutputs, runtimeOutputsHash, err := c.canonicalizeRuntimeActionOutputs(task, todoID, actionID, startedAt, actionResult)
	if err != nil {
		return "", err
	}
	declaredArtifacts := append([]ArtifactRef(nil), actionResult.Artifacts...)
	providerArtifacts, err := c.ingestActionProviderArtifacts(ctx, actionRoot, task, todoID, attempt, declaredArtifacts)
	if err != nil {
		return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	actionResult.Artifacts = providerArtifacts
	if err := c.publishRuntimeWorksetProjection(actionRoot, actionID, declaredArtifacts, providerArtifacts); err != nil {
		return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	runtimeMedia, err := c.publishPendingMCPActionMedia(ctx, actionEnv, actionResult.mcpMedia)
	if err != nil {
		return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	providerArtifacts = append(providerArtifacts, runtimeMedia.artifacts()...)
	actionResult.Artifacts = providerArtifacts
	output := actionResultDisplay(rawResult, actionResult)
	typedResult := &TaskResult{
		TaskID: todoID, Agent: task.Agent, Attempt: attempt, Status: TaskResultStatusSuccess,
		Summary: output, Details: output, Source: "runtime", Artifacts: providerArtifacts,
		RuntimeOutputs: runtimeOutputs, RuntimeOutputsHash: runtimeOutputsHash, Confidence: 1,
		RuntimeMedia:       runtimeMedia,
		RunInputSnapshotID: task.RunInputSnapshotID, RunInputSnapshotHash: task.RunInputSnapshotHash,
		MaterializedActionPayloadHash: task.MaterializedActionPayloadHash, BoundInputs: cloneStringMap(task.BoundInputs),
	}
	if task.Verify != "" || task.VerifySpec != nil {
		if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskVerifying, "running objective verification", output, nil); err != nil {
			c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
			return "", fmt.Errorf("enter structured action verification: %w", err)
		}
		verification, verifyErr := c.verifyTaskDeliverableWithSpecAndResult(ctx, nil, task, nil, typedResult)
		if verification != nil {
			if verifyErr != nil {
				// Keep bounded provider diagnostics with failed objective evidence,
				// so an authorized upstream repair can address the rejected output.
				verification.Stderr += "\n" + preflightFailureEvidence(output)
			}
			_ = c.taskTracker.TodoList().SetVerificationResult(todoID, verification)
		}
		if verifyErr != nil {
			err := fmt.Errorf("structured action verification failed: %w", verifyErr)
			c.PersistFailure(task.Agent, task.Goal, todoID, c.FailureDetail(err, FailureSourceError))
			c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
			return "", err
		}
	}
	if preflightErr := c.preflightActionAcceptance(todoID, runtimeOutputs); preflightErr != nil {
		err := fmt.Errorf("structured action verification failed: %w", preflightErr)
		runtimeErr := c.phaseWorkflow.actionExecutionError(task, err)
		runtimeErr.Evidence = append(runtimeErr.Evidence, preflightFailureEvidence(output))
		_ = c.taskTracker.TodoList().SetRuntimeError(todoID, &runtimeErr)
		c.PersistFailure(task.Agent, task.Goal, todoID, c.FailureDetail(err, FailureSourceError))
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
		return "", err
	}
	c.storeSubmittedTaskResult(todoID, typedResult)
	if item := c.todoItemByID(todoID); item != nil {
		c.emitArtifactEvents(item)
	}
	if err := c.persistSuccessfulCoordinatorTaskReceipt(todoID, task.Agent, attempt, startedAt, output, actionID); err != nil {
		runtimeErr := c.phaseWorkflow.actionExecutionError(task, err)
		_ = c.taskTracker.TodoList().SetRuntimeError(todoID, &runtimeErr)
		c.PersistFailure(task.Agent, task.Goal, todoID, c.FailureDetail(err, FailureSourceError))
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
		return "", fmt.Errorf("persist structured action receipt: %w", err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskDone, utils.TruncateRunes(output, summaryMaxRunes), output, nil); err != nil {
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
		return "", fmt.Errorf("mark structured action done: %w", err)
	}
	c.recordTerminalTypedTaskResult(todoID)
	c.reconcileTaskStatusProjection()
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("done").withAgent(task.Agent).withOutput(output).withMessage("structured action completed").withTodoID(todoID))
	c.emitRuntimeActionEvent("action_completed", task, todoID, actionID, "success", startedAt, time.Now().UTC(), output, nil, providerArtifacts)
	return output, nil
}
