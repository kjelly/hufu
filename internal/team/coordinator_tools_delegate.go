package team

// Agent-to-agent delegation: the request_agent tool, delegation-chain depth
// limits, and sidecar-assisted agent selection.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

const maxDelegationDepth = 5

// delegationChain returns the ancestor chain of agent names that led to the
// current request_agent call. The chain is propagated through the context
// (see delegationChainKey) rather than the coordinator's mutable snapshot,
// since the snapshot only ever holds the single currently-running agent's
// flat name and gets overwritten on every nested agent run.
func delegationChain(ctx context.Context, callerName string) []string {
	if raw, ok := ctx.Value(delegationChainKey{}).(string); ok && raw != "" {
		return strings.Split(raw, "/")
	}
	if callerName == "" {
		return nil
	}
	return []string{callerName}
}

// checkDelegationLimits rejects a delegation to selected if it would exceed
// the maximum chain depth or would re-introduce an agent already present in
// the chain (a delegation cycle).
func checkDelegationLimits(chain []string, selected string) error {
	if len(chain) >= maxDelegationDepth {
		return fmt.Errorf("maximum delegation depth (%d) reached to prevent infinite recursion", maxDelegationDepth)
	}
	for _, a := range chain {
		if strings.EqualFold(a, selected) {
			return fmt.Errorf("circular delegation detected: agent '%s' is already in the delegation chain (%s)", selected, strings.Join(chain, "/"))
		}
	}
	return nil
}

type requestAgentTool struct {
	coordToolBase
	coordinator *Coordinator
}

func (t *requestAgentTool) Info() fantasy.ToolInfo {
	// Built fresh on every call (Info takes no ctx/caller identity, so this
	// can't exclude "self" — a real run still hit two self-delegation
	// attempts even with the hint below). The enum is the concrete fix: it
	// stops the model from inventing agent names that were never valid (a
	// real run once tried delegating to "exec", which does not exist).
	agentDesc := "Name of the specific agent to assign this task to. If omitted, the best available agent is selected automatically. You cannot delegate to yourself (the agent making this call) — the coordinator rejects that as a delegation cycle."
	agentParam := map[string]any{
		"type":        "string",
		"description": agentDesc,
	}
	if workers := t.coordinator.uniqueWorkerDefs(); len(workers) > 0 {
		names := make([]string, 0, len(workers))
		for _, w := range workers {
			names = append(names, w.Name)
		}
		agentParam["enum"] = names
	}
	return fantasy.ToolInfo{
		Name:        "request_agent",
		Description: "Request the coordinator to delegate a task to another agent. Describe what needs to be done (goal) and any constraints. The coordinator will select the best agent and return the result. You are paused until the result is ready.",
		Parameters: map[string]any{
			"goal": map[string]any{
				"type":        "string",
				"description": "The goal of the task — what should be achieved",
			},
			"constraints": map[string]any{
				"type":        "string",
				"description": "Non-obvious restrictions the sub-agent must respect",
			},
			"agent": agentParam,
		},
		Required: []string{"goal"},
	}
}

func (t *requestAgentTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args struct {
		Goal        string `json:"goal"`
		Constraints string `json:"constraints"`
		Agent       string `json:"agent"`
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if args.Goal == "" {
		return fantasy.NewTextErrorResponse("goal is required"), nil
	}

	callerName := t.coordinator.getSnapshotField(func(s *currentSnapshot) string { return s.Agent })
	parentID := t.coordinator.getSnapshotField(func(s *currentSnapshot) string { return s.TodoID })

	taskDesc := args.Goal
	if args.Constraints != "" {
		taskDesc += "\nconstraints: " + args.Constraints
	}

	c := t.coordinator

	var selected string
	if args.Agent != "" {
		def, _, err := c.AgentPool().ResolveAgentName(args.Agent)
		if err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("unknown agent %q: %v", args.Agent, err)), nil
		}
		selected = def.Name
	} else {
		var err error
		selected, err = c.selectAgentForGoal(ctx, args.Goal)
		if err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("could not select agent: %v", err)), nil
		}
	}

	chainAgents := delegationChain(ctx, callerName)
	if err := checkDelegationLimits(chainAgents, selected); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	subLabel := strings.Join(append(chainAgents, selected), "/")
	agentKey := strings.ToLower(selected)
	if match := c.findExistingTodoDuplicate(ctx, strings.ToLower(subLabel), taskDesc, nil, "", ""); match != nil {
		msg := fmt.Sprintf("[SUPPRESSED DUPLICATE] %s\n\nExisting task %s is already handling this work (status: %s).", match.Reason, match.Item.ID, match.Item.Status)
		if failure := FailureDisplayText(match.Item); failure != "" {
			msg += "\n\nFailure:\n" + utils.TruncateString(failure, 1500)
		} else if detail := TaskDetailDisplayText(match.Item); detail != "" {
			msg += "\n\nDetail:\n" + utils.TruncateString(detail, 500)
		}
		return fantasy.NewTextResponse(msg), nil
	}
	if cachedOutput, cachedDesc, ok := c.lookupTaskCacheAllGenerationsWithVerify(ctx, agentKey, taskDesc, ""); ok {
		log.Printf("[INFO] request_agent cache hit: agent=%q, task=%q, matched=%q", selected, taskDesc, cachedDesc)
		return fantasy.NewTextResponse(fmt.Sprintf("[CACHED RESULT] Task: '%s'\n\n%s", truncateTaskDesc(cachedDesc), cachedOutput)), nil
	}

	subSpec := TodoSpec{
		Agent:       selected,
		Desc:        taskDesc,
		Goal:        args.Goal,
		Constraints: args.Constraints,
		Model:       "",
		Source:      TaskSourceSubagent,
		ParentID:    parentID,
		Execution:   ExecutionContract{RequiresResult: true},
	}
	if c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return fantasy.NewTextErrorResponse("sub-agent task tracker is unavailable"), nil
	}
	ids := c.taskTracker.TodoList().ReserveIDs(1)
	subTodoID := ids[0]
	subTask := TaskDef{Agent: selected, Goal: args.Goal, Constraints: args.Constraints, Execution: cloneExecutionContract(subSpec.Execution)}
	subAgentDef, _, err := c.AgentPool().ResolveAgentName(selected)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("resolve selected sub-agent %q: %v", selected, err)), nil
	}
	subTask, err = c.canonicalizeTaskOccurrence(subTask, subAgentDef, c.resolveAgentModel(subAgentDef, ""))
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to resolve subagent provider: %v", err)), nil
	}
	subTask.ModelTopology = []string{subTask.Model}
	subTask.ExecutionTopology, err = c.resolveCanonicalTaskTopology(subTask.ModelTopology, subTask.ResolvedExecutionTarget, subTask.SubagentProvider)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to resolve execution topology: %v", err)), nil
	}
	if err := c.validateExtraModelExecutionTopology(subTask); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("unsafe extra-model execution topology: %v", err)), nil
	}
	if subTask.WorkerWorkspace.isolated() {
		// request_agent runs the sub-agent inline in the canonical project;
		// it has no attempt world to confine an isolated agent's writes to.
		return fantasy.NewTextErrorResponse(fmt.Sprintf("%s: agent %q uses an isolated worker workspace, which request_agent cannot provide; dispatch it as a task instead", workspaceIsolationUnsupportedCode, selected)), nil
	}
	subSpec.Agent, subSpec.Model = subTask.Agent, subTask.Model
	subSpec.RunInputSnapshotID, subSpec.RunInputSnapshotHash = subTask.RunInputSnapshotID, subTask.RunInputSnapshotHash
	subSpec.ModelTopology = cloneModelTopology(subTask.ModelTopology)
	subSpec.ExecutionTarget = subTask.ResolvedExecutionTarget
	subSpec.ExecutionTopology = cloneExecutionTopology(subTask.ExecutionTopology)
	subSpec.ResultContract = subTask.ResultContract.clone()
	subSpec.WorkerWorkspace = subTask.WorkerWorkspace.clone()
	subSpec.ExecutionRoute = subTask.ExecutionRoute.clone()
	subSpec.SideEffect, subSpec.Recovery, subSpec.ReconcileTool = subTask.SideEffect, subTask.Recovery, subTask.ReconcileTool
	if err := c.freezeTodoSpecDynamicAuthorization(ctx, subTask, subAgentDef, &subSpec); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to freeze tool authorization: %v", err)), nil
	}
	// request_agent is an executable durable occurrence. Freeze its effective
	// decision contract before task_created or any child transition.
	if c.hasDurableEventJournal() {
		projection, projectionErr := taskOccurrenceProjectionFromSpec(subSpec, subTodoID)
		if projectionErr != nil {
			return fantasy.NewTextErrorResponse(projectionErr.Error()), nil
		}
		if _, err := c.admitTaskOccurrence(ctx, projection, subTodoID, 1); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
	}
	todoItems, err := c.CommitTaskCreationResolved(ctx, []TodoSpec{subSpec}, ids)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	// Sub-agent creation is another real task-creation boundary for the
	// no-progress budget; it is not covered by coordinator ExecuteTasks.
	c.recordNoProgressTasks(len(todoItems))
	if len(todoItems) != 1 || todoItems[0] == nil {
		return fantasy.NewTextErrorResponse("sub-agent task creation returned no task"), nil
	}
	disarmDecision, err := c.prepareTaskDecision(ctx, subTask, subTodoID)
	if err != nil {
		c.PersistFailureWithClass(selected, taskDesc, subTodoID, c.FailureDetail(err, "error"), RetryNone, FailurePolicy)
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	defer disarmDecision()

	if err := c.commitTaskTransitionFromCurrent(ctx, subTodoID, TaskInProgress, "", "", attemptStartMetadata(1)); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	c.setCurrentTaskAttempt(subTodoID, 1)
	if parentID != "" {
		if err := c.commitTaskTransitionFromCurrent(ctx, parentID, TaskPaused, "", "", nil); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	c.report(c.newEvent("start").withAgent(subLabel).withMessage(taskDesc).withTodoID(subTodoID))

	// Inject subTodoID so events from runAgentWithStatusAndHistory attribute to the right item.
	execCtx := context.WithValue(ctx, todoIDKey{}, subTodoID)
	execCtx = context.WithValue(execCtx, delegationChainKey{}, subLabel)
	output, err := c.ExecuteSubAgent(execCtx, selected, args.Goal, args.Constraints)
	if err != nil {
		if _, collecting := errors.AsType[*resultCollectionFailure](err); !collecting {
			c.PersistFailureWithClass(subLabel, taskDesc, subTodoID, c.FailureDetail(err, FailureSourceError), RetryNone, FailureExecution)
		}
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	c.storeTaskCache(agentKey, taskDesc, output)

	if parentID != "" {
		if err := c.commitTaskTransitionFromCurrent(ctx, parentID, TaskInProgress, "", "", nil); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
	}
	if child := c.todoItemByID(subTodoID); child == nil || child.Status != TaskDone {
		if err := c.commitTaskTransitionFromCurrent(ctx, subTodoID, TaskDone, utils.TruncateRunes(output, summaryMaxRunes), output, nil); err != nil {
			return fantasy.NewTextErrorResponse(err.Error()), nil
		}
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))

	return fantasy.NewTextResponse(output), nil
}

func (c *Coordinator) ExecuteSubAgent(ctx context.Context, name string, task string, constraints string) (output string, returnErr error) {
	if c.IsWrapUp() {
		return "", fmt.Errorf("wrap-up in progress: cannot create sub-agent")
	}
	ctx = tools.WithInheritedOperationScope(withoutCoordinatorRequestPreflight(ctx))

	todoID, ok := ctx.Value(todoIDKey{}).(string)
	if !ok || strings.TrimSpace(todoID) == "" {
		return "", fmt.Errorf("cannot create sub-agent: Todo ID is required")
	}
	canonical, err := c.canonicalWorkerAttemptContextForID(todoID)
	if err != nil {
		return "", fmt.Errorf("cannot create sub-agent: %w", err)
	}
	if canonical.Todo == nil {
		return "", fmt.Errorf("cannot create sub-agent: canonical Todo %q is unavailable", todoID)
	}
	if canonical.Agent == nil {
		return "", fmt.Errorf("cannot create sub-agent: canonical agent for Todo %q is unavailable", todoID)
	}
	if !strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(canonical.Agent.Name)) {
		return "", fmt.Errorf("cannot create sub-agent: requested agent %q does not match canonical agent %q for Todo %q", name, canonical.Agent.Name, todoID)
	}

	transport, err := c.resultTransportForTask(canonical.Agent, canonical.Task)
	if err != nil {
		return "", err
	}
	if transport == agent.ResultTransportRuntime {
		childTask := canonical.Task
		childTask.Goal, childTask.Constraints = task, constraints
		return c.executeTask(ctx, childTask, todoID)
	}

	resolvedTools, err := c.ToolResolver().ResolveTaskTools(ctx, canonical.Agent, WorkerToolResolutionRequest{
		Task: canonical.Task, TodoID: todoID, Mode: canonical.Mode,
	})
	if err != nil {
		return "", fmt.Errorf("cannot create sub-agent: resolve task tools: %w", err)
	}
	agentDef := c.injectWorkerContext(ctx, canonical.Agent)
	gatedTools := c.gatePolicyTools(resolvedTools.Tools)
	subAgModelID := c.executionModelIDForTarget(canonical.Task.ResolvedExecutionTarget, canonical.Task.Model)
	var invocation providerBoundInvocationContext
	if c.workerAgentOverride == nil {
		if canonical.Task.ResolvedExecutionTarget.IsZero() {
			return "", fmt.Errorf("cannot create sub-agent: no admitted execution target")
		}
		if _, err := c.ExecutionRegistry().LanguageModelBackend(canonical.Task.ResolvedExecutionTarget); err != nil {
			return "", fmt.Errorf("cannot create sub-agent through non-LLM execution target %q: %w", canonical.Task.ResolvedExecutionTarget, err)
		}
		ctx, invocation, err = c.resolveProviderBoundInvocationContext(ctx, subAgModelID, agentDef)
		if err != nil {
			return "", fmt.Errorf("resolve sub-agent provider context: %w", err)
		}
	}
	ctx = context.WithValue(ctx, executionAttemptKey{}, 1)
	ctx = context.WithValue(ctx, taskRequiresResultKey{}, true)
	ctx = context.WithValue(ctx, tools.AgentNameKey, canonical.Agent.Name)
	ctx = c.withEffectiveToolsAllowedForTask(ctx, agentDef, resolvedTools.AuthorizedNames, canonical.Task)
	ctx = withContextWindowRequestDescriptor(ctx, c.newContextWindowRequestDescriptorWithContext(ctx, subAgModelID, agentDef, gatedTools, canonical.Agent.Name, "subagent"))
	if identity, active := c.activeTaskResultOccurrence(todoID); active {
		ctx = withSubmitResultRuntimeIdentity(ctx, identity)
	} else {
		return "", fmt.Errorf("cannot create sub-agent: no active result occurrence for Todo %q", todoID)
	}

	ctx = context.WithValue(ctx, llmUsageReceiptExpectedKey{}, true)

	var ag fantasy.Agent
	if c.workerAgentOverride != nil {
		ag = c.workerAgentOverride
	} else {
		target := canonical.Task.ResolvedExecutionTarget
		backend, backendErr := c.ExecutionRegistry().LanguageModelBackend(target)
		if backendErr != nil {
			return "", fmt.Errorf("failed to resolve sub-agent execution target %q: %w", target, backendErr)
		}
		gatedBackend, ok := backend.(GatedAgentBackend)
		if !ok {
			return "", fmt.Errorf("sub-agent execution backend %q cannot construct a gated Fantasy worker", target.Backend)
		}
		provider, providerErr := gatedBackend.AgentProvider(ctx, target)
		if providerErr != nil {
			return "", fmt.Errorf("admit sub-agent provider access: %w", providerErr)
		}
		ag, err = c.createGatedAgent(ctx, provider, agent.AgentConfig{
			Def:               agentDef,
			TeamConfig:        &c.session.Config,
			WorkDir:           c.projectDir,
			MaxSteps:          c.stepBudget(agentDef, agent.DefaultMaxSteps),
			InvocationModelID: subAgModelID,
			AdmissionContext:  invocation.AdmissionContext,
		}, gatedTools)
		if err != nil {
			return "", fmt.Errorf("failed to create sub-agent %q: %w", name, err)
		}
	}

	granted := toolNameSet(resolvedTools.Names)
	taskDef := canonical.Task
	taskDef.Goal = task
	taskDef.Constraints = constraints
	request := c.newTaskContextRequest(taskDef, todoID, 1, ContextTriggerTaskDispatch, agentDef.Name, agentDef.Role, nil)
	instructions := "Complete the delegated goal and return a concise result to the requesting agent.\n" + c.sharedKnowledgeInstructions(granted)
	skills, skillErr := c.buildSkillContextItems(agentDef, agentDef.Name, task, todoID, granted)
	if skillErr != nil {
		return "", fmt.Errorf("sub-agent skill context preflight failed: %w", skillErr)
	}
	workerInput := buildWorkerContextInput(request, taskDef, agentDef, "", instructions, "", "", skills)
	if invocation.AdmissionContext.IsBound() {
		workerInput.ModelContext = invocation.ModelContext
	} else {
		workerInput.ModelContext = globalRegistry.GetSpec(subAgModelID).WithEffectiveMaxOutputTokens(c.resolveAgentMaxOutputTokens(agentDef))
	}
	workerInput.MaxAuxChars = maxWorkerAuxContextChars
	workerInput.DisableMemory = c.historicalMemoryDisabled()
	workerInput.DisableCanonicalMemory = c.canonicalMemoryDisabled()
	var routeDecisions []ContextRouteDecision
	if !workerInput.DisableCanonicalMemory || taskDef.InvariantVerification != "" {
		bundle, decisions, canonical, routeErr := c.canonicalContextBundleForRequest(ctx, request)
		if routeErr != nil {
			return "", fmt.Errorf("sub-agent context routing preflight failed: %w", routeErr)
		}
		if canonical {
			workerInput.CanonicalMemory = bundle
			routeDecisions = decisions
		} else if !workerInput.DisableMemory {
			workerInput.RawSTM = LoadSTM(c.session.Workspace)
			workerInput.RawLTM = LoadLTM(c.session.Workspace, c.session.Config.Name)
		}
	}
	workerMemory, recallErr := c.recallWorkerMemory(ctx, agentDef, request)
	if recallErr != nil {
		return "", fmt.Errorf("sub-agent worker memory preflight failed: %w", recallErr)
	}
	workerInput.WorkerMemory = workerMemory
	compiled, compileErr := c.compileWorkerContext(ctx, workerInput)
	if compileErr != nil {
		return "", fmt.Errorf("sub-agent context preflight failed: %w", compileErr)
	}
	if strings.TrimSpace(compiled.Prompt) == "" {
		return "", fmt.Errorf("sub-agent context preflight produced an empty prompt")
	}
	manifest, err := BuildContextInjectionManifest(request, compiled, routeDecisions, agentDef.Name, time.Now().UTC(), c.session.Config.MemoryLearning)
	if err != nil {
		return "", fmt.Errorf("sub-agent context manifest preflight failed: %w", err)
	}
	if err := c.persistContextManifest(&manifest); err != nil {
		return "", fmt.Errorf("sub-agent context manifest preflight failed: %w", err)
	}
	prompt := compiled.Prompt

	timing := &taskTiming{}
	timing.reset()
	ctx = c.bindDependencyViewCall(ctx, &manifest)
	ctx = withInvocationMetadata(ctx, invocationMetadataFromRequest(request, manifest))
	invocations := newDynamicInvocationAccumulator(c.stepBudget(agentDef, agent.DefaultMaxSteps))
	dispositions := &attemptToolDispositions{}
	executedCalls := &executedToolCallRecorder{}
	runID, attempt := coordinatorRuntimeRunID(c), c.taskAttempt(todoID)
	sideEffect, _, _ := resolveTaskRecovery(agentDef, canonical.Task)
	ctx = context.WithValue(ctx, tools.ToolExecutionDispositionReporterKey, newToolDispositionReporter(dispositions, sideEffect, runID, todoID, attempt))
	ctx = withExecutedToolCallRecorder(ctx, executedCalls)
	startedAt := time.Now().UTC()
	_, steps, transcriptRef, err := c.runInlineWorkerTranscript(ctx, ag, agentDef.Name, prompt, timing, invocations)
	defer func() {
		receipt := &ExecutionReceipt{RunID: runID, TaskID: todoID, Attempt: attempt, OccurrenceAttempt: attempt,
			ExecutionTarget: receiptExecutionTarget(canonical.Task.ResolvedExecutionTarget), Model: subAgModelID, ProducerID: agentDef.Name,
			RunInputSnapshotID: canonical.Task.RunInputSnapshotID, RunInputSnapshotHash: canonical.Task.RunInputSnapshotHash,
			StartedAt: startedAt, FinishedAt: time.Now().UTC(), ModelExecutionID: manifest.ModelExecutionID,
			ContextManifest: cloneContextInjectionManifest(&manifest), Usage: receiptUsage(usageFromSteps(steps)), ExitCode: new(0)}
		receipt.ToolDispositions = dispositions.snapshot()
		receipt.ToolSequence = toolSequenceRecord(executedCalls.snapshot())
		receipt.ToolInvocations, receipt.ToolInvocationsTruncated = invocations.snapshot()
		returnErr = errors.Join(returnErr, c.persistInlineWorkerReceipt(receipt, transcriptRef, steps, returnErr))
	}()
	if err != nil {
		return "", err
	}
	result := c.GetTaskResult(todoID)
	if result == nil || !isLocalSubmittedResultSource(result.Source) {
		return "", fmt.Errorf("sub-agent %q finished without submitting the required result for Todo %q", name, todoID)
	}
	if err := validateCompletedTaskResult(result); err != nil {
		return "", fmt.Errorf("sub-agent %q submitted an incomplete result for Todo %q: %w", name, todoID, err)
	}
	output = result.FormatForContext()
	if strings.TrimSpace(output) == "" {
		output = strings.TrimSpace(result.Summary)
	}
	if output == "" {
		return "", fmt.Errorf("sub-agent %q submitted an empty result for Todo %q", name, todoID)
	}
	return output, nil
}
