package team

import (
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
	WrapUpTokens int64
}

// BudgetManager is the read/interpret surface over the run's resource ledger.
// StopPolicy interprets whether observed state permits continuation; it never
// duplicates accounting (spec §29).
type BudgetManager interface {
	// TokensUsed returns cumulative LLM tokens charged to the run.
	TokensUsed() int64
	// TokenAdjustments reports the portion charged by estimate and the sum
	// of observed overruns for this run. Neither is added to TokensUsed again.
	TokenAdjustments() (estimated, overrun int64)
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
	runIdle         waitbudget.RunIdleClock
	maxWallClock    time.Duration // 0 = unlimited
	tokenBudget     int64         // 0 = unlimited; cumulative LLM tokens
	tokensUsed      atomic.Int64
	tokenBudgetMu   sync.Mutex
	providerCharges map[string]providerTokenChargeRecord
	// stepTokens is admitted model work that is in flight: request plus
	// output cap reserved at each step and settled against provider usage.
	stepTokens      int64
	estimatedTokens int64
	overrunTokens   int64
	// holdTokens is the launch-time estimate held by admitted DAG dispatches
	// for their first model step. The two shares stay recorded apart because
	// admission decides on steps only: counting a sibling's hold would make a
	// fitting step or a task that needs no model call wait or fail for work
	// that has not started. Stop policy counts both, because the run already
	// committed to the held work.
	holdTokens int64
	// wrapUpReserve holds back a portion of tokenBudget exclusively for
	// required review/verification and wrap-up work. Zero disables reservation.
	wrapUpReserve int64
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
	if maxWallClockSeconds > 0 {
		l.maxWallClock = time.Duration(maxWallClockSeconds) * time.Second
	}
	if maxTotalTokens > 0 {
		l.tokenBudget = maxTotalTokens
	}
}

// TokensUsed implements BudgetManager.
func (l *budgetLedger) TokensUsed() int64 { return l.tokensUsed.Load() }

func (l *budgetLedger) TokenAdjustments() (estimated, overrun int64) {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.estimatedTokens, l.overrunTokens
}

// Reserved implements BudgetManager.
func (l *budgetLedger) Reserved() int64 {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.stepTokens + l.holdTokens
}

// setWrapUpReserve sets the in-memory token reserve held back for required
// review/verification and wrap-up work. Negative values clamp to zero.
func (l *budgetLedger) setWrapUpReserve(tokens int64) {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if tokens < 0 {
		tokens = 0
	}
	l.wrapUpReserve = tokens
}

// SetWrapUpTokenReserve configures how many tokens of the run's token budget
// are reserved for required review/verification and wrap-up work. It is
// in-memory only and applies to the run-wide budget ledger.
func (c *Coordinator) SetWrapUpTokenReserve(tokens int64) {
	if owner := c.tokenBudgetRoot(); owner != nil {
		owner.setWrapUpReserve(tokens)
	}
}

// Limits implements BudgetManager.
func (l *budgetLedger) Limits() BudgetLimits {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return BudgetLimits{MaxWallClock: l.maxWallClock, MaxTokens: l.tokenBudget, WrapUpTokens: l.wrapUpReserve}
}

// addTokens charges observed usage to the run.
func (l *budgetLedger) addTokens(total int64) {
	if total > 0 {
		l.tokensUsed.Add(total)
	}
}

// wallClockExceeded is the wall-clock clause shared by stop policy and
// admission decisions.
func wallClockExceeded(elapsed, limit time.Duration) (bool, string) {
	if limit > 0 && elapsed > limit {
		return true, fmt.Sprintf("wall-clock budget exceeded (%s > %s)", elapsed.Round(time.Second), limit)
	}
	return false, ""
}

// Exceeded implements BudgetManager. Stop policy counts both shares: admitted
// steps and the provisional hold of every dispatch the run already started.
func (l *budgetLedger) Exceeded(elapsed time.Duration) (bool, string) {
	l.tokenBudgetMu.Lock()
	maxWallClock := l.maxWallClock
	tokenBudget := l.tokenBudget
	reserved := l.stepTokens + l.holdTokens
	l.tokenBudgetMu.Unlock()
	if exceeded, reason := wallClockExceeded(elapsed, maxWallClock); exceeded {
		return true, reason
	}
	used := l.tokensUsed.Load()
	if tokenBudget > 0 && used+reserved >= tokenBudget {
		return true, fmt.Sprintf("token budget exceeded (%d >= %d)", used+reserved, tokenBudget)
	}
	return false, ""
}

// admissionExceeded decides a task's start-time budget check. It counts
// usage and admitted steps only: a dispatch hold estimates work that has not
// started, so neither a sibling's hold nor this task's own may fail a task
// that makes no model call of its own. Exceeded keeps counting holds for stop
// policy.
func (l *budgetLedger) admissionExceeded(elapsed time.Duration) (bool, string) {
	l.tokenBudgetMu.Lock()
	maxWallClock := l.maxWallClock
	tokenBudget := l.tokenBudget
	steps := l.stepTokens
	l.tokenBudgetMu.Unlock()
	if exceeded, reason := wallClockExceeded(elapsed, maxWallClock); exceeded {
		return true, reason
	}
	used := l.tokensUsed.Load()
	if tokenBudget > 0 && used+steps >= tokenBudget {
		return true, fmt.Sprintf("token budget exceeded (%d >= %d)", used+steps, tokenBudget)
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

// reserve admits a step against the remaining budget. Reservations keep
// concurrently admitted model steps from all observing the same remaining
// budget and starting more work than the run can safely absorb.
func (l *budgetLedger) reserve(amount int64) (tokenStepReservation, error) {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.reserveStepLocked(amount)
}

// effectiveLimitLocked returns the token ceiling available to priority.
// Required review/verification (and non-DAG callers) can use the full
// tokenBudget; normal and low-priority work stop before wrapUpReserve.
func (l *budgetLedger) effectiveLimitLocked(priority dispatchPriority) int64 {
	if l.tokenBudget <= 0 || l.wrapUpReserve <= 0 || priority == dispatchPriorityReview {
		return l.tokenBudget
	}
	return max(0, l.tokenBudget-l.wrapUpReserve)
}

// reserveStepLocked decides one step admission for callers outside the DAG
// scheduler (such as wrap-up/finalization), which may spend the full limit.
func (l *budgetLedger) reserveStepLocked(amount int64) (tokenStepReservation, error) {
	return l.reserveStepForPriorityLocked(amount, dispatchPriorityReview)
}

// reserveStepForPriorityLocked decides one step admission. The caller holds
// tokenBudgetMu. Dispatch holds are launch-time estimates for work that has
// not produced a step yet, so the decision counts usage and in-flight steps
// only: counting a sibling's hold would make a fitting step wait or fail for
// an estimate that sibling may never spend.
func (l *budgetLedger) reserveStepForPriorityLocked(amount int64, priority dispatchPriority) (tokenStepReservation, error) {
	if amount <= 0 {
		return tokenStepReservation{}, nil
	}
	if l.tokenBudget <= 0 {
		return tokenStepReservation{}, nil
	}
	used := l.tokensUsed.Load()
	limit := l.effectiveLimitLocked(priority)
	if used+l.stepTokens+amount > limit {
		wrapUp := limit < l.tokenBudget && used+l.stepTokens+amount <= l.tokenBudget
		reason := fmt.Sprintf("token budget admission refused (%d requested, %d used, %d reserved, limit %d)", amount, used, l.stepTokens+l.holdTokens, limit)
		if wrapUp {
			reason = fmt.Sprintf("token budget entered wrap-up reserve (%d requested, %d used, %d reserved, work limit %d, total limit %d)", amount, used, l.stepTokens+l.holdTokens, limit, l.tokenBudget)
		}
		hardBoundary := used+l.stepTokens >= limit
		return tokenStepReservation{}, budgetAdmissionError{
			reason:           reason,
			reviewReserve:    l.wrapUpReserve > 0 && used+l.stepTokens < l.tokenBudget,
			pauseLowPriority: priority == dispatchPriorityLow && (wrapUp || hardBoundary),
			hardBoundary:     hardBoundary,
		}
	}
	l.stepTokens += amount
	return tokenStepReservation{amount: amount}, nil
}

// commit releases the admission reservation and charges exactly the
// provider-reported total once.
func (l *budgetLedger) commit(reservation *tokenStepReservation, total int64) bool {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	return l.commitLocked(reservation, total)
}

type providerTokenChargeRecord struct {
	total, estimated, overrun int64
}

func tokenChargeRecord(total, estimate int64, estimated bool) providerTokenChargeRecord {
	r := providerTokenChargeRecord{total: total, overrun: max(0, total-estimate)}
	if estimated {
		r.estimated = total
	}
	return r
}

// Apply only the difference from a previous projection, including when
// durable usage supersedes an uncertain charge. Preserve non-provider usage.
func (l *budgetLedger) applyProviderChargeLocked(id string, r providerTokenChargeRecord) {
	var old providerTokenChargeRecord
	if id != "" {
		if l.providerCharges == nil {
			l.providerCharges = make(map[string]providerTokenChargeRecord)
		}
		old = l.providerCharges[id]
		l.providerCharges[id] = r
	}
	l.tokensUsed.Add(r.total - old.total)
	l.estimatedTokens += r.estimated - old.estimated
	l.overrunTokens += r.overrun - old.overrun
}

func (l *budgetLedger) commitProviderTokens(reservation *tokenStepReservation, total, estimate int64, estimated bool) bool {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if !l.commitLocked(reservation, 0) {
		return false
	}
	l.applyProviderChargeLocked(reservation.eventID, tokenChargeRecord(total, estimate, estimated))
	return true
}

func (l *budgetLedger) commitLocked(reservation *tokenStepReservation, total int64) bool {
	if reservation.settled {
		return false
	}
	if reservation.amount > 0 {
		if reservation.hold {
			l.holdTokens -= reservation.amount
		} else {
			l.stepTokens -= reservation.amount
		}
	}
	reservation.amount = 0
	reservation.settled = true
	if total > 0 {
		l.tokensUsed.Add(total)
	}
	return true
}

// reserveDispatch admits one normal-priority worker dispatch. Unlike a step
// reservation it must also leave the run below Exceeded's threshold, so a
// dispatch that is admitted can never make the run look exhausted to its own
// worker.
func (l *budgetLedger) reserveDispatch(amount int64) (tokenStepReservation, error) {
	return l.reserveDispatchForPriority(amount, dispatchPriorityNormal)
}

func (l *budgetLedger) reserveDispatchForPriority(amount int64, priority dispatchPriority) (tokenStepReservation, error) {
	if amount <= 0 {
		return tokenStepReservation{}, nil
	}
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if l.tokenBudget <= 0 {
		return tokenStepReservation{}, nil
	}
	used := l.tokensUsed.Load()
	limit := l.effectiveLimitLocked(priority)
	if used+l.stepTokens+l.holdTokens+amount >= limit {
		wrapUp := limit < l.tokenBudget && used+l.stepTokens+l.holdTokens+amount < l.tokenBudget
		reason := fmt.Sprintf("dispatch token reservation refused (%d requested, %d used, %d reserved, limit %d)", amount, used, l.stepTokens+l.holdTokens, limit)
		if wrapUp {
			reason = fmt.Sprintf("dispatch token reservation entered wrap-up reserve (%d requested, %d used, %d reserved, work limit %d, total limit %d)", amount, used, l.stepTokens+l.holdTokens, limit, l.tokenBudget)
		}
		hardBoundary := used+l.stepTokens >= limit
		return tokenStepReservation{}, budgetAdmissionError{
			reason:           reason,
			reviewReserve:    l.wrapUpReserve > 0 && used+l.stepTokens+l.holdTokens < l.tokenBudget,
			pauseLowPriority: priority == dispatchPriorityLow && (wrapUp || hardBoundary),
			hardBoundary:     hardBoundary,
		}
	}
	l.holdTokens += amount
	return tokenStepReservation{amount: amount, hold: true}, nil
}

// reserveStepHandoff admits the first model step of a dispatched worker by
// taking over its dispatch hold under the same lock, so the worker is neither
// double-counted nor briefly unreserved. The step then keeps the ordinary
// admission: it decides against usage and in-flight steps, never against a
// sibling's provisional hold. A hold estimates work that has not started, and
// waiting for one would happen while the caller holds the backend slot the
// sibling needs to reach its own first step. Later steps arrive with the hold
// already settled and take the same path.
func (l *budgetLedger) reserveStepHandoff(hold *tokenStepReservation, amount int64, priority dispatchPriority) (tokenStepReservation, error) {
	l.tokenBudgetMu.Lock()
	defer l.tokenBudgetMu.Unlock()
	if !hold.settled && hold.amount > 0 {
		l.holdTokens -= hold.amount
		hold.amount = 0
		hold.settled = true
	}
	return l.reserveStepForPriorityLocked(amount, priority)
}
