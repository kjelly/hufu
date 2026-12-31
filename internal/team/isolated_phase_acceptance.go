package team

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// phaseAcceptance is an in-process handoff to publication. Never deserialize
// a model result as authority to publish, or use this as run acceptance.
type phaseAcceptance struct {
	CandidateDigest           string
	ContractDigest            string
	Revision                  int
	RunID, BranchID, Baseline string
	Phase                     Phase
	Contributions             []contributionEvidence
	Reviews                   map[string]string
	Checks                    *AcceptanceResult
	seal                      string
}

func (r *phaseAcceptance) digest() (string, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return sha256HexBytes(raw), nil
}

// verifyPhaseCandidate owns a disposable copy. Publication must reconstruct
// the candidate from the staged writers and validate the receipt against it.
func (c *Coordinator) verifyPhaseCandidate(ctx context.Context, s *isolatedPhaseSnapshot) (*phaseAcceptance, error) {
	if err := c.checkPhaseContract(s); err != nil {
		return nil, err
	}
	lock, err := c.phaseReadLock(s.subject, s.control)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Close() }()
	provider := NewIsolatedCopyExecutionWorld()
	w, err := provider.Prepare(ctx, ExecutionWorldSpec{Root: s.subject, ControlWorkspace: s.control, RunID: s.runID, TaskID: "phase-verifier", Attempt: 1, OccurrenceAttempt: 1})
	if err != nil {
		return nil, err
	}
	a := &isolatedAttempt{world: provider, prepared: w}
	liveAttemptWorlds.Store(a.worldDir(), struct{}{})
	defer c.removeAttemptWorld(a)
	if w.isolated.baseline.digest() != s.baseline {
		return nil, errContributionEvidence
	}
	digest, err := c.mergePhaseCandidate(ctx, s, w)
	if err != nil {
		return nil, err
	}
	r, err := c.phaseAcceptanceInputs(ctx, s, digest)
	if err != nil {
		return nil, err
	}
	staged := make(map[string]bool, len(r.Contributions))
	for _, writer := range r.Contributions {
		staged[writer.TaskID] = true
	}
	spec := cloneAcceptanceSpec(*s.acceptance)
	r.Checks, err = c.runAcceptanceChecksAt(ctx, &spec, s.revision, w.Root, staged)
	if err != nil {
		// Failed criteria can authorize a repair only on the original candidate.
		if checkErr := c.checkPhaseInputs(ctx, s, w, r); checkErr != nil {
			return nil, checkErr
		}
		return nil, &phaseRejection{error: withFailureClassOverride(err, FailureVerify), checks: r.Checks}
	}
	if !r.Checks.IsPassed() {
		return nil, errContributionEvidence
	}
	r.seal, err = r.digest()
	if err != nil {
		return nil, err
	}
	if err := c.validatePhaseAcceptance(ctx, s, w, r); err != nil {
		return nil, err
	}
	return r, nil
}

func (c *Coordinator) checkPhaseContract(s *isolatedPhaseSnapshot) error {
	spec, revision := c.teamAcceptanceContract()
	if s == nil || s.runID != coordinatorRuntimeRunID(c) || s.branchID != c.activeBranchID() ||
		s.revision != revision || s.acceptance == nil || spec == nil || AcceptanceFingerprint(s.acceptance, "") != AcceptanceFingerprint(spec, "") {
		return errContributionEvidence
	}
	// Workflow bookkeeping alone cannot prove cross-file compatibility.
	for _, cmd := range spec.Commands {
		if strings.TrimSpace(cmd) != "" {
			return nil
		}
	}
	for _, v := range spec.Verifications {
		v = NormalizeVerificationSpec(v, "", "")
		if v.Type == VerifyCommandExit && v.Mode == "success" {
			return nil
		}
	}
	for _, criterion := range spec.Criteria {
		v := NormalizeVerificationSpec(criterion.Verify, "", "")
		if criterion.Required && v.Type == VerifyCommandExit && v.Mode == "success" {
			return nil
		}
	}
	return fmt.Errorf("isolated phase requires a mandatory combined command verifier")
}

func (c *Coordinator) phaseAcceptanceInputs(ctx context.Context, s *isolatedPhaseSnapshot, digest string) (*phaseAcceptance, error) {
	r := &phaseAcceptance{
		CandidateDigest: digest, ContractDigest: AcceptanceFingerprint(s.acceptance, ""), Revision: s.revision,
		RunID: s.runID, BranchID: s.branchID, Baseline: s.baseline, Phase: s.phase, Reviews: map[string]string{},
	}
	for _, id := range slices.Sorted(maps.Keys(s.members)) {
		frozen := s.members[id].item
		item := c.todoItemByID(id)
		if frozen.SideEffect == SideEffectNone && !s.dependsOnWriter(frozen) {
			continue
		}
		if item == nil || item.ExecutionReceipt == nil {
			return nil, errPhaseIncomplete
		}
		if item.ContractID != frozen.ContractID || item.ContractHash != frozen.ContractHash || item.ContractRevision != frozen.ContractRevision ||
			item.Retries != frozen.Retries || item.Agent != frozen.Agent || item.Phase != s.phase ||
			item.SideEffect != frozen.SideEffect || !slices.Equal(item.DependsOn, frozen.DependsOn) {
			return nil, errContributionEvidence
		}
		if frozen.SideEffect == SideEffectWorkspaceWrite {
			if item.Status != TaskVerifying || item.WorkItem == nil || frozen.WorkItem == nil || item.WorkItem.Digest != frozen.WorkItem.Digest {
				return nil, errContributionEvidence
			}
			stage, err := c.lookupContribution(ctx, item)
			if err != nil {
				return nil, err
			}
			if stage == nil {
				return nil, errPhaseIncomplete
			}
			r.Contributions = append(r.Contributions, stage.contributionEvidence)
			continue
		}
		review, err := c.reviewDigest(ctx, s, item, digest)
		if err != nil {
			return nil, err
		}
		r.Reviews[id] = review
	}
	if len(r.Contributions) == 0 {
		return nil, errPhaseIncomplete
	}
	return r, nil
}

// Dependent readers must still have their private read-only dispatch
// open. A previous successful task by the same agent is insufficient.
func (c *Coordinator) reviewDigest(ctx context.Context, s *isolatedPhaseSnapshot, item *TodoItem, digest string) (string, error) {
	receipt := item.ExecutionReceipt
	worldID := receipt.ExecutionWorldID
	if !isSuccessfulWorkerExecution(item) || !requiredWorkerResultAccepted(item.TypedResult, false) ||
		item.TypedResult.TaskID != item.ID || item.TypedResult.Agent != item.Agent || item.TypedResult.Attempt != receipt.Attempt ||
		!receipt.Succeeded() || receipt.RunID != s.runID || receipt.TaskID != item.ID || receipt.ProducerID != item.Agent ||
		receipt.OccurrenceAttempt != item.Retries+1 || !sameCanonicalEvidence(item.TypedResult, receipt.SubmittedResult) ||
		worldID == "." || !filepath.IsLocal(worldID) || filepath.Base(worldID) != worldID {
		return "", errContributionEvidence
	}
	if receipt.ResultValidation == ResultValidationInvalid || !sameCanonicalEvidence(item.VerifyResult, receipt.VerifyResult) ||
		!isVerifySuccess(item.VerifyResult) || receipt.RunInputSnapshotHash != item.RunInputSnapshotHash {
		return "", errContributionEvidence
	}
	verified, err := c.contributionManifest(item)
	if err != nil || verified == "" {
		return "", errContributionEvidence
	}
	dir := filepath.Join(attemptWorldsDir(s.control), worldID)
	w, owner, err := NewIsolatedCopyExecutionWorld().Load(dir, s.baseline)
	if err != nil || !isLiveAttemptWorld(dir) || owner.Attempt != receipt.Attempt || s.checkWorld(item.ID, s.runID, w) != nil {
		return "", errContributionEvidence
	}
	manifest, err := scanAttemptRoot(ctx, w.Root)
	if err != nil || manifest.digest() != digest {
		return "", errContributionEvidence
	}
	delta, err := NewIsolatedCopyExecutionWorld().Delta(ctx, w)
	if err != nil {
		return "", err
	}
	observed, err := normalizedDeltaDigest(delta)
	if err != nil || observed != verified {
		return "", errContributionEvidence
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return "", err
	}
	return sha256HexBytes(raw), nil
}

func (c *Coordinator) validatePhaseAcceptance(ctx context.Context, s *isolatedPhaseSnapshot, w *PreparedExecutionWorld, r *phaseAcceptance) error {
	if r == nil || r.Checks == nil || !r.Checks.IsPassed() {
		return errContributionEvidence
	}
	actual, err := r.digest()
	if err != nil || actual != r.seal {
		return errContributionEvidence
	}
	return c.checkPhaseInputs(ctx, s, w, r)
}

func (c *Coordinator) checkPhaseInputs(ctx context.Context, s *isolatedPhaseSnapshot, w *PreparedExecutionWorld, r *phaseAcceptance) error {
	if err := c.checkPhaseContract(s); err != nil {
		return err
	}
	if w == nil || w.isolated == nil || w.isolated.sourceRoot != s.subject || w.isolated.baseline.digest() != s.baseline {
		return errContributionEvidence
	}
	baseline, err := isolatedPhaseBaseline(ctx, s.subject)
	if err != nil || baseline != s.baseline {
		return errContributionEvidence
	}
	manifest, err := scanAttemptRoot(ctx, w.Root)
	if err != nil {
		return err
	}
	current, err := c.phaseAcceptanceInputs(ctx, s, manifest.digest())
	if err != nil {
		return err
	}
	current.Checks = r.Checks
	if !sameCanonicalEvidence(current, r) {
		return errContributionEvidence
	}
	return ctx.Err()
}
