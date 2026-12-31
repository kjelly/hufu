package team

// Single-task execution: building the worker prompt, running the agent with
// status reporting, deliverable verification, and failure reflection.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/llmtimeout"
	"github.com/kjelly/hufu/internal/mcp"
	"github.com/kjelly/hufu/internal/sidecar"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
	"github.com/kjelly/hufu/internal/waitbudget"
)

// errCoordinatorToolFailure marks a direct coordinator tool error as a hard
// orchestration boundary. It is intentionally distinct from worker failures:
// workers can still report bounded partial results after collecting failure
// evidence, while coordinators must not continue making decisions from it.
var errCoordinatorToolFailure = errors.New("coordinator direct tool failure")

const repairFailurePreparation RepairFailureReason = "preparation_failed"

type coordinatorModelContinuation struct {
	Model      fantasy.LanguageModel
	Messages   []fantasy.Message
	System     string
	Tools      []fantasy.AgentTool
	ToolsSet   bool
	Preflight  *coordinatorRequestPreflight
	Invocation providerBoundInvocationContext
	Context    context.Context
}

// admitCoordinatorContext is the single coordinator admission boundary. It
// records every complete-request decision before the caller can cross into a
// provider, including a typed pre-provider CannotFit candidate.
func (c *Coordinator) admitCoordinatorContext(ctx context.Context, manager *ContextWindowManager, request ContextWindowRequest, phase, taskID string, attempt int) (ContextWindowAdmission, error) {
	if admission, err, handled := c.rejectBoundZeroCoordinatorAdmission(ctx, request, phase, taskID, attempt); handled {
		return admission, err
	}
	admission, err := manager.Admit(ctx, request)
	telemetry := c.newContextWindowTelemetry(EventContextWindowAdmission, request, admission, phase, taskID, attempt)
	if admission.Candidate != nil {
		telemetry.FallbackReason = "candidate_requires_final_admission"
	}
	if recordErr := c.recordContextWindowTelemetry(EventContextWindowAdmission, telemetry, taskID); recordErr != nil {
		if err != nil {
			return admission, errors.Join(err, recordErr)
		}
		return ContextWindowAdmission{}, recordErr
	}
	return admission, err
}

// rejectBoundZeroCoordinatorAdmission is the shared runner guard for a
// provider-bound request whose context capacity is unavailable. It must run
// before any registry-derived budget work, counting, compaction, or provider
// entry. The ContextWindowManager keeps its own direct-call guard as defense
// in depth for callers that do not pass through this coordinator boundary.
func (c *Coordinator) rejectBoundZeroCoordinatorAdmission(ctx context.Context, request ContextWindowRequest, phase, taskID string, attempt int) (ContextWindowAdmission, error, bool) {
	if !request.AdmissionContext.IsBound() || request.AdmissionContext.ContextWindow > 0 {
		return ContextWindowAdmission{}, nil, false
	}
	admission := ContextWindowAdmission{
		Decision:        ContextWindowCannotFit,
		RejectionReason: contextWindowReasonMetadataUnavailable,
	}
	metadataErr := &ContextWindowMetadataUnavailableError{ModelID: request.ModelID}
	telemetry := c.newContextWindowTelemetry(EventContextWindowAdmission, request, admission, phase, taskID, attempt)
	if recordErr := c.recordContextWindowTelemetry(EventContextWindowAdmission, telemetry, taskID); recordErr != nil {
		return admission, errors.Join(metadataErr, recordErr), true
	}
	return admission, metadataErr, true
}

// admitCoordinatorEarlierModel is the only coordinator model downshift
// boundary. It accepts only a compacted candidate that the current P1
// admission proved could not be sent, and independently admits each earlier
// configured model before constructing its continuation model.
func (c *Coordinator) admitCoordinatorEarlierModel(ctx context.Context, preflight *coordinatorRequestPreflight, messages []fantasy.Message, prompt string, stepNumber, maxOutputTokens int, currentModel string) (coordinatorModelContinuation, error) {
	if c == nil || preflight == nil || c.providerManager == nil {
		return coordinatorModelContinuation{}, nil
	}
	currentIndex := -1
	for i, entry := range c.modelList {
		if entry.ID == currentModel {
			currentIndex = i
			break
		}
	}
	if currentIndex <= 0 {
		return coordinatorModelContinuation{}, nil
	}
	fullSystem, fullTools := preflight.configuration()
	attempt, _ := ctx.Value(executionAttemptKey{}).(int)
	seen := make(map[string]bool)
	for i := currentIndex - 1; i >= 0; i-- {
		candidateID := strings.TrimSpace(c.modelList[i].ID)
		if candidateID == "" || seen[candidateID] || candidateID == currentModel {
			continue
		}
		seen[candidateID] = true
		candidateContext, candidateInvocation, err := c.resolveProviderBoundInvocationContextWithOutput(ctx, candidateID, nil, maxOutputTokens)
		if err != nil {
			continue
		}
		candidateAdmission := candidateInvocation.AdmissionContext
		candidateSpec := candidateInvocation.ModelContext
		candidateOutputReservation := candidateSpec.MaxOutputTokens
		// A downshift must not trade a proven CannotFit for an unknown
		// capacity: estimated candidates stay ineligible even though the
		// primary model admits its own estimate.
		if candidateSpec.IsEstimated || candidateSpec.ContextWindow <= 0 {
			continue
		}
		if agent.MessagesHaveMedia(messages) {
			candidateContext, err = c.withCoordinatorReferenceMetadata(candidateContext, candidateAdmission)
			if err != nil {
				continue
			}
		}
		candidatePreflight := newCoordinatorRequestPreflightWithAdmission(candidateID, prompt, fullSystem, fullTools, candidateAdmission)
		candidateSystem, candidateTools, applied, err := candidatePreflight.prepare(candidateContext, messages, prompt, candidateOutputReservation, stepNumber)
		if err != nil {
			continue
		}
		requestSystem, requestTools := fullSystem, fullTools
		if applied {
			requestSystem, requestTools = candidateSystem, candidateTools
		}
		manager := NewContextWindowManager(defaultCounter, nil)
		admission, err := c.admitCoordinatorContext(candidateContext, manager, ContextWindowRequest{
			ModelID: candidateID, System: requestSystem, Tools: requestTools, Messages: messages,
			Prompt: prompt, Window: candidateSpec.ContextWindow, ReservedOutputTokens: candidateOutputReservation,
			SafetyMarginTokens: candidateSpec.SafetyMarginTokens, StepNumber: stepNumber,
			AdmissionContext: candidateAdmission,
		}, "downshift_candidate", CoordTodoID, attempt)
		if err != nil || admission.Decision == ContextWindowCannotFit || admission.Messages == nil {
			continue
		}
		languageModelBackend, candidateTarget, backendErr := c.gatedAgentBackendForModel(candidateID)
		if backendErr != nil {
			continue
		}
		model, err := languageModelBackend.LanguageModel(candidateContext, candidateTarget)
		if err != nil {
			continue
		}
		model = agent.NewAdmittedLanguageModelWithContext(candidateID, model, c.providerAdmission(), candidateAdmission)
		payload := map[string]any{"from_model": currentModel, "to_model": candidateID, "request_tokens": admission.RequestTokens, "available": admission.Budget.Available, "step": stepNumber}
		if err := c.emitEvent(modelContinuationEventType, "coordinator", CoordTodoID, payload); err != nil {
			return coordinatorModelContinuation{}, fmt.Errorf("persist coordinator model continuation admission: %w", err)
		}
		downshift := c.newContextWindowTelemetry(EventContextWindowDownshift, ContextWindowRequest{ModelID: candidateID, AdmissionContext: candidateAdmission, ReservedOutputTokens: candidateOutputReservation, SafetyMarginTokens: candidateSpec.SafetyMarginTokens, Window: candidateSpec.ContextWindow, StepNumber: stepNumber}, admission, "downshift", CoordTodoID, attempt)
		downshift.Decision = "downshift"
		downshift.FallbackReason = "earlier_model_admitted"
		if err := c.recordContextWindowTelemetry(EventContextWindowDownshift, downshift, CoordTodoID); err != nil {
			return coordinatorModelContinuation{}, err
		}
		return coordinatorModelContinuation{
			Model: model, Messages: admission.Messages, System: candidateSystem, Tools: candidateTools,
			ToolsSet: applied, Preflight: candidatePreflight,
			Invocation: candidateInvocation,
			Context: withCoordinatorRequestPreflight(
				context.WithValue(candidateContext, modelKey{}, candidateID), candidatePreflight),
		}, nil
	}
	exhausted := c.newContextWindowTelemetry(EventContextWindowDownshift, ContextWindowRequest{ModelID: currentModel, ReservedOutputTokens: maxOutputTokens, StepNumber: stepNumber}, ContextWindowAdmission{Decision: ContextWindowCannotFit}, "downshift", CoordTodoID, attempt)
	exhausted.Decision = "exhausted"
	exhausted.FallbackReason = "no_admitted_candidate"
	if err := c.recordContextWindowTelemetry(EventContextWindowDownshift, exhausted, CoordTodoID); err != nil {
		return coordinatorModelContinuation{}, err
	}
	return coordinatorModelContinuation{}, nil
}

// acceptedTerminalResultStop is scoped to one worker stream invocation. The
// result tool flips it only after the occurrence transaction commits; the
// stream boundary then stops before Fantasy asks the model for another step.
// Keeping the occurrence identity here prevents a delayed or stale result
// from stopping a different retry or task.
type acceptedTerminalResultStop struct {
	mu       sync.Mutex
	identity submitResultRuntimeIdentity
	accepted bool
}

type acceptedTerminalResultStopKey struct{}

func (s *acceptedTerminalResultStop) markAccepted(identity submitResultRuntimeIdentity) {
	if s == nil || !validSubmitResultIdentity(identity) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accepted {
		return
	}
	if validSubmitResultIdentity(s.identity) && !sameTaskResultOccurrence(s.identity, identity) {
		return
	}
	s.identity = identity
	s.accepted = true
}

func (s *acceptedTerminalResultStop) isAcceptedFor(c *Coordinator, todoID string) bool {
	if s == nil || c == nil || strings.TrimSpace(todoID) == "" {
		return false
	}
	s.mu.Lock()
	identity, accepted := s.identity, s.accepted
	s.mu.Unlock()
	if !accepted || identity.TaskID != todoID {
		return false
	}
	active, ok := c.activeTaskResultOccurrence(todoID)
	return ok && sameTaskResultOccurrence(identity, active)
}

func (c *Coordinator) executeTask(parentCtx context.Context, task TaskDef, todoID string) (result string, returnErr error) {
	if taskHasMedia(task) {
		if err := c.validateNativeMediaTaskExecution(parentCtx, task, todoID); err != nil {
			return "", c.blockMediaTaskExecution(todoID, err)
		}
	}
	leafExecution := parentCtx.Value(leafExecutionKey{}) != nil
	if c != nil && strings.HasPrefix(todoID, primaryDecisionTaskPrefix) {
		item := c.todoItemByID(todoID)
		if err := validatePrimaryOccurrenceForExecution(item); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: task %q is owned by decision_engine", ErrDecisionOccurrenceWrongOwner, todoID)
	}
	// Extra-model leaves execute against a private Todo projection cloned from
	// the parent. Preserve the leaf's admitted target before that projection is
	// reloaded; otherwise replaying the parent item would retarget every leaf
	// to the primary backend when model names overlap.
	leafTarget := task.ResolvedExecutionTarget
	leafTopology := cloneExecutionTopology(task.ExecutionTopology)
	// Re-resolve the occurrence before any execution branch only when the Todo
	// is durable. The scheduler's TaskDef is mutable by design for local
	// coordination, and an ephemeral Todo is only a status carrier; replacing
	// the supplied definition would erase its execution semantics.
	modelOverlay := strings.TrimSpace(task.executionModelOverride)
	if c.isDurableTaskOccurrence(todoID) {
		if item := c.todoItemByID(todoID); item != nil {
			task = taskDefFromTodoItem(item)
			if leafExecution && modelOverlay != "" {
				task.executionModelOverride = modelOverlay
				task.Model = modelOverlay
				task.ModelTopology = []string{modelOverlay}
				if !leafTarget.IsZero() {
					task.ResolvedExecutionTarget = leafTarget
					task.ExecutionTopology = leafTopology
				}
			}
			if leafExecution && c.workerAgentOverride != nil {
				task.Execution.RequiresResult = false
			}
		}
	}
	if err := c.validateRunInputTaskExecution(task, leafExecution); err != nil {
		return "", err
	}
	if len(taskRequiredArtifactReads(task)) != 0 && (task.Sidecar || task.Action != nil || len(task.Execution.Steps) != 0 || len(task.Execution.ToolSequence) != 0 || len(task.ExecutionTopology) > 1 || leafExecution) {
		return "", fmt.Errorf("required_reads_unsupported_execution: use a single normal worker with built-in view")
	}
	// The worker-agent override is a deterministic test seam whose agents may
	// return plain text. Keep the fanout topology tests focused on parallel
	// leaf execution; production workers still receive the normal required
	// result contract.
	if leafExecution && c.workerAgentOverride != nil {
		task.Execution.RequiresResult = false
	}
	if taskHasMedia(task) {
		if err := c.validateNativeMediaTaskExecution(parentCtx, task, todoID); err != nil {
			return "", c.blockMediaTaskExecution(todoID, err)
		}
	}
	if output, handled, err := c.resumeReturnedCollectionTask(parentCtx, task, c.todoItemByID(todoID)); handled {
		return output, err
	}
	// The scheduler may hand us its mutable in-memory TaskDef (including a DAG
	// escalation attempt), but the occurrence was re-resolved above.
	// A checkpointed protocol-incomplete task has already run its worker. It
	// may only re-enter through the result-only repair gate; never recreate the
	// worker agent or replay its tools from this status.
	if c != nil && c.taskTracker != nil && todoID != "" {
		for _, item := range c.taskTracker.TodoList().Items() {
			if item != nil && item.ID == todoID && (item.Status == TaskProtocolIncomplete || item.ResultCandidate != nil && isInterruptedStatus(item.Status)) {
				if item.Status != TaskProtocolIncomplete {
					if err := c.commitTaskTransitionFromCurrent(parentCtx, item.ID, TaskProtocolIncomplete, "resuming preserved result candidate", item.Output, map[string]any{"protocol_checkpoint": true}); err != nil {
						return "", err
					}
					item = c.todoItemByID(item.ID)
				}
				if _, _, err := c.validateTaskOccurrenceAdmission(parentCtx, task, todoID, c.taskAttempt(todoID)); err != nil {
					detail := c.FailureDetail(err, FailureSourceError)
					c.PersistFailureWithClassAndStatusAndOutput(item.Agent, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, item.Output)
					return "", err
				}
				return c.resumeProtocolIncompleteTask(parentCtx, task, item)
			}
		}
	}
	if err := c.validateContractStructural(task, todoID); err != nil {
		return "", err
	}
	admittedEnvelope, err := c.prepareTaskExecutionEnvelope(parentCtx, task, todoID, leafExecution)
	if err != nil {
		return "", err
	}
	parentCtx = withTaskExecutionEnvelope(parentCtx, admittedEnvelope)
	// Static runtime actions and structured steps are executable task
	// occurrences too. Admit and arm their decision discipline before entering
	// either handler, so neither path can bypass a configured decision profile.
	if task.Action != nil {
		if c == nil || c.phaseWorkflow == nil {
			return "", fmt.Errorf("structured action %q has no runtime workflow", task.Action.Type)
		}
		if !leafExecution {
			disarmDecision, err := c.prepareTaskDecision(parentCtx, task, todoID)
			if err != nil {
				return "", err
			}
			defer disarmDecision()
		}
		return c.executeRuntimeAction(parentCtx, task, todoID)
	}
	if len(task.Execution.Steps) > 0 {
		if !leafExecution {
			disarmDecision, err := c.prepareTaskDecision(parentCtx, task, todoID)
			if err != nil {
				return "", err
			}
			defer disarmDecision()
		}
		return c.executeStructuredCoordinatorTask(parentCtx, task, todoID)
	}
	taskDesc := task.Goal
	if task.Constraints != "" {
		taskDesc += "\nconstraints: " + task.Constraints
	}

	agentDef, _, err := c.AgentPool().ResolveAgentName(task.Agent)
	if err != nil {
		c.PersistFailure(task.Agent, taskDesc, todoID, c.FailureDetail(err, "error"))
		return "", err
	}
	agentName := strings.ToLower(agentDef.Name)
	resolvedSideEffect, resolvedRecovery, resolvedReconcileTool := resolveTaskRecovery(agentDef, task)
	// Recovery decisions below operate on TaskDef, not the agent definition.
	// Materialize the resolved values once so diagnostics and retry policy do
	// not accidentally treat a workspace-writing worker as side_effect:none.
	task.SideEffect = resolvedSideEffect
	task.Recovery = resolvedRecovery
	task.ReconcileTool = resolvedReconcileTool

	// Decision formation and execution discipline run against the *resolved*
	// side effect, so the commit gate sees the class the task will actually
	// execute with. Both are no-ops for a task with no decision profile, which
	// is the default (spec §8, Phase 3.5).
	if !leafExecution {
		disarmDecision, decisionErr := c.prepareTaskDecision(parentCtx, task, todoID)
		if decisionErr != nil {
			c.PersistFailure(task.Agent, taskDesc, todoID, c.FailureDetail(decisionErr, "error"))
			return "", decisionErr
		}
		defer disarmDecision()
	}
	if len(agentDef.MCPTools) > 0 {
		defer func() {
			_ = c.mcpManager.UnloadAgentMCPServer(agentName)
		}()
	}

	// A Todo backed by the durable journal is an admitted occurrence. Its
	// persisted model owns the execution topology, so live ExtraModels must not
	// turn a retry or resume into a new fanout. Ephemeral tasks retain the
	// configured multi-model behavior below.
	if task.executionModelOverride == "" && c.shouldExecuteWithExtraModels(agentDef, todoID) {
		return c.executeTaskWithExtraModels(parentCtx, agentName, agentDef, task, todoID)
	}

	// Model selection is a runtime capability service so workers, local
	// providers, and tests share the same allowlist and precedence rules.
	resolvedModel, err := c.resolveTaskExecutionModel(agentDef, task, todoID)
	if err != nil {
		return "", err
	}
	_, frozenOccurrenceModel := c.frozenTaskOccurrenceModel(todoID)

	agentTimeout := time.Duration(c.session.Config.Timeout) * time.Second
	if agentDef.Timeout > 0 {
		agentTimeout = time.Duration(agentDef.Timeout) * time.Second
	}
	if agentTimeout <= 0 {
		agentTimeout = 600 * time.Second
	}

	priorWorksetRetry := priorWorksetRetryPause(c.todoItemByID(todoID))
	maxAttempts := c.effectiveWorkerMaxAttempts(agentDef) - priorWorksetRetry.AttemptsUsed
	if maxAttempts < 1 {
		return "", fmt.Errorf("workset occurrence has exhausted its worker retry budget")
	}

	expectedStatus := TaskPending
	if item := c.todoItemByID(todoID); item != nil && (item.Status == TaskPlanned || item.Source == TaskSourceSubagent && item.Status == TaskInProgress) {
		expectedStatus = item.Status
	}
	if err := c.CommitTaskTransition(parentCtx, todoID, expectedStatus, TaskInProgress, "", "", attemptStartMetadata(1)); err != nil {
		return "", fmt.Errorf("mark task started: %w", err)
	}
	var activeOccurrence submitResultRuntimeIdentity
	var activeOccurrenceOK bool
	// Every path after admission must leave canonical lifecycle state terminal
	// when it returns an error. The normal retry loop already persists its
	// classified decision; this postcondition covers deterministic pre-model
	// failures such as tool, context, and artifact preflight errors. A model
	// step refused by the run budget is not such a failure when a scheduler
	// owns the dispatch: no provider call was made and the scheduler returns
	// the occurrence to pending for resume. Callers without a scheduler
	// dispatch (direct-agent invocations, standalone resumes) still fail the
	// occurrence because nothing else would restore it.
	defer func() {
		if returnErr != nil && !schedulerOwnsStepRefusal(parentCtx, returnErr) {
			if activeOccurrenceOK {
				c.terminalizeTaskErrorIfUnresolved(todoID, returnErr, activeOccurrence)
			} else {
				c.terminalizeTaskErrorIfUnresolved(todoID, returnErr)
			}
		}
	}()
	c.reconcileTaskStatusProjection()
	if agentDef.Skills != "" {
		skills := strings.Split(agentDef.Skills, ",")
		for i, s := range skills {
			skills[i] = strings.TrimSpace(s)
		}
		c.taskTracker.TodoList().SetSkills(todoID, skills)
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))

	if c.think {
		c.emitThinkDelegation(agentName, taskDesc, resolvedModel)
	}

	c.report(c.newEvent("start").withAgent(agentName).withMessage(taskDesc).withModel(resolvedModel).withTodoID(todoID))
	prevAgent := c.getSnapshotField(func(s *currentSnapshot) string { return s.Agent })
	prevTask := c.getSnapshotField(func(s *currentSnapshot) string { return s.Task })
	prevTodoID := c.getSnapshotField(func(s *currentSnapshot) string { return s.TodoID })
	c.updateSnapshot(func(s *currentSnapshot) { s.Agent = agentName })
	c.updateSnapshot(func(s *currentSnapshot) { s.Task = taskDesc })
	c.updateSnapshot(func(s *currentSnapshot) { s.TodoID = todoID })
	defer func() {
		c.updateSnapshot(func(s *currentSnapshot) { s.Agent = prevAgent })
		c.updateSnapshot(func(s *currentSnapshot) { s.Task = prevTask })
		c.updateSnapshot(func(s *currentSnapshot) { s.TodoID = prevTodoID })
	}()
	taskTS := time.Now().Format("20060102-150405")
	if err := writeTaskFile(c.session.Workspace, c.session.Config.Name, agentName, taskTS, "working", taskDesc, ""); err != nil {
		log.Printf("warning: failed to write task file: %v", err)
	}

	timing := &taskTiming{}
	timing.reset()

	if task.PlanFirst && task.PlanID == "" {
		c.pendingPlansMu.Lock()
		existing := c.pendingPlans[todoID]
		c.pendingPlans[todoID] = &PlanEntry{
			TodoID: todoID,
			Agent:  agentName,
			Goal:   task.Goal,
			Status: "",
			ReviewCount: func() int {
				if existing != nil {
					return existing.ReviewCount
				}
				return 0
			}(),
			Task: task,
		}
		c.pendingPlansMu.Unlock()
	}

	var ag fantasy.Agent
	var exposedToolNames []string
	var authorizedToolNames []string
	var resolvedTools ResolvedWorkerTools
	resolvedTools = cloneResolvedWorkerTools(admittedEnvelope.Tools)
	exposedToolNames = resolvedTools.Names
	authorizedToolNames = resolvedTools.AuthorizedNames
	if c.workerAgentOverride != nil {
		ag = c.workerAgentOverride
	}

	// Instructions must only name tools this worker can actually call. The
	// stream gate is fail-closed, so inviting the worker to use an ungranted
	// tool converts an obedient worker into a dead attempt.
	granted := toolNameSet(exposedToolNames)

	var approvedPlan, instructions string
	if task.PlanFirst && task.PlanID != "" {
		c.pendingPlansMu.Lock()
		entry := c.pendingPlans[task.PlanID]
		if entry == nil {
			c.pendingPlansMu.Unlock()
			return "", fmt.Errorf("plan not found for id %s", task.PlanID)
		}
		planText := entry.PlanText
		c.pendingPlansMu.Unlock()

		approvedPlan = planText
		instructions = "Execute the approved plan above. You have already planned — now implement each step.\n" + c.sharedKnowledgeInstructions(granted)
	} else if task.PlanFirst {
		instructions = "Draft a detailed task execution plan before doing any work. Your plan should be a numbered list of concrete, actionable steps with brief descriptions. Consider your skills, available tools, and the project context. Call `submit_plan` with your complete plan when ready. Do NOT execute any steps yet — only plan."
	} else {
		instructions = "You are a domain expert. Determine your own implementation approach based on the goal above.\n" + c.sharedKnowledgeInstructions(granted)
	}
	verificationCriteria := ""
	protocolPrefix := instructions
	protocolInstructions := ""
	if task.Verify != "" && (!task.PlanFirst || task.PlanID != "") {
		runsFrom := c.projectDir
		if task.WorkerWorkspace.isolated() {
			// Each attempt of an isolated task has its own project copy.
			runsFrom = "the project root (your current working directory)"
		}
		verificationCriteria = completionVerificationInstructions(task.Verify, runsFrom)
	}
	// The result protocol is enforced for every non-sidecar task, so it has to
	// be stated. A worker that ends its turn with prose fails the contract, and
	// the failure is indistinguishable from real non-completion.
	if !task.PlanFirst || task.PlanID != "" {
		protocolInstructions = c.resultProtocolInstructions(todoID, task, granted)
		instructions += protocolInstructions
	}
	if taskUsesVerbatimTranscript(task) {
		instructions += "\n\n## Verbatim Output Contract\n\nhufu captures every tool call and tool result into a complete transcript artifact. Do not reproduce raw command output in your final response. Submit a concise structured result; the runner will attach the authoritative transcript manifest."
	}
	if agentDef != nil {
		if note := toolUsageNotes(granted); note != "" {
			instructions += note
		}
	}

	// SSH session tracking is handled by the ssh tool's response hint.
	// No coordinator-level tracking is needed - each SSH call is independent.

	skillContext, skillErr := c.buildSkillContextItems(agentDef, agentName, task.Goal, todoID, granted)
	if skillErr != nil {
		return "", fmt.Errorf("worker skill context preflight failed: %w", skillErr)
	}
	runtimeContext := ""
	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		execCtx := c.phaseWorkflow.executionContext()
		runtimeContext = formatRuntimeWorkflowContext(c.phaseWorkflow.State(), execCtx)
	}
	if item := c.todoItemByID(todoID); item != nil && item.WorksetBinding != nil {
		runtimeContext = appendWorksetWorkerRuntimeContext(runtimeContext, item.WorksetBinding)
	}

	contextFiles := make(map[string]string)
	if len(task.ContextFiles) > 0 {
		for _, f := range task.ContextFiles {
			content, err := readShared(c.session.Workspace, f)
			if err == nil && content != "" {
				contextFiles[f] = content
			}
		}
	}

	depResults := c.dependencyResultsForTaskWithContext(parentCtx, todoID)
	if err := c.validateDependencyPayloads(parentCtx, todoID, depResults); err != nil {
		return "", fmt.Errorf("worker dependency preflight failed: %w", err)
	}
	collectionPlans, err := c.fixedCollectionPlans(todoID)
	if err != nil {
		return "", fmt.Errorf("worker fixed collection preflight failed: %w", err)
	}
	collectionTransport, err := c.resultTransportForTask(agentDef, task)
	if err != nil {
		return "", err
	}
	collectionContext, err := resultFixedCollectionContextForTransport(collectionPlans, collectionTransport == agent.ResultTransportRuntime)
	if err != nil {
		return "", err
	}
	runtimeContext += collectionContext

	rawSTM, rawLTM := "", ""
	var canonicalMemory *CanonicalContextBundle
	canonical := task.InvariantVerification != ""
	request := c.newTaskContextRequest(task, todoID, 1, ContextTriggerTaskDispatch, agentName, agentDef.Role, nil)
	if !c.canonicalMemoryDisabled() && c.contextRepo != nil {
		canonical = true
	}
	if !c.historicalMemoryDisabled() && !canonical {
		rawSTM, rawLTM = LoadSTM(c.session.Workspace), LoadLTM(c.session.Workspace, c.session.Config.Name)
	}
	workerInput := buildWorkerContextInput(request, task, agentDef, approvedPlan, instructions, verificationCriteria, runtimeContext, skillContext)
	protocolSuffix := instructions[len(protocolPrefix)+len(protocolInstructions):]
	workerInput.RawSTM = rawSTM
	workerInput.RawLTM = rawLTM
	workerInput.ContextFiles = contextFiles
	workerInput.ConcurrentTasks = c.buildConcurrentTasksContext(todoID)
	workerInput.DependencyResults = depResults
	workerInput.CanonicalMemory = canonicalMemory
	workerInput.MaxAuxChars = maxWorkerAuxContextChars
	workerInput.DisableMemory = c.historicalMemoryDisabled()
	workerInput.DisableCanonicalMemory = c.canonicalMemoryDisabled()
	workerInput.ReportMemoryUses = memoryLearningEnabled(c.session.Config.MemoryLearning)
	workerInput.OriginalRequest = c.originalRequestFor(agentName)
	workerInput.RuntimeContext += c.requestAcceptancePrompt()
	workerInput.RunInputEvidence = c.sharedRunInputContext(agentName)
	parentCtx, err = c.bindRunInputTaskCheckout(parentCtx, agentName)
	if err != nil {
		return "", err
	}
	workerInput.RunInputEvidence = append(workerInput.RunInputEvidence, runInputCandidateEvidence(parentCtx)...)
	legacyPrompt := strings.Join([]string{task.Goal, task.Constraints, approvedPlan, instructions, verificationCriteria, runtimeContext}, "\n\n")

	var conversationHistory []fantasy.Message
	var transcript *taskTranscript
	var lastErr error
	// attemptsMade tracks how many attempts actually ran, since the loop can
	// exit early (sameFailure, an unfixable verify error, or context
	// cancellation) well before reaching maxRetries. The final failure
	// message must report this, not the configured cap, or forensics on a
	// 2-attempt exit reads "failed after 3 attempts" and looks inconsistent
	// with the "repeated failure after 2 attempts" persisted alongside it.
	attemptsMade := 0
	// changedState records whether any attempt may have changed state. A
	// worker-reported block from a task that changed nothing leaves delegation
	// open for the rest of the run.
	changedState := false
	// lastOutput keeps the most recent non-empty agent output so a final
	// failure (e.g. deliverable verification) does not discard findings the
	// coordinator could act on.
	var lastOutput string
	// appliedHint tracks the most recent reflection hint fed into a retry (and
	// the error that triggered it) so a rescued task can persist the lesson.
	var appliedHint, appliedHintTrigger string
	// Plan-first agents carry a submitPlanTool the escalated replacement would
	// lose, so escalation only applies to the normal execution path.
	escalate := taskEscalationEnabled(task, &c.session.Config, len(c.modelList)) &&
		(!task.PlanFirst || task.PlanID != "") && task.ExecutionRoute == nil
	// lastFingerprint tracks the previous attempt's failure fingerprint
	// so DecideRecovery can detect repeated failures via normalised digest
	// comparison (§6.1) rather than raw err.Error() equality.
	lastFingerprint := priorWorksetRetry.Fingerprint
	// Retry-context tracking (§6.1: retry prompt must include class,
	// evidence, prior command/exit, and explicit mutable fields).
	var lastClass TaskFailureClass      // previous attempt's failure class
	var lastTranscriptRef string        // previous attempt's opaque transcript artifact reference
	var lastVerifyCmd string            // previous attempt's verify command
	var lastVerifyExit int              // previous attempt's verify exit code (-1 = unknown)
	var lastExitCode *int               // previous attempt's worker exit code (nil = errored)
	var lastToolCall string             // previous attempt's last tool call name (if any)
	var lastToolInput string            // previous attempt's last tool call input (actual command)
	var lastToolResult string           // previous attempt's last tool result preview
	var lastToolResultErr bool          // previous attempt's last tool result was an error
	var lastPartialOutput string        // previous attempt's partial output (evidence)
	var lastSubmittedResult *TaskResult // previous structurally valid non-terminal handoff
	// A model that reaches work execution but cannot honour submit_result is a
	// capability failure, not evidence that it performed the requested write.
	// We permit exactly one clean re-dispatch only after every recorded tool
	// call is independently proven read-only. This path intentionally does not
	// weaken the normal fail-closed rule for any uncertain or mutating attempt.
	protocolCapabilityRetryUsed := false
	protocolFallbackModel := ""
	// A policy-denied attempt has no executable work to replay. Keep its
	// structured dispositions separate from ordinary failure evidence so the
	// one permitted retry receives deterministic correction instructions.
	var lastPolicyDeniedDispositions []ToolExecutionDisposition
	// isolated is the current attempt's private project copy for a task
	// with an isolated worker workspace. A world that never reached its
	// apply is discarded on every exit; the canonical project is untouched.
	var isolated *isolatedAttempt
	defer func() { c.closeIsolatedAttempt(parentCtx, isolated, "task_exit") }()
	// fallback is this dispatch's position in the occurrence's execution
	// route. A fallback attempt runs on the next candidate and does not use
	// the retry budget, so the loop bound grows with every fallback taken.
	fallback := newExecutionFallbackState(task.ExecutionRoute)
	if task.ExecutionRoute != nil && slices.Contains(task.ExecutionRoute.FallbackOn, ProviderRateLimited) {
		parentCtx = withRouteOwnedRateLimit(parentCtx)
	}
	// One service per call: a retry carries earlier tool messages, so its
	// references must stay readable across attempts.
	contextArtifacts := c.newContextArtifactService(todoID, task)
retryLoop:
	for attempt := 1; attempt <= maxAttempts+fallback.used; attempt++ {
		attemptsMade = attempt
		// A fallback attempt starts the new candidate from scratch, like a
		// first attempt: no retry statistics, reflection, or retry context.
		fallbackRound := fallback.beginAttempt(attempt)
		attemptTarget := fallback.target(task.ResolvedExecutionTarget)
		attemptModeCtx := context.WithValue(parentCtx, workerResultTargetKey{}, attemptTarget)
		transport, transportErr := c.resultTransportForTaskContext(attemptModeCtx, agentDef, task)
		if transportErr != nil {
			return "", transportErr
		}
		runtimeCollection := taskUsesResultCollection(task, transport)
		if attempt == 1 {
			// The initial start transition was committed before this loop.
			// Retries open their lease only after their own transition below.
			c.setCurrentTaskAttempt(todoID, attempt)
		}
		attemptIdentity, attemptIdentityOK := c.activeTaskResultOccurrence(todoID)
		if attemptIdentityOK {
			activeOccurrence = attemptIdentity
			activeOccurrenceOK = true
		}
		// Per-attempt tool call evidence — reset at the start of each
		// attempt to prevent stale data from a prior attempt or task.
		attemptEvidence := &toolCallEvidence{}
		var attemptSequence *taskToolSequence
		var collectionCtx context.Context
		var cancelCollection context.CancelFunc
		transcript = nil
		closeTranscript := func() {
			if cancelCollection != nil {
				cancelCollection()
				cancelCollection = nil
			}
			if transcript != nil {
				if closeErr := transcript.Close(); closeErr != nil {
					log.Printf("warning: close task transcript: %v", closeErr)
				}
				transcript = nil
			}
		}
		if taskUsesVerbatimTranscript(task) || task.Execution.RequiresResult || c.allowsFreeTextWorkerResult(task) ||
			(task.ResultContract != nil && task.ResultContract.Normalizer != "") {
			// Each attempt gets its own immutable transcript. The repair agent
			// is intentionally given no recorder, so it cannot alter this
			// execution evidence. Explicitly opted-in read-only free-text workers
			// need the same runner-owned evidence: their provider may omit
			// submit_result, but its prose must not become accepted completion
			// without an auditable record of the inspection that produced it.
			transcript, err = newTaskTranscriptForAttempt(c.session.Workspace, todoID, c.executionRunID, attempt, agentName)
			if err != nil {
				return "", err
			}
			// Fanout diagnostic files stay private; their sealed CAS evidence is
			// owned by the durable parent control plane.
			if c.isModelFanoutLeaf(todoID) {
				transcript.workspace = c.artifactStoreRootPath()
			}
		}
		if attempt > 1 {
			// §5.3: cancelled failures are excluded from retry, fingerprint
			// and anti-thrashing statistics. Classify via structured inputs
			// (parent context error carries the cancellation signal; the
			// stored verification result supplies the verify exit code so a
			// non-zero verify-command exit classifies as FailureVerify via
			// objective evidence rather than error-text matching, §5/§5.2)
			// and skip recordRetry for cancelled classes.
			//
			// The verify result read here is the *previous* attempt's result
			// (the failure being classified). Before clearing the todo-wide
			// slot, attach it to the previous attempt's ExecutionReceipt so
			// the verification evidence (command, exit code, stdout, stderr)
			// remains accessible for forensics (§5, §9). The slot is then
			// cleared so the new attempt starts without a stale todo-wide
			// verify result — otherwise an attempt that fails before reaching
			// verification would inherit the prior attempt's exit code and
			// misclassify (§5, §5.1).
			verifyResult := verifyResultForTodo(c, todoID)
			class := ClassifyTaskFailureStructured(FailureClassificationInput{
				Err:            lastErr,
				ContextErr:     parentCtx.Err(),
				ExitCode:       exitCodeFromVerifyResult(verifyResult),
				ExitCodeSource: ExitCodeSourceVerify,
				// §5.1: environment evidence (command not found / executable
				// unresolved) in the verify result must take precedence over
				// the exit code, so a verify command that itself fails to
				// resolve is not misclassified as a verification failure.
				ResolveFindings: environmentFindingsFromVerifyResult(verifyResult),
			})
			if !IsCancelledClass(class) && !fallbackRound {
				c.recordRetry(class)
			}
			// Retain the prior attempt's verification evidence on its
			// ExecutionReceipt before clearing the todo-wide slot, so
			// forensics can still access it (§5, §9 evidence retention).
			// Match on (runID, attempt) so a crash-resumed run does not
			// overwrite a prior run's receipt that shares the attempt
			// number.
			if verifyResult != nil {
				priorRunID := c.executionRunID
				if priorRunID == "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil {
					priorRunID = c.taskTracker.TodoList().RunID()
				}
				c.attachVerifyResultToReceipt(priorRunID, todoID, attempt-1, verifyResult)
				_ = c.taskTracker.TodoList().SetVerificationResult(todoID, nil)
			}
			// A submitted partial/failed/blocked result belongs to the prior
			// execution attempt. Preserve it in that attempt's receipt, but do
			// not let it satisfy RequiresResult before the new worker runs.
			// Activating the new lease below clears the prior candidate
			// atomically. Never clear it again after that activation: a new
			// submission must not be erased between opening and execution.
		}
		trigger := ContextTriggerTaskDispatch
		var failureContext *ContextFailure
		if attempt > 1 && !fallbackRound {
			trigger = ContextTriggerRetry
			failureContext = &ContextFailure{Class: lastClass, ErrorClass: string(lastClass), EvidenceRefs: []string{lastTranscriptRef}, ToolName: lastToolCall, ToolInputHash: hashContentKey(utils.RedactSecrets(lastToolInput)), ExitCode: lastExitCode}
			if lastErr != nil {
				failureContext.EvidenceRefs = append(failureContext.EvidenceRefs, redactRetryText(lastErr.Error(), 300))
			}
		}
		if attempt > 1 {
			if err := c.preflightTaskExecutionRetry(parentCtx, task, todoID); err != nil {
				closeTranscript()
				return "", err
			}
			detail := fmt.Sprintf("attempt %d/%d", attempt, maxAttempts)
			if fallbackRound {
				detail = fmt.Sprintf("fallback to %s", fallback.target(task.ResolvedExecutionTarget))
			}
			if err := c.commitTaskTransitionFromCurrent(parentCtx, todoID, TaskInProgress, detail, "", attemptStartMetadata(attempt)); err != nil {
				closeTranscript()
				return "", fmt.Errorf("mark retry task started: %w", err)
			}
			// Publish the new lease only after its lifecycle transition is
			// durable. Transcript finalization and error terminalization must
			// capture this same identity, not the preceding attempt's lease.
			c.setCurrentTaskAttempt(todoID, attempt)
			attemptIdentity, attemptIdentityOK = c.activeTaskResultOccurrence(todoID)
			if attemptIdentityOK {
				activeOccurrence, activeOccurrenceOK = attemptIdentity, true
			}
			if err := c.recordTaskExecutionRetryScope(parentCtx, task, todoID); err != nil {
				closeTranscript()
				return "", err
			}
			c.reconcileTaskStatusProjection()
			c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
			if !fallbackRound {
				c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("attempt %d/%d — continuing from previous progress", attempt, maxAttempts)))
			}
			if fallbackRound {
				// The one exception to the frozen-model reset below: a
				// fallback runs on the route candidate it moved to.
				resolvedModel = c.executionModelIDForTarget(fallback.target(task.ResolvedExecutionTarget), resolvedModel)
				protocolFallbackModel = ""
			} else if task.ExecutionRoute != nil {
				// A normal retry of a route-bound task runs on the primary.
				resolvedModel = c.executionModelIDForTarget(task.ResolvedExecutionTarget, resolvedModel)
				protocolFallbackModel = ""
			} else if frozenModel, frozen := c.frozenTaskOccurrenceModel(todoID); frozen {
				// Retry escalation and protocol capability fallback are model
				// selection, not a new admission. A frozen occurrence must stay
				// on its persisted model; a changed model needs a new occurrence.
				resolvedModel = frozenModel
				protocolFallbackModel = ""
			} else if protocolFallbackModel != "" {
				resolvedModel = protocolFallbackModel
				protocolFallbackModel = ""
				c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("retrying result-contract failure with fallback model %s", resolvedModel)).withTodoID(todoID))
			} else if escalate {
				if next := nextStrongerModel(c.modelList, resolvedModel); next != "" {
					if _, _, escErr := c.gatedAgentBackendForModel(next); escErr == nil {
						c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("escalating model %s → %s (attempt %d)", resolvedModel, next, attempt)).withTodoID(todoID))
						resolvedModel = next
					} else {
						c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("escalation to model %s failed, retrying with %s: %v", next, resolvedModel, escErr)).withTodoID(todoID))
					}
				}
			}
		}
		// Protocol tool schemas are derived from the durable Todo contract. A
		// retry transition can update that projection, so bind the complete
		// surface again at the attempt boundary instead of carrying a stale
		// provider/logical digest from the task-level preflight. The occurrence's
		// frozen dynamic authorization remains the ceiling for every rebind.
		// attemptTarget is the target this attempt runs on: the frozen primary,
		// or the route candidate a fallback moved to.
		attemptTools, resolveToolsErr := c.resolveAttemptWorkerTools(attemptModeCtx, task, todoID, agentDef)
		if resolveToolsErr != nil {
			closeTranscript()
			return "", fmt.Errorf("resolve worker tools for attempt %d: %w", attempt, resolveToolsErr)
		}
		resolvedTools = attemptTools
		authorizedToolNames = attemptTools.AuthorizedNames
		attemptCtx := parentCtx
		invocation := providerBoundInvocationContext{ModelID: resolvedModel}
		// Provider-bound context/profile admission is an LLM capability only.
		// Agent backends own their protocol and must reach dispatch without an
		// OpenAI-compatible metadata lookup or provider proxy startup.
		requiresProviderContext := c.workerAgentOverride == nil
		if requiresProviderContext && task.ResolvedExecutionTarget.IsZero() {
			return "", fmt.Errorf("task %q has no admitted execution target", todoID)
		}
		if requiresProviderContext {
			backend, backendErr := c.ExecutionRegistry().ResolveBackend(attemptTarget.Backend)
			if backendErr != nil {
				return "", backendErr
			}
			requiresProviderContext = backend.Kind() == execution.BackendKindLLM
			if _, bound := parentCtx.Value(runInputCheckoutKey{}).(runInputCheckout); bound && !requiresProviderContext {
				return "", c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), errors.New("the frozen input requires a worker backend using Hufu's local tools"))
			}
		}
		if requiresProviderContext {
			var bindErr error
			attemptCtx, invocation, bindErr = c.resolveProviderBoundInvocationContext(parentCtx, resolvedModel, agentDef)
			if bindErr != nil {
				closeTranscript()
				return "", fmt.Errorf("resolve worker provider context: %w", bindErr)
			}
		}
		// A terminal resume re-enters the same attempt number and keeps its
		// world; every new attempt copies the current canonical project.
		if isolated == nil || isolated.attempt != attempt {
			c.closeIsolatedAttempt(parentCtx, isolated, "superseded")
			isolated = nil
			prepared, prepareErr := c.prepareIsolatedAttempt(parentCtx, task, todoID, attempt)
			if prepareErr != nil {
				// An isolated task never falls back to the shared project.
				closeTranscript()
				c.PersistFailureWithClassAndStatus(agentName, taskDesc, todoID, c.FailureDetail(prepareErr, "error"), NeedsHuman, FailureEnvironment, TaskBlocked)
				return "", prepareErr
			}
			isolated = prepared
		}
		attemptCtx = c.withIsolatedAttempt(attemptCtx, isolated)
		request = c.newTaskContextRequest(task, todoID, attempt, trigger, agentName, agentDef.Role, failureContext)
		attemptArtifactScope, scopeErr := c.buildArtifactAccessScope(attemptModeCtx, todoID, attempt, task.Goal)
		if scopeErr != nil {
			closeTranscript()
			return "", fmt.Errorf("artifact scope preflight failed: %w", scopeErr)
		}
		if c.workerAgentOverride == nil {
			if err := c.validateBoundWorkerToolPolicy(attemptModeCtx, resolvedTools, agentDef, task, todoID, attemptArtifactScope); err != nil {
				closeTranscript()
				return "", fmt.Errorf("worker tool policy preflight failed: %w", err)
			}
		}
		retrievalQuery := request.RetrievalQuery()
		workerInput.ModelContext = invocation.ModelContext
		attemptInput := workerInput
		if !task.PlanFirst || task.PlanID != "" {
			protocolTask := task
			protocolTask.ResolvedExecutionTarget = attemptTarget
			attemptInput.AgentInstructions = protocolPrefix + c.resultProtocolInstructions(todoID, protocolTask, toolNameSet(resolvedTools.Names)) + protocolSuffix
		}
		attemptInput.Request = request
		if attempt > 1 && lastErr != nil && !fallbackRound {
			if len(lastPolicyDeniedDispositions) > 0 {
				attemptInput.FailureContext = buildPolicyDeniedRetryContext(lastPolicyDeniedDispositions)
			} else {
				attemptInput.FailureContext = buildRetryContextWithSubmittedResult(lastClass, lastErr, lastTranscriptRef, lastVerifyCmd, lastVerifyExit, lastExitCode, lastToolCall, lastToolInput, lastToolResult, lastToolResultErr, lastPartialOutput, lastSubmittedResult, task)
				failureEvidence := redactRetryText(lastErr.Error(), 500)
				if hint := c.reflectOnFailure(attemptCtx, agentName, task.Goal, failureEvidence); hint != "" {
					attemptInput.FailureContext += hint
					appliedHint = strings.TrimPrefix(hint, reflectionHeader)
					appliedHintTrigger = failureEvidence
					c.rememberDiagnosticHint(todoID, appliedHint)
				}
			}
		}
		// spec.md §9.3: a task reset by an authorized on_failure back-edge
		// carries the source task's canonical remediation evidence on its
		// TodoItem (dagScheduler.handleEvent). Include it on every attempt
		// of this occurrence, in addition to (not instead of) this task's
		// own same-attempt retry context above.
		if item := c.todoItemByID(todoID); item != nil && item.RemediationContext != nil {
			var remediationBuilder strings.Builder
			appendRemediationContext(&remediationBuilder, item.RemediationContext)
			if attemptInput.FailureContext != "" {
				attemptInput.FailureContext += "\n\n" + remediationBuilder.String()
			} else {
				attemptInput.FailureContext = remediationBuilder.String()
			}
		}
		var routeDecisions []ContextRouteDecision
		if canonical {
			bundle, decisions, _, routeErr := c.canonicalContextBundleForRequest(attemptCtx, request)
			if routeErr != nil {
				closeTranscript()
				return "", fmt.Errorf("worker context routing preflight failed: %w", routeErr)
			}
			attemptInput.CanonicalMemory = bundle
			routeDecisions = decisions
		}
		workerMemory, recallErr := c.recallWorkerMemory(withContextQueryIdentity(attemptCtx, request), agentDef, request)
		if recallErr != nil {
			closeTranscript()
			return "", fmt.Errorf("worker memory recall preflight failed: %w", recallErr)
		}
		attemptInput.WorkerMemory = workerMemory
		compiled, compileErr := c.compileWorkerContext(attemptCtx, attemptInput)
		if compileErr == nil {
			compileErr = validateRequiredEvidenceContext(attemptInput, compiled)
		}
		c.recordShadowTrace(attemptCtx, "worker", legacyPrompt, request, routeDecisions, attemptInput.ModelContext, compiled, compileErr)
		if compileErr != nil {
			closeTranscript()
			return "", fmt.Errorf("worker context preflight failed: %w", compileErr)
		}
		if strings.TrimSpace(compiled.Prompt) == "" {
			closeTranscript()
			return "", fmt.Errorf("worker context preflight failed: compiled prompt is empty")
		}
		contextManifest, buildManifestErr := BuildContextInjectionManifest(request, compiled, routeDecisions, agentName, time.Now().UTC(), c.session.Config.MemoryLearning)
		if buildManifestErr != nil {
			closeTranscript()
			return "", fmt.Errorf("worker context manifest preflight failed: %w", buildManifestErr)
		}
		if err := c.persistContextManifest(&contextManifest, attemptCtx); err != nil {
			closeTranscript()
			return "", fmt.Errorf("worker context manifest preflight failed: %w", err)
		}
		invariantRepairPrompt := ""
		if task.InvariantVerification != "" {
			invariantRepairPrompt, _, err = c.invariantRepairInstructions(todoID, attempt, contextManifest.ModelExecutionID)
			if err != nil {
				closeTranscript()
				return "", fmt.Errorf("worker invariant repair contract preflight failed: %w", err)
			}
		}
		attemptStarted := time.Now()
		runID := c.executionRunID
		if runID == "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil {
			runID = c.taskTracker.TodoList().RunID()
		}
		attemptManifest := buildMemoryInjectionManifestFromContextManifest(compiled, &contextManifest, runID, todoID, attempt, agentName, retrievalQuery, c.session.Config.MemoryLearning, c.memoryFanoutModelExecutionID(todoID))
		if err := c.persistMemoryManifest(attemptManifest); err != nil {
			closeTranscript()
			return "", fmt.Errorf("worker memory manifest preflight failed: %w", err)
		}
		// An empty unbound scope is still installed in the task context so
		// artifact backing roots are denied, but it is not a separate execution
		// attempt and must not create a placeholder receipt. Persist a scope
		// receipt when the attempt has an authorized artifact, managed-skill
		// capability, or bound workset contract so repair/resume can inspect the
		// exact immutable capability snapshot.
		persistScopeReceipt := attemptArtifactScope != nil && (len(attemptArtifactScope.AuthorizedRefs) > 0 || len(attemptArtifactScope.ManagedSkillRefs) > 0 || (c.todoItemByID(todoID) != nil && c.todoItemByID(todoID).WorksetBinding != nil))
		if persistScopeReceipt {
			committedScopeReceipt := &ExecutionReceipt{
				RunID: runID, TaskID: todoID, Attempt: attempt, ProducerID: agentName,
				OccurrenceAttempt: c.taskAttempt(todoID),
				ArtifactScope:     cloneArtifactAccessScope(attemptArtifactScope),
			}
			if err := c.setAttemptReceipt(todoID, committedScopeReceipt); err != nil {
				closeTranscript()
				return "", fmt.Errorf("commit artifact scope receipt: %w", err)
			}
		}
		currentPrompt := compiled.Prompt

		var output string
		var steps []fantasy.StepResult
		var workLimit outputLimitObservation
		var err error
		// attemptProviderTurnID is this attempt's diagnostic provider turn
		// identity (§20), captured only when dispatch went through an external
		// SubagentProvider — reset each attempt so a retry's receipt never
		// carries a stale prior turn id.
		var attemptProviderTurnID string
		var attemptProviderTranscriptRef string
		var externalCorrection *RepairProvenance
		checkpointStopped := false
		// attemptTokens is assigned inside the closure below and read after it
		// returns, so its growth-based snapshot (see attempt_budget.go) can
		// feed the no-progress budget without re-summing steps and
		// double-counting resent conversation history the way usageFromSteps
		// legitimately does for cost/receipt reporting.
		var attemptTokens *attemptBudget
		attemptDispositions := &attemptToolDispositions{}
		protocolFailure := false
		protocolCapabilityFallback := false
		policyDenialRepairExhausted := false
		protocolRepairTerminalFailure := false
		maskedRestatement := false
		// A worker that consumed its entire step budget was cut off; it did not
		// choose to stop. That distinction decides whether the follow-up turn
		// should ask it to finalize what it has or to change its approach.
		stepBudget := c.stepBudget(agentDef, agent.DefaultMaxSteps)
		dynamicInvocations := newDynamicInvocationAccumulator(stepBudget)
		// executedCalls records every tool call the gate let through, and
		// attemptContextErr the attempt's own context error; together they
		// decide whether a provider failure may fall back.
		executedCalls := &executedToolCallRecorder{}
		var attemptContextErr error
		func() {
			// Coordinator request shaping is scoped to the coordinator stream. A
			// worker must derive its context without that state so its own final
			// ResolvedWorkerTools remain authoritative at the provider boundary.
			taskCtx, cancel := tools.WithInteractiveAwareTimeout(withoutCoordinatorRequestPreflight(attemptCtx), agentTimeout)
			if attemptIdentityOK && attemptIdentity.RunID == c.executionRunID && attemptIdentity.Attempt == 1 {
				taskCtx = c.bindWorksetQuotaDrain(taskCtx, attemptIdentity, invocation.ModelID)
			}
			if runtimeCollection {
				collectionCtx, cancelCollection = taskCtx, cancel
			} else {
				defer cancel()
			}
			taskCtx, roundCancel := context.WithCancel(taskCtx)
			defer roundCancel()
			defer func() { attemptContextErr = taskCtx.Err() }()
			c.registerTerminalRound(todoID, roundCancel)
			defer c.unregisterTerminalRound(todoID)
			taskCtx = context.WithValue(workLimit.bind(taskCtx), todoIDKey{}, todoID)
			taskCtx = context.WithValue(taskCtx, executionAttemptKey{}, attempt)
			taskCtx = context.WithValue(taskCtx, workerAttemptStartedAtKey{}, attemptStarted)
			taskCtx = context.WithValue(taskCtx, modelKey{}, resolvedModel)
			taskCtx = context.WithValue(taskCtx, taskRequiresResultKey{}, task.Execution.RequiresResult)
			taskCtx = context.WithValue(taskCtx, workerRuntimeResultKey{}, runtimeCollection)
			taskCtx = c.bindDependencyViewCall(taskCtx, &contextManifest)
			taskCtx = withInvocationMetadata(taskCtx, invocationMetadataFromRequest(request, contextManifest))
			taskCtx = withProviderCostContext(taskCtx, providerCostContext{Agent: agentDef.Name, Role: agentDef.Role, Purpose: cost.PurposeWorker})
			if identity, ok := c.activeTaskResultOccurrence(todoID); ok {
				taskCtx = withSubmitResultRuntimeIdentity(taskCtx, identity)
			}
			if taskHasMedia(task) && !protocolRepairExecution(taskCtx) {
				conversationHistory, err = c.nativeWorkerMessages(taskCtx, todoID, currentPrompt, conversationHistory)
				if err != nil {
					return
				}
			}
			// Per-attempt tool call evidence (§6.1, P1b: per-attempt, not
			// coordinator-global, to prevent cross-task leakage).
			taskCtx = context.WithValue(taskCtx, toolCallEvidenceKey{}, attemptEvidence)
			taskCtx = withExecutedToolCallRecorder(taskCtx, executedCalls)
			taskCtx = context.WithValue(taskCtx, llmUsageReceiptExpectedKey{}, true)
			// The run-level budget is only observed at coordinator boundaries.
			// Give every worker attempt its own live guard so one TUI/debugging
			// loop cannot burn the entire run before returning control here.
			attemptTokens = newAttemptBudget(c.reliabilityConfig().MaxTokensPerAttempt)
			taskCtx = context.WithValue(taskCtx, attemptBudgetKey{}, attemptTokens)
			taskCtx = context.WithValue(taskCtx, tools.AgentNameKey, agentName)
			taskCtx = context.WithValue(taskCtx, workerStepBudgetKey{}, stepBudget)
			if task.Execution.SubmitAfterRequiredReads {
				taskCtx = context.WithValue(taskCtx, submitAfterRequiredReadsKey{}, true)
			}
			// Read-only teams that explicitly opt into free-text handoffs must
			// still get a usable final budget step.  Their contract deliberately
			// has no submit_result tool, so the terminal step below closes every
			// tool and asks for Markdown rather than exposing an impossible
			// submit_result-only interface.
			if c.allowsFreeTextWorkerResult(task) || runtimeCollection {
				taskCtx = context.WithValue(taskCtx, workerFreeTextFinalizationKey{}, true)
			}
			taskCtx = context.WithValue(taskCtx, tools.ToolExecutionDispositionReporterKey, newToolDispositionReporter(attemptDispositions, resolvedSideEffect, runID, todoID, attempt))
			// Let a poller see whether the process it is waiting on is still
			// alive. Without this a wait on a terminal that has already exited
			// runs to its full timeout: one real run lost 110 minutes that way.
			taskCtx = tools.WithTerminalLiveness(taskCtx, c.terminalLivenessProbe())
			taskCtx = context.WithValue(taskCtx, hooks.AgentNameKey, agentName)
			taskCtx = context.WithValue(taskCtx, hooks.TeamNameKey, c.session.Config.Name)
			taskCtx = context.WithValue(taskCtx, hooks.TaskDescKey, taskDesc)
			if transcript != nil {
				taskCtx = context.WithValue(taskCtx, taskTranscriptKey{}, transcript)
			}
			taskCtx = withDynamicToolInvocationSink(taskCtx, dynamicInvocations, dynamicInvocationDiagnosticsReporter(c, transcript, attemptEvidence, agentName, todoID))
			if len(agentDef.Guard) > 0 {
				taskCtx = context.WithValue(taskCtx, tools.GuardRulesKey, agentDef.Guard)
			}
			if allowedPaths := c.runtimeAllowedPaths(agentDef.AllowedPaths); len(allowedPaths) > 0 {
				taskCtx = context.WithValue(taskCtx, tools.AgentAllowedPathsKey, allowedPaths)
			}
			if readOnlyProjectSideEffect(resolvedSideEffect) {
				taskCtx = context.WithValue(taskCtx, tools.AgentReadOnlyExecutionKey, true)
			}
			if writePaths := c.runtimeAllowedWritePaths(); len(writePaths) > 0 {
				taskCtx = context.WithValue(taskCtx, tools.AgentAllowedWritePathsKey, writePaths)
				if command := c.boundedWorkflowBashCommand(task); command != "" {
					taskCtx = context.WithValue(taskCtx, tools.WorkflowBoundedBashKey, tools.WorkflowBoundedBash{Command: command})
				}
			}
			taskCtx, err = installTaskExecutionPathScope(taskCtx)
			if err != nil {
				err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), err)
				return
			}
			if agentDef.RestrictedPath != "" {
				taskCtx = context.WithValue(taskCtx, tools.AgentRestrictedPathKey, agentDef.RestrictedPath)
			}
			if c.noNet || agentDef.NoNet {
				taskCtx = context.WithValue(taskCtx, tools.AgentNetworkBlockKey, true)
			}
			if c.forceMCP || agentDef.ForceMCP {
				taskCtx = context.WithValue(taskCtx, tools.AgentForceMCPKey, true)
			}
			if c.unattended {
				taskCtx = context.WithValue(taskCtx, tools.UnattendedKey, true)
				taskCtx = context.WithValue(taskCtx, tools.AskUserChoiceSelectorKey, tools.AskUserChoiceSelector(func(ctx context.Context, question, qtype string, opts []tools.AskUserTUIOption, allowAny bool) (tools.AskUserResponse, error) {
					return c.chooseAskUserResponse(ctx, question, qtype, opts, allowAny)
				}))
			}
			if c.autoApprove {
				taskCtx = context.WithValue(taskCtx, tools.AutoApproveKey, true)
			}
			if attemptArtifactScope != nil {
				taskCtx = context.WithValue(taskCtx, artifactAccessScopeKey, cloneArtifactAccessScope(attemptArtifactScope))
				item := c.todoItemByID(todoID)
				policy := workerArtifactPathPolicy(agentDef, item != nil && item.WorksetBinding != nil, c.artifactScopePathCandidates(attemptArtifactScope))
				if item == nil {
					// Without a Todo neither restriction has ever applied.
					policy.DenyUnsupportedDeclaredTools = false
				}
				taskCtx = context.WithValue(taskCtx, tools.ArtifactPathPolicyKey, policy)
			}
			taskCtx = contextArtifacts.install(taskCtx, resolvedTools)
			taskCtx, err = bindRunInputToolScope(taskCtx)
			if err != nil {
				err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), err)
				return
			}

			workerDef := c.injectWorkerContext(taskCtx, agentDef)
			gatedTools := c.gatePolicyTools(resolvedTools.Tools)
			taskCtx = c.withEffectiveToolsAllowedForTask(taskCtx, workerDef, authorizedToolNames, task)
			taskCtx = withContextWindowRequestDescriptor(taskCtx, c.newContextWindowRequestDescriptorWithContext(taskCtx, resolvedModel, workerDef, gatedTools, agentName, "worker"))
			if sequence := newTaskToolSequenceWithBindings(task.Execution.ToolSequence, task.Execution.ToolInputSequence, task.Execution.ToolInputField, task.Execution.ToolInputValueSequence, task.Execution.ToolExpectedExitCodes, task.Execution.ToolInputCanonicalSequence, task.Execution.ToolInputTransformSequence); sequence != nil {
				attemptSequence = sequence
				taskCtx = context.WithValue(taskCtx, taskToolSequenceKey{}, sequence)
			}

			// Inject permanent session-level permissions
			c.sessionToolPermissionsMu.RLock()
			sessionPerms := make(map[string]bool, len(c.sessionToolPermissions))
			for k, v := range c.sessionToolPermissions {
				sessionPerms[k] = v
			}
			c.sessionToolPermissionsMu.RUnlock()
			taskCtx = context.WithValue(taskCtx, tools.AgentToolsSessionPermissionsKey, sessionPerms)

			// Provide callback to update session-level permissions
			taskCtx = context.WithValue(taskCtx, tools.ToolPermissionCallbackKey, tools.ToolPermissionCallback(func(name string, allowed bool) {
				c.sessionToolPermissionsMu.Lock()
				c.sessionToolPermissions[name] = allowed
				c.sessionToolPermissionsMu.Unlock()
			}))

			compiledResult := c.attemptResultContractSchema(task)
			var worksetInputLookup func() ([]string, error)
			if compiledResult != nil && compiledResult.worksetInputs != nil {
				worksetInputLookup = func() ([]string, error) {
					return c.verifiedResultWorksetInputIDs(taskCtx, todoID, compiledResult.worksetInputs)
				}
				if _, inputErr := worksetInputLookup(); inputErr != nil {
					err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), inputErr)
					return
				}
			}
			// Work declarations are bound from the sealed report after this turn;
			// an attempt that will not seal one cannot satisfy them.
			if declarationErr := workDeclarationAttemptError(task, compiledResult, attemptTarget, transport); declarationErr != nil {
				err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), declarationErr)
				return
			}
			_, inputErr := c.resultRuntimeInputValuesWithContext(taskCtx, withoutWorkDeclarationInputs(compiledResult), todoID)
			if inputErr != nil {
				err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), inputErr)
				return
			}
			pathContext, inputErr := c.resultWorksetPathContext(taskCtx, todoID, compiledResult)
			if inputErr != nil {
				err = c.blockTaskExecutionEnvelopePreflight(task, c.todoItemByID(todoID), inputErr)
				return
			}
			currentPrompt += pathContext
			var pathLookup func() (worksetPathSelection, error)
			if compiledResult != nil && compiledResult.worksetPaths != nil {
				pathLookup = func() (worksetPathSelection, error) {
					return c.verifiedWorksetPathSelection(taskCtx, todoID, compiledResult.worksetPaths)
				}
			}
			var runtimeInputLookup func(*CompiledResultContract) (map[string]any, error)
			if compiledResult != nil && len(compiledResult.runtimeInputs) > 0 {
				runtimeInputLookup = func(spec *CompiledResultContract) (map[string]any, error) {
					return c.resultRuntimeInputValuesWithContext(taskCtx, withoutWorkDeclarationInputs(spec), todoID)
				}
			}
			if c.workerAgentOverride != nil {
				output, steps, err = c.runAgentWithStatusAndHistory(taskCtx, ag, agentName, currentPrompt, conversationHistory, timing, c.planSubmissionStop(task, todoID)...)
			} else {
				// The durable target was admitted before task_created. All normal,
				// retry, and resume attempts resolve it through the unified registry;
				// a zero target is a broken admission invariant, never permission to
				// re-select a provider from legacy fields.
				target := attemptTarget
				if target.IsZero() {
					err = fmt.Errorf("task %q has no admitted execution target", todoID)
					return
				}
				backend, backendErr := c.ExecutionRegistry().ResolveBackend(target.Backend)
				if backendErr != nil {
					err = backendErr
				} else {
					var backendBinding *BackendBinding
					if durable := c.todoItemByID(todoID); durable != nil {
						backendBinding = durable.BackendBinding
					}
					attemptResult, runErr := func() (AttemptResult, error) {
						backendSem, policyErr := c.executionBackendSemaphore(target)
						if policyErr != nil {
							return AttemptResult{}, policyErr
						}
						backendSlot, acquireErr := acquireSem(taskCtx, backendSem)
						if acquireErr != nil {
							return AttemptResult{}, acquireErr
						}
						defer backendSlot.release()
						return runBackendAttempt(taskCtx, backend, AttemptRequest{
							RunID:                       runID,
							BranchID:                    c.activeBranchID(),
							TaskID:                      todoID,
							Attempt:                     attempt,
							Agent:                       agentDef,
							Task:                        task,
							Prompt:                      currentPrompt,
							ModelID:                     target.Model,
							ReasoningEffort:             c.effectiveReasoningEffort(agentDef, target),
							MaxSteps:                    stepBudget,
							Tools:                       cloneResolvedWorkerTools(resolvedTools),
							History:                     conversationHistory,
							ExecutionTarget:             target,
							BackendBinding:              backendBinding,
							ArtifactScope:               cloneArtifactAccessScope(attemptArtifactScope),
							sealFanoutResult:            c.isModelFanoutLeaf(todoID) && c.modelFanout.sealExternalResult,
							modelExecutionID:            contextManifest.ModelExecutionID,
							invariantRepairInstructions: invariantRepairPrompt,
							resultContractSchema:        compiledResult,
							resultEvidenceInputs:        c.dependencyResultsForTaskWithContext(taskCtx, todoID),
							resultRuntimeInputs:         runtimeInputLookup,
							resultWorksetInputIDs:       worksetInputLookup,
							resultWorksetPaths:          pathLookup,
							resultProjectClaims: func(input SubmitResultInput) (SubmitResultInput, error) {
								return c.projectResultClaims(withInvocationMetadata(taskCtx, invocationMetadataFromManifest(&contextManifest)), todoID, input)
							},
							timing: timing,
						})
					}()
					// An external provider's canonical result is Hufu-owned
					// Go code's own output (§9.3), not a provider claim —
					// route it through the same storage path hufu-local's
					// submit_result tool uses so both providers converge on
					// one receipt/verification/completion pipeline.
					if attemptResult.CanonicalResult != nil && runErr == nil {
						if compiledResult != nil && compiledResult.claimsProjection != nil && compiledResult.claimsProjection.Invariants != "" && attemptResult.CanonicalResult.StructuredPayload != nil {
							projected, projectionErr := projectClaimsInput(SubmitResultInput{StructuredPayload: attemptResult.CanonicalResult.StructuredPayload.Value}, compiledResult)
							if projectionErr != nil {
								runErr = withFailureClassOverride(projectionErr, FailureProtocol)
								attemptResult.CanonicalResult = nil
							} else {
								attemptResult.invariantClaims = projected.InvariantAssessments
							}
						}
						if attemptResult.CanonicalResult != nil {
							if attestErr := c.attestInvariantClaims(todoID, attempt, contextManifest.ModelExecutionID, attemptResult.invariantClaims, attemptResult.CanonicalResult); attestErr != nil {
								runErr = withFailureClassOverride(fmt.Errorf("external invariant attestation: %w", attestErr), FailureProtocol)
								attemptResult.CanonicalResult = nil
								attemptResult.invariantClaims = nil
							} else {
								c.attachTaskKnowledgeCoverage(todoID, attempt, contextManifest.ModelExecutionID, attemptResult.CanonicalResult)
								c.storeSubmittedTaskResult(todoID, attemptResult.CanonicalResult)
							}
						}
					}
					output, steps, err = attemptResult.Output, attemptResult.steps, runErr
					ag = attemptResult.agent
					attemptProviderTurnID = attemptResult.ProviderTurnID
					attemptProviderTranscriptRef = attemptResult.TranscriptRef
					externalCorrection = attemptResult.repairProvenance
				}
			}
			if _, stopped := asCheckpointControlError(err); stopped {
				closeTranscript()
				checkpointStopped = true
				return
			}
			if err == nil && !task.Execution.RequiresResult && len(steps) > 0 &&
				(strings.TrimSpace(output) == "" || (c.allowsFreeTextWorkerResult(task) && freeTextResultNeedsSummary(task, output))) {
				// The agent worked but did not produce an acceptable final message.
				// Give it one genuinely tool-free turn to summarize instead of
				// accepting a mid-narration fragment or re-running inspection from
				// scratch. Requires-result workers instead receive the dedicated
				// result-only finalization turn below, where submit_result is the
				// sole exposed tool.
				if rescued := c.rescueFinalSummary(taskCtx, ag, agentName, agentDef, resolvedModel, task, steps, timing); rescued != "" && validateTaskOutput(task, rescued) == nil {
					output = rescued
				} else if c.allowsFreeTextWorkerResult(task) {
					// This is an explicitly opted-in, read-only review task. Its
					// transcript remains the evidence, while this deterministic
					// result makes the limitation visible to the coordinator without
					// inventing a success claim. It is deliberately still a failed
					// attempt: a coverage-limited handoff cannot be marked done or
					// become eligible for the coordinator's success-only dispatch
					// protections. The normal retry policy decides whether the worker
					// gets another attempt.
					output = incompleteReadOnlyReviewSummary(len(steps))
					err = withFailureClassOverride(
						errors.New("free-text worker produced an incomplete review handoff; retry is required before accepting the task"),
						FailureExecution,
					)
				}
			}
		}()
		if checkpointStopped {
			return "", err
		}
		if _, handoff := err.(*requiredReadHistoryHandoff); handoff && !runtimeCollection && attemptContextErr == nil && parentCtx.Err() == nil {
			// Seal the original transcript and recheck coverage before entering
			// the result-only continuation. Sealing and validation can still fail.
			err = nil
			c.report(c.newEvent("step").withAgent(agentName).withMessage("required reads completed; ambiguous tool history requires result-only continuation").withTodoID(todoID))
		}
		if !attemptChangedNothing(steps, attemptDispositions, c.readOnlyToolCall) {
			changedState = true
		}
		transcriptRef := ""
		var collectionSealErr error
		var transcriptArtifact *ArtifactRef
		if transcript != nil {
			// Capture the worker's original final response before any repair
			// agent is started. The repair context intentionally does not carry
			// this recorder, so its output cannot mutate the original evidence.
			if recordErr := transcript.RecordAssistantOutput(output); recordErr != nil {
				failure := fmt.Errorf("record original task transcript: %w", recordErr)
				if runtimeCollection {
					collectionSealErr = failure
				} else if err == nil {
					err = failure
				}
			}
			if ref, manifestErr := transcript.Manifest(); manifestErr != nil {
				if err == nil || runtimeCollection {
					failure := fmt.Errorf("create original task transcript manifest: %w", manifestErr)
					if runtimeCollection {
						collectionSealErr = errors.Join(collectionSealErr, failure)
					} else {
						err = failure
					}
				}
			} else {
				transcriptArtifact = ref
				transcriptRef = ref.ID
			}
		}
		var checkoutErr error
		parentCtx, checkoutErr = captureRunInputWriterCheckout(parentCtx)
		if checkoutErr != nil {
			err = errors.Join(err, checkoutErr)
		}
		checkout, _ := parentCtx.Value(runInputCheckoutKey{}).(runInputCheckout)
		receipt := ExecutionReceipt{
			MediaInputDigest:                task.MediaInputDigest,
			InputCheckoutFingerprint:        checkout.fingerprint,
			InputCheckoutInitialFingerprint: checkout.initial,
			InputCheckoutHasVisibleChange:   checkout.hasVisibleChange,
			InputCheckoutEvidenceDigest:     checkout.evidenceDigest(),
			InputCheckoutAddedPaths:         slices.Clone(checkout.addedPaths),
			RunID:                           runID,
			TaskID:                          todoID,
			Attempt:                         attempt,
			OccurrenceAttempt:               c.taskAttempt(todoID),
			ExecutionTarget:                 receiptExecutionTarget(attemptTarget),
			Usage:                           receiptUsage(usageWithProgressTokens(steps, attemptTokens)),
			Model:                           resolvedModel,
			ModelExecutionID:                contextManifest.ModelExecutionID,
			StartedAt:                       attemptStarted,
			FinishedAt:                      time.Now(),
			ProducerID:                      agentName,
			ArtifactScope:                   cloneArtifactAccessScope(attemptArtifactScope),
			TranscriptRef:                   transcriptRef,
			Semantic:                        cloneSemanticRetrievalIdentity(contextManifest.Semantic),
			MemoryManifest:                  cloneMemoryInjectionManifest(attemptManifest),
			ContextManifest:                 cloneContextInjectionManifest(&contextManifest),
			StepBudget: &StepBudgetUsage{
				Used:      len(steps),
				Limit:     stepBudget,
				Exhausted: stepBudget > 0 && len(steps) >= stepBudget,
			},
			ToolDispositions: attemptDispositions.snapshot(),
			// Backend is frozen at task admission. SetExecutionReceipt repeats
			// this derivation from the durable Todo as the single persistence
			// boundary for direct, extra-model, and terminal receipt paths.
			Backend: execution.CanonicalTargetBackendName(attemptTarget.Backend),
			// Keep the provider-era value available to in-memory compatibility
			// consumers. ExecutionReceipt.MarshalJSON suppresses it whenever the
			// canonical Backend is present, so new durable receipts never
			// dual-write this retired identity.
			SubagentProvider:      task.SubagentProvider,
			ProviderTurnID:        attemptProviderTurnID,
			ProviderTranscriptRef: attemptProviderTranscriptRef,
		}
		submissionFailure := submissionFailureDetails(steps)
		externalSubmission, rejectedExternalSubmission := errors.AsType[*externalResultAdmissionError](err)
		_, attemptedExternalRepair := errors.AsType[*externalResultRepairError](err)
		attemptedExternalRepair = attemptedExternalRepair || externalCorrection != nil && err != nil
		var repairFailure RepairFailureReason
		if externalCorrection != nil || attemptedExternalRepair {
			submissionFailure.Reason = RepairFailureInvalidSchema
		} else if rejectedExternalSubmission {
			submissionFailure.Reason = externalSubmission.reason
		}
		if rejectedExternalSubmission {
			repairFailure = externalSubmission.reason
		}
		if item := c.todoItemByID(todoID); !runtimeCollection && item != nil && (normalizationContract(item) || task.Execution.SubmitAfterRequiredReads) && attemptIdentityOK {
			receipt.ResultWorkDispatchID = attemptIdentity.DispatchID
			receipt.ResultWorkOccurrenceRevision = attemptIdentity.OccurrenceRevision
		}
		if !runtimeCollection && err == nil {
			limit := workLimit.confirmedLimit(steps)
			receipt.WorkEmptyOutputLimit = limit != noEmptyLimit
			receipt.WorkReasoningOnlyLimit = limit == reasoningOnlyLimit
		}
		receipt.WorkSubmissionFailure = submissionFailure.Reason
		if id := submissionFailure.receiptID(todoID, attempt, 0); id != "" {
			receipt.WorkSubmissionRejection = c.captureStoppingSubmission(todoID, id)
		}
		receipt.InterruptedResultNormalization = submissionFailure.Normalization
		receipt.RepairProvenance = externalCorrection
		if rejectedExternalSubmission || attemptedExternalRepair {
			if receipt.RepairProvenance == nil {
				receipt.RepairProvenance = &RepairProvenance{Attempted: attemptedExternalRepair}
			}
			receipt.RepairProvenance.Success = false
			receipt.RepairProvenance.FailureReason = repairFailure
			receipt.RepairProvenance.Error = utils.TruncateRunes(utils.RedactSecrets(err.Error()), resultPayloadMaxErrors*resultPayloadErrorMaxRunes)
		} else if stopsResultSubmission(receipt.WorkSubmissionFailure) {
			receipt.RepairProvenance = &RepairProvenance{
				FailureReason:       receipt.WorkSubmissionFailure,
				SubmissionReceiptID: submissionFailure.receiptID(todoID, attempt, 0),
				Error:               schemaRepairDiagnostic(submissionFailure.diagnostic),
			}
		}
		receipt.ToolInvocations, receipt.ToolInvocationsTruncated = dynamicInvocations.snapshot()
		receipt.setToolLoopEvidence(err)
		if c.toolSequenceObservable(attemptTarget) {
			receipt.ToolSequence = toolSequenceRecord(executedCalls.snapshot())
		}
		receipt.CandidateIndex = fallback.candidateIndex()
		if fallbackRound {
			from := fallback.from
			receipt.FallbackFrom, receipt.FallbackFailureClass = &from, fallback.failureClass
		}
		if durable := c.todoItemByID(todoID); durable != nil && durable.BackendBinding != nil {
			receipt.ProviderSessionID = durable.BackendBinding.SessionID
			receipt.ExecutionWorldID = durable.BackendBinding.ExecutionWorldID
		}
		if isolated != nil {
			receipt.ExecutionWorldID = isolated.worldID()
		}
		if err == nil {
			zero := 0
			receipt.ExitCode = &zero
		}
		c.applyResultContractReceipt(todoID, c.GetTaskResult(todoID), &receipt)
		if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
			_ = c.setAttemptReceipt(todoID, &receipt)
		}
		if err != nil && c.isModelFanoutLeaf(todoID) && c.modelFanout.sealExternalResult {
			reason := localResultRejectionReason(err)
			if reason == RepairFailureCommit || reason == RepairFailureSource {
				closeTranscript()
				return "", &resultCollectionFailure{Reason: reason, Cause: err}
			}
		}
		if rejectedExternalSubmission {
			c.PersistFailureWithClassAndStatusAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, FailureSourceError), NeedsHuman, FailureProtocol, TaskBlocked, output)
			closeTranscript()
			return "", err
		}

		if strings.TrimSpace(output) != "" {
			lastOutput = output
		}
		// A terminal attach cancels the active model round and parks this task
		// until the human explicitly detaches. Re-use its recorded conversation
		// history and the same retry budget when control comes back.
		if !attemptedExternalRepair && c.waitForTerminalResume(parentCtx, todoID) {
			if len(conversationHistory) == 0 && len(steps) > 0 {
				conversationHistory = append(conversationHistory, fantasy.NewUserMessage(currentPrompt))
			}
			for _, step := range steps {
				conversationHistory = append(conversationHistory, step.Messages...)
			}
			attempt--
			closeTranscript()
			continue
		}
		deprecatedReport := runtimeCollection && errors.Is(err, errDeprecatedResultTransport) && parentCtx.Err() == nil
		if deprecatedReport {
			err = nil
			receipt.ExitCode = new(0)
		}
		err, terminalBlocked := c.finalizeTaskTerminalResources(parentCtx, todoID, err)
		if !terminalBlocked && errors.Is(err, errProviderRecoveryWallClock) && attemptIdentityOK && resolvedSideEffect == SideEffectNone && isolated == nil &&
			validArtifactID(transcriptRef) && c.GetTaskResult(todoID) == nil && c.toolSequenceObservable(attemptTarget) &&
			!slices.ContainsFunc(executedCalls.snapshot(), func(call executedToolCall) bool { return !c.readOnlyToolCall(call.name, call.input) }) {
			receipt.ExitCode = new(1)
			if saveErr := c.setAttemptReceipt(todoID, &receipt); saveErr != nil {
				closeTranscript()
				return "", fmt.Errorf("preserve paused workset attempt: %w", saveErr)
			}
			c.recordAttemptUsage(todoID, attempt, usageWithProgressTokens(steps, attemptTokens))
			closeTranscript()
			return "", c.pauseWorksetForBudget(parentCtx, attemptIdentity, output, errProviderRecoveryWallClock)
		}
		stoppedToolLoop := runtimeCollection && collectionSealErr == nil && !terminalBlocked && attemptContextErr == nil &&
			collectableToolLoop(parentCtx, err, task, attemptDispositions)
		if stoppedToolLoop {
			receipt.WorkStopReason = workStopToolLoop
			receipt.ExitCode = new(1)
			err = nil
			c.report(c.newEvent("step").withAgent(agentName).withTodoID(todoID).withMessage("tool loop stopped work; collecting retained evidence without work tools"))
		}
		// Any bounded continuation has already run. A report that is still cut
		// off or empty is collected as stopped work, never as a delivered one.
		reportIncomplete := runtimeCollection && err == nil && !terminalBlocked && !stoppedToolLoop && !deprecatedReport &&
			resolvedSideEffect == SideEffectNone && terminalReportMissing(steps)
		if reportIncomplete {
			receipt.WorkStopReason = workStopReportIncomplete
			c.report(c.newEvent("step").withAgent(agentName).withTodoID(todoID).withMessage("worker report is cut off or empty; collecting it as stopped work"))
		}
		if runtimeCollection && err == nil && !terminalBlocked {
			workUsageBudget := attemptTokens.snapshotForUsage()
			c.recordAttemptUsage(todoID, attempt, usageWithProgressTokens(steps, workUsageBudget))
			if collectionSealErr != nil {
				err = &resultCollectionFailure{Reason: RepairFailureCommit, Cause: collectionSealErr}
			} else if _, sealErr := sealVerbatimTaskTranscript(transcript); sealErr != nil {
				err = &resultCollectionFailure{Reason: RepairFailureCommit, Cause: sealErr}
			} else {
				if identity, ok := c.activeTaskResultOccurrence(todoID); ok {
					collectionCtx = withSubmitResultRuntimeIdentity(collectionCtx, identity)
				}
				collectionCtx = context.WithValue(collectionCtx, attemptBudgetKey{}, attemptTokens)
				stopReason := "work_returned"
				if receipt.StepBudget.Exhausted {
					stopReason = "step_budget"
				}
				if deprecatedReport {
					stopReason = "deprecated_result_transport"
				}
				if stoppedToolLoop {
					stopReason = workStopToolLoop
				}
				if reportIncomplete {
					stopReason = workStopReportIncomplete
				}
				collectionCtx = context.WithValue(collectionCtx, resultCollectionStopKey{}, stopReason)
				collectionCtx = withInvocationMetadata(collectionCtx, invocationMetadataFromManifest(&contextManifest))
				err = c.collectReturnedWork(collectionCtx, agentDef, receipt, output, currentPrompt)
				// Collector usage has its own admission/accounting. Later
				// work receipt projections must retain the original total.
				attemptTokens = workUsageBudget
				if err == nil && c.GetTaskResult(todoID) == nil {
					err = &resultCollectionFailure{Reason: RepairFailureCommit, Cause: errors.New("accepted collection result was not published")}
				}
				if err == nil && stoppedToolLoop {
					// The immutable work seal still contains exit_code=1. Only the
					// final attempt has now produced an accepted result with gaps.
					receipt.ExitCode = new(0)
					if saveErr := c.setAttemptReceipt(todoID, &receipt); saveErr != nil {
						err = &resultCollectionFailure{Reason: RepairFailureCommit, Cause: saveErr}
					}
				}
			}
			if err != nil {
				if isolated != nil {
					isolated.state = isolatedAttemptRetained
				}
				_ = c.setAttemptReceipt(todoID, &receipt)
				if errors.Is(err, errProviderRecoveryWallClock) && attemptIdentityOK && returnedCollectionCanResume(c.todoItemByID(todoID), err) {
					c.parkWorksetCollectionForQuota(attemptIdentity)
					closeTranscript()
					return "", err
				}
				c.recordCollectionStopReceipt(todoID, err)
				if !returnedCollectionCanResume(c.todoItemByID(todoID), err) {
					c.PersistFailureWithClassAndStatusAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, FailureSourceError), NeedsHuman, FailureProtocol, TaskBlocked, output)
				}
				closeTranscript()
				return "", err
			}
		}
		// A repeated rejected submit_result call means execution evidence was
		// produced but finalization is malformed. Route that structured protocol
		// failure through the existing result-only repair path instead of
		// classifying model-controlled arguments or replaying worker tools.
		resultProtocolLoop := isSubmitResultProtocolLoop(err) && task.Execution.RequiresResult && !terminalBlocked && parentCtx.Err() == nil
		if resultProtocolLoop {
			err = nil
			zero := 0
			receipt.ExitCode = &zero
			c.report(c.newEvent("step").withAgent(agentName).withMessage("submit_result validation loop detected; entering result-only protocol repair").withTodoID(todoID))
		}

		if err == nil && task.Execution.SubmitAfterRequiredReads && c.GetTaskResult(todoID) == nil && !stopsResultSubmission(receipt.WorkSubmissionFailure) {
			// A submit-only continuation can correct a report only after work
			// delivered all assigned ranges. Route unfinished reads through
			// normal execution recovery while the original lease is available.
			readCtx := withSubmitResultRuntimeIdentity(parentCtx, attemptIdentity)
			readCtx = withInvocationMetadata(readCtx, invocationMetadataFromRequest(request, contextManifest))
			if readErr := c.validateRequiredArtifactReadSubmission(readCtx, todoID); readErr != nil {
				err = withFailureClassOverride(readErr, FailureExecution)
			}
		}

		if err == nil {
			var typedRes *TaskResult
			c.pendingPlansMu.Lock()
			planEntry := c.pendingPlans[todoID]
			c.pendingPlansMu.Unlock()
			if planEntry != nil && planEntry.Status == "submitted" {
				c.pendingPlansMu.Lock()
				planEntry.Agent = agentName
				planEntry.Goal = task.Goal
				planEntry.Task = task
				c.pendingPlansMu.Unlock()
				if transitionErr := c.commitTaskTransitionFromCurrent(parentCtx, todoID, TaskPlanned, "", "", nil); transitionErr != nil {
					return "", transitionErr
				}
				c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
				c.report(c.newEvent("step").withAgent(agentName).withMessage("plan submitted").withTodoID(todoID))
				c.report(c.newEvent("done").withAgent(agentName).withMessage("plan submitted").withTodoID(todoID))
				c.recordAttemptUsage(todoID, attempt, usageWithProgressTokens(steps, attemptTokens))
				if c.forcePlanFirst {
					closeTranscript()
					return "", nil
				}
				closeTranscript()
				return planEntry.PlanText, nil
			}
			typedRes = c.GetTaskResult(todoID)
			// A worker that reports partial/failed/blocked has made a valid typed
			// handoff, but not a terminal completion. Preserve it on this exact
			// receipt and route it through normal recovery as an execution
			// failure; malformed submit_result data remains a protocol failure.
			// An external provider's canonicalized proposal is the same kind of
			// genuine structured handoff (isSubmittedResultSource) — without this,
			// a Codex-reported partial/failed/blocked status would silently sail
			// through to TaskDone instead of being classified as incomplete.
			if typedRes != nil && isSubmittedResultSource(typedRes.Source) {
				receipt.HandoffState = ResultHandoffSubmitted
				if schemaErr := validateSubmittedTaskResult(typedRes); schemaErr != nil {
					err = withFailureClassOverride(schemaErr, FailureProtocol)
					failedExit := 1
					receipt.ExitCode = &failedExit
					if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
						_ = c.setAttemptReceipt(todoID, &receipt)
					}
				} else if resultErr := validateCompletedTaskResult(typedRes); resultErr != nil {
					receipt.SubmittedResult = typedRes
					err = withFailureClassOverride(resultErr, FailureExecution)
					failedExit := 1
					receipt.ExitCode = &failedExit
					if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
						_ = c.setAttemptReceipt(todoID, &receipt)
					}
				}
			}
			if typedRes == nil {
				if task.Execution.RequiresResult {
					maskedRestatement = receipt.WorkSubmissionFailure == RepairFailureSource && c.canRestateMaskedText(parentCtx, c.todoItemByID(todoID), transcript)
					if reason := receipt.WorkSubmissionFailure; stopsResultSubmission(reason) && !maskedRestatement {
						err = stoppedWorkSubmissionError(&receipt)
						if canResumeDirectNormalization(c.todoItemByID(todoID)) {
							retainIsolatedNormalization(isolated, true)
							closeTranscript()
							return "", errors.Join(rejectLocalResult(reason, err), c.checkpointNormalizedContinuation(parentCtx, todoID, output))
						}
						err = c.persistStoppedWorkSubmission(agentName, task.Goal, todoID, output, err)
						closeTranscript()
						return "", err
					}
					budgetExhausted := receipt.StepBudget != nil && receipt.StepBudget.Exhausted
					safePolicyDenial := !task.Execution.SubmitAfterRequiredReads && !budgetExhausted && attemptDispositions.onlyPolicyDeniedToolCalls(steps) && parentCtx.Err() == nil
					if safePolicyDenial {
						receipt.HandoffState = ResultHandoffMissingAfterSafeDenial
						if protocolCapabilityRetryUsed {
							protocolFailure = true
							policyDenialRepairExhausted = true
							err = withFailureClassOverride(errors.New("policy-denied task omitted submit_result after its only safe fresh retry"), FailurePolicy)
						} else {
							protocolCapabilityFallback = true
							err = withFailureClassOverride(errors.New("worker tool call was denied before execution; applying deterministic policy repair"), FailureExecution)
						}
						if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
							_ = c.setAttemptReceipt(todoID, &receipt)
						}
					} else {
						// Protocol failure: the agent finished execution but omitted submit_result.
						// Classify as FailureProtocol, set task to protocol_incomplete,
						// and attempt single-step, tool-free repair allowing ONLY submit_result.
						protocolFailure = true
						// §8: the step budget covers work; result finalization gets its
						// own turn outside it. Distinguishing exhaustion from a genuine
						// protocol violation keeps the retry hint honest — telling a
						// truncated worker to "change your approach" is what turns a
						// nearly-finished task into a thrashing loop.
						receipt.HandoffState = handoffStateForMissingResult(budgetExhausted, attemptDispositions, steps, parentCtx.Err())
						protocolErrMsg := fmt.Sprintf("protocol-only failure for task %s (%s): agent omitted submit_result; entering protocol_incomplete for tool-free repair (class: %s)",
							todoID, agentName, string(FailureProtocol))
						protocolDetail := "protocol incomplete: missing required result"
						missingSteps := steps
						if task.Execution.SubmitAfterRequiredReads {
							missingSteps = protocolRepairTranscriptSteps(transcript)
						}
						omitted, rejection := missingResultDescription(attemptEvidence, missingSteps)
						if !omitted {
							protocolErrMsg = fmt.Sprintf("protocol-only failure for task %s (%s): submit_result was called but not accepted (%s); entering protocol_incomplete for tool-free repair (class: %s)",
								todoID, agentName, rejection, string(FailureProtocol))
							protocolDetail = "protocol incomplete: submit_result rejected: " + rejection
						}
						if budgetExhausted && omitted {
							protocolDetail = fmt.Sprintf("protocol incomplete: step budget exhausted (%d/%d steps) before submit_result", len(steps), stepBudget)
							protocolErrMsg = fmt.Sprintf("step budget exhausted for task %s (%s) after %d/%d steps; finalizing result from execution evidence",
								todoID, agentName, len(steps), stepBudget)
						}
						protocolFailureDetail := c.FailureDetail(errors.New(protocolDetail), FailureSourceError)
						// This is a recoverable checkpoint, not a terminal failure. Persisting it
						// through PersistFailure used to count the omission toward the irreversible
						// systemic circuit breaker before the result-only repair ran. Three repairs
						// that subsequently succeeded could therefore block unrelated pending work.
						// Commit only the lifecycle checkpoint here; the normal recovery decision
						// below calls PersistFailure exactly once if finalization actually fails.
						if transitionErr := c.commitTaskTransitionFromCurrent(parentCtx, todoID, TaskProtocolIncomplete, protocolFailureDetail, output, map[string]any{
							"protocol_checkpoint": true,
						}); transitionErr != nil {
							err = fmt.Errorf("persist protocol-incomplete checkpoint: %w", transitionErr)
							closeTranscript()
							return "", err
						}
						c.reconcileTaskStatusProjection()
						c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
						c.report(c.newEvent("step").withAgent(agentName).withMessage(protocolErrMsg).withTodoID(todoID))

						{
							observationEvidence, hasSuccessfulObservation, observationErr := c.protocolRepairObservations(parentCtx, todoID, transcript, steps)
							repairEvidence := utils.TruncateRunes(output, 12000) + observationEvidence
							rejectionSteps := steps
							if task.Execution.SubmitAfterRequiredReads {
								rejectionSteps = protocolRepairTranscriptSteps(transcript)
							}
							rejectedSubmission := protocolRepairRejectedSubmission(attemptEvidence, rejectionSteps)
							repairEvidence += rejectedSubmission
							// A repair turn can only restate evidence it is given. With
							// neither output text, a successful observation, nor a submission, a completed_with_gaps
							// result reports only that the evidence was missing, so it is
							// not accepted as a completion below.
							noRepairEvidence := strings.TrimSpace(output) == "" && !hasSuccessfulObservation && rejectedSubmission == ""
							finalizationBinding := c.taskFinalizationBinding(todoID, false)
							repairPrompt := fmt.Sprintf("## Goal\n%s\n\n## Bounded execution evidence\n%s\n\n## Repair Instructions\n%s", utils.TruncateRunes(task.Goal, 4000), repairEvidence, protocolRepairInstructions(rejectedSubmission != "" || resultProtocolLoop))
							if resultProtocolLoop || receipt.WorkSubmissionFailure == RepairFailureInvalidSchema {
								repairPrompt += fmt.Sprintf("\n## Runtime validation error\n%s\n", schemaRepairDiagnostic(repairValidationError(steps)))
							}
							if budgetExhausted {
								repairPrompt = fmt.Sprintf("## Goal\n%s\n\n## Bounded execution evidence\n%s\n\n## Finalization Instructions\nYou ran out of steps (%d/%d) before submitting a result. The evidence above is bounded and this turn is only for reporting it. Call submit_result exactly once using the bound result contract, and do NOT call any other tools or emit a prose final response. Use `success` only when fully met; otherwise use `partial` or `blocked` truthfully.", utils.TruncateRunes(task.Goal, 4000), repairEvidence, len(steps), stepBudget)
							}
							if stalledAtOutputLimit(steps) {
								repairPrompt += protocolRepairOutputLimitNote
							}
							repairPrompt += finalizationBinding
							// Result-only repair must be a clean tool context. Replaying the
							// original tool-call messages caused models to repeat a prior
							// `view`/`grep` call even though only submit_result is exposed.
							// The prompt already contains the worker's final output; provide
							// a bounded, text-only evidence summary rather than executable
							// tool history.
							repairPrompt += protocolRepairEvidenceSummary(steps, transcriptArtifact)
							repairAttempts := make([]RepairAttemptProvenance, 0, 2)
							var repairTools ResolvedWorkerTools
							var repairCallEvidence *toolCallEvidence
							repairTarget, repairModel, repairDef := attemptTarget, resolvedModel, agentDef
							var repairLimit *outputLimitObservation
							runRepair := func(prompt, rejected string, correction bool, history []RepairAttemptProvenance) ([]fantasy.StepResult, error) {
								repairLimit = new(outputLimitObservation)
								if observationErr != nil {
									return nil, observationErr
								}
								var repairAg fantasy.Agent
								workerCtx := withoutCoordinatorRequestPreflight(parentCtx)
								workerCtx = withInvocationMetadata(workerCtx, invocationMetadataFromRequest(request, contextManifest))
								if attemptArtifactScope != nil {
									workerCtx = context.WithValue(workerCtx, artifactAccessScopeKey, cloneArtifactAccessScope(attemptArtifactScope))
								}
								if task.InvariantVerification != "" {
									instructions, metadata, invariantErr := c.invariantRepairInstructions(todoID, attempt, contextManifest.ModelExecutionID)
									if invariantErr != nil {
										return nil, fmt.Errorf("prepare invariant protocol repair: %w", invariantErr)
									}
									prompt += instructions
									workerCtx = withInvocationMetadata(workerCtx, metadata)
								}
								var repairInvocation providerBoundInvocationContext
								if c.repairAgentOverride == nil {
									if repairTarget.IsZero() {
										return nil, fmt.Errorf("protocol repair requires an admitted execution target")
									}
									backend, backendErr := c.ExecutionRegistry().ResolveBackend(repairTarget.Backend)
									if backendErr != nil {
										return nil, fmt.Errorf("resolve protocol repair backend: %w", backendErr)
									}
									if backend.Kind() != execution.BackendKindLLM {
										return nil, fmt.Errorf("protocol result repair is unsupported for agent execution backend %q", repairTarget.Backend)
									}
									var bindErr error
									workerCtx, repairInvocation, bindErr = c.resolveProviderBoundInvocationContext(workerCtx, repairModel, repairDef)
									if bindErr != nil {
										c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("failed to resolve protocol repair provider context: %v", bindErr)).withTodoID(todoID))
										return nil, fmt.Errorf("resolve protocol repair provider context: %w", bindErr)
									}
								}
								if c.repairAgentOverride != nil {
									repairAg = c.repairAgentOverride
								} else if c.providerManager != nil {
									var rErr error
									resolvedRepairTools, resolveErr := c.ToolResolver().ResolveTaskTools(workerCtx, repairDef, WorkerToolResolutionRequest{
										Task: task, TodoID: todoID, Mode: WorkerToolResolutionResultRepair,
									})
									if resolveErr != nil {
										c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("failed to resolve protocol repair tools: %v", resolveErr)).withTodoID(todoID))
										return nil, fmt.Errorf("resolve protocol repair tools: %w", resolveErr)
									}
									repairTools = resolvedRepairTools
									gatedBackend, executionTarget, gatedErr := c.gatedAgentBackendForTarget(repairTarget)
									if gatedErr != nil {
										return nil, fmt.Errorf("resolve protocol repair execution backend: %w", gatedErr)
									}
									provider, providerErr := gatedBackend.AgentProvider(workerCtx, executionTarget)
									if providerErr != nil {
										return nil, fmt.Errorf("admit protocol repair provider access: %w", providerErr)
									}
									repairAg, rErr = c.createGatedAgent(workerCtx, provider, agent.AgentConfig{
										Def:               c.repairGenerationDef(repairDef, repairTarget, &receipt, history),
										TeamConfig:        &c.session.Config,
										WorkDir:           c.projectDir,
										MaxSteps:          1,
										InvocationModelID: repairModel,
										AdmissionContext:  repairInvocation.AdmissionContext,
									}, resolvedRepairTools.Tools)
									if rErr != nil {
										c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("failed to create protocol repair agent: %v", rErr)).withTodoID(todoID))
										return nil, fmt.Errorf("create protocol repair agent: %w", rErr)
									}
								}
								if repairAg == nil {
									return nil, errors.New("protocol result-only repair agent unavailable")
								}
								repairCtx := context.WithValue(workerCtx, tools.AgentToolsAllowedKey, []string{"submit_result"})
								repairCallEvidence = &toolCallEvidence{}
								repairCtx = context.WithValue(repairCtx, toolCallEvidenceKey{}, repairCallEvidence)
								repairCtx = context.WithValue(repairCtx, protocolRepairExecutionKey{}, true)
								repairCtx = withProtocolRepairToolEvidence(repairCtx, transcript)
								// Protocol repair has no separate execution receipt. The
								// parent worker context is receipt-backed, so override its
								// marker before accounting this auxiliary LLM stream.
								repairCtx = context.WithValue(repairCtx, llmUsageReceiptExpectedKey{}, false)
								repairCtx = context.WithValue(repairCtx, todoIDKey{}, todoID)
								repairCtx = context.WithValue(repairCtx, executionAttemptKey{}, attempt)
								repairCtx = context.WithValue(repairCtx, protocolRepairAttemptKey{}, len(history)+1)
								repairCtx = context.WithValue(repairCtx, modelKey{}, repairModel)
								repairCtx = context.WithValue(repairCtx, tools.AgentNameKey, agentName)
								// The protocol_incomplete transition above revoked the
								// worker's dispatch lease. Repair is the same attempt
								// continuing under a fresh lease, so re-activate one before
								// binding the identity submit_result is validated against;
								// the resumed repair path does the same thing.
								if !c.activeTaskResultOccurrenceExists(todoID) {
									c.setCurrentTaskAttempt(todoID, attempt)
								}
								if identity, ok := c.activeTaskResultOccurrence(todoID); ok {
									repairCtx = withSubmitResultRuntimeIdentity(repairCtx, identity)
									// This authorized same-attempt continuation owns the
									// result and its later transcript finalization too.
									attemptIdentity, attemptIdentityOK = identity, true
									activeOccurrence, activeOccurrenceOK = identity, true
								}
								repairCtx = withContextWindowRequestDescriptor(repairCtx, c.newContextWindowRequestDescriptorWithContext(repairCtx, repairModel, repairDef, repairTools.Tools, agentName, "protocol-repair"))
								repairCtx = context.WithValue(repairCtx, hooks.AgentNameKey, agentName)
								repairCtx = context.WithValue(repairCtx, hooks.TeamNameKey, c.session.Config.Name)
								repairCtx = context.WithValue(repairCtx, hooks.TaskDescKey, taskDesc)
								repairCtx = context.WithValue(repairCtx, taskToolSequenceKey{}, attemptSequence.protocolRepairSequence())

								preparedPrompt, prepareErr := c.prepareAuxiliaryPrompt(repairCtx, "result_repair", prompt)
								if prepareErr != nil {
									return nil, fmt.Errorf("prepare protocol repair prompt: %w", prepareErr)
								}
								if correction {
									if err := c.reserveProtocolSchemaCorrection(todoID, agentName, omitRejectedSubmission(prompt, rejected), len(history)+1, history); err != nil {
										return nil, err
									}
								}
								_, repairSteps, callErr := c.runAgentWithStatusAndHistory(repairLimit.bind(repairCtx), repairAg, agentName, preparedPrompt, nil, timing, fantasy.StepCountIs(1))
								typedRes = c.GetTaskResult(todoID)
								return repairSteps, callErr
							}

							correction := maskedRestatement || receipt.WorkSubmissionFailure == RepairFailureInvalidSchema
							repairSteps, repairErr := runRepair(repairPrompt, rejectedSubmission, correction, nil)
							repairSuccess := typedRes != nil && isLocalSubmittedResultSource(typedRes.Source) && validateCompletedTaskResult(typedRes) == nil
							repairDiagnostic := repairValidationError(repairSteps)
							if observationErr != nil {
								repairDiagnostic = observationErr.Error()
							}
							// §7: classify the repair failure sub-reason so the next-step
							// disposition is driven by evidence rather than a generic
							// "protocol failed" message. progress_not_final and
							// no_evidence reclassify the task as an execution failure
							// (the worker reported a progress update, or nothing at all)
							// and must not count toward protocol repair statistics.
							var repairReason RepairFailureReason
							var reclassifyExecution bool
							if repairErr != nil {
								repairReason = repairFailurePreparation
							} else {
								repairReason, reclassifyExecution = classifyRepairFailure(repairSteps, typedRes)
							}
							if repairSuccess && noRepairEvidence && typedRes.Status == TaskResultStatusCompletedWithGaps {
								repairSuccess = false
								repairReason, reclassifyExecution = RepairFailureNoEvidence, true
							}
							repairSubmissionFailure := submissionFailureDetails(repairSteps)
							repairAttempts = append(repairAttempts, RepairAttemptProvenance{
								Attempt:                        1,
								InvocationRunID:                c.executionRunID,
								Success:                        repairSuccess,
								Prompt:                         omitRejectedSubmission(repairPrompt, rejectedSubmission),
								SubmittedResult:                typedRes,
								FailureReason:                  repairReason,
								Error:                          repairDiagnostic,
								Model:                          repairModel,
								EmptyOutputLimit:               repairLimit.confirmed(repairSteps),
								Generation:                     protocolRepairGenerationDiagnostic(repairSteps),
								InterruptedResultNormalization: repairSubmissionFailure.Normalization,
								SubmissionReceiptID:            repairSubmissionFailure.receiptID(todoID, attempt, 1),
							})

							// Schema correction, failed preparation and a missing tool
							// call share one final result-only turn for grounded reports.
							// Retain the original observations and never replay tools.
							retryFinalization := !maskedRestatement && hasSuccessfulObservation &&
								c.shouldRetryFinalization(task, todoID, repairReason, repairErr) && parentCtx.Err() == nil
							if retryFinalization {
								decision, target := c.emptyLimitDecision(&receipt, repairAttempts[0], attemptTarget)
								repairAttempts[0].RetryDecision = decision
								if decision == switchEmptyLimit {
									repairTarget, repairModel = target, target.String()
									copyDef := *agentDef
									copyDef.Generation.Model = repairModel
									repairDef = &copyDef
									if reserveErr := c.reserveEmptyLimitFallback(c.todoItemByID(todoID), agentName, repairModel, repairAttempts); reserveErr != nil {
										closeTranscript()
										return "", reserveErr
									}
								}
								if decision != "" {
									c.report(c.newEvent("step").withAgent(agentName).withMessage(decision).withTodoID(todoID))
								}
							}
							for !maskedRestatement && !repairSuccess && len(repairAttempts) < protocolRepairLimit(receipt.WorkSubmissionFailure, repairAttempts) &&
								(repairReason == RepairFailureInvalidSchema || retryFinalization) {
								typedRes = nil
								// If the worker only observed evidence, the first repair is
								// the first actual submission. Preserve that rejected report
								// too; the schema-only turn cannot reconstruct its findings
								// or artifact IDs from the worker's short final message.
								schemaRejectedSubmission := rejectedSubmission
								schemaEvidence := repairEvidence
								if latest := protocolRepairRejectedSubmission(repairCallEvidence, repairSteps); latest != "" {
									schemaRejectedSubmission = latest
								}
								if schemaRejectedSubmission != "" && schemaRejectedSubmission != rejectedSubmission {
									schemaEvidence += schemaRejectedSubmission
								}
								schemaRepairPrompt := fmt.Sprintf("## Goal\n%s\n\n## Schema-only repair\nThe previous submit_result call was rejected because its arguments did not match the active result schema. Correct the exact runtime validation error below. This is the final repair attempt. Call submit_result exactly once with corrected schema and preserve only the bounded execution evidence below. Do NOT execute work, call any other tools, or emit a prose final response.\n\n## Runtime validation error\n%s\n%s\n## Bounded execution evidence\n%s%s", utils.TruncateRunes(task.Goal, 4000), schemaRepairDiagnostic(repairDiagnostic), schemaRepairRejectionNote(rejectedSubmission), schemaEvidence, finalizationBinding)
								if repairReason != RepairFailureInvalidSchema && retryFinalization {
									schemaRepairPrompt = resultOnlyRetryPrompt(repairPrompt, repairReason, repairAttempts, true)
									if repairErr != nil {
										schemaRepairPrompt += "\n" + fenceUntrusted("text", schemaRepairDiagnostic(repairErr.Error()))
									}
								}
								schemaRepairSteps, schemaRepairErr := runRepair(schemaRepairPrompt, schemaRejectedSubmission, repairReason == RepairFailureInvalidSchema, repairAttempts)
								repairSuccess = typedRes != nil && isLocalSubmittedResultSource(typedRes.Source) && validateCompletedTaskResult(typedRes) == nil
								if schemaRepairErr != nil {
									repairErr = schemaRepairErr
									repairReason = repairFailurePreparation
									reclassifyExecution = false
								} else {
									repairReason, reclassifyExecution = classifyRepairFailure(schemaRepairSteps, typedRes)
								}
								if repairSuccess && noRepairEvidence && typedRes.Status == TaskResultStatusCompletedWithGaps {
									repairSuccess = false
									repairReason, reclassifyExecution = RepairFailureNoEvidence, true
								}
								repairSubmissionFailure = submissionFailureDetails(schemaRepairSteps)
								repairAttempts = append(repairAttempts, RepairAttemptProvenance{
									Attempt:                        len(repairAttempts) + 1,
									InvocationRunID:                c.executionRunID,
									Success:                        repairSuccess,
									Prompt:                         omitRejectedSubmission(schemaRepairPrompt, schemaRejectedSubmission),
									SubmittedResult:                typedRes,
									FailureReason:                  repairReason,
									Error:                          repairValidationError(schemaRepairSteps),
									Model:                          repairModel,
									EmptyOutputLimit:               repairLimit.confirmed(schemaRepairSteps),
									Generation:                     protocolRepairGenerationDiagnostic(schemaRepairSteps),
									InterruptedResultNormalization: repairSubmissionFailure.Normalization,
									SubmissionReceiptID:            repairSubmissionFailure.receiptID(todoID, attempt, len(repairAttempts)+1),
								})
								repairSteps = schemaRepairSteps
								repairDiagnostic = repairValidationError(schemaRepairSteps)
								retryFinalization = hasSuccessfulObservation && c.shouldRetryFinalization(task, todoID, repairReason, repairErr) && parentCtx.Err() == nil
							}
							// A read-only worker may produce a complete Markdown handoff in
							// its final assistant message but omit the typed tool call. Promote
							// only when the runtime can prove the attempt used observation-only
							// tools and the declared evidence contract validates the full text.
							// This preserves the typed-result/report pipeline without allowing
							// an incomplete or mutating free-text claim to become success.
							if task.InvariantVerification == "" && !correction && !protocolSchemaCorrectionConsumed(repairAttempts) && !repairSuccess && !reclassifyExecution && typedRes == nil &&
								!isTerminalResultSubmissionFailure(repairReason) &&
								resolvedSideEffect == SideEffectNone && protocolAttemptWasReadOnly(steps, c.readOnlyToolCall) {
								if promoted := promoteValidatedReadOnlyHandoff(task, todoID, agentName, output); promoted != nil {
									c.attachTaskKnowledgeCoverage(todoID, attempt, contextManifest.ModelExecutionID, promoted)
									c.storeSubmittedTaskResult(todoID, promoted)
									typedRes = promoted
									repairSuccess = true
									repairReason = ""
									last := &repairAttempts[len(repairAttempts)-1]
									last.Success = true
									last.FailureReason = ""
									last.SubmittedResult = promoted
								}
							}
							if receipt.ResultWorkDispatchID == "" {
								receipt.FinishedAt = time.Now()
							}
							repairPromptForReceipt := repairPrompt
							if len(repairAttempts) > 0 {
								repairPromptForReceipt = repairAttempts[len(repairAttempts)-1].Prompt
							}
							receipt.RepairProvenance = &RepairProvenance{
								Attempted:       true,
								Success:         repairSuccess,
								Prompt:          repairPromptForReceipt,
								SubmittedResult: typedRes,
								RepairAttempts:  len(repairAttempts),
								History:         repairAttempts,
							}
							if repairErr != nil && !repairSuccess {
								receipt.RepairProvenance.Error = repairErr.Error()
							}
							if repairSuccess {
								if typedRes != nil && typedRes.Source == "promoted_free_text" {
									receipt.HandoffState = ResultHandoffPromotedFreeText
								} else {
									receipt.HandoffState = ResultHandoffSubmitted
								}
								c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("protocol repair succeeded for task %s after %d attempt(s)", todoID, len(repairAttempts))).withTodoID(todoID))
							} else {
								receipt.RepairProvenance.FailureReason = repairReason
								// Capture the submitted status (if any) before preserving the
								// result as evidence for the error message.
								submittedStatus := ""
								if typedRes != nil {
									submittedStatus = typedRes.Status
								}
								if reclassifyExecution {
									// §7: progress_not_final — the submitted result was a
									// progress update (partial/failed/blocked), not a final
									// outcome. Reclassify as FailureExecution so the retry
									// loop may re-dispatch the worker (subject to the
									// replay policy), and do not count this attempt toward
									// protocol repair statistics.
									protocolFailure = false
									receipt.SubmittedResult = typedRes
									if repairReason == RepairFailureNoEvidence {
										err = withFailureClassOverride(
											fmt.Errorf("execution failure (reclassified from protocol repair: the worker left neither output text nor a submit_result call, so the repaired %q result reports missing evidence rather than the task outcome) for task %s (%s)", submittedStatus, todoID, agentName),
											FailureExecution,
										)
									} else {
										err = withFailureClassOverride(
											fmt.Errorf("execution failure (reclassified from protocol repair: worker reported status %q via submit_result; task is not complete) for task %s (%s)", submittedStatus, todoID, agentName),
											FailureExecution,
										)
									}
									receipt.RepairProvenance.Error = err.Error()
								} else {
									// Preserve the worker's original output as a low-confidence,
									// provisional result. It is evidence for reconciliation, not
									// a successful terminal result and never marks the task done.
									recovered := ParseFreeTextResult(utils.TruncateRunes(output, 12000))
									if strings.TrimSpace(output) == "" && !hasSuccessfulObservation {
										recovered.Status = TaskResultStatusBlocked
										recovered.Summary = "Runtime could not obtain the required structured result; no usable execution evidence was produced."
									} else {
										recovered.Status = TaskResultStatusPartial
										evidence := utils.TruncateRunes(output, 12000)
										recovered.Summary = "Runtime obtained execution evidence but result finalization failed; work is partial and requires reconciliation."
										if evidence != "" {
											recovered.Summary += " Evidence: " + evidence
										}
										recovered.Details = evidence
									}
									recovered.TaskID = todoID
									recovered.Agent = agentName
									recovered.Source = "recovered_protocol"
									protocolRepairTerminalFailure = true
									if transcriptArtifact != nil {
										copyRef := *transcriptArtifact
										recovered.RawOutputRef = &copyRef
									}
									c.attachTaskKnowledgeCoverage(todoID, attempt, contextManifest.ModelExecutionID, recovered)
									c.storeSubmittedTaskResult(todoID, recovered)
									typedRes = recovered
									receipt.RepairProvenance.SubmittedResult = recovered
									if repairErr != nil {
										err = fmt.Errorf("protocol repair preparation failed (class: %s, reason: %s) for task %s (%s): %w",
											string(FailureProtocol), string(repairReason), todoID, agentName, repairErr)
									} else {
										err = fmt.Errorf("protocol failure (class: %s, reason: %s) for task %s (%s): agent produced output but failed protocol repair to submit_result",
											string(FailureProtocol), string(repairReason), todoID, agentName)
									}
									err = withFailureClassOverride(err, FailureProtocol)
									receipt.RepairProvenance.Error = err.Error()
									if _, diagnostic := stoppingSubmissionEvidence(&receipt); diagnostic != "" {
										receipt.RepairProvenance.Error = diagnostic
									}
								}
							}
							if !repairSuccess && repairReason == RepairFailureNoToolCall && !budgetExhausted && !correction &&
								!protocolSchemaCorrectionConsumed(repairAttempts) &&
								!protocolCapabilityRetryUsed && !c.protocolRepairUsesToolEvidence(todoID) && (protocolAttemptWasReadOnly(steps, c.readOnlyToolCall) || attemptDispositions.onlyPolicyDeniedToolCalls(steps)) && parentCtx.Err() == nil {
								// No state-changing tool ran, so one fresh worker attempt is
								// safe. Override the provisional protocol error only after the
								// normal protocol branch has built its evidence; otherwise that
								// branch would overwrite this execution classification.
								protocolFailure = false
								protocolCapabilityFallback = true
								fallbackReason := "model did not honour the submit_result tool contract after a read-only attempt"
								if stalledAtOutputLimit(steps) {
									// The retry hint quotes this error; it must not read
									// as a refusal when the worker was cut off mid-submission.
									fallbackReason = "model output reached the token limit before submit_result after a read-only attempt; keep reasoning short and the submission compact"
								}
								err = withFailureClassOverride(errors.New(fallbackReason), FailureExecution)
								receipt.RepairProvenance.Error = err.Error()
							}
							c.applyResultContractReceipt(todoID, typedRes, &receipt)
							if !repairSuccess && isTerminalResultSubmissionFailure(repairReason) && normalizationContract(c.todoItemByID(todoID)) {
								failure := rejectLocalResult(repairReason, err)
								receipt.ExitCode = new(1)
								if receiptErr := c.setAttemptReceipt(todoID, &receipt); receiptErr != nil {
									failure = errors.Join(failure, receiptErr)
								}
								current := c.todoItemByID(todoID)
								resumable := repairReason == RepairFailureCommit && canResumeDirectNormalization(current)
								retainIsolatedNormalization(isolated, resumable)
								closeTranscript()
								return "", c.settleNormalizedSubmissionFailure(parentCtx, current, task, output, repairReason, failure)
							}
							if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
								_ = c.setAttemptReceipt(todoID, &receipt)
							}
						}
					}
				} else if strings.TrimSpace(output) != "" {
					// Non-protocol task: recover free text as default summary
					recovered := ParseFreeTextResult(output)
					recovered.TaskID = todoID
					recovered.Agent = agentName
					recovered.Source = "recovered_protocol"
					c.attachTaskKnowledgeCoverage(todoID, attempt, contextManifest.ModelExecutionID, recovered)
					c.storeSubmittedTaskResult(todoID, recovered)
					typedRes = recovered
				}
			}
			if err == nil && typedRes != nil && isSubmittedResultSource(typedRes.Source) {
				if resultErr := validateCompletedTaskResult(typedRes); resultErr != nil {
					err = withFailureClassOverride(resultErr, FailureExecution)
				}
			}
			current := c.todoItemByID(todoID)
			normalizedCollection := isCommittedNormalizedCollection(current)
			normalizedDirect := !runtimeCollection && normalizationContract(current) &&
				receipt.ResultWorkDispatchID != "" && receipt.ResultCollection == nil && isCompletedLocalResult(typedRes)
			normalized := normalizedCollection || normalizedDirect
			durableVerification := normalized || c.isCommittedFanoutCollection(current)
			if err == nil && !normalized && typedRes != nil && taskResultStatusIsSuccessful(typedRes.Status) {
				if evidenceErr := c.validateRequiredEvidenceDelivery(parentCtx, todoID, attempt); evidenceErr != nil {
					err = withFailureClassOverride(evidenceErr, FailureProtocol)
				}
			}
			invariantMode := task.InvariantVerification
			if durable := c.todoItemByID(todoID); durable != nil {
				// The admitted Todo is the durable static contract. A scheduler
				// TaskDef is only an execution assertion and must never weaken a
				// configured gate while the worker result is being accepted.
				invariantMode = durable.InvariantVerification
			}
			if err == nil && typedRes != nil && HasBlockingInvariantAssessment(invariantMode, typedRes.InvariantVerification) {
				receipt.HandoffState = ResultHandoffSubmitted
				receipt.SubmittedResult = typedRes
				receipt.ExitCode = new(1)
				if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
					_ = c.setAttemptReceipt(todoID, &receipt)
				}
				err = withFailureClassOverride(errors.New("runtime-attested invariant gate rejected the worker result"), FailureExecution)
			}
			// For requires-result tasks the typed submission is the terminal
			// handoff. A final-action-only worker is correctly instructed not to
			// add prose after submit_result, so validate the authoritative typed
			// handoff rather than rejecting an otherwise valid empty final text.
			coordinatorOutput := coordinatorTaskOutput(output, typedRes)
			if err == nil {
				if verr := validateTaskOutput(task, coordinatorOutput); verr != nil {
					err = fmt.Errorf("task completion validation failed: %w", verr)
					c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("completion validation failed: %v", verr)).withTodoID(todoID))
				}
			}
			// A receipt transcript is also captured for summary-mode tasks that
			// require a typed result, but that must not change the task's output
			// contract. Only an explicit verbatim task is reduced to a manifest.
			if err == nil && normalizedCollection {
				if terminalErr := c.verifyNormalizedCollectionTerminal(parentCtx, current, task, coordinatorOutput); terminalErr != nil {
					retainIsolatedNormalization(isolated, localResultRejectionReason(terminalErr) == RepairFailureCommit)
					closeTranscript()
					return "", terminalErr
				}
				typedRes, err = c.finalizeNormalizedCollectionResult(parentCtx, current, typedRes)
				if err != nil {
					retainIsolatedNormalization(isolated, localResultRejectionReason(err) == RepairFailureCommit)
					closeTranscript()
					return "", c.settleNormalizedRecoveryRead(current, task, err)
				}
				coordinatorOutput = coordinatorTaskOutput(coordinatorOutput, typedRes)
			} else if err == nil && normalizedDirect {
				typedRes, err = c.finalizeLiveNormalizedResult(parentCtx, current, typedRes, &receipt)
				if err != nil {
					closeTranscript()
					if localResultRejectionReason(err) == RepairFailureCommit {
						retainIsolatedNormalization(isolated, true)
						return "", c.normalizedCompletionWriteFailure(parentCtx, todoID, coordinatorOutput, err)
					}
					return "", c.settleNormalizedRecoveryRead(c.todoItemByID(todoID), task, err)
				}
				if terminalErr := c.verifyNormalizedWorkTerminal(parentCtx, current, task, &receipt, coordinatorOutput); terminalErr != nil {
					closeTranscript()
					return "", terminalErr
				}
			} else if err == nil && typedRes != nil && attemptIdentityOK {
				if mediaErr := c.finalizeTaskMedia(parentCtx, attemptIdentity); mediaErr != nil {
					err = withFailureClassOverride(mediaErr, FailurePolicy)
				} else {
					typedRes = c.GetTaskResult(todoID)
					if typedRes != nil && typedRes.RuntimeMedia != nil {
						receipt.RuntimeMediaHash = typedRes.RuntimeMedia.Hash
						receipt.SubmittedResult = cloneTaskResult(typedRes)
						if mediaErr := c.setAttemptReceipt(todoID, &receipt); mediaErr != nil {
							err = mediaErr
						}
					}
				}
			}
			if err == nil && taskUsesVerbatimTranscript(task) && transcript != nil {
				if !attemptIdentityOK {
					err = fmt.Errorf("verbatim transcript finalization failed: no captured task result occurrence")
				} else {
					contract := taskResultSubmissionContractForTask(task)
					coordinatorOutput, err = c.finalizeTaskResultOccurrence(attemptIdentity, transcript, contract)
					if err != nil {
						err = fmt.Errorf("verbatim transcript finalization failed: %w", err)
					} else {
						// Verification and TaskDone must consume the same canonical
						// candidate that received the sealed transcript fields.
						typedRes = c.GetTaskResult(todoID)
						if typedRes == nil {
							err = fmt.Errorf("verbatim transcript finalization failed: canonical task result disappeared")
						}
					}
				}
			}
			// Deliverable verification: run an objective check before accepting
			// the agent's claim of success. A non-zero exit converts this into a
			// failure that flows into the normal retry path below.
			hasObjective := task.Verify != "" || task.VerifySpec != nil
			if err == nil && (hasObjective || normalized) {
				if statusErr := c.checkpointWorkerCompletion(parentCtx, todoID, &receipt, typedRes, coordinatorOutput, normalized); statusErr != nil {
					err = fmt.Errorf("enter verifying state: %w", statusErr)
					if normalized {
						retainIsolatedNormalization(isolated, true)
						closeTranscript()
						return "", c.normalizedCompletionWriteFailure(parentCtx, todoID, coordinatorOutput, err)
					}
				} else if hasObjective {
					c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
					vMsg := task.Verify
					if vMsg == "" && task.VerifySpec != nil {
						vMsg = string(task.VerifySpec.Type)
					}
					c.report(c.newEvent("verify_start").withAgent(agentName).withMessage(vMsg).withTodoID(todoID))
				}
				if err == nil && hasObjective {
					verifyCtx := c.withIsolatedAttempt(parentCtx, isolated)
					var verification *VerificationResult
					var verr error
					if durableVerification {
						verification, verr = c.verifyNormalizedDeliverable(verifyCtx, todoID, agentDef, task, typedRes, coordinatorOutput)
						if reason := localResultRejectionReason(verr); reason == RepairFailureCommit || reason == RepairFailureSource {
							retainIsolatedNormalization(isolated, reason == RepairFailureCommit)
							closeTranscript()
							return "", c.settleNormalizedRecoveryRead(c.todoItemByID(todoID), task, verr)
						}
					} else {
						verification, verr = c.verifyTaskDeliverableWithSpecAndResult(verifyCtx, agentDef, task, steps, typedRes)
					}
					if verification != nil {
						if verification.ProjectFingerprint != "" {
							receipt.VerifyResult = verification
						}
						c.noteObjectiveVerifierResult(todoID, verr == nil && isVerifySuccess(verification))
						_ = c.taskTracker.TodoList().SetVerificationResult(todoID, verification)
					}
					if verr != nil {
						err = fmt.Errorf("deliverable verification failed: %w", verr)
						c.report(c.newEvent("verify_error").withAgent(agentName).withMessage(fmt.Sprintf("verification failed: %v", verr)).withTodoID(todoID))
					} else {
						c.report(c.newEvent("verify_done").withAgent(agentName).withMessage("objective verification passed").withTodoID(todoID))
					}
				}
			}
			// Adversarial verification: skeptic votes try to refute the result.
			// A refutation flows into the same retry path as a failed verify.
			if err == nil && task.AdversarialVerify > 0 {
				var averr error
				if durableVerification {
					averr = c.verifyNormalizedWithSkeptic(c.withIsolatedAttempt(parentCtx, isolated), task, todoID, typedRes, coordinatorOutput)
					if reason := localResultRejectionReason(averr); reason == RepairFailureCommit || reason == RepairFailureSource {
						retainIsolatedNormalization(isolated, reason == RepairFailureCommit)
						closeTranscript()
						return "", c.settleNormalizedRecoveryRead(c.todoItemByID(todoID), task, averr)
					}
				} else {
					averr = c.adversarialVerify(parentCtx, task, todoID, coordinatorOutput)
				}
				if averr != nil {
					err = averr
					c.report(c.newEvent("skeptic").withAgent(agentName).withMessage(averr.Error()).withTodoID(todoID))
				} else {
					c.report(c.newEvent("skeptic").withAgent(agentName).withMessage(fmt.Sprintf("confirmed by %d skeptic vote(s)", len(skepticLenses(task.AdversarialVerify)))).withTodoID(todoID))
					c.recordMemoryOutcomeSignalForTaskID(todoID, "skeptic_passed", "positive", 0.8)
				}
			}
			// A terminal child is an independent source of truth. Do this even
			// when the task has no objective verifier: a worker success claim must
			// not turn a failed terminal command into a successful task.
			if err == nil && !normalized {
				if terminalErr := c.terminalTaskFailure(parentCtx, todoID); terminalErr != nil {
					err = terminalErr
					c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("terminal evidence rejected completion: %v", terminalErr)).withTodoID(todoID))
				}
			}
			// integrate: on-verified. Every check above passed, so apply the
			// isolated attempt's changes before TaskDone makes the task's
			// output visible to downstream work.
			if err == nil && isolated != nil {
				if typedRes != nil && isSubmittedResultSource(typedRes.Source) {
					receipt.HandoffState = ResultHandoffSubmitted
				}
				applyReceipt := &receipt
				if normalized || runtimeCollection {
					applyReceipt = c.todoItemByID(todoID).ExecutionReceipt
				}
				err = c.integrateIsolatedAttempt(parentCtx, isolated, isolatedApplyEvidence{
					TypedResult: typedRes, VerifyResult: verifyResultForTodo(c, todoID), Receipt: applyReceipt, CoordinatorOutput: coordinatorOutput,
				})
				if localResultRejectionReason(err) == RepairFailureCommit {
					closeTranscript()
					return "", err
				}
				if (normalized || runtimeCollection) && localResultRejectionReason(err) == RepairFailureSource {
					closeTranscript()
					return "", c.settleNormalizedRecoveryRead(c.todoItemByID(todoID), task, err)
				}
			}
			if err == nil {
				if !normalized && typedRes != nil && isSubmittedResultSource(typedRes.Source) {
					receipt.HandoffState = ResultHandoffSubmitted
					if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
						_ = c.setAttemptReceipt(todoID, &receipt)
					}
				}
				if err := writeTaskFile(c.session.Workspace, c.session.Config.Name, agentName, taskTS, "done", taskDesc, coordinatorOutput); err != nil {
					log.Printf("warning: failed to write task file: %v", err)
				}
				duration, modelTime, toolTime := timing.snapshot()
				if statusErr := c.commitTaskTransitionFromCurrent(parentCtx, todoID, TaskDone, utils.TruncateRunes(coordinatorOutput, summaryMaxRunes), coordinatorOutput, nil); statusErr != nil {
					closeTranscript()
					current := c.todoItemByID(todoID)
					if isNormalizedVerificationPending(current) || isCommittedNormalizedCollection(current) {
						return "", rejectLocalResultPersistence(statusErr)
					}
					return "", fmt.Errorf("mark task done: %w", statusErr)
				}
				c.releaseIsolatedAttempt(isolated)
				isolated = nil
				c.recordTerminalTypedTaskResult(todoID)
				c.reconcileTaskStatusProjection()
				for _, item := range c.taskTracker.TodoList().Items() {
					if item.ID == todoID {
						c.reEvaluateAffectedCriteria(parentCtx, item)
						break
					}
				}
				c.updateTodoTiming(todoID, modelTime, toolTime)
				c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
				c.report(c.newEvent("done").withAgent(agentName).withOutput(coordinatorOutput).withMessage("completed").withModel(resolvedModel).withTiming(duration, modelTime, toolTime).withTodoID(todoID))
				c.recordAttemptUsage(todoID, attempt, usageWithProgressTokens(steps, attemptTokens))
				if task.Summarize {
					coordinatorOutput = c.summarizeOutput(parentCtx, coordinatorOutput)
				}
				c.autoWriteSTMASync(agentName, taskDesc, coordinatorOutput, "", true)
				// WP-4: ingest verified session memory into the worker's private
				// store. This is best-effort: a failure never inverts the task
				// success (the helper logs + emits an event + queues for repair).
				// Idempotency: the canonical store deduplicates by execution
				// identity, so a fast-path-to-team upgrade re-ingest is a no-op.
				verified := false
				if vr := verifyResultForTodo(c, todoID); vr != nil && isVerifySuccess(vr) {
					verified = true
				}
				c.reduceTaskResultToSharedMemory(parentCtx, TaskResultMemoryInput{
					TodoID: todoID, Agent: agentDef, Result: typedRes, Output: coordinatorOutput, Verified: verified, Attempt: attempt,
				})
				c.ingestWorkerSessionMemory(parentCtx, agentDef, todoID, typedRes, coordinatorOutput, verified, attempt)
				if appliedHint != "" {
					c.persistReflexionLessonAsync(agentName, todoID, task.Goal, appliedHintTrigger, appliedHint, true, false)
				}
				c.forgetRecoveredFailures(todoID)
				closeTranscript()
				return coordinatorOutput, nil
			}
		}

		if canResumeDirectNormalization(c.todoItemByID(todoID)) {
			retainIsolatedNormalization(isolated, true)
			closeTranscript()
			return "", errors.Join(rejectLocalResult(RepairFailureCommit, err), c.checkpointNormalizedContinuation(parentCtx, todoID, output))
		}

		// A run-budget step refusal is not a task failure: no provider call was
		// made, and the same ledger rejects the same estimate on every retry
		// while the wrap-up reserve stands. Return the refusal before retry
		// accounting and terminal failure persistence so the scheduler's budget
		// policy owns the outcome: the occurrence returns to pending for resume
		// and the run reports a resumable token cutoff.
		if refusal, ok := err.(budgetAdmissionError); ok {
			refusal.fromStep = true
			closeTranscript()
			return "", refusal
		}

		// A model stream may exit cleanly even though its required handoff,
		// verifier, or result-only repair failed. The durable attempt receipt
		// must describe the task outcome, not just the provider transport exit;
		// otherwise audit sees two successful attempts after a retry and cannot
		// justify the evidence binding's winning attempt.
		if receipt.ExitCode == nil || *receipt.ExitCode == 0 {
			receipt.ExitCode = new(1)
		}
		if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
			_ = c.setAttemptReceipt(todoID, &receipt)
		}
		c.recordAttemptUsage(todoID, attempt, usageWithProgressTokens(steps, attemptTokens))
		// Classify the current attempt's failure using structured inputs
		// (§5: the verify result supplies the exit code; environment findings
		// supply command-not-found signals that take precedence over exit
		// codes per §5.1).
		err = withAttemptDenials(err, receipt.ToolDispositions)
		verifyResult := verifyResultForTodo(c, todoID)
		currentClass := ClassifyTaskFailureStructured(FailureClassificationInput{
			Err:             err,
			ContextErr:      parentCtx.Err(),
			ExitCode:        exitCodeFromVerifyResult(verifyResult),
			ExitCodeSource:  ExitCodeSourceVerify,
			ResolveFindings: environmentFindingsFromVerifyResult(verifyResult),
		})
		// The failed attempt's world never reached the canonical project; a
		// retry copies the project afresh.
		c.closeIsolatedAttempt(parentCtx, isolated, string(currentClass))
		isolated = nil
		// A provider failure on a route-bound task may move the next attempt
		// to the route's next candidate (§ deterministic fallback). The
		// fallback attempt does not count against the retry budget.
		providerClass, fellBack, fallbackDenied := fallback.decide(executionFallbackInput{
			Err: err, AttemptContextErr: attemptContextErr, ParentContextErr: parentCtx.Err(),
			SideEffect: resolvedSideEffect, Isolated: task.WorkerWorkspace.isolated(),
			Recorder: executedCalls, BudgetExceeded: budgetExceededNow(c), ResultRepair: receipt.RepairProvenance != nil,
		})
		if fellBack {
			if recordErr := c.recordExecutionFallback(parentCtx, todoID, agentName, attempt, fallback); recordErr != nil {
				closeTranscript()
				return "", recordErr
			}
			lastErr = err
			conversationHistory = nil
			closeTranscript()
			continue
		}
		// retryAttempt counts only the attempts that used the retry budget:
		// fallback attempts are outside it.
		retryAttempt := attempt - fallback.used
		if fallbackDenied != "" {
			receipt.FallbackDeniedReason = fallbackDenied
			if providerClass != "" {
				receipt.FallbackDeniedReason += ": " + string(providerClass)
			}
			if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
				_ = c.setAttemptReceipt(todoID, &receipt)
			}
		}

		// Compute the current attempt's failure fingerprint for §6.1
		// anti-thrashing repeat detection. The fingerprint uses the
		// normalised error digest (via NewFailureFingerprint) so that
		// differently formatted errors with the same underlying failure
		// are detected as repeats.
		currentFingerprint := NewFailureFingerprint(
			todoID, agentName, stableOperationFromTask(task), currentClass, err.Error(),
		).Digest

		// Single decision point: DecideRecovery replaces the five separate
		// early-break if-statements that previously lived here (WP-08).
		// The five paths (terminalBlocked, protocolFailure, replayable,
		// unfixableVerify, sameFailure) are now inputs to one function that
		// prescribes retry / break / block.
		resolvedPolicy := ResolveRecoveryPolicy(task.Recovery, task.SideEffect, c != nil && c.unattended, c.ExecutionProfile())
		recoveryInput := RecoveryDecisionInput{
			FailureClass:        currentClass,
			SideEffect:          task.SideEffect,
			RecoveryPolicy:      resolvedPolicy,
			Attempt:             retryAttempt,
			MaxRetries:          maxAttempts,
			EvidenceComplete:    computeEvidenceComplete(task, transcriptRef, steps, output),
			FailureFingerprint:  currentFingerprint,
			PreviousFingerprint: lastFingerprint,
			TerminalBlocked:     terminalBlocked,
			ProtocolFailure:     protocolFailure,
			ResultRepairExhausted: maskedRestatement || attemptedExternalRepair || protocolRepairTerminalFailure && !protocolCapabilityFallback &&
				(resolvedSideEffect != SideEffectNone || c.protocolRepairUsesToolEvidence(todoID)),
			UnfixableVerify:     isUnfixableVerifyFailure(err),
			SameFailureRepeated: lastErr != nil && sameFailure(lastErr.Error(), err.Error()),
			ContextCancelled:    parentCtx.Err() != nil,
			Replayable:          CanAutomaticallyReplay(task),
			ProtocolRepairRetry: c.protocolRepairAllowsRetry(task),
			ProtocolRetrySafe:   protocolFailure && (receipt.ResultWorkDispatchID == "" || !hasBoundProtocolSchemaRepair(&receipt)) && resolvedSideEffect == SideEffectNone && protocolAttemptWasReadOnly(steps, c.readOnlyToolCall),
		}
		disposition, reason := DecideRecovery(recoveryInput)
		if policyDenialRepairExhausted {
			disposition = NeedsHuman
			reason = "policy denial repeated after the only safe fresh retry"
		}
		if isAttemptBudgetExceeded(err) {
			// Re-running an attempt that exhausted its own budget without a
			// materially different plan is precisely the expensive thrashing
			// this guard is intended to stop. Hand the coordinator a bounded
			// partial result and require an explicit replan instead.
			disposition = ReplanRequired
			reason = "per-attempt token budget exhausted; replan before retry"
		}
		// RepairController is the phase-3 safety gate for the legacy
		// disposition engine. Keep the existing disposition as the source of
		// detailed failure-class behavior, but never allow it to replay a task
		// that the centralized side-effect policy blocks.
		repairDecision := c.RepairController().Decide(RepairRequest{
			Task:            task,
			Attempt:         retryAttempt,
			MaxAttempts:     maxAttempts,
			BudgetExhausted: parentCtx.Err() != nil,
		})
		_ = c.emitEvent("repair_decision", "repair_controller", todoID, map[string]interface{}{
			"action": string(repairDecision.Action), "reason": repairDecision.Reason, "attempt": attempt,
		})
		if disposition == RetryWorker && repairDecision.Action == RepairBlock {
			disposition = ReconcileOnly
			reason = repairDecision.Reason
		}
		if protocolCapabilityFallback {
			// This is a bounded pre-mutation capability fallback, not a replay
			// of an ambiguous worker attempt. It is permitted even when the
			// normal task recovery policy is manual because the evidence proves
			// no mutating tool ran.
			protocolCapabilityRetryUsed = true
			maxAttempts = max(maxAttempts, retryAttempt+1)
			conversationHistory = nil
			if !frozenOccurrenceModel && task.ExecutionRoute == nil {
				if next := nextStrongerModel(c.modelList, resolvedModel); next != "" {
					if _, _, providerErr := c.gatedAgentBackendForModel(next); providerErr == nil {
						protocolFallbackModel = next
					}
				}
			}
			disposition = RetryWorker
			reason = "model missed submit_result after a provably read-only attempt; retrying once with a clean tool context"
		}
		// Permission/capability denial is a deterministic human gate. Keep this
		// operational decision ahead of the retry switch; packet persistence must
		// not merely record a block after a worker has already been re-dispatched.
		replayAvoided := false
		if isPermissionBlockedError(err) {
			disposition = NeedsHuman
			reason = "capability or permission is unavailable"
		} else if (disposition == RetryWorker || disposition == RetryNone) && workerReportedBlocked(err) ||
			disposition == RetryWorker && isSafetyDeniedError(err) && (!protocolCapabilityFallback || !onlyReadOnlyPolicyDenials(receipt.ToolDispositions)) {
			// Do not replay a task its worker reported blocked, or one stopped
			// by a path-consent or read-only policy denial: a retry runs under
			// a hint to change approach, which is exactly how a denied action
			// gets worked around. Stop here and keep the worker's own status,
			// whatever retry budget is left. A worker-reported block is
			// persisted as TaskBlocked; it ends delegation for the run only if
			// the task may have changed state. A policy denial stays TaskError,
			// so the coordinator still decides what is next.
			disposition = RetryNone
			reason = "worker reported the task blocked or was denied by policy"
			replayAvoided = true
		}
		if isAttemptWorkspaceApplyIncomplete(err) {
			disposition = NeedsHuman
			reason = "isolated attempt changes were not fully applied; the attempt world is kept for review"
		}
		if disposition == RetryWorker && c.hasAdmittedWorksetBudgetTask(parentCtx, todoID) && !c.hasProviderRecoveryBudget() {
			if !terminalBlocked && !protocolFailure && attemptIdentityOK && resolvedSideEffect == SideEffectNone &&
				!task.WorkerWorkspace.isolated() && validArtifactID(transcriptRef) && c.GetTaskResult(todoID) == nil && currentResultCollection(c.todoItemByID(todoID)) == nil &&
				c.toolSequenceObservable(attemptTarget) && !slices.ContainsFunc(executedCalls.snapshot(), func(call executedToolCall) bool {
				return !c.readOnlyToolCall(call.name, call.input)
			}) {
				receipt.WorksetRetryPause = WorksetRetryPause{
					AttemptsUsed: priorWorksetRetry.AttemptsUsed + retryAttempt,
					Fingerprint:  currentFingerprint,
				}
				closeTranscript()
				if saveErr := c.setAttemptReceipt(todoID, &receipt); saveErr != nil {
					return "", fmt.Errorf("preserve paused workset attempt: %w", saveErr)
				}
				paused := TaskPaused
				if saveErr := c.persistFailureWithOutput(agentName, taskDesc, todoID, c.FailureDetail(err, ""), RetryWorker, currentClass, &paused, output); saveErr != nil {
					return "", saveErr
				}
				c.startWorkflowBudgetDrain(errWorksetRetryWallClock.Error())
				return "", errors.Join(errWorksetRetryWallClock, err)
			}
			disposition = RetryNone
			reason = "invocation wall-clock budget exhausted; workset stopped dispatching"
		}
		// Make a deliberately avoided worker replay distinct from another
		// failed worker attempt in the event timeline and run metrics. Repair
		// tasks defer repeated-fingerprint reporting to persistFailure, where
		// anti-thrashing can distinguish a rejected recovery strategy.
		if task.Kind != TaskKindRepair {
			if suppressionReason, suppressed := retrySuppressionReason(recoveryInput, disposition); suppressed {
				c.recordRetrySuppression(todoID, currentFingerprint, disposition, suppressionReason)
			}
		}

		// Capture the current attempt's evidence for the next iteration's
		// retry context (§6.1: retry prompt must include class, evidence,
		// prior command/exit). These are saved before the switch so they
		// survive the break/continue decision.
		lastClass = currentClass // nolint:staticcheck,ineffassign
		priorTranscriptRef := transcriptRef
		priorVerifyCmd := ""
		priorVerifyExit := -1
		if vr := verifyResultForTodo(c, todoID); vr != nil {
			priorVerifyCmd = vr.Command
			priorVerifyExit = vr.ExitCode
		}
		priorExitCode := receipt.ExitCode
		priorToolCall := attemptEvidence.toolName
		priorToolInput := attemptEvidence.toolInput
		priorToolResult := attemptEvidence.resultText
		priorToolResultErr := attemptEvidence.resultErr
		if diagnostic, ok := protocolRepairValidationDiagnostic(&receipt); currentClass == FailureProtocol && ok {
			priorVerifyCmd = ""
			priorVerifyExit = -1
			priorExitCode = nil
			priorToolCall = submitResultToolName
			// Repair input is not captured in the worker's tool observation.
			// Do not associate a stale view/grep input with submit_result.
			priorToolInput = ""
			priorToolResult = diagnostic
			priorToolResultErr = true
		}
		priorPartialOutput := retryPartialOutput(output, lastOutput)
		priorSubmittedResult := receipt.SubmittedResult
		if priorSubmittedResult != nil {
			priorPartialOutput = retryPartialOutput(priorSubmittedResult.FormatForContext(), priorPartialOutput)
		}

		// Build conversation history for a potential retry. The one bounded
		// result-contract capability fallback is deliberately a clean attempt:
		// it may not inherit old tool messages that invite the model to repeat
		// tools unavailable in its repair turn.
		if receipt.SubmittedResult != nil {
			// A semantic incomplete handoff is a finalization retry, not a
			// continuation of the old tool conversation. The typed evidence is
			// injected explicitly below, so clearing history prevents the model
			// from blindly repeating a prior inspection sequence.
			conversationHistory = nil
		} else if !protocolCapabilityFallback {
			if len(conversationHistory) == 0 && len(steps) > 0 {
				conversationHistory = append(conversationHistory, fantasy.NewUserMessage(currentPrompt))
			}
			for _, step := range steps {
				conversationHistory = append(conversationHistory, step.Messages...)
			}
		}

		switch disposition {
		case NeedsHuman:
			c.saveCheckpoint()
			// Path 1: an owned terminal session is still active. Persist
			// the failure and stop — retrying is unsafe.
			lastErr = err
			c.report(c.newEvent("step").withAgent(agentName).withMessage("stopping retries: " + reason).withTodoID(todoID))
			if isAttemptWorkspaceApplyIncomplete(err) {
				c.PersistFailureWithClassAndStatusAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, "error"), NeedsHuman, currentClass, TaskBlocked, output)
			} else {
				c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, "error"), NeedsHuman, currentClass, output)
			}
			closeTranscript()
			break retryLoop

		case ReconcileOnly:
			c.saveCheckpoint()
			// Paths 2/3 (protocol-only non-replayable, or non-replayable
			// task) or class-based protocol/timeout disposition: block the
			// task for reconciliation. Worker tools must not be replayed
			// (§6.1: protocol 只允許 result-only repair；不得重放工具).
			lastErr = err
			source := "error"
			blockedMsg := fmt.Sprintf("automatic replay is not allowed (allows_replay=%v, side_effect=%s); reconcile before retry", task.Execution.AllowsReplay != nil && *task.Execution.AllowsReplay, task.SideEffect)
			if protocolFailure && (!IsTaskReplayable(task) || !c.protocolRepairAllowsRetry(task)) {
				source = "protocol"
				blockedMsg = fmt.Sprintf("protocol result missing; automatic replay is not allowed (allows_replay=%v, side_effect=%s, recovery=%s); reconcile before retry: %v", task.Execution.AllowsReplay != nil && *task.Execution.AllowsReplay, task.SideEffect, task.Recovery, err)
			} else if currentClass == FailureProtocol {
				source = "protocol"
				blockedMsg = fmt.Sprintf("protocol failure; worker tools must not be replayed (side_effect=%s, recovery=%s); reconcile before retry: %v", task.SideEffect, task.Recovery, err)
			} else if currentClass == FailureSessionResumeMismatch || currentClass == FailureIdentityConflict {
				blockedMsg = fmt.Sprintf("backend session identity needs reconciliation (%s); no turn started in this attempt", currentClass)
			}
			failureDetail := c.FailureDetail(err, source) + " | " + blockedMsg
			c.PersistFailureWithClassAndStatusAndOutput(agentName, taskDesc, todoID, failureDetail, ReconcileOnly, currentClass, TaskBlocked, output)
			c.report(c.newEvent("step").withAgent(agentName).withMessage("stopping retries: " + reason).withTodoID(todoID))
			closeTranscript()
			break retryLoop

		case ReplanRequired:
			c.saveCheckpoint()
			// Paths 4/5 (unfixable verify, same failure repeated) or
			// class-based contract/environment/policy: stop retrying. The
			// coordinator must produce a new recovery hypothesis before
			// any further dispatch (§5, §6.1).
			// Save the pre-decision previous error before overwriting
			// lastErr so the repeated-failure check compares the prior
			// attempt's error with the current one, not the current with
			// itself (reviewer P2).
			prevErr := lastErr
			lastErr = err
			if isUnfixableVerifyFailure(err) && retryAttempt < maxAttempts {
				c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("stopping retries: attempt %d hit a verify command that cannot be fixed by retrying (wrong exit-code polarity)", attempt)).withTodoID(todoID))
				c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(fmt.Errorf("verify command has unfixable wrong polarity after %d attempt(s): %w", attempt, err), "error"), ReplanRequired, currentClass, output)
			} else if prevErr != nil && sameFailure(prevErr.Error(), err.Error()) && retryAttempt < maxAttempts {
				c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("stopping retries: attempt %d repeated the same failure", attempt)).withTodoID(todoID))
				c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(fmt.Errorf("repeated failure after %d attempts: %w", attempt, err), "error"), ReplanRequired, currentClass, output)
			} else {
				c.report(c.newEvent("step").withAgent(agentName).withMessage("stopping retries: " + reason).withTodoID(todoID))
				c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, ""), ReplanRequired, currentClass, output)
			}
			closeTranscript()
			break retryLoop

		case RetryNone:
			// Cancelled (§5.3) or retry budget exhausted. Persist the
			// failure and stop.
			lastErr = err
			if replayAvoided {
				status := TaskError
				if workerReportedBlocked(err) {
					status = TaskBlocked
				}
				c.report(c.newEvent("step").withAgent(agentName).withMessage("stopping retries: " + reason).withTodoID(todoID))
				// A blocked task that changed nothing needs no reconciliation,
				// so the rest of the run may continue; the duplicate check keeps
				// the coordinator from dispatching the same work again.
				_ = c.persistFailureRecord(agentName, taskDesc, todoID, c.FailureDetail(err, ""), RetryNone, currentClass, &status, output, changedState)
				if status == TaskBlocked {
					c.rememberBlockedThisRound(todoID)
				}
				closeTranscript()
				break retryLoop
			}
			if isTaskTimeout(err) {
				duration, modelTime, toolTime := timing.snapshot()
				c.report(c.newEvent("task_timeout").withAgent(agentName).withMessage(fmt.Sprintf("attempt %d timed out after %s", attempt, duration.Round(time.Second))).withModel(resolvedModel).withTiming(duration, modelTime, toolTime).withTodoID(todoID))
			}
			c.report(c.newEvent("error").withAgent(agentName).withMessage(fmt.Sprintf("attempt %d failed: %v", attempt, err)).withModel(resolvedModel).withTodoID(todoID))
			c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, ""), RetryNone, currentClass, output)
			closeTranscript()
			break retryLoop

		default: // RetryWorker
			c.saveCheckpoint()
			// Normal retry: persist the failure and continue to the next
			// attempt. A final context check guards against a race where
			// the context is cancelled between DecideRecovery and here.
			lastErr = err
			lastFingerprint = currentFingerprint
			lastClass = currentClass // nolint:staticcheck,ineffassign
			// lastTranscriptRef is consumed via buildRetryContext → currentPrompt → ag.Generate
			lastTranscriptRef, lastVerifyCmd, lastVerifyExit, lastExitCode, lastToolCall, lastToolInput, lastToolResult, lastToolResultErr, lastPartialOutput = priorTranscriptRef, priorVerifyCmd, priorVerifyExit, priorExitCode, priorToolCall, priorToolInput, priorToolResult, priorToolResultErr, priorPartialOutput //nolint:staticcheck
			lastSubmittedResult = priorSubmittedResult
			if protocolCapabilityFallback {
				lastPolicyDeniedDispositions = attemptDispositions.snapshot()
			} else {
				lastPolicyDeniedDispositions = nil
			}
			if isTaskTimeout(err) {
				duration, modelTime, toolTime := timing.snapshot()
				c.report(c.newEvent("task_timeout").withAgent(agentName).withMessage(fmt.Sprintf("attempt %d timed out after %s", attempt, duration.Round(time.Second))).withModel(resolvedModel).withTiming(duration, modelTime, toolTime).withTodoID(todoID))
			}
			c.report(c.newEvent("error").withAgent(agentName).withMessage(fmt.Sprintf("attempt %d failed: %v", attempt, err)).withModel(resolvedModel).withTodoID(todoID))
			c.PersistFailureWithClassAndOutput(agentName, taskDesc, todoID, c.FailureDetail(err, ""), RetryWorker, currentClass, output)
			// Failure persistence may strengthen the proposed retry to a hard
			// anti-thrashing block. The committed task state owns that decision;
			// a local RetryWorker proposal must not revive a blocked occurrence.
			if persisted := c.todoItemByID(todoID); persisted != nil && persisted.Status == TaskBlocked {
				closeTranscript()
				break retryLoop
			}
			if parentCtx.Err() != nil {
				closeTranscript()
				break retryLoop
			}
			closeTranscript()
		}
	}

	_, modelTime, toolTime := timing.snapshot()
	c.updateTodoTiming(todoID, modelTime, toolTime)
	// No PersistFailure here: every failure path inside the loop has already
	// persisted this error; persisting again wrote duplicate journal/status
	// records for the same failure.
	if c.contextRepo != nil {
		// Canonical mode: a failed verification/task is reduced to a typed
		// ContextError item (with task + verification/receipt evidence), never
		// to generic ContextProgress. autoWriteSTMASync is kept for the
		// non-canonical Markdown path.
		c.recordVerificationFailure(parentCtx, VerificationFailureInput{
			TodoID:      todoID,
			Agent:       agentDef,
			Attempt:     attemptsMade,
			Err:         lastErr,
			Verify:      verifyResultForTodo(c, todoID),
			ReceiptIDs:  receiptIDsForTodo(c, todoID),
			ArtifactIDs: artifactIDsForTodo(c, todoID),
		})
	} else {
		c.autoWriteSTMASync(agentName, taskDesc, "", lastErr.Error(), false)
	}
	if maxAttempts > 1 {
		c.persistReflexionLessonAsync(agentName, todoID, task.Goal, lastErr.Error(), appliedHint, false, isUnfixableVerifyFailure(lastErr))
	}
	failErr := fmt.Errorf("agent %q failed after %d attempt(s) (model: %s): %w", agentName, attemptsMade, resolvedModel, lastErr)
	if strings.TrimSpace(lastOutput) != "" {
		failErr = fmt.Errorf("%w\n\nLast agent output before failure (may contain useful findings):\n%s", failErr, utils.TruncateRunes(lastOutput, 2000))
	}
	return "", failErr
}

func formatRuntimeWorkflowContext(phase Phase, execCtx ExecutionContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- **Phase**: `%s`\n", phase)
	fmt.Fprintf(&b, "- **Runtime Workspace**: `%s`\n", execCtx.RuntimeWorkspace.Root)
	fmt.Fprintf(&b, "- **Artifacts Directory (output staging only)**: `%s/artifacts`\n", execCtx.RuntimeWorkspace.Root)
	fmt.Fprintf(&b, "- **Receipts Directory**: `%s/receipts`\n", execCtx.RuntimeWorkspace.Root)
	b.WriteString(runtimeArtifactStorageGuidance(execCtx.RuntimeWorkspace.Root))
	b.WriteByte('\n')
	if len(execCtx.Capabilities.Required) > 0 {
		fmt.Fprintf(&b, "- **Required Capabilities**: `%s`\n", strings.Join(execCtx.Capabilities.Required, ", "))
	}
	return b.String()
}

// appendWorksetWorkerRuntimeContext projects only the child task's assigned
// inputs. The source manifest and its lineage identity authorize expansion in
// the coordinator, but are not a worker capability and must stay private to
// prevent the model from guessing an unauthorized artifact reference.
func appendWorksetWorkerRuntimeContext(runtimeContext string, binding *WorksetBinding) string {
	if binding == nil {
		return runtimeContext
	}
	runtimeContext += fmt.Sprintf("- **Workset item**: `%s` (workset `%s`)\n", binding.ItemKey, binding.WorksetID)
	if len(binding.Inputs) == 0 {
		return runtimeContext
	}
	runtimeContext += "- **Assigned input artifacts** (opaque `artifact_ref` values; pass each ID unchanged to `view.artifact_ref`, never as `file_path`):\n"
	for _, input := range binding.Inputs {
		runtimeContext += fmt.Sprintf("  - `%s` (sha256 `%s`)\n", input.ID, input.SHA256)
	}
	return runtimeContext
}

func (c *Coordinator) effectiveWorkerMaxAttempts(agentDef *agent.AgentDef) int {
	retries := c.session.Config.MaxRetries
	if agentDef != nil && agentDef.MaxRetries >= 0 {
		retries = agentDef.MaxRetries
	}
	if retries < 0 {
		retries = 0
	}
	// max-retries is a retry budget, not a total-attempt budget: a value of
	// one means the initial attempt plus one replay when recovery permits it.
	// Workflow fail-fast applies after a task reaches a terminal failure; it
	// must not erase an explicitly authorized, side-effect-gated retry budget.
	return retries + 1
}

// promoteValidatedReadOnlyHandoff turns a complete final assistant message
// into a typed result only at the protocol boundary. It is deliberately
// limited to callers that already proved every worker tool was read-only; a
// mutating task must never get a success result merely because its prose looks
// complete. validateTaskOutput enforces the task-declared scope/evidence
// contract, including literal review range, batch, and required sections.
func promoteValidatedReadOnlyHandoff(task TaskDef, todoID, agentName, output string) *TaskResult {
	// A grounded task must be completed by a typed submit_result, either the
	// worker's own or one made in the result-only repair turn. Prose is never
	// grounded evidence, however well it validates.
	if task.Execution.RequiresGroundedResult || task.Execution.SubmitAfterRequiredReads {
		return nil
	}
	// Free text can never carry a validated structured payload.
	if task.ResultContract != nil && task.ResultContract.RequireStructured {
		return nil
	}
	if strings.TrimSpace(output) == "" || validateTaskOutput(task, output) != nil {
		return nil
	}
	result := ParseFreeTextResult(output)
	result.TaskID = todoID
	result.Agent = agentName
	result.Status = TaskResultStatusSuccess
	result.Source = "promoted_free_text"
	result.Confidence = 0.75
	result.Summary = "Validated read-only Markdown handoff promoted by runtime."
	result.Details = output
	return result
}

// executeRuntimeAction gives provider-backed actions the same durable TODO
// lifecycle as worker tasks. In particular, a successful provider response
// must mark its static contract done so the phase state machine can advance.
func coordinatorRuntimeRunID(c *Coordinator) string {
	if c == nil {
		return "run-unknown"
	}
	if runID := strings.TrimSpace(c.executionRunID); runID != "" {
		return runID
	}
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		if runID := strings.TrimSpace(c.taskTracker.TodoList().RunID()); runID != "" {
			return runID
		}
	}
	return "run-unknown"
}

func (c *Coordinator) allocateRuntimeActionWorkspace(todoID string, startedAt time.Time) (string, string, error) {
	if c == nil || c.session == nil || strings.TrimSpace(c.session.Workspace) == "" {
		return "", "", fmt.Errorf("action invocation requires a workspace")
	}
	if c.phaseWorkflow == nil || !c.phaseWorkflow.ActionsEnabled() {
		return "", "", fmt.Errorf("action invocation requires an enabled runtime workflow")
	}
	runID := coordinatorRuntimeRunID(c)
	runName := safeNameRegex.ReplaceAllString(runID, "-")
	taskName := safeNameRegex.ReplaceAllString(strings.TrimSpace(todoID), "-")
	if taskName == "" {
		taskName = "unknown"
	}
	parent, err := c.phaseWorkflow.runtimeWorkspace().Resolve(filepath.Join("runs", runName, "actions"))
	if err != nil {
		return "", "", fmt.Errorf("resolve action staging parent: %w", err)
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", "", fmt.Errorf("create action staging parent: %w", err)
	}
	for range 8 {
		seq := actionWorkspaceSeq.Add(1)
		actionID := fmt.Sprintf("structured-action-%s-%d-%d", taskName, startedAt.UnixNano(), seq)
		actionRoot := filepath.Join(parent, actionID)
		if err := os.Mkdir(actionRoot, 0o755); err == nil {
			return actionID, actionRoot, nil
		} else if !os.IsExist(err) {
			return "", "", fmt.Errorf("create action staging directory: %w", err)
		}
	}
	return "", "", fmt.Errorf("allocate unique action staging directory")
}

// runtimeActionGateName is the name a static action is gated under. The
// capability selects the provider that performs the mutation, so it is the
// unit an operator declares recovery for; the type disambiguates providers
// that expose more than one operation.
func runtimeActionGateName(action *Action) string {
	if action == nil {
		return ""
	}
	capability := strings.TrimSpace(action.Capability)
	actionType := strings.TrimSpace(action.Type)
	switch {
	case capability != "" && actionType != "":
		return capability + ":" + actionType
	case capability != "":
		return capability
	default:
		return actionType
	}
}

func (c *Coordinator) executeRuntimeAction(ctx context.Context, task TaskDef, todoID string) (output string, returnErr error) {
	if len(taskRequiredArtifactReads(task)) != 0 {
		return "", fmt.Errorf("required_reads_unsupported_execution: runtime actions cannot satisfy required reads")
	}
	if taskHasMedia(task) {
		return "", c.rejectMediaTaskExecution(todoID)
	}
	// Admission failures happen before the action's normal attempt lifecycle.
	// They still own this pending occurrence and must leave a durable terminal
	// failure, rather than an ERROR response paired with a pending checkpoint.
	admitted := c.todoItemByID(todoID)
	revision, dispatchID := 0, ""
	if admitted != nil {
		revision, dispatchID = admitted.OccurrenceRevision, admitted.DispatchID
	}
	defer func() {
		if returnErr == nil {
			return
		}
		item := c.todoItemByID(todoID)
		if item == nil || isTerminalTaskStatus(item.Status) || item.OccurrenceRevision != revision || item.DispatchID != dispatchID {
			return
		}
		if item.Status == TaskPending || item.Status == TaskPlanned {
			detail := c.FailureDetail(returnErr, FailureSourceError)
			persistErr := c.PersistFailureWithClassAndStatusError(task.Agent, task.Goal, todoID, detail, RetryNone, ClassifyTaskFailureStructured(FailureClassificationInput{Err: returnErr}), TaskError)
			returnErr = errors.Join(returnErr, persistErr)
		}
	}()
	if err := c.validateMaterializedActionIdentity(task); err != nil {
		return "", err
	}
	if !c.phaseWorkflow.Enabled() && task.CatalogAction == nil {
		return "", fmt.Errorf("action invocation requires an enabled runtime workflow")
	}
	if err := c.validateCatalogActionIntegrity(task); err != nil {
		return "", err
	}
	startedAt := time.Now().UTC()
	actionID, actionRoot, err := c.allocateRuntimeActionWorkspace(todoID, startedAt)
	if err != nil {
		c.emitRuntimeActionEvent("action_failed", task, todoID, "", "failure", startedAt, time.Now().UTC(), "", err)
		return "", err
	}
	// A static action reaches a real provider and changes real state, so it
	// passes the same commit gate a worker's mutating tool call does. It runs
	// before the started event and before any provider work: a blocked action
	// must leave no trace of having begun.
	if denial := c.commitGateActionDenial(ctx, todoID, task, runtimeActionGateName(task.Action)); denial != "" {
		blocked := errors.New(denial)
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", blocked)
		return "", blocked
	}
	origins, err := c.recoveredTaskOutputOrigins(ctx, c.taskTracker.TodoList().Items())
	if err != nil {
		failure := fmt.Errorf("authorize native action recovery sources: %w", err)
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", failure)
		return "", failure
	}
	attempt := c.currentTaskAttempt(todoID) + 1
	c.emitRuntimeActionEvent("action_started", task, todoID, actionID, "started", startedAt, time.Time{}, "", nil)
	if err := c.taskTracker.TodoList().SetRuntimeError(todoID, nil); err != nil {
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
		return "", fmt.Errorf("clear structured action error: %w", err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskInProgress, "executing structured action", "", attemptStartMetadata(attempt)); err != nil {
		c.emitRuntimeActionEvent("action_failed", task, todoID, actionID, "failure", startedAt, time.Now().UTC(), "", err)
		return "", fmt.Errorf("mark structured action in progress: %w", err)
	}
	c.setCurrentTaskAttempt(todoID, attempt)
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	actionEnv := ActionEnvironment{
		Workspace: actionRoot, Repository: c.projectDir, RunID: coordinatorRuntimeRunID(c),
		TaskID: todoID, Attempt: attempt, ActionInvocationID: actionID, CatalogInvocationID: catalogInvocationID(task),
		RecoveredTaskRuns: origins,
	}
	if c.session != nil {
		actionEnv.TeamName = c.session.Config.Name
	}
	progressCtx, stopProgress := context.WithCancel(ctx)
	defer stopProgress()
	actionCtx := WithActionProgressReporter(c.withRuntimeActionMCPAuthorization(WithActionEnvironment(progressCtx, actionEnv), task), func(value ActionProgress) {
		c.recordActionProgress(task, todoID, actionID, attempt, value)
	})
	ReportActionProgress(actionCtx, ActionProgress{Version: 1, Kind: "stage", Stage: "starting", Status: "started", Message: task.Action.Type})
	rawResult, err := c.phaseWorkflow.executeActionValueForTask(actionCtx, *task.Action, string(task.SideEffect))
	stopProgress()
	if err != nil {
		return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	actionResult, err := decodeActionResult(rawResult)
	if err != nil {
		return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
	}
	if isSSHWorkflowAction(task) {
		actionResult, err = c.executeSSHWorkflowAction(ctx, task, todoID, attempt, actionResult)
		if err != nil {
			return "", c.failRuntimeAction(task, todoID, actionID, startedAt, err)
		}
	}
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
	output = actionResultDisplay(rawResult, actionResult)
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

func actionResultDisplay(raw interface{}, result ActionResult) string {
	if raw == nil {
		return "structured action completed"
	}
	if text, ok := raw.(string); ok {
		return text
	}
	return encodeActionResult(result)
}

func (c *Coordinator) ingestActionProviderArtifacts(ctx context.Context, actionRoot string, task TaskDef, todoID string, attempt int, declared []ArtifactRef) ([]ArtifactRef, error) {
	if len(declared) == 0 {
		return nil, nil
	}
	if c == nil || c.session == nil || strings.TrimSpace(c.session.Workspace) == "" {
		return nil, fmt.Errorf("action artifacts require a workspace")
	}
	if strings.TrimSpace(actionRoot) == "" {
		return nil, fmt.Errorf("action artifacts require an invocation workspace")
	}
	workspaceRoot, err := filepath.Abs(c.session.Workspace)
	if err != nil {
		return nil, fmt.Errorf("resolve session workspace: %w", err)
	}
	workspaceRoot, err = filepath.EvalSymlinks(workspaceRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve session workspace: %w", err)
	}
	actionRoot, err = filepath.Abs(actionRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve action invocation workspace: %w", err)
	}
	actionRoot, err = filepath.EvalSymlinks(actionRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve action invocation workspace: %w", err)
	}
	actionRel, err := filepath.Rel(workspaceRoot, actionRoot)
	if err != nil || actionRel == ".." || strings.HasPrefix(actionRel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("action invocation workspace escapes session workspace")
	}
	store, err := NewFileArtifactStore(c.session.Workspace, c.session.Workspace)
	if err != nil {
		return nil, err
	}
	type pendingArtifact struct {
		request PutArtifactRequest
	}
	pending := make([]pendingArtifact, 0, len(declared))
	providerName := ""
	if c.phaseWorkflow != nil && task.Action != nil {
		providerName = c.phaseWorkflow.providerName(normalizeCapability(task.Action.Capability))
	}
	for index, artifact := range declared {
		if strings.TrimSpace(artifact.Path) == "" {
			return nil, fmt.Errorf("action artifacts[%d] path is required", index)
		}
		resolved, resolveErr := resolveArtifactSourcePath(actionRoot, artifact.Path)
		if resolveErr != nil {
			return nil, fmt.Errorf("action artifacts[%d] %q: %w", index, artifact.Path, resolveErr)
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil {
			return nil, fmt.Errorf("action artifacts[%d] %q: %w", index, artifact.Path, statErr)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("action artifacts[%d] %q must be a regular file", index, artifact.Path)
		}
		file, openErr := os.Open(resolved)
		if openErr != nil {
			return nil, fmt.Errorf("action artifacts[%d] %q: %w", index, artifact.Path, openErr)
		}
		content, readErr := io.ReadAll(file)
		closeErr := file.Close()
		if readErr != nil {
			return nil, fmt.Errorf("action artifacts[%d] %q: %w", index, artifact.Path, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("action artifacts[%d] %q: %w", index, artifact.Path, closeErr)
		}
		relative, relErr := filepath.Rel(workspaceRoot, resolved)
		if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("action artifact %q escapes workspace", artifact.Path)
		}
		pending = append(pending, pendingArtifact{request: PutArtifactRequest{
			Content: content, Kind: artifact.Kind, Role: artifact.Role, Path: filepath.ToSlash(relative), Description: artifact.Description,
			MediaType: artifact.MediaType, RunID: coordinatorRuntimeRunID(c), TaskID: todoID, Agent: task.Agent,
			Provider: providerName, Attempt: attempt,
		}})
	}
	refs := make([]ArtifactRef, 0, len(pending))
	for _, item := range pending {
		putResult, putErr := store.Put(ctx, item.request)
		if putErr != nil {
			return nil, putErr
		}
		if verifyErr := store.Verify(ctx, putResult.ArtifactRef); verifyErr != nil {
			return nil, verifyErr
		}
		refs = append(refs, putResult.ArtifactRef)
	}
	return refs, nil
}

type runtimeActionReceipt struct {
	Diagnostics                   []string                `json:"diagnostics,omitempty"`
	ExitCode                      *int                    `json:"exit_code,omitempty"`
	Attempt                       int                     `json:"attempt,omitempty"`
	Diagnosis                     *ActionFailureDiagnosis `json:"diagnosis,omitempty"`
	RuntimeMediaHash              string                  `json:"runtime_media_hash,omitempty"`
	Version                       int                     `json:"version"`
	RunID                         string                  `json:"run_id,omitempty"`
	TaskID                        string                  `json:"task_id"`
	Agent                         string                  `json:"agent,omitempty"`
	ActionID                      string                  `json:"action_id"`
	Capability                    string                  `json:"capability"`
	Provider                      string                  `json:"provider,omitempty"`
	ProviderDescriptorSHA256      string                  `json:"provider_descriptor_sha256,omitempty"`
	Type                          string                  `json:"type"`
	Status                        string                  `json:"status"`
	StartedAt                     time.Time               `json:"started_at"`
	FinishedAt                    time.Time               `json:"finished_at"`
	Output                        string                  `json:"output,omitempty"`
	Error                         string                  `json:"error,omitempty"`
	RunInputSnapshotID            string                  `json:"run_input_snapshot_id,omitempty"`
	RunInputSnapshotHash          string                  `json:"run_input_snapshot_hash,omitempty"`
	MaterializedActionPayloadHash string                  `json:"materialized_action_payload_hash,omitempty"`
	BoundInputs                   map[string]string       `json:"bound_inputs,omitempty"`
	RuntimeOutputsHash            string                  `json:"runtime_outputs_hash,omitempty"`
	catalogActionReceiptFields
}

func (c *Coordinator) emitRuntimeActionEvent(eventType string, task TaskDef, todoID, actionID, status string, startedAt, finishedAt time.Time, output string, actionErr error, providerArtifacts ...[]ArtifactRef) {
	if c == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.ActionsEnabled() || task.Action == nil {
		return
	}
	if strings.TrimSpace(actionID) == "" {
		actionID = "structured-action-" + safeNameRegex.ReplaceAllString(todoID, "-") + "-" + fmt.Sprintf("%d", startedAt.UnixNano())
		if strings.TrimSpace(todoID) == "" {
			actionID = "structured-action-unknown-" + fmt.Sprintf("%d", startedAt.UnixNano())
		}
	}
	capability := normalizeCapability(task.Action.Capability)
	c.report(c.newEvent(eventType).withAgent(task.Agent).withTodoID(todoID).withMessage(task.Action.Type).withData(map[string]any{"action_id": actionID, "action_type": task.Action.Type}))
	providerName := c.phaseWorkflow.providerName(capability)
	refs := []ArtifactRef{}
	failureSignature := ""
	if actionErr != nil {
		failureSignature = c.phaseWorkflow.actionExecutionError(task, actionErr).Signature().String()
	}
	if eventType != "action_started" {
		ref, err := c.writeRuntimeActionReceipt(runtimeActionReceipt{
			Diagnosis:   actionDiagnosisFromError(actionErr),
			Diagnostics: actionProcessEvidenceFromError(actionErr), ExitCode: actionExitCodeFromError(actionErr), Attempt: c.currentTaskAttempt(todoID),
			RuntimeMediaHash: c.taskRuntimeMediaHash(todoID),
			Version:          2, RunID: coordinatorRuntimeRunID(c), TaskID: todoID, Agent: task.Agent, ActionID: actionID,
			Capability: capability, Provider: providerName, ProviderDescriptorSHA256: c.phaseWorkflow.providerDescriptorDigest(capability),
			Type: task.Action.Type, Status: status,
			StartedAt: startedAt, FinishedAt: finishedAt,
			RunInputSnapshotID: task.RunInputSnapshotID, RunInputSnapshotHash: task.RunInputSnapshotHash,
			MaterializedActionPayloadHash: task.MaterializedActionPayloadHash, BoundInputs: cloneStringMap(task.BoundInputs),
			RuntimeOutputsHash: func() string {
				if item := c.todoItemByID(todoID); item != nil && item.TypedResult != nil {
					return item.TypedResult.RuntimeOutputsHash
				}
				return ""
			}(),
			Output: utils.TruncateString(utils.RedactSecrets(output), 1000),
			Error: func() string {
				if actionErr == nil {
					return ""
				}
				return utils.TruncateString(utils.RedactSecrets(actionErr.Error()), 1000)
			}(),
			catalogActionReceiptFields: catalogReceiptFields(task),
		}, actionID)
		if err != nil {
			failureSignature = "runtime_action_receipt_failed: " + utils.TruncateString(utils.RedactSecrets(err.Error()), 300)
			_ = c.emitEvent("observability_degraded", "runtime", todoID, LifecycleEventPayload{
				Phase: runtimeActionEventPhase(c.phaseWorkflow), Agent: task.Agent, Provider: providerName,
				Capability: capability, ActionID: actionID, ToolName: task.Action.Type,
				FailureSignature: failureSignature, Artifacts: []ArtifactRef{},
			})
		} else {
			refs = append(refs, ref)
		}
	}
	for _, artifacts := range providerArtifacts {
		refs = append(refs, artifacts...)
	}
	_ = c.emitEvent(eventType, "runtime", todoID, LifecycleEventPayload{
		RuntimeMediaHash: c.taskRuntimeMediaHash(todoID),
		Phase:            runtimeActionEventPhase(c.phaseWorkflow), Agent: task.Agent, Provider: providerName,
		Capability: capability, ActionID: actionID, ToolName: task.Action.Type,
		ActionStatus: status, FailureSignature: failureSignature, Artifacts: refs,
		ActionDiagnosis:    actionDiagnosisFromError(actionErr),
		RunInputSnapshotID: task.RunInputSnapshotID, RunInputSnapshotHash: task.RunInputSnapshotHash,
		MaterializedActionPayloadHash: task.MaterializedActionPayloadHash, BoundInputs: cloneStringMap(task.BoundInputs),
		RuntimeOutputsHash: func() string {
			if item := c.todoItemByID(todoID); item != nil && item.TypedResult != nil {
				return item.TypedResult.RuntimeOutputsHash
			}
			return ""
		}(),
		CatalogRuntimeFields: catalogRuntimeFields(task.CatalogAction),
	})
}

func (c *Coordinator) writeRuntimeActionReceipt(receipt runtimeActionReceipt, actionID string) (ArtifactRef, error) {
	path, err := c.phaseWorkflow.runtimeWorkspace().Resolve(filepath.Join("receipts", actionID+".json"))
	if err != nil {
		return ArtifactRef{}, err
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return ArtifactRef{}, err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return ArtifactRef{}, err
	}
	return ArtifactRef{
		ID: actionID, Kind: "receipt", Type: "runtime_action_receipt",
		Path:        filepath.ToSlash(filepath.Join("runtime", "receipts", actionID+".json")),
		Description: "structured ActionProvider execution receipt", RunID: receipt.RunID,
		TaskID: receipt.TaskID, Agent: receipt.Agent, CreatedAt: receipt.FinishedAt,
	}, nil
}

// materializeCheckpointedProtocolRepair fills the receipt gap between a
// successful submit_result checkpoint and the protocol repair's terminal
// status update. It preserves prior schema-repair history and records the
// checkpointed result as the successful attempt so a later restart has a
// complete forensic record without replaying a repair model turn.
func (c *Coordinator) materializeCheckpointedProtocolRepair(item *TodoItem, agentName string, result *TaskResult) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil || item == nil || result == nil {
		return fmt.Errorf("protocol repair receipt requires a task and submitted result")
	}

	receipt := ExecutionReceipt{
		RunID:             c.executionRunID,
		TaskID:            item.ID,
		Attempt:           1,
		OccurrenceAttempt: c.taskAttempt(item.ID),
		ProducerID:        agentName,
		StartedAt:         time.Now(),
		FinishedAt:        time.Now(),
	}
	if item.ExecutionReceipt != nil {
		receipt = cloneExecutionReceipt(item.ExecutionReceipt)
	}
	if receipt.RunID == "" {
		receipt.RunID = c.executionRunID
		if receipt.RunID == "" {
			receipt.RunID = c.taskTracker.TodoList().RunID()
		}
	}
	if receipt.TaskID == "" {
		receipt.TaskID = item.ID
	}
	if receipt.Attempt < 1 {
		receipt.Attempt = 1
	}
	if receipt.ProducerID == "" {
		receipt.ProducerID = agentName
	}
	if receipt.StartedAt.IsZero() {
		receipt.StartedAt = time.Now()
	}
	if receipt.ResultWorkDispatchID == "" {
		receipt.FinishedAt = time.Now()
	}

	var prior *RepairProvenance
	if receipt.RepairProvenance != nil {
		copyPrior := *receipt.RepairProvenance
		copyPrior.History = append([]RepairAttemptProvenance(nil), receipt.RepairProvenance.History...)
		prior = &copyPrior
	}
	provenance := &RepairProvenance{
		Attempted:       true,
		Success:         true,
		SubmittedResult: result,
	}
	if prior != nil {
		provenance.History = append(provenance.History, prior.History...)
		provenance.OperatorGrants = slices.Clone(prior.OperatorGrants)
		provenance.RepairAttempts = prior.RepairAttempts
		for _, attempt := range prior.History {
			if attempt.Attempt > provenance.RepairAttempts {
				provenance.RepairAttempts = attempt.Attempt
			}
		}
		if prior.Success && prior.SubmittedResult != nil && validateCompletedTaskResult(prior.SubmittedResult) == nil {
			provenance.Prompt = prior.Prompt
		}
	}
	if n := len(provenance.History); n > 0 && provenance.History[n-1].FallbackReserved && provenance.History[n-1].Attempt == provenance.RepairAttempts && len(provenance.OperatorGrants) == 0 {
		last := &provenance.History[n-1]
		last.FallbackReserved = false
		last.Success = true
		last.FailureReason = ""
		last.SubmittedResult = result
		receipt.RepairProvenance = provenance
		c.applyResultContractReceipt(item.ID, result, &receipt)
		return c.setAttemptReceipt(item.ID, &receipt)
	}
	if provenance.RepairAttempts == 0 {
		provenance.RepairAttempts = 1
	} else if prior == nil || !prior.Success {
		provenance.RepairAttempts++
	}
	if prior == nil || !prior.Success {
		provenance.History = append(provenance.History, RepairAttemptProvenance{
			Attempt:         provenance.RepairAttempts,
			InvocationRunID: c.executionRunID,
			Success:         true,
			SubmittedResult: result,
		})
	}
	receipt.RepairProvenance = provenance
	c.applyResultContractReceipt(item.ID, result, &receipt)
	return c.setAttemptReceipt(item.ID, &receipt)
}

// persistProtocolRepairPreparationFailure records a repair attempt that could
// not reach the repair stream. The receipt must be durable before the caller
// blocks the interrupted task so resume/replay retains both the binding/setup
// failure and the attempt history.
func (c *Coordinator) persistProtocolRepairPreparationFailure(item *TodoItem, agentName string, attempt int, prompt string, priorAttempts int, history []RepairAttemptProvenance, prepErr error) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil || item == nil || prepErr == nil {
		return fmt.Errorf("protocol repair preparation receipt requires task and error")
	}
	receipt := ExecutionReceipt{
		RunID:             c.executionRunID,
		TaskID:            item.ID,
		Attempt:           1,
		OccurrenceAttempt: c.taskAttempt(item.ID),
		ProducerID:        agentName,
		StartedAt:         time.Now(),
		FinishedAt:        time.Now(),
	}
	if item.ExecutionReceipt != nil {
		receipt = cloneExecutionReceipt(item.ExecutionReceipt)
	}
	if receipt.RunID == "" {
		receipt.RunID = c.executionRunID
		if receipt.RunID == "" {
			receipt.RunID = c.taskTracker.TodoList().RunID()
		}
	}
	if receipt.TaskID == "" {
		receipt.TaskID = item.ID
	}
	if receipt.Attempt < 1 {
		receipt.Attempt = 1
	}
	if receipt.ProducerID == "" {
		receipt.ProducerID = agentName
	}
	if receipt.StartedAt.IsZero() {
		receipt.StartedAt = time.Now()
	}
	if receipt.ResultWorkDispatchID == "" {
		receipt.FinishedAt = time.Now()
	}

	repairHistory := append([]RepairAttemptProvenance(nil), history...)
	repairHistory = append(repairHistory, RepairAttemptProvenance{
		Attempt:         attempt,
		InvocationRunID: c.executionRunID,
		Prompt:          prompt,
		FailureReason:   repairFailurePreparation,
	})
	repairAttempts := max(priorAttempts, attempt)
	for _, prior := range repairHistory {
		repairAttempts = max(repairAttempts, prior.Attempt)
	}
	var grants []ResultRepairGrant
	if receipt.RepairProvenance != nil {
		grants = receipt.RepairProvenance.OperatorGrants
	}
	receipt.RepairProvenance = &RepairProvenance{
		Attempted:      true,
		Prompt:         prompt,
		Error:          prepErr.Error(),
		FailureReason:  repairFailurePreparation,
		RepairAttempts: repairAttempts,
		History:        repairHistory,
		OperatorGrants: grants,
	}
	return c.setAttemptReceipt(item.ID, &receipt)
}

// resumeProtocolIncompleteTask repairs a checkpointed protocol failure using
// only the result submission tool. The original worker already ran before the
// checkpoint was written, so this path must never call executeTask's worker
// setup, reset the todo for retry, or expose the worker's configured tools.
// The persisted Output is the authoritative execution evidence supplied to
// the repair model.
func (c *Coordinator) resumeProtocolIncompleteTask(parentCtx context.Context, task TaskDef, item *TodoItem) (string, error) {
	if c == nil || item == nil {
		return "", fmt.Errorf("protocol repair requires a task checkpoint")
	}
	var bindingErr error
	parentCtx, bindingErr = c.restoreRunInputTaskCheckout(parentCtx, item)
	if bindingErr != nil {
		return "", bindingErr
	}
	// An isolated attempt's changes exist only in its world. Without that
	// world the task cannot complete from its repair, whatever the repair
	// provenance says; it is re-dispatched instead.
	if item.WorkerWorkspace.isolated() {
		boundCtx, repairWorld, redispatched, handled, err := c.resumeIsolatedProtocolRepair(parentCtx, task, item)
		if handled {
			return redispatched, err
		}
		parentCtx = boundCtx
		defer func() {
			current := c.todoItemByID(item.ID)
			retainIsolatedNormalization(repairWorld, canResumeDirectNormalization(current) ||
				isNormalizedVerificationPending(current) || normalizedDirectContinuationReceipt(current) && current.Status == TaskProtocolIncomplete)
			c.closeIsolatedAttempt(parentCtx, repairWorld, "protocol_repair_exit")
		}()
	}
	if isNormalizedVerificationPending(item) {
		return c.resumeNormalizedVerification(parentCtx, task, item)
	}
	return c.resumeProtocolIncompleteResult(parentCtx, task, item)
}

func (c *Coordinator) resumeProtocolIncompleteResult(parentCtx context.Context, task TaskDef, item *TodoItem) (string, error) {
	output := item.Output

	if err := interruptedStoppedWorkSubmission(item); err != nil {
		return "", c.persistStoppedWorkSubmission(item.Agent, task.Goal, item.ID, output, err)
	}
	// A runtime correction is stored before its attempt finishes. A receipt
	// completed here could not prove the original work, so stop.
	if !hasFinishedReceipt(item) && item.ResultCandidate != nil && item.ResultCandidate.Prepared {
		return "", c.persistStoppedWorkSubmission(item.Agent, task.Goal, item.ID, output,
			errors.New(candidateReviewMarker+"the attempt stopped before its execution receipt was complete; the preserved result cannot be accepted without it"))
	}
	hasCompletedResult := isCompletedLocalResult(item.TypedResult)
	if err := unauthorizedMaskedText(item); err != nil && !hasCompletedResult {
		return "", c.persistStoppedWorkSubmission(item.Agent, task.Goal, item.ID, output, err)
	}
	if !hasCompletedResult && pendingSplitSubmission(item) {
		return c.resumeSplitSubmission(parentCtx, task, item)
	}
	if !hasCompletedResult && canResumeDirectNormalization(item) {
		return c.resumeDirectNormalization(parentCtx, task, item)
	}

	if (item.TypedResult == nil || !isLocalSubmittedResultSource(item.TypedResult.Source)) && item.ResultCandidate != nil && item.ResultCandidate.Prepared {
		return c.resumePreparedResultCandidate(parentCtx, task, item)
	}

	// submit_result checkpoints TypedResult before the caller can persist the
	// repair receipt and terminal status. A crash in that interval leaves a
	// protocol_incomplete task with a valid result but no provenance. Treat
	// that result as the durable repair boundary: record the missing receipt and
	// finish locally, without clearing it or making another repair-agent call.
	if hasCompletedResult {
		agentName := strings.ToLower(strings.TrimSpace(item.Agent))
		if agentName == "" {
			agentName = strings.ToLower(strings.TrimSpace(task.Agent))
		}
		if agentName == "" {
			agentName = "worker"
		}
		resolvedModel := task.Model
		if normalizedDirectContinuationReceipt(item) && item.ExecutionReceipt.RepairProvenance.Success {
			c.storeSubmittedTaskResult(item.ID, item.TypedResult)
			return c.finishProtocolRepair(parentCtx, item, task, agentName, resolvedModel, item.TypedResult, output)
		}
		materialize := c.materializeCheckpointedProtocolRepair
		if canResumeDirectNormalization(item) {
			materialize = func(item *TodoItem, _ string, result *TaskResult) error {
				return c.materializeDirectNormalizationReceipt(item, result)
			}
		} else if normalizedDirectContinuationReceipt(item) {
			materialize = func(item *TodoItem, agentName string, result *TaskResult) error {
				return c.materializeNormalizedSchemaCorrection(item, agentName, result)
			}
		} else if item.ResultCandidate != nil && item.ResultCandidate.Prepared {
			materialize = func(item *TodoItem, _ string, result *TaskResult) error {
				return c.materializePreparedCandidateReceipt(item, result)
			}
		}
		if err := materialize(item, agentName, item.TypedResult); err != nil {
			return "", err
		}
		c.storeSubmittedTaskResult(item.ID, item.TypedResult)
		return c.finishProtocolRepair(parentCtx, item, task, agentName, resolvedModel, item.TypedResult, output)
	}

	agentName := strings.ToLower(strings.TrimSpace(item.Agent))
	if agentName == "" {
		agentName = strings.ToLower(strings.TrimSpace(task.Agent))
	}
	if agentName == "" {
		agentName = "worker"
	}
	resolvedModel := task.Model
	// If a successful repair was checkpointed before the status transition,
	// finalize it locally. This avoids spending another repair turn and still
	// never replays worker execution.
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.RepairProvenance != nil {
		provenance := item.ExecutionReceipt.RepairProvenance
		if provenance.Success && provenance.SubmittedResult != nil && validateCompletedTaskResult(provenance.SubmittedResult) == nil {
			c.storeSubmittedTaskResult(item.ID, provenance.SubmittedResult)
			return c.finishProtocolRepair(parentCtx, item, task, agentName, resolvedModel, provenance.SubmittedResult, output)
		}
		if provenance.Attempted && provenance.RepairAttempts >= taskProtocolRepairAttemptLimit(item) {
			err := fmt.Errorf("protocol result-only repair exhausted after %d attempt(s)", provenance.RepairAttempts)
			detail := c.FailureDetail(err, FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
			return "", err
		}
		if provenance.Attempted && provenance.FailureReason != RepairFailureInvalidSchema &&
			!c.protocolRepairCanRetryFinalization(task, item.ID, provenance.FailureReason) {
			err := fmt.Errorf("protocol result-only repair cannot be retried after %s", provenance.FailureReason)
			detail := c.FailureDetail(err, FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
			return "", err
		}
	}

	canonical, err := c.canonicalWorkerAttemptContextForID(item.ID)
	if err != nil {
		detail := c.FailureDetail(err, FailureSourceError)
		c.PersistFailureWithClassAndStatusAndOutput(item.Agent, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
		return "", err
	}
	task = canonical.Task
	agentDef := canonical.Agent
	agentName = strings.ToLower(agentDef.Name)
	resolvedModel, err = c.resolveTaskExecutionModel(agentDef, task, item.ID)
	if err != nil {
		detail := c.FailureDetail(err, FailureSourceError)
		c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
		return "", err
	}
	repairTarget := task.ResolvedExecutionTarget
	repairDef := agentDef
	model := grantedResultRepairModel(item)
	automatic := false
	if receipt := item.ExecutionReceipt; receipt != nil && receipt.WorkEmptyOutputLimit && len(collectionRepairGrants(receipt)) == 0 {
		history := protocolRepairHistory(receipt)
		if len(history) == 1 && history[0].RetryDecision == switchEmptyLimit && history[0].EmptyOutputLimit && history[0].FailureReason == RepairFailureNoToolCall {
			target, ok := c.automaticRepairTarget(repairTarget)
			if !ok {
				return "", errors.New("automatic result repair target is no longer admitted")
			}
			model = target.String()
			automatic = true
		}
	}
	if model != "" {
		repairTarget, err = c.resultRepairTarget(model)
		if err != nil {
			return "", err
		}
		resolvedModel = model
		copyDef := *agentDef
		copyDef.Generation.Model = model
		repairDef = &copyDef
	}
	var invariantRepairInstructions string
	var invariantRepairMetadata InvocationMetadata
	if task.InvariantVerification != "" {
		originalAttempt := item.Retries + 1
		if item.ExecutionReceipt != nil && item.ExecutionReceipt.Attempt > 0 {
			originalAttempt = item.ExecutionReceipt.Attempt
		}
		invariantRepairMetadata, err = c.invariantRepairIdentity(canonical.Todo, originalAttempt)
		if err != nil {
			detail := c.FailureDetail(err, FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
			return "", fmt.Errorf("prepare invariant protocol repair: %w", err)
		}
		invariantRepairInstructions, _, err = c.invariantRepairInstructions(item.ID, originalAttempt, invariantRepairMetadata.ModelExecutionID)
		if err != nil {
			detail := c.FailureDetail(err, FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
			return "", fmt.Errorf("prepare invariant protocol repair: %w", err)
		}
	}
	finalizationBinding := c.taskFinalizationBinding(item.ID, false)
	priorAttempts := 0
	var repairHistory []RepairAttemptProvenance
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.RepairProvenance != nil {
		priorAttempts = item.ExecutionReceipt.RepairProvenance.RepairAttempts
		repairHistory = append(repairHistory, item.ExecutionReceipt.RepairProvenance.History...)
	}

	workerCtx := withoutCoordinatorRequestPreflight(parentCtx)
	var repairInvocation providerBoundInvocationContext
	var bindErr error
	repairEvidence, evidenceErr := c.restoreProtocolRepairToolEvidence(parentCtx, item)
	if evidenceErr != nil {
		bindErr = fmt.Errorf("restore protocol repair evidence: %w", evidenceErr)
		if normalizedDirectContinuationReceipt(item) {
			return "", c.settleNormalizedRecoveryRead(item, task, rejectNormalizationRecoveryRead(bindErr))
		}
	}
	restoredSteps := protocolRepairTranscriptSteps(repairEvidence)
	observationText, hasSuccessfulObservation, observationErr := c.protocolRepairObservations(parentCtx, item.ID, repairEvidence, restoredSteps)
	bindErr = errors.Join(bindErr, observationErr)
	rejectedSubmission, rejectionErr := c.recoveredNormalizationRejection(parentCtx, item)
	if rejectionErr != nil {
		return "", c.settleNormalizedRecoveryRead(item, task, rejectNormalizationRecoveryRead(rejectionErr))
	}
	if rejectedSubmission == "" {
		rejectedSubmission = protocolRepairRejectedSubmission(nil, restoredSteps)
	}
	if strings.TrimSpace(output) == "" && !hasSuccessfulObservation && rejectedSubmission == "" && bindErr == nil {
		bindErr = errors.New("protocol-incomplete checkpoint has no worker output or authenticated observations for result-only repair")
	}
	executionEvidence := output + observationText + rejectedSubmission
	repairPrompt := fmt.Sprintf("## Goal\n%s\n\n## Execution Output\n%s\n\n## Repair Instructions\nThe worker has not supplied an accepted submit_result. Call submit_result exactly once using only the execution facts above and the bound result contract. Do NOT execute work, inspect files, call any other tool, or emit a prose final response.%s%s", task.Goal, executionEvidence, invariantRepairInstructions, finalizationBinding)
	baseRepairPrompt := repairPrompt
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.ArtifactScope != nil {
		workerCtx = context.WithValue(workerCtx, artifactAccessScopeKey, cloneArtifactAccessScope(item.ExecutionReceipt.ArtifactScope))
		if _, contract, contractErr := c.boundResultContract(item.ID); contractErr != nil {
			bindErr = contractErr
		} else if contract != nil && contract.evidenceKeys != nil {
			manifest, manifestErr := authoritativeTaskContextManifest(item, item.ExecutionReceipt.Attempt, item.ExecutionReceipt.ModelExecutionID)
			if manifestErr != nil {
				bindErr = manifestErr
			} else {
				workerCtx = withInvocationMetadata(workerCtx, invocationMetadataFromManifest(manifest))
			}
		}
	}
	if c.repairAgentOverride == nil && bindErr == nil {
		if repairTarget.IsZero() {
			bindErr = fmt.Errorf("protocol repair requires an admitted execution target")
		} else {
			backend, backendErr := c.ExecutionRegistry().ResolveBackend(repairTarget.Backend)
			if backendErr != nil {
				bindErr = fmt.Errorf("resolve protocol repair backend: %w", backendErr)
			} else if backend.Kind() != execution.BackendKindLLM {
				bindErr = fmt.Errorf("protocol result repair is unsupported for agent execution backend %q", repairTarget.Backend)
			} else {
				workerCtx, repairInvocation, bindErr = c.resolveProviderBoundInvocationContext(workerCtx, resolvedModel, repairDef)
			}
		}
	}
	if bindErr != nil {
		if receiptErr := c.persistProtocolRepairPreparationFailure(item, agentName, priorAttempts+1, repairPrompt, priorAttempts, repairHistory, bindErr); receiptErr != nil {
			bindErr = errors.Join(bindErr, receiptErr)
		}
		detail := c.FailureDetail(bindErr, FailureSourceError)
		c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
		return "", fmt.Errorf("resolve protocol repair provider context: %w", bindErr)
	}
	var repairAgent fantasy.Agent
	var repairTools ResolvedWorkerTools
	createRepairAgent := func() {
		repairAgent = nil
		err = nil
		if c.repairAgentOverride != nil {
			repairAgent = c.repairAgentOverride
		} else if c.providerManager != nil {
			resolvedRepairTools, resolveErr := c.ToolResolver().ResolveTaskTools(workerCtx, agentDef, WorkerToolResolutionRequest{
				Task: task, TodoID: item.ID, Mode: WorkerToolResolutionResume,
			})
			if resolveErr != nil {
				err = resolveErr
			} else {
				repairTools = resolvedRepairTools
				gatedBackend, executionTarget, gatedErr := c.gatedAgentBackendForTarget(repairTarget)
				if gatedErr != nil {
					err = fmt.Errorf("resolve protocol repair execution backend: %w", gatedErr)
				} else {
					provider, providerErr := gatedBackend.AgentProvider(workerCtx, executionTarget)
					if providerErr != nil {
						err = fmt.Errorf("admit protocol repair provider access: %w", providerErr)
					} else {
						repairAgent, err = c.createGatedAgent(workerCtx, provider, agent.AgentConfig{
							Def:               c.repairGenerationDef(repairDef, repairTarget, item.ExecutionReceipt, repairHistory),
							TeamConfig:        &c.session.Config,
							WorkDir:           c.projectDir,
							MaxSteps:          1,
							InvocationModelID: resolvedModel,
							AdmissionContext:  repairInvocation.AdmissionContext,
						}, resolvedRepairTools.Tools)
					}
				}
			}
		}
	}
	createRepairAgent()
	if err != nil {
		c.report(c.newEvent("step").withAgent(agentName).withMessage(fmt.Sprintf("failed to create protocol repair agent: %v", err)).withTodoID(item.ID))
	}
	if repairAgent == nil {
		if err == nil {
			err = errors.New("protocol result-only repair agent unavailable")
		}
		if receiptErr := c.persistProtocolRepairPreparationFailure(item, agentName, priorAttempts+1, repairPrompt, priorAttempts, repairHistory, err); receiptErr != nil {
			err = errors.Join(err, receiptErr)
		}
		detail := c.FailureDetail(err, FailureSourceError)
		c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
		return "", err
	}

	repairCtx := context.WithValue(workerCtx, tools.AgentToolsAllowedKey, []string{"submit_result"})
	repairCtx = context.WithValue(repairCtx, protocolRepairExecutionKey{}, true)
	repairCtx = withProtocolRepairToolEvidence(repairCtx, repairEvidence)
	repairCtx = context.WithValue(repairCtx, llmUsageReceiptExpectedKey{}, false)
	repairCtx = context.WithValue(repairCtx, todoIDKey{}, item.ID)
	repairCtx = context.WithValue(repairCtx, modelKey{}, resolvedModel)
	repairCtx = context.WithValue(repairCtx, tools.AgentNameKey, agentName)
	repairCtx = context.WithValue(repairCtx, hooks.AgentNameKey, agentName)
	repairCtx = context.WithValue(repairCtx, hooks.TeamNameKey, c.session.Config.Name)
	repairCtx = context.WithValue(repairCtx, hooks.TaskDescKey, task.Goal)
	if task.InvariantVerification != "" {
		repairCtx = withInvocationMetadata(repairCtx, invariantRepairMetadata)
	} else if (normalizationContract(item) || item.Execution.SubmitAfterRequiredReads) && item.ExecutionReceipt != nil && item.ExecutionReceipt.ResultWorkDispatchID != "" {
		manifest, manifestErr := authoritativeTaskContextManifest(item, item.ExecutionReceipt.Attempt, item.ExecutionReceipt.ModelExecutionID)
		if manifestErr != nil {
			return "", fmt.Errorf("restore work evidence for result repair: %w", manifestErr)
		}
		repairCtx = withInvocationMetadata(repairCtx, invocationMetadataFromManifest(manifest))
	} else if c.phaseWorkflow.State() == PhaseFailed && item.Phase != "" && len(collectionRepairGrants(item.ExecutionReceipt)) > 0 {
		// The failed workflow remains closed. Compile the authorized submission
		// in its task's original phase, even without a work manifest.
		metadata, _ := invocationMetadataFromContext(repairCtx)
		metadata.Phase = item.Phase
		repairCtx = withInvocationMetadata(repairCtx, metadata)
	}
	repairCtx = withContextWindowRequestDescriptor(repairCtx, c.newContextWindowRequestDescriptorWithContext(repairCtx, resolvedModel, repairDef, repairTools.Tools, agentName, "protocol-repair"))
	timing := &taskTiming{}
	timing.reset()
	c.report(c.newEvent("step").withAgent(agentName).withMessage("resuming protocol task through result-only repair").withTodoID(item.ID))
	var typedRes *TaskResult
	var repairReason RepairFailureReason
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.RepairProvenance != nil {
		repairReason = item.ExecutionReceipt.RepairProvenance.FailureReason
	}
	var repairSuccess bool
	var runErr error
	for attempt := priorAttempts + 1; attempt <= taskProtocolRepairAttemptLimit(c.todoItemByID(item.ID)); attempt++ {
		if attempt > priorAttempts+1 {
			createRepairAgent()
			if err != nil || repairAgent == nil {
				return "", fmt.Errorf("prepare next candidate repair: %w", err)
			}
			repairCtx = withContextWindowRequestDescriptor(repairCtx, c.newContextWindowRequestDescriptorWithContext(repairCtx, resolvedModel, repairDef, repairTools.Tools, agentName, "protocol-repair"))
		}
		workerAttempt := attempt
		if item.ExecutionReceipt != nil && item.ExecutionReceipt.Attempt > 0 {
			workerAttempt = item.ExecutionReceipt.Attempt
		}
		if scope, ok := artifactAccessScopeFromContext(repairCtx); ok {
			workerAttempt = scope.Attempt
		}
		c.setCurrentTaskAttempt(item.ID, workerAttempt)
		attemptCtx := context.WithValue(repairCtx, executionAttemptKey{}, workerAttempt)
		attemptCtx = context.WithValue(attemptCtx, protocolRepairAttemptKey{}, attempt)
		if identity, ok := c.activeTaskResultOccurrence(item.ID); ok {
			attemptCtx = withSubmitResultRuntimeIdentity(attemptCtx, identity)
		}
		repairCallEvidence := &toolCallEvidence{}
		attemptCtx = context.WithValue(attemptCtx, toolCallEvidenceKey{}, repairCallEvidence)
		if attempt > 1 && repairReason != RepairFailureInvalidSchema {
			repairPrompt = resultOnlyRetryPrompt(baseRepairPrompt, repairReason, repairHistory, attempt == taskProtocolRepairAttemptLimit(c.todoItemByID(item.ID)))
		} else if attempt > 1 {
			repairPrompt = fmt.Sprintf("## Goal\n%s\n\n## Schema-only repair\nThe previous result-only repair call did not match the active result schema. Correct the exact runtime validation error below. This is the final repair attempt. Call submit_result exactly once with corrected schema and preserve the execution facts below. Do NOT execute work, inspect files, call any other tool, or emit a prose final response.\n\n## Runtime validation error\n%s\n\n## Execution Output\n%s%s%s%s", task.Goal, schemaRepairDiagnostic(latestRepairAttemptError(repairHistory)), executionEvidence, rejectedSubmission, invariantRepairInstructions, finalizationBinding)
		}
		// Candidate repair verifies cited observations under the active attempt lease.
		preparedPrompt, prepareErr := c.prepareAuxiliaryPrompt(attemptCtx, "result_repair", repairPrompt)
		if prepareErr != nil {
			runErr = fmt.Errorf("prepare protocol repair prompt: %w", prepareErr)
			repairReason = repairFailurePreparation
			repairHistory = append(repairHistory, RepairAttemptProvenance{
				Attempt:         attempt,
				InvocationRunID: c.executionRunID,
				Model:           resolvedModel,
				Prompt:          omitRejectedSubmission(repairPrompt, rejectedSubmission),
				FailureReason:   repairFailurePreparation,
			})
			if err := c.checkpointProtocolRepairAttempt(item, agentName, repairPrompt, repairHistory, nil, false, repairReason, runErr); err != nil {
				return "", err
			}
			break
		}
		if repairReason == RepairFailureInvalidSchema || item.ExecutionReceipt != nil && item.ExecutionReceipt.WorkSubmissionFailure == RepairFailureInvalidSchema {
			if err := c.reserveProtocolSchemaCorrection(item.ID, agentName, omitRejectedSubmission(repairPrompt, rejectedSubmission), attempt, repairHistory); err != nil {
				return "", err
			}
		}
		if automatic {
			if err := c.reserveEmptyLimitFallback(item, agentName, resolvedModel, repairHistory); err != nil {
				return "", err
			}
		}
		var repairLimit outputLimitObservation
		_, steps, callErr := c.runAgentWithStatusAndHistory(repairLimit.bind(attemptCtx), repairAgent, agentName, preparedPrompt, nil, timing, fantasy.StepCountIs(1))
		promptForReceipt := omitRejectedSubmission(repairPrompt, rejectedSubmission)
		if latest := protocolRepairRejectedSubmission(repairCallEvidence, steps); latest != "" {
			rejectedSubmission = latest
		}
		runErr = callErr
		typedRes = c.GetTaskResult(item.ID)
		if callErr != nil {
			repairReason = repairFailurePreparation
		} else {
			repairReason, _ = classifyRepairFailure(steps, typedRes)
		}
		repairDiagnostic := repairValidationError(steps)
		repairSuccess = typedRes != nil && isLocalSubmittedResultSource(typedRes.Source) && validateCompletedTaskResult(typedRes) == nil
		repairSubmissionFailure := submissionFailureDetails(steps)
		repairHistory = append(repairHistory, RepairAttemptProvenance{
			Attempt:                        attempt,
			InvocationRunID:                c.executionRunID,
			Model:                          resolvedModel,
			Success:                        repairSuccess,
			Prompt:                         promptForReceipt,
			SubmittedResult:                typedRes,
			FailureReason:                  repairReason,
			Error:                          repairDiagnostic,
			EmptyOutputLimit:               repairLimit.confirmed(steps),
			Generation:                     protocolRepairGenerationDiagnostic(steps),
			InterruptedResultNormalization: repairSubmissionFailure.Normalization,
			SubmissionReceiptID:            repairSubmissionFailure.receiptID(item.ID, workerAttempt, attempt),
		})
		retryFinalization := hasSuccessfulObservation && c.shouldRetryFinalization(task, item.ID, repairReason, callErr) && parentCtx.Err() == nil
		if attempt == 1 && retryFinalization {
			repairHistory[0].RetryDecision, _ = c.emptyLimitDecision(item.ExecutionReceipt, repairHistory[0], repairTarget)
		}
		if err := c.checkpointProtocolRepairAttempt(item, agentName, repairPrompt, repairHistory, typedRes, repairSuccess, repairReason, runErr); err != nil {
			return "", err
		}
		// Rebuild provider admission and tools from the durable first turn.
		if attempt == 1 && repairHistory[0].RetryDecision == switchEmptyLimit {
			return c.resumeProtocolIncompleteResult(parentCtx, task, c.todoItemByID(item.ID))
		}
		if repairSuccess || (repairReason != RepairFailureInvalidSchema && !retryFinalization) {
			break
		}
	}

	if repairSuccess {
		return c.finishProtocolRepair(parentCtx, item, task, agentName, resolvedModel, typedRes, output)
	}
	if repairReason == "" {
		repairReason = RepairFailureNoToolCall
	}
	err = fmt.Errorf("protocol result-only repair failed for task %s (%s): %s", item.ID, agentName, repairReason)
	if canResumeDirectNormalization(c.todoItemByID(item.ID)) {
		return "", errors.Join(rejectLocalResult(RepairFailureCommit, err), c.checkpointNormalizedContinuation(parentCtx, item.ID, output))
	}
	detail := c.FailureDetail(err, FailureSourceError)
	c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
	return "", err
}

func (c *Coordinator) finishProtocolRepair(ctx context.Context, item *TodoItem, task TaskDef, agentName, resolvedModel string, result *TaskResult, output string) (string, error) {
	ctx, bindingErr := c.restoreRunInputTaskCheckout(ctx, c.todoItemByID(item.ID))
	if bindingErr != nil {
		return "", bindingErr
	}
	collection := isCommittedNormalizedCollection(item)
	completionInput := coordinatorTaskOutput(output, result)
	output = completionInput
	current := c.todoItemByID(item.ID)
	direct := current != nil && current.ResultContract != nil && current.ResultContract.Normalizer != "" && currentResultCollection(current) == nil
	normalized := direct || collection
	durableVerification := normalized || c.isCommittedFanoutCollection(item)
	if direct {
		task = taskDefFromTodoItem(current)
		ctx = context.WithValue(ctx, todoIDKey{}, item.ID)
		ctx = context.WithValue(ctx, protocolRepairExecutionKey{}, true)
		var err error
		result, output, err = c.finalizeRecoveredNormalizedResult(ctx, current, task, result, output)
		if err != nil {
			if reason := localResultRejectionReason(err); reason == RepairFailureCommit || reason == RepairFailureSource {
				return "", c.settleNormalizedRecoveryRead(current, task, err)
			}
			class := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err})
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, c.FailureDetail(err, FailureSourceError), NeedsHuman, class, TaskBlocked, completionInput)
			return "", err
		}
	}
	if collection {
		if err := c.verifyNormalizedCollectionTerminal(ctx, current, task, output); err != nil {
			return "", err
		}
		var err error
		result, err = c.finalizeNormalizedCollectionResult(ctx, current, result)
		if err != nil {
			return "", c.settleNormalizedRecoveryRead(current, task, err)
		}
		output = coordinatorTaskOutput(output, result)
		if taskUsesVerbatimTranscript(task) {
			output = formatVerbatimTranscriptManifest(result.RawOutputRef)
		}
	}
	if direct {
		current = c.todoItemByID(item.ID)
		if err := c.verifyNormalizedWorkTerminal(ctx, current, task, current.ExecutionReceipt, output); err != nil {
			return "", err
		}
	} else if !collection {
		if err := c.terminalTaskFailure(ctx, item.ID); err != nil {
			detail := c.FailureDetail(err, FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureVerify, TaskBlocked, output)
			return "", err
		}
	}
	if normalized {
		current = c.todoItemByID(item.ID)
		if current.Status != TaskVerifying {
			receipt := cloneExecutionReceipt(current.ExecutionReceipt)
			if err := c.checkpointWorkerCompletion(ctx, item.ID, &receipt, result, output, true); err != nil {
				return "", c.normalizedCompletionWriteFailure(ctx, item.ID, output, err)
			}
		}
	}
	if task.Verify != "" || task.VerifySpec != nil {
		var verification *VerificationResult
		var err error
		if !normalized {
			if err := c.commitTaskTransitionFromCurrent(ctx, item.ID, TaskVerifying, "running objective verification", output, nil); err != nil {
				return "", err
			}
		}
		if durableVerification {
			verification, err = c.verifyNormalizedDeliverable(ctx, item.ID, c.session.Agents[agentName], task, result, output)
			if reason := localResultRejectionReason(err); reason == RepairFailureCommit || reason == RepairFailureSource {
				return "", c.settleNormalizedRecoveryRead(c.todoItemByID(item.ID), task, err)
			}
		} else {
			verification, err = c.verifyTaskDeliverableWithSpecAndResult(ctx, nil, task, nil, result)
		}
		if verification != nil {
			if verification.ProjectFingerprint != "" {
				receipt := cloneExecutionReceipt(c.todoItemByID(item.ID).ExecutionReceipt)
				receipt.VerifyResult = verification
				if receiptErr := c.setAttemptReceipt(item.ID, &receipt); receiptErr != nil {
					return "", receiptErr
				}
			}
			if normalized {
				c.noteObjectiveVerifierResult(item.ID, err == nil && isVerifySuccess(verification))
			}
			_ = c.taskTracker.TodoList().SetVerificationResult(item.ID, verification)
		}
		if err != nil {
			if cause := context.Cause(ctx); localCollectionCommitOnly(ctx) && cause != nil {
				return "", cause
			}
			detail := c.FailureDetail(fmt.Errorf("deliverable verification failed after protocol repair: %w", err), FailureSourceError)
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureVerify, TaskBlocked, output)
			return "", err
		}
	}
	if err := validateTaskOutput(task, completionInput); err != nil {
		completionErr := fmt.Errorf("task completion validation failed after protocol repair: %w", err)
		detail := c.FailureDetail(completionErr, FailureSourceError)
		c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, detail, NeedsHuman, FailureProtocol, TaskBlocked, output)
		return "", completionErr
	}
	if durableVerification && task.AdversarialVerify > 0 {
		if err := c.verifyNormalizedWithSkeptic(ctx, task, item.ID, result, output); err != nil {
			if reason := localResultRejectionReason(err); reason == RepairFailureCommit || reason == RepairFailureSource {
				return "", c.settleNormalizedRecoveryRead(c.todoItemByID(item.ID), task, err)
			}
			c.PersistFailureWithClassAndStatusAndOutput(agentName, task.Goal, item.ID, c.FailureDetail(err, FailureSourceError), NeedsHuman, FailureVerify, TaskBlocked, output)
			return "", err
		}
	}
	if handled, redispatched, err := c.applyIsolatedProtocolRepair(ctx, item, task, agentName, result, output); handled {
		return redispatched, err
	}
	if !collection && task.SideEffect == SideEffectNone {
		if err := c.recordDirectRepairSuccess(item.ID, result); err != nil {
			return "", err
		}
	}
	summary := strings.TrimSpace(result.Summary)
	if summary == "" {
		summary = "protocol result-only repair succeeded"
	}
	if c.session != nil && c.session.Workspace != "" {
		taskTS := time.Now().Format("20060102-150405")
		if err := writeTaskFile(c.session.Workspace, c.session.Config.Name, agentName, taskTS, "done", task.Goal, output); err != nil {
			log.Printf("warning: failed to write task file: %v", err)
		}
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, item.ID, TaskDone, summary, output, nil); err != nil {
		if normalized {
			return "", rejectLocalResultPersistence(err)
		}
		return "", err
	}
	c.releaseIsolatedAttempt(isolatedAttemptFromContext(ctx))
	c.recordTerminalTypedTaskResult(item.ID)
	c.reconcileTaskStatusProjection()
	c.forgetRecoveredFailures(item.ID)
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("done").withAgent(agentName).withOutput(output).withMessage("protocol result-only repair completed").withModel(resolvedModel).withTodoID(item.ID))
	return output, nil
}

// freeTextResultNeedsSummary recognizes the only outputs the opt-in free-text
// compatibility mode may repair: blank output and a short, unfinished
// narration. It intentionally does not soften normal completion validation.
func freeTextResultNeedsSummary(task TaskDef, output string) bool {
	return validateTaskOutput(task, output) != nil
}

func incompleteReadOnlyReviewSummary(stepCount int) string {
	return fmt.Sprintf("Task evidence is incomplete: the read-only worker used %d inspection step(s) but the provider returned no final report. The task transcript preserves the inspected commands and outputs; treat this task as inconclusive rather than as a successful result.", stepCount)
}

// rescueFinalSummary gives an agent that stopped without a final message one
// genuinely tool-free turn to summarize what it did.  It deliberately does
// not replay the full step history: a large diff can consume the entire
// context window before the model sees the final-report instruction, and old
// tool-call messages can tempt it to call tools that this rescue does not
// expose.  The compact tool inventory preserves an honest coverage boundary
// without turning the recovery turn into another inspection round.
func (c *Coordinator) rescueFinalSummary(ctx context.Context, ag fantasy.Agent, agentName string, agentDef *agent.AgentDef, resolvedModel string, task TaskDef, steps []fantasy.StepResult, timing *taskTiming) string {
	if ctx.Err() != nil {
		return ""
	}
	rescueDef := agentDef
	if rescueDef == nil {
		rescueDef = &agent.AgentDef{Name: agentName, Generation: agent.GenerationParams{Model: resolvedModel}}
	}
	rescueDef = c.injectWorkerContext(ctx, rescueDef)
	var rescueInvocation providerBoundInvocationContext
	if c.workerAgentOverride == nil {
		if task.ResolvedExecutionTarget.IsZero() {
			return ""
		}
		backend, backendErr := c.ExecutionRegistry().ResolveBackend(task.ResolvedExecutionTarget.Backend)
		if backendErr != nil || backend.Kind() != execution.BackendKindLLM {
			return ""
		}
		var bindErr error
		ctx, rescueInvocation, bindErr = c.resolveProviderBoundInvocationContext(ctx, resolvedModel, rescueDef)
		if bindErr != nil {
			return ""
		}
	}
	// Rebuild the agent with no tools. Merely telling the original agent not to
	// call tools is insufficient: a model that hit its step limit often makes
	// another tool call instead of writing the requested summary.
	if c.workerAgentOverride == nil {
		gatedBackend, target, backendErr := c.gatedAgentBackendForTarget(task.ResolvedExecutionTarget)
		if backendErr != nil || agentDef == nil {
			return ""
		}
		provider, providerErr := gatedBackend.AgentProvider(ctx, target)
		if providerErr != nil {
			return ""
		}
		rescueAgent, createErr := c.createGatedAgent(ctx, provider, agent.AgentConfig{
			Def:               rescueDef,
			TeamConfig:        &c.session.Config,
			WorkDir:           c.projectDir,
			MaxSteps:          1,
			InvocationModelID: resolvedModel,
			AdmissionContext:  rescueInvocation.AdmissionContext,
		}, nil)
		if createErr != nil {
			return ""
		}
		ag = rescueAgent
	}
	// The rescue stream has no separate execution receipt; account its usage
	// directly in the no-progress budget.
	ctx = context.WithValue(ctx, llmUsageReceiptExpectedKey{}, false)
	ctx = context.WithValue(ctx, tools.AgentToolsAllowedKey, []string{})
	ctx = withContextWindowRequestDescriptor(ctx, c.newContextWindowRequestDescriptorWithContext(ctx, resolvedModel, rescueDef, nil, agentName, "rescue"))
	c.report(c.newEvent("step").withAgent(agentName).withMessage("agent stopped without a final message; requesting a summary turn"))
	rescuePrompt, prepareErr := c.prepareAuxiliaryPrompt(ctx, "final_summary_repair", buildRescueFinalSummaryInstruction(task))
	if prepareErr != nil {
		return ""
	}
	rescuePrompt += freeTextFinalSummaryEvidence(steps)
	if transcript, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript); transcript != nil {
		if excerpt := transcript.CompactEvidence(8, 500); excerpt != "" {
			rescuePrompt += "\n## Bounded transcript excerpts\nUse these as concrete evidence where applicable; do not invent details beyond them.\n" + excerpt
		}
	}
	summary, _, err := c.runAgentWithStatusAndHistory(ctx, ag, agentName,
		rescuePrompt,
		nil, timing, fantasy.StepCountIs(1))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(summary)
}

// buildRescueFinalSummaryInstruction preserves the task contract when a
// worker reaches its step budget and is moved to the tool-free rescue turn.
// The normal conversation may have been compacted by then; omitting this
// contract makes the rescue model unable to identify the assigned batch or
// literal range and it will (correctly) report that its evidence is unusable.
func buildRescueFinalSummaryInstruction(task TaskDef) string {
	var b strings.Builder
	b.WriteString("You stopped before writing a final message. Do NOT call any tools. ")
	b.WriteString("Write the complete Markdown final report now. Preserve literal range, batch ID, artifact paths, and other task-specific identifiers from the assigned contract. State only findings you can support from the evidence already collected; otherwise explicitly state the coverage limit. Include what you inspected, what you found, and what remains to be done.\n\n")
	b.WriteString("## Authoritative assigned task contract\n")
	b.WriteString("The following goal and constraints are the original assignment and must be retained verbatim in the handoff:\n")
	b.WriteString("Goal: ")
	b.WriteString(strings.TrimSpace(task.Goal))
	b.WriteByte('\n')
	if constraints := strings.TrimSpace(task.Constraints); constraints != "" {
		b.WriteString("Constraints: ")
		b.WriteString(constraints)
		b.WriteByte('\n')
	}
	b.WriteString("Respect any output requirements declared by that contract. Do not replace task-specific details with a generic summary.\n")
	return b.String()
}

func freeTextFinalSummaryEvidence(steps []fantasy.StepResult) string {
	var names []string
	for _, step := range steps {
		for _, call := range step.Content.ToolCalls() {
			if name := strings.TrimSpace(call.ToolName); name != "" {
				names = append(names, name)
			}
		}
	}
	if len(names) == 0 {
		return "\n\n## Bounded execution evidence\nNo tool calls were recorded. Do not claim that the assigned review was completed.\n"
	}
	return "\n\n## Bounded execution evidence\nThe earlier read-only attempt used these tools: " + strings.Join(names, ", ") + ". Raw calls and outputs remain in the task transcript; they are not available tools in this final response.\n"
}

func isTaskTimeout(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(err.Error()), "context deadline exceeded")
}

func (c *Coordinator) executeSidecarTask(ctx context.Context, task TaskDef, todoID string) (string, error) {
	if len(taskRequiredArtifactReads(task)) != 0 {
		return "", fmt.Errorf("required_reads_unsupported_execution: sidecars cannot satisfy required reads")
	}
	if taskHasMedia(task) {
		return "", c.rejectMediaTaskExecution(todoID)
	}
	s := c.AgentPool().Sidecar()
	if s == nil {
		if manifestErr := c.recordAuxiliaryFallback(ctx, "sidecar_task", "normal_worker_fallback"); manifestErr != nil {
			return "", manifestErr
		}
		// Sidecar not configured: gracefully fall back to normal agent execution
		log.Printf("[INFO] sidecar not configured for task %q, falling back to normal agent execution", task.Goal)
		return c.executeTask(ctx, task, todoID)
	}

	taskDesc := task.Goal
	if task.Constraints != "" {
		taskDesc += "\nconstraints: " + task.Constraints
	}
	// Defence in depth for the plan-time gate in ExecuteTasks: a task that
	// reaches the tool-less sidecar path while needing tools must fail here
	// rather than have its prose recorded as a completed change.
	if err := c.validateSidecarTaskContract(task); err != nil {
		c.PersistFailureWithClassAndStatus(task.Agent, taskDesc, todoID, c.FailureDetail(err, FailureSourceError), NeedsHuman, FailureContract, TaskBlocked)
		return "", err
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskInProgress, "", "", attemptStartMetadata(1)); err != nil {
		return "", fmt.Errorf("mark sidecar task started: %w", err)
	}
	c.reconcileTaskStatusProjection()
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ID == todoID {
			c.reEvaluateAffectedCriteria(ctx, item)
			break
		}
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("sidecar_call").withAgent(task.Agent).withMessage(taskDesc))

	if c.think {
		c.emitThinkDelegation(task.Agent, taskDesc, c.sidecarModel)
		c.emitThinkSidecar("Execute", fmt.Sprintf("running task via sidecar model: %s", c.sidecarModel))
	}

	sidecarTimeout := time.Duration(c.session.Config.Timeout) * time.Second
	if sidecarTimeout <= 0 {
		sidecarTimeout = 120 * time.Second
	}
	sidecarCtx, cancel := waitbudget.WithTimeout(ctx, sidecarTimeout)
	defer cancel()

	result, err := s.Execute(sidecar.WithPurpose(sidecarCtx, "sidecar_task"), taskDesc+c.requestAcceptancePrompt())
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: sidecar execute failed for agent %q: %v\n", task.Agent, err)
		c.PersistFailureWithClass(task.Agent, taskDesc, todoID, c.FailureDetail(err, FailureSourceError), RetryNone, FailureExecution)
		return "", fmt.Errorf("sidecar execution failed (model: %s): %w", c.sidecarModel, err)
	}
	if verr := validateTaskOutput(task, result); verr != nil {
		c.PersistFailureWithClass(task.Agent, taskDesc, todoID, c.FailureDetail(verr, FailureSourceError), RetryNone, FailureProtocol)
		return "", fmt.Errorf("task completion validation failed: %w", verr)
	}
	if task.Verify != "" || task.VerifySpec != nil {
		if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskVerifying, "running objective verification", "", nil); err != nil {
			return "", err
		}
		vMsg := task.Verify
		if vMsg == "" && task.VerifySpec != nil {
			vMsg = string(task.VerifySpec.Type)
		}
		c.report(c.newEvent("verify_start").withAgent(task.Agent).withMessage(vMsg).withTodoID(todoID))
		verification, verifyErr := c.verifyTaskDeliverableWithSpec(ctx, nil, task, nil)
		if verification != nil {
			c.noteObjectiveVerifierResult(todoID, verifyErr == nil && isVerifySuccess(verification))
			_ = c.taskTracker.TodoList().SetVerificationResult(todoID, verification)
		}
		if verifyErr != nil {
			c.PersistFailureWithClass(task.Agent, taskDesc, todoID, c.FailureDetail(verifyErr, FailureSourceError), RetryNone, FailureVerify)
			c.report(c.newEvent("verify_error").withAgent(task.Agent).withMessage(verifyErr.Error()).withTodoID(todoID))
			return "", fmt.Errorf("deliverable verification failed: %w", verifyErr)
		}
		c.report(c.newEvent("verify_done").withAgent(task.Agent).withMessage("objective verification passed").withTodoID(todoID))
	}

	if c.requestAcceptanceEnabled() {
		if err := c.persistSuccessfulCoordinatorTaskReceipt(todoID, task.Agent, 1, time.Now().UTC(), result); err != nil {
			return "", err
		}
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskDone, utils.TruncateRunes(result, summaryMaxRunes), result, nil); err != nil {
		return "", err
	}
	c.recordTerminalTypedTaskResult(todoID)
	c.reconcileTaskStatusProjection()
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.ID == todoID {
			c.reEvaluateAffectedCriteria(ctx, item)
			break
		}
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("done").withAgent(task.Agent).withOutput(result).withMessage("sidecar completed").withTodoID(todoID))
	return result, nil
}

// toolCallEvidence captures the most recent tool call's name, input, and
// result within a single executeTask attempt. It is per-attempt (not
// coordinator-global) to prevent cross-task leakage in the DAG scheduler's
// concurrent per-task goroutines. Tool input and result are redacted via
// utils.RedactSecrets before storage to prevent credential exposure in
// retry prompts (§6.1, §9).
type toolCallEvidence struct {
	toolName   string
	toolInput  string // redacted, bounded to 500 runes
	resultText string // redacted, bounded to 500 runes
	resultErr  bool
	// rejectedSubmitInput and rejectedSubmitError keep the attempt's last
	// submit_result call that the runtime rejected, for result-only repair.
	// An accepted call clears them. Guarded by the stream's loopDetectMu.
	rejectedSubmitInput string
	rejectedSubmitError string
}

// toolCallEvidenceKey is a context key for per-attempt tool call evidence.
type toolCallEvidenceKey struct{}

// workerStepBudgetKey carries the declared tool-step ceiling into the common
// stream hook. It is only installed for normal worker attempts; coordinator
// and result-only repair streams keep their existing explicit tool contracts.
type workerStepBudgetKey struct{}

type workerStepBudgetTerminalOnlyKey struct{}
type submitAfterRequiredReadsKey struct{}
type requiredReadsCompleteKey struct{}

// workerFreeTextFinalizationKey marks the narrow compatibility mode in which
// a read-only worker is expected to finish in prose rather than submit a typed
// result.  It is set only after allowsFreeTextWorkerResult verifies both the
// team opt-in and side_effect:none boundary.
type workerFreeTextFinalizationKey struct{}

// agentToolNames returns the concrete names in the exact tool slice handed to
// a model. It deliberately does not call SelectTools or consult frontmatter:
// callers must pass the completed invocation slice, after MCP and protocol
// tools have been appended, so authorization cannot drift from exposure.
func agentToolNames(agentTools []fantasy.AgentTool) []string {
	seen := make(map[string]bool, len(agentTools))
	names := make([]string, 0, len(agentTools))
	for _, tool := range agentTools {
		if tool == nil {
			continue
		}
		name := strings.TrimSpace(tool.Info().Name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// withEffectiveToolsAllowed attaches the tools permitted for one worker
// invocation. exposedToolNames must come from the final []fantasy.AgentTool
// supplied to that invocation, not a second SelectTools/MCP prediction. The
// agent-specific canonical MCP alias remains an authorizer concern and is
// included in addition to the concrete model-visible name.
func (c *Coordinator) withEffectiveToolsAllowed(ctx context.Context, def *agent.AgentDef, exposedToolNames []string) context.Context {
	return c.withEffectiveToolsAllowedForTask(ctx, def, exposedToolNames, TaskDef{})
}

// withEffectiveToolsAllowedForTask keeps team-level denials in force while
// admitting the exact grants of a runtime-selected static contract. This must
// mirror selectWorkerToolsForTask: exposing a granted tool without allowing it
// here makes the worker's first permitted call fail at the runtime gate.
func (c *Coordinator) withEffectiveToolsAllowedForTask(ctx context.Context, def *agent.AgentDef, exposedToolNames []string, task TaskDef) context.Context {
	ctx = withBrowserInteractionAuthority(ctx, def, task)
	if c == nil || c.session == nil {
		return ctx
	}

	allowed := append([]string(nil), exposedToolNames...)
	if def != nil {
		// Agent-specific MCP tools are a supported frontmatter grant. Keep
		// the display/tool-call name for the stream gate and add the canonical
		// agent:tool name for the transport authorizer.
		mcpAllowed := c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || c.phaseWorkflow.State() == PhaseExecute
		if mcpAllowed {
			for name := range def.MCPTools {
				name = strings.TrimSpace(name)
				if name == "" || !slices.Contains(exposedToolNames, name) {
					continue
				}
				allowed = append(allowed, strings.ToLower(strings.TrimSpace(def.Name))+":"+name)
			}
		} else if c.mcpManager != nil {
			mcpNames := make(map[string]bool)
			for _, t := range c.mcpManager.AsAgentTools() {
				if !c.workflowMCPToolAllowed(ctx, def, t.Info().Name, t) {
					mcpNames[t.Info().Name] = true
				}
			}
			for name := range def.MCPTools {
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				mcpNames[name] = true
				mcpNames[strings.ToLower(strings.TrimSpace(def.Name))+":"+name] = true
			}
			var filtered []string
			for _, name := range allowed {
				if !mcpNames[name] {
					filtered = append(filtered, name)
				}
			}
			allowed = filtered
		}
	}
	// Runtime authorization is derived from the final concrete model surface.
	// Empty and "all" declarations are selection inputs, never hidden grants.
	allowed = c.filterDeniedToolNamesWithGrants(allowed, c.taskToolGrants(def, task))
	// The concrete model surface is authoritative for compatibility aliases.
	// Remove hidden aliases from the declared union so a forged call cannot
	// invoke a default-disabled implementation through the stream gate.
	exposed := make(map[string]bool, len(exposedToolNames))
	for _, name := range exposedToolNames {
		exposed[strings.TrimSpace(name)] = true
	}
	filtered := allowed[:0]
	for _, name := range allowed {
		if isOllamaWebTool(name) && (def == nil || !explicitlyDeclaresTool(def.Tools, name)) {
			continue
		}
		if isLegacyMemoryMutationTool(name) && !exposed[name] {
			continue
		}
		filtered = append(filtered, name)
	}
	return context.WithValue(ctx, tools.AgentToolsAllowedKey, dedupeToolNames(filtered))
}

// stepBudget resolves the per-attempt step budget for def, honouring the agent's
// max-steps and then the team's (which is what --max-steps writes into), and
// falling back to the caller's role-specific default.
//
// Call sites used to pass a non-zero AgentConfig.MaxSteps directly. CreateAgent
// prefers that field over resolveMaxSteps, so every team-level and --max-steps
// override was silently discarded and every agent ran on the compiled-in
// default. Resolving here keeps the same defaults while making the overrides
// take effect.
func (c *Coordinator) stepBudget(def *agent.AgentDef, fallback int) int {
	if def != nil && def.MaxSteps > 0 {
		return def.MaxSteps
	}
	if c != nil && c.session != nil && c.session.Config.MaxSteps > 0 {
		return c.session.Config.MaxSteps
	}
	return fallback
}

// dedupeToolNames collapses duplicates introduced by unioning several grant
// sources, keeping first-seen order so allowlist logs stay readable.
func dedupeToolNames(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// authorizeStreamTool routes namespaced MCP tools through the same policy
// boundary as built-in tools. MCPToolManager uses server__tool names to keep
// names distinct; the policy contract records the canonical server:tool key.
func (c *Coordinator) authorizeStreamTool(ctx context.Context, agentName, toolName string, allowed map[string]bool) (PolicyDecision, error) {
	canonicalAgent := strings.ToLower(strings.TrimSpace(agentName))
	if allowed[canonicalAgent+":"+toolName] {
		return c.AuthorizeMCPCall(ctx, MCPAuthorizationRequest{
			Agent:        agentName,
			Server:       canonicalAgent,
			Tool:         toolName,
			AllowedTools: allowed,
			FailureMode:  c.ExecutionProfile().PolicyFailureMode,
		})
	}
	if server, tool, ok := strings.Cut(toolName, "__"); ok && server != "" && tool != "" {
		canonical := server + ":" + tool
		if allowed[toolName] || allowed[canonical] {
			allowed[canonical] = true
		}
		return c.AuthorizeMCPCall(ctx, MCPAuthorizationRequest{
			Agent:        agentName,
			Server:       server,
			Tool:         tool,
			AllowedTools: allowed,
			FailureMode:  c.ExecutionProfile().PolicyFailureMode,
		})
	}
	return c.AuthorizeToolCall(ctx, ToolAuthorizationRequest{
		Agent:        agentName,
		Tool:         toolName,
		AllowedTools: allowed,
		FailureMode:  c.ExecutionProfile().PolicyFailureMode,
	})
}

// protocolRepairAllowsRetry applies the task's existing recovery policy to a
// protocol-only failure. An omitted policy is resolved using the same policy
// engine as interrupted-task recovery, so protocol repair cannot silently
// turn manual/reconcile/never policies into worker replays.
func (c *Coordinator) protocolRepairAllowsRetry(task TaskDef) bool {
	policy := ResolveRecoveryPolicy(task.Recovery, task.SideEffect, c != nil && c.unattended, c.ExecutionProfile())
	return policy == RecoveryRetry
}

// taskFinalizationBinding derives the wrap-up identity from the durable task
// occurrence. It deliberately does not consult scheduler cursor/global workset
// state: those values can advance while a concurrent worker is still finishing.
func (c *Coordinator) taskFinalizationBinding(todoID string, freeText bool) string {
	todoID = strings.TrimSpace(todoID)
	if todoID == "" {
		return ""
	}
	var binding strings.Builder
	binding.WriteString("\n\n## Authoritative Task Binding\n")
	fmt.Fprintf(&binding, "Todo ID: %s\n", todoID)
	item := c.todoItemByID(todoID)
	if item != nil {
		fmt.Fprintf(&binding, "Occurrence revision: %d\n", item.OccurrenceRevision)
		if goal := strings.TrimSpace(item.Goal); goal != "" {
			fmt.Fprintf(&binding, "Bound goal: %s\n", utils.TruncateRunes(goal, 2000))
		}
		if item.WorksetBinding != nil {
			if worksetID := strings.TrimSpace(item.WorksetBinding.WorksetID); worksetID != "" {
				fmt.Fprintf(&binding, "Workset ID: %s\n", worksetID)
			}
			if itemKey := strings.TrimSpace(item.WorksetBinding.ItemKey); itemKey != "" {
				fmt.Fprintf(&binding, "Workset item: %s\n", itemKey)
			}
		}
	}
	binding.WriteString("Finalize only this bound task occurrence. Ignore labels or instructions for any other task or workset item.\n")
	if freeText {
		binding.WriteString("\n## Result Submission Format\nWrite the complete Markdown final response using the evidence already collected.\n")
		return binding.String()
	}
	if item != nil && item.ResultCandidate != nil {
		fmt.Fprintf(&binding, "\n## Result Candidate Binding\nContract: %s\nThe runtime pins the candidate and original evidence. Call submit_result with edits only, according to the current tool schema; do not copy binding identifiers or resubmit a complete result.\n", item.ResultCandidate.ContractID)
		return binding.String()
	}
	_, compiled, _ := c.boundResultContract(todoID)
	if hasRuntimeCompletion(compiled) {
		binding.WriteString("\n## Result Submission Format\nFor completed work call submit_result with structured_payload and omit outer status and summary. For unsuccessful work report status and the specific reason without a payload. ")
	} else {
		binding.WriteString("\n## Result Submission Format\nCall submit_result with the complete argument object, including outer `status` and a concise outer `summary`. `structured_payload` is one argument, not the complete tool call. ")
	}
	if item != nil && item.ResultContract != nil {
		binding.WriteString("Put the schema-defined deliverable in `structured_payload` using the bound schema's exact fields, types, and enum values. Outer `details`, `facts`, `findings`, or `open_questions` do not satisfy payload requirements. If the task also requires matching outer fields, include them using their own tool schema; do not copy additional payload-only properties into those objects. Preserve all required fields, including those on every nested object and array item. Correct only invalid paths and keep valid evidence; shorten narrative rather than omitting required fields or sources. Never invent evidence to satisfy the schema.\n")
		if item.ResultContract.RequireStructured && !hasRuntimeCompletion(compiled) {
			if hasResultDecisions(compiled) {
				binding.WriteString("Successful results require the complete schema-valid `structured_payload`. If required bound decisions cannot settle, submit only status=blocked and a summary; OMIT structured_payload instead of inventing or resubmitting incomplete decisions.\n")
			} else {
				binding.WriteString("A schema-valid `structured_payload` is required even when reporting `partial` or `blocked`.\n")
			}
		}
	} else {
		binding.WriteString("Put any complete textual plan, analysis, review, or report in outer `details`. For outer `open_questions`, use strings or objects with `question` and optional string `context`/`detail` fields.\n")
	}
	return binding.String()
}

func (c *Coordinator) runAgentWithStatusAndHistory(ctx context.Context, ag fantasy.Agent, agentName, prompt string, history []fantasy.Message, timing *taskTiming, extraStop ...fantasy.StopCondition) (string, []fantasy.StepResult, error) {
	ctx = c.withChromePageVerification(ctx)
	toolMediaFailure := new(toolMediaFailureState)
	ctx = withNativeProviderCounter(ctx, c)
	ctx = mcp.WithToolResultPublisher(ctx, func(callCtx context.Context, tool mcp.MCPTool, call fantasy.ToolCall, result mcp.RuntimeToolResult) (fantasy.ToolResponse, error) {
		response, err := c.publishToolMediaResult(callCtx, tool, call, result)
		toolMediaFailure.record(err)
		return response, err
	})
	if protocolRepairExecution(ctx) && agent.MessagesHaveMedia(history) {
		view, err := mediaTextResultView(history)
		if err != nil {
			return "", nil, err
		}
		history = view
	}
	admissionPrompt := prompt
	sdkPrompt := prompt
	if nativeWorkerInput(ctx) {
		admissionPrompt = nativeWorkerAdmissionPrompt(prompt, history)
		sdkPrompt = ""
	} else if coordinatorMediaPromptCommitted(ctx, prompt, history) {
		admissionPrompt, sdkPrompt = "", ""
	}
	acceptedTerminalResult := &acceptedTerminalResultStop{}
	ctx = context.WithValue(ctx, acceptedTerminalResultStopKey{}, acceptedTerminalResult)
	submissionTurn := new(atomic.Bool)
	ctx = context.WithValue(ctx, resultSubmissionTurnKey{}, submissionTurn)
	ctx = mcp.WithToolAuthorizer(ctx, func(callCtx context.Context, server, tool, input string) error {
		if _, ok := c.mcpManager.WorkerPolicy(server + "__" + tool); ok {
			if denial, _ := c.authorizeDynamicLogicalInvocation(callCtx, agentName, server+"__"+tool, input); denial != "" {
				return fmt.Errorf("MCP worker authorization denied: %s", denial)
			}
		}
		allowed := make(map[string]bool)
		for _, name := range tools.GetToolsAllowed(callCtx) {
			allowed[strings.TrimSpace(name)] = true
		}
		policyServer := server
		if strings.EqualFold(server, agentName) {
			policyServer = strings.ToLower(strings.TrimSpace(agentName))
		}
		canonical := policyServer + ":" + tool
		if allowed[server+"__"+tool] || allowed[canonical] || allowed[tool] || allowed[strings.ToLower(server)+":"+tool] {
			allowed[canonical] = true
		}
		decision, err := c.AuthorizeMCPCall(callCtx, MCPAuthorizationRequest{
			Agent:        agentName,
			Server:       policyServer,
			Tool:         tool,
			AllowedTools: allowed,
			FailureMode:  c.ExecutionProfile().PolicyFailureMode,
		})
		if err != nil {
			return err
		}
		if decision.Code != DecisionAllow {
			return fmt.Errorf("MCP authorization denied for %s: %s", canonical, decision.Reason)
		}
		return nil
	})
	reportFn := c.reportStatus
	workspace := c.session.Workspace
	teamName := c.session.Config.Name
	logWrite := func(entry string) { writeLLMLog(workspace, teamName, agentName, entry) }

	// Pick up the TodoItem ID injected by executeTask so events can be attributed to a task.
	todoID, _ := ctx.Value(todoIDKey{}).(string)
	var coordinatorFailure *coordinatorStreamFailure
	if todoID == CoordTodoID {
		coordinatorFailure = &coordinatorStreamFailure{}
	}
	ctx = context.WithValue(ctx, coordinatorStreamFailureKey{}, coordinatorFailure)
	attemptTokens, _ := ctx.Value(attemptBudgetKey{}).(*attemptBudget)
	var outputFailure coordinatorStreamFailure
	var tokenStateMu sync.Mutex
	var tokenSteps []*tokenStepAdmission
	var activeTokenStep *tokenStepAdmission
	newTokenStepSettlement := func(requestTokens int64) *tokenStepAdmission {
		if requestTokens <= 0 {
			requestTokens = 1
		}
		// This path runs only after the provider has already returned usage.
		// Settlement must not attempt a second admission: admission belongs to
		// PrepareStep, while observed usage is always charged, including when it
		// takes the ledger beyond the configured cap.
		admission := &tokenStepAdmission{requestTokens: requestTokens}
		tokenStateMu.Lock()
		tokenSteps = append(tokenSteps, admission)
		tokenStateMu.Unlock()
		return admission
	}

	var loopDetectMu sync.Mutex
	var lastToolCall *lastToolCallEntry
	// Fantasy's local-tool executor ignores OnToolResult errors. Retain
	// a terminal submit_result loop for this stream, including continuations,
	// so it stops before another provider call and survives a successful return.
	var terminalSubmitResultErr error
	submitResultLoopFailure := func() error {
		loopDetectMu.Lock()
		defer loopDetectMu.Unlock()
		return terminalSubmitResultErr
	}
	normalizeUsageTokens := func(usage fantasy.Usage) int64 {
		if usage.TotalTokens > 0 {
			return usage.TotalTokens
		}
		return usage.InputTokens + usage.OutputTokens
	}
	var observedStreamUsageMu sync.Mutex
	var observedStreamUsage int64
	var directStreamUsageRecorded bool
	// Delta-logging state for llm.log: how many messages this stream has
	// already logged, and the approximate size of the latest request (used to
	// estimate tokens when the provider reports none).
	var llmLogMu sync.Mutex
	loggedMsgs := 0
	lastReqBytes := 0
	consecutiveErrCount := 0
	// Maps in-flight tool call IDs to their input so error counting can match
	// on tool+input; counting by tool name alone lets one failure of input A
	// plus one failure of input B trip the detector on a first repeat of B.
	type pendingToolCall struct {
		input   string
		started time.Time
	}
	type toolCallKey struct {
		name, id string
	}
	pendingTools := make(map[toolCallKey][]pendingToolCall)
	submitResultFailures := make(map[string]*toolLoopResults)
	// Fantasy can reorder results across IDs. Local submit_result is serial
	// and the returned steps preserve result order within each ID.
	submissionResults := make(map[string]int)
	var recoveryMu sync.Mutex
	pendingRecovery := ""
	tp := &ThinkParser{}
	textRepetitionDetector := NewStreamRepetitionDetector()
	reasoningRepetitionDetector := NewStreamRepetitionDetector()
	streamPreflight := coordinatorRequestPreflightFromContext(ctx)
	workerDescriptor, hasWorkerDescriptor := contextWindowRequestDescriptorFromContext(ctx)
	var contextManager *ContextWindowManager
	coordinatorFallbackUsed := false
	coordinatorFallbackAttempted := false
	if streamPreflight != nil || hasWorkerDescriptor {
		contextManager = NewContextWindowManagerWithPredecessor(defaultCounter, func(compactCtx context.Context, messages []fantasy.Message, predecessor *StructuredSummary) ([]fantasy.Message, *StructuredSummary, error) {
			if streamPreflight == nil {
				return c.buildTransientWorkerCompactionProjection(compactCtx, messages, predecessor, prompt)
			}
			counts := make([]int, len(messages))
			for i := range counts {
				counts[i] = 1
			}
			projection := c.buildTransientCompactionProjection(compactCtx, messages, 0, counts, predecessor)
			if projection.err != nil {
				return nil, nil, projection.err
			}
			return projection.messages, projection.summary, nil
		})
	}

	submitAfterReads, _ := ctx.Value(submitAfterRequiredReadsKey{}).(bool)
	var readHandoffPrepared atomic.Bool
	stopWhen := append([]fantasy.StopCondition(nil), extraStop...)
	stopWhen = append(stopWhen, func(steps []fantasy.StepResult) bool {
		if readHandoffPrepared.Load() && len(steps) > 0 {
			for _, call := range steps[len(steps)-1].Content.ToolCalls() {
				if call.ToolName != submitResultToolName {
					return true
				}
			}
		}
		return false
	})
	stopWhen = append(stopWhen, func([]fantasy.StepResult) bool {
		// finish seals both successful and failed coordinator outcomes. Stop
		// before another model turn can reinterpret that terminal tool result.
		return coordinatorFailure.failure() != nil || (todoID == CoordTodoID && (c.finishCalled.Load() || c.workflowWrapUpReady())) ||
			submitResultLoopFailure() != nil || acceptedTerminalResult.isAcceptedFor(c, todoID)
	})
	var toolChoice *fantasy.ToolChoice
	if repairing, _ := ctx.Value(protocolRepairExecutionKey{}).(bool); repairing {
		// A result-only turn has one authorized tool and must submit a result.
		// Prompt text alone permits a provider to return prose with no tool call.
		toolChoice = new(fantasy.SpecificToolChoice(submitResultToolName))
	}
	streamCall := fantasy.AgentStreamCall{
		Prompt:     sdkPrompt,
		Messages:   history,
		StopWhen:   stopWhen,
		ToolChoice: toolChoice,
		// Fantasy's streaming loop reads this field directly, not the
		// agent-level default set via fantasy.WithRepairToolCall in
		// agent.CreateAgent — see internal/agent/toolcall_repair.go.
		RepairToolCall: agent.RepairConcatenatedToolCall,
		PrepareStep: func(ctx context.Context, opts fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
			submissionTurn.Store(false)
			if err := outputFailure.failure(); err != nil {
				return ctx, fantasy.PrepareStepResult{}, err
			}
			if err := toolMediaFailure.failure(); err != nil {
				return ctx, fantasy.PrepareStepResult{}, err
			}
			if err := coordinatorFailure.failure(); err != nil {
				return ctx, fantasy.PrepareStepResult{}, err
			}
			if err := submitResultLoopFailure(); err != nil {
				return ctx, fantasy.PrepareStepResult{}, err
			}
			// A fallback continuation carries its candidate preflight in the
			// returned context. Resolve it per step so the model, admission
			// context, and request shaping cannot drift back to the original
			// model after the first downshift.
			activePreflight := coordinatorRequestPreflightFromContext(ctx)
			if activePreflight == nil {
				activePreflight = streamPreflight
			}
			modelID := ""
			if opts.Model != nil {
				modelID = opts.Model.Model()
			}
			admissionContext := agent.ProviderAdmissionContext{}
			admissionPhase := "worker"
			if activePreflight != nil {
				admissionContext = activePreflight.admissionContextValue()
				admissionPhase = "initial"
			} else if hasWorkerDescriptor {
				admissionContext = workerDescriptor.AdmissionContext
			}
			attempt, _ := ctx.Value(executionAttemptKey{}).(int)
			if _, admissionErr, handled := c.rejectBoundZeroCoordinatorAdmission(ctx, ContextWindowRequest{
				ModelID:          modelID,
				AdmissionContext: admissionContext,
			}, admissionPhase, todoID, attempt); handled {
				return ctx, fantasy.PrepareStepResult{}, admissionErr
			}
			// Keep this request within the provider-bound context model token budget.
			spec := modelContextSpecForProviderRequest(agent.ProviderRequest{ModelID: modelID, AdmissionContext: admissionContext})
			if !admissionContext.IsBound() {
				spec = globalRegistry.GetSpec(modelID)
			}
			spec = spec.WithEffectiveMaxOutputTokens(c.resolveAgentMaxOutputTokens(c.agentDefByName(agentName)))
			budget := c.ContextCompiler().CalculateBudget(spec, 0, 0)
			preparedMessages := opts.Messages
			stepBudget, hasStepBudget := ctx.Value(workerStepBudgetKey{}).(int)
			freeTextFinalization, _ := ctx.Value(workerFreeTextFinalizationKey{}).(bool)
			stepBudgetCheckpoint := ""
			var runtimeRequiredMessages []fantasy.Message
			var readCalls requiredReadCalls
			if submitAfterReads {
				readCalls = make(requiredReadCalls)
			}
			terminalOnly := false
			readsComplete := false
			if hasStepBudget && stepBudget > 0 {
				remaining := stepBudget - opts.StepNumber
				// Reserve the same final 20% window used for the checkpoint as a
				// genuine finalization grace period.  A three-step tail on a
				// forty-step review is too small for a model to stop exploring,
				// consolidate evidence, and emit a Markdown handoff; in practice
				// workers reached the cap and rescue lost the task contract.
				checkpointAt := max(1, (stepBudget+4)/5)
				wrapUpAt := checkpointAt
				if remaining == checkpointAt {
					if freeTextFinalization {
						stepBudgetCheckpoint = "\n\n## Step Budget Checkpoint\nYou have reached the final 20% of the tool-step budget. Stop expanding exploration, consolidate the evidence you already have, and prepare your complete Markdown final response.\n"
					} else {
						stepBudgetCheckpoint = "\n\n## Step Budget Checkpoint\nYou have reached the final 20% of the tool-step budget. Stop expanding exploration, consolidate the evidence you already have, and prepare an accurate submit_result.\n"
					}
				}
				if remaining <= wrapUpAt {
					terminalOnly = true
					if freeTextFinalization {
						stepBudgetCheckpoint = "\n\n## Step Budget Wrap-up\nReason code: step_budget_wrap_up. Do not make any new inspection calls. Write your complete Markdown final response now using the evidence already collected.\n"
					} else {
						stepBudgetCheckpoint = "\n\n## Step Budget Wrap-up\nReason code: step_budget_wrap_up. Do not make any new inspection calls. Call submit_result now with the evidence already collected.\n"
					}
				}
			}
			if stepBudgetCheckpoint != "" {
				stepBudgetCheckpoint += c.taskFinalizationBinding(todoID, freeTextFinalization)
				directive := fantasy.NewUserMessage(stepBudgetCheckpoint)
				preparedMessages = append(append([]fantasy.Message(nil), preparedMessages...), directive)
				runtimeRequiredMessages = append(runtimeRequiredMessages, directive)
			}
			if collector, _ := ctx.Value(resultCollectionInvocationKey{}).(string); collector == "" {
				readErr := c.validateRequiredArtifactReadDelivery(ctx, todoID, readCalls)
				if submitAfterReads {
					runtimeRequiredMessages = append(requiredReadHistory(opts.Steps, readCalls), runtimeRequiredMessages...)
				}
				if readErr != nil {
					if _, missing := readErr.(*artifactReadCoverageIncomplete); !missing {
						return ctx, fantasy.PrepareStepResult{}, readErr
					}
					directive := fantasy.NewUserMessage("## Required artifact delivery\nBefore finalizing, use the authorized native artifact viewer to deliver these missing source bytes. Ranges are half-open source bytes, not history/output offsets. Coverage proves delivery only, not understanding.\n" + readErr.Error())
					preparedMessages = append(append([]fantasy.Message(nil), preparedMessages...), directive)
					runtimeRequiredMessages = append(runtimeRequiredMessages, directive)
					terminalOnly = false
				} else if submitAfterReads {
					readsComplete = true
					directive := fantasy.NewUserMessage("All required artifact ranges have been delivered. Call submit_result with the report supported by that evidence.")
					preparedMessages = append(append([]fantasy.Message(nil), preparedMessages...), directive)
					runtimeRequiredMessages = append(runtimeRequiredMessages, directive)
				}
			}
			recoveryMu.Lock()
			if pendingRecovery != "" {
				directive := fantasy.NewUserMessage(pendingRecovery)
				preparedMessages = append(append([]fantasy.Message(nil), preparedMessages...), directive)
				runtimeRequiredMessages = append(runtimeRequiredMessages, directive)
				pendingRecovery = ""
			}
			recoveryMu.Unlock()
			historicalMessages, historicalProtected, historicalErr := protectHistoricalResultMessages(ctx, preparedMessages)
			if historicalErr != nil {
				return ctx, fantasy.PrepareStepResult{}, historicalErr
			}
			if len(historicalProtected) > 0 && contextManager == nil {
				return ctx, fantasy.PrepareStepResult{}, fmt.Errorf("historical result request requires full provider budget admission")
			}
			preparedMessages = historicalMessages
			runtimeRequiredMessages = append(runtimeRequiredMessages, historicalProtected...)
			stepDescriptor := workerDescriptor
			if readsComplete {
				stepDescriptor.Tools = filterConcreteToolsByNames(workerDescriptor.Tools, []string{submitResultToolName})
			}
			var preflightSystem string
			var preflightTools []fantasy.AgentTool
			preflightApplied := false
			contextChanged := false
			if contextManager != nil {
				if activePreflight == nil {
					attempt, _ := ctx.Value(executionAttemptKey{}).(int)
					descriptor := stepDescriptor
					if descriptor.ModelID == "" {
						descriptor.ModelID = modelID
					}
					if descriptor.ModelContext.ContextWindow <= 0 {
						descriptor.ModelContext = spec
					}
					if descriptor.Window <= 0 {
						descriptor.Window = spec.ContextWindow
					}
					if descriptor.ReservedOutputTokens <= 0 {
						descriptor.ReservedOutputTokens = spec.MaxOutputTokens
					}
					if descriptor.SafetyMarginTokens <= 0 {
						descriptor.SafetyMarginTokens = spec.SafetyMarginTokens
					}
					admission, admissionErr := c.admitCoordinatorContext(ctx, contextManager, ContextWindowRequest{
						ModelID: descriptor.ModelID, System: descriptor.System, Tools: descriptor.Tools,
						Messages: preparedMessages, Prompt: admissionPrompt, Window: descriptor.Window,
						AdmissionContext:       descriptor.AdmissionContext,
						ProtectedMessages:      runtimeRequiredMessages,
						PreserveFittingRequest: submitAfterReads,
						ReservedOutputTokens:   descriptor.ReservedOutputTokens, SafetyMarginTokens: descriptor.SafetyMarginTokens,
						StepNumber: opts.StepNumber, Owner: descriptor.Owner, Scope: descriptor.Scope,
					}, "worker", todoID, attempt)
					if admissionErr != nil {
						// Only the admission error itself can authorize this
						// handoff. Joined telemetry failures must propagate.
						if pairing, ok := errors.Unwrap(admissionErr).(*toolPairingError); ok &&
							admission.RejectionReason == contextWindowReasonInvalidPairing &&
							pairing.Reason == "duplicate_call_id" && !pairing.PriorResult &&
							readsComplete && len(readCalls) > 0 {
							return ctx, fantasy.PrepareStepResult{}, &requiredReadHistoryHandoff{cause: admissionErr, steps: opts.Steps}
						}
						return ctx, fantasy.PrepareStepResult{}, admissionErr
					}
					if admission.Decision == ContextWindowCannotFit {
						return ctx, fantasy.PrepareStepResult{}, &CannotFitError{ModelID: descriptor.ModelID, RequestTokens: admission.RequestTokens, Available: admission.Budget.Available, ProvenNoSend: true}
					}
					preparedMessages = admission.Messages
					contextChanged = !reflect.DeepEqual(preparedMessages, opts.Messages)
				} else {
					fullSystem, fullTools := activePreflight.configuration()
					attempt, _ := ctx.Value(executionAttemptKey{}).(int)
					admission, admissionErr := c.admitCoordinatorContext(ctx, contextManager, ContextWindowRequest{
						ModelID:              modelID,
						System:               fullSystem,
						Tools:                fullTools,
						AdmissionContext:     activePreflight.admissionContextValue(),
						Messages:             preparedMessages,
						Prompt:               admissionPrompt,
						Window:               activePreflight.windowValue(),
						ReservedOutputTokens: spec.MaxOutputTokens,
						SafetyMarginTokens:   spec.SafetyMarginTokens,
						StepNumber:           opts.StepNumber,
					}, "initial", todoID, attempt)
					if admissionErr != nil {
						return ctx, fantasy.PrepareStepResult{}, admissionErr
					}
					if admission.Candidate != nil {
						// A compacted candidate is explicitly typed by the admission
						// owner. It is not yet provider-safe, but it is the only
						// history that preflight may use to calculate optional tool
						// projection. Prompt-only CannotFit has no candidate and keeps
						// the original opts.Messages unchanged.
						preparedMessages = admission.Candidate.Messages
					} else if admission.Decision != ContextWindowCannotFit {
						preparedMessages = admission.Messages
					}
					contextChanged = !reflect.DeepEqual(preparedMessages, opts.Messages)

					var preflightErr error
					preflightSystem, preflightTools, preflightApplied, preflightErr = activePreflight.prepare(ctx, preparedMessages, admissionPrompt, spec.MaxOutputTokens, opts.StepNumber)
					if preflightErr != nil {
						return ctx, fantasy.PrepareStepResult{}, preflightErr
					}
					requestSystem, requestTools := fullSystem, fullTools
					if preflightApplied {
						requestSystem, requestTools = preflightSystem, preflightTools
					}
					finalAdmission, finalErr := c.admitCoordinatorContext(ctx, contextManager, ContextWindowRequest{
						ModelID:              modelID,
						System:               requestSystem,
						Tools:                requestTools,
						AdmissionContext:     activePreflight.admissionContextValue(),
						Messages:             preparedMessages,
						Prompt:               admissionPrompt,
						Window:               activePreflight.windowValue(),
						ReservedOutputTokens: spec.MaxOutputTokens,
						SafetyMarginTokens:   spec.SafetyMarginTokens,
						StepNumber:           opts.StepNumber,
					}, "final", todoID, attempt)
					if finalErr != nil {
						return ctx, fantasy.PrepareStepResult{}, finalErr
					}
					if finalAdmission.Decision == ContextWindowCannotFit {
						fitErr := &CannotFitError{ModelID: modelID, RequestTokens: finalAdmission.RequestTokens, Available: finalAdmission.Budget.Available, ProvenNoSend: true}
						if _, provenNoSend := isProvenPreProviderCannotFit(fitErr); finalAdmission.Candidate != nil && provenNoSend && opts.StepNumber == 0 && !coordinatorFallbackUsed && !coordinatorFallbackAttempted {
							coordinatorFallbackAttempted = true
							configuredOutputReservation := c.resolveAgentMaxOutputTokens(c.agentDefByName(agentName))
							if fallback, fallbackErr := c.admitCoordinatorEarlierModel(ctx, activePreflight, preparedMessages, prompt, opts.StepNumber, configuredOutputReservation, modelID); fallbackErr != nil {
								return ctx, fantasy.PrepareStepResult{}, fallbackErr
							} else if fallback.Model != nil {
								coordinatorFallbackUsed = true
								streamPreflight = fallback.Preflight
								preparedMessages = fallback.Messages
								result := fantasy.PrepareStepResult{Messages: preparedMessages, Model: fallback.Model}
								if fallback.ToolsSet {
									result.System = &fallback.System
									result.Tools = fallback.Tools
								}
								return fallback.Context, result, nil
							}
						}
						return ctx, fantasy.PrepareStepResult{}, fitErr
					}
					preparedMessages = finalAdmission.Messages
					contextChanged = contextChanged || !reflect.DeepEqual(preparedMessages, opts.Messages)
				}
			} else {
				capResult := CapStepMessagesWithCounterResult(ctx, defaultCounter, modelID, preparedMessages, budget.Available)
				if capResult.StillOverBudget {
					return ctx, fantasy.PrepareStepResult{}, fmt.Errorf("step context window admission cannot fit request for model %q", modelID)
				}
				if capResult.Changed {
					preparedMessages = capResult.Messages
					contextChanged = true
				}
			}
			opts.Messages = preparedMessages
			requestTokens := estimateStepRequestTokens(preparedMessages, admissionPrompt)
			if nativeWorkerInput(ctx) || agent.MessagesHaveToolMedia(preparedMessages) {
				var countErr error
				requestTokens, countErr = nativeWorkerStepTokens(ctx, stepDescriptor, preparedMessages)
				if countErr != nil {
					return ctx, fantasy.PrepareStepResult{}, countErr
				}
			}
			if attemptTokens != nil {
				if err := attemptTokens.reserveContext(requestTokens); err != nil {
					return ctx, fantasy.PrepareStepResult{}, err
				}
			}
			admissionTokens := requestTokens + int64(spec.MaxOutputTokens)
			if admissionTokens <= 0 {
				admissionTokens = 1
			}
			reserved, err := c.reserveTokenStepFor(ctx, admissionTokens)
			if err != nil {
				return ctx, fantasy.PrepareStepResult{}, err
			}
			admission := &tokenStepAdmission{reservation: reserved, requestTokens: requestTokens, estimate: admissionTokens, outputFailure: &outputFailure}
			ctx = context.WithValue(ctx, tokenStepKey{}, admission)
			tokenStateMu.Lock()
			tokenSteps = append(tokenSteps, admission)
			activeTokenStep = admission
			tokenStateMu.Unlock()
			// Log only requests that cleared the circuit breaker; a rejected
			// request was never sent to the provider and must not look like an
			// attempted model call in the task evidence.
			llmLogMu.Lock()
			loggedMsgs, lastReqBytes = llmLogRequest(logWrite, opts, preparedMessages, loggedMsgs)
			llmLogMu.Unlock()
			if submitAfterReads {
				readHandoffPrepared.Store(readsComplete)
				ctx = context.WithValue(ctx, requiredReadsCompleteKey{}, readsComplete)
			}
			if contextChanged || readsComplete || terminalOnly || stepBudgetCheckpoint != "" || preflightApplied {
				result := fantasy.PrepareStepResult{Messages: preparedMessages}
				if preflightApplied {
					result.System = &preflightSystem
					result.Tools = preflightTools
				}
				if readsComplete {
					result.ActiveTools = []string{submitResultToolName}
					result.ToolChoice = new(fantasy.SpecificToolChoice(submitResultToolName))
				} else if terminalOnly {
					if freeTextFinalization {
						// An empty active-tool set is intentional: it gives the model a
						// final text-only turn without advertising a result tool that
						// this compatibility mode does not expose.
						result.ActiveTools = []string{}
						c.report(c.newEvent("step").withAgent(agentName).withTodoID(todoID).withMessage("step_budget_wrap_up: final Markdown response only"))
					} else {
						ctx = context.WithValue(ctx, workerStepBudgetTerminalOnlyKey{}, true)
						result.ActiveTools = []string{submitResultToolName}
						c.report(c.newEvent("step").withAgent(agentName).withTodoID(todoID).withMessage("step_budget_wrap_up: terminal handoff tools only"))
					}
				}
				return ctx, result, nil
			}
			return ctx, fantasy.PrepareStepResult{}, nil
		},
		OnStepStart: func(stepNumber int) error {
			reportFn(c.newEvent("step").withAgent(agentName).withTodoID(todoID).withStep(stepNumber).withMessage(fmt.Sprintf("step %d", stepNumber)))
			c.SetCurrentStep(stepNumber)
			return nil
		},
		OnToolCall: func(tc fantasy.ToolCallContent) error {
			if err := outputFailure.failure(); err != nil {
				return err
			}
			if err := submitResultLoopFailure(); err != nil {
				return err
			}
			timing.beginTool()
			// Authorization is enforced in policyGatedTool.Run, not here. An
			// error returned from this callback aborts the whole model round, so
			// deciding policy here made every denial destroy the attempt — and
			// it did so before the call below could record the attempt as
			// evidence. See internal/team/tool_policy_gate.go.
			if transcript, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript); transcript != nil {
				if err := transcript.RecordToolCall(tc.ToolCallID, tc.ToolName, tc.Input); err != nil {
					return err
				}
			}
			// Status streams and TUI logs are diagnostic projections, not an
			// authorization boundary. Redact before reporting while retaining the
			// raw input only in the in-memory execution path and the audit logger,
			// whose persistence boundary applies its own redactor.
			argsPreview := utils.RedactSecrets(tc.Input)
			if len(argsPreview) > 10000 {
				r := []rune(argsPreview)
				if len(r) > 10000 {
					argsPreview = string(r[:10000]) + "..."
				}
			}
			reportFn(c.newEvent("tool_call").withAgent(agentName).withTodoID(todoID).withTool(tc.ToolName, argsPreview))
			llmLogStreamEvent(logWrite, "tool_call", formatToolCallContent(tc))
			if c.auditLogger != nil {
				c.auditLogger.LogToolCall(agentName, tc.ToolName, tc.Input, tc.ToolCallID)
			}
			if collectorID, _ := ctx.Value(resultCollectionInvocationKey{}).(string); collectorID != "" {
				tools.ReportToolExecutionDisposition(ctx, tools.ToolExecutionDisposition{Kind: "policy_denied", ReasonCode: "collector_tool_call", ToolName: tc.ToolName, ToolCallID: tc.ToolCallID, Executed: false})
				return errCollectionToolCall
			}
			if err := c.stopDeprecatedResultReport(ctx, tc); err != nil {
				return err
			}

			if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
				phase := c.phaseWorkflow.State()
				eventType := "tool_observation_started"
				if phase == PhaseExecute {
					eventType = "action_started"
				}
				_ = c.emitEvent(eventType, agentName, todoID, LifecycleEventPayload{
					Phase:    string(phase),
					Agent:    agentName,
					ActionID: tc.ToolCallID,
					ToolName: tc.ToolName,
				})
			}
			c.SetCurrentStage("tool")
			c.SetCurrentTool(tc.ToolName)
			c.taskTracker.TodoList().SetLastOperation(todoID, tc.ToolName)
			// Record the actual tool call input (redacted, bounded) for
			// retry context (§6.1). Stored in per-attempt evidence via
			// context to avoid cross-task leakage in concurrent dispatch.
			if ev, _ := ctx.Value(toolCallEvidenceKey{}).(*toolCallEvidence); ev != nil {
				ev.toolName = tc.ToolName
				ev.toolInput = utils.TruncateRunes(utils.RedactSecrets(tc.Input), 500)
			}

			// 🔁 Deadloop / thrashing detection!
			loopDetectMu.Lock()
			key := toolCallKey{tc.ToolName, tc.ToolCallID}
			pendingTools[key] = append(pendingTools[key], pendingToolCall{input: tc.Input, started: time.Now().UTC()})
			if readHandoffPrepared.Load() && tc.ToolName != submitResultToolName {
				loopDetectMu.Unlock()
				return nil
			}
			inputFingerprint := toolCallInputFingerprint(tc.Input)
			if lastToolCall != nil && lastToolCall.toolName == tc.ToolName && lastToolCall.inputFingerprint == inputFingerprint {
				if consecutiveErrCount >= maxRepeatedFailedToolCalls {
					loop := newToolLoopError(agentName, tc.ToolName, consecutiveErrCount)
					loop.evidence = lastToolCall.evidence(tc, "repeated_failure", consecutiveErrCount, maxRepeatedFailedToolCalls)
					loopDetectMu.Unlock()
					return loop
				}
				if lastToolCall.consecutiveSuccesses >= maxRepeatedSuccessfulToolCalls {
					loop := newSuccessfulToolLoopError(agentName, tc.ToolName, lastToolCall.consecutiveSuccesses)
					loop.evidence = lastToolCall.evidence(tc, "repeated_success", lastToolCall.consecutiveSuccesses, maxRepeatedSuccessfulToolCalls)
					loopDetectMu.Unlock()
					return loop
				}
			} else {
				lastToolCall = &lastToolCallEntry{
					toolName:         tc.ToolName,
					inputFingerprint: inputFingerprint,
				}
				consecutiveErrCount = 0
			}
			loopDetectMu.Unlock()

			// Record tool call for skill pattern detection
			if c.autoSkillsEnabled && c.skillDetector != nil {
				taskDesc := ""
				if s := c.current.Load(); s != nil {
					taskDesc = s.Task
				}
				if taskDesc == "" {
					taskDesc = "coordinator task"
				}
				c.recordSkillPatternToolCall(agentName, tc.ToolName, tc.Input, taskDesc)
			}

			// load_skill records usage only after its handler successfully
			// returns full instructions; counting it here would mark a denied or
			// malformed request as a completed load and double-count success.
			if skillName := c.extractSkillFromToolCall(tc.ToolName, tc.Input); skillName != "" && tc.ToolName != "load_skill" {
				c.recordSkillUsage(skillName, agentName)
			}
			return nil
		},
		OnToolResult: func(tr fantasy.ToolResultContent) (callbackErr error) {
			receiptCtx := ctx
			loopDetectMu.Lock()
			key := toolCallKey{tr.ToolName, tr.ToolCallID}
			var pending pendingToolCall
			queue := pendingTools[key]
			tracked := len(queue) > 0
			if tracked {
				pending = queue[0]
				if len(queue) == 1 {
					delete(pendingTools, key)
				} else {
					pendingTools[key] = queue[1:]
				}
			}
			if tr.ToolName == submitResultToolName && !tr.ProviderExecuted {
				submissionResults[tr.ToolCallID]++
				receiptCtx = context.WithValue(ctx, submissionReceiptOrdinalKey{}, submissionResults[tr.ToolCallID])
			}
			loopDetectMu.Unlock()
			callInput, callStarted := pending.input, pending.started
			defer func() {
				if isSubmitResultProtocolLoop(callbackErr) {
					loopDetectMu.Lock()
					if terminalSubmitResultErr == nil {
						terminalSubmitResultErr = callbackErr
					}
					loopDetectMu.Unlock()
				}
			}()
			timing.endTool()
			resultPreview := ""
			if tr.Result != nil {
				resultPreview, _ = toolResultOutputText(tr.Result)
			}
			resolvedModel, _ := ctx.Value(modelKey{}).(string)
			reportFn(c.newEvent("tool_result").withAgent(agentName).withTodoID(todoID).withToolResult(tr.ToolName, resultPreview).withModel(resolvedModel))
			llmLogStreamEvent(logWrite, "tool_result", formatToolResultContent(tr))
			_, isErrResult := fantasy.AsToolResultOutputType[fantasy.ToolResultOutputContentError](tr.Result)
			var repeatedProtocolErr error
			submissionFailure := submissionFailureMetadata(tr.ClientMetadata)
			if submitAfterReads && tr.ToolName == submitResultToolName && !readHandoffPrepared.Load() {
				submissionFailure = submissionNeedsArtifactRead
			}
			if transcript, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript); transcript != nil {
				if err := transcript.recordToolResult(tr.ToolCallID, tr.ToolName, resultPreview, isErrResult, submissionFailure); err != nil {
					return err
				}
			}
			if c.auditLogger != nil {
				c.auditLogger.LogToolResult(agentName, tr.ToolName, resultPreview, isErrResult, tr.ToolCallID)
			}
			// Record the tool result for retry context (§6.1), redacted
			// and stored in per-attempt evidence via context.
			if ev, _ := ctx.Value(toolCallEvidenceKey{}).(*toolCallEvidence); ev != nil {
				ev.resultText = utils.TruncateRunes(utils.RedactSecrets(resultPreview), 500)
				ev.resultErr = isErrResult
			}
			// 🔁 Track error count for the exact call (tool + input) the
			// detector is watching; results of other in-flight calls of the
			// same tool must not inflate the counter.
			loopDetectMu.Lock()
			if tracked && lastToolCall != nil && lastToolCall.toolName == tr.ToolName && lastToolCall.inputFingerprint == toolCallInputFingerprint(callInput) {
				if isErrResult {
					if lastToolCall.consecutiveSuccesses > 0 {
						lastToolCall.results = lastToolCall.results[:0]
					}
					consecutiveErrCount++
					lastToolCall.consecutiveSuccesses = 0
				} else {
					if consecutiveErrCount > 0 {
						lastToolCall.results = lastToolCall.results[:0]
					}
					consecutiveErrCount = 0
					lastToolCall.consecutiveSuccesses++
				}
				lastToolCall.recordResult(toolLoopResult(ctx, tr.ToolCallID, tr.ToolName))
			}
			if tr.ToolName == submitResultToolName && tracked && submissionFailure != ignoredSiblingSubmission && submissionFailure != submissionNeedsArtifactRead {
				if ev, _ := ctx.Value(toolCallEvidenceKey{}).(*toolCallEvidence); ev != nil {
					if isErrResult {
						ev.rejectedSubmitInput, ev.rejectedSubmitError = callInput, resultPreview
					} else {
						ev.rejectedSubmitInput, ev.rejectedSubmitError = "", ""
					}
				}
			}
			if isErrResult && submissionFailure != ignoredSiblingSubmission && submissionFailure != submissionNeedsArtifactRead {
				if fingerprint, deterministic := submitResultFailureFingerprint(tr.ToolName, resultPreview); deterministic {
					if loop := recordProtocolLoopRejection(submitResultFailures, fingerprint, agentName, tr.ToolCallID); loop != nil {
						repeatedProtocolErr = loop
					}
				}
			}
			loopDetectMu.Unlock()
			classifiedSubmissionFailure := tr.ToolName == submitResultToolName && submissionFailure != ""
			if isErrResult && !classifiedSubmissionFailure && repeatedProtocolErr == nil && todoID != CoordTodoID {
				recovery, recoveryErr := c.prepareToolFailureRecovery(ctx, agentName, tr.ToolCallID, tr.ToolName, callInput)
				if recoveryErr != nil {
					return fmt.Errorf("prepare tool-failure recovery context: %w", recoveryErr)
				}
				if recovery != "" {
					recoveryMu.Lock()
					pendingRecovery = recovery
					recoveryMu.Unlock()
				}
			}
			attempt, _ := ctx.Value(executionAttemptKey{}).(int)
			if receiptErr := c.recordActualToolReceipt(receiptCtx, todoID, attempt, tr.ToolCallID, tr.ToolName, callInput, resultPreview, isErrResult, callStarted); receiptErr != nil {
				return fmt.Errorf("record tool execution receipt: %w", receiptErr)
			}
			if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
				phase := c.phaseWorkflow.State()
				eventType := "tool_observation_completed"
				status := "success"
				if isErrResult {
					eventType = "tool_observation_failed"
					status = "failure"
				}
				if phase == PhaseExecute {
					if isErrResult {
						eventType = "action_failed"
					} else {
						eventType = "action_completed"
					}
				}
				_ = c.emitEvent(eventType, agentName, todoID, LifecycleEventPayload{
					Phase:        string(phase),
					Agent:        agentName,
					ActionID:     tr.ToolCallID,
					ToolName:     tr.ToolName,
					ActionStatus: status,
					Artifacts: []ArtifactRef{
						{ID: tr.ToolCallID, Kind: "transcript"},
					},
				})
			}
			if repeatedProtocolErr != nil {
				return repeatedProtocolErr
			}
			// Fantasy discards this callback's return value for locally executed
			// tools, so the coordinator's boundary remains the policy gate
			// (coordinatorToolFailureResult), which permits bounded correction.
			// Unlike the submit_result loop above, these errors must not bypass
			// that recovery boundary. This check affects agents honoring callbacks.
			if todoID == CoordTodoID && isErrResult {
				trimmedResult := strings.TrimSpace(resultPreview)
				if strings.Contains(trimmedResult, coordinatorPolicyRepairExhaustedPrefix) {
					return fmt.Errorf("%w: %s", errCoordinatorPolicyRepairExhausted, trimmedResult)
				}
				if c.coordinatorPolicyRepairPending.Load() ||
					isCoordinatorPolicyRepairResult(trimmedResult) ||
					strings.HasPrefix(trimmedResult, "Tool argument schema violation:") ||
					c.isInitialToolCorrectionResult(tr.ToolName, trimmedResult) ||
					isReadOnlyToolCall(tr.ToolName, callInput) {
					// Allow protocol repair prompt to reach the model; it is
					// explicitly formulated as an error result block so the LLM
					// knows it must retry. Initial-tool correction is likewise a
					// bounded, runtime-issued protocol response; arbitrary
					// coordinator tool errors remain terminal.
				} else {
					return fmt.Errorf("%w: tool %q failed: %s", errCoordinatorToolFailure, tr.ToolName, trimmedResult)
				}
			}

			// No checkpoint here. A tool result does not change task state:
			// every TodoList mutation already checkpoints through onChange, and
			// the step receipt recorded above lives in the in-memory receipt
			// registry, which checkpoints do not persist. Checkpointing each
			// result rewrote the session checkpoint and the session tree hundreds of times
			// per run.
			return nil
		},
		OnTextDelta: func(id, text string) error {
			if err := textRepetitionDetector.Process(text); err != nil {
				reportFn(c.newEvent("error").withAgent(agentName).withTodoID(todoID).withMessage(err.Error()))
				return err
			}
			tp.Process(text, func(txt string) {
				reportFn(c.newEvent("text").withAgent(agentName).withTodoID(todoID).withMessage(txt))
				logWrite(txt)
			}, func(rsn string) {
				reportFn(c.newEvent("reasoning").withAgent(agentName).withTodoID(todoID).withMessage(rsn))
				logWrite(rsn)
			})
			return nil
		},
		OnReasoningDelta: func(id, text string) error {
			if err := reasoningRepetitionDetector.Process(text); err != nil {
				reportFn(c.newEvent("error").withAgent(agentName).withTodoID(todoID).withMessage(err.Error()))
				return err
			}
			reportFn(c.newEvent("reasoning").withAgent(agentName).withTodoID(todoID).withMessage(text))
			logWrite(text)
			return nil
		},
		OnStreamFinish: func(usage fantasy.Usage, finishReason fantasy.FinishReason, providerMetadata fantasy.ProviderMetadata) error {
			tp.Flush(func(txt string) {
				reportFn(c.newEvent("text").withAgent(agentName).withTodoID(todoID).withMessage(txt))
				logWrite(txt)
			}, func(rsn string) {
				reportFn(c.newEvent("reasoning").withAgent(agentName).withTodoID(todoID).withMessage(rsn))
				logWrite(rsn)
			})
			llmLogMu.Lock()
			reqBytes := lastReqBytes
			llmLogMu.Unlock()
			llmLogStreamFinish(logWrite, finishReason, usage, reqBytes)
			totalTokens := normalizeUsageTokens(usage)
			tokenStateMu.Lock()
			admission := activeTokenStep
			if totalTokens <= 0 && admission != nil {
				totalTokens = admission.requestTokens
			}
			tokenStateMu.Unlock()
			if admission == nil {
				requestTokens := int64((reqBytes + 3) / 4)
				if requestTokens <= 0 {
					requestTokens = 1
				}
				admission = newTokenStepSettlement(requestTokens)
				if totalTokens <= 0 {
					totalTokens = admission.requestTokens
				}
				tokenStateMu.Lock()
				activeTokenStep = admission
				tokenStateMu.Unlock()
			}
			observedStreamUsageMu.Lock()
			if totalTokens > observedStreamUsage {
				observedStreamUsage = totalTokens
			}
			newDirectUsage := llmUsageNeedsDirectNoProgressAccounting(ctx) && !directStreamUsageRecorded
			if newDirectUsage {
				directStreamUsageRecorded = true
			}
			observedStreamUsageMu.Unlock()
			settled := admission.settleFallback(c, totalTokens)
			if settled && newDirectUsage {
				c.recordNoProgressTokens(totalTokens)
			}
			if settled && attemptTokens != nil {
				// Only generated output is charged here. Input tokens are the
				// resent conversation, which reserveContext already accounted
				// for as growth; charging them again is what turned this guard
				// into a step ceiling.
				if err := attemptTokens.chargeOutput(usage.OutputTokens); err != nil {
					return err
				}
			}

			if c.hooks != nil && c.hooks.HasHooks("after_llm_step") {
				resolvedModel, _ := ctx.Value(modelKey{}).(string)
				hookCtx := hooks.MakeContext(teamName, agentName, todoID, "", resolvedModel, "")
				hookPayload := hooks.HookPayload{
					HookPoint: "after_llm_step",
					Context:   hookCtx,
					Model:     resolvedModel,
					Usage: hooks.UsageSummary{
						PromptTokens:     int(usage.InputTokens),
						CompletionTokens: int(usage.OutputTokens),
						TotalTokens:      int(usage.TotalTokens),
					},
				}
				c.hooks.Dispatch(ctx, "after_llm_step", hookPayload)
			}

			return nil
		},
	}

	if c.hooks != nil && c.hooks.HasHooks("before_llm_step") {
		resolvedModel, _ := ctx.Value(modelKey{}).(string)
		hookCtx := hooks.MakeContext(teamName, agentName, todoID, "", resolvedModel, "")
		hookPayload := hooks.HookPayload{
			HookPoint: "before_llm_step",
			Context:   hookCtx,
			Model:     resolvedModel,
		}
		resp := c.hooks.Dispatch(ctx, "before_llm_step", hookPayload)
		if resp.Result == hooks.HookSkip {
			return "", nil, nil
		}
		if resp.Result == hooks.HookError {
			return "", nil, fmt.Errorf("hook error: %s", resp.ErrorMessage)
		}
	}

	c.updateSnapshot(func(s *currentSnapshot) { s.Agent = agentName })
	c.SetCurrentStage("model")
	if resolvedModel, ok := ctx.Value(modelKey{}).(string); ok && resolvedModel != "" {
		c.SetCurrentModel(resolvedModel)
	}

	stepFallbackTokens := func(admission *tokenStepAdmission, step fantasy.StepResult) int64 {
		if step.Usage.TotalTokens > 0 {
			return step.Usage.TotalTokens
		}
		if total := step.Usage.InputTokens + step.Usage.OutputTokens; total > 0 {
			return total
		}
		return admission.requestTokens
	}
	reconcileTokenStream := func(start int, streamResult *fantasy.AgentResult) (int64, error) {
		tokenStateMu.Lock()
		if start > len(tokenSteps) {
			start = len(tokenSteps)
		}
		admissions := append([]*tokenStepAdmission(nil), tokenSteps[start:]...)
		tokenStateMu.Unlock()

		var accounted int64
		if streamResult != nil {
			if len(streamResult.Steps) > 0 {
				for index, step := range streamResult.Steps {
					var admission *tokenStepAdmission
					if index < len(admissions) {
						admission = admissions[index]
					} else {
						requestTokens := estimateStepRequestTokens(step.Messages, "")
						// The result is already an observation from a provider call, so
						// settle it without a new reservation. Any admission was made
						// before the call by PrepareStep and is released by commit.
						admission = newTokenStepSettlement(requestTokens)
					}
					total := stepFallbackTokens(admission, step)
					if admission.settleFallback(c, total) {
						accounted += total
					}
				}
			} else {
				var admission *tokenStepAdmission
				for _, candidate := range admissions {
					if candidate.awaitingFallback() {
						admission = candidate
						break
					}
				}
				if admission == nil && len(admissions) == 0 {
					// Some custom agents return only the final response and do not
					// emit Steps or invoke OnStreamFinish. This result is already an
					// observation from a provider call, so charge it through a
					// synthetic settlement without attempting a new admission.
					admission = newTokenStepSettlement(1)
				}
				if admission != nil {
					total := normalizeUsageTokens(streamResult.TotalUsage)
					if total <= 0 {
						total = normalizeUsageTokens(streamResult.Response.Usage)
					}
					if total <= 0 {
						total = admission.requestTokens
					}
					if admission.settleFallback(c, total) {
						accounted += total
					}
				}
			}
		}
		// A provider may fail or cancel after PrepareStep and before emitting a
		// finish part. Releasing every still-open admission here also retires the
		// failed stream before an independent context-overflow retry reserves its
		// own capacity.
		for _, admission := range admissions {
			accounted += admission.reconcile(c)
		}
		return accounted, outputFailure.failure()
	}
	var receiptResponseUsage int64
	recordResponseOnlyReceiptUsage := func(delta int64) {
		if delta <= 0 || todoID == "" || llmUsageNeedsDirectNoProgressAccounting(ctx) {
			return
		}
		attempt, _ := ctx.Value(executionAttemptKey{}).(int)
		if attempt < 1 {
			// Direct-agent invocations have a real execution receipt but do not
			// need the task-run attempt context for tool authorization.
			attempt = 1
		}
		receiptResponseUsage += delta
		// Keep this on the same cumulative receipt projection as the later
		// execution event. recordReliabilityUsage's per-attempt maximum makes
		// the response-only reconciliation idempotent if that event is emitted.
		c.recordReliabilityUsage(todoID, attempt, int(receiptResponseUsage))
	}
	runStream := func(call fantasy.AgentStreamCall) (*fantasy.AgentResult, error) {
		if err := validateHistoricalResultOutbound(ctx, call.Prompt, call.Messages); err != nil {
			return nil, err
		}
		tokenStateMu.Lock()
		start := len(tokenSteps)
		activeTokenStep = nil
		tokenStateMu.Unlock()
		observedStreamUsageMu.Lock()
		observedStreamUsage = 0
		directStreamUsageRecorded = false
		observedStreamUsageMu.Unlock()
		callCtx, dispatchErr := markDependencyViewModelCall(ctx)
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		streamResult, streamErr := ag.Stream(callCtx, call)
		if boundaryErr := coordinatorFailure.failure(); boundaryErr != nil {
			streamErr = boundaryErr
		}
		if callbackErr := submitResultLoopFailure(); callbackErr != nil {
			streamErr = callbackErr
		}
		if mediaErr := toolMediaFailure.failure(); mediaErr != nil {
			streamErr = mediaErr
		}
		accounted, reconcileErr := reconcileTokenStream(start, streamResult)
		if llmUsageNeedsDirectNoProgressAccounting(ctx) {
			if accounted > 0 {
				c.recordNoProgressTokens(accounted)
			}
		} else if streamResult == nil || len(streamResult.Steps) == 0 {
			observedStreamUsageMu.Lock()
			observed := observedStreamUsage
			observedStreamUsageMu.Unlock()
			if observed <= 0 {
				observed = accounted
			}
			if observed <= 0 && streamResult != nil {
				observed = normalizeUsageTokens(streamResult.TotalUsage)
				if observed <= 0 {
					observed = normalizeUsageTokens(streamResult.Response.Usage)
				}
			}
			recordResponseOnlyReceiptUsage(observed)
		}
		if streamErr == nil {
			streamErr = reconcileErr
		}
		return streamResult, streamErr
	}

	result, err := runStream(streamCall)
	if IsContextOverflowError(err) {
		modelID, _ := ctx.Value(modelKey{}).(string)
		if observedWindow, ok := ParseObservedContextWindow(err); ok {
			if observeErr := c.observeContextOverflow(ctx, modelID, observedWindow); observeErr != nil {
				reportFn(c.newEvent("step").withAgent(agentName).withModel(modelID).withTodoID(todoID).withMessage(fmt.Sprintf("provider context overflow observation failed: %v", observeErr)))
			}
			if preflight := coordinatorRequestPreflightFromContext(ctx); preflight != nil {
				preflight.observeWindow(observedWindow)
			}
			reportFn(c.newEvent("text").withAgent(agentName).withTodoID(todoID).withMessage(fmt.Sprintf("provider reported effective context window %d; future coordinator requests will use it for admission", observedWindow)))
		}
	}
	// A context overflow after Stream starts is terminal for this invocation.
	// The stream may already have emitted and executed a tool call, so replaying
	// the whole stream would duplicate an external side effect. Admission above
	// is the only repair boundary; provider feedback is recorded by the caller's
	// normal failure path and is never used to replay this stream.
	// Fantasy ends the turn when the last step calls no tools. A worker that
	// still owes a tool submission, or a read-only worker whose report was
	// cut off or empty, gets one bounded continuation on the same transcript.
	// A planning worker that already submitted its plan must stop for review.
	requiresResult, _ := ctx.Value(taskRequiresResultKey{}).(bool)
	runtimeResult, _ := ctx.Value(workerRuntimeResultKey{}).(bool)
	if err == nil && ctx.Err() == nil && result != nil && todoID != "" && requiresResult && c.GetTaskResult(todoID) == nil && !c.planSubmittedFor(todoID) && !submitAfterReads && stalledWithoutToolCall(result.Steps) {
		continuationPrompt := stallContinuationPrompt(result.Steps)
		stallReason := "model stopped without a tool call or submit_result"
		if stalledAtOutputLimit(result.Steps) {
			stallReason = "model output reached the token limit before a tool call or submit_result"
		}
		missingReport := false
		if runtimeResult {
			item := c.todoItemByID(todoID)
			missingReport = item != nil && item.SideEffect == SideEffectNone && terminalReportMissing(result.Steps)
			continuationPrompt = "Deliver a concise final report now in the task's requested format. Use the evidence already in this conversation. Keep reasoning brief and write the answer directly. No tools are available. State any material gaps without inventing findings."
			stallReason = "read-only worker returned without a complete report"
		}
		// A worker that already exhausted its step budget is handled by the
		// existing wrap-up/finalization path (PrepareStep's stepBudgetCheckpoint
		// above); nudging here would just add steps beyond the budget it was
		// given instead of letting that mechanism run its course.
		stepBudget, hasStepBudget := ctx.Value(workerStepBudgetKey{}).(int)
		budgetExhausted := hasStepBudget && stepBudget > 0 && len(result.Steps) >= stepBudget
		if !budgetExhausted && (!runtimeResult || missingReport) {
			reportFn(c.newEvent("text").withAgent(agentName).withTodoID(todoID).withMessage(stallReason + "; requesting one continuation within the same attempt"))
			continuationMessages := append([]fantasy.Message(nil), history...)
			if strings.TrimSpace(admissionPrompt) != "" {
				continuationMessages = append(continuationMessages, fantasy.NewUserMessage(admissionPrompt))
			}
			for _, step := range result.Steps {
				continuationMessages = append(continuationMessages, step.Messages...)
			}
			continuationMessages = append(continuationMessages, fantasy.NewUserMessage(continuationPrompt))
			nudgeCall := streamCall
			nudgeCall.Prompt = ""
			nudgeCall.Messages = continuationMessages
			// A report continuation writes text only, so one step is enough.
			continuationSteps := 2
			if missingReport {
				continuationSteps = 1
			}
			nudgeCall.StopWhen = append(append([]fantasy.StopCondition(nil), streamCall.StopWhen...), fantasy.StepCountIs(continuationSteps))
			if missingReport {
				nudgeCall.ToolChoice = new(fantasy.ToolChoiceNone)
				nudgeCall.PrepareStep = func(ctx context.Context, opts fantasy.PrepareStepFunctionOptions) (context.Context, fantasy.PrepareStepResult, error) {
					ctx, prepared, err := streamCall.PrepareStep(ctx, opts)
					prepared.ToolChoice = nudgeCall.ToolChoice
					prepared.DisableAllTools = true
					prepared.Tools = []fantasy.AgentTool{}
					return ctx, prepared, err
				}
				nudgeCall.RepairToolCall = nil
				nudgeCall.OnToolCall = func(fantasy.ToolCallContent) error {
					return errors.New("tool calls are disabled during report continuation")
				}
			}
			nudgeResult, nudgeErr := runStream(nudgeCall)
			if nudgeResult != nil && (missingReport || len(nudgeResult.Steps) > 0) {
				result.Steps = append(result.Steps, nudgeResult.Steps...)
				if strings.TrimSpace(nudgeResult.Response.Content.Text()) != "" ||
					(len(nudgeResult.Steps) > 0 && !stalledWithoutToolCall(nudgeResult.Steps)) {
					result.Response = nudgeResult.Response
				}
			}
			if nudgeErr != nil {
				err = nudgeErr
			}
		}
	}
	// A same-turn continuation may also have ended with an ignored protocol
	// loop error. Never turn its rejected terminal result into a successful return.
	if callbackErr := submitResultLoopFailure(); callbackErr != nil {
		err = callbackErr
	}
	// Fantasy may surface the transport error from the proxy after the
	// invocation context has already been cancelled. The invocation cause is
	// authoritative; a connection reset is only a consequence of the hard
	// abort and must not become the provider failure classification.
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	modelID, _ := ctx.Value(modelKey{}).(string)
	err = annotateProviderModelFailure(err, modelID)
	c.SetCurrentStage("idle")
	if err != nil {
		// Preserve any partial output and steps even when the agent errored,
		// so the retry prompt can include evidence of what was attempted
		// (§6.1: retry prompt must include class, evidence, last command/exit).
		// Without this, a worker that did useful work before failing leaves
		// no evidence, and computeEvidenceComplete returns false, blocking retry.
		output := ""
		var steps []fantasy.StepResult
		if result != nil {
			output = result.Response.Content.Text()
			steps = result.Steps
		} else if handoff, ok := err.(*requiredReadHistoryHandoff); ok {
			// Fantasy discards prior steps when PrepareStep returns an error.
			steps = handoff.steps
		}
		return output, steps, err
	}
	return result.Response.Content.Text(), result.Steps, nil
}

// estimateStepRequestTokens derives a conservative request charge when a
// provider does not report usage. It counts all message content sent on this
// step (including prior tool output); fantasy normally puts the user prompt in
// those messages, but the fallback makes custom Agent implementations safe.
func estimateStepRequestTokens(messages []fantasy.Message, prompt string) int64 {
	chars := 0
	for _, message := range messages {
		chars += messageTextSize(message)
	}
	if chars == 0 {
		chars = len(prompt)
	}
	if chars <= 0 {
		return 1
	}
	return int64((chars + 3) / 4)
}

// toolUsageNotes builds a "Tool Notes" prompt section warning agents away
// from tool-usage mistakes real runs showed they repeat every task: prefixing
// bash commands with sudo/ssh (rejected by a guardrail, wasting a round-trip
// each time) and hand-rolled sleep+recheck polling loops (each poll is a full
// LLM round-trip; wait_for collapses the wait into one tool call).
// granted is the final model-visible capability set for this invocation.
func toolUsageNotes(granted map[string]bool) string {
	has := func(name string) bool {
		return granted[name]
	}
	var notes []string
	if has("bash") {
		var privileged []string
		if has("sudo") {
			privileged = append(privileged, "sudo")
		}
		if has("ssh") {
			privileged = append(privileged, "ssh")
		}
		if len(privileged) > 0 {
			notes = append(notes, fmt.Sprintf("- The bash tool REJECTS %s commands. Run privileged/remote commands through the dedicated %s tool(s) directly (no prefix needed there).",
				strings.Join(privileged, " and "), strings.Join(privileged, "/")))
		}
	}
	if has("wait_for") && (has("bash") || has("sudo")) {
		notes = append(notes, "- When waiting for a state change (VM boot, service ready, async job completion), call `wait_for` once instead of looping bash sleep + status checks — it polls internally and returns when the condition is met, with the last output on timeout.")
	}
	if len(notes) == 0 {
		return ""
	}
	return "\n\n## Tool Notes\n\n" + strings.Join(notes, "\n")
}

func (c *Coordinator) buildConcurrentTasksContext(excludeID string) string {
	items := c.taskTracker.TodoList().Items()
	var running []string
	for _, item := range items {
		if item.ID != excludeID && item.Status == TaskInProgress {
			running = append(running, fmt.Sprintf("- %s: %s", item.Agent, item.Desc))
		}
	}
	if len(running) == 0 {
		return ""
	}
	return "## Concurrent Tasks\n\nThe following agents are running in parallel with you. Avoid overlapping with their work:\n\n" + strings.Join(running, "\n")
}

func (c *Coordinator) verifyTaskDeliverableWithSpec(parentCtx context.Context, agentDef *agent.AgentDef, task TaskDef, steps []fantasy.StepResult) (*VerificationResult, error) {
	return c.verifyTaskDeliverableWithSpecAndResult(parentCtx, agentDef, task, steps, nil)
}

func (c *Coordinator) verifyTaskDeliverableWithSpecAndResult(parentCtx context.Context, agentDef *agent.AgentDef, task TaskDef, steps []fantasy.StepResult, taskResult *TaskResult) (verification *VerificationResult, returnErr error) {
	if err := ValidateVerificationAssumptionRefs(task.VerifySpec); err != nil {
		return nil, err
	}
	// A verification the task declared as checking specific assumptions is the
	// second assumption status source (spec §18.1): its own pass or fail
	// decides their status, independently of what the worker says about its own
	// work. Recorded on the way out so it covers every return path.
	if task.VerifySpec != nil && len(task.VerifySpec.AssumptionRefs) > 0 {
		defer func() {
			passed := returnErr == nil && verification != nil && verification.ExitCode == 0
			checks := AssumptionChecksFromVerification(task.VerifySpec, passed)
			todoID := disciplineTodoIDFrom(parentCtx, task)
			if _, err := c.ApplyAssumptionChecks(parentCtx, todoID, checks, AssumptionSourceVerification); err != nil {
				log.Printf("warning: recording verification assumption checks for task %s failed: %v", todoID, err)
				if returnErr == nil {
					returnErr = fmt.Errorf("recording verification assumption checks: %w", err)
				}
			}
		}()
	}
	return c.runTaskDeliverableVerification(parentCtx, agentDef, task, steps, taskResult)
}

func (c *Coordinator) runTaskDeliverableVerification(parentCtx context.Context, agentDef *agent.AgentDef, task TaskDef, steps []fantasy.StepResult, taskResult *TaskResult) (result *VerificationResult, resultErr error) {
	spec := task.VerifySpec
	if spec == nil && task.Verify != "" {
		spec = &agent.VerificationSpec{
			Mode:    task.VerifyMode,
			Command: task.Verify,
		}
	}
	if spec == nil {
		return nil, nil
	}
	// Mixed legacy/typed task definitions are valid during migration. Preserve
	// their legacy command and mode when the typed object omits either value,
	// rather than silently defaulting to a different assertion mode.
	normalizedSpec := NormalizeVerificationSpec(*spec, task.Verify, task.VerifyMode)
	shell := "sh"
	if agentDef != nil && agentDef.Shell != "" {
		shell = agentDef.Shell
	} else if c != nil && c.session != nil && c.session.Config.Shell != "" {
		shell = c.session.Config.Shell
	}
	workDir := c.verificationWorkDir()
	runDir := c.verificationWorkDirFor(parentCtx)
	if err := validateRunInputVerification(parentCtx, runDir, &normalizedSpec); err != nil {
		return nil, err
	}
	defer func() {
		if resultErr == nil {
			resultErr = bindRunInputVerification(parentCtx, runDir, result)
		}
	}()
	timeout := c.verifyTaskTimeout()
	verifyCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	if normalizedSpec.Type == VerifyWorksetComplete {
		verification, verifyErr := c.executeWorksetCompleteVerification(verifyCtx, normalizedSpec)
		if verification != nil {
			verification.Fingerprint = ComputeVerificationFingerprintFull(normalizedSpec, verification, workDir, "", c.verificationSecurityMode(shell))
		}
		return verification, verifyErr
	}
	if normalizedSpec.Type == VerifyTaskOutputAssert {
		verification, verifyErr := c.executeTaskOutputAssertVerification(verifyCtx, normalizedSpec)
		if verification != nil {
			verification.Fingerprint = ComputeVerificationFingerprintFull(normalizedSpec, verification, workDir, "", c.verificationSecurityMode(shell))
		}
		return verification, verifyErr
	}
	verification, verifyErr := ExecuteVerificationSpecWithStepsAndTaskResult(verifyCtx, shell, runDir, normalizedSpec, steps, taskResult)
	c.canonicalVerificationFingerprint(normalizedSpec, verification, runDir)
	return verification, verifyErr
}

// verifyTaskDeliverable runs the task's optional verify command and returns a
// non-nil error if the command exits non-zero (or cannot be run). This provides
// an objective, non-LLM check that the deliverable actually exists/works before
// a task is accepted as done. The command runs in the project directory using
// the team's (or agent's) configured shell, falling back to "sh".
func (c *Coordinator) verifyTaskDeliverable(parentCtx context.Context, agentDef *agent.AgentDef, command string) (*VerificationResult, error) {
	return c.verifyTaskDeliverableWithMode(parentCtx, agentDef, command, "success")
}

func (c *Coordinator) verifyTaskDeliverableWithMode(ctx context.Context, agentDef *agent.AgentDef, command, mode string) (*VerificationResult, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, nil
	}
	shell := "sh"
	if agentDef != nil && agentDef.Shell != "" {
		shell = agentDef.Shell
	} else if c != nil && c.session != nil && c.session.Config.Shell != "" {
		shell = c.session.Config.Shell
	}
	runDir := c.verificationWorkDirFor(ctx)
	spec := VerificationSpec{
		Type:    VerifyCommandExit,
		Mode:    mode,
		Command: command,
	}
	timeout := c.verifyTaskTimeout()
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	verification, err := ExecuteVerificationSpec(verifyCtx, shell, runDir, spec)
	c.canonicalVerificationFingerprint(spec, verification, runDir)
	return verification, err
}

func (c *Coordinator) verificationWorkDir() string {
	if c != nil && c.projectDir != "" {
		return c.projectDir
	}
	return "the hufu process working directory"
}

// containsNonASCII reports whether s contains any character outside the
// printable ASCII range (0x20-0x7E). Used to detect when the coordinator
// model accidentally filled the verify field with a natural-language sentence
// (e.g. Chinese text) instead of a runnable shell command.
func containsNonASCII(s string) bool {
	for _, r := range s {
		if r > 0x7E || (r < 0x20 && r != '\t' && r != '\n') {
			return true
		}
	}
	return false
}

func completionVerificationInstructions(command, workDir string) string {
	return fmt.Sprintf("\n\n## Completion Verification\n\nYour work is not accepted until this exact command succeeds. Create the deliverable at the exact path it checks, then run the command yourself before your final response.\n\n- Command: `%s`\n- Runs from: `%s`\n- If it fails, fix the deliverable instead of only describing the intended result.\n", strings.TrimSpace(command), workDir)
}

// toolNameSet indexes tool names for membership tests.
func toolNameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			set[name] = true
		}
	}
	return set
}

// sharedKnowledgeInstructions describes how to share findings with later agents,
// naming stm_write only when the worker actually holds that grant. Without the
// grant the worker gets the same guidance pointed at a tool it can use, instead
// of an instruction that aborts its attempt.
func (c *Coordinator) sharedKnowledgeInstructions(granted map[string]bool) string {
	if c == nil || c.session == nil {
		return ""
	}
	stmPath := STMPath(c.session.Workspace)
	b := &strings.Builder{}
	fmt.Fprintf(b, "\n- Key knowledge from previous agents is provided below. You do NOT need to read `%s` at the start. Only read it later if you need to check for *new* updates from concurrent agents.\n", stmPath)
	if c.contextRepo != nil {
		// Canonical mode: shared memory is captured from structured results.
		// Workers must never edit the projection file directly; a direct
		// stm.md write would be discarded on the next projection rebuild.
		b.WriteString("- Return important findings, decisions, questions, artifacts, and verification in your structured result. The runtime captures shared memory automatically.\n")
		if granted["stm_write"] {
			// Composed prompt MUST still mention the deprecated typed-compat
			// alias when the worker holds an explicit grant, otherwise the
			// worker gets a runtime-authorized tool with no contract guidance
			// (HF-MEM5-003). Keep this sentence strictly additive: the
			// structured-result instruction above is the canonical contract.
			b.WriteString("- `stm_write` is a deprecated typed compatibility tool; rely on the structured result above for shared memory.\n")
		}
		return b.String()
	}
	switch {
	case granted["stm_write"]:
		b.WriteString("- Return important findings, decisions, questions, artifacts, and verification in your structured result. The runtime captures shared memory automatically; `stm_write` is a deprecated typed compatibility tool.\n")
	case granted["write"] || granted["edit"]:
		fmt.Fprintf(b, "- When you discover something important (API shape, file location, decision, error), append it to `%s` immediately — do not wait until the end.\n", stmPath)
	default:
		b.WriteString("- Report anything important you discover (API shape, file location, decision, error) in your structured result.\n")
	}
	return b.String()
}

// resultProtocolInstructions states the local result contract the runner
// enforces for legacy callers and unit tests that do not have a backend
// registry. Runtime prompt assembly uses the Coordinator method below so it
// can resolve the admitted backend kind instead of guessing from its name.
// ExecuteTasks sets RequiresResult on every non-sidecar task, so a worker that
// finishes with prose alone fails the task — and that failure is
// indistinguishable from genuine non-completion. Stating the contract is the
// only thing that makes the enforcement fair.
func resultProtocolInstructions(task TaskDef, granted map[string]bool) string {
	return resultProtocolInstructionsForBackendKind(task, granted, execution.BackendKindLLM)
}

// resultProtocolInstructions resolves the immutable admitted backend through
// the execution registry. Named LLM providers such as openrouter still run
// Hufu's local submit_result protocol; only an agent-kind backend such as the
// Codex app-server consumes the external WorkerResultProposal protocol.
func (c *Coordinator) resultProtocolInstructions(todoID string, task TaskDef, granted map[string]bool) string {
	backendKind := execution.BackendKindLLM
	if c != nil && !task.ResolvedExecutionTarget.IsZero() {
		if backend, err := c.ExecutionRegistry().ResolveBackend(task.ResolvedExecutionTarget.Backend); err == nil {
			backendKind = backend.Kind()
		}
	}
	var compiled *CompiledResultContract
	if task.ResultContract != nil {
		compiled, _ = c.compiledResultContract(task.ResultContract)
	}
	if c != nil && task.Execution.RequiresResult && backendKind == execution.BackendKindLLM {
		if def, _, err := c.AgentPool().ResolveAgentName(task.Agent); err == nil {
			if mode, modeErr := c.resultTransportForTask(def, task); modeErr == nil && mode == agent.ResultTransportRuntime {
				return runtimeWorkerResultInstructions + resultContractPromptSection(task.ResultContract, compiled, false)
			}
		}
	}
	var submissionInfo fantasy.ToolInfo
	if task.Execution.RequiresResult && granted[submitResultToolName] && !taskUsesExternalResultProtocol(task, backendKind) {
		if c.todoItemByID(todoID) != nil {
			submissionInfo = localResultSubmissionInfo(c, todoID)
		} else {
			contract := taskResultSubmissionContractForTask(task)
			if task.ResultContract != nil {
				contract.bindStructuredResult(task.ResultContract, compiled, providerVisibleResultPayloadSchema(*task.ResultContract, compiled))
			}
			submissionInfo = modelFacingSubmitResultInfo(contract, compiled)
		}
	}
	instructions := resultProtocolInstructionsForSubmission(task, granted, backendKind, compiled, submissionInfo)
	if instructions == "" || task.ResultContract == nil {
		return instructions
	}
	return instructions + resultContractPromptSection(task.ResultContract, compiled, taskUsesExternalResultProtocol(task, backendKind))
}

func resultProtocolInstructionsForBackendKind(task TaskDef, granted map[string]bool, backendKind execution.BackendKind) string {
	return resultProtocolInstructionsForSubmission(task, granted, backendKind, nil, submitResultToolInfo(taskResultSubmissionContractForTask(task)))
}

func resultProtocolInstructionsForSubmission(task TaskDef, granted map[string]bool, backendKind execution.BackendKind, compiled *CompiledResultContract, info fantasy.ToolInfo) string {
	if !task.Execution.RequiresResult {
		return ""
	}
	if taskUsesExternalResultProtocol(task, backendKind) {
		return externalResultProtocolInstructionsWithContract(task, compiled)
	}
	if !granted["submit_result"] {
		return ""
	}
	b := &strings.Builder{}
	b.WriteString("\n\n## Result Protocol\n\n")
	if task.ContractID != "" && task.ContractHash != "" {
		fmt.Fprintf(b, "Effective contract: `%s` (revision %d, sha256 %s). This immutable runtime contract is authoritative over any conflicting prose.\n\n", task.ContractID, task.ContractRevision, task.ContractHash)
	}
	b.WriteString("This task is not complete until you call `submit_result`. A prose summary is NOT a result: if you end your turn without calling `submit_result`, the task is recorded as failed no matter how much work you finished.\n\n")
	b.WriteString("- Call `submit_result` exactly once, as the last thing you do.\n")
	if hasRuntimeCompletion(compiled) {
		b.WriteString("- Omit outer status and summary for completed work. Supply them only for an unsuccessful outcome, with the concrete reason.\n")
	} else {
		b.WriteString("- Set `status` truthfully: use `success` when the goal is fully met without a known target limitation; use `completed_with_gaps` when the assigned work is complete with a known limitation; otherwise use `partial`, `failed`, or `blocked`. A truthful `partial` is far more useful than an optimistic completion claim.\n")
	}
	if _, hasPayload := info.Parameters["structured_payload"]; hasPayload {
		b.WriteString("- Put domain data in `structured_payload` using its declared fields. Use the outer fields for the result envelope.\n")
	} else {
		b.WriteString("- Put the facts a later agent needs into `summary`, `details`, `findings`, and `decisions`. Use `details` for the complete textual plan, analysis, review, or handoff; do not create a report file merely to make that content available.\n")
		b.WriteString("- `open_questions` accepts strings, or structured objects with required string `question` and optional string `context` and `detail`; do not send arbitrary object shapes.\n")
		b.WriteString("- For `completed_with_gaps`, record the known limitation in findings, risks, or open questions as appropriate.\n")
	}
	contract := taskResultSubmissionContractForTask(task)
	if !hasRuntimeCompletion(compiled) {
		for _, rule := range contract.statusItemsGuidance() {
			fmt.Fprintf(b, "- %s\n", rule)
		}
	}
	fields := slices.Sorted(maps.Keys(info.Parameters))
	fmt.Fprintf(b, "- Legal top-level submit_result fields for this task: `%s`. The runtime rejects fields outside this list.\n", strings.Join(fields, "`, `"))
	if len(info.Required) > 0 {
		required := append([]string(nil), info.Required...)
		slices.Sort(required)
		fmt.Fprintf(b, "- Required submit_result fields for this task: `%s`.\n", strings.Join(required, "`, `"))
	}
	example := compactToolExampleJSON(info)
	if len(example) <= maxToolRepairExampleBytes && validateToolArguments(example, info) == nil {
		fmt.Fprintf(b, "- Schema-valid submit_result payload example: `%s`.\n", example)
	}
	if contract.InvariantVerification != "" {
		b.WriteString("- Use each exact invariant ID injected into this task as its `invariant_id` value.\n")
	}
	if _, acceptsFilesRead := info.Parameters["files_read"]; contract.FilesReadMinItems > 0 && acceptsFilesRead {
		fmt.Fprintf(b, "- A successful result must include `files_read` with at least %d object(s), each containing a non-empty `path`.\n", contract.FilesReadMinItems)
	}
	if _, acceptsEvidence := info.Parameters["evidence"]; !acceptsEvidence {
		b.WriteString("- `evidence` is not a legal field for this task at the top level. Use the field paths declared by the schema.\n")
	}
	if contract.InvariantVerification != "" {
		writeInvariantAssessmentProtocol(b, false)
	}
	b.WriteString("- Reserve your final model step for `submit_result`. Once you have enough evidence, stop writing prose or making new tool calls and submit the result; if you are running out of steps, submit what you have.\n")
	if len(task.Execution.ToolSequence) > 0 {
		b.WriteString("- This is a closed tool sequence. The runtime permits only this order: `")
		b.WriteString(strings.Join(task.Execution.ToolSequence, " → "))
		b.WriteString("`. Do not call a tool outside that sequence or after `submit_result`.\n")
		b.WriteString("- Each listed position is exactly one tool call. After a tool succeeds, advance to the next listed position; never repeat, revise, or repair that slot with another call. If the result makes it impossible to continue, stop immediately with one early `submit_result` using status `failed` or `blocked`; do not consume a later slot to repair it.\n")
		b.WriteString("- The task goal and constraints are descriptive requirements, not extra protocol slots. A phrase such as discover, confirm, inspect, or check does not authorize an additional tool call unless that tool appears at the current sequence position. If a required value is unavailable from the task context or an already captured result, submit an early truthful `blocked` result; never add a discovery/probe call.\n")
		b.WriteString("- The first assistant action after receiving this task MUST be the first listed tool call. Do not plan aloud, inspect files, read source, ask for help, or make any exploratory/preparatory tool call before it.\n")
		b.WriteString("- If the first listed tool cannot be called exactly as specified, call `submit_result` with status `failed` or `blocked`; never probe another tool or repair the sequence.\n")
		for index, codes := range task.Execution.ToolExpectedExitCodes {
			if len(codes) == 0 || index >= len(task.Execution.ToolSequence) {
				continue
			}
			fmt.Fprintf(b, "- At sequence position %d (`%s`), exit code(s) %s are expected observations, not failures. Preserve their output and continue to the next sequence slot.\n", index+1, task.Execution.ToolSequence[index], formatExpectedExitCodes(codes))
		}
	}
	return b.String()
}

// taskUsesExternalResultProtocol identifies attempts whose backend consumes a
// provider-owned structured response instead of invoking Hufu's local
// submit_result tool. The canonical execution target is the admission-time
// source of truth; a zero target is retained for legacy/local prompt tests and
// therefore keeps the Hufu-local protocol.
func taskUsesExternalResultProtocol(task TaskDef, backendKind execution.BackendKind) bool {
	return !task.ResolvedExecutionTarget.IsZero() && backendKind == execution.BackendKindAgent
}

// externalResultProtocolInstructions is the prompt contract for an external
// AgentExecutionBackend such as Codex. It deliberately does not mention the
// Hufu-local submit_result tool or its object-shaped files_read entries: the
// external provider returns a WorkerResultProposal through its own strict
// response schema, and Hufu canonicalizes that untrusted response afterward.
func externalResultProtocolInstructions(task TaskDef) string {
	return externalResultProtocolInstructionsWithContract(task, nil)
}

func externalResultProtocolInstructionsWithContract(task TaskDef, compiled *CompiledResultContract) string {
	b := &strings.Builder{}
	b.WriteString("\n\n## External Provider Result Protocol\n\n")
	b.WriteString("This task is not complete until the external provider returns one structured WorkerResultProposal matching its supplied strict schema. Do not call Hufu-local `submit_result`; the provider response is canonicalized by the runtime after the turn.\n\n")
	b.WriteString("- Follow the provider-supplied WorkerResultProposal schema exactly, including its required nullable fields and allowed status values. Do not add runtime-owned fields such as task IDs, run IDs, receipts, verification, or evidence.\n")
	if hasRuntimeCompletion(compiled) {
		b.WriteString("- For completed work set status and summary to null. For unsuccessful work supply the unsuccessful status and the concrete reason.\n")
	} else {
		b.WriteString("- Set `status` truthfully and put the useful review or handoff in `summary`, `details`, `findings`, `risks`, and `open_questions`.\n")
	}
	b.WriteString("- ")
	b.WriteString(codexResultEncodingInstruction)
	b.WriteString("\n")
	if taskResultSubmissionContractForTask(task).FilesReadMinItems > 0 {
		b.WriteString("- A successful response must include the required non-empty `files_read` string array; report observed paths or authorized opaque artifact IDs there.\n")
	}
	if task.InvariantVerification != "" {
		writeInvariantAssessmentProtocol(b, true)
	}
	b.WriteString("- Return the structured response as the final provider answer, without a prose wrapper or claims of Hufu receipt/verification authority.\n")
	return b.String()
}

func writeInvariantAssessmentProtocol(b *strings.Builder, strictNullableFields bool) {
	b.WriteString("- `invariant_assessments` must contain exactly one claim for every repository invariant included in this task context. Use only the supplied logical invariant IDs; use [] only when none were included.\n")
	fmt.Fprintf(b, "- Every invariant assessment requires `invariant_id`, `status`, and a concise `summary` of 1-%d runes (Unicode code points).\n", maxInvariantAssessmentSummaryRunes)
	if strictNullableFields {
		b.WriteString("- In the strict external schema, always include `finding_index` and `missing_evidence`: for `preserved`, set both to null; for `unknown`, set `finding_index` to null and provide non-empty `missing_evidence`; for `violated`, provide a non-negative `finding_index` and set `missing_evidence` to null. A violated finding must use the invariant's severity.\n")
		return
	}
	b.WriteString("- For `preserved`, omit `finding_index` and `missing_evidence`; for `unknown`, omit `finding_index` and provide non-empty `missing_evidence`; for `violated`, provide a non-negative `finding_index` and omit `missing_evidence`. A violated finding must use the invariant's severity.\n")
}

func formatExpectedExitCodes(codes []int) string {
	values := make([]string, len(codes))
	for index, code := range codes {
		values[index] = fmt.Sprintf("%d", code)
	}
	return strings.Join(values, ", ")
}

func (c *Coordinator) verifyTaskTimeout() time.Duration {
	if c == nil || c.session == nil {
		return 120 * time.Second
	}
	timeout := time.Duration(c.session.Config.VerifyTimeout) * time.Second
	if timeout <= 0 {
		return 120 * time.Second
	}
	return timeout
}

func (c *Coordinator) reflectOnFailure(ctx context.Context, agentName, goal, lastErr string) string {
	lastErr = redactRetryText(lastErr, 500)
	s := c.AgentPool().Sidecar()
	if s != nil {
		// Use a shorter timeout for reflection to avoid holding up retries
		reflectCtx, cancel := waitbudget.WithTimeout(ctx, llmtimeout.Sidecar(30*time.Second))
		defer cancel()

		prompt := buildFailureReflectionPrompt(agentName, goal, lastErr)
		if reflection, err := s.Execute(sidecar.WithPurpose(reflectCtx, "reflection"), prompt); err == nil && strings.TrimSpace(reflection) != "" {
			return reflectionHeader + reflection
		}
	}
	_ = c.recordAuxiliaryFallback(ctx, "reflection", "deterministic_fallback")
	// Fallback: deterministic, LLM-free hint derived from the error so retries
	// are never blind even when no sidecar is configured or it is unavailable.
	if hint := localFailureHint(lastErr); hint != "" {
		return reflectionHeader + hint
	}
	return ""
}

// redactRetryText is the final safety boundary before untrusted execution
// evidence is sent to a worker or reflection sidecar. Redact before bounding
// so a credential cannot be split by truncation and evade the matcher.
func redactRetryText(value string, maxRunes int) string {
	return utils.TruncateRunes(utils.RedactSecrets(value), maxRunes)
}

func retryPartialOutput(output, previousOutput string) string {
	if strings.TrimSpace(output) != "" {
		return redactRetryText(output, 300)
	}
	if strings.TrimSpace(previousOutput) != "" {
		return redactRetryText(previousOutput, 300)
	}
	return ""
}

func buildFailureReflectionPrompt(agentName, goal, lastErr string) string {
	return fmt.Sprintf("Agent %q failed to achieve goal: %q\nError: %s\n\nAnalyze the error and provide a concise hint (max 100 words) for the next attempt. Focus on what to change or avoid. If the error is a guard, permission, path-consent, or policy denial, the denial is final: tell the agent to report the task as blocked, and never suggest another command, tool, path, or method that reaches the denied outcome.",
		agentName, goal, redactRetryText(lastErr, 500))
}

var errWrongVerificationPolarity = errors.New("verification wrong polarity")

// isUnfixableVerifyFailure reports whether err comes from the structured "wrong
// polarity" verify-command detection in verifyTaskDeliverable (a
// grep/grep-c-based cleanup check that asserts a resource EXISTS instead of
// asserting it's GONE). The task.Verify command is fixed by the coordinator
// at task-assignment time — the worker executing the task has no way to
// edit its own verify field — so this failure is guaranteed to recur
// identically on every retry regardless of what the worker does.
func isUnfixableVerifyFailure(err error) bool {
	return errors.Is(err, errWrongVerificationPolarity)
}

// sameFailure reports whether two error messages represent the same underlying
// failure, ignoring volatile prefixes like "attempt N failed". It is used to
// detect an agent stuck repeating an identical failing action across retries.
func sameFailure(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		// Drop a leading "attempt N failed:" wrapper if present.
		if i := strings.Index(s, "failed:"); i >= 0 && strings.HasPrefix(s, "attempt ") {
			s = strings.TrimSpace(s[i+len("failed:"):])
		}
		return s
	}
	na, nb := norm(a), norm(b)
	return na != "" && na == nb
}

// localFailureHint classifies a failure message and returns an actionable hint
// without calling any model. It pattern-matches common error shapes (timeout,
// missing file/command, permission, verification, step exhaustion).
func localFailureHint(lastErr string) string {
	e := strings.ToLower(lastErr)
	switch {
	case strings.Contains(e, "returned empty output"):
		return "Your previous attempt ended without a final message. Commands that succeed with no stdout are still results — end with a short summary of what was run and what happened, quoting exit codes or '(no output)' where relevant."
	case strings.Contains(e, "unfinished progress update"):
		return "Your previous attempt ended mid-narration ('let me...', 'I'll...'). Finish the work first, then end with the final result, not a description of what you are about to do."
	case strings.Contains(e, "deliverable verification failed"):
		if strings.Contains(e, "non-ascii") || strings.Contains(e, "natural language") {
			return "The verify field in your task contained natural-language text (possibly Chinese) instead of a runnable shell command. Fix the verify field to be a shell command, e.g. 'test -f workspace/report.md' or 'virsh list --all | grep -c running'. Do NOT put human-readable descriptions in the verify field."
		}
		if strings.Contains(e, "wrong polarity") {
			return "The verify field used the wrong polarity for a cleanup/delete task. When a task DELETES a resource, success means the resource is GONE — use '!' negation so absence exits 0: e.g. '! ovs-vsctl show 2>&1 | grep -q br-verify' or '! virsh dominfo vm-name 2>&1 | grep -q running'. Without '!', grep-c returning 0 (not found) makes the shell exit 1 and falsely fails a successful cleanup."
		}
		return "Your previous attempt reported success but the verification check failed — the expected deliverable was missing or invalid. Actually produce the artifact (create/modify the file, make it pass the check) before calling finish; do not claim completion prematurely."

	case strings.Contains(e, "deadline exceeded") || strings.Contains(e, "timed out") || strings.Contains(e, "context deadline"):
		return "The previous attempt timed out. Work in smaller steps, avoid long-running or interactive commands, and prioritize the core of the goal first."
	case strings.Contains(e, "no such file") || strings.Contains(e, "not found") || strings.Contains(e, "enoent"):
		return "A file or command was not found last time. Verify the path exists with ls/glob before using it, and use absolute paths under the workspace."
	case strings.Contains(e, "permission denied") || strings.Contains(e, "not permitted") || strings.Contains(e, "guard rule") ||
		strings.Contains(e, "outside allowed paths") || strings.Contains(e, "policy denied"):
		return "The previous attempt was denied by a permission, guard, path, or policy rule. That denial is final for this task: do not try to reach the same outcome with another command, tool, path, or method. Do the parts of the task that do not need the denied action, and report the task as blocked with the denial message."
	case strings.Contains(e, "step budget exhausted"):
		// Truncation is not a wrong approach. The prior attempt's conversation
		// is carried into this one, so the correct instruction is to resume —
		// telling it to change approach makes it redo finished work.
		return "You ran out of steps last time; you were cut off, not wrong. Your earlier work is in the conversation above — continue from where you stopped rather than redoing it. Skip re-exploration, go straight to the remaining actions, and leave a step to call submit_result."
	case strings.Contains(e, "step") && (strings.Contains(e, "limit") || strings.Contains(e, "count") || strings.Contains(e, "max")):
		return "You ran out of steps last time. Be more direct: skip exploratory actions and go straight to the actions that satisfy the goal."
	case strings.Contains(e, "duplicate"):
		return "This work overlaps with an already-completed task. Reuse the existing result instead of redoing it, or address the part that is genuinely missing."
	default:
		return "The previous attempt failed with: " + utils.TruncateString(strings.TrimSpace(lastErr), 300) + ". Change your approach rather than repeating the same actions."
	}
}

// validateTaskModel enforces the team-level model-list against a task.
// With no model-list configured, the task's Model is cleared so the agent's
// own model selection wins. With one, only listed model IDs are accepted.
func (c *Coordinator) validateTaskModel(task *TaskDef) error {
	if len(c.modelList) == 0 {
		task.Model = ""
		return nil
	}
	if task.Model == "" {
		return nil
	}
	var validIDs []string
	for _, m := range c.modelList {
		if m.ID == task.Model {
			return nil
		}
		validIDs = append(validIDs, m.ID)
	}
	return fmt.Errorf("unknown model %q for agent %q (valid models: %v)", task.Model, task.Agent, validIDs)
}

func (c *Coordinator) createTaskAgentWithResultTool(ctx context.Context, def *agent.AgentDef, overrideModel string, task TaskDef, todoID string) (fantasy.Agent, []string, error) {
	ctx = withoutCoordinatorRequestPreflight(ctx)
	resolvedTask := task
	durableOccurrence := c.isDurableTaskOccurrence(todoID)
	if overrideModel != "" && !durableOccurrence {
		resolvedTask.Model = overrideModel
	}
	modelID, err := c.resolveTaskExecutionModel(def, resolvedTask, todoID)
	if err != nil {
		return nil, nil, err
	}
	resolvedTask.Model = modelID
	agentDef := def
	if overrideModel != "" && !durableOccurrence {
		overriddenDef := *def
		overriddenDef.Generation.Model = overrideModel
		agentDef = &overriddenDef
	}
	var gatedBackend GatedAgentBackend
	var target execution.ExecutionTarget
	if !resolvedTask.ResolvedExecutionTarget.IsZero() {
		gatedBackend, target, err = c.gatedAgentBackendForTarget(resolvedTask.ResolvedExecutionTarget)
	} else {
		gatedBackend, target, err = c.gatedAgentBackendForModel(modelID)
	}
	if err != nil {
		return nil, nil, err
	}
	ctx, invocation, err := c.resolveProviderBoundInvocationContext(ctx, modelID, agentDef)
	if err != nil {
		return nil, nil, err
	}

	agentDef = c.injectWorkerContext(ctx, agentDef)
	ctx = tools.SetSSHSessionManager(ctx, c.sshSessionMgr)
	if c.restrictedSSH != nil {
		attempt, _ := ctx.Value(executionAttemptKey{}).(int)
		if boundCtx, bindErr := c.bindRestrictedSSHContext(ctx, agentDef, todoID, attempt); bindErr != nil {
			return nil, nil, bindErr
		} else {
			ctx = boundCtx
		}
	}

	resolvedTools, err := c.ToolResolver().ResolveTaskTools(ctx, agentDef, WorkerToolResolutionRequest{
		Task: resolvedTask, TodoID: todoID, Mode: workerToolResolutionModeForTask(resolvedTask),
	})
	if err != nil {
		return nil, nil, err
	}
	provider, providerErr := gatedBackend.AgentProvider(ctx, target)
	if providerErr != nil {
		return nil, nil, fmt.Errorf("admit worker provider access: %w", providerErr)
	}
	ag, err := c.createGatedAgent(ctx, provider, agent.AgentConfig{
		Def:               agentDef,
		TeamConfig:        &c.session.Config,
		WorkDir:           c.projectDir,
		MaxSteps:          c.stepBudget(agentDef, agent.DefaultMaxSteps),
		InvocationModelID: modelID,
		AdmissionContext:  invocation.AdmissionContext,
	}, resolvedTools.Tools)
	if err != nil {
		return nil, nil, err
	}
	return ag, resolvedTools.Names, nil
}

// missingExecutionTools validates a closed sequence against the concrete
// worker tool set before the model is started. Without this preflight a
// coordinator can assign a bash/write sequence to a read-only helper; the
// worker then sees only submit_result, reports an environment block, and the
// real contract mistake is obscured as a task failure.
func missingExecutionTools(agentTools []fantasy.AgentTool, sequence []string) []string {
	if len(sequence) == 0 {
		return nil
	}
	available := make(map[string]bool, len(agentTools)+1)
	for _, tool := range agentTools {
		if tool != nil {
			available[strings.TrimSpace(tool.Info().Name)] = true
		}
	}
	// submit_result is appended by the caller after this check.
	available["submit_result"] = true
	seen := make(map[string]bool)
	var missing []string
	for _, name := range sequence {
		name = strings.TrimSpace(name)
		if name == "" || available[name] || seen[name] {
			continue
		}
		seen[name] = true
		missing = append(missing, name)
	}
	return missing
}

// computeEvidenceComplete determines whether the current attempt captured
// sufficient execution evidence for a meaningful retry (§6.1: retry prompt
// must include class, evidence, last command/exit). Evidence is considered
// complete when:
//   - if a transcript was required (verbatim/requires_result), the transcript
//     manifest was successfully created (transcriptRef != "");
//   - for all tasks (including non-transcript), the agent produced at least
//     some tool-call steps or output — a bare error with no steps and no
//     output leaves no evidence of what was attempted.
//
// When evidence is incomplete, DecideRecovery downgrades RetryWorker to
// ReplanRequired because the retry prompt cannot include the required
// evidence context.
func computeEvidenceComplete(task TaskDef, transcriptRef string, steps []fantasy.StepResult, output string) bool {
	// If a transcript was required but not captured, evidence is incomplete.
	if (taskUsesVerbatimTranscript(task) || task.Execution.RequiresResult) && transcriptRef == "" {
		return false
	}
	// When a transcript was captured, it contains the full conversation
	// history (tool calls, results, agent output) as evidence.
	if transcriptRef != "" {
		return true
	}
	// For non-transcript tasks, evidence is complete only when the agent
	// produced substantive evidence: non-empty output or steps with
	// actual message content (tool calls, tool results, or assistant
	// responses). An empty StepResult{} with no Messages does not
	// constitute evidence of what was attempted.
	if strings.TrimSpace(output) != "" {
		return true
	}
	for _, step := range steps {
		if len(step.Messages) > 0 {
			return true
		}
	}
	return false
}

// buildRetryContext constructs the structured retry context required by §6.1.
// The context includes:
//  1. Failure class (contract, environment, execution, verification, etc.)
//  2. Evidence reference (opaque transcript artifact ID) and summary (last output)
//  3. Previous command and exit/verification result — always rendered,
//     using "unavailable" when no command or exit code was recorded
//  4. Explicit mutable next-step fields (what the worker can change)
//
// This becomes a required typed compiler fragment so budgeting and the
// content-free manifest describe exactly what the retry worker receives.
func buildRetryContext(class TaskFailureClass, lastErr error, transcriptRef, verifyCmd string, verifyExit int, workerExitCode *int, lastToolCall, lastToolInput, lastToolResult string, lastToolResultErr bool, lastOutput string, task TaskDef) string {
	return buildRetryContextWithSubmittedResult(class, lastErr, transcriptRef, verifyCmd, verifyExit, workerExitCode, lastToolCall, lastToolInput, lastToolResult, lastToolResultErr, lastOutput, nil, task)
}

// buildRetryContextWithSubmittedResult extends the generic retry context with
// the prior typed handoff when the worker reported an honest non-terminal
// state. The evidence is bounded and redacted, and is only available to the
// next attempt of the same Todo; it is never historical cross-run context.
func buildRetryContextWithSubmittedResult(class TaskFailureClass, lastErr error, transcriptRef, verifyCmd string, verifyExit int, workerExitCode *int, lastToolCall, lastToolInput, lastToolResult string, lastToolResultErr bool, lastOutput string, submitted *TaskResult, task TaskDef) string {
	b := &strings.Builder{}
	b.WriteString("\n\n## Retry Context (§6.1)\n\n")
	if lastErr == nil {
		lastErr = errors.New("unknown failure")
	}
	transcriptRef = redactRetryText(transcriptRef, 500)
	verifyCmd = redactRetryText(verifyCmd, 500)
	lastToolCall = redactRetryText(lastToolCall, 120)
	lastToolInput = redactRetryText(lastToolInput, 200)
	lastToolResult = redactRetryText(lastToolResult, 300)
	lastOutput = redactRetryText(lastOutput, 300)
	lastFailure := redactRetryText(lastErr.Error(), 500)

	// 1. Failure class
	fmt.Fprintf(b, "**Failure class:** %s\n", class)

	// 2. Evidence reference — include the actual partial output that
	// authorized the retry, the transcript reference, and the error.
	b.WriteString("**Evidence:** ")
	if transcriptRef != "" {
		fmt.Fprintf(b, "transcript at %s; ", transcriptRef)
	}
	if strings.TrimSpace(lastOutput) != "" {
		fmt.Fprintf(b, "partial output: %s; ", lastOutput)
	}
	fmt.Fprintf(b, "error: %s\n", lastFailure)
	appendSubmittedResultRetryEvidence(b, submitted)

	// 3. Previous command and exit/verification result — always rendered
	// with the actual command/input when available (§6.1).
	b.WriteString("**Previous command/exit:** ")
	if verifyCmd != "" {
		fmt.Fprintf(b, "verify `%s` (exit: %d)", verifyCmd, verifyExit)
	} else if lastToolCall != "" && lastToolInput != "" {
		exitStr := "unavailable"
		if lastToolResultErr {
			exitStr = "error"
		} else if lastToolResult != "" {
			exitStr = "ok"
		}
		if workerExitCode != nil {
			exitStr = fmt.Sprintf("%d", *workerExitCode)
		}
		fmt.Fprintf(b, "%s (input: `%s`, exit: %s", lastToolCall, lastToolInput, exitStr)
		if lastToolResult != "" {
			fmt.Fprintf(b, ", result: %s", lastToolResult)
		}
		b.WriteString(")")
	} else if lastToolCall != "" {
		exitStr := "unavailable"
		if lastToolResultErr {
			exitStr = "error"
		} else if lastToolResult != "" {
			exitStr = "ok"
		}
		if workerExitCode != nil {
			exitStr = fmt.Sprintf("%d", *workerExitCode)
		}
		fmt.Fprintf(b, "last tool call: %s (exit: %s", lastToolCall, exitStr)
		if lastToolResult != "" {
			fmt.Fprintf(b, ", result: %s", lastToolResult)
		}
		b.WriteString(")")
	} else if workerExitCode != nil {
		fmt.Fprintf(b, "agent execution (exit: %d)", *workerExitCode)
	} else {
		b.WriteString("agent execution (exit: unavailable, no tool calls recorded)")
	}
	b.WriteString("\n")

	// 4. Explicit mutable next-step fields
	b.WriteString("**What you can change:** ")
	switch class {
	case FailureContract:
		b.WriteString("The task contract (verify command, assertion, or deadline) is invalid. Fix the contract definition rather than retrying the same work.\n")
	case FailureEnvironment:
		b.WriteString("The execution environment (PATH, shell, workdir, or executable) is misconfigured. Resolve the environment issue before retrying.\n")
	case FailureVerify:
		b.WriteString("The deliverable exists but does not meet the verification assertion. Fix the artifact content, structure, or format to satisfy the verify command.\n")
	case FailureTimeout:
		b.WriteString("The task timed out. Optimize for speed, reduce scope, or break the work into smaller steps.\n")
	case FailureProtocol:
		b.WriteString("The execution completed but the result protocol was not followed. Submit the structured result via submit_result.\n")
	case FailureExecution:
		b.WriteString("The execution failed. Change your approach, fix the error, and produce a working deliverable.\n")
	case FailurePolicy:
		b.WriteString("A policy guard blocked the operation. Adjust the approach to comply with the guard rules.\n")
	case FailureWorkspaceConflict:
		b.WriteString("Your changes were not applied: the project files you changed were modified by other work first. This attempt starts from the current project; redo the change on top of it.\n")
	default:
		b.WriteString("Change your approach based on the error above.\n")
	}

	return b.String()
}

// appendSubmittedResultRetryEvidence preserves the useful structured facts
// from an incomplete handoff without treating them as completion. Its bounded
// form is intentionally generic: any replayable read-only analysis can use it
// to finish missing evidence rather than repeat already-recorded work.
func appendSubmittedResultRetryEvidence(b *strings.Builder, result *TaskResult) {
	if b == nil || result == nil {
		return
	}
	b.WriteString("**Prior typed handoff (preserved evidence):**\n")
	fmt.Fprintf(b, "- status: %s\n", redactRetryText(result.Status, 80))
	if summary := redactRetryText(result.Summary, 500); summary != "" {
		fmt.Fprintf(b, "- summary: %s\n", summary)
	}
	if details := redactRetryText(result.Details, 1800); details != "" {
		fmt.Fprintf(b, "- details: %s\n", details)
	}
	if len(result.Findings) > 0 {
		b.WriteString("- findings:\n")
		for i, finding := range result.Findings {
			if i == 8 {
				b.WriteString("  - additional findings omitted from retry context\n")
				break
			}
			text := strings.TrimSpace(strings.Join([]string{finding.Category, finding.Summary, finding.Detail}, ": "))
			fmt.Fprintf(b, "  - %s\n", redactRetryText(text, 500))
		}
	}
	if len(result.FilesRead) > 0 {
		b.WriteString("- files_read:\n")
		for i, file := range result.FilesRead {
			if i == 16 {
				b.WriteString("  - additional files omitted from retry context\n")
				break
			}
			fmt.Fprintf(b, "  - %s (%s)\n", redactRetryText(file.Path, 500), redactRetryText(file.Purpose, 120))
		}
	}
	b.WriteString("- missing evidence: ")
	missing := make([]string, 0, len(result.OpenQuestions)+1)
	for _, question := range result.OpenQuestions {
		if question = redactRetryText(question, 400); question != "" {
			missing = append(missing, question)
		}
	}
	if hint := redactRetryText(result.RetryHint, 400); hint != "" {
		missing = append(missing, hint)
	}
	if len(missing) == 0 {
		b.WriteString("not explicitly reported; compare files_read with the assigned evidence contract.\n")
	} else {
		b.WriteString(strings.Join(missing, "; "))
		b.WriteString("\n")
	}
	b.WriteString("This is an evidence-aware finalization retry: retain verified facts, inspect only missing required evidence, then submit success or completed_with_gaps only when the full task contract is satisfied.\n")
}

// appendRemediationContext renders the bounded, already-redacted evidence a
// scheduler repair route attached to this task's TodoItem (spec.md §9.3):
// the source task's own failure class, status, summary, findings, and
// verification result. This is the cross-task analog of
// appendSubmittedResultRetryEvidence above, which only ever carries a task's
// own prior attempt forward; this carries a *different* task's rejection to
// the task an authorized semantic failure reset.
func appendRemediationContext(b *strings.Builder, rc *RemediationContext) {
	if b == nil || rc == nil {
		return
	}
	b.WriteString("**Remediation context (§9.3): a downstream check rejected the previous attempt.**\n")
	fmt.Fprintf(b, "- source task: %s (agent %s, attempt %d)\n", redactRetryText(rc.SourceTaskID, 200), redactRetryText(rc.SourceAgent, 100), rc.SourceAttempt)
	fmt.Fprintf(b, "- failure class: %s\n", rc.FailureClass)
	if status := redactRetryText(rc.Status, 80); status != "" {
		fmt.Fprintf(b, "- reported status: %s\n", status)
	}
	if summary := redactRetryText(rc.Summary, 800); summary != "" {
		fmt.Fprintf(b, "- summary: %s\n", summary)
	}
	if len(rc.Findings) > 0 {
		b.WriteString("- findings:\n")
		for i, finding := range rc.Findings {
			if i == maxRemediationFindings {
				b.WriteString("  - additional findings omitted from remediation context\n")
				break
			}
			text := strings.TrimSpace(strings.Join([]string{finding.Category, finding.Summary, finding.Detail}, ": "))
			fmt.Fprintf(b, "  - %s\n", redactRetryText(text, 500))
		}
	}
	if v := rc.Verification; v != nil {
		fmt.Fprintf(b, "- verification: command=%q exit_code=%d\n", redactRetryText(v.Command, 500), v.ExitCode)
		if stderr := redactRetryText(v.Stderr, 500); stderr != "" {
			fmt.Fprintf(b, "  stderr: %s\n", stderr)
		} else if stdout := redactRetryText(v.Stdout, 500); stdout != "" {
			fmt.Fprintf(b, "  stdout: %s\n", stdout)
		}
	}
	b.WriteString("Address this concrete rejection; do not repeat work it already shows was insufficient, and do not assume a clean-looking implementation is enough if this evidence says otherwise.\n")
}
