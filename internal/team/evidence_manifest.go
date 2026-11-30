package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func (c *Coordinator) buildEvidenceManifest(ctx context.Context, strict bool) (*EvidenceManifest, error) {
	if c == nil || c.session == nil || c.taskTracker == nil || c.taskTracker.TodoList() == nil {
		return nil, fmt.Errorf("evidence manifest requires a task tracker")
	}
	progress := c.beginRuntimeValidation("evidence_manifest", "")
	defer progress.close()
	runID := c.executionRunID
	if runID == "" {
		runID = "run-unknown"
	}
	req := EvidenceBuildRequest{
		RunID: runID, Workspace: c.session.Workspace,
		Items: c.taskTracker.TodoList().Items(), Strict: strict,
	}
	progress.checked("task snapshot")
	if err := c.bindRecoveredEvidence(ctx, &req); err != nil {
		return nil, fmt.Errorf("bind recovered evidence: %w", err)
	}
	progress.checked("recovered task evidence")
	manifest, err := c.EvidenceService().BuildRunManifest(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("build task evidence manifest: %w", err)
	}
	progress.checked("build and verify manifest")
	c.lastEvidenceManifestMu.Lock()
	c.lastEvidenceManifest = manifest
	c.lastEvidenceManifestMu.Unlock()
	return manifest, nil
}

type defaultEvidenceService struct{}

func (*defaultEvidenceService) BuildRunManifest(ctx context.Context, req EvidenceBuildRequest) (*EvidenceManifest, error) {
	if strings.TrimSpace(req.Workspace) == "" {
		return nil, fmt.Errorf("evidence manifest requires a workspace")
	}
	store, err := NewFileArtifactStore(req.Workspace, req.Workspace)
	if err != nil {
		return nil, err
	}
	manifest := &EvidenceManifest{RunID: req.RunID, Status: "accepted", RecoverySnapshotID: req.RecoverySnapshotID, RecoverySnapshotHash: req.RecoverySnapshotHash}
	completedCount := 0
	supportingCount := 0
	primaryCount := 0
	for _, item := range req.Items {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
		if item == nil {
			continue
		}
		if IsPrimaryOccurrence(item) {
			primaryCount++
			if primaryCount > 1 {
				return nil, fmt.Errorf("decision manifest has more than one active primary occurrence")
			}
			result := EvidenceResult{RequirementID: "primary_decision_valid", Validator: "primary-decision-process@v1", CheckedAt: nowUTC()}
			if item.Status == TaskDone && validatePrimaryManifestProof(item.PrimaryManifestProof, item) == nil {
				result.Status = "passed"
				result.PrimaryDecisionProof = clonePrimaryManifestProof(item.PrimaryManifestProof)
			} else {
				result.Status = "failed"
				result.Assertions = []string{"primary decision process proof is not satisfied"}
				manifest.Status = "failed"
			}
			manifest.EvidenceResults = append(manifest.EvidenceResults, result)
			continue
		}
		supportingCount++
		evidenceRun := req.RunID
		if sourceRun := req.RecoveredTaskRuns[item.ID]; sourceRun != "" {
			if item.Status != TaskDone || item.RunInputSnapshotID != req.RecoverySnapshotID || item.RunInputSnapshotHash != req.RecoverySnapshotHash || !runInputHashPattern.MatchString(req.RecoverySnapshotHash) {
				return nil, fmt.Errorf("task %q recovery evidence has a mismatched input snapshot", item.ID)
			}
			evidenceRun = sourceRun
		}
		result, refs, failed, err := buildTaskEvidence(ctx, store, evidenceRun, item, req.Strict)
		if err != nil {
			return nil, err
		}
		if item.Status != TaskDone {
			manifest.Status = "failed"
		} else {
			completedCount++
		}
		if failed {
			manifest.Status = "failed"
		}
		manifest.ArtifactRefs = append(manifest.ArtifactRefs, refs...)
		manifest.EvidenceResults = append(manifest.EvidenceResults, result)
	}
	applyEvidenceResolutions(manifest, req.Items)
	// Resolution proof satisfies a requirement, not an execution status. Keep
	// failed transcripts in ArtifactRefs, but derive acceptance from the sealed
	// effective requirements, including the replacement's own evidence.
	manifest.Status = "accepted"
	for _, result := range manifest.EvidenceResults {
		if result.Status != "passed" {
			manifest.Status = "failed"
		}
	}
	if completedCount == 0 && supportingCount > 0 {
		manifest.Status = "failed"
		if req.Strict {
			return nil, fmt.Errorf("no completed tasks with evidence")
		}
	} else if completedCount == 0 && supportingCount == 0 && primaryCount == 0 && req.Strict {
		return nil, fmt.Errorf("no completed tasks with evidence")
	}
	if err := manifest.Seal(); err != nil {
		return nil, err
	}
	if err := manifest.Verify(ctx, store); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(req.Workspace, logsDir, "evidence_manifest.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		return nil, fmt.Errorf("persist evidence manifest: %w", err)
	}
	return manifest, nil
}

func buildTaskEvidence(ctx context.Context, store *FileArtifactStore, runID string, item *TodoItem, strict bool) (EvidenceResult, []ArtifactRef, bool, error) {
	result := EvidenceResult{RequirementID: "task:" + item.ID, Validator: "task-verification", CheckedAt: nowUTC()}
	if item.Status != TaskDone {
		result.Status = "failed"
		var refs []ArtifactRef
		if receipt := latestExecutionReceiptWithTranscript(item, runID); receipt != nil {
			ref, err := transcriptEvidenceRef(ctx, store, item, receipt, runID)
			if err != nil {
				if strict {
					return EvidenceResult{}, nil, true, fmt.Errorf("failed task %q transcript evidence: %w", item.ID, err)
				}
			} else {
				refs = append(refs, ref)
				result.ArtifactRefs = append(result.ArtifactRefs, ref)
			}
		}
		return result, refs, true, nil
	}

	var refs []ArtifactRef
	if item.VerifyResult != nil && item.VerifyResult.ExitCode == 0 {
		result.Status = "passed"
	} else if item.TypedResult != nil && len(item.TypedResult.Evidence) > 0 {
		result.Status = "passed"
	} else {
		receipt := latestSuccessfulExecutionReceipt(item, runID)
		if receipt == nil || strings.TrimSpace(receipt.TranscriptRef) == "" {
			result.Status = "failed"
			if strict {
				return EvidenceResult{}, nil, true, fmt.Errorf("completed task %q (%s) is missing verification evidence", item.ID, item.Desc)
			}
		} else if ref, err := transcriptEvidenceRef(ctx, store, item, receipt, runID); err != nil {
			result.Status = "failed"
			if strict {
				return EvidenceResult{}, nil, true, fmt.Errorf("task %q transcript evidence: %w", item.ID, err)
			}
		} else {
			result.Status = "passed"
			refs = append(refs, ref)
			result.ArtifactRefs = append(result.ArtifactRefs, ref)
		}
	}
	// A successful verifier or typed result still needs the runner-owned
	// transcript in the exact task membership. Without this canonical addition,
	// a receipt-backed task with no separately declared artifacts reaches
	// binding with an empty ArtifactRefs set and is rejected as incomplete.
	if result.Status == "passed" {
		if receipt := latestSuccessfulExecutionReceipt(item, runID); receipt != nil {
			ref, err := transcriptEvidenceRef(ctx, store, item, receipt, runID)
			if err != nil {
				result.Status = "failed"
				if strict {
					return EvidenceResult{}, nil, true, fmt.Errorf("task %q transcript evidence: %w", item.ID, err)
				}
			} else if !containsArtifactID(refs, ref.ID) {
				refs = append(refs, ref)
				result.ArtifactRefs = append(result.ArtifactRefs, ref)
			}
		}
	}

	failed := false
	artifactRefs, artifactFailed, err := taskArtifactRefs(ctx, store, runID, item, strict)
	if err != nil {
		return EvidenceResult{}, nil, true, err
	}
	existingIDs := make(map[string]bool, len(refs)+len(artifactRefs))
	for _, ref := range refs {
		existingIDs[ref.ID] = true
	}
	for _, ref := range artifactRefs {
		if ref.ID != "" && existingIDs[ref.ID] {
			continue
		}
		refs = append(refs, ref)
		existingIDs[ref.ID] = true
		result.ArtifactRefs = append(result.ArtifactRefs, ref)
	}
	if artifactFailed {
		result.Status = "failed"
	}
	failed = artifactFailed || result.Status == "failed"
	if result.Status == "passed" {
		if err := bindEvidenceResult(runID, item, latestSuccessfulExecutionReceipt(item, runID), &result); err != nil {
			// Binding corruption is a terminal evidence failure even in the
			// non-strict/report path. "unverified" is reserved for an otherwise
			// successful run whose acceptance gate was not configured.
			result.Status = "failed"
			failed = true
			if strict {
				return EvidenceResult{}, nil, true, fmt.Errorf("task %q execution binding: %w", item.ID, err)
			}
		}
	}
	return result, refs, failed, nil
}

func containsArtifactID(refs []ArtifactRef, id string) bool {
	if id == "" {
		return false
	}
	for _, ref := range refs {
		if ref.ID == id {
			return true
		}
	}
	return false
}

func taskArtifactRefs(ctx context.Context, store *FileArtifactStore, runID string, item *TodoItem, strict bool) ([]ArtifactRef, bool, error) {
	if item.TypedResult == nil {
		return nil, false, nil
	}
	var refs []ArtifactRef
	failed := false
	attempt := item.Retries + 1
	if receipt := latestSuccessfulExecutionReceipt(item, runID); receipt != nil && receipt.Attempt > 0 {
		attempt = receipt.Attempt
	}
	for _, artifact := range item.TypedResult.Artifacts {
		if artifact.ID != "" {
			occurrence, err := projectArtifactOccurrence(ctx, store, artifact, runID, item.ID, attempt, item.Agent)
			if err != nil {
				if strict {
					return nil, true, fmt.Errorf("task %q artifact %q: %w", item.ID, artifact.ID, err)
				}
				failed = true
				continue
			}
			refs = append(refs, occurrence)
			continue
		}
		if strings.TrimSpace(artifact.Path) == "" {
			if strict {
				return nil, true, fmt.Errorf("task %q has artifact without path or id", item.ID)
			}
			failed = true
			continue
		}
		putResult, err := store.Put(ctx, PutArtifactRequest{Kind: artifact.Kind, Path: artifact.Path, Description: artifact.Description,
			SourcePath: artifact.Path, RunID: runID, TaskID: item.ID, Attempt: item.Retries + 1, Agent: item.Agent})
		if err != nil {
			if strict {
				return nil, true, err
			}
			failed = true
			continue
		}
		occurrence, err := projectArtifactOccurrence(ctx, store, putResult.ArtifactRef, runID, item.ID, attempt, item.Agent)
		if err != nil {
			if strict {
				return nil, true, fmt.Errorf("task %q artifact %q: %w", item.ID, putResult.ID, err)
			}
			failed = true
			continue
		}
		refs = append(refs, occurrence)
	}
	return refs, failed, nil
}

func bindEvidenceResult(runID string, item *TodoItem, receipt *ExecutionReceipt, result *EvidenceResult) error {
	if item == nil || receipt == nil || result == nil {
		return fmt.Errorf("missing execution receipt")
	}
	if receipt.RunID != runID || receipt.TaskID != item.ID || receipt.Attempt <= 0 || receipt.ModelExecutionID == "" || receipt.ProducerID == "" || strings.TrimSpace(receipt.TranscriptRef) == "" {
		return fmt.Errorf("receipt is not fully bound to run, task, attempt, producer, and transcript")
	}
	if item.RunInputSnapshotID != "" && (receipt.RunInputSnapshotID != item.RunInputSnapshotID || receipt.RunInputSnapshotHash != item.RunInputSnapshotHash) {
		return fmt.Errorf("receipt invocation input binding conflicts with task occurrence")
	}
	if item.MaterializedActionPayloadHash != "" && (receipt.RunInputSnapshotID != item.RunInputSnapshotID ||
		receipt.RunInputSnapshotHash != item.RunInputSnapshotHash ||
		receipt.MaterializedActionPayloadHash != item.MaterializedActionPayloadHash ||
		!maps.Equal(receipt.BoundInputs, item.BoundInputs)) {
		return fmt.Errorf("receipt action input binding conflicts with task occurrence")
	}
	if item.TypedResult != nil && item.TypedResult.RuntimeOutputsHash != "" &&
		receipt.RuntimeOutputsHash != item.TypedResult.RuntimeOutputsHash {
		return fmt.Errorf("receipt runtime output digest conflicts with task result")
	}
	if receipt.RuntimeMediaHash != runtimeMediaHash(item.TypedResult) {
		return fmt.Errorf("receipt runtime media digest conflicts with task result")
	}
	ids := make([]string, 0, len(result.ArtifactRefs))
	for _, ref := range result.ArtifactRefs {
		if ref.ID == "" {
			return fmt.Errorf("artifact membership contains an unsealed reference")
		}
		ids = append(ids, ref.ID)
	}
	result.Binding = &EvidenceBinding{
		RunID: runID, TaskID: item.ID, Attempt: receipt.Attempt,
		ModelExecutionID: receipt.ModelExecutionID, ProducerID: receipt.ProducerID,
		TranscriptRef: receipt.TranscriptRef, ArtifactIDs: ids,
		RunInputSnapshotID: receipt.RunInputSnapshotID, RunInputSnapshotHash: receipt.RunInputSnapshotHash,
		MaterializedActionPayloadHash: receipt.MaterializedActionPayloadHash, BoundInputs: cloneStringMap(receipt.BoundInputs),
		ActionInvocationID: receipt.ActionInvocationID, RuntimeOutputsHash: receipt.RuntimeOutputsHash,
		RuntimeMediaHash: receipt.RuntimeMediaHash,
	}
	return nil
}

// transcriptEvidenceRef resolves current opaque transcript references from the
// artifact store. Filesystem paths remain supported for legacy receipts, but an
// opaque ID is never reinterpreted as a path.
func transcriptEvidenceRef(ctx context.Context, store *FileArtifactStore, item *TodoItem, receipt *ExecutionReceipt, runID string) (ArtifactRef, error) {
	transcriptRef := strings.TrimSpace(receipt.TranscriptRef)
	if strings.HasPrefix(transcriptRef, "sha256-") && validArtifactID(transcriptRef) {
		ref, err := projectArtifactOccurrence(ctx, store, ArtifactRef{ID: transcriptRef}, runID, item.ID, receipt.Attempt, item.Agent)
		if err != nil {
			return ArtifactRef{}, fmt.Errorf("resolve transcript artifact for task %s: %w", item.ID, err)
		}
		return ref, nil
	}
	putResult, err := store.Put(ctx, PutArtifactRequest{
		Kind:        "task_transcript",
		Path:        transcriptRef,
		Description: fmt.Sprintf("runner transcript for task %s", item.ID),
		SourcePath:  transcriptRef,
		RunID:       runID,
		TaskID:      item.ID,
		Attempt:     receipt.Attempt,
		Agent:       item.Agent,
	})
	if err != nil {
		return ArtifactRef{}, err
	}
	return projectArtifactOccurrence(ctx, store, putResult.ArtifactRef, runID, item.ID, receipt.Attempt, item.Agent)
}

// projectArtifactOccurrence validates the immutable content-addressed record
// and returns a manifest-local occurrence. The store metadata is first-write
// immutable; run/task/attempt/agent belong to this occurrence and must never
// be written back to the store.
func projectArtifactOccurrence(ctx context.Context, store *FileArtifactStore, source ArtifactRef, runID, taskID string, attempt int, agentName string) (ArtifactRef, error) {
	if store == nil || !validArtifactID(source.ID) {
		return ArtifactRef{}, fmt.Errorf("artifact reference has no valid id")
	}
	immutable, err := store.Get(ctx, source.ID)
	if err != nil {
		return ArtifactRef{}, err
	}
	if source.SHA256 != "" && source.SHA256 != immutable.SHA256 {
		return ArtifactRef{}, fmt.Errorf("artifact %q digest conflicts with immutable metadata", source.ID)
	}
	if source.ByteSize != 0 && source.ByteSize != immutable.ByteSize {
		return ArtifactRef{}, fmt.Errorf("artifact %q size conflicts with immutable metadata", source.ID)
	}
	if source.Bytes != 0 && source.Bytes != immutable.Bytes {
		return ArtifactRef{}, fmt.Errorf("artifact %q byte count conflicts with immutable metadata", source.ID)
	}
	if immutable.SHA256 == "" || immutable.ByteSize < 0 || immutable.Bytes != 0 && immutable.Bytes != immutable.ByteSize {
		return ArtifactRef{}, fmt.Errorf("artifact %q has invalid immutable metadata", source.ID)
	}
	if err := store.Verify(ctx, immutable); err != nil {
		return ArtifactRef{}, err
	}
	occurrence := immutable
	occurrence.RunID = runID
	occurrence.TaskID = taskID
	occurrence.Attempt = attempt
	occurrence.Agent = agentName
	return occurrence, nil
}

// LatestSuccessfulExecutionReceipt exposes the winning-attempt selection rule
// used to build evidence bindings, so external verifiers (internal/auditverify)
// can independently re-derive the same winning attempt from persisted receipts
// instead of guessing at (or re-implementing) the tie-break rule.
func LatestSuccessfulExecutionReceipt(item *TodoItem, runID string) *ExecutionReceipt {
	return latestSuccessfulExecutionReceipt(item, runID)
}

// AmbiguousSuccessfulExecutionReceipts counts competing successful producer
// identities without confusing an admitted retry with parallel candidates.
// Earlier known occurrences are superseded only when the existing winner
// proves the task's current lifecycle occurrence. Unknown legacy occurrences
// and a mismatched winner retain the conservative whole-run check.
func AmbiguousSuccessfulExecutionReceipts(item *TodoItem, runID string) (bool, int) {
	if item == nil || runID == "" {
		return false, 0
	}
	currentOccurrence := 0
	if winner := latestSuccessfulExecutionReceipt(item, runID); winner != nil &&
		winner.OccurrenceAttempt > 0 && winner.OccurrenceAttempt == item.Retries+1 {
		currentOccurrence = winner.OccurrenceAttempt
	}
	seen := make(map[string]bool)
	add := func(receipt ExecutionReceipt) {
		if receipt.RunID != runID || !receipt.Succeeded() || strings.TrimSpace(receipt.TranscriptRef) == "" {
			return
		}
		if currentOccurrence > 0 && receipt.OccurrenceAttempt > 0 && receipt.OccurrenceAttempt < currentOccurrence {
			return
		}
		seen[receipt.ModelExecutionID+"\x00"+receipt.TranscriptRef] = true
	}
	for _, receipt := range item.ExecutionReceipts {
		add(receipt)
	}
	if item.ExecutionReceipt != nil {
		add(*item.ExecutionReceipt)
	}
	return len(seen) > 1, len(seen)
}

// latestSuccessfulExecutionReceipt returns runner-owned transcript evidence for
// a completed task. Retries are searched newest-first so a stale failed attempt
// cannot satisfy the final task evidence requirement.
func latestSuccessfulExecutionReceipt(item *TodoItem, runID string) *ExecutionReceipt {
	if item == nil {
		return nil
	}
	for i := len(item.ExecutionReceipts) - 1; i >= 0; i-- {
		receipt := &item.ExecutionReceipts[i]
		if receipt.RunID != runID {
			continue
		}
		if !receipt.Succeeded() {
			continue
		}
		if strings.TrimSpace(receipt.TranscriptRef) != "" {
			return receipt
		}
	}
	if item.ExecutionReceipt != nil {
		if item.ExecutionReceipt.RunID != runID {
			return nil
		}
		if item.ExecutionReceipt.Succeeded() {
			if strings.TrimSpace(item.ExecutionReceipt.TranscriptRef) != "" {
				return item.ExecutionReceipt
			}
		}
	}
	return nil
}

// latestExecutionReceiptWithTranscript returns forensic evidence regardless of
// exit status. It is used only for failed task manifest entries; successful
// requirements continue to require latestSuccessfulExecutionReceipt.
func latestExecutionReceiptWithTranscript(item *TodoItem, runID string) *ExecutionReceipt {
	if item == nil {
		return nil
	}
	for i := len(item.ExecutionReceipts) - 1; i >= 0; i-- {
		receipt := &item.ExecutionReceipts[i]
		if receipt.RunID != runID {
			continue
		}
		if strings.TrimSpace(receipt.TranscriptRef) != "" {
			return receipt
		}
	}
	if item.ExecutionReceipt != nil && item.ExecutionReceipt.RunID == runID && strings.TrimSpace(item.ExecutionReceipt.TranscriptRef) != "" {
		return item.ExecutionReceipt
	}
	return nil
}

// finalizeEvidenceManifest binds the run-level acceptance observation to the
// task/artifact evidence before the run outcome is published.
func (c *Coordinator) finalizeEvidenceManifest(ctx context.Context, acceptance *AcceptanceResult) error {
	if c == nil {
		return fmt.Errorf("nil coordinator")
	}
	c.lastEvidenceManifestMu.RLock()
	manifest := c.lastEvidenceManifest
	c.lastEvidenceManifestMu.RUnlock()
	if manifest == nil {
		var err error
		manifest, err = c.buildEvidenceManifest(ctx, false)
		if err != nil {
			return err
		}
	}
	manifest, err := c.EvidenceService().FinalizeRunManifest(ctx, EvidenceFinalizeRequest{
		Workspace: c.session.Workspace, Manifest: manifest, Acceptance: acceptance,
	})
	if err != nil {
		return fmt.Errorf("bind acceptance evidence and verify manifest: %w", err)
	}
	c.lastEvidenceManifestMu.Lock()
	c.lastEvidenceManifest = manifest
	c.lastEvidenceManifestMu.Unlock()
	return nil
}

func (*defaultEvidenceService) FinalizeRunManifest(ctx context.Context, req EvidenceFinalizeRequest) (*EvidenceManifest, error) {
	if strings.TrimSpace(req.Workspace) == "" {
		return nil, fmt.Errorf("evidence manifest requires a workspace")
	}
	if req.Manifest == nil {
		return nil, fmt.Errorf("evidence manifest is required for finalization")
	}
	manifest := req.Manifest
	for i := range manifest.EvidenceResults {
		if manifest.EvidenceResults[i].RequirementID == "run:acceptance" {
			manifest.EvidenceResults = append(manifest.EvidenceResults[:i], manifest.EvidenceResults[i+1:]...)
			break
		}
	}
	acceptanceResult := EvidenceResult{RequirementID: "run:acceptance", Validator: "acceptance-gate", CheckedAt: nowUTC()}
	switch {
	case req.Acceptance == nil || req.Acceptance.EffectiveState() == AcceptanceNotConfigured:
		acceptanceResult.Status = "not_configured"
		if manifest.Status == "accepted" {
			manifest.Status = "unverified"
		}
	case req.Acceptance.IsPassed():
		acceptanceResult.Status = "passed"
	default:
		acceptanceResult.Status = "failed"
		manifest.Status = "failed"
		acceptanceResult.Assertions = append(acceptanceResult.Assertions, req.Acceptance.Errors...)
	}
	manifest.EvidenceResults = append(manifest.EvidenceResults, acceptanceResult)
	if err := manifest.Seal(); err != nil {
		return nil, err
	}
	store, err := NewFileArtifactStore(req.Workspace, req.Workspace)
	if err != nil {
		return nil, err
	}
	if err := manifest.Verify(ctx, store); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(req.Workspace, logsDir, "evidence_manifest.json"), b, 0o644); err != nil {
		return nil, fmt.Errorf("persist evidence manifest: %w", err)
	}
	return manifest, nil
}

func nowUTC() time.Time { return time.Now().UTC() }

func verifyEvidenceBinding(manifest EvidenceManifest, result EvidenceResult, refsByID map[string][]ArtifactRef) error {
	if result.Binding == nil {
		return fmt.Errorf("evidence requirement %q has no sealed execution binding", result.RequirementID)
	}
	b := result.Binding
	wantTask, err := evidenceProducerTask(manifest, result)
	if err != nil {
		return err
	}
	if (b.RunID != manifest.RunID && !manifest.recoveryBindingMatches(b)) || b.TaskID == "" || b.TaskID != wantTask || b.Attempt <= 0 || b.ModelExecutionID == "" || b.ProducerID == "" || b.TranscriptRef == "" {
		return fmt.Errorf("evidence requirement %q has conflicting execution binding", result.RequirementID)
	}
	if strings.HasPrefix(b.TranscriptRef, "sha256-") && !slices.Contains(b.ArtifactIDs, b.TranscriptRef) {
		return fmt.Errorf("evidence requirement %q transcript is outside artifact membership", result.RequirementID)
	}
	if err := verifyEvidenceInputBinding(result.RequirementID, b); err != nil {
		return err
	}
	if b.ActionInvocationID != "" || b.RuntimeOutputsHash != "" {
		if strings.TrimSpace(b.ActionInvocationID) == "" || !runInputHashPattern.MatchString(b.RuntimeOutputsHash) {
			return fmt.Errorf("evidence requirement %q has incomplete runtime output binding", result.RequirementID)
		}
	}
	if b.RuntimeMediaHash != "" && !runInputHashPattern.MatchString(b.RuntimeMediaHash) {
		return fmt.Errorf("evidence requirement %q has an invalid runtime media binding", result.RequirementID)
	}
	wantIDs := make([]string, 0, len(result.ArtifactRefs))
	if len(result.ArtifactRefs) == 0 {
		return fmt.Errorf("evidence requirement %q has no transcript/artifact membership", result.RequirementID)
	}
	seen := make(map[string]bool, len(result.ArtifactRefs))
	for _, ref := range result.ArtifactRefs {
		if ref.ID == "" || seen[ref.ID] {
			return fmt.Errorf("evidence requirement %q has invalid artifact membership", result.RequirementID)
		}
		seen[ref.ID] = true
		wantIDs = append(wantIDs, ref.ID)
		found := false
		candidates := manifest.ArtifactRefs
		if refsByID != nil {
			candidates = refsByID[ref.ID]
		}
		for _, manifestRef := range candidates {
			if manifestRef.ID == ref.ID && manifestRef.RunID == b.RunID && manifestRef.TaskID == b.TaskID && manifestRef.Attempt == b.Attempt && (manifestRef.Agent == "" || manifestRef.Agent == b.ProducerID) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("evidence requirement %q references artifact outside manifest", result.RequirementID)
		}
	}
	gotIDs := append([]string(nil), b.ArtifactIDs...)
	sort.Strings(wantIDs)
	sort.Strings(gotIDs)
	if !slices.Equal(wantIDs, gotIDs) {
		return fmt.Errorf("evidence requirement %q has incomplete artifact membership", result.RequirementID)
	}
	return nil
}

// VerifiedTaskBinding returns only a binding that passed the manifest's
// structural checks. It is the sole report-facing task identity accessor.
func (m EvidenceManifest) VerifiedTaskBinding(taskID string) (*EvidenceBinding, bool) {
	if taskID == "" {
		return nil, false
	}
	for _, result := range m.EvidenceResults {
		if result.RequirementID != "task:"+taskID || !strings.EqualFold(result.Status, "passed") || result.Binding == nil {
			continue
		}
		if verifyEvidenceBinding(m, result, nil) != nil {
			return nil, false
		}
		binding := *result.Binding
		binding.ArtifactIDs = append([]string(nil), result.Binding.ArtifactIDs...)
		binding.BoundInputs = cloneStringMap(result.Binding.BoundInputs)
		return &binding, true
	}
	return nil, false
}

func verifyEvidenceInputBinding(requirementID string, b *EvidenceBinding) error {
	if b.RunInputSnapshotID != "" || b.RunInputSnapshotHash != "" || b.MaterializedActionPayloadHash != "" || len(b.BoundInputs) > 0 {
		if b.RunInputSnapshotID == "" || !runInputHashPattern.MatchString(b.RunInputSnapshotHash) {
			return fmt.Errorf("evidence requirement %q has incomplete invocation input binding", requirementID)
		}
		if (b.MaterializedActionPayloadHash != "" || len(b.BoundInputs) > 0) &&
			(!runInputHashPattern.MatchString(b.MaterializedActionPayloadHash) || len(b.BoundInputs) == 0) {
			return fmt.Errorf("evidence requirement %q has incomplete action input binding", requirementID)
		}
		for name, hash := range b.BoundInputs {
			if strings.TrimSpace(name) == "" || !runInputHashPattern.MatchString(hash) {
				return fmt.Errorf("evidence requirement %q has invalid bound input", requirementID)
			}
		}
	}
	return nil
}
