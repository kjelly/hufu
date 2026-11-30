package team

import (
	"context"
	"fmt"
	"slices"
)

func isOpenCollectionPhase(phase Phase) bool {
	return phase != PhaseInit && IsValidTransition(phase, PhaseFailed)
}

func (c *Coordinator) reconcileOpenCollectionDispatches(ctx context.Context) error {
	deferred, err := c.completedOpenCollectionDispatchProof(ctx)
	if err == nil && len(deferred) > 0 {
		err = c.releaseCollectionDispatches(ctx, deferred)
	}
	if err != nil {
		return markCoordinatorFatal(ResumeSourceError(c.session.Workspace, err))
	}
	return nil
}

type openCollectionDispatchGrant struct {
	source *TodoItem
	grant  ResultRepairGrant
}

// An open workflow can have pending siblings alongside tasks the scheduler
// deferred without executing. Recover those tasks only from the completed
// collection grants that named them at their original repair boundary.
func (c *Coordinator) completedOpenCollectionDispatchProof(ctx context.Context) ([]string, error) {
	current := c.collectionWorkflowSnapshot()
	if !isOpenCollectionPhase(current.WorkflowState) || !c.hasDurableEventJournal() {
		return nil, nil
	}
	candidates := readyOpenCollectionDispatches(current)
	if len(candidates) == 0 {
		return nil, nil
	}
	branch := c.activeBranchID()
	grants := openCollectionDispatchGrants(current.Tasks, candidates, branch)
	if len(grants) == 0 {
		return nil, nil
	}
	if err := c.EventJournal().VerifyHashChain(ctx); err != nil {
		return nil, err
	}
	events, err := c.readActiveLineageEvents(ctx)
	if err != nil {
		return nil, err
	}
	replayed, err := ReplayTodoList(events)
	if err != nil {
		return nil, err
	}
	canonical := ReduceToSessionData(events)
	if canonical.RecoveryRequired || canonical.WorkflowState != current.WorkflowState || canonical.WorkflowCycleID != current.WorkflowCycleID {
		return nil, fmt.Errorf("open workflow phase differs from canonical replay: %w", errResultCollectionStale)
	}
	canonical.Tasks = replayed
	canonicalCandidates := readyOpenCollectionDispatches(canonical)
	for id, peer := range candidates {
		if !sameDeferredCollectionOccurrence(canonicalCandidates[id], peer) {
			return nil, fmt.Errorf("deferred task %q differs from canonical replay: %w", id, errResultCollectionStale)
		}
	}
	releases, err := c.authenticateOpenCollectionDispatches(ctx, current, events, replayed, candidates, grants)
	if err != nil || len(releases) == 0 {
		return nil, err
	}
	return c.verifyDeferredCollectionDispatches(events, current.Tasks, replayed, releases, false)
}

func readyOpenCollectionDispatches(current *SessionData) map[string]*TodoItem {
	candidates := make(map[string]*TodoItem)
	for _, peer := range current.Tasks {
		if !collectionDispatchDeferred(peer, peer) || peer.Phase != current.WorkflowState {
			continue
		}
		blocked := slices.ContainsFunc(current.Tasks, func(item *TodoItem) bool {
			pending := item != nil && item.Status == TaskPending && collectionReadOnlyPendingTask(item) &&
				(item.OccurrenceRevision == 0 || collectionDispatchRequeued(item))
			return sameCollectionDispatchScope(item, peer) && isUnresolvedTaskStatus(item.Status) &&
				!pending && !collectionDispatchDeferred(item, peer)
		})
		if !blocked {
			candidates[peer.ID] = peer
		}
	}
	return candidates
}

func openCollectionDispatchGrants(items []*TodoItem, candidates map[string]*TodoItem, branch string) []openCollectionDispatchGrant {
	var grants []openCollectionDispatchGrant
	for _, source := range items {
		if !hasCommittedWorkflowCollectionRepair(source, branch) {
			continue
		}
		cp := currentResultCollection(source)
		for _, grant := range collectionRepairGrants(source.ExecutionReceipt) {
			if !isWorkflowCollectionRepairGrant(grant, cp) || grant.Recovery.ValidatorRevision < resultRecoveryOpenDeferralsRevision {
				continue
			}
			if slices.ContainsFunc(grant.Recovery.DeferredDispatch, func(id string) bool {
				return sameCollectionDispatchScope(candidates[id], source)
			}) {
				grants = append(grants, openCollectionDispatchGrant{source, grant})
			}
		}
	}
	return grants
}

func (c *Coordinator) authenticateOpenCollectionDispatches(ctx context.Context, current *SessionData, events []RunEvent, replayed []*TodoItem, candidates map[string]*TodoItem, grants []openCollectionDispatchGrant) (map[string]bool, error) {
	headIndexes := make(map[string]int, len(events))
	for index, event := range events {
		headIndexes[event.ID] = index
	}
	releases := make(map[string]bool)
	for _, match := range grants {
		source, assessment := match.source, match.grant.Recovery
		head, found := headIndexes[assessment.JournalHeadID]
		if !found || effectiveEventBranchID(events[head]) != assessment.BranchID {
			return nil, errResultCollectionStale
		}
		original := ReduceToSessionData(events[:head+1])
		if original.WorkflowState != current.WorkflowState || original.WorkflowCycleID != current.WorkflowCycleID {
			continue
		}
		if err := c.validateWorkflowCollectionCompletion(ctx, source, todoItemByID(replayed, source.ID), currentResultCollection(source)); err != nil {
			return nil, err
		}
		if err := c.validateAcceptedDependencyPayloadWithContext(ctx, source); err != nil {
			return nil, err
		}
		priorSource := todoItemByID(original.Tasks, source.ID)
		if validateCollectionRecoveryTarget(priorSource) != nil || !sameCanonicalEvidence(currentResultCollection(priorSource), assessment.Checkpoint) {
			return nil, errResultCollectionStale
		}
		for _, id := range assessment.DeferredDispatch {
			peer := candidates[id]
			if !sameCollectionDispatchScope(peer, source) {
				continue
			}
			prior := todoItemByID(original.Tasks, id)
			if !collectionDispatchDeferred(prior, priorSource) {
				return nil, errResultCollectionStale
			}
			// The same task can be deferred again before its first dispatch.
			// The earlier grant has no authority over the later occurrence.
			if prior.OccurrenceRevision < peer.OccurrenceRevision {
				continue
			}
			if !sameDeferredCollectionOccurrence(prior, peer) {
				return nil, fmt.Errorf("deferred task %q changed after collection repair admission: %w", id, errResultCollectionStale)
			}
			releases[id] = true
		}
	}
	return releases, nil
}

func sameDeferredCollectionOccurrence(stored, current *TodoItem) bool {
	return sameResumeTaskEvidence(stored, current) && stored.OccurrenceRevision == current.OccurrenceRevision &&
		stored.DispatchID == "" && current.DispatchID == "" && stored.Detail == current.Detail &&
		sameCanonicalEvidence(stored.FailureEvent, current.FailureEvent) &&
		sameCanonicalEvidence(stored.FailureFingerprints, current.FailureFingerprints)
}
