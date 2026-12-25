package team

import (
	"errors"
	"fmt"
)

var errCancelledRepairSpent = errors.New("result-only repair already continued the cancelled correction once; its budget is spent")

// cancelledRepairContinuationTurns is the budget of a grant that continues a
// cancelled correction: exactly the one turn that never produced a response.
const cancelledRepairContinuationTurns = 1

// HasCancelledResultRepair identifies a direct submission whose schema
// correction was cancelled while its rejected candidate was preserved. It is
// a candidate for assessment only and never authorizes recovery by itself:
// validateResultRepairTarget decides whether the correction may continue.
func HasCancelledResultRepair(item *TodoItem) bool {
	if item == nil || item.Status != TaskError || item.FailureEvent == nil || item.FailureEvent.FailureClass != FailureCancelled {
		return false
	}
	receipt := item.ExecutionReceipt
	if receipt == nil || receipt.ResultCollection != nil || receipt.RepairProvenance == nil || receipt.WorkSubmissionFailure != RepairFailureInvalidSchema {
		return false
	}
	return receipt.RepairProvenance.Attempted && !receipt.RepairProvenance.Success &&
		item.ResultCandidate != nil && !item.ResultCandidate.Prepared
}

// validateCancelledResultRepair applies the existing correction budget to a
// cancelled turn. The turn was reserved before its generation, so it may be
// issued again only when the receipt records no generation step and no tool
// call for it, and only once: a continuation that stops again leaves the
// correction spent.
func validateCancelledResultRepair(item *TodoItem) error {
	receipt := item.ExecutionReceipt
	proof := receipt.RepairProvenance
	if item.WorkerWorkspace.isolated() {
		return fmt.Errorf("operator result-only repair requires a sealed submission for isolated workspaces")
	}
	if item.ResultContract == nil || receipt.FinishedAt.IsZero() || !validArtifactID(receipt.TranscriptRef) {
		return fmt.Errorf("result-only repair requires a frozen result contract and original transcript")
	}
	if cancelledRepairContinued(receipt) {
		return errCancelledRepairSpent
	}
	if proof.FailureReason != repairFailurePreparation || len(proof.History) == 0 || proof.RepairAttempts != len(proof.History) ||
		proof.RepairAttempts != protocolRepairLimit(receipt.WorkSubmissionFailure, nil) {
		return fmt.Errorf("result-only repair cannot continue a cancelled correction that failed as %q after %d attempt(s)", proof.FailureReason, proof.RepairAttempts)
	}
	last := proof.History[len(proof.History)-1]
	if last.FailureReason != repairFailurePreparation || last.SubmittedResult != nil || last.Generation.Steps != 0 || last.Generation.ToolCalls != 0 {
		return fmt.Errorf("result-only repair cannot continue: the cancelled correction already produced a response and its budget is spent")
	}
	return nil
}

func cancelledRepairContinuationGrant(grant ResultRepairGrant) bool {
	// A first correction is granted after no attempt; only a cancelled one
	// was already reserved.
	return grant.Recovery == nil && grant.RunID != "" && grant.SplitPayloadSHA256 == "" && grant.Model == "" && grant.AfterAttempts > 0 &&
		grant.AdditionalAttempts == cancelledRepairContinuationTurns
}

func cancelledRepairContinued(receipt *ExecutionReceipt) bool {
	for _, grant := range collectionRepairGrants(receipt) {
		if cancelledRepairContinuationGrant(grant) {
			return true
		}
	}
	return false
}

// directFailuresMatchTasks attributes a failed phase to its direct submissions.
// A phase that a cancellation closed carries one scheduler error and no
// per-task failure, so it is attributable only to a single cancelled
// correction: the selected one before its grant, or the same task once the
// continuation completed it.
func directFailuresMatchTasks(result PhaseResult, phase Phase, items []*TodoItem) bool {
	if collectionFailuresMatchTasks(result, phase, items) {
		return true
	}
	if result.Status != PhaseStatusCancelled || len(result.Errors) != 1 || len(items) != 1 {
		return false
	}
	failure, item := result.Errors[0], items[0]
	if failure.Category != CategoryCancelled || failure.Phase != phase || item == nil || item.Phase != phase {
		return false
	}
	return HasCancelledResultRepair(item) || item.Status == TaskDone && cancelledRepairContinued(item.ExecutionReceipt)
}
