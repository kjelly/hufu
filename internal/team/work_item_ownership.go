package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// WorkItemOwnershipMode classifies how a task occurrence interacts with a
// logical work item.
type WorkItemOwnershipMode string

const (
	WorkItemOwnershipWriter   WorkItemOwnershipMode = "writer"
	WorkItemOwnershipReadOnly WorkItemOwnershipMode = "read_only"
	WorkItemOwnershipJudge    WorkItemOwnershipMode = "judge"
	WorkItemOwnershipRevision WorkItemOwnershipMode = "revision"
)

var (
	ErrWorkItemAlreadyOwned      = errors.New("work item is already owned by an active exclusive lease")
	ErrWorkItemDuplicateDispatch = errors.New("work item duplicate dispatch rejected")
	ErrWorkItemLeaseStale        = errors.New("work item lease is stale or revoked")
	ErrWorkItemInvalidBinding    = errors.New("work item binding is invalid")
)

// WorkItemDependency records one frozen upstream dependency for a logical work
// item.
type WorkItemDependency struct {
	WorkItemID string `json:"work_item_id,omitempty"`
	TaskID     string `json:"task_id,omitempty"`
	Digest     string `json:"digest,omitempty"`
}

// WorkItemBinding is the immutable ownership identity frozen onto a task
// occurrence. Nil means the task does not opt into logical work-item
// ownership, preserving legacy behavior, replay, and policy hashes.
type WorkItemBinding struct {
	WorkItemID         string                `json:"work_item_id"`
	OwnershipMode      WorkItemOwnershipMode `json:"ownership_mode"`
	ContractID         string                `json:"contract_id,omitempty"`
	ContractHash       string                `json:"contract_hash,omitempty"`
	ContractRevision   int                   `json:"contract_revision,omitempty"`
	Deliverable        string                `json:"deliverable,omitempty"`
	Dependencies       []WorkItemDependency  `json:"dependencies,omitempty"`
	BaselineDigest     string                `json:"baseline_digest,omitempty"`
	InputDigest        string                `json:"input_digest,omitempty"`
	VerificationDigest string                `json:"verification_digest,omitempty"`
	Revision           int                   `json:"revision,omitempty"`
	RevisionOf         string                `json:"revision_of,omitempty"`
	Digest             string                `json:"digest,omitempty"`
}

// WorkItemLease is the runtime-issued fenced ownership token granted to one
// task occurrence attempt.
type WorkItemLease struct {
	RunID              string                `json:"run_id"`
	BranchID           string                `json:"branch_id,omitempty"`
	WorkItemID         string                `json:"work_item_id"`
	OwnershipMode      WorkItemOwnershipMode `json:"ownership_mode"`
	OwnerAgent         string                `json:"owner_agent"`
	TaskID             string                `json:"task_id"`
	Attempt            int                   `json:"attempt"`
	OccurrenceRevision int                   `json:"occurrence_revision"`
	DispatchID         string                `json:"dispatch_id"`
	FenceToken         uint64                `json:"fence_token"`
	Revision           int                   `json:"revision,omitempty"`
	BindingDigest      string                `json:"binding_digest"`
}

// WorkItemClaimRequest identifies the binding and runtime occurrence asking
// to acquire or take over a work item lease.
type WorkItemClaimRequest struct {
	RunID              string
	BranchID           string
	Binding            *WorkItemBinding
	OwnerAgent         string
	TaskID             string
	Attempt            int
	OccurrenceRevision int
	DispatchID         string
}

type workItemLeaseContextKey struct{}

func withWorkItemLease(ctx context.Context, lease WorkItemLease) context.Context {
	return context.WithValue(ctx, workItemLeaseContextKey{}, lease)
}

func (b *WorkItemBinding) clone() *WorkItemBinding {
	if b == nil {
		return nil
	}
	cp := *b
	cp.Dependencies = slices.Clone(b.Dependencies)
	return &cp
}

func (m WorkItemOwnershipMode) isExclusive() bool {
	return m == WorkItemOwnershipWriter || m == WorkItemOwnershipRevision
}

func (m WorkItemOwnershipMode) isValid() bool {
	switch m {
	case WorkItemOwnershipWriter, WorkItemOwnershipReadOnly, WorkItemOwnershipJudge, WorkItemOwnershipRevision:
		return true
	default:
		return false
	}
}

func compareWorkItemDependency(a, b WorkItemDependency) int {
	if c := strings.Compare(a.WorkItemID, b.WorkItemID); c != 0 {
		return c
	}
	if c := strings.Compare(a.TaskID, b.TaskID); c != 0 {
		return c
	}
	return strings.Compare(a.Digest, b.Digest)
}

func normalizeWorkItemDependencies(deps []WorkItemDependency) []WorkItemDependency {
	if len(deps) == 0 {
		return nil
	}
	out := make([]WorkItemDependency, 0, len(deps))
	for _, d := range deps {
		out = append(out, WorkItemDependency{
			WorkItemID: strings.TrimSpace(d.WorkItemID),
			TaskID:     strings.TrimSpace(d.TaskID),
			Digest:     strings.TrimSpace(d.Digest),
		})
	}
	slices.SortFunc(out, compareWorkItemDependency)
	return slices.Compact(out)
}

// workItemVerificationDigest returns a deterministic SHA-256 over canonical
// verification fields, or the empty string when no verification is declared.
func workItemVerificationDigest(verify, verifyMode string, spec *VerificationSpec) string {
	v := strings.TrimSpace(verify)
	vm := strings.TrimSpace(verifyMode)
	if v == "" && vm == "" && spec == nil {
		return ""
	}
	hasher := newSHA256Hasher()
	writeDigestRecord(hasher, "verify", v)
	writeDigestRecord(hasher, "verify_mode", vm)
	if spec != nil {
		if raw, err := json.Marshal(spec); err == nil {
			writeDigestRecord(hasher, "verify_spec", string(raw))
		}
	}
	return encodeHash(hasher)
}

// workItemBindingDigest returns the deterministic SHA-256 digest covering
// every frozen field of b (excluding Digest itself).
func workItemBindingDigest(b *WorkItemBinding) string {
	if b == nil {
		return ""
	}
	hasher := newSHA256Hasher()
	writeDigestRecord(hasher, "work_item_id", b.WorkItemID)
	writeDigestRecord(hasher, "ownership_mode", string(b.OwnershipMode))
	writeDigestRecord(hasher, "contract_id", b.ContractID)
	writeDigestRecord(hasher, "contract_hash", b.ContractHash)
	writeDigestRecord(hasher, "contract_revision", strconv.Itoa(b.ContractRevision))
	writeDigestRecord(hasher, "deliverable", b.Deliverable)
	for _, d := range b.Dependencies {
		writeDigestRecord(hasher, "dependency", d.WorkItemID, d.TaskID, d.Digest)
	}
	writeDigestRecord(hasher, "baseline_digest", b.BaselineDigest)
	writeDigestRecord(hasher, "input_digest", b.InputDigest)
	writeDigestRecord(hasher, "verification_digest", b.VerificationDigest)
	writeDigestRecord(hasher, "revision", strconv.Itoa(b.Revision))
	writeDigestRecord(hasher, "revision_of", b.RevisionOf)
	return encodeHash(hasher)
}

func validateWorkItemBinding(b *WorkItemBinding) error {
	if b == nil {
		return nil
	}
	if strings.TrimSpace(b.WorkItemID) == "" {
		return fmt.Errorf("%w: work_item_id must not be empty", ErrWorkItemInvalidBinding)
	}
	if !b.OwnershipMode.isValid() {
		return fmt.Errorf("%w: unsupported ownership_mode %q", ErrWorkItemInvalidBinding, b.OwnershipMode)
	}
	if b.OwnershipMode == WorkItemOwnershipRevision && b.Revision < 1 {
		return fmt.Errorf("%w: revision mode requires revision >= 1", ErrWorkItemInvalidBinding)
	}
	if b.OwnershipMode != WorkItemOwnershipRevision && b.Revision < 0 {
		return fmt.Errorf("%w: revision must not be negative", ErrWorkItemInvalidBinding)
	}
	canonical := normalizeWorkItemDependencies(b.Dependencies)
	if !slices.Equal(canonical, b.Dependencies) {
		return fmt.Errorf("%w: dependencies must be trimmed, sorted, and unique", ErrWorkItemInvalidBinding)
	}
	if b.Digest == "" || b.Digest != workItemBindingDigest(b) {
		return fmt.Errorf("%w: digest mismatch", ErrWorkItemInvalidBinding)
	}
	return nil
}

// admittedWorkItemBinding normalizes, populates runtime-derived defaults,
// digests, and validates a task's WorkItemBinding at admission time.
func (c *Coordinator) admittedWorkItemBinding(task TaskDef) (*WorkItemBinding, error) {
	if task.WorkItem == nil {
		return nil, nil
	}
	b := task.WorkItem.clone()
	b.WorkItemID = strings.TrimSpace(b.WorkItemID)
	b.OwnershipMode = WorkItemOwnershipMode(strings.ToLower(strings.TrimSpace(string(b.OwnershipMode))))
	if b.OwnershipMode == "" {
		switch {
		case task.DecisionProfile != "" && task.DecisionProfile != DecisionProfileOff:
			b.OwnershipMode = WorkItemOwnershipJudge
		case task.SideEffect == "" || readOnlyProjectSideEffect(task.SideEffect):
			b.OwnershipMode = WorkItemOwnershipReadOnly
		default:
			b.OwnershipMode = WorkItemOwnershipWriter
		}
	}
	b.ContractID = strings.TrimSpace(b.ContractID)
	if b.ContractID == "" {
		b.ContractID = strings.TrimSpace(task.ContractID)
	}
	b.ContractHash = strings.TrimSpace(b.ContractHash)
	if b.ContractHash == "" {
		b.ContractHash = strings.TrimSpace(task.ContractHash)
	}
	if b.ContractRevision == 0 {
		b.ContractRevision = task.ContractRevision
	}
	b.Deliverable = strings.TrimSpace(b.Deliverable)
	b.BaselineDigest = strings.TrimSpace(b.BaselineDigest)
	b.InputDigest = strings.TrimSpace(b.InputDigest)
	if b.InputDigest == "" {
		switch {
		case strings.TrimSpace(task.RunInputSnapshotHash) != "":
			b.InputDigest = strings.TrimSpace(task.RunInputSnapshotHash)
		case strings.TrimSpace(task.MediaInputDigest) != "":
			b.InputDigest = strings.TrimSpace(task.MediaInputDigest)
		case task.WorksetBinding != nil && strings.TrimSpace(task.WorksetBinding.SourceSHA256) != "":
			b.InputDigest = strings.TrimSpace(task.WorksetBinding.SourceSHA256)
		}
	}
	b.VerificationDigest = strings.TrimSpace(b.VerificationDigest)
	if b.VerificationDigest == "" {
		b.VerificationDigest = workItemVerificationDigest(task.Verify, task.VerifyMode, task.VerifySpec)
	}
	b.RevisionOf = strings.TrimSpace(b.RevisionOf)
	b.Dependencies = normalizeWorkItemDependencies(b.Dependencies)
	b.Digest = workItemBindingDigest(b)
	if err := validateWorkItemBinding(b); err != nil {
		return nil, err
	}
	return b, nil
}

func (c *Coordinator) workItemOwnershipRegistry() *workItemOwnershipRegistry {
	if c == nil {
		return nil
	}
	c.workItemOwnershipMu.Lock()
	defer c.workItemOwnershipMu.Unlock()
	if c.workItemOwnership == nil {
		c.workItemOwnership = newWorkItemOwnershipRegistry()
	}
	return c.workItemOwnership
}

type workItemSlot struct {
	nextFence    uint64
	active       *WorkItemLease
	nonExclusive map[string]WorkItemLease
	completed    map[string]WorkItemLease
	lastRevision int
	latestResult *TaskResult
	latestFence  uint64
}

type workItemOwnershipRegistry struct {
	mu    sync.Mutex
	slots map[string]*workItemSlot
}

func newWorkItemOwnershipRegistry() *workItemOwnershipRegistry {
	return &workItemOwnershipRegistry{
		slots: make(map[string]*workItemSlot),
	}
}

func (r *workItemOwnershipRegistry) slotLocked(workItemID string) *workItemSlot {
	slot := r.slots[workItemID]
	if slot == nil {
		slot = &workItemSlot{
			nonExclusive: make(map[string]WorkItemLease),
			completed:    make(map[string]WorkItemLease),
		}
		r.slots[workItemID] = slot
	}
	return slot
}

func (r *workItemOwnershipRegistry) Claim(req WorkItemClaimRequest) (WorkItemLease, error) {
	if r == nil || req.Binding == nil {
		return WorkItemLease{}, fmt.Errorf("%w: binding is required", ErrWorkItemInvalidBinding)
	}
	if err := validateWorkItemBinding(req.Binding); err != nil {
		return WorkItemLease{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slotLocked(req.Binding.WorkItemID)
	dispatchID := strings.TrimSpace(req.DispatchID)
	if dispatchID == "" {
		dispatchID = newTaskDispatchID()
	}
	attempt := req.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	occRev := req.OccurrenceRevision
	if occRev <= 0 {
		occRev = 1
	}
	taskID := strings.TrimSpace(req.TaskID)
	switch req.Binding.OwnershipMode {
	case WorkItemOwnershipReadOnly, WorkItemOwnershipJudge:
		slot.nextFence++
		lease := WorkItemLease{
			RunID:              strings.TrimSpace(req.RunID),
			BranchID:           strings.TrimSpace(req.BranchID),
			WorkItemID:         req.Binding.WorkItemID,
			OwnershipMode:      req.Binding.OwnershipMode,
			OwnerAgent:         strings.ToLower(strings.TrimSpace(req.OwnerAgent)),
			TaskID:             strings.TrimSpace(req.TaskID),
			Attempt:            attempt,
			OccurrenceRevision: occRev,
			DispatchID:         dispatchID,
			FenceToken:         slot.nextFence,
			Revision:           req.Binding.Revision,
			BindingDigest:      req.Binding.Digest,
		}
		slot.nonExclusive[lease.DispatchID] = lease
		return lease, nil
	case WorkItemOwnershipWriter:
		if slot.active != nil {
			return WorkItemLease{}, fmt.Errorf("%w: %s owned by %s (task=%s fence=%d)",
				ErrWorkItemAlreadyOwned, req.Binding.WorkItemID, slot.active.OwnerAgent, slot.active.TaskID, slot.active.FenceToken)
		}
		if prev, done := slot.completed[req.Binding.Digest]; done && !authorizedWorkItemRerun(prev, taskID, occRev) {
			return WorkItemLease{}, fmt.Errorf("%w: %s already completed by %s (task=%s fence=%d)",
				ErrWorkItemDuplicateDispatch, req.Binding.WorkItemID, prev.OwnerAgent, prev.TaskID, prev.FenceToken)
		}
		slot.nextFence++
		lease := WorkItemLease{
			RunID:              strings.TrimSpace(req.RunID),
			BranchID:           strings.TrimSpace(req.BranchID),
			WorkItemID:         req.Binding.WorkItemID,
			OwnershipMode:      req.Binding.OwnershipMode,
			OwnerAgent:         strings.ToLower(strings.TrimSpace(req.OwnerAgent)),
			TaskID:             strings.TrimSpace(req.TaskID),
			Attempt:            attempt,
			OccurrenceRevision: occRev,
			DispatchID:         dispatchID,
			FenceToken:         slot.nextFence,
			Revision:           req.Binding.Revision,
			BindingDigest:      req.Binding.Digest,
		}
		slot.active = &lease
		return lease, nil
	case WorkItemOwnershipRevision:
		if req.Binding.Revision <= slot.lastRevision {
			prev, _ := slot.completed[req.Binding.Digest]
			if !authorizedWorkItemRerun(prev, taskID, occRev) {
				return WorkItemLease{}, fmt.Errorf("%w: %s revision %d <= last accepted revision %d",
					ErrWorkItemDuplicateDispatch, req.Binding.WorkItemID, req.Binding.Revision, slot.lastRevision)
			}
		}
		if slot.active != nil {
			return WorkItemLease{}, fmt.Errorf("%w: %s owned by %s (task=%s fence=%d)",
				ErrWorkItemAlreadyOwned, req.Binding.WorkItemID, slot.active.OwnerAgent, slot.active.TaskID, slot.active.FenceToken)
		}
		slot.nextFence++
		lease := WorkItemLease{
			RunID:              strings.TrimSpace(req.RunID),
			BranchID:           strings.TrimSpace(req.BranchID),
			WorkItemID:         req.Binding.WorkItemID,
			OwnershipMode:      req.Binding.OwnershipMode,
			OwnerAgent:         strings.ToLower(strings.TrimSpace(req.OwnerAgent)),
			TaskID:             strings.TrimSpace(req.TaskID),
			Attempt:            attempt,
			OccurrenceRevision: occRev,
			DispatchID:         dispatchID,
			FenceToken:         slot.nextFence,
			Revision:           req.Binding.Revision,
			BindingDigest:      req.Binding.Digest,
		}
		slot.active = &lease
		return lease, nil
	default:
		return WorkItemLease{}, fmt.Errorf("%w: unsupported ownership_mode %q", ErrWorkItemInvalidBinding, req.Binding.OwnershipMode)
	}
}

// authorizedWorkItemRerun reports whether req re-claims a binding whose last
// accepted attempt completed under the same task at an earlier occurrence
// revision. The coordinator only advances a task's occurrence revision by
// resetting that occurrence for an authorized retry
// (commitTaskResetForRetry), so this is the DAG repair loop re-running its own
// completed occurrence — for example when a verifier rejects the writer and
// on_failure routes back to it. A completed binding claimed by any other task
// is still a duplicate delegation.
func authorizedWorkItemRerun(prev WorkItemLease, taskID string, occurrenceRevision int) bool {
	return taskID != "" && prev.TaskID == taskID && occurrenceRevision > prev.OccurrenceRevision
}

// Reassign atomically revokes any active exclusive lease for the work item,
// increments the monotonic fence token, and installs a fresh lease for req.
func (r *workItemOwnershipRegistry) Reassign(req WorkItemClaimRequest) (WorkItemLease, error) {
	if r == nil || req.Binding == nil {
		return WorkItemLease{}, fmt.Errorf("%w: binding is required", ErrWorkItemInvalidBinding)
	}
	if err := validateWorkItemBinding(req.Binding); err != nil {
		return WorkItemLease{}, err
	}
	if !req.Binding.OwnershipMode.isExclusive() {
		return WorkItemLease{}, fmt.Errorf("%w: reassign requires an exclusive ownership mode, got %q", ErrWorkItemInvalidBinding, req.Binding.OwnershipMode)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slotLocked(req.Binding.WorkItemID)
	dispatchID := strings.TrimSpace(req.DispatchID)
	if dispatchID == "" {
		dispatchID = newTaskDispatchID()
	}
	attempt := req.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	occRev := req.OccurrenceRevision
	if occRev <= 0 {
		occRev = 1
	}
	slot.nextFence++
	lease := WorkItemLease{
		RunID:              strings.TrimSpace(req.RunID),
		BranchID:           strings.TrimSpace(req.BranchID),
		WorkItemID:         req.Binding.WorkItemID,
		OwnershipMode:      req.Binding.OwnershipMode,
		OwnerAgent:         strings.ToLower(strings.TrimSpace(req.OwnerAgent)),
		TaskID:             strings.TrimSpace(req.TaskID),
		Attempt:            attempt,
		OccurrenceRevision: occRev,
		DispatchID:         dispatchID,
		FenceToken:         slot.nextFence,
		Revision:           req.Binding.Revision,
		BindingDigest:      req.Binding.Digest,
	}
	slot.active = &lease
	return lease, nil
}

func sameWorkItemLease(a, b WorkItemLease) bool {
	return a.RunID == b.RunID &&
		a.BranchID == b.BranchID &&
		a.WorkItemID == b.WorkItemID &&
		strings.EqualFold(a.OwnerAgent, b.OwnerAgent) &&
		a.TaskID == b.TaskID &&
		a.Attempt == b.Attempt &&
		a.OccurrenceRevision == b.OccurrenceRevision &&
		a.DispatchID == b.DispatchID &&
		a.FenceToken == b.FenceToken &&
		a.BindingDigest == b.BindingDigest
}

func (r *workItemOwnershipRegistry) validateLeaseLocked(slot *workItemSlot, lease WorkItemLease) error {
	if slot == nil || lease.WorkItemID == "" || lease.FenceToken == 0 {
		return ErrWorkItemLeaseStale
	}
	if lease.OwnershipMode.isExclusive() {
		if slot.active == nil || !sameWorkItemLease(*slot.active, lease) {
			return fmt.Errorf("%w: %s fence=%d dispatch=%s", ErrWorkItemLeaseStale, lease.WorkItemID, lease.FenceToken, lease.DispatchID)
		}
		return nil
	}
	current, ok := slot.nonExclusive[lease.DispatchID]
	if !ok || !sameWorkItemLease(current, lease) {
		return fmt.Errorf("%w: %s fence=%d dispatch=%s", ErrWorkItemLeaseStale, lease.WorkItemID, lease.FenceToken, lease.DispatchID)
	}
	return nil
}

func (r *workItemOwnershipRegistry) ValidateLease(lease WorkItemLease) error {
	if r == nil {
		return ErrWorkItemLeaseStale
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.validateLeaseLocked(r.slots[lease.WorkItemID], lease)
}

// ValidateTaskOccurrence verifies that identity still belongs to the owner of
// the active exclusive lease for workItemID when one exists, or has not been
// superseded by a newer fence token.
//
// The lease records the occurrence revision observed at dispatch, but that
// revision legitimately advances while the same dispatch keeps running: every
// lifecycle transition (including an in-place retry) bumps OccurrenceRevision,
// and the runtime attempt counter restarts at 1 on a DAG re-dispatch even
// though the durable retry counter carries the re-dispatch number. Comparing
// the lease snapshot for equality would therefore reject the legitimate owner
// after any retry. The fence only rejects a different task or agent and an
// identity from an earlier, already revoked occurrence revision; stale
// submissions of the same task are fenced by the occurrence controller.
func (r *workItemOwnershipRegistry) ValidateTaskOccurrence(workItemID string, identity submitResultRuntimeIdentity) error {
	if r == nil || strings.TrimSpace(workItemID) == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[workItemID]
	if slot == nil {
		return nil
	}
	if slot.active != nil {
		active := *slot.active
		if active.TaskID != identity.TaskID ||
			identity.OccurrenceRevision < active.OccurrenceRevision ||
			!strings.EqualFold(active.OwnerAgent, identity.Agent) {
			return fmt.Errorf("%w: %s active owner is task=%s attempt=%d revision=%d fence=%d",
				ErrWorkItemLeaseStale, workItemID, active.TaskID, active.Attempt, active.OccurrenceRevision, active.FenceToken)
		}
		return nil
	}
	if slot.latestFence > 0 {
		for _, prev := range slot.completed {
			if prev.FenceToken == slot.latestFence &&
				(prev.TaskID != identity.TaskID ||
					identity.OccurrenceRevision < prev.OccurrenceRevision) {
				return fmt.Errorf("%w: %s superseded by fence=%d", ErrWorkItemLeaseStale, workItemID, slot.latestFence)
			}
		}
	}
	return nil
}

func (r *workItemOwnershipRegistry) Submit(lease WorkItemLease, result *TaskResult, completed bool) error {
	if r == nil {
		return ErrWorkItemLeaseStale
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[lease.WorkItemID]
	if err := r.validateLeaseLocked(slot, lease); err != nil {
		return err
	}
	if lease.OwnershipMode.isExclusive() {
		if result != nil {
			slot.latestResult = cloneTaskResult(result)
			slot.latestFence = lease.FenceToken
		} else if completed && lease.FenceToken > slot.latestFence {
			slot.latestFence = lease.FenceToken
		}
		if completed {
			slot.completed[lease.BindingDigest] = lease
			if lease.OwnershipMode == WorkItemOwnershipRevision && lease.Revision > slot.lastRevision {
				slot.lastRevision = lease.Revision
			}
		}
	}
	return nil
}

func (r *workItemOwnershipRegistry) Release(lease WorkItemLease) error {
	if r == nil {
		return ErrWorkItemLeaseStale
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[lease.WorkItemID]
	if err := r.validateLeaseLocked(slot, lease); err != nil {
		return err
	}
	if lease.OwnershipMode.isExclusive() {
		slot.active = nil
	} else {
		delete(slot.nonExclusive, lease.DispatchID)
	}
	return nil
}

func (r *workItemOwnershipRegistry) IsWriterOwnedOrCompleted(b *WorkItemBinding) bool {
	if r == nil || b == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[b.WorkItemID]
	if slot == nil {
		return false
	}
	if slot.active != nil {
		return true
	}
	if b.Digest != "" {
		_, done := slot.completed[b.Digest]
		return done
	}
	return false
}

func (r *workItemOwnershipRegistry) ActiveOwner(workItemID string) (WorkItemLease, bool) {
	if r == nil {
		return WorkItemLease{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[workItemID]
	if slot == nil || slot.active == nil {
		return WorkItemLease{}, false
	}
	return *slot.active, true
}

func (r *workItemOwnershipRegistry) LatestResult(workItemID string) (*TaskResult, uint64, bool) {
	if r == nil {
		return nil, 0, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.slots[workItemID]
	if slot == nil || slot.latestResult == nil {
		return nil, 0, false
	}
	return cloneTaskResult(slot.latestResult), slot.latestFence, true
}
