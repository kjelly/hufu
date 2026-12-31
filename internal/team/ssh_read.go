package team

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// A static action prepares arguments only. The declared read still runs
// through the built-in tool, its policy gate and the step receipt publisher.
func isSSHReadAction(t TaskDef) bool {
	return t.Action != nil && t.Action.Type == "prepare_ssh_reads"
}

type sshReadPlan struct {
	Target     string `json:"target_id"`
	Operations map[string]struct {
		Params map[string]any `json:"params"`
		Lines  int            `json:"max_lines"`
	} `json:"operations"`
}

func (p sshReadPlan) validate(snap *sshpolicy.PolicySnapshot) error {
	if len(p.Operations) == 0 || snap == nil || len(snap.Targets) != 1 || snap.AllowMutations {
		return fmt.Errorf("restricted SSH requires a nonempty read plan and a single read-only target")
	}
	for id, read := range p.Operations {
		op := snap.Operations[id]
		if !snap.TargetOperations[p.Target][id] || op.Mode != sshpolicy.OperationModeReadOnly || read.Params == nil || read.Lines <= 0 {
			return fmt.Errorf("restricted SSH read %q is not authorized on %q", id, p.Target)
		}
		if _, _, err := sshpolicy.ValidateOperationParams(op, read.Params); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) checkSSHReadSelection(task TaskDef, target string) error {
	snapshot := c.RunInputSnapshot()
	if snapshot == nil || snapshot.ID != task.RunInputSnapshotID || snapshot.SnapshotHash != task.RunInputSnapshotHash || ValidateRunInputSnapshot(snapshot) != nil {
		return fmt.Errorf("missing frozen inputs for restricted SSH")
	}
	for _, b := range task.ActionInputBindings {
		if b.Target != "/target_id" {
			continue
		}
		for _, input := range snapshot.Inputs {
			var selected string
			if input.Name == b.Input && (input.Source == RunInputSourceCLI || input.Source == RunInputSourceFile) && json.Unmarshal(input.CanonicalValue, &selected) == nil && selected != "" && selected == target {
				return nil
			}
		}
	}
	return fmt.Errorf("restricted SSH requires an explicitly selected matching target")
}

func (c *Coordinator) executeSSHWorkflowAction(ctx context.Context, task TaskDef, id string, attempt int, prepared ActionResult) (ActionResult, error) {
	if isSSHBatchAction(task) {
		return c.executeSSHBatch(ctx, sshChangeAttempt{task: task, id: id, attempt: attempt}, prepared)
	}
	if isSSHChangeAction(task) {
		return c.executeSSHChange(ctx, task, id, attempt, prepared)
	}
	if c.unattended || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled || !c.phaseWorkflow.Enabled() || task.SideEffect != SideEffectNone || task.CatalogAction != nil || c.EventStore() == nil {
		return ActionResult{}, fmt.Errorf("restricted SSH reads require an attended, journaled read-only workflow and operator policy")
	}
	raw, err := json.Marshal(prepared.Outputs)
	if err != nil {
		return ActionResult{}, err
	}
	var plan sshReadPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return ActionResult{}, err
	}
	if err := c.checkSSHReadSelection(task, plan.Target); err != nil {
		return ActionResult{}, err
	}
	agent, _, err := c.AgentPool().ResolveAgentName(task.Agent)
	if err != nil {
		return ActionResult{}, err
	}
	bound, err := c.bindRestrictedSSHContext(ctx, agent, id, attempt)
	if err != nil {
		return ActionResult{}, err
	}
	policy, ok := tools.GetRestrictedSSHContext(bound)
	if !ok || policy.Snapshot == nil {
		return ActionResult{}, fmt.Errorf("missing restricted SSH policy snapshot")
	}
	if err := plan.validate(policy.Snapshot); err != nil {
		return ActionResult{}, err
	}
	if c.phaseWorkflow.State() == PhasePrepare && len(task.Execution.Steps) == 0 {
		return prepared, nil
	}
	if c.phaseWorkflow.State() != PhaseExecute || len(task.Execution.Steps) != 1 {
		return ActionResult{}, fmt.Errorf("expected one SSH step in the execute phase")
	}
	if err := c.recheckSSHReads(c.RunInputSnapshot()); err != nil {
		return ActionResult{}, err
	}
	step := task.Execution.Steps[0]
	operation, _ := step.Input["operation_id"].(string)
	if step.Tool != "ssh" || step.Effect != ExecutionEffectRead || len(step.Input) != 1 || operation == "" || len(step.References)+len(step.Outputs) != 0 {
		return ActionResult{}, fmt.Errorf("expected one declared SSH read with a fixed operation_id")
	}
	read, requested := plan.Operations[operation]
	observation := map[string]any{"target_id": plan.Target, "operation_id": operation, "requested": requested}
	if requested {
		step.Input = map[string]any{"target_id": plan.Target, "operation_id": operation, "params": read.Params}
		if err := c.runSSHRead(bound, task, id, attempt, step, read.Lines, observation); err != nil {
			return ActionResult{}, err
		}
	}
	return ActionResult{Outputs: map[string]any{"observation": observation}}, nil
}

func (c *Coordinator) runSSHRead(ctx context.Context, task TaskDef, id string, attempt int, step ExecutionStep, lines int, observation map[string]any) error {
	if c.unattended && isSSHBatchAction(task) {
		if err := c.reserveSSHRead(ctx, task, id, attempt, task.ContractID, 1+min(2, task.MaxRetries)); err != nil {
			return err
		}
	}
	input, err := json.Marshal(step.Input)
	if err != nil {
		return err
	}
	ctx, read := tools.BindSSHRead(ctx, string(input), lines)
	task.Execution.Steps = []ExecutionStep{step}
	declared := &coordinatorDeclaredToolRunner{c: c}
	runner := StructuredStepRunnerFunc(func(ctx context.Context, request StructuredStepRequest) (ExecutionStepResult, error) {
		result, err := declared.RunStructuredStep(ctx, request)
		if code, cause := read.Failure(); cause != nil {
			result.ExitCode = code
			return result, &ActionCommandError{Cause: cause, ExitCode: &code, Diagnostic: cause.Error()}
		}
		return result, err
	})
	result, err := c.runStructuredSteps(ctx, id, attempt, runner, task)
	if err != nil {
		// EX_TEMPFAIL is the guard's only transient read disposition. An
		// OpenSSH 255 could be a key or authentication failure.
		if code, cause := read.Failure(); c.unattended && isSSHBatchAction(task) && task.SideEffect == SideEffectNone && cause != nil && code == 75 && ctx.Err() == nil && c.hasProviderRecoveryBudget() {
			return &sshTemporaryRead{err}
		}
		return err
	}
	receipt := result.Receipts[0]
	registry, err := c.taskStepReceiptRegistry(id, attempt)
	if err != nil {
		return err
	}
	if err := registry.ValidateSuccessfulContract(id, attempt, task.Execution, []string{receipt.ID}); err != nil {
		return err
	}
	output, truncated, err := read.Observation()
	if err != nil {
		return err
	}
	if receipt.Stdout != output || receipt.InputSHA256 != structuredInputDigest(step.Input) {
		return fmt.Errorf("restricted SSH receipt differs from the executed read")
	}
	observation["receipt_id"] = receipt.ID
	observation["started_at"] = receipt.StartedAt.Format(time.RFC3339Nano)
	observation["finished_at"] = receipt.FinishedAt.Format(time.RFC3339Nano)
	observation["exit_code"] = receipt.ExitCode
	observation["params"] = step.Input["params"]
	observation["truncated"] = truncated
	if isSSHChangeAction(task) || (isSSHBatchAction(task) && observation["operation_id"] != step.Input["operation_id"]) {
		if params, ok := step.Input["params"].(map[string]any); ok && c.unattended {
			request, _ := params["request_id"].(string)
			return decodeSSHGuard(read.Stdout(), truncated, request, observation)
		}
		return decodeSSHState(read.Stdout(), truncated, observation)
	}
	observation["data"] = fenceUntrusted("untrusted remote data", output)
	return nil
}

// Re-admit the original policy for completed reads too. Later tasks must
// not silently start a new inventory generation in the same frozen run.
func (c *Coordinator) recheckSSHReads(snapshot *RunInputSnapshot) error {
	if c.session == nil || !slices.ContainsFunc(c.session.ContractTasks, isSSHWorkflowAction) {
		return nil
	}
	if snapshot == nil || ValidateRunInputSnapshot(snapshot) != nil || (c.unattended && !c.HasSSHBatch()) || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled || c.sshBindings == nil {
		return fmt.Errorf("attended restricted SSH is required")
	}
	for _, item := range c.taskTracker.TodoList().Items() {
		if item.RunInputSnapshotID != snapshot.ID || item.Status != TaskDone || !isSSHWorkflowAction(taskDefFromTodoItem(item)) {
			continue
		}
		def, _, err := c.AgentPool().ResolveAgentName(item.Agent)
		if err != nil {
			return err
		}
		key := restrictedSSHSnapshotKeyFor(item.ID, restrictedSSHAgentID(def))
		cache := c.sshBindings
		cache.mu.Lock()
		if !cache.loaded {
			err = c.restrictedSSHBindingOwner().loadRestrictedSSHBindingsLocked(cache)
		}
		_, exists := cache.byKey[key]
		cache.mu.Unlock()
		if err != nil {
			return err
		}
		if !exists || item.RunInputSnapshotHash != snapshot.SnapshotHash {
			return fmt.Errorf("missing original restricted SSH approval for %q", item.ID)
		}
		bound, err := c.bindRestrictedSSHContext(context.Background(), def, item.ID, item.Retries+1)
		if err != nil {
			return err
		}
		policy, ok := tools.GetRestrictedSSHContext(bound)
		if !ok || policy.Snapshot == nil {
			return fmt.Errorf("missing original restricted SSH policy snapshot")
		}
		_, digest, err := sshpolicy.LoadInventoryFile(policy.Snapshot.InventoryPath)
		if err != nil || digest != policy.Snapshot.InventoryDigest {
			return fmt.Errorf("restricted SSH inventory has changed; reauthorize the request")
		}
	}
	return nil
}

type sshTemporaryRead struct{ error }

func (e *sshTemporaryRead) Unwrap() error { return e.error }

// Charge the logical read before transport so a new process, task ID or
// concurrent recovery cannot reset the attempt count.
func (c *Coordinator) reserveSSHRead(ctx context.Context, task TaskDef, id string, attempt int, stage string, limit int) error {
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return err
	}
	prefix := fmt.Sprintf("ssh-read:%s:%s:", task.RunInputSnapshotID, stage)
	n := 1
	for _, event := range events {
		if strings.HasPrefix(event.IdempotencyKey, prefix) {
			n++
		}
	}
	if n > limit {
		return fmt.Errorf("SSH read recovery budget exhausted")
	}
	event := RunEvent{ID: generateEventID(), Type: string(EventPolicyDecision), BranchID: c.activeBranchID(), TaskID: id, Attempt: attempt, Actor: "coordinator", IdempotencyKey: fmt.Sprintf("%s%d", prefix, n), Payload: json.RawMessage(`{"kind":"ssh_read_reserved"}`)}
	stored, err := c.EventStore().AppendPersistedContext(ctx, event)
	if err != nil {
		return err
	}
	if stored.ID != event.ID {
		return fmt.Errorf("concurrent SSH read reservation")
	}
	return nil
}
