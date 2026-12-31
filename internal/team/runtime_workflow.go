package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/kjelly/hufu/internal/agent"
)

// runtimeWorkflow is the generic, runtime-owned P0 workflow state machine.
// It intentionally knows nothing about a particular project, provider, or
// agent-team template. Coordinator prose may request work, but it cannot move
// this state machine or select a worker from another phase.
type runtimeWorkflow struct {
	mu      sync.RWMutex
	enabled bool
	// actionsEnabled lets a team without phases run catalog actions. It opens
	// only the action runtime (provider registry, runtime workspace, receipts,
	// and action events); phase dispatch stays disabled.
	actionsEnabled         bool
	team                   string
	phases                 []Phase
	state                  Phase
	policies               Policies
	capabilities           Capabilities
	workspace              RuntimeWorkspace
	phaseAgents            map[Phase]map[string]bool
	phaseContracts         map[Phase]map[string]bool
	phaseOptionalContracts map[Phase]map[string]bool
	// phaseContractHints lists each phase's contracts with the agent and goal
	// phrase that bind them, for dispatch diagnostics.
	phaseContractHints   map[Phase][]phaseContractHint
	results              map[Phase]PhaseResult
	retryState           *RetryState
	retryPolicy          agent.RetryConfig
	registry             *ProviderRegistry
	verificationRequired bool
	repositoryRoot       string
	emitEvent            func(eventType string, phase Phase, details LifecycleEventPayload)
	// failedTaskID and failedFromPhase identify the specific task and phase
	// that caused the most recent transition into PhaseFailed. They let
	// reconcileFailure distinguish "the exact failure that was just resolved"
	// from any other failure, and are only set for task-triggered failures
	// (structural failures, e.g. bad config, leave failedTaskID empty and are
	// therefore never reconcilable this way).
	failedTaskID    string
	failedFromPhase Phase
}

func newRuntimeWorkflow(session *TeamSession) (*runtimeWorkflow, error) {
	w := &runtimeWorkflow{state: PhaseInit, results: make(map[Phase]PhaseResult), retryState: NewRetryState()}
	if session == nil || len(session.Config.Workflow.Phases) == 0 {
		if session != nil && session.ActionCatalog != nil && len(session.ActionCatalog.Entries) > 0 {
			if err := w.enableCatalogActions(session); err != nil {
				return nil, err
			}
		}
		return w, nil
	}
	phases, err := normalizeWorkflowPhases(session.Config.Workflow.Phases)
	if err != nil {
		return nil, err
	}
	if err := validateWorkflowPhasePolicy(phases, session.Config.Policies.AllowPhaseSkip); err != nil {
		return nil, err
	}
	root := filepath.Join(session.Workspace, "runtime")
	if err := ensureRuntimeWorkspace(root); err != nil {
		return nil, err
	}
	w.enabled = true
	w.team = session.Config.Name
	w.repositoryRoot = session.Dir
	if strings.TrimSpace(w.repositoryRoot) == "" {
		w.repositoryRoot = session.Workspace
	}
	if strings.TrimSpace(w.repositoryRoot) == "" {
		w.repositoryRoot = "."
	}
	w.phases = phases
	w.workspace = RuntimeWorkspace{Root: root}
	w.policies = Policies{
		RequirePhaseSuccess: session.Config.Policies.RequirePhaseSuccess,
		AllowPhaseSkip:      session.Config.Policies.AllowPhaseSkip,
		MaxRetries:          session.Config.Policies.MaxRetries,
		FailFast:            session.Config.Policies.FailFast,
	}
	w.capabilities = Capabilities{Required: append([]string(nil), session.Config.Capabilities.Required...)}

	ec := ExecutionContext{
		Team: w.team, RepositoryRoot: w.repositoryRoot, CurrentPhase: PhaseInit,
		Workflow:         Workflow{Phases: w.phases},
		Capabilities:     w.capabilities,
		RuntimeWorkspace: w.workspace,
		Policies:         w.policies,
	}
	if err := ec.Validate(); err != nil {
		return nil, fmt.Errorf("invalid runtime context configuration: %w", err)
	}
	w.capabilities = Capabilities{Required: append([]string(nil), session.Config.Capabilities.Required...)}
	w.registry = session.ProviderRegistry
	w.retryPolicy = session.Config.Retry
	w.verificationRequired = session.Config.Verification.Required
	w.phaseAgents = make(map[Phase]map[string]bool, len(phases))
	w.phaseContracts = make(map[Phase]map[string]bool, len(phases))
	w.phaseOptionalContracts = make(map[Phase]map[string]bool, len(phases))
	for _, task := range session.ContractTasks {
		if task.Phase == "" {
			continue
		}
		if w.phaseAgents[task.Phase] == nil {
			w.phaseAgents[task.Phase] = make(map[string]bool)
		}
		w.phaseAgents[task.Phase][strings.ToLower(strings.TrimSpace(task.Agent))] = true
		w.addPhaseContractHint(task)
		if task.Optional {
			if w.phaseOptionalContracts[task.Phase] == nil {
				w.phaseOptionalContracts[task.Phase] = make(map[string]bool)
			}
			w.phaseOptionalContracts[task.Phase][runtimeContractID(task)] = true
		} else {
			if w.phaseContracts[task.Phase] == nil {
				w.phaseContracts[task.Phase] = make(map[string]bool)
			}
			w.phaseContracts[task.Phase][runtimeContractID(task)] = true
		}
	}
	return w, nil
}

// executeAction invokes a provider selected by a static action contract or a
// compiled catalog action (docs/reference/action-providers.md). The runtime
// owns this boundary: a coordinator cannot supply an action through its tool
// schema. With phases, mutating actions are permitted only during EXECUTE; a
// side-effect-free action may also run during PREPARE or VERIFY for
// deterministic discovery and evidence validation.
func (w *runtimeWorkflow) executeActionValue(ctx context.Context, action Action) (interface{}, error) {
	return w.executeActionValueForTask(ctx, action, "")
}

func (w *runtimeWorkflow) executeActionValueForTask(ctx context.Context, action Action, sideEffect string) (interface{}, error) {
	if !w.ActionsEnabled() {
		return "", fmt.Errorf("structured actions require an enabled runtime workflow")
	}
	w.mu.RLock()
	phase := w.state
	registry := w.registry
	w.mu.RUnlock()
	if w.Enabled() && !phaseAllowsAction(phase, sideEffect) {
		return "", fmt.Errorf("structured action %q is only allowed during execute phase or side-effect-free prepare/verify", action.Type)
	}
	capability := normalizeCapability(action.Capability)
	if capability == "" {
		return "", fmt.Errorf("structured action %q is missing capability", action.Type)
	}
	if strings.TrimSpace(action.Type) == "" {
		return "", fmt.Errorf("structured action for capability %q is missing type", capability)
	}
	provider, ok := registry.Get(capability)
	if !ok {
		return "", ActionProviderError{Capability: capability, Cause: fmt.Errorf("provider is not registered")}
	}
	if err := provider.Validate(action); err != nil {
		return "", ActionValidationError{Capability: capability, Cause: err}
	}
	env := ActionEnvironmentFromContext(ctx)
	if strings.TrimSpace(env.Workspace) == "" {
		return "", ActionValidationError{Capability: capability, Cause: fmt.Errorf("action invocation workspace is required")}
	}
	if env.TeamName == "" {
		env.TeamName = w.team
	}
	if env.Repository == "" {
		env.Repository = w.repositoryRoot
	}
	ctx = WithActionEnvironment(ctx, env)
	result, err := provider.Execute(ctx, action)
	if err != nil {
		return "", ActionProviderError{Capability: capability, Cause: err}
	}
	return result, nil
}

func (w *runtimeWorkflow) executeAction(ctx context.Context, action Action) (string, error) {
	result, err := w.executeActionValue(ctx, action)
	if err != nil {
		return "", err
	}
	if result == nil {
		return "structured action completed", nil
	}
	if text, ok := result.(string); ok {
		return text, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return "", ActionProviderError{Capability: normalizeCapability(action.Capability), Cause: fmt.Errorf("encode provider result: %w", err)}
	}
	return string(encoded), nil
}

func (w *runtimeWorkflow) providerName(capability string) string {
	if w == nil {
		return ""
	}
	w.mu.RLock()
	registry := w.registry
	w.mu.RUnlock()
	if registry == nil {
		return ""
	}
	return registry.ProviderName(capability)
}

// permitActionRetry records a retryable provider failure under its stable
// signature and enforces the configured limit against both the signature and
// the task's durable retry count. Worker retries use their own DAG and
// recovery policies.
func (w *runtimeWorkflow) permitActionRetry(task TaskDef, previousRetries int, err error) bool {
	if w == nil || !w.ActionsEnabled() || task.Action == nil || err == nil {
		return false
	}
	class := ClassifyTaskFailureStructured(FailureClassificationInput{Err: err})
	switch class {
	case FailureCancelled, FailureEnvironment, FailureContract:
		return false
	}
	// A retry re-executes the provider, so it needs the same replay safety as
	// any other automatic re-execution. Checking before RecordFailure keeps a
	// non-replayable action from consuming the signature budget.
	if !CanAutomaticallyReplay(task) {
		return false
	}
	// An explicitly transient read is still in progress until its bounded
	// recovery budget is spent. Fail-fast stops the batch on terminal failure.
	_, temporaryRead := errors.AsType[*sshTemporaryRead](err)
	if w.policies.FailFast && !temporaryRead {
		return false
	}
	var validation ActionValidationError
	if errors.As(err, &validation) {
		return false
	}
	var providerErr ActionProviderError
	if !temporaryRead && !errors.As(err, &providerErr) && !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	limit := w.retryPolicy.Transient.MaxAttempts
	if limit <= 0 {
		limit = w.policies.MaxRetries
	}
	if limit <= 0 {
		limit = task.MaxRetries
	}
	if temporaryRead {
		limit = min(limit, min(task.MaxRetries, 2))
	}
	if limit <= 0 || previousRetries >= limit {
		return false
	}
	category := CategoryProviderFailure
	if errors.Is(err, context.DeadlineExceeded) {
		category = CategoryTimeout
	}
	source := normalizeCapability(task.Action.Capability)
	if source == "" {
		source = task.Agent
	}
	failure := ExecutionError{
		Phase: w.state, Component: task.Action.Type, Source: source,
		// An action can include its changing output path in the diagnostic.
		// Account retries by the canonical failure class.
		Category: category, Message: err.Error(), Cause: string(class), Retryable: true,
	}
	return w.retryState.RecordFailure(failure, limit)
}

func (w *runtimeWorkflow) actionExecutionError(task TaskDef, err error) ExecutionError {
	phase := PhaseInit
	if w != nil {
		w.mu.RLock()
		phase = w.state
		if !w.enabled {
			phase = ""
		}
		w.mu.RUnlock()
	}
	category := CategoryProviderFailure
	retryable := true
	var validation ActionValidationError
	if errors.As(err, &validation) {
		category = CategoryValidationFailed
		retryable = false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		category = CategoryTimeout
	}
	switch ClassifyTaskFailureStructured(FailureClassificationInput{Err: err}) {
	case FailureCancelled:
		category, retryable = CategoryCancelled, false
	case FailureEnvironment:
		category, retryable = CategoryEnvironment, false
	}
	source := ""
	component := task.Agent
	if task.Action != nil {
		source = normalizeCapability(task.Action.Capability)
		component = task.Action.Type
	}
	if source == "" {
		source = task.Agent
	}
	result := ExecutionError{Phase: phase, Component: component, Source: source, Category: category,
		Message: err.Error(), Cause: err.Error(), Retryable: retryable, Diagnosis: actionDiagnosisFromError(err)}
	if commandErr, ok := errors.AsType[*ActionCommandError](err); ok {
		result.ExitCode = commandErr.ExitCode
		result.Evidence = actionProcessEvidenceFromError(err)
	}
	return result
}

// repairRetryLimit returns the configured repair limit, falling back to the
// established per-task DAG limit for teams that have not opted into retry
// policy configuration.
func (w *runtimeWorkflow) repairRetryLimit(taskMaxRetries int) int {
	if w == nil || !w.Enabled() {
		return taskMaxRetries
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.retryPolicy.Repair.MaxAttemptsPerFailureSignature > 0 {
		return w.retryPolicy.Repair.MaxAttemptsPerFailureSignature
	}
	if w.policies.MaxRetries > 0 {
		return w.policies.MaxRetries
	}
	return taskMaxRetries
}

// permitRepairRetry limits DAG repair loops by the durable generic failure
// signature. Validation failures remain permanent; an on-failure loop may
// repair a provider, tool, or environment failure only within this bound.
func (w *runtimeWorkflow) permitRepairRetry(task TaskDef, err error) bool {
	if err == nil {
		return false
	}
	if ClassifyTaskFailureStructured(FailureClassificationInput{Err: err}) == FailureCancelled {
		return false
	}
	var validation ActionValidationError
	if errors.As(err, &validation) {
		return false
	}
	if !w.Enabled() {
		// A team without workflow.phases has no failure-signature retry policy
		// to apply: the scheduler's per-task max_retries check, which already
		// ran before this call, is its only DAG-loop bound. The coordinator
		// always installs a (disabled) workflow for such teams, so refusing
		// here silently disabled every on_failure loop they declare.
		return true
	}
	if w.policies.FailFast {
		return false
	}
	limit := w.repairRetryLimit(task.MaxRetries)
	if limit <= 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	category := CategoryToolFailure
	if errors.Is(err, context.DeadlineExceeded) {
		category = CategoryTimeout
	} else {
		var providerErr ActionProviderError
		if errors.As(err, &providerErr) {
			category = CategoryProviderFailure
		}
	}
	component := task.ID
	if component == "" {
		component = task.Agent
	}
	failure := ExecutionError{Phase: w.state, Component: component, Source: task.Agent,
		Category: category, Message: err.Error(), Cause: err.Error(), Retryable: true}
	return w.retryState.RecordFailure(failure, limit)
}

func normalizeWorkflowPhases(raw []string) ([]Phase, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	canonical := []Phase{PhasePrepare, PhaseAudit, PhaseExecute, PhaseVerify}
	index := make(map[Phase]int, len(canonical))
	for i, p := range canonical {
		index[p] = i
	}
	result := make([]Phase, 0, len(raw))
	last := -1
	seen := make(map[Phase]bool)
	for _, value := range raw {
		p := Phase(strings.ToUpper(strings.TrimSpace(value)))
		i, ok := index[p]
		if !ok {
			return nil, fmt.Errorf("workflow phase %q is unsupported; use prepare, audit, execute, or verify", value)
		}
		if seen[p] || i <= last {
			return nil, fmt.Errorf("workflow phases must be unique and ordered prepare → audit → execute → verify")
		}
		seen[p] = true
		last = i
		result = append(result, p)
	}
	if result[0] != PhasePrepare || result[len(result)-1] != PhaseVerify {
		return nil, fmt.Errorf("workflow must start with prepare and end with verify")
	}
	return result, nil
}

func validateWorkflowPhasePolicy(phases []Phase, allowSkip bool) error {
	if allowSkip {
		return nil
	}
	required := []Phase{PhasePrepare, PhaseAudit, PhaseExecute, PhaseVerify}
	if len(phases) != len(required) {
		return fmt.Errorf("workflow phase skipping is disabled; configure prepare, audit, execute, and verify")
	}
	for i, phase := range required {
		if phases[i] != phase {
			return fmt.Errorf("workflow phase skipping is disabled; configure prepare, audit, execute, and verify in order")
		}
	}
	return nil
}

func ensureRuntimeWorkspace(root string) error {
	if root == "" {
		return fmt.Errorf("runtime workspace root is empty")
	}
	for _, name := range []string{"", "artifacts", "receipts", "logs", "phases"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			return fmt.Errorf("create runtime workspace: %w", err)
		}
	}
	return nil
}

func (w *runtimeWorkflow) Enabled() bool { return w != nil && w.enabled }

func (w *runtimeWorkflow) State() Phase {
	if w == nil {
		return PhaseInit
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.state
}

func (w *runtimeWorkflow) setEventEmitter(fn func(string, Phase, LifecycleEventPayload)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.emitEvent = fn
}

func (w *runtimeWorkflow) emit(eventType string, phase Phase, details LifecycleEventPayload) {
	if w.emitEvent != nil {
		w.emitEvent(eventType, phase, details)
	}
}

func (w *runtimeWorkflow) Start() error {
	if !w.Enabled() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == PhaseInit {
		w.state = w.phases[0]
		w.emit("phase_started", w.state, LifecycleEventPayload{
			Agent: "", Provider: "", FailureSignature: "", Artifacts: []ArtifactRef{},
		})
	}
	if w.state == PhaseFailed {
		return fmt.Errorf("workflow is failed; start a new session before dispatching further work")
	}
	return nil
}

func (w *runtimeWorkflow) activeWorkerNames() []string {
	if !w.Enabled() {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	set := w.phaseAgents[w.state]
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (w *runtimeWorkflow) validateTasks(tasks []TaskDef) error {
	if !w.Enabled() {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.state == PhaseInit {
		return fmt.Errorf("workflow has not started")
	}
	if w.state == PhaseDone || w.state == PhaseFailed {
		return fmt.Errorf("workflow is %s and cannot accept new tasks", strings.ToLower(string(w.state)))
	}
	allowed := w.phaseAgents[w.state]
	expectedContracts := w.phaseContracts[w.state]
	optionalContracts := w.phaseOptionalContracts[w.state]
	providedContracts := make(map[string]bool, len(tasks))
	hasRequired := false
	for _, task := range tasks {
		if task.CatalogAction != nil {
			if err := w.validateCatalogTaskLocked(task); err != nil {
				return err
			}
			continue
		}
		if task.Phase != w.state {
			return fmt.Errorf("workflow phase %s only accepts %s tasks; task for agent %q is bound to %s%s", w.state, w.state, task.Agent, task.Phase, w.phaseContractGuideLocked())
		}
		if !allowed[strings.ToLower(strings.TrimSpace(task.Agent))] {
			return fmt.Errorf("agent %q is not authorized for workflow phase %s%s", task.Agent, w.state, w.phaseContractGuideLocked())
		}
		if !expectedContracts[task.ContractID] && !optionalContracts[task.ContractID] {
			return fmt.Errorf("task for agent %q is not bound to a static contract for workflow phase %s%s", task.Agent, w.state, w.phaseContractGuideLocked())
		}
		if expectedContracts[task.ContractID] {
			hasRequired = true
		}
		// Fan-out creates one child per workset item under one static contract.
		// Keep rejecting duplicate ordinary dispatches while allowing those
		// immutable, item-bound children.
		if providedContracts[task.ContractID] && task.WorksetBinding == nil && task.EvidenceInventoryBinding == nil {
			return fmt.Errorf("workflow contract %q was dispatched more than once in phase %s", task.ContractID, w.state)
		}
		providedContracts[task.ContractID] = true
	}
	if hasRequired && w.results[w.state].Status != PhaseStatusSuccess {
		return w.missingPhaseContractsLocked(providedContracts)
	}
	return nil
}

func (w *runtimeWorkflow) observe(items []*TodoItem) error {
	if !w.Enabled() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == PhaseDone {
		return nil
	}
	if w.state == PhaseFailed {
		return fmt.Errorf("workflow failed: %s", w.results[w.state].Summary)
	}
	expectedContracts := w.phaseContracts[w.state]
	optionalContracts := w.phaseOptionalContracts[w.state]
	if len(expectedContracts) == 0 {
		return w.failLocked("", "workflow", "workflow", "CONFIGURATION", fmt.Sprintf("no static task contract is configured for phase %s", w.state), false, PhaseStatusFailure)
	}
	completed := make(map[string]bool, len(expectedContracts))
	var evidence []ArtifactRef
	for _, item := range items {
		if item.Phase != w.state || (!expectedContracts[item.ContractID] && !optionalContracts[item.ContractID]) {
			continue
		}
		switch item.Status {
		case TaskDone:
			if w.state == PhaseVerify && w.verificationRequired && !isVerifySuccess(item.VerifyResult) {
				return w.failLocked(item.ID, item.Agent, item.Agent, CategoryValidationFailed, "verify phase task completed without successful objective verification evidence", false, PhaseStatusFailure)
			}
			completed[item.ContractID] = true
			if item.TypedResult != nil {
				evidence = append(evidence, item.TypedResult.Artifacts...)
			}
		case TaskError, TaskProtocolIncomplete:
			if VerifiedTaskResolution(item, items, resolutionRunID(items, item)) != nil {
				continue
			}
			if optionalContracts[item.ContractID] {
				return w.failLocked(item.ID, item.Agent, item.Agent, "OPTIONAL_TASK_FAILURE", item.Detail, false, PhaseStatusFailure)
			}
			if item.RuntimeError != nil {
				return w.failExecutionErrorLocked(item.ID, *item.RuntimeError, PhaseStatusFailure)
			}
			return w.failLocked(item.ID, item.Agent, item.Agent, "TASK_FAILURE", item.Detail, false, PhaseStatusFailure)
		case TaskBlocked:
			if VerifiedTaskResolution(item, items, resolutionRunID(items, item)) != nil {
				continue
			}
			return w.failLocked(item.ID, item.Agent, item.Agent, blockedTaskFailureCategory(optionalContracts[item.ContractID]), item.Detail, false, PhaseStatusBlocked)
		}
	}
	for contractID := range expectedContracts {
		if !completed[contractID] {
			return nil
		}
	}
	w.results[w.state] = PhaseResult{Status: PhaseStatusSuccess, Summary: fmt.Sprintf("%s phase completed", strings.ToLower(string(w.state))), Evidence: evidence}
	w.emit("phase_succeeded", w.state, LifecycleEventPayload{
		Agent: "", Provider: "", FailureSignature: "", Artifacts: evidence,
	})
	// Keep VERIFY open after its required contracts succeed so the coordinator
	// can dispatch an authorized optional critic based on typed results.
	if w.state == PhaseVerify && len(w.phaseOptionalContracts[w.state]) > 0 {
		return nil
	}
	next := nextWorkflowPhase(w.phases, w.state)
	if next == "" {
		return w.failLocked("", "workflow", "workflow", "CONFIGURATION", "verify must be the final configured workflow phase", false, PhaseStatusFailure)
	}
	if !w.policies.AllowPhaseSkip && !IsValidTransition(w.state, next) {
		return w.failLocked("", "workflow", "workflow", "STATE_TRANSITION", fmt.Sprintf("invalid transition %s → %s", w.state, next), false, PhaseStatusFailure)
	}
	w.state = next
	w.emit("phase_started", w.state, LifecycleEventPayload{
		Agent: "", Provider: "", FailureSignature: "", Artifacts: []ArtifactRef{},
	})
	return nil
}

func (w *runtimeWorkflow) failExecutionErrorLocked(taskID string, executionErr ExecutionError, status PhaseStatus) error {
	if executionErr.Category == CategoryCancelled {
		status = PhaseStatusCancelled
	}
	if status == "" {
		status = PhaseStatusFailure
	}
	if executionErr.Phase == "" {
		executionErr.Phase = w.state
	}
	if executionErr.Message == "" {
		executionErr.Message = executionErr.Cause
	}
	w.results[w.state] = PhaseResult{Status: status, Summary: executionErr.Message, Errors: []ExecutionError{executionErr}}
	if IsValidTransition(w.state, PhaseFailed) {
		w.failedFromPhase = w.state
		w.failedTaskID = taskID
		w.state = PhaseFailed
	}
	w.emit("phase_failed", executionErr.Phase, LifecycleEventPayload{
		Agent:            executionErr.Component,
		Provider:         executionErr.Source,
		FailureSignature: executionErr.Signature().String(),
		Artifacts:        []ArtifactRef{},
	})
	return fmt.Errorf("workflow %s failed: %s", strings.ToLower(string(executionErr.Phase)), executionErr.Message)
}

func nextWorkflowPhase(phases []Phase, current Phase) Phase {
	for i, phase := range phases {
		if phase != current {
			continue
		}
		if i+1 < len(phases) {
			return phases[i+1]
		}
		if current == PhaseVerify {
			return PhaseDone
		}
	}
	return ""
}

func (w *runtimeWorkflow) failLocked(taskID, component, source, category, message string, retryable bool, status PhaseStatus) error {
	if status == "" {
		status = PhaseStatusFailure
	}
	phase := w.state
	w.results[phase] = PhaseResult{Status: status, Summary: message, Errors: []ExecutionError{{Phase: phase, Component: component, Source: source, Category: category, Cause: message, Message: message, Retryable: retryable}}}
	if IsValidTransition(w.state, PhaseFailed) {
		w.failedFromPhase = phase
		w.failedTaskID = taskID
		w.state = PhaseFailed
	}
	errObj := ExecutionError{Phase: phase, Component: component, Source: source, Category: category, Cause: message, Message: message, Retryable: retryable}
	w.emit("phase_failed", phase, LifecycleEventPayload{
		Agent:            component,
		Provider:         source,
		FailureSignature: errObj.Signature().String(),
		Artifacts:        []ArtifactRef{},
	})
	return fmt.Errorf("workflow %s failed: %s", strings.ToLower(string(phase)), message)
}

// failedTask returns the task whose failure moved the workflow into
// PhaseFailed, or "" for a structural failure or a workflow that has not failed.
func (w *runtimeWorkflow) failedTask() string {
	if w == nil {
		return ""
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.state != PhaseFailed {
		return ""
	}
	return w.failedTaskID
}

// reconcileFailure recovers the workflow from PhaseFailed when taskID is
// exactly the task whose terminal failure caused the most recent transition
// into PhaseFailed. PhaseFailed has no entry in allowedTransitions, so
// nothing else can ever move the workflow out of it; without this, a
// reconcile_task call that supplies valid objective evidence for the failing
// task (see ValidateResolution) still leaves the run permanently wedged,
// because CommitTaskResolution only updated the TodoItem, never the runtime
// workflow's own phase state. Structural failures (bad config, invalid phase
// transition) carry no failedTaskID and are therefore never reconcilable this
// way — only a task-triggered failure can be recovered by resolving that
// task. Returns true if the workflow left PhaseFailed as a result.
func (w *runtimeWorkflow) reconcileFailure(taskID string) bool {
	if !w.Enabled() || strings.TrimSpace(taskID) == "" {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reconcileFailureLocked(taskID)
}

func (w *runtimeWorkflow) reconcileFailureLocked(taskID string) bool {
	if w.state != PhaseFailed || w.failedTaskID == "" || w.failedTaskID != taskID {
		return false
	}
	phase := w.failedFromPhase
	w.state = phase
	delete(w.results, phase)
	w.failedTaskID = ""
	w.failedFromPhase = ""
	w.emit("phase_started", phase, LifecycleEventPayload{
		Agent: "", Provider: "", FailureSignature: "", Artifacts: []ArtifactRef{},
	})
	return true
}

func (w *runtimeWorkflow) reconcileCollectedFailure(taskID string, phase Phase, original map[Phase]PhaseResult) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	// The caller's journal proof attributes the blocked or cancelled phase to
	// the repaired task; any other failure keeps the workflow closed.
	status := original[phase].Status
	if w.state != PhaseFailed || taskID == "" || status != PhaseStatusBlocked && status != PhaseStatusCancelled || !sameCanonicalEvidence(w.results, original) {
		return false
	}
	w.failedTaskID, w.failedFromPhase = taskID, phase
	return w.reconcileFailureLocked(taskID)
}

func (w *runtimeWorkflow) fail(component, source, category, message string, retryable bool) error {
	if !w.Enabled() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == PhaseDone || w.state == PhaseFailed {
		return nil
	}
	return w.failLocked("", component, source, category, message, retryable, PhaseStatusFailure)
}

// cancel records an operator/context cancellation as a typed phase outcome.
// The workflow still enters its terminal failed state so no later phase can
// run, but durable projections can distinguish an intentional stop from an
// internal scheduler defect.
func (w *runtimeWorkflow) cancel(component, source, message string) error {
	if !w.Enabled() {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state == PhaseDone || w.state == PhaseFailed {
		return nil
	}
	return w.failLocked("", component, source, CategoryCancelled, message, false, PhaseStatusCancelled)
}

func (w *runtimeWorkflow) verificationSatisfied() bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return (w.state == PhaseVerify || w.state == PhaseDone) && w.results[PhaseVerify].Status == PhaseStatusSuccess
}

func (w *runtimeWorkflow) requireFinished() error {
	if !w.Enabled() {
		return nil
	}
	w.mu.Lock()
	if w.state == PhaseVerify && w.results[PhaseVerify].Status == PhaseStatusSuccess {
		w.state = PhaseDone
	}
	defer w.mu.Unlock()
	if w.state != PhaseDone {
		return fmt.Errorf("workflow verification gate is not satisfied: current phase is %s", w.state)
	}
	if w.results[PhaseVerify].Status != PhaseStatusSuccess {
		return fmt.Errorf("workflow verification gate is not satisfied: verify phase did not succeed")
	}
	return nil
}

func (w *runtimeWorkflow) executionContext() ExecutionContext {
	if !w.Enabled() {
		return ExecutionContext{}
	}
	w.mu.RLock()
	phase := w.state
	root := w.repositoryRoot
	w.mu.RUnlock()
	return w.executionContextAt(phase, root)
}

func (w *runtimeWorkflow) executionContextAt(phase Phase, repositoryRoot string) ExecutionContext {
	if !w.Enabled() {
		return ExecutionContext{}
	}
	return ExecutionContext{
		Team: w.team, CurrentPhase: phase, RepositoryRoot: repositoryRoot,
		Workflow:     Workflow{Phases: append([]Phase(nil), w.phases...)},
		Capabilities: w.capabilities, RuntimeWorkspace: w.workspace,
		ArtifactPaths: map[string]string{
			"root":      filepath.ToSlash(w.workspace.Root),
			"artifacts": filepath.ToSlash(filepath.Join(w.workspace.Root, "artifacts")),
			"logs":      filepath.ToSlash(filepath.Join(w.workspace.Root, "logs")),
			"phases":    filepath.ToSlash(filepath.Join(w.workspace.Root, "phases")),
			"receipts":  filepath.ToSlash(filepath.Join(w.workspace.Root, "receipts")),
		},
		Policies: w.policies,
	}
}

func (w *runtimeWorkflow) setRepositoryRoot(root string) {
	if w == nil || strings.TrimSpace(root) == "" {
		return
	}
	w.mu.Lock()
	w.repositoryRoot = root
	w.mu.Unlock()
}

// runtimeAllowedPaths adds the runtime-owned workspace to the per-worker path
// allowance without mutating agent configuration. Source/project paths remain
// governed by the existing team and agent policy; execution receipts and
// generated artifacts always have a controlled writable destination.
func (c *Coordinator) runtimeAllowedPaths(paths []string) []string {
	result := append([]string(nil), paths...)
	if c == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() {
		return result
	}
	root := c.phaseWorkflow.executionContext().RuntimeWorkspace.Root
	for _, path := range result {
		if filepath.Clean(path) == filepath.Clean(root) {
			return result
		}
	}
	return append(result, root)
}

// runtimeAllowedWritePaths explicitly isolates write operations to the runtime workspace
// when a workflow is active, rejecting modifications to the underlying source.
func (c *Coordinator) runtimeAllowedWritePaths() []string {
	if c == nil || c.phaseWorkflow == nil || !c.phaseWorkflow.Enabled() {
		return nil
	}
	return []string{c.phaseWorkflow.executionContext().RuntimeWorkspace.Root}
}

func (w *runtimeWorkflow) snapshot() (Phase, map[Phase]PhaseResult, string, *RetryState) {
	if !w.Enabled() {
		return "", nil, "", nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	results := make(map[Phase]PhaseResult, len(w.results))
	for phase, result := range w.results {
		results[phase] = result
	}
	var retryStateCopy *RetryState
	if w.retryState != nil {
		retryStateCopy = NewRetryState()
		retryStateCopy.Attempts = copyRetryAttempts(w.retryState.Attempts)
	}
	return w.state, results, w.workspace.Root, retryStateCopy
}

func (w *runtimeWorkflow) restore(state Phase, results map[Phase]PhaseResult, root string, retryState *RetryState) error {
	if !w.Enabled() || state == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if root != "" && filepath.Clean(root) != filepath.Clean(w.workspace.Root) {
		return fmt.Errorf("runtime workspace checkpoint does not match configured workspace")
	}
	valid := state == PhaseInit || state == PhaseDone || state == PhaseFailed
	for _, phase := range w.phases {
		valid = valid || phase == state
	}
	if !valid {
		return fmt.Errorf("invalid workflow state in checkpoint: %s", state)
	}
	if state == PhaseDone && results[PhaseVerify].Status != PhaseStatusSuccess {
		return fmt.Errorf("invalid workflow transition: DONE requires VERIFY SUCCESS")
	}
	if state != PhaseInit && state != PhaseFailed && state != PhaseDone {
		for _, phase := range w.phases {
			if phase == state {
				break
			}
			if results[phase].Status != PhaseStatusSuccess {
				return fmt.Errorf("invalid workflow transition: phase %s reached but preceding phase %s did not succeed", state, phase)
			}
		}
	}
	w.state = state
	if state == PhaseInit {
		w.failedTaskID, w.failedFromPhase = "", ""
	}
	w.results = make(map[Phase]PhaseResult, len(results))
	for phase, result := range results {
		w.results[phase] = result
	}
	if retryState != nil {
		w.retryState = NewRetryState()
		w.retryState.Attempts = copyRetryAttempts(retryState.Attempts)
	}
	return nil
}

func validateRuntimeWorkflowTeam(session *TeamSession, registry *ProviderRegistry) error {
	if session == nil || len(session.Config.Workflow.Phases) == 0 {
		return nil
	}
	phases, err := normalizeWorkflowPhases(session.Config.Workflow.Phases)
	if err != nil {
		return err
	}
	if err := validateWorkflowPhasePolicy(phases, session.Config.Policies.AllowPhaseSkip); err != nil {
		return err
	}
	if err := validateWorkflowCapabilities(session.Config.Capabilities.Required, registry); err != nil {
		return err
	}

	if !session.Config.Delegation.BindTaskGoalContracts {
		return fmt.Errorf("workflow requires delegation.bind-task-goal-contracts: true so phases are runtime-owned")
	}
	if session.Config.Delegation.RequireExactInitialBatch || session.Config.Delegation.BindInitialTaskContracts {
		return fmt.Errorf("workflow cannot combine delegation.initial-batch with runtime-owned phase dispatch")
	}
	configured := make(map[Phase]bool, len(phases))
	for _, phase := range phases {
		configured[phase] = true
	}
	seen := make(map[Phase]bool, len(phases))
	verifyHasObjectiveCheck := false
	contractIDs := make(map[string]bool, len(session.ContractTasks))
	for i := range session.ContractTasks {
		task := &session.ContractTasks[i]
		phase := Phase(strings.ToUpper(strings.TrimSpace(string(task.Phase))))
		if phase == "" {
			return fmt.Errorf("workflow task %q must declare phase", task.ID)
		}
		if !configured[phase] {
			return fmt.Errorf("workflow task %q declares phase %q outside configured workflow", task.ID, task.Phase)
		}
		if strings.TrimSpace(task.ID) == "" {
			return fmt.Errorf("workflow tasks must declare an explicit id")
		}
		if strings.TrimSpace(task.WhenGoalContains) != "" {
			return fmt.Errorf("workflow task %q cannot declare when-goal-contains; dispatch it by contract_id", task.ID)
		}
		if strings.TrimSpace(task.Agent) == "" {
			return fmt.Errorf("workflow task %q must declare agent", task.ID)
		}
		if session.Agents[strings.ToLower(strings.TrimSpace(task.Agent))] == nil {
			return fmt.Errorf("workflow task %q references unknown agent %q", task.ID, task.Agent)
		}
		if task.Action != nil {
			if !phaseAllowsAction(phase, string(task.SideEffect)) {
				return fmt.Errorf("workflow task %q declares a mutating action outside execute phase", task.ID)
			}
			capability := normalizeCapability(task.Action.Capability)
			if capability == "" || strings.TrimSpace(task.Action.Type) == "" {
				return fmt.Errorf("workflow task %q action requires capability and type", task.ID)
			}
			if !containsCapability(session.Config.Capabilities.Required, capability) {
				return fmt.Errorf("workflow task %q action capability %q is not required by the team", task.ID, capability)
			}
		}
		if phase == PhaseVerify && (strings.TrimSpace(task.Verify) != "" || task.VerifySpec != nil) {
			verifyHasObjectiveCheck = true
		}
		task.Phase = phase
		contractID := runtimeContractID(*task)
		if contractIDs[contractID] {
			return fmt.Errorf("workflow task contract ID %q is duplicated", contractID)
		}
		contractIDs[contractID] = true
		if !task.Optional {
			seen[phase] = true
		}
	}
	for _, phase := range phases {
		if !seen[phase] {
			return fmt.Errorf("workflow phase %s has no static task contract", strings.ToLower(string(phase)))
		}
	}
	if session.Config.Verification.Required && !verifyHasObjectiveCheck {
		return fmt.Errorf("workflow verification is required but no verify-phase static contract declares verify or verify-spec")
	}
	return nil
}

func containsCapability(capabilities []string, capability string) bool {
	for _, configured := range capabilities {
		if normalizeCapability(configured) == capability {
			return true
		}
	}
	return false
}

func runtimeContractID(task TaskDef) string {
	return strings.TrimSpace(task.ID)
}

func validateWorkflowCapabilities(required []string, registry *ProviderRegistry) error {
	for _, cap := range required {
		if registry == nil || !registry.Has(cap) {
			return fmt.Errorf("workflow requires unsupported capability %q", cap)
		}
	}
	return nil
}
