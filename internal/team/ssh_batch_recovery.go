package team

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/sshpolicy"
	"github.com/kjelly/hufu/internal/tools"
)

// A matching instance generation alone cannot identify a dispatch. Compare
// the intent from the active lineage even when two hosts share a generation.
func (c *Coordinator) verifySSHBatchIntent(ctx context.Context, x sshChangeAttempt, item *TodoItem, receipt sshDispatch) error {
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return err
	}
	for _, event := range events {
		if event.ID != receipt.IntentID {
			continue
		}
		var intent sshIntent
		if event.Type != string(EventPolicyDecision) || event.IdempotencyKey != x.intentKey() || event.TaskID != item.ID || event.Attempt != item.TypedResult.Attempt ||
			json.Unmarshal(event.Payload, &intent) != nil || intent.Kind != "ssh_change_intent" || intent.InputHash != x.task.RunInputSnapshotHash || !equalJSONValues(intent.Change, x.sshChange) || intent.Before != receipt.Before || !intent.Deadline.Equal(receipt.Deadline) {
			break
		}
		return nil
	}
	return fmt.Errorf("SSH dispatch receipt differs from batch intent")
}

func (c *Coordinator) acceptedSSHBatch(ctx context.Context, snapshot *RunInputSnapshot) (sshBatch, string, error) {
	for _, task := range c.session.ContractTasks {
		if !isSSHBatchAction(task) || task.Phase != PhasePrepare {
			continue
		}
		binding, item, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{TaskID: task.ID}, "binding")
		if err != nil {
			return sshBatch{}, "", err
		}
		var b sshBatch
		raw, err := json.Marshal(item.TypedResult.RuntimeOutputs)
		entries, inputErr := c.frozenSSHBatch(snapshot)
		digest, _ := binding.(string)
		if inputErr != nil || err != nil || json.Unmarshal(raw, &b) != nil || b.Scope != task.ID || item.ContractID != task.ID || digest == "" || len(b.Stages) != len(entries) || !equalJSONValues(entries, b.Entries) {
			return sshBatch{}, "", fmt.Errorf("SSH batch scope receipt mismatch")
		}
		return b, digest, nil
	}
	return sshBatch{}, "", fmt.Errorf("missing SSH batch scope")
}

func (c *Coordinator) resumeSSHBatch(ctx context.Context) error {
	if c.phaseWorkflow.State() != PhaseExecute {
		return nil
	}
	snapshot := c.RunInputSnapshot()
	if snapshot == nil || c.unattended || tools.IsUnattended(ctx) || c.restrictedSSH == nil || !c.restrictedSSH.OperatorPolicy.Enabled || c.EventStore() == nil {
		return fmt.Errorf("cannot resume SSH batch without original attended admission")
	}
	b, original, err := c.acceptedSSHBatch(ctx, snapshot)
	if err != nil {
		return err
	}
	policy, binding, err := c.batchPolicy(b.Entries)
	if err != nil || binding != original || b.validate(policy) != nil {
		return fmt.Errorf("SSH batch inventory, key or policy changed")
	}
	if err := c.checkSSHBatchRoles(b); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, sshBatchAccess{}, binding)
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return err
	}
	for i, s := range b.Stages {
		if c.verifySSHBatchEntry(ctx, b, i) == nil {
			continue
		}
		if s.Dispatch != "" {
			x := sshChangeAttempt{task: TaskDef{RunInputSnapshotID: snapshot.ID}, sshChange: b.change(i)}
			for _, event := range events {
				if event.IdempotencyKey != x.intentKey() {
					continue
				}
				if err := c.reconcileSSHBatchPosition(ctx, event, x, snapshot); err != nil {
					return err
				}
			}
		}
		return b.confirm(ctx, policy, i)
	}
	return nil
}

func (b sshBatch) change(i int) sshChange {
	s, e := b.Stages[i], b.Entries[i]
	return sshChange{Target: e.Target, Operation: e.Operation, Params: e.Params, Probe: s.Probe, Baseline: s.Baseline, Plan: s.Plan, Review: s.Review, Dispatch: s.Dispatch, Position: i + 1}
}

func (c *Coordinator) reconcileSSHBatchPosition(ctx context.Context, event RunEvent, x sshChangeAttempt, snapshot *RunInputSnapshot) error {
	item := c.todoItemByID(event.TaskID)
	var intent sshIntent
	if item == nil || item.ContractID != x.Dispatch || !isSSHBatchAction(taskDefFromTodoItem(item)) || item.RunInputSnapshotID != snapshot.ID || event.Type != string(EventPolicyDecision) ||
		json.Unmarshal(event.Payload, &intent) != nil || intent.Kind != "ssh_change_intent" || intent.InputHash != snapshot.SnapshotHash || !equalJSONValues(intent.Change, x.sshChange) {
		return fmt.Errorf("SSH batch intent cannot be verified")
	}
	if item.Status == TaskDone {
		value, source, _, err := c.resolveVerifiedRuntimeOutput(ctx, FactRef{TaskID: x.Dispatch}, "dispatch")
		var receipt sshDispatch
		data, marshalErr := json.Marshal(value)
		x.task = taskDefFromTodoItem(item)
		if err != nil || marshalErr != nil || json.Unmarshal(data, &receipt) != nil || source.ID != item.ID || c.verifySSHBatchIntent(ctx, x, item, receipt) != nil {
			return fmt.Errorf("unverified SSH batch dispatch")
		}
		// Only the independent check may follow a confirmed dispatch.
		if receipt.Outcome == sshpolicy.OutcomeExecutedSuccess {
			return nil
		}
	}
	return c.observeUnknownSSHChange(ctx, item, event, intent)
}

type sshHostResult struct {
	Position  int    `json:"position"`
	Target    string `json:"target_id"`
	Operation string `json:"operation_id"`
	Status    string `json:"status"`
	Attempt   int    `json:"attempt,omitempty"`
	Receipt   string `json:"receipt_id,omitempty"`
}

type sshBatchReport struct {
	Batch  string          `json:"batch_id"`
	Hosts  []sshHostResult `json:"hosts"`
	Totals map[string]int  `json:"totals"`
	Stop   string          `json:"stop_reason,omitempty"`
}

// Reuse the canonical terminal response for CLI, JSON, events and replay.
// Report only an accepted prefix. A pending intent cannot imply success.
func (c *Coordinator) projectSSHBatch(ctx context.Context, result *RunResult) {
	if !c.HasSSHBatch() || result.RunInputs == nil {
		return
	}
	entries, err := c.frozenSSHBatch(result.RunInputs)
	if err != nil {
		return
	}
	b, _, scopeErr := c.acceptedSSHBatch(ctx, result.RunInputs)
	report := sshBatchReport{Batch: result.RunInputs.ID, Totals: map[string]int{"success": 0, "failed": 0, "unknown": 0, "not_started": 0}}
	items := c.taskTracker.TodoList().Items()
	events, eventsErr := c.readActiveLineageEvents(ctx)
	for i, e := range entries {
		row := sshHostResult{Position: i + 1, Target: e.Target, Operation: e.Operation, Status: "not_started"}
		if scopeErr == nil && report.Totals["success"] == i {
			row, report.Stop = c.sshBatchRow(ctx, b, i, items, events, eventsErr)
		}
		report.Hosts = append(report.Hosts, row)
		report.Totals[row.Status]++
	}
	if report.Totals["success"] != len(entries) || !result.GoalSatisfied {
		if result.GoalSatisfied {
			downgradeRunForFinalizationError(result, fmt.Errorf("SSH batch incomplete"))
		}
		if report.Stop == "" {
			for _, item := range items {
				if item.RunInputSnapshotID == result.RunInputs.ID && item.FailureEvent != nil {
					report.Stop = item.ContractID + " " + RedactedFailureEvent(item.FailureEvent).Summary
					break
				}
			}
		}
		// A refused resume or a stop between tasks has no task failure. Keep the
		// abort cause before the report replaces the response that carries it.
		if report.Stop == "" && result.Reason != "" && strings.HasPrefix(result.Response, result.Reason+": ") {
			report.Stop = boundedRunWarning(result.Response)
		}
		if report.Stop == "" {
			report.Stop = string(result.StopReason)
		}
		if report.Stop == "" {
			report.Stop = "batch interrupted or not confirmed"
		}
	}
	result.Response = stringifyFactValue(report)
}

func (c *Coordinator) sshBatchRow(ctx context.Context, b sshBatch, i int, items []*TodoItem, events []RunEvent, eventsErr error) (sshHostResult, string) {
	e, s := b.Entries[i], b.Stages[i]
	row := sshHostResult{Position: i + 1, Target: e.Target, Operation: e.Operation, Status: "not_started"}
	var reason string
	snapshotID := c.RunInputSnapshot().ID
	verified := c.verifySSHBatchEntry(ctx, b, i) == nil
	for _, item := range items {
		if item.RunInputSnapshotID != snapshotID || item.ContractID == "" || !slices.Contains([]string{s.Baseline, s.Plan, s.Review, s.Dispatch, s.Check}, item.ContractID) {
			continue
		}
		// Queued or skipped work never ran, so it cannot fail the host.
		if item.Status == TaskPending || item.Status == TaskPlanned || item.Status == TaskSkipped {
			continue
		}
		row.Attempt = item.Retries + 1
		if verified && item.Status == TaskDone && ((s.Probe == "" && item.ContractID == s.Baseline) || item.ContractID == s.Check) {
			key := "baseline"
			if s.Probe != "" {
				key = "outcome"
			}
			data, _ := item.TypedResult.RuntimeOutputs[key].(map[string]any)
			row.Receipt, _ = data["receipt_id"].(string)
			row.Status = "success"
			return row, ""
		}
		if row.Status != "unknown" || (item.ContractID == s.Check && item.VerifyResult != nil && item.VerifyResult.ExitCode != 0) {
			row.Status = "failed"
		}
		// A successful intermediate stage only shows how far we got.
		// Leave interruptions between tasks to the run's stop reason.
		if item.FailureEvent != nil {
			reason = item.ContractID + " " + RedactedFailureEvent(item.FailureEvent).Summary
		}
		if item.ContractID == s.Dispatch && (eventsErr != nil || slices.ContainsFunc(events, func(event RunEvent) bool {
			return event.TaskID == item.ID && event.IdempotencyKey == (sshChangeAttempt{task: taskDefFromTodoItem(item), sshChange: b.change(i)}).intentKey()
		})) {
			row.Status = "unknown"
		}
	}
	return row, reason
}
