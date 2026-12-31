package team

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/kjelly/hufu/internal/workspace/versionstore"
)

const phasePublishTask = "phase-publisher"

// publishPhaseCandidate consumes only a live verifier handoff. Reconstruct
// independently of the disposable verifier copy before committing intent.
func (c *Coordinator) publishPhaseCandidate(ctx context.Context, s *isolatedPhaseSnapshot, r *phaseAcceptance) error {
	if err := c.checkPhaseContract(s); err != nil {
		return err
	}
	if c.eventStore == nil || effectiveBranchID(c.eventStore.BranchID()) != s.branchID || s.subject != c.projectDir || s.control != c.session.Workspace || r == nil {
		return errContributionEvidence
	}
	// Required mode owns the project lock across the entire invocation.
	// Exclude a concurrent admission in this coordinator through terminalization.
	if !c.workspaceRecoveryMu.TryLock() {
		return versionstore.ErrVersionOperationInProgress
	}
	defer c.workspaceRecoveryMu.Unlock()
	lock, err := c.phaseReadLock(s.subject, s.control)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	provider := NewIsolatedCopyExecutionWorld()
	w, err := provider.Prepare(ctx, ExecutionWorldSpec{Root: s.subject, ControlWorkspace: s.control, RunID: s.runID, TaskID: phasePublishTask, Attempt: 1, OccurrenceAttempt: 1})
	if err != nil {
		return err
	}
	dir := w.isolated.worldDir
	liveAttemptWorlds.Store(dir, struct{}{})
	defer liveAttemptWorlds.Delete(dir)
	retain := false
	defer func() {
		if !retain {
			_ = provider.Release(context.WithoutCancel(ctx), w)
		}
	}()
	if _, err = c.mergePhaseCandidate(ctx, s, w); err != nil {
		return err
	}
	delta, err := provider.Delta(ctx, w)
	if err != nil {
		return err
	}
	if delta.FinalDigest != r.CandidateDigest || delta.BaselineDigest != s.baseline {
		return errContributionEvidence
	}
	if err = writeAttemptWorldDelta(dir, delta); err != nil {
		return err
	}
	i, err := c.beginPhasePublish(ctx, s, r, w, delta, &retain)
	if err != nil {
		return err
	}
	return c.finishPhasePublish(context.WithoutCancel(ctx), &phasePublication{phasePublishIntent: i, completed: map[string]bool{}})
}

func (c *Coordinator) beginPhasePublish(ctx context.Context, s *isolatedPhaseSnapshot, r *phaseAcceptance, w *PreparedExecutionWorld, d *AttemptWorkspaceDelta, retain *bool) (*phasePublishIntent, error) {
	c.taskProjectionMu.Lock()
	defer c.taskProjectionMu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(s.members)) {
		ctl := c.occurrenceController(id)
		ctl.projectionMu.Lock()
		defer ctl.projectionMu.Unlock()
	}
	if err := c.validatePhaseAcceptance(ctx, s, w, r); err != nil {
		return nil, err
	}
	v := c.session.WorkspaceVersion
	manifest, err := normalizedDeltaDigest(d)
	if err != nil {
		return nil, err
	}
	i := &phasePublishIntent{Version: 1, Subject: versionstore.SubjectKey(s.subject), Workspace: v.WorkspaceID,
		World: w.ID, Delta: d.Digest, Manifest: manifest, Run: s.runID, Branch: s.branchID, Phase: s.phase, Baseline: s.baseline,
		Candidate: r.CandidateDigest, Acceptance: r.seal, Contract: r.ContractDigest, Revision: r.Revision, Changes: len(d.Changes),
		Writers: slices.Clone(r.Contributions), Reviews: maps.Clone(r.Reviews), Occurrences: map[string]int{}}
	for _, writer := range i.Writers {
		item := c.todoItemByID(writer.TaskID)
		if err := c.validateSuccessfulTaskTransition(ctx, item.ID); err != nil {
			return nil, err
		}
		i.Occurrences[item.ID] = item.OccurrenceRevision
	}
	for id := range i.Reviews {
		i.Occurrences[id] = c.todoItemByID(id).OccurrenceRevision
	}
	if !i.valid() {
		return nil, errContributionEvidence
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Establish exclusion before the event. An uncertain append leaves the
	// barrier and the candidate intact. Only the canonical event permits apply.
	if err := (phaseBarrier{Intent: i.id()}).persist(v); err != nil {
		return nil, err
	}
	*retain = true
	if err := c.recordPhasePublish(ctx, i, EventPhasePublishIntent, 0); err != nil {
		return nil, err
	}
	return i, workspaceStage("phase:intent")
}

func (c *Coordinator) checkPublishMembers(ctx context.Context, p *phasePublication) error {
	spec, revision := c.teamAcceptanceContract()
	if spec == nil || revision != p.Revision || AcceptanceFingerprint(spec, "") != p.Contract || c.activeBranchID() != p.Branch {
		return errContributionEvidence
	}
	for _, w := range p.Writers {
		item := c.todoItemByID(w.TaskID)
		status, rev := TaskVerifying, p.Occurrences[w.TaskID]
		if p.completed[w.TaskID] {
			status, rev = TaskDone, rev+1
		}
		if !c.phaseWriter(item) || item.Status != status || item.OccurrenceRevision != rev || item.Phase != p.Phase {
			return errContributionEvidence
		}
		stage, err := c.lookupContribution(ctx, item)
		if err != nil || stage == nil || stage.contributionEvidence != w {
			return errors.Join(errContributionEvidence, err)
		}
	}
	for id, digest := range p.Reviews {
		item := c.todoItemByID(id)
		if item == nil || item.Status != TaskDone || item.Phase != p.Phase || item.OccurrenceRevision != p.Occurrences[id] || item.ExecutionReceipt == nil {
			return errContributionEvidence
		}
		body, err := json.Marshal(item.ExecutionReceipt)
		if err != nil || sha256HexBytes(body) != digest || !sameCanonicalEvidence(item.TypedResult, item.ExecutionReceipt.SubmittedResult) {
			return errContributionEvidence
		}
		if _, err = c.contributionManifest(item); err != nil {
			return err
		}
	}
	return nil
}

func (c *Coordinator) finishPhasePublish(ctx context.Context, p *phasePublication) error {
	if err := c.applyPhasePublish(ctx, p); err != nil {
		if errors.Is(err, errContributionEvidence) {
			for _, w := range p.Writers {
				item := c.todoItemByID(w.TaskID)
				if item != nil && item.Status == TaskVerifying && item.OccurrenceRevision == p.Occurrences[w.TaskID] && item.WorkItem != nil && item.WorkItem.Digest == w.BindingDigest {
					blocked := TaskBlocked
					err = errors.Join(err, c.persistFailureWithOutput(item.Agent, item.Desc, item.ID, "Isolated phase publication cannot be verified. Retained the workspace and publish evidence for inspection.", NeedsHuman, FailureWorkspaceConflict, &blocked, item.Output))
				}
			}
			c.report(c.newEvent("needs_human").withMessage("Isolated phase publication requires reconciliation"))
		}
		return errors.Join(errPhasePending, err)
	}
	for _, w := range p.Writers {
		if p.completed[w.TaskID] {
			continue
		}
		expected := TaskVerifying
		if err := c.commitTaskTransition(ctx, w.TaskID, &expected, p.Occurrences[w.TaskID], TaskDone, "", "", map[string]any{"phase_publish_id": p.id()}); err != nil {
			return err
		}

		c.reconcileTaskStatusProjection()
		if err := workspaceStage("phase:terminal"); err != nil {
			return err
		}
	}
	if err := c.requirePhasePublication(ctx, c.publishWriterItems(p), ""); err != nil {
		return err
	}
	c.report(c.newEvent("todos_updated").withTodos(c.taskTracker.TodoList().Items()))
	if err := c.session.WorkspaceVersion.releasePhaseBarrier(); err != nil {
		return err
	}
	return removeAttemptWorldDir(filepath.Join(attemptWorldsDir(c.session.Workspace), p.World), p.World)
}

func (c *Coordinator) publishWriterItems(p *phasePublication) []*TodoItem {
	var items []*TodoItem
	for _, w := range p.Writers {
		items = append(items, c.todoItemByID(w.TaskID))
	}
	return items
}

// Only this section mutates the subject. A receipt makes it permanently
// read-only on restart, even if a user later changes the published files.
func (c *Coordinator) applyPhasePublish(ctx context.Context, p *phasePublication) error {
	c.taskProjectionMu.Lock()
	defer c.taskProjectionMu.Unlock()
	if err := c.checkPublishMembers(ctx, p); err != nil {
		return err
	}
	lock := attemptWorkspaceIntegrationLock(c.projectDir)
	lock.Lock()
	defer lock.Unlock()
	if !p.published {
		if err := c.applyPhasePaths(ctx, p); err != nil {
			return err
		}
	}
	current, err := managedPhaseManifest(ctx, c.projectDir)
	if err != nil || current.digest() != p.Candidate {
		return errors.Join(errContributionEvidence, err)
	}
	if p.published {
		return nil
	}
	if err := c.recordPhasePublish(ctx, p.phasePublishIntent, EventPhasePublished, 0); err != nil {
		return err
	}
	return workspaceStage("phase:receipt")
}

func (c *Coordinator) applyPhasePaths(ctx context.Context, p *phasePublication) error {
	dir := filepath.Join(attemptWorldsDir(c.session.Workspace), p.World)
	root, err := filepath.EvalSymlinks(dir)
	if err != nil || root != dir {
		return errors.Join(errContributionEvidence, err)
	}
	provider := NewIsolatedCopyExecutionWorld()
	w, owner, err := provider.Load(dir, p.Baseline)
	if err != nil || owner.SourceRoot != c.projectDir || owner.TaskID != phasePublishTask || owner.RunID != p.Run || owner.WorldID != p.World {
		return errors.Join(errContributionEvidence, err)
	}
	d, err := readAttemptWorldDelta(dir, p.Delta)
	if err != nil {
		return errors.Join(errContributionEvidence, err)
	}
	digest, err := normalizedDeltaDigest(d)
	if err != nil || digest != p.Manifest || len(d.Changes) != p.Changes || d.WorldID != w.ID || d.BaselineDigest != p.Baseline || d.FinalDigest != p.Candidate {
		return errContributionEvidence
	}
	final, err := scanAttemptRoot(ctx, w.Root)
	if err != nil || final.digest() != p.Candidate || !sameCanonicalEvidence(d, computeAttemptWorkspaceDelta(w.ID, w.isolated.baseline, final)) {
		return errors.Join(errContributionEvidence, err)
	}
	// A started path must be final. An interruption before its syscall
	// and an external revert cannot safely be distinguished.
	if err := checkPhaseProgress(ctx, c.projectDir, w.isolated.baseline, d, p.started); err != nil {
		return err
	}
	_, err = applyAttemptDeltaLocked(ctx, c.projectDir, w.Root, d, func(position int) error {
		if position != p.started+1 {
			return errContributionEvidence
		}
		if p.started > 0 {
			if err := workspaceStage("phase:between"); err != nil {
				return err
			}
		}
		p.started++
		return c.recordPhasePublish(ctx, p.phasePublishIntent, EventPhasePathStarted, p.started)
	})
	if err != nil {
		if _, conflict := errors.AsType[*AttemptWorkspaceConflictError](err); conflict || errors.Is(err, errAttemptDeltaSourceChanged) {
			return errors.Join(errContributionEvidence, err)
		}
		return err
	}
	if p.started != len(d.Changes) {
		return errContributionEvidence
	}
	return workspaceStage("phase:applied")
}

// Match the entire managed tree against the single permitted prefix, not
// just the paths left to write. This includes unrelated additions and edits.
func checkPhaseProgress(ctx context.Context, subject string, baseline attemptManifest, d *AttemptWorkspaceDelta, started int) error {
	if started > len(d.Changes) {
		return errContributionEvidence
	}
	expected := maps.Clone(baseline)
	for _, deleting := range []bool{false, true} {
		for _, change := range d.Changes {
			if started == 0 {
				break
			}
			if (change.Op == AttemptPathDelete) != deleting {
				continue
			}
			if deleting {
				delete(expected, change.Path)
			} else {
				expected[change.Path] = *change.After
			}
			started--
		}
	}
	current, err := managedPhaseManifest(ctx, subject)
	if err != nil || current.digest() != expected.digest() {
		return fmt.Errorf("phase publish preconditions: %w", errors.Join(errContributionEvidence, err))
	}
	return nil
}
