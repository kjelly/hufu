package team

import (
	"context"
	"fmt"
	"sync"

	"github.com/kjelly/hufu/internal/agent"
	hulog "github.com/kjelly/hufu/internal/log"
)

// tokenStepReservation is held from PrepareStep until the corresponding
// provider stream reports its usage. Reservations keep concurrently admitted
// model steps from all observing the same remaining budget and starting more
// work than the run can safely absorb.
type tokenStepReservation struct {
	eventID string
	amount  int64
	settled bool
	// hold marks a DAG dispatch hold: a launch-time estimate of a worker's
	// first model step, released or taken over by that step.
	hold bool
}

type tokenStepKey struct{}

type tokenStepAdmission struct {
	mu             sync.Mutex
	estimate       int64
	invocationID   string
	charged        int64
	outputFailure  *coordinatorStreamFailure
	reservation    tokenStepReservation
	requestTokens  int64
	tpmProviderKey string
	tpmEntryID     uint64
}

func (s *tokenStepAdmission) currentEstimate() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.estimate
}

func (s *tokenStepAdmission) setTPMEntry(providerKey string, entryID uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tpmProviderKey = providerKey
	s.tpmEntryID = entryID
}

// tpmEntry reports the step's current shared TPM reservation without consuming
// it, so a queued invocation can re-anchor that reservation at its provider
// slot before transport.
func (s *tokenStepAdmission) tpmEntry() (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tpmProviderKey, s.tpmEntryID
}

func (s *tokenStepAdmission) takeTPMEntry() (string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key, id := s.tpmProviderKey, s.tpmEntryID
	s.tpmProviderKey = ""
	s.tpmEntryID = 0
	return key, id
}

func (c *Coordinator) reserveTokenStep(amount int64) (tokenStepReservation, error) {
	owner := c.tokenBudgetRoot()
	if owner == nil || amount <= 0 {
		return tokenStepReservation{}, nil
	}
	return owner.reserve(amount)
}

// commitTokenStep releases the admission reservation and charges exactly the
// provider-reported TotalTokens once. A zero total uses the caller's bounded
// fallback estimate for providers that omit usage.
func (c *Coordinator) commitTokenStep(reservation *tokenStepReservation, total int64) bool {
	if reservation == nil {
		return false
	}
	owner := c.tokenBudgetRoot()
	if owner == nil {
		if reservation.settled {
			return false
		}
		reservation.amount = 0
		reservation.settled = true
		return true
	}
	return owner.commit(reservation, total)
}

func (c *Coordinator) releaseTokenStep(reservation *tokenStepReservation) {
	c.commitTokenStep(reservation, 0)
}

// A prepared step can be retried inside the provider wrapper. Each subsequent
// transport needs fresh admission, even though Fantasy hasn't prepared another
// step. A rejected commit is released by stream reconciliation.
func (s *tokenStepAdmission) beginInvocation(ctx context.Context, c *Coordinator, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invocationID != "" {
		if !s.reservation.settled {
			return fmt.Errorf("token step already has an active provider invocation")
		}
		if err := s.outputFailure.failure(); err != nil {
			return err
		}
		// A resend is still the same dispatched work item. Reuse the step
		// context so its priority cannot borrow the required-review reserve.
		reservation, err := c.reserveTokenStepFor(ctx, s.estimate)
		if err != nil {
			return err
		}
		s.reservation = reservation
	}
	s.invocationID = id
	return nil
}

// Provider totals already include cache and reasoning. When only disjoint
// components are available, reasoning is part of output.
func providerTokenCharge(result agent.ProviderInvocationResult, estimate int64) (total, output int64, estimated bool) {
	u := result.Usage
	if u != nil && u.InputTokens >= 0 && u.OutputTokens >= 0 && u.CacheReadTokens >= 0 && u.CacheCreationTokens >= 0 && u.TotalTokens >= 0 {
		sum := u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheCreationTokens
		if u.TotalTokens > 0 && u.TotalTokens >= sum {
			return u.TotalTokens, u.OutputTokens, false
		}
		if u.TotalTokens == 0 {
			if sum > 0 || result.UsageReported && *u == (agent.ProviderInvocationUsage{}) {
				return sum, u.OutputTokens, false
			}
		}
	}
	return estimate, 0, true
}

func (s *tokenStepAdmission) settleInvocation(ctx context.Context, c *Coordinator, id string, result agent.ProviderInvocationResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.invocationID != id {
		return
	}
	total, output, estimated := providerTokenCharge(result, s.estimate)
	if !c.tokenBudgetRoot().commitProviderTokens(&s.reservation, total, s.estimate, estimated) {
		return
	}
	s.charged += total
	attempt, _ := ctx.Value(attemptBudgetKey{}).(*attemptBudget)
	if estimated {
		// reserveContext already charged input growth. Retain the output
		// allowance when committed work has no reliable usage.
		output = max(0, s.estimate-s.requestTokens)
	}
	s.outputFailure.record(attempt.chargeOutput(output))
	if estimated || total > s.estimate {
		hulog.Printf("provider token settlement invocation=%s reserved=%d charged=%d delta=%+d estimated=%t\n", id, s.estimate, total, total-s.estimate, estimated)
	}
}

// The SDK can yield a finish part before the provider wrapper has finalized
// transport telemetry. Only unwrapped agents use SDK callbacks as settlement.
func (s *tokenStepAdmission) settleFallback(c *Coordinator, total int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invocationID == "" && c.commitTokenStep(&s.reservation, total)
}

func (s *tokenStepAdmission) awaitingFallback() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invocationID == "" && !s.reservation.settled
}

func (s *tokenStepAdmission) reconcile(c *Coordinator) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	c.releaseTokenStep(&s.reservation)
	return s.charged
}
