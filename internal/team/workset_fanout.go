package team

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kjelly/hufu/internal/execution"
	"github.com/kjelly/hufu/internal/golangruntime"
)

var errWorksetSourceUndeclared = errors.New("workset source artifact was not declared")

func usesStructuredWorkset(task TaskDef) bool {
	if task.FanOut == nil {
		return false
	}
	return strings.TrimSpace(task.FanOut.SourceArtifact.TaskID) != "" ||
		strings.TrimSpace(task.FanOut.SourceArtifact.Artifact) != "" ||
		strings.EqualFold(filepath.Ext(strings.TrimSpace(task.FanOut.Source)), ".json")
}

func (c *Coordinator) expandStructuredFanOutTask(ctx context.Context, task TaskDef) ([]TaskDef, error) {
	if task.FanOut == nil {
		return nil, fmt.Errorf("fan-out spec is nil")
	}
	spec := task.FanOut
	if strings.TrimSpace(spec.GoalTemplate) == "" {
		return nil, fmt.Errorf("goal_template is required")
	}
	data, source, err := c.readStructuredWorksetSource(ctx, task)
	if err != nil {
		return nil, err
	}
	manifest, err := normalizeStructuredWorkset(data)
	if err != nil {
		return nil, err
	}
	manifest, err = c.validateWorksetInputs(ctx, manifest, spec.SourceArtifact.TaskID)
	if err != nil {
		return nil, err
	}
	workset := worksetID(source.ID, source.SHA256, manifest.Items)
	for _, match := range fanOutPlaceholderPattern.FindAllStringSubmatch(spec.GoalTemplate, -1) {
		if _, ok := manifest.Items[0].Bindings[match[1]]; !ok {
			return nil, fmt.Errorf("goal_template placeholder {%s} does not match a workset binding", match[1])
		}
	}

	if spec.BindSourceEvidence && len(task.EvidenceFrom) > 0 {
		return nil, fmt.Errorf("contract %q owns evidence_from; omit it", task.ContractID)
	}
	expanded := make([]TaskDef, 0, len(manifest.Items))
	for _, item := range manifest.Items {
		rowTask := task
		rowTask.FanOut = nil
		if spec.BindSourceEvidence {
			rowTask.EvidenceFrom = []string{source.TaskID}
		}
		if spec.ModelBinding != "" {
			model, ok := item.Bindings[spec.ModelBinding]
			if !ok {
				return nil, fmt.Errorf("workset item %q is missing model binding %q", item.Key, spec.ModelBinding)
			}
			if model != "" {
				selector, err := execution.ParseExecutionSelector(model)
				if err != nil || selector.Backend == "" {
					return nil, fmt.Errorf("workset item %q requires a backend-qualified model", item.Key)
				}
				rowTask.worksetModel = execution.ExecutionTarget{Backend: selector.Backend, Model: selector.Model}.String()
			}
		}
		rowTask.Goal = fanOutPlaceholderPattern.ReplaceAllStringFunc(spec.GoalTemplate, func(match string) string {
			return item.Bindings[match[1:len(match)-1]]
		})
		rowTask.WorksetBinding = &WorksetBinding{
			WorksetID:        workset,
			ParentTaskID:     task.ID,
			ItemKey:          item.Key,
			Bindings:         cloneStringMap(item.Bindings),
			Inputs:           append([]ArtifactRef(nil), item.Inputs...),
			RequiredReads:    cloneArtifactReadCoverage(item.RequiredReads),
			TouchedPaths:     append([]string(nil), item.TouchedPaths...),
			SourceArtifactID: source.ID,
			SourceSHA256:     source.SHA256,
			SourceArtifact:   source,
		}
		expanded = append(expanded, rowTask)
	}
	return expanded, nil
}

func (c *Coordinator) readStructuredWorksetSource(ctx context.Context, task TaskDef) ([]byte, ArtifactRef, error) {
	if err := context.Cause(ctx); err != nil {
		return nil, ArtifactRef{}, err
	}
	spec := task.FanOut
	if spec.ModelBinding != "" && !c.hasAuthoredWorksetModelBinding(task) {
		return nil, ArtifactRef{}, fmt.Errorf("model-binding requires a static read-only task contract with an action-produced workset")
	}
	if strings.TrimSpace(spec.SourceArtifact.TaskID) != "" || strings.TrimSpace(spec.SourceArtifact.Artifact) != "" {
		if c == nil || c.session == nil {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact requires a coordinator workspace")
		}
		logicalTaskID := strings.TrimSpace(spec.SourceArtifact.TaskID)
		runtimeTaskID, resolveErr := c.resolveTaskReference(logicalTaskID)
		if resolveErr != nil {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact producer task %q: %w", logicalTaskID, resolveErr)
		}
		result := c.GetTaskResult(runtimeTaskID)
		if result == nil {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact producer task %q has no typed result", logicalTaskID)
		}
		ref, resolveErr := resolveTaskResultArtifact(result, spec.SourceArtifact.Artifact)
		if resolveErr != nil {
			if errors.Is(resolveErr, errTaskArtifactUndeclared) {
				return nil, ArtifactRef{}, fmt.Errorf("%w: %q in task %q", errWorksetSourceUndeclared, spec.SourceArtifact.Artifact, spec.SourceArtifact.TaskID)
			}
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact %q in task %q: %w", spec.SourceArtifact.Artifact, spec.SourceArtifact.TaskID, resolveErr)
		}
		if ref.TaskID != "" && ref.TaskID != runtimeTaskID {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact %q has mismatched producer task", ref.ID)
		}
		if err := c.validateCurrentProducerArtifactOccurrence(ctx, ref, runtimeTaskID, result); err != nil {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact %q has invalid current producer occurrence: %w", ref.ID, err)
		}
		if spec.ModelBinding != "" && !c.isTrustedWorksetModelSource(c.todoItemByID(runtimeTaskID), ref) {
			return nil, ArtifactRef{}, fmt.Errorf("model-binding source requires a successful trusted-static action receipt")
		}
		currentOccurrence := ref
		store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
		if err != nil {
			return nil, ArtifactRef{}, err
		}
		sourceID := ref.ID
		ref, err = resolveWorksetArtifactContent(ctx, store, ref)
		if err != nil {
			return nil, ArtifactRef{}, fmt.Errorf("source_artifact %q failed integrity verification: %w", sourceID, err)
		}
		ref = artifactContentWithCurrentOccurrence(ref, currentOccurrence)
		data, err := readWorksetManifestArtifact(ctx, store, ref)
		return data, ref, err
	}
	workspace := ""
	if c != nil && c.session != nil {
		workspace = c.session.Workspace
	}
	relSource := strings.TrimSpace(spec.Source)
	if !filepath.IsLocal(relSource) || filepath.Clean(relSource) == "." {
		return nil, ArtifactRef{}, fmt.Errorf("source %q must be a relative file path beneath the team workspace", relSource)
	}
	absSource, err := resolveArtifactSourcePath(workspace, relSource)
	if err != nil {
		return nil, ArtifactRef{}, err
	}
	data, err := readWorksetManifestFile(ctx, absSource)
	if err != nil {
		return nil, ArtifactRef{}, err
	}
	digest := sha256.Sum256(data)
	ref := ArtifactRef{ID: "sha256-" + hex.EncodeToString(digest[:]), Path: spec.Source, SHA256: hex.EncodeToString(digest[:]), ByteSize: int64(len(data)), Bytes: int64(len(data))}
	if c != nil && c.session != nil {
		store, storeErr := NewFileArtifactStore(c.session.Workspace, c.session.Workspace)
		if storeErr != nil {
			return nil, ArtifactRef{}, storeErr
		}
		putResult, putErr := store.Put(ctx, PutArtifactRequest{Content: data, Path: relSource, Kind: "workset_manifest", RunID: c.executionRunID, TaskID: task.ID})
		if putErr != nil {
			return nil, ArtifactRef{}, fmt.Errorf("snapshot workset source: %w", putErr)
		}
		ref = putResult.ArtifactRef
	}
	return data, ref, nil
}

func (c *Coordinator) hasAuthoredWorksetModelBinding(task TaskDef) bool {
	return c != nil && c.session != nil && c.session.Config.Delegation.BindTaskGoalContracts &&
		task.ContractID != "" && task.FanOut.SourceArtifact.TaskID != "" &&
		slices.ContainsFunc(c.session.ContractTasks, func(contract TaskDef) bool {
			return strings.EqualFold(contract.ID, task.ContractID) && strings.EqualFold(contract.Agent, task.Agent) &&
				contract.SideEffect == SideEffectNone && contract.FanOut != nil && *contract.FanOut == *task.FanOut
		})
}

// Label the coordinator handoff with the admitted target so attribution does
// not depend on the model declaring its own identity in the submitted report.
func (c *Coordinator) formatWorksetModelHandoff(task TaskDef, output string, taskErr error) string {
	if taskErr != nil || task.WorksetBinding == nil || c.session == nil {
		return output
	}
	for _, contract := range c.session.ContractTasks {
		if staticContractMatchesID(contract, task.ContractID) && contract.FanOut != nil &&
			contract.FanOut.ModelBinding != "" && task.WorksetBinding.Bindings[contract.FanOut.ModelBinding] != "" {
			return "**Execution model**: " + task.ResolvedExecutionTarget.String() + "\n\n" + output
		}
	}
	return output
}

func (c *Coordinator) isTrustedWorksetModelSource(producer *TodoItem, ref ArtifactRef) bool {
	if producer == nil || producer.Action == nil || producer.ExecutionReceipt == nil || producer.Status != TaskDone {
		return false
	}
	config := c.session.Config.ActionProviders[producer.Action.Capability]
	receipt := producer.ExecutionReceipt
	return config.Runtime == "golang" && config.Mode == golangruntime.TrustedStaticMode &&
		receipt.Succeeded() && receipt.ActionInvocationID != "" &&
		receipt.RunID == ref.RunID && receipt.TaskID == ref.TaskID && receipt.Attempt == ref.Attempt
}

func readWorksetManifestArtifact(ctx context.Context, store *FileArtifactStore, ref ArtifactRef) ([]byte, error) {
	if !validArtifactID(ref.ID) || isMediaArtifactID(ref.ID) {
		return nil, fmt.Errorf("manifest requires a file artifact")
	}
	data, err := readWorksetManifestFile(ctx, filepath.Join(store.root, "data", ref.ID))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != ref.ByteSize || sha256HexBytes(data) != ref.SHA256 {
		return nil, fmt.Errorf("workset artifact %q bytes differ from verified content", ref.ID)
	}
	return data, nil
}

func readWorksetManifestFile(ctx context.Context, path string) ([]byte, error) {
	data, err := readArtifactFileWithin(ctx, path, maxWorksetBytes)
	if err != nil {
		return nil, fmt.Errorf("read bounded workset manifest %q: %w", path, err)
	}
	return data, nil
}

func normalizeStructuredWorkset(data []byte) (WorksetManifest, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return WorksetManifest{}, fmt.Errorf("workset manifest must not be empty")
	}
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return decodeWorksetManifest(trimmed)
	}
	lines := strings.Split(string(data), "\n")
	var header []string
	var rows [][]string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(strings.TrimSuffix(line, "\r"), "\t")
		if header == nil {
			fields[0] = strings.TrimPrefix(fields[0], "#")
			header = fields
			continue
		}
		rows = append(rows, fields)
	}
	if len(header) == 0 {
		return WorksetManifest{}, fmt.Errorf("workset TSV has no header row")
	}
	items := make([]WorksetItem, 0, len(rows))
	for index, row := range rows {
		if len(row) != len(header) {
			return WorksetManifest{}, fmt.Errorf("workset TSV row %d has %d field(s), want %d", index+1, len(row), len(header))
		}
		bindings := make(map[string]string, len(header))
		for column, name := range header {
			bindings[name] = row[column]
		}
		items = append(items, WorksetItem{Key: row[0], Bindings: bindings})
	}
	manifest := WorksetManifest{SchemaVersion: WorksetSchemaVersion, Items: items}
	if err := validateWorksetManifest(manifest); err != nil {
		return WorksetManifest{}, err
	}
	return manifest, nil
}

func (c *Coordinator) validateWorksetInputs(ctx context.Context, manifest WorksetManifest, producerTaskReference string) (WorksetManifest, error) {
	if c == nil || c.session == nil {
		return manifest, nil
	}
	store, err := OpenFileArtifactStoreReadOnly(c.session.Workspace, c.session.Workspace)
	if err != nil {
		return WorksetManifest{}, err
	}
	producerTaskID := ""
	var producerResult *TaskResult
	if strings.TrimSpace(producerTaskReference) != "" {
		producerTaskID, err = c.resolveTaskReference(producerTaskReference)
		if err != nil {
			return WorksetManifest{}, fmt.Errorf("workset input producer task %q: %w", producerTaskReference, err)
		}
		producerResult = c.GetTaskResult(producerTaskID)
		if producerResult == nil {
			return WorksetManifest{}, fmt.Errorf("workset input producer task %q has no typed result", producerTaskReference)
		}
	}
	// A retained producer's canonical result, frozen inputs and successful
	// receipt authorize an execution occurrence, not an individual content ID.
	// Reuse that proof only within this validation; check every declaration and
	// every input's immutable bytes below. Nothing survives into another call.
	validatedOrigins := make(map[artifactProducerOccurrence]bool)
	for itemIndex := range manifest.Items {
		if err := context.Cause(ctx); err != nil {
			return WorksetManifest{}, err
		}
		for inputIndex := range manifest.Items[itemIndex].Inputs {
			input := manifest.Items[itemIndex].Inputs[inputIndex]
			var declaredRef ArtifactRef
			if producerResult != nil {
				var declarationErr error
				declaredRef, declarationErr = resolveTaskResultArtifact(producerResult, input.ID)
				if declarationErr != nil {
					return WorksetManifest{}, fmt.Errorf("workset item %q input %q in producer task %q: %w", manifest.Items[itemIndex].Key, input.ID, producerTaskReference, declarationErr)
				}
				if occurrenceErr := validateProducerArtifactIdentity(declaredRef, producerTaskID, producerResult, c.executionRunID); occurrenceErr != nil {
					return WorksetManifest{}, fmt.Errorf("workset item %q input %q declaration has invalid current producer occurrence: %w", manifest.Items[itemIndex].Key, input.ID, occurrenceErr)
				}
				origin := artifactProducerOccurrence{declaredRef.RunID, declaredRef.TaskID, declaredRef.Attempt, declaredRef.Agent}
				if declaredRef.RunID != c.executionRunID && !validatedOrigins[origin] {
					if err := c.validateRecoveredArtifactOrigin(ctx, declaredRef, producerTaskID, producerResult); err != nil {
						return WorksetManifest{}, fmt.Errorf("workset item %q input %q recovery origin: %w", manifest.Items[itemIndex].Key, input.ID, err)
					}
					validatedOrigins[origin] = true
				}
				if occurrenceErr := validateSuppliedArtifactOccurrence(input, declaredRef); occurrenceErr != nil {
					return WorksetManifest{}, fmt.Errorf("workset item %q input %q has mismatched producer occurrence: %w", manifest.Items[itemIndex].Key, input.ID, occurrenceErr)
				}
			}
			resolved, resolveErr := store.Resolve(ctx, input)
			if resolveErr != nil {
				return WorksetManifest{}, fmt.Errorf("workset item %q input %q failed integrity verification: %w", manifest.Items[itemIndex].Key, input.ID, resolveErr)
			}
			if producerResult != nil {
				resolved = artifactContentWithCurrentOccurrence(resolved, declaredRef)
			}
			manifest.Items[itemIndex].Inputs[inputIndex] = resolved
		}
		if err := validateRequiredArtifactReads(manifest.Items[itemIndex].Inputs, manifest.Items[itemIndex].RequiredReads); err != nil {
			return WorksetManifest{}, fmt.Errorf("workset item %q required_reads: %w", manifest.Items[itemIndex].Key, err)
		}
	}
	return manifest, nil
}

// validateCurrentProducerArtifactOccurrence accepts only the occurrence that
// the current producer typed result committed. Content-addressed metadata may
// be resolved separately, but missing provenance is never repaired from
// coordinator state. Admitted recovery sources retain their original run.
func (c *Coordinator) validateCurrentProducerArtifactOccurrence(ctx context.Context, ref ArtifactRef, producerTaskID string, result *TaskResult) error {
	if c == nil {
		return fmt.Errorf("producer coordinator is missing")
	}
	if err := validateProducerArtifactIdentity(ref, producerTaskID, result, c.executionRunID); err != nil {
		return err
	}
	if ref.RunID != c.executionRunID {
		if err := c.validateRecoveredArtifactOrigin(ctx, ref, producerTaskID, result); err != nil {
			return fmt.Errorf("belongs to run %q, want current run %q or an admitted recovery source: %w", ref.RunID, c.executionRunID, err)
		}
	}
	return nil
}

type artifactProducerOccurrence struct {
	run, task string
	attempt   int
	agent     string
}

func validateProducerArtifactIdentity(ref ArtifactRef, producerTaskID string, result *TaskResult, runID string) error {
	if result == nil {
		return fmt.Errorf("producer typed result is missing")
	}
	if strings.TrimSpace(ref.ID) == "" {
		return fmt.Errorf("artifact id is missing")
	}
	if strings.TrimSpace(result.TaskID) == "" || result.TaskID != producerTaskID {
		return fmt.Errorf("typed result task %q does not match producer task %q", result.TaskID, producerTaskID)
	}
	if strings.TrimSpace(ref.RunID) == "" || strings.TrimSpace(runID) == "" {
		return fmt.Errorf("belongs to run %q, want current run %q", ref.RunID, runID)
	}
	if strings.TrimSpace(ref.TaskID) == "" || ref.TaskID != producerTaskID {
		return fmt.Errorf("belongs to task %q, want %q", ref.TaskID, producerTaskID)
	}
	if result.Attempt <= 0 || ref.Attempt <= 0 || ref.Attempt != result.Attempt {
		return fmt.Errorf("belongs to attempt %d, want current attempt %d", ref.Attempt, result.Attempt)
	}
	if strings.TrimSpace(result.Agent) == "" || strings.TrimSpace(ref.Agent) == "" || ref.Agent != result.Agent {
		return fmt.Errorf("belongs to agent %q, want current agent %q", ref.Agent, result.Agent)
	}
	return nil
}

func validateSuppliedArtifactOccurrence(supplied, current ArtifactRef) error {
	if supplied.RunID != "" && supplied.RunID != current.RunID {
		return fmt.Errorf("belongs to run %q, want %q", supplied.RunID, current.RunID)
	}
	if supplied.TaskID != "" && supplied.TaskID != current.TaskID {
		return fmt.Errorf("belongs to task %q, want %q", supplied.TaskID, current.TaskID)
	}
	if supplied.Attempt != 0 && supplied.Attempt != current.Attempt {
		return fmt.Errorf("belongs to attempt %d, want %d", supplied.Attempt, current.Attempt)
	}
	if supplied.Agent != "" && supplied.Agent != current.Agent {
		return fmt.Errorf("belongs to agent %q, want %q", supplied.Agent, current.Agent)
	}
	return nil
}

// artifactContentWithCurrentOccurrence combines immutable content metadata
// resolved from the store with the already-validated occurrence committed by
// the producer typed result. It does not manufacture any provenance.
func artifactContentWithCurrentOccurrence(content, occurrence ArtifactRef) ArtifactRef {
	content.RunID = occurrence.RunID
	content.TaskID = occurrence.TaskID
	content.Attempt = occurrence.Attempt
	content.Agent = occurrence.Agent
	content.Provider = occurrence.Provider
	content.ToolCallID = occurrence.ToolCallID
	content.CreatedAt = occurrence.CreatedAt
	return content
}

func buildWorksetReceipts(tasks []TaskDef, ids []string, runID string) (map[string]*WorksetExpansionReceipt, error) {
	receipts := make(map[string]*WorksetExpansionReceipt)
	for index, task := range tasks {
		binding := task.WorksetBinding
		if binding == nil {
			continue
		}
		if strings.TrimSpace(binding.WorksetID) == "" || strings.TrimSpace(binding.ItemKey) == "" {
			return nil, fmt.Errorf("task %d has incomplete workset binding", index)
		}
		if strings.TrimSpace(binding.SourceArtifactID) == "" || strings.TrimSpace(binding.SourceSHA256) == "" {
			return nil, fmt.Errorf("task %d has incomplete workset source reference", index)
		}
		if err := validateWorksetSourceOccurrence(binding.SourceArtifact, binding.SourceArtifactID, binding.SourceSHA256, false); err != nil {
			return nil, fmt.Errorf("task %d has invalid workset source occurrence: %w", index, err)
		}
		receipt := receipts[binding.WorksetID]
		if receipt == nil {
			receipt = &WorksetExpansionReceipt{WorksetID: binding.WorksetID, RunID: runID, ParentTaskID: binding.ParentTaskID, SourceArtifactID: binding.SourceArtifactID, SourceSHA256: binding.SourceSHA256, SourceArtifact: binding.SourceArtifact, Children: make(map[string]string)}
			receipts[binding.WorksetID] = receipt
		} else if receipt.RunID != runID || receipt.ParentTaskID != binding.ParentTaskID || receipt.SourceArtifactID != binding.SourceArtifactID || receipt.SourceSHA256 != binding.SourceSHA256 || !sameArtifactOccurrence(receipt.SourceArtifact, binding.SourceArtifact) {
			return nil, fmt.Errorf("workset %q has inconsistent runtime binding metadata", binding.WorksetID)
		}
		if _, exists := receipt.Children[binding.ItemKey]; exists {
			return nil, fmt.Errorf("workset %q has duplicate child key %q", binding.WorksetID, binding.ItemKey)
		}
		receipt.Children[binding.ItemKey] = ids[index]
		receipt.ItemCount++
	}
	for _, receipt := range receipts {
		if receipt.ItemCount == 0 || len(receipt.Children) != receipt.ItemCount {
			return nil, fmt.Errorf("workset %q has inconsistent child mapping", receipt.WorksetID)
		}
	}
	return receipts, nil
}
