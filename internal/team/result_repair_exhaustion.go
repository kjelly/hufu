package team

import (
	"context"
	"sync/atomic"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/execution"
)

// A worker can have multiple provider steps. Only its last settlement and
// the corresponding last SDK step may establish a silent output limit.
type outputLimitKey struct{}
type outputLimitObservation struct{ last atomic.Uint32 }

const (
	noEmptyLimit uint32 = iota
	emptyLimit
	reasoningOnlyLimit
)

func (o *outputLimitObservation) bind(ctx context.Context) context.Context {
	return context.WithValue(ctx, outputLimitKey{}, o)
}

func observeOutputLimit(ctx context.Context, result agent.ProviderInvocationResult) {
	o, _ := ctx.Value(outputLimitKey{}).(*outputLimitObservation)
	if o == nil {
		return
	}
	s := result.StreamDiagnostics
	state := noEmptyLimit
	if result.Outcome == agent.ProviderInvocationSuccess && result.FinishReason == fantasy.FinishReasonLength &&
		s != nil && s.WireEvents > 0 && s.WireDone && s.WireLength && s.WireUnparsed == 0 && s.WireErrors == 0 &&
		s.WireTextBytes == 0 && s.WireToolFragments == 0 && s.WireArgumentBytes == 0 &&
		s.SDKTextBytes == 0 && s.SDKToolCalls == 0 && s.SDKArgumentBytes == 0 {
		state = emptyLimit
		if s.WireReasoningBytes > 0 && s.SDKReasoningBytes > 0 {
			state = reasoningOnlyLimit
		}
	}
	o.last.Store(state)
}

func (o *outputLimitObservation) confirmed(steps []fantasy.StepResult) bool {
	return o.confirmedLimit(steps) != noEmptyLimit
}

func (o *outputLimitObservation) confirmedLimit(steps []fantasy.StepResult) uint32 {
	state := o.last.Load()
	if state == noEmptyLimit || len(steps) == 0 {
		return noEmptyLimit
	}
	d := protocolRepairGenerationDiagnostic(steps[len(steps)-1:])
	if d.FinishReason != "length" || d.ToolCalls != 0 || d.TextBytes != 0 {
		return noEmptyLimit
	}
	return state
}

const (
	stopEmptyLimit   = "stop_repeated_empty_length"
	switchEmptyLimit = "fallback_repeated_empty_length"
)

// The configured selector does not create a route. Both snapshots must
// authorize this particular use as well as the model itself.
func admittedAutomaticRepair(frozen, current *ExecutionPolicySnapshot, original execution.ExecutionTarget) (execution.ExecutionTarget, bool) {
	if frozen == nil || current == nil || original.IsZero() || frozen.ResultRepairFallbackModel == "" ||
		frozen.ResultRepairFallbackModel != current.ResultRepairFallbackModel {
		return execution.ExecutionTarget{}, false
	}
	target, err := admittedResultRepairTarget(frozen, current, frozen.ResultRepairFallbackModel)
	if err != nil || target == original {
		return execution.ExecutionTarget{}, false
	}
	return target, true
}

func (c *Coordinator) automaticRepairTarget(original execution.ExecutionTarget) (execution.ExecutionTarget, bool) {
	if c.executionPolicy == nil || c.executionPolicy.snapshot == nil || c.executionPolicy.snapshot.ResultRepairFallbackModel == "" {
		return execution.ExecutionTarget{}, false
	}
	frozen, err := c.canonicalExecutionPolicySnapshot()
	if err != nil {
		return execution.ExecutionTarget{}, false
	}
	return admittedAutomaticRepair(frozen, c.executionPolicy.snapshot, original)
}

// Only a first result-only attempt backed by an observed worker limit
// can select an automatic fallback. Operator grants are never retargeted.
func (c *Coordinator) emptyLimitDecision(receipt *ExecutionReceipt, first RepairAttemptProvenance, original execution.ExecutionTarget) (string, execution.ExecutionTarget) {
	if receipt == nil || !receipt.WorkEmptyOutputLimit || receipt.WorkSubmissionFailure == RepairFailureInvalidSchema ||
		len(collectionRepairGrants(receipt)) != 0 || first.Attempt != 1 || first.Success || !first.EmptyOutputLimit || first.FailureReason != RepairFailureNoToolCall {
		return "", execution.ExecutionTarget{}
	}
	if target, ok := c.automaticRepairTarget(original); ok {
		return switchEmptyLimit, target
	}
	return stopEmptyLimit, execution.ExecutionTarget{}
}

// Spend the final slot before dispatch. A restart after reservation must
// never issue another fallback. Explicit operator grants keep their own bound.
func (c *Coordinator) reserveEmptyLimitFallback(item *TodoItem, name, model string, history []RepairAttemptProvenance) error {
	pending := append([]RepairAttemptProvenance{history[0]}, RepairAttemptProvenance{
		Attempt: 2, InvocationRunID: c.executionRunID, Model: model, FailureReason: repairFailurePreparation, FallbackReserved: true,
	})
	return c.checkpointProtocolRepairAttempt(item, name, "", pending, nil, false, repairFailurePreparation, nil)
}
