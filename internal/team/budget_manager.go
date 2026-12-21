package team

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kjelly/hufu/internal/waitbudget"
)

// Budget ownership for the decision-aware runtime
// (docs/architecture/decision-runtime.md §29, Phase 0.5).
//
// budgetLedger is the single owner of the run's resource counters. Nothing else
// increments or decrements them: StopPolicy, diagnosis, plan revision and the
// decision engine all read through this type. The ledger is embedded in
// Coordinator so the run-wide ledger reached through tokenBudgetRoot stays the
// one that every caller mutates, and so existing field references keep
// resolving to the same storage.

// BudgetLimits are the configured caps. Zero means unlimited, matching the
// long-standing convention of TeamConfig.MaxWallClock / MaxTotalTokens.
type BudgetLimits struct {
	MaxWallClock time.Duration // Run duration excluding explicit runtime idle.
	MaxTokens    int64
}

// BudgetManager is the read/interpret surface over the run's resource ledger.
// StopPolicy interprets whether observed state permits continuation; it never
// duplicates accounting (spec §29).
type BudgetManager interface {
	// TokensUsed returns cumulative LLM tokens charged to the run.
	TokensUsed() int64
	// Reserved returns tokens admitted for in-flight steps but not yet settled.
	Reserved() int64
	// Limits returns the configured caps (0 = unlimited).
	Limits() BudgetLimits
	// Exceeded reports whether any configured budget is exhausted, with a
	// human-readable reason. elapsed is supplied by the caller because the
	// ledger owns counters, not the session's start time. elapsed excludes the
	// run's explicit runtime idle intervals.
	Exceeded(elapsed time.Duration) (bool, string)
	// Snapshot returns a durable view for events and diagnostics. Attempt and
	// diagnostic-task fields are owned by the caller, not the ledger.
	Snapshot(elapsed time.Duration) BudgetSnapshot
}

// budgetLedger holds the counters. Field names are unchanged from when they
// lived directly on Coordinator so promotion keeps every existing reference,
// including tests, resolving to this one storage.
type budgetLedger struct {
	runIdle           waitbudget.RunIdleClock
	maxWallClock      time.Duration // 0 = unlimited
	tokenBudget       int64         // 0 = unlimited; cumulative LLM tokens
	tokensUsed        atomic.Int64
	tokenBudgetMu     sync.Mutex
	tokenReservations int64
	// tokenWait is closed by the next ledger change that can free capacity.
	// Waiters capture it under tokenBudgetMu, so a change cannot slip between
	// their failed attempt and their sleep.
	tokenWait chan struct{}
}

// runBudgetElapsed is the single elapsed-duration view used by run admission,
// provider recovery deadlines and plan revision. Runtime idle is shared across
// concurrent workers and extra models through the run's budget owner.
func (c *Coordinator) runBudgetElapsed() time.Duration {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return 0
	}
	return max(0, time.Since(owner.sessionTime)-owner.runIdle.Elapsed())
}

// Budget returns the run-wide ledger. Extra-model coordinators share the parent
// run's ledger, so callers always reach the single owner.
func (c *Coordinator) Budget() BudgetManager {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return nil
	}
	return &owner.budgetLedger
}

// setLimits applies configured caps. A non-positive value leaves the existing
// cap untouched, preserving SetBudget's long-standing behavior.
func (l *budgetLedger) setLimits(maxWallClockSeconds, maxTotalTokens int64) {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	changed := false
	if maxWallClockSeconds > 0 {
		l.maxWallClock = time.Duration(maxWallClockSeconds) * time.Second
		changed = true
	}
	if maxTotalTokens > 0 {
		l.tokenBudget = maxTotalTokens
		changed = true
	}
	if changed {
		l.notifyTokenWaitersLocked()
	}
}

// TokensUsed implements BudgetManager.
func (l *budgetLedger) TokensUsed() int64 { return l.tokensUsed.Load() }

// Reserved implements BudgetManager.
func (l *budgetLedger) Reserved() int64 {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.tokenReservations
}

// Limits implements BudgetManager.
func (l *budgetLedger) Limits() BudgetLimits {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return BudgetLimits{MaxWallClock: l.maxWallClock, MaxTokens: l.tokenBudget}
}

// addTokens charges observed usage to the run.
func (l *budgetLedger) addTokens(total int64) {
	if total > 0 {
		l.tokensUsed.Add(total)
	}
}

// Exceeded implements BudgetManager.
func (l *budgetLedger) Exceeded(elapsed time.Duration) (bool, string) {
	l.tokenBudgetMu.Lock()
	maxWallClock := l.maxWallClock
	tokenBudget := l.tokenBudget
	reservations := l.tokenReservations
	l.tokenBudgetMu.Unlock()
	used := l.tokensUsed.Load()
	if maxWallClock > 0 && elapsed > maxWallClock {
		return true, fmt.Sprintf("wall-clock budget exceeded (%s > %s)", elapsed.Round(time.Second), maxWallClock)
	}
	if tokenBudget > 0 && used+reservations >= tokenBudget {
		return true, fmt.Sprintf("token budget exceeded (%d >= %d)", used+reservations, tokenBudget)
	}
	return false, ""
}

// Snapshot implements BudgetManager.
func (l *budgetLedger) Snapshot(elapsed time.Duration) BudgetSnapshot {
	limits := l.Limits()
	snapshot := BudgetSnapshot{MaxTokens: limits.MaxTokens, TokensUsed: l.tokensUsed.Load()}
	if limits.MaxWallClock > 0 {
		snapshot.MaxDurationSeconds = int64(limits.MaxWallClock / time.Second)
	}
	_ = elapsed
	return snapshot
}

// notifyTokenWaitersLocked wakes every waiter after the ledger changed. The
// caller holds tokenBudgetMu.
func (l *budgetLedger) notifyTokenWaitersLocked() {
	if l.tokenWait == nil {
		return
	}
	close(l.tokenWait)
	l.tokenWait = nil
}

// tokenWaitLocked returns the channel closed by the next ledger change. The
// caller holds tokenBudgetMu.
func (l *budgetLedger) tokenWaitLocked() <-chan struct{} {
	if l.tokenWait == nil {
		l.tokenWait = make(chan struct{})
	}
	return l.tokenWait
}

// reserve admits a step against the remaining budget. Reservations keep
// concurrently admitted model steps from all observing the same remaining
// budget and starting more work than the run can safely absorb.
func (l *budgetLedger) reserve(amount int64) (tokenStepReservation, error) {
	if amount <= 0 {
		return tokenStepReservation{}, nil
	}
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if l.tokenBudget <= 0 {
		return tokenStepReservation{}, nil
	}
	used := l.tokensUsed.Load()
	if used+l.tokenReservations+amount > l.tokenBudget {
		return tokenStepReservation{}, fmt.Errorf("token budget admission refused (%d requested, %d used, %d reserved, limit %d)", amount, used, l.tokenReservations, l.tokenBudget)
	}
	l.tokenReservations += amount
	l.notifyTokenWaitersLocked()
	return tokenStepReservation{amount: amount}, nil
}

// commit releases the admission reservation and charges exactly the
// provider-reported total once.
func (l *budgetLedger) commit(reservation *tokenStepReservation, total int64) bool {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if reservation.settled {
		return false
	}
	if reservation.amount > 0 {
		l.tokenReservations -= reservation.amount
		if l.tokenReservations < 0 {
			l.tokenReservations = 0
		}
	}
	reservation.amount = 0
	reservation.settled = true
	if total > 0 {
		l.tokensUsed.Add(total)
	}
	l.notifyTokenWaitersLocked()
	return true
}

// reserveDispatch admits one worker dispatch. Unlike a step reservation it
// must also leave the run below Exceeded's threshold, so a dispatch that is
// admitted can never make the run look exhausted to its own worker.
func (l *budgetLedger) reserveDispatch(amount int64) (tokenStepReservation, error) {
	if amount <= 0 {
		return tokenStepReservation{}, nil
	}
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if l.tokenBudget <= 0 {
		return tokenStepReservation{}, nil
	}
	used := l.tokensUsed.Load()
	if used+l.tokenReservations+amount >= l.tokenBudget {
		return tokenStepReservation{}, fmt.Errorf("dispatch token reservation refused (%d requested, %d used, %d reserved, limit %d)", amount, used, l.tokenReservations, l.tokenBudget)
	}
	l.tokenReservations += amount
	l.notifyTokenWaitersLocked()
	return tokenStepReservation{amount: amount}, nil
}

// reserveStepHandoff admits the first model step of a dispatched worker by
// taking over its dispatch hold under the same lock, so the worker is neither
// double-counted nor briefly unreserved. A sibling dispatch's provisional hold
// can block that step even though the run admitted both workers. When
// releasing every sibling reservation would make the step fit, the worker
// gives its own provisional share back and waits for the ledger to change
// before retrying, because the sibling may settle without spending a model
// call (an exact cache hit or a capability probe). Failing the step instead
// would discard work the run already admitted and make the worker prepare the
// same step again.
//
// The wait ends with the ordinary refusal when the step cannot fit even with
// every sibling reservation released, or when ctx ends. Releasing the hold
// while waiting also keeps two first-step waiters from blocking each other's
// admission. Later steps keep the ordinary admission and never wait.
func (l *budgetLedger) reserveStepHandoff(ctx context.Context, hold *tokenStepReservation, amount int64) (tokenStepReservation, error) {
	waiting := false
	for {
		l.tokenBudgetMu.Lock()
		if l.tokenBudget <= 0 {
			l.tokenBudgetMu.Unlock()
			return tokenStepReservation{}, nil
		}
		if hold.settled && !waiting {
			l.tokenBudgetMu.Unlock()
			return l.reserve(amount)
		}
		var held int64
		if !hold.settled {
			held = hold.amount
		}
		used := l.tokensUsed.Load()
		if used+l.tokenReservations-held+amount <= l.tokenBudget {
			l.tokenReservations += amount - held
			hold.amount = 0
			hold.settled = true
			l.notifyTokenWaitersLocked()
			l.tokenBudgetMu.Unlock()
			return tokenStepReservation{amount: amount}, nil
		}
		if used+amount > l.tokenBudget {
			l.tokenBudgetMu.Unlock()
			return tokenStepReservation{}, fmt.Errorf("token budget admission refused (%d requested, %d used, %d reserved, limit %d)", amount, used, l.tokenReservations-held, l.tokenBudget)
		}
		if held > 0 {
			l.tokenReservations -= held
			hold.amount = 0
			hold.settled = true
			l.notifyTokenWaitersLocked()
		}
		wait := l.tokenWaitLocked()
		waiting = true
		l.tokenBudgetMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return tokenStepReservation{}, ctx.Err()
		}
	}
}
