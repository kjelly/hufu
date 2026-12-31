package team

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/kjelly/hufu/internal/tools"
)

var errPhaseIncomplete = errors.New("isolated phase requires all staged writers")

// preparePhaseDispatch is the internal dispatch boundary for an admitted group.
// The scheduler owns readiness outside the group. A dependent reader gets a
// fresh copy, never a reference to a writer or an in-progress merge. The
// caller closes each attempt with closeIsolatedAttempt. Staging retains the
// original world for replay until the task leaves verification.
func (c *Coordinator) preparePhaseDispatch(ctx context.Context, s *isolatedPhaseSnapshot, id string, attempt int) (context.Context, *isolatedAttempt, error) {
	item := s.members[id].item
	if item == nil || s.runID != coordinatorRuntimeRunID(c) || s.branchID != c.activeBranchID() || attempt < 1 {
		return nil, nil, errContributionEvidence
	}
	if item.SideEffect == SideEffectWorkspaceWrite && (item.WorkItem == nil || item.WorkItem.BaselineDigest != s.baseline) {
		return nil, nil, ErrWorkItemInvalidBinding
	}
	dependent := s.dependsOnWriter(item)
	if dependent && item.SideEffect != SideEffectNone {
		return nil, nil, fmt.Errorf("phase writers require the common baseline")
	}
	lock, err := c.phaseReadLock(s.subject, s.control)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = lock.Close() }()
	provider := NewIsolatedCopyExecutionWorld()
	w, err := provider.Prepare(ctx, ExecutionWorldSpec{Root: s.subject, ControlWorkspace: s.control, RunID: s.runID, TaskID: id, Attempt: attempt, OccurrenceAttempt: item.Retries + 1})
	if err != nil {
		return nil, nil, err
	}
	a, err := c.registerPreparedAttempt(ctx, provider, w, id, attempt, item.Retries+1)
	if err != nil {
		return nil, nil, err
	}
	bound, err := s.bindWorld(ctx, id, w)
	if err == nil && dependent {
		var digest string
		digest, err = c.mergePhaseCandidate(ctx, s, w)
		if err == nil {
			scope := bound.Value(tools.AgentTaskPathScopeKey).(tools.AgentTaskPathScope)
			scope.Digest = digest
			bound = context.WithValue(bound, tools.AgentTaskPathScopeKey, scope)
		}
	}
	if err != nil {
		c.closeIsolatedAttempt(ctx, a, "phase dispatch rejected")
		return nil, nil, err
	}
	return bound, a, nil
}

// Follow frozen edges through intermediate readers. This only selects the
// visible snapshot; it does not decide when a task is runnable.
func (s *isolatedPhaseSnapshot) dependsOnWriter(item *TodoItem) bool {
	pending := slices.Clone(item.DependsOn)
	seen := map[string]bool{}
	for len(pending) > 0 {
		id := pending[0]
		pending = pending[1:]
		prior := s.members[id].item
		if prior == nil || seen[id] {
			continue
		}
		if prior.SideEffect == SideEffectWorkspaceWrite {
			return true
		}
		seen[id] = true
		pending = append(pending, prior.DependsOn...)
	}
	return false
}

// stagePhaseDispatch is called after local verification, while the writer
// still owns its lease. Recompute the delta from the bound world so a change
// since verification cannot be staged using an earlier in-memory delta.
func (c *Coordinator) stagePhaseDispatch(ctx context.Context, s *isolatedPhaseSnapshot, a *isolatedAttempt) (*stagedContribution, error) {
	lease, ok := ctx.Value(workItemLeaseContextKey{}).(WorkItemLease)
	item := s.members[lease.TaskID].item
	if !ok || a == nil || a.state != isolatedAttemptPrepared || a.taskID != lease.TaskID || item == nil || item.SideEffect != SideEffectWorkspaceWrite || item.WorkItem == nil ||
		lease.BindingDigest != item.WorkItem.Digest || lease.RunID != s.runID || lease.BranchID != s.branchID {
		return nil, ErrWorkItemLeaseStale
	}
	if err := s.checkWorld(item.ID, s.runID, a.prepared); err != nil {
		return nil, err
	}
	delta, err := a.world.Delta(ctx, a.prepared)
	if err != nil {
		return nil, err
	}
	// A lost staging acknowledgement may still have committed the event.
	a.state = isolatedAttemptRetained
	return c.stageContribution(ctx, delta)
}

// Resolve the entire barrier before copying any change. Reopening the
// receipt's original world also makes replay independent of completion order.
func (c *Coordinator) mergePhaseCandidate(ctx context.Context, s *isolatedPhaseSnapshot, candidate *PreparedExecutionWorld) (string, error) {
	type source struct {
		id    string
		root  string
		delta *AttemptWorkspaceDelta
	}
	var sources []source
	expected := maps.Clone(candidate.isolated.baseline)
	for _, id := range slices.Sorted(maps.Keys(s.members)) {
		item := s.members[id].item
		if item.SideEffect != SideEffectWorkspaceWrite {
			continue
		}
		root, delta, err := c.phaseContribution(ctx, s, item)
		if err != nil {
			return "", fmt.Errorf("phase writer %q: %w", id, err)
		}
		sources = append(sources, source{id, root, delta})
		for _, change := range delta.Changes {
			if change.After == nil {
				delete(expected, change.Path)
			} else {
				expected[change.Path] = *change.After
			}
		}
	}
	// Every delta has the same baseline. The existing per-path preconditions
	// accept equivalent edits and reject a different state, including deletion.
	for _, src := range sources {
		if _, err := applyAttemptWorkspaceDelta(ctx, candidate.Root, src.root, src.delta); err != nil {
			if _, conflict := errors.AsType[*AttemptWorkspaceConflictError](err); conflict {
				return "", &phaseRejection{error: withFailureClassOverride(err, FailureWorkspaceConflict), writer: src.id}
			}
			return "", err
		}
	}
	manifest, err := scanAttemptRoot(ctx, candidate.Root)
	if err != nil {
		return "", err
	}
	baseline, err := isolatedPhaseBaseline(ctx, s.subject)
	if err != nil {
		return "", err
	}
	digest := manifest.digest()
	if baseline != s.baseline || digest != expected.digest() {
		return "", errContributionEvidence
	}
	return digest, ctx.Err()
}

func (c *Coordinator) phaseContribution(ctx context.Context, s *isolatedPhaseSnapshot, frozen *TodoItem) (string, *AttemptWorkspaceDelta, error) {
	item := c.todoItemByID(frozen.ID)
	if item == nil || item.Status != TaskVerifying {
		return "", nil, errPhaseIncomplete
	}
	if frozen.WorkItem == nil || item.WorkItem == nil || item.WorkItem.Digest != frozen.WorkItem.Digest ||
		item.Agent != frozen.Agent || item.Retries != frozen.Retries || item.Phase != s.phase || item.SideEffect != frozen.SideEffect ||
		!slices.Equal(item.DependsOn, frozen.DependsOn) {
		return "", nil, errContributionEvidence
	}
	stage, err := c.lookupContribution(ctx, item)
	if err != nil {
		return "", nil, err
	}
	if stage == nil {
		return "", nil, errPhaseIncomplete
	}
	worldID := item.ExecutionReceipt.ExecutionWorldID
	if !filepath.IsLocal(worldID) || filepath.Base(worldID) != worldID || worldID == "." {
		return "", nil, errContributionEvidence
	}
	provider := NewIsolatedCopyExecutionWorld()
	w, owner, err := provider.Load(filepath.Join(attemptWorldsDir(s.control), worldID), s.baseline)
	if err != nil {
		return "", nil, err
	}
	if err := s.checkWorld(item.ID, item.ExecutionReceipt.RunID, w); err != nil {
		return "", nil, err
	}
	if owner.Attempt != item.ExecutionReceipt.Attempt {
		return "", nil, errContributionEvidence
	}
	delta, err := provider.Delta(ctx, w)
	if err != nil {
		return "", nil, err
	}
	digest, err := normalizedDeltaDigest(delta)
	if err != nil || digest != stage.ManifestSHA256 || delta.Digest != stage.DeltaDigest {
		return "", nil, errContributionEvidence
	}
	for _, change := range delta.Changes {
		if change.After != nil && change.After.Kind != AttemptEntryFile {
			return "", nil, errContributionEvidence
		}
	}
	return w.Root, delta, nil
}
