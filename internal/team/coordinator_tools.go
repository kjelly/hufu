package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"os/exec"

	"encoding/json"
	"path/filepath"

	"charm.land/fantasy"

	contextstore "github.com/kjelly/hufu/internal/context"
	"github.com/kjelly/hufu/internal/skill"
	"github.com/kjelly/hufu/internal/tools"
	"github.com/kjelly/hufu/internal/utils"
)

type runAgentsTool struct {
	coordToolBase
	coordinator *Coordinator
}

func (t *runAgentsTool) Info() fantasy.ToolInfo {
	if t.coordinator.planDispatchPolicy() != nil {
		return planDispatchToolInfo()
	}
	workerNames := t.coordinator.workerNameList()
	allowContextFiles := !t.coordinator.session.Config.Delegation.ForbidContextFiles
	taskProperties := portableProviderTaskProperties(buildAgentTaskProperties(workerNames, len(t.coordinator.modelList) > 0, filepath.Join(t.coordinator.session.Workspace, sharedDir), t.coordinator.taskCapabilityNames(), allowContextFiles))
	if t.coordinator.session.Config.Delegation.BindTaskGoalContracts {
		contractIDs := make([]string, 0, len(t.coordinator.session.ContractTasks))
		for _, contract := range t.coordinator.session.ContractTasks {
			if id := strings.TrimSpace(contract.ID); id != "" {
				contractIDs = append(contractIDs, id)
			}
		}
		slices.Sort(contractIDs)
		taskProperties["contract_id"] = map[string]any{
			"type": "string", "enum": contractIDs,
			"description": "Required for ordinary tasks in this team. Select the exact immutable task contract ID; goal prose never selects execution policy.",
		}
	}
	if t.coordinator.phaseWorkflow != nil && t.coordinator.phaseWorkflow.Enabled() {
		// Runtime workflows own execution, verification, artifact, and
		// workset contracts. Exposing their full recursive JSON schema to a
		// local model makes llama.cpp-compatible grammar compilers reject the
		// request before the model can call the tool. Keep the provider-facing
		// schema small; decodeModelTaskDefs and the runtime policy remain the
		// authoritative validation boundary for fields a provider may still
		// send.
		taskProperties = providerSafeWorkflowTaskProperties(taskProperties)
	}
	if catalogAction := t.coordinator.catalogActionSchemaProperty(); catalogAction != nil {
		taskProperties["catalog_action"] = catalogAction
		unionAgentEnum(taskProperties["agent"], t.coordinator.catalogWorkflowAgents())
	}
	taskSchema := map[string]any{
		"type":                 "object",
		"properties":           taskProperties,
		"required":             []string{"agent", "goal"},
		"additionalProperties": false,
	}
	tasksSchema := map[string]any{
		"type":  "array",
		"items": taskSchema,
	}
	if t.coordinator.initialDelegationPending() && (t.coordinator.phaseWorkflow == nil || !t.coordinator.phaseWorkflow.Enabled()) {
		initial := append([]string(nil), t.coordinator.session.Config.Delegation.InitialBatch...)
		taskProperties["agent"] = map[string]any{
			"type":        "string",
			"enum":        initial,
			"description": "Required initial-batch worker. This fresh session cannot delegate any later worker until the complete ordered initial batch is accepted.",
		}
		// Static initial contracts own these fields. Leaving them out of the
		// model-visible schema prevents a coordinator from mistaking phase-one
		// dispatch for a chance to invent execution, artifact, or file-handoff
		// behavior; runtime conflict checks remain fail-closed as defense in
		// depth for providers that do not enforce JSON Schema.
		if t.coordinator.session.Config.Delegation.BindInitialTaskContracts {
			delete(taskProperties, "execution")
			delete(taskProperties, "output_mode")
			delete(taskProperties, "context_files")
			delete(taskProperties, "fan_out")
			delete(taskProperties, "fact_refs")
		}
		taskSchema["required"] = []string{"agent", "goal"}
		tasksSchema["minItems"] = len(initial)
		tasksSchema["maxItems"] = len(initial)
		tasksSchema["description"] = fmt.Sprintf("Canonical initial delegation: exactly one ordered task for each worker %s. The agent sequence is enforced by Hufu before any task is created; later workers are unavailable until this batch succeeds policy validation.", formatAgentNames(initial))
	}
	return fantasy.ToolInfo{
		Name: "agent",
		Description: func() string {
			if t.coordinator.initialDelegationPending() {
				return fmt.Sprintf("Dispatch the required canonical initial batch %s. This is the only valid delegation while phase is initial_pending; malformed or later-worker calls are rejected by policy.", formatAgentNames(t.coordinator.session.Config.Delegation.InitialBatch))
			}
			return "Delegate new tasks to team workers. Runs tasks according to the admitted dependencies and returns structured results. Never redispatch completed work. Reuse its results through team_info with action=task_result. For an evidence inventory expansion, select its contract and let the runtime dispatch only missing occurrences. A policy violation receives a deterministic repair instruction: dispatch only unfinished work or call finish."
		}(),
		Parameters: map[string]any{
			"tasks": tasksSchema,
		},
		Required: []string{"tasks"},
	}
}

func providerSafeWorkflowTaskProperties(properties map[string]any) map[string]any {
	compact := make(map[string]any, 4)
	for _, name := range []string{"agent", "goal", "constraints", "contract_id", "evidence_from", "image_inputs"} {
		if value, ok := properties[name]; ok {
			compact[name] = value
		}
	}
	return compact
}

// portableProviderTaskProperties projects the complete internal task schema
// into the provider-facing schema used by the coordinator model. The full
// schema remains available to runtime contract compilation and decoding, but
// model-authored delegation only needs common, shallow task controls. Complex
// execution/workset contracts are static-team/runtime concerns: exposing
// their recursive JSON schema makes local grammar compilers reject the whole
// request before a model can call the agent tool.
//
// This projection is intentionally structural rather than a post-hoc string
// truncation. It keeps the model-visible contract valid JSON Schema while
// leaving decodeModelTaskDefs and the runtime policy as the authoritative
// boundary for callers that provide a complete internal TaskDef.
func portableProviderTaskProperties(properties map[string]any) map[string]any {
	compact := make(map[string]any, len(portableProviderTaskFields))
	for _, name := range portableProviderTaskFields {
		if value, ok := properties[name]; ok {
			compact[name] = value
		}
	}
	return compact
}

var portableProviderTaskFields = []string{
	"image_inputs",
	"agent",
	"goal",
	"constraints",
	"contract_id",
	"plan_first",
	"summarize",
	"output_mode",
	"sidecar",
	"context_files",
	"depends_on",
	"on_failure",
	"pipeline",
	"verify",
	"verify_mode",
	"adversarial_verify",
	"requires",
	"model",
	"escalate",
	"evidence_from",
}

func (t *runAgentsTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var tasks []TaskDef
	var err error
	if t.coordinator.planDispatchPolicy() != nil {
		t.coordinator.parsedPlanDispatchMu.Lock()
		defer t.coordinator.parsedPlanDispatchMu.Unlock()
		tasks, err = t.coordinator.compilePlanDispatch(ctx, call.Input)
	} else {
		tasks, err = decodeModelTaskDefsForMode([]byte(call.Input), t.coordinator.phaseWorkflow != nil && t.coordinator.phaseWorkflow.Enabled())
	}
	if dispatchErr, ok := errors.AsType[*teamActionDispatchError](err); ok {
		return t.catalogDispatchRejected(dispatchErr)
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if len(tasks) == 0 {
		return fantasy.NewTextErrorResponse("no tasks provided"), nil
	}
	for _, t := range tasks {
		if t.Goal == "" {
			return fantasy.NewTextErrorResponse("each task requires 'goal'"), nil
		}
	}
	tasks, rejection, err := t.compileCatalogRequests(tasks)
	if rejection != nil {
		return *rejection, err
	}
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if err := t.coordinator.validateDelegatedTaskCapabilities(tasks); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}

	result, err := t.coordinator.ExecuteTasks(ctx, tasks)
	if err != nil {
		var violation *delegationPolicyViolation
		if errors.As(err, &violation) {
			t.coordinator.recordDelegationRejection(tasks, violation)
			return t.policyViolationResponse(violation)
		}
		if t.coordinator.terminalUnresolvedRun() {
			return terminalUnresolvedWorkerResponse(ctx, t.coordinator), markCoordinatorFatal(errors.New("terminal unresolved worker outcome"))
		}
		if errors.Is(err, errCoordinatorFatal) {
			return renderRunAgentsToolResponse(result, err), err
		}
		return renderRunAgentsToolResponse(result, err), nil
	}
	if t.coordinator.coordinatorPolicyRepairPending.Load() {
		t.coordinator.coordinatorPolicyRepairPending.Store(false)
		t.coordinator.coordinatorPolicyRepairsSuccess.Add(1)
	}
	return fantasy.NewTextResponse(result + t.coordinator.dispatchGuide()), nil
}

// decodeModelTaskDefs is the model-facing task ingress boundary. Runtime
// workset bindings and receipts are produced only by fan-out expansion and
// committed by ExecuteTasks; they are not provider-authored task fields.
// Inspecting the raw task objects before decoding into TaskDef prevents a
// provider from smuggling those runtime-owned fields into Todo creation.
// modelTaskRuntimeOwnedFields are task keys a coordinator payload may never
// provide. TaskDef marks most of them json:"-", which a lenient decode would
// silently drop; rejecting them explicitly tells the coordinator its request
// was not honored instead of quietly running without it.
var modelTaskRuntimeOwnedFields = []string{
	"media_binding", "media-binding", "mediabinding",
	"media_input_digest", "media-input-digest", "mediainputdigest",
	"workset_binding", "workset_receipt",
	"dependency_result_view", "dependency-result-view", "dependencyresultview",
	"historical_result_binding", "historical-result-binding", "historicalresultbinding",
	"result_contract", "result-contract", "structured_payload",
	"worker_workspace", "worker-workspace",
	"execution_route", "execution-route", "execution_candidates", "fallback_on",
}

// modelExecutionRuntimeOwnedFields are execution-contract keys reserved for
// configuration-owned result contracts.
var modelExecutionRuntimeOwnedFields = []string{"result", "result_contract", "result-contract", "max_evidence_sources", "max-evidence-sources", "submit_after_required_reads", "submit-after-required-reads"}

func rejectModelExecutionRuntimeOwnedFields(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		// A non-object execution value is reported by the TaskDef decode.
		return nil
	}
	for key := range fields {
		for _, field := range modelExecutionRuntimeOwnedFields {
			if strings.EqualFold(key, field) {
				return fmt.Errorf("execution cannot provide configuration-owned %s", field)
			}
		}
	}
	return nil
}

func decodeModelTaskDefs(data []byte) ([]TaskDef, error) {
	return decodeModelTaskDefsForMode(data, false)
}

// decodeModelTaskDefsForMode also decodes catalog_action tasks; workflowMode
// forbids their depends_on.
func decodeModelTaskDefsForMode(data []byte, workflowMode bool) ([]TaskDef, error) {
	var envelope struct {
		Tasks []json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	tasks := make([]TaskDef, 0, len(envelope.Tasks))
	for index, rawTask := range envelope.Tasks {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(rawTask, &fields); err != nil {
			return nil, fmt.Errorf("tasks[%d]: %w", index, err)
		}
		for key := range fields {
			if err := validateModelImageInputField(key, fields[key]); err != nil {
				return nil, fmt.Errorf("tasks[%d]: %w", index, err)
			}
			for _, field := range modelTaskRuntimeOwnedFields {
				if strings.EqualFold(key, field) {
					return nil, fmt.Errorf("tasks[%d] cannot provide runtime-owned %s", index, field)
				}
			}
		}
		for key, value := range fields {
			if !strings.EqualFold(key, "execution") {
				continue
			}
			if err := rejectModelExecutionRuntimeOwnedFields(value); err != nil {
				return nil, fmt.Errorf("tasks[%d]: %w", index, err)
			}
		}
		if hasCatalogActionField(fields) {
			task, err := decodeCatalogTaskDef(index, rawTask, workflowMode)
			if err != nil {
				return nil, err
			}
			tasks = append(tasks, task)
			continue
		}
		var task TaskDef
		if err := json.Unmarshal(rawTask, &task); err != nil {
			return nil, fmt.Errorf("tasks[%d]: %w", index, err)
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

// renderRunAgentsToolResponse keeps a completed worker batch's sealed failure
// report visible to the coordinator. errAllWorkerTasksFailed is an execution
// outcome, not an agent-tool transport error: returning it as a tool error
// would discard the Todo IDs and evidence that the terminal-run boundary needs
// to report honestly. Policy/wrap-up logic still decides whether another task
// can be delegated.
func renderRunAgentsToolResponse(result string, err error) fantasy.ToolResponse {
	if err == nil {
		return fantasy.NewTextResponse(result)
	}
	if errors.Is(err, errAllWorkerTasksFailed) {
		message := strings.TrimSpace(result)
		if message == "" {
			message = "Worker tasks reached terminal failure states."
		}
		return fantasy.NewTextResponse(message + "\n\nWorker tasks reached terminal failure states. Treat the Todo IDs and recorded failure dispositions above as authoritative. Replan, reconcile, request human input, or finish with an acknowledged partial result as appropriate; do not blindly repeat the same task.")
	}
	if strings.TrimSpace(result) != "" {
		return fantasy.NewTextErrorResponse(result + "\n\nERROR: " + err.Error())
	}
	return fantasy.NewTextErrorResponse(err.Error())
}

// terminalUnresolvedWorkerResponse is the coordinator-side hard stop once a
// failed/blocked worker has put a run into terminal wrap-up. It finalizes an
// evidence-only nonzero outcome and deliberately returns a tool error: the
// policy gate converts it into the stream boundary so no finish, team_info, or
// agent continuation can follow.
func terminalUnresolvedWorkerResponse(ctx context.Context, c *Coordinator) fantasy.ToolResponse {
	if c == nil {
		return fantasy.NewTextErrorResponse("terminal unresolved worker task; coordinator continuation disabled")
	}
	response := c.finalizeTerminalUnresolvedRun(ctx)
	if contract, _ := c.configuredFinalReportWorkset(); contract != nil {
		response = "terminal unresolved worker task; coordinator continuation disabled"
	}
	return fantasy.NewTextErrorResponse(response)
}

type finishTool struct {
	coordToolBase
	coordinator *Coordinator
}

func (t *finishTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{
		Name:        "finish",
		Description: "Signal that you have completed the user's request and provide your final answer. Call this when you are done coordinating and have a complete response for the user. You MUST call this instead of just outputting text — your final answer goes in the response field. If worker tasks failed or were blocked, first fix them; only set acknowledge_failed_tasks when you must end with a clearly disclosed partial result.",
		Parameters: map[string]any{
			"response": map[string]any{
				"type":        "string",
				"description": "Your final answer to the user",
			},
			"acknowledge_failed_tasks": map[string]any{
				"type":        "boolean",
				"description": "Set true only when ending with unresolved failed or blocked tasks. The final response will include their IDs and errors.",
			},
		},
		Required: []string{"response"},
	}
}

func (t *finishTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	response, err := t.prepareFinish(ctx, call)
	if err == nil && response.IsError {
		t.coordinator.recordFinishRejection(call.Input, response.Content)
	}
	return response, err
}

func (t *finishTool) completedEvidenceFailure(ctx context.Context) (fantasy.ToolResponse, bool, error) {
	err := t.coordinator.validateCompletedEvidenceDeliveries(ctx)
	if err == nil {
		return fantasy.ToolResponse{}, false, nil
	}
	if cause := context.Cause(ctx); cause != nil {
		return fantasy.ToolResponse{}, true, cause
	}
	return fantasy.NewTextErrorResponse("cannot finish: " + err.Error()), true, nil
}

type finishToolArgs struct {
	Response               string `json:"response"`
	AcknowledgeFailedTasks bool   `json:"acknowledge_failed_tasks"`
}

func (t *finishTool) prepareFinish(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args finishToolArgs
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if t.coordinator.planDispatchPolicy() != nil {
		t.coordinator.parsedPlanDispatchMu.Lock()
		defer t.coordinator.parsedPlanDispatchMu.Unlock()
	}
	unresolved, err := t.coordinator.unresolvedPlanSteps(ctx)
	if err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if len(unresolved) > 0 {
		steps := formatPlanStepReferences(unresolved)
		if !args.AcknowledgeFailedTasks {
			return fantasy.NewTextErrorResponse("cannot finish: unverified plan steps " + steps), nil
		}
		args.Response += "\n\nUnverified plan steps: " + steps
	}
	return t.run(ctx, args, unresolved)
}

func (t *finishTool) run(ctx context.Context, args finishToolArgs, planUnresolved []TaskReference) (fantasy.ToolResponse, error) {
	todoList := t.coordinator.taskTracker.TodoList()
	if response, handled, err := t.finishWorkflow(ctx, args.AcknowledgeFailedTasks); handled {
		return response, err
	}
	failedTasks := failedTodoItems(todoList.Items())
	pendingTasks := pendingTodoItems(todoList.Items())
	prof := t.coordinator.ExecutionProfile()
	if len(pendingTasks) > 0 {
		return fantasy.NewTextErrorResponse("cannot finish while worker tasks are unresolved or still running:\n" + formatPendingTasks(pendingTasks) + "\nWait for the workers to reach a terminal state before calling finish."), nil
	}
	if err := t.coordinator.requireCoordinatorImageWork(ctx); err != nil {
		return fantasy.NewTextErrorResponse(err.Error()), nil
	}
	if response, rejected, err := t.completedEvidenceFailure(ctx); rejected {
		return response, err
	}

	if len(failedTasks) > 0 {
		if prof.RequireEvidenceManifest || prof.StrictPolicy {
			return fantasy.NewTextErrorResponse("RequireEvidenceManifest policy violation: cannot finish while worker tasks failed or were blocked:\n" + formatFailedTasks(failedTasks)), nil
		}
		if !args.AcknowledgeFailedTasks {
			return fantasy.NewTextErrorResponse("cannot finish successfully while worker tasks failed or were blocked:\n" + formatFailedTasks(failedTasks) + "\nFix or re-delegate these tasks. If the user needs a partial result, call finish again with acknowledge_failed_tasks:true; hufu will append the unresolved-task warning."), nil
		}
	}

	if t.coordinator.terminalSessionMgr != nil {
		// A resumed terminal can belong to a prior execution run. It remains an
		// unresolved resource, so a new run must not sidestep the gate by using
		// a new executionRunID.
		if err := t.coordinator.terminalSessionMgr.RequireNoLeaks(""); err != nil {
			return fantasy.NewTextErrorResponse("cannot finish while terminal sessions remain unresolved: " + err.Error()), nil
		}
	}

	completed := todoList.CompletedCount()
	failed := todoList.ErrorCount()
	summary := fmt.Sprintf("[summary] %d/%d tasks done, %d rounds, %s elapsed",
		completed, completed+failed, t.coordinator.totalRounds(),
		time.Since(t.coordinator.sessionTime).Round(time.Second))
	if t.coordinator.contextRepo != nil {
		// Canonical mode: the finish summary is a typed session item, not a
		// direct stm.md mutation. The projection builder regenerates stm.md
		// from SQLite, so a direct write here would be silently discarded.
		if err := t.coordinator.appendCanonicalContext(ctx, contextstore.ContextProgress, summary, "finish", map[string]string{"legacy_section": stmSectionProgress}); err != nil {
			t.coordinator.report(t.coordinator.newEvent("error").withMessage("finish summary write failed: " + err.Error()))
		}
	} else {
		_ = t.coordinator.updateSTM(func(existing string) string {
			if existing == "" {
				existing = fmt.Sprintf("Session started at %s.", t.coordinator.sessionTime.Format(time.RFC3339))
			}
			newContent := appendSTMEntry(existing, summary, stmSectionProgress)
			return TruncateSTM(newContent)
		})
	}

	// Team-level acceptance check: an objective gate over the whole run. A
	// non-zero exit does not block finishing (the work is already done) but is
	// surfaced in the result and via a notifiable event so an unattended run's
	// failure is not silent.
	response := args.Response
	if rendered, configured, err := t.coordinator.renderedContractFinalReport(ctx); configured || err != nil {
		if err != nil {
			if !args.AcknowledgeFailedTasks || len(failedTasks) == 0 {
				return fantasy.NewTextErrorResponse("cannot finish: " + err.Error()), nil
			}
			response = "Final report unavailable: " + err.Error()
		} else {
			response = rendered
		}
	}
	if len(failedTasks) > 0 {
		response += "\n\n⚠️ UNRESOLVED TASKS\n" + formatFailedTasks(failedTasks)
	}

	if prof.RequireClosedTerminals && t.coordinator.terminalSessionMgr != nil {
		if err := t.coordinator.terminalSessionMgr.RequireNoLeaks(""); err != nil {
			return fantasy.NewTextErrorResponse("RequireClosedTerminals policy violation: active terminal sessions remain open. Close all terminal sessions before finishing: " + err.Error()), nil
		}
	}

	if prof.RequireEvidenceManifest {
		if _, err := t.coordinator.buildEvidenceManifest(ctx, true); err != nil {
			return fantasy.NewTextErrorResponse("RequireEvidenceManifest policy violation: " + err.Error()), nil
		}
	}

	// A no-progress second-threshold stop is terminal even when all tasks have
	// already reached a terminal state. Honor it before acceptance handling so
	// self-healing and rollback cannot mutate the workspace after the partial
	// result and continuation have been persisted by stopForNoProgress.
	if t.coordinator.noProgressStopPending() {
		existing := t.coordinator.LastRunResult()
		if existing == nil {
			const detail = "no-progress budget exhausted; partial run result is not available"
			return fantasy.NewTextErrorResponse(detail), markCoordinatorFatal(errors.New(detail))
		}
		// The no-progress disposition is decided before this finish side effect.
		// Finish still gets a fresh acceptance/artifact observation so a second
		// finish cannot silently reuse the first snapshot, but it must preserve
		// the already-authoritative partial disposition.
		acceptance, acceptanceErr := t.coordinator.runAcceptance(ctx, response)
		if acceptanceErr != nil {
			t.coordinator.report(t.coordinator.newEvent("error").withMessage("acceptance check after no-progress stop failed: " + acceptanceErr.Error()))
		}
		if manifestErr := t.coordinator.finalizeEvidenceManifest(ctx, acceptance); manifestErr != nil {
			t.coordinator.report(t.coordinator.newEvent("error").withMessage("evidence manifest finalization failed: " + manifestErr.Error()))
		}
		t.coordinator.terminalLifecycleMu.Lock()
		activeLifecycle := t.coordinator.terminalLifecycleRunID != ""
		t.coordinator.terminalLifecycleMu.Unlock()
		preserved := existing
		if !activeLifecycle {
			copyResult := *existing
			preserved = &copyResult
		}
		preserved.Response = response
		preserved.Stats = SummarizeRunStats(todoList.Items())
		preserved.Metrics = t.coordinator.Metrics()
		preserved.Acceptance = acceptance
		t.coordinator.lastEvidenceManifestMu.RLock()
		preserved.EvidenceManifest = t.coordinator.lastEvidenceManifest
		t.coordinator.lastEvidenceManifestMu.RUnlock()
		// Preserve the elected business pointer. In the active path this is the
		// pending no-progress candidate; in compatibility mode this is a fresh
		// compatibility candidate. FinalizeRun owns the only terminal projection.
		t.coordinator.requestTerminalResult(ctx, TerminalEntryNoProgress, "no_progress", false, preserved, acceptance)
		t.coordinator.finishCalled.Store(true)
		t.coordinator.coordinatorPolicyRepairPending.Store(false)
		return t.modelCompletionResponse(response), nil
	}

	// Every finish persists a final evidence manifest. Strict profiles already
	// built and verified it above; advisory/partial runs retain a failed
	// manifest rather than silently omitting the evidence chain.
	if !prof.RequireEvidenceManifest {
		if _, err := t.coordinator.buildEvidenceManifest(ctx, false); err != nil {
			t.coordinator.report(t.coordinator.newEvent("error").withMessage("evidence manifest generation failed: " + err.Error()))
		}
	}
	response += t.coordinator.runInputResolutionNotice()
	accRes, accErr := t.coordinator.runAcceptance(ctx, response)
	if manifestErr := t.coordinator.finalizeEvidenceManifest(ctx, accRes); manifestErr != nil {
		if prof.RequireEvidenceManifest || prof.StrictPolicy {
			return fantasy.NewTextErrorResponse("RequireEvidenceManifest policy violation: " + manifestErr.Error()), nil
		}
		t.coordinator.report(t.coordinator.newEvent("error").withMessage("evidence manifest finalization failed: " + manifestErr.Error()))
	}
	if accErr != nil {
		var refusal *fantasy.ToolResponse
		if response, refusal = t.handleAcceptanceFailure(ctx, prof, accErr, response); refusal != nil {
			return *refusal, nil
		}
	}
	// A successful finish ends any previously enabled bounded recovery window.
	t.coordinator.acceptanceRecovery.Store(false)

	unresolvedPending := pendingTodoItems(todoList.Items())
	allUnresolved := append(failedTasks, unresolvedPending...)
	acceptanceState := AcceptanceNotConfigured
	if accRes != nil {
		acceptanceState = accRes.State
	}
	evaluated := EvaluateRunOutcome(RunEvaluationInput{
		UnresolvedTasks: append(toTaskReferences(allUnresolved), planUnresolved...),
		Acceptance:      acceptanceState,
		Response:        response,
		Stats:           SummarizeRunStats(todoList.Items()),
		Metrics:         t.coordinator.Metrics(),
		GoalMode:        t.coordinator.GoalMode(),
	})
	evaluated.Acceptance = accRes
	t.coordinator.lastEvidenceManifestMu.RLock()
	evaluated.EvidenceManifest = t.coordinator.lastEvidenceManifest
	t.coordinator.lastEvidenceManifestMu.RUnlock()
	if terminalResponse, stop := t.prepareTerminalFinish(ctx, args.AcknowledgeFailedTasks, &evaluated, accRes); stop {
		return terminalResponse, nil
	}

	t.coordinator.finishCalled.Store(true)
	t.coordinator.coordinatorPolicyRepairPending.Store(false)
	return t.modelCompletionResponse(response), nil
}

func (t *finishTool) modelCompletionResponse(response string) fantasy.ToolResponse {
	if workset, _ := t.coordinator.configuredFinalReportWorkset(); workset != nil {
		// The full report is delivered from the committed run result. Keep the
		// tool response bounded so it does not enter coordinator history.
		return fantasy.NewTextResponse("FINISHED:Run result recorded.")
	}
	return fantasy.NewTextResponse("FINISHED:" + response)
}

// handleAcceptanceFailure applies the acceptance failure policy to a finish
// call. It returns a refusal when finish must not proceed, and otherwise the
// response to finish with, annotated with the failure.
func (t *finishTool) handleAcceptanceFailure(ctx context.Context, prof ExecutionProfile, accErr error, response string) (string, *fantasy.ToolResponse) {
	if prof.AcceptanceMode == AcceptanceBlocking || t.coordinator.IsUnattended() || t.coordinator.requestAcceptanceEnabled() {
		repairUnavailable := t.coordinator.acceptanceRepairUnavailableReason()
		if repairUnavailable == "" && t.coordinator.selfHealingAttempts < 2 {
			t.coordinator.selfHealingAttempts++
			// A previous round/budget guard may have put the coordinator in
			// wrap-up before finish discovered the acceptance failure.  Allow
			// only these two bounded repair turns to delegate work; otherwise
			// self-healing deadlocks at "refusing to start new tasks".
			t.coordinator.acceptanceRecovery.Store(true)
			msg := fmt.Sprintf("Acceptance check failed (attempt %d/2). Initiating self-healing. Error: %v", t.coordinator.selfHealingAttempts, accErr)
			t.coordinator.report(t.coordinator.newEvent("error").withMessage(msg))
			refusal := fantasy.NewTextErrorResponse(fmt.Sprintf("Acceptance check failed: %v. Please analyze the failure log, modify files/re-run tasks to fix the issues, and call finish again.", accErr))
			return response, &refusal
		}
		noted := false
		if t.coordinator.IsUnattended() {
			noted = true
			msg := fmt.Sprintf("Acceptance check failed after %d self-healing attempts. Initiating rollback...", t.coordinator.selfHealingAttempts)
			t.coordinator.report(t.coordinator.newEvent("error").withMessage(msg))
			if rollErr := t.coordinator.runRollback(ctx); rollErr != nil {
				rollMsg := fmt.Sprintf("Rollback failed: %v", rollErr)
				t.coordinator.report(t.coordinator.newEvent("error").withMessage(rollMsg))
				response += fmt.Sprintf("\n\n⚠️ ACCEPTANCE CHECK FAILED: %v\n⚠️ ROLLBACK FAILED: %v", accErr, rollErr)
			} else {
				t.coordinator.report(t.coordinator.newEvent("error").withMessage("Workspace rolled back successfully due to acceptance check failure."))
				response += fmt.Sprintf("\n\n⚠️ ACCEPTANCE CHECK FAILED: %v\n✓ Workspace rolled back successfully.", accErr)
			}
		}
		if prof.AcceptanceMode == AcceptanceBlocking || t.coordinator.requestAcceptanceEnabled() {
			t.coordinator.report(t.coordinator.newEvent("error").withMessage("acceptance check failed (blocking): " + accErr.Error()))
			// Self-healing is over: either no more work can run, or the bounded
			// repair turns are used up. A refused finish would only be retried
			// until the tool-error limit aborted the run, and the terminal
			// summary would then blame the coordinator for never finishing.
			// Finish with the failed acceptance instead: the outcome is partial
			// (acceptance_failed) and never reported as success.
			reason := repairUnavailable
			if reason == "" {
				reason = fmt.Sprintf("its %d self-healing attempts are exhausted", t.coordinator.selfHealingAttempts)
			}
			if !noted {
				response += fmt.Sprintf("\n\n⚠️ ACCEPTANCE CHECK FAILED: %v", accErr)
			}
			response += fmt.Sprintf("\nThe run ends without success because %s.", reason)
		}
	} else {
		// Interactive mode: preserve standard behavior
		note := fmt.Sprintf("\n\n⚠️ ACCEPTANCE CHECK FAILED: %v", accErr)
		response += note
		t.coordinator.report(t.coordinator.newEvent("error").withMessage("acceptance check failed: " + accErr.Error()))
	}
	return response, nil
}

func (t *finishTool) prepareTerminalFinish(ctx context.Context, acknowledgeFailedTasks bool, evaluated *RunResult, acceptance *AcceptanceResult) (fantasy.ToolResponse, bool) {
	entryPoint := TerminalEntryFinishTool
	cause := "success_requested"
	canContinue := true
	if acknowledgeFailedTasks {
		entryPoint = TerminalEntryPartialAck
		cause = "partial_ack"
		canContinue = false
	}
	prepared, err := t.coordinator.RequestRunTermination(ctx, TerminalIntent{
		EntryPoint: entryPoint, Cause: cause, WantsSuccess: terminalCandidateWantsSuccess(evaluated), CanContinueSupporting: canContinue,
	}, evaluated, acceptance)
	if err != nil {
		t.coordinator.report(t.coordinator.newEvent("error").withMessage("terminal preparation failed: " + err.Error()))
	}
	if prepared.Action == TerminalPreparationContinueWork {
		return fantasy.NewTextErrorResponse("primary decision is not ready; continue required supporting work before finish"), true
	}
	return fantasy.ToolResponse{}, false
}

// canonicalFinishedResponse returns the response sealed by finish rather than
// any prose the model emitted after its successful finish call. Providers may
// keep streaming a conversational summary after a tool result; that prose is
// not the coordinator's accepted deliverable and must not replace it in the
// CLI, persisted conversation, JSON output, or execution report.
func (c *Coordinator) canonicalFinishedResponse(fallback string) string {
	fallback = strings.TrimPrefix(fallback, "FINISHED:")
	if c == nil || !c.finishCalled.Load() {
		return fallback
	}
	if last := c.LastRunResult(); last != nil && strings.TrimSpace(last.Response) != "" {
		return last.Response
	}
	return fallback
}

func failedTodoItems(items []*TodoItem) []*TodoItem {
	failed := make([]*TodoItem, 0)
	for _, item := range items {
		if item != nil && !IsPrimaryOccurrence(item) && (item.Status == TaskError || item.Status == TaskBlocked || item.Status == TaskProtocolIncomplete) {
			if VerifiedTaskResolution(item, items, resolutionRunID(items, item)) != nil {
				continue
			}
			failed = append(failed, item)
		}
	}
	return failed
}

func pendingTodoItems(items []*TodoItem) []*TodoItem {
	pending := make([]*TodoItem, 0)
	for _, item := range items {
		if item != nil && !IsPrimaryOccurrence(item) && (item.Status == TaskPending || item.Status == TaskInProgress || item.Status == TaskPlanned || item.Status == TaskVerifying || item.Status == TaskPaused || item.Status == TaskProtocolIncomplete) {
			if VerifiedTaskResolution(item, items, resolutionRunID(items, item)) != nil {
				continue
			}
			pending = append(pending, item)
		}
	}
	return pending
}

func formatFailedTasks(items []*TodoItem) string {
	var b strings.Builder
	for _, item := range items {
		detail := FailureDisplayText(item)
		if detail == "" {
			detail = "no failure detail recorded"
		}
		fmt.Fprintf(&b, "- Task %s (%s, %s): %s\n", item.ID, item.Agent, item.Status, utils.TruncateString(detail, 1500))
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatPendingTasks(items []*TodoItem) string {
	var b strings.Builder
	for _, item := range items {
		if item == nil {
			continue
		}
		fmt.Fprintf(&b, "- Task %s (%s, %s)\n", item.ID, item.Agent, item.Status)
	}
	return strings.TrimRight(b.String(), "\n")
}

// runAcceptance runs the team's optional acceptance command / spec in the project dir.
func (c *Coordinator) runTeamAcceptance(parentCtx context.Context) (*AcceptanceResult, error) {
	res, err := c.runInputAcceptance(parentCtx)
	if err != nil {
		res = &AcceptanceResult{State: AcceptanceFailed, Errors: []string{err.Error()}}
	} else if res == nil {
		res, err = c.runTeamAcceptanceChecks(parentCtx)
	}
	switch res.State {
	case AcceptancePassed:
		c.recordMemoryRunOutcome("acceptance_passed", "positive", 1)
	case AcceptanceFailed:
		c.recordMemoryRunOutcome("acceptance_failed_causality_unknown", "", 0)
	}
	return res, err
}

func (c *Coordinator) runTeamAcceptanceChecks(parentCtx context.Context) (*AcceptanceResult, error) {
	spec, revision := c.teamAcceptanceContract()
	return c.runAcceptanceChecksAt(parentCtx, spec, revision, c.verificationWorkDir(), nil)
}

func (c *Coordinator) teamAcceptanceContract() (*AcceptanceSpec, int) {
	c.mu.RLock()
	var spec *AcceptanceSpec
	acceptanceRevision := c.acceptanceContractRevision
	if c.acceptanceSpec != nil {
		specCopy := cloneAcceptanceSpec(*c.acceptanceSpec)
		spec = &specCopy
	}
	acceptanceCmd := c.acceptanceCmd
	c.mu.RUnlock()

	if spec == nil && acceptanceCmd != "" {
		spec = &AcceptanceSpec{Commands: []string{acceptanceCmd}}
	}
	return spec, acceptanceRevision
}

// staged contains only writers authenticated by the isolated phase barrier.
// They can satisfy workflow checks here, but remain unresolved for run completion.
func (c *Coordinator) runAcceptanceChecksAt(parentCtx context.Context, spec *AcceptanceSpec, acceptanceRevision int, workDir string, staged map[string]bool) (*AcceptanceResult, error) {
	res := &AcceptanceResult{State: AcceptanceNotConfigured}
	if spec == nil {
		return res, nil
	}
	// An empty structured value is the compatibility representation of no
	// acceptance gate (for example SetAcceptance("")). It is not evidence of
	// goal completion and must retain the not_configured state.
	if !acceptanceSpecHasChecks(*spec) {
		return res, nil
	}
	res.State = AcceptancePassed
	res.Passed = true

	res.Commands = spec.Commands
	res.RequiredArtifacts = spec.RequiredArtifacts
	res.RequiredWorkers = spec.RequiredWorkers

	// Build all verification specifications (translated legacy + explicit typed verifications)
	var allSpecs []VerificationSpec
	for _, cmd := range spec.Commands {
		if strings.TrimSpace(cmd) != "" {
			allSpecs = append(allSpecs, VerificationSpec{
				Type:    VerifyCommandExit,
				Mode:    "success",
				Command: cmd,
			})
		}
	}
	for _, artPath := range spec.RequiredArtifacts {
		if strings.TrimSpace(artPath) != "" {
			allSpecs = append(allSpecs, VerificationSpec{
				Type: VerifyFileExists,
				Mode: "success",
				Path: artPath,
			})
		}
	}
	allSpecs = append(allSpecs, spec.Verifications...)

	// RequireNoUnresolvedTasks check
	if spec.RequireNoUnresolvedTasks {
		items := c.taskTracker.TodoList().Items()
		unresolved := append(failedTodoItems(items), pendingTodoItems(items)...)
		if len(staged) > 0 {
			unresolved = slices.DeleteFunc(unresolved, func(item *TodoItem) bool {
				return item.Status == TaskVerifying && staged[item.ID]
			})
		}
		if len(unresolved) > 0 {
			errMsg := fmt.Sprintf("unresolved tasks exist (%d task(s))", len(unresolved))
			res.Errors = append(res.Errors, errMsg)
			res.Passed = false
			res.State = AcceptanceFailed
		}
	}
	if len(spec.RequiredWorkers) > 0 {
		c.checkRequiredWorkers(spec.RequiredWorkers, spec.RequiredWorkersAcceptGaps, res, staged)
	}

	shell := "sh"
	if c.session != nil && c.session.Config.Shell != "" {
		shell = c.session.Config.Shell
	}
	securityMode := c.verificationSecurityMode(shell)

	// Use a bounded timeout for each acceptance verification (same as task verification).
	acceptanceTimeout := c.verifyTaskTimeout()
	var evidence []*VerificationResult

	mandatoryPassedCount := 0
	for _, vSpec := range allSpecs {
		normalizedSpec := NormalizeVerificationSpec(vSpec, "", "")
		// Invalid verifier configuration is never an observation. Validate before
		// the observation-mode skip so a malformed supplemental verifier cannot
		// make an otherwise passing acceptance contract appear satisfied.
		validationErr := validateVerificationSpec(normalizedSpec)
		verifyCtx, verifyCancel := context.WithTimeout(parentCtx, acceptanceTimeout)
		var vRes *VerificationResult
		var vErr error
		switch normalizedSpec.Type {
		case VerifyWorksetComplete:
			vRes, vErr = c.executeWorksetCompleteVerification(verifyCtx, normalizedSpec)
		case VerifyTaskOutputAssert:
			vRes, vErr = c.executeTaskOutputAssertVerification(verifyCtx, normalizedSpec)
		default:
			vRes, vErr = ExecuteVerificationSpec(verifyCtx, shell, workDir, vSpec)
		}
		verifyCancel()
		// Always collect evidence for durable inspection
		if vRes != nil {
			// Acceptance evidence is tied to the immutable contract revision and
			// security settings that governed execution. A later contract or
			// profile change must not make this evidence look reusable.
			vRes.Fingerprint = ComputeVerificationFingerprintFull(
				normalizedSpec, vRes, workDir, strconv.Itoa(acceptanceRevision), securityMode)
			evidence = append(evidence, vRes)
		}
		if validationErr != nil {
			errMsg := fmt.Sprintf("acceptance verification malformed (%s): %s", normalizedSpec.Type, validationErr)
			res.Errors = append(res.Errors, errMsg)
			res.Passed = false
			res.State = AcceptanceFailed
			continue
		}
		if normalizedSpec.Mode == "observation" {
			// Observation records useful evidence, but it must not count as a
			// mandatory acceptance criterion. It is valid to collect observations
			// alongside actual assertions; an observation-only contract is rejected
			// below because mandatoryPassedCount remains zero.
			continue
		}
		// ExecuteVerificationSpec has already applied the verification mode.
		// In particular, an expected_failure assertion is successful when its
		// underlying check exits non-zero. Looking at ExitCode again here would
		// incorrectly reject that valid assertion (and would make the mode
		// usable for task verification but not run acceptance).
		if vErr != nil || vRes == nil {
			errMsg := fmt.Sprintf("acceptance verification failed (%s)", vSpec.Type)
			if vErr != nil {
				errMsg += ": " + vErr.Error()
			}
			if vRes != nil && vRes.Stderr != "" {
				errMsg += ": " + utils.TruncateString(vRes.Stderr, 500)
			}
			res.Errors = append(res.Errors, errMsg)
			res.Passed = false
			res.State = AcceptanceFailed
		} else {
			mandatoryPassedCount++
		}
	}
	res.VerificationEvidence = evidence

	if len(spec.Criteria) > 0 {
		var criteria []CriterionResult
		var criteriaErr error
		if staged == nil {
			criteria, criteriaErr = c.evaluateCriteria(parentCtx, spec.Criteria)
		} else {
			// Candidate criteria belong only to the unpublished phase receipt.
			criteria, criteriaErr = c.evaluateCriteriaAt(parentCtx, spec.Criteria, workDir, acceptanceRevision)
		}
		res.CriterionResults = criteria
		if criteriaErr != nil {
			res.Errors = append(res.Errors, "acceptance criteria invalid: "+criteriaErr.Error())
			res.Passed, res.State = false, AcceptanceFailed
		} else {
			for _, criterion := range spec.Criteria {
				if !criterion.Required {
					continue
				}
				for _, result := range criteria {
					if result.ID == criterion.ID && result.State != CriterionPassed {
						res.Errors = append(res.Errors, fmt.Sprintf("criterion %s is %s: %s", result.ID, result.State, result.FailureReason))
						res.Passed, res.State = false, AcceptanceFailed
					}
				}
			}
		}
	}

	if len(allSpecs) > 0 && mandatoryPassedCount == 0 && res.Passed {
		res.Errors = append(res.Errors, "no mandatory acceptance criteria passed")
		res.Passed = false
		res.State = AcceptanceFailed
	}

	if !res.Passed {
		return res, fmt.Errorf("acceptance check failed: %s", strings.Join(res.Errors, "; "))
	}
	return res, nil
}

func (c *Coordinator) checkRequiredWorkers(workers []string, acceptGaps bool, res *AcceptanceResult, staged map[string]bool) {
	var items []*TodoItem
	if c.taskTracker != nil && c.taskTracker.TodoList() != nil {
		items = c.taskTracker.TodoList().Items()
	}
	for _, worker := range workers {
		completed := false
		for _, item := range items {
			if item == nil || !strings.EqualFold(strings.TrimSpace(item.Agent), strings.TrimSpace(worker)) {
				continue
			}
			verifiedWriter := item.Status == TaskVerifying && staged[item.ID] && isPersistedModelWorkerTask(item)
			if (isSuccessfulWorkerExecution(item) || verifiedWriter) && requiredWorkerResultAccepted(item.TypedResult, acceptGaps) {
				completed = true
				break
			}
		}
		if !completed {
			res.Errors = append(res.Errors, fmt.Sprintf("required worker %q has no completed task", worker))
			res.Passed = false
			res.State = AcceptanceFailed
		}
	}
}

// requiredWorkerResultAccepted reports whether a typed result completes a
// required worker stage. completed_with_gaps qualifies only for a team that
// set required-workers-accept-gaps; partial, failed and blocked never do.
func requiredWorkerResultAccepted(result *TaskResult, acceptGaps bool) bool {
	if result == nil {
		return false
	}
	return result.Status == TaskResultStatusSuccess || (acceptGaps && result.Status == TaskResultStatusCompletedWithGaps)
}

func acceptanceSpecHasChecks(spec AcceptanceSpec) bool {
	return AcceptanceSpecHasChecks(spec)
}

// runRollback runs the team's explicitly configured rollback command.
func (c *Coordinator) runRollback(parentCtx context.Context) error {
	if c.unattended && c.HasSSHBatch() {
		return fmt.Errorf("unattended SSH batch grants authorize no rollback operation")
	}
	cmd := strings.TrimSpace(c.rollbackCmd)
	if cmd == "" {
		return fmt.Errorf("no explicit rollback command configured; refusing implicit destructive rollback")
	}
	shell := "sh"
	if c.session != nil && c.session.Config.Shell != "" {
		shell = c.session.Config.Shell
	}
	timeout := time.Duration(c.session.Config.Timeout) * time.Second
	if timeout <= 0 || timeout > 300*time.Second {
		timeout = 300 * time.Second
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	ex := exec.CommandContext(ctx, shell, "-c", cmd)
	ex.Env = utils.SanitizeSubprocessEnv(os.Environ())
	if c.projectDir != "" {
		ex.Dir = c.projectDir
	}
	out, err := ex.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail != "" {
			detail = ": " + utils.TruncateString(detail, 500)
		}
		return fmt.Errorf("%v%s", err, detail)
	}
	// A run-level rollback proves that side effects were reverted, but it does
	// not by itself prove which memory caused them. Deterministic receipt/action
	// matching remains required before negative aggregate credit is allowed.
	c.recordMemoryRollbackOutcome()
	return nil
}

type loadSkillTool struct {
	coordToolBase
	coordinator *Coordinator
}

// boundArtifactPolicyTool marks this runtime-owned metadata tool as safe for
// artifact-bound workers. load_skill resolves only a registered skill name;
// it never resolves a model-supplied workspace or artifact path.
func (*loadSkillTool) boundArtifactPolicyTool() {}

func (t *loadSkillTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{
		Name:        "load_skill",
		Description: "Load the full content of a skill by name, including recursively referenced skills. Use this when you need detailed instructions from a skill before planning delegation. The skill content will help you understand how to instruct workers properly.",
		Parameters: map[string]any{
			"name": map[string]any{
				"type":        "string",
				"description": "The skill name to load (e.g. 'git-commit')",
			},
		},
		Required: []string{"name"},
	}
}

func (t *loadSkillTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	if args.Name == "" {
		return fantasy.NewTextErrorResponse("skill name is required"), nil
	}

	agentName := "coordinator"
	if name, _ := ctx.Value(tools.AgentNameKey).(string); name != "" {
		agentName = name
	}

	nameLower := strings.ToLower(args.Name)
	skills := t.coordinator.getSkills()
	for _, s := range skills {
		if strings.ToLower(s.Name) == nameLower {
			t.coordinator.recordSkillUsage(s.Name, agentName)

			if todoID, _ := ctx.Value(todoIDKey{}).(string); todoID != "" && t.coordinator.taskTracker.TodoList().Has(todoID) {
				t.coordinator.taskTracker.TodoList().AddLoadedSkill(todoID, s.Name)
				t.coordinator.report(t.coordinator.newEvent("todos_updated").withTodos(t.coordinator.taskTracker.TodoList().Items()))
			}

			var b strings.Builder
			for i, expanded := range skill.ExpandSkillDependencies(s, skills) {
				if i == 0 {
					fmt.Fprintf(&b, "Skill: %s\nFile: %s\n\n%s", expanded.Name, expanded.Path, t.coordinator.resolvedSkillContent(expanded))
					continue
				}
				fmt.Fprintf(&b, "\n\nReferenced skill: %s\nFile: %s\n\n%s", expanded.Name, expanded.Path, t.coordinator.resolvedSkillContent(expanded))
			}
			return fantasy.NewTextResponse(b.String()), nil
		}
	}

	available := make([]string, len(skills))
	for i, s := range skills {
		available[i] = s.Name
	}
	return fantasy.NewTextErrorResponse(fmt.Sprintf("skill %q not found (available: %v)", args.Name, available)), nil
}

type todoTool struct {
	coordToolBase
	coordinator *Coordinator
}

func (t *todoTool) Info() fantasy.ToolInfo {
	return fantasy.ToolInfo{
		Name:        "todo",
		Description: "Manage your task list to track progress. Create items to plan your work, update their status as you progress, and list your items to review.",
		Parameters: map[string]any{
			"action": map[string]any{
				"type":        "string",
				"description": "Action to perform: create, update, or list",
			},
			"items": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Task descriptions to create (used with action=create)",
			},
			"id": map[string]any{
				"type":        "string",
				"description": "The TODO item ID to update (used with action=update)",
			},
			"status": map[string]any{
				"type":        "string",
				"description": "New status: in_progress or done (used with action=update)",
			},
			"detail": map[string]any{
				"type":        "string",
				"description": "Optional detail or note (used with action=update)",
			},
		},
		Required: []string{"action"},
	}
}

func (t *todoTool) Run(ctx context.Context, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
	var args struct {
		Action string   `json:"action"`
		Items  []string `json:"items"`
		ID     string   `json:"id"`
		Status string   `json:"status"`
		Detail string   `json:"detail"`
	}
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid arguments: %v", err)), nil
	}

	callerName := t.coordinator.getSnapshotField(func(s *currentSnapshot) string { return s.Agent })
	if callerName == "" {
		callerName = "agent"
	}
	// action and status are fixed vocabularies without a schema enum.
	args.Action = strings.ToLower(strings.TrimSpace(args.Action))
	args.Status = strings.ToLower(strings.TrimSpace(args.Status))

	switch args.Action {
	case "create":
		return t.handleCreate(ctx, callerName, args.Items)
	case "update":
		return t.handleUpdate(callerName, args.ID, args.Status, args.Detail)
	case "list":
		return t.handleList(callerName)
	default:
		return fantasy.NewTextErrorResponse(fmt.Sprintf("unknown action %q (valid: create, update, list)", args.Action)), nil
	}
}

func (t *todoTool) handleCreate(ctx context.Context, callerName string, items []string) (fantasy.ToolResponse, error) {
	if len(items) == 0 {
		return fantasy.NewTextErrorResponse("items is required for create action"), nil
	}

	resolvedModel := t.coordinator.resolveCurrentAgentModel(callerName)
	parentID := t.coordinator.getSnapshotField(func(s *currentSnapshot) string { return s.TodoID })
	if t.coordinator.taskTracker == nil || t.coordinator.taskTracker.TodoList() == nil {
		return fantasy.NewTextErrorResponse("todo task tracker is unavailable"), nil
	}
	agentDef, _, err := t.coordinator.AgentPool().ResolveAgentName(callerName)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("cannot resolve creating agent %q: %v", callerName, err)), nil
	}
	ids := t.coordinator.taskTracker.TodoList().ReserveIDs(len(items))
	batch := make([]TodoSpec, len(items))
	occurrences := make([]TaskDef, len(items))
	for i, desc := range items {
		occurrence := TaskDef{
			Agent: callerName, Goal: desc, Model: resolvedModel,
		}
		var canonicalizeErr error
		occurrence, canonicalizeErr = t.coordinator.canonicalizeTaskOccurrence(occurrence, agentDef, resolvedModel)
		if canonicalizeErr != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to resolve subagent provider: %v", canonicalizeErr)), nil
		}
		occurrence.ModelTopology = initialTaskModelTopology(agentDef, occurrence.Model)
		occurrence.ExecutionTopology, canonicalizeErr = t.coordinator.resolveCanonicalTaskTopology(occurrence.ModelTopology, occurrence.ResolvedExecutionTarget, occurrence.SubagentProvider)
		if canonicalizeErr != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to resolve execution topology: %v", canonicalizeErr)), nil
		}
		occurrences[i] = occurrence
		batch[i] = TodoSpec{
			RunInputSnapshotID: occurrence.RunInputSnapshotID, RunInputSnapshotHash: occurrence.RunInputSnapshotHash,
			Agent: occurrence.Agent, Desc: desc, Goal: occurrence.Goal,
			Model: occurrence.Model, ModelTopology: cloneModelTopology(occurrence.ModelTopology),
			ExecutionTarget: occurrence.ResolvedExecutionTarget, ExecutionTopology: cloneExecutionTopology(occurrence.ExecutionTopology),
			Source: TaskSourceAgent, ParentID: parentID, SideEffect: occurrence.SideEffect,
			Recovery: occurrence.Recovery, ReconcileTool: occurrence.ReconcileTool,
			ResultContract:       occurrence.ResultContract.clone(),
			DependencyResultView: occurrence.DependencyResultView.clone(),
			WorkerWorkspace:      occurrence.WorkerWorkspace.clone(),
			ExecutionRoute:       occurrence.ExecutionRoute.clone(),
		}
		if err := t.coordinator.freezeTodoSpecDynamicAuthorization(ctx, occurrence, agentDef, &batch[i]); err != nil {
			return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to freeze tool authorization: %v", err)), nil
		}
	}
	if err := t.coordinator.freezeHistoricalResultTaskBindings(ctx, batch, ids); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to bind historical results: %v", err)), nil
	}
	if t.coordinator.hasDurableEventJournal() {
		for i := range batch {
			projection, projectionErr := taskOccurrenceProjectionFromSpec(batch[i], ids[i])
			if projectionErr != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to build todo occurrence: %v", projectionErr)), nil
			}
			if _, err := t.coordinator.admitTaskOccurrence(ctx, projection, ids[i], 1); err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to admit todo items: %v", err)), nil
			}
		}
	}
	added, err := t.coordinator.CommitTaskCreationResolved(ctx, batch, ids)
	if err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to create todo items: %v", err)), nil
	}
	// Agent-created TODOs are objective work units even though they bypass the
	// coordinator's ExecuteTasks batch path.
	t.coordinator.recordNoProgressTasks(len(added))
	t.coordinator.report(t.coordinator.newEvent("todos_updated").withTodos(t.coordinator.taskTracker.TodoList().Items()))

	var b strings.Builder
	b.WriteString("Created TODO items:\n")
	for _, item := range added {
		fmt.Fprintf(&b, "- %s: %s [%s]\n", item.ID, item.Desc, item.Status)
	}
	return fantasy.NewTextResponse(b.String()), nil
}

func (t *todoTool) handleUpdate(callerName string, id string, status string, detail string) (fantasy.ToolResponse, error) {
	if id == "" {
		return fantasy.NewTextErrorResponse("id is required for update action"), nil
	}

	todoItems := t.coordinator.taskTracker.TodoList().Items()
	var targetItem *TodoItem
	for _, item := range todoItems {
		if item.ID == id {
			targetItem = item
			break
		}
	}
	if targetItem == nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("TODO item %q not found", id)), nil
	}
	if targetItem.Agent != callerName {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("cannot update TODO item %q: it belongs to agent %q", id, targetItem.Agent)), nil
	}

	var taskStatus TaskStatus
	switch status {
	case "in_progress":
		taskStatus = TaskInProgress
	case "done":
		taskStatus = TaskDone
	default:
		return fantasy.NewTextErrorResponse(fmt.Sprintf("invalid status %q (valid: in_progress, done)", status)), nil
	}

	// TaskDone and TaskSkipped are terminal states - cannot be updated.
	// TaskError can only be updated to in_progress (for retries).
	if targetItem.Status == TaskDone || targetItem.Status == TaskSkipped {
		return fantasy.NewTextErrorResponse(
			fmt.Sprintf("cannot update completed TODO %q (status: %s): create a new task instead", id, targetItem.Status),
		), nil
	}
	if targetItem.Status == TaskError && status != "in_progress" {
		return fantasy.NewTextErrorResponse(
			fmt.Sprintf("cannot update error TODO %q to %s: only in_progress is allowed for retries", id, status),
		), nil
	}

	if err := t.coordinator.commitTaskTransitionFromCurrent(context.Background(), id, taskStatus, detail, "", nil); err != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("failed to update TODO %q: %v", id, err)), nil
	}
	t.coordinator.report(t.coordinator.newEvent("todos_updated").withTodos(t.coordinator.taskTracker.TodoList().Items()))

	return fantasy.NewTextResponse(fmt.Sprintf("Updated TODO %s to %s", id, taskStatus)), nil
}

func (t *todoTool) handleList(callerName string) (fantasy.ToolResponse, error) {
	todoItems := t.coordinator.taskTracker.TodoList().Items()
	var myItems []*TodoItem
	for _, item := range todoItems {
		if item.Agent == callerName {
			myItems = append(myItems, item)
		}
	}
	if len(myItems) == 0 {
		return fantasy.NewTextResponse("No TODO items."), nil
	}

	var b strings.Builder
	for _, item := range myItems {
		fmt.Fprintf(&b, "- %s: %s [%s]", item.ID, item.Desc, item.Status)
		if failure := FailureDisplayText(item); failure != "" {
			fmt.Fprintf(&b, " (%s)", utils.TruncateString(failure, 1500))
		} else if detail := TaskDetailDisplayText(item); detail != "" {
			fmt.Fprintf(&b, " (%s)", utils.TruncateString(detail, 500))
		}
		b.WriteString("\n")
	}
	return fantasy.NewTextResponse(b.String()), nil
}
