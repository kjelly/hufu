package team

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"time"

	"github.com/kjelly/hufu/internal/utils"
)

const EventTaskResultCandidate EventType = "task_result_candidate"
const resultCandidateMaxBytes = 256 << 10

var errResultCandidatePinned = errors.New("candidate_pinned: full submission cannot replace a preserved candidate")
var errResultCandidateRedaction = errors.New("candidate edit would change under persistence redaction")

// validateResultCandidateSubmissionBinding is called under the occurrence
// reservation, which protects the same pin observed by candidate persistence.
func validateResultCandidateSubmissionBinding(ctx context.Context, item *TodoItem, pinnedRepair bool) error {
	base, patch := ctx.Value(resultPatchBaseKey{}).(string)
	if patch && (item == nil || item.ResultCandidate == nil || !item.ResultCandidate.Prepared || item.ResultCandidate.SHA256 != base) {
		return rejectLocalResult(RepairFailureSource, errors.New("candidate_stale"))
	}
	if pinnedRepair && !patch && item != nil && item.ResultCandidate != nil {
		return rejectLocalResult(RepairFailureContract, errResultCandidatePinned)
	}
	return nil
}

func (c *Coordinator) usesPinnedCandidateRepair(ref *ResultContractRef) bool {
	compiled, err := c.compiledResultContract(ref)
	return err == nil && compiled != nil && compiled.pinnedCandidateRepair
}

// ResultCandidate is unaccepted submission evidence, never a TaskResult. Its
// immutable bytes live in CAS; this descriptor is carried by canonical events.
type ResultCandidate struct {
	Prepared     bool                    `json:"prepared,omitzero"`
	Version      int                     `json:"version"`
	BranchID     string                  `json:"branch_id"`
	SourceRunID  string                  `json:"source_run_id"`
	TaskID       string                  `json:"task_id"`
	Agent        string                  `json:"agent"`
	Attempt      int                     `json:"attempt"`
	ContractID   string                  `json:"contract_id"`
	ContractHash string                  `json:"contract_hash"`
	InputsID     string                  `json:"inputs_id"`
	InputsHash   string                  `json:"inputs_hash"`
	EvidenceHash string                  `json:"evidence_hash"`
	ParentSHA256 string                  `json:"parent_sha256,omitempty"`
	ArtifactID   string                  `json:"artifact_id"`
	SHA256       string                  `json:"sha256"`
	Issues       []ResultSubmissionIssue `json:"issues"`
	Truncated    bool                    `json:"truncated,omitzero"`
}

func cloneResultCandidate(c *ResultCandidate) *ResultCandidate {
	if c == nil {
		return nil
	}
	copy := *c
	copy.Issues = slices.Clone(c.Issues)
	for i := range copy.Issues {
		copy.Issues[i].Expected = slices.Clone(copy.Issues[i].Expected)
	}
	return &copy
}

func (c *Coordinator) resultCandidateEvidenceHash(ctx context.Context, item *TodoItem) (string, error) {
	sources, err := c.resultCandidateEvidenceSources(ctx, item)
	if err != nil {
		return "", err
	}
	// Wall-clock timing is display state that events do not carry. Including it
	// would make every candidate stale once its run is reopened.
	for i, source := range sources {
		stable := *source
		stable.StartedAt, stable.EndedAt = time.Time{}, time.Time{}
		sources[i] = &stable
	}
	return collectionDigest(sources)
}

func (c *Coordinator) resultCandidateEvidenceSources(ctx context.Context, item *TodoItem) ([]*TodoItem, error) {
	// Hash the actual accepted results, including bindings/receipts, rather
	// than accepting a model-supplied list of source hashes.
	owner := c.dependencyViewOwner(item.ID)
	var sources []*TodoItem
	for _, id := range resultDependencyIDs(item) {
		source := owner.todoItemByID(id)
		if source == nil || source.Status != TaskDone || source.TypedResult == nil {
			return nil, fmt.Errorf("candidate source %s is unavailable", id)
		}
		if err := owner.validateAcceptedDependencyPayloadWithContext(ctx, source); err != nil {
			return nil, err
		}
		sources = append(sources, source)
	}
	return sources, nil
}

func (c *Coordinator) saveResultCandidate(ctx context.Context, taskID, raw string, issues []ResultSubmissionIssue, truncated bool, base *ResultCandidate) (*ResultCandidate, error) {
	identity, err := submitResultRuntimeIdentityFromContext(ctx, c, taskID)
	if err != nil {
		return nil, err
	}
	c.taskProjectionMu.Lock()
	defer c.taskProjectionMu.Unlock()
	controller := c.occurrenceController(taskID)
	controller.projectionMu.Lock()
	defer controller.projectionMu.Unlock()
	snapshot := controller.snapshot()
	item := c.todoItemByID(taskID)
	if item == nil || item.ResultContract == nil || !snapshot.opened || snapshot.result != nil || snapshot.reserved || !sameTaskResultOccurrence(snapshot.identity, identity) || item.OccurrenceRevision != identity.OccurrenceRevision || item.DispatchID != identity.DispatchID {
		return nil, errTaskResultStale
	}
	tx, err := c.beginTaskResultSubmission(identity)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.rollback() }()
	pinnedRepair := c.usesPinnedCandidateRepair(item.ResultContract)
	if pinnedRepair && base == nil && item.ResultCandidate != nil {
		return nil, errResultCandidatePinned
	}
	if base != nil && (item.ResultCandidate == nil || item.ResultCandidate.SHA256 != base.SHA256 || item.ResultCandidate.Version != base.Version) {
		return nil, errTaskResultStale
	}
	if len(raw) > resultCandidateMaxBytes {
		return nil, fmt.Errorf("result candidate exceeds %d bytes", resultCandidateMaxBytes)
	}
	// Redact JSON once before hashing and storing. Event payloads carry only
	// the reference; subsequent event redaction cannot rewrite these bytes.
	redacted, err := utils.RedactJSON([]byte(raw))
	if err != nil {
		return nil, err
	}
	if _, err := decodeUniqueJSON(redacted); err != nil {
		return nil, err
	}
	if base != nil || len(issues) == 0 && !truncated {
		before, beforeErr := decodeResultContractJSON([]byte(raw))
		after, afterErr := decodeResultContractJSON(redacted)
		if err := errors.Join(beforeErr, afterErr); err != nil {
			return nil, err
		}
		// Keep the validated patch and the durable arguments equivalent.
		// Never publish a prepared record for a different value.
		if !reflect.DeepEqual(before, after) {
			return nil, errResultCandidateRedaction
		}
	}
	evidenceHash, err := c.resultCandidateEvidenceHash(ctx, item)
	if err != nil {
		return nil, fmt.Errorf("candidate evidence unavailable: %w", errors.Join(err, errTaskResultStale))
	}
	sourceRun := identity.RunID
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.RunID != "" {
		sourceRun = item.ExecutionReceipt.RunID
	}
	candidate := &ResultCandidate{Prepared: len(issues) == 0 && !truncated, Version: 1, BranchID: c.activeBranchID(), SourceRunID: sourceRun, TaskID: taskID, Agent: item.Agent, Attempt: identity.Attempt, ContractID: item.ResultContract.ID, ContractHash: item.ResultContract.SchemaSHA256, InputsID: item.RunInputSnapshotID, InputsHash: item.RunInputSnapshotHash, EvidenceHash: evidenceHash, Issues: issues, Truncated: truncated}
	if item.ResultCandidate != nil {
		candidate.Version = item.ResultCandidate.Version + 1
		candidate.ParentSHA256 = item.ResultCandidate.SHA256
	}
	body, err := json.Marshal(struct {
		Binding   *ResultCandidate `json:"binding"`
		Arguments jsontext.Value   `json:"arguments"`
	}{candidate, redacted}, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	if len(body) > resultCandidateMaxBytes*2 {
		return nil, fmt.Errorf("candidate envelope exceeds byte limit")
	}
	store, err := NewFileArtifactStore(c.artifactStoreRootPath(), c.artifactStoreRootPath())
	if err != nil {
		return nil, err
	}
	put, err := store.Put(ctx, PutArtifactRequest{Content: body, Path: "result-candidate.json", Kind: "result_candidate", MediaType: "application/json", RunID: sourceRun, TaskID: taskID, Agent: item.Agent, Attempt: identity.Attempt})
	if err != nil {
		return nil, err
	}
	candidate.ArtifactID, candidate.SHA256 = put.ID, put.SHA256
	data, err := json.Marshal(candidate)
	if err != nil {
		return nil, err
	}
	if c.hasDurableEventJournal() {
		_, err = c.EventJournal().Append(ctx, RunEvent{Type: string(EventTaskResultCandidate), RunID: c.executionRunID, BranchID: c.activeBranchID(), Actor: item.Agent, TaskID: taskID, IdempotencyKey: "result-candidate:" + c.activeBranchID() + ":" + taskID + ":" + candidate.SHA256, Payload: data})
		if err != nil {
			return nil, err
		}
	}
	item.ResultCandidate = candidate
	if err := c.taskTracker.TodoList().TryApplyProjectedItem(item); err != nil {
		return nil, err
	}
	return cloneResultCandidate(candidate), nil
}

func (c *Coordinator) loadResultCandidate(ctx context.Context, item *TodoItem, candidate *ResultCandidate) (map[string]any, error) {
	return c.loadResultCandidateAtBranch(ctx, item, candidate, c.activeBranchID())
}

func (c *Coordinator) loadResultCandidateAtBranch(ctx context.Context, item *TodoItem, candidate *ResultCandidate, branch string) (map[string]any, error) {
	if item == nil || candidate == nil {
		return nil, errTaskResultStale
	}
	evidenceHash, err := c.resultCandidateEvidenceHash(ctx, item)
	if err != nil || evidenceHash != candidate.EvidenceHash {
		return nil, fmt.Errorf("candidate evidence changed: %w", errors.Join(err, errTaskResultStale))
	}
	return c.readResultCandidateAtBranch(ctx, item, candidate, branch)
}

// readResultCandidateAtBranch authenticates the immutable candidate wrapper.
// Callers must independently authorize the source evidence binding.
func (c *Coordinator) readResultCandidateAtBranch(ctx context.Context, item *TodoItem, candidate *ResultCandidate, branch string) (map[string]any, error) {
	if candidate == nil || item == nil || item.ResultContract == nil || candidate.BranchID != branch || candidate.TaskID != item.ID || candidate.Agent != item.Agent || candidate.ContractID != item.ResultContract.ID || candidate.ContractHash != item.ResultContract.SchemaSHA256 || candidate.InputsID != item.RunInputSnapshotID || candidate.InputsHash != item.RunInputSnapshotHash || candidate.Version < 1 {
		return nil, errTaskResultStale
	}
	if item.ResultCandidate == nil || item.ResultCandidate.SHA256 != candidate.SHA256 || item.ResultCandidate.Version != candidate.Version {
		return nil, errTaskResultStale
	}
	if _, _, err := c.boundResultContract(item.ID); err != nil {
		return nil, err
	}
	if item.ExecutionReceipt != nil && (item.ExecutionReceipt.RunID != candidate.SourceRunID || item.ExecutionReceipt.Attempt != candidate.Attempt) {
		return nil, errTaskResultStale
	}
	store, err := OpenFileArtifactStoreReadOnly(c.artifactStoreRootPath(), c.artifactStoreRootPath())
	if err != nil {
		return nil, err
	}
	reader, err := store.Open(ctx, candidate.ArtifactID)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(reader, resultCandidateMaxBytes*2+1))
	if err := errors.Join(readErr, reader.Close()); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if len(data) > resultCandidateMaxBytes*2 || hex.EncodeToString(sum[:]) != candidate.SHA256 || candidate.ArtifactID != "sha256-"+candidate.SHA256 {
		return nil, fmt.Errorf("candidate content hash mismatch")
	}
	var stored struct {
		Binding   *ResultCandidate `json:"binding"`
		Arguments jsontext.Value   `json:"arguments"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return nil, err
	}
	expected := cloneResultCandidate(candidate)
	expected.ArtifactID = ""
	expected.SHA256 = ""
	a, _ := json.Marshal(expected, json.Deterministic(true))
	b, _ := json.Marshal(stored.Binding, json.Deterministic(true))
	if string(a) != string(b) {
		return nil, fmt.Errorf("candidate binding mismatch")
	}
	value, err := decodeResultContractJSON(stored.Arguments)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("candidate must be an object")
	}
	return object, nil
}

func validateResultCandidateEvent(event RunEvent) error {
	var candidate ResultCandidate
	if err := json.Unmarshal(event.Payload, &candidate); err != nil {
		return err
	}
	if event.TaskID == "" || candidate.TaskID != event.TaskID || candidate.Version < 1 || candidate.ArtifactID != "sha256-"+candidate.SHA256 || len(candidate.SHA256) != 64 {
		return fmt.Errorf("invalid result candidate identity")
	}
	return nil
}
