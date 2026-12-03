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
			effectiveBranchID(event.BranchID) != cp.BranchID || event.Attempt != cp.Attempt {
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
		if old.State == ResultCollectionInFlight && event.RunID == cp.InvocationRunID && reserved == nil {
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

// A provider default, a recovery-ineligible scope or an earlier grant cannot
// use the higher-limit correction, so those responses keep ordinary handling.
func (c *Coordinator) collectionOutputLimitRecoverable(ctx context.Context, cp *ResultCollectionCheckpoint, response *resultCollectionBlob) bool {
	item := c.todoItemByID(cp.TaskID)
	receipt := collectionReceipt(item, cp)
	if item == nil || receipt == nil || response.ResponseRedacted || cp.TurnLimit != resultCollectionDefaultTurns ||
		cp.LegacySubmission != nil || cp.ContractUpgrade != nil || cp.FanoutLeaf || item.WorkerWorkspace.isolated() ||
		receipt.ExecutionWorldID != "" || len(item.ExecutionTopology) > 1 || len(collectionRepairGrants(receipt)) != 0 {
		return false
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	if err != nil || request.ResponseChannel != agent.CollectorResponseTextJSON {
		return false
	}
	limit := frozenCollectionOutputLimit(request)
	return limit > 0 && limit < maxResultRepairOutputTokens
}

func frozenCollectionOutputLimit(request frozenCollectionRequest) int {
	limit, err := strconv.Atoi(request.Generation.MaxTokens)
	if err != nil {
		limit, _ = strconv.Atoi(request.TeamGeneration.MaxTokens)
	}
	return limit
}

func outputLimitRecoveryTurns(cp *ResultCollectionCheckpoint) (int, bool) {
	if cp.State != ResultCollectionBlocked || cp.TurnLimit != resultCollectionDefaultTurns || cp.Response == nil ||
		cp.Prepared != nil || cp.LegacySubmission != nil || cp.ContractUpgrade != nil {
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

// An exact durable grant can be continued across invocations. A reservation
// consumes its turn before the provider call, including if no response survives.
func collectionOutputLimitGrant(receipt *ExecutionReceipt, cp *ResultCollectionCheckpoint) *ResultRepairGrant {
	grants := collectionRepairGrants(receipt)
	if len(grants) != 1 {
		return nil
	}
	grant := grants[0]
	recovery := grant.Recovery
	if recovery == nil || recovery.OutputLimit == nil || recovery.Checkpoint == nil || grant.BranchID != cp.BranchID ||
		cp.TurnLimit != grant.AfterAttempts+1 || cp.Work != recovery.Checkpoint.Work {
		return nil
	}
	original := recovery.Checkpoint
	switch cp.State {
	case ResultCollectionBlocked:
		if cp.TurnsUsed != grant.AfterAttempts || cp.Revision != original.Revision+1 ||
			cp.FailureReason != original.FailureReason || !sameCollectionResponse(cp, original) {
			return nil
		}
	case ResultCollectionInFlight, ResultCollectionReceived, ResultCollectionPrepared, ResultCollectionCommitted:
		if cp.TurnsUsed != cp.TurnLimit || cp.Revision <= original.Revision+1 || cp.InvocationID == original.InvocationID {
			return nil
		}
	default:
		return nil
	}
	return &grant
}

func pendingCollectionOutputLimitGrant(receipt *ExecutionReceipt, cp *ResultCollectionCheckpoint) bool {
	return cp.State == ResultCollectionBlocked && collectionOutputLimitGrant(receipt, cp) != nil
}

// CollectionOutputRepairLimit identifies an interrupted, already authorized
// collector correction. The runtime verifies its complete evidence before use.
func CollectionOutputRepairLimit(item *TodoItem) int {
	cp := currentResultCollection(item)
	if cp != nil && (item.Status == TaskProtocolIncomplete || item.Status == TaskVerifying) {
		if grant := collectionOutputLimitGrant(item.ExecutionReceipt, cp); grant != nil {
			return grant.Recovery.MaxOutputTokens
		}
	}
	return 0
}

func selectsCollectionOutputRepair(ctx context.Context, taskID string, limit int) bool {
	selected, _ := ctx.Value(resultOnlyRepairKey{}).(string)
	maxTokens, _ := ctx.Value(resultRepairMaxOutputKey{}).(int)
	model, _ := ctx.Value(resultRepairModelKey{}).(string)
	return limit > 0 && selected == taskID && maxTokens == limit && model == "" && len(selectedAcceptedReferences(ctx)) == 0
}

func (c *Coordinator) validateCollectionOutputRepairContinuation(ctx context.Context, item *TodoItem) error {
	if item == nil || !selectsCollectionOutputRepair(ctx, item.ID, CollectionOutputRepairLimit(item)) {
		return fmt.Errorf("resume the authorized collector correction with its original output limit and target")
	}
	cp := currentResultCollection(item)
	grant := collectionOutputLimitGrant(item.ExecutionReceipt, cp)
	if err := validateStoredRecoveryGrant(*grant, cp); err != nil {
		return err
	}
	work, err := c.loadCollectionWork(ctx, item, cp)
	if err != nil {
		return err
	}
	ctx, err = c.collectionReadContext(ctx, item, cp, work)
	if err != nil {
		return err
	}
	request, err := c.collectionRestorationRequest(ctx, cp)
	if err != nil {
		return err
	}
	if cp.State != ResultCollectionBlocked && request.Generation.MaxTokens != strconv.Itoa(grant.Recovery.MaxOutputTokens) {
		return errResultCollectionStale
	}
	if cp.State == ResultCollectionInFlight {
		returned, err := c.readReturnedCollectionResponse(cp)
		if err == nil && returned == nil {
			return fmt.Errorf("collector correction already reserved its only turn and has no durable response")
		}
		return err
	}
	_, err = c.readCollectionBlobRecord(ctx, cp, "response", cp.Response)
	return err
}

func validCollectionOutputLimitRecovery(a *ResultCollectionRecoveryAssessment) bool {
	proof := a.OutputLimit
	turns, ok := outputLimitRecoveryTurns(a.Checkpoint)
	return ok && a.ValidatorRevision >= resultRecoveryOutputLimitRevision && a.Disposition == RecoveryResumeCollection &&
		a.AdditionalTurns == turns && a.OriginalReason == a.Checkpoint.FailureReason &&
		proof.OriginalMaxOutputTokens > 0 && a.MaxOutputTokens > proof.OriginalMaxOutputTokens &&
		proof.ReservationEventID != "" && proof.ResponseEventID != "" && proof.ReservationEventID != proof.ResponseEventID
}
