package team

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	"charm.land/fantasy"
)

// Separate validation evidence from the stream's recorder. A result-only
// repair may read the original observations, but must never append its own
// tool calls or assistant output to that sealed transcript.
type protocolRepairToolEvidenceKey struct{}

func withProtocolRepairToolEvidence(ctx context.Context, transcript *taskTranscript) context.Context {
	// A nested dispatch can inherit its parent's recorder. Mask that too:
	// only the separate read-only validation channel belongs in repair.
	ctx = context.WithValue(ctx, taskTranscriptKey{}, (*taskTranscript)(nil))
	return context.WithValue(ctx, protocolRepairToolEvidenceKey{}, transcript)
}

func (c *Coordinator) protocolRepairUsesToolEvidence(todoID string) bool {
	if item := c.todoItemByID(todoID); item != nil && item.Execution.SubmitAfterRequiredReads {
		return true
	}
	_, contract, err := c.boundResultContract(todoID)
	return err == nil && contract != nil && contract.toolEvidence != nil
}

// A result-only retry retains the original evidence and needs at least
// the same budget. A refused admission made no call to correct.
func (c *Coordinator) shouldRetryFinalization(task TaskDef, todoID string, reason RepairFailureReason, err error) bool {
	if _, refused := errors.AsType[budgetAdmissionError](err); refused {
		return false
	}
	return c.protocolRepairCanRetryFinalization(task, todoID, reason)
}

func (c *Coordinator) protocolRepairCanRetryFinalization(task TaskDef, todoID string, reason RepairFailureReason) bool {
	return task.SideEffect == SideEffectNone && c.protocolRepairUsesToolEvidence(todoID) &&
		(reason == repairFailurePreparation || reason == RepairFailureNoToolCall)
}

func (c *Coordinator) protocolRepairObservations(ctx context.Context, todoID string, transcript *taskTranscript, steps []fantasy.StepResult) (string, bool, error) {
	if item := c.todoItemByID(todoID); item != nil && item.Execution.SubmitAfterRequiredReads {
		source, ok := receiptWorkEvidenceIdentity(item)
		if !ok || item.WorksetBinding == nil || transcript == nil {
			return "", false, fmt.Errorf("required read repair has no original evidence")
		}
		manifest, err := authoritativeTaskContextManifest(item, source.Attempt, item.ExecutionReceipt.ModelExecutionID)
		if err != nil {
			return "", false, err
		}
		calls := make(requiredReadCalls)
		_, err = c.observedRequiredArtifactReads(ctx, item.WorksetBinding, source, invocationMetadataFromManifest(manifest), source.OccurrenceRevision, source.DispatchID, calls)
		if err != nil {
			return "", false, err
		}
		return c.requiredReadRepairObservations(transcript, calls)
	}
	if c.protocolRepairUsesToolEvidence(todoID) {
		// The citation contract needs the actual source text, including late
		// observations. Its authenticated runner-owned evidence is already
		// bounded at 16 MiB. Admit the complete text through the normal context
		// gate instead of silently clipping it to the first page's navigation.
		text, ok := protocolRepairObservationEvidenceWithinBudget(protocolRepairTranscriptSteps(transcript), c.readOnlyToolCall, 16<<20)
		return text, ok, nil
	}
	text, ok := protocolRepairObservationEvidence(steps, c.readOnlyToolCall)
	return text, ok, nil
}

func (c *Coordinator) requiredReadRepairObservations(transcript *taskTranscript, calls requiredReadCalls) (string, bool, error) {
	// Match the original delivery digest before rendering the sealed, redacted text.
	for _, sources := range calls {
		for i, source := range sources {
			sources[i] = sha256HexBytes([]byte(source))
		}
	}
	var selected []fantasy.ToolResultContent
	for _, record := range transcript.evidenceRecords() {
		if record.Event != "tool_result" || record.Error || !calls.consume(record.ToolCallID, record.ReadResponseSHA256) {
			continue
		}
		selected = append(selected, fantasy.ToolResultContent{
			ToolCallID: record.ToolCallID, ToolName: record.Tool,
			Result: fantasy.ToolResultOutputContentText{Text: record.Output},
		})
	}
	for _, missing := range calls {
		if len(missing) > 0 {
			return "", false, fmt.Errorf("required read missing from sealed transcript")
		}
	}
	text, ok := renderProtocolRepairObservations(selected, 16<<20)
	if !ok {
		return "", false, fmt.Errorf("required read repair has no contributing page")
	}
	return text, true, nil
}

func protocolRepairTranscriptSteps(transcript *taskTranscript) []fantasy.StepResult {
	if transcript == nil {
		return nil
	}
	var content fantasy.ResponseContent
	for _, record := range transcript.evidenceRecords() {
		switch record.Event {
		case "tool_call":
			content = append(content, fantasy.ToolCallContent{ToolCallID: record.ToolCallID, ToolName: record.Tool, Input: record.Input})
		case "tool_result":
			result := fantasy.ToolResultContent{ToolCallID: record.ToolCallID, ToolName: record.Tool, Result: fantasy.ToolResultOutputContentText{Text: record.Output}}
			if record.SubmissionFailure != "" {
				result.ClientMetadata = fantasy.WithResponseMetadata(fantasy.ToolResponse{}, resultSubmissionFailure{Version: 1, Reason: record.SubmissionFailure}).Metadata
			}
			if record.Error {
				result.Result = fantasy.ToolResultOutputContentError{Error: errors.New(record.Output)}
			}
			content = append(content, result)
		}
	}
	return []fantasy.StepResult{{Response: fantasy.Response{Content: content}}}
}

func submissionToolEvidence(ctx context.Context, c *Coordinator, todoID string) ([]taskTranscriptRecord, error) {
	transcript, _ := ctx.Value(taskTranscriptKey{}).(*taskTranscript)
	if repairing, _ := ctx.Value(protocolRepairExecutionKey{}).(bool); repairing {
		transcript, _ = ctx.Value(protocolRepairToolEvidenceKey{}).(*taskTranscript)
	}
	if evidence, ok := ctx.Value(resultCollectionEvidenceKey{}).(*taskTranscript); ok {
		transcript = evidence
	}
	if transcript == nil || transcript.todoID != todoID {
		return nil, nil
	}
	identity, err := submitResultRuntimeIdentityFromContext(ctx, c, todoID)
	if err != nil {
		return nil, err
	}
	if transcript.runID != identity.RunID || transcript.attempt != identity.Attempt || transcript.agent != identity.Agent {
		return nil, nil
	}
	return transcript.evidenceRecords(), nil
}

func (c *Coordinator) validateProtocolRepairEvidenceReceipt(item *TodoItem, ref *ResultContractRef) error {
	receipt := item.ExecutionReceipt
	if receipt == nil || receipt.TaskID != item.ID || receipt.RunID == "" || receipt.Attempt < 1 ||
		!strings.EqualFold(receipt.ProducerID, item.Agent) || !validArtifactID(receipt.TranscriptRef) {
		return fmt.Errorf("protocol repair has no bound original tool transcript")
	}
	var contractID, contractHash string
	if ref != nil {
		contractID, contractHash = ref.ID, ref.SchemaSHA256
	}
	if receipt.RunInputSnapshotID != item.RunInputSnapshotID || receipt.RunInputSnapshotHash != item.RunInputSnapshotHash ||
		receipt.ResultContractID != contractID || receipt.ResultContractSHA256 != contractHash {
		return fmt.Errorf("protocol repair transcript does not match the frozen inputs or result contract")
	}
	if scope := receipt.ArtifactScope; scope != nil &&
		(scope.RunID != receipt.RunID || scope.TaskID != item.ID || scope.Attempt != receipt.Attempt) {
		return fmt.Errorf("protocol repair artifact scope does not match the original receipt")
	}
	if snapshot := c.RunInputSnapshot(); snapshot != nil &&
		(snapshot.ID != receipt.RunInputSnapshotID || snapshot.SnapshotHash != receipt.RunInputSnapshotHash) {
		return fmt.Errorf("protocol repair transcript belongs to different run inputs")
	}
	if receipt.RunID != c.executionRunID {
		snapshot := c.RunInputSnapshot()
		if snapshot == nil || snapshot.RunID != receipt.RunID {
			return fmt.Errorf("protocol repair transcript belongs to another run")
		}
	}
	return nil
}

// restoreProtocolRepairToolEvidence rehydrates only the transcript pinned by
// the interrupted occurrence's receipt. Never trust its writable diagnostic
// path, a model-supplied reference, or a newer attempt's observations.
func (c *Coordinator) restoreProtocolRepairToolEvidence(ctx context.Context, item *TodoItem) (*taskTranscript, error) {
	ref, compiled, err := c.boundResultContract(item.ID)
	if err != nil || (!item.Execution.SubmitAfterRequiredReads && (compiled == nil || compiled.toolEvidence == nil)) {
		return nil, err
	}
	if err := c.validateProtocolRepairEvidenceReceipt(item, ref); err != nil {
		return nil, err
	}
	return c.restoreTranscriptEvidence(ctx, item.ExecutionReceipt, c.executionRunID)
}

func (c *Coordinator) restoreTranscriptEvidence(ctx context.Context, receipt *ExecutionReceipt, runID string) (*taskTranscript, error) {
	store, err := OpenFileArtifactStoreReadOnly(c.artifactStoreRootPath(), c.artifactStoreRootPath())
	if err != nil {
		return nil, err
	}
	artifact, err := store.Get(ctx, receipt.TranscriptRef)
	if err != nil {
		return nil, err
	}
	const maxBytes = 16 << 20
	if artifact.RunID != receipt.RunID || artifact.TaskID != receipt.TaskID || artifact.Agent != receipt.ProducerID || artifact.Attempt != receipt.Attempt {
		return nil, fmt.Errorf("protocol repair transcript producer does not match its receipt")
	}
	if artifact.Bytes < 0 || artifact.Bytes > maxBytes || artifact.ByteSize != artifact.Bytes || artifact.SHA256 == "" || artifact.MediaType != taskTranscriptMediaType {
		return nil, fmt.Errorf("protocol repair transcript has invalid size or digest")
	}
	body, err := store.Open(ctx, receipt.TranscriptRef)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(body, maxBytes+1))
	if err := errors.Join(readErr, body.Close()); err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data)
	if int64(len(data)) != artifact.Bytes || hex.EncodeToString(digest[:]) != artifact.SHA256 || receipt.TranscriptRef != "sha256-"+artifact.SHA256 {
		return nil, fmt.Errorf("protocol repair transcript content does not match its receipt")
	}
	// The receipt retains the original execution identity. Validation is
	// authorized for this resumed invocation only after the checks above.
	transcript := &taskTranscript{todoID: receipt.TaskID, runID: runID, attempt: receipt.Attempt, agent: strings.ToLower(receipt.ProducerID)}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), (1<<20)+1)
	for scanner.Scan() {
		var record taskTranscriptRecord
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			return nil, fmt.Errorf("decode protocol repair transcript: %w", err)
		}
		if record.Event == "tool_call" || record.Event == "tool_result" || record.Event == "historical_observation" || record.Event == "model_input" || record.Event == "model_input_result" {
			transcript.retainEvidence(record, len(scanner.Bytes()))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if transcript.evidenceInvalid {
		return nil, fmt.Errorf("protocol repair tool evidence exceeds its retention limit")
	}
	return transcript, nil
}
