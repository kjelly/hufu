package team

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// The trusted provider selects logical operations and source contracts.
// The runtime owns the replace-if-current protocol and all SSH calls.
type sshChange struct {
	Request   string         `json:"request_id,omitempty"`
	Position  int            `json:"position,omitempty"`
	Target    string         `json:"target_id"`
	Operation string         `json:"operation_id"`
	Params    map[string]any `json:"params"`
	Probe     string         `json:"probe"`
	Preview   bool           `json:"preview"`
	Baseline  string         `json:"baseline_contract"`
	Plan      string         `json:"plan_contract"`
	Review    string         `json:"review_contract"`
	Dispatch  string         `json:"dispatch_contract"`
}

type sshInstance struct {
	Instance string `json:"instance_id"`
	Running  bool   `json:"running"`
	Healthy  bool   `json:"healthy"`
}

var sshInstanceID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func decodeSSHState(output string, truncated bool, observation map[string]any) error {
	var state sshInstance
	var fields map[string]any
	if truncated || jsonv2.Unmarshal([]byte(output), &state, jsonv2.RejectUnknownMembers(true)) != nil ||
		json.Unmarshal([]byte(output), &fields) != nil || fields["running"] == nil || fields["healthy"] == nil || !sshInstanceID.MatchString(state.Instance) {
		return fmt.Errorf("missing or invalid SSH instance health evidence")
	}
	observation["state"] = state
	return nil
}

func isSSHChangeAction(t TaskDef) bool {
	return t.Action != nil && t.Action.Type == "prepare_ssh_change"
}
func isSSHWorkflowAction(t TaskDef) bool {
	return isSSHReadAction(t) || isSSHChangeAction(t) || isSSHBatchAction(t)
}

type sshChangeAttempt struct {
	grant *sshBatchGrant
	sshChange
	task    TaskDef
	id      string
	attempt int
	snap    *sshpolicy.PolicySnapshot
	branch  string
}

func (c *Coordinator) executeSSHChange(ctx context.Context, task TaskDef, id string, attempt int, prepared ActionResult) (ActionResult, error) {
	if c.unattended || tools.IsUnattended(ctx) || c.EventStore() == nil || !c.phaseWorkflow.Enabled() || task.CatalogAction != nil || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled {
		return ActionResult{}, fmt.Errorf("SSH change requires an attended, journaled restricted workflow")
	}
	x := sshChangeAttempt{task: task, id: id, attempt: attempt}
	raw, err := json.Marshal(prepared.Outputs)
	_, modePresent := prepared.Outputs["preview"].(bool)
	if err != nil || !modePresent || json.Unmarshal(raw, &x.sshChange) != nil || x.Params == nil || x.Operation == "" || x.Baseline == "" || x.Plan == "" || x.Review == "" || x.Dispatch == "" {
		return ActionResult{}, fmt.Errorf("incomplete SSH change contract")
	}
	if err := c.checkSSHReadSelection(task, x.Target); err != nil {
		return ActionResult{}, err
	}
	if err := c.recheckSSHReads(c.RunInputSnapshot()); err != nil {
		return ActionResult{}, err
	}
	def, _, err := c.AgentPool().ResolveAgentName(task.Agent)
	if err != nil {
		return ActionResult{}, err
	}
	ctx, err = c.bindRestrictedSSHContext(ctx, def, id, attempt)
	if err != nil {
		return ActionResult{}, err
	}
	policy, ok := tools.GetRestrictedSSHContext(ctx)
	x.snap = policy.Snapshot
	if !ok || x.snap == nil || len(x.snap.Targets) != 1 || !x.snap.TargetOperations[x.Target][x.Probe] || x.snap.Operations[x.Probe].Mode != sshpolicy.OperationModeReadOnly {
		return ActionResult{}, fmt.Errorf("unauthorized SSH status probe")
	}
	if _, _, err := sshpolicy.ValidateOperationParams(x.snap.Operations[x.Probe], x.Params); err != nil {
		return ActionResult{}, err
	}
	return c.runSSHChangeStage(ctx, x, prepared)
}

func (c *Coordinator) runSSHChangeStage(ctx context.Context, x sshChangeAttempt, prepared ActionResult) (ActionResult, error) {
	task := x.task
	if c.phaseWorkflow.State() == PhasePrepare && task.SideEffect == SideEffectNone && !x.snap.AllowMutations {
		return prepared, nil
	}
	if c.phaseWorkflow.State() != PhaseExecute || len(task.Execution.Steps) != 1 {
		return ActionResult{}, fmt.Errorf("expected one declared SSH status probe in execute")
	}
	step := task.Execution.Steps[0]
	if step.Tool != "ssh" || step.Effect != ExecutionEffectRead || step.Input["operation_id"] != x.Probe || len(step.Input) != 1 || len(step.Outputs)+len(step.References) != 0 {
		return ActionResult{}, fmt.Errorf("unexpected SSH change step")
	}
	if task.ContractID == x.Dispatch {
		if task.SideEffect != SideEffectInfraMutation || task.Recovery != RecoveryManual || task.Execution.AllowsReplay == nil || *task.Execution.AllowsReplay {
			return ActionResult{}, fmt.Errorf("SSH dispatch must be manual recovery only")
		}
		return c.dispatchSSHChange(ctx, x)
	}
	if task.SideEffect != SideEffectNone || x.snap.AllowMutations {
		return ActionResult{}, fmt.Errorf("SSH observer must be read-only")
	}
	if task.ContractID != x.Baseline {
		return c.verifySSHChange(ctx, x)
	}
	before, err := c.probeSSHChange(ctx, x)
	if err != nil {
		return ActionResult{}, err
	}
	if !before["state"].(sshInstance).Running {
		return ActionResult{}, fmt.Errorf("instance is stopped; change refused")
	}
	return decodeActionResult(map[string]any{"outputs": map[string]any{"baseline": before}})
}

func (x sshChangeAttempt) input(operation string, params map[string]any) map[string]any {
	return map[string]any{"target_id": x.Target, "operation_id": operation, "params": params}
}

func (c *Coordinator) probeSSHChange(ctx context.Context, x sshChangeAttempt) (map[string]any, error) {
	step := x.task.Execution.Steps[0]
	step.Input = x.input(x.Probe, x.guardParams())
	observation := x.input(x.Operation, x.Params)
	observation["environment"] = x.snap.Targets[x.Target].Environment
	observation["inventory_digest"] = x.snap.InventoryDigest
	if err := c.runSSHRead(ctx, x.task, x.id, x.attempt, step, 100, observation); err != nil {
		return nil, err
	}
	if x.grant != nil {
		// The observation remains useful to an operator when the subsequent
		// precondition or verification rejects the action result.
		if err := c.recordSSHGuardObservation(x, observation, ""); err != nil {
			return nil, err
		}
		observation["params"] = x.Params
		if x.task.ContractID == x.Baseline || x.task.ContractID == x.Dispatch {
			if observation["remote_receipt"] != (sshRemoteReceipt{Request: x.Request, Status: "unused"}) {
				return nil, fmt.Errorf("SSH guard cannot confirm unused request")
			}
		}
	}
	return observation, nil
}

func (c *Coordinator) sshBaseline(ctx context.Context, x sshChangeAttempt) (sshInstance, *TodoItem, error) {
	value, item, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{Name: "baseline", TaskID: x.Baseline}, "baseline")
	if err != nil {
		return sshInstance{}, nil, err
	}
	var baseline struct {
		Target    string         `json:"target_id"`
		Operation string         `json:"operation_id"`
		Params    map[string]any `json:"params"`
		Digest    string         `json:"inventory_digest"`
		State     sshInstance    `json:"state"`
	}
	raw, err := json.Marshal(value)
	if err != nil || json.Unmarshal(raw, &baseline) != nil || item.ContractID != x.Baseline || !baseline.State.Running || !sshInstanceID.MatchString(baseline.State.Instance) || baseline.Target != x.Target || baseline.Operation != x.Operation || !equalJSONValues(baseline.Params, x.Params) || baseline.Digest != x.snap.InventoryDigest {
		return sshInstance{}, nil, fmt.Errorf("SSH baseline differs from frozen request")
	}
	return baseline.State, item, nil
}

func (c *Coordinator) sshDecisionSource(ctx context.Context, x sshChangeAttempt, contract, source string) (*TodoItem, error) {
	items := c.taskTracker.TodoList().Items()
	origins, err := c.recoveredTaskOutputOrigins(ctx, items)
	if err != nil {
		return nil, err
	}
	run := coordinatorRuntimeRunID(c)
	item, err := uniqueTaskOutputSource(items, contract, run, origins)
	if err != nil {
		return nil, err
	}
	if item.ContractID != contract || item.RunInputSnapshotID != x.task.RunInputSnapshotID || item.RunInputSnapshotHash != x.task.RunInputSnapshotHash ||
		item.ResultContract == nil || item.TypedResult == nil || item.TypedResult.StructuredPayload == nil || item.TypedResult.Status != TaskResultStatusSuccess ||
		!slices.Contains(item.EvidenceFrom, source) || ValidatePersistedResultPayloadReceipt(item, taskOutputOriginRun(run, item.ID, []map[string]string{origins})) != nil {
		return nil, fmt.Errorf("missing accepted SSH decision or source evidence for %q", contract)
	}
	return item, nil
}

func (c *Coordinator) verifySSHChange(ctx context.Context, x sshChangeAttempt) (ActionResult, error) {
	before, _, err := c.sshBaseline(ctx, x)
	if err != nil {
		return ActionResult{}, err
	}
	value, item, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{Name: "dispatch", TaskID: x.Dispatch}, "dispatch")
	if err != nil {
		return ActionResult{}, err
	}
	var dispatched sshDispatch
	data, err := json.Marshal(value)
	if err != nil || json.Unmarshal(data, &dispatched) != nil || item.ContractID != x.Dispatch || item.Agent == x.task.Agent || dispatched.Before != before || dispatched.IntentID == "" {
		return ActionResult{}, fmt.Errorf("missing independent SSH dispatch evidence")
	}
	if x.Position > 0 {
		if err := c.verifySSHBatchIntent(ctx, x, item, dispatched); err != nil {
			return ActionResult{}, err
		}
	}
	if x.grant != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, dispatched.Deadline)
		defer cancel()
	}
	// The probe has its own restricted operation timeout. Even after the
	// acceptance deadline, collect evidence for manual reconciliation.
	after, err := c.probeSSHChange(ctx, x)
	if err != nil {
		return ActionResult{}, fmt.Errorf("SSH change outcome unknown; inspect manually: %w", err)
	}
	state := after["state"].(sshInstance)
	confirmed := dispatched.Outcome == sshpolicy.OutcomeExecutedSuccess
	if x.grant != nil {
		remote := after["remote_receipt"].(sshRemoteReceipt)
		confirmed = (confirmed || dispatched.Outcome == sshpolicy.OutcomeUnknown) && remote.completed(x.Request, before, state) && (dispatched.Remote == nil || *dispatched.Remote == remote)
	}
	if !confirmed || ctx.Err() != nil || !time.Now().Before(dispatched.Deadline) {
		return ActionResult{}, fmt.Errorf("SSH change unconfirmed (%s), observed instance %q running=%t healthy=%t; reconcile manually, do not resend", dispatched.Outcome, state.Instance, state.Running, state.Healthy)
	}
	if state.Instance == before.Instance || !state.Running || !state.Healthy {
		if x.Position > 0 {
			// A definitive negative observation fails the contract assertion.
			// A transport failure leaves no observation and remains unknown.
			return ActionResult{Outputs: map[string]any{"verified": false, "observation": after["receipt_id"]}}, nil
		}
		return ActionResult{}, fmt.Errorf("SSH verification failed: instance %q running=%t healthy=%t; investigate manually", state.Instance, state.Running, state.Healthy)
	}
	outcome := x.input(x.Operation, x.Params)
	if x.grant != nil {
		outcome["remote_receipt"] = after["remote_receipt"]
	}
	outcome["before"], outcome["after"], outcome["receipt_id"], outcome["intent_id"] = before, state, after["receipt_id"], dispatched.IntentID
	return decodeActionResult(map[string]any{"outputs": map[string]any{"verified": true, "outcome": outcome}})
}
