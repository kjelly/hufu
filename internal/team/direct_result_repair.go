package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
)

// RecoveryRepairSubmission is preview-only. A direct submission has no
// collector checkpoint and cannot confer collection grant authority.
const RecoveryRepairSubmission ResultCollectionRecoveryDisposition = "repair_submission"

func validateDirectRepairTarget(item *TodoItem) error {
	if item == nil || currentResultCollection(item) != nil || !metadataReadOnlyTask(item.SideEffect, item.Execution) ||
		item.CheckpointPause || item.RecoveryState == RecoveryStateUnknown || item.RecoveryState == RecoveryStatePartial ||
		len(item.ExecutionTopology) > 1 || item.ExecutionReceipt == nil || item.ExecutionReceipt.ExecutionWorldID != "" ||
		item.Phase == "" || item.ExecutionReceipt.RepairProvenance == nil || item.ResultContract == nil || !item.ResultContract.RequireStructured {
		return errResultCollectionStale
	}
	return validateResultRepairTarget(item)
}

// A phase can record only the first blocked task. Require every unresolved
// peer to qualify independently, even if it isn't named in the phase errors.
// Earlier repairs can explain those errors but confer no grant on a peer.
func (c *Coordinator) directRepairPhase(session *SessionData, id string) (Phase, error) {
	if session != nil && !isUnresolvedTask(todoItemByID(session.Tasks, id), session.Tasks) {
		return "", errResultCollectionStale
	}
	if session == nil || session.WorkflowState != PhaseFailed {
		return blockedCollectionWorkflowPhase(session, id, validateDirectRepairTarget)
	}
	item := todoItemByID(session.Tasks, id)
	if err := validateDirectRepairTarget(item); err != nil {
		return "", fmt.Errorf("selected task is not a repairable read-only submission: %w", err)
	}
	branch := c.activeBranchID()
	var failed []*TodoItem
	for _, peer := range session.Tasks {
		if peer == nil || IsPrimaryOccurrence(peer) {
			continue
		}
		if isUnresolvedTask(peer, session.Tasks) {
			if peer.Phase != item.Phase || validateDirectRepairTarget(peer) != nil {
				return "", fmt.Errorf("failed workflow contains unrelated or ineligible task %q", peer.ID)
			}
			failed = append(failed, peer)
		} else if peer.Phase == item.Phase && directWorkflowGrant(peer, branch) != nil {
			failed = append(failed, peer)
		}
	}
	if !directFailuresMatchTasks(session.PhaseResults[item.Phase], item.Phase, failed) {
		return "", fmt.Errorf("workflow failure is not attributable to its direct submissions")
	}
	return item.Phase, nil
}

func (c *Coordinator) previewDirectRepair(ctx context.Context, source *ResumeSource, item *TodoItem) (*ResultCollectionRecoveryAssessment, error) {
	a := &ResultCollectionRecoveryAssessment{TaskID: item.ID, BranchID: source.BranchID, SourceRunID: item.ExecutionReceipt.RunID, Disposition: RecoveryBlocked, OriginalReason: item.ExecutionReceipt.RepairProvenance.FailureReason}
	blocked := func(code string, err error) (*ResultCollectionRecoveryAssessment, error) {
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		a.Checks = []ResultCollectionRecoveryCheck{{Code: code, Diagnostic: schemaRepairDiagnostic(err.Error())}}
		return a, nil
	}
	if tokens, _ := ctx.Value(resultRepairMaxOutputKey{}).(int); tokens != 0 || len(selectedAcceptedReferences(ctx)) != 0 {
		return blocked("options", fmt.Errorf("direct submission cannot use collector options"))
	}
	matched, err := c.executionPolicySnapshotMatchesCurrent(source.Session.ExecutionPolicySnapshot)
	if err != nil {
		return blocked("policy", err)
	}
	if !matched {
		return blocked("policy", c.executionPolicySnapshotDriftError(source.Session.ExecutionPolicySnapshot))
	}
	if err := c.validateResumeSources(ctx); err != nil {
		return blocked("sources", err)
	}
	grant, err := c.directRepairGrant(ctx, item)
	if err != nil {
		return blocked("submission", err)
	}
	if err := c.validateResultRepairGrant(ctx, item, TaskProtocolIncomplete, grant); err != nil {
		return blocked("grant_admission", err)
	}
	a.Disposition = RecoveryRepairSubmission
	a.TurnsUsed, a.AdditionalTurns = grant.AfterAttempts, grant.AdditionalAttempts
	a.RestatableFields = maskedTextFields(item)
	if maskedTextRepairTarget(item) {
		a.Checks = []ResultCollectionRecoveryCheck{{Code: "submission", Passed: true, Diagnostic: schemaRepairDiagnostic(item.ExecutionReceipt.RepairProvenance.Error)}}
	}
	a.AcceptedTasks = new(int)
	a.ContinuesWorkflow = true
	for _, peer := range source.Session.Tasks {
		if peer == nil || IsPrimaryOccurrence(peer) {
			continue
		}
		if peer.Status == TaskDone {
			*a.AcceptedTasks++
		}
		if peer.ID != item.ID && isUnresolvedTask(peer, source.Session.Tasks) {
			a.ContinuesWorkflow = false
		}
	}
	return a, nil
}

// The original blocked event retains the failed work receipt. Publish
// the terminal outcome of the same occurrence only after verification.
func (c *Coordinator) recordDirectRepairSuccess(id string, result *TaskResult) error {
	item := c.todoItemByID(id)
	if item == nil || result == nil || result.StructuredPayload == nil {
		return nil
	}
	receipt := item.ExecutionReceipt
	if len(collectionRepairGrants(receipt)) == 0 || receipt.ResultCollection != nil || !receipt.RepairProvenance.Success ||
		receipt.ResultValidation != ResultValidationValid || !receiptMatchesResultPayload(receipt, result.StructuredPayload) {
		return nil
	}
	accepted := cloneExecutionReceipt(receipt)
	accepted.ExitCode = new(0)
	return c.setAttemptReceipt(id, &accepted)
}

// A direct grant is stored with the original receipt. Only the latest grant
// for this occurrence can prove completion on the selected branch.
func directWorkflowGrant(item *TodoItem, branch string) *ResultRepairGrant {
	if item == nil || item.Status != TaskDone || currentResultCollection(item) != nil {
		return nil
	}
	grants := collectionRepairGrants(item.ExecutionReceipt)
	if len(grants) == 0 {
		return nil
	}
	g := &grants[len(grants)-1]
	if g.Recovery != nil || g.BranchID != branch || g.TranscriptRef != item.ExecutionReceipt.TranscriptRef {
		return nil
	}
	return g
}

// Reconstruct the failure immediately before the authorized transition. A
// successful task alone cannot reopen a failed phase, even after a restart.
func (c *Coordinator) completedDirectWorkflowProof(ctx context.Context, current *SessionData, events []RunEvent, replayed []*TodoItem, heads map[string]bool) (*collectionWorkflowProof, error) {
	if len(UnresolvedTaskReferences(current.Tasks)) != 0 {
		return nil, nil
	}
	branch := c.activeBranchID()
	var proof *collectionWorkflowProof
	required := make(map[string]bool)
	var completed []*TodoItem
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if !heads[e.ID] || e.Type != string(EventTaskProtocolIncomplete) {
			continue
		}
		item := todoItemByID(current.Tasks, e.TaskID)
		grant := directWorkflowGrant(item, branch)
		if grant == nil || e.RunID != grant.RunID {
			continue
		}
		var transition TaskTransitionEventPayload
		if err := json.Unmarshal(e.Payload, &transition, collectionDurationFormat); err != nil {
			return nil, err
		}
		if transition.ResultRepairGrant == nil || !sameCanonicalEvidence(transition.ResultRepairGrant, grant) {
			continue
		}
		source := ReduceToSessionData(events[:i])
		phase, err := c.directRepairPhase(source, item.ID)
		if err != nil || phase == "" || phase != item.Phase || !sameCanonicalEvidence(current.PhaseResults, source.PhaseResults) {
			return nil, fmt.Errorf("direct repair task %q workflow changed: %w", item.ID, errResultCollectionStale)
		}
		original := todoItemByID(source.Tasks, item.ID)
		if !sameResumeTaskEvidence(todoItemByID(replayed, item.ID), item) || original.ExecutionReceipt.TranscriptRef != grant.TranscriptRef ||
			original.ExecutionReceipt.ResultWorkDispatchID != item.ExecutionReceipt.ResultWorkDispatchID ||
			original.ExecutionReceipt.ResultWorkOccurrenceRevision != item.ExecutionReceipt.ResultWorkOccurrenceRevision ||
			original.ExecutionReceipt.RunID != item.ExecutionReceipt.RunID || original.ExecutionReceipt.Attempt != item.ExecutionReceipt.Attempt ||
			original.ExecutionReceipt.RepairProvenance.RepairAttempts != grant.AfterAttempts || !sameCanonicalEvidence(original.ResultContract, item.ResultContract) ||
			!sameCanonicalEvidence(original.WorksetBinding, item.WorksetBinding) {
			return nil, fmt.Errorf("direct repair task %q evidence changed: %w", item.ID, errResultCollectionStale)
		}
		snapshot := c.RunInputSnapshot()
		if snapshot == nil || ValidateRunInputSnapshot(snapshot) != nil {
			return nil, errResultCollectionStale
		}
		if err := c.validateCompletedResumeEvidence(ctx, item, snapshot); err != nil {
			return nil, err
		}
		if proof != nil && proof.phase != phase {
			return nil, errResultCollectionStale
		}
		for _, peer := range UnresolvedTaskReferences(source.Tasks) {
			required[peer.ID] = true
		}
		completed = append(completed, item)
		proof = &collectionWorkflowProof{taskID: item.ID, phase: phase, results: source.PhaseResults}
	}
	if proof == nil || !directFailuresMatchTasks(current.PhaseResults[proof.phase], proof.phase, completed) {
		return nil, nil
	}
	for _, item := range completed {
		delete(required, item.ID)
	}
	if len(required) != 0 {
		return nil, errResultCollectionStale
	}
	return proof, nil
}
