package team

// Top-level run loops: the orchestrator loop, direct @agent runs, and
// think-mode event emission.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/hooks"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/skill"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
	"github.com/kjelly/hufu/internal/waitbudget"
)

var directAgentPattern = regexp.MustCompile(`^@(\w[\w-]*)\s+(.+)$`)

func ParseDirectAgent(prompt string) (agentName string, task string, ok bool) {
	m := directAgentPattern.FindStringSubmatch(prompt)
	if m == nil {
		return "", "", false
	}
	return strings.ToLower(m[1]), m[2], true
}

// buildDirectAgentTaskContext assembles the direct-agent task context with the
// same timeout, terminal-round, artifact-scope, and tool-authorization wiring
// as DAG workers. It returns the task context plus the timeout and round cancel
// funcs so the caller can defer them.
func (c *Coordinator) buildDirectAgentTaskContext(ctx context.Context, agentDef *agent.AgentDef, resolvedName, task, todoID, directModel string, authorizedToolNames []string) (context.Context, context.CancelFunc, context.CancelFunc, error) {
	ctx = withoutCoordinatorRequestPreflight(ctx)
	artifactScope, err := c.buildArtifactAccessScope(ctx, todoID, 1, task)
	if err != nil {
		return nil, nil, nil, err
	}

	agentTimeout := time.Duration(c.session.Config.Timeout) * time.Second
	if agentDef.Timeout > 0 {
		agentTimeout = time.Duration(agentDef.Timeout) * time.Second
	}
	taskCtx, cancel := tools.WithInteractiveAwareTimeout(ctx, agentTimeout)
	taskCtx, roundCancel := context.WithCancel(taskCtx)
	c.registerTerminalRound(todoID, roundCancel)

	taskCtx = context.WithValue(taskCtx, todoIDKey{}, todoID)
	taskCtx = context.WithValue(taskCtx, modelKey{}, directModel)
	taskCtx = context.WithValue(taskCtx, llmUsageReceiptExpectedKey{}, true)
	taskCtx = context.WithValue(taskCtx, tools.AgentNameKey, resolvedName)
	taskCtx = context.WithValue(taskCtx, hooks.AgentNameKey, resolvedName)
	taskCtx = context.WithValue(taskCtx, hooks.TeamNameKey, c.session.Config.Name)
	taskCtx = context.WithValue(taskCtx, hooks.TaskDescKey, task)
	taskCtx = withProviderCostContext(taskCtx, providerCostContext{Agent: resolvedName, Role: agentDef.Role, Purpose: cost.PurposeDirectAgent})
	if len(agentDef.Guard) > 0 {
		taskCtx = context.WithValue(taskCtx, tools.GuardRulesKey, agentDef.Guard)
	}
	if allowedPaths := c.runtimeAllowedPaths(agentDef.AllowedPaths); len(allowedPaths) > 0 {
		taskCtx = context.WithValue(taskCtx, tools.AgentAllowedPathsKey, allowedPaths)
	}
	if readOnlyProjectSideEffect(SideEffectClass(strings.ToLower(strings.TrimSpace(agentDef.SideEffect)))) {
		taskCtx = context.WithValue(taskCtx, tools.AgentReadOnlyExecutionKey, true)
	}
	if writePaths := c.runtimeAllowedWritePaths(); len(writePaths) > 0 {
		taskCtx = context.WithValue(taskCtx, tools.AgentAllowedWritePathsKey, writePaths)
	}
	taskCtx, err = installTaskExecutionPathScope(taskCtx)
	if err != nil {
		cancel()
		roundCancel()
		c.unregisterTerminalRound(todoID)
		return nil, nil, nil, err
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
	taskCtx = context.WithValue(taskCtx, executionAttemptKey{}, 1)
	taskCtx = context.WithValue(taskCtx, artifactAccessScopeKey, cloneArtifactAccessScope(artifactScope))
	taskCtx = context.WithValue(taskCtx, tools.ArtifactPathPolicyKey, tools.ArtifactPathPolicy{
		BlockedPaths:                 c.artifactScopePathCandidates(artifactScope),
		DenyUnsupportedDeclaredTools: true,
		FailClosedForUnsupported:     false,
		DeclaredShellTools:           declaredShellTools(agentDef),
	})
	taskCtx = c.withEffectiveToolsAllowed(taskCtx, agentDef, authorizedToolNames)
	return taskCtx, cancel, roundCancel, nil
}

type directRunDisposition int

const (
	directRunPending directRunDisposition = iota
	directRunSuccess
	directRunBudgetStopped
	directRunReplanPending
)

type recoveryAdmissionError struct {
	reason         string
	blockedTaskRef TaskReference
}

func (e *recoveryAdmissionError) Error() string {
	if e == nil {
		return "recovery required"
	}
	return fmt.Sprintf("recovery required: %s", e.reason)
}

func (c *Coordinator) checkRunAdmission() error {
	if err := c.ensureExecutionPolicySnapshot(); err != nil {
		return &recoveryAdmissionError{
			reason: err.Error(),
			blockedTaskRef: TaskReference{
				ID:           "<invocation>",
				Agent:        "coordinator",
				Desc:         "freeze execution policy before invocation",
				Status:       string(TaskBlocked),
				Error:        err.Error(),
				FailureClass: FailurePolicy,
			},
		}
	}
	if c.sessionData != nil && c.sessionData.RecoveryRequired {
		reason := c.sessionData.RecoveryReason
		if reason == "" {
			reason = "session recovery required"
		}
		return &recoveryAdmissionError{
			reason: reason,
			blockedTaskRef: TaskReference{
				ID:           "<invocation>",
				Agent:        "coordinator",
				Desc:         "recover session before invocation",
				Status:       string(TaskBlocked),
				Error:        reason,
				FailureClass: FailurePolicy,
			},
		}
	}
	c.refreshBeliefs(nil)
	return nil
}

// AdmitExecutionPolicy establishes the durable execution-policy boundary for
// callers that may invoke provider work without going through Run. It is safe
// to call repeatedly: the event snapshot is idempotent and every call checks
// that the live configuration still matches the admitted record.
func (c *Coordinator) AdmitExecutionPolicy() error {
	if c == nil {
		return fmt.Errorf("execution policy admission requires a coordinator")
	}
	if c.executionPolicy != nil && c.eventStore == nil {
		c.initEventStore()
	}
	return c.checkRunAdmission()
}

// FreezeExecutionPolicyAtStartup persists the execution policy before CLI
// setup performs provider-backed profile or capability probes. Unlike the
// task-dispatch admission path, it releases the temporary event-store handle
// once the event-first snapshot and its checkpoint are durable. A later
// preflight or invocation opens its own run-scoped journal instead of
// inheriting a setup-time run identity.
func (c *Coordinator) FreezeExecutionPolicyAtStartup() error {
	if c == nil {
		return fmt.Errorf("execution policy startup freeze requires a coordinator")
	}
	openedJournal := c.eventStore == nil
	err := c.AdmitExecutionPolicy()
	if openedJournal && c.eventStore != nil {
		_ = c.eventStore.Close()
		c.eventStore = nil
		c.SetEventJournal(eventStoreJournal{})
	}
	return err
}

// finalizePublicInvocationFailure is the shared terminal owner for failures
// discovered before a public invocation owns a task. The deferred invocation
// lifecycle emits the single run_finished event; this helper makes sure its
// payload, LastRunResult, and session are canonical before that defer runs.
// Admission failures are retried by a few public entry points, so the
// operation is explicitly idempotent.
func (c *Coordinator) finalizePublicInvocationFailure(runErr error) {
	if c == nil || runErr == nil || !c.invocationFailureFinalized.CompareAndSwap(false, true) {
		return
	}
	var recoveryErr *recoveryAdmissionError
	if errors.As(runErr, &recoveryErr) {
		reason := recoveryErr.reason
		if reason == "" {
			reason = "session recovery required"
		}
		taskRef := recoveryErr.blockedTaskRef
		if taskRef.ID == "" {
			taskRef = TaskReference{
				ID:           "<invocation>",
				Agent:        "coordinator",
				Desc:         "recover session before invocation",
				Status:       string(TaskBlocked),
				Error:        reason,
				FailureClass: FailurePolicy,
			}
		}
		evaluated := EvaluateRunOutcome(RunEvaluationInput{
			UnresolvedTasks: []TaskReference{taskRef},
			Response:        runErr.Error(),
			Reason:          reason,
			Stats:           SummarizeRunStats(nil),
			Metrics:         c.Metrics(),
			GoalMode:        c.GoalMode(),
		})
		c.requestTerminalResult(context.Background(), TerminalEntryResumeCompletion, "recovery_required", false, &evaluated, nil)
		return
	}
	c.recordRunAborted(runErr)
}

// finalizePublicInvocationFailureError preserves the public error cause while
// attaching the canonical evaluator result for recovery admission failures.
// The evaluator remains the sole owner of outcome, stop-reason, and exit-code
// semantics; this helper only carries that result across the API boundary.
func (c *Coordinator) finalizePublicInvocationFailureError(runErr error) error {
	c.finalizePublicInvocationFailure(runErr)
	if result := c.LastRunResult(); result != nil {
		return WrapRunOutcomeError(runErr, result)
	}
	return runErr
}

func (c *Coordinator) directAgentWorkflowPrompt(task string, agentDef *agent.AgentDef, resolvedName, todoID string, granted map[string]bool, syntheticTask TaskDef) string {
	prompt := c.appendSkillContext(task, agentDef, resolvedName, task, todoID, granted)
	// Direct-agent prompts must use the same final capability result as the
	// worker prompt (HF-MEM5-003): every tool mentioned here has to exist
	// in this invocation's exposed tool slice, and `granted` is the single
	// source for that. Without this, an explicit opt-in would still be
	// visible model-side but receive no deprecated-compat guidance, and a
	// default direct agent would never learn the typed-result contract.
	if c == nil {
		return prompt
	}
	prompt += c.sharedKnowledgeInstructions(granted)
	if granted["submit_result"] {
		prompt += c.resultProtocolInstructions(todoID, syntheticTask, granted)
	}
	prompt += toolUsageNotes(granted)
	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		execCtx := c.phaseWorkflow.executionContext()
		prompt += "\n\n## Execution Context\n\n"
		prompt += formatRuntimeWorkflowContext(c.phaseWorkflow.State(), execCtx)
	}
	return prompt
}

// createDirectAgent is the direct-agent counterpart of
// createTaskAgentWithResultTool. The fast path used to call getOrCreateAgent,
// which never appended a todo-bound submitResultTool and never used the
// final-task resolver — so the agent could not produce a typed TaskResult
// (HF-MEM5-005). Going through c.ToolResolver().ResolveTaskTools with a
// synthetic TaskDef that declares RequiresResult:
//   - applies the same default-disabled compatibility filter as DAG workers;
//   - appends the todo-bound submitResultTool so the model can call it;
//   - lets buildDirectAgentTaskContext derive AgentToolsAllowedKey from
//     the final slice, matching the team path's runtime allowlist.
//
// `task` is the raw direct-agent goal; the synthetic TaskDef is only used to
// drive the resolver, not to alter the retrieval query.
//
// Task-bound tool surfaces are never reused from the policy-keyed agent cache:
// a cached instance may retain a submit_result closure bound to another Todo.
// The worker override remains available as a deterministic test seam, but a
// production direct invocation always constructs a fresh gated agent.
func (c *Coordinator) createDirectAgent(ctx context.Context, agentDef *agent.AgentDef, directModel, todoID, task, resolvedName string) (fantasy.Agent, ResolvedWorkerTools, error) {
	if c == nil || agentDef == nil {
		return nil, ResolvedWorkerTools{}, fmt.Errorf("create direct agent: agent definition is required")
	}
	syntheticTask := TaskDef{Agent: resolvedName, Goal: task, Model: directModel, Execution: ExecutionContract{RequiresResult: true}}
	var resolvedTools ResolvedWorkerTools
	if envelope, ok := taskExecutionEnvelopeFromContext(ctx); ok {
		resolvedTools = cloneResolvedWorkerTools(envelope.Tools)
	} else {
		var err error
		resolvedTools, err = c.ToolResolver().ResolveTaskTools(ctx, agentDef, WorkerToolResolutionRequest{
			Task: syntheticTask, TodoID: todoID, Mode: WorkerToolResolutionNormal,
		})
		if err != nil {
			return nil, ResolvedWorkerTools{}, err
		}
	}
	if c.workerAgentOverride != nil {
		return c.workerAgentOverride, resolvedTools, nil
	}
	selector, err := execution.ParseExecutionSelector(directModel)
	if err != nil {
		return nil, ResolvedWorkerTools{}, err
	}
	target, _, err := c.ExecutionRegistry().ResolveTarget(selector, execution.TargetDefaults{DefaultLLMBackend: c.executionPolicyDefaultLLMBackend()})
	if err != nil {
		return nil, ResolvedWorkerTools{}, err
	}
	backend, err := c.ExecutionRegistry().LanguageModelBackend(target)
	if err != nil {
		return nil, ResolvedWorkerTools{}, err
	}
	llmBackend, ok := backend.(*LLMExecutionBackend)
	if !ok {
		return nil, ResolvedWorkerTools{}, fmt.Errorf("direct worker target %q has no gated-agent provider", target)
	}
	provider, err := llmBackend.AgentProvider(ctx, target)
	if err != nil {
		return nil, ResolvedWorkerTools{}, fmt.Errorf("admit direct worker provider access: %w", err)
	}
	ctx, invocation, err := c.resolveProviderBoundInvocationContext(ctx, directModel, agentDef)
	if err != nil {
		return nil, ResolvedWorkerTools{}, err
	}
	ag, err := c.createGatedAgent(ctx, provider, agent.AgentConfig{
		Def:               agentDef,
		TeamConfig:        &c.session.Config,
		WorkDir:           c.projectDir,
		MaxSteps:          c.stepBudget(agentDef, agent.DefaultMaxSteps),
		InvocationModelID: directModel,
		AdmissionContext:  invocation.AdmissionContext,
	}, resolvedTools.Tools)
	if err != nil {
		return nil, ResolvedWorkerTools{}, err
	}
	return ag, resolvedTools, nil
}

//nolint:gocyclo // direct-agent execution is the canonical closed lifecycle path.
func (c *Coordinator) runDirectAgent(ctx context.Context, agentName string, task string, input *MediaTurnRequest, synthesizeResult bool) (directResult *DirectAgentResult, err error) {
	if err := c.rejectPendingDerivedFork(); err != nil {
		return nil, err
	}
	if pendingHistoricalResultRequest(ctx) != nil {
		return nil, fmt.Errorf("historical result intake requires a new coordinator Run")
	}
	ctx = withDirectAgentInvocation(ctx)
	originalCancellation := invocationContextError(ctx)
	executionParent := ctx
	if originalCancellation != nil {
		// Direct invocation still needs a lease and durable task identity before
		// returning a pre-cancelled request. This context is used only for the
		// run/task persistence bootstrap; no provider work may use it.
		executionParent = context.WithoutCancel(ctx)
	}
	ctx, endExecutionRun, err := c.beginPublicInvocationExecutionRun(executionParent)
	if err != nil {
		return nil, err
	}
	defer endExecutionRun()
	// Keep the invocation authority before adding the worker's task envelope.
	// A result consumer never inherits its producer's execution/read grant.
	presentationCtx := ctx
	defer func() {
		if errors.Is(context.Cause(ctx), ErrInvocationStalled) {
			err = ErrInvocationStalled
			if directResult != nil {
				directResult.Error = ErrInvocationStalled
			}
		}
	}()
	if err := c.checkRunAdmission(); err != nil {
		return nil, c.finalizePublicInvocationFailureError(err)
	}
	if err := c.admitWorkspaceVersion(ctx); err != nil {
		return nil, c.finalizePublicInvocationFailureError(err)
	}
	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		err := fmt.Errorf("direct agent invocation is disabled for runtime workflows; dispatch the active phase through the coordinator")
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if err := c.ValidateWorkspaceIsolation(); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if err := c.ValidateResourceLocks(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if err := c.ValidateRequiredResourceLocks(ctx, c.projectDir); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if err := c.reconcileAttemptWorlds(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if originalCancellation == nil {
		if err := c.startSemanticRunInputBoundary(ctx); err != nil {
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
		if err := c.resolveRunInputsForInvocation(ctx, task); err != nil {
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
		if err := c.validateDirectRunInput(); err != nil {
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
	}
	agentDef, _, err := c.AgentPool().ResolveAgentName(agentName)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}

	resolvedName := strings.ToLower(agentDef.Name)
	directModel, err := c.ModelRuntime().ResolveTaskModel(agentDef, TaskDef{Agent: resolvedName, Goal: task})
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if originalCancellation != nil {
		return nil, c.persistPreCancelledDirectAgentWithDef(ctx, agentDef, resolvedName, task, directModel, originalCancellation)
	}
	ctx = withoutCoordinatorRequestPreflight(ctx)
	if c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil, fmt.Errorf("direct agent task tracker is unavailable")
	}
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	todoID := ids[0]
	directTask := TaskDef{Agent: resolvedName, Goal: task, Execution: ExecutionContract{RequiresResult: true}}
	directTask, err = c.canonicalizeTaskOccurrence(directTask, agentDef, directModel)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	directTask.ModelTopology = []string{directTask.Model}
	directTask.ExecutionTopology = []execution.ExecutionTarget{directTask.ResolvedExecutionTarget}
	directModel = directTask.Model
	if input != nil {
		directTask, err = c.prepareTaskMedia(ctx, directTask, *input, media.InvocationDirectAgent)
		if err != nil {
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
	}
	directSpec := TodoSpec{
		MediaBinding:         directTask.MediaBinding.Clone(),
		MediaInputDigest:     directTask.MediaInputDigest,
		RunInputSnapshotID:   directTask.RunInputSnapshotID,
		RunInputSnapshotHash: directTask.RunInputSnapshotHash,
		Agent:                directTask.Agent,
		Desc:                 directTask.Goal,
		Goal:                 directTask.Goal,
		Model:                directTask.Model,
		ModelTopology:        cloneModelTopology(directTask.ModelTopology),
		ExecutionTarget:      directTask.ResolvedExecutionTarget,
		ExecutionTopology:    cloneExecutionTopology(directTask.ExecutionTopology),
		ResultContract:       directTask.ResultContract.clone(),
		DependencyResultView: directTask.DependencyResultView.clone(),
		WorkerWorkspace:      directTask.WorkerWorkspace.clone(),
		ExecutionRoute:       directTask.ExecutionRoute.clone(),
		Source:               TaskSourceCoordinator,
		ParentID:             "",
		Execution:            cloneExecutionContract(directTask.Execution),
		SideEffect:           directTask.SideEffect,
		Recovery:             directTask.Recovery,
		ReconcileTool:        directTask.ReconcileTool,
	}
	if err := c.finalizeMediaTaskSpec(ctx, &directSpec, todoID); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	directTask.MediaBinding, directTask.MediaInputDigest = directSpec.MediaBinding.Clone(), directSpec.MediaInputDigest
	if err := c.freezeTodoSpecDynamicAuthorization(ctx, directTask, agentDef, &directSpec); err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	directSpecs := []TodoSpec{directSpec}
	directEnvelopes, err := c.prepareNewTaskExecutionEnvelopes(ctx, []TaskDef{directTask}, directSpecs, ids, true)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	directSpec = directSpecs[0]
	directEnvelope := directEnvelopes[0]
	// Admission is the creation boundary: it precedes task_created, provider
	// admission, sidecar matching, in_progress, and every worker-side effect.
	if c.hasDurableEventJournal() {
		projection, projectionErr := taskOccurrenceProjectionFromSpec(directSpec, todoID)
		if projectionErr != nil {
			c.finalizePublicInvocationFailure(projectionErr)
			return nil, projectionErr
		}
		if _, err := c.admitTaskOccurrence(ctx, projection, todoID, 1); err != nil {
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
	}
	todoItems, err := c.CommitTaskCreationResolved(ctx, []TodoSpec{directSpec}, ids)
	if err != nil {
		if len(todoItems) == 0 {
			c.finalizePublicInvocationFailure(err)
		}
		return nil, err
	}
	if err := c.recordResourceClaimsResolved(ctx, todoItems[0]); err != nil {
		return nil, err
	}
	ctx = withResourceClaimsReported(withTaskExecutionEnvelope(ctx, directEnvelope))
	// A direct-agent invocation is a complete execution boundary just like a
	// coordinator round. Evaluate its recorded tool sequence on every terminal
	// return, while the invocation context and execution run are still active.
	defer c.checkSkillPatterns(ctx)
	// Direct-agent invocation creates a real task and must participate in the
	// same run-scoped task budget as coordinator-created work.
	c.recordNoProgressTasks(len(todoItems))

	// §28/§28.1: this function's remaining flow (decision boundary, provider
	// execution boundary, inline Fantasy-agent construction, receipt,
	// verification, finalization) only ever assumed a locally-invoked agent.
	// A non-hufu-local provider cannot preserve that same semantics through a
	// second, parallel implementation of all of it — and duplicating that
	// pipeline here would itself be the "second, simplified Codex path" §28
	// explicitly forbids. Escalating to the exact same dispatch path a
	// normal coordinated task already uses — executeTask, on this same
	// freshly admitted, still-pending durable occurrence — makes provider
	// binding, execution-world policy, canonicalization, receipt,
	// verification, and finalization byte-for-byte identical to the
	// coordinated case, not merely similar, which is the actual parity
	// requirement (docs/architecture/execution-runtime.md).
	// An isolated worker workspace needs executeTask's attempt world; the
	// inline direct path below always runs in the canonical project.
	// A multi-candidate execution route needs executeTask's fallback loop.
	// Request acceptance also needs that path's complete tool transcript.
	directTransport, transportErr := c.resultTransportForTask(agentDef, directTask)
	if transportErr != nil {
		return nil, transportErr
	}
	if _, directLLMErr := c.ExecutionRegistry().LanguageModelBackend(directTask.ResolvedExecutionTarget); directLLMErr != nil || directTransport == agent.ResultTransportRuntime || directTask.WorkerWorkspace.isolated() ||
		(directTask.ExecutionRoute != nil && len(directTask.ExecutionRoute.Candidates) > 1) || c.requestAcceptanceEnabled() || taskHasMedia(directTask) {
		if taskHasMedia(directTask) {
			ctx = withProviderCostContext(ctx, providerCostContext{Agent: resolvedName, Role: agentDef.Role, Purpose: cost.PurposeDirectAgent})
		}
		output, execErr := c.executeTask(ctx, directTask, todoID)
		if execErr == nil && synthesizeResult {
			presented, presentationErr := c.synthesizeNativeDirectResult(presentationCtx, todoID, output)
			if presentationErr != nil {
				execErr = presentationErr
			} else {
				output = presented
			}
		}
		// Runtime collection delegates work to executeTask, but the direct
		// invocation still owns run finalization. Without it, an otherwise
		// recoverable collection failure leaves an uncertain terminal commit.
		if c.requestAcceptanceEnabled() || directTransport == agent.ResultTransportRuntime || taskHasMedia(directTask) {
			runResult := c.finalizeDirectRun(ctx, todoID, execErr == nil, output)
			if execErr == nil && (runResult == nil || !IsRunOutcomeSuccess(runResult.Outcome) || !runResult.GoalSatisfied) {
				return directRunNotAcceptedResult(resolvedName, output, runResult, 0), nil
			}
			if runResult != nil {
				output = runResult.Response
			}
		}
		return &DirectAgentResult{AgentName: resolvedName, Output: output, Error: execErr}, execErr
	}

	disarmDecision, err := c.prepareTaskDecision(ctx, directTask, todoID)
	if err != nil {
		c.PersistFailure(resolvedName, task, todoID, c.FailureDetail(err, "error"))
		return nil, err
	}
	defer disarmDecision()
	// The override is a deterministic in-process test seam. It never reaches
	// a provider, so opening a provider hard-abort boundary would only add an
	// unrelated subprocess dependency to an otherwise local attempt.
	if directModel != "" && c.workerAgentOverride == nil {
		if err := c.startProviderExecutionBoundary(ctx); err != nil {
			c.PersistFailure(resolvedName, task, todoID, c.FailureDetail(err, "error"))
			c.finalizePublicInvocationFailure(err)
			return nil, err
		}
	}
	ctx, directInvocation, err := c.resolveProviderBoundInvocationContext(ctx, directModel, agentDef)
	if err != nil {
		c.PersistFailure(resolvedName, task, todoID, c.FailureDetail(err, "error"))
		c.finalizePublicInvocationFailure(err)
		return nil, err
	}
	if c.autoSkillsEnabled && c.sidecarModel != "" && len(c.getSkills()) > 0 {
		c.setAutoLoadedSkills(c.matchSkillsWithSidecar(ctx, task))
	}
	// Direct-agent dispatch is a complete run boundary. On any non-successful
	// exit, reject run-bound memory candidates so failed knowledge never
	// becomes prompt-visible; the success path finalizes the run through the
	// completion gate explicitly.
	directRunDisp := directRunPending
	defer func() {
		if directRunDisp == directRunPending {
			c.finalizeDirectRun(ctx, todoID, false, "")
		}
	}()
	reconcileDirectStatus := func() {
		if err := c.reconcileProjectedItems(c.taskTracker.TodoList().Items()); err != nil {
			log.Printf("warning: direct-agent status projection failed: %v", err)
		}
	}
	attemptStarted := time.Now()
	if err := c.CommitTaskTransition(ctx, todoID, TaskPending, TaskInProgress, "", "", attemptStartMetadata(1)); err != nil {
		return nil, fmt.Errorf("mark direct task started: %w", err)
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("start").withAgent(resolvedName).withMessage(task).withModel(directModel).withTodoID(todoID))
	prevAgent := c.getSnapshotField(func(s *currentSnapshot) string { return s.Agent })
	prevTask := c.getSnapshotField(func(s *currentSnapshot) string { return s.Task })
	prevTodoID := c.getSnapshotField(func(s *currentSnapshot) string { return s.TodoID })
	c.updateSnapshot(func(s *currentSnapshot) { s.Agent = resolvedName })
	c.updateSnapshot(func(s *currentSnapshot) { s.Task = task })
	c.updateSnapshot(func(s *currentSnapshot) { s.TodoID = todoID })
	defer func() {
		c.updateSnapshot(func(s *currentSnapshot) { s.Agent = prevAgent })
		c.updateSnapshot(func(s *currentSnapshot) { s.Task = prevTask })
		c.updateSnapshot(func(s *currentSnapshot) { s.TodoID = prevTodoID })
	}()

	ag, resolvedDirectTools, err := c.createDirectAgent(ctx, agentDef, directModel, todoID, task, resolvedName)
	if err != nil {
		// Agent construction happens before the per-task round is registered,
		// so there is no round to cancel or unregister. The task is already
		// transitioned to in_progress, so the shared terminal-failure helper
		// must perform PersistFailure, the canonical ContextError reducer, the
		// status reconciliation, and the failure event report.
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
			todoID:         todoID,
			agent:          resolvedName,
			agentDef:       agentDef,
			task:           task,
			directModel:    directModel,
			attemptStarted: attemptStarted,
			roundCancel:    nil,
			steps:          nil,
			err:            fmt.Errorf("failed to create agent %q: %w", resolvedName, err),
		})
		return nil, fmt.Errorf("failed to create agent %q: %w", resolvedName, err)
	}
	directDispositions := &attemptToolDispositions{}
	directSideEffect := SideEffectClass(strings.TrimSpace(agentDef.SideEffect))
	if directSideEffect == "" {
		directSideEffect = SideEffectUnknown
	}
	directRunID := c.contextRunID()
	exposedToolNames := resolvedDirectTools.Names
	taskCtx, cancel, roundCancel, scopeErr := c.buildDirectAgentTaskContext(ctx, agentDef, resolvedName, task, todoID, directModel, resolvedDirectTools.AuthorizedNames)
	if scopeErr != nil {
		directScopeErr := fmt.Errorf("direct-agent artifact scope preflight failed: %w", scopeErr)
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
			todoID:         todoID,
			agent:          resolvedName,
			agentDef:       agentDef,
			task:           task,
			directModel:    directModel,
			attemptStarted: attemptStarted,
			err:            directScopeErr,
		})
		return &DirectAgentResult{AgentName: resolvedName, Error: directScopeErr}, nil
	}
	taskCtx = context.WithValue(taskCtx, tools.ToolExecutionDispositionReporterKey, newToolDispositionReporter(directDispositions, directSideEffect, directRunID, todoID, 1))
	directDynamicInvocations := newDynamicInvocationAccumulator(c.stepBudget(agentDef, agent.DefaultMaxSteps))
	// A direct agent runs in this process, so the gate sees every tool call.
	directExecutedCalls := &executedToolCallRecorder{}
	taskCtx = withExecutedToolCallRecorder(taskCtx, directExecutedCalls)
	taskCtx = withContextWindowRequestDescriptor(taskCtx, c.newContextWindowRequestDescriptorWithContext(taskCtx, directModel, agentDef, resolvedDirectTools.Tools, resolvedName, "direct-agent"))
	defer cancel()

	timing := &taskTiming{}
	timing.reset()

	taskTS := time.Now().Format("20060102-150405")
	if err := writeTaskFile(c.session.Workspace, c.session.Config.Name, resolvedName, taskTS, "working", task, ""); err != nil {
		log.Printf("warning: failed to write task file: %v", err)
	}
	reconcileDirectStatus()

	// The direct prompt must be assembled with the same final capability set
	// the agent is actually running with. Building a synthetic TaskDef keeps
	// resultProtocolInstructions grounded in the same execution contract the
	// resolver used, so RequiresResult/ToolSequence/etc. stay consistent.
	granted := toolNameSet(exposedToolNames)
	syntheticTask := TaskDef{Agent: resolvedName, Goal: task, Execution: ExecutionContract{RequiresResult: true}}
	instructions := c.sharedKnowledgeInstructions(granted)
	if granted["submit_result"] {
		instructions += c.resultProtocolInstructions(todoID, syntheticTask, granted)
	}
	instructions += toolUsageNotes(granted)
	skillContext, skillErr := c.buildSkillContextItems(agentDef, resolvedName, task, todoID, granted)
	if skillErr != nil {
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{todoID: todoID, agent: resolvedName, agentDef: agentDef, task: task, directModel: directModel, attemptStarted: attemptStarted, roundCancel: roundCancel, err: fmt.Errorf("direct-agent skill context preflight failed: %w", skillErr)})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent skill context preflight failed: %w", skillErr)}, nil
	}
	request := c.newTaskContextRequest(syntheticTask, todoID, 1, ContextTriggerTaskDispatch, resolvedName, agentDef.Role, nil)
	prompt := task + "\n\n" + instructions

	// Direct-agent dispatch uses the same canonical compiler as DAG workers.
	// Historical sources are represented as typed inputs so visibility,
	// lifecycle, authority and token-budget checks cannot be bypassed by the
	// former hand-assembled suffix.
	rawSTM, rawLTM := "", ""
	var canonicalMemory *CanonicalContextBundle
	var routeDecisions []ContextRouteDecision
	canonical := false
	// The retrieval query is the raw direct-agent goal, not the expanded
	// prompt. The manifest must hash the same value so explain-memory can bind
	// the actual retrieval query to its retrieval ID (spec §5.1, §7
	// HF-MEM4-005).
	retrievalQuery := request.RetrievalQuery()
	if !c.canonicalMemoryDisabled() {
		bundle, decisions, foundCanonical, memoryErr := c.canonicalContextBundleForRequest(taskCtx, request)
		if memoryErr != nil {
			// Canonical memory preflight failed before any round was registered
			// for this path; the failure is still attributable to the direct
			// task and must follow the same terminal-failure contract.
			c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
				todoID:         todoID,
				agent:          resolvedName,
				agentDef:       agentDef,
				task:           task,
				directModel:    directModel,
				attemptStarted: attemptStarted,
				roundCancel:    nil,
				steps:          nil,
				err:            fmt.Errorf("direct-agent canonical memory preflight failed: %w", memoryErr),
			})
			return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent canonical memory preflight failed: %w", memoryErr)}, nil
		}
		canonical, canonicalMemory, routeDecisions = foundCanonical, bundle, decisions
	}
	if !c.historicalMemoryDisabled() && !canonical {
		rawSTM, rawLTM = LoadSTM(c.session.Workspace), LoadLTM(c.session.Workspace, c.session.Config.Name)
	}
	workerInput := buildWorkerContextInput(request, syntheticTask, agentDef, "", instructions, "", "", skillContext)
	workerInput.RuntimeContext += c.requestAcceptancePrompt()
	workerInput.RawSTM, workerInput.RawLTM, workerInput.CanonicalMemory = rawSTM, rawLTM, canonicalMemory
	if directInvocation.AdmissionContext.IsBound() {
		workerInput.ModelContext = directInvocation.ModelContext
	} else {
		workerInput.ModelContext = globalRegistry.GetSpec(c.resolveAgentModel(agentDef, "")).WithEffectiveMaxOutputTokens(c.resolveAgentMaxOutputTokens(agentDef))
	}
	workerInput.MaxAuxChars = maxWorkerAuxContextChars
	workerInput.DisableMemory = c.historicalMemoryDisabled()
	workerInput.DisableCanonicalMemory = c.canonicalMemoryDisabled()
	workerInput.ReportMemoryUses = memoryLearningEnabled(c.session.Config.MemoryLearning)
	// WP-3: recall per-worker private memory before direct-agent dispatch.
	memBundle, recallErr := c.recallWorkerMemory(withContextQueryIdentity(taskCtx, request), agentDef, request)
	if recallErr != nil {
		failure := fmt.Errorf("direct-agent worker memory preflight failed: %w", recallErr)
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{todoID: todoID, agent: resolvedName, agentDef: agentDef, task: task, directModel: directModel, attemptStarted: attemptStarted, roundCancel: roundCancel, err: failure})
		return &DirectAgentResult{AgentName: resolvedName, Error: failure}, nil
	}
	workerInput.WorkerMemory = memBundle
	compiled, compileErr := c.compileWorkerContext(taskCtx, workerInput)
	c.recordShadowTrace(taskCtx, "direct_worker", prompt, request, routeDecisions, workerInput.ModelContext, compiled, compileErr)
	if compileErr != nil {
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
			todoID:         todoID,
			agent:          resolvedName,
			agentDef:       agentDef,
			task:           task,
			directModel:    directModel,
			attemptStarted: attemptStarted,
			roundCancel:    roundCancel,
			steps:          nil,
			err:            fmt.Errorf("direct-agent context preflight failed: %w", compileErr),
			extraReport:    "direct-agent context preflight failed: " + compileErr.Error(),
		})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent context preflight failed: %w", compileErr)}, nil
	}
	if strings.TrimSpace(compiled.Prompt) == "" {
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
			todoID:         todoID,
			agent:          resolvedName,
			agentDef:       agentDef,
			task:           task,
			directModel:    directModel,
			attemptStarted: attemptStarted,
			roundCancel:    roundCancel,
			steps:          nil,
			err:            fmt.Errorf("direct-agent context preflight produced an empty prompt"),
		})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent context preflight produced an empty prompt")}, nil
	}
	prompt = compiled.Prompt
	contextManifest, buildManifestErr := BuildContextInjectionManifest(request, compiled, routeDecisions, resolvedName, time.Now().UTC(), c.session.Config.MemoryLearning)
	if buildManifestErr != nil {
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{todoID: todoID, agent: resolvedName, agentDef: agentDef, task: task, directModel: directModel, attemptStarted: attemptStarted, roundCancel: roundCancel, err: fmt.Errorf("direct-agent context manifest preflight failed: %w", buildManifestErr)})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent context manifest preflight failed: %w", buildManifestErr)}, nil
	}
	if manifestErr := c.persistContextManifest(&contextManifest, taskCtx); manifestErr != nil {
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{todoID: todoID, agent: resolvedName, agentDef: agentDef, task: task, directModel: directModel, attemptStarted: attemptStarted, roundCancel: roundCancel, err: fmt.Errorf("direct-agent context manifest preflight failed: %w", manifestErr)})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent context manifest preflight failed: %w", manifestErr)}, nil
	}
	taskCtx = c.bindDependencyViewCall(taskCtx, &contextManifest)
	taskCtx = withInvocationMetadata(taskCtx, invocationMetadataFromRequest(request, contextManifest))
	runID := c.executionRunID
	if runID == "" && c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		runID = c.taskTracker.TodoList().RunID()
	}
	memoryManifest := buildMemoryInjectionManifestFromContextManifest(compiled, &contextManifest, runID, todoID, 1, resolvedName, retrievalQuery, c.session.Config.MemoryLearning)
	c.setCurrentTaskAttempt(todoID, 1)
	if identity, ok := c.activeTaskResultOccurrence(todoID); ok {
		taskCtx = withSubmitResultRuntimeIdentity(taskCtx, identity)
	}
	if manifestErr := c.persistMemoryManifest(memoryManifest); manifestErr != nil {
		// The manifest preflight leaves the canonical task in_progress; persist
		// the terminal failure and reduce a typed ContextError so the failure
		// is recoverable/auditable rather than silently in-flight.
		c.finalizeDirectAgentTerminalFailure(ctx, directAgentTerminalFailure{
			todoID:         todoID,
			agent:          resolvedName,
			agentDef:       agentDef,
			task:           task,
			directModel:    directModel,
			attemptStarted: attemptStarted,
			roundCancel:    roundCancel,
			steps:          nil,
			err:            fmt.Errorf("direct-agent memory manifest preflight failed: %w", manifestErr),
		})
		return &DirectAgentResult{AgentName: resolvedName, Error: fmt.Errorf("direct-agent memory manifest preflight failed: %w", manifestErr)}, nil
	}

	output, steps, transcriptRef, err := c.runInlineWorkerTranscript(taskCtx, ag, resolvedName, prompt, timing, directDynamicInvocations)
	roundCancel()
	c.unregisterTerminalRound(todoID)
	if _, checkpointStopped := asCheckpointControlError(err); checkpointStopped {
		return &DirectAgentResult{AgentName: resolvedName, Error: err, Steps: len(steps)}, nil
	}
	duration, modelTime, toolTime := timing.snapshot()
	directArtifactScope, _ := artifactAccessScopeFromContext(taskCtx)
	directReceipt := ExecutionReceipt{
		RunID: runID, TaskID: todoID, Attempt: 1, StartedAt: attemptStarted,
		RunInputSnapshotID: directTask.RunInputSnapshotID, RunInputSnapshotHash: directTask.RunInputSnapshotHash,
		OccurrenceAttempt: c.taskAttempt(todoID),
		ExecutionTarget:   receiptExecutionTarget(directTask.ResolvedExecutionTarget),
		Usage:             receiptUsage(usageFromSteps(steps)),
		Model:             directModel,
		FinishedAt:        time.Now(), ProducerID: resolvedName,
		ModelExecutionID: contextManifest.ModelExecutionID,
		ArtifactScope:    cloneArtifactAccessScope(directArtifactScope),
		Semantic:         cloneSemanticRetrievalIdentity(contextManifest.Semantic),
		MemoryManifest:   cloneMemoryInjectionManifest(memoryManifest),
		ContextManifest:  cloneContextInjectionManifest(&contextManifest),
		ToolDispositions: directDispositions.snapshot(),
	}
	directReceipt.ToolInvocations, directReceipt.ToolInvocationsTruncated = directDynamicInvocations.snapshot()
	directReceipt.setToolLoopEvidence(err)
	directReceipt.ToolSequence = toolSequenceRecord(directExecutedCalls.snapshot())
	if transcriptRef != nil {
		directReceipt.TranscriptRef = transcriptRef.ID
	}
	if err == nil {
		zero := 0
		directReceipt.ExitCode = &zero
	}
	c.applyResultContractReceipt(todoID, c.GetTaskResult(todoID), &directReceipt)
	_ = c.setAttemptReceipt(todoID, &directReceipt)
	err, terminalBlocked := c.finalizeTaskTerminalResources(ctx, todoID, err)
	var typedRes *TaskResult
	if err == nil {
		typedRes = c.GetTaskResult(todoID)
		if typedRes == nil {
			err = withFailureClassOverride(errors.New("direct-agent protocol failure: missing submitted task result"), FailureProtocol)
		} else if !isLocalSubmittedResultSource(typedRes.Source) {
			err = withFailureClassOverride(fmt.Errorf("direct-agent protocol failure: task result source %q is not submitted", typedRes.Source), FailureProtocol)
		} else if resultErr := validateSubmittedTaskResult(typedRes); resultErr != nil {
			err = withFailureClassOverride(resultErr, FailureProtocol)
		} else if resultErr := validateCompletedTaskResult(typedRes); resultErr != nil {
			err = withFailureClassOverride(resultErr, FailureExecution)
		} else {
			output = coordinatorTaskOutput(output, typedRes)
		}
	}
	if err != nil {
		// A clean provider return does not make a failed direct-agent handoff
		// successful. Keep its receipt consistent with the terminal task state.
		if directReceipt.ExitCode == nil || *directReceipt.ExitCode == 0 {
			directReceipt.ExitCode = new(1)
		}
		_ = c.setAttemptReceipt(todoID, &directReceipt)
		c.recordAttemptUsage(todoID, 1, usageFromSteps(steps))
		err = withAttemptDenials(err, directReceipt.ToolDispositions)
		failureClass := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err})
		if terminalBlocked {
			c.PersistFailureWithClassAndStatus(resolvedName, task, todoID, c.FailureDetail(err, FailureSourceDirectAgentFailed), ReconcileOnly, failureClass, TaskBlocked)
		} else {
			c.PersistFailureWithClass(resolvedName, task, todoID, c.FailureDetail(err, FailureSourceDirectAgentFailed), RetryNone, failureClass)
		}
		// The direct path owns the same terminal failure reduction contract as
		// DAG workers. This happens only after execution began and the canonical
		// task transition was persisted; earlier preflight failures intentionally
		// do not manufacture task evidence.
		c.recordVerificationFailure(ctx, VerificationFailureInput{
			TodoID: todoID, Agent: agentDef, Attempt: 1, Err: err,
			Verify: verifyResultForTodo(c, todoID), ReceiptIDs: receiptIDsForTodo(c, todoID), ArtifactIDs: artifactIDsForTodo(c, todoID),
		})
		c.updateTodoTiming(todoID, modelTime, toolTime)
		c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
		c.report(c.newEvent("error").withAgent(resolvedName).withMessage(err.Error()).withModel(directModel).withTiming(duration, modelTime, toolTime).withTodoID(todoID))
		reconcileDirectStatus()
		// Direct-agent execution is a complete run boundary, so enforce the
		// no-progress budget even when the worker itself failed. A worker error
		// remains the primary failure, while a terminal budget stop is already
		// persisted by enforceNoProgressBudget for the next coordinator path.
		c.enforceNoProgressBudget()
		return &DirectAgentResult{AgentName: resolvedName, Error: err, Steps: len(steps)}, nil
	}

	if err := writeTaskFile(c.session.Workspace, c.session.Config.Name, resolvedName, taskTS, "done", task, output); err != nil {
		log.Printf("warning: failed to write task file: %v", err)
	}
	if err := c.commitTaskTransitionFromCurrent(ctx, todoID, TaskDone, utils.TruncateRunes(output, summaryMaxRunes), output, nil); err != nil {
		return nil, fmt.Errorf("mark direct task done: %w", err)
	}
	c.updateTodoTiming(todoID, modelTime, toolTime)
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	reconcileDirectStatus()
	c.report(c.newEvent("done").withAgent(resolvedName).withOutput(output).withMessage("completed").withModel(directModel).withTiming(duration, modelTime, toolTime).withTodoID(todoID))
	c.recordAttemptUsage(todoID, 1, usageFromSteps(steps))
	// WP-4: ingest worker session memory on direct-agent success. The
	// direct path has no explicit deliverable verification, so verified is
	// false unless a terminal verifier reported success — making this a
	// candidate until run acceptance promotes it. Idempotency: the canonical
	// store deduplicates by execution identity, so if the fast path
	// escalates to the team path and the same task re-runs, the re-ingest
	// is a no-op.
	verified := false
	if vr := verifyResultForTodo(c, todoID); vr != nil && isVerifySuccess(vr) {
		verified = true
	}
	c.reduceTaskResultToSharedMemory(taskCtx, TaskResultMemoryInput{
		TodoID: todoID, Agent: agentDef, Result: typedRes, Output: output, Verified: verified, Attempt: 1,
	})
	c.ingestWorkerSessionMemory(taskCtx, agentDef, todoID, typedRes, output, verified, 1)
	if stopped, reason := c.enforceNoProgressBudget(); stopped {
		// The worker artifact is complete, but the run is not: returning an
		// error keeps the fast path from reporting successful completion while
		// stopForNoProgress has persisted the canonical partial result and
		// continuation checkpoint.
		directRunDisp = directRunBudgetStopped
		return &DirectAgentResult{
			AgentName: resolvedName,
			Output:    output,
			Error:     fmt.Errorf("direct agent stopped: %s", reason),
			Steps:     len(steps),
		}, nil
	}
	if c.noProgressReplanPending() {
		// Direct execution has no coordinator continuation loop of its own.
		// Surface the first-threshold disposition explicitly so callers cannot
		// report a successful direct run without giving the coordinator a chance
		// to replan. The fast path recognizes ReplanRequired and escalates.
		directRunDisp = directRunReplanPending
		return &DirectAgentResult{
			AgentName:      resolvedName,
			Output:         output,
			Error:          fmt.Errorf("direct agent requires replan: no-progress budget reached"),
			ReplanRequired: true,
			Steps:          len(steps),
		}, nil
	}

	directRunDisp = directRunSuccess
	runRes := c.finalizeDirectRun(ctx, todoID, true, output)
	// Enforce the canonical run outcome: a direct run the completion gate
	// marked unverified (no acceptance contract) or partial (acceptance
	// failed) must not be reported to users/automation as completed. The fast
	// path and segment callers treat a non-nil Error as a failed run and
	// escalate/report accordingly.
	if runRes == nil || !IsRunOutcomeSuccess(runRes.Outcome) || !runRes.GoalSatisfied {
		return directRunNotAcceptedResult(resolvedName, output, runRes, len(steps)), nil
	}
	return &DirectAgentResult{AgentName: resolvedName, Output: output, Steps: len(steps)}, nil
}

// persistPreCancelledDirectAgent records a direct invocation that was already
// cancelled before admission. The task is real durable work evidence, but no
// provider, worker, or side effect is started. The caller receives the exact
// original cancellation after the task and its terminal projections commit;
// a terminalization failure is joined to that cancellation and returned.
func (c *Coordinator) persistPreCancelledDirectAgent(ctx context.Context, agentName, task, model string, cancellation error) error {
	var agentDef *agent.AgentDef
	if c != nil && c.AgentPool() != nil {
		agentDef, _, _ = c.AgentPool().ResolveAgentName(agentName)
	}
	return c.persistPreCancelledDirectAgentWithDef(ctx, agentDef, agentName, task, model, cancellation)
}

func (c *Coordinator) persistPreCancelledDirectAgentWithDef(ctx context.Context, agentDef *agent.AgentDef, agentName, task, model string, cancellation error) error {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return errors.Join(cancellation, errors.New("persist pre-cancelled direct task: task tracker is unavailable"))
	}
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	occurrence := TaskDef{Agent: agentName, Goal: task, Execution: ExecutionContract{RequiresResult: true}}
	occurrence, err := c.canonicalizeTaskOccurrence(occurrence, agentDef, model)
	if err != nil {
		return errors.Join(cancellation, fmt.Errorf("canonicalize pre-cancelled direct task: %w", err))
	}
	occurrence.ModelTopology = []string{occurrence.Model}
	occurrence.ExecutionTopology = []execution.ExecutionTarget{occurrence.ResolvedExecutionTarget}
	spec := TodoSpec{
		RunInputSnapshotID: occurrence.RunInputSnapshotID, RunInputSnapshotHash: occurrence.RunInputSnapshotHash,
		Agent:                occurrence.Agent,
		Desc:                 occurrence.Goal,
		Goal:                 occurrence.Goal,
		Model:                occurrence.Model,
		ModelTopology:        cloneModelTopology(occurrence.ModelTopology),
		ExecutionTarget:      occurrence.ResolvedExecutionTarget,
		ExecutionTopology:    cloneExecutionTopology(occurrence.ExecutionTopology),
		ResultContract:       occurrence.ResultContract.clone(),
		DependencyResultView: occurrence.DependencyResultView.clone(),
		WorkerWorkspace:      occurrence.WorkerWorkspace.clone(),
		ExecutionRoute:       occurrence.ExecutionRoute.clone(),
		Source:               TaskSourceCoordinator,
		ParentID:             "",
		Execution:            cloneExecutionContract(occurrence.Execution),
		SideEffect:           occurrence.SideEffect,
		Recovery:             occurrence.Recovery,
		ReconcileTool:        occurrence.ReconcileTool,
	}
	if err := c.freezeTodoSpecDynamicAuthorization(ctx, occurrence, agentDef, &spec); err != nil {
		return errors.Join(cancellation, fmt.Errorf("freeze pre-cancelled direct task tools: %w", err))
	}
	specs := []TodoSpec{spec}
	if _, err := c.prepareNewTaskExecutionEnvelopes(ctx, []TaskDef{occurrence}, specs, ids, true); err != nil {
		return errors.Join(cancellation, fmt.Errorf("freeze pre-cancelled direct task resource scope: %w", err))
	}
	spec = specs[0]
	if c.hasDurableEventJournal() {
		projection, projectionErr := taskOccurrenceProjectionFromSpec(spec, ids[0])
		if projectionErr != nil {
			return errors.Join(cancellation, fmt.Errorf("admit pre-cancelled direct task: %w", projectionErr))
		}
		if _, err := c.admitTaskOccurrence(ctx, projection, ids[0], 1); err != nil {
			return errors.Join(cancellation, fmt.Errorf("admit pre-cancelled direct task: %w", err))
		}
	}
	items, err := c.CommitTaskCreationResolved(ctx, []TodoSpec{spec}, ids)
	if err != nil {
		return errors.Join(cancellation, fmt.Errorf("persist pre-cancelled direct task: %w", err))
	}
	if len(items) != 1 || items[0] == nil {
		return errors.Join(cancellation, errors.New("persist pre-cancelled direct task: task creation returned no task"))
	}
	if err := c.recordResourceClaimsResolved(ctx, items[0]); err != nil {
		return errors.Join(cancellation, err)
	}
	todoID := items[0].ID
	c.recordNoProgressTasks(1)
	detail := c.FailureDetail(cancellation, FailureSourceContextCanceled)
	terminalizationErr := c.PersistFailureWithClassAndStatusError(agentName, task, todoID, detail, RetryNone, FailureCancelled, TaskError)
	c.reconcileTaskStatusProjection()
	c.report(c.newEvent("error").withAgent(agentName).withMessage(detail).withModel(model).withTodoID(todoID))
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	if terminalizationErr != nil {
		joinedErr := errors.Join(cancellation, terminalizationErr)
		c.recordRunAborted(joinedErr)
		return joinedErr
	}
	c.recordRunAborted(cancellation)
	return cancellation
}

// directAgentTerminalFailure carries the inputs every post-task-creation
// direct-agent failure path needs in order to honor the same terminal-failure
// contract as the team-worker path. All fields are required unless documented
// otherwise; the helper itself fills in duration, event labels, and the
// verification/receipt/artifact evidence so each call site stays a one-liner.
type directAgentTerminalFailure struct {
	todoID         string
	agent          string
	agentDef       *agent.AgentDef
	task           string
	directModel    string
	attemptStarted time.Time
	// roundCancel cancels the registered per-task terminal round; pass nil
	// when the failure occurred before buildDirectAgentTaskContext (agent
	// construction, canonical memory preflight) so the helper does not call
	// a non-existent cancel.
	roundCancel context.CancelFunc
	// steps is the worker step slice available at failure time, used to
	// report accurate token usage in the failure event. May be nil.
	steps []fantasy.StepResult
	// extraReport is appended to the "error" event message so callers can
	// surface failure context the canonical error alone would omit.
	extraReport string
	err         error
}

// finalizeDirectAgentTerminalFailure centralizes the terminal-failure
// reduction for every direct-agent failure that follows CommitTaskCreation +
// CommitTaskTransition. It is the direct-path counterpart of the team-worker
// failure path: round cancel, terminal-round unregister, error execution
// event, persistent task failure, canonical ContextError reducer, status
// reconciliation, and a "error" report event. Once the canonical task has
// transitioned to in_progress, every attributable direct-agent failure must
// reach a terminal state through this helper so the task is never stranded
// in_progress between resume replays. Earlier preflight failures that
// complete before CommitTaskCreation/transition intentionally bypass this
// helper because no canonical task evidence exists to terminalize.
func (c *Coordinator) finalizeDirectAgentTerminalFailure(ctx context.Context, in directAgentTerminalFailure) {
	if c == nil {
		return
	}
	if in.roundCancel != nil {
		in.roundCancel()
	}
	if in.todoID != "" {
		c.unregisterTerminalRound(in.todoID)
	}
	c.recordAttemptUsage(in.todoID, 1, usageFromSteps(in.steps))
	c.PersistFailureWithClass(in.agent, in.task, in.todoID, c.FailureDetail(in.err, FailureSourceDirectAgentFailed), RetryNone, FailureExecution)
	c.recordVerificationFailure(ctx, VerificationFailureInput{
		TodoID:      in.todoID,
		Agent:       in.agentDef,
		Attempt:     1,
		Err:         in.err,
		Verify:      verifyResultForTodo(c, in.todoID),
		ReceiptIDs:  receiptIDsForTodo(c, in.todoID),
		ArtifactIDs: artifactIDsForTodo(c, in.todoID),
	})
	if err := c.reconcileProjectedItems(c.taskTracker.TodoList().Items()); err != nil {
		log.Printf("warning: direct-agent status projection failed: %v", err)
	}
	msg := in.extraReport
	if msg == "" {
		msg = in.err.Error()
	}
	c.report(c.newEvent("error").withAgent(in.agent).withMessage(msg).withModel(in.directModel).withTodoID(in.todoID))
}

// directRunNotAcceptedResult builds the DirectAgentResult for a direct run the
// completion gate did not mark completed (unverified or partial). It carries a
// non-nil Error and ReplanRequired so fast-path/segment callers escalate or
// report the run as not accepted rather than as success.
func directRunNotAcceptedResult(agentName, output string, runRes *RunResult, steps int) *DirectAgentResult {
	reason := "direct agent run was not accepted as completed"
	if runRes != nil && runRes.StopReason != "" {
		reason = string(runRes.StopReason)
	}
	return &DirectAgentResult{
		AgentName:      agentName,
		Output:         output,
		Error:          fmt.Errorf("direct agent run not accepted: %s", reason),
		ReplanRequired: true,
		Steps:          steps,
	}
}

// finalizeDirectRun is the durable run-finalization boundary for direct-agent
// dispatch. It mirrors the coordinator finish path's canonical lifecycle gate:
// a successful direct run seals an evidence manifest, runs acceptance, applies
// the completion gate (confirming/rejecting shared and worker memory
// candidates), and runs typed LTM extraction. An unsuccessful or cancelled
// direct run rejects all run-bound candidates so failed knowledge never
// becomes prompt-visible. It returns the evaluated canonical RunResult so the
// caller can enforce the run outcome (an unverified/partial direct run must
// not be reported as success).
func (c *Coordinator) finalizeDirectRun(ctx context.Context, todoID string, success bool, response string) *RunResult {
	if c == nil || c.session == nil {
		return nil
	}
	if _, finished := c.finalizeWorkflowWrapUp(ctx); finished {
		return c.LastRunResult()
	}
	if errors.Is(context.Cause(ctx), ErrInvocationStalled) {
		success = false
		response = ErrInvocationStalled.Error()
	}
	if !success {
		items := c.taskTracker.TodoList().Items()
		stalled := errors.Is(context.Cause(ctx), ErrInvocationStalled)
		evaluated := EvaluateRunOutcome(RunEvaluationInput{
			UnresolvedTasks: UnresolvedTaskReferences(items),
			Stalled:         stalled,
			Cancelled:       !stalled && errors.Is(context.Cause(ctx), context.Canceled),
			Acceptance:      AcceptanceNotConfigured,
			Response:        response,
			Reason:          "direct agent run did not complete successfully",
			Stats:           SummarizeRunStats(items),
			Metrics:         c.Metrics(),
			GoalMode:        c.GoalMode(),
		})
		return c.requestTerminalResult(ctx, TerminalEntryDirectAgent, "direct_agent_failed", false, &evaluated, nil)
	}
	accRes, accErr := c.runAcceptance(ctx, response)
	if manifestErr := c.finalizeEvidenceManifest(ctx, accRes); manifestErr != nil {
		c.report(c.newEvent("error").withMessage("evidence manifest finalization failed: " + manifestErr.Error()))
	}
	items := c.taskTracker.TodoList().Items()
	acceptanceState := AcceptanceNotConfigured
	if accRes != nil {
		acceptanceState = accRes.State
	}
	if accErr != nil {
		acceptanceState = AcceptanceFailed
	}
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: toTaskReferences(failedTodoItems(items)),
		Acceptance:      acceptanceState,
		Response:        response,
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		GoalMode:        c.GoalMode(),
	})
	evaluated.Acceptance = accRes
	c.lastEvidenceManifestMu.RLock()
	evaluated.EvidenceManifest = c.lastEvidenceManifest
	c.lastEvidenceManifestMu.RUnlock()
	runRes := c.requestTerminalResult(ctx, TerminalEntryDirectAgent, "success_requested", true, &evaluated, accRes)
	return runRes
}

// coordinatorCoreToolNames are the tools the coordinator is permitted to use
// at runtime, regardless of team.yaml. This must include every tool exposed by
// buildOrchestratorTools: the stream authorization gate fails closed.
// The read-only file tools (view/grep/glob/ls) let it consult files directly
// instead of burning a full delegation round asking a worker to cat a document.
var coordinatorCoreToolNames = map[string]bool{
	"agent":          true,
	"ask_user":       true,
	"finish":         true,
	"load_skill":     true,
	"view":           true,
	"grep":           true,
	"glob":           true,
	"ls":             true,
	"team_info":      true,
	"reconcile_task": true,
	"approve_plan":   true,
	"modify_plan":    true,
	"reject_plan":    true,
	// Added only when the team declares an action catalog.
	teamActionListToolName:    true,
	teamActionGetToolName:     true,
	decisionPrimitiveToolName: true,
}

// coordinatorAllowedToolNames is retained for policy tests and static
// validation. Runtime authorization is derived from the concrete tool slice
// for each invocation in runOrchestrator.
func coordinatorAllowedToolNames() []string {
	names := make([]string, 0, len(coordinatorCoreToolNames))
	for name := range coordinatorCoreToolNames {
		names = append(names, name)
	}
	return names
}

func (c *Coordinator) buildOrchestratorTools() []fantasy.AgentTool {
	return c.buildOrchestratorToolsFor(c.GetOrchestratorDef())
}

func (c *Coordinator) buildOrchestratorToolsFor(orchDef *agent.AgentDef) []fantasy.AgentTool {
	var orchTools []fantasy.AgentTool
	if c.forcePlanFirst {
		orchTools = []fantasy.AgentTool{
			c.RunAgentsTool(),
			&finishTool{coordinator: c},
			&loadSkillTool{coordinator: c},
		}
		orchTools = append(orchTools, c.coordinatorTeamActionTools()...)
		for _, t := range c.coreTools {
			name := t.Info().Name
			if name == decisionPrimitiveToolName && !c.coordinatorDecisionPrimitiveGranted() {
				continue
			}
			if (name == "stm_write" || name == "ltm_update") && c.legacyMemoryToolGranted(orchDef, name) {
				orchTools = append(orchTools, t)
				continue
			}
			if coordinatorCoreToolNames[name] {
				orchTools = append(orchTools, t)
			}
		}
		return c.filterDeniedCoordinatorTools(orchTools)
	}
	orchTools = []fantasy.AgentTool{
		c.RunAgentsTool(),
		&finishTool{coordinator: c},
		&approvePlanTool{coordinator: c},
		&modifyPlanTool{coordinator: c},
		&rejectPlanTool{coordinator: c},
		&loadSkillTool{coordinator: c},
	}
	orchTools = append(orchTools, c.coordinatorTeamActionTools()...)
	for _, t := range c.coreTools {
		name := t.Info().Name
		if name == decisionPrimitiveToolName && !c.coordinatorDecisionPrimitiveGranted() {
			continue
		}
		if (name == "stm_write" || name == "ltm_update") && c.legacyMemoryToolGranted(orchDef, name) {
			orchTools = append(orchTools, t)
			continue
		}
		if coordinatorCoreToolNames[name] {
			orchTools = append(orchTools, t)
		}
	}
	// Keep the full executable catalog for the whole Fantasy stream. The
	// central policy gate enforces first-tool ordering, so finish becomes
	// usable after delegation without recreating the model invocation.
	return c.filterDeniedCoordinatorTools(orchTools)
}

func (c *Coordinator) runOrchestrator(ctx context.Context, orchDef *agent.AgentDef, prompt string) (string, []fantasy.StepResult, error) {
	if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
		return summary, nil, nil
	}
	// A coordinator turn is one orchestrator model invocation. Count it here
	// rather than in ExecuteTasks: one turn may delegate multiple batches, or
	// may spend its whole budget reasoning without delegating any task.
	// Continuations and test overrides use this same boundary.
	c.metricsMu.Lock()
	c.turnsSinceCriterionProgress++
	c.metricsMu.Unlock()
	executionAttempt := int(c.executionAttemptSeq.Add(1))
	ctx = context.WithValue(ctx, executionAttemptKey{}, executionAttempt)
	if err := c.compactionRecoveryError(); err != nil {
		return "", nil, err
	}
	if c.runOrchestratorOverride != nil {
		return c.runOrchestratorOverride(ctx, orchDef, prompt)
	}
	coordinatorTimeout := time.Duration(c.session.Config.Timeout) * time.Second * time.Duration(c.session.Config.MaxRounds+1)
	if orchDef.Timeout > 0 {
		coordinatorTimeout = time.Duration(orchDef.Timeout) * time.Second
	}

	orchCtx, cancel := tools.WithInteractiveAwareTimeout(ctx, coordinatorTimeout)
	defer cancel()
	orchCtx = context.WithValue(orchCtx, todoIDKey{}, CoordTodoID)
	orchCtx = context.WithValue(orchCtx, executionAttemptKey{}, executionAttempt)
	orchCtx = withProviderCostContext(orchCtx, providerCostContext{Agent: orchDef.Name, Role: orchDef.Role, Purpose: cost.PurposeCoordinator})
	// The coordinator's built-in tools are always permitted, independent of
	// team.yaml: without this the permission gate denies the forced read-only
	// tools and the coordinator is back to delegating every file read.
	orchTools := c.buildOrchestratorToolsFor(orchDef)
	orchCtx = context.WithValue(orchCtx, tools.AgentToolsAllowedKey, agentToolNames(orchTools))
	if c.unattended {
		orchCtx = context.WithValue(orchCtx, tools.UnattendedKey, true)
		orchCtx = context.WithValue(orchCtx, tools.AskUserChoiceSelectorKey, tools.AskUserChoiceSelector(func(ctx context.Context, question, qtype string, opts []tools.AskUserTUIOption, allowAny bool) (tools.AskUserResponse, error) {
			return c.chooseAskUserResponse(ctx, question, qtype, opts, allowAny)
		}))
	}
	if c.autoApprove {
		orchCtx = context.WithValue(orchCtx, tools.AutoApproveKey, true)
	}

	orchModelID := c.resolveAgentModel(orchDef, "")
	orchCtx = context.WithValue(orchCtx, modelKey{}, orchModelID)
	if c.providerManager == nil {
		return "", nil, fmt.Errorf("provider manager unavailable")
	}
	c.conversationHistoryMu.Lock()
	historySnapshot := make([]fantasy.Message, len(c.conversationHistory))
	copy(historySnapshot, c.conversationHistory)
	c.conversationHistoryMu.Unlock()
	// Keep the full tool set attached to the agent so the runtime retains its
	// normal authorization contract. PrepareStep may project the model-visible
	// set for an oversized request, and restores the full set when a later
	// request fits; the source tool definitions are never mutated.
	orchCtx, orchInvocation, err := c.resolveProviderBoundInvocationContext(orchCtx, orchModelID, orchDef)
	if err != nil {
		return "", nil, fmt.Errorf("resolve coordinator provider context: %w", err)
	}
	if agent.MessagesHaveMedia(historySnapshot) {
		metadata, _ := invocationMetadataFromContext(orchCtx)
		metadata.RunID, metadata.TaskID, metadata.AgentName, metadata.AgentRole = c.executionRunID, CoordTodoID, orchDef.Name, orchDef.Role
		metadata.Attempt, metadata.Purpose, metadata.ModelExecutionID = executionAttempt, "coordinator", ""
		orchCtx = withInvocationMetadata(orchCtx, metadata)
		orchCtx, err = c.withCoordinatorReferenceMetadata(orchCtx, orchInvocation.AdmissionContext)
		if err != nil {
			return "", nil, err
		}
		copy := *orchDef
		copy.System += coordinatorImageMetadataGuide
		orchDef = &copy
	}
	gatedBackend, executionTarget, backendErr := c.gatedAgentBackendForModel(orchModelID)
	if backendErr != nil {
		return "", nil, fmt.Errorf("resolve coordinator execution backend: %w", backendErr)
	}
	preflightPrompt := prompt
	if coordinatorMediaPromptCommitted(orchCtx, prompt, historySnapshot) {
		preflightPrompt = ""
	}
	preflight := newCoordinatorRequestPreflightWithAdmission(orchModelID, preflightPrompt, orchDef.System, orchTools, orchInvocation.AdmissionContext)
	if c.phaseWorkflow != nil && c.phaseWorkflow.Enabled() {
		preflight.refreshSystem = c.refreshWorkflowPrompt
	}
	orchCtx = withCoordinatorRequestPreflight(orchCtx, preflight)
	orchCtx = c.withCoordinatorDiagnosticIdentity(orchCtx)
	provider, providerErr := gatedBackend.AgentProvider(orchCtx, executionTarget)
	if providerErr != nil {
		return "", nil, fmt.Errorf("admit coordinator provider access: %w", providerErr)
	}
	orch, err := c.createGatedAgent(orchCtx, provider, agent.AgentConfig{
		AdmissionContext:  orchInvocation.AdmissionContext,
		Def:               orchDef,
		TeamConfig:        &c.session.Config,
		WorkDir:           c.projectDir,
		MaxSteps:          c.stepBudget(orchDef, agent.DefaultCoordinatorMaxSteps),
		InvocationModelID: orchModelID,
	}, orchTools)
	if err != nil {
		return "", nil, fmt.Errorf("failed to create coordinator: %w", err)
	}

	return c.runAgentWithStatusAndHistory(orchCtx, orch, orchDef.Name, prompt, historySnapshot, &taskTiming{})
}

// runOrchestratorWithNoProgressGuard checks a restored continuation budget
// before dispatching the next model turn. This is essential after a restart:
// persisted counters must not be allowed to overshoot once more before the
// normal ensureFinished boundary gets a chance to enforce them.
func (c *Coordinator) runOrchestratorWithNoProgressGuard(ctx context.Context, orchDef *agent.AgentDef, prompt string) (string, []fantasy.StepResult, error) {
	if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
		return summary, nil, nil
	}
	if stopped, reason := c.enforceNoProgressBudget(); stopped {
		if summary := c.summaryFromTodos(fmt.Errorf("%s", reason)); summary != "" {
			return summary, nil, nil
		}
		if last := c.LastRunResult(); last != nil && last.Response != "" {
			return last.Response, nil, nil
		}
		return fmt.Sprintf("Run stopped before another coordinator turn: %s", reason), nil, nil
	}
	return c.runOrchestrator(ctx, orchDef, prompt)
}

// ensureFinished forces one wrap-up turn when the orchestrator stream ended
// without the finish tool — typically the per-turn step cap ran out
// mid-coordination. Without this the last narration text is silently returned
// as the "final" answer and tool results delivered on the final step are never
// read (a real run once idled ~10h this way, with the TUI showing "waiting for
// reboot" while the verifier had already reported success).
//
// The original steps are appended to history here so the wrap-up turn can see
// them; on success only the wrap-up steps are returned so the caller's
// saveHistoryAndSession does not append the originals twice.
func (c *Coordinator) ensureFinished(ctx context.Context, orchDef *agent.AgentDef, result string, steps []fantasy.StepResult) (string, []fantasy.StepResult, error) {
	if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
		return summary, steps, nil
	}
	if c.finishCalled.Load() || ctx.Err() != nil {
		return result, steps, nil
	}
	if report, handled, err := c.finalizeCompletedWorksetReport(ctx); handled {
		return report, steps, err
	}
	if c.terminalUnresolvedRun() {
		// A terminal worker disposition is evidence, not a request for an
		// additional coordinator model turn. In particular, do not give a
		// coordinator whose available tools were intentionally restricted an
		// opportunity to call a denied finish, team_info, or agent tool while
		// trying to summarize the already-terminal run.
		return c.finalizeTerminalUnresolvedRun(ctx), steps, nil
	}
	if c.noProgressStopPending() {
		// A task-boundary hard stop may arrive here through the coordinator's
		// error path. Preserve its partial result and never spend a recovery
		// LLM turn after the no-progress budget has been exhausted.
		if summary := c.summaryFromTodos(fmt.Errorf("no-progress budget exhausted")); summary != "" {
			result = summary
		}
		return result, steps, nil
	}
	return c.continueCoordinatorUntilFinished(ctx, orchDef, result, steps)
}

// continueCoordinatorUntilFinished owns the bounded continuation and final
// summary turns after ensureFinished has checked the initial stop conditions.
func (c *Coordinator) continueCoordinatorUntilFinished(ctx context.Context, orchDef *agent.AgentDef, result string, steps []fantasy.StepResult) (string, []fantasy.StepResult, error) {
	maxContinuationTurns := 5
	if c.session != nil && c.session.Config.MaxCoordinatorTurns > 0 {
		maxContinuationTurns = c.session.Config.MaxCoordinatorTurns
	}
	continuationTurns := 0
	continuationReason := ""
	budgetStopped := false
	noProgressStopped := false
	continuationInterrupted := false
	for turn := 1; turn <= maxContinuationTurns; turn++ {
		if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
			return summary, steps, nil
		}
		if c.finishCalled.Load() || ctx.Err() != nil {
			break
		}
		if exceeded, reason := c.budgetExceeded(); exceeded {
			c.report(c.newEvent("budget_exceeded").withMessage(reason))
			continuationReason = reason
			budgetStopped = true
			break
		}
		// No-progress budget enforcement at the turn boundary (§8.1, WP-12).
		// Each continuation turn is a coordinator turn; check the counters
		// before running another orchestrator turn.
		// The first no-progress boundary already requested a replan. Allow
		// exactly one continuation turn to respond to it; the post-turn check
		// below escalates if no criterion advanced. Other boundaries are checked
		// before dispatch as usual.
		if !c.noProgressReplanPending() {
			if stopped, stopReason := c.enforceNoProgressBudget(); stopped {
				continuationReason = stopReason
				budgetStopped = true
				noProgressStopped = true
				break
			}
		}
		continuationTurns = turn
		c.saveContinuationCheckpoint(turn, maxContinuationTurns, "step_limit", "pending")
		c.report(c.newEvent("coordinator_continuation").withMessage(fmt.Sprintf("step limit reached (continuation turn %d/%d); continuing automatically", turn, maxContinuationTurns)).withTodoID(CoordTodoID))
		c.saveHistoryAndSession(ctx, steps)

		contPrompt := "The step limit for the previous turn was reached. Please continue coordinating and executing the tasks required to satisfy the user's request. When complete, call finish."
		wrapResult, wrapSteps, err := c.runOrchestrator(ctx, orchDef, contPrompt)
		if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
			return summary, wrapSteps, nil
		}
		if err != nil || strings.TrimSpace(wrapResult) == "" {
			continuationReason = "continuation turn returned no result"
			if err != nil {
				continuationReason = fmt.Sprintf("continuation turn failed: %v", err)
			}
			continuationInterrupted = true
			break
		}
		result = wrapResult
		steps = wrapSteps
		if !c.finishCalled.Load() {
			if stopped, stopReason := c.enforceNoProgressBudget(); stopped {
				continuationReason = stopReason
				budgetStopped = true
				noProgressStopped = true
				break
			}
		}
	}

	if report, handled, err := c.finalizeCompletedWorksetReport(ctx); handled {
		return report, steps, err
	}
	if continuationInterrupted && c.canResumeInterruptedWorkflow() {
		// A coordinator continuation can end because its provider stalls or
		// returns no result. The current workflow phase and completed task
		// receipts are durable state, so this is a resumable interruption—not
		// permission to force finish or run acceptance against an incomplete
		// workflow.
		result = c.recordInterruptedContinuation(continuationTurns, maxContinuationTurns, continuationReason, result)
		return result, steps, nil
	}

	if noProgressStopped {
		// No-progress enforcement is a hard stop: do not spend another LLM
		// turn after the budget has been exhausted. Return the deterministic
		// completed-task summary when one is available.
		if summary := c.summaryFromTodos(fmt.Errorf("%s", continuationReason)); summary != "" {
			result = summary
		}
	} else if !c.finishCalled.Load() && ctx.Err() == nil {
		c.report(c.newEvent("wrap_up_phase").withMessage("coordinator stopped without calling finish after continuation turns; forcing final summary").withTodoID(CoordTodoID))
		c.saveHistoryAndSession(ctx, steps)
		wrapResult, wrapSteps, err := c.runOrchestrator(ctx, orchDef, stepLimitWrapUpPrompt)
		if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
			return summary, wrapSteps, nil
		}
		if err == nil && strings.TrimSpace(wrapResult) != "" {
			result = wrapResult
			steps = wrapSteps
		}
		if !c.finishCalled.Load() {
			if stopped, stopReason := c.enforceNoProgressBudget(); stopped {
				continuationReason = stopReason
				budgetStopped = true
			}
		}
	}
	if report, handled, err := c.finalizeCompletedWorksetReport(ctx); handled {
		return report, steps, err
	}
	result, continuationReason, reportErr := c.prepareCoordinatorEOF(ctx, result, continuationReason)

	if c.LastRunResult() == nil {
		items := c.taskTracker.TodoList().Items()
		var accRes *AcceptanceResult
		var accErr error
		if reportErr != nil {
			accRes = &AcceptanceResult{State: AcceptanceFailed, Errors: []string{result}}
		} else {
			result = cmp.Or(c.verifiedWorksetFailureResponse(ctx, continuationReason, items), result)
			accRes, accErr = c.runAcceptance(ctx, strings.TrimPrefix(result, "FINISHED:"))
		}
		if manifestErr := c.finalizeEvidenceManifest(ctx, accRes); manifestErr != nil {
			c.report(c.newEvent("error").withMessage("evidence manifest finalization failed: " + manifestErr.Error()))
		}
		failedTasks := failedTodoItems(items)
		unresolvedPending := pendingTodoItems(items)
		allUnresolved := append(failedTasks, unresolvedPending...)
		acceptanceState := AcceptanceNotConfigured
		if accRes != nil {
			acceptanceState = accRes.State
		}
		if accErr != nil {
			acceptanceState = AcceptanceFailed
		}
		unresolved := toTaskReferences(allUnresolved)
		if ctx.Err() == nil {
			planUnresolved, err := c.unresolvedPlanSteps(ctx)
			if err != nil {
				planUnresolved = []TaskReference{{ID: parsedPlanParserTask, Status: string(TaskBlocked), Error: err.Error()}}
			}
			unresolved = append(unresolved, planUnresolved...)
		}
		evaluated := EvaluateRunOutcome(RunEvaluationInput{
			UnresolvedTasks: unresolved,
			Acceptance:      acceptanceState,
			BudgetExceeded:  budgetStopped,
			Cancelled:       ctx.Err() == context.Canceled,
			Response:        strings.TrimPrefix(result, "FINISHED:"),
			Reason:          continuationReason,
			Stats:           SummarizeRunStats(items),
			Metrics:         c.Metrics(),
			GoalMode:        c.GoalMode(),
		})
		evaluated.Acceptance = accRes
		c.lastEvidenceManifestMu.RLock()
		evaluated.EvidenceManifest = c.lastEvidenceManifest
		c.lastEvidenceManifestMu.RUnlock()
		progress := c.noProgressCounters()
		evaluated.Continuation = &ContinuationInfo{TurnCount: continuationTurns, MaxTurns: maxContinuationTurns, Reason: continuationReason, NoProgress: &progress, NoProgressReplanPending: c.noProgressReplanPending()}
		// The finalizer owns the elected business pointer. Do not copy its return
		// value back into this stack object and project that clone as LastRunResult;
		// continuation metadata must be part of the immutable snapshot before the
		// event-first commit.
		entryPoint := TerminalEntryCoordinatorEOF
		cause := "success_requested"
		canContinue := true
		if ctx.Err() != nil {
			entryPoint = TerminalEntrySignal
			cause = "cancelled"
			canContinue = false
		} else if budgetStopped {
			entryPoint = TerminalEntryBudgetStop
			cause = "budget"
			canContinue = false
		}
		c.requestTerminalResult(ctx, entryPoint, cause, canContinue, &evaluated, accRes)
	}
	if continuationTurns > 0 {
		status := "completed"
		if continuationInterrupted || ctx.Err() != nil || !c.finishCalled.Load() {
			status = "aborted"
		}
		c.saveContinuationCheckpoint(continuationTurns, maxContinuationTurns, continuationReason, status)
	}

	return result, steps, nil
}

// prepareCoordinatorEOF selects the final response when the coordinator returns
// without calling finish. A declared final report remains authoritative here.
func (c *Coordinator) prepareCoordinatorEOF(ctx context.Context, result, reason string) (string, string, error) {
	if c.LastRunResult() != nil || ctx.Err() != nil {
		return result, reason, nil
	}
	report, configured, err := c.renderedContractFinalReport(ctx)
	if err != nil {
		diagnostic := "Final report unavailable: " + utils.RedactSecrets(err.Error())
		return diagnostic, diagnostic, err
	}
	if configured {
		result = report + c.runInputResolutionNotice()
	}
	if c.canDeterministicallyFinishCompletedTasks(ctx) {
		// All delegated tasks have reached a successful terminal state. Finish
		// from durable results when the model has no remaining work to dispatch.
		rejection := c.finishRejectionSnapshot()
		if !configured {
			result = c.completedTasksSummary(rejection)
		}
		reason = deterministicFinishReason(rejection)
		c.finishCalled.Store(true)
		c.report(c.newEvent("wrap_up_phase").withMessage(reason).withTodoID(CoordTodoID))
	}
	return result, reason, nil
}

func (c *Coordinator) allTasksCompletedSuccessfully() bool {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return false
	}
	items := c.taskTracker.TodoList().Items()
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if item == nil || (item.Status != TaskDone && item.Status != TaskSkipped) {
			return false
		}
	}
	return true
}

// canDeterministicallyFinishCompletedTasks permits the narrow provider-
// compatibility completion path only when all durable worker state already
// proves successful completion. It deliberately excludes failures, blocks,
// and in-flight work so those cases retain the normal fail-closed outcome.
func (c *Coordinator) canDeterministicallyFinishCompletedTasks(ctx context.Context) bool {
	if c == nil || c.finishCalled.Load() || ctx.Err() != nil || !c.allTasksCompletedSuccessfully() {
		return false
	}
	if unresolved, err := c.unresolvedPlanSteps(ctx); err != nil || len(unresolved) != 0 {
		return false
	}
	return c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() || c.phaseWorkflow.verificationSatisfied()
}

func (c *Coordinator) completedTasksSummary(rejection finishRejection) string {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(completedTasksSummaryHeader(rejection))
	for _, item := range c.taskTracker.TodoList().Items() {
		if item == nil || item.Status != TaskDone {
			continue
		}
		fmt.Fprintf(&b, "\n### %s: %s\n%s\n", item.Agent, item.Desc, utils.TruncateRunes(item.Output, summaryMaxRunes))
	}
	b.WriteString(c.runInputResolutionNotice())
	return b.String()
}

// canResumeInterruptedWorkflow reports whether a provider interruption can
// safely leave the runtime workflow open for a later coordinator invocation.
// Non-workflow teams retain their established forced-summary behavior.
func (c *Coordinator) canResumeInterruptedWorkflow() bool {
	if c == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() {
		return false
	}
	switch c.phaseWorkflow.State() {
	case PhaseDone, PhaseFailed:
		return false
	default:
		return true
	}
}

// recordInterruptedContinuation preserves a failed coordinator continuation as
// a resumable partial run. It intentionally does not run acceptance or alter
// workflow/task state: the next invocation resumes from the durable phase
// checkpoint instead of treating this provider interruption as a finish.
func (c *Coordinator) recordInterruptedContinuation(turn, maxTurns int, reason, result string) string {
	if summary := c.summaryFromTodos(errors.New(reason)); summary != "" {
		result = summary
	}
	items := []*TodoItem(nil)
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		items = c.taskTracker.TodoList().Items()
	}
	progress := c.noProgressCounters()
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks:        toTaskReferences(pendingTodoItems(items)),
		CoordinatorInterrupted: true,
		Response:               result,
		Reason:                 reason,
		Stats:                  SummarizeRunStats(items),
		Metrics:                c.Metrics(),
		GoalMode:               c.GoalMode(),
	})
	// EvaluateRunOutcome supplies a default acceptance placeholder. No
	// acceptance command ran on this resumable path, so omit it rather than
	// claiming the workflow has no acceptance contract.
	evaluated.Acceptance = nil
	evaluated.Continuation = &ContinuationInfo{
		TurnCount:  turn,
		MaxTurns:   maxTurns,
		Reason:     reason,
		NoProgress: &progress,
	}
	c.requestTerminalResult(context.Background(), TerminalEntryTurnLimit, "turn_limit", false, &evaluated, nil)
	c.saveContinuationCheckpoint(turn, maxTurns, reason, "aborted")
	c.continuationInterrupted.Store(true)
	return result
}

// attemptWrapUpRecovery converts a mid-run coordinator failure into a final
// summary when wrap-up was already pending (max rounds or budget exceeded).
// The limits only ask the model to call finish via a tool error; a model that
// keeps delegating instead gets aborted, which previously turned a budget
// limit into a hard run failure with no output. This backstop runs one
// constrained summary turn, and if even that fails, assembles a deterministic
// summary from completed task outputs so the run never ends empty-handed.
func (c *Coordinator) attemptWrapUpRecovery(ctx context.Context, orchDef *agent.AgentDef, runErr error) (string, []fantasy.StepResult, bool) {
	if summary, finished := c.finalizeWorkflowWrapUp(ctx); finished {
		return summary, nil, true
	}
	if !c.IsWrapUp() || ctx.Err() != nil {
		return "", nil, false
	}
	if c.terminalUnresolvedRun() {
		// Do not convert a terminal worker result (or the coordinator-tool
		// boundary it produces) into a summary-model turn. The deterministic
		// result below preserves the failed task IDs and produces a nonzero run
		// outcome without exposing any more coordinator tools.
		return c.finalizeTerminalUnresolvedRun(ctx), nil, true
	}
	if errors.Is(runErr, errCoordinatorPolicyRepairExhausted) {
		return c.finalizeCoordinatorPolicyRepairRun(), nil, true
	}
	if c.noProgressStopPending() {
		// ExecuteTasks surfaces a no-progress hard stop as an error while the
		// coordinator is already in wrap-up, and tool_policy_gate wraps that
		// error as errCoordinatorToolFailure just like any other coordinator
		// tool error. This check must come before the generic
		// errCoordinatorToolFailure short-circuit below: stopForNoProgress
		// already computed and saved the correct partial/budget-exceeded
		// outcome, and if the generic check ran first it would discard that
		// outcome and reclassify the run as a hard failure instead. Return
		// the existing partial evidence without invoking another model turn.
		if summary := c.summaryFromTodos(runErr); summary != "" {
			return summary, nil, true
		}
		if last := c.LastRunResult(); last != nil {
			return last.Response, nil, true
		}
		return "no-progress budget exhausted; no further LLM turn is permitted", nil, true
	}
	// Direct coordinator tool failures are a terminal boundary. In particular,
	// do not convert one into another model turn merely because the error
	// occurred during wrap-up; that would let the coordinator act after an
	// unavailable or failed tool call.
	if errors.Is(runErr, errCoordinatorToolFailure) {
		return "", nil, false
	}
	c.report(c.newEvent("wrap_up_phase").withMessage(fmt.Sprintf("coordinator stopped before finishing (%v); forcing a final summary turn", runErr)).withTodoID(CoordTodoID))
	result, steps, err := c.runOrchestrator(ctx, orchDef, wrapUpPromptTemplate)
	if err == nil && strings.TrimSpace(result) != "" {
		if !c.finishCalled.Load() {
			if stopped, stopReason := c.enforceNoProgressBudget(); stopped {
				if summary := c.summaryFromTodos(fmt.Errorf("%s", stopReason)); summary != "" {
					return summary, nil, true
				}
				return result, steps, true
			}
		}
		return strings.TrimPrefix(result, "FINISHED:"), steps, true
	}
	summary := c.summaryFromTodos(runErr)
	if summary == "" {
		return "", nil, false
	}
	return summary, nil, true
}

// terminalUnresolvedRun reports the narrow condition in which the coordinator
// must stop using its model entirely: a run has entered wrap-up and still has
// a failed, blocked, or protocol-incomplete task. It deliberately does not
// apply to ordinary retryable failures, acceptance recovery, or successful
// runs. Those paths retain their existing coordinator behavior.
func (c *Coordinator) terminalUnresolvedRun() bool {
	if c == nil || !c.IsWrapUp() || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return false
	}
	return len(failedTodoItems(c.taskTracker.TodoList().Items())) > 0
}

// finalizeTerminalUnresolvedRun creates an LLM-free, canonical failure result
// for a terminal unresolved worker state. It is safe to call from both the
// agent-tool path and finalization paths; each call derives the same result
// from durable todo state and never runs acceptance or another coordinator
// turn.
func (c *Coordinator) finalizeTerminalUnresolvedRun(ctx context.Context) string {
	const reason = "terminal unresolved worker task; coordinator continuation disabled"
	if c == nil {
		return reason
	}
	items := []*TodoItem(nil)
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		items = c.taskTracker.TodoList().Items()
	}
	summary := c.failedWorkflowResponse(ctx, reason, items)
	if summary == "" {
		summary = reason
	}
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: UnresolvedTaskReferences(items),
		Acceptance:      AcceptanceNotConfigured,
		Response:        summary,
		Reason:          reason,
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		GoalMode:        c.GoalMode(),
	})
	c.requestTerminalResult(context.Background(), TerminalEntryWorkerHardStop, "unresolved_work", false, &evaluated, nil)
	c.SetCurrentStage("terminal_unresolved")
	return summary
}

// summaryFromTodos builds an LLM-free run summary from the todo list. Used as
// the last-resort wrap-up when the coordinator model cannot produce one.
func (c *Coordinator) summaryFromTodos(runErr error) string {
	if c == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return ""
	}
	items := c.taskTracker.TodoList().Items()
	if len(items) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The run stopped early (%v). Results of completed tasks:\n", runErr)
	done := 0
	failed := 0
	for _, item := range items {
		switch item.Status {
		case TaskDone:
			done++
			fmt.Fprintf(&b, "\n### %s: %s\n%s\n", item.Agent, item.Desc, utils.TruncateRunes(item.Output, summaryMaxRunes))
		case TaskError, TaskBlocked, TaskProtocolIncomplete:
			failed++
			fmt.Fprintf(&b, "\n### %s: %s\nFAILED: %s\n", item.Agent, item.Desc, FailureDisplayText(item))
		}
	}
	if done == 0 && failed == 0 {
		return ""
	}
	return b.String()
}

// recordRunAborted persists an honest trace of a run that died before
// producing a final answer: a session entry (so chat_history.md and a later
// `continue` show what happened instead of a user message with no reply) and
// a coordinator status line naming the abort. A real aborted run left
// nothing — the next session had no idea the previous one ended mid-flight.
func (c *Coordinator) recordRunAborted(runErr error) {
	reason := "run ended before completion"
	exitCode := 1
	switch {
	case errors.Is(runErr, ErrInvocationStalled):
		reason = "run aborted (invocation stalled)"
		exitCode = 124
	case errors.Is(runErr, context.Canceled):
		reason = "run aborted (cancelled by user)"
		exitCode = 130
	case errors.Is(runErr, context.DeadlineExceeded):
		reason = "run aborted (coordinator timeout)"
		exitCode = 124
	}
	items := []*TodoItem(nil)
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		items = c.taskTracker.TodoList().Items()
	}
	unresolved := append(failedTodoItems(items), pendingTodoItems(items)...)
	response := fmt.Sprintf("%s: %v", reason, runErr)
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: toTaskReferences(unresolved),
		Stalled:         errors.Is(runErr, ErrInvocationStalled),
		Cancelled:       errors.Is(runErr, context.Canceled),
		RunFailed:       !errors.Is(runErr, context.Canceled),
		ExitCode:        exitCode,
		Response:        response,
		Reason:          reason,
		Stats:           SummarizeRunStats(items),
		Metrics:         c.Metrics(),
		GoalMode:        c.GoalMode(),
	})
	entryPoint := TerminalEntryProviderFailure
	cause := "provider_failure"
	if errors.Is(runErr, ErrInvocationStalled) || errors.Is(runErr, context.DeadlineExceeded) {
		entryPoint = TerminalEntryWatchdog
		cause = "watchdog"
	} else if errors.Is(runErr, context.Canceled) {
		entryPoint = TerminalEntrySignal
		cause = "cancelled"
	} else if errors.Is(runErr, errWorksetReportDelivery) {
		entryPoint = TerminalEntryFinishTool
		cause = "workset_report_delivery_failed"
	}
	c.requestTerminalResult(context.Background(), entryPoint, cause, false, &evaluated, nil)
	checkpoint := c.ContinuationCheckpoint()
	if checkpoint == nil {
		c.saveContinuationCheckpoint(0, 0, reason, "aborted")
	} else {
		c.saveContinuationCheckpoint(checkpoint.TurnCount, checkpoint.MaxTurns, reason, "aborted")
	}

	if c.TerminalLifecycleConfirmed() {
		if err := c.reconcileProjectedStatusesWithDetail(AgentStatusError, fmt.Sprintf("%s; error=%v", reason, runErr)); err != nil {
			log.Printf("warning: aborted-run status projection failed: %v", err)
		}
	} else {
		// The terminal event was not confirmed. Recovery state is the only
		// allowed durable advancement; do not write status or session answer
		// projections that could make an uncommitted run appear complete.
		return
	}

	if c.sessionData == nil {
		return
	}
	entry := fmt.Sprintf("[%s: %v]", reason, runErr)
	if summary := c.summaryFromTodos(runErr); summary != "" {
		entry += "\n\n" + summary
	}
	c.addSessionAssistantMessage(entry)
	c.persistSessionRounds()
}

func (c *Coordinator) finalizeRemainingTasks(causes ...error) {
	items := c.taskTracker.TodoList().Items()
	var cause error
	if len(causes) > 0 {
		cause = causes[0]
	}
	cancelled := errors.Is(cause, context.Canceled)
	activeDetail := "coordinator ended unexpectedly"
	pendingDetail := "skipped_due_to_run_termination"
	if cancelled {
		activeDetail = c.FailureDetail(context.Canceled, FailureSourceContextCanceled)
		pendingDetail = "skipped_due_to_cancellation"
		if c.IsWrapUp() {
			pendingDetail = "skipped_due_to_operator_wrap_up"
		}
	}
	changed := false
	for _, item := range items {
		switch item.Status {
		case TaskInProgress, TaskPaused, TaskVerifying, TaskProtocolIncomplete:
			if CollectionOutputRepairLimit(item) != 0 {
				// A run that ends before an authorized collector correction
				// keeps its grant and any sealed response for the same
				// explicit repair to continue.
				continue
			}
			failureClass := FailureExecution
			if cancelled {
				failureClass = FailureCancelled
			}
			c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, activeDetail, RetryNone, failureClass, TaskError)
			changed = true
		case TaskPending:
			if err := c.commitTaskTransitionFromCurrent(context.Background(), item.ID, TaskSkipped, pendingDetail, "", nil); err == nil {
				changed = true
			}
		}
	}
	if changed {
		c.reconcileTaskStatusProjection()
		c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	}
}

// finalizeNormalCompletion marks tasks that are still pending as skipped when
// the coordinator finishes successfully. Tasks in progress should not exist at
// this point since ExecuteTasks waits for all goroutines. Do not mark them done
// defensively: that would turn an incomplete task into a false success.
func (c *Coordinator) finalizeNormalCompletion() {
	// A sealed run owns an immutable task/evidence snapshot. EOF fallback may
	// have finalized a partial run while tasks remain pending for resume; never
	// append skips or errors after run_finished or change that checkpoint.
	c.terminalLifecycleMu.Lock()
	sealed := c.terminalLifecycleRunID != "" && c.terminalLifecycleState == terminalLifecycleCommitted
	c.terminalLifecycleMu.Unlock()
	if sealed {
		c.reconcileProjectedStatuses(AgentStatusIdle)
		return
	}
	if c.workflowDispatchDraining() {
		c.reconcileProjectedStatuses(AgentStatusIdle)
		return
	}
	items := c.taskTracker.TodoList().Items()
	changed := false
	for _, item := range items {
		switch item.Status {
		case TaskPending:
			if err := c.commitTaskTransitionFromCurrent(context.Background(), item.ID, TaskSkipped, "", "", nil); err == nil {
				changed = true
			}
		case TaskInProgress, TaskPaused, TaskVerifying, TaskProtocolIncomplete:
			if CollectionOutputRepairLimit(item) != 0 {
				// An ordinary resume cannot continue the authorized correction;
				// leave it unresolved for the explicit repair that can.
				continue
			}
			c.PersistFailureWithClassAndStatus(item.Agent, item.Desc, item.ID, "coordinator finished before task completed", RetryNone, FailureExecution, TaskError)
			changed = true
		}
	}
	if changed {
		c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	}

	// Rebuild projections from canonical task/session state. This also repairs
	// stale files left by a retry, cancellation, or restored interrupted run.
	c.reconcileProjectedStatuses(AgentStatusIdle)
}

func (c *Coordinator) emitThinkSkills(matched []*skill.SkillDef) {
	if len(matched) == 0 {
		c.report(c.newEvent("think_skills").withMessage("no skills selected by the structured resolver"))
		return
	}
	names := make([]string, len(matched))
	for i, s := range matched {
		names[i] = s.Name
	}
	c.report(c.newEvent("think_skills").withMessage(fmt.Sprintf("matched %d skills: %s", len(matched), strings.Join(names, ", "))))
	for _, s := range matched {
		c.report(c.newEvent("think_skill_detail").withAgent(s.Name).withMessage(s.Description))
	}
}

func (c *Coordinator) emitThinkAgents() {
	workers := c.uniqueWorkerDefs()
	var b strings.Builder
	fmt.Fprintf(&b, "available agents (%d): ", len(workers))
	for _, def := range workers {
		fmt.Fprintf(&b, "%s(%s), ", def.Name, def.Description)
	}
	msg := strings.TrimSuffix(b.String(), ", ")
	c.report(c.newEvent("think_agents").withMessage(msg))
}

func (c *Coordinator) emitThinkPrompt(systemPrompt string) {
	n := utf8.RuneCountInString(systemPrompt)
	c.report(c.newEvent("think_prompt").withMessage(fmt.Sprintf("system prompt assembled (%d chars)", n)))

	dumpPath := filepath.Join(c.session.Workspace, "think-prompt.md")
	if err := os.WriteFile(dumpPath, []byte(utils.RedactSecrets(systemPrompt)), 0o644); err == nil {
		c.report(c.newEvent("think_prompt_dump").withMessage("saved to " + dumpPath))
	}
}

func (c *Coordinator) emitThinkDelegation(agent, task, model string) {
	msg := fmt.Sprintf("delegating → %s ← %q [model: %s]", agent, task, model)
	c.report(c.newEvent("think_delegation").withAgent(agent).withMessage(msg))
}

func (c *Coordinator) emitThinkSidecar(action, detail string) {
	msg := fmt.Sprintf("%s: %s", action, detail)
	c.report(c.newEvent("think_sidecar").withMessage(msg))
}

func (c *Coordinator) buildSystemPrompt(ctx context.Context, orchDef *agent.AgentDef, prompt string, isContinuation bool) (string, error) {
	prompt = utils.RedactSecrets(prompt)
	var systemPrompt string
	if orchDef != nil {
		systemPrompt = utils.RedactSecrets(c.expandOrchestratorTemplate(orchDef.System))
	}
	if systemPrompt == "" {
		systemPrompt = c.expandOrchestratorTemplate(defaultOrchestratorSystem)
	}
	systemPrompt = c.filterDeniedPromptLines(systemPrompt)

	// Capture prompt-component texts for the §5.4 context budget breakdown.
	// coreText holds the orchestrator's own instructions (+ skills + reminder);
	// projectText and memoryText are tracked separately so the report can
	// attribute tokens to each context subsystem rather than one opaque blob.
	var coreText, projectText, memoryText strings.Builder
	coreText.WriteString(systemPrompt)

	var matchedSkills []*skill.SkillDef
	if isContinuation {
		matchedSkills = c.getAutoLoadedSkills()
		if c.autoSkillsEnabled && prompt != "" {
			matchedSkills = c.matchSkillsWithSidecar(ctx, prompt)
			c.setAutoLoadedSkills(matchedSkills)
		}
	} else {
		matchedSkills = c.matchSkillsWithSidecar(ctx, prompt)
		c.setAutoLoadedSkills(matchedSkills)
	}

	c.computeWorkerSummaries(ctx)

	if c.think && !isContinuation {
		c.emitThinkSkills(matchedSkills)
	}

	orchPrompt := c.BuildOrchestratorPrompt(matchedSkills...)
	systemPrompt += "\n\n" + orchPrompt
	coreText.WriteString("\n\n" + orchPrompt)

	if c.think && !isContinuation {
		c.emitThinkAgents()
	}

	// A fresh exact-initial phase has no canonical task result yet. --new may
	// retain STM/LTM/history archives for later learning, but those records
	// cannot decide whether this run reached a later phase. Keep every
	// historical source out of the coordinator's first-turn context until the
	// initial batch is accepted; the phase prompt and narrowed agent schema are
	// then the sole normative dispatch inputs.
	allowHistoricalMemory := !c.historicalMemoryDisabled() && !c.initialContextWithheld()
	// Canonical context never carries the prior session's archive, so a fresh
	// session with learning on reads it while the archive stays withheld.
	allowCanonicalMemory := !c.canonicalMemoryDisabled() && !c.initialContextWithheld()
	var contextSummary string
	if !isContinuation && allowHistoricalMemory && c.sessionData != nil && len(c.sessionData.Entries) > 1 && len(c.conversationHistory) == 0 {
		contextSummary = c.sessionData.ContextSummary()
	}

	var modelSpec ModelContextSpec
	if orchDef != nil {
		modelID := c.resolveAgentModel(orchDef, "")
		modelSpec = c.modelContextSpecForInvocation(ctx, modelID, orchDef)
	}

	contextRequest := c.newCoordinatorContextRequest(prompt, isContinuation, c.totalRounds()+1)
	sources, err := c.coordinatorMemorySources(ctx, contextRequest, allowHistoricalMemory, allowCanonicalMemory)
	if err != nil {
		return "", err
	}
	routeDecisions := sources.routeDecisions
	coordInput := CoordinatorContextInput{
		Request:                contextRequest,
		Goal:                   prompt,
		SessionContext:         contextSummary,
		RawSTM:                 sources.rawSTM,
		RawLTM:                 sources.rawLTM,
		CanonicalMemory:        sources.canonical,
		SidecarCompacter:       c.AgentPool().Sidecar(),
		ModelContext:           modelSpec,
		Role:                   "coordinator",
		IsContinuation:         isContinuation,
		DisableMemory:          !allowHistoricalMemory,
		DisableCanonicalMemory: !allowCanonicalMemory,
		ProjectContext:         utils.RedactSecrets(c.loadProjectContext()),
	}
	if c.continuationResume != nil {
		resume := c.continuationResume
		checkpointText := fmt.Sprintf("\n\n---\n## Resumed Continuation Checkpoint\n\nThis run is resuming an interrupted coordinator continuation. Continue from turn %d/%d. Previous reason: %s. Reuse completed task results and reconcile in-progress work; do not duplicate completed tasks.\n", resume.TurnCount, resume.MaxTurns, resume.Reason)
		systemPrompt += checkpointText
		coreText.WriteString(checkpointText)
	}

	// The compiler is the sole model-visible assembly path. In canonical mode
	// its STM/LTM inputs were loaded directly from SQLite above; Markdown files
	// remain compatibility projections and are never prompt sources.
	if agentsMD := coordInput.ProjectContext; agentsMD != "" {
		// Shadow assembly is diagnostic only. The compiler owns the single
		// model-visible project compaction; do not spend a second model call here.
		systemPrompt += "\n\n---\n## Project Context (AGENTS.md)\n\n" + agentsMD
		projectText.WriteString(agentsMD)
	}
	if !isContinuation && allowHistoricalMemory && contextSummary != "" {
		systemPrompt += "\n\n---\n## Session Context\n\n" + contextSummary
		memoryText.WriteString(contextSummary + "\n")
	}
	if suffix := func() string {
		if allowHistoricalMemory {
			return c.buildMemorySuffix("coordinator")
		}
		return ""
	}(); suffix != "" {
		systemPrompt += "\n\n" + suffix
		memoryText.WriteString(suffix + "\n")
		coreText.WriteString("\n\n" + suffix)
	}
	if reminder := c.buildCoreReminder(orchDef); reminder != "" {
		systemPrompt += "\n\n" + reminder
		coreText.WriteString("\n\n" + reminder)
	}
	systemPrompt = utils.RedactSecrets(systemPrompt)
	routing, err := c.historicalResultRoutingMetadata(ctx)
	if err != nil {
		return "", err
	}
	if routing != "" {
		coreText.WriteString("\n\n" + routing)
	}
	coordInput.CorePrompt = utils.RedactSecrets(coreText.String())
	compiled, compileErr := c.ContextCompiler().CompileCoordinatorContext(ctx, coordInput)
	c.recordShadowTrace(ctx, "coordinator", systemPrompt, contextRequest, routeDecisions, coordInput.ModelContext, compiled, compileErr)
	if compileErr != nil {
		return "", fmt.Errorf("coordinator context preflight failed: %w", compileErr)
	}
	if strings.TrimSpace(compiled.Prompt) == "" {
		return "", fmt.Errorf("coordinator context preflight failed: compiled prompt is empty")
	}
	contextManifest, err := c.buildAndPersistContextManifest(contextRequest, compiled, routeDecisions, "coordinator", time.Now().UTC(), ctx)
	if err != nil {
		return "", fmt.Errorf("coordinator context manifest preflight failed: %w", err)
	}
	systemPrompt = compiled.Prompt
	if c.session != nil {
		manifest := buildMemoryInjectionManifestFromContextManifest(compiled, &contextManifest, c.executionRunID, "", c.totalRounds()+1, "coordinator", contextRequest.RetrievalQuery(), c.session.Config.MemoryLearning)
		c.emitMemoryRetrievalEvents(manifest)
	}

	if c.think && !isContinuation {
		c.emitThinkPrompt(systemPrompt)
	}

	// Record the model-aware token breakdown for the execution report (§5.4).
	c.recordContextBreakdown(ctx, c.resolveAgentModel(orchDef, ""),
		utils.RedactSecrets(coreText.String()), utils.RedactSecrets(projectText.String()), utils.RedactSecrets(memoryText.String()))

	return utils.RedactSecrets(systemPrompt), nil
}

// textCompacter is intentionally the sidecar's plain-text compaction API.
// CompactStructured summarizes conversations into JSON and must never be used
// for model-visible project instructions.
type textCompacter interface {
	Compact(context.Context, string, string) (string, error)
}

func compactProjectContext(ctx context.Context, compacter textCompacter, projectContext string) string {
	if compacter == nil || len(projectContext) <= 4000 {
		return projectContext
	}
	ctx, cancel := waitbudget.WithTimeout(ctx, auxiliarySummaryTimeout)
	defer cancel()
	compacted, err := compacter.Compact(ctx, projectContext, "Compress this project context while preserving all key facts, patterns, conventions, and instructions.")
	if err != nil || compacted == "" {
		return projectContext
	}
	return compacted
}

func (c *Coordinator) Run(ctx context.Context, userPrompt string) (string, error) {
	if retry, ok := ctx.Value(finalAcceptanceRetryKey{}).(finalAcceptanceRetryRequest); ok {
		return c.retryFinalAcceptance(ctx, retry)
	}
	if err := c.ValidateDerivedForkRequest(ctx, userPrompt); err != nil {
		return "", err
	}
	intake, err := c.claimHistoricalResultRequest(ctx, userPrompt)
	if err != nil {
		return "", err
	}
	if intake != nil {
		defer intake.state.Store(2)
	}
	return c.runRequest(ctx, userPrompt)
}

func (c *Coordinator) validateInvocationWorkspace(ctx context.Context) error {
	if err := c.ValidateWorkspaceIsolation(); err != nil {
		return err
	}
	if err := c.ValidateResourceLocks(ctx); err != nil {
		return err
	}
	return c.ValidateRequiredResourceLocks(ctx, c.projectDir)
}

func (c *Coordinator) runRequest(ctx context.Context, userPrompt string) (string, error) {
	if err := c.requireNewPlanSession(ctx); err != nil {
		return "", err
	}
	ctx, endExecutionRun, err := c.beginWorkflowInvocation(c.withLocalCollectionCommit(ctx), true)
	if err != nil {
		return "", err
	}
	defer endExecutionRun()
	defer func() { c.continuationResume = nil }()
	if err := c.checkRunAdmission(); err != nil {
		if resume, _ := ctx.Value(sessionResumeKey{}).(bool); resume {
			err = ResumeSourceError(c.session.Workspace, err)
		}
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.admitWorkspaceVersion(ctx); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.validateInvocationWorkspace(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	if localCollectionCommitOnly(ctx) {
		return c.runLocalCollectionCommit(ctx, userPrompt)
	}
	ctx, userPrompt, err = c.admitCoordinatorMediaInput(ctx, userPrompt)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	newWorkflowCycle, err := c.beginFollowUpWorkflow(ctx, userPrompt)
	if err != nil {
		if resume, _ := ctx.Value(sessionResumeKey{}).(bool); resume {
			err = ResumeSourceError(c.session.Workspace, err)
		}
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	resume, _ := ctx.Value(sessionResumeKey{}).(bool)
	reportDeliveryOnly := resume && c.PendingWorksetReportDelivery()
	if err := c.prepareInvocationInputSources(ctx, userPrompt, reportDeliveryOnly); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	c.resetRoundStatePreservingWrapUp()
	if c.IsWrapUp() {
		// A request received while the CLI was loading the team could not be
		// journaled until this invocation opened its event store.
		c.SetWrapUp()
	}
	if c.initialPrompt == "" {
		c.initialPrompt = userPrompt
	}
	c.advanceRequestContractRevision("")

	// Completed workflow resume was admitted under the invocation lease.
	// Its receipts are already frozen and it must never redispatch workers.
	if reportDeliveryOnly {
		return c.deliverVerifiedWorksetOnResume(ctx)
	}

	// Model discovery is advisory for invocations that can generate.
	c.validateModelsOnce.Do(func() {
		c.validateModelsErr = c.ValidateConfiguredModels(ctx)
	})
	if c.validateModelsErr != nil {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("model validation warning: %v", c.validateModelsErr)))
	}
	if c.sshSessionMgr != nil {
		c.sshSessionMgr.StartCleanupDaemon(ctx, 5*time.Minute, 30*time.Minute)
	}

	orchDef := c.GetOrchestratorDef()
	if orchDef == nil {
		err := fmt.Errorf("no coordinator agent found in team")
		c.finalizePublicInvocationFailure(err)
		return "", err
	}

	_ = EnsureWorkspaceDirs(c.session.Workspace)
	if c.phaseWorkflow != nil {
		var startErr error
		if c.phaseWorkflow.State() == PhaseFailed {
			startErr = c.admitFailedWorkflowResultRepair(ctx)
		} else {
			startErr = c.phaseWorkflow.Start()
		}
		if startErr != nil {
			c.saveCheckpoint()
			c.finalizePublicInvocationFailure(startErr)
			return "", startErr
		}
		c.saveCheckpoint()
	}
	// Status files are projections, so rebuild them from the restored canonical
	// todo/session state before crash-resume can start new work.
	c.reconcileTaskStatusProjection()

	// Replay the persistent task journal (crash-safe complement to the
	// session checkpoint) and start appending to it for this run.
	c.initTaskJournal()
	// Settle isolated attempt worlds before any resume decision: a task
	// whose verified changes were already applied must complete, not re-run.
	if err := c.reconcileAttemptWorlds(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	// Restore the no-progress continuation baseline before re-driving any
	// interrupted workers. Their resumed LLM usage must accumulate on top of
	// the persisted counters, not be overwritten by a later restore.
	c.ResumeContinuationCheckpoint()
	if n, refreshErr := c.RefreshStaleGateVerifiers(ctx); refreshErr != nil {
		c.finalizePublicInvocationFailure(refreshErr)
		return "", fmt.Errorf("refresh stale gate verifiers: %w", refreshErr)
	} else if n > 0 {
		c.report(c.newEvent("step").withMessage(fmt.Sprintf("resume: refreshed %d stale gate verifier(s)", n)))
	}

	c.report(c.newEvent("step").withMessage("coordinator preparing"))

	// Crash-resume: before delegating new work, re-drive any worker tasks that a
	// previous interrupted run left in-flight (restored from the checkpoint).
	// No-op on a fresh run (empty todo list) or with --new (fresh session).
	if response, stopped, resumeErr := c.resumeInvocationTasks(ctx, userPrompt, newWorkflowCycle); stopped || resumeErr != nil {
		return response, resumeErr
	}

	if !newWorkflowCycle {
		c.addSessionUserMessage(userPrompt)
	}
	ctx, _, err = c.resolveProviderBoundInvocationContext(ctx, c.resolveAgentModel(orchDef, ""), orchDef)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}

	systemPrompt, promptErr := c.buildSystemPrompt(ctx, orchDef, userPrompt, false)
	if promptErr != nil {
		c.finalizePublicInvocationFailure(promptErr)
		return "", promptErr
	}

	// Apply the computed system prompt to a copy so shared state is not mutated.
	orchDefCopy := *orchDef
	orchDefCopy.System = systemPrompt

	c.report(c.newEvent("start").withAgent(orchDef.Name).withMessage("coordinator starting").withModel(c.resolveAgentModel(orchDef, "")).withTodoID(CoordTodoID))

	result, steps, err := c.runOrchestratorWithNoProgressGuard(ctx, &orchDefCopy, userPrompt)
	if err != nil && errors.Is(context.Cause(ctx), ErrInvocationStalled) {
		err = ErrInvocationStalled
	}
	if err != nil {
		if !errors.Is(err, ErrInvocationStalled) {
			if recovered, recoveredSteps, ok := c.attemptWrapUpRecovery(ctx, &orchDefCopy, err); ok {
				result = recovered
				steps = append(steps, recoveredSteps...)
			} else {
				if cleanupErr := c.cleanupRunTerminalResources(TerminalCleanupRunShutdown); cleanupErr != nil {
					err = errors.Join(err, cleanupErr)
				}
				c.finalizeRemainingTasks(err)
				c.saveHistoryAndSession(ctx, steps)
				c.recordRunAborted(err)
				orchModel := c.resolveAgentModel(orchDef, "")
				c.report(c.newEvent("done").withAgent(orchDef.Name).withMessage("coordinator failed").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
				return "", fmt.Errorf("coordinator failed (model: %s): %w", orchModel, err)
			}
		} else {
			c.finalizeRemainingTasks(err)
			c.saveHistoryAndSession(ctx, steps)
			c.recordRunAborted(err)
			c.report(c.newEvent("done").withAgent(orchDef.Name).withMessage("coordinator stalled").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
			return "", err
		}
	}

	return c.completeCoordinatorTurn(ctx, &orchDefCopy, result, steps, false)
}

func (c *Coordinator) ContinueWithPrompt(ctx context.Context, additionalPrompt string) (string, error) {
	if err := c.requireNewPlanSession(ctx); err != nil {
		return "", err
	}
	if err := c.rejectPendingDerivedFork(); err != nil {
		return "", err
	}
	if pendingHistoricalResultRequest(ctx) != nil {
		return "", fmt.Errorf("historical result intake requires a new coordinator Run")
	}
	ctx, endExecutionRun, err := c.beginWorkflowInvocation(ctx, false)
	if err != nil {
		return "", err
	}
	defer endExecutionRun()
	if err := c.checkRunAdmission(); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.admitWorkspaceVersion(ctx); err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.ValidateRequiredResourceLocks(ctx, c.projectDir); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	ctx, additionalPrompt, err = c.admitCoordinatorMediaInput(ctx, additionalPrompt)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	newWorkflowCycle, err := c.beginFollowUpWorkflow(ctx, additionalPrompt)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	if err := c.startSemanticRunInputBoundary(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	if err := c.resolveRunInputsForInvocation(ctx, additionalPrompt); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	if err := c.reconcileAttemptWorlds(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}
	// Consume the prior round's request atomically with reset. A new Ctrl+C
	// arriving after this boundary sets wrapUp for the current round instead of
	// being erased by the reset.
	wasWrapUp := c.resetRoundStateConsumingWrapUp()
	if newWorkflowCycle {
		c.advanceRequestContractRevision("")
	} else {
		c.advanceRequestContractRevision(additionalPrompt)
	}
	if err := c.startProviderExecutionBoundary(ctx); err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}

	orchDef := c.GetOrchestratorDef()
	if orchDef == nil {
		err := fmt.Errorf("no coordinator agent found in team")
		c.finalizePublicInvocationFailure(err)
		return "", err
	}

	var continuationPrompt string
	if wasWrapUp != 0 {
		if wasWrapUp == wrapUpFromGracefulRequest {
			c.SetWrapUp()
		}
		continuationPrompt = wrapUpPromptTemplate
		additionalPrompt = "wrap up now"
		c.report(c.newEvent("wrap_up_phase").withMessage("coordinator summarizing").withTodoID(CoordTodoID))
	} else {
		if _, committed := ctx.Value(coordinatorCommittedMediaKey{}).(media.InputSnapshot); committed {
			// The mixed turn already owns its original text. Put continuation
			// guidance in the system message instead of duplicating user input.
			continuationPrompt = additionalPrompt
		} else {
			continuationPrompt = fmt.Sprintf(continuationPromptTemplate, additionalPrompt)
		}
		c.report(c.newEvent("step").withMessage("coordinator preparing").withTodoID(CoordTodoID))
	}
	ctx, _, err = c.resolveProviderBoundInvocationContext(ctx, c.resolveAgentModel(orchDef, ""), orchDef)
	if err != nil {
		c.finalizePublicInvocationFailure(err)
		return "", err
	}

	systemPrompt, promptErr := c.buildSystemPrompt(ctx, orchDef, additionalPrompt, true)
	if promptErr != nil {
		c.finalizePublicInvocationFailure(promptErr)
		return "", promptErr
	}
	orchDefCopy := *orchDef
	orchDefCopy.System = systemPrompt

	if !newWorkflowCycle {
		if _, committed := ctx.Value(coordinatorCommittedMediaKey{}).(media.InputSnapshot); committed {
			orchDefCopy.System += coordinatorMediaContinuationGuide
		}
		c.addSessionUserMessage(additionalPrompt)
	}

	c.report(c.newEvent("start").withAgent(orchDef.Name).withMessage("continuing with additional input").withModel(c.resolveAgentModel(orchDef, "")).withTodoID(CoordTodoID))

	result, steps, err := c.runOrchestratorWithNoProgressGuard(ctx, &orchDefCopy, continuationPrompt)
	if err != nil && errors.Is(context.Cause(ctx), ErrInvocationStalled) {
		err = ErrInvocationStalled
	}
	if err != nil {
		if !errors.Is(err, ErrInvocationStalled) {
			if recovered, recoveredSteps, ok := c.attemptWrapUpRecovery(ctx, &orchDefCopy, err); ok {
				result = recovered
				steps = append(steps, recoveredSteps...)
			} else {
				if cleanupErr := c.cleanupRunTerminalResources(TerminalCleanupRunShutdown); cleanupErr != nil {
					err = errors.Join(err, cleanupErr)
				}
				c.finalizeRemainingTasks(err)
				c.saveHistoryAndSession(ctx, steps)
				c.recordRunAborted(err)
				orchModel := c.resolveAgentModel(orchDef, "")
				c.report(c.newEvent("done").withAgent(orchDef.Name).withMessage("coordinator continuation failed").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
				return "", fmt.Errorf("coordinator continuation failed (model: %s): %w", orchModel, err)
			}
		} else {
			c.finalizeRemainingTasks(err)
			c.saveHistoryAndSession(ctx, steps)
			c.recordRunAborted(err)
			c.report(c.newEvent("done").withAgent(orchDef.Name).withMessage("coordinator continuation stalled").withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
			return "", err
		}
	}

	return c.completeCoordinatorTurn(ctx, &orchDefCopy, result, steps, true)
}

func (c *Coordinator) completeCoordinatorTurn(ctx context.Context, orchDef *agent.AgentDef, result string, steps []fantasy.StepResult, continuation bool) (string, error) {
	result, steps, err := c.ensureFinished(ctx, orchDef, result, steps)
	if err != nil {
		return "", c.finalizePublicInvocationFailureError(err)
	}
	if err := c.checkWorksetReportCommit(); err != nil {
		return "", err
	}
	if c.continuationInterrupted.Load() {
		return c.returnResumableContinuation(ctx, result, steps, "coordinator continuation interrupted; workflow checkpointed for resume")
	}
	if invocationErr := context.Cause(ctx); invocationErr != nil && (!c.finishCalled.Load() || errors.Is(invocationErr, ErrInvocationStalled)) {
		if cleanupErr := c.cleanupRunTerminalResources(TerminalCleanupRunCancelled); cleanupErr != nil {
			c.report(c.newEvent("error").withMessage("terminal cleanup error: " + cleanupErr.Error()))
		}
		c.finalizeRemainingTasks(invocationErr)
		c.saveHistoryAndSession(ctx, steps)
		c.recordRunAborted(invocationErr)
		return "", invocationErr
	}

	c.saveHistoryAndSession(ctx, steps)

	finalResult := c.canonicalFinishedResponse(result)

	c.addSessionAssistantMessage(finalResult)
	c.persistSessionRounds()

	c.finalizeNormalCompletion()
	message := "coordinator finished"
	if continuation {
		message = "continuation finished"
	}
	c.report(c.newEvent("done").withAgent(orchDef.Name).withMessage(message).withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
	if !continuation {
		c.SetCurrentStage("idle")
	}
	if lastRes := c.LastRunResult(); lastRes != nil && !IsRunOutcomeSuccess(lastRes.Outcome) {
		return finalResult, runCompletionError(lastRes)
	}
	return finalResult, nil
}

// returnResumableContinuation records the partial response while deliberately
// leaving task and workflow state untouched for the next coordinator run.
func (c *Coordinator) returnResumableContinuation(ctx context.Context, result string, steps []fantasy.StepResult, message string) (string, error) {
	c.saveHistoryAndSession(ctx, steps)
	finalResult := c.canonicalFinishedResponse(result)
	c.addSessionAssistantMessage(finalResult)
	c.persistSessionRounds()
	c.report(c.newEvent("done").withAgent(c.GetOrchestratorDef().Name).withMessage(message).withData(runResultStatusData(c.LastRunResult())).withTodoID(CoordTodoID))
	if lastRes := c.LastRunResult(); lastRes != nil {
		return finalResult, fmt.Errorf("%w: %s", ErrTasksUnresolved, lastRes.Response)
	}
	return finalResult, ErrTasksUnresolved
}

func runResultStatusData(result *RunResult) map[string]any {
	if result == nil {
		return nil
	}
	data := map[string]any{
		"outcome":          result.Outcome,
		"goal_satisfied":   result.GoalSatisfied,
		"goal_mode":        result.GoalMode,
		"stop_reason":      result.StopReason,
		"status":           FormatCanonicalStatus(result),
		"stats":            result.Stats,
		"tasks_unresolved": result.Stats.TasksUnresolved,
		"attempts_total":   result.Stats.AttemptsTotal,
		"attempts_failed":  result.Stats.AttemptsFailed,
		"metrics":          result.Metrics,
		"warnings":         slices.Clone(result.Warnings),
	}
	if result.Acceptance != nil {
		data["acceptance_state"] = result.Acceptance.EffectiveState()
		data["acceptance_passed"] = result.Acceptance.IsPassed()
	}
	data["exit_code"] = result.ExitCode
	return data
}

func runCompletionError(result *RunResult) error {
	if result == nil {
		return nil
	}
	if result.Stats.TasksUnresolved > 0 || len(result.UnresolvedTasks) > 0 || result.StopReason == StopReasonUnresolvedTasks {
		count := max(result.Stats.TasksUnresolved, len(result.UnresolvedTasks))
		if count == 0 {
			count = 1
		}
		return fmt.Errorf("%w: %d task(s)", ErrTasksUnresolved, count)
	}
	reason := strings.TrimSpace(result.Reason)
	if reason == "" {
		reason = string(result.StopReason)
	}
	if reason == "" {
		reason = string(result.Outcome)
	}
	err := fmt.Errorf("run %s: %s", result.Outcome, utils.TruncateRunes(utils.RedactSecrets(reason), maxRunWarningRunes))
	if result.Outcome == RunOutcomeUnverified && result.StopReason == StopReasonAcceptanceNotSet {
		// Preserve the canonical result for presentation clients that can show
		// an exploratory response without claiming verified completion.
		return WrapRunOutcomeError(err, result)
	}
	return err
}
