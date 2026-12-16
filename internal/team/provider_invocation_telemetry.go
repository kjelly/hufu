package team

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"time"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	hulog "github.com/kjelly/hufu/internal/log"
)

// ProviderInvocationSettlement contains the terminal metadata of one provider
// call. It is independent of cost tracking and never contains model text.
type ProviderInvocationSettlement struct {
	StreamDiagnostics *agent.StreamDiagnostics        `json:"stream_diagnostics,omitempty"`
	InvocationID      string                          `json:"invocation_id"`
	Outcome           agent.ProviderInvocationOutcome `json:"outcome"`
	FinishReason      fantasy.FinishReason            `json:"finish_reason,omitempty"`
	Usage             *agent.ProviderInvocationUsage  `json:"usage,omitempty"`
}

func (c *Coordinator) recordProviderInvocationSettlement(ctx context.Context, request agent.ProviderRequest, result agent.ProviderInvocationResult) {
	if !c.hasDurableEventJournal() {
		return
	}
	identity, err := c.providerCostIdentity(ctx, request.InvocationID)
	if err != nil {
		return
	}
	finish := result.FinishReason
	if finish != "" && !validProviderFinishReason(finish) {
		finish = fantasy.FinishReasonOther
	}
	payload := ProviderInvocationSettlement{InvocationID: request.InvocationID, Outcome: result.Outcome, FinishReason: finish, StreamDiagnostics: result.StreamDiagnostics}
	if usage := result.Usage; usage != nil && (result.UsageReported || *usage != (agent.ProviderInvocationUsage{})) {
		payload.Usage = usage
	}
	body, err := json.Marshal(payload)
	if err != nil {
		hulog.Printf("encode provider invocation settlement: %v", err)
		return
	}
	// Cancellation terminates the provider call but should leave its outcome
	// available for diagnosis. Bound the observational write separately.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	event := RunEvent{
		Type: string(EventProviderInvocationSettled), RunID: identity.RunID, TaskID: identity.TaskID,
		Attempt: identity.OccurrenceAttempt, Actor: identity.Agent, Payload: body,
		IdempotencyKey: "provider-invocation-settled:" + identity.ProviderInvocationID,
	}
	journal := c.EventJournal()
	if bounded, ok := journal.(interface {
		appendBounded(context.Context, RunEvent) (RunEvent, error)
	}); ok {
		_, err = bounded.appendBounded(writeCtx, event)
	} else {
		_, err = journal.Append(writeCtx, event)
	}
	if err != nil {
		hulog.Printf("persist provider invocation settlement: %v", err)
	}
}

func validProviderFinishReason(finish fantasy.FinishReason) bool {
	switch finish {
	case fantasy.FinishReasonStop, fantasy.FinishReasonLength, fantasy.FinishReasonContentFilter,
		fantasy.FinishReasonToolCalls, fantasy.FinishReasonError, fantasy.FinishReasonOther, fantasy.FinishReasonUnknown:
		return true
	default:
		return false
	}
}

func decodeProviderInvocationSettlement(event RunEvent) (ProviderInvocationSettlement, error) {
	var payload ProviderInvocationSettlement
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		return payload, fmt.Errorf("decode provider invocation settlement: %w", err)
	}
	if payload.InvocationID == "" || payload.FinishReason != "" && !validProviderFinishReason(payload.FinishReason) {
		return payload, fmt.Errorf("invalid provider invocation settlement identity or finish reason")
	}
	switch payload.Outcome {
	case agent.ProviderInvocationSuccess, agent.ProviderInvocationProviderError, agent.ProviderInvocationCancelled, agent.ProviderInvocationStreamAbandoned:
		return payload, nil
	default:
		return payload, fmt.Errorf("invalid provider invocation outcome")
	}
}
