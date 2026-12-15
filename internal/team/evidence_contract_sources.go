package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (s *EvidenceInventorySpec) fromContracts() bool { return s != nil && len(s.Contracts) > 0 }

func validateContractSources(session *TeamSession, declared map[string]TaskDef, task TaskDef, spec *EvidenceInventorySpec) error {
	if !session.Config.Delegation.BindTaskGoalContracts || task.FanOut != nil ||
		spec.TaskID != "" || spec.Output != "" || spec.IDsPointer != "" || spec.HashesPointer != "" ||
		spec.GroupsPointer != "" || spec.FromFanOut != "" || spec.Goal != "" || spec.MaxSources != 0 {
		return fmt.Errorf("contract %q has incompatible evidence-inventory configuration", task.ID)
	}
	required := make(map[string]bool, len(spec.Contracts))
	for _, id := range spec.Contracts {
		required[contractEdgeKey(id)] = true
	}
	seen := make(map[string]bool)
	for _, id := range spec.Contracts {
		key := contractEdgeKey(id)
		source, ok := declared[key]
		if !ok || seen[key] || key == contractEdgeKey(task.ID) || source.EvidenceInventory.isExpansion() {
			return fmt.Errorf("contract %q evidence-inventory names a missing, repeated, self or inventory-expanded contract %q", task.ID, id)
		}
		// Required phase contracts run together. Their results cannot
		// already be accepted when that batch is admitted.
		if len(session.Config.Workflow.Phases) > 0 && task.Phase != "" && task.Phase == source.Phase && !source.Optional && !task.Optional {
			return fmt.Errorf("contract %q needs accepted evidence from %q before their shared required phase batch", task.ID, id)
		}
		if source.FanOut != nil {
			producer := source.FanOut.SourceArtifact
			if producer.Artifact == "" || !required[contractEdgeKey(producer.TaskID)] {
				return fmt.Errorf("contract %q workset %q must use an artifact from a required source contract", task.ID, id)
			}
		}
		seen[key] = true
	}
	return nil
}

// contractSourceIDs resolves and fingerprints the original accepted receipts
// on dispatch and replay. Artifact-backed fan-outs must cover the frozen
// manifest, even if only a subset of their tasks is present in the task list.
func (c *Coordinator) contractSourceIDs(ctx context.Context, spec *EvidenceInventorySpec) ([]string, string, error) {
	items := c.taskTracker.TodoList().Items()
	var selected []*TodoItem
	for _, id := range spec.Contracts {
		contract := c.inventoryContract(id)
		var sources []*TodoItem
		for _, item := range items {
			if item == nil || contractEdgeKey(item.ContractID) != contractEdgeKey(id) {
				continue
			}
			if item.Status == TaskDone && item.TypedResult != nil && taskResultStatusIsSuccessful(item.TypedResult.Status) {
				sources = append(sources, item)
			} else if contract.FanOut != nil || item.Status == TaskPending || item.Status == TaskInProgress {
				return nil, "", fmt.Errorf("source task %s of contract %q is %s, not accepted", item.ID, id, item.Status)
			}
		}
		if contract.FanOut != nil {
			if err := c.validateContractWorksetSources(ctx, contract, sources); err != nil {
				return nil, "", fmt.Errorf("evidence source workset %q: %w", id, err)
			}
		} else if len(sources) != 1 {
			return nil, "", fmt.Errorf("evidence source contract %q requires one accepted task in this run, found %d", id, len(sources))
		}
		selected = append(selected, sources...)
	}
	origins, err := c.recoveredTaskOutputOrigins(ctx, selected)
	if err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(selected))
	fingerprints := make([]string, 0, len(selected))
	for _, source := range selected {
		fingerprint, err := c.contractSourceFingerprint(ctx, source, origins)
		if err != nil {
			return nil, "", fmt.Errorf("evidence source task %q: %w", source.ID, err)
		}
		ids = append(ids, source.ID)
		fingerprints = append(fingerprints, fingerprint)
	}
	return ids, sha256HexBytes([]byte(strings.Join(fingerprints, "\x00"))), nil
}

func (c *Coordinator) validateContractWorksetSources(ctx context.Context, contract TaskDef, sources []*TodoItem) error {
	contract.ContractID = contract.ID
	rows, err := c.expandStructuredFanOutTask(ctx, contract)
	if contract.Optional && len(sources) == 0 && errors.Is(err, errWorksetSourceUndeclared) {
		return nil
	}
	if err != nil {
		return err
	}
	expected := make(map[string]*WorksetBinding, len(rows))
	for _, row := range rows {
		expected[row.WorksetBinding.ItemKey] = row.WorksetBinding
	}
	for _, source := range sources {
		binding := source.WorksetBinding
		if binding == nil {
			return fmt.Errorf("source task %q has no workset binding", source.ID)
		}
		want := expected[binding.ItemKey]
		if want == nil || binding.WorksetID != want.WorksetID || !sameArtifactOccurrence(binding.SourceArtifact, want.SourceArtifact) {
			return fmt.Errorf("source task %q has a repeated item or belongs to a different workset", source.ID)
		}
		if _, err := c.verifiedResultWorksetBinding(ctx, source.ID); err != nil {
			return fmt.Errorf("source task %q has no matching workset receipt: %w", source.ID, err)
		}
		delete(expected, binding.ItemKey)
	}
	if len(expected) > 0 {
		return fmt.Errorf("workset is missing %d accepted item(s)", len(expected))
	}
	return nil
}

func (c *Coordinator) contractSourceFingerprint(ctx context.Context, source *TodoItem, origins map[string]string) (string, error) {
	runID := coordinatorRuntimeRunID(c)
	snapshot, _ := c.terminalRunInputs(runID)
	receipt := latestSuccessfulExecutionReceipt(source, taskOutputOriginRun(runID, source.ID, []map[string]string{origins}))
	if receipt == nil || receipt.TaskID != source.ID || source.TypedResult.TaskID != source.ID ||
		receipt.RunInputSnapshotID != source.RunInputSnapshotID || receipt.RunInputSnapshotHash != source.RunInputSnapshotHash ||
		(snapshot != nil && (source.RunInputSnapshotID != snapshot.ID || source.RunInputSnapshotHash != snapshot.SnapshotHash)) ||
		(snapshot == nil && (source.RunInputSnapshotID != "" || source.RunInputSnapshotHash != "")) {
		return "", fmt.Errorf("no accepted receipt for this run and frozen inputs")
	}
	var digest string
	if payload := source.TypedResult.StructuredPayload; payload != nil {
		if !receiptMatchesResultPayload(receipt, payload) || receipt.ResultValidation != ResultValidationValid {
			return "", fmt.Errorf("accepted receipt payload hash or validation mismatch")
		}
		digest = payload.SHA256
	} else {
		_, actual, err := hashCanonicalRuntimeOutputs(source.TypedResult.RuntimeOutputs)
		if err != nil || source.Action == nil || receipt.ActionInvocationID == "" ||
			actual != source.TypedResult.RuntimeOutputsHash || actual != receipt.RuntimeOutputsHash {
			return "", fmt.Errorf("runtime outputs hash does not match the accepted action receipt")
		}
		digest = actual
	}
	if err := c.validateAcceptedDependencyPayloadWithContext(ctx, source); err != nil {
		return "", err
	}
	return sha256HexBytes(fmt.Appendf(nil, "%s\x00%s\x00%d\x00%s\x00%s", source.ID, receipt.RunID, receipt.Attempt, receipt.TranscriptRef, digest)), nil
}
