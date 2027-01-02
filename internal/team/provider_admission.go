package team

import (
	"context"
	"fmt"
	"strings"

	"charm.land/fantasy"

	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
	"github.com/kjelly/hufu/internal/media"
	"github.com/kjelly/hufu/internal/tools"
)

// providerRequestAdmission is the team-owned policy adapter for the agent
// package's provider wrapper. It applies one capacity rule to workers,
// direct agents, repairs, extra models, and sidecars.
type providerRequestAdmission struct {
	c *Coordinator
}

var (
	_ agent.RequestAdmission            = providerRequestAdmission{}
	_ agent.InvocationLimiter           = providerRequestAdmission{}
	_ agent.ProviderInvocationCommitter = providerRequestAdmission{}
	_ agent.ProviderInvocationSettler   = providerRequestAdmission{}
)

func (c *Coordinator) providerAdmission() agent.RequestAdmission {
	if c == nil {
		return nil
	}
	return providerRequestAdmission{c: c}
}

func (a providerRequestAdmission) AdmitProviderRequest(ctx context.Context, request agent.ProviderRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Every media-bearing request must independently prove its canonical
	// worker lease, frozen destination, supported capabilities and full input.
	if providerRequestHasMedia(request) {
		messages, err := providerMediaMessages(request)
		if err != nil {
			return err
		}
		if _, err := agent.ValidatePersistentMessages(messages); err != nil {
			return err
		}
		if a.c == nil {
			return media.Reject(media.AccessDenied, "native media request has no runtime owner")
		}
		metadata, err := a.c.resolveProviderReferenceMetadata(ctx, request)
		if err != nil {
			return err
		}
		if !metadata {
			if _, err := a.c.resolveNativeProviderMedia(ctx, request); err != nil {
				return err
			}
		}
		ctx = withNativeProviderCounter(ctx, a.c)
	}
	return admitProviderRequestCapacity(ctx, request)
}

func admitProviderRequestCapacity(ctx context.Context, request agent.ProviderRequest) error {
	if err := requireInvocationBinding(ctx); err != nil {
		return err
	}
	if bound := request.AdmissionContext; bound.IsBound() && bound.ModelID != "" && bound.ModelID != request.ModelID {
		return fmt.Errorf("provider admission context model %q does not match request model %q", bound.ModelID, request.ModelID)
	}
	spec := modelContextSpecForProviderRequest(request)
	if spec.IsEstimated && spec.ContextWindow <= 0 {
		return &ContextWindowMetadataUnavailableError{ModelID: request.ModelID}
	}
	if spec.ContextWindow <= 0 {
		return &ContextWindowMetadataUnavailableError{ModelID: request.ModelID}
	}

	requestTokens, err := defaultCounter.CountProviderRequest(ctx, request.ModelID, request)
	if err != nil {
		return fmt.Errorf("count provider request for %q: %w", request.ModelID, err)
	}
	reserve := providerRequestOutputReservation(request)
	margin := spec.SafetyMarginTokens
	available := spec.ContextWindow - reserve - margin
	if available < 0 {
		available = 0
	}
	if requestTokens > available {
		return &CannotFitError{
			ModelID:       request.ModelID,
			RequestTokens: requestTokens,
			Available:     available,
			ProvenNoSend:  true,
		}
	}
	return nil
}

// AcquireProviderInvocation implements the optional Coordinator-owned runtime
// boundary used by the agent package's admitted language-model wrapper. The
// wrapper calls this only after request admission and releases the returned
// slot when the underlying provider call returns.
func (a providerRequestAdmission) AcquireProviderInvocation(ctx context.Context, modelID string) (func(), error) {
	if a.c == nil {
		return nil, nil
	}
	leaveStep := func() {}
	if scope := structuredStepScopeFromContext(ctx); scope != nil {
		var err error
		leaveStep, err = scope.acquire(a.c)
		if err != nil {
			return nil, err
		}
	}
	ctx, leaveCapacity, err := tools.EnterCapacityTool(ctx)
	if err != nil {
		leaveStep()
		return nil, err
	}
	slot, err := acquireSem(ctx, a.c.providerSemaphore(modelID))
	if err != nil {
		leaveCapacity()
		leaveStep()
		return nil, err
	}
	return func() {
		slot.release()
		leaveCapacity()
		leaveStep()
	}, nil
}

// CommitProviderInvocation is the durable profile commit used by the agent
// package's universal provider wrapper. It consumes only the immutable,
// provider-bound projection carried by admission; no second profile lookup is
// permitted at this boundary.
func (a providerRequestAdmission) CommitProviderInvocation(ctx context.Context, request agent.ProviderRequest) error {
	if a.c == nil {
		return fmt.Errorf("provider profile commit coordinator is unavailable")
	}
	if err := tools.AdmitGuardModelCall(ctx); err != nil {
		return err
	}
	if !request.AdmissionContext.IsBound() {
		return fmt.Errorf("provider profile commit context is not provider-bound")
	}
	if scope := structuredStepScopeFromContext(ctx); scope != nil {
		if err := scope.preflight(ctx, a.c, request); err != nil {
			return err
		}
	}
	if err := a.c.validateInvocationProtocol(request); err != nil {
		return err
	}
	if request.InvocationID == "" {
		return fmt.Errorf("provider profile commit invocation ID is empty")
	}
	if request.AdmissionContext.ProfileTelemetryJSON == "" {
		return fmt.Errorf("provider profile commit projection is unavailable")
	}
	metadata, err := a.c.resolveProviderReferenceMetadata(ctx, request)
	if err != nil {
		return err
	}
	projection, err := providerInvocationProfileProjection(request)
	if err != nil {
		return err
	}
	profileEvent, err := a.c.commitModelProfileResolvedEvent(ctx, projection)
	if err != nil {
		return err
	}
	if providerRequestHasMedia(request) {
		ctx = withNativeProviderCounter(ctx, a.c)
		// Media permission is durable before cost reservation and transport.
		// A media append failure therefore cannot strand a cost reservation;
		// a later cost denial still leaves an admission record, not execution.
		if !metadata {
			if err := a.c.commitMediaProviderAdmission(ctx, request); err != nil {
				return err
			}
		}
	}
	if err := a.c.recordToolModelInputs(ctx, request); err != nil {
		return err
	}
	if step, _ := ctx.Value(tokenStepKey{}).(*tokenStepAdmission); step != nil {
		if err := step.beginInvocation(ctx, a.c, request.InvocationID); err != nil {
			return err
		}
	}
	if a.c.costManager == nil {
		return a.c.commitProviderStep(ctx, request, profileEvent)
	}
	requestTokens, err := defaultCounter.CountProviderRequest(ctx, request.ModelID, request)
	if err != nil {
		return fmt.Errorf("count provider request for cost reservation %q: %w", request.ModelID, err)
	}
	identity, err := a.c.providerCostIdentity(ctx, request.InvocationID)
	if err != nil {
		return err
	}
	if projection.ExecutionTarget == "" {
		return fmt.Errorf("provider invocation has no provable execution target for cost admission")
	}
	validatedTarget, err := a.c.resolveCanonicalTaskTarget(projection.ExecutionTarget, "")
	if err != nil {
		return fmt.Errorf("validate bound cost execution target: %w", err)
	}
	_, err = a.c.costManager.Reserve(ctx, a.c.EventJournal(), CostReservationRequest{
		Identity: identity, ExecutionTarget: validatedTarget.String(),
		EstimatedInputTokens: int64(requestTokens), ReservedOutputTokens: int64(providerRequestOutputReservation(request)),
	})
	if err != nil {
		return err
	}
	return a.c.commitProviderStep(ctx, request, profileEvent)
}

// SettleProviderInvocation records terminal accounting without changing the
// already-produced provider result. CostManager latches persistence failures
// so subsequent reservations fail closed.
func (a providerRequestAdmission) SettleProviderInvocation(ctx context.Context, request agent.ProviderRequest, result agent.ProviderInvocationResult) {
	if a.c == nil || request.InvocationID == "" {
		return
	}
	if reservation, _ := agent.ProviderAdmissionAttemptFromContext(ctx).TakeReservation().(providerTPMReservation); reservation.entryID != 0 {
		if total, _, estimated := providerTokenCharge(result, reservation.estimate); !estimated {
			a.c.providerQuota().SettleTPM(reservation.providerKey, reservation.entryID, total)
		}
	}
	if step, _ := ctx.Value(tokenStepKey{}).(*tokenStepAdmission); step != nil {
		a.c.recordProviderInvocationSettlement(ctx, request, result)
		step.settleInvocation(ctx, a.c, request.InvocationID, result)
	} else {
		defer a.c.recordProviderInvocationSettlement(ctx, request, result)
	}
	observeOutputLimit(ctx, result)
	settleToolModelInputs(ctx, request, result)

	if scope := structuredStepScopeFromContext(ctx); scope != nil {
		scope.observe(ctx, a.c, request, result)
	}
	if a.c.costManager == nil {
		tools.SettleGuardModelCall(ctx, nil)
		return
	}
	var usage *cost.TokenUsage
	if result.Usage != nil {
		usage = &cost.TokenUsage{
			InputTokens: result.Usage.InputTokens, CacheReadTokens: result.Usage.CacheReadTokens,
			CacheCreationTokens: result.Usage.CacheCreationTokens, OutputTokens: result.Usage.OutputTokens,
			TotalTokens: result.Usage.TotalTokens,
		}
	}
	settled, err := a.c.costManager.Settle(ctx, a.c.EventJournal(), CostSettlementRequest{
		RunID: strings.TrimSpace(a.c.executionRunID), ProviderInvocationID: request.InvocationID,
		Usage: usage, UsageReported: result.UsageReported, Outcome: cost.Outcome(result.Outcome),
	})
	if err != nil {
		settled.FinalMicros = nil
	}
	tools.SettleGuardModelCall(ctx, settled.FinalMicros)
}

func providerRequestOutputReservation(request agent.ProviderRequest) int {
	reserve := request.AdmissionContext.MaxOutputTokens
	if request.Call != nil && request.Call.MaxOutputTokens != nil && *request.Call.MaxOutputTokens > 0 {
		reserve = int(*request.Call.MaxOutputTokens)
	}
	if request.ObjectCall != nil && request.ObjectCall.MaxOutputTokens != nil && *request.ObjectCall.MaxOutputTokens > 0 {
		reserve = int(*request.ObjectCall.MaxOutputTokens)
	}
	return reserve
}

func modelContextSpecForProviderRequest(request agent.ProviderRequest) ModelContextSpec {
	bound := request.AdmissionContext
	if bound.IsBound() {
		return ModelContextSpec{
			ModelID:             request.ModelID,
			ContextWindow:       bound.ContextWindow,
			ContextWindowSource: bound.ContextWindowSource,
			MaxOutputTokens:     bound.MaxOutputTokens,
			SafetyMarginTokens:  bound.SafetyMarginTokens,
			Estimator:           bound.Estimator,
			IsEstimated:         bound.IsEstimated,
		}
	}
	return globalRegistry.GetSpec(request.ModelID)
}

// providerCallFromContextRequest builds the exact input shape used by the
// shared admission counter for coordinator preflight and stream admission.
func providerCallFromContextRequest(modelID, system, prompt string, messages []fantasy.Message, tools []fantasy.AgentTool) agent.ProviderRequest {
	request := agent.ProviderRequest{ModelID: modelID, Messages: cloneMessages(messages), Tools: tools}
	if system != "" {
		request.Messages = replaceOrPrependSystem(request.Messages, system)
	}
	if prompt != "" && !hasExactUserMessage(request.Messages, prompt) {
		request.Messages = append(request.Messages, fantasy.NewUserMessage(prompt))
	}
	return request
}

func replaceOrPrependSystem(messages []fantasy.Message, system string) []fantasy.Message {
	for i := range messages {
		if messages[i].Role == fantasy.MessageRoleSystem {
			updated := cloneMessages(messages)
			updated[i] = fantasy.NewSystemMessage(system)
			return updated
		}
	}
	return append([]fantasy.Message{fantasy.NewSystemMessage(system)}, messages...)
}
