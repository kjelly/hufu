package team

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/kjelly/hufu/internal/tools"
)

// A committed intent without its dispatch receipt covers both crash windows.
// A read can tell the operator what exists now, never who caused the change.
func (c *Coordinator) reconcileSSHIntent(ctx context.Context) error {
	if c.HasSSHBatch() {
		return c.resumeSSHBatch(ctx)
	}
	if c.session == nil || !slices.ContainsFunc(c.session.ContractTasks, isSSHChangeAction) || c.phaseWorkflow.State() != PhaseExecute {
		return nil
	}
	snapshot := c.RunInputSnapshot()
	if snapshot == nil || c.unattended || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled || c.EventStore() == nil {
		return fmt.Errorf("cannot reconcile without original SSH admission")
	}
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.IdempotencyKey != sshIntentKey(snapshot.ID) {
			continue
		}
		item := c.todoItemByID(event.TaskID)
		var intent sshIntent
		if item == nil || event.Type != string(EventPolicyDecision) || json.Unmarshal(event.Payload, &intent) != nil || intent.Kind != "ssh_change_intent" || intent.InputHash != snapshot.SnapshotHash || item.RunInputSnapshotID != snapshot.ID || item.ContractID != intent.Change.Dispatch || !isSSHChangeAction(taskDefFromTodoItem(item)) {
			return fmt.Errorf("SSH intent cannot be verified; reconcile manually")
		}
		// The verifier consumes a completed dispatch receipt.
		if item.Status == TaskDone {
			return nil
		}
		return c.observeUnknownSSHChange(ctx, item, event, intent)
	}
	return nil
}

func (c *Coordinator) observeUnknownSSHChange(ctx context.Context, item *TodoItem, event RunEvent, intent sshIntent) error {
	observation, err := c.readInterruptedSSHChange(ctx, item, event, intent)
	if err != nil {
		return fmt.Errorf("SSH change outcome unknown; reconcile manually: %w", err)
	}
	state := observation["state"].(sshInstance)
	if err := c.emitEvent(string(EventPolicyDecision), "coordinator", item.ID, map[string]any{"kind": "ssh_change_reconciliation", "intent_id": event.ID, "before": intent.Before, "observed": state, "outcome": "unknown"}); err != nil {
		return err
	}
	return fmt.Errorf("SSH change outcome unknown; prior instance %q, now %q running=%t healthy=%t; reconcile manually, do not resend", intent.Before.Instance, state.Instance, state.Running, state.Healthy)
}

func (c *Coordinator) readInterruptedSSHChange(ctx context.Context, item *TodoItem, event RunEvent, intent sshIntent) (map[string]any, error) {
	task := taskDefFromTodoItem(item)
	if !isSSHBatchAction(task) {
		if err := c.checkSSHReadSelection(task, intent.Change.Target); err != nil {
			return nil, err
		}
	}
	if err := c.validateMaterializedActionIdentity(task); err != nil {
		return nil, err
	}
	def, _, err := c.AgentPool().ResolveAgentName(item.Agent)
	if err != nil {
		return nil, err
	}
	ctx, err = c.bindRestrictedSSHContext(ctx, def, item.ID, event.Attempt)
	if err != nil {
		return nil, err
	}
	policy, ok := tools.GetRestrictedSSHContext(ctx)
	if !ok || policy.Snapshot == nil || policy.Snapshot.PolicyVersion != intent.Policy || len(task.Execution.Steps) != 1 || task.Execution.Steps[0].Input["operation_id"] != intent.Change.Probe {
		return nil, fmt.Errorf("SSH change policy or probe changed")
	}
	x := sshChangeAttempt{sshChange: intent.Change}
	args := x.input(x.Probe, x.guardParams())
	input, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	ctx, read := tools.BindSSHRead(ctx, string(input), 100)
	result, err := (&coordinatorDeclaredToolRunner{c: c}).RunStructuredStep(ctx, StructuredStepRequest{TaskID: item.ID, Attempt: event.Attempt, Step: ExecutionStep{ID: "reconcile", Tool: "ssh", Effect: ExecutionEffectRead}, ResolvedInput: args})
	if err != nil {
		return nil, err
	}
	output, truncated, err := read.Observation()
	if err != nil || result.ExitCode != 0 || output != result.Stdout {
		return nil, fmt.Errorf("SSH reconciliation read failed")
	}
	observation := map[string]any{}
	if x.Request != "" {
		return observation, decodeSSHGuard(read.Stdout(), truncated, x.Request, observation)
	}
	if err := decodeSSHState(read.Stdout(), truncated, observation); err != nil {
		return nil, err
	}
	return observation, nil
}
