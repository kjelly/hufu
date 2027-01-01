package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/kjelly/hufu/internal/tools"
)

// TargetedRecoveryAction identifies an operator-requested recovery operation.
type TargetedRecoveryAction string

const (
	TargetedRecoveryReconcile TargetedRecoveryAction = "reconcile"
	TargetedRecoveryRetry     TargetedRecoveryAction = "retry"
)

// TargetedRecoveryReport is the bounded, machine-readable result of a
// reconcile or retry operation. The task and run outcome are projections of
// the canonical task/event state; callers must not infer success from prose.
type TargetedRecoveryReport struct {
	Action        TargetedRecoveryAction `json:"action"`
	TaskID        string                 `json:"task_id"`
	Status        TaskStatus             `json:"status,omitzero"`
	RecoveryState string                 `json:"recovery_state,omitzero"`
	Retries       int                    `json:"retries,omitzero"`
	Detail        string                 `json:"detail,omitzero"`
	RunID         string                 `json:"run_id,omitzero"`
	RunOutcome    RunOutcome             `json:"run_outcome,omitzero"`
}

// ReconcileTask runs the task's declared read-only reconciliation or
// verification contract without redispatching the worker. A completed
// reconciliation is promoted to done only after any affected acceptance
// criteria are revalidated through the canonical transition path.
func (c *Coordinator) ReconcileTask(ctx context.Context, taskID string) (TargetedRecoveryReport, error) {
	return c.runTargetedRecovery(ctx, taskID, TargetedRecoveryReconcile)
}

// RetryTask explicitly retries one terminal task. The centralized repair
// controller decides whether the task is replayable and the event-first reset
// boundary is committed before the worker can run again.
func (c *Coordinator) RetryTask(ctx context.Context, taskID string) (TargetedRecoveryReport, error) {
	return c.runTargetedRecovery(ctx, taskID, TargetedRecoveryRetry)
}

func (c *Coordinator) runTargetedRecovery(ctx context.Context, taskID string, action TargetedRecoveryAction) (TargetedRecoveryReport, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return TargetedRecoveryReport{Action: action}, fmt.Errorf("task id is required")
	}
	if action != TargetedRecoveryReconcile && action != TargetedRecoveryRetry {
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, fmt.Errorf("unsupported targeted recovery action %q", action)
	}
	if c == nil {
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, fmt.Errorf("coordinator is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if tools.OperationPolicyEnabled(ctx) || c.operationMode() == operationEnforce {
		ctx = context.WithValue(ctx, operationRecoveryKey{}, taskID)
	}
	invocationCtx, end, err := c.beginAdmittedPublicInvocation(ctx, func() error {
		if item := c.todoItemByID(taskID); item != nil {
			return c.requireLegacyRecoveryOwnership(ctx, item)
		}
		return nil
	})
	if err != nil {
		return c.targetedRecoveryReport(action, taskID, nil), err
	}
	defer end()

	if err := c.checkRunAdmission(); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	if err := c.admitWorkspaceVersion(invocationCtx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	if err := c.ValidateWorkspaceIsolation(); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	if err := c.ValidateResourceLocks(invocationCtx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	if err := c.ValidateRequiredResourceLocks(invocationCtx, c.projectDir); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	if err := c.resolveRecoveryRunInputs(invocationCtx, taskID); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}
	c.resetRoundState()
	c.reconcileTaskStatusProjection()
	c.initTaskJournal()
	c.ResumeContinuationCheckpoint()
	if err := c.reconcileAttemptWorlds(invocationCtx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
	}

	item := c.todoItemByID(taskID)
	if item == nil {
		return c.finishTargetedRecovery(invocationCtx, action, taskID, fmt.Errorf("task %s not found", taskID))
	}
	if err := c.requireLegacyRecoveryOwnership(invocationCtx, item); err != nil {
		return c.finishTargetedRecovery(invocationCtx, action, taskID, err)
	}
	// Decide replay eligibility before opening a provider execution boundary.
	// A persisted replan/reconcile/human disposition is a deterministic
	// preflight denial and must not start a provider proxy as a side effect of
	// an operator selecting the wrong recovery command.
	if action == TargetedRecoveryRetry {
		if err := validateTargetedRetry(item, c.RepairController()); err != nil {
			return c.finishTargetedRecovery(invocationCtx, action, taskID, err)
		}
		// A deterministic in-process override is an execution seam, not a
		// provider request. Retrying it must retain the normal recovery lifecycle
		// without requiring an unrelated provider proxy to start.
		if c.workerAgentOverride == nil {
			if err := c.startProviderExecutionBoundary(invocationCtx); err != nil {
				c.finalizePublicInvocationFailure(err)
				return TargetedRecoveryReport{Action: action, TaskID: taskID}, err
			}
		}
	}

	var operationErr error
	switch action {
	case TargetedRecoveryReconcile:
		operationErr = c.reconcileTaskForOperator(invocationCtx, item)
	case TargetedRecoveryRetry:
		operationErr = c.retryTaskForOperator(invocationCtx, item)
	}
	return c.finishTargetedRecovery(invocationCtx, action, taskID, operationErr)
}

func (c *Coordinator) resolveRecoveryRunInputs(ctx context.Context, taskID string) error {
	item := c.todoItemByID(taskID)
	if item == nil {
		return fmt.Errorf("recovery task %s not found", taskID)
	}
	var frozen *RunInputSnapshot
	c.viewSessionData(func(session *SessionData) {
		for i := range session.RunInputSnapshots {
			if session.RunInputSnapshots[i].ID == item.RunInputSnapshotID {
				frozen = CloneRunInputSnapshot(&session.RunInputSnapshots[i])
				break
			}
		}
	})
	c.mu.RLock()
	assignments := cloneRunInputAssignments(c.runInputAssignments)
	c.mu.RUnlock()
	if frozen == nil && item.RunInputSnapshotID == "" && item.RunInputSnapshotHash == "" && len(c.session.RunInputDefinitions) == 0 && len(assignments) == 0 {
		return nil // Preserve legacy no-input retry/reconciliation without rebinding.
	}
	if frozen == nil || ValidateRunInputSnapshot(frozen) != nil || frozen.Team != c.session.Config.Name || frozen.SnapshotHash != item.RunInputSnapshotHash {
		return fmt.Errorf("recovery task has no matching canonical frozen input snapshot")
	}
	if c.requestAcceptanceEnabled() {
		if _, err := RequestAcceptanceContractFromSnapshot(frozen); err != nil {
			return fmt.Errorf("recover frozen request acceptance: %w", err)
		}
	}
	for _, assignment := range assignments {
		if assignment.Name == requestAcceptanceInput {
			return fmt.Errorf("request acceptance cannot be replaced during recovery")
		}
	}
	if err := validateResumeRunInputAssignments(c.session.RunInputDefinitions, assignments, frozen, c.session.Config.Name); err != nil {
		return err
	}
	return c.selectRecoveryRunInputSnapshot(frozen)
}

func (c *Coordinator) reconcileTaskForOperator(ctx context.Context, item *TodoItem) error {
	if item == nil {
		return fmt.Errorf("task is nil")
	}
	if err := c.requireLegacyRecoveryOwnership(ctx, item); err != nil {
		return err
	}
	if item.Status == TaskDone && item.ResultContract != nil && item.ResultContract.Normalizer != "" {
		return nil
	}
	if item.ReconcileTool == "" && item.Verify == "" && item.VerifySpec == nil {
		return fmt.Errorf("task %s has no declared reconcile_tool, verify, or verify_spec", item.ID)
	}

	result := c.reconcileInterruptedTask(ctx, item)
	if err := c.recordReconcileObservation("operator", item, result); err != nil {
		return fmt.Errorf("record reconciliation for task %s: %w", item.ID, err)
	}
	state := string(result.Resolution)
	c.taskTracker.TodoList().SetRecoveryState(item.ID, state)
	_ = c.emitEvent("recovery_decision", "operator", item.ID, map[string]any{
		"action":         string(TargetedRecoveryReconcile),
		"recovery_state": state,
		"worker_replay":  false,
	})

	switch state {
	case RecoveryStateComplete:
		if item.Status == TaskDone {
			return nil
		}
		if !CanTransition(item.Status, TaskDone) {
			return fmt.Errorf("task %s reconciliation completed but status %s cannot transition to done", item.ID, item.Status)
		}
		if err := c.revalidateRecoveryCriteria(ctx, item); err != nil {
			return fmt.Errorf("task %s reconciliation criteria failed: %w", item.ID, err)
		}
		return c.commitTaskTransitionFromCurrent(ctx, item.ID, TaskDone, "operator reconciliation confirmed task was completed", "", nil)
	case RecoveryStateNotStarted:
		// Keep the task unresolved. A separate explicit retry is required so an
		// operator can review the evidence before replaying the operation.
		return nil
	case RecoveryStatePartial, RecoveryStateUnknown:
		detail := fmt.Sprintf("operator reconciliation found task state: %s", state)
		if item.Status != TaskBlocked {
			if err := c.PersistFailureWithClassAndStatusError(item.Agent, item.Desc, item.ID, detail, NeedsHuman, FailurePolicy, TaskBlocked); err != nil {
				return fmt.Errorf("block task %s after reconciliation: %w", item.ID, err)
			}
		}
		return fmt.Errorf("task %s reconciliation state is %s; retry is blocked", item.ID, state)
	default:
		return fmt.Errorf("task %s returned unsupported reconciliation state %q", item.ID, state)
	}
}

func (c *Coordinator) retryTaskForOperator(ctx context.Context, item *TodoItem) error {
	if err := validateTargetedRetry(item, c.RepairController()); err != nil {
		return err
	}
	task := taskDefFromTodoItem(item)
	decision := c.RepairController().Decide(targetedRetryRequest(item))
	_ = c.emitEvent("repair_decision", "operator", item.ID, map[string]any{
		"action":  string(decision.Action),
		"reason":  decision.Reason,
		"attempt": item.Retries,
	})
	if decision.Action != RepairRetry {
		return fmt.Errorf("task %s cannot be retried: %s", item.ID, decision.Reason)
	}

	repair := c.RepairController().Execute(ctx, RepairRequest{
		Task:               task,
		Attempt:            item.Retries,
		MaxAttempts:        item.MaxRetries,
		RecoveryState:      item.RecoveryState,
		FailureDisposition: taskFailureDisposition(item),
		Checkpoint: func(checkpointCtx context.Context) error {
			return c.CommitTaskResetForRetry(checkpointCtx, item.ID, "operator requested targeted retry")
		},
		Retry: func(retryCtx context.Context) error {
			_, err := c.executeTask(retryCtx, task, item.ID)
			return err
		},
	})
	if repair.Err != nil {
		return repair.Err
	}
	current := c.todoItemByID(item.ID)
	if current == nil || current.Status != TaskDone {
		status := "missing"
		if current != nil {
			status = string(current.Status)
		}
		return fmt.Errorf("targeted retry for task %s finished without done status (status: %s)", item.ID, status)
	}
	return nil
}

func validateTargetedRetry(item *TodoItem, controller *RepairController) error {
	if item == nil {
		return fmt.Errorf("task is nil")
	}
	if normalizedRecoveryOwns(item) {
		return normalizedTargetedRecoveryError(item)
	}
	if externalCorrectionReceiptOwns(item) {
		return externalCorrectionTargetedRecoveryError(item)
	}
	canRetryNotStarted := item.Status == TaskInProgress && item.RecoveryState == RecoveryStateNotStarted
	if item.Status != TaskError && item.Status != TaskBlocked && !canRetryNotStarted {
		return fmt.Errorf("task %s has status %s; targeted retry accepts error/blocked tasks or a not_started reconciliation", item.ID, item.Status)
	}
	if controller == nil {
		return fmt.Errorf("task %s cannot be retried: repair controller is unavailable", item.ID)
	}
	decision := controller.Decide(targetedRetryRequest(item))
	if decision.Action != RepairRetry {
		return fmt.Errorf("task %s cannot be retried: %s", item.ID, decision.Reason)
	}
	return nil
}

func normalizedRecoveryOwns(item *TodoItem) bool {
	if item.ResultContract == nil || item.ResultContract.Normalizer == "" || item.Status == TaskDone {
		return false
	}
	if isNormalizedVerificationPending(item) || normalizedDirectContinuationReceipt(item) {
		return true
	}
	receipt := item.ExecutionReceipt
	if receipt == nil || receipt.ResultCollection != nil {
		return false
	}
	switch receipt.WorkSubmissionFailure {
	case RepairFailureInvalidSchema, RepairFailureCommit, RepairFailureSource, RepairFailureAction:
		return true
	}
	return receipt.ResultWorkDispatchID != "" &&
		(receipt.ResultPayloadSHA256 != "" || isCompletedLocalResult(receipt.SubmittedResult) ||
			receipt.RepairProvenance != nil && (receipt.RepairProvenance.Success || receipt.RepairProvenance.FailureReason == RepairFailureSource))
}

func normalizedTargetedRecoveryError(item *TodoItem) error {
	return fmt.Errorf("task %s is owned by normalized result settlement; use ordinary resume to continue an unfinished settlement", item.ID)
}

func externalCorrectionReceiptOwns(item *TodoItem) bool {
	receipt := item.ExecutionReceipt
	if item.Status == TaskDone || receipt == nil || receipt.WorkSubmissionFailure != RepairFailureInvalidSchema {
		return false
	}
	proof := receipt.RepairProvenance
	return proof != nil && proof.Attempted && proof.RepairAttempts == 1 &&
		proof.ProviderWorkTurnID != "" && proof.ProviderWorkTranscriptRef != ""
}

func externalCorrectionTargetedRecoveryError(item *TodoItem) error {
	return fmt.Errorf("task %s is owned by external result settlement; use ordinary resume and inspect the retained correction evidence", item.ID)
}

func (c *Coordinator) requireLegacyRecoveryOwnership(ctx context.Context, item *TodoItem) error {
	if externalCorrectionReceiptOwns(item) {
		return externalCorrectionTargetedRecoveryError(item)
	}
	if item.Status != TaskDone {
		reservation, err := c.pendingExternalCorrection(ctx, item)
		if err != nil {
			return err
		}
		if reservation != nil {
			return externalCorrectionTargetedRecoveryError(item)
		}
	}
	if normalizedRecoveryOwns(item) {
		return normalizedTargetedRecoveryError(item)
	}
	accepted, err := c.readAcceptedNormalizedSubmission(item)
	if err != nil {
		return fmt.Errorf("check optional normalized submission for task %s: %w", item.ID, err)
	}
	if accepted != nil {
		return normalizedTargetedRecoveryError(item)
	}
	checkpoint, err := c.readDirectNormalizationCheckpoint(item)
	if err != nil {
		return fmt.Errorf("check normalized result settlement for task %s: %w", item.ID, err)
	}
	if checkpoint != nil {
		return normalizedTargetedRecoveryError(item)
	}
	return nil
}

func targetedRetryRequest(item *TodoItem) RepairRequest {
	if item == nil {
		return RepairRequest{}
	}
	return RepairRequest{
		Task:               taskDefFromTodoItem(item),
		Attempt:            item.Retries,
		MaxAttempts:        item.MaxRetries,
		RecoveryState:      item.RecoveryState,
		FailureDisposition: taskFailureDisposition(item),
	}
}

func taskFailureDisposition(item *TodoItem) RetryDisposition {
	if item == nil || item.FailureEvent == nil {
		return ""
	}
	return item.FailureEvent.RetryDisposition
}

func (c *Coordinator) finishTargetedRecovery(ctx context.Context, action TargetedRecoveryAction, taskID string, operationErr error) (TargetedRecoveryReport, error) {
	response := fmt.Sprintf("targeted %s for task %s", action, taskID)
	if operationErr != nil {
		response += " failed: " + operationErr.Error()
	}
	items := c.taskTracker.TodoList().Items()
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: UnresolvedTaskReferences(items),
		RunFailed:       operationErr != nil,
		Response:        response,
		Reason:          "targeted recovery",
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		GoalMode:        c.GoalMode(),
	})
	result := c.requestTerminalResult(ctx, TerminalEntryResumeCompletion, "targeted_recovery", false, &evaluated, nil)
	report := c.targetedRecoveryReport(action, taskID, result)
	if operationErr != nil {
		return report, operationErr
	}
	if result != nil && !c.TerminalLifecycleConfirmed() {
		return report, fmt.Errorf("targeted recovery terminal persistence is unconfirmed")
	}
	return report, nil
}

func (c *Coordinator) targetedRecoveryReport(action TargetedRecoveryAction, taskID string, result *RunResult) TargetedRecoveryReport {
	report := TargetedRecoveryReport{Action: action, TaskID: taskID}
	if item := c.todoItemByID(taskID); item != nil {
		report.Status = item.Status
		report.RecoveryState = item.RecoveryState
		report.Retries = item.Retries
		report.Detail = item.Detail
	}
	if result != nil {
		report.RunID = result.RunID
		report.RunOutcome = result.Outcome
	}
	return report
}
