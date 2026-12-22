package team

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
)

const (
	defaultProviderRateLimitMaxRetries  = 3
	defaultProviderRateLimitBaseBackoff = time.Second
	defaultProviderRateLimitMaxBackoff  = 30 * time.Second
	providerTPMWindow                   = time.Minute
)

// quotaClock abstracts time and cancellable sleep for provider quota and
// backoff coordination so tests can run deterministically with a fixed clock.
type quotaClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realQuotaClock struct{}

func (realQuotaClock) Now() time.Time { return time.Now() }

func (realQuotaClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type tpmUsageEntry struct {
	id     uint64
	at     time.Time
	tokens int64
}

type providerQuotaBucket struct {
	tpmLimit      int64
	window        []tpmUsageEntry
	cooldownUntil time.Time
	nextEntryID   uint64
}

// providerQuotaLimiter coordinates shared in-memory TPM pacing and bounded
// HTTP 429 cooldowns across all workers sharing a provider key.
type providerQuotaLimiter struct {
	mu          sync.Mutex
	clock       quotaClock
	maxRetries  int
	baseBackoff time.Duration
	maxBackoff  time.Duration
	buckets     map[string]*providerQuotaBucket
}

func newProviderQuotaLimiter(clock quotaClock) *providerQuotaLimiter {
	if clock == nil {
		clock = realQuotaClock{}
	}
	return &providerQuotaLimiter{
		clock:       clock,
		maxRetries:  defaultProviderRateLimitMaxRetries,
		baseBackoff: defaultProviderRateLimitBaseBackoff,
		maxBackoff:  defaultProviderRateLimitMaxBackoff,
		buckets:     make(map[string]*providerQuotaBucket),
	}
}

func (l *providerQuotaLimiter) bucketLocked(providerKey string) *providerQuotaBucket {
	key := strings.TrimSpace(providerKey)
	if key == "" {
		key = "default"
	}
	if l.buckets == nil {
		l.buckets = make(map[string]*providerQuotaBucket)
	}
	b := l.buckets[key]
	if b == nil {
		b = &providerQuotaBucket{}
		l.buckets[key] = b
	}
	return b
}

func (l *providerQuotaLimiter) pruneWindowLocked(b *providerQuotaBucket, now time.Time) int64 {
	cutoff := now.Add(-providerTPMWindow)
	keep := 0
	for keep < len(b.window) && !b.window[keep].at.After(cutoff) {
		keep++
	}
	if keep > 0 {
		b.window = append(b.window[:0], b.window[keep:]...)
	}
	var used int64
	for _, entry := range b.window {
		used += entry.tokens
	}
	return used
}

// CooldownActive reports whether the provider key is inside a recorded 429
// cooldown. It never creates or mutates a bucket.
func (l *providerQuotaLimiter) CooldownActive(providerKey string) bool {
	if l == nil {
		return false
	}
	key := strings.TrimSpace(providerKey)
	if key == "" {
		key = "default"
	}
	clock := l.currentClock()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	return b != nil && b.cooldownUntil.After(clock.Now())
}

// SetTPM sets the sliding 1-minute token limit for providerKey (<= 0 disables).
func (l *providerQuotaLimiter) SetTPM(providerKey string, tpm int64) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucketLocked(providerKey)
	if tpm <= 0 {
		b.tpmLimit = 0
		b.window = nil
		return
	}
	b.tpmLimit = tpm
}

func (l *providerQuotaLimiter) currentClock() quotaClock {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.currentClockLocked()
}

func (l *providerQuotaLimiter) currentClockLocked() quotaClock {
	if l.clock == nil {
		l.clock = realQuotaClock{}
	}
	return l.clock
}

// Wait blocks until providerKey is out of 429 cooldown and has TPM headroom
// for estimate (or the window is empty, so one oversized request cannot
// deadlock). The returned callback releases an unaccepted reservation or resets
// consecutive 429 tracking on acceptance.
func (l *providerQuotaLimiter) Wait(ctx context.Context, providerKey string, estimate int64) (func(accepted bool), uint64, error) {
	if l == nil {
		return nil, 0, nil
	}
	clock := l.currentClock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		finish, entryID, delay := l.tryReserve(providerKey, estimate)
		if delay == 0 {
			return finish, entryID, nil
		}
		if err := clock.Sleep(ctx, delay); err != nil {
			return nil, 0, err
		}
	}
}

// tryReserve checks cooldown and reserves available TPM in one critical
// section. A positive delay means no reservation was made.
func (l *providerQuotaLimiter) tryReserve(providerKey string, estimate int64) (func(bool), uint64, time.Duration) {
	if l == nil {
		return nil, 0, 0
	}
	estimate = max(estimate, 0)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.currentClockLocked().Now()
	b := l.bucketLocked(providerKey)
	used := l.pruneWindowLocked(b, now)
	delay := max(l.cooldownWaitLocked(b, now), l.headroomWaitLocked(b, used, estimate, now))
	if delay > 0 || b.tpmLimit <= 0 {
		return nil, 0, delay
	}
	b.nextEntryID++
	entryID := b.nextEntryID
	b.window = append(b.window, tpmUsageEntry{id: entryID, at: now, tokens: estimate})
	var once sync.Once
	finish := func(accepted bool) {
		once.Do(func() {
			if !accepted {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.removeEntryLocked(b, entryID)
			}
		})
	}
	return finish, entryID, 0
}

func (l *providerQuotaLimiter) cooldownWaitLocked(b *providerQuotaBucket, now time.Time) time.Duration {
	if b.cooldownUntil.After(now) {
		return b.cooldownUntil.Sub(now)
	}
	return 0
}

// headroomWaitLocked reports how long providerKey must wait before estimate
// tokens fit in the sliding window alongside used tokens. It returns zero when
// the request may be admitted now, including an oversized request that finds
// the window empty so one caller cannot wait on headroom that cannot appear.
func (l *providerQuotaLimiter) headroomWaitLocked(b *providerQuotaBucket, used, estimate int64, now time.Time) time.Duration {
	if b.tpmLimit <= 0 || used <= 0 || used+estimate <= b.tpmLimit {
		return 0
	}
	if estimate > b.tpmLimit {
		// This request can never fit alongside another window entry. Wait for
		// the window to drain, then admit it alone instead of overshooting the
		// limit or waiting for headroom that cannot appear while the request
		// itself exceeds the limit.
		last := b.window[len(b.window)-1]
		return last.at.Add(providerTPMWindow).Sub(now)
	}
	remaining := used
	for _, entry := range b.window {
		remaining -= entry.tokens
		if remaining+estimate <= b.tpmLimit {
			return entry.at.Add(providerTPMWindow).Sub(now)
		}
	}
	return 0
}

// removeEntryLocked drops entryID from the bucket window and reports the tokens
// it held, or zero when it is no longer present.
func (l *providerQuotaLimiter) removeEntryLocked(b *providerQuotaBucket, entryID uint64) int64 {
	if entryID == 0 {
		return 0
	}
	for i, entry := range b.window {
		if entry.id == entryID {
			b.window = append(b.window[:i], b.window[i+1:]...)
			return entry.tokens
		}
	}
	return 0
}

// Reanchor moves an admitted request's TPM reservation to the moment it
// acquires its provider slot. Queue wait must not age the reservation out of
// the sliding window before transport, or a sibling would see headroom that the
// queued send is about to consume. It reports false without reserving when the
// slot cannot carry the request yet (shared cooldown or settled usage removed
// the headroom), and the caller releases the slot and waits again.
func (l *providerQuotaLimiter) Reanchor(providerKey string, entryID uint64, estimate int64) bool {
	if l == nil || entryID == 0 {
		return true
	}
	if estimate < 0 {
		estimate = 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.currentClockLocked().Now()
	b := l.bucketLocked(providerKey)
	used := l.pruneWindowLocked(b, now)
	used -= l.removeEntryLocked(b, entryID)
	if l.cooldownWaitLocked(b, now) > 0 {
		return false
	}
	if b.tpmLimit <= 0 {
		return true
	}
	if l.headroomWaitLocked(b, used, estimate, now) > 0 {
		return false
	}
	b.window = append(b.window, tpmUsageEntry{id: entryID, at: now, tokens: estimate})
	return true
}

// SettleTPM replaces an admitted request's estimated TPM tokens with actual
// provider-reported tokens when known (actualTokens >= 0).
func (l *providerQuotaLimiter) SettleTPM(providerKey string, entryID uint64, actualTokens int64) {
	if l == nil || entryID == 0 || actualTokens < 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.bucketLocked(providerKey)
	for i := range b.window {
		if b.window[i].id == entryID {
			b.window[i].tokens = actualTokens
			return
		}
	}
}

// RecordRateLimit records an HTTP 429 rejection on providerKey, extends the
// shared cooldown using bounded exponential backoff (respecting a clamped
// Retry-After header), and reports whether the caller may retry.
func (l *providerQuotaLimiter) RecordRateLimit(providerKey string, retries int, retryAfterHeader string) (bool, time.Duration) {
	if l == nil {
		return false, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.clock == nil {
		l.clock = realQuotaClock{}
	}
	now := l.clock.Now()
	b := l.bucketLocked(providerKey)
	shift := max(retries, 0)
	delay := l.maxBackoff
	if shift < 10 {
		candidate := l.baseBackoff << shift
		if candidate > 0 && candidate < l.maxBackoff {
			delay = candidate
		}
	}
	if headerDelay := parseRetryAfterHeader(retryAfterHeader, now, l.maxBackoff); headerDelay > delay {
		delay = headerDelay
	}
	until := now.Add(delay)
	if until.After(b.cooldownUntil) {
		b.cooldownUntil = until
	}
	return retries < l.maxRetries, delay
}

func parseRetryAfterHeader(header string, now time.Time, maxBackoff time.Duration) time.Duration {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return 0
	}
	var delay time.Duration
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > int(maxBackoff/time.Second) {
			return maxBackoff
		}
		delay = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(raw); err == nil {
		if !t.After(now) {
			return 0
		}
		delay = t.Sub(now)
	}
	if delay > maxBackoff {
		return maxBackoff
	}
	return delay
}

func providerRateLimitError(err error) (string, bool) {
	failed, ok := errors.AsType[*fantasy.ProviderError](err)
	if !ok || failed == nil || failed.StatusCode != http.StatusTooManyRequests || failed.AuthError {
		return "", false
	}
	for name, value := range failed.ResponseHeaders {
		if strings.EqualFold(name, "Retry-After") {
			return value, true
		}
	}
	return "", true
}

func (c *Coordinator) providerQuota() *providerQuotaLimiter {
	owner := c.tokenBudgetRoot()
	if owner == nil {
		return nil
	}
	owner.providerQuotaMu.Lock()
	defer owner.providerQuotaMu.Unlock()
	if owner.providerQuotaLimiter == nil {
		owner.providerQuotaLimiter = newProviderQuotaLimiter(realQuotaClock{})
	}
	return owner.providerQuotaLimiter
}

// SetProviderTPM configures the in-memory sliding 1-minute TPM limit shared by
// all workers targeting providerKey within this run.
func (c *Coordinator) SetProviderTPM(providerKey string, tpm int64) {
	if limiter := c.providerQuota(); limiter != nil {
		limiter.SetTPM(providerKey, tpm)
	}
}

func (c *Coordinator) providerQuotaKey(request agent.ProviderRequest) string {
	if id := strings.TrimSpace(request.AdmissionContext.ProviderIdentity); id != "" {
		return id
	}
	if c != nil && request.ModelID != "" {
		if c.executionPolicy != nil {
			if policy, ok := c.executionPolicy.providerPolicyForModel(request.ModelID); ok && strings.TrimSpace(policy.ProviderKey) != "" {
				return strings.TrimSpace(policy.ProviderKey)
			}
		}
		if c.providerManager != nil {
			if policy, err := c.providerManager.ResolveProviderExecutionPolicy(request.ModelID); err == nil && strings.TrimSpace(policy.ProviderKey) != "" {
				return strings.TrimSpace(policy.ProviderKey)
			}
		}
		if provider, _, ok := strings.Cut(request.ModelID, "/"); ok && strings.TrimSpace(provider) != "" {
			return strings.TrimSpace(provider)
		}
	}
	return "default"
}
