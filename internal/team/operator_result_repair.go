package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kjelly/hufu/internal/utils"
)

type resultOnlyRepairKey struct{}

// WithResultOnlyRepair explicitly authorizes one bounded repair cycle for an
// existing protocol failure. It never authorizes worker execution or browsing.
func WithResultOnlyRepair(ctx context.Context, taskID string) context.Context {
	return context.WithValue(WithSessionResume(ctx), resultOnlyRepairKey{}, taskID)
}

// ResultRepairGrant authorizes submission repair, preserving every previous turn.
// Validated local completion receives zero additional model turns.
// The grant is committed in the task transition before a repair lease opens.
type ResultRepairGrant struct {
	// SplitPayloadSHA256 pins a local framing correction to the authenticated transcript.
	SplitPayloadSHA256  string                              `json:"split_payload_sha256,omitempty"`
	RunID               string                              `json:"run_id"`
	BranchID            string                              `json:"branch_id"`
	AfterAttempts       int                                 `json:"after_attempts"`
	AdditionalAttempts  int                                 `json:"additional_attempts"`
	TranscriptRef       string                              `json:"transcript_ref"`
	Model               string                              `json:"model,omitempty"`
	ReferenceProjection *AcceptedReferenceProjection        `json:"reference_projection,omitempty"`
	Recovery            *ResultCollectionRecoveryAssessment `json:"recovery,omitempty"`
}

func validateResultRepairTarget(item *TodoItem) error {
	if HasCancelledResultRepair(item) {
		return validateCancelledResultRepair(item)
	}
	if item == nil || item.Status != TaskBlocked || item.FailureEvent == nil || item.FailureEvent.FailureClass != FailureProtocol {
		return fmt.Errorf("result-only repair requires an existing blocked protocol task")
	}
	if canResumeDirectNormalization(item) {
		return nil
	}
	if item.WorkerWorkspace.isolated() {
		return fmt.Errorf("operator result-only repair requires a sealed submission for isolated workspaces")
	}
	if repairableSourceSubmission(item) {
		return nil
	}
	if err := validateRepairProvenancePresent(item.ExecutionReceipt); err != nil && !preparedCommitFailure(item) {
		return err
	}
	if len(maskedTextFields(item)) != 0 {
		return fmt.Errorf("result-only repair already consumed the masked text correction")
	}
	if checkpoint := item.ExecutionReceipt.ResultCollection; checkpoint != nil {
		if err := validateResultCollectionCheckpoint(checkpoint); err != nil {
			return err
		}
		if !validArtifactID(item.ExecutionReceipt.TranscriptRef) {
			return errResultCollectionStale
		}
		reason := checkpoint.FailureReason
		if checkpoint.State != ResultCollectionBlocked {
			// Cancellation or a failed collection-event append can leave an
			// earlier durable state. Only the independently persisted native
			// failure receipt may authorize continuation of those bytes.
			reason = item.ExecutionReceipt.RepairProvenance.FailureReason
			if reason != repairFailureCollectionUnavailable && reason != RepairFailureCommit {
				return errResultCollectionStale
			}
		}
		switch reason {
		case RepairFailureInvalidSchema, RepairFailureResultMissing, repairFailurePreparation, repairFailureCollectionUnavailable, repairFailureCollectionBudget, repairFailureCollectionOutputLimit:
			return nil
		case RepairFailureCommit:
			return nil
		}
		return fmt.Errorf("result-only repair cannot bypass collection failure %q", checkpoint.FailureReason)
	}
	if item.ResultContract == nil || !validArtifactID(item.ExecutionReceipt.TranscriptRef) {
		return fmt.Errorf("result-only repair requires a frozen result contract and original transcript")
	}
	reason := item.ExecutionReceipt.RepairProvenance.FailureReason
	if reason != RepairFailureNoToolCall && reason != RepairFailureInvalidSchema && reason != repairFailurePreparation &&
		(reason != RepairFailureCommit || item.ResultCandidate == nil || !item.ResultCandidate.Prepared) {
		return fmt.Errorf("result-only repair cannot repair execution failure %q", reason)
	}
	if hasBoundProtocolSchemaRepair(item.ExecutionReceipt) && (item.ResultCandidate == nil || !item.ResultCandidate.Prepared) &&
		item.ExecutionReceipt.RepairProvenance.RepairAttempts >= protocolRepairLimit(item.ExecutionReceipt.WorkSubmissionFailure, protocolRepairHistory(item.ExecutionReceipt)) {
		if cancelledRepairContinued(item.ExecutionReceipt) {
			return errCancelledRepairSpent
		}
		if repairStoppedBeforeSchemaCorrection(item.ExecutionReceipt.RepairProvenance) {
			if _, detail, found := strings.Cut(item.ExecutionReceipt.RepairProvenance.Error, candidateReviewMarker); found {
				return fmt.Errorf("result-only repair stopped during preparation before using the schema correction: %s", utils.RedactSecrets(strings.TrimSpace(detail)))
			}
			return fmt.Errorf("result-only repair stopped during preparation before using the schema correction")
		}
		return fmt.Errorf("result-only repair already consumed the schema correction")
	}
	return nil
}

// A candidate the runtime corrected in the submitting call can fail to commit
// before any repair turn exists. It is complete, so finishing it needs no
// model and no attempted repair.
func preparedCommitFailure(item *TodoItem) bool {
	if item.ResultCandidate == nil || !item.ResultCandidate.Prepared || item.ExecutionReceipt == nil {
		return false
	}
	proof := item.ExecutionReceipt.RepairProvenance
	return proof != nil && !proof.Success && proof.FailureReason == RepairFailureCommit
}

func repairStoppedBeforeSchemaCorrection(proof *RepairProvenance) bool {
	if proof == nil || proof.FailureReason != repairFailurePreparation || protocolSchemaCorrectionConsumed(proof.History) {
		return false
	}
	for _, attempt := range proof.History {
		if attempt.FailureReason != repairFailurePreparation || attempt.Generation.Steps != 0 || attempt.Generation.ToolCalls != 0 {
			return false
		}
	}
	return true
}

// validateRepairProvenancePresent names why a blocked protocol task has no
// attempted, unrepaired submission to continue. A missing receipt, a rejected
// submission that never entered repair, and an already repaired one are
// different conditions, so the message reports which one applies. It reports
// only receipt IDs and failure classes, never submitted content.
func validateRepairProvenancePresent(receipt *ExecutionReceipt) error {
	if receipt == nil || receipt.RepairProvenance == nil {
		return fmt.Errorf("result-only repair requires a failed submission receipt, but none is recorded")
	}
	proof := receipt.RepairProvenance
	switch {
	case proof.Success:
		return fmt.Errorf("result-only repair not needed: the submission was already repaired")
	case proof.Attempted:
		return nil
	}
	receiptID, _ := stoppingSubmissionEvidence(receipt)
	if receiptID == "" {
		receiptID = proof.SubmissionReceiptID
	}
	receiptNote := ""
	if receiptID != "" {
		receiptNote = fmt.Sprintf(" (receipt %q)", receiptID)
	}
	if isTerminalResultSubmissionFailure(proof.FailureReason) {
		return fmt.Errorf("result-only repair cannot continue: the submission was rejected as %q%s and automatic repair never started; this rejection stops repair by design", proof.FailureReason, receiptNote)
	}
	return fmt.Errorf("result-only repair requires an attempted repair: the submission failed as %q%s but repair never started", proof.FailureReason, receiptNote)
}

func (c *Coordinator) authorizeOperatorResultRepair(ctx context.Context) error {
	taskID, _ := ctx.Value(resultOnlyRepairKey{}).(string)
	if taskID == "" {
		return nil
	}
	item := c.todoItemByID(taskID)
	if item != nil && len(selectedAcceptedReferences(ctx)) > 0 && acceptedRepairProof(currentResultCollection(item)) == nil {
		return fmt.Errorf("reference selection requires an accepted-result repair")
	}
	if item == nil || item.ExecutionReceipt == nil {
		return fmt.Errorf("task %q has no repair receipt", taskID)
	}
	if CollectionOutputRepairLimit(item) != 0 {
		return c.validateCollectionOutputRepairContinuation(ctx, item)
	}
	if HasPendingLocalResultRestoration(item) {
		if !localCollectionCommitOnly(ctx) {
			return fmt.Errorf("task %q requires local continuation of its authorized result: %w", taskID, errResultCollectionStale)
		}
		return c.validateLocalResultRestoration(ctx, item, localArrayRestorationGrant(item))
	}
	if item.ExecutionReceipt.ResultCollection == nil {
		if tokens, _ := ctx.Value(resultRepairMaxOutputKey{}).(int); tokens != 0 {
			return fmt.Errorf("collector output limit requires a frozen collection checkpoint")
		}
		if err := validateResultRepairTarget(item); err != nil {
			return fmt.Errorf("task %q: %w", taskID, err)
		}
	}
	if item.ExecutionReceipt.RepairProvenance == nil && item.ExecutionReceipt.ResultCollection == nil {
		return fmt.Errorf("task %q has no failed submission", taskID)
	}
	for _, prior := range collectionRepairGrants(item.ExecutionReceipt) {
		if prior.RunID == c.executionRunID {
			return fmt.Errorf("task %q already consumed this invocation's operator repair grant", taskID)
		}
	}
	if checkpoint := item.ExecutionReceipt.ResultCollection; checkpoint != nil {
		assessment, err := c.AssessResultCollectionRecovery(ctx, taskID)
		if err != nil {
			return err
		}
		if err := validateRecoveryAssessment(assessment); err != nil {
			return fmt.Errorf("task %q recovery blocked: %v: %w", taskID, assessment.Checks, err)
		}
		if localCollectionCommitOnly(ctx) && (assessment.Disposition != RecoveryCommitLocal || !localCollectionVerificationAllowed(item)) {
			return fmt.Errorf("task %q has no verified local collection commit: %w", taskID, errResultCollectionStale)
		}

		if model, _ := ctx.Value(resultRepairModelKey{}).(string); model != "" {
			return fmt.Errorf("collection repair must retain its original target")
		}
		grant := c.collectionResultRepairGrant(assessment)
		if assessment.Disposition == RecoverySelectReferences {
			grant.ReferenceProjection, err = c.prepareAcceptedReferenceProjection(ctx, assessment)
			if err != nil {
				return err
			}
		}
		if proof := assessment.ArrayRestoration; proof != nil {
			ref, err := c.putCollectionBlob(ctx, assessment.Checkpoint, "claims", assessment.preparedArrayClaims)
			if err != nil || ref == nil || *ref != proof.Prepared {
				return fmt.Errorf("prepare local array restoration: %w", errors.Join(errResultCollectionStale, err))
			}
		}
		return c.CommitTaskTransition(ctx, taskID, item.Status, TaskProtocolIncomplete,
			fmt.Sprintf("operator authorized %s after %s; at most %d additional collector turns; worker replay forbidden", assessment.Disposition, assessment.OriginalReason, assessment.AdditionalTurns), "", map[string]any{"result_repair_grant": grant})
	}
	grant, err := c.directRepairGrant(ctx, item)
	if err != nil {
		return err
	}
	return c.CommitTaskTransition(ctx, taskID, item.Status, TaskProtocolIncomplete,
		"operator authorized result-only continuation; worker replay forbidden", "",
		map[string]any{"result_repair_grant": grant})
}

func (c *Coordinator) directRepairGrant(ctx context.Context, item *TodoItem) (*ResultRepairGrant, error) {
	taskID := item.ID
	if _, err := c.directRepairPhase(c.collectionWorkflowSnapshot(), taskID); err != nil {
		return nil, err
	}
	transcript, err := c.restoreProtocolRepairToolEvidence(ctx, item)
	if err != nil {
		return nil, fmt.Errorf("task %q evidence: %w", taskID, err)
	}
	if item.Execution.SubmitAfterRequiredReads {
		if _, _, err := c.protocolRepairObservations(ctx, item.ID, transcript, nil); err != nil {
			return nil, fmt.Errorf("task %q required reads: %w", taskID, err)
		}
	}
	grant := &ResultRepairGrant{
		RunID: c.executionRunID, BranchID: c.activeBranchID(),
		AfterAttempts:      item.ExecutionReceipt.RepairProvenance.RepairAttempts,
		AdditionalAttempts: 2, TranscriptRef: item.ExecutionReceipt.TranscriptRef,
	}
	if splitSubmissionTarget(item) {
		raw, err := c.splitSubmissionArguments(ctx, item)
		if err != nil {
			return nil, err
		}
		grant.SplitPayloadSHA256 = sha256HexBytes([]byte(raw))
		grant.AdditionalAttempts = 0
	} else if canResumeDirectNormalization(item) {
		if _, err := c.loadDirectNormalizationRecovery(ctx, item); err != nil {
			return nil, err
		}
		grant.AdditionalAttempts = 0
	} else if HasCancelledResultRepair(item) {
		if model, _ := ctx.Value(resultRepairModelKey{}).(string); model != "" {
			return nil, fmt.Errorf("task %q: continuing a cancelled correction must retain its original target", taskID)
		}
		// The preserved submission is the only input of the continued turn.
		if _, err := c.loadResultCandidate(ctx, item, item.ResultCandidate); err != nil {
			return nil, fmt.Errorf("task %q rejected submission: %w", taskID, err)
		}
		grant.AdditionalAttempts = cancelledRepairContinuationTurns
	} else if maskedTextRepairTarget(item) {
		if item.Execution.SubmitAfterRequiredReads {
			ctx, err = c.maskedTextEvidenceContext(ctx, item)
			if err != nil {
				return nil, fmt.Errorf("task %q masked text evidence: %w", taskID, err)
			}
		}
		if err := c.verifyMaskedTextSubmission(ctx, item, transcript); err != nil {
			return nil, fmt.Errorf("task %q: %w", taskID, err)
		}
		grant.AdditionalAttempts = maskedTextRepairTurns
	} else if item.ResultCandidate != nil && item.ResultCandidate.Prepared {
		if _, err := c.loadResultCandidate(ctx, item, item.ResultCandidate); err != nil {
			return nil, err
		}
		grant.AdditionalAttempts = 0
	} else if hasBoundProtocolSchemaRepair(item.ExecutionReceipt) {
		grant.AdditionalAttempts = 0
	} else if model, _ := ctx.Value(resultRepairModelKey{}).(string); model != "" {
		if _, err := c.resultRepairTarget(model); err != nil {
			return nil, err
		}
		grant.Model = model
	}
	if grant.AdditionalAttempts > 0 && !maskedTextRepairTarget(item) && item.ExecutionReceipt.RepairProvenance.FailureReason != RepairFailureInvalidSchema &&
		!c.protocolRepairCanRetryFinalization(taskDefFromTodoItem(item), item.ID, item.ExecutionReceipt.RepairProvenance.FailureReason) {
		return nil, fmt.Errorf("task %q cannot repeat submission without a read-only evidence contract", item.ID)
	}
	return grant, nil
}

func (c *Coordinator) collectionResultRepairGrant(a *ResultCollectionRecoveryAssessment) *ResultRepairGrant {
	return &ResultRepairGrant{RunID: c.executionRunID, BranchID: c.activeBranchID(), AfterAttempts: a.TurnsUsed,
		AdditionalAttempts: a.AdditionalTurns, TranscriptRef: a.TranscriptRef, Recovery: a}
}

func (c *Coordinator) validateResultRepairGrant(ctx context.Context, item *TodoItem, next TaskStatus, grant *ResultRepairGrant) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if grant != nil && grant.SplitPayloadSHA256 != "" && (grant.Recovery != nil || !splitSubmissionTarget(item)) {
		return errResultCollectionStale
	}
	if grant != nil && grant.Recovery != nil {
		if err := validateRecoveryAssessment(grant.Recovery); err != nil {
			return fmt.Errorf("recovery assessment proof: %w", err)
		}
		if next != TaskProtocolIncomplete || validateCollectionRecoveryTarget(item) != nil || grant.RunID == "" || grant.RunID != c.executionRunID || grant.BranchID != c.activeBranchID() || grant.Model != "" {
			return fmt.Errorf("recovery grant identity: %w", errResultCollectionStale)
		}
		fresh, err := c.AssessResultCollectionRecovery(ctx, item.ID)
		if err != nil {
			return fmt.Errorf("recovery grant reassessment: %w", err)
		}
		if err := validateRecoveryAssessment(fresh); err != nil {
			return fmt.Errorf("recovery grant reassessment %s: %w", recoveryGrantDiagnostic(fresh), err)
		}
		if fresh.Fingerprint != grant.Recovery.Fingerprint {
			return fmt.Errorf("recovery grant assessment changed: before=%s after=%s: %w", recoveryGrantDiagnostic(grant.Recovery), recoveryGrantDiagnostic(fresh), errResultCollectionStale)
		}
		if grant.AfterAttempts != fresh.TurnsUsed || grant.AdditionalAttempts != fresh.AdditionalTurns || grant.TranscriptRef != fresh.TranscriptRef {
			return fmt.Errorf("recovery grant budget or transcript changed: %w", errResultCollectionStale)
		}
		return c.validateCollectionRepairProjection(ctx, fresh, grant)
	}
	return c.validateDirectRepairGrant(ctx, item, next, grant)
}

func (c *Coordinator) validateDirectRepairGrant(ctx context.Context, item *TodoItem, next TaskStatus, grant *ResultRepairGrant) error {
	if grant == nil || validateResultRepairTarget(item) != nil || next != TaskProtocolIncomplete {
		return fmt.Errorf("invalid result repair target: %w", errResultCollectionStale)
	}
	if grant.RunID == "" || grant.RunID != c.executionRunID || grant.BranchID != c.activeBranchID() || grant.AfterAttempts != item.ExecutionReceipt.RepairProvenance.RepairAttempts || grant.TranscriptRef != item.ExecutionReceipt.TranscriptRef {
		return fmt.Errorf("result repair grant identity: %w", errResultCollectionStale)
	}
	if item.ExecutionReceipt.ResultCollection != nil {
		return fmt.Errorf("collection grant requires a verified assessment: %w", errResultCollectionStale)
	}
	if splitSubmissionTarget(item) {
		if grant.AdditionalAttempts != 0 || grant.Model != "" {
			return errResultCollectionStale
		}
		raw, err := c.splitSubmissionArguments(ctx, item)
		if err != nil {
			return err
		}
		if grant.SplitPayloadSHA256 != sha256HexBytes([]byte(raw)) {
			return errResultCollectionStale
		}
		return nil
	}
	if maskedTextRepairTarget(item) {
		if grant.AdditionalAttempts == maskedTextRepairTurns && grant.Model == "" {
			return nil
		}
	} else if HasCancelledResultRepair(item) {
		if cancelledRepairContinuationGrant(*grant) {
			return nil
		}
	} else if canResumeDirectNormalization(item) || item.ResultCandidate != nil && item.ResultCandidate.Prepared || hasBoundProtocolSchemaRepair(item.ExecutionReceipt) {
		if grant.AdditionalAttempts == 0 && grant.Model == "" {
			return nil
		}
	} else if grant.AdditionalAttempts == 2 {
		return nil
	}
	return fmt.Errorf("result repair grant budget changed: %w", errResultCollectionStale)
}

func (c *Coordinator) validateCollectionRepairProjection(ctx context.Context, fresh *ResultCollectionRecoveryAssessment, grant *ResultRepairGrant) error {
	preview, _ := ctx.Value(referenceProjectionPreviewKey{}).(bool)
	if proof := fresh.ArrayRestoration; proof != nil && !preview {
		if _, err := c.readCollectionBlob(ctx, fresh.Checkpoint, "claims", &proof.Prepared); err != nil {
			return fmt.Errorf("validate prepared local array restoration: %w", err)
		}
	}
	if fresh.Disposition != RecoverySelectReferences {
		if grant.ReferenceProjection != nil {
			return errResultCollectionStale
		}
		return nil
	}
	if grant.ReferenceProjection == nil {
		if preview {
			return nil
		}
		return errResultCollectionStale
	}
	if !strings.HasPrefix(grant.ReferenceProjection.InvocationID, "operator-reference-") {
		return errResultCollectionStale
	}
	return c.validateAcceptedReferenceProjectionBlobs(ctx, grant)
}
