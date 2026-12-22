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
	if estimate < 0 {
		estimate = 0
	}
	clock := l.currentClock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		l.mu.Lock()
		now := clock.Now()
		b := l.bucketLocked(providerKey)
		used := l.pruneWindowLocked(b, now)

		var waitDuration time.Duration
		if b.cooldownUntil.After(now) {
			waitDuration = b.cooldownUntil.Sub(now)
		}
		if b.tpmLimit > 0 && used > 0 && used+estimate > b.tpmLimit {
			var tpmWait time.Duration
			if estimate > b.tpmLimit {
				// This request can never fit alongside another window entry.
				// Wait for the window to drain, then admit it alone instead of
				// overshooting the limit or waiting for headroom that cannot
				// appear while the request itself exceeds the limit.
				last := b.window[len(b.window)-1]
				tpmWait = last.at.Add(providerTPMWindow).Sub(now)
			} else {
				remaining := used
				for _, entry := range b.window {
					remaining -= entry.tokens
					if remaining+estimate <= b.tpmLimit {
						tpmWait = entry.at.Add(providerTPMWindow).Sub(now)
						break
					}
				}
			}
			if tpmWait > waitDuration {
				waitDuration = tpmWait
			}
		}
		if waitDuration > 0 {
			l.mu.Unlock()
			if err := clock.Sleep(ctx, waitDuration); err != nil {
				return nil, 0, err
			}
			continue
		}

		needFinish := b.tpmLimit > 0
		var entryID uint64
		if b.tpmLimit > 0 {
			b.nextEntryID++
			entryID = b.nextEntryID
			b.window = append(b.window, tpmUsageEntry{id: entryID, at: now, tokens: estimate})
		}
		l.mu.Unlock()
		if !needFinish {
			return nil, 0, nil
		}

		var once sync.Once
		finish := func(accepted bool) {
			once.Do(func() {
				l.mu.Lock()
				defer l.mu.Unlock()
				b := l.bucketLocked(providerKey)
				if accepted {
					return
				}
				if entryID == 0 {
					return
				}
				for i, entry := range b.window {
					if entry.id == entryID {
						b.window = append(b.window[:i], b.window[i+1:]...)
						break
					}
				}
			})
		}
		return finish, entryID, nil
	}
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
