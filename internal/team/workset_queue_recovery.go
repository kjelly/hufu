package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// Independent read-only workset leaves can share the normal scheduler on
// resume. Tasks with recovery state or cross-batch edges still follow the
// ordered recovery path.
func (c *Coordinator) pendingWorksetLeaf(item *TodoItem) bool {
	if item == nil || item.Status != TaskPending || item.WorksetBinding == nil || item.ResourceScopeSnapshot == nil ||
		item.SideEffect != SideEffectNone || item.Action != nil || item.PlanFirst || item.CheckpointPause ||
		!item.StartedAt.IsZero() || item.DispatchID != "" || item.Retries != 0 || item.ExecutionReceipt != nil ||
		len(item.ExecutionReceipts) != 0 || item.ResultCandidate != nil || item.TypedResult != nil {
		return false
	}
	if item.OccurrenceRevision != 0 && !collectionDispatchRequeued(item) {
		return false
	}
	return currentResultCollection(item) == nil && c.independentResumableWorksetLeaf(item)
}

func (c *Coordinator) independentResumableWorksetLeaf(item *TodoItem) bool {
	unattended := c.session.Config.Unattended || c.unattended
	return item != nil && item.WorksetBinding != nil && item.ResourceScopeSnapshot != nil && item.SideEffect == SideEffectNone &&
		item.Action == nil && !item.PlanFirst && !item.CheckpointPause &&
		len(item.DependsOn) == 0 && len(item.OrderAfter) == 0 && item.OnFailure == "" && len(item.EvidenceFrom) == 0 &&
		IsTaskReplayable(taskDefFromTodoItem(item)) &&
		ResolveRecoveryPolicy(item.Recovery, item.SideEffect, unattended, c.ExecutionProfile()) == RecoveryRetry
}

func (c *Coordinator) canDrainWorksetQueue(items []*TodoItem) bool {
	return c.hasDurableEventJournal() && c.session != nil && c.canResumeInterruptedWorkflow() && !c.acceptanceRecovery.Load() &&
		len(items) > 0 && !slices.ContainsFunc(items, func(item *TodoItem) bool { return !c.pendingWorksetLeaf(item) })
}

// Keep ordinary recovery for the already started leaves of an interrupted
// batch. Their independent, unstarted siblings can still use the workset
// scheduler after those receipts settle.
func (c *Coordinator) splitInterruptedWorksetQueue(items []*TodoItem) (started, pending []*TodoItem, eligible bool) {
	if !c.hasDurableEventJournal() || c.session == nil || !c.canResumeInterruptedWorkflow() || c.acceptanceRecovery.Load() {
		return nil, nil, false
	}
	for _, item := range items {
		if !c.independentResumableWorksetLeaf(item) {
			return nil, nil, false
		}
		if c.pendingWorksetLeaf(item) {
			pending = append(pending, item)
			continue
		}
		checkpoint := currentResultCollection(item)
		pausedWorker := pausedWorksetWorker(item) && checkpoint == nil &&
			item.ExecutionReceipt != nil && validArtifactID(item.ExecutionReceipt.TranscriptRef) && !item.ExecutionReceipt.Succeeded()
		parkedCollector := item.Status == TaskInProgress && checkpoint != nil && checkpoint.State != ResultCollectionBlocked &&
			checkpoint.SubmissionRevision == item.OccurrenceRevision && checkpoint.SubmissionDispatchID == item.DispatchID
		if item.WorkerWorkspace.isolated() || !pausedWorker && !parkedCollector {
			return nil, nil, false
		}
		started = append(started, item)
	}
	return started, pending, len(started) > 0
}

func (c *Coordinator) parkUnenteredWorksetCollections(ctx context.Context, items []*TodoItem) error {
	for _, item := range items {
		checkpoint := currentResultCollection(item)
		if checkpoint == nil {
			continue
		}
		if _, err := c.loadCollectionWork(ctx, item, checkpoint); err != nil {
			return markCoordinatorFatal(fmt.Errorf("validate unentered workset collection %s: %w", item.ID, err))
		}
		c.parkWorksetCollectionForQuota(submitResultRuntimeIdentity{
			RunID: checkpoint.SourceRunID, TaskID: checkpoint.TaskID, Attempt: checkpoint.Attempt, Agent: checkpoint.Agent,
			OccurrenceRevision: checkpoint.SubmissionRevision, DispatchID: checkpoint.SubmissionDispatchID,
		})
	}
	return nil
}

var errWorksetRetryWallClock = errors.New("invocation wall-clock budget exhausted; workset worker retry paused")

type WorksetRetryPause struct {
	AttemptsUsed int    `json:"attempts_used"`
	Fingerprint  string `json:"fingerprint"`
}

func priorWorksetRetryPause(item *TodoItem) WorksetRetryPause {
	var prior WorksetRetryPause
	if item == nil || item.WorksetBinding == nil {
		return prior
	}
	for _, receipt := range item.ExecutionReceipts {
		if receipt.OccurrenceAttempt == item.Retries+1 && receipt.WorksetRetryPause.AttemptsUsed > prior.AttemptsUsed {
			prior = receipt.WorksetRetryPause
		}
	}
	return prior
}

func (c *Coordinator) pauseWorksetForBudget(ctx context.Context, identity submitResultRuntimeIdentity, output string, cause error) error {
	expected := TaskInProgress
	if err := c.commitTaskTransition(ctx, identity.TaskID, &expected, identity.OccurrenceRevision, TaskPaused, cause.Error(), output, nil); err != nil {
		return fmt.Errorf("checkpoint workset budget stop: %w", err)
	}
	c.startWorkflowBudgetDrain(cause.Error())
	return cause
}

func pausedWorksetWorker(item *TodoItem) bool {
	return item.Status == TaskPaused && (item.Detail == errProviderRecoveryWallClock.Error() ||
		item.ExecutionReceipt != nil && item.ExecutionReceipt.WorksetRetryPause.AttemptsUsed > 0 && item.FailureEvent != nil)
}

func (c *Coordinator) worksetBudgetStopped(taskID string, err error) bool {
	if err == nil || !c.workflowDispatchDraining() {
		return false
	}
	item := c.todoItemByID(taskID)
	if item == nil {
		return false
	}
	if pausedWorksetWorker(item) {
		return errors.Is(err, errWorksetRetryWallClock) && item.ExecutionReceipt != nil && item.ExecutionReceipt.WorksetRetryPause.AttemptsUsed > 0 ||
			errors.Is(err, errProviderRecoveryWallClock) && item.Detail == errProviderRecoveryWallClock.Error()
	}
	return errors.Is(err, errProviderRecoveryWallClock) && item.Status == TaskInProgress &&
		c.worksetCollectionParked(item) && returnedCollectionCanResume(item, err)
}

func (c *Coordinator) resumePendingWorksetQueue(ctx context.Context, items []*TodoItem) (int, bool, error) {
	if !c.canDrainWorksetQueue(items) {
		return 0, false, nil
	}
	scheduler, err := c.preparePendingWorksetScheduler(ctx, items)
	if err != nil {
		return 0, true, markCoordinatorFatal(ResumeSourceError(c.session.Workspace, err))
	}
	count, err := c.runResumedWorksetScheduler(ctx, scheduler)
	return count, true, err
}

func (c *Coordinator) runResumedWorksetScheduler(ctx context.Context, scheduler *dagScheduler) (int, error) {
	results, err := scheduler.run(ctx)
	if err != nil {
		return 0, markCoordinatorFatal(err)
	}
	count := 0
	var firstErr error
	for i, result := range results {
		if scheduler.states[i] == TaskPending {
			continue
		}
		count++
		if firstErr == nil && !c.worksetBudgetStopped(result.todoID, result.err) {
			firstErr = result.err
		}
	}
	return count, firstErr
}

func (c *Coordinator) preparePendingWorksetScheduler(ctx context.Context, items []*TodoItem) (*dagScheduler, error) {
	progress := c.beginRuntimeValidation("workset_resume", "")
	defer progress.close()
	if err := c.ensureExecutionPolicySnapshot(); err != nil {
		return nil, err
	}
	preflight := c.withRecoveryEvidenceReplay(ctx)
	tasks := make([]TaskDef, 0, len(items))
	envelopes := make([]TaskExecutionEnvelope, 0, len(items))
	for _, item := range items {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		canonical, err := c.canonicalWorkerAttemptContextForID(item.ID)
		if err != nil {
			return nil, err
		}
		if _, _, err := c.validateTaskOccurrenceAdmission(ctx, canonical.Task, item.ID, 1); err != nil {
			return nil, err
		}
		envelope, err := c.resolveTaskExecutionEnvelope(preflight, canonical.Task, canonical.Todo)
		if err != nil {
			return nil, fmt.Errorf("restore pending workset task %s: %w", item.ID, err)
		}
		tasks = append(tasks, canonical.Task)
		envelopes = append(envelopes, envelope)
		progress.checked("task " + item.ID)
	}
	return newDAGScheduler(c, tasks, items, envelopes, nil)
}
