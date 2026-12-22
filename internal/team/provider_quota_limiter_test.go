package team

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy"
	"github.com/kjelly/hufu/internal/agent"
	"github.com/kjelly/hufu/internal/cost"
)

type fakeQuotaClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeQuotaWaiter
	sleeps  []time.Duration
}

type fakeQuotaWaiter struct {
	deadline time.Time
	ch       chan struct{}
}

func newFakeQuotaClock(start time.Time) *fakeQuotaClock {
	return &fakeQuotaClock{now: start}
}

func (c *fakeQuotaClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeQuotaClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	w := &fakeQuotaWaiter{deadline: c.now.Add(d), ch: make(chan struct{})}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()

	select {
	case <-w.ch:
		return ctx.Err()
	case <-ctx.Done():
		c.mu.Lock()
		for i, cur := range c.waiters {
			if cur == w {
				c.waiters = append(c.waiters[:i], c.waiters[i+1:]...)
				break
			}
		}
		c.mu.Unlock()
		return ctx.Err()
	}
}

func (c *fakeQuotaClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	var keep []*fakeQuotaWaiter
	for _, w := range c.waiters {
		if !w.deadline.After(c.now) {
			close(w.ch)
			continue
		}
		keep = append(keep, w)
	}
	c.waiters = keep
}

func (c *fakeQuotaClock) WaiterCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

func (c *fakeQuotaClock) RecordedSleeps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]time.Duration, len(c.sleeps))
	copy(out, c.sleeps)
	return out
}

func (c *fakeQuotaClock) waitForWaitersOrDone(t *testing.T, want int, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c.WaiterCount() >= want {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("goroutine exited before %d clock waiters (have %d): err=%v", want, c.WaiterCount(), err)
		case <-time.After(time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %d clock waiters (have %d)", want, c.WaiterCount())
}

type quotaScriptModel struct {
	mu      sync.Mutex
	calls   int
	handler func(ctx context.Context, call int, req fantasy.Call) (*fantasy.Response, error)
}

func (m *quotaScriptModel) Generate(ctx context.Context, call fantasy.Call) (*fantasy.Response, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.mu.Unlock()
	return m.handler(ctx, n, call)
}

func (m *quotaScriptModel) GenerateObject(context.Context, fantasy.ObjectCall) (*fantasy.ObjectResponse, error) {
	return nil, errors.New("unused")
}

func (m *quotaScriptModel) Stream(context.Context, fantasy.Call) (fantasy.StreamResponse, error) {
	return nil, errors.New("unused")
}

func (m *quotaScriptModel) StreamObject(context.Context, fantasy.ObjectCall) (fantasy.ObjectStreamResponse, error) {
	return nil, errors.New("unused")
}

func (m *quotaScriptModel) Provider() string { return "shared-fixture" }
func (m *quotaScriptModel) Model() string    { return "shared-fixture/model" }

func (m *quotaScriptModel) CallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func newQuotaTestContext(t *testing.T, model string) agent.ProviderAdmissionContext {
	t.Helper()
	ctx := providerAdmissionTestContext(t, model)
	ctx.ProviderIdentity = "shared-fixture"
	ctx.MaxOutputTokens = 100
	return ctx
}

func TestProviderQuotaLimiterSeparatesTokenCostAndTPM(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.SetBudget(0, 10000)
	c.SetProviderTPM("shared-fixture", 1000)

	// Cost budget is strictly separate from token and TPM limits.
	catalog, err := cost.NewCatalog(map[string]cost.PriceConfig{
		"shared-fixture/model": {BillingMode: cost.BillingMetered, InputUSDPerMillion: "1", OutputUSDPerMillion: "1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	price, _ := catalog.Resolve("shared-fixture/model")
	policy, err := cost.ResolveRunPolicy(&cost.PolicyConfig{MaxRunUSD: "0.00005", UnknownPricePolicy: cost.UnknownPriceDeny})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := cost.NewPolicySnapshot(policy, []cost.PriceSnapshot{price})
	if err != nil {
		t.Fatal(err)
	}
	c.costManager = newCostManager(snapshot)

	// 1. Token budget fits (10000), TPM fits (1000), cost budget denies (100 micros > 50 micros).
	_, costErr := c.costManager.Reserve(t.Context(), c.EventJournal(), CostReservationRequest{
		Identity: cost.InvocationIdentity{
			RunID: c.executionRunID, ProviderInvocationID: "cost-deny-1", TaskID: "t1",
			OccurrenceAttempt: 1, Agent: "worker", Role: "worker", Purpose: cost.PurposeWorker,
		},
		ExecutionTarget:      "shared-fixture/model",
		EstimatedInputTokens: 60, ReservedOutputTokens: 40,
	})
	var admErr *CostAdmissionError
	if !errors.As(costErr, &admErr) || admErr.Reason != cost.DenialBudgetExceeded {
		t.Fatalf("cost reserve = %v, want DenialBudgetExceeded", costErr)
	}
	if c.TokensUsed() != 0 || c.Budget().Reserved() != 0 {
		t.Fatalf("cost denial touched token ledger: used=%d reserved=%d", c.TokensUsed(), c.Budget().Reserved())
	}

	// 2. TPM denies/waits when token budget (10000) has plenty of room.
	finish, entryID, err := c.providerQuota().Wait(t.Context(), "shared-fixture", 800)
	if err != nil || entryID == 0 {
		t.Fatalf("first TPM wait failed: entryID=%d err=%v", entryID, err)
	}
	finish(true)

	waitDone := make(chan error, 1)
	go func() {
		f2, _, waitErr := c.providerQuota().Wait(t.Context(), "shared-fixture", 400)
		if f2 != nil {
			f2(true)
		}
		waitDone <- waitErr
	}()
	clock.waitForWaitersOrDone(t, 1, waitDone)
	if c.TokensUsed() != 0 || c.Budget().Limits().MaxTokens != 10000 {
		t.Fatalf("TPM wait mutated token ledger: used=%d limit=%d", c.TokensUsed(), c.Budget().Limits().MaxTokens)
	}
	clock.Advance(providerTPMWindow)
	if err := <-waitDone; err != nil {
		t.Fatalf("TPM wait after window expiry failed: %v", err)
	}
	// 3. Token settlement updates TPM window entry to actual usage without charging token budget twice.
	finish3, entryID3, err := c.providerQuota().Wait(t.Context(), "shared-fixture", 500)
	if err != nil {
		t.Fatal(err)
	}
	c.providerQuota().SettleTPM("shared-fixture", entryID3, 100)
	finish3(true)
	// Now used in window is 400 + 100 = 500, so another 500 must be admitted immediately without waiting.
	ctxImmediate, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	finish4, _, err := c.providerQuota().Wait(ctxImmediate, "shared-fixture", 500)
	if err != nil {
		t.Fatalf("expected immediate TPM admission after SettleTPM lowered usage: %v", err)
	}
	finish4(true)
}

func TestProviderQuotaLimiterSharedTPMWithFixedClock(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.SetProviderTPM("shared-fixture", 200)

	var active, maxActive atomic.Int32
	started := make(chan int, 2)
	release := make(chan struct{})

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			finish, _, err := c.providerQuota().Wait(t.Context(), "shared-fixture", 150)
			if err != nil {
				errs[idx] = err
				return
			}
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			started <- idx
			<-release
			active.Add(-1)
			finish(true)
		}(i)
	}

	<-started
	clock.waitForWaitersOrDone(t, 1, nil)
	if maxActive.Load() != 1 {
		t.Fatalf("maxActive = %d, want 1 under shared TPM=200 with 150-token requests", maxActive.Load())
	}
	close(release)
	clock.Advance(providerTPMWindow)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d err=%v", i, err)
		}
	}
}

func TestProviderQuotaLimiterShared429ThenSuccessNoToolReplay(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.providerManager = nil
	const model = "shared-fixture/model"

	var effects atomic.Int32
	var rateLimitedOnce atomic.Bool
	inner := &quotaScriptModel{handler: func(_ context.Context, _ int, call fantasy.Call) (*fantasy.Response, error) {
		hasToolResult := false
		for _, m := range call.Prompt {
			if m.Role == fantasy.MessageRoleTool {
				hasToolResult = true
				break
			}
		}
		if !hasToolResult {
			return &fantasy.Response{
				FinishReason: fantasy.FinishReasonToolCalls,
				Content:      []fantasy.Content{fantasy.ToolCallContent{ToolCallID: "eff-1", ToolName: "record_effect", Input: `{}`}},
			}, nil
		}
		if rateLimitedOnce.CompareAndSwap(false, true) {
			return nil, &fantasy.ProviderError{StatusCode: http.StatusTooManyRequests, ResponseHeaders: map[string]string{"Retry-After": "4"}}
		}
		return &fantasy.Response{
			FinishReason: fantasy.FinishReasonStop,
			Content:      []fantasy.Content{fantasy.TextContent{Text: "completed"}},
		}, nil
	}}

	tool := fantasy.NewAgentTool("record_effect", "side effect", func(context.Context, struct{}, fantasy.ToolCall) (fantasy.ToolResponse, error) {
		effects.Add(1)
		return fantasy.NewTextResponse("ok"), nil
	})
	wrapped := agent.NewAdmittedLanguageModelWithContext(model, inner, c.providerAdmission(), newQuotaTestContext(t, model))
	ag := fantasy.NewAgent(wrapped, fantasy.WithTools(tool), fantasy.WithMaxRetries(0), fantasy.WithStopConditions(fantasy.StepCountIs(4)))

	w1Done := make(chan error, 1)
	go func() {
		_, err := ag.Generate(t.Context(), fantasy.AgentCall{Prompt: "run effect"})
		w1Done <- err
	}()

	// Wait until worker 1 hits 429 and parks on the shared Retry-After cooldown (4s).
	clock.waitForWaitersOrDone(t, 1, w1Done)

	// Sibling worker sharing the same provider must also wait on the shared cooldown.
	w2Done := make(chan error, 1)
	go func() {
		finish, _, err := c.providerQuota().Wait(t.Context(), "shared-fixture", 10)
		if finish != nil {
			finish(true)
		}
		w2Done <- err
	}()
	clock.waitForWaitersOrDone(t, 2, w2Done)

	// Advancing by 3s keeps both paused; advancing to 4s releases both.
	clock.Advance(3 * time.Second)
	if clock.WaiterCount() != 2 {
		t.Fatalf("expected both workers waiting before cooldown expires, got %d", clock.WaiterCount())
	}
	clock.Advance(time.Second)

	if err := <-w1Done; err != nil {
		t.Fatalf("worker 1 failed after 429 recovery: %v", err)
	}
	if err := <-w2Done; err != nil {
		t.Fatalf("sibling worker 2 failed waiting on shared cooldown: %v", err)
	}
	if effects.Load() != 1 {
		t.Fatalf("tool side effects = %d, want 1 (must not replay after 429)", effects.Load())
	}
	if inner.CallCount() != 3 {
		t.Fatalf("provider calls = %d, want 3 (tool call + 429 + retry success)", inner.CallCount())
	}
}

func TestProviderAdmissionRevalidationRejectsQueuedWorkerAfterShared429(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.providerManager = nil
	const model = "shared-fixture/model"
	request := agent.ProviderRequest{ModelID: model, AdmissionContext: newQuotaTestContext(t, model)}
	admission := providerRequestAdmission{c}

	ok, err := admission.RevalidateProviderRequest(t.Context(), request)
	if err != nil || !ok {
		t.Fatalf("revalidation before cooldown = %v, %v", ok, err)
	}
	limiter := c.providerQuota()
	if retry, _ := limiter.RecordRateLimit("shared-fixture", 0, "2"); !retry {
		t.Fatal("429 should remain retryable")
	}
	ok, err = admission.RevalidateProviderRequest(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("queued worker revalidated after sibling recorded a shared cooldown")
	}
	clock.Advance(2 * time.Second)
	ok, err = admission.RevalidateProviderRequest(t.Context(), request)
	if err != nil || !ok {
		t.Fatalf("revalidation after cooldown = %v, %v", ok, err)
	}
}

func TestProviderAdmissionReanchorsQueuedTPMAtSlotAcquisition(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.providerManager = nil
	const model = "shared-fixture/model"
	request := agent.ProviderRequest{ModelID: model, AdmissionContext: newQuotaTestContext(t, model)}
	admission := providerRequestAdmission{c}
	limiter := c.providerQuota()
	// B is an auxiliary/sidecar-shaped send: it reserves shared TPM through the
	// admission path but installs no token step, so the reservation can only be
	// re-anchored through the attempt handoff.
	sent := providerQuotaEstimate(t.Context(), request)
	c.SetProviderTPM("shared-fixture", sent+sent/2)

	// A already holds half of B's estimate; B queues behind it for the slot.
	finishA, _, err := limiter.Wait(t.Context(), "shared-fixture", sent/2)
	if err != nil {
		t.Fatal(err)
	}
	bCtx := agent.WithProviderAdmissionAttempt(t.Context())
	finishB, err := admission.WaitProviderRequest(bCtx, request)
	if err != nil {
		t.Fatal(err)
	}
	reservation, _ := agent.ProviderAdmissionAttemptFromContext(bCtx).Reservation().(providerTPMReservation)
	if reservation.entryID == 0 {
		t.Fatal("queued sidecar send did not reserve TPM")
	}

	// B acquires the slot 40s later. Its tokens belong to the window from the
	// send, not from the queue position it reserved at.
	clock.Advance(40 * time.Second)
	ok, err := admission.RevalidateProviderRequest(bCtx, request)
	if err != nil || !ok {
		t.Fatalf("slot revalidation = %v, %v; want re-anchored reservation", ok, err)
	}
	finishA(true)
	finishB(true)

	// At t=61 only A's queue-time reservation has expired. B's tokens were
	// sent inside the window, so a third send of the same size must keep
	// waiting until t=100 instead of seeing free headroom.
	clock.Advance(21 * time.Second)
	done := make(chan error, 1)
	finishC := make(chan func(bool), 1)
	go func() {
		finish, _, waitErr := limiter.Wait(t.Context(), "shared-fixture", sent)
		finishC <- finish
		done <- waitErr
	}()
	clock.waitForWaitersOrDone(t, 1, done)
	// B's tokens were sent at t=40, so they leave the window at t=100.
	clock.Advance(providerTPMWindow - 21*time.Second - time.Second)
	select {
	case waitErr := <-done:
		t.Fatalf("third worker admitted before the sent tokens left the window: err=%v", waitErr)
	default:
	}
	clock.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("TPM wait after window drain err = %v", err)
	}
	if finish := <-finishC; finish != nil {
		finish(true)
	}
}

func TestProviderAdmissionSettlesSidecarTPMAtTerminalUsage(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.providerManager = nil
	const model = "shared-fixture/model"
	request := agent.ProviderRequest{ModelID: model, InvocationID: "inv-sidecar", AdmissionContext: newQuotaTestContext(t, model)}
	admission := providerRequestAdmission{c}
	limiter := c.providerQuota()
	c.SetProviderTPM("shared-fixture", providerQuotaEstimate(t.Context(), request))

	// A sidecar send reserves TPM without a token step, so settlement must find
	// its window entry through the attempt handoff.
	ctx := agent.WithProviderAdmissionAttempt(t.Context())
	finish, err := admission.WaitProviderRequest(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	reservation, _ := agent.ProviderAdmissionAttemptFromContext(ctx).Reservation().(providerTPMReservation)
	if reservation.entryID == 0 {
		t.Fatal("sidecar send did not reserve TPM")
	}
	admission.SettleProviderInvocation(ctx, request, agent.ProviderInvocationResult{
		Usage:         &agent.ProviderInvocationUsage{InputTokens: 3, OutputTokens: 2, TotalTokens: 5},
		UsageReported: true,
	})
	limiter.mu.Lock()
	tokens := int64(-1)
	for _, entry := range limiter.buckets["shared-fixture"].window {
		if entry.id == reservation.entryID {
			tokens = entry.tokens
		}
	}
	limiter.mu.Unlock()
	if tokens != 5 {
		t.Fatalf("settled window tokens = %d, want the reported 5", tokens)
	}
	if got := agent.ProviderAdmissionAttemptFromContext(ctx).Reservation(); got != nil {
		t.Fatalf("settlement left the attempt reservation in place: %#v", got)
	}
	finish(true)
}

func TestProviderQuotaLimiterPersistent429BoundedAndClamped(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	c := newTestCoordinator(t)
	c.initEventStore()
	c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
	c.providerManager = nil
	const model = "shared-fixture/model"

	inner := &quotaScriptModel{handler: func(_ context.Context, _ int, _ fantasy.Call) (*fantasy.Response, error) {
		// Unreasonably large Retry-After must be clamped to maxBackoff (30s).
		return nil, &fantasy.ProviderError{
			StatusCode:      http.StatusTooManyRequests,
			ResponseHeaders: map[string]string{"Retry-After": "9999"},
		}
	}}
	wrapped := agent.NewAdmittedLanguageModelWithContext(model, inner, c.providerAdmission(), newQuotaTestContext(t, model))

	done := make(chan error, 1)
	go func() {
		_, err := wrapped.Generate(t.Context(), fantasy.Call{Prompt: []fantasy.Message{fantasy.NewUserMessage("hi")}})
		done <- err
	}()

	for range defaultProviderRateLimitMaxRetries {
		clock.waitForWaitersOrDone(t, 1, done)
		clock.Advance(defaultProviderRateLimitMaxBackoff)
	}
	err := <-done
	var provErr *fantasy.ProviderError
	if !errors.As(err, &provErr) || provErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("persistent 429 err = %v, want HTTP 429 ProviderError", err)
	}
	if got := inner.CallCount(); got != defaultProviderRateLimitMaxRetries+1 {
		t.Fatalf("persistent 429 calls = %d, want %d", got, defaultProviderRateLimitMaxRetries+1)
	}
	for _, sleep := range clock.RecordedSleeps() {
		if sleep > defaultProviderRateLimitMaxBackoff {
			t.Fatalf("backoff sleep %s exceeded cap %s", sleep, defaultProviderRateLimitMaxBackoff)
		}
	}
}

func TestProviderQuotaLimiterCancellationDuringBackoffAndTPM(t *testing.T) {
	t.Run("429 backoff", func(t *testing.T) {
		clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
		c := newTestCoordinator(t)
		c.initEventStore()
		c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
		c.providerManager = nil
		const model = "shared-fixture/model"

		inner := &quotaScriptModel{handler: func(_ context.Context, _ int, _ fantasy.Call) (*fantasy.Response, error) {
			return nil, &fantasy.ProviderError{StatusCode: http.StatusTooManyRequests}
		}}
		wrapped := agent.NewAdmittedLanguageModelWithContext(model, inner, c.providerAdmission(), newQuotaTestContext(t, model))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := wrapped.Generate(ctx, fantasy.Call{Prompt: []fantasy.Message{fantasy.NewUserMessage("hi")}})
			done <- err
		}()
		clock.waitForWaitersOrDone(t, 1, done)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled 429 backoff err = %v, want context.Canceled", err)
		}
	})

	t.Run("TPM wait", func(t *testing.T) {
		clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
		c := newTestCoordinator(t)
		c.providerQuotaLimiter = newProviderQuotaLimiter(clock)
		c.SetProviderTPM("shared-fixture", 100)
		finish, _, err := c.providerQuota().Wait(t.Context(), "shared-fixture", 90)
		if err != nil {
			t.Fatal(err)
		}
		finish(true)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, _, waitErr := c.providerQuota().Wait(ctx, "shared-fixture", 50)
			done <- waitErr
		}()
		clock.waitForWaitersOrDone(t, 1, done)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled TPM wait err = %v, want context.Canceled", err)
		}
	})
}

func TestProviderQuotaLimiterOversizedRequestWaitsForWindowDrain(t *testing.T) {
	clock := newFakeQuotaClock(time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC))
	limiter := newProviderQuotaLimiter(clock)
	limiter.SetTPM("shared-fixture", 200)
	ctx := t.Context()

	finish, _, err := limiter.Wait(ctx, "shared-fixture", 150)
	if err != nil {
		t.Fatal(err)
	}
	finish(true)

	done := make(chan error, 1)
	go func() {
		_, _, waitErr := limiter.Wait(ctx, "shared-fixture", 250)
		done <- waitErr
	}()
	clock.waitForWaitersOrDone(t, 1, done)

	clock.Advance(providerTPMWindow - time.Second)
	select {
	case err := <-done:
		t.Fatalf("oversized request admitted before the window drained: err=%v", err)
	default:
	}
	clock.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("oversized TPM wait err = %v", err)
	}
}
