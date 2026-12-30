package team

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

func detectFailureSource(err error) string {
	switch {
	case err == nil:
		return FailureSourceError
	case isTaskTimeout(err):
		return FailureSourceTaskTimeout
	case errors.Is(err, context.Canceled):
		if tools.IsInteractiveAbortRequested() {
			return FailureSourceSigint
		}
		return FailureSourceContextCanceled
	default:
		return FailureSourceError
	}
}

func (c *Coordinator) rememberFailureContext(agentName, taskDesc, todoID, detail string) {
	if c == nil || detail == "" {
		return
	}
	c.lastFailureMu.Lock()
	c.lastFailureAgent = agentName
	c.lastFailureTask = taskDesc
	c.lastFailureTodoID = todoID
	c.lastFailureDetail = detail
	c.lastFailureMu.Unlock()
}

func (c *Coordinator) getLastFailureContext() (agentName, taskDesc, todoID, detail string) {
	if c == nil {
		return "", "", "", ""
	}
	c.lastFailureMu.RLock()
	defer c.lastFailureMu.RUnlock()
	return c.lastFailureAgent, c.lastFailureTask, c.lastFailureTodoID, c.lastFailureDetail
}

// rememberDiagnosticHint keeps the bounded reflection candidate with the task
// so a later failure packet can include the actual sidecar/local hypothesis,
// rather than losing it after it was used only in the retry prompt.
func (c *Coordinator) rememberDiagnosticHint(todoID, hint string) {
	if c == nil || c.taskTracker == nil || strings.TrimSpace(hint) == "" {
		return
	}
	_ = c.taskTracker.TodoList().AppendDiagnosticHint(todoID, redactRetryText(hint, 500))
}

// FailureDetail returns the structured failure detail string used across task,
// coordinator, and CLI failure paths.
func (c *Coordinator) FailureDetail(err error, source string) string {
	providerFailure := providerModelFailureFrom(err)
	if providerFailure != nil {
		source = FailureSourceProviderModel
	}
	if source == "" {
		source = detectFailureSource(err)
	}
	parts := []string{fmt.Sprintf("source=%s", source), fmt.Sprintf("permission_blocked=%t", isPermissionBlockedError(err)), fmt.Sprintf("safety_denied=%t", isSafetyDeniedError(err))}
	if status := c.GetCurrentStatus(); status != "" && status != "idle" {
		parts = append(parts, "current="+status)
	}
	if providerFailure != nil {
		if providerFailure.provider != "" {
			parts = append(parts, "provider="+providerFailure.provider)
		}
		if providerFailure.model != "" {
			parts = append(parts, "model="+providerFailure.model)
		}
		if providerFailure.statusCode != 0 {
			parts = append(parts, fmt.Sprintf("status_code=%d", providerFailure.statusCode))
		}
		if providerFailure.response != "" {
			parts = append(parts, "provider_response="+utils.TruncateString(utils.RedactSecrets(providerFailure.response), 500))
		}
	} else if tool := c.GetCurrentTool(); tool != "" {
		parts = append(parts, "last_tool="+tool)
	}
	if err != nil {
		errorText := err.Error()
		if providerFailure != nil && providerFailure.err != nil {
			errorText = providerFailure.err.Error()
		}
		parts = append(parts, "error="+utils.TruncateString(errorText, 500))
	}
	return strings.Join(parts, " | ")
}

// bindTaskFailureDetail replaces coordinator-global activity fields with the
// immutable task identity supplied by the persistence boundary. Worker tasks
// run concurrently, so currentSnapshot and its last tool are diagnostic
// signals for TUI/SIGINT only; they cannot identify the task that owns a
// failure record. The identity is placed first so bounded diagnostic
// truncation cannot discard the ownership fields.
func bindTaskFailureDetail(detail, agentName, _ string, todoID string, attempt ...int) string {
	// taskDesc is deliberately not copied into the durable detail. The task
	// description is already stored on the todo item, and embedding it here
	// would both duplicate untrusted prompt text and make failure summaries
	// exceed their bounded diagnostic budget.
	identity := []string{"task"}
	if agentName = strings.TrimSpace(agentName); agentName != "" {
		identity = append(identity, "agent="+failureDetailField(agentName, 120))
	}
	if todoID = strings.TrimSpace(todoID); todoID != "" {
		identity = append(identity, "todo_id="+failureDetailField(todoID, 120))
	}
	if len(attempt) > 0 && attempt[0] > 0 {
		identity = append(identity, fmt.Sprintf("attempt=%d", attempt[0]))
	}
	bound := "current=" + strings.Join(identity, " ")
	diagnostic := failureDetailWithoutCoordinatorFields(detail)
	if diagnostic == "" {
		return boundedFailureDetail(bound)
	}
	return boundedFailureDetail(bound + " | " + diagnostic)
}

// taskFailureDetailForPersistence always binds a durable task detail to the
// immutable todo identity carried by the persistence call. The detail may not
// contain coordinator-global fields at all (for example a terminal recovery
// error), but it still needs an explicit task identity for concurrent workers.
func (c *Coordinator) taskFailureDetailForPersistence(detail, agentName, taskDesc, todoID string, attempt int) string {
	if strings.TrimSpace(todoID) == "" {
		return boundedFailureDetail(detail)
	}
	// Coordinator.current is an observation surface, not an immutable
	// ownership proof. Even matching agent/task text can describe two
	// concurrent Todo IDs, so shared current/last_tool fields are always removed
	// from durable task records. Raw details with no such fields are also bound
	// here rather than relying on the caller's agent/task text.
	return bindTaskFailureDetail(detail, agentName, taskDesc, todoID, attempt)
}

func boundedFailureDetail(detail string) string {
	return utils.TruncateString(detail, 500)
}

// failureDetailWithoutCoordinatorFields is the stable diagnostic input for
// failure fingerprints. It removes process-wide activity fields without
// adding task identity, so identical failures on different tasks still join
// the same systemic/anti-thrashing scope.
func failureDetailWithoutCoordinatorFields(detail string) string {
	parts := make([]string, 0, 6)
	for _, part := range strings.Split(detail, " | ") {
		if strings.HasPrefix(part, "current=") || strings.HasPrefix(part, "last_tool=") {
			continue
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " | ")
}

func failureDetailField(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	value = strings.ReplaceAll(value, "|", "/")
	return utils.TruncateString(value, limit)
}

// PersistFailure writes the structured failure detail to the active task's
// todo/status/workspace records and remembers it for later CLI-level reporting.
// It is safe to call even when some metadata is unavailable.
func (c *Coordinator) PersistFailure(agentName, taskDesc, todoID, detail string) {
	c.persistFailure(agentName, taskDesc, todoID, detail, RetryNone, "", nil)
}

// PersistFailureWithDisposition records the recovery action selected for a
// failed attempt. The legacy PersistFailure wrapper remains available for
// callers that do not have a recovery decision yet.
func (c *Coordinator) PersistFailureWithDisposition(agentName, taskDesc, todoID, detail string, disposition RetryDisposition) {
	c.persistFailure(agentName, taskDesc, todoID, detail, disposition, "", nil)
}

// PersistFailureWithClass preserves the structured class selected by the
// retry decision. The detail string remains human-readable evidence; it is
// never used to override this class when building fingerprints or events.
func (c *Coordinator) PersistFailureWithClass(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass) {
	c.persistFailure(agentName, taskDesc, todoID, detail, disposition, class, nil)
}

// PersistFailureWithClassAndOutput preserves bounded worker evidence while
// retaining the caller-selected recovery disposition. Unlike the
// status-forcing variant, this does not change retry-loop status semantics.
func (c *Coordinator) PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, output string) {
	c.persistFailureWithOutput(agentName, taskDesc, todoID, detail, disposition, class, nil, output)
}

// terminalizeTaskErrorIfUnresolved is the scheduler/worker error postcondition.
// A scheduler result is not authoritative lifecycle state: any error returned
// after a task was admitted must leave the canonical todo terminal with the
// original diagnostic, even when the failing path occurred before the normal
// worker retry loop could persist its decision.
func (c *Coordinator) terminalizeTaskErrorIfUnresolved(todoID string, err error, occurrence ...submitResultRuntimeIdentity) {
	if c == nil || err == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil || todoID == "" {
		return
	}
	item := c.todoItemByID(todoID)
	if item == nil || isTerminalTaskStatus(item.Status) {
		return
	}
	// A late worker error belongs only to the dispatch that produced it. A
	// checkpoint may have paused or reset the task while that worker unwound;
	// terminalizing by Todo ID alone would overwrite the new lifecycle state.
	if len(occurrence) > 0 && validSubmitResultIdentity(occurrence[0]) &&
		(item.OccurrenceRevision != occurrence[0].OccurrenceRevision || item.DispatchID != occurrence[0].DispatchID) {
		return
	}
	if isBudgetAdmissionError(err) {
		detail := c.FailureDetail(err, FailureSourceBudgetExceeded)
		c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, todoID, detail, RetryNone, FailureExecution, TaskError)
		return
	}
	// Scheduler-side failures are only unresolved while a worker is actually
	// executing. Pending/paused projections are deliberate lifecycle outcomes,
	// not an invitation for a late callback to manufacture an error.
	if item.Status != TaskInProgress && item.Status != TaskVerifying {
		return
	}
	if localResultRejectionReason(err) == RepairFailureCommit && (isCommittedNormalizedCollection(item) ||
		returnedCollectionCanResume(item, err) || isNormalizedVerificationPending(item) || canResumeDirectNormalization(item) ||
		normalizedWorkerVerificationHandoff(item.ResultContract, item.ExecutionReceipt, item.TypedResult)) {
		return
	}
	status := TaskError
	class := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err})
	disposition := RetryNone
	if _, blocked := isCapabilityBlockedError(err); blocked {
		status = TaskBlocked
		class = FailurePolicy
		disposition = NeedsHuman
	}
	c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, todoID, err.Error(), disposition, class, status)
}

// PersistFailureWithClassAndStatusAndOutput records structured failure
// evidence and atomically attaches bounded worker output before the terminal
// status checkpoint. It is used when the output is the primary evidence for a
// protocol failure.
func (c *Coordinator) PersistFailureWithClassAndStatusAndOutput(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, status TaskStatus, output string) {
	c.persistFailureWithOutput(agentName, taskDesc, todoID, detail, disposition, class, &status, output)
}

// PersistFailureWithClassAndStatus records structured failure evidence while
// preserving a caller-selected terminal status. Finalization uses this when
// an incomplete task must remain TaskError, and recovery/capability paths use
// it when a failure must remain TaskBlocked.
func (c *Coordinator) PersistFailureWithClassAndStatus(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, status TaskStatus) {
	c.persistFailureWithOutput(agentName, taskDesc, todoID, detail, disposition, class, &status, "")
}

// PersistFailureWithClassAndStatusError is the checked variant of
// PersistFailureWithClassAndStatus for callers that must not lose a terminal
// transition failure. The legacy void API remains available for the existing
// scheduler paths whose failure handling predates error propagation.
func (c *Coordinator) PersistFailureWithClassAndStatusError(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, status TaskStatus) error {
	return c.persistFailureWithOutput(agentName, taskDesc, todoID, detail, disposition, class, &status, "")
}

func (c *Coordinator) persistFailure(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, forcedStatus *TaskStatus) {
	c.persistFailureWithOutput(agentName, taskDesc, todoID, detail, disposition, class, forcedStatus, "")
}

// persistStrandedDependent blocks a dependent whose producer did not complete.
// No worker started for it, so unlike a blocked worker it leaves delegation
// open: when the producer failed with an ordinary error, the coordinator may
// still redispatch the corrected producer and this dependent. A producer that
// was itself blocked has already put the run into wrap-up.
func (c *Coordinator) persistStrandedDependent(item *TodoItem, detail string, class TaskFailureClass) {
	blocked := TaskBlocked
	c.persistFailureRecord(item.Agent, item.Desc, item.ID, detail, RetryNone, class, &blocked, "", false)
}

func stoppedWorkSubmissionError(receipt *ExecutionReceipt) error {
	_, diagnostic := stoppingSubmissionEvidence(receipt)
	if diagnostic == "" && receipt.RepairProvenance != nil {
		diagnostic = receipt.RepairProvenance.Error
	}
	if diagnostic == "" {
		return fmt.Errorf("result submission stopped (%s)", receipt.WorkSubmissionFailure)
	}
	return fmt.Errorf("result submission stopped (%s): %s", receipt.WorkSubmissionFailure, diagnostic)
}

func interruptedStoppedWorkSubmission(item *TodoItem) error {
	receipt := item.ExecutionReceipt
	if receipt == nil || !stopsResultSubmission(receipt.WorkSubmissionFailure) || canResumeDirectNormalization(item) ||
		isCompletedLocalResult(item.TypedResult) || isCompletedLocalResult(receipt.SubmittedResult) {
		return nil
	}
	// An operator may finish a prepared candidate whose commit failed.
	if preparedCommitFailure(item) && len(collectionRepairGrants(receipt)) > 0 {
		return nil
	}
	return stoppedWorkSubmissionError(receipt)
}

func (c *Coordinator) persistStoppedWorkSubmission(agent, goal, id, output string, err error) error {
	blocked := TaskBlocked
	return errors.Join(err, c.persistFailureWithOutput(agent, goal, id, c.FailureDetail(err, FailureSourceError), NeedsHuman, FailureProtocol, &blocked, output))
}

func (c *Coordinator) persistFailureWithOutput(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, forcedStatus *TaskStatus, output string) error {
	return c.persistFailureRecord(agentName, taskDesc, todoID, detail, disposition, class, forcedStatus, output, true)
}

func (c *Coordinator) persistFailureRecord(agentName, taskDesc, todoID, detail string, disposition RetryDisposition, class TaskFailureClass, forcedStatus *TaskStatus, output string, blockedStopsDelegation bool) error {
	if c == nil || detail == "" {
		return nil
	}
	// Keep the process-wide last-failure projection as the caller-supplied
	// diagnostic for CLI/TUI reporting. It is intentionally not used for the
	// durable task record: that record must be rebound to the immutable task
	// identity before a concurrent worker can overwrite the coordinator's
	// current snapshot.
	rawDetail := detail
	persistedDetail := c.taskFailureDetailForPersistence(detail, agentName, taskDesc, todoID, c.currentTaskAttempt(todoID))
	c.rememberFailureContext(agentName, taskDesc, todoID, rawDetail)
	var item *TodoItem
	if c.taskTracker != nil && todoID != "" {
		for _, candidate := range c.taskTracker.TodoList().Items() {
			if candidate != nil && candidate.ID == todoID {
				item = candidate
				break
			}
		}
	}
	if class == "" {
		class = classifyTaskFailure(errors.New(failureDetailWithoutCoordinatorFields(detail)))
	}
	var failureEvent *FailureEventPayload
	var persistedFailureOutput string
	criterion := c.failedCriterionForTask(item)
	// §6.2: the systemic-scope operation must be STABLE across the failed
	// task and a future un-fingerprinted candidate. LastOperation (the
	// mutable last tool call) would diverge between a task that ran
	// (LastOperation set) and a candidate that has not (LastOperation
	// empty), so the systemic fingerprint uses stableOperation (derived
	// from the immutable verify/reconcile/kind config) instead of
	// failureOperation. The full failureOperation is still available in
	// the task/run fingerprints for non-systemic anti-thrashing. Refs:
	// docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
	fp := NewFailureFingerprint(criterion, agentName, stableOperation(item), class, failureDetailWithoutCoordinatorFields(detail))
	strategy := RecoveryStrategy("")
	// §5.3: cancelled failures must not be counted in retry, failure-class
	// statistics or the anti-thrashing fingerprint. Skip the fingerprint
	// recording and anti-thrashing state mutation; the task status update
	// and workspace error file below still run so the todo list and
	// forensics reflect the cancellation.
	// Refs: docs/archive/implementation-plans/generic-task-reliability.md §5.3, WP-05
	cancelled := IsCancelledClass(class)
	deferred := class == FailurePolicy && rawDetail == dispatchDeferredDetail && collectionUndispatched(item)
	retryPause := forcedStatus != nil && *forcedStatus == TaskPaused
	enforceReliability := forcedStatus == nil || retryPause
	var repeated, limited, systemic bool
	var hypothesisInvalid bool
	priorStrategy := RecoveryStrategy("")
	if !cancelled && !deferred {
		c.metricsMu.Lock()
		priorStrategy = c.antiThrashing.LastStrategy[fp.Digest]
		if item != nil && item.RecoveryHypothesis != nil {
			strategy = item.RecoveryHypothesis.Strategy
		}
		repeated, limited, systemic = c.antiThrashing.record(item, fp, strategy, c.reliabilityConfig())
		if item != nil {
			_ = c.taskTracker.TodoList().AppendFailureFingerprint(todoID, fp)
			for _, storedItem := range c.taskTracker.TodoList().Items() {
				if storedItem.ID != todoID {
					continue
				}
				for _, stored := range storedItem.FailureFingerprints {
					if stored.Digest == fp.Digest {
						fp = stored
						break
					}
				}
				break
			}
		}
		c.metricsMu.Unlock()
		if repeated || limited {
			kind := "repeated_failure_fingerprint"
			if limited {
				kind = "anti_thrashing_limit_reached"
			}
			_ = c.emitEvent(kind, "coordinator", todoID, map[string]interface{}{"fingerprint": fp, "repeated": repeated, "limited": limited, "warning": true})
			if enforceReliability && limited && c.reliabilityConfig().HardEnforcement && item != nil {
				persistedDetail += " | anti-thrashing limit reached; strategy change or human review required"
			}
		}
		// A private fanout leaf shares the parent's task ID, but its retry
		// fingerprints belong to its private projection. Publishing them as
		// task fingerprints would add failures to the parent only on replay.
		// The parent records its aggregate failure; leaf diagnostics remain in
		// the independently persisted execution receipts.
		if !c.isModelFanoutLeaf(todoID) {
			_ = c.emitEvent("failure_fingerprint", "coordinator", todoID, map[string]interface{}{"fingerprint": fp, "count": c.failureFingerprintCount(fp.Digest), "repeated": repeated})
		}
		if systemic {
			// §6.2 systemic scope escalation: a (component, operation, class,
			// digest) failure has now been observed across MaxSystemicFailureTasks
			// distinct tasks. The disposition is class-derived (protocol /
			// environment / contract → needs_human; any other → replan_required)
			// and dispatch to that scope is blocked. The visible, actionable
			// behavior is the event + the hard block + the status message.
			// Refs: docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
			disposition := SystemicDispositionForClass(class)
			_ = c.emitEvent("systemic_escalation", "coordinator", todoID, map[string]interface{}{
				"fingerprint":    fp,
				"scope":          systemicScopeKey(fp),
				"disposition":    disposition,
				"distinct_tasks": c.antiThrashing.systemicTaskCount(systemicScopeKey(fp)),
				"threshold":      c.reliabilityConfig().MaxSystemicFailureTasks,
				"class":          string(class),
				"warning":        true,
			})
			persistedDetail += " | systemic defect escalated: " + disposition + " (scope blocked)"
		}
		if repeated && item != nil && item.Kind == TaskKindRepair {
			hypothesisInvalid = item.RecoveryHypothesis == nil || item.RecoveryHypothesis.ValidateForTask(fp.CriterionID, true, priorStrategy, taskDefFromTodoItem(item)) != nil
			if hypothesisInvalid {
				_ = c.emitEvent("recovery_hypothesis_missing", "coordinator", todoID, map[string]interface{}{"fingerprint": fp, "warning": true})
				c.metricsMu.Lock()
				c.antiThrashing.rememberRejectedStrategy(fp.Digest, strategy)
				if c.reliabilityConfig().HardEnforcement {
					c.antiThrashing.markBlockedScope(item, fp)
				}
				c.metricsMu.Unlock()
			}
		}
		if item != nil && item.Kind == TaskKindRepair && (repeated || limited || hypothesisInvalid) && disposition != RetryWorker {
			reason := retrySuppressionRepeatedFingerprint
			if limited {
				reason = retrySuppressionAntiThrashingLimit
			}
			if hypothesisInvalid {
				reason = retrySuppressionRejectedStrategy
			}
			c.recordRetrySuppression(todoID, fp.Digest, disposition, reason)
		}
	}
	persistedDetail = boundedFailureDetail(persistedDetail)

	if todoID != "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		if disposition == "" {
			disposition = RetryNone
		}
		disposition = c.recordDiagnosticPacket(item, class, disposition, persistedDetail, fp, repeated, systemic)
		failureEvent = c.failureEventForItem(item, class, disposition, persistedDetail, fp, todoID)
		if deferred {
			failureEvent.FailureType = failureTypeDispatchDeferred
		}
		persistedFailureOutput = utils.TruncateString(utils.RedactSecrets(output), 2000)
		if c.reportStatus != nil {
			data := map[string]any{
				"failure_event": failureEvent,
			}
			if persistedFailureOutput != "" {
				data["failure_output"] = persistedFailureOutput
			}
			c.report(c.newEvent("failure").withAgent(agentName).withMessage(RenderFailureText(failureEvent)).withTodoID(todoID).withData(data))
		}
	}

	var terminalizationErr error
	if todoID != "" {
		status := TaskError
		if forcedStatus != nil {
			status = *forcedStatus
		}
		if isPermissionBlockedFailureDetail(persistedDetail) {
			status = TaskBlocked
		}
		if disposition == NeedsHuman && enforceReliability || retryPause && disposition == ReconcileOnly {
			status = TaskBlocked
		}
		if retryPause && disposition == ReplanRequired {
			status = TaskError
		}
		if enforceReliability && (limited || hypothesisInvalid || systemic) && c.reliabilityConfig().HardEnforcement {
			status = TaskBlocked
		}
		// A blocked worker is a terminal safety decision, not an invitation for
		// the coordinator to improvise a follow-up task.  In particular, a
		// failed closed tool sequence may have already performed earlier steps;
		// redispatching an auditor or repair worker without an explicit
		// reconciliation boundary can duplicate side effects and invalidate the
		// evidence. Stop new delegation while that occurrence or its reliability
		// scope remains blocked. A successful original retry can release this
		// task-derived stop; explicit wrap-up requests remain independent.
		// Two blocks leave delegation open because nothing needs reconciling:
		// a dependent that never started, and a task whose worker reported it
		// blocked without having run a tool that can change state.
		// Publish the exact cause before its transition. Another completing
		// worker cannot release this stop while this occurrence is still
		// in progress or its blocked state is being persisted.
		stopDelegation := status == TaskBlocked && blockedStopsDelegation
		if stopDelegation {
			c.wrapUpMu.Lock()
			if c.blockedWrapUpTasks == nil {
				c.blockedWrapUpTasks = make(map[string]struct{})
			}
			c.blockedWrapUpTasks[todoID] = struct{}{}
			c.wrapUp.CompareAndSwap(0, wrapUpFromBlockedTask)
			c.wrapUpMu.Unlock()
		}
		metadata := map[string]interface{}{}
		if failureEvent != nil {
			metadata["failure_event"] = failureEvent
		}
		if persistedFailureOutput != "" {
			metadata["failure_output"] = persistedFailureOutput
		}
		if err := c.commitTaskTransitionFromCurrent(context.Background(), todoID, status, persistedDetail, persistedFailureOutput, metadata); err != nil {
			log.Printf("warning: persist failure transition for task %s: %v", todoID, err)
			terminalizationErr = fmt.Errorf("persist failure transition for task %s: %w", todoID, err)
		} else if failureEvent != nil {
			// The event already carries the complete failure projection. This is
			// only the in-memory reducer update after durability succeeds.
			_ = c.taskTracker.TodoList().SetFailureEventAndOutput(todoID, failureEvent, persistedFailureOutput)
		}
		c.reconcileTaskStatusProjection()
		if c.reportStatus != nil {
			c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
		}
	}

	if c.session != nil && c.session.Workspace != "" && agentName != "" && taskDesc != "" {
		taskTS := time.Now().Format("20060102-150405")
		failureOutput := utils.TruncateString(utils.RedactSecrets(output), 2000)
		if failureOutput == "" && item != nil {
			failureOutput = utils.TruncateString(utils.RedactSecrets(item.Output), 2000)
		}
		_ = writeTaskFileWithFailureEvent(c.session.Workspace, c.session.Config.Name, agentName, taskTS, "error", taskDesc, failureOutput, persistedDetail, failureEvent)
		var fingerprints []FailureFingerprint
		if item != nil {
			fingerprints = item.FailureFingerprints
		}
		c.recordTaskFailureWithEventAndOutput(agentName, taskDesc, persistedDetail, failureEvent, failureOutput, fingerprints)
	}
	return terminalizationErr
}

func failureOperation(item *TodoItem) string {
	if item == nil {
		return ""
	}
	if strings.TrimSpace(item.LastOperation) != "" {
		return item.LastOperation
	}
	return stableOperation(item)
}

// stableOperation returns the task's immutable operation identity derived
// from its verification/recovery/kind configuration, ignoring the mutable
// LastOperation (the last tool call name recorded during execution, e.g.
// "bash"/"write"). It is used for the systemic-scope fingerprint so that a
// failed task (whose LastOperation was populated during execution) and a
// future un-fingerprinted candidate (which has not run and therefore has
// no LastOperation) derive the SAME operation, letting the systemic
// prefix block match post-escalation dispatch (§6.2: 停止對該 scope 派工).
// Refs: docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
func stableOperation(item *TodoItem) string {
	if item == nil {
		return ""
	}
	if item.VerifySpec != nil {
		if item.VerifySpec.Type != "" {
			return "verify:" + string(item.VerifySpec.Type)
		}
		if strings.TrimSpace(item.VerifySpec.Command) != "" {
			return "verify:" + item.VerifySpec.Command
		}
	}
	if strings.TrimSpace(item.Verify) != "" {
		return "verify:" + item.Verify
	}
	if strings.TrimSpace(item.ReconcileTool) != "" {
		return "reconcile:" + item.ReconcileTool
	}
	return "task:" + string(item.Kind)
}

func (c *Coordinator) failedCriterionForTask(item *TodoItem) string {
	if item == nil || len(item.Advances) == 0 {
		return ""
	}
	if c != nil && c.sessionData != nil {
		states := c.criterionStates()
		for _, id := range item.Advances {
			if state, ok := states[id]; ok && state != CriterionPassed {
				return id
			}
		}
	}
	return item.Advances[0]
}

func (c *Coordinator) failureFingerprintCount(digest string) int {
	c.metricsMu.RLock()
	defer c.metricsMu.RUnlock()
	return c.antiThrashing.Counts[digest]
}

func (c *Coordinator) antiThrashingHardBlocked() bool {
	if c == nil {
		return false
	}
	c.metricsMu.RLock()
	defer c.metricsMu.RUnlock()
	return c.antiThrashing.HardBlocked
}

func (c *Coordinator) antiThrashingBlocksTask(task TaskDef, item *TodoItem) bool {
	if c == nil {
		return false
	}
	c.metricsMu.RLock()
	defer c.metricsMu.RUnlock()
	return c.antiThrashing.blocksTask(task, item)
}

// antiThrashingDispatchBlock reports whether the scheduler must not dispatch
// task, and the disposition to record for it.
func (c *Coordinator) antiThrashingDispatchBlock(task TaskDef, item *TodoItem) (bool, RetryDisposition) {
	if c == nil {
		return false, ""
	}
	c.metricsMu.RLock()
	defer c.metricsMu.RUnlock()
	return c.antiThrashing.dispatchBlock(task, item)
}

// forgetRecoveredFailures rebuilds anti-thrashing state after a task that had
// failed completes successfully, so its earlier criterion-free failures stop
// counting toward the same-fingerprint and systemic limits.
func (c *Coordinator) forgetRecoveredFailures(todoID string) {
	if item := c.todoItemByID(todoID); item != nil && item.Status == TaskDone && len(item.FailureFingerprints) > 0 {
		c.rebuildAntiThrashingState()
	}
	c.releaseRecoveredTaskWrapUp()
}

func (c *Coordinator) rebuildAntiThrashingState() {
	if c == nil || c.taskTracker == nil {
		return
	}
	limits := c.reliabilityConfig()
	items := c.taskTracker.TodoList().Items()
	c.metricsMu.Lock()
	c.antiThrashing.rebuild(items, limits)
	c.metricsMu.Unlock()
	c.releaseRecoveredTaskWrapUp()
}

const wrapUpFromBlockedTask int32 = 2

// releaseRecoveredTaskWrapUp releases only stops whose blocked occurrences
// have completed successfully and whose reliability scopes are no longer
// blocked. Explicit wrap-up requests always take precedence.
func (c *Coordinator) releaseRecoveredTaskWrapUp() {
	if c == nil || c.taskTracker == nil {
		return
	}
	c.wrapUpMu.Lock()
	defer c.wrapUpMu.Unlock()
	if c.wrapUp.Load() != wrapUpFromBlockedTask || c.blockedWrapUpTasks == nil {
		return
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.Status == TaskDone || collectionDispatchRequeued(item) {
			delete(c.blockedWrapUpTasks, item.ID)
		}
	}
	if len(c.blockedWrapUpTasks) > 0 {
		return
	}
	c.metricsMu.RLock()
	blocked := c.antiThrashing.HardBlocked
	c.metricsMu.RUnlock()
	if !blocked {
		c.wrapUp.CompareAndSwap(wrapUpFromBlockedTask, 0)
	}
}

// recordDiagnosticCompletion applies the diagnostic circuit breaker to a
// successful diagnostic as well as to a failed one. Without this path a run
// could exhaust the diagnostic budget while every diagnostic task itself
// appeared successful.
func (c *Coordinator) recordDiagnosticCompletion(item *TodoItem) {
	if c == nil || item == nil || item.Kind != TaskKindDiagnostic || item.Status != TaskDone {
		return
	}
	limits := c.reliabilityConfig()
	c.metricsMu.Lock()
	newTask := c.antiThrashing.recordDiagnostic(item)
	limited := newTask && limits.MaxDiagnosticTasksWithoutProgress > 0 && c.antiThrashing.DiagnosticSinceProgress >= limits.MaxDiagnosticTasksWithoutProgress
	if limited {
		c.antiThrashing.Warnings++
		if limits.HardEnforcement {
			c.antiThrashing.markBlockedScope(item, FailureFingerprint{})
		}
	}
	c.metricsMu.Unlock()
	if limited {
		_ = c.emitEvent("anti_thrashing_limit_reached", "coordinator", item.ID, map[string]interface{}{
			"limit":   "max-diagnostic-tasks-without-progress",
			"count":   c.Metrics().DiagnosticTasksSinceProgress,
			"warning": true,
		})
	}
}

func (c *Coordinator) reliabilityConfig() agent.ReliabilityConfig {
	cfg := agent.DefaultReliabilityConfig()
	if c != nil && c.session != nil {
		sessCfg := c.session.Config.Reliability
		if sessCfg.MaxDiagnosticTasksWithoutProgress > 0 {
			cfg.MaxDiagnosticTasksWithoutProgress = sessCfg.MaxDiagnosticTasksWithoutProgress
		}
		if sessCfg.MaxSameFailureFingerprint > 0 {
			cfg.MaxSameFailureFingerprint = sessCfg.MaxSameFailureFingerprint
		}
		if sessCfg.MaxRepairsPerCriterion > 0 {
			cfg.MaxRepairsPerCriterion = sessCfg.MaxRepairsPerCriterion
		}
		if sessCfg.MaxSystemicFailureTasksSet {
			// Honor an explicit YAML zero (disables the feature) rather
			// than restoring the default. Refs:
			// docs/archive/implementation-plans/generic-task-reliability.md §6.2, WP-10
			cfg.MaxSystemicFailureTasks = sessCfg.MaxSystemicFailureTasks
		} else if sessCfg.MaxSystemicFailureTasks > 0 {
			cfg.MaxSystemicFailureTasks = sessCfg.MaxSystemicFailureTasks
		}
		// No-progress budget (§8.1, WP-12): honor explicit value (including
		// 0 to disable one counter); unset keeps the default.
		if sessCfg.MaxTokensWithoutProgressSet {
			cfg.MaxTokensWithoutProgress = sessCfg.MaxTokensWithoutProgress
		} else if sessCfg.MaxTokensWithoutProgress > 0 {
			cfg.MaxTokensWithoutProgress = sessCfg.MaxTokensWithoutProgress
		}
		if sessCfg.MaxTurnsWithoutProgressSet {
			cfg.MaxTurnsWithoutProgress = sessCfg.MaxTurnsWithoutProgress
		} else if sessCfg.MaxTurnsWithoutProgress > 0 {
			cfg.MaxTurnsWithoutProgress = sessCfg.MaxTurnsWithoutProgress
		}
		if sessCfg.MaxTasksWithoutProgressSet {
			cfg.MaxTasksWithoutProgress = sessCfg.MaxTasksWithoutProgress
		} else if sessCfg.MaxTasksWithoutProgress > 0 {
			cfg.MaxTasksWithoutProgress = sessCfg.MaxTasksWithoutProgress
		}
		// A per-attempt token guard is separately configurable from the
		// run-level token budget. Preserve an explicit zero because some
		// deliberate long-context workflows need to opt out.
		if sessCfg.MaxTokensPerAttemptSet {
			cfg.MaxTokensPerAttempt = sessCfg.MaxTokensPerAttempt
		} else if sessCfg.MaxTokensPerAttempt > 0 {
			cfg.MaxTokensPerAttempt = sessCfg.MaxTokensPerAttempt
		}
		if mode, ok := agent.NormalizeMaterialReplanMode(sessCfg.MaterialReplan); ok {
			cfg.MaterialReplan = mode
		}
		if sessCfg.WarnOnly {
			cfg.WarnOnly = true
			cfg.HardEnforcement = false
			if cfg.MaterialReplan == agent.MaterialReplanEnforce {
				cfg.MaterialReplan = agent.MaterialReplanWarn
			}
		} else {
			cfg.HardEnforcement = cfg.HardEnforcement || sessCfg.HardEnforcement || c.ExecutionProfile().AntiThrashingEnforced
		}
		return cfg
	}
	return cfg
}

// GetLastFailureContext returns the most recently persisted structured failure
// metadata, if any.
func (c *Coordinator) GetLastFailureContext() (agentName, taskDesc, todoID, detail string) {
	return c.getLastFailureContext()
}

// stableOperationFromTask derives the same operation identity as
// stableOperation but from a TaskDef instead of a TodoItem. This is used
// in the retry loop where the TaskDef is available but the TodoItem may not
// reflect the current attempt's verify configuration.
func stableOperationFromTask(task TaskDef) string {
	if task.VerifySpec != nil {
		if task.VerifySpec.Type != "" {
			return "verify:" + string(task.VerifySpec.Type)
		}
		if strings.TrimSpace(task.VerifySpec.Command) != "" {
			return "verify:" + task.VerifySpec.Command
		}
	}
	if strings.TrimSpace(task.Verify) != "" {
		return "verify:" + task.Verify
	}
	if strings.TrimSpace(task.ReconcileTool) != "" {
		return "reconcile:" + task.ReconcileTool
	}
	return "task:" + string(task.Kind)
}
