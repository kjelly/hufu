package team

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"github.com/kjelly/hufu/internal/agent"
)

type resultRepairMaxOutputKey struct{}

// WithResultRepairMaxOutput selects the ceiling for new collector requests
// after the operator's bounded grant. The frozen worker receipt is unchanged.
func WithResultRepairMaxOutput(ctx context.Context, tokens int) context.Context {
	return context.WithValue(ctx, resultRepairMaxOutputKey{}, tokens)
}

const maxResultRepairOutputTokens = 1 << 20

func (c *Coordinator) validateCollectionOutputIncrease(item *TodoItem, work *resultCollectionWork, proposed int) error {
	if proposed < 1 || proposed > maxResultRepairOutputTokens {
		return fmt.Errorf("collector output limit must be between 1 and %d tokens", maxResultRepairOutputTokens)
	}
	var generation, teamGeneration agent.GenerationParams
	if work.GenerationCaptured {
		generation, teamGeneration = work.Generation, work.TeamGeneration
	} else {
		if def := c.session.Agents[item.Agent]; def != nil {
			generation = def.Generation
		}
		teamGeneration = c.session.Config.Generation
	}
	original, _ := strconv.Atoi(generation.MaxTokens)
	if original <= 0 {
		original, _ = strconv.Atoi(teamGeneration.MaxTokens)
	}
	if original > 0 && proposed <= original {
		return fmt.Errorf("collector output limit %d must exceed the original %d", proposed, original)
	}
	return nil
}

func (c *Coordinator) applyCollectionRecoveryOutputLimit(generation *agent.GenerationParams, checkpoint *ResultCollectionCheckpoint) {
	grants := collectionRepairGrants(collectionReceipt(c.todoItemByID(checkpoint.TaskID), checkpoint))
	for _, grant := range slices.Backward(grants) {
		turns := grant.AdditionalAttempts
		if grant.Recovery != nil && grant.Recovery.MaxOutputTokens > 0 && turns == 0 && recoveryCanUseCollectorTurn(grant.Recovery) {
			turns = 1
		}
		if grant.BranchID == checkpoint.BranchID && grant.Recovery != nil &&
			checkpoint.TurnsUsed >= grant.AfterAttempts && checkpoint.TurnsUsed-grant.AfterAttempts < turns {
			if grant.Recovery.MaxOutputTokens > 0 {
				generation.MaxTokens = strconv.Itoa(grant.Recovery.MaxOutputTokens)
			}
			return
		}
	}
}

const collectionOutputLimitCheck = "collection_output_exhaustion"
const collectionOutputLimitDiagnostic = "collector reached its output token limit before completing the result"

type collectionOutputLimitProof struct {
	OriginalMaxOutputTokens int    `json:"original_output_limit"`
	ReservationEventID      string `json:"reservation_event_id"`
	ResponseEventID         string `json:"response_event_id"`
}

// Take a delta between the reservation and its first Received event. The head
// usage is cumulative and includes any earlier schema correction.
func collectionOutputLimitHistory(events []RunEvent, cp *ResultCollectionCheckpoint) (collectionOutputLimitProof, int) {
	var proof collectionOutputLimitProof
	var reserved *ResultCollectionCheckpoint
	binding, err := collectionBindingDigest(cp)
	if err != nil {
		return proof, 0
	}
	for _, event := range events {
		if event.Type != string(EventTaskResultCollectionCheckpointed) || event.TaskID != cp.TaskID ||
			effectiveBranchID(event.BranchID) != cp.BranchID || event.RunID != cp.InvocationRunID || event.Attempt != cp.Attempt {
			continue
		}
		payload, err := decodeResultCollectionEvent(event)
		if err != nil {
			return collectionOutputLimitProof{}, 0
		}
		old := payload.Receipt.ResultCollection
		if old.Work != cp.Work || old.Revision >= cp.Revision || old.TurnsUsed != cp.TurnsUsed ||
			old.TurnLimit != cp.TurnLimit || !sameCollectionRequest(old, cp) {
			continue
		}
		if digest, err := collectionBindingDigest(old); err != nil || digest != binding {
			return collectionOutputLimitProof{}, 0
		}
		if old.State == ResultCollectionInFlight && reserved == nil {
			reserved, proof.ReservationEventID = old, event.ID
		}
		if old.State == ResultCollectionReceived && reserved != nil && old.Revision == reserved.Revision+1 &&
			sameCollectionResponse(old, cp) && old.ObservedUsage != nil && cp.ObservedUsage != nil && *old.ObservedUsage == *cp.ObservedUsage {
			proof.ResponseEventID = event.ID
			var prior int
			if reserved.ObservedUsage != nil {
				prior = reserved.ObservedUsage.OutputTokens
			}
			if prior < 0 || old.ObservedUsage.OutputTokens < prior {
				return collectionOutputLimitProof{}, 0
			}
			return proof, old.ObservedUsage.OutputTokens - prior
		}
	}
	return collectionOutputLimitProof{}, 0
}

func collectionHasOriginalOutputLimitBudget(cp *ResultCollectionCheckpoint) bool {
	return cp.TurnLimit == resultCollectionDefaultTurns && cp.Response != nil && cp.Prepared == nil &&
		cp.InvocationRunID == cp.SourceRunID && cp.LegacySubmission == nil && cp.ContractUpgrade == nil
}

func frozenCollectionOutputLimit(request frozenCollectionRequest) int {
	limit, err := strconv.Atoi(request.Generation.MaxTokens)
	if err != nil {
		limit, _ = strconv.Atoi(request.TeamGeneration.MaxTokens)
	}
	return limit
}

func (c *Coordinator) canRecoverCappedCollection(ctx context.Context, cp *ResultCollectionCheckpoint, work *resultCollectionWork, compiled *CompiledResultContract, response *resultCollectionBlob) bool {
	item := c.todoItemByID(cp.TaskID)
	if response.ResponseRedacted || !collectionHasOriginalOutputLimitBudget(cp) || validateCollectionRecoveryScope(item, &work.Receipt, cp) != nil ||
		len(collectionRepairGrants(collectionReceipt(item, cp))) != 0 {
		return false
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	limit := frozenCollectionOutputLimit(request)
	if err != nil || request.ResponseChannel != agent.CollectorResponseTextJSON || limit <= 0 || limit >= maxResultRepairOutputTokens {
		return false
	}
	return c.validateRecoveryIndependentClaims(ctx, cp, work, compiled, collectionSourceInspectionJSON(string(response.Data)), func(_ string, err error) bool {
		return err == nil
	})
}

func outputLimitRecoveryTurns(cp *ResultCollectionCheckpoint) (int, bool) {
	if cp.State != ResultCollectionBlocked || !collectionHasOriginalOutputLimitBudget(cp) {
		return 0, false
	}
	switch cp.FailureReason {
	case repairFailureCollectionOutputLimit:
		return cp.TurnsUsed - 1, cp.TurnsUsed > 0
	case RepairFailureInvalidSchema:
		return 1, cp.TurnsUsed == resultCollectionDefaultTurns && cp.LastRejectedTurn == cp.TurnsUsed
	default:
		return 0, false
	}
}

func (c *Coordinator) assessCollectionOutputLimit(ctx context.Context, a *ResultCollectionRecoveryAssessment, work *resultCollectionWork, compiled *CompiledResultContract, blob *resultCollectionBlob, check func(string, error) bool) bool {
	cp := a.Checkpoint
	turns, eligible := outputLimitRecoveryTurns(cp)
	knownLimit := cp.FailureReason == repairFailureCollectionOutputLimit
	if !knownLimit && (!eligible || a.MaxOutputTokens == 0 || blob.OutputLimited != nil || !incompleteCollectionJSON(blob.Data)) {
		return false
	}
	if !eligible || len(collectionRepairGrants(collectionReceipt(c.todoItemByID(cp.TaskID), cp))) != 0 ||
		blob.ResponseRedacted || blob.ResponseIssue != nil || !incompleteCollectionJSON(blob.Data) ||
		(knownLimit && (blob.OutputLimited == nil || !*blob.OutputLimited)) {
		check(collectionOutputLimitCheck, errors.New("no eligible output-limited response with an unused repair allowance"))
		return true
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	if !check("output_limit_request", err) {
		return true
	}
	original := frozenCollectionOutputLimit(request)
	events, err := c.readActiveLineageEvents(ctx)
	if !check("output_limit_lineage", err) {
		return true
	}
	proof, used := collectionOutputLimitHistory(events, cp)
	if request.ResponseChannel != agent.CollectorResponseTextJSON || original <= 0 || proof.ResponseEventID == "" ||
		(!knownLimit && (used != original || cp.LastRejectedSHA256 != sha256HexBytes(blob.Data))) {
		check(collectionOutputLimitCheck, errors.New("the saved request and response do not establish output exhaustion"))
		return true
	}
	if a.MaxOutputTokens <= original {
		check("output_limit_increase", fmt.Errorf("retrying incomplete collection requires --repair-max-tokens greater than %d", original))
		return true
	}
	if !c.validateRecoveryIndependentClaims(ctx, cp, work, compiled, collectionSourceInspectionJSON(string(blob.Data)), check) {
		return true
	}
	proof.OriginalMaxOutputTokens = original
	check(collectionOutputLimitCheck, nil)
	a.OutputLimit, a.Disposition, a.AdditionalTurns = &proof, RecoveryResumeCollection, turns
	return true
}

func validCollectionOutputLimitRecovery(a *ResultCollectionRecoveryAssessment) bool {
	proof := a.OutputLimit
	turns, ok := outputLimitRecoveryTurns(a.Checkpoint)
	return ok && a.ValidatorRevision >= resultRecoveryOutputLimitRevision && a.Disposition == RecoveryResumeCollection &&
		a.AdditionalTurns == turns && a.OriginalReason == a.Checkpoint.FailureReason &&
		proof.OriginalMaxOutputTokens > 0 && a.MaxOutputTokens > proof.OriginalMaxOutputTokens &&
		proof.ReservationEventID != "" && proof.ResponseEventID != "" && proof.ReservationEventID != proof.ResponseEventID
}

// A grant can survive an interruption before reservation. The reservation
// advances both the revision and turn counter, so it cannot reuse this grant.
func pendingCollectionOutputLimitGrant(receipt *ExecutionReceipt, grant ResultRepairGrant) bool {
	cp, recovery := receipt.ResultCollection, grant.Recovery
	if cp == nil || recovery == nil || recovery.OutputLimit == nil || recovery.Checkpoint == nil ||
		cp.State != ResultCollectionBlocked || cp.TurnsUsed != grant.AfterAttempts || cp.TurnsUsed >= cp.TurnLimit ||
		cp.Revision != recovery.Checkpoint.Revision+1 || cp.FailureReason != recovery.OriginalReason ||
		!sameCollectionResponse(cp, recovery.Checkpoint) || !sameCanonicalEvidence(cp.ObservedUsage, recovery.Checkpoint.ObservedUsage) {
		return false
	}
	return grant.RunID != "" && grant.BranchID == cp.BranchID && grant.TranscriptRef == receipt.TranscriptRef &&
		validateStoredRecoveryGrant(grant, cp) == nil
}

// HasPendingCollectionOutputRepair reports whether an interrupted task owns an
// authorized collector turn that was not reserved before the process stopped.
func HasPendingCollectionOutputRepair(item *TodoItem) bool {
	return pendingCollectionOutputRepair(item) != nil
}

func pendingCollectionOutputRepair(item *TodoItem) *ResultRepairGrant {
	if item == nil || item.Status != TaskProtocolIncomplete || currentResultCollection(item) == nil {
		return nil
	}
	for _, grant := range slices.Backward(collectionRepairGrants(item.ExecutionReceipt)) {
		if pendingCollectionOutputLimitGrant(item.ExecutionReceipt, grant) {
			return new(grant)
		}
	}
	return nil
}

func (c *Coordinator) validatePendingCollectionOutputRepair(ctx context.Context, item *TodoItem, grant *ResultRepairGrant) error {
	cp := currentResultCollection(item)
	if cp == nil || grant == nil || cp.BranchID != c.activeBranchID() || !pendingCollectionOutputLimitGrant(item.ExecutionReceipt, *grant) {
		return errResultCollectionStale
	}
	limit, _ := ctx.Value(resultRepairMaxOutputKey{}).(int)
	model, _ := ctx.Value(resultRepairModelKey{}).(string)
	if limit != 0 && limit != grant.Recovery.MaxOutputTokens || model != "" || len(selectedAcceptedReferences(ctx)) > 0 {
		return fmt.Errorf("pending collection repair requires its authorized output limit and original target")
	}
	if err := validateCollectionRecoveryScope(item, item.ExecutionReceipt, cp); err != nil {
		return err
	}
	if _, err := c.loadCollectionWork(ctx, item, cp); err != nil {
		return err
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	if err != nil || request.ResponseChannel != agent.CollectorResponseTextJSON || frozenCollectionOutputLimit(request) != grant.Recovery.OutputLimit.OriginalMaxOutputTokens {
		return errResultCollectionStale
	}
	_, err = c.readCollectionBlobRecord(ctx, cp, "response", cp.Response)
	return err
}
