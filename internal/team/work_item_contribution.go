package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

var errContributionEvidence = errors.New("invalid contribution evidence")

// A staged contribution proves local verification only. It neither completes
// ownership nor supplies a task result, acceptance decision or apply intent.
type stagedContribution struct {
	contributionEvidence
	LeaseSHA256 string      `json:"lease_sha256"`
	Artifact    ArtifactRef `json:"artifact"`
}

// A replacement dispatch may have a fresh fence. The verified work retains
// its CAS identity while the staging event binds the lease that admitted it.
type contributionEvidence struct {
	RunID          string `json:"run_id"`
	BranchID       string `json:"branch_id"`
	TaskID         string `json:"task_id"`
	Attempt        int    `json:"attempt"`
	WorkItemID     string `json:"work_item_id"`
	BindingDigest  string `json:"binding_digest"`
	DeltaDigest    string `json:"delta_digest"`
	ManifestSHA256 string `json:"manifest_sha256"`
	ReceiptSHA256  string `json:"receipt_sha256"`
}

// The caller supplies the manifest sealed by objective verification. Rehash
// the entire delta (including the world and both snapshots) before staging.
func (c *Coordinator) stageContribution(ctx context.Context, delta *AttemptWorkspaceDelta) (*stagedContribution, error) {
	lease, ok := ctx.Value(workItemLeaseContextKey{}).(WorkItemLease)
	if !ok || !lease.OwnershipMode.isExclusive() || strings.TrimSpace(lease.TaskID) == "" {
		return nil, ErrWorkItemLeaseStale
	}
	if err := validateAttemptWorkspaceDelta(delta); err != nil {
		return nil, err
	}
	manifest, err := normalizedDeltaDigest(delta)
	if err != nil {
		return nil, errContributionEvidence
	}
	controller := c.occurrenceController(lease.TaskID)
	controller.projectionMu.Lock()
	defer controller.projectionMu.Unlock()
	registry := c.workItemOwnershipRegistry()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	slot := registry.slots[lease.WorkItemID]
	if slot == nil || slot.active == nil || *slot.active != lease {
		return nil, ErrWorkItemLeaseStale
	}
	item := c.todoItemByID(lease.TaskID)
	if item == nil || item.Status != TaskVerifying || item.ExecutionReceipt == nil || item.WorkItem == nil ||
		delta.BaselineDigest != item.WorkItem.BaselineDigest || delta.WorldID != item.ExecutionReceipt.ExecutionWorldID {
		return nil, errContributionEvidence
	}
	verified, err := c.contributionManifest(item)
	if err != nil {
		return nil, err
	}
	if verified != manifest {
		return nil, errContributionEvidence
	}
	b := item.WorkItem
	if lease.RunID != c.executionRunID || lease.RunID != item.ExecutionReceipt.RunID || lease.BranchID != c.activeBranchID() || lease.BindingDigest != b.Digest ||
		lease.WorkItemID != b.WorkItemID || lease.OwnershipMode != b.OwnershipMode || lease.Revision != b.Revision ||
		!strings.EqualFold(lease.OwnerAgent, item.Agent) || lease.OccurrenceRevision > item.OccurrenceRevision || lease.Attempt > item.Retries+1 {
		return nil, ErrWorkItemLeaseStale
	}
	evidence, err := c.contributionEvidence(item, delta.Digest, manifest)
	if err != nil {
		return nil, err
	}
	if prior, err := c.lookupContribution(ctx, item); err != nil || prior != nil {
		if prior != nil && prior.contributionEvidence != evidence {
			return nil, errContributionEvidence
		}
		return prior, err
	}
	leaseBytes, err := json.Marshal(lease)
	if err != nil {
		return nil, err
	}
	stage := &stagedContribution{contributionEvidence: evidence, LeaseSHA256: sha256HexBytes(leaseBytes)}
	body, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	root := c.artifactStoreRootPath()
	store, err := NewFileArtifactStore(root, root)
	if err != nil {
		return nil, err
	}
	put, err := store.Put(ctx, PutArtifactRequest{Kind: "contribution", Path: "contribution.json", Content: body,
		RunID: lease.RunID, TaskID: item.ID, Agent: lease.OwnerAgent, Attempt: item.Retries + 1, CreatedAt: item.VerifyResult.EvaluatedAt})
	if err != nil {
		return nil, err
	}
	stage.Artifact = put.ArtifactRef
	if err := stage.verifyArtifact(ctx, store, body); err != nil {
		return nil, err
	}
	return c.recordContribution(ctx, item, stage)
}

func (c *Coordinator) contributionManifest(item *TodoItem) (string, error) {
	checks, err := c.loadBoundNormalizedCompletion(item, item.TypedResult, "")
	if err != nil {
		return "", fmt.Errorf("%w: %w", errContributionEvidence, err)
	}
	if item.VerifyResult == nil || !checks.verified(item, item.VerifyResult) {
		return "", errContributionEvidence
	}
	return checks.verifiedWorkspaceManifest(item, false)
}

// Bind hashes of the canonical receipt (including its verifier) and work
// item (including contract and dependencies). Never copy command output or
// file contents into the journal. Dispatch counters can restart on retry.
func (c *Coordinator) contributionEvidence(item *TodoItem, delta, manifest string) (contributionEvidence, error) {
	b, r := item.WorkItem, item.ExecutionReceipt
	if b == nil || validateWorkItemBinding(b) != nil || !b.OwnershipMode.isExclusive() ||
		b.ContractID == "" || b.ContractHash == "" || b.ContractID != item.ContractID ||
		b.ContractHash != item.ContractHash || b.ContractRevision != item.ContractRevision ||
		b.BaselineDigest == "" || b.InputDigest == "" || item.RunInputSnapshotHash != "" && item.RunInputSnapshotHash != b.InputDigest ||
		b.VerificationDigest == "" || b.VerificationDigest != workItemVerificationDigest(item.Verify, item.VerifyMode, item.VerifySpec) {
		return contributionEvidence{}, ErrWorkItemInvalidBinding
	}
	for _, dep := range b.Dependencies {
		if dep.Digest == "" || dep.TaskID == "" && dep.WorkItemID == "" {
			return contributionEvidence{}, ErrWorkItemInvalidBinding
		}
	}
	if r == nil || !r.Succeeded() || r.RunID == "" || r.TaskID != item.ID ||
		r.Attempt < 1 || r.OccurrenceAttempt != item.Retries+1 || r.ExecutionWorldID == "" ||
		r.RunInputSnapshotHash != item.RunInputSnapshotHash || !isVerifySuccess(r.VerifyResult) ||
		!sameCanonicalEvidence(r.VerifyResult, item.VerifyResult) || r.VerifyResult.EvaluatedAt.IsZero() ||
		!validCollectionDigest(delta) || !validCollectionDigest(manifest) {
		return contributionEvidence{}, errContributionEvidence
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return contributionEvidence{}, err
	}
	return contributionEvidence{RunID: r.RunID, BranchID: c.activeBranchID(), TaskID: item.ID, Attempt: r.OccurrenceAttempt,
		WorkItemID: b.WorkItemID, BindingDigest: b.Digest, DeltaDigest: delta, ManifestSHA256: manifest, ReceiptSHA256: sha256HexBytes(raw)}, nil
}

func validateContributionEvent(ev RunEvent) error {
	var s stagedContribution
	if json.Unmarshal(ev.Payload, &s) != nil || ev.Actor != "runtime" || ev.BranchID == "" || ev.TaskID == "" || ev.Attempt < 1 ||
		ev.IdempotencyKey != contributionKey(ev.RunID, ev.TaskID, ev.Attempt) ||
		s.RunID != ev.RunID || s.BranchID != ev.BranchID || s.TaskID != ev.TaskID || s.Attempt != ev.Attempt ||
		s.WorkItemID == "" || !validCollectionDigest(s.BindingDigest) || !validCollectionDigest(s.DeltaDigest) ||
		!validCollectionDigest(s.ManifestSHA256) || !validCollectionDigest(s.ReceiptSHA256) || !validCollectionDigest(s.LeaseSHA256) {
		return errContributionEvidence
	}
	body, err := json.Marshal(s.contributionEvidence)
	if err != nil {
		return err
	}
	return s.validateReference(body)
}

func (s *stagedContribution) validateReference(body []byte) error {
	digest := sha256HexBytes(body)
	a := s.Artifact
	if a.ID != "sha256-"+digest || a.SHA256 != digest || a.RunID != s.RunID || a.TaskID != s.TaskID || a.Attempt != s.Attempt ||
		a.Kind != "contribution" || a.Type != a.Kind || a.Path != "contribution.json" || a.Bytes != int64(len(body)) ||
		a.ByteSize != a.Bytes || a.Agent == "" || a.CreatedAt.IsZero() {
		return errContributionEvidence
	}
	return nil
}

func (s *stagedContribution) verifyArtifact(ctx context.Context, store *FileArtifactStore, body []byte) error {
	if err := s.validateReference(body); err != nil {
		return err
	}
	a := s.Artifact
	ref, err := store.Resolve(ctx, a)
	if err != nil {
		return err
	}
	if !sameArtifactRef(a, ref) {
		return errContributionEvidence
	}
	return nil
}

func contributionKey(run, task string, attempt int) string {
	h := newSHA256Hasher()
	writeDigestRecord(h, run, task, fmt.Sprint(attempt))
	return "contribution_staged:" + encodeHash(h)
}

// Only the event establishes staging. An orphan CAS object left before
// commit is safe to put again. The journal projection commits in the same
// transaction and is never a cache put or a terminal typed result.
func (c *Coordinator) recordContribution(ctx context.Context, item *TodoItem, s *stagedContribution) (*stagedContribution, error) {
	payload, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	ev := RunEvent{
		Type: string(EventContributionStaged), Actor: "runtime",
		RunID: s.RunID, BranchID: s.BranchID, TaskID: item.ID, Attempt: item.Retries + 1,
		Payload: payload, Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
	}
	ev.IdempotencyKey = contributionKey(ev.RunID, item.ID, ev.Attempt)
	row, err := json.Marshal(journalRecord{
		Op: ev.Type, RunID: ev.RunID, TaskID: item.ID,
		Agent: s.Artifact.Agent, TS: ev.Timestamp, StagedContribution: s,
	})
	if err != nil {
		return nil, err
	}
	events, err := c.eventStore.appendEventsWithProjection(ctx, []RunEvent{ev}, nil, func(ctx context.Context, tx *sql.Tx) error { return insertTaskJournalRecord(ctx, tx, row) })
	if err != nil {
		return nil, err
	}
	var stored stagedContribution
	if events[0].Type != ev.Type || json.Unmarshal(events[0].Payload, &stored) != nil || !sameCanonicalEvidence(s, &stored) {
		return nil, ErrEventBatchConflict
	}
	return s, nil
}

// Restart reads the original event without acquiring a new writer lease. Each
// invocation has its own run ID, so the receipt names the run that staged it.
// Absence means no staging commit. Missing or changed evidence is an error,
// never an instruction to repeat worker or verifier effects.
func (c *Coordinator) lookupContribution(ctx context.Context, item *TodoItem) (*stagedContribution, error) {
	if c.eventStore == nil || item == nil || item.ExecutionReceipt == nil || item.ExecutionReceipt.RunID == "" {
		return nil, errContributionEvidence
	}
	branch := c.activeBranchID()
	events, err := c.eventStore.QueryEvents(EventQuery{
		RunID: item.ExecutionReceipt.RunID, TaskID: item.ID, Attempt: item.Retries + 1,
		BranchID: branch, Types: []string{string(EventContributionStaged)},
	})
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, nil
	}
	ev := events[0]
	if len(events) != 1 || validateContributionEvent(ev) != nil {
		return nil, errContributionEvidence
	}
	verifiedManifest, err := c.contributionManifest(item)
	if err != nil {
		return nil, err
	}
	var s stagedContribution
	if json.Unmarshal(ev.Payload, &s) != nil || s.ManifestSHA256 != verifiedManifest || s.Artifact.Attempt != ev.Attempt {
		return nil, errContributionEvidence
	}
	expected, err := c.contributionEvidence(item, s.DeltaDigest, verifiedManifest)
	if err != nil {
		return nil, err
	}
	if expected != s.contributionEvidence ||
		!strings.EqualFold(s.Artifact.Agent, item.Agent) || !s.Artifact.CreatedAt.Equal(item.VerifyResult.EvaluatedAt) {
		return nil, errContributionEvidence
	}
	body, err := json.Marshal(expected)
	if err != nil {
		return nil, err
	}
	root := c.artifactStoreRootPath()
	store, err := OpenFileArtifactStoreReadOnly(root, root)
	if err != nil {
		return nil, err
	}
	if err := s.verifyArtifact(ctx, store, body); err != nil {
		return nil, err
	}
	return &s, nil
}
